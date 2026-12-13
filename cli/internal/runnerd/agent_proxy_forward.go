package runnerd

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (p *AgentProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	authority := r.Host
	if authority == "" {
		authority = r.URL.Host
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil || host == "" || !isValidPort(port) {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}

	normHost := normalizeHost(host)
	if !p.isHostAllowed(normHost) {
		p.notifyBlocked(normHost)
		http.Error(w, "egress host blocked by agent proxy", http.StatusForbidden)
		return
	}

	dialCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	upstreamConn, err := p.dialSafeForward(dialCtx, "tcp", net.JoinHostPort(normHost, port))
	cancel()
	if err != nil {
		if errors.Is(err, errSSRFBlocked) {
			p.notifyBlocked(normHost)
			http.Error(w, "egress target IP blocked by SSRF protection", http.StatusForbidden)
			return
		}
		http.Error(w, "upstream connect failed", http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		http.Error(w, "proxy hijacking unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		return
	}

	if !p.trackConns(clientConn, upstreamConn) {
		_ = clientConn.Close()
		_ = upstreamConn.Close()
		return
	}
	defer p.untrackConns(clientConn, upstreamConn)
	defer clientConn.Close()
	defer upstreamConn.Close()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	var clientReader io.Reader = clientConn
	if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
		clientReader = clientBuf.Reader
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstreamConn, clientReader)
		closeWrite(upstreamConn)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upstreamConn)
		closeWrite(clientConn)
	}()
	wg.Wait()
}

func (p *AgentProxy) handleForwardHTTP(w http.ResponseWriter, r *http.Request) {
	scheme := strings.ToLower(r.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		http.Error(w, "unsupported proxy scheme", http.StatusForbidden)
		return
	}
	host := r.URL.Hostname()
	if host == "" {
		http.Error(w, "missing target host", http.StatusBadRequest)
		return
	}

	normHost := normalizeHost(host)
	if !p.isHostAllowed(normHost) {
		p.notifyBlocked(normHost)
		http.Error(w, "egress host blocked by agent proxy", http.StatusForbidden)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	resp, err := p.forwardTransport.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, errSSRFBlocked) {
			p.notifyBlocked(normHost)
			http.Error(w, "egress target IP blocked by SSRF protection", http.StatusForbidden)
			return
		}
		if errors.Is(err, context.Canceled) {
			return
		}
		http.Error(w, "upstream HTTP request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	dstHeaders := w.Header()
	copyHeaders(dstHeaders, resp.Header)
	stripHopByHopHeaders(dstHeaders)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func isValidPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func closeWrite(conn net.Conn) {
	type halfCloser interface {
		CloseWrite() error
	}
	if hc, ok := conn.(halfCloser); ok {
		_ = hc.CloseWrite()
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	for _, connVal := range h.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if name := strings.TrimSpace(field); name != "" {
				h.Del(name)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

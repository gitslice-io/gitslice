package gitimport

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// pinnedConnectProxy is an ephemeral loopback HTTP CONNECT tunnel that pins
// remote git HTTPS dials to an exact validated hostname/port and re-validates
// DNS resolution via ResolvePublicHost at TCP dial time, closing the DNS
// rebinding TOCTOU window between ValidateSource and git clone/fetch.
type pinnedConnectProxy struct {
	expectedHost string
	expectedPort string
	authHeader   string
	proxyURL     string
	dialTarget   func(ctx context.Context, addr netip.Addr, port string) (net.Conn, error)
	ln           net.Listener
	srv          *http.Server
	closeOnce    sync.Once
}

func startPinnedConnectProxy(expectedHost, expectedPort string) (*pinnedConnectProxy, error) {
	expectedHost = strings.ToLower(strings.TrimSpace(expectedHost))
	expectedPort = strings.TrimSpace(expectedPort)
	if expectedPort == "" {
		expectedPort = "443"
	}
	if expectedHost == "" {
		return nil, errors.New("pinned proxy requires expected host")
	}

	var rawSecret [16]byte
	if _, err := rand.Read(rawSecret[:]); err != nil {
		return nil, fmt.Errorf("generate proxy auth token: %w", err)
	}
	secret := hex.EncodeToString(rawSecret[:])
	creds := "gs:" + secret
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback pinned proxy: %w", err)
	}

	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	p := &pinnedConnectProxy{
		expectedHost: expectedHost,
		expectedPort: expectedPort,
		authHeader:   authHeader,
		proxyURL:     fmt.Sprintf("http://%s@%s", creds, ln.Addr().String()),
		dialTarget: func(ctx context.Context, addr netip.Addr, port string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", net.JoinHostPort(addr.String(), port))
		},
		ln: ln,
	}
	p.srv = &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = p.srv.Serve(ln)
	}()
	return p, nil
}

func (p *pinnedConnectProxy) ProxyURL() string {
	if p == nil {
		return ""
	}
	return p.proxyURL
}

func (p *pinnedConnectProxy) Close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		_ = p.srv.Close()
		_ = p.ln.Close()
	})
}

func (p *pinnedConnectProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "only CONNECT is permitted", http.StatusMethodNotAllowed)
		return
	}
	gotAuth := r.Header.Get("Proxy-Authorization")
	if subtle.ConstantTimeCompare([]byte(gotAuth), []byte(p.authHeader)) != 1 {
		w.Header().Set("Proxy-Authenticate", `Basic realm="gitslice-import"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}

	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
		return
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host != p.expectedHost || port != p.expectedPort {
		http.Error(w, "CONNECT target host or port is not allowed", http.StatusForbidden)
		return
	}

	resolveCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	addr, err := ResolvePublicHost(resolveCtx, host, false)
	cancel()
	if err != nil || !addr.IsValid() {
		http.Error(w, "CONNECT target resolved to disallowed address", http.StatusForbidden)
		return
	}

	upstream, err := p.dialTarget(r.Context(), addr, port)
	if err != nil {
		http.Error(w, "failed to connect to upstream", http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "proxy hijacking unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = upstream.Close()
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
			_, _ = io.CopyN(upstream, clientBuf, int64(clientBuf.Reader.Buffered()))
		}
		_, _ = io.Copy(upstream, clientConn)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upstream)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
	_ = upstream.Close()
	_ = clientConn.Close()
}

// customRemoteTarget returns (hostname, port, true) when source is a remote
// HTTPS URL targeting a non-builtin custom allowed host that should be dialed
// through a DNS-pinning loopback CONNECT proxy.
func customRemoteTarget(source string, local bool) (string, string, bool) {
	if local || localImportAllowed() {
		return "", "", false
	}
	parsed, err := url.Parse(strings.TrimSpace(source))
	if err != nil || parsed.Scheme != "https" {
		return "", "", false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return "", "", false
	}
	if _, builtin := defaultAllowedHosts[host]; builtin {
		return "", "", false
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	return host, port, true
}

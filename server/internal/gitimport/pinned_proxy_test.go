package gitimport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestPinnedConnectProxyEnforcesAuthHostPortAndDialTimePublicDNS(t *testing.T) {
	// Echo TCP upstream simulating an allowed public target.
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstreamLn.Close()
	go func() {
		for {
			conn, err := upstreamLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	proxy, err := startPinnedConnectProxy("git.example.com", "443")
	if err != nil {
		t.Fatalf("startPinnedConnectProxy: %v", err)
	}
	defer proxy.Close()

	// Route validated public IP dials to our local echo server so tests never touch the network.
	var dialedAddr netip.Addr
	var dialedPort string
	proxy.dialTarget = func(ctx context.Context, addr netip.Addr, port string) (net.Conn, error) {
		dialedAddr = addr
		dialedPort = port
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstreamLn.Addr().String())
	}

	parsedProxy, err := url.Parse(proxy.ProxyURL())
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}

	sendConnect := func(target, auth string) (int, net.Conn, *bufio.Reader) {
		t.Helper()
		conn, err := net.Dial("tcp", parsedProxy.Host)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		var req strings.Builder
		fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
		if auth != "" {
			fmt.Fprintf(&req, "Proxy-Authorization: %s\r\n", auth)
		}
		req.WriteString("\r\n")
		if _, err := io.WriteString(conn, req.String()); err != nil {
			conn.Close()
			t.Fatalf("write CONNECT: %v", err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			conn.Close()
			t.Fatalf("read response: %v", err)
		}
		return resp.StatusCode, conn, br
	}

	// 1. Missing/wrong Proxy-Authorization is rejected with 407.
	code, conn, _ := sendConnect("git.example.com:443", "")
	conn.Close()
	if code != http.StatusProxyAuthRequired {
		t.Fatalf("missing auth status = %d, want 407", code)
	}

	// 2. Mismatched host or port is rejected with 403.
	for _, target := range []string{"evil.example.com:443", "git.example.com:8443", "169.254.169.254:80"} {
		code, conn, _ = sendConnect(target, proxy.authHeader)
		conn.Close()
		if code != http.StatusForbidden {
			t.Fatalf("CONNECT %s status = %d, want 403", target, code)
		}
	}

	// 3. DNS rebinding at dial time (ResolvePublicHost fails for non-public IP) is rejected with 403.
	prevResolve := ResolvePublicHost
	t.Cleanup(func() { ResolvePublicHost = prevResolve })
	ResolvePublicHost = func(_ context.Context, host string, allowPrivate bool) (netip.Addr, error) {
		return netip.Addr{}, errors.New("resolved to private address 127.0.0.1")
	}
	code, conn, _ = sendConnect("git.example.com:443", proxy.authHeader)
	conn.Close()
	if code != http.StatusForbidden {
		t.Fatalf("DNS rebinding status = %d, want 403", code)
	}

	// 4. Valid public resolution establishes the tunnel to the exact resolved IP and port.
	wantIP := netip.MustParseAddr("93.184.216.34")
	ResolvePublicHost = func(_ context.Context, host string, allowPrivate bool) (netip.Addr, error) {
		if host != "git.example.com" || allowPrivate {
			return netip.Addr{}, errors.New("unexpected resolve args")
		}
		return wantIP, nil
	}
	code, conn, br := sendConnect("git.example.com:443", proxy.authHeader)
	defer conn.Close()
	if code != http.StatusOK {
		t.Fatalf("valid CONNECT status = %d, want 200", code)
	}
	if dialedAddr != wantIP || dialedPort != "443" {
		t.Fatalf("dialed (%v, %q), want (%v, 443)", dialedAddr, dialedPort, wantIP)
	}
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	line, err := br.ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("tunnel echo = (%q, %v), want (\"ping\\n\", nil)", line, err)
	}
}

func TestCustomRemoteTarget(t *testing.T) {
	t.Setenv("GITSLICE_IMPORT_ALLOW_LOCAL", "")
	if host, port, ok := customRemoteTarget("https://git.example.com/org/repo.git", false); !ok || host != "git.example.com" || port != "443" {
		t.Fatalf("customRemoteTarget(custom) = (%q, %q, %v), want (git.example.com, 443, true)", host, port, ok)
	}
	if _, _, ok := customRemoteTarget("https://github.com/org/repo.git", false); ok {
		t.Fatal("builtin github.com should not require custom proxy pinning")
	}
	if _, _, ok := customRemoteTarget("/srv/repo", true); ok {
		t.Fatal("local path should not require custom proxy pinning")
	}
}

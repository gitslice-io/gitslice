package runnerd

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultAgentPassEnvKeys lists the host LLM provider API key environment
// variables that AgentProxy captures on the host and injects on upstream
// requests without ever exposing the raw keys to the sandboxed container.
var DefaultAgentPassEnvKeys = []string{
	"ANTHROPIC_API_KEY",
	"OPENAI_API_KEY",
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"OPENROUTER_API_KEY",
}

// AgentProxyConfig configures a per-run host-side credential-injecting and
// egress-allowlist proxy for sandboxed autonomous agents.
type AgentProxyConfig struct {
	BindAddr          string
	ContainerHost     string
	ServerAddr        string
	Insecure          bool
	ExtraAllowedHosts []string
	HostEnv           []string
	PassEnvKeys       []string
	OnBlocked         func(host string)
}

type agentProxyTestOptions struct {
	upstreamBaseURLs map[string]string
	allowPrivateIPs  bool
	lookupIPAddr     func(ctx context.Context, host string) ([]net.IPAddr, error)
	dialContext      func(ctx context.Context, network, addr string) (net.Conn, error)
	reverseTransport http.RoundTripper
}

type llmProviderKind string

const (
	llmProviderAnthropic  llmProviderKind = "anthropic"
	llmProviderOpenAI     llmProviderKind = "openai"
	llmProviderGemini     llmProviderKind = "gemini"
	llmProviderOpenRouter llmProviderKind = "openrouter"
)

type llmProviderRoute struct {
	kind     llmProviderKind
	prefix   string
	upstream *url.URL
	apiKey   string
	proxy    *httputil.ReverseProxy
}

var defaultLLMUpstreamURLs = map[llmProviderKind]string{
	llmProviderAnthropic:  "https://api.anthropic.com",
	llmProviderOpenAI:     "https://api.openai.com",
	llmProviderGemini:     "https://generativelanguage.googleapis.com",
	llmProviderOpenRouter: "https://openrouter.ai/api",
}

var (
	errSSRFBlocked = errors.New("target IP blocked by SSRF protection")
	ipv4ZeroPrefix = netip.MustParsePrefix("0.0.0.0/8")
)

// AgentProxy is a per-run host-side HTTP server that combines:
//  1. Reverse-proxy credential injection under /llm/<provider>/... so raw host
//     LLM API keys never enter the sandbox container/microVM.
//  2. Forward HTTP and CONNECT egress-allowlist proxying with DNS-rebinding-safe
//     SSRF protection.
type AgentProxy struct {
	listenAddr    string
	containerHost string
	port          string
	proxyToken    string
	serverHost    string
	insecure      bool
	allowPrivate  bool

	allowedExact    map[string]struct{}
	allowedWildcard []string

	providers    map[llmProviderKind]*llmProviderRoute
	containerEnv map[string]string
	secretValues []string

	onBlocked    func(host string)
	lookupIPAddr func(ctx context.Context, host string) ([]net.IPAddr, error)
	dialContext  func(ctx context.Context, network, addr string) (net.Conn, error)

	ln               net.Listener
	server           *http.Server
	forwardTransport *http.Transport
	reverseTransport *http.Transport

	mu          sync.Mutex
	closed      bool
	activeConns map[net.Conn]struct{}
	serveDone   chan struct{}
}

// DefaultAgentProxyBindAndHost returns the host bind address and container-side
// hostname used to reach the proxy for the given container runtime.
func DefaultAgentProxyBindAndHost(rtName string) (bindAddr, containerHost string) {
	trimmed := strings.TrimSpace(rtName)
	if trimmed != "" {
		trimmed = strings.ToLower(filepath.Base(trimmed))
	}
	switch trimmed {
	case "docker":
		return "0.0.0.0:0", "host.docker.internal"
	case "podman":
		return "0.0.0.0:0", "host.containers.internal"
	case "container":
		return "0.0.0.0:0", "192.168.64.1"
	default:
		return "127.0.0.1:0", "127.0.0.1"
	}
}

// StartAgentProxy starts a new host-side AgentProxy listener and HTTP server.
func StartAgentProxy(cfg AgentProxyConfig) (*AgentProxy, error) {
	return startAgentProxy(cfg, nil)
}

func startAgentProxy(cfg AgentProxyConfig, opts *agentProxyTestOptions) (*AgentProxy, error) {
	token, err := generateAgentProxyToken()
	if err != nil {
		return nil, fmt.Errorf("generate agent proxy token: %w", err)
	}

	bindAddr := strings.TrimSpace(cfg.BindAddr)
	if bindAddr == "" {
		bindAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return nil, fmt.Errorf("listen agent proxy on %s: %w", bindAddr, err)
	}

	listenAddr := ln.Addr().String()
	listenHost, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("parse agent proxy listen address %q: %w", listenAddr, err)
	}

	containerHost := strings.TrimSpace(cfg.ContainerHost)
	if containerHost == "" {
		if listenHost == "" || listenHost == "0.0.0.0" || listenHost == "::" {
			containerHost = "127.0.0.1"
		} else {
			containerHost = listenHost
		}
	}

	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	p := &AgentProxy{
		listenAddr:    listenAddr,
		containerHost: containerHost,
		port:          port,
		proxyToken:    token,
		serverHost:    extractHostFromAddr(cfg.ServerAddr),
		insecure:      cfg.Insecure,
		allowedExact:  make(map[string]struct{}),
		providers:     make(map[llmProviderKind]*llmProviderRoute),
		onBlocked:     cfg.OnBlocked,
		lookupIPAddr:  net.DefaultResolver.LookupIPAddr,
		dialContext:   baseDialer.DialContext,
		ln:            ln,
		activeConns:   make(map[net.Conn]struct{}),
		serveDone:     make(chan struct{}),
	}

	var reverseTransport http.RoundTripper
	if opts != nil {
		p.allowPrivate = opts.allowPrivateIPs
		if opts.lookupIPAddr != nil {
			p.lookupIPAddr = opts.lookupIPAddr
		}
		if opts.dialContext != nil {
			p.dialContext = opts.dialContext
		}
		reverseTransport = opts.reverseTransport
	}

	if reverseTransport == nil {
		rt := &http.Transport{
			Proxy:                 nil,
			DialContext:           baseDialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		p.reverseTransport = rt
		reverseTransport = rt
	}

	p.forwardTransport = &http.Transport{
		Proxy:                 nil,
		DialContext:           p.dialSafeForward,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	// Build allowlist: ServerAddr host + default LLM upstream hosts + ExtraAllowedHosts.
	if p.serverHost != "" {
		p.addAllowedHost(p.serverHost)
	}
	for _, rawUpstream := range defaultLLMUpstreamURLs {
		if h := extractHostFromAddr(rawUpstream); h != "" {
			p.addAllowedHost(h)
		}
	}
	if opts != nil {
		for _, rawUpstream := range opts.upstreamBaseURLs {
			if h := extractHostFromAddr(rawUpstream); h != "" {
				p.addAllowedHost(h)
			}
		}
	}
	for _, rawHost := range cfg.ExtraAllowedHosts {
		p.addAllowedHost(rawHost)
	}

	// Capture allowed host LLM keys and configure reverse-proxy routes + container env.
	if err := p.configureProvidersAndEnv(cfg, opts, reverseTransport); err != nil {
		_ = ln.Close()
		return nil, err
	}

	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}

	go func() {
		defer close(p.serveDone)
		_ = p.server.Serve(ln)
	}()

	return p, nil
}

func (p *AgentProxy) configureProvidersAndEnv(cfg AgentProxyConfig, opts *agentProxyTestOptions, reverseTransport http.RoundTripper) error {
	allowedKeys := make(map[string]bool, len(DefaultAgentPassEnvKeys)+len(cfg.PassEnvKeys))
	for _, k := range DefaultAgentPassEnvKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			allowedKeys[trimmed] = true
		}
	}
	for _, k := range cfg.PassEnvKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			allowedKeys[trimmed] = true
		}
	}

	hostValues := parseHostEnvMap(cfg.HostEnv)
	captured := func(key string) string {
		if !allowedKeys[key] {
			return ""
		}
		return strings.TrimSpace(hostValues[key])
	}

	hostPort := net.JoinHostPort(p.containerHost, p.port)
	proxyURL := "http://" + hostPort
	noProxy := buildNoProxyList(p.containerHost)

	env := map[string]string{
		"HTTP_PROXY":  proxyURL,
		"HTTPS_PROXY": proxyURL,
		"http_proxy":  proxyURL,
		"https_proxy": proxyURL,
		"NO_PROXY":    noProxy,
		"no_proxy":    noProxy,
	}

	secrets := make([]string, 0, 6)
	seenSecret := make(map[string]bool)
	addSecret := func(v string) {
		if v == "" || seenSecret[v] {
			return
		}
		seenSecret[v] = true
		secrets = append(secrets, v)
	}
	addSecret(p.proxyToken)

	registerProvider := func(kind llmProviderKind, prefix, apiKey string) error {
		rawUpstream := defaultLLMUpstreamURLs[kind]
		if opts != nil {
			if override := strings.TrimSpace(opts.upstreamBaseURLs[string(kind)]); override != "" {
				rawUpstream = override
			}
		}
		upstreamURL, err := url.Parse(rawUpstream)
		if err != nil || upstreamURL.Scheme == "" || upstreamURL.Host == "" {
			return fmt.Errorf("invalid upstream URL %q for provider %s", rawUpstream, kind)
		}
		route := &llmProviderRoute{
			kind:     kind,
			prefix:   prefix,
			upstream: upstreamURL,
			apiKey:   apiKey,
		}
		route.proxy = p.newLLMReverseProxy(route, reverseTransport)
		p.providers[kind] = route
		return nil
	}

	if key := captured("ANTHROPIC_API_KEY"); key != "" {
		if err := registerProvider(llmProviderAnthropic, "/llm/anthropic", key); err != nil {
			return err
		}
		env["ANTHROPIC_BASE_URL"] = proxyURL + "/llm/anthropic"
		env["ANTHROPIC_API_KEY"] = p.proxyToken
		addSecret(key)
	}

	if key := captured("OPENAI_API_KEY"); key != "" {
		if err := registerProvider(llmProviderOpenAI, "/llm/openai", key); err != nil {
			return err
		}
		env["OPENAI_BASE_URL"] = proxyURL + "/llm/openai/v1"
		env["OPENAI_API_KEY"] = p.proxyToken
		addSecret(key)
	}

	geminiKey := captured("GEMINI_API_KEY")
	googleKey := captured("GOOGLE_API_KEY")
	effectiveGeminiKey := geminiKey
	if effectiveGeminiKey == "" {
		effectiveGeminiKey = googleKey
	}
	if effectiveGeminiKey != "" {
		if err := registerProvider(llmProviderGemini, "/llm/gemini", effectiveGeminiKey); err != nil {
			return err
		}
		env["GOOGLE_GEMINI_BASE_URL"] = proxyURL + "/llm/gemini"
		env["GEMINI_API_KEY"] = p.proxyToken
		if googleKey != "" {
			env["GOOGLE_API_KEY"] = p.proxyToken
		}
		addSecret(geminiKey)
		addSecret(googleKey)
	}

	if key := captured("OPENROUTER_API_KEY"); key != "" {
		if err := registerProvider(llmProviderOpenRouter, "/llm/openrouter", key); err != nil {
			return err
		}
		env["OPENROUTER_BASE_URL"] = proxyURL + "/llm/openrouter/v1"
		env["OPENROUTER_API_KEY"] = p.proxyToken
		addSecret(key)
	}

	p.containerEnv = env
	p.secretValues = secrets
	return nil
}

func (p *AgentProxy) newLLMReverseProxy(route *llmProviderRoute, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Strip /llm/<provider> prefix before SetURL combines target.Path + Out.URL.Path.
			strippedPath := strings.TrimPrefix(pr.In.URL.Path, route.prefix)
			if strippedPath == "" {
				strippedPath = "/"
			}
			pr.Out.URL.Path = strippedPath
			if pr.In.URL.RawPath != "" {
				strippedRaw := strings.TrimPrefix(pr.In.URL.RawPath, route.prefix)
				if strippedRaw == "" {
					strippedRaw = "/"
				}
				pr.Out.URL.RawPath = strippedRaw
			} else {
				pr.Out.URL.RawPath = ""
			}

			pr.SetURL(route.upstream)

			// Never forward proxy credentials upstream.
			pr.Out.Header.Del("Proxy-Authorization")

			switch route.kind {
			case llmProviderAnthropic:
				pr.Out.Header.Set("x-api-key", route.apiKey)
				if tok, ok := extractBearerToken(pr.In.Header.Get("Authorization")); ok && constantTimeEqual(tok, p.proxyToken) {
					pr.Out.Header.Del("Authorization")
				}
			case llmProviderOpenAI, llmProviderOpenRouter:
				pr.Out.Header.Set("Authorization", "Bearer "+route.apiKey)
			case llmProviderGemini:
				pr.Out.Header.Set("x-goog-api-key", route.apiKey)
				if q := pr.Out.URL.Query(); q.Has("key") {
					q.Del("key")
					pr.Out.URL.RawQuery = q.Encode()
				}
				if tok, ok := extractBearerToken(pr.In.Header.Get("Authorization")); ok && constantTimeEqual(tok, p.proxyToken) {
					pr.Out.Header.Del("Authorization")
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			http.Error(w, "upstream LLM request failed", http.StatusBadGateway)
		},
	}
}

// ListenAddr returns the bound host:port address of the proxy listener.
func (p *AgentProxy) ListenAddr() string {
	if p == nil {
		return ""
	}
	return p.listenAddr
}

// ProxyToken returns the ephemeral per-run authentication token required on
// reverse-proxy /llm/* routes.
func (p *AgentProxy) ProxyToken() string {
	if p == nil {
		return ""
	}
	return p.proxyToken
}

// ContainerEnv returns a copy of the environment variables to inject into the
// sandbox container (proxy URLs, NO_PROXY, provider *_BASE_URLs, and dummy
// proxy tokens — never raw host LLM API keys).
func (p *AgentProxy) ContainerEnv() map[string]string {
	if p == nil {
		return nil
	}
	out := make(map[string]string, len(p.containerEnv))
	for k, v := range p.containerEnv {
		out[k] = v
	}
	return out
}

// SecretValues returns all captured raw provider API keys plus the ephemeral
// proxy token for log redaction.
func (p *AgentProxy) SecretValues() []string {
	if p == nil {
		return nil
	}
	out := make([]string, len(p.secretValues))
	copy(out, p.secretValues)
	return out
}

// Close shuts down the proxy HTTP server, listener, transports, and any active
// CONNECT tunnels.
func (p *AgentProxy) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	conns := make([]net.Conn, 0, len(p.activeConns))
	for c := range p.activeConns {
		conns = append(conns, c)
	}
	p.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}

	err := p.server.Close()
	if p.forwardTransport != nil {
		p.forwardTransport.CloseIdleConnections()
	}
	if p.reverseTransport != nil {
		p.reverseTransport.CloseIdleConnections()
	}
	<-p.serveDone
	return err
}

// ServeHTTP dispatches CONNECT tunnels, absolute-URI forward HTTP proxy
// requests, and /llm/<provider>/... credential-injecting reverse proxy routes.
func (p *AgentProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	if r.URL.IsAbs() {
		p.handleForwardHTTP(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/llm/") {
		p.handleLLMReverseProxy(w, r)
		return
	}
	http.NotFound(w, r)
}

func (p *AgentProxy) handleLLMReverseProxy(w http.ResponseWriter, r *http.Request) {
	var route *llmProviderRoute
	switch {
	case hasPathPrefix(r.URL.Path, "/llm/anthropic"):
		route = p.providers[llmProviderAnthropic]
	case hasPathPrefix(r.URL.Path, "/llm/openai"):
		route = p.providers[llmProviderOpenAI]
	case hasPathPrefix(r.URL.Path, "/llm/gemini"):
		route = p.providers[llmProviderGemini]
	case hasPathPrefix(r.URL.Path, "/llm/openrouter"):
		route = p.providers[llmProviderOpenRouter]
	}
	if route == nil {
		http.NotFound(w, r)
		return
	}

	if !p.authorizeLLMRequest(route.kind, r) {
		http.Error(w, "invalid or missing proxy token", http.StatusUnauthorized)
		return
	}

	route.proxy.ServeHTTP(w, r)
}

func (p *AgentProxy) authorizeLLMRequest(kind llmProviderKind, r *http.Request) bool {
	bearer, hasBearer := extractBearerToken(r.Header.Get("Authorization"))
	switch kind {
	case llmProviderAnthropic:
		if key := r.Header.Get("x-api-key"); key != "" && constantTimeEqual(key, p.proxyToken) {
			return true
		}
		return hasBearer && constantTimeEqual(bearer, p.proxyToken)
	case llmProviderOpenAI, llmProviderOpenRouter:
		return hasBearer && constantTimeEqual(bearer, p.proxyToken)
	case llmProviderGemini:
		if key := r.Header.Get("x-goog-api-key"); key != "" && constantTimeEqual(key, p.proxyToken) {
			return true
		}
		if q := r.URL.Query(); q.Has("key") && len(q["key"]) == 1 && constantTimeEqual(q.Get("key"), p.proxyToken) {
			return true
		}
		return hasBearer && constantTimeEqual(bearer, p.proxyToken)
	default:
		return false
	}
}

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

func (p *AgentProxy) dialSafeForward(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
	}
	normHost := normalizeHost(host)
	allowPrivate := p.allowPrivateForHost(normHost)

	addrs, err := p.resolveTargetIPs(ctx, normHost)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no IP addresses resolved for %q", normHost)
	}

	// Reject if ANY resolved IP falls into a private/loopback/link-local/unspecified range
	// (prevents DNS rebinding and multi-record bypasses).
	if !allowPrivate {
		for _, ip := range addrs {
			if isBlockedSSRFAddr(ip) {
				return nil, fmt.Errorf("%w: %s resolved to %s", errSSRFBlocked, normHost, ip.String())
			}
		}
	}

	var lastErr error
	for _, ip := range addrs {
		conn, dialErr := p.dialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func (p *AgentProxy) resolveTargetIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}, nil
	}
	ipAddrs, err := p.lookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(ipAddrs))
	for _, ipAddr := range ipAddrs {
		if addr, ok := netip.AddrFromSlice(ipAddr.IP); ok {
			out = append(out, addr.Unmap())
		}
	}
	return out, nil
}

func (p *AgentProxy) allowPrivateForHost(normHost string) bool {
	if p.allowPrivate {
		return true
	}
	return p.insecure && p.serverHost != "" && normHost == p.serverHost
}

func isBlockedSSRFAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is4() && ipv4ZeroPrefix.Contains(addr) {
		return true
	}
	return false
}

func (p *AgentProxy) addAllowedHost(raw string) {
	h := normalizeHost(raw)
	if h == "" {
		return
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		p.allowedExact[ip.Unmap().String()] = struct{}{}
		return
	}
	if strings.ContainsAny(h, " \t\r\n/:") {
		return
	}
	if strings.HasPrefix(h, "*.") {
		suffix := strings.TrimPrefix(h, "*.")
		if suffix == "" || strings.Contains(suffix, "*") || strings.HasPrefix(suffix, ".") || !strings.Contains(suffix, ".") || strings.Contains(suffix, "..") {
			return
		}
		for _, existing := range p.allowedWildcard {
			if existing == suffix {
				return
			}
		}
		p.allowedWildcard = append(p.allowedWildcard, suffix)
		return
	}
	if strings.Contains(h, "*") {
		return
	}
	p.allowedExact[h] = struct{}{}
}

func (p *AgentProxy) isHostAllowed(host string) bool {
	norm := normalizeHost(host)
	if norm == "" {
		return false
	}
	if _, ok := p.allowedExact[norm]; ok {
		return true
	}
	for _, suffix := range p.allowedWildcard {
		if len(norm) > len(suffix)+1 && strings.HasSuffix(norm, "."+suffix) {
			return true
		}
	}
	return false
}

func (p *AgentProxy) notifyBlocked(host string) {
	if p.onBlocked != nil {
		p.onBlocked(host)
	}
}

func (p *AgentProxy) trackConns(conns ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	for _, c := range conns {
		if c != nil {
			p.activeConns[c] = struct{}{}
		}
	}
	return true
}

func (p *AgentProxy) untrackConns(conns ...net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range conns {
		delete(p.activeConns, c)
	}
}

func generateAgentProxyToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "gsap_" + hex.EncodeToString(buf[:]), nil
}

func parseHostEnvMap(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		out[k] = v
	}
	return out
}

func buildNoProxyList(containerHost string) string {
	entries := []string{"localhost", "127.0.0.1"}
	ch := strings.TrimSpace(containerHost)
	if ch != "" && ch != "localhost" && ch != "127.0.0.1" {
		entries = append(entries, ch)
	}
	return strings.Join(entries, ",")
}

func extractHostFromAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			return normalizeHost(u.Hostname())
		}
	}
	if h, _, err := net.SplitHostPort(s); err == nil && h != "" {
		return normalizeHost(h)
	}
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	return normalizeHost(s)
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimSuffix(h, ".")
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.Unmap().String()
	}
	return h
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func extractBearerToken(authHeader string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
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

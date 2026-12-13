package runnerd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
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

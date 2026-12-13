package runnerd

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAgentProxy_DefaultBindAndHost(t *testing.T) {
	tests := []struct {
		runtime       string
		wantBind      string
		wantContainer string
	}{
		{runtime: "docker", wantBind: "0.0.0.0:0", wantContainer: "host.docker.internal"},
		{runtime: "/usr/local/bin/docker", wantBind: "0.0.0.0:0", wantContainer: "host.docker.internal"},
		{runtime: "DOCKER", wantBind: "0.0.0.0:0", wantContainer: "host.docker.internal"},
		{runtime: "podman", wantBind: "0.0.0.0:0", wantContainer: "host.containers.internal"},
		{runtime: "container", wantBind: "0.0.0.0:0", wantContainer: "192.168.64.1"},
		{runtime: "", wantBind: "127.0.0.1:0", wantContainer: "127.0.0.1"},
		{runtime: "other", wantBind: "127.0.0.1:0", wantContainer: "127.0.0.1"},
	}

	for _, tc := range tests {
		gotBind, gotHost := DefaultAgentProxyBindAndHost(tc.runtime)
		if gotBind != tc.wantBind || gotHost != tc.wantContainer {
			t.Errorf("DefaultAgentProxyBindAndHost(%q) = (%q, %q), want (%q, %q)",
				tc.runtime, gotBind, gotHost, tc.wantBind, tc.wantContainer)
		}
	}
}

func TestAgentProxy_ContainerEnvAndSecretValues(t *testing.T) {
	hostEnv := []string{
		"ANTHROPIC_API_KEY=sk-ant-real-secret-1",
		"OPENAI_API_KEY=sk-openai-real-secret-2",
		"GEMINI_API_KEY=AIza-gemini-real-secret-3",
		"GOOGLE_API_KEY=AIza-google-real-secret-4",
		"OPENROUTER_API_KEY=sk-or-real-secret-5",
		"AWS_SECRET_ACCESS_KEY=aws-must-not-appear",
		"PATH=/usr/bin:/bin",
	}

	p, err := StartAgentProxy(AgentProxyConfig{
		BindAddr:      "127.0.0.1:0",
		ContainerHost: "host.docker.internal",
		ServerAddr:    "https://api.gitslice.io",
		HostEnv:       hostEnv,
	})
	if err != nil {
		t.Fatalf("StartAgentProxy: %v", err)
	}
	defer p.Close()

	tok := p.ProxyToken()
	if !strings.HasPrefix(tok, "gsap_") || len(tok) != len("gsap_")+64 {
		t.Fatalf("unexpected proxy token format: %q (len=%d)", tok, len(tok))
	}

	_, port, err := net.SplitHostPort(p.ListenAddr())
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", p.ListenAddr(), err)
	}
	wantProxyURL := "http://host.docker.internal:" + port

	env := p.ContainerEnv()
	wantEnv := map[string]string{
		"HTTP_PROXY":             wantProxyURL,
		"HTTPS_PROXY":            wantProxyURL,
		"http_proxy":             wantProxyURL,
		"https_proxy":            wantProxyURL,
		"NO_PROXY":               "localhost,127.0.0.1,host.docker.internal",
		"no_proxy":               "localhost,127.0.0.1,host.docker.internal",
		"ANTHROPIC_BASE_URL":     wantProxyURL + "/llm/anthropic",
		"ANTHROPIC_API_KEY":      tok,
		"OPENAI_BASE_URL":        wantProxyURL + "/llm/openai/v1",
		"OPENAI_API_KEY":         tok,
		"GOOGLE_GEMINI_BASE_URL": wantProxyURL + "/llm/gemini",
		"GEMINI_API_KEY":         tok,
		"GOOGLE_API_KEY":         tok,
		"OPENROUTER_BASE_URL":    wantProxyURL + "/llm/openrouter/v1",
		"OPENROUTER_API_KEY":     tok,
	}

	for k, want := range wantEnv {
		if got := env[k]; got != want {
			t.Errorf("ContainerEnv()[%q] = %q, want %q", k, got, want)
		}
	}
	if _, ok := env["AWS_SECRET_ACCESS_KEY"]; ok {
		t.Errorf("ContainerEnv() unexpectedly leaked AWS_SECRET_ACCESS_KEY")
	}

	rawSecrets := []string{
		"sk-ant-real-secret-1",
		"sk-openai-real-secret-2",
		"AIza-gemini-real-secret-3",
		"AIza-google-real-secret-4",
		"sk-or-real-secret-5",
		"aws-must-not-appear",
	}
	for k, v := range env {
		for _, secret := range rawSecrets {
			if strings.Contains(v, secret) {
				t.Errorf("ContainerEnv()[%q] leaked raw secret %q", k, secret)
			}
		}
	}

	secrets := p.SecretValues()
	for _, wantSecret := range []string{
		tok,
		"sk-ant-real-secret-1",
		"sk-openai-real-secret-2",
		"AIza-gemini-real-secret-3",
		"AIza-google-real-secret-4",
		"sk-or-real-secret-5",
	} {
		if !slices.Contains(secrets, wantSecret) {
			t.Errorf("SecretValues() missing %q (got %v)", wantSecret, secrets)
		}
	}
	if slices.Contains(secrets, "aws-must-not-appear") {
		t.Errorf("SecretValues() should not contain unrelated host env var")
	}

	// Verify defensive copies on ContainerEnv and SecretValues.
	env["ANTHROPIC_API_KEY"] = "mutated"
	if p.ContainerEnv()["ANTHROPIC_API_KEY"] != tok {
		t.Fatalf("ContainerEnv() did not return a defensive copy")
	}
	secrets[0] = "mutated"
	if p.SecretValues()[0] == "mutated" {
		t.Fatalf("SecretValues() did not return a defensive copy")
	}
}

func TestAgentProxy_GeminiGoogleKeyVariants(t *testing.T) {
	t.Run("GEMINI_API_KEY only omits GOOGLE_API_KEY", func(t *testing.T) {
		p, err := StartAgentProxy(AgentProxyConfig{
			HostEnv: []string{"GEMINI_API_KEY=real-gemini-only"},
		})
		if err != nil {
			t.Fatalf("StartAgentProxy: %v", err)
		}
		defer p.Close()

		env := p.ContainerEnv()
		if env["GEMINI_API_KEY"] != p.ProxyToken() {
			t.Fatalf("expected GEMINI_API_KEY=%q, got %q", p.ProxyToken(), env["GEMINI_API_KEY"])
		}
		if _, exists := env["GOOGLE_API_KEY"]; exists {
			t.Fatalf("expected GOOGLE_API_KEY to be absent when not set on host")
		}
		if !strings.HasSuffix(env["GOOGLE_GEMINI_BASE_URL"], "/llm/gemini") {
			t.Fatalf("unexpected GOOGLE_GEMINI_BASE_URL: %q", env["GOOGLE_GEMINI_BASE_URL"])
		}
	})

	t.Run("GOOGLE_API_KEY only sets both GEMINI_API_KEY and GOOGLE_API_KEY", func(t *testing.T) {
		p, err := StartAgentProxy(AgentProxyConfig{
			HostEnv: []string{"GOOGLE_API_KEY=real-google-only"},
		})
		if err != nil {
			t.Fatalf("StartAgentProxy: %v", err)
		}
		defer p.Close()

		env := p.ContainerEnv()
		if env["GEMINI_API_KEY"] != p.ProxyToken() {
			t.Fatalf("expected GEMINI_API_KEY=%q, got %q", p.ProxyToken(), env["GEMINI_API_KEY"])
		}
		if env["GOOGLE_API_KEY"] != p.ProxyToken() {
			t.Fatalf("expected GOOGLE_API_KEY=%q, got %q", p.ProxyToken(), env["GOOGLE_API_KEY"])
		}
		if !slices.Contains(p.SecretValues(), "real-google-only") {
			t.Fatalf("expected real GOOGLE_API_KEY in SecretValues()")
		}
	})
}

func TestAgentProxy_ReverseProxyProviders(t *testing.T) {
	type recordedReq struct {
		Path     string
		RawQuery string
		Headers  http.Header
	}
	makeUpstream := func(t *testing.T, ch chan recordedReq) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ch <- recordedReq{
				Path:     r.URL.Path,
				RawQuery: r.URL.RawQuery,
				Headers:  r.Header.Clone(),
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		}))
	}

	antCh := make(chan recordedReq, 10)
	oaiCh := make(chan recordedReq, 10)
	gemCh := make(chan recordedReq, 10)
	orCh := make(chan recordedReq, 10)

	antSrv := makeUpstream(t, antCh)
	defer antSrv.Close()
	oaiSrv := makeUpstream(t, oaiCh)
	defer oaiSrv.Close()
	gemSrv := makeUpstream(t, gemCh)
	defer gemSrv.Close()
	orSrv := makeUpstream(t, orCh)
	defer orSrv.Close()

	p, err := startAgentProxy(AgentProxyConfig{
		BindAddr: "127.0.0.1:0",
		HostEnv: []string{
			"ANTHROPIC_API_KEY=real-ant-key",
			"OPENAI_API_KEY=real-oai-key",
			"GEMINI_API_KEY=real-gem-key",
			"OPENROUTER_API_KEY=real-or-key",
		},
	}, &agentProxyTestOptions{
		upstreamBaseURLs: map[string]string{
			"anthropic":  antSrv.URL,
			"openai":     oaiSrv.URL,
			"gemini":     gemSrv.URL,
			"openrouter": orSrv.URL + "/api",
		},
	})
	if err != nil {
		t.Fatalf("startAgentProxy: %v", err)
	}
	defer p.Close()

	base := "http://" + p.ListenAddr()
	tok := p.ProxyToken()
	client := &http.Client{Timeout: 5 * time.Second}

	doReq := func(method, targetURL string, headers map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, targetURL, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do(%s): %v", targetURL, err)
		}
		return resp
	}

	t.Run("Anthropic auth check and header injection", func(t *testing.T) {
		// Missing token -> 401
		resp := doReq(http.MethodPost, base+"/llm/anthropic/v1/messages", nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("missing token status = %d, want 401", resp.StatusCode)
		}

		// Wrong token -> 401
		resp = doReq(http.MethodPost, base+"/llm/anthropic/v1/messages", map[string]string{
			"x-api-key": "gsap_wrong",
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
		}

		// Valid x-api-key -> injects real x-api-key
		resp = doReq(http.MethodPost, base+"/llm/anthropic/v1/messages", map[string]string{
			"x-api-key":         tok,
			"anthropic-version": "2023-06-01",
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("valid x-api-key status = %d, want 200", resp.StatusCode)
		}
		got := <-antCh
		if got.Path != "/v1/messages" {
			t.Errorf("upstream path = %q, want /v1/messages", got.Path)
		}
		if got.Headers.Get("x-api-key") != "real-ant-key" {
			t.Errorf("upstream x-api-key = %q, want real-ant-key", got.Headers.Get("x-api-key"))
		}
		if got.Headers.Get("anthropic-version") != "2023-06-01" {
			t.Errorf("upstream anthropic-version = %q, want 2023-06-01", got.Headers.Get("anthropic-version"))
		}

		// Valid Authorization: Bearer <proxyToken> -> injects real x-api-key and strips Authorization
		resp = doReq(http.MethodPost, base+"/llm/anthropic/v1/messages", map[string]string{
			"Authorization": "Bearer " + tok,
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("valid bearer status = %d, want 200", resp.StatusCode)
		}
		got = <-antCh
		if got.Headers.Get("x-api-key") != "real-ant-key" {
			t.Errorf("upstream x-api-key = %q, want real-ant-key", got.Headers.Get("x-api-key"))
		}
		if auth := got.Headers.Get("Authorization"); auth != "" {
			t.Errorf("expected Authorization holding proxyToken to be stripped, got %q", auth)
		}
	})

	t.Run("OpenAI auth check and Bearer injection", func(t *testing.T) {
		resp := doReq(http.MethodPost, base+"/llm/openai/v1/chat/completions", nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("missing token status = %d, want 401", resp.StatusCode)
		}

		resp = doReq(http.MethodPost, base+"/llm/openai/v1/chat/completions", map[string]string{
			"Authorization": "Bearer wrong",
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
		}

		resp = doReq(http.MethodPost, base+"/llm/openai/v1/chat/completions", map[string]string{
			"Authorization": "Bearer " + tok,
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("valid token status = %d, want 200", resp.StatusCode)
		}
		got := <-oaiCh
		if got.Path != "/v1/chat/completions" {
			t.Errorf("upstream path = %q, want /v1/chat/completions", got.Path)
		}
		if got.Headers.Get("Authorization") != "Bearer real-oai-key" {
			t.Errorf("upstream Authorization = %q, want Bearer real-oai-key", got.Headers.Get("Authorization"))
		}
	})

	t.Run("Gemini header, query key stripping, and Bearer auth", func(t *testing.T) {
		resp := doReq(http.MethodPost, base+"/llm/gemini/v1beta/models/gemini-2.5-pro:generateContent", nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("missing token status = %d, want 401", resp.StatusCode)
		}

		// Duplicate key query param rejected
		resp = doReq(http.MethodPost, base+"/llm/gemini/v1beta/models/gemini-2.5-pro:generateContent?key="+tok+"&key=extra", nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("duplicate key query status = %d, want 401", resp.StatusCode)
		}

		// Valid x-goog-api-key
		resp = doReq(http.MethodPost, base+"/llm/gemini/v1beta/models/gemini-2.5-pro:generateContent", map[string]string{
			"x-goog-api-key": tok,
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("valid x-goog-api-key status = %d, want 200", resp.StatusCode)
		}
		got := <-gemCh
		if got.Path != "/v1beta/models/gemini-2.5-pro:generateContent" {
			t.Errorf("upstream path = %q", got.Path)
		}
		if got.Headers.Get("x-goog-api-key") != "real-gem-key" {
			t.Errorf("upstream x-goog-api-key = %q, want real-gem-key", got.Headers.Get("x-goog-api-key"))
		}

		// Valid ?key=<proxyToken>&alt=sse -> strips ?key=, preserves alt=sse, sets x-goog-api-key
		resp = doReq(http.MethodPost, base+"/llm/gemini/v1beta/models/gemini-2.5-pro:streamGenerateContent?key="+tok+"&alt=sse", nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("valid query key status = %d, want 200", resp.StatusCode)
		}
		got = <-gemCh
		if got.Headers.Get("x-goog-api-key") != "real-gem-key" {
			t.Errorf("upstream x-goog-api-key = %q, want real-gem-key", got.Headers.Get("x-goog-api-key"))
		}
		if strings.Contains(got.RawQuery, "key=") || strings.Contains(got.RawQuery, tok) {
			t.Errorf("expected ?key= to be stripped, got RawQuery=%q", got.RawQuery)
		}
		if got.RawQuery != "alt=sse" {
			t.Errorf("expected alt=sse preserved, got RawQuery=%q", got.RawQuery)
		}

		// Valid Bearer token -> injects x-goog-api-key and strips Authorization
		resp = doReq(http.MethodPost, base+"/llm/gemini/v1beta/models", map[string]string{
			"Authorization": "Bearer " + tok,
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("valid bearer status = %d, want 200", resp.StatusCode)
		}
		got = <-gemCh
		if got.Headers.Get("x-goog-api-key") != "real-gem-key" {
			t.Errorf("upstream x-goog-api-key = %q, want real-gem-key", got.Headers.Get("x-goog-api-key"))
		}
		if auth := got.Headers.Get("Authorization"); auth != "" {
			t.Errorf("expected Authorization holding proxyToken to be stripped, got %q", auth)
		}
	})

	t.Run("OpenRouter auth check, /api base path joining, and Bearer injection", func(t *testing.T) {
		resp := doReq(http.MethodPost, base+"/llm/openrouter/v1/chat/completions", map[string]string{
			"Authorization": "Bearer bad",
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
		}

		resp = doReq(http.MethodPost, base+"/llm/openrouter/v1/chat/completions", map[string]string{
			"Authorization": "Bearer " + tok,
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("valid token status = %d, want 200", resp.StatusCode)
		}
		got := <-orCh
		if got.Path != "/api/v1/chat/completions" {
			t.Errorf("upstream path = %q, want /api/v1/chat/completions", got.Path)
		}
		if got.Headers.Get("Authorization") != "Bearer real-or-key" {
			t.Errorf("upstream Authorization = %q, want Bearer real-or-key", got.Headers.Get("Authorization"))
		}
	})

	t.Run("Unconfigured provider returns 404", func(t *testing.T) {
		emptyProxy, err := StartAgentProxy(AgentProxyConfig{BindAddr: "127.0.0.1:0"})
		if err != nil {
			t.Fatalf("StartAgentProxy: %v", err)
		}
		defer emptyProxy.Close()

		resp := doReq(http.MethodPost, "http://"+emptyProxy.ListenAddr()+"/llm/anthropic/v1/messages", map[string]string{
			"x-api-key": emptyProxy.ProxyToken(),
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("unconfigured provider status = %d, want 404", resp.StatusCode)
		}
	})
}

func TestAgentProxy_ReverseProxySSEStreaming(t *testing.T) {
	releaseSecondChunk := make(chan struct{})
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "real-sse-key" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: chunk1\n\n")
		flusher.Flush()

		select {
		case <-releaseSecondChunk:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: chunk2\n\n")
		flusher.Flush()
	}))
	defer sseSrv.Close()

	p, err := startAgentProxy(AgentProxyConfig{
		BindAddr: "127.0.0.1:0",
		HostEnv:  []string{"ANTHROPIC_API_KEY=real-sse-key"},
	}, &agentProxyTestOptions{
		upstreamBaseURLs: map[string]string{
			"anthropic": sseSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("startAgentProxy: %v", err)
	}
	defer p.Close()

	req, err := http.NewRequest(http.MethodPost, "http://"+p.ListenAddr()+"/llm/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("x-api-key", p.ProxyToken())

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}

	reader := bufio.NewReader(resp.Body)
	firstLineCh := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		firstLineCh <- line
	}()

	// First chunk MUST arrive immediately before upstream finishes (FlushInterval: -1).
	select {
	case line := <-firstLineCh:
		if line != "data: chunk1\n" {
			t.Fatalf("first SSE line = %q, want %q", line, "data: chunk1\n")
		}
	case <-time.After(2 * time.Second):
		close(releaseSecondChunk)
		t.Fatalf("timed out waiting for first SSE chunk (proxy buffered response)")
	}

	close(releaseSecondChunk)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll remainder: %v", err)
	}
	if !strings.Contains(string(rest), "data: chunk2") {
		t.Fatalf("missing second SSE chunk in %q", string(rest))
	}
}

func TestAgentProxy_ForwardHTTPAllowlist(t *testing.T) {
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "reached:%s%s", r.Host, r.URL.Path)
	}))
	defer targetSrv.Close()

	targetAddr := targetSrv.Listener.Addr().String()
	baseDialer := &net.Dialer{Timeout: 5 * time.Second}

	var mu sync.Mutex
	var blocked []string

	p, err := startAgentProxy(AgentProxyConfig{
		BindAddr:          "127.0.0.1:0",
		ServerAddr:        "https://api.gitslice.io",
		ExtraAllowedHosts: []string{"registry.npmjs.org", "*.github.com", "*", "*.com", "*..com"}, // bare "*" and single-label wildcards must be ignored
		OnBlocked: func(host string) {
			mu.Lock()
			blocked = append(blocked, host)
			mu.Unlock()
		},
	}, &agentProxyTestOptions{
		lookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		},
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return baseDialer.DialContext(ctx, network, targetAddr)
		},
	})
	if err != nil {
		t.Fatalf("startAgentProxy: %v", err)
	}
	defer p.Close()

	proxyURL, _ := url.Parse("http://" + p.ListenAddr())
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	allowedURLs := []string{
		"http://registry.npmjs.org/pkg",
		"http://REGISTRY.NPMJS.ORG/upper",
		"http://api.github.com/repos",
		"http://sub.api.github.com/nested",
		"http://api.gitslice.io/healthz",
		"http://api.anthropic.com/v1/models",
	}
	for _, rawURL := range allowedURLs {
		resp, err := client.Get(rawURL)
		if err != nil {
			t.Fatalf("GET %s failed: %v", rawURL, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200 (body=%q)", rawURL, resp.StatusCode, string(body))
		}
	}

	disallowed := []struct {
		rawURL   string
		wantHost string
	}{
		{rawURL: "http://evil.example.com/exfil", wantHost: "evil.example.com"},
		{rawURL: "http://anything.com/tld-wildcard-must-be-ignored", wantHost: "anything.com"},
		{rawURL: "http://github.com/apex-not-wildcard", wantHost: "github.com"},
		{rawURL: "http://evilgithub.com/spoof", wantHost: "evilgithub.com"},
	}
	for _, tc := range disallowed {
		resp, err := client.Get(tc.rawURL)
		if err != nil {
			t.Fatalf("GET %s transport error: %v", tc.rawURL, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s status = %d, want 403", tc.rawURL, resp.StatusCode)
		}
	}

	mu.Lock()
	gotBlocked := slices.Clone(blocked)
	mu.Unlock()
	for _, tc := range disallowed {
		if !slices.Contains(gotBlocked, tc.wantHost) {
			t.Errorf("OnBlocked missing %q (got %v)", tc.wantHost, gotBlocked)
		}
	}
}

func TestAgentProxy_ConnectTunnelAllowlist(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "tls-tunneled-ok")
	}))
	defer tlsSrv.Close()

	targetAddr := tlsSrv.Listener.Addr().String()
	baseDialer := &net.Dialer{Timeout: 5 * time.Second}

	var mu sync.Mutex
	var blocked []string

	p, err := startAgentProxy(AgentProxyConfig{
		BindAddr:          "127.0.0.1:0",
		ServerAddr:        "https://api.gitslice.io",
		ExtraAllowedHosts: []string{"registry.npmjs.org", "*.github.com"},
		OnBlocked: func(host string) {
			mu.Lock()
			blocked = append(blocked, host)
			mu.Unlock()
		},
	}, &agentProxyTestOptions{
		lookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		},
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return baseDialer.DialContext(ctx, network, targetAddr)
		},
	})
	if err != nil {
		t.Fatalf("startAgentProxy: %v", err)
	}
	defer p.Close()

	proxyURL, _ := url.Parse("http://" + p.ListenAddr())
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	// Exact + wildcard allowed hosts succeed through CONNECT tunnel.
	for _, rawURL := range []string{
		"https://registry.npmjs.org/tarball",
		"https://objects.github.com/blob",
	} {
		resp, err := client.Get(rawURL)
		if err != nil {
			t.Fatalf("CONNECT GET %s failed: %v", rawURL, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "tls-tunneled-ok" {
			t.Fatalf("CONNECT GET %s = (%d, %q), want (200, tls-tunneled-ok)", rawURL, resp.StatusCode, string(body))
		}
	}

	// Disallowed host over CONNECT returns 403 and triggers OnBlocked.
	conn, err := net.DialTimeout("tcp", p.ListenAddr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	_, _ = io.WriteString(conn, "CONNECT exfil.example.com:443 HTTP/1.1\r\nHost: exfil.example.com:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("ReadResponse CONNECT: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("CONNECT disallowed status = %d, want 403", resp.StatusCode)
	}

	mu.Lock()
	gotBlocked := slices.Clone(blocked)
	mu.Unlock()
	if !slices.Contains(gotBlocked, "exfil.example.com") {
		t.Fatalf("OnBlocked missing exfil.example.com (got %v)", gotBlocked)
	}
}

func TestAgentProxy_SSRFProtection(t *testing.T) {
	blockedIPs := []struct {
		name string
		ips  []string
	}{
		{name: "loopback_v4", ips: []string{"127.0.0.1"}},
		{name: "loopback_v4_subnet", ips: []string{"127.42.1.9"}},
		{name: "rfc1918_10", ips: []string{"10.0.0.1"}},
		{name: "rfc1918_172", ips: []string{"172.16.0.5"}},
		{name: "rfc1918_192", ips: []string{"192.168.1.1"}},
		{name: "metadata_link_local", ips: []string{"169.254.169.254"}},
		{name: "unspecified_v4", ips: []string{"0.0.0.0"}},
		{name: "loopback_v6", ips: []string{"::1"}},
		{name: "ula_v6", ips: []string{"fc00::1"}},
		{name: "link_local_v6", ips: []string{"fe80::1"}},
		{name: "v4_mapped_v6_metadata", ips: []string{"::ffff:169.254.169.254"}},
		{name: "v4_mapped_v6_loopback", ips: []string{"::ffff:127.0.0.1"}},
		{name: "mixed_public_and_private", ips: []string{"93.184.216.34", "169.254.169.254"}},
	}

	for _, tc := range blockedIPs {
		t.Run(tc.name, func(t *testing.T) {
			dialed := false
			var blockedHosts []string
			var mu sync.Mutex

			resolved := make([]net.IPAddr, 0, len(tc.ips))
			for _, ipStr := range tc.ips {
				resolved = append(resolved, net.IPAddr{IP: net.ParseIP(ipStr)})
			}

			p, err := startAgentProxy(AgentProxyConfig{
				BindAddr:          "127.0.0.1:0",
				ExtraAllowedHosts: []string{"rebind.example.com", "169.254.169.254"},
				OnBlocked: func(host string) {
					mu.Lock()
					blockedHosts = append(blockedHosts, host)
					mu.Unlock()
				},
			}, &agentProxyTestOptions{
				lookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
					return resolved, nil
				},
				dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					dialed = true
					return nil, fmt.Errorf("unexpected dial to %s", addr)
				},
			})
			if err != nil {
				t.Fatalf("startAgentProxy: %v", err)
			}
			defer p.Close()

			// Test forward HTTP request -> 403
			proxyURL, _ := url.Parse("http://" + p.ListenAddr())
			client := &http.Client{
				Timeout:   5 * time.Second,
				Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
			}
			resp, err := client.Get("http://rebind.example.com/latest/meta-data/")
			if err != nil {
				t.Fatalf("forward HTTP GET failed: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("forward HTTP status = %d, want 403", resp.StatusCode)
			}

			// Test CONNECT tunnel -> 403
			conn, err := net.DialTimeout("tcp", p.ListenAddr(), 5*time.Second)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "CONNECT rebind.example.com:443 HTTP/1.1\r\nHost: rebind.example.com:443\r\n\r\n")
			cResp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
			if err != nil {
				t.Fatalf("ReadResponse CONNECT: %v", err)
			}
			cResp.Body.Close()
			if cResp.StatusCode != http.StatusForbidden {
				t.Errorf("CONNECT status = %d, want 403", cResp.StatusCode)
			}

			if dialed {
				t.Errorf("SSRF check failed: dialContext was invoked for %s", tc.name)
			}
			mu.Lock()
			gotBlocked := slices.Clone(blockedHosts)
			mu.Unlock()
			if !slices.Contains(gotBlocked, "rebind.example.com") {
				t.Errorf("expected OnBlocked to be called for SSRF block, got %v", gotBlocked)
			}
		})
	}
}

func TestAgentProxy_SSRFInsecureServerAddrException(t *testing.T) {
	localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "local-gitslice-ok")
	}))
	defer localServer.Close()

	t.Run("Insecure=false blocks loopback ServerAddr", func(t *testing.T) {
		p, err := StartAgentProxy(AgentProxyConfig{
			BindAddr:   "127.0.0.1:0",
			ServerAddr: localServer.URL,
			Insecure:   false,
		})
		if err != nil {
			t.Fatalf("StartAgentProxy: %v", err)
		}
		defer p.Close()

		proxyURL, _ := url.Parse("http://" + p.ListenAddr())
		client := &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		}
		resp, err := client.Get(localServer.URL + "/health")
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 when Insecure=false", resp.StatusCode)
		}
	})

	t.Run("Insecure=true allows ServerAddr loopback but still blocks metadata IP", func(t *testing.T) {
		p, err := StartAgentProxy(AgentProxyConfig{
			BindAddr:          "127.0.0.1:0",
			ServerAddr:        localServer.URL,
			Insecure:          true,
			ExtraAllowedHosts: []string{"169.254.169.254"},
		})
		if err != nil {
			t.Fatalf("StartAgentProxy: %v", err)
		}
		defer p.Close()

		proxyURL, _ := url.Parse("http://" + p.ListenAddr())
		client := &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		}

		// Local ServerAddr succeeds
		resp, err := client.Get(localServer.URL + "/health")
		if err != nil {
			t.Fatalf("GET localServer: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "local-gitslice-ok" {
			t.Fatalf("GET localServer = (%d, %q), want (200, local-gitslice-ok)", resp.StatusCode, string(body))
		}

		// Metadata IP is STILL blocked even with Insecure=true and being in ExtraAllowedHosts
		resp2, err := client.Get("http://169.254.169.254/latest/meta-data/")
		if err != nil {
			t.Fatalf("GET metadata: %v", err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("GET metadata status = %d, want 403", resp2.StatusCode)
		}
	})
}

func TestAgentProxy_CloseIdempotentAndCleansUpTunnels(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()

	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	baseDialer := &net.Dialer{Timeout: 5 * time.Second}
	p, err := startAgentProxy(AgentProxyConfig{
		BindAddr:          "127.0.0.1:0",
		ExtraAllowedHosts: []string{"echo.example.com"},
	}, &agentProxyTestOptions{
		lookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		},
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return baseDialer.DialContext(ctx, network, echoLn.Addr().String())
		},
	})
	if err != nil {
		t.Fatalf("startAgentProxy: %v", err)
	}

	conn, err := net.DialTimeout("tcp", p.ListenAddr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	// Send CONNECT + pipelined payload together to exercise buffered reader path.
	_, err = io.WriteString(conn, "CONNECT echo.example.com:443 HTTP/1.1\r\nHost: echo.example.com:443\r\n\r\nhello-tunnel")
	if err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}

	buf := make([]byte, len("hello-tunnel"))
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read echoed tunnel bytes: %v", err)
	}
	if string(buf) != "hello-tunnel" {
		t.Fatalf("echoed = %q, want hello-tunnel", string(buf))
	}

	if err := p.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

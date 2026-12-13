package runnerd

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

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

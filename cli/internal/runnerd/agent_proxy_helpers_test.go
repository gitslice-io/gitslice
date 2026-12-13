package runnerd

import (
	"net/http"
	"testing"
)

func TestExtractHostFromAddrAndNormalizeHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"https://API.Anthropic.com:443/v1/messages", "api.anthropic.com"},
		{"api.gitslice.io:443", "api.gitslice.io"},
		{"[::1]:8080", "::1"},
		{"[::ffff:127.0.0.1]:8080", "127.0.0.1"},
		{"Example.COM./foo/bar", "example.com"},
		{"   ", ""},
	}
	for _, tc := range cases {
		if got := extractHostFromAddr(tc.in); got != tc.want {
			t.Errorf("extractHostFromAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if got := normalizeHost(" [::FFFF:10.0.0.1] "); got != "10.0.0.1" {
		t.Errorf("normalizeHost IPv4-mapped IPv6 = %q, want 10.0.0.1", got)
	}
}

func TestStripHopByHopHeaders(t *testing.T) {
	h := http.Header{
		"Connection":          []string{"keep-alive, X-Custom-Hop"},
		"X-Custom-Hop":        []string{"drop-me"},
		"Proxy-Authorization": []string{"Basic secret"},
		"Keep-Alive":          []string{"timeout=5"},
		"X-Keep":              []string{"preserve"},
	}
	stripHopByHopHeaders(h)

	for _, dropped := range []string{"Connection", "X-Custom-Hop", "Proxy-Authorization", "Keep-Alive"} {
		if h.Get(dropped) != "" {
			t.Errorf("expected header %q to be stripped, still %q", dropped, h.Get(dropped))
		}
	}
	if got := h.Get("X-Keep"); got != "preserve" {
		t.Errorf("expected X-Keep=preserve, got %q", got)
	}
}

func TestIsValidPortAndExtractBearerToken(t *testing.T) {
	for _, valid := range []string{"1", "80", "443", "65535"} {
		if !isValidPort(valid) {
			t.Errorf("isValidPort(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "0", "-1", "65536", "abc"} {
		if isValidPort(invalid) {
			t.Errorf("isValidPort(%q) = true, want false", invalid)
		}
	}

	if tok, ok := extractBearerToken("bearer  tok-123 "); !ok || tok != "tok-123" {
		t.Errorf("extractBearerToken valid = (%q, %v), want (tok-123, true)", tok, ok)
	}
	for _, bad := range []string{"", "Basic abc", "Bearer ", "Bearer"} {
		if tok, ok := extractBearerToken(bad); ok || tok != "" {
			t.Errorf("extractBearerToken(%q) = (%q, %v), want ('', false)", bad, tok, ok)
		}
	}
}

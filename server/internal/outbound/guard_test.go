package outbound

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestValidateURL(t *testing.T) {
	for _, tc := range []struct {
		url          string
		allowPrivate bool
		ok           bool
	}{
		{"https://example.com/hook", false, true},
		{"https://example.com:8443/hook?token=x", false, true},
		{"http://example.com/hook", false, false},
		{"http://example.com/hook", true, true},
		{"ftp://example.com/hook", true, false},
		{"https://user:pass@example.com/hook", false, false},
		{"https://127.0.0.1/hook", false, false},
		{"https://127.0.0.1/hook", true, true},
		{"https://10.1.2.3/hook", false, false},
		{"https://169.254.169.254/computeMetadata", false, false},
		{"https://[::1]/hook", false, false},
		{"https://[::ffff:10.0.0.1]/hook", false, false},
		{"https://localhost/hook", false, false},
		{"https://metadata.google.internal/hook", false, false},
		{"https://100.64.0.1/hook", false, false},
		{"", false, false},
		{"not a url", false, false},
	} {
		_, err := ValidateURL(tc.url, tc.allowPrivate)
		if (err == nil) != tc.ok {
			t.Errorf("ValidateURL(%q, %v) error = %v, want ok=%v", tc.url, tc.allowPrivate, err, tc.ok)
		}
	}
}

func TestPublicAddress(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":           true,
		"2606:4700::1111":   true,
		"127.0.0.1":         false,
		"0.0.0.0":           false,
		"10.0.0.1":          false,
		"172.16.0.1":        false,
		"192.168.1.1":       false,
		"169.254.169.254":   false,
		"100.100.100.100":   false,
		"198.18.0.1":        false,
		"224.0.0.1":         false,
		"::1":               false,
		"fe80::1":           false,
		"fc00::1":           false,
		"::ffff:127.0.0.1":  false,
		"64:ff9b::a00:1":    false,
		"::10.0.0.1":        false, // ::/96 IPv4-compatible IPv6
		"64:ff9b:1::a00:1":  false, // 64:ff9b:1::/48 local NAT64
		"2002:0a00:0001::1": false, // 2002::/16 6to4
		"2001::1":           false, // 2001::/23 Teredo / IETF
		"2001:100::1":       false, // 2001::/23
		"100::1":            false, // 100::/64 discard-only
		"ff02::1":           false, // link-local multicast
		"ff05::1":           false, // site-local multicast
		"ff0e::1":           false, // global multicast
	} {
		if got := publicAddress(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddress(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestDialerRefusesPrivateAddresses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()
	_, err := NewClient(false).Get(server.URL)
	if !isBlocked(err) {
		t.Fatalf("GET %s error = %v, want the address refused", server.URL, err)
	}
	if _, err := NewClient(true).Get(server.URL); err != nil {
		t.Fatalf("GET with private targets allowed: %v", err)
	}
}

func TestSignAndVerify(t *testing.T) {
	body := []byte(`{"event":"ping"}`)
	// echo -n '{"event":"ping"}' | openssl dgst -sha256 -hmac secret
	want := "sha256=4f4bb3a54e99c4a20e243485229f9b08c66e09104ba6f79c23ce647242a4ce84"
	got := Sign("secret", body)
	if got != want {
		t.Fatalf("Sign = %q, want %q", got, want)
	}
	if !Verify("secret", body, got) {
		t.Fatal("Verify rejected its own signature")
	}
	if Verify("other", body, got) || Verify("secret", []byte(`{}`), got) {
		t.Fatal("Verify accepted a wrong secret or body")
	}
}

func TestPostSignedJSONAndRetryDelay(t *testing.T) {
	if got := RetryDelay(0); got != time.Minute {
		t.Fatalf("RetryDelay(0) = %v, want 1m", got)
	}
	if got := RetryDelay(1); got != time.Minute {
		t.Fatalf("RetryDelay(1) = %v, want 1m", got)
	}
	if got := RetryDelay(6); got != 12*time.Hour {
		t.Fatalf("RetryDelay(6) = %v, want 12h", got)
	}
	if got := RetryDelay(99); got != 12*time.Hour {
		t.Fatalf("RetryDelay(99) = %v, want 12h", got)
	}

	var gotSig, gotUA, gotCustom string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get(SignatureHeader)
		gotUA = r.Header.Get("User-Agent")
		gotCustom = r.Header.Get("X-Custom")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("accepted-response"))
	}))
	defer srv.Close()

	payload := []byte(`{"hello":"world"}`)
	res, err := PostSignedJSON(context.Background(), PostJSONRequest{
		Client:           NewClient(true),
		URL:              srv.URL,
		Body:             payload,
		UserAgent:        "TestAgent/1.0",
		Headers:          map[string]string{"X-Custom": "yes"},
		SignSecret:       "s3cr3t",
		MaxResponseBytes: 8,
	})
	if err != nil {
		t.Fatalf("PostSignedJSON: %v", err)
	}
	if res.StatusCode != http.StatusAccepted || string(res.Body) != "accepted" {
		t.Fatalf("res = %+v, want 202 and 8-byte bounded body", res)
	}
	if !Verify("s3cr3t", payload, gotSig) || gotUA != "TestAgent/1.0" || gotCustom != "yes" || string(gotBody) != string(payload) {
		t.Fatalf("headers/body mismatch: sig=%q ua=%q custom=%q body=%q", gotSig, gotUA, gotCustom, gotBody)
	}
}

func TestOutboundPolicyAllowlistAndMetadataProtection(t *testing.T) {
	policy := Policy{
		Allowlist: ParseAllowlist("git.corp.internal, *.ghe.corp.com, 10.20.0.0/16, 169.254.0.0/16, fd00:ec2::254/128"),
	}
	if err := ValidatePolicy(policy); err != nil {
		t.Fatalf("ValidatePolicy: %v", err)
	}
	if err := ValidatePolicy(Policy{Allowlist: []string{"bad*host.corp"}}); err == nil {
		t.Fatal("expected ValidatePolicy to reject mid-label wildcard")
	}

	// Explicit internal hosts & CIDRs pass HTTPS validation.
	for _, okURL := range []string{
		"https://git.corp.internal/org/repo.git",
		"https://east.ghe.corp.com/org/repo.git",
		"https://10.20.1.5/hook",
		"https://api.github.com/repos/a/b",
	} {
		if _, err := policy.ValidateURL(okURL); err != nil {
			t.Errorf("ValidateURL(%q) = %v, want nil", okURL, err)
		}
	}

	// Non-allowlisted internal hosts, HTTP without opt-in, and cloud metadata IPs are always refused.
	for _, badURL := range []string{
		"http://git.corp.internal/org/repo.git",
		"https://other.corp.internal/org/repo.git",
		"https://evil-ghe.corp.internal/org/repo.git",
		"https://10.30.1.5/hook",
		"https://169.254.169.254/latest/meta-data/",
		"https://[fe80::1]/meta",
		"https://[fd00:ec2::254]/latest/meta-data/",
	} {
		if _, err := policy.ValidateURL(badURL); err == nil {
			t.Errorf("ValidateURL(%q) succeeded, want error", badURL)
		}
	}
	if policy.HostAllowed("evil-ghe.corp.com") || policy.HostAllowed("ghe.corp.com") {
		t.Fatal("wildcard *.ghe.corp.com must not match evil-ghe.corp.com or bare ghe.corp.com")
	}
	if !policy.HostAllowed("east.ghe.corp.com") {
		t.Fatal("wildcard *.ghe.corp.com should match east.ghe.corp.com")
	}
	if policy.ipAllowed("evil-ghe.corp.com", netip.MustParseAddr("10.99.0.1")) {
		t.Fatal("non-allowlisted hostname resolving to private IP must be blocked")
	}
	if !policy.ipAllowed("east.ghe.corp.com", netip.MustParseAddr("10.99.0.1")) {
		t.Fatal("allowlisted hostname resolving to private IP should be permitted")
	}

	// AllowInsecureHTTP permits http:// only for allowlisted hosts, not public/unlisted hosts.
	httpPolicy := policy
	httpPolicy.AllowInsecureHTTP = true
	if _, err := httpPolicy.ValidateURL("http://git.corp.internal/org/repo.git"); err != nil {
		t.Fatalf("httpPolicy.ValidateURL(allowlisted http) = %v, want nil", err)
	}
	if _, err := httpPolicy.ValidateURL("http://example.com/hook"); err == nil {
		t.Fatal("httpPolicy.ValidateURL(non-allowlisted http) succeeded, want error")
	}

	// Even with a wildcard 0.0.0.0/0 allowlist, Resolve refuses cloud metadata IPs.
	broad := Policy{Allowlist: []string{"0.0.0.0/0", "::/0"}}
	for _, meta := range []string{"169.254.169.254", "fe80::1", "fd00:ec2::254", "0.0.0.0"} {
		if _, err := broad.Resolve(context.Background(), meta); err == nil {
			t.Errorf("broad.Resolve(%q) succeeded, want cloud metadata/link-local refused", meta)
		}
	}
	if ip, err := policy.Resolve(context.Background(), "10.20.5.9"); err != nil || ip.String() != "10.20.5.9" {
		t.Fatalf("policy.Resolve(10.20.5.9) = (%v, %v), want 10.20.5.9", ip, err)
	}

	// Client proxy setting respects UseProxy.
	if c := policy.NewClient(); c.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("expected Proxy == nil when UseProxy is false")
	}
	proxyPolicy := policy
	proxyPolicy.UseProxy = true
	if c := proxyPolicy.NewClient(); c.Transport.(*http.Transport).Proxy == nil {
		t.Fatal("expected Proxy != nil when UseProxy is true")
	}
}

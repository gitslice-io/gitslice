package cli

import (
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadRootCertPoolFromEnv(t *testing.T) {
	// No env vars set -> nil (preserves default platform verification).
	if pool := loadRootCertPoolFromEnv(func(string) string { return "" }); pool != nil {
		t.Fatalf("expected nil pool when no CA env vars are set")
	}

	// Start a local TLS server with a self-signed cert and export its PEM.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: srv.Certificate().Raw,
	})
	dir := t.TempDir()
	certFile := filepath.Join(dir, "proxy-ca.pem")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	// File-based env vars (SSL_CERT_FILE, GRPC_DEFAULT_SSL_ROOTS_FILE_PATH, CURL_CA_BUNDLE).
	for _, envKey := range []string{"SSL_CERT_FILE", "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH", "CURL_CA_BUNDLE"} {
		pool := loadRootCertPoolFromEnv(func(k string) string {
			if k == envKey {
				return certFile
			}
			return ""
		})
		if pool == nil {
			t.Fatalf("%s: expected non-nil cert pool", envKey)
		}
		client := &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
					RootCAs:    pool,
				},
			},
		}
		resp, err := client.Get(srv.URL)
		if err != nil {
			t.Fatalf("%s: TLS request failed with custom root CA: %v", envKey, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", envKey, resp.StatusCode)
		}
	}

	// Directory-based SSL_CERT_DIR.
	dirPool := loadRootCertPoolFromEnv(func(k string) string {
		if k == "SSL_CERT_DIR" {
			return dir
		}
		return ""
	})
	if dirPool == nil {
		t.Fatalf("SSL_CERT_DIR: expected non-nil cert pool")
	}

	// Invalid / unreadable file -> nil (falls back to default platform roots).
	badFile := filepath.Join(dir, "not-a-cert.pem")
	if err := os.WriteFile(badFile, []byte("not pem data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pool := loadRootCertPoolFromEnv(func(k string) string {
		if k == "SSL_CERT_FILE" {
			return badFile
		}
		return ""
	}); pool != nil {
		t.Fatalf("expected nil pool when SSL_CERT_FILE contains no valid PEM certs")
	}
}

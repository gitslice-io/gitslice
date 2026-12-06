package cli

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var configureDefaultHTTPTLSOnce sync.Once

// cliRootCertPool returns an x509.CertPool combining the platform system root
// pool with any PEM certificates specified via standard CA environment
// variables (SSL_CERT_FILE, GRPC_DEFAULT_SSL_ROOTS_FILE_PATH, CURL_CA_BUNDLE,
// SSL_CERT_DIR).
//
// Go's crypto/x509 honors SSL_CERT_FILE on Unix/Linux, but on macOS and Windows
// system verification uses the OS trust store and ignores SSL_CERT_FILE unless
// RootCAs is populated explicitly. Returning nil when none of those variables
// are set preserves Go's native platform verification untouched.
func cliRootCertPool() *x509.CertPool {
	return loadRootCertPoolFromEnv(os.Getenv)
}

func loadRootCertPoolFromEnv(getenv func(string) string) *x509.CertPool {
	fileVars := []string{
		"SSL_CERT_FILE",
		"GRPC_DEFAULT_SSL_ROOTS_FILE_PATH",
		"CURL_CA_BUNDLE",
	}
	var files []string
	seen := make(map[string]struct{})
	for _, key := range fileVars {
		p := strings.TrimSpace(getenv(key))
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		files = append(files, p)
	}
	certDir := strings.TrimSpace(getenv("SSL_CERT_DIR"))
	if len(files) == 0 && certDir == "" {
		return nil
	}

	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}

	added := false
	for _, p := range files {
		if data, readErr := os.ReadFile(p); readErr == nil && len(data) > 0 {
			if pool.AppendCertsFromPEM(data) {
				added = true
			}
		}
	}
	if certDir != "" {
		for _, dir := range filepath.SplitList(certDir) {
			dir = strings.TrimSpace(dir)
			if dir == "" {
				continue
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				ext := strings.ToLower(filepath.Ext(entry.Name()))
				if ext != ".pem" && ext != ".crt" && ext != ".cer" {
					continue
				}
				if data, fileErr := os.ReadFile(filepath.Join(dir, entry.Name())); fileErr == nil && len(data) > 0 {
					if pool.AppendCertsFromPEM(data) {
						added = true
					}
				}
			}
		}
	}
	if !added {
		return nil
	}
	return pool
}

// configureDefaultHTTPTransportTLS applies cliRootCertPool() to
// http.DefaultTransport so standard &http.Client{} and cloned transports
// (selfupdate, edgefetch, skill, doctor, agent) trust SSL_CERT_FILE on macOS
// and Windows as well as Linux.
func configureDefaultHTTPTransportTLS() {
	configureDefaultHTTPTLSOnce.Do(func() {
		pool := cliRootCertPool()
		if pool == nil {
			return
		}
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok || base == nil {
			return
		}
		cloned := base.Clone()
		if cloned.TLSClientConfig == nil {
			cloned.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			cloned.TLSClientConfig = cloned.TLSClientConfig.Clone()
		}
		cloned.TLSClientConfig.RootCAs = pool
		http.DefaultTransport = cloned
	})
}

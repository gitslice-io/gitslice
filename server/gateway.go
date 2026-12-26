package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"gitslice.io/gitslice/contracts/rpclimits"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/metrics"
)

var (
	openMetricsWarningOnce          sync.Once
	deprecatedMetricsQueryTokenOnce sync.Once
)

// NewHTTPHandler builds the gateway mux. gitHandler is mounted at /git/ (git
// smart-HTTP) when non-nil; pass nil to disable the git routes.
func NewHTTPHandler(api http.Handler, gitHandler http.Handler, allowedOrigin string, cfgs ...Config) http.Handler {
	var cfg Config
	configured := false
	if len(cfgs) > 0 {
		cfg = cfgs[0]
		configured = true
	}
	return newHTTPHandler(api, gitHandler, allowedOrigin, cfg, configured, newServerLimiters(cfg))
}

// ReadinessCheck reports whether the server is ready to accept traffic.
type ReadinessCheck func(context.Context) error

// httpHandlerOpts carries optional extra gateway mounts (readiness check, OIDC).
type httpHandlerOpts struct {
	readiness   ReadinessCheck
	oidcHandler http.Handler
}

func newHTTPHandler(
	api http.Handler,
	gitHandler http.Handler,
	allowedOrigin string,
	cfg Config,
	configured bool,
	limiters *serverLimiters,
	readiness ...ReadinessCheck,
) http.Handler {
	var opts httpHandlerOpts
	if len(readiness) > 0 {
		opts.readiness = readiness[0]
	}
	return newHTTPHandlerWithOpts(api, gitHandler, allowedOrigin, cfg, configured, limiters, opts)
}

func newHTTPHandlerWithOpts(
	api http.Handler,
	gitHandler http.Handler,
	allowedOrigin string,
	cfg Config,
	configured bool,
	limiters *serverLimiters,
	opts httpHandlerOpts,
) http.Handler {
	mux := http.NewServeMux()
	livenessHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("ok\n"))
		}
	})
	readyCheck := opts.readiness
	readinessHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if readyCheck != nil {
			if err := readyCheck(r.Context()); err != nil {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte("not ready\n"))
				}
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("ok\n"))
		}
	})
	mux.Handle("/healthz", livenessHandler)
	mux.Handle("/readyz", readinessHandler)

	metricsHandler := metrics.Handler()
	if token := strings.TrimSpace(cfg.Integrations.MetricsToken); token != "" {
		metricsHandler = withMetricsToken(metricsHandler, token)
	} else if configured {
		warnOpenMetricsEndpoint()
	}
	mux.Handle("/metrics", limiters.httpIPMiddleware()(metricsHandler))

	if gitHandler != nil {
		mux.Handle("/git/", gitHandler)
	}
	if opts.oidcHandler != nil {
		mux.Handle("/auth/oidc/", limiters.httpIPMiddleware()(opts.oidcHandler))
	}

	apiHandler := withMaxBody(api, rpclimits.MaxUnaryMessageBytes)
	mux.Handle("/", withCORS(apiHandler, allowedOrigin))
	return mux
}

func withMetricsToken(handler http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validMetricsToken(r, token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func validMetricsToken(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	candidate, _ := authctx.BearerToken(r.Header.Get("Authorization"))
	if candidate == "" {
		if q := r.URL.Query().Get("token"); q != "" {
			deprecatedMetricsQueryTokenOnce.Do(func() {
				slog.Warn("gitslice /metrics query-string ?token= authentication is deprecated; send Authorization: Bearer <token> instead")
			})
			candidate = q
		}
	}
	if candidate == "" {
		return false
	}
	candDigest := sha256.Sum256([]byte(candidate))
	tokDigest := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(candDigest[:], tokDigest[:]) == 1
}

func warnOpenMetricsEndpoint() {
	openMetricsWarningOnce.Do(func() {
		slog.Warn("gitslice /metrics endpoint is unauthenticated; set GITSLICE_METRICS_TOKEN to require access")
	})
}

// withMaxBody caps the HTTP API request body so the server cannot be forced to
// buffer an unbounded unary payload.
func withMaxBody(handler http.Handler, max int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, max)
		}
		handler.ServeHTTP(w, r)
	})
}

func withCORS(handler http.Handler, allowedOrigin string) http.Handler {
	if strings.TrimSpace(allowedOrigin) == "" {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := corsOrigin(allowedOrigin, r.Header.Get("Origin")); origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Connect-Accept-Encoding, Connect-Content-Encoding, Connect-Protocol-Version, Connect-Timeout, Connect-Timeout-Ms, Content-Type, MCP-Protocol-Version, X-Gitslice-Priority, X-Gitslice-Slice, X-User-Agent")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Expose-Headers", "Connect-Content-Encoding, Connect-Accept-Encoding, Grpc-Message, Grpc-Status, Grpc-Status-Details-Bin, Retry-After, X-Gitslice-Priority, X-Gitslice-QoS-Reason, X-Request-Id")
			w.Header().Set("Access-Control-Max-Age", "86400")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func corsOrigin(allowedOrigin, requestOrigin string) string {
	for _, origin := range strings.Split(allowedOrigin, ",") {
		origin = strings.TrimSpace(origin)
		if origin == "*" {
			return "*"
		}
		if origin != "" && requestOrigin == origin {
			return origin
		}
	}
	return ""
}

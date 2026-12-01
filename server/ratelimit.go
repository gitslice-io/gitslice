package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/metrics"
	"gitslice.io/gitslice/internal/ratelimit"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

const (
	rateLimitBucketTTL = 10 * time.Minute

	// agentSignupBucketTTL outlives the refill period so an idle IP's spent
	// bucket is not forgotten before it would have refilled anyway.
	agentSignupBucketTTL = 2 * time.Hour

	automationAuthFailRPS   = 0.2
	automationAuthFailBurst = 10
	automationAuthFailTTL   = 15 * time.Minute
)

var ratelimitRejectedTotal = metrics.NewCounter(
	"gitslice_ratelimit_rejected_total",
	"Requests rejected by in-process rate limiting.",
	"transport",
)

type trustedProxies struct {
	explicit bool
	prefixes []netip.Prefix
}

func parseTrustedProxies(entries []string) (trustedProxies, error) {
	if len(entries) == 0 {
		return trustedProxies{}, nil
	}
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				return trustedProxies{}, fmt.Errorf("invalid GITSLICE_TRUSTED_PROXIES CIDR %q: %w", entry, err)
			}
			addr := prefix.Addr().Unmap()
			bits := prefix.Bits()
			if prefix.Addr().Is6() && addr.Is4() {
				bits -= 96
				if bits < 0 {
					bits = 0
				}
			}
			prefixes = append(prefixes, netip.PrefixFrom(addr, bits).Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return trustedProxies{}, fmt.Errorf("invalid GITSLICE_TRUSTED_PROXIES IP %q: %w", entry, err)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	if len(prefixes) == 0 {
		return trustedProxies{}, nil
	}
	return trustedProxies{explicit: true, prefixes: prefixes}, nil
}

func (t trustedProxies) isTrusted(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return false
	}
	if t.explicit {
		for _, p := range t.prefixes {
			if p.Contains(addr) {
				return true
			}
		}
		return false
	}
	// Default: loopback, RFC1918/ULA private reverse proxies, and Cloud Run's
	// link-local Google Front End proxy (169.254.x.x / fe80::/10).
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

// serverLimiters holds the rate limiters shared across HTTP, Connect, Git, and
// gRPC transports so a single client cannot multiply its quota across ports or
// protocols.
type serverLimiters struct {
	proxies trustedProxies
	// ip limits Git HTTP requests per client IP (GITSLICE_RATELIMIT_HTTP_*).
	ip ratelimit.QuotaLimiter
	// grpcIP limits gRPC calls per client IP before authentication, so a flood
	// can't reach the subject resolver unchecked. It uses the per-subject rate:
	// behind Cloudflare the client IP is often a shared edge address, and gs
	// and CI daemons make many calls (lazy mounts, checkouts), which the much
	// lower Git HTTP limit would throttle for everyone behind that edge.
	grpcIP         ratelimit.QuotaLimiter
	subject        ratelimit.QuotaLimiter
	signup         ratelimit.QuotaLimiter
	automationFail ratelimit.QuotaLimiter
}

type limiterFactory func(prefix string, rps float64, burst int, ttl time.Duration) ratelimit.QuotaLimiter

func newServerLimiters(cfg Config) *serverLimiters {
	return newServerLimitersWithFactory(cfg, nil)
}

func newServerLimitersWithFactory(cfg Config, factory limiterFactory) *serverLimiters {
	proxies, err := parseTrustedProxies(cfg.RateLimit.TrustedProxyCIDRs)
	if err != nil {
		slog.Warn("ignoring invalid trusted proxy CIDRs in rate limiter; validate config before starting server", "error", err)
	}
	if cfg.RateLimit.Disabled {
		return &serverLimiters{proxies: proxies}
	}
	makeLimiter := func(prefix string, rps float64, burst int, ttl time.Duration) ratelimit.QuotaLimiter {
		if rps <= 0 {
			return nil
		}
		if factory != nil {
			return factory(prefix, rps, burst, ttl)
		}
		return ratelimit.New(rps, burst, ttl)
	}
	var signupLimiter ratelimit.QuotaLimiter
	if cfg.Auth.AgentSignupPerHour > 0 {
		signupLimiter = makeLimiter("signup", float64(cfg.Auth.AgentSignupPerHour)/3600, cfg.Auth.AgentSignupPerHour, agentSignupBucketTTL)
	}
	return &serverLimiters{
		proxies:        proxies,
		ip:             makeLimiter("http_ip", cfg.RateLimit.HTTPPerIPRPS, serverRateLimitBurst(cfg.RateLimit.HTTPPerIPBurst), rateLimitBucketTTL),
		grpcIP:         makeLimiter("grpc_ip", cfg.RateLimit.PerSubjectRPS, serverRateLimitBurst(cfg.RateLimit.PerSubjectBurst), rateLimitBucketTTL),
		subject:        makeLimiter("subject", cfg.RateLimit.PerSubjectRPS, serverRateLimitBurst(cfg.RateLimit.PerSubjectBurst), rateLimitBucketTTL),
		signup:         signupLimiter,
		automationFail: makeLimiter("automation_fail", automationAuthFailRPS, automationAuthFailBurst, automationAuthFailTTL),
	}
}

func (l *serverLimiters) httpIPMiddleware() func(http.Handler) http.Handler {
	if l == nil || l.ip == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions || r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
				next.ServeHTTP(w, r)
				return
			}
			if !l.ip.Allow("ip:" + httpClientIPWithProxies(r, l.proxies)) {
				ratelimitRejectedTotal.Inc(metrics.Labels{"transport": "http"})
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

type clientIPContextKey struct{}

func withClientIPKey(ctx context.Context, ipKey string) context.Context {
	return context.WithValue(ctx, clientIPContextKey{}, ipKey)
}

func clientIPKeyFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(clientIPContextKey{}).(string)
	return v, ok && v != ""
}

func newGRPCRateLimiter(cfg Config) *ratelimit.Limiter {
	if cfg.RateLimit.Disabled || cfg.RateLimit.PerSubjectRPS <= 0 {
		return nil
	}
	return ratelimit.New(cfg.RateLimit.PerSubjectRPS, serverRateLimitBurst(cfg.RateLimit.PerSubjectBurst), rateLimitBucketTTL)
}

func newAgentSignupLimiter(cfg Config) *ratelimit.Limiter {
	if cfg.RateLimit.Disabled || cfg.Auth.AgentSignupPerHour <= 0 {
		return nil
	}
	return ratelimit.New(float64(cfg.Auth.AgentSignupPerHour)/3600, cfg.Auth.AgentSignupPerHour, agentSignupBucketTTL)
}

func grpcPeerIPKey(ctx context.Context) string {
	return grpcPeerIPKeyWithProxies(ctx, trustedProxies{})
}

func grpcPeerIPKeyWithProxies(ctx context.Context, proxies trustedProxies) string {
	var peerHost, xff string
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		peerHost = hostFromAddr(p.Addr.String())
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		xff = strings.Join(md.Get("x-forwarded-for"), ",")
	}
	return "ip:" + clientIP(peerHost, xff, proxies)
}

func httpClientIP(r *http.Request) string {
	return httpClientIPWithProxies(r, trustedProxies{})
}

func httpClientIPWithProxies(r *http.Request, proxies trustedProxies) string {
	return clientIP(hostFromAddr(r.RemoteAddr), r.Header.Get("X-Forwarded-For"), proxies)
}

// clientIP resolves the rate-limit IP bucket for a peer host and optional
// X-Forwarded-For value, trusting forwarded hops only when the peer is trusted.
func clientIP(peerHost, xffHeader string, proxies trustedProxies) string {
	peerAddr, peerValid := parseNetIP(peerHost)
	if peerValid && proxies.isTrusted(peerAddr) {
		if fwdAddr, ok := rightmostForwardedIP(xffHeader); ok {
			return rateLimitIPBucket(fwdAddr)
		}
	}
	if peerValid {
		return rateLimitIPBucket(peerAddr)
	}
	if peerHost != "" {
		return peerHost
	}
	return "unknown"
}

// rateLimitIPBucket normalizes IPv4 to /32 and IPv6 to its /64 subnet prefix
// so a client with a standard /64 allocation shares one rate-limit bucket.
func rateLimitIPBucket(addr netip.Addr) string {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return "unknown"
	}
	if addr.Is6() {
		prefix, err := addr.Prefix(64)
		if err == nil {
			return prefix.Masked().String()
		}
	}
	return addr.String()
}

func parseNetIP(host string) (netip.Addr, bool) {
	host = strings.TrimSpace(host)
	if host == "" {
		return netip.Addr{}, false
	}
	if idx := strings.IndexByte(host, '%'); idx >= 0 {
		host = host[:idx]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func rightmostForwardedIP(forwarded string) (netip.Addr, bool) {
	hops := strings.Split(forwarded, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if hop == "" {
			continue
		}
		if addr, ok := parseNetIP(hop); ok {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func hostFromAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err == nil {
		return strings.TrimSpace(host)
	}
	return strings.TrimSpace(addr)
}

func serverRateLimitBurst(burst int) int {
	if burst <= 0 {
		return 1
	}
	return burst
}

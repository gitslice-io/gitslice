// Package outbound protects server-initiated HTTP requests and signs them.
package outbound

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Outbound URLs must not reach the server's own network: loopback, private
// ranges, link-local (which includes the cloud metadata server) and other
// non-public addresses are refused, both when a URL is saved and, after DNS
// resolution, when it is dialed (so a name that later resolves to an internal
// address is caught too).

const maxURLLength = 2048

// errBlockedAddress marks a request that went to a non-public address.
var errBlockedAddress = errors.New("the target address is not a public internet address")

// awsMetadataV6 is the AWS EC2 IPv6 Instance Metadata Service address.
var awsMetadataV6 = netip.MustParseAddr("fd00:ec2::254")

// SignatureHeader carries a SHA-256 HMAC signature of an outbound body.
const SignatureHeader = "X-Gitslice-Signature-256"

// Policy controls which outbound URLs and network addresses are permitted.
// By default only public HTTPS targets are allowed and cloud metadata /
// link-local addresses are always refused.
type Policy struct {
	// AllowPrivate permits http:// and any non-public address (dev/tests).
	AllowPrivate bool
	// Allowlist permits specific internal hosts ("git.corp.internal"),
	// wildcard suffixes ("*.corp.internal"), IPs, or CIDRs ("10.20.0.0/16")
	// while still refusing cloud metadata and link-local addresses.
	Allowlist []string
	// AllowInsecureHTTP permits http:// for explicitly allowlisted targets.
	AllowInsecureHTTP bool
	// UseProxy honors HTTP_PROXY/HTTPS_PROXY/NO_PROXY via http.ProxyFromEnvironment.
	UseProxy bool
}

// ParseAllowlist splits a comma-, semicolon-, or whitespace-separated list of
// outbound host/CIDR allowlist entries.
func ParseAllowlist(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	var out []string
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		entry := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(f), "."))
		if entry == "" {
			continue
		}
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	return out
}

// ValidatePolicy verifies that every Allowlist entry is a valid IP, CIDR,
// exact hostname, or "*.domain" wildcard.
func ValidatePolicy(p Policy) error {
	for _, raw := range p.Allowlist {
		entry := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
		if entry == "" {
			continue
		}
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue
		}
		if _, err := netip.ParseAddr(entry); err == nil {
			continue
		}
		host := entry
		if strings.HasPrefix(entry, "*.") {
			host = strings.TrimPrefix(entry, "*.")
			if host == "" || strings.Contains(host, "*") {
				return fmt.Errorf("invalid outbound allowlist wildcard %q", raw)
			}
		} else if strings.Contains(entry, "*") {
			return fmt.Errorf("invalid outbound allowlist pattern %q: wildcards must be \"*.domain\"", raw)
		}
		if strings.ContainsAny(host, "/:@? ") || strings.HasPrefix(host, ".") {
			return fmt.Errorf("invalid outbound allowlist host %q", raw)
		}
	}
	return nil
}

func isAlwaysBlockedAddress(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	u := ip.Unmap()
	if !u.IsValid() || u.IsLinkLocalUnicast() || u.IsLinkLocalMulticast() ||
		u.IsMulticast() || u.IsUnspecified() || u.IsInterfaceLocalMulticast() {
		return true
	}
	return u == awsMetadataV6
}

func (p Policy) matchesIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	u := ip.Unmap()
	for _, raw := range p.Allowlist {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			if prefix.Contains(ip) || prefix.Contains(u) {
				return true
			}
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			if addr.Unmap() == u {
				return true
			}
		}
	}
	return false
}

func (p Policy) matchesHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return p.matchesIP(ip)
	}
	for _, raw := range p.Allowlist {
		entry := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, "*.") {
			suffix := entry[1:] // ".corp.internal"
			if len(h) > len(suffix) && strings.HasSuffix(h, suffix) {
				return true
			}
			continue
		}
		if h == entry {
			return true
		}
	}
	return false
}

// HostAllowed reports whether host matches the explicit allowlist (or AllowPrivate).
func (p Policy) HostAllowed(host string) bool {
	return p.AllowPrivate || p.matchesHost(host)
}

func (p Policy) ipAllowed(host string, ip netip.Addr) bool {
	if p.AllowPrivate {
		return true
	}
	if isAlwaysBlockedAddress(ip) {
		return false
	}
	if publicAddress(ip) {
		return true
	}
	if p.matchesIP(ip) {
		return true
	}
	return p.matchesHost(host)
}

var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, cidr := range []string{
		"0.0.0.0/8",       // "this network"
		"100.64.0.0/10",   // carrier-grade NAT
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // documentation
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"240.0.0.0/4",     // reserved
		"::/96",           // deprecated IPv4-compatible IPv6
		"64:ff9b::/96",    // NAT64 well-known prefix
		"64:ff9b:1::/48",  // NAT64 local-use translation prefix
		"100::/64",        // discard-only prefix (RFC 6666)
		"2001::/23",       // IETF protocol assignments (includes Teredo 2001::/32)
		"2001:db8::/32",   // documentation
		"2002::/16",       // 6to4 relay / embedded IPv4
	} {
		out = append(out, netip.MustParsePrefix(cidr))
	}
	return out
}()

// publicAddress reports whether ip is an ordinary public unicast address.
func publicAddress(ip netip.Addr) bool {
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	unmapped := ip.Unmap()
	if unmapped != ip {
		if !unmapped.IsValid() || unmapped.IsLoopback() || unmapped.IsPrivate() || unmapped.IsLinkLocalUnicast() || unmapped.IsLinkLocalMulticast() ||
			unmapped.IsMulticast() || unmapped.IsUnspecified() || unmapped.IsInterfaceLocalMulticast() {
			return false
		}
		for _, prefix := range blockedPrefixes {
			if prefix.Contains(unmapped) {
				return false
			}
		}
	}
	return true
}

// ValidateURL checks an outbound URL. allowPrivate permits http and
// non-public hosts (tests and local development).
func ValidateURL(raw string, allowPrivate bool) (string, error) {
	return (Policy{AllowPrivate: allowPrivate}).ValidateURL(raw)
}

// ValidateURL checks an outbound URL against policy p.
func (p Policy) ValidateURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("a URL is required")
	}
	if len(raw) > maxURLLength {
		return "", fmt.Errorf("the URL is longer than %d characters", maxURLLength)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("not a URL: %v", err)
	}
	if u.User != nil {
		return "", errors.New("put credentials in the secret or the query, not in the URL's user part")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("the URL has no host")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && (p.AllowPrivate || (p.AllowInsecureHTTP && p.matchesHost(host))):
	default:
		return "", errors.New("the URL must start with https://")
	}
	if !p.AllowPrivate {
		if ip, err := netip.ParseAddr(host); err == nil {
			if !p.ipAllowed(host, ip) {
				return "", errBlockedAddress
			}
		} else if !p.matchesHost(host) {
			lower := strings.ToLower(strings.TrimSuffix(host, "."))
			if lower == "localhost" || strings.HasSuffix(lower, ".localhost") ||
				strings.HasSuffix(lower, ".internal") {
				return "", errBlockedAddress
			}
		}
	}
	u.Fragment = ""
	return u.String(), nil
}

// NewClient returns an HTTP client that only dials public addresses unless
// allowPrivate, follows no redirects, and has a 10 second request limit.
func NewClient(allowPrivate bool) *http.Client {
	return (Policy{AllowPrivate: allowPrivate}).NewClient()
}

// NewClient returns an HTTP client enforcing policy p on every dial.
func (p Policy) NewClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	dialContext := dialer.DialContext
	if !p.AllowPrivate {
		dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ip, err := p.Resolve(ctx, host)
			if err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		dialer.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || isAlwaysBlockedAddress(ip) {
				return errBlockedAddress
			}
			return nil
		}
	}
	var proxyFn func(*http.Request) (*url.URL, error)
	if p.UseProxy {
		proxyFn = http.ProxyFromEnvironment
	}
	transport := &http.Transport{
		Proxy:                 proxyFn,
		DialContext:           dialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
		// The caller's target answers directly; a redirect is a failure.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// isBlocked reports whether err came from refusing a non-public address.
func isBlocked(err error) bool {
	return errors.Is(err, errBlockedAddress)
}

// ResolvePublic resolves host and returns one of its addresses, refusing a
// host with any non-public address unless allowPrivate. Callers that cannot
// use NewClient's dialer (git, for Git mirrors) pin the connection to the
// returned address.
func ResolvePublic(ctx context.Context, host string, allowPrivate bool) (netip.Addr, error) {
	return (Policy{AllowPrivate: allowPrivate}).Resolve(ctx, host)
}

// Resolve resolves host and returns a validated IP address under policy p,
// refusing any address that violates p (and always refusing cloud metadata and
// link-local addresses unless AllowPrivate).
func (p Policy) Resolve(ctx context.Context, host string) (netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if !p.ipAllowed(host, ip) {
			return netip.Addr{}, errBlockedAddress
		}
		return ip.Unmap(), nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("resolve %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return netip.Addr{}, fmt.Errorf("resolve %s: no addresses", host)
	}
	for _, ip := range addrs {
		if !p.ipAllowed(host, ip) {
			return netip.Addr{}, errBlockedAddress
		}
	}
	return addrs[0].Unmap(), nil
}

// Sign returns the signature header value for body: "sha256=" and the hex
// HMAC-SHA256 of the body keyed by secret.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Verify reports whether signature (the header value) matches body.
func Verify(secret string, body []byte, signature string) bool {
	return hmac.Equal([]byte(Sign(secret, body)), []byte(strings.TrimSpace(signature)))
}

// DescribeSendError says why a request failed, and whether retrying cannot
// help because the target was refused.
func DescribeSendError(err error) (string, bool) {
	if isBlocked(err) {
		return errBlockedAddress.Error(), true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return "the endpoint did not answer within 10 seconds", false
		}
		return urlErr.Err.Error(), false
	}
	return err.Error(), false
}

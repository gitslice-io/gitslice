package runnerd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

var (
	errSSRFBlocked = errors.New("target IP blocked by SSRF protection")
	ipv4ZeroPrefix = netip.MustParsePrefix("0.0.0.0/8")
)

func (p *AgentProxy) dialSafeForward(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
	}
	normHost := normalizeHost(host)
	allowPrivate := p.allowPrivateForHost(normHost)

	addrs, err := p.resolveTargetIPs(ctx, normHost)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no IP addresses resolved for %q", normHost)
	}

	// Reject if ANY resolved IP falls into a private/loopback/link-local/unspecified range
	// (prevents DNS rebinding and multi-record bypasses).
	if !allowPrivate {
		for _, ip := range addrs {
			if isBlockedSSRFAddr(ip) {
				return nil, fmt.Errorf("%w: %s resolved to %s", errSSRFBlocked, normHost, ip.String())
			}
		}
	}

	var lastErr error
	for _, ip := range addrs {
		conn, dialErr := p.dialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func (p *AgentProxy) resolveTargetIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}, nil
	}
	ipAddrs, err := p.lookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(ipAddrs))
	for _, ipAddr := range ipAddrs {
		if addr, ok := netip.AddrFromSlice(ipAddr.IP); ok {
			out = append(out, addr.Unmap())
		}
	}
	return out, nil
}

func (p *AgentProxy) allowPrivateForHost(normHost string) bool {
	if p.allowPrivate {
		return true
	}
	return p.insecure && p.serverHost != "" && normHost == p.serverHost
}

func isBlockedSSRFAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is4() && ipv4ZeroPrefix.Contains(addr) {
		return true
	}
	return false
}

func (p *AgentProxy) addAllowedHost(raw string) {
	h := normalizeHost(raw)
	if h == "" {
		return
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		p.allowedExact[ip.Unmap().String()] = struct{}{}
		return
	}
	if strings.ContainsAny(h, " \t\r\n/:") {
		return
	}
	if strings.HasPrefix(h, "*.") {
		suffix := strings.TrimPrefix(h, "*.")
		if suffix == "" || strings.Contains(suffix, "*") || strings.HasPrefix(suffix, ".") || !strings.Contains(suffix, ".") || strings.Contains(suffix, "..") {
			return
		}
		for _, existing := range p.allowedWildcard {
			if existing == suffix {
				return
			}
		}
		p.allowedWildcard = append(p.allowedWildcard, suffix)
		return
	}
	if strings.Contains(h, "*") {
		return
	}
	p.allowedExact[h] = struct{}{}
}

func (p *AgentProxy) isHostAllowed(host string) bool {
	norm := normalizeHost(host)
	if norm == "" {
		return false
	}
	if _, ok := p.allowedExact[norm]; ok {
		return true
	}
	for _, suffix := range p.allowedWildcard {
		if len(norm) > len(suffix)+1 && strings.HasSuffix(norm, "."+suffix) {
			return true
		}
	}
	return false
}

func (p *AgentProxy) notifyBlocked(host string) {
	if p.onBlocked != nil {
		p.onBlocked(host)
	}
}

func extractHostFromAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			return normalizeHost(u.Hostname())
		}
	}
	if h, _, err := net.SplitHostPort(s); err == nil && h != "" {
		return normalizeHost(h)
	}
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	return normalizeHost(s)
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimSuffix(h, ".")
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.Unmap().String()
	}
	return h
}

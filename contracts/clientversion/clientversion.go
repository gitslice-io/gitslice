// Package clientversion defines the shared User-Agent format, version-policy
// response headers, and semver comparison helpers used by the Gitslice CLI and
// server to track client adoption and enforce minimum/warn CLI versions.
package clientversion

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

const (
	// Canonical low-cardinality client kind labels.
	KindCLI        = "cli"
	KindRunner     = "runner"
	KindMountd     = "mountd"
	KindWeb        = "web"
	KindLegacyGRPC = "legacy-grpc"
	KindOther      = "other"

	// Canonical low-cardinality non-semver version buckets.
	VersionDev     = "dev"
	VersionLegacy  = "legacy"
	VersionUnknown = "unknown"

	// gRPC / HTTP response headers emitted when a client triggers a server
	// CLI version deprecation warning or policy check.
	HeaderDeprecationNotice = "x-gs-deprecation-notice"
	HeaderMinCLIVersion     = "x-gs-min-cli-version"
	HeaderWarnCLIVersion    = "x-gs-warn-cli-version"
)

// Info describes the parsed client identity attached to an incoming request.
// All fields are normalized to low-cardinality values safe for Prometheus
// labels, structured logs, and analytics properties.
type Info struct {
	Client  string
	Version string
	OS      string
	Arch    string
}

// IsCLI reports whether this client is a Gitslice CLI/daemon binary subject to
// CLI version tracking and min/warn version gates (including pre-tracking
// legacy-grpc binaries that did not send a gitslice-* User-Agent).
func (i Info) IsCLI() bool {
	switch i.Client {
	case KindCLI, KindRunner, KindMountd, KindLegacyGRPC:
		return true
	default:
		return false
	}
}

type infoContextKey struct{}

// WithContext stores parsed client info on ctx.
func WithContext(ctx context.Context, info Info) context.Context {
	return context.WithValue(ctx, infoContextKey{}, info)
}

// FromContext extracts parsed client info from ctx.
func FromContext(ctx context.Context) (Info, bool) {
	if ctx == nil {
		return Info{}, false
	}
	info, ok := ctx.Value(infoContextKey{}).(Info)
	return info, ok
}

// FormatUserAgent builds the User-Agent prefix passed to grpc.WithUserAgent
// (gRPC-Go appends its own "grpc-go/..." token automatically).
func FormatUserAgent(kind, version, goos, goarch string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case KindCLI, KindRunner, KindMountd, KindWeb:
	default:
		k = KindCLI
	}
	ver := sanitizeToken(version)
	if ver == "" {
		ver = VersionDev
	}
	osTok := sanitizeOS(goos)
	archTok := sanitizeArch(goarch)
	if osTok != "" && archTok != "" {
		return fmt.Sprintf("gitslice-%s/%s (%s/%s)", k, ver, osTok, archTok)
	}
	return fmt.Sprintf("gitslice-%s/%s", k, ver)
}

// ParseUserAgent extracts a low-cardinality Info from a gRPC or HTTP User-Agent.
func ParseUserAgent(raw string) Info {
	ua := strings.TrimSpace(raw)
	if ua == "" {
		return Info{Client: KindOther, Version: VersionUnknown}
	}

	for _, prefix := range []struct {
		token string
		kind  string
	}{
		{"gitslice-cli/", KindCLI},
		{"gitslice-runner/", KindRunner},
		{"gitslice-mountd/", KindMountd},
		{"gitslice-web/", KindWeb},
	} {
		idx := strings.Index(strings.ToLower(ua), prefix.token)
		if idx < 0 {
			continue
		}
		rest := ua[idx+len(prefix.token):]
		verToken := rest
		if sp := strings.IndexAny(rest, " \t;"); sp >= 0 {
			verToken = rest[:sp]
			rest = strings.TrimSpace(rest[sp:])
		} else {
			rest = ""
		}
		goos, goarch := parsePlatform(rest)
		return Info{
			Client:  prefix.kind,
			Version: NormalizeVersionBucket(verToken),
			OS:      goos,
			Arch:    goarch,
		}
	}

	lower := strings.ToLower(ua)
	if strings.Contains(lower, "grpc-go/") {
		return Info{Client: KindLegacyGRPC, Version: VersionLegacy}
	}
	if strings.Contains(lower, "mozilla/") || strings.Contains(lower, "connect-es") {
		return Info{Client: KindWeb, Version: VersionUnknown}
	}
	return Info{Client: KindOther, Version: VersionUnknown}
}

// NormalizeVersionBucket converts a raw client version token into a bounded
// label value: canonical semver ("v0.4.52" or "v0.4.52-rc.1"), "dev", or
// "unknown".
func NormalizeVersionBucket(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return VersionUnknown
	}
	lower := strings.ToLower(v)
	if lower == "dev" || lower == "(devel)" || lower == "devel" || strings.Contains(lower, "dirty") {
		return VersionDev
	}
	if norm, ok := NormalizeSemver(v); ok {
		return norm
	}
	return VersionUnknown
}

type parsedSemver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(raw string) (parsedSemver, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > 48 {
		return parsedSemver{}, false
	}
	// Strip optional build metadata (+...).
	if plus := strings.IndexByte(v, '+'); plus >= 0 {
		v = v[:plus]
	}
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	if v == "" {
		return parsedSemver{}, false
	}
	var pre string
	if dash := strings.IndexByte(v, '-'); dash >= 0 {
		pre = v[dash+1:]
		v = v[:dash]
		if pre == "" || !isValidPrerelease(pre) {
			return parsedSemver{}, false
		}
		// Reject Go pseudo-versions or dirty suffixes as dev builds rather than releases.
		if strings.Contains(strings.ToLower(pre), "dirty") {
			return parsedSemver{}, false
		}
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return parsedSemver{}, false
	}
	major, err1 := parseNonNegInt(parts[0])
	minor, err2 := parseNonNegInt(parts[1])
	patch, err3 := parseNonNegInt(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return parsedSemver{}, false
	}
	return parsedSemver{major: major, minor: minor, patch: patch, pre: pre}, true
}

// NormalizeSemver validates raw as a vMAJOR.MINOR.PATCH[-prerelease] string and
// returns its canonical "v..." form.
func NormalizeSemver(raw string) (string, bool) {
	p, ok := parseSemver(raw)
	if !ok {
		return "", false
	}
	if p.pre != "" {
		return fmt.Sprintf("v%d.%d.%d-%s", p.major, p.minor, p.patch, p.pre), true
	}
	return fmt.Sprintf("v%d.%d.%d", p.major, p.minor, p.patch), true
}

// CompareSemver compares two semver strings, returning -1 if a < b, 0 if a == b,
// +1 if a > b, and ok=false if either input is not valid semver.
func CompareSemver(a, b string) (int, bool) {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	if !okA || !okB {
		return 0, false
	}
	if pa.major != pb.major {
		return cmpInt(pa.major, pb.major), true
	}
	if pa.minor != pb.minor {
		return cmpInt(pa.minor, pb.minor), true
	}
	if pa.patch != pb.patch {
		return cmpInt(pa.patch, pb.patch), true
	}
	if pa.pre == pb.pre {
		return 0, true
	}
	// Release > prerelease.
	if pa.pre == "" {
		return 1, true
	}
	if pb.pre == "" {
		return -1, true
	}
	return comparePrerelease(pa.pre, pb.pre), true
}

func comparePrerelease(a, b string) int {
	ap := strings.Split(a, ".")
	bp := strings.Split(b, ".")
	n := len(ap)
	if len(bp) < n {
		n = len(bp)
	}
	for i := 0; i < n; i++ {
		if ap[i] == bp[i] {
			continue
		}
		ai, errA := parseNonNegInt(ap[i])
		bi, errB := parseNonNegInt(bp[i])
		switch {
		case errA == nil && errB == nil:
			return cmpInt(ai, bi)
		case errA == nil:
			return -1
		case errB == nil:
			return 1
		case ap[i] < bp[i]:
			return -1
		default:
			return 1
		}
	}
	return cmpInt(len(ap), len(bp))
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func parseNonNegInt(s string) (int, error) {
	if s == "" || len(s) > 9 {
		return 0, strconv.ErrSyntax
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, strconv.ErrSyntax
		}
	}
	return strconv.Atoi(s)
}

func isValidPrerelease(s string) bool {
	if len(s) > 24 {
		return false
	}
	for _, seg := range strings.Split(s, ".") {
		if seg == "" {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func parsePlatform(rest string) (string, string) {
	if !strings.HasPrefix(rest, "(") {
		return "", ""
	}
	end := strings.IndexByte(rest, ')')
	if end <= 1 {
		return "", ""
	}
	inner := rest[1:end]
	goos, goarch, ok := strings.Cut(inner, "/")
	if !ok {
		return "", ""
	}
	return sanitizeOS(goos), sanitizeArch(goarch)
}

func sanitizeOS(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "linux", "darwin", "windows", "freebsd":
		return strings.ToLower(strings.TrimSpace(raw))
	case "":
		return ""
	default:
		return "other"
	}
}

func sanitizeArch(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "amd64", "arm64", "386", "arm":
		return strings.ToLower(strings.TrimSpace(raw))
	case "":
		return ""
	default:
		return "other"
	}
}

func sanitizeToken(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(v))
	for i := 0; i < len(v) && b.Len() < 48; i++ {
		c := v[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' || c == '+' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

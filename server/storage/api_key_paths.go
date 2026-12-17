package storage

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/core/paths"
)

const (
	// MaxAPIKeyWritePaths caps the number of write-path globs stored on a single key.
	MaxAPIKeyWritePaths = 64
	// MaxAPIKeyWritePathLength caps the length of a single write-path glob pattern.
	MaxAPIKeyWritePathLength = 512
	// maxBraceExpansions bounds single-segment brace expansion during subset checks.
	maxBraceExpansions = 32
)

// NormalizeAPIKeyWritePath validates and canonicalizes one API key write-path
// glob pattern. Patterns must be canonical slash-separated depot path globs
// starting with '//' (or '/'), without backslashes, control characters,
// negation ('!'), or '.' / '..' traversal segments. A trailing '/' is
// normalized to '/**'. Returned globs use internal single-slash '/account/...'.
func NormalizeAPIKeyWritePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: write_path cannot be empty", ErrInvalid)
	}
	if !utf8.ValidString(trimmed) {
		return "", fmt.Errorf("%w: write_path must be valid UTF-8", ErrInvalid)
	}
	if utf8.RuneCountInString(trimmed) > MaxAPIKeyWritePathLength {
		return "", fmt.Errorf("%w: write_path must be %d characters or fewer", ErrInvalid, MaxAPIKeyWritePathLength)
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: write_path must not contain control characters", ErrInvalid)
		}
	}
	if strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("%w: write_path cannot contain backslashes", ErrInvalid)
	}
	if strings.HasPrefix(trimmed, "!") {
		return "", fmt.Errorf("%w: write_path negation ('!') is not supported", ErrInvalid)
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("%w: write_path %q must start with '//' (or '/')", ErrInvalid, trimmed)
	}

	hasTrailingSlash := strings.HasSuffix(trimmed, "/")
	for strings.Contains(trimmed, "//") {
		trimmed = strings.ReplaceAll(trimmed, "//", "/")
	}
	trimmed = strings.TrimRight(trimmed, "/")
	if trimmed == "" {
		return "", fmt.Errorf("%w: write_path cannot target root '//' (or '/')", ErrInvalid)
	}

	segments := strings.Split(trimmed[1:], "/")
	for _, seg := range segments {
		if seg == "" {
			return "", fmt.Errorf("%w: write_path %q contains empty path segment", ErrInvalid, raw)
		}
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: write_path %q cannot contain '.' or '..' traversal segments", ErrInvalid, raw)
		}
	}

	if hasTrailingSlash && segments[len(segments)-1] != "**" {
		trimmed += "/**"
	}
	if !doublestar.ValidatePattern(trimmed) {
		return "", fmt.Errorf("%w: invalid glob syntax in write_path %q", ErrInvalid, raw)
	}
	return trimmed, nil
}

// NormalizeAPIKeyWritePaths validates, normalizes, and deduplicates write-path
// globs, preserving first-seen order.
func NormalizeAPIKeyWritePaths(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > MaxAPIKeyWritePaths {
		return nil, fmt.Errorf("%w: at most %d write_paths are allowed", ErrInvalid, MaxAPIKeyWritePaths)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		norm, err := NormalizeAPIKeyWritePath(entry)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}

// MatchesAPIKeyWritePaths reports whether repoPath is permitted by globs.
// An empty glob list means unrestricted. Non-empty globs fail closed: repoPath
// must canonicalize cleanly and match at least one glob via doublestar.
func MatchesAPIKeyWritePaths(globs []string, repoPath string) bool {
	if len(globs) == 0 {
		return true
	}
	canonical, err := paths.Canonical(repoPath)
	if err != nil {
		return false
	}
	for _, glob := range globs {
		if glob == "" {
			continue
		}
		matched, err := doublestar.Match(glob, canonical)
		if err == nil && matched {
			return true
		}
	}
	return false
}

// WritePathGlobSubsetOfAny reports whether every path matched by childGlob is
// guaranteed to be matched by at least one glob in parentGlobs. This check is
// fail-closed (conservative): ambiguous or non-provably-contained globs return false.
func WritePathGlobSubsetOfAny(childGlob string, parentGlobs []string) bool {
	if len(parentGlobs) == 0 {
		return true
	}
	for _, parent := range parentGlobs {
		if writePathGlobSubset(childGlob, parent) {
			return true
		}
	}
	return false
}

func writePathGlobSubset(childGlob, parentGlob string) bool {
	if childGlob == "" || parentGlob == "" {
		return false
	}
	if childGlob == parentGlob {
		return true
	}
	if !strings.HasPrefix(childGlob, "/") || !strings.HasPrefix(parentGlob, "/") {
		return false
	}
	// If child has no glob metacharacters, it matches only itself as a literal path.
	if !hasGlobMeta(childGlob) {
		matched, err := doublestar.Match(parentGlob, childGlob)
		return err == nil && matched
	}
	childSegs := strings.Split(strings.TrimPrefix(childGlob, "/"), "/")
	parentSegs := strings.Split(strings.TrimPrefix(parentGlob, "/"), "/")
	return segListSubset(childSegs, parentSegs)
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[{\\")
}

func segListSubset(childSegs, parentSegs []string) bool {
	type key struct{ c, p int }
	memo := make(map[key]bool)
	var dp func(ci, pi int) bool
	dp = func(ci, pi int) bool {
		if ci == len(childSegs) && pi == len(parentSegs) {
			return true
		}
		if pi == len(parentSegs) {
			return false
		}
		k := key{ci, pi}
		if res, ok := memo[k]; ok {
			return res
		}
		var res bool
		pSeg := parentSegs[pi]
		if pSeg == "**" {
			switch {
			case pi == len(parentSegs)-1:
				// Trailing '**' covers any 0 or more remaining child segments.
				res = true
			case ci == len(childSegs):
				// Parent '**' matches 0 segments.
				res = dp(ci, pi+1)
			case childSegs[ci] == "**":
				// Child '**' can expand to 0..N arbitrary segments, so parent '**'
				// must align with it and the remaining suffixes must match.
				res = dp(ci+1, pi+1)
			default:
				// Parent '**' matches either 0 segments or consumes this single child segment.
				res = dp(ci, pi+1) || dp(ci+1, pi)
			}
		} else if ci < len(childSegs) {
			cSeg := childSegs[ci]
			if cSeg != "**" && segSubset(cSeg, pSeg) {
				res = dp(ci+1, pi+1)
			}
		}
		memo[k] = res
		return res
	}
	return dp(0, 0)
}

func segSubset(childSeg, parentSeg string) bool {
	if childSeg == parentSeg {
		return true
	}
	if parentSeg == "*" {
		return true
	}
	// If child segment contains brace alternation, every expanded branch must be a subset.
	if strings.Contains(childSeg, "{") {
		expanded, ok := expandSimpleBraces(childSeg, maxBraceExpansions)
		if !ok {
			return false
		}
		for _, alt := range expanded {
			if !segSubset(alt, parentSeg) {
				return false
			}
		}
		return len(expanded) > 0
	}
	// If child segment is a literal (no glob metacharacters), doublestar match is exact.
	if !hasGlobMeta(childSeg) {
		matched, err := doublestar.Match(parentSeg, childSeg)
		return err == nil && matched
	}
	// If parent segment is a single-wildcard prefix*suffix pattern (no other metacharacters),
	// childSeg is a subset iff every string matched by childSeg starts with prefix and ends
	// with suffix without overlapping them.
	if !strings.ContainsAny(parentSeg, "?[{\\") && strings.Count(parentSeg, "*") == 1 {
		prefix, suffix, _ := strings.Cut(parentSeg, "*")
		if !strings.ContainsAny(childSeg, "?[{\\") &&
			strings.HasPrefix(childSeg, prefix) &&
			strings.HasSuffix(childSeg, suffix) &&
			len(childSeg) >= len(prefix)+len(suffix) {
			return true
		}
	}
	return false
}

// expandSimpleBraces expands non-nested {a,b} brace expressions up to limit results.
func expandSimpleBraces(seg string, limit int) ([]string, bool) {
	openIdx := strings.IndexByte(seg, '{')
	if openIdx < 0 {
		return []string{seg}, true
	}
	closeIdx := strings.IndexByte(seg[openIdx+1:], '}')
	if closeIdx < 0 {
		return nil, false
	}
	closeIdx += openIdx + 1
	inner := seg[openIdx+1 : closeIdx]
	if strings.ContainsAny(inner, "{}") {
		return nil, false
	}
	prefix := seg[:openIdx]
	rest := seg[closeIdx+1:]
	parts := strings.Split(inner, ",")
	if len(parts) == 0 {
		return nil, false
	}
	var out []string
	for _, part := range parts {
		sub, ok := expandSimpleBraces(prefix+part+rest, limit-len(out))
		if !ok {
			return nil, false
		}
		out = append(out, sub...)
		if len(out) > limit {
			return nil, false
		}
	}
	return out, true
}

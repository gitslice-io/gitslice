package model

import (
	"fmt"
	"path"
	"strings"

	"gitslice.io/gitslice/core/paths"
)

// IsDepotPath reports whether raw explicitly uses canonical depot path syntax
// ("//account/path" or "//").
func IsDepotPath(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "//")
}

// FormatDepotPath formats an internal canonical repository path ("/account/path"
// or "/") as a user-facing depot path ("//account/path" or "//"). Empty input
// returns "".
func FormatDepotPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	cleaned := path.Clean("/" + strings.TrimLeft(p, "/"))
	if cleaned == "/" {
		return "//"
	}
	return "/" + cleaned
}

// FormatDepotPaths formats a slice of internal canonical repository paths as
// user-facing depot paths ("//account/path").
func FormatDepotPaths(ps []string) []string {
	if len(ps) == 0 {
		return nil
	}
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, FormatDepotPath(p))
	}
	return out
}

// FormatDepotGlob formats an internal canonical glob ("/acme/app/**") as a
// user-facing depot glob ("//acme/app/**") while preserving glob wildcards.
func FormatDepotGlob(glob string) string {
	glob = strings.TrimSpace(glob)
	if glob == "" {
		return ""
	}
	trimmed := strings.TrimLeft(glob, "/")
	if trimmed == "" {
		return "//"
	}
	return "//" + trimmed
}

// NormalizeDepotPath validates a user-supplied depot path ("//account/path" or
// legacy "/account/path") and returns its internal canonical single-slash path
// ("/account/path") for storage, Merkle trees, and RPC wire payloads.
func NormalizeDepotPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: depot path is required", ErrInvalid)
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("%w: depot path %q must start with '//' (or '/')", ErrInvalid, raw)
	}
	if hasDotDotSegment(trimmed) {
		return "", fmt.Errorf("%w: depot path %q must not contain '..'", ErrInvalid, raw)
	}
	cleaned, err := paths.Canonical(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if cleaned == "" || cleaned == "/" {
		return "", fmt.Errorf("%w: depot path %q cannot be root", ErrInvalid, raw)
	}
	return cleaned, nil
}

// NormalizeDepotPrefix validates a user-supplied depot folder prefix
// ("//account", "//account/dir", or legacy "/account/dir") and returns its
// internal canonical single-slash prefix ("/account/dir").
func NormalizeDepotPrefix(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: depot prefix is required", ErrInvalid)
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("%w: depot prefix %q must start with '//' (or '/')", ErrInvalid, raw)
	}
	if hasDotDotSegment(trimmed) {
		return "", fmt.Errorf("%w: depot prefix %q must not contain '..'", ErrInvalid, raw)
	}
	cleaned, err := paths.CanonicalPrefix(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if cleaned == "" || cleaned == "/" {
		return "", fmt.Errorf("%w: depot prefix %q cannot be root", ErrInvalid, raw)
	}
	return cleaned, nil
}

func hasDotDotSegment(raw string) bool {
	for _, seg := range strings.Split(strings.TrimLeft(raw, "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

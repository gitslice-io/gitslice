package storage

import (
	"net/url"
	"strings"
)

// NormalizeGitImportSource canonicalizes a Git import source string so URL
// formatting differences (scheme/host casing, default ports, trailing slashes,
// and optional ".git" suffix on remote URLs) map to a single stable key.
//
// Local filesystem paths and file:// URLs preserve their ".git" suffix (e.g.
// local bare repositories like "/tmp/repo.git") while trimming trailing slashes.
func NormalizeGitImportSource(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	// Bare local filesystem paths: trim trailing slashes, preserve ".git".
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "./") || strings.HasPrefix(trimmed, "../") {
		if trimmed == "/" {
			return "/"
		}
		out := strings.TrimRight(trimmed, "/")
		if out == "" {
			return "/"
		}
		return out
	}

	// file:// URLs: lowercase scheme, trim trailing slashes, preserve ".git".
	if len(trimmed) >= len("file://") && strings.EqualFold(trimmed[:len("file://")], "file://") {
		parsed, err := url.Parse(trimmed)
		if err == nil {
			parsed.Scheme = "file"
			if parsed.Host != "" {
				parsed.Host = strings.ToLower(parsed.Host)
			}
			if parsed.Path != "/" {
				p := strings.TrimRight(parsed.Path, "/")
				if p == "" && parsed.Path != "" {
					p = "/"
				}
				parsed.Path = p
				parsed.RawPath = ""
			}
			return parsed.String()
		}
	}

	// Standard remote URLs (https://, http://, ssh://, git://, etc.).
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err == nil && parsed.Scheme != "" && parsed.Host != "" {
			scheme := strings.ToLower(parsed.Scheme)
			parsed.Scheme = scheme

			host := strings.ToLower(parsed.Hostname())
			port := parsed.Port()
			if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
				port = ""
			}
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
			if port != "" {
				parsed.Host = host + ":" + port
			} else {
				parsed.Host = host
			}

			parsed.Path = trimGitURLPathSuffix(parsed.Path)
			parsed.RawPath = ""
			return parsed.String()
		}
	}

	// SCP-style Git URLs (e.g. git@github.com:org/repo.git).
	if atIdx := strings.IndexByte(trimmed, '@'); atIdx > 0 {
		if colonIdx := strings.IndexByte(trimmed[atIdx+1:], ':'); colonIdx > 0 {
			colonIdx += atIdx + 1
			if !strings.Contains(trimmed[:colonIdx], "/") {
				userPart := trimmed[:atIdx+1]
				hostPart := strings.ToLower(trimmed[atIdx+1 : colonIdx])
				pathPart := trimGitURLPathSuffix(trimmed[colonIdx+1:])
				return userPart + hostPart + ":" + pathPart
			}
		}
	}

	return trimGitURLPathSuffix(trimmed)
}

func trimGitURLPathSuffix(p string) string {
	p = strings.TrimRight(p, "/")
	if len(p) > 4 && strings.EqualFold(p[len(p)-4:], ".git") && !strings.HasSuffix(p[:len(p)-4], "/") {
		p = p[:len(p)-4]
		p = strings.TrimRight(p, "/")
	}
	return p
}

// GitImportSourcesMatch reports whether two non-empty Git import source strings
// refer to the same repository after URL normalization.
func GitImportSourcesMatch(a, b string) bool {
	na := NormalizeGitImportSource(a)
	nb := NormalizeGitImportSource(b)
	return na != "" && na == nb
}

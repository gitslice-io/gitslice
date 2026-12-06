package gitmirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/server/internal/outbound"
)

// MaxSubmoduleDepth bounds recursive submodule nesting to prevent runaway loops.
const MaxSubmoduleDepth = 4

// Gitlink represents a 160000 commit submodule entry in a Git tree.
type Gitlink struct {
	Path      string
	CommitSHA string
}

// ParseGitlinks extracts all 160000 submodule commit entries from NUL-delimited
// `git ls-tree -r -z --full-tree` output.
func ParseGitlinks(raw []byte) []Gitlink {
	var out []Gitlink
	for _, record := range bytes.Split(raw, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		meta, gitPath, ok := bytes.Cut(record, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) < 3 || fields[0] != "160000" || fields[1] != "commit" {
			continue
		}
		p := strings.Trim(string(gitPath), "/")
		if p == "" || fields[2] == "" {
			continue
		}
		out = append(out, Gitlink{
			Path:      p,
			CommitSHA: fields[2],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// ParseGitmodules parses .gitmodules and returns a map of normalized submodule
// path -> raw remote URL.
func ParseGitmodules(data []byte) map[string]string {
	type entry struct {
		path string
		url  string
	}
	var current *entry
	var entries []*entry
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			header := strings.TrimSpace(line[1 : len(line)-1])
			if strings.HasPrefix(strings.ToLower(header), "submodule ") {
				current = &entry{}
				entries = append(entries, current)
			} else {
				current = nil
			}
			continue
		}
		if current == nil {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		val := strings.Trim(strings.TrimSpace(v), `"`)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "path":
			current.path = strings.Trim(strings.ReplaceAll(val, "\\", "/"), "/")
		case "url":
			current.url = val
		}
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.path != "" && e.url != "" {
			out[e.path] = e.url
		}
	}
	return out
}

// ResolveSubmoduleURL resolves a submodule URL from .gitmodules against the
// parent repository's remote URL, converting SCP-style SSH URLs (git@host:org/repo)
// to HTTPS and validating the result against policy.
func ResolveSubmoduleURL(parentRemote, rawURL string, policy outbound.Policy) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", fmt.Errorf("submodule url is empty")
	}

	// Relative submodule URLs ("../lib.git", "./vendor/sub.git").
	if strings.HasPrefix(rawURL, "./") || strings.HasPrefix(rawURL, "../") {
		if policy.AllowPrivate && filepath.IsAbs(parentRemote) {
			resolved := filepath.Clean(filepath.Join(parentRemote, filepath.FromSlash(rawURL)))
			return resolved, nil
		}
		base, err := url.Parse(strings.TrimRight(parentRemote, "/"))
		if err != nil || (base.Scheme != "https" && base.Scheme != "http") {
			return "", fmt.Errorf("cannot resolve relative submodule URL %q against %q", rawURL, parentRemote)
		}
		base.Path = path.Clean(path.Join(base.Path, rawURL))
		return policy.ValidateURL(base.String())
	}

	// SCP-style SSH URL (e.g. git@github.com:org/repo.git) -> https://host/path.
	if !strings.Contains(rawURL, "://") && !filepath.IsAbs(rawURL) {
		if at := strings.IndexByte(rawURL, '@'); at >= 0 {
			rest := rawURL[at+1:]
			if host, repoPath, ok := strings.Cut(rest, ":"); ok && host != "" && repoPath != "" {
				converted := "https://" + host + "/" + strings.TrimPrefix(repoPath, "/")
				return policy.ValidateURL(converted)
			}
		}
	}

	// Local filesystem path (only when AllowPrivate / tests).
	if policy.AllowPrivate && filepath.IsAbs(rawURL) {
		return filepath.Clean(rawURL), nil
	}

	// Standard ssh://git@host/org/repo.git -> https://host/org/repo.git.
	if u, err := url.Parse(rawURL); err == nil && u.Scheme == "ssh" && u.Host != "" {
		converted := "https://" + u.Host + "/" + strings.TrimPrefix(u.Path, "/")
		return policy.ValidateURL(converted)
	}

	return policy.ValidateURL(rawURL)
}

// SubmoduleTarget builds a hardened Target for fetching a submodule repository,
// forwarding the parent mirror's credentials ONLY when the submodule lives on
// the same host (or local filesystem when AllowPrivate).
func SubmoduleTarget(ctx context.Context, parent Target, subURL string, policy outbound.Policy) (Target, error) {
	if parent.AllowLocal {
		policy.AllowPrivate = true
	}
	target := Target{
		URL:        subURL,
		AllowLocal: policy.AllowPrivate,
	}
	if sameCredentialOrigin(parent.URL, subURL, policy.AllowPrivate) {
		target.Username = parent.Username
		target.Token = parent.Token
	}
	if u, err := url.Parse(subURL); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
		ip, err := policy.Resolve(ctx, u.Hostname())
		if err != nil {
			return Target{}, fmt.Errorf("submodule host %s: %w", u.Hostname(), err)
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		addr := ip.String()
		if ip.Is6() {
			addr = "[" + addr + "]"
		}
		target.Resolve = u.Hostname() + ":" + port + ":" + addr
	} else if !policy.AllowPrivate {
		return Target{}, fmt.Errorf("submodule URL %q must start with https://", subURL)
	}
	return target, nil
}

func sameCredentialOrigin(parentURL, subURL string, allowLocal bool) bool {
	if allowLocal && filepath.IsAbs(parentURL) && filepath.IsAbs(subURL) {
		return true
	}
	pu, perr := url.Parse(parentURL)
	su, serr := url.Parse(subURL)
	if perr != nil || serr != nil || pu.Host == "" || su.Host == "" {
		return false
	}
	return strings.EqualFold(pu.Scheme, su.Scheme) && strings.EqualFold(pu.Host, su.Host)
}

// SubmoduleCacheDir returns a stable bare work directory path for a submodule URL
// beneath cacheBase.
func SubmoduleCacheDir(cacheBase, subURL string) string {
	sum := sha256.Sum256([]byte(subURL))
	return filepath.Join(cacheBase, hex.EncodeToString(sum[:])[:16]+".git")
}

// FetchSubmoduleCommit ensures commitSHA is present in workDir by fetching from
// target only if the commit is not already cached locally.
func FetchSubmoduleCommit(ctx context.Context, workDir string, target Target, commitSHA string) error {
	env, redact := RemoteEnv(target)
	if err := ensureBareRepo(ctx, workDir, redact); err != nil {
		return err
	}
	g := runner{dir: workDir, redact: redact}
	if g.commitExists(ctx, commitSHA) {
		return nil
	}
	remote := runner{dir: workDir, env: env, redact: redact}
	// Try direct single-commit shallow fetch first (supported by GitHub/GitLab).
	if _, err := remote.run(ctx, nil, "fetch", "--quiet", "--no-tags", "--depth=1", target.URL, commitSHA); err == nil && g.commitExists(ctx, commitSHA) {
		return nil
	}
	// Fallback: fetch branches and tags for servers without allowReachableSHA1InWant.
	if _, err := remote.run(ctx, nil, "fetch", "--quiet", "--no-tags", target.URL, "+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return fmt.Errorf("fetch submodule %s: %w", target.URL, err)
	}
	if !g.commitExists(ctx, commitSHA) {
		return fmt.Errorf("submodule commit %s not found in %s", commitSHA, target.URL)
	}
	return nil
}

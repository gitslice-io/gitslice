// Package slicemanifest parses, validates, and formats account-root slice
// configuration manifests at //<account>/.gitslice/slices/<slice>.yaml
// (docs/design/43_file_backed_slice_config.md).
//
// A slice manifest stores declarative slice settings (description, included
// paths, and optional Git mirror config referencing secret names only).
// Security boundaries (visibility, members/RBAC, secret values) and mutable
// runtime state (mirror sync cursors, lifecycle) remain in the server database.
package slicemanifest

import (
	"bytes"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	"gopkg.in/yaml.v3"
)

const (
	// DirSegment is the folder under //<account>/.gitslice/ holding slice manifests.
	DirSegment = "slices"

	// MaxDescriptionRunes bounds a slice description.
	MaxDescriptionRunes = 500

	// MinPollIntervalSeconds and MaxPollIntervalSeconds bound follow-mode polling.
	MinPollIntervalSeconds = 60
	MaxPollIntervalSeconds = 86400
)

var (
	slugPattern       = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`)
	secretNamePattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
)

// File is a parsed //<account>/.gitslice/slices/<slice>.yaml manifest.
type File struct {
	Account     string
	Slice       string
	Description string
	Paths       []string
	Mirror      *MirrorConfig
}

// MirrorConfig is the declarative Git mirror configuration for a slice.
type MirrorConfig struct {
	Mode                string
	URL                 string
	Branch              string
	Username            string
	TokenSecret         string
	WebhookSecret       string
	PollIntervalSeconds int32
	MirrorChangesets    bool
	ChangesetRefPrefix  string
	OpenPullRequests    bool
	PRIdentity          string
	RequireUserIdentity bool
}

type rawFile struct {
	Version     int        `yaml:"version"`
	Description string     `yaml:"description,omitempty"`
	Paths       []string   `yaml:"paths"`
	Mirror      *rawMirror `yaml:"mirror,omitempty"`
}

type rawMirror struct {
	Mode                string `yaml:"mode,omitempty"`
	URL                 string `yaml:"url"`
	Branch              string `yaml:"branch,omitempty"`
	Username            string `yaml:"username,omitempty"`
	TokenSecret         string `yaml:"token_secret,omitempty"`
	WebhookSecret       string `yaml:"webhook_secret,omitempty"`
	PollIntervalSeconds int32  `yaml:"poll_interval_seconds,omitempty"`
	MirrorChangesets    bool   `yaml:"mirror_changesets,omitempty"`
	ChangesetRefPrefix  string `yaml:"changeset_ref_prefix,omitempty"`
	OpenPullRequests    bool   `yaml:"open_pull_requests,omitempty"`
	PRIdentity          string `yaml:"pr_identity,omitempty"`
	RequireUserIdentity bool   `yaml:"require_user_identity,omitempty"`
}

// ManifestPath returns the internal canonical repository path for a slice
// manifest: /<account>/.gitslice/slices/<slice>.yaml.
func ManifestPath(account, slice string) string {
	account = strings.ToLower(strings.Trim(strings.TrimSpace(account), "/"))
	slice = strings.ToLower(strings.Trim(strings.TrimSpace(slice), "/"))
	return "/" + account + "/.gitslice/" + DirSegment + "/" + slice + ".yaml"
}

// ParseManifestPath parses a repository path of the form
// //<account>/.gitslice/slices/<slice>.yaml (or /<account>/.gitslice/slices/<slice>.yaml)
// and returns (account, slice, true).
// Paths nested deeper, outside //<account>/.gitslice/slices/, or with invalid
// slugs return ("", "", false).
func ParseManifestPath(rawPath string) (account, slice string, ok bool) {
	cleaned := strings.TrimSpace(strings.ReplaceAll(rawPath, "\\", "/"))
	if cleaned == "" || !strings.HasPrefix(cleaned, "/") {
		return "", "", false
	}
	cleaned = path.Clean(cleaned)
	parts := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	if len(parts) != 4 || parts[1] != ".gitslice" || parts[2] != DirSegment {
		return "", "", false
	}
	file := parts[3]
	if !strings.HasSuffix(file, ".yaml") {
		return "", "", false
	}
	acct := strings.ToLower(parts[0])
	slug := strings.ToLower(strings.TrimSuffix(file, ".yaml"))
	if !slugPattern.MatchString(acct) || !slugPattern.MatchString(slug) {
		return "", "", false
	}
	return acct, slug, true
}

// IsManifestPath reports whether rawPath looks like a slice manifest path
// (including relative paths such as .gitslice/slices/<slice>.yaml for
// configvalidate / gs validate).
func IsManifestPath(rawPath string) bool {
	cleaned := strings.TrimSpace(strings.ReplaceAll(rawPath, "\\", "/"))
	if cleaned == "" {
		return false
	}
	cleaned = path.Clean(cleaned)
	dir := path.Dir(cleaned)
	if path.Base(dir) != DirSegment || path.Base(path.Dir(dir)) != ".gitslice" {
		return false
	}
	base := path.Base(cleaned)
	return strings.HasSuffix(base, ".yaml") && len(base) > len(".yaml")
}

// Parse reads and strictly validates a slice manifest YAML document.
// Both //account/dir and legacy /account/dir are accepted and normalized to
// internal single-slash /account/dir paths. When account and slice are
// non-empty, paths are checked to stay within //<account> and home is locked
// to ["//<account>"].
func Parse(account, slice string, data []byte) (*File, error) {
	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("slice manifest: %w", err)
	}
	if raw.Version != 1 {
		return nil, fmt.Errorf("slice manifest: version must be 1")
	}

	acct := strings.ToLower(strings.Trim(strings.TrimSpace(account), "/"))
	slug := strings.ToLower(strings.Trim(strings.TrimSpace(slice), "/"))

	desc, err := normalizeDescription(raw.Description)
	if err != nil {
		return nil, err
	}
	normalizedPaths, err := normalizePaths(acct, slug, raw.Paths)
	if err != nil {
		return nil, err
	}

	var mirror *MirrorConfig
	if raw.Mirror != nil {
		mirror, err = validateMirror(raw.Mirror, normalizedPaths)
		if err != nil {
			return nil, err
		}
	}

	return &File{
		Account:     acct,
		Slice:       slug,
		Description: desc,
		Paths:       normalizedPaths,
		Mirror:      mirror,
	}, nil
}

// Marshal renders a File to deterministic, canonical YAML using user-facing
// depot path syntax ("//<account>/<dir>").
func Marshal(f *File) ([]byte, error) {
	if f == nil {
		return nil, fmt.Errorf("slice manifest is nil")
	}
	raw := rawFile{
		Version:     1,
		Description: strings.TrimSpace(f.Description),
		Paths:       model.FormatDepotPaths(f.Paths),
	}
	if f.Mirror != nil && strings.TrimSpace(f.Mirror.URL) != "" {
		mode := strings.TrimSpace(f.Mirror.Mode)
		if mode == "" {
			mode = "push"
		}
		branch := strings.TrimSpace(f.Mirror.Branch)
		if branch == "" {
			branch = "main"
		}
		m := &rawMirror{
			Mode:                mode,
			URL:                 strings.TrimSpace(f.Mirror.URL),
			Branch:              branch,
			Username:            strings.TrimSpace(f.Mirror.Username),
			TokenSecret:         strings.TrimSpace(f.Mirror.TokenSecret),
			WebhookSecret:       strings.TrimSpace(f.Mirror.WebhookSecret),
			PollIntervalSeconds: f.Mirror.PollIntervalSeconds,
			MirrorChangesets:    f.Mirror.MirrorChangesets || f.Mirror.OpenPullRequests,
			ChangesetRefPrefix:  strings.TrimSpace(f.Mirror.ChangesetRefPrefix),
			OpenPullRequests:    f.Mirror.OpenPullRequests,
			RequireUserIdentity: f.Mirror.RequireUserIdentity,
		}
		if m.OpenPullRequests {
			prID := strings.TrimSpace(f.Mirror.PRIdentity)
			if prID == "" {
				prID = "author"
			}
			m.PRIdentity = prID
		}
		raw.Mirror = m
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&raw); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func normalizeDescription(raw string) (string, error) {
	desc := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if n := utf8.RuneCountInString(desc); n > MaxDescriptionRunes {
		return "", fmt.Errorf("description is %d characters; the limit is %d", n, MaxDescriptionRunes)
	}
	if !utf8.ValidString(desc) {
		return "", fmt.Errorf("description is not valid UTF-8")
	}
	for _, r := range desc {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return "", fmt.Errorf("description holds a control character (%U)", r)
		}
	}
	return desc, nil
}

func normalizePaths(account, slice string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("paths must include at least one directory")
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		canon, err := paths.CanonicalPrefix(p)
		if err != nil {
			return nil, fmt.Errorf("invalid path %q: %w", p, err)
		}
		if canon == "/" {
			return nil, fmt.Errorf("path %q cannot be the repository root", p)
		}
		segments := strings.Split(strings.Trim(canon, "/"), "/")
		if account != "" {
			prefix := "/" + account
			if canon != prefix && !strings.HasPrefix(canon, prefix+"/") {
				return nil, fmt.Errorf("path %q must stay under %s", model.FormatDepotPath(canon), model.FormatDepotPath(prefix))
			}
		}
		if slice != "home" {
			if len(segments) < 2 {
				return nil, fmt.Errorf("custom slice cannot include account root %q; choose a subdirectory under %s", model.FormatDepotPath(canon), model.FormatDepotPath(canon))
			}
			if segments[1] == ".gitslice" {
				return nil, fmt.Errorf("custom slice cannot include %q; account-root .gitslice configuration is managed through home", model.FormatDepotPath(canon))
			}
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	sort.Strings(out)
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if strings.HasPrefix(out[j], out[i]+"/") {
				return nil, fmt.Errorf("paths %q and %q overlap", model.FormatDepotPath(out[i]), model.FormatDepotPath(out[j]))
			}
		}
	}
	if slice == "home" && account != "" {
		want := "/" + account
		if len(out) != 1 || out[0] != want {
			return nil, fmt.Errorf("the home slice paths must be [%q]", model.FormatDepotPath(want))
		}
	}
	return out, nil
}

func validateMirror(raw *rawMirror, includedPaths []string) (*MirrorConfig, error) {
	rawURL := strings.TrimSpace(raw.URL)
	if rawURL == "" {
		return nil, fmt.Errorf("mirror.url is required")
	}
	if strings.ContainsAny(rawURL, " \t\r\n\x00") {
		return nil, fmt.Errorf("mirror.url contains whitespace or control characters")
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || (parsedURL.Scheme != "https" && parsedURL.Scheme != "http") || parsedURL.Host == "" {
		return nil, fmt.Errorf("mirror.url must be an http(s) repository URL")
	}
	if parsedURL.User != nil {
		return nil, fmt.Errorf("mirror.url must not embed credentials; use mirror.token_secret")
	}

	mode := strings.ToLower(strings.TrimSpace(raw.Mode))
	if mode == "" {
		mode = "push"
	}
	if mode != "push" && mode != "follow" {
		return nil, fmt.Errorf("mirror.mode must be push or follow, not %q", raw.Mode)
	}
	if mode == "follow" && len(includedPaths) != 1 {
		return nil, fmt.Errorf("mirror.mode=follow requires a slice with a single root folder")
	}

	branch := strings.TrimSpace(raw.Branch)
	if branch == "" {
		branch = "main"
	}
	if strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, " \t\r\n\x00~^:?*[\\") || strings.Contains(branch, "..") {
		return nil, fmt.Errorf("mirror.branch %q is invalid", raw.Branch)
	}

	username := strings.TrimSpace(raw.Username)
	if strings.ContainsAny(username, "\r\n\x00:@/") {
		return nil, fmt.Errorf("mirror.username %q is invalid", raw.Username)
	}

	tokenSecret := strings.TrimSpace(raw.TokenSecret)
	if tokenSecret != "" && !secretNamePattern.MatchString(tokenSecret) {
		return nil, fmt.Errorf("mirror.token_secret %q must match ^[A-Z_][A-Z0-9_]*$", tokenSecret)
	}

	webhookSecret := strings.TrimSpace(raw.WebhookSecret)
	if webhookSecret != "" {
		if mode != "follow" {
			return nil, fmt.Errorf("mirror.webhook_secret is only supported with mirror.mode=follow")
		}
		if !secretNamePattern.MatchString(webhookSecret) {
			return nil, fmt.Errorf("mirror.webhook_secret %q must match ^[A-Z_][A-Z0-9_]*$", webhookSecret)
		}
	}

	pollInterval := raw.PollIntervalSeconds
	if pollInterval != 0 {
		if mode != "follow" {
			return nil, fmt.Errorf("mirror.poll_interval_seconds is only supported with mirror.mode=follow")
		}
		if pollInterval < MinPollIntervalSeconds || pollInterval > MaxPollIntervalSeconds {
			return nil, fmt.Errorf("mirror.poll_interval_seconds must be between %d and %d", MinPollIntervalSeconds, MaxPollIntervalSeconds)
		}
	}

	refPrefix := strings.TrimSpace(raw.ChangesetRefPrefix)
	if refPrefix != "" {
		if strings.HasPrefix(refPrefix, "-") || strings.ContainsAny(refPrefix, " \t\r\n\x00~^:?*[\\") || strings.Contains(refPrefix, "..") {
			return nil, fmt.Errorf("mirror.changeset_ref_prefix %q is invalid", raw.ChangesetRefPrefix)
		}
	}

	prIdentity := strings.ToLower(strings.TrimSpace(raw.PRIdentity))
	if prIdentity == "" {
		prIdentity = "author"
	}
	if prIdentity != "author" && prIdentity != "controller" && prIdentity != "mirror" {
		return nil, fmt.Errorf("mirror.pr_identity must be author, controller, or mirror, not %q", raw.PRIdentity)
	}

	openPRs := raw.OpenPullRequests
	mirrorChangesets := raw.MirrorChangesets || openPRs
	if openPRs && tokenSecret == "" {
		return nil, fmt.Errorf("mirror.open_pull_requests requires mirror.token_secret")
	}
	requireUserIdentity := raw.RequireUserIdentity
	if requireUserIdentity && prIdentity == "mirror" {
		return nil, fmt.Errorf("mirror.require_user_identity cannot be used with mirror.pr_identity=mirror")
	}

	return &MirrorConfig{
		Mode:                mode,
		URL:                 rawURL,
		Branch:              branch,
		Username:            username,
		TokenSecret:         tokenSecret,
		WebhookSecret:       webhookSecret,
		PollIntervalSeconds: pollInterval,
		MirrorChangesets:    mirrorChangesets,
		ChangesetRefPrefix:  refPrefix,
		OpenPullRequests:    openPRs,
		PRIdentity:          prIdentity,
		RequireUserIdentity: requireUserIdentity,
	}, nil
}

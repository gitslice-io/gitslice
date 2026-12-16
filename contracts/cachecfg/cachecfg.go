// Package cachecfg parses, validates, and interpolates .gitslice/cache.yaml
// warm build-cache mount configurations (RFC 45).
//
//	version: 1
//	mounts:
//	  - name: cargo-target
//	    mount_path: target
//	    key: "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}"
//	    fallback_keys:
//	      - "rust-{{os}}-{{arch}}-"
//	    retention: 7d
//	    max_snapshots: 20
//	    write_on: [pass, manual]
package cachecfg

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gopkg.in/yaml.v3"
)

// ConfigName is the cache configuration file inside a folder's .gitslice directory.
const ConfigName = ".gitslice/cache.yaml"

const (
	// DefaultRetention is the default TTL for warm build-cache snapshots (7d).
	DefaultRetention = 7 * 24 * time.Hour
	// MaxRetention is the maximum allowed snapshot retention TTL (365d).
	MaxRetention = 365 * 24 * time.Hour
	// DefaultMaxSnapshots is the default per-mount/scope snapshot cap.
	DefaultMaxSnapshots = 20
	// MaxAllowedSnapshots is the upper bound for max_snapshots.
	MaxAllowedSnapshots = 1000
	// MaxKeyLength is the maximum length of a cache key template or expanded key.
	MaxKeyLength = 256
)

// WriteOn names an event that may commit updated build-cache snapshots.
type WriteOn string

const (
	// WriteOnPass commits updated build trees after green CI checks.
	WriteOnPass WriteOn = "pass"
	// WriteOnManual commits updated build trees on explicit `gs cache push`.
	WriteOnManual WriteOn = "manual"
)

var (
	validMountNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	hashExprRE       = regexp.MustCompile(`^hash\(\s*(?:'([^']*)'|"([^"]*)")\s*\)$`)
	windowsDriveRE   = regexp.MustCompile(`^[a-zA-Z]:`)
)

// Mount is one validated warm build-cache mount entry from .gitslice/cache.yaml.
type Mount struct {
	Name         string
	MountPath    string
	Key          string
	FallbackKeys []string
	Retention    time.Duration
	MaxSnapshots int
	WriteOn      []WriteOn
}

// File is a parsed .gitslice/cache.yaml file for folder Dir.
type File struct {
	Version int
	Dir     string
	Mounts  []Mount
}

// KeyContext supplies platform and file-hash inputs for ExpandKey.
type KeyContext struct {
	OS         string
	Arch       string
	FileHashes map[string]string
}

type rawFile struct {
	Version int        `yaml:"version"`
	Mounts  []rawMount `yaml:"mounts"`
}

type rawUnifiedSection struct {
	Mounts []rawMount `yaml:"mounts"`
}

type rawMount struct {
	Name         string    `yaml:"name"`
	MountPath    string    `yaml:"mount_path"`
	Key          string    `yaml:"key"`
	FallbackKeys []string  `yaml:"fallback_keys"`
	Retention    string    `yaml:"retention"`
	MaxSnapshots *int      `yaml:"max_snapshots"`
	WriteOn      *[]string `yaml:"write_on"`
}

// Parse parses and strictly validates a legacy .gitslice/cache.yaml document for folder dir.
func Parse(dir string, data []byte) (*File, error) {
	prefix := strings.TrimSuffix(dir, "/") + "/" + ConfigName
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%s: empty config file", prefix)
	}
	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}
	if raw.Version != 1 {
		return nil, fmt.Errorf("%s: version must be 1", prefix)
	}
	return buildFile(dir, prefix, raw.Mounts)
}

// ParseConfig extracts and validates the cache section from a unified
// .gitslice/config.yaml document for folder dir. Returns (nil, false, nil)
// when the cache section is absent.
func ParseConfig(dir string, data []byte) (*File, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelope(data)
	if err != nil {
		return nil, false, err
	}
	if env.Cache == nil {
		return nil, false, nil
	}
	f, err := ParseUnifiedNode(dir, env.Cache)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// ParseUnifiedNode parses the raw YAML node of the top-level "cache" section
// inside .gitslice/config.yaml. Accepts either a mapping with mounts or a bare
// sequence of cache mounts.
func ParseUnifiedNode(dir string, node *yaml.Node) (*File, error) {
	prefix := strings.TrimSuffix(dir, "/") + "/" + gitslicecfg.UnifiedConfigPath
	resolved, err := gitslicecfg.CloneNodeWithoutAliases(node)
	if err != nil {
		return nil, fmt.Errorf("%s: cache: %w", prefix, err)
	}
	if resolved == nil || resolved.Kind == 0 {
		return nil, fmt.Errorf("%s: mounts must contain at least one mount", prefix)
	}
	switch resolved.Kind {
	case yaml.SequenceNode:
		var mounts []rawMount
		if err := gitslicecfg.DecodeNodeStrict(resolved, &mounts); err != nil {
			return nil, fmt.Errorf("%s: cache: %w", prefix, err)
		}
		return buildFile(dir, prefix, mounts)
	case yaml.MappingNode:
		var sec rawUnifiedSection
		if err := gitslicecfg.DecodeNodeStrict(resolved, &sec); err != nil {
			return nil, fmt.Errorf("%s: cache: %w", prefix, err)
		}
		return buildFile(dir, prefix, sec.Mounts)
	default:
		return nil, fmt.Errorf("%s: cache must be a mapping or list of mounts", prefix)
	}
}

// ParseFile parses either a unified .gitslice/config.yaml or legacy
// .gitslice/cache.yaml based on configPath.
func ParseFile(configPath string, data []byte) (*File, bool, error) {
	dir := gitslicecfg.ConfigDir(configPath, ConfigName)
	if gitslicecfg.IsUnifiedConfigPath(configPath) {
		return ParseConfig(dir, data)
	}
	f, err := Parse(dir, data)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// IsConfigPath reports whether p is a unified .gitslice/config.yaml or legacy
// .gitslice/cache.yaml path.
func IsConfigPath(p string) bool {
	if gitslicecfg.IsUnifiedConfigPath(p) {
		return true
	}
	cleaned := path.Clean(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	return cleaned == ConfigName || strings.HasSuffix(cleaned, "/"+ConfigName)
}

func buildFile(dir, prefix string, rawMounts []rawMount) (*File, error) {
	if len(rawMounts) == 0 {
		return nil, fmt.Errorf("%s: mounts must contain at least one mount", prefix)
	}

	out := &File{
		Version: 1,
		Dir:     dir,
		Mounts:  make([]Mount, 0, len(rawMounts)),
	}
	seenNames := make(map[string]struct{}, len(rawMounts))
	seenPaths := make([]string, 0, len(rawMounts))

	for i, rm := range rawMounts {
		idx := i + 1
		name := strings.TrimSpace(rm.Name)
		if err := ValidateMountName(name); err != nil {
			return nil, fmt.Errorf("mount %d: %w", idx, err)
		}
		nameKey := strings.ToLower(name)
		if _, dup := seenNames[nameKey]; dup {
			return nil, fmt.Errorf("mount %d: duplicate mount name %q", idx, name)
		}
		seenNames[nameKey] = struct{}{}

		mountPath, err := ValidateMountPath(rm.MountPath)
		if err != nil {
			return nil, fmt.Errorf("mount %q: %w", name, err)
		}
		for _, prev := range seenPaths {
			if mountPath == prev || strings.HasPrefix(mountPath, prev+"/") || strings.HasPrefix(prev, mountPath+"/") {
				return nil, fmt.Errorf("mount %q: mount_path %q overlaps with %q", name, mountPath, prev)
			}
		}
		seenPaths = append(seenPaths, mountPath)

		keyTpl := strings.TrimSpace(rm.Key)
		if err := ValidateKeyTemplate(keyTpl); err != nil {
			return nil, fmt.Errorf("mount %q: key: %w", name, err)
		}

		fallbacks := make([]string, 0, len(rm.FallbackKeys))
		for fi, fbRaw := range rm.FallbackKeys {
			fb := strings.TrimSpace(fbRaw)
			if err := ValidateKeyTemplate(fb); err != nil {
				return nil, fmt.Errorf("mount %q: fallback_keys[%d]: %w", name, fi, err)
			}
			fallbacks = append(fallbacks, fb)
		}

		retention := DefaultRetention
		if strings.TrimSpace(rm.Retention) != "" {
			d, err := ParseDuration(rm.Retention)
			if err != nil {
				return nil, fmt.Errorf("mount %q: retention: %w", name, err)
			}
			retention = d
		}

		maxSnapshots := DefaultMaxSnapshots
		if rm.MaxSnapshots != nil {
			if *rm.MaxSnapshots < 1 || *rm.MaxSnapshots > MaxAllowedSnapshots {
				return nil, fmt.Errorf("mount %q: max_snapshots must be between 1 and %d, got %d", name, MaxAllowedSnapshots, *rm.MaxSnapshots)
			}
			maxSnapshots = *rm.MaxSnapshots
		}

		var writeOn []WriteOn
		if rm.WriteOn == nil {
			writeOn = []WriteOn{WriteOnPass, WriteOnManual}
		} else {
			seenWrite := make(map[WriteOn]struct{}, len(*rm.WriteOn))
			for _, wRaw := range *rm.WriteOn {
				w := WriteOn(strings.ToLower(strings.TrimSpace(wRaw)))
				if w != WriteOnPass && w != WriteOnManual {
					return nil, fmt.Errorf("mount %q: write_on entries must be a subset of [pass, manual], got %q", name, wRaw)
				}
				if _, dup := seenWrite[w]; dup {
					continue
				}
				seenWrite[w] = struct{}{}
				writeOn = append(writeOn, w)
			}
		}

		out.Mounts = append(out.Mounts, Mount{
			Name:         name,
			MountPath:    mountPath,
			Key:          keyTpl,
			FallbackKeys: fallbacks,
			Retention:    retention,
			MaxSnapshots: maxSnapshots,
			WriteOn:      writeOn,
		})
	}
	return out, nil
}

// ValidateMountName checks that name is a safe, non-empty cache mount identifier.
func ValidateMountName(name string) error {
	if name == "" {
		return fmt.Errorf("name is required")
	}
	if !validMountNameRE.MatchString(name) {
		return fmt.Errorf("invalid mount name %q (must match %s)", name, validMountNameRE.String())
	}
	return nil
}

// ValidateMountPath validates and normalizes a workspace-relative build-cache mount path.
// Rejects empty paths, absolute paths, Windows drive paths, backslashes, NUL/control bytes,
// path traversal (".."), "." segments, and reserved VCS/config paths (".git", ".gitslice").
func ValidateMountPath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("mount_path is required")
	}
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("mount_path %q must not have leading or trailing whitespace", raw)
	}
	if containsControlOrNUL(raw) {
		return "", fmt.Errorf("mount_path %q contains invalid control characters", raw)
	}
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("mount_path %q must use forward slashes", raw)
	}
	if strings.HasPrefix(raw, "/") || windowsDriveRE.MatchString(raw) {
		return "", fmt.Errorf("mount_path %q must be a workspace-relative path (absolute paths are not allowed)", raw)
	}
	trimmed := strings.TrimSuffix(raw, "/")
	if trimmed == "" {
		return "", fmt.Errorf("mount_path %q must not be empty or root", raw)
	}
	segments := strings.Split(trimmed, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("mount_path %q must not contain traversal or empty segments", raw)
		}
	}
	if segments[0] == ".git" || segments[0] == ".gitslice" {
		return "", fmt.Errorf("mount_path %q must not target reserved directory %q", raw, segments[0])
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("mount_path %q escapes workspace root", raw)
	}
	return cleaned, nil
}

// validateHashFilePath validates a workspace-relative path inside {{hash('...')}}.
func validateHashFilePath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("hash() path must not be empty")
	}
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("hash() path %q must not have leading or trailing whitespace", raw)
	}
	if containsControlOrNUL(raw) {
		return "", fmt.Errorf("hash() path %q contains invalid control characters", raw)
	}
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("hash() path %q must use forward slashes", raw)
	}
	if strings.HasPrefix(raw, "/") || windowsDriveRE.MatchString(raw) {
		return "", fmt.Errorf("hash() path %q must be workspace-relative", raw)
	}
	segments := strings.Split(raw, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("hash() path %q must not contain traversal or empty segments", raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("hash() path %q escapes workspace root", raw)
	}
	return cleaned, nil
}

type templateToken struct {
	literal  string
	kind     string // "", "os", "arch", "hash"
	hashPath string
}

func parseKeyTemplate(tpl string) ([]templateToken, error) {
	if tpl == "" {
		return nil, fmt.Errorf("key template is required")
	}
	if len(tpl) > MaxKeyLength {
		return nil, fmt.Errorf("key template exceeds maximum length of %d characters", MaxKeyLength)
	}
	if containsControlOrNUL(tpl) {
		return nil, fmt.Errorf("key template contains invalid control characters")
	}

	var tokens []templateToken
	rest := tpl
	for len(rest) > 0 {
		openIdx := strings.Index(rest, "{{")
		closeIdx := strings.Index(rest, "}}")
		if closeIdx >= 0 && (openIdx < 0 || closeIdx < openIdx) {
			return nil, fmt.Errorf("unmatched '}}' in key template %q", tpl)
		}
		if openIdx < 0 {
			if err := validateKeyLiteral(rest); err != nil {
				return nil, err
			}
			tokens = append(tokens, templateToken{literal: rest})
			break
		}
		if openIdx > 0 {
			lit := rest[:openIdx]
			if err := validateKeyLiteral(lit); err != nil {
				return nil, err
			}
			tokens = append(tokens, templateToken{literal: lit})
		}
		afterOpen := rest[openIdx+2:]
		endIdx := strings.Index(afterOpen, "}}")
		if endIdx < 0 {
			return nil, fmt.Errorf("unclosed '{{' in key template %q", tpl)
		}
		expr := strings.TrimSpace(afterOpen[:endIdx])
		if strings.Contains(expr, "{{") {
			return nil, fmt.Errorf("nested '{{' in key template %q", tpl)
		}
		switch {
		case expr == "os":
			tokens = append(tokens, templateToken{kind: "os"})
		case expr == "arch":
			tokens = append(tokens, templateToken{kind: "arch"})
		default:
			m := hashExprRE.FindStringSubmatch(expr)
			if m == nil {
				return nil, fmt.Errorf("unsupported template expression {{%s}} (allowed: {{os}}, {{arch}}, {{hash('path')}})", expr)
			}
			rawPath := m[1]
			if rawPath == "" {
				rawPath = m[2]
			}
			cleanPath, err := validateHashFilePath(rawPath)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, templateToken{kind: "hash", hashPath: cleanPath})
		}
		rest = afterOpen[endIdx+2:]
	}
	return tokens, nil
}

func validateKeyLiteral(s string) error {
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == 0 || r < 0x20 || r == 0x7f {
			return fmt.Errorf("cache key must not contain whitespace or control characters")
		}
	}
	return nil
}

// ValidateKeyTemplate validates the syntax and allowed placeholders of a cache key template.
func ValidateKeyTemplate(tpl string) error {
	_, err := parseKeyTemplate(tpl)
	return err
}

// ReferencedHashPaths returns the sorted, deduplicated list of relative file paths
// referenced via {{hash('path')}} in tpl.
func ReferencedHashPaths(tpl string) ([]string, error) {
	tokens, err := parseKeyTemplate(tpl)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var out []string
	for _, tok := range tokens {
		if tok.kind != "hash" {
			continue
		}
		if _, ok := seen[tok.hashPath]; ok {
			continue
		}
		seen[tok.hashPath] = struct{}{}
		out = append(out, tok.hashPath)
	}
	sort.Strings(out)
	return out, nil
}

// ExpandKey deterministically interpolates {{os}}, {{arch}}, and {{hash('path')}}
// placeholders in tpl using ctx.
func ExpandKey(tpl string, ctx KeyContext) (string, error) {
	tokens, err := parseKeyTemplate(strings.TrimSpace(tpl))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, tok := range tokens {
		switch tok.kind {
		case "":
			b.WriteString(tok.literal)
		case "os":
			v := strings.TrimSpace(ctx.OS)
			if v == "" {
				return "", fmt.Errorf("cannot expand {{os}}: OS is empty")
			}
			if err := validateExpandedValue("os", v); err != nil {
				return "", err
			}
			b.WriteString(v)
		case "arch":
			v := strings.TrimSpace(ctx.Arch)
			if v == "" {
				return "", fmt.Errorf("cannot expand {{arch}}: Arch is empty")
			}
			if err := validateExpandedValue("arch", v); err != nil {
				return "", err
			}
			b.WriteString(v)
		case "hash":
			raw, ok := lookupFileHash(ctx.FileHashes, tok.hashPath)
			if !ok || strings.TrimSpace(raw) == "" {
				return "", fmt.Errorf("cannot expand {{hash(%q)}}: file hash not found", tok.hashPath)
			}
			v := strings.TrimSpace(raw)
			if err := validateExpandedValue("hash", v); err != nil {
				return "", err
			}
			b.WriteString(v)
		}
	}
	out := b.String()
	if out == "" {
		return "", fmt.Errorf("expanded cache key must not be empty")
	}
	if len(out) > MaxKeyLength {
		return "", fmt.Errorf("expanded cache key exceeds maximum length of %d characters", MaxKeyLength)
	}
	return out, nil
}

func lookupFileHash(hashes map[string]string, cleanPath string) (string, bool) {
	if len(hashes) == 0 {
		return "", false
	}
	if v, ok := hashes[cleanPath]; ok {
		return v, true
	}
	// Also tolerate callers passing "./path" or leading "/" keys in FileHashes.
	for k, v := range hashes {
		norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(k), "\\", "/")), "/")
		if norm == cleanPath {
			return v, true
		}
	}
	return "", false
}

func validateExpandedValue(name, v string) error {
	if err := validateKeyLiteral(v); err != nil {
		return fmt.Errorf("expanded %s value %q: %w", name, v, err)
	}
	if strings.Contains(v, "..") || strings.ContainsAny(v, `/\`) {
		return fmt.Errorf("expanded %s value %q must not contain path separators or traversal sequences", name, v)
	}
	return nil
}

// ExpandMountKeys expands a mount's primary key and all fallback_keys using ctx.
func ExpandMountKeys(m Mount, ctx KeyContext) (key string, fallbackKeys []string, err error) {
	key, err = ExpandKey(m.Key, ctx)
	if err != nil {
		return "", nil, fmt.Errorf("mount %q key: %w", m.Name, err)
	}
	if len(m.FallbackKeys) > 0 {
		fallbackKeys = make([]string, 0, len(m.FallbackKeys))
		for i, fb := range m.FallbackKeys {
			expanded, fbErr := ExpandKey(fb, ctx)
			if fbErr != nil {
				return "", nil, fmt.Errorf("mount %q fallback_keys[%d]: %w", m.Name, i, fbErr)
			}
			fallbackKeys = append(fallbackKeys, expanded)
		}
	}
	return key, fallbackKeys, nil
}

// ParseDuration parses a positive retention TTL duration. Supports standard Go
// durations (such as "30m", "24h", "1h30m") as well as "<N>w" week and "<N>d"
// day suffixes (for example, "7d", "14d", "2w", "1d12h").
func ParseDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("duration cannot be empty")
	}
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("duration %q must be positive", raw)
	}

	var total time.Duration
	rest := s
	if idx := strings.IndexByte(rest, 'w'); idx >= 0 {
		weeks, err := strconv.Atoi(rest[:idx])
		if err != nil || weeks <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		weekDur := time.Duration(weeks) * 7 * 24 * time.Hour
		if weekDur/(7*24*time.Hour) != time.Duration(weeks) {
			return 0, fmt.Errorf("duration %q overflows", raw)
		}
		total += weekDur
		rest = rest[idx+1:]
	}
	if idx := strings.IndexByte(rest, 'd'); idx >= 0 {
		days, err := strconv.Atoi(rest[:idx])
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		dayDur := time.Duration(days) * 24 * time.Hour
		if dayDur/(24*time.Hour) != time.Duration(days) {
			return 0, fmt.Errorf("duration %q overflows", raw)
		}
		total += dayDur
		rest = rest[idx+1:]
	}
	if rest != "" {
		d, err := time.ParseDuration(rest)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
		}
		if d < 0 {
			return 0, fmt.Errorf("duration %q must be positive", raw)
		}
		total += d
	}
	if total <= 0 {
		return 0, fmt.Errorf("duration %q must be positive", raw)
	}
	if total > MaxRetention {
		return 0, fmt.Errorf("duration %q exceeds maximum %s", raw, "365d")
	}
	return total, nil
}

// MountByName returns the named Mount in f, if present.
func (f *File) MountByName(name string) (Mount, bool) {
	if f == nil {
		return Mount{}, false
	}
	for _, m := range f.Mounts {
		if m.Name == name {
			return m, true
		}
	}
	return Mount{}, false
}

// AllowsWriteOn reports whether m permits committing snapshots on trigger.
func (m Mount) AllowsWriteOn(trigger WriteOn) bool {
	for _, w := range m.WriteOn {
		if w == trigger {
			return true
		}
	}
	return false
}

// ReferencedHashPaths returns all sorted, unique workspace-relative file paths
// referenced in m.Key and m.FallbackKeys.
func (m Mount) ReferencedHashPaths() []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(tpl string) {
		paths, err := ReferencedHashPaths(tpl)
		if err != nil {
			return
		}
		for _, p := range paths {
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	add(m.Key)
	for _, fb := range m.FallbackKeys {
		add(fb)
	}
	sort.Strings(out)
	return out
}

// ConfigPaths returns candidate .gitslice/cache.yaml paths for p, nearest first.
func ConfigPaths(p string) []string {
	return gitslicecfg.ConfigPaths("", p, ConfigName)
}

// NewResolver creates a memoized Resolver[*File] that resolves the cache
// section from .gitslice/config.yaml first, falling back to legacy
// .gitslice/cache.yaml during transition.
func NewResolver(read gitslicecfg.ReadConfigFunc) *gitslicecfg.Resolver[*File] {
	return gitslicecfg.NewSectionResolver(ConfigName, read, ParseConfig, Parse)
}

// LookupWithResolver finds the nearest .gitslice/cache.yaml above p in treeID.
func LookupWithResolver(ctx context.Context, resolver *gitslicecfg.Resolver[*File], treeID, account, p string) (*File, bool, error) {
	if resolver == nil {
		return nil, false, nil
	}
	_, f, exists, err := resolver.Nearest(ctx, treeID, account, p)
	if err != nil || !exists {
		return nil, false, err
	}
	return f, true, nil
}

func containsControlOrNUL(s string) bool {
	for _, r := range s {
		if r == 0 || r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

package automationspec

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/gitslicecfg"
)

// Bash cache limits.
const (
	MaxBashCaches      = 4
	MaxBashCachePaths  = 8
	MaxBashCacheKeyLen = 128
	MaxBashRestoreKeys = 8
)

// BashCacheSpec declares one persistent build cache entry for a bash action.
type BashCacheSpec struct {
	Key         string   `json:"key"`
	RestoreKeys []string `json:"restore_keys,omitempty"`
	Paths       []string `json:"paths"`
}

// HashFilesExpr matches ${{ hashFiles('glob1', 'glob2') }} in bash cache keys.
var HashFilesExpr = regexp.MustCompile(`\$\{\{\s*hashFiles\(([^)]+)\)\s*\}\}`)

type rawBashCacheSpec struct {
	MountPath   string   `yaml:"-"`
	Key         string   `yaml:"key"`
	RestoreKeys []string `yaml:"restore_keys"`
	Paths       []string `yaml:"paths"`
}

func (r *rawBashCacheSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var p string
		if err := value.Decode(&p); err != nil {
			return err
		}
		r.MountPath = p
		return nil
	}
	type alias rawBashCacheSpec
	var a alias
	if err := gitslicecfg.DecodeNodeStrict(value, &a); err != nil {
		return err
	}
	*r = rawBashCacheSpec(a)
	return nil
}

func parseBashCaches(raw []rawBashCacheSpec) ([]BashCacheSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > MaxBashCaches {
		return nil, fmt.Errorf("action.bash.cache has %d entries (at most %d)", len(raw), MaxBashCaches)
	}
	out := make([]BashCacheSpec, 0, len(raw))
	for i, c := range raw {
		if c.MountPath != "" {
			if err := checks.ValidateCacheList("action.bash", []string{c.MountPath}); err != nil {
				return nil, err
			}
			out = append(out, BashCacheSpec{Paths: []string{path.Clean(strings.ReplaceAll(strings.TrimSpace(c.MountPath), "\\", "/"))}})
			continue
		}
		key := strings.TrimSpace(c.Key)
		if key == "" || len(key) > MaxBashCacheKeyLen || strings.ContainsAny(key, "\r\n\x00") || strings.Contains(key, "..") {
			return nil, fmt.Errorf("action.bash.cache[%d].key %q is invalid (must be 1..%d chars without .. or newlines)", i, c.Key, MaxBashCacheKeyLen)
		}
		for _, m := range HashFilesExpr.FindAllStringSubmatch(key, -1) {
			if _, err := ParseHashFilesPatterns(m[1]); err != nil {
				return nil, fmt.Errorf("action.bash.cache[%d].key: %w", i, err)
			}
		}
		if len(c.RestoreKeys) > MaxBashRestoreKeys {
			return nil, fmt.Errorf("action.bash.cache[%d].restore_keys has %d entries (at most %d)", i, len(c.RestoreKeys), MaxBashRestoreKeys)
		}
		var restoreKeys []string
		for _, rk := range c.RestoreKeys {
			rk = strings.TrimSpace(rk)
			if rk == "" || len(rk) > MaxBashCacheKeyLen || strings.ContainsAny(rk, "\r\n\x00") || strings.Contains(rk, "..") {
				return nil, fmt.Errorf("action.bash.cache[%d].restore_keys contains invalid prefix %q", i, rk)
			}
			restoreKeys = appendUnique(restoreKeys, rk)
		}
		if len(c.Paths) == 0 {
			return nil, fmt.Errorf("action.bash.cache[%d].paths must have at least one path", i)
		}
		if len(c.Paths) > MaxBashCachePaths {
			return nil, fmt.Errorf("action.bash.cache[%d].paths has %d entries (at most %d)", i, len(c.Paths), MaxBashCachePaths)
		}
		var paths []string
		for _, p := range c.Paths {
			cleaned, err := cleanCachePath(p)
			if err != nil {
				return nil, fmt.Errorf("action.bash.cache[%d].paths: %w", i, err)
			}
			paths = appendUnique(paths, cleaned)
		}
		out = append(out, BashCacheSpec{Key: key, RestoreKeys: restoreKeys, Paths: paths})
	}
	return out, nil
}

// ParseHashFilesPatterns parses the argument list of hashFiles('a', 'b').
func ParseHashFilesPatterns(args string) ([]string, error) {
	parts := strings.Split(args, ",")
	out := make([]string, 0, len(parts))
	for _, raw := range parts {
		s := strings.TrimSpace(raw)
		if len(s) < 2 || (s[0] != '\'' && s[0] != '"') || s[len(s)-1] != s[0] {
			return nil, fmt.Errorf("hashFiles argument %q must be a quoted path or glob", raw)
		}
		pat := strings.TrimSpace(s[1 : len(s)-1])
		if pat == "" || strings.Contains(pat, "..") || strings.ContainsAny(pat, "\r\n\x00") {
			return nil, fmt.Errorf("hashFiles pattern %q is invalid", pat)
		}
		out = append(out, pat)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("hashFiles requires at least one pattern")
	}
	return out, nil
}

func cleanCachePath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("invalid cache path %q", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("cache path %q must not contain ..", raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" || cleaned == "." || cleaned == ".." {
		return "", fmt.Errorf("cache path %q is too broad", raw)
	}
	for _, blocked := range []string{"/run/secrets", "/etc", "/proc", "/sys", "/dev"} {
		if cleaned == blocked || strings.HasPrefix(cleaned, blocked+"/") {
			return "", fmt.Errorf("cache path %q is not allowed", raw)
		}
	}
	return cleaned, nil
}

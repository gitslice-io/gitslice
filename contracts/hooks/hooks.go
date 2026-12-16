// Package hooks parses and matches .gitslice/hooks.yaml files that define
// local pre-create, pre-modify, and commit-msg hooks for Gitslice workspaces.
//
//	version: 1
//	hooks:
//	  - name: format-go
//	    events: [pre-create, pre-modify]
//	    paths: ["**/*.go"]
//	    run: "gofmt -w $GS_CHANGED_FILES"
//	    autofix: true
//	  - name: commit-msg-format
//	    events: [commit-msg]
//	    run: "echo \"$GS_MESSAGE\" | grep -qE '^(feat|fix|chore|docs):'"
//
// Patterns are doublestar globs relative to the folder that holds .gitslice.
// Hooks are read from the landed base snapshot and require explicit workspace
// trust (`gs hooks trust`) before execution.
package hooks

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gopkg.in/yaml.v3"
)

// ConfigName is the hooks config file inside a folder's .gitslice directory.
const ConfigName = ".gitslice/hooks.yaml"

// Event names a local workspace lifecycle point where hooks may run.
type Event string

const (
	EventPreCreate Event = "pre-create"
	EventPreModify Event = "pre-modify"
	EventCommitMsg Event = "commit-msg"
)

const (
	// DefaultTimeout is used when a hook omits timeout.
	DefaultTimeout = 60 * time.Second
	// MaxTimeout bounds per-hook execution time.
	MaxTimeout = 15 * time.Minute
)

var validHookName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Hook is one configured local hook entry.
type Hook struct {
	Name       string
	Events     []Event
	Paths      []string
	Run        string
	WorkingDir string
	Timeout    time.Duration
	Autofix    bool
}

// File is a parsed .gitslice/hooks.yaml bound to folder Dir (an absolute slice
// path such as /acme/app, or "" for repo root).
type File struct {
	Dir   string
	Hooks []Hook
}

// MatchedHook pairs a matched Hook with the folder Dir whose .gitslice/hooks.yaml
// defined it and the matched slice paths.
type MatchedHook struct {
	Dir          string
	Hook         Hook
	MatchedPaths []string
}

type rawHook struct {
	Name       string   `yaml:"name"`
	Events     []string `yaml:"events"`
	Paths      []string `yaml:"paths"`
	Run        string   `yaml:"run"`
	WorkingDir string   `yaml:"working_dir"`
	Timeout    string   `yaml:"timeout"`
	Autofix    bool     `yaml:"autofix"`
}

type rawFile struct {
	Version int       `yaml:"version"`
	Hooks   []rawHook `yaml:"hooks"`
}

type rawUnifiedSection struct {
	Hooks []rawHook `yaml:"hooks"`
}

// Parse reads a legacy .gitslice/hooks.yaml file for folder dir.
func Parse(dir string, data []byte) (*File, error) {
	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%s/%s: %w", strings.TrimSuffix(dir, "/"), ConfigName, err)
	}
	if raw.Version != 1 {
		return nil, fmt.Errorf("%s/%s: version must be 1", strings.TrimSuffix(dir, "/"), ConfigName)
	}
	return buildFile(dir, raw.Hooks)
}

// ParseConfig extracts and validates the hooks section from a unified
// .gitslice/config.yaml document for folder dir. Returns (nil, false, nil)
// when the hooks section is absent.
func ParseConfig(dir string, data []byte) (*File, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelope(data)
	if err != nil {
		return nil, false, err
	}
	if env.Hooks == nil {
		return nil, false, nil
	}
	f, err := ParseUnifiedNode(dir, env.Hooks)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// ParseUnifiedNode parses the raw YAML node of the top-level "hooks" section
// inside .gitslice/config.yaml. Accepts either a sequence of hooks or a mapping
// with a "hooks" key.
func ParseUnifiedNode(dir string, node *yaml.Node) (*File, error) {
	cfgLabel := strings.TrimSuffix(dir, "/") + "/" + gitslicecfg.UnifiedConfigPath
	resolved, err := gitslicecfg.CloneNodeWithoutAliases(node)
	if err != nil {
		return nil, fmt.Errorf("%s: hooks: %w", cfgLabel, err)
	}
	if resolved == nil || resolved.Kind == 0 {
		return buildFile(dir, nil)
	}
	switch resolved.Kind {
	case yaml.SequenceNode:
		var list []rawHook
		if err := gitslicecfg.DecodeNodeStrict(resolved, &list); err != nil {
			return nil, fmt.Errorf("%s: hooks: %w", cfgLabel, err)
		}
		return buildFile(dir, list)
	case yaml.MappingNode:
		var sec rawUnifiedSection
		if err := gitslicecfg.DecodeNodeStrict(resolved, &sec); err != nil {
			return nil, fmt.Errorf("%s: hooks: %w", cfgLabel, err)
		}
		return buildFile(dir, sec.Hooks)
	default:
		return nil, fmt.Errorf("%s: hooks must be a list of hooks or mapping", cfgLabel)
	}
}

// ParseFile parses either a unified .gitslice/config.yaml or legacy
// .gitslice/hooks.yaml based on configPath.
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
// .gitslice/hooks.yaml path.
func IsConfigPath(p string) bool {
	if gitslicecfg.IsUnifiedConfigPath(p) {
		return true
	}
	cleaned := path.Clean(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	return cleaned == ConfigName || strings.HasSuffix(cleaned, "/"+ConfigName)
}

// NewResolver creates a memoized Resolver[*File] that resolves the hooks
// section from .gitslice/config.yaml first, falling back to legacy
// .gitslice/hooks.yaml during transition.
func NewResolver(read gitslicecfg.ReadConfigFunc) *gitslicecfg.Resolver[*File] {
	return gitslicecfg.NewSectionResolver(ConfigName, read, ParseConfig, Parse)
}

func buildFile(dir string, rawHooks []rawHook) (*File, error) {
	out := &File{Dir: cleanFolder(dir)}
	seenNames := make(map[string]struct{}, len(rawHooks))
	for i, h := range rawHooks {
		name := strings.TrimSpace(h.Name)
		if !validHookName.MatchString(name) {
			return nil, fmt.Errorf("hook %d: name %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", i+1, h.Name)
		}
		if _, dup := seenNames[name]; dup {
			return nil, fmt.Errorf("hook %d: duplicate hook name %q", i+1, name)
		}
		seenNames[name] = struct{}{}

		cmd := strings.TrimSpace(h.Run)
		if cmd == "" {
			return nil, fmt.Errorf("hook %q: run is required", name)
		}
		if strings.ContainsRune(cmd, '\x00') {
			return nil, fmt.Errorf("hook %q: run contains NUL byte", name)
		}

		events := make([]Event, 0, len(h.Events))
		if len(h.Events) == 0 {
			events = []Event{EventPreCreate, EventPreModify}
		} else {
			seenEv := make(map[Event]struct{}, len(h.Events))
			for _, rawEv := range h.Events {
				ev, ok := ParseEvent(rawEv)
				if !ok {
					return nil, fmt.Errorf("hook %q: unknown event %q (expected pre-create, pre-modify, or commit-msg)", name, rawEv)
				}
				if _, dup := seenEv[ev]; dup {
					continue
				}
				seenEv[ev] = struct{}{}
				events = append(events, ev)
			}
		}

		paths := make([]string, 0, len(h.Paths))
		for _, p := range h.Paths {
			p = strings.TrimSpace(p)
			if p == "" || !doublestar.ValidatePattern(p) || strings.HasPrefix(p, "/") {
				return nil, fmt.Errorf("hook %q: invalid path glob %q (use relative globs such as **/*.go)", name, p)
			}
			paths = append(paths, p)
		}

		workDir := strings.TrimSpace(h.WorkingDir)
		if workDir != "" {
			cleanedWD := path.Clean(strings.ReplaceAll(workDir, "\\", "/"))
			if strings.HasPrefix(cleanedWD, "/") || cleanedWD == ".." || strings.HasPrefix(cleanedWD, "../") {
				return nil, fmt.Errorf("hook %q: working_dir %q must be a relative path inside the folder", name, h.WorkingDir)
			}
			if cleanedWD == "." {
				workDir = ""
			} else {
				workDir = cleanedWD
			}
		}

		timeout := DefaultTimeout
		if rawTimeout := strings.TrimSpace(h.Timeout); rawTimeout != "" {
			d, err := time.ParseDuration(rawTimeout)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("hook %q: invalid timeout %q (use a positive duration such as 30s or 2m)", name, h.Timeout)
			}
			if d > MaxTimeout {
				return nil, fmt.Errorf("hook %q: timeout %s exceeds maximum %s", name, d, MaxTimeout)
			}
			timeout = d
		}

		out.Hooks = append(out.Hooks, Hook{
			Name:       name,
			Events:     events,
			Paths:      paths,
			Run:        cmd,
			WorkingDir: workDir,
			Timeout:    timeout,
			Autofix:    h.Autofix,
		})
	}
	return out, nil
}

// ParseEvent parses a hook event string.
func ParseEvent(raw string) (Event, bool) {
	switch Event(strings.ToLower(strings.TrimSpace(raw))) {
	case EventPreCreate:
		return EventPreCreate, true
	case EventPreModify:
		return EventPreModify, true
	case EventCommitMsg:
		return EventCommitMsg, true
	default:
		return "", false
	}
}

// HasEvent reports whether h subscribes to event.
func (h Hook) HasEvent(event Event) bool {
	for _, ev := range h.Events {
		if ev == event {
			return true
		}
	}
	return false
}

// Match returns all hooks in f that match event and changedPaths (absolute
// slice paths such as /acme/app/main.go).
func (f *File) Match(event Event, changedPaths []string) []MatchedHook {
	if f == nil || len(f.Hooks) == 0 {
		return nil
	}
	var scoped []struct {
		full string
		rel  string
	}
	for _, p := range changedPaths {
		rel, ok := relToFolder(f.Dir, p)
		if !ok {
			continue
		}
		scoped = append(scoped, struct {
			full string
			rel  string
		}{full: p, rel: rel})
	}

	var matched []MatchedHook
	for _, h := range f.Hooks {
		if !h.HasEvent(event) {
			continue
		}
		if len(h.Paths) == 0 {
			if event == EventCommitMsg {
				// commit-msg without path filters runs even if no files in this folder changed
				// (as long as the hooks.yaml governs the workspace or any changed path).
				if len(scoped) > 0 || len(changedPaths) == 0 {
					var paths []string
					for _, s := range scoped {
						paths = append(paths, s.full)
					}
					matched = append(matched, MatchedHook{Dir: f.Dir, Hook: h, MatchedPaths: paths})
				}
				continue
			}
			if len(scoped) == 0 {
				continue
			}
			paths := make([]string, 0, len(scoped))
			for _, s := range scoped {
				paths = append(paths, s.full)
			}
			matched = append(matched, MatchedHook{Dir: f.Dir, Hook: h, MatchedPaths: paths})
			continue
		}
		var paths []string
		for _, s := range scoped {
			for _, pat := range h.Paths {
				if ok, _ := doublestar.Match(pat, s.rel); ok {
					paths = append(paths, s.full)
					break
				}
			}
		}
		if len(paths) > 0 {
			matched = append(matched, MatchedHook{Dir: f.Dir, Hook: h, MatchedPaths: paths})
		}
	}
	return matched
}

func cleanFolder(dir string) string {
	dir = strings.TrimSpace(strings.ReplaceAll(dir, "\\", "/"))
	if dir == "" || dir == "." || dir == "/" {
		return ""
	}
	dir = path.Clean(dir)
	if dir == "." || dir == "/" {
		return ""
	}
	return strings.TrimSuffix(dir, "/")
}

func relToFolder(folder, fullPath string) (string, bool) {
	cleaned := strings.TrimSpace(strings.ReplaceAll(fullPath, "\\", "/"))
	if cleaned == "" {
		return "", false
	}
	cleaned = path.Clean(cleaned)
	if folder == "" {
		return strings.TrimPrefix(cleaned, "/"), true
	}
	prefix := folder + "/"
	if !strings.HasPrefix(cleaned, prefix) {
		return "", false
	}
	rel := strings.TrimPrefix(cleaned, prefix)
	if rel == "" {
		return "", false
	}
	return rel, true
}

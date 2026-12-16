// Package agentconfig parses and validates .gitslice/agent.yaml files that
// declare slice-level agent harness configuration: extra guides, ignore globs,
// fast local verification commands, recommended skill paths, MCP hints, and
// target coding agent harnesses (claude, codex, agy, opencode, pi).
//
//	version: 1
//	harnesses: [claude, codex, agy, opencode, pi]
//	guides:
//	  - docs/architecture.md
//	ignore:
//	  - "**/*.pb.go"
//	  - "web/dist/**"
//	verify:
//	  - name: unit
//	    run: "go test ./internal/..."
//	skills:
//	  - skills/gitslice/SKILL.md
//	mcp:
//	  enabled: true
//	  endpoint: https://gitslice.io/mcp
package agentconfig

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gopkg.in/yaml.v3"
)

// ConfigName is the agent harness config file inside a folder's .gitslice directory.
const ConfigName = ".gitslice/agent.yaml"

// Supported harness identifiers for skill and settings projection.
const (
	HarnessClaude   = "claude"
	HarnessCodex    = "codex"
	HarnessAGY      = "agy"
	HarnessOpenCode = "opencode"
	HarnessPi       = "pi"
)

// AllHarnesses lists all supported coding agent harnesses in canonical order.
var AllHarnesses = []string{
	HarnessClaude,
	HarnessCodex,
	HarnessAGY,
	HarnessOpenCode,
	HarnessPi,
}

var validVerifyName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// VerifyCommand is one fast scoped verification command recommended to agents.
type VerifyCommand struct {
	Name       string
	Run        string
	WorkingDir string
}

// MCPConfig describes MCP server guidance for agents working in this folder.
type MCPConfig struct {
	Enabled  bool
	Endpoint string
	Slice    string
}

// File is a parsed .gitslice/agent.yaml bound to folder Dir (an absolute slice
// path such as /acme/app, or "" for repo root).
type File struct {
	Dir       string
	Guides    []string
	Ignore    []string
	Verify    []VerifyCommand
	Skills    []string
	MCP       *MCPConfig
	Harnesses []string
}

// HarnessSkillDirs returns the project-relative skill directory paths for a
// canonical harness identifier.
func HarnessSkillDirs(harness string) []string {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case HarnessClaude:
		return []string{".claude/skills"}
	case HarnessCodex:
		return []string{".agents/skills", ".codex/skills"}
	case HarnessAGY:
		return []string{".agent/skills"}
	case HarnessOpenCode:
		return []string{".opencode/skills"}
	case HarnessPi:
		return []string{".pi/skills"}
	default:
		return nil
	}
}

// NormalizeHarnesses validates and expands a list of harness identifiers
// (supporting "all" as shorthand for all supported harnesses).
func NormalizeHarnesses(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(AllHarnesses))
	out := make([]string, 0, len(raw))
	add := func(h string) {
		if _, ok := seen[h]; ok {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	for _, entry := range raw {
		v := strings.ToLower(strings.TrimSpace(entry))
		switch v {
		case "all":
			for _, h := range AllHarnesses {
				add(h)
			}
		case HarnessClaude, HarnessCodex, HarnessAGY, HarnessOpenCode, HarnessPi:
			add(v)
		case "antigravity":
			add(HarnessAGY)
		default:
			return nil, fmt.Errorf("unknown harness %q (expected claude, codex, agy, opencode, pi, or all)", entry)
		}
	}
	return out, nil
}

type rawVerifyEntry struct {
	Name       string `yaml:"name"`
	Run        string `yaml:"run"`
	WorkingDir string `yaml:"working_dir"`
}

func (r *rawVerifyEntry) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var cmd string
		if err := value.Decode(&cmd); err != nil {
			return err
		}
		r.Run = cmd
		return nil
	case yaml.MappingNode:
		type plain rawVerifyEntry
		var p plain
		buf, err := yaml.Marshal(value)
		if err != nil {
			return err
		}
		dec := yaml.NewDecoder(bytes.NewReader(buf))
		dec.KnownFields(true)
		if err := dec.Decode(&p); err != nil {
			return err
		}
		*r = rawVerifyEntry(p)
		return nil
	default:
		return fmt.Errorf("verify entry must be a command string or mapping (line %d)", value.Line)
	}
}

type rawMCPConfig struct {
	Enabled  *bool  `yaml:"enabled"`
	Endpoint string `yaml:"endpoint"`
	Slice    string `yaml:"slice"`
	set      bool
}

func (r *rawMCPConfig) UnmarshalYAML(value *yaml.Node) error {
	r.set = true
	switch value.Kind {
	case yaml.ScalarNode:
		if value.Tag == "!!bool" {
			var b bool
			if err := value.Decode(&b); err != nil {
				return err
			}
			r.Enabled = &b
			return nil
		}
		if value.Tag == "!!str" {
			var ep string
			if err := value.Decode(&ep); err != nil {
				return err
			}
			t := true
			r.Enabled = &t
			r.Endpoint = ep
			return nil
		}
		return fmt.Errorf("mcp must be a boolean, endpoint string, or mapping (line %d)", value.Line)
	case yaml.MappingNode:
		type plain struct {
			Enabled  *bool  `yaml:"enabled"`
			Endpoint string `yaml:"endpoint"`
			Slice    string `yaml:"slice"`
		}
		var p plain
		buf, err := yaml.Marshal(value)
		if err != nil {
			return err
		}
		dec := yaml.NewDecoder(bytes.NewReader(buf))
		dec.KnownFields(true)
		if err := dec.Decode(&p); err != nil {
			return err
		}
		r.Enabled = p.Enabled
		r.Endpoint = p.Endpoint
		r.Slice = p.Slice
		return nil
	default:
		return fmt.Errorf("mcp must be a boolean, endpoint string, or mapping (line %d)", value.Line)
	}
}

type rawSection struct {
	Guides    []string         `yaml:"guides"`
	Ignore    []string         `yaml:"ignore"`
	Verify    []rawVerifyEntry `yaml:"verify"`
	Skills    []string         `yaml:"skills"`
	MCP       *rawMCPConfig    `yaml:"mcp"`
	Harnesses []string         `yaml:"harnesses"`
}

type rawFile struct {
	Version   int              `yaml:"version"`
	Guides    []string         `yaml:"guides"`
	Ignore    []string         `yaml:"ignore"`
	Verify    []rawVerifyEntry `yaml:"verify"`
	Skills    []string         `yaml:"skills"`
	MCP       *rawMCPConfig    `yaml:"mcp"`
	Harnesses []string         `yaml:"harnesses"`
}

// Parse reads and validates a legacy .gitslice/agent.yaml file for folder dir.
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
	return buildFile(dir, rawSection{
		Guides:    raw.Guides,
		Ignore:    raw.Ignore,
		Verify:    raw.Verify,
		Skills:    raw.Skills,
		MCP:       raw.MCP,
		Harnesses: raw.Harnesses,
	})
}

// ParseConfig extracts and validates the agent section from a unified
// .gitslice/config.yaml document for folder dir. Returns (nil, false, nil)
// when the agent section is absent.
func ParseConfig(dir string, data []byte) (*File, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelope(data)
	if err != nil {
		return nil, false, err
	}
	if env.Agent == nil {
		return nil, false, nil
	}
	f, err := ParseUnifiedNode(dir, env.Agent)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// ParseUnifiedNode parses the raw YAML node of the top-level "agent" section
// inside .gitslice/config.yaml.
func ParseUnifiedNode(dir string, node *yaml.Node) (*File, error) {
	cfgLabel := strings.TrimSuffix(dir, "/") + "/" + gitslicecfg.UnifiedConfigPath
	resolved, err := gitslicecfg.CloneNodeWithoutAliases(node)
	if err != nil {
		return nil, fmt.Errorf("%s: agent: %w", cfgLabel, err)
	}
	if resolved == nil || resolved.Kind == 0 {
		return buildFile(dir, rawSection{})
	}
	if resolved.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: agent must be a mapping", cfgLabel)
	}
	var sec rawSection
	if err := gitslicecfg.DecodeNodeStrict(resolved, &sec); err != nil {
		return nil, fmt.Errorf("%s: agent: %w", cfgLabel, err)
	}
	return buildFile(dir, sec)
}

// ParseFile parses either a unified .gitslice/config.yaml or legacy
// .gitslice/agent.yaml based on configPath.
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
// .gitslice/agent.yaml path.
func IsConfigPath(p string) bool {
	if gitslicecfg.IsUnifiedConfigPath(p) {
		return true
	}
	cleaned := path.Clean(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	return cleaned == ConfigName || strings.HasSuffix(cleaned, "/"+ConfigName)
}

// NewResolver creates a memoized Resolver[*File] that resolves the agent
// section from .gitslice/config.yaml first, falling back to legacy
// .gitslice/agent.yaml during transition.
func NewResolver(read gitslicecfg.ReadConfigFunc) *gitslicecfg.Resolver[*File] {
	return gitslicecfg.NewSectionResolver(ConfigName, read, ParseConfig, Parse)
}

func buildFile(dir string, raw rawSection) (*File, error) {
	out := &File{
		Dir: cleanFolder(dir),
	}

	guides, err := parseRelativePaths("guides", raw.Guides)
	if err != nil {
		return nil, err
	}
	out.Guides = guides

	ignoreSeen := make(map[string]struct{}, len(raw.Ignore))
	for _, rawGlob := range raw.Ignore {
		p := strings.TrimSpace(rawGlob)
		if p == "" || strings.ContainsRune(p, '\x00') || strings.HasPrefix(p, "/") || hasParentTraversal(p) || !doublestar.ValidatePattern(p) {
			return nil, fmt.Errorf("ignore: invalid path glob %q (use relative globs such as **/*.pb.go)", rawGlob)
		}
		if _, dup := ignoreSeen[p]; dup {
			continue
		}
		ignoreSeen[p] = struct{}{}
		out.Ignore = append(out.Ignore, p)
	}

	seenVerifyNames := make(map[string]struct{}, len(raw.Verify))
	for i, v := range raw.Verify {
		name := strings.TrimSpace(v.Name)
		if name != "" {
			if !validVerifyName.MatchString(name) {
				return nil, fmt.Errorf("verify[%d]: name %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", i, v.Name)
			}
			if _, dup := seenVerifyNames[name]; dup {
				return nil, fmt.Errorf("verify[%d]: duplicate verify command name %q", i, name)
			}
			seenVerifyNames[name] = struct{}{}
		}
		cmd := strings.TrimSpace(v.Run)
		if cmd == "" {
			return nil, fmt.Errorf("verify[%d]: run command is required", i)
		}
		if strings.ContainsRune(cmd, '\x00') {
			return nil, fmt.Errorf("verify[%d]: run command contains NUL byte", i)
		}
		workDir := strings.TrimSpace(v.WorkingDir)
		if workDir != "" {
			cleanedWD := path.Clean(strings.ReplaceAll(workDir, "\\", "/"))
			if strings.HasPrefix(cleanedWD, "/") || cleanedWD == ".." || strings.HasPrefix(cleanedWD, "../") {
				return nil, fmt.Errorf("verify[%d]: working_dir %q must be a relative path inside the folder", i, v.WorkingDir)
			}
			if cleanedWD == "." {
				workDir = ""
			} else {
				workDir = cleanedWD
			}
		}
		out.Verify = append(out.Verify, VerifyCommand{
			Name:       name,
			Run:        cmd,
			WorkingDir: workDir,
		})
	}

	skills, err := parseRelativePaths("skills", raw.Skills)
	if err != nil {
		return nil, err
	}
	out.Skills = skills

	if raw.MCP != nil && raw.MCP.set {
		enabled := true
		if raw.MCP.Enabled != nil {
			enabled = *raw.MCP.Enabled
		}
		endpoint := strings.TrimSpace(raw.MCP.Endpoint)
		if endpoint != "" {
			lower := strings.ToLower(endpoint)
			if lower != "stdio" && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
				return nil, fmt.Errorf("mcp.endpoint %q must be \"stdio\" or an http(s):// URL", raw.MCP.Endpoint)
			}
		}
		sliceRef := strings.TrimSpace(raw.MCP.Slice)
		if strings.ContainsRune(sliceRef, '\x00') {
			return nil, fmt.Errorf("mcp.slice contains NUL byte")
		}
		out.MCP = &MCPConfig{
			Enabled:  enabled,
			Endpoint: endpoint,
			Slice:    sliceRef,
		}
	}

	if len(raw.Harnesses) > 0 {
		harnesses, err := NormalizeHarnesses(raw.Harnesses)
		if err != nil {
			return nil, fmt.Errorf("harnesses: %w", err)
		}
		out.Harnesses = harnesses
	}

	return out, nil
}

func parseRelativePaths(field string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(strings.ReplaceAll(item, "\\", "/"))
		if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || strings.HasPrefix(trimmed, "/") {
			return nil, fmt.Errorf("%s: path %q must be a non-empty relative path inside the folder", field, item)
		}
		cleaned := path.Clean(trimmed)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return nil, fmt.Errorf("%s: path %q must stay inside the folder", field, item)
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	return out, nil
}

func hasParentTraversal(p string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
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

package gitslicecfg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// UnifiedConfigName is the unified config filename inside .gitslice/.
	UnifiedConfigName = "config.yaml"
	// UnifiedConfigPath is the folder-relative path to the unified config file.
	UnifiedConfigPath = ".gitslice/config.yaml"
	// AutomationsSplitDir is the folder-relative directory for split automation files.
	AutomationsSplitDir = ".gitslice/automations"
	// WorkflowsDir is the folder-relative directory for standalone workflow files.
	WorkflowsDir = ".gitslice/workflows"
)

// Supported top-level section keys in .gitslice/config.yaml.
const (
	SectionOwners      = "owners"
	SectionMerge       = "merge"
	SectionCache       = "cache"
	SectionHooks       = "hooks"
	SectionAgent       = "agent"
	SectionSchemas     = "schemas"
	SectionDefaults    = "defaults"
	SectionServices    = "services"
	SectionChecks      = "checks"
	SectionAutomations = "automations"
)

const (
	maxYAMLAliasDepth = 32
	maxYAMLAliasNodes = 10000
)

// UnifiedEnvelope holds the raw top-level YAML section nodes of a
// .gitslice/config.yaml file after verifying version == 1 and rejecting
// unknown top-level keys.
type UnifiedEnvelope struct {
	Version     int
	Owners      *yaml.Node
	Merge       *yaml.Node
	Cache       *yaml.Node
	Hooks       *yaml.Node
	Agent       *yaml.Node
	Schemas     *yaml.Node
	Defaults    *yaml.Node
	Services    *yaml.Node
	Checks      *yaml.Node
	Automations *yaml.Node
}

type rawUnifiedEnvelope struct {
	Version     *int      `yaml:"version"`
	Owners      yaml.Node `yaml:"owners"`
	Merge       yaml.Node `yaml:"merge"`
	Cache       yaml.Node `yaml:"cache"`
	Hooks       yaml.Node `yaml:"hooks"`
	Agent       yaml.Node `yaml:"agent"`
	Schemas     yaml.Node `yaml:"schemas"`
	Defaults    yaml.Node `yaml:"defaults"`
	Services    yaml.Node `yaml:"services"`
	Checks      yaml.Node `yaml:"checks"`
	Automations yaml.Node `yaml:"automations"`
}

// ParseUnifiedEnvelope parses a .gitslice/config.yaml document, validating
// version == 1 and rejecting unknown top-level keys. Individual section nodes
// are returned as raw *yaml.Node values for section parsers to validate.
func ParseUnifiedEnvelope(data []byte) (*UnifiedEnvelope, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%s: empty config file", UnifiedConfigPath)
	}
	var raw rawUnifiedEnvelope
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%s: %w", UnifiedConfigPath, err)
	}
	if raw.Version == nil {
		return nil, fmt.Errorf("%s: version is required (must be 1)", UnifiedConfigPath)
	}
	if *raw.Version != 1 {
		return nil, fmt.Errorf("%s: version must be 1", UnifiedConfigPath)
	}
	return &UnifiedEnvelope{
		Version:     *raw.Version,
		Owners:      presentOrNil(&raw.Owners),
		Merge:       presentOrNil(&raw.Merge),
		Cache:       presentOrNil(&raw.Cache),
		Hooks:       presentOrNil(&raw.Hooks),
		Agent:       presentOrNil(&raw.Agent),
		Schemas:     presentOrNil(&raw.Schemas),
		Defaults:    presentOrNil(&raw.Defaults),
		Services:    presentOrNil(&raw.Services),
		Checks:      presentOrNil(&raw.Checks),
		Automations: presentOrNil(&raw.Automations),
	}, nil
}

// NodeIsPresent reports whether n represents a non-null YAML value.
func NodeIsPresent(n *yaml.Node) bool {
	if n == nil || n.Kind == 0 {
		return false
	}
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		return NodeIsPresent(n.Alias)
	}
	if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
		return false
	}
	return true
}

func presentOrNil(n *yaml.Node) *yaml.Node {
	if !NodeIsPresent(n) {
		return nil
	}
	return n
}

// CloneNodeWithoutAliases recursively resolves YAML aliases while enforcing
// nesting depth and total node limits against alias expansion bombs.
func CloneNodeWithoutAliases(n *yaml.Node) (*yaml.Node, error) {
	count := 0
	return cloneNodeWithoutAliases(n, 0, &count)
}

func cloneNodeWithoutAliases(n *yaml.Node, depth int, count *int) (*yaml.Node, error) {
	if n == nil {
		return nil, nil
	}
	if depth > maxYAMLAliasDepth {
		return nil, fmt.Errorf("yaml alias nesting exceeds %d levels", maxYAMLAliasDepth)
	}
	*count++
	if *count > maxYAMLAliasNodes {
		return nil, fmt.Errorf("yaml node count exceeds %d", maxYAMLAliasNodes)
	}
	if n.Kind == yaml.AliasNode {
		if n.Alias == nil {
			return nil, fmt.Errorf("unresolved yaml alias %q", n.Value)
		}
		return cloneNodeWithoutAliases(n.Alias, depth+1, count)
	}
	cp := *n
	cp.Anchor = ""
	cp.HeadComment = ""
	cp.LineComment = ""
	cp.FootComment = ""
	if len(n.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(n.Content))
		for i, child := range n.Content {
			resolved, err := cloneNodeWithoutAliases(child, depth+1, count)
			if err != nil {
				return nil, err
			}
			cp.Content[i] = resolved
		}
	}
	return &cp, nil
}

// MarshalNode resolves YAML aliases in n and marshals it to YAML bytes.
func MarshalNode(n *yaml.Node) ([]byte, error) {
	if n == nil || n.Kind == 0 {
		return nil, nil
	}
	resolved, err := CloneNodeWithoutAliases(n)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(resolved); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeNodeStrict decodes a single yaml.Node into dst with KnownFields(true)
// enforced at every nesting depth (yaml.Node.Decode does not enforce KnownFields).
func DecodeNodeStrict(n *yaml.Node, dst any) error {
	if n == nil || n.Kind == 0 {
		return nil
	}
	buf, err := MarshalNode(n)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(buf))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

// IsUnifiedConfigPath reports whether p names a .gitslice/config.yaml file.
func IsUnifiedConfigPath(p string) bool {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return false
	}
	return path.Base(cleaned) == UnifiedConfigName && path.Base(path.Dir(cleaned)) == ".gitslice"
}

// IsAutomationSplitPath reports whether p names a direct YAML child inside
// .gitslice/automations/ (such as ".gitslice/automations/ci.yaml" or
// "/acme/app/.gitslice/automations/deploy.yml").
func IsAutomationSplitPath(p string) bool {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return false
	}
	base := path.Base(cleaned)
	ext := strings.ToLower(path.Ext(base))
	if ext != ".yaml" && ext != ".yml" {
		return false
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" || stem == "." || stem == ".." {
		return false
	}
	parent := path.Dir(cleaned)
	if path.Base(parent) != "automations" {
		return false
	}
	grandparent := path.Dir(parent)
	return path.Base(grandparent) == ".gitslice"
}

// AutomationSplitDir extracts the enclosing folder path (e.g. "/acme/app" or
// "") from a split automation path like "/acme/app/.gitslice/automations/ci.yaml".
func AutomationSplitDir(configPath string) string {
	cleaned := cleanSlashPath(configPath)
	if !IsAutomationSplitPath(cleaned) {
		return ""
	}
	gitsliceDir := path.Dir(path.Dir(cleaned))
	folder := path.Dir(gitsliceDir)
	if folder == "." {
		return ""
	}
	return folder
}

// AutomationSplitName extracts the file stem (without .yaml/.yml) from a split
// automation path like "/acme/app/.gitslice/automations/deploy.yaml" -> "deploy".
func AutomationSplitName(configPath string) string {
	cleaned := cleanSlashPath(configPath)
	base := path.Base(cleaned)
	return strings.TrimSuffix(base, path.Ext(base))
}

// IsWorkflowPath reports whether p names a direct YAML child inside
// .gitslice/workflows/ (such as ".gitslice/workflows/deploy.yaml" or
// "/acme/app/.gitslice/workflows/nightly.yml").
func IsWorkflowPath(p string) bool {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return false
	}
	base := path.Base(cleaned)
	ext := strings.ToLower(path.Ext(base))
	if ext != ".yaml" && ext != ".yml" {
		return false
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" || stem == "." || stem == ".." {
		return false
	}
	parent := path.Dir(cleaned)
	if path.Base(parent) != "workflows" {
		return false
	}
	grandparent := path.Dir(parent)
	return path.Base(grandparent) == ".gitslice"
}

// WorkflowDir extracts the enclosing folder path (e.g. "/acme/app" or "") from
// a standalone workflow path like "/acme/app/.gitslice/workflows/deploy.yaml".
func WorkflowDir(configPath string) string {
	cleaned := cleanSlashPath(configPath)
	if !IsWorkflowPath(cleaned) {
		return ""
	}
	gitsliceDir := path.Dir(path.Dir(cleaned))
	folder := path.Dir(gitsliceDir)
	if folder == "." {
		return ""
	}
	return folder
}

// WorkflowName extracts the file stem (without .yaml/.yml) from a standalone
// workflow path like "/acme/app/.gitslice/workflows/deploy.yaml" -> "deploy".
func WorkflowName(configPath string) string {
	cleaned := cleanSlashPath(configPath)
	base := path.Base(cleaned)
	return strings.TrimSuffix(base, path.Ext(base))
}

// ConfigPathForDir joins dir with .gitslice/<filename> (normalizing filename
// whether or not it already carries a ".gitslice/" prefix).
func ConfigPathForDir(dir, filename string) string {
	rel := normalizeConfigRel(filename)
	if rel == "" {
		return ""
	}
	d := strings.TrimSpace(strings.ReplaceAll(dir, "\\", "/"))
	if d == "" || d == "." {
		return rel
	}
	if d == "/" {
		return "/" + rel
	}
	return path.Join(d, rel)
}

func cleanSlashPath(p string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if trimmed == "" {
		return ""
	}
	return path.Clean(trimmed)
}

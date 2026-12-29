// Package fileschema parses .gitslice/schemas.yaml rules and validates JSON,
// YAML, and Markdown YAML frontmatter files against JSON Schema definitions.
package fileschema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gopkg.in/yaml.v3"
)

// ConfigPath is the folder-relative path to a directory's file-schema rules.
const ConfigPath = ".gitslice/schemas.yaml"

// Config represents a parsed .gitslice/schemas.yaml file.
type Config struct {
	Version int    `yaml:"version"`
	Rules   []Rule `yaml:"rules"`
}

type rawUnifiedSection struct {
	Rules []Rule `yaml:"rules"`
}

// Rule binds path globs (relative to the folder owning .gitslice/schemas.yaml)
// to a JSON Schema file for document or Markdown frontmatter validation.
type Rule struct {
	Paths             []string `yaml:"paths"`
	Schema            string   `yaml:"schema,omitempty"`
	FrontmatterSchema string   `yaml:"frontmatter_schema,omitempty"`
}

// Violation describes a single schema validation failure at a JSON pointer path.
type Violation struct {
	File     string `json:"file"`
	Field    string `json:"field,omitempty"`
	RulePath string `json:"rule_path,omitempty"`
	Message  string `json:"message"`
}

func (v Violation) Error() string {
	if v.Field != "" {
		return fmt.Sprintf("%s (%s): %s", v.File, v.Field, v.Message)
	}
	return fmt.Sprintf("%s: %s", v.File, v.Message)
}

// ParseConfig parses and validates a legacy .gitslice/schemas.yaml document.
func ParseConfig(raw []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ConfigPath, err)
	}
	if cfg.Version != 1 {
		return nil, fmt.Errorf("%s: unsupported version %d (must be 1)", ConfigPath, cfg.Version)
	}
	return validateConfig(ConfigPath, cfg.Rules)
}

// ParseUnifiedConfig extracts and validates the schemas section from a unified
// .gitslice/config.yaml document. Returns (nil, false, nil) when the schemas
// section is absent.
func ParseUnifiedConfig(raw []byte) (*Config, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelope(raw)
	if err != nil {
		return nil, false, err
	}
	if env.Schemas == nil {
		return nil, false, nil
	}
	cfg, err := ParseUnifiedNode(env.Schemas)
	if err != nil {
		return nil, false, err
	}
	return cfg, true, nil
}

// ParseUnifiedConfigForRead extracts the schemas section from a landed
// .gitslice/config.yaml, tolerating legacy version: 1 files so existing
// repositories can submit version: 2 migrations.
func ParseUnifiedConfigForRead(raw []byte) (*Config, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelopeForRead(raw)
	if err != nil {
		return nil, false, err
	}
	if env.Schemas == nil {
		return nil, false, nil
	}
	cfg, err := ParseUnifiedNode(env.Schemas)
	if err != nil {
		return nil, false, err
	}
	return cfg, true, nil
}

// ParseUnifiedNode parses the raw YAML node of the top-level "schemas" section
// inside .gitslice/config.yaml. Accepts either a sequence of rules or a mapping
// with a "rules" key.
func ParseUnifiedNode(node *yaml.Node) (*Config, error) {
	resolved, err := gitslicecfg.CloneNodeWithoutAliases(node)
	if err != nil {
		return nil, fmt.Errorf("%s: schemas: %w", gitslicecfg.UnifiedConfigPath, err)
	}
	if resolved == nil || resolved.Kind == 0 {
		return validateConfig(gitslicecfg.UnifiedConfigPath, nil)
	}
	switch resolved.Kind {
	case yaml.SequenceNode:
		var rules []Rule
		if err := gitslicecfg.DecodeNodeStrict(resolved, &rules); err != nil {
			return nil, fmt.Errorf("%s: schemas: %w", gitslicecfg.UnifiedConfigPath, err)
		}
		return validateConfig(gitslicecfg.UnifiedConfigPath, rules)
	case yaml.MappingNode:
		var sec rawUnifiedSection
		if err := gitslicecfg.DecodeNodeStrict(resolved, &sec); err != nil {
			return nil, fmt.Errorf("%s: schemas: %w", gitslicecfg.UnifiedConfigPath, err)
		}
		return validateConfig(gitslicecfg.UnifiedConfigPath, sec.Rules)
	default:
		return nil, fmt.Errorf("%s: schemas must be a list of rules or a mapping", gitslicecfg.UnifiedConfigPath)
	}
}

// ParseFile parses the schemas section from a unified .gitslice/config.yaml.
func ParseFile(configPath string, raw []byte) (*Config, bool, error) {
	if !gitslicecfg.IsUnifiedConfigPath(configPath) {
		return nil, false, fmt.Errorf("unsupported schemas config path %q (use %s)", configPath, gitslicecfg.UnifiedConfigPath)
	}
	return ParseUnifiedConfig(raw)
}

// IsConfigPath reports whether p is a unified .gitslice/config.yaml path.
func IsConfigPath(p string) bool {
	return gitslicecfg.IsUnifiedConfigPath(p)
}

// NewResolver creates a memoized Resolver[*Config] that resolves the schemas
// section strictly from .gitslice/config.yaml.
func NewResolver(read gitslicecfg.ReadConfigFunc) *gitslicecfg.Resolver[*Config] {
	return gitslicecfg.NewSectionResolver(
		read,
		func(_ string, data []byte) (*Config, bool, error) {
			return ParseUnifiedConfigForRead(data)
		},
	)
}

func validateConfig(label string, rules []Rule) (*Config, error) {
	cfg := &Config{
		Version: 1,
		Rules:   rules,
	}
	for i, r := range cfg.Rules {
		if len(r.Paths) == 0 {
			return nil, fmt.Errorf("%s: rules[%d].paths must be non-empty", label, i)
		}
		for _, p := range r.Paths {
			if strings.TrimSpace(p) == "" {
				return nil, fmt.Errorf("%s: rules[%d].paths contains an empty glob", label, i)
			}
			if _, err := doublestar.Match(p, "a"); err != nil {
				return nil, fmt.Errorf("%s: rules[%d] invalid glob %q: %w", label, i, p, err)
			}
		}
		if strings.TrimSpace(r.Schema) == "" && strings.TrimSpace(r.FrontmatterSchema) == "" {
			return nil, fmt.Errorf("%s: rules[%d] must set schema or frontmatter_schema", label, i)
		}
		if strings.TrimSpace(r.Schema) != "" && strings.TrimSpace(r.FrontmatterSchema) != "" {
			return nil, fmt.Errorf("%s: rules[%d] cannot set both schema and frontmatter_schema", label, i)
		}
		schemaRef := strings.TrimSpace(r.Schema)
		if schemaRef == "" {
			schemaRef = strings.TrimSpace(r.FrontmatterSchema)
		}
		if _, err := ResolveConfinedSchemaPath("/", schemaRef); err != nil {
			return nil, fmt.Errorf("%s: rules[%d]: %w", label, i, err)
		}
	}
	return cfg, nil
}

// MatchingRules returns every rule in cfg whose path globs match relPath
// (relative to the folder owning .gitslice/schemas.yaml).
func (c *Config) MatchingRules(relPath string) []Rule {
	if c == nil {
		return nil
	}
	rel := strings.TrimLeft(path.Clean("/"+strings.TrimSpace(relPath)), "/")
	var matched []Rule
	for _, r := range c.Rules {
		for _, glob := range r.Paths {
			ok, err := doublestar.Match(strings.TrimLeft(glob, "/"), rel)
			if err == nil && ok {
				matched = append(matched, r)
				break
			}
		}
	}
	return matched
}

// ResolveConfinedSchemaPath validates rawSchemaPath as a safe path relative
// to ownerFolder (rejecting leading slashes, backslashes, NUL bytes, and '..'
// traversal) and returns the normalized path inside ownerFolder.
func ResolveConfinedSchemaPath(ownerFolder, rawSchemaPath string) (string, error) {
	p := strings.TrimSpace(rawSchemaPath)
	if p == "" {
		return "", fmt.Errorf("schema path must not be empty")
	}
	if strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("schema path %q contains invalid characters", rawSchemaPath)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("schema path %q must be relative to the folder owning %s", rawSchemaPath, ConfigPath)
	}
	cleanedRel := path.Clean(strings.TrimPrefix(p, "./"))
	if cleanedRel == "" || cleanedRel == "." || cleanedRel == ".." || strings.HasPrefix(cleanedRel, "../") || strings.Contains(cleanedRel, "/../") {
		return "", fmt.Errorf("schema path %q escapes the folder owning %s", rawSchemaPath, ConfigPath)
	}
	cleanOwner := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(ownerFolder), "/"))
	joined := path.Clean(strings.TrimRight(cleanOwner, "/") + "/" + cleanedRel)
	if cleanOwner != "/" && !strings.HasPrefix(joined, cleanOwner+"/") {
		return "", fmt.Errorf("schema path %q escapes folder %s", rawSchemaPath, ownerFolder)
	}
	return joined, nil
}

// ResolveSchemaPath resolves a rule's schema path relative to ownerFolder
// (canonical folder path like "/acme/specs"), returning "" if the path escapes
// ownerFolder.
func ResolveSchemaPath(ownerFolder, rawSchemaPath string) string {
	resolved, err := ResolveConfinedSchemaPath(ownerFolder, rawSchemaPath)
	if err != nil {
		return ""
	}
	return resolved
}

// ExtractMarkdownFrontmatter extracts leading YAML frontmatter delimited by
// `---` lines from a Markdown document.
func ExtractMarkdownFrontmatter(content []byte) (map[string]any, bool, error) {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") && text != "---" {
		return nil, false, nil
	}
	rest := text[4:]
	lines := strings.Split(rest, "\n")
	endIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return nil, false, fmt.Errorf("unterminated YAML frontmatter (missing closing '---')")
	}
	fmText := strings.Join(lines[:endIdx], "\n")
	var raw any
	if err := yaml.Unmarshal([]byte(fmText), &raw); err != nil {
		return nil, true, fmt.Errorf("invalid YAML frontmatter: %w", err)
	}
	if raw == nil {
		return map[string]any{}, true, nil
	}
	norm := normalizeYAMLValue(raw)
	obj, ok := norm.(map[string]any)
	if !ok {
		return nil, true, fmt.Errorf("YAML frontmatter must be a mapping/object")
	}
	return obj, true, nil
}

// ValidateFile validates content for filePath against schemaJSON using rule.
func ValidateFile(rule Rule, schemaJSON []byte, filePath string, content []byte) []Violation {
	var schema map[string]any
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		return []Violation{{File: filePath, Message: fmt.Sprintf("invalid JSON schema: %v", err)}}
	}
	if strings.TrimSpace(rule.FrontmatterSchema) != "" {
		fm, found, err := ExtractMarkdownFrontmatter(content)
		if err != nil {
			return []Violation{{File: filePath, RulePath: rule.FrontmatterSchema, Message: err.Error()}}
		}
		if !found {
			return []Violation{{File: filePath, RulePath: rule.FrontmatterSchema, Message: "missing required YAML frontmatter ('---' block)"}}
		}
		return validateNode(filePath, rule.FrontmatterSchema, "", schema, fm)
	}

	ext := strings.ToLower(path.Ext(filePath))
	var doc any
	if ext == ".json" {
		if err := json.Unmarshal(content, &doc); err != nil {
			return []Violation{{File: filePath, RulePath: rule.Schema, Message: fmt.Sprintf("invalid JSON: %v", err)}}
		}
	} else {
		var raw any
		if err := yaml.Unmarshal(content, &raw); err != nil {
			return []Violation{{File: filePath, RulePath: rule.Schema, Message: fmt.Sprintf("invalid YAML: %v", err)}}
		}
		doc = normalizeYAMLValue(raw)
	}
	return validateNode(filePath, rule.Schema, "", schema, doc)
}

// ValidateDocument validates an already-parsed JSON/YAML value against schemaJSON.
func ValidateDocument(schemaJSON []byte, filePath string, doc any) []Violation {
	var schema map[string]any
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		return []Violation{{File: filePath, Message: fmt.Sprintf("invalid JSON schema: %v", err)}}
	}
	return validateNode(filePath, "", "", schema, normalizeYAMLValue(doc))
}

func normalizeYAMLValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLValue(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = normalizeYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAMLValue(val)
		}
		return out
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case uint64:
		return float64(x)
	default:
		return v
	}
}

func joinField(base, seg string) string {
	if base == "" {
		return seg
	}
	if strings.HasPrefix(seg, "[") {
		return base + seg
	}
	return base + "." + seg
}

func validateNode(filePath, rulePath, field string, schema map[string]any, val any) []Violation {
	var out []Violation

	// Type check.
	if rawType, ok := schema["type"]; ok {
		if !matchesSchemaType(rawType, val) {
			return []Violation{{
				File:     filePath,
				Field:    field,
				RulePath: rulePath,
				Message:  fmt.Sprintf("expected type %v, got %s", rawType, jsonTypeName(val)),
			}}
		}
	}

	// const check.
	if cVal, ok := schema["const"]; ok {
		if !jsonEqual(cVal, val) {
			out = append(out, Violation{
				File:     filePath,
				Field:    field,
				RulePath: rulePath,
				Message:  fmt.Sprintf("must equal %v", cVal),
			})
		}
	}

	// enum check.
	if enumRaw, ok := schema["enum"].([]any); ok {
		matched := false
		for _, cand := range enumRaw {
			if jsonEqual(cand, val) {
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, Violation{
				File:     filePath,
				Field:    field,
				RulePath: rulePath,
				Message:  fmt.Sprintf("value %v is not in allowed enum %v", val, enumRaw),
			})
		}
	}

	// String constraints.
	if s, ok := val.(string); ok {
		if minLen, ok := asFloat(schema["minLength"]); ok && float64(len([]rune(s))) < minLen {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("string length %d is less than minLength %.0f", len([]rune(s)), minLen)})
		}
		if maxLen, ok := asFloat(schema["maxLength"]); ok && float64(len([]rune(s))) > maxLen {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("string length %d exceeds maxLength %.0f", len([]rune(s)), maxLen)})
		}
		if pat, ok := schema["pattern"].(string); ok && pat != "" {
			re, err := regexp.Compile(pat)
			if err != nil {
				out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("invalid schema regex %q: %v", pat, err)})
			} else if !re.MatchString(s) {
				out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("value %q does not match pattern %q", s, pat)})
			}
		}
	}

	// Numeric constraints.
	if n, ok := asFloat(val); ok {
		if minV, ok := asFloat(schema["minimum"]); ok && n < minV {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("value %v is less than minimum %v", n, minV)})
		}
		if maxV, ok := asFloat(schema["maximum"]); ok && n > maxV {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("value %v exceeds maximum %v", n, maxV)})
		}
	}

	// Object constraints.
	if obj, ok := val.(map[string]any); ok {
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, r := range reqRaw {
				key, _ := r.(string)
				if key == "" {
					continue
				}
				if _, exists := obj[key]; !exists {
					out = append(out, Violation{
						File:     filePath,
						Field:    joinField(field, key),
						RulePath: rulePath,
						Message:  fmt.Sprintf("missing required property %q", key),
					})
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, v := range obj {
			if propSchemaRaw, defined := props[k]; defined {
				if propSchema, ok := propSchemaRaw.(map[string]any); ok {
					out = append(out, validateNode(filePath, rulePath, joinField(field, k), propSchema, v)...)
				}
				continue
			}
			if addRaw, hasAdd := schema["additionalProperties"]; hasAdd {
				switch add := addRaw.(type) {
				case bool:
					if !add {
						out = append(out, Violation{
							File:     filePath,
							Field:    joinField(field, k),
							RulePath: rulePath,
							Message:  fmt.Sprintf("additional property %q is not allowed", k),
						})
					}
				case map[string]any:
					out = append(out, validateNode(filePath, rulePath, joinField(field, k), add, v)...)
				}
			}
		}
	}

	// Array constraints.
	if arr, ok := val.([]any); ok {
		if minItems, ok := asFloat(schema["minItems"]); ok && float64(len(arr)) < minItems {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("array length %d is less than minItems %.0f", len(arr), minItems)})
		}
		if maxItems, ok := asFloat(schema["maxItems"]); ok && float64(len(arr)) > maxItems {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("array length %d exceeds maxItems %.0f", len(arr), maxItems)})
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for i, elem := range arr {
				out = append(out, validateNode(filePath, rulePath, joinField(field, fmt.Sprintf("[%d]", i)), itemSchema, elem)...)
			}
		}
	}

	// Combinators: allOf, anyOf, oneOf.
	if allOf, ok := schema["allOf"].([]any); ok {
		for _, subRaw := range allOf {
			if sub, ok := subRaw.(map[string]any); ok {
				out = append(out, validateNode(filePath, rulePath, field, sub, val)...)
			}
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		matched := false
		for _, subRaw := range anyOf {
			if sub, ok := subRaw.(map[string]any); ok && len(validateNode(filePath, rulePath, field, sub, val)) == 0 {
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: "value does not satisfy anyOf schema"})
		}
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		matches := 0
		for _, subRaw := range oneOf {
			if sub, ok := subRaw.(map[string]any); ok && len(validateNode(filePath, rulePath, field, sub, val)) == 0 {
				matches++
			}
		}
		if matches != 1 {
			out = append(out, Violation{File: filePath, Field: field, RulePath: rulePath, Message: fmt.Sprintf("value matched %d oneOf schemas (must match exactly 1)", matches)})
		}
	}

	return out
}

func matchesSchemaType(rawType any, val any) bool {
	switch t := rawType.(type) {
	case string:
		return matchesSingleType(t, val)
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && matchesSingleType(s, val) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func matchesSingleType(want string, val any) bool {
	switch want {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "number":
		_, ok := asFloat(val)
		return ok
	case "integer":
		f, ok := asFloat(val)
		return ok && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return true
	}
}

func jsonTypeName(val any) string {
	switch val.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case float64, int, int64:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", val)
	}
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func jsonEqual(a, b any) bool {
	ab, errA := json.Marshal(normalizeYAMLValue(a))
	bb, errB := json.Marshal(normalizeYAMLValue(b))
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}

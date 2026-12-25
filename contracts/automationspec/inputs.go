package automationspec

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Input types for manual automations.
const (
	InputTypeString  = "string"
	InputTypeChoice  = "choice"
	InputTypeBoolean = "boolean"
	InputTypeNumber  = "number"
)

// Manual roles.
const (
	ManualRoleAdmin  = "admin"
	ManualRoleWriter = "writer"
)

// Manual input and metadata limits.
const (
	MaxInputs          = 32
	MaxInputValueBytes = 4 << 10
	MaxConfirmBytes    = 240
	MaxDescriptionLen  = 500
)

// InputSpec describes one typed input of a manual automation.
type InputSpec struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	HasDefault  bool     `json:"has_default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
}

// ManualPolicy governs who may invoke a manual automation and whether UI/CLI
// should ask for explicit confirmation.
type ManualPolicy struct {
	Roles        []string `json:"roles,omitempty"`
	RequireHuman bool     `json:"require_human,omitempty"`
	Confirm      string   `json:"confirm,omitempty"`
}

// AllowsWriter reports whether non-admin writers may invoke the automation.
func (p *ManualPolicy) AllowsWriter() bool {
	if p == nil || len(p.Roles) == 0 {
		return true
	}
	return contains(p.Roles, ManualRoleWriter)
}

var inputNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)

// InputEnvName maps an automation input name to its bash environment variable
// name (for example, "dry-run" -> "INPUT_DRY_RUN").
func InputEnvName(name string) string {
	upper := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
	return "INPUT_" + upper
}

type rawInputSpec struct {
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Options     []string `yaml:"options"`
	Pattern     string   `yaml:"pattern"`
}

type rawManualPolicy struct {
	Roles        []string `yaml:"roles"`
	RequireHuman bool     `yaml:"require_human"`
	Confirm      string   `yaml:"confirm"`
}

func parseInputs(raw map[string]rawInputSpec) (map[string]InputSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > MaxInputs {
		return nil, fmt.Errorf("inputs: at most %d inputs are allowed", MaxInputs)
	}
	out := make(map[string]InputSpec, len(raw))
	envSeen := make(map[string]string, len(raw))
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !inputNamePattern.MatchString(name) {
			return nil, fmt.Errorf("input %q: names must match ^[a-zA-Z_][a-zA-Z0-9_-]*$", name)
		}
		envName := InputEnvName(name)
		if prev, exists := envSeen[envName]; exists {
			return nil, fmt.Errorf("input %q collides with input %q (both map to %s)", name, prev, envName)
		}
		envSeen[envName] = name

		spec, err := parseOneInput(name, raw[name])
		if err != nil {
			return nil, err
		}
		out[name] = spec
	}
	return out, nil
}

func parseOneInput(name string, raw rawInputSpec) (InputSpec, error) {
	typ := strings.TrimSpace(raw.Type)
	if typ == "" {
		typ = InputTypeString
	}
	switch typ {
	case InputTypeString, InputTypeChoice, InputTypeBoolean, InputTypeNumber:
	default:
		return InputSpec{}, fmt.Errorf("input %q: unknown type %q (use string, choice, boolean or number)", name, typ)
	}
	desc := strings.TrimSpace(raw.Description)
	if len(desc) > MaxDescriptionLen {
		return InputSpec{}, fmt.Errorf("input %q: description is longer than %d bytes", name, MaxDescriptionLen)
	}
	var options []string
	if typ == InputTypeChoice {
		if len(raw.Options) == 0 {
			return InputSpec{}, fmt.Errorf("input %q: choice input requires options", name)
		}
		for _, opt := range raw.Options {
			if strings.ContainsRune(opt, '\x00') {
				return InputSpec{}, fmt.Errorf("input %q: option contains NUL", name)
			}
			options = appendUnique(options, opt)
		}
	} else if len(raw.Options) > 0 {
		return InputSpec{}, fmt.Errorf("input %q: options only apply to choice inputs", name)
	}
	pattern := strings.TrimSpace(raw.Pattern)
	if pattern != "" {
		if typ != InputTypeString {
			return InputSpec{}, fmt.Errorf("input %q: pattern only applies to string inputs", name)
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return InputSpec{}, fmt.Errorf("input %q: invalid pattern %q: %v", name, pattern, err)
		}
	}
	spec := InputSpec{
		Type:        typ,
		Description: desc,
		Required:    raw.Required,
		Options:     options,
		Pattern:     pattern,
	}
	if raw.Default != nil {
		val, err := stringifyDefault(raw.Default)
		if err != nil {
			return InputSpec{}, fmt.Errorf("input %q: default: %v", name, err)
		}
		normalized, err := validateInputValue(name, spec, val)
		if err != nil {
			return InputSpec{}, fmt.Errorf("input %q default: %v", name, err)
		}
		spec.Default = normalized
		spec.HasDefault = true
	}
	return spec, nil
}

func stringifyDefault(v any) (string, error) {
	switch val := v.(type) {
	case string:
		return val, nil
	case bool:
		return strconv.FormatBool(val), nil
	case int:
		return strconv.Itoa(val), nil
	case int64:
		return strconv.FormatInt(val, 10), nil
	case uint64:
		return strconv.FormatUint(val, 10), nil
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("must be a scalar string, boolean or number")
	}
}

func parseManualPolicy(raw *rawManualPolicy, on []string) (*ManualPolicy, error) {
	if raw == nil {
		return nil, nil
	}
	if !contains(on, EventManual) {
		return nil, fmt.Errorf("manual policy requires manual in on")
	}
	var roles []string
	for _, role := range raw.Roles {
		role = strings.ToLower(strings.TrimSpace(role))
		switch role {
		case ManualRoleAdmin, ManualRoleWriter:
			roles = appendUnique(roles, role)
		default:
			return nil, fmt.Errorf("manual.roles %q (use admin or writer)", role)
		}
	}
	confirm := strings.TrimSpace(raw.Confirm)
	if len(confirm) > MaxConfirmBytes {
		return nil, fmt.Errorf("manual.confirm is longer than %d bytes", MaxConfirmBytes)
	}
	return &ManualPolicy{
		Roles:        roles,
		RequireHuman: raw.RequireHuman,
		Confirm:      confirm,
	}, nil
}

// ValidateInputs validates and normalizes user-supplied inputs for an
// automation. When specs is empty, arbitrary key/value inputs (bounded in count
// and size) are still accepted for lightweight scripts; when specs is non-empty,
// unknown inputs are rejected and defaults/types/patterns are enforced.
func ValidateInputs(specs map[string]InputSpec, provided map[string]string) (map[string]string, error) {
	if len(specs) == 0 {
		if len(provided) == 0 {
			return nil, nil
		}
		if len(provided) > MaxInputs {
			return nil, fmt.Errorf("at most %d inputs are allowed", MaxInputs)
		}
		out := make(map[string]string, len(provided))
		for k, v := range provided {
			if !inputNamePattern.MatchString(k) {
				return nil, fmt.Errorf("invalid input name %q", k)
			}
			if len(v) > MaxInputValueBytes || strings.ContainsRune(v, '\x00') {
				return nil, fmt.Errorf("input %q exceeds size limit or contains NUL", k)
			}
			out[k] = v
		}
		return out, nil
	}
	for k := range provided {
		if _, ok := specs[k]; !ok {
			return nil, fmt.Errorf("unknown input %q", k)
		}
	}
	out := make(map[string]string, len(specs))
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		spec := specs[name]
		raw, ok := provided[name]
		if !ok || raw == "" {
			if spec.HasDefault {
				out[name] = spec.Default
				continue
			}
			if spec.Required {
				return nil, fmt.Errorf("input %q is required", name)
			}
			continue
		}
		val, err := validateInputValue(name, spec, raw)
		if err != nil {
			return nil, err
		}
		out[name] = val
	}
	return out, nil
}

func validateInputValue(name string, spec InputSpec, value string) (string, error) {
	if len(value) > MaxInputValueBytes {
		return "", fmt.Errorf("input %q is larger than %d bytes", name, MaxInputValueBytes)
	}
	if strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("input %q contains NUL", name)
	}
	switch spec.Type {
	case InputTypeString:
		if spec.Pattern != "" {
			re, err := regexp.Compile(spec.Pattern)
			if err != nil {
				return "", fmt.Errorf("input %q has invalid pattern", name)
			}
			if !re.MatchString(value) {
				return "", fmt.Errorf("input %q value %q does not match %s", name, value, spec.Pattern)
			}
		}
		return value, nil
	case InputTypeChoice:
		if !contains(spec.Options, value) {
			return "", fmt.Errorf("input %q value %q must be one of %s", name, value, strings.Join(spec.Options, ", "))
		}
		return value, nil
	case InputTypeBoolean:
		b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(value)))
		if err != nil {
			return "", fmt.Errorf("input %q value %q must be true or false", name, value)
		}
		return strconv.FormatBool(b), nil
	case InputTypeNumber:
		trimmed := strings.TrimSpace(value)
		if _, err := strconv.ParseFloat(trimmed, 64); err != nil {
			return "", fmt.Errorf("input %q value %q must be a number", name, value)
		}
		return trimmed, nil
	default:
		return value, nil
	}
}

package automationspec

import (
	"fmt"
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// ActionAgent executes a local coding/business agent harness on an opted-in
// self-hosted runner (gs runner start --agent-harness ...).
const ActionAgent = "agent"

const (
	DefaultAgentMaxChangesets = 3
	MaxAgentMaxChangesets     = 20
	DefaultAgentMaxTurns      = 40
	MaxAgentMaxTurns          = 200
	MaxAgentPromptBytes       = 64 << 10
)

// AgentAction configures a Bring-Your-Own-Agent (BYOA) automation run.
type AgentAction struct {
	RunsOn              []string          `json:"runs_on"`
	Harness             string            `json:"harness,omitempty"`
	Model               string            `json:"model,omitempty"`
	Slice               string            `json:"slice,omitempty"`
	Role                string            `json:"role,omitempty"`
	WritePaths          []string          `json:"write_paths,omitempty"`
	MaxChangesets       int32             `json:"max_changesets,omitempty"`
	MaxTurns            int32             `json:"max_turns,omitempty"`
	Prompt              string            `json:"prompt,omitempty"`
	PromptFile          string            `json:"prompt_file,omitempty"`
	AllowUntrustedEvent bool              `json:"allow_untrusted_trigger,omitempty"`
	Env                 map[string]string `json:"env,omitempty"`
}

// HasRunsOn reports whether the agent action declares runner targets.
func (a *AgentAction) HasRunsOn() bool {
	return a != nil && len(a.RunsOn) > 0
}

// RunsOnKey returns the canonical comma-separated runs_on routing key stored on
// automation_runs.runs_on (matching BashAction.RunsOnKey).
func (a *AgentAction) RunsOnKey() string {
	if a == nil || len(a.RunsOn) == 0 {
		return ""
	}
	return strings.Join(a.RunsOn, ",")
}

type rawAgentAction struct {
	RunsOn              rawRunsOn         `yaml:"runs_on"`
	Harness             string            `yaml:"harness"`
	Model               string            `yaml:"model"`
	Slice               string            `yaml:"slice"`
	Role                string            `yaml:"role"`
	WritePaths          []string          `yaml:"write_paths"`
	MaxChangesets       int32             `yaml:"max_changesets"`
	MaxTurns            int32             `yaml:"max_turns"`
	Prompt              string            `yaml:"prompt"`
	PromptFile          string            `yaml:"prompt_file"`
	AllowUntrustedEvent bool              `yaml:"allow_untrusted_trigger"`
	Env                 map[string]string `yaml:"env"`
}

var validAgentHarnesses = map[string]bool{
	"auto":     true,
	"claude":   true,
	"codex":    true,
	"opencode": true,
	"agy":      true,
	"custom":   true,
}

var validAgentRoles = map[string]bool{
	"reader":      true,
	"contributor": true,
	"writer":      true,
}

func parseAgentAction(raw rawAgentAction) (*AgentAction, error) {
	if len(raw.RunsOn) == 0 {
		return nil, fmt.Errorf("action.agent.runs_on is required (target a runner label, @account/group, or agent ID)")
	}
	if len(raw.RunsOn) > MaxRunsOnTargets {
		return nil, fmt.Errorf("action.agent.runs_on allows at most %d targets", MaxRunsOnTargets)
	}
	var targets []string
	for _, target := range raw.RunsOn {
		_, canonical, err := ParseRunsOnTarget(target)
		if err != nil {
			return nil, fmt.Errorf("action.agent.runs_on: %w", err)
		}
		targets = appendUnique(targets, canonical)
	}

	harness := strings.ToLower(strings.TrimSpace(raw.Harness))
	if harness == "" {
		harness = "auto"
	}
	if !validAgentHarnesses[harness] {
		return nil, fmt.Errorf("action.agent.harness %q (use auto, claude, codex, opencode, agy, or custom)", raw.Harness)
	}

	role := strings.ToLower(strings.TrimSpace(raw.Role))
	if role == "" {
		role = "contributor"
	}
	if !validAgentRoles[role] {
		return nil, fmt.Errorf("action.agent.role %q (use reader, contributor, or writer; admin is never allowed for ephemeral agent tokens)", raw.Role)
	}

	var writePaths []string
	for _, wp := range raw.WritePaths {
		wp = strings.TrimSpace(wp)
		if wp == "" {
			continue
		}
		if strings.Contains(wp, "..") || !doublestar.ValidatePattern(strings.TrimPrefix(wp, "/")) {
			return nil, fmt.Errorf("action.agent.write_paths invalid glob %q", wp)
		}
		writePaths = appendUnique(writePaths, wp)
	}

	maxChangesets := raw.MaxChangesets
	if maxChangesets < 0 || maxChangesets > MaxAgentMaxChangesets {
		return nil, fmt.Errorf("action.agent.max_changesets must be between 1 and %d", MaxAgentMaxChangesets)
	}
	if maxChangesets == 0 {
		maxChangesets = DefaultAgentMaxChangesets
	}

	maxTurns := raw.MaxTurns
	if maxTurns < 0 || maxTurns > MaxAgentMaxTurns {
		return nil, fmt.Errorf("action.agent.max_turns must be between 1 and %d", MaxAgentMaxTurns)
	}
	if maxTurns == 0 {
		maxTurns = DefaultAgentMaxTurns
	}

	prompt := strings.TrimSpace(raw.Prompt)
	promptFile := strings.TrimSpace(raw.PromptFile)
	if prompt == "" && promptFile == "" {
		return nil, fmt.Errorf("action.agent requires prompt or prompt_file")
	}
	if prompt != "" && promptFile != "" {
		return nil, fmt.Errorf("action.agent takes prompt or prompt_file, not both")
	}
	if len(prompt) > MaxAgentPromptBytes {
		return nil, fmt.Errorf("action.agent.prompt is longer than %d bytes", MaxAgentPromptBytes)
	}
	if promptFile != "" {
		cleaned := path.Clean(strings.TrimPrefix(promptFile, "./"))
		if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "/..") {
			return nil, fmt.Errorf("action.agent.prompt_file %q must stay inside the automation folder", raw.PromptFile)
		}
		promptFile = cleaned
	}

	slice := strings.TrimSpace(raw.Slice)
	if slice != "" {
		norm := strings.ReplaceAll(slice, ":", "/")
		parts := strings.Split(norm, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("action.agent.slice %q must be account/slice", raw.Slice)
		}
		slice = norm
	}

	var env map[string]string
	if len(raw.Env) > 0 {
		env = make(map[string]string, len(raw.Env))
		for k, v := range raw.Env {
			k = strings.TrimSpace(k)
			if !secretNamePattern.MatchString(k) {
				return nil, fmt.Errorf("action.agent.env key %q is not a valid environment variable name", k)
			}
			env[k] = v
		}
	}

	return &AgentAction{
		RunsOn:              targets,
		Harness:             harness,
		Model:               strings.TrimSpace(raw.Model),
		Slice:               slice,
		Role:                role,
		WritePaths:          writePaths,
		MaxChangesets:       maxChangesets,
		MaxTurns:            maxTurns,
		Prompt:              prompt,
		PromptFile:          promptFile,
		AllowUntrustedEvent: raw.AllowUntrustedEvent,
		Env:                 env,
	}, nil
}

// RenderTemplate expands {{event.*}} and {{inputs.*}} placeholders in an
// agent prompt template against the automation event payload.
func RenderTemplate(tmpl string, payload map[string]any) string {
	if !strings.Contains(tmpl, "{{") || payload == nil {
		return tmpl
	}
	var out strings.Builder
	rest := tmpl
	for {
		start := strings.Index(rest, "{{")
		if start < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:start])
		end := strings.Index(rest[start+2:], "}}")
		if end < 0 {
			out.WriteString(rest[start:])
			break
		}
		expr := strings.TrimSpace(rest[start+2 : start+2+end])
		if val, ok := lookupTemplateExpr(expr, payload); ok {
			out.WriteString(val)
		}
		rest = rest[start+2+end+2:]
	}
	return out.String()
}

func lookupTemplateExpr(expr string, payload map[string]any) (string, bool) {
	var pathStr string
	if p, ok := strings.CutPrefix(expr, "event."); ok {
		pathStr = p
	} else if p, ok := strings.CutPrefix(expr, "inputs."); ok {
		pathStr = "inputs." + p
	} else {
		return "", false
	}
	var cur any = payload
	for _, part := range strings.Split(pathStr, ".") {
		m, isMap := cur.(map[string]any)
		if !isMap {
			return "", false
		}
		v, exists := m[part]
		if !exists || v == nil {
			return "", false
		}
		cur = v
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v)), true
		}
		return fmt.Sprintf("%v", v), true
	case int64:
		return fmt.Sprintf("%d", v), true
	case int:
		return fmt.Sprintf("%d", v), true
	case bool:
		return fmt.Sprintf("%t", v), true
	default:
		return fmt.Sprintf("%v", v), true
	}
}

package runnerd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// SupportedAgentHarnesses lists all built-in local coding agent CLIs supported
// by `gs runner start --agent-harness`.
var SupportedAgentHarnesses = []string{"claude", "codex", "opencode", "agy"}

// AgentSandboxHost executes the agent directly on the host in a fresh
// disposable workspace with an isolated GS_CONFIG_DIR.
const (
	AgentSandboxHost      = "host"
	AgentSandboxContainer = "container"
)

// NormalizeAgentHarness canonicalizes a harness name.
func NormalizeAgentHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code", "claude_code", "claudecode":
		return "claude"
	case "codex", "codex-cli", "codex_cli", "openai-codex":
		return "codex"
	case "opencode", "open-code", "open_code":
		return "opencode"
	case "agy", "antigravity":
		return "agy"
	case "custom":
		return "custom"
	case "auto":
		return "auto"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// ParseAgentHarnesses parses and validates repeatable/comma-separated
// --agent-harness values. "auto" expands to all installed built-in harnesses
// found on PATH.
func ParseAgentHarnesses(values []string, hasCustomCmd bool) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(h string) {
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		out = append(out, h)
	}
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			h := NormalizeAgentHarness(part)
			if h == "" {
				continue
			}
			switch h {
			case "auto":
				for _, detected := range DetectInstalledHarnesses() {
					add(detected)
				}
				if hasCustomCmd {
					add("custom")
				}
			case "claude", "codex", "opencode", "agy":
				add(h)
			case "custom":
				if !hasCustomCmd {
					return nil, fmt.Errorf("agent harness \"custom\" requires --agent-cmd")
				}
				add("custom")
			default:
				return nil, fmt.Errorf("unknown agent harness %q (supported: auto, claude, codex, opencode, agy, custom)", part)
			}
		}
	}
	if hasCustomCmd && !seen["custom"] {
		add("custom")
	}
	return out, nil
}

// DetectInstalledHarnesses probes PATH for each built-in agent harness CLI.
func DetectInstalledHarnesses() []string {
	var found []string
	for _, h := range SupportedAgentHarnesses {
		if _, err := exec.LookPath(h); err == nil {
			found = append(found, h)
		}
	}
	return found
}

// ValidateAgentSandbox validates --agent-sandbox.
func ValidateAgentSandbox(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == AgentSandboxHost {
		return AgentSandboxHost, nil
	}
	if s == AgentSandboxContainer {
		return AgentSandboxContainer, nil
	}
	return "", fmt.Errorf("invalid --agent-sandbox %q (use host or container)", raw)
}

// HarnessCommandSpec describes one local agent invocation.
type HarnessCommandSpec struct {
	Harness      string
	Model        string
	MaxTurns     int32
	Prompt       string
	PromptFile   string
	EventFile    string
	WorkDir      string
	ConfigDir    string
	CustomCmd    string
	Sandbox      string
	ContainerBin string // docker or podman (when Sandbox == "container")
	BinOverrides map[string]string
}

// SelectHarness resolves requested ("auto", "", or a concrete harness) against
// the runner's enabled harnesses.
func SelectHarness(requested string, enabled []string) (string, error) {
	req := NormalizeAgentHarness(requested)
	if req == "" || req == "auto" {
		if len(enabled) == 0 {
			return "", fmt.Errorf("runner has no --agent-harness enabled")
		}
		return enabled[0], nil
	}
	for _, h := range enabled {
		if NormalizeAgentHarness(h) == req {
			return req, nil
		}
	}
	return "", fmt.Errorf("harness %q is not enabled on this runner (enabled: %s)", req, strings.Join(enabled, ", "))
}

// BuildHarnessCommand builds the exec.Cmd and optional stdin reader for one
// local agent harness invocation in either host or container sandbox mode.
func BuildHarnessCommand(ctx context.Context, spec HarnessCommandSpec) (*exec.Cmd, io.Reader, error) {
	harness := NormalizeAgentHarness(spec.Harness)
	maxTurns := spec.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 40
	}
	bin := harness
	if override := strings.TrimSpace(spec.BinOverrides[harness]); override != "" {
		bin = override
	}

	var argv []string
	var stdin io.Reader
	switch harness {
	case "claude":
		argv = []string{bin, "-p", "--output-format", "stream-json", "--verbose", "--max-turns", strconv.Itoa(int(maxTurns))}
		if m := strings.TrimSpace(spec.Model); m != "" {
			argv = append(argv, "--model", m)
		}
		stdin = bytes.NewBufferString(spec.Prompt)
	case "codex":
		argv = []string{bin, "exec", "--json"}
		if m := strings.TrimSpace(spec.Model); m != "" {
			argv = append(argv, "--model", m)
		}
		argv = append(argv, "-")
		stdin = bytes.NewBufferString(spec.Prompt)
	case "opencode":
		argv = []string{bin, "run", "--format", "json"}
		if m := strings.TrimSpace(spec.Model); m != "" {
			argv = append(argv, "--model", m)
		}
		argv = append(argv, spec.Prompt)
	case "agy":
		argv = []string{bin, "run", "--headless", "--prompt-file", spec.PromptFile}
		if m := strings.TrimSpace(spec.Model); m != "" {
			argv = append(argv, "--model", m)
		}
	case "custom":
		cmdTmpl := strings.TrimSpace(spec.CustomCmd)
		if cmdTmpl == "" {
			return nil, nil, fmt.Errorf("custom harness requested without --agent-cmd")
		}
		if runtime.GOOS == "windows" {
			argv = []string{"cmd", "/C", cmdTmpl}
		} else {
			argv = []string{"/bin/sh", "-c", cmdTmpl}
		}
		stdin = bytes.NewBufferString(spec.Prompt)
	default:
		return nil, nil, fmt.Errorf("unsupported agent harness %q", spec.Harness)
	}

	if spec.Sandbox == AgentSandboxContainer {
		ctr := strings.TrimSpace(spec.ContainerBin)
		if ctr == "" {
			runtimes := DetectContainerRuntimes()
			if len(runtimes) == 0 {
				return nil, nil, fmt.Errorf("--agent-sandbox container requested, but neither docker nor podman is available")
			}
			ctr = runtimes[0]
		}
		ctrArgs := []string{
			"run", "--rm", "-i",
			"-v", filepath.Clean(spec.WorkDir) + ":/workspace",
			"-v", filepath.Clean(spec.ConfigDir) + ":/gitslice-config",
			"-v", filepath.Clean(spec.PromptFile) + ":/gitslice-prompt.md:ro",
			"-v", filepath.Clean(spec.EventFile) + ":/gitslice-event.json:ro",
			"-w", "/workspace",
			"-e", "GS_CONFIG_DIR=/gitslice-config",
			"-e", "GITSLICE_PROMPT_FILE=/gitslice-prompt.md",
			"-e", "GITSLICE_EVENT_FILE=/gitslice-event.json",
			"ubuntu:24.04",
		}
		ctrArgs = append(ctrArgs, argv...)
		cmd := exec.CommandContext(ctx, ctr, ctrArgs...)
		cmd.Dir = spec.WorkDir
		return cmd, stdin, nil
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = spec.WorkDir
	return cmd, stdin, nil
}

// FormatHarnessStreamLine converts structured JSON stream events from claude,
// codex, or opencode into human-readable log lines for live automation logs.
func FormatHarnessStreamLine(harness, rawLine string) string {
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return trimmed
	}
	switch NormalizeAgentHarness(harness) {
	case "claude":
		typ, _ := obj["type"].(string)
		switch typ {
		case "assistant":
			if msg, ok := obj["message"].(map[string]any); ok {
				if content, ok := msg["content"].([]any); ok {
					var parts []string
					for _, item := range content {
						m, ok := item.(map[string]any)
						if !ok {
							continue
						}
						if t, _ := m["type"].(string); t == "text" {
							if txt, _ := m["text"].(string); strings.TrimSpace(txt) != "" {
								parts = append(parts, strings.TrimSpace(txt))
							}
						} else if t == "tool_use" {
							if name, _ := m["name"].(string); name != "" {
								parts = append(parts, "[tool] "+name)
							}
						}
					}
					if len(parts) > 0 {
						return strings.Join(parts, " | ")
					}
				}
			}
		case "result":
			if res, _ := obj["result"].(string); strings.TrimSpace(res) != "" {
				return "[result] " + strings.TrimSpace(res)
			}
		}
	case "codex":
		typ, _ := obj["type"].(string)
		if msg, _ := obj["message"].(string); strings.TrimSpace(msg) != "" {
			return fmt.Sprintf("[%s] %s", typ, strings.TrimSpace(msg))
		}
		if item, ok := obj["item"].(map[string]any); ok {
			if txt, _ := item["text"].(string); strings.TrimSpace(txt) != "" {
				return strings.TrimSpace(txt)
			}
			if cmd, _ := item["command"].(string); strings.TrimSpace(cmd) != "" {
				return "[exec] " + strings.TrimSpace(cmd)
			}
		}
	case "opencode":
		if part, ok := obj["part"].(map[string]any); ok {
			if txt, _ := part["text"].(string); strings.TrimSpace(txt) != "" {
				return strings.TrimSpace(txt)
			}
		}
		if txt, _ := obj["text"].(string); strings.TrimSpace(txt) != "" {
			return strings.TrimSpace(txt)
		}
	}
	return trimmed
}

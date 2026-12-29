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

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/workflowspec"
)

// SupportedAgentHarnesses lists all built-in local coding agent CLIs supported
// by `gs runner start --agent-harness`.
var SupportedAgentHarnesses = []string{"claude", "codex", "opencode", "agy"}

// AgentSandboxHost executes the agent directly on the host in a fresh
// disposable workspace with an isolated GS_CONFIG_DIR.
const (
	AgentSandboxHost      = "host"
	AgentSandboxContainer = "container"

	// Environment variables for runner-level agent sandbox configuration.
	AgentContainerRuntimeEnv = "GITSLICE_AGENT_CONTAINER_RUNTIME"
	AgentImageEnv            = "GITSLICE_AGENT_IMAGE"
	AgentPassEnvVar          = "GITSLICE_AGENT_PASS_ENV"
	AgentEgressAllowEnv      = "GITSLICE_AGENT_EGRESS_ALLOW"
	AgentProxyEnv            = "GITSLICE_AGENT_PROXY"
	AgentMemoryEnv           = "GITSLICE_AGENT_MEMORY"
	AgentCPUsEnv             = "GITSLICE_AGENT_CPUS"
	AgentSkipPermissionsEnv  = "GITSLICE_AGENT_SKIP_PERMISSIONS"

	// Default resource limits for sandboxed container agents.
	DefaultAgentMemory    = "4g"
	DefaultAgentCPUs      = "2"
	defaultAgentPIDsLimit = "512"

	// Container-internal paths (all bind mounts are directory-only so Apple
	// container VirtioFS works reliably).
	containerWorkspaceDir = "/workspace"
	containerConfigDir    = "/gitslice/config"
	containerMetaDir      = "/gitslice/meta"
	containerPromptFile   = "/gitslice/meta/prompt.md"
	containerEventFile    = "/gitslice/meta/event.json"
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

// ParseAgentPassEnv parses repeatable/comma-separated --agent-pass-env keys,
// validating each key name and deduplicating while preserving order.
func ParseAgentPassEnv(values []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			key := strings.TrimSpace(part)
			if key == "" {
				continue
			}
			if err := workflowspec.ValidateEnvKey(key); err != nil {
				return nil, fmt.Errorf("invalid --agent-pass-env key %q: %w", key, err)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, key)
		}
	}
	return out, nil
}

// ValidateAgentEgressHost validates one egress allowlist host entry (exact
// hostname like "registry.npmjs.org" or wildcard like "*.github.com").
func ValidateAgentEgressHost(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	if h == "" {
		return "", fmt.Errorf("egress host is empty")
	}
	if strings.ContainsAny(h, " \t\r\n\v\f\x00") {
		return "", fmt.Errorf("invalid egress host %q: must not contain whitespace or control characters", raw)
	}
	if strings.Contains(h, "://") || strings.Contains(h, "/") || strings.Contains(h, ":") {
		return "", fmt.Errorf("invalid egress host %q: specify a hostname without scheme, port, or path", raw)
	}
	if h == "*" {
		return "", fmt.Errorf("invalid egress host %q: bare wildcard '*' is not allowed", raw)
	}
	domain := h
	if strings.HasPrefix(domain, "*.") {
		domain = strings.TrimPrefix(domain, "*.")
		if !strings.Contains(domain, ".") {
			return "", fmt.Errorf("invalid wildcard egress host %q: must include a domain (e.g. *.github.com)", raw)
		}
	} else if strings.Contains(domain, "*") {
		return "", fmt.Errorf("invalid egress host %q: wildcard is only allowed as a leading '*.' prefix", raw)
	}
	labels := strings.Split(domain, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("invalid egress host %q", raw)
		}
		for _, r := range label {
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
				return "", fmt.Errorf("invalid egress host %q", raw)
			}
		}
	}
	return h, nil
}

// ParseAgentEgressAllow parses repeatable/comma-separated --agent-egress-allow
// entries, validating and deduplicating them.
func ParseAgentEgressAllow(values []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			host, err := ValidateAgentEgressHost(trimmed)
			if err != nil {
				return nil, err
			}
			if seen[host] {
				continue
			}
			seen[host] = true
			out = append(out, host)
		}
	}
	return out, nil
}

// ParseAgentProxyEnv parses a boolean env var like GITSLICE_AGENT_PROXY.
// Returns (value, wasSet, err).
func ParseAgentProxyEnv(raw string) (bool, bool, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return true, false, nil
	}
	switch v {
	case "1", "true", "yes", "on":
		return true, true, nil
	case "0", "false", "no", "off":
		return false, true, nil
	default:
		return false, true, fmt.Errorf("invalid %s value %q (use true or false)", AgentProxyEnv, raw)
	}
}

// ParseAgentSkipPermissionsEnv parses GITSLICE_AGENT_SKIP_PERMISSIONS.
// Returns (value, wasSet, err), defaulting to false when unset.
func ParseAgentSkipPermissionsEnv(raw string) (bool, bool, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return false, false, nil
	}
	switch v {
	case "1", "true", "yes", "on":
		return true, true, nil
	case "0", "false", "no", "off":
		return false, true, nil
	default:
		return false, true, fmt.Errorf("invalid %s value %q (use true or false)", AgentSkipPermissionsEnv, raw)
	}
}

// ValidateAgentMemory validates --agent-memory (empty falls back to DefaultAgentMemory).
func ValidateAgentMemory(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return DefaultAgentMemory, nil
	}
	if _, err := workflowspec.ParseMemoryBytes(v); err != nil {
		return "", fmt.Errorf("invalid --agent-memory %q: %w", raw, err)
	}
	return v, nil
}

// ValidateAgentCPUs validates --agent-cpus (empty falls back to DefaultAgentCPUs).
func ValidateAgentCPUs(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return DefaultAgentCPUs, nil
	}
	if _, err := workflowspec.ParseCPUs(v); err != nil {
		return "", fmt.Errorf("invalid --agent-cpus %q: %w", raw, err)
	}
	return v, nil
}

// HarnessCommandSpec describes one local agent invocation.
type HarnessCommandSpec struct {
	Harness         string
	Model           string
	MaxTurns        int32
	Prompt          string
	PromptFile      string
	EventFile       string
	WorkDir         string
	ConfigDir       string
	MetaDir         string // directory holding prompt.md and event.json
	CustomCmd       string
	Sandbox         string
	SkipPermissions bool                  // bypass interactive permission prompts in headless host runs
	Runtime         checkexec.RuntimeInfo // container runtime (when Sandbox == "container")
	Image           string                // container image (when Sandbox == "container")
	ContainerName   string                // unique container name (when Sandbox == "container")
	EnvFile         string                // 0600 --env-file path (when Sandbox == "container")
	Memory          string                // memory limit (default "4g")
	CPUs            string                // CPU limit (default "2")
	AddHostGateway  bool                  // pass --add-host=host.docker.internal:host-gateway on Linux Docker
	BinOverrides    map[string]string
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
		argv = []string{bin, "-p", "--output-format", "stream-json", "--verbose", "--permission-mode", "bypassPermissions", "--max-turns", strconv.Itoa(int(maxTurns))}
		if m := strings.TrimSpace(spec.Model); m != "" {
			argv = append(argv, "--model", m)
		}
		stdin = bytes.NewBufferString(spec.Prompt)
	case "codex":
		argv = []string{bin, "exec", "--json", "--skip-git-repo-check"}
		if spec.Sandbox == AgentSandboxContainer || spec.SkipPermissions {
			argv = append(argv, "--dangerously-bypass-approvals-and-sandbox")
		} else {
			argv = append(argv, "--sandbox", "workspace-write")
		}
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
		argv = []string{bin, "--output-format", "stream-json"}
		if spec.Sandbox == AgentSandboxContainer || spec.SkipPermissions {
			argv = append(argv, "--dangerously-skip-permissions")
		} else {
			argv = append(argv, "--mode", "auto")
		}
		if m := strings.TrimSpace(spec.Model); m != "" {
			argv = append(argv, "--model", m)
		}
		argv = append(argv, "-p="+spec.Prompt)
	case "custom":
		cmdTmpl := strings.TrimSpace(spec.CustomCmd)
		if cmdTmpl == "" {
			return nil, nil, fmt.Errorf("custom harness requested without --agent-cmd")
		}
		if spec.Sandbox != AgentSandboxContainer && runtime.GOOS == "windows" {
			argv = []string{"cmd", "/C", cmdTmpl}
		} else {
			argv = []string{"/bin/sh", "-c", cmdTmpl}
		}
		stdin = bytes.NewBufferString(spec.Prompt)
	default:
		return nil, nil, fmt.Errorf("unsupported agent harness %q", spec.Harness)
	}

	if spec.Sandbox == AgentSandboxContainer {
		rt := spec.Runtime
		if !rt.OK() || strings.TrimSpace(rt.Path) == "" {
			if rt.Err != nil {
				return nil, nil, fmt.Errorf("--agent-sandbox container: %w", rt.Err)
			}
			return nil, nil, fmt.Errorf("--agent-sandbox container requested, but no usable container runtime is available")
		}
		image := strings.TrimSpace(spec.Image)
		if err := workflowspec.ValidateImageRef(image); err != nil {
			return nil, nil, fmt.Errorf("invalid agent container image: %w", err)
		}
		name := strings.TrimSpace(spec.ContainerName)
		if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n\x00") {
			return nil, nil, fmt.Errorf("invalid agent container name %q", spec.ContainerName)
		}
		mem, err := ValidateAgentMemory(spec.Memory)
		if err != nil {
			return nil, nil, err
		}
		cpus, err := ValidateAgentCPUs(spec.CPUs)
		if err != nil {
			return nil, nil, err
		}
		metaDir := strings.TrimSpace(spec.MetaDir)
		if metaDir == "" && spec.PromptFile != "" {
			metaDir = filepath.Dir(spec.PromptFile)
		}

		// Directory-only bind mounts (zero single-file mounts so Apple container
		// VirtioFS mounts work reliably alongside Docker and Podman).
		mountArgs := []string{
			"-v", filepath.Clean(spec.WorkDir) + ":" + containerWorkspaceDir,
			"-v", filepath.Clean(spec.ConfigDir) + ":" + containerConfigDir,
			"-v", filepath.Clean(metaDir) + ":" + containerMetaDir + ":ro",
			"-w", containerWorkspaceDir,
		}
		if spec.EnvFile != "" {
			mountArgs = append(mountArgs, "--env-file", spec.EnvFile)
		}

		var ctrArgs []string
		if rt.IsAppleContainer() {
			ctrArgs = []string{"run", "--rm", "-i", "--name", name}
			if arch := checkexec.AppleContainerArch(); arch != "" {
				ctrArgs = append(ctrArgs, "--arch", arch)
			}
			ctrArgs = append(ctrArgs,
				"--cap-drop", "ALL",
				"--memory", mem,
				"--cpus", cpus,
			)
			ctrArgs = append(ctrArgs, checkexec.ManagedContainerLabelArgs()...)
			ctrArgs = append(ctrArgs, mountArgs...)
			ctrArgs = append(ctrArgs, image)
			ctrArgs = append(ctrArgs, argv...)
		} else {
			ctrArgs = []string{
				"run", "--rm", "-i",
				"--name", name,
				"--security-opt=no-new-privileges",
				"--cap-drop=ALL",
				"--pids-limit=" + defaultAgentPIDsLimit,
				"--memory=" + mem,
				"--cpus=" + cpus,
			}
			ctrArgs = append(ctrArgs, checkexec.ManagedContainerLabelArgs()...)
			if spec.AddHostGateway && rt.Name == "docker" && runtime.GOOS == "linux" {
				ctrArgs = append(ctrArgs, "--add-host=host.docker.internal:host-gateway")
			}
			ctrArgs = append(ctrArgs, mountArgs...)
			ctrArgs = append(ctrArgs, "--", image)
			ctrArgs = append(ctrArgs, argv...)
		}

		cmd := exec.CommandContext(ctx, rt.Path, ctrArgs...)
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
	case "agy":
		eventType, _ := obj["event"].(string)
		switch eventType {
		case "init":
			if initObj, ok := obj["init"].(map[string]any); ok {
				if model, _ := initObj["model"].(string); strings.TrimSpace(model) != "" {
					return "[init] model=" + strings.TrimSpace(model)
				}
			}
			return ""
		case "step_update":
			if su, ok := obj["step_update"].(map[string]any); ok {
				if delta, _ := su["text_delta"].(string); strings.TrimSpace(delta) != "" {
					return strings.TrimSpace(delta)
				}
				if stepType, _ := su["step_type"].(string); stepType != "" && stepType != "user_input" && stepType != "agent_response" {
					if state, _ := su["state"].(string); state == "ACTIVE" {
						return "[step] " + stepType
					}
				}
			}
			return ""
		case "result":
			if res, ok := obj["result"].(map[string]any); ok {
				if resp, _ := res["response"].(string); strings.TrimSpace(resp) != "" {
					return "[result] " + strings.TrimSpace(resp)
				}
				if status, _ := res["status"].(string); strings.TrimSpace(status) != "" {
					return "[result] " + strings.TrimSpace(status)
				}
			}
			return ""
		}
	}
	return trimmed
}

// ExtractHarnessSessionID inspects a raw JSON stream line emitted by a harness
// and returns the harness's session/conversation/thread ID when present.
func ExtractHarnessSessionID(harness, rawLine string) string {
	trimmed := strings.TrimSpace(rawLine)
	if !strings.HasPrefix(trimmed, "{") {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return ""
	}
	pick := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	switch NormalizeAgentHarness(harness) {
	case "agy":
		if initObj, ok := obj["init"].(map[string]any); ok {
			if id := pick(initObj, "conversation_id", "conversationId", "session_id", "sessionId"); id != "" {
				return id
			}
		}
		return pick(obj, "conversation_id", "conversationId", "session_id", "sessionId")
	case "claude":
		return pick(obj, "session_id", "sessionId")
	case "codex":
		return pick(obj, "thread_id", "threadId", "session_id", "sessionId")
	case "opencode":
		return pick(obj, "sessionID", "session_id", "sessionId")
	default:
		return ""
	}
}

// DetectHarnessAbortError inspects a raw output line emitted by an agent
// harness and returns a non-empty failure reason when the harness reported a
// fatal headless abort (such as agy/jetski permission auto-denial with no
// output) even if the CLI later exits with code 0.
func DetectHarnessAbortError(harness, rawLine string) string {
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" {
		return ""
	}
	norm := NormalizeAgentHarness(harness)
	if !strings.HasPrefix(trimmed, "{") {
		return detectPlainHarnessAbort(norm, trimmed)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return detectPlainHarnessAbort(norm, trimmed)
	}
	switch norm {
	case "agy":
		eventType := strings.ToLower(strings.TrimSpace(asString(obj["event"])))
		if eventType == "error" {
			if msg := firstNonEmptyStrings(asString(obj["error"]), asString(obj["message"])); msg != "" {
				return msg
			}
			if errObj, ok := obj["error"].(map[string]any); ok {
				if msg := firstNonEmptyStrings(asString(errObj["message"]), asString(errObj["detail"])); msg != "" {
					return msg
				}
			}
			return "agy emitted an error event"
		}
		if eventType == "result" {
			if res, ok := obj["result"].(map[string]any); ok {
				if resp := strings.TrimSpace(asString(res["response"])); resp != "" {
					if msg := detectStructuredHarnessAbort(norm, resp); msg != "" {
						return msg
					}
				}
				if isErr, _ := res["is_error"].(bool); isErr {
					return firstNonEmptyStrings(asString(res["error"]), asString(res["response"]), asString(res["status"]), "agy result reported is_error=true")
				}
				switch strings.ToUpper(strings.TrimSpace(asString(res["status"]))) {
				case "ERROR", "FAILED", "ABORTED", "DENIED", "CANCELED", "CANCELLED":
					return firstNonEmptyStrings(asString(res["error"]), asString(res["response"]), "agy result status "+strings.TrimSpace(asString(res["status"])))
				}
			}
		}
		if eventType == "" || eventType == "step_update" {
			if su, ok := obj["step_update"].(map[string]any); ok {
				if delta := strings.TrimSpace(asString(su["text_delta"])); delta != "" {
					if msg := detectStructuredHarnessAbort(norm, delta); msg != "" {
						return msg
					}
				}
			}
		}
	case "claude":
		if strings.EqualFold(strings.TrimSpace(asString(obj["type"])), "result") {
			if isErr, _ := obj["is_error"].(bool); isErr {
				return firstNonEmptyStrings(asString(obj["result"]), asString(obj["error"]), "claude result reported is_error=true")
			}
		}
	}
	return ""
}

func detectPlainHarnessAbort(normHarness, line string) string {
	lower := strings.ToLower(line)
	if normHarness == "agy" {
		if strings.Contains(lower, "agy: no output produced") ||
			strings.Contains(lower, "jetski: no output produced") ||
			strings.Contains(lower, "headless mode cannot prompt for, so it was auto-denied") {
			return line
		}
	}
	return ""
}

// detectStructuredHarnessAbort matches fatal abort text emitted directly inside
// structured JSON response/text_delta fields without false-positiving when an
// agent quotes an earlier abort error inside normal prose or markdown reports.
func detectStructuredHarnessAbort(normHarness, text string) string {
	if normHarness != "agy" {
		return ""
	}
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "agy: no output produced") ||
			strings.HasPrefix(lower, "error: agy: no output produced") ||
			strings.HasPrefix(lower, "jetski: no output produced") ||
			strings.HasPrefix(lower, "error: jetski: no output produced") {
			return line
		}
	}
	return ""
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func firstNonEmptyStrings(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

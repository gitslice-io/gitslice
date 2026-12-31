package runnerd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/friction"
	"gitslice.io/gitslice/cli/internal/transcripts"
)

type agentWorkspaceLayout struct {
	tmpDir     string
	workDir    string
	configDir  string
	metaDir    string
	eventFile  string
	promptFile string
	promptText string
}

func prepareAgentWorkspace(opts AgentExecOptions, harness, sandbox string) (agentWorkspaceLayout, error) {
	tmpDir, err := os.MkdirTemp("", fmt.Sprintf("gitslice-agent-p%d-%s-*", os.Getpid(), sanitizeTempSegment(opts.RunID)))
	if err != nil {
		return agentWorkspaceLayout{}, fmt.Errorf("create temp dir: %w", err)
	}
	// Resolve symlinks (e.g. macOS /var -> /private/var) so the workspace root
	// matches the canonical CWD recorded by coding-agent harnesses in transcripts.
	if resolved, rerr := filepath.EvalSymlinks(tmpDir); rerr == nil && resolved != "" {
		tmpDir = resolved
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = checkexec.RemoveAllWritable(tmpDir)
		}
	}()

	workDir := filepath.Join(tmpDir, "work")
	configDir := filepath.Join(tmpDir, "config")
	metaDir := filepath.Join(tmpDir, "meta")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return agentWorkspaceLayout{}, err
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return agentWorkspaceLayout{}, err
	}
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return agentWorkspaceLayout{}, err
	}

	// Write isolated GS_CONFIG_DIR/config.json containing ONLY the ephemeral run token,
	// plus automatic conversation attachment and (on host runners, unless explicitly
	// disabled via opts.Env["GITSLICE_LOCAL_CI"]) local container CI.
	enableLocalCI := sandbox != AgentSandboxContainer && !agentEnvDisablesLocalCI(opts.Env)
	if err := writeIsolatedGSConfig(configDir, opts.ServerAddr, opts.GSToken, opts.Insecure, harness, enableLocalCI); err != nil {
		return agentWorkspaceLayout{}, fmt.Errorf("write isolated gs config: %w", err)
	}

	eventJSON := strings.TrimSpace(opts.EventJSON)
	if eventJSON == "" {
		eventJSON = "{}"
	}
	eventFile := filepath.Join(metaDir, "event.json")
	if err := os.WriteFile(eventFile, []byte(eventJSON), 0o644); err != nil {
		return agentWorkspaceLayout{}, err
	}

	promptText := strings.TrimSpace(opts.Prompt)
	if promptText == "" {
		eventRef := eventFile
		if sandbox == AgentSandboxContainer {
			eventRef = containerEventFile
		}
		promptText = fmt.Sprintf("Handle Gitslice automation %s for event %s. Full event JSON is at %s.", opts.AutomationID, opts.EventKind, eventRef)
	}
	promptFile := filepath.Join(metaDir, "prompt.md")
	if err := os.WriteFile(promptFile, []byte(promptText+"\n"), 0o644); err != nil {
		return agentWorkspaceLayout{}, err
	}

	cleanupOnErr = false
	return agentWorkspaceLayout{
		tmpDir:     tmpDir,
		workDir:    workDir,
		configDir:  configDir,
		metaDir:    metaDir,
		eventFile:  eventFile,
		promptFile: promptFile,
		promptText: promptText,
	}, nil
}

func hydrateAgentWorkspace(
	runCtx context.Context,
	opts AgentExecOptions,
	ws agentWorkspaceLayout,
	harness string,
	sandbox string,
	baseEnv []string,
	masker *agentLogMasker,
) (map[string]struct{}, error) {
	gsBin := resolveGSBinary(opts.GSBin)
	if opts.SkipWorkspaceInit || strings.TrimSpace(opts.Slice) == "" || gsBin == "" {
		return nil, nil
	}
	if strings.TrimSpace(opts.GSToken) == "" {
		msg := fmt.Sprintf("missing ephemeral GS token in agent assignment for %s (cannot initialize workspace)", opts.Slice)
		masker.emit("stderr", "[runner] "+msg)
		return nil, fmt.Errorf("%s", msg)
	}

	pinnedCommit := strings.TrimSpace(opts.PinnedCommitID)
	if pinnedCommit != "" {
		masker.emit("stdout", fmt.Sprintf("[runner] initializing disposable workspace for %s at %s (harness=%s, sandbox=%s)", opts.Slice, pinnedCommit, harness, sandbox))
	} else {
		masker.emit("stdout", fmt.Sprintf("[runner] initializing disposable workspace for %s (harness=%s, sandbox=%s)", opts.Slice, harness, sandbox))
	}
	warmCache := opts.WarmCache == nil || *opts.WarmCache
	initArgs := []string{"init"}
	if warmCache {
		initArgs = append(initArgs, "--warm-cache")
	}
	if pinnedCommit != "" {
		initArgs = append(initArgs, "--at", pinnedCommit)
	}
	initArgs = append(initArgs, opts.Slice, ".")
	if opts.Insecure {
		initArgs = append([]string{"--insecure"}, initArgs...)
	}
	bootstrapEnv := bootstrapGSEnv(baseEnv)
	initCmd := exec.CommandContext(runCtx, gsBin, initArgs...)
	initCmd.Dir = ws.workDir
	initCmd.Env = bootstrapEnv
	out, ierr := initCmd.CombinedOutput()
	if ierr != nil && warmCache && isUnknownWarmCacheFlag(string(out)) {
		masker.emit("stdout", "[runner] gs init --warm-cache not supported by this gs binary; retrying without --warm-cache")
		fallbackArgs := []string{"init"}
		if pinnedCommit != "" {
			fallbackArgs = append(fallbackArgs, "--at", pinnedCommit)
		}
		fallbackArgs = append(fallbackArgs, opts.Slice, ".")
		if opts.Insecure {
			fallbackArgs = append([]string{"--insecure"}, fallbackArgs...)
		}
		fallbackCmd := exec.CommandContext(runCtx, gsBin, fallbackArgs...)
		fallbackCmd.Dir = ws.workDir
		fallbackCmd.Env = bootstrapEnv
		out, ierr = fallbackCmd.CombinedOutput()
	}
	if ierr != nil {
		masker.emit("stderr", fmt.Sprintf("[runner] gs init failed: %s", strings.TrimSpace(string(out))))
		return nil, fmt.Errorf("gs init %s: %w (%s)", opts.Slice, ierr, masker.mask(strings.TrimSpace(string(out))))
	}

	setupArgs := []string{"workspace", "agent-setup"}
	if opts.Insecure {
		setupArgs = append([]string{"--insecure"}, setupArgs...)
	}
	setupCmd := exec.CommandContext(runCtx, gsBin, setupArgs...)
	setupCmd.Dir = ws.workDir
	setupCmd.Env = bootstrapEnv
	if setupErr := setupCmd.Run(); setupErr == nil {
		// Record any workspace files materialized by gs workspace agent-setup
		// (e.g. .claude/settings.local.json or projected skill symlinks) so
		// post-run uncommitted-edit checks only report changes made by the agent.
		paths, _ := detectWorkspaceUncommittedEdits(opts, ws.workDir, baseEnv, nil)
		if len(paths) > 0 {
			baseline := make(map[string]struct{}, len(paths))
			for _, p := range paths {
				baseline[p] = struct{}{}
			}
			return baseline, nil
		}
	}
	return nil, nil
}

// bootstrapGSEnv returns a copy of baseEnv with CLI friction recording disabled
// so runnerd's own internal bootstrap and post-run helper invocations never
// pollute the agent run's isolated GS_CONFIG_DIR friction log.
func bootstrapGSEnv(baseEnv []string) []string {
	env := make([]string, 0, len(baseEnv)+1)
	for _, entry := range baseEnv {
		if k, _, ok := strings.Cut(entry, "="); ok && strings.EqualFold(strings.TrimSpace(k), friction.SuppressEnvVar) {
			continue
		}
		env = append(env, entry)
	}
	return append(env, friction.SuppressEnvVar+"=1")
}

func writeIsolatedGSConfig(configDir, serverAddr, token string, insecure bool, harness string, enableLocalCI bool) error {
	cfgPayload := map[string]any{
		"server_addr":         serverAddr,
		"token":               token,
		"insecure":            insecure,
		"attach_conversation": true,
		"conversation_mode":   "messages",
	}
	if normHarness, ok := transcripts.SupportedHarness(harness); ok {
		cfgPayload["conversation_harness"] = normHarness
	}
	if enableLocalCI {
		cfgPayload["local_ci"] = true
	}
	cfgBytes, err := json.MarshalIndent(cfgPayload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir, "config.json"), cfgBytes, 0o600)
}

func buildIsolatedAgentEnv(parentEnv []string, configDir, eventFile, promptFile string, opts AgentExecOptions, harness string) []string {
	var env []string
	// Strip host Gitslice auth credentials so the child agent can ONLY use the
	// run's isolated GS_CONFIG_DIR and ephemeral GS_TOKEN.
	for _, entry := range parentEnv {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		switch upper {
		case "GS_TOKEN", "GITSLICE_TOKEN", "GS_CONFIG_DIR", "GITSLICE_CONFIG_DIR", "GITSLICE_API_KEY",
			"GITSLICE_SUPPRESS_FRICTION", "GITSLICE_LOCAL_CI",
			"GS_CONVERSATION_HARNESS", "GS_TRANSCRIPT_PATH",
			"AGY_CONVERSATION_ID", "ANTIGRAVITY_CONVERSATION_ID", "AGY_TRANSCRIPT_PATH", "ANTIGRAVITY_TRANSCRIPT_PATH",
			"CLAUDE_SESSION_ID", "CLAUDE_TRANSCRIPT_PATH",
			"CODEX_THREAD_ID", "CODEX_SESSION_ID", "CODEX_TRANSCRIPT_PATH",
			"OPENCODE_SESSION_ID", "OPENCODE_TRANSCRIPT_PATH":
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GS_CONFIG_DIR="+configDir,
		"GITSLICE_CONFIG_DIR="+configDir,
		"GS_TOKEN="+opts.GSToken,
		"GITSLICE_TOKEN="+opts.GSToken,
		"GITSLICE_SERVER="+opts.ServerAddr,
		"GITSLICE_RUN_ID="+opts.RunID,
		"GITSLICE_ACCOUNT="+opts.Account,
		"GITSLICE_AUTOMATION_ID="+opts.AutomationID,
		"GITSLICE_FOLDER="+opts.Folder,
		"GITSLICE_EVENT="+opts.EventKind,
		"GITSLICE_EVENT_FILE="+eventFile,
		"GITSLICE_PROMPT_FILE="+promptFile,
		"GITSLICE_HARNESS="+harness,
	)
	if v, ok := lookupEnvMapCaseInsensitive(opts.Env, "GITSLICE_LOCAL_CI"); !ok || strings.TrimSpace(v) == "" {
		env = append(env, "GITSLICE_LOCAL_CI=1")
	}
	if normHarness, ok := transcripts.SupportedHarness(harness); ok {
		env = append(env, "GS_CONVERSATION_HARNESS="+normHarness)
	}
	if opts.Slice != "" {
		env = append(env, "GITSLICE_SLICE="+opts.Slice)
	}
	if pinnedCommit := strings.TrimSpace(opts.PinnedCommitID); pinnedCommit != "" {
		env = append(env, "GITSLICE_PINNED_COMMIT="+pinnedCommit)
	}
	if opts.Model != "" {
		env = append(env, "GITSLICE_MODEL="+opts.Model)
	}
	if opts.MaxTurns > 0 {
		env = append(env, fmt.Sprintf("GITSLICE_MAX_TURNS=%d", opts.MaxTurns))
	}
	for k, v := range opts.Env {
		if strings.TrimSpace(k) != "" {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range opts.Secrets {
		if strings.TrimSpace(k) != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// buildMinimalContainerAgentEnv constructs a least-privilege env map for
// containerized agents (written via --env-file). It never inherits host
// os.Environ().
func buildMinimalContainerAgentEnv(serverAddr string, opts AgentExecOptions, harness string) map[string]string {
	env := map[string]string{
		"GS_CONFIG_DIR":          containerConfigDir,
		"GITSLICE_CONFIG_DIR":    containerConfigDir,
		"GS_TOKEN":               opts.GSToken,
		"GITSLICE_TOKEN":         opts.GSToken,
		"GITSLICE_SERVER":        serverAddr,
		"GITSLICE_RUN_ID":        opts.RunID,
		"GITSLICE_ACCOUNT":       opts.Account,
		"GITSLICE_AUTOMATION_ID": opts.AutomationID,
		"GITSLICE_FOLDER":        opts.Folder,
		"GITSLICE_EVENT":         opts.EventKind,
		"GITSLICE_EVENT_FILE":    containerEventFile,
		"GITSLICE_PROMPT_FILE":   containerPromptFile,
		"GITSLICE_HARNESS":       harness,
	}
	if normHarness, ok := transcripts.SupportedHarness(harness); ok {
		env["GS_CONVERSATION_HARNESS"] = normHarness
	}
	if opts.Slice != "" {
		env["GITSLICE_SLICE"] = opts.Slice
	}
	if pinnedCommit := strings.TrimSpace(opts.PinnedCommitID); pinnedCommit != "" {
		env["GITSLICE_PINNED_COMMIT"] = pinnedCommit
	}
	if opts.Model != "" {
		env["GITSLICE_MODEL"] = opts.Model
	}
	if opts.MaxTurns > 0 {
		env["GITSLICE_MAX_TURNS"] = fmt.Sprintf("%d", opts.MaxTurns)
	}
	for k, v := range opts.Env {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			env[trimmed] = v
		}
	}
	for k, v := range opts.Secrets {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			env[trimmed] = v
		}
	}
	return env
}

func defaultLLMKeySet() map[string]bool {
	m := make(map[string]bool, len(DefaultAgentPassEnvKeys))
	for _, k := range DefaultAgentPassEnvKeys {
		m[k] = true
	}
	return m
}

func isUnknownWarmCacheFlag(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "warm-cache") &&
		(strings.Contains(lower, "unknown flag") ||
			strings.Contains(lower, "unknown shorthand") ||
			strings.Contains(lower, "flag provided but not defined") ||
			strings.Contains(lower, "unrecognized"))
}

func resolveGSBinary(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if exe, err := os.Executable(); err == nil && strings.Contains(filepath.Base(exe), "gs") {
		return exe
	}
	if p, err := exec.LookPath("gs"); err == nil {
		return p
	}
	return ""
}

func lookupEnvMapCaseInsensitive(env map[string]string, key string) (string, bool) {
	if len(env) == 0 {
		return "", false
	}
	if v, ok := env[key]; ok {
		return v, true
	}
	for k, v := range env {
		if strings.EqualFold(strings.TrimSpace(k), key) {
			return v, true
		}
	}
	return "", false
}

func envBoolFalsy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return true
	default:
		return false
	}
}

func agentEnvDisablesLocalCI(env map[string]string) bool {
	v, ok := lookupEnvMapCaseInsensitive(env, "GITSLICE_LOCAL_CI")
	return ok && envBoolFalsy(v)
}

func sanitizeTempSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	return b.String()
}

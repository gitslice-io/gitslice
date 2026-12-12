package runnerd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/secretmask"
)

// AgentExecOptions configures one local BYOA agent run inside an isolated
// disposable workspace and ephemeral GS_CONFIG_DIR.
type AgentExecOptions struct {
	RunID             string
	Account           string
	AutomationID      string
	Folder            string
	EventKind         string
	EventJSON         string
	Harness           string // requested harness ("auto", "claude", "codex", "opencode", "agy", "custom")
	EnabledHarnesses  []string
	Model             string
	Slice             string
	MaxTurns          int32
	Prompt            string
	GSToken           string
	ServerAddr        string
	Insecure          bool
	Sandbox           string
	CustomCmd         string
	Env               map[string]string
	Secrets           map[string]string
	SecretMaskValues  []string
	Timeout           time.Duration
	GSBin             string            // optional path to gs binary (defaults to os.Executable / PATH)
	SkipWorkspaceInit bool              // unit tests without a live server
	BinOverrides      map[string]string // optional test overrides for harness binaries
	OnLogLine         func(stream, line string)
	CancelGracePeriod time.Duration
}

// AgentExecResult summarizes one local agent run.
type AgentExecResult struct {
	Harness     string
	Sandbox     string
	ExitCode    int
	Canceled    bool
	TimedOut    bool
	Err         error
	ChangesetID string
	Outputs     map[string]string
}

// ExecuteAgentJob runs one claimed action.agent job inside a fresh disposable
// temp directory with an isolated GS_CONFIG_DIR containing ONLY the run's
// ephemeral GS_TOKEN (never exposing host ~/.gitslice/config.json).
func ExecuteAgentJob(ctx context.Context, opts AgentExecOptions) AgentExecResult {
	sandbox, err := ValidateAgentSandbox(opts.Sandbox)
	if err != nil {
		return AgentExecResult{Err: err, ExitCode: 1}
	}
	harness, err := SelectHarness(opts.Harness, opts.EnabledHarnesses)
	if err != nil {
		return AgentExecResult{Sandbox: sandbox, Err: err, ExitCode: 1}
	}

	maskValues := append([]string(nil), opts.SecretMaskValues...)
	if opts.GSToken != "" {
		maskValues = append(maskValues, opts.GSToken)
	}
	for _, v := range opts.Secrets {
		if v != "" {
			maskValues = append(maskValues, v)
		}
	}
	masker := secretmask.New(maskValues)

	emitLog := func(stream, line string) {
		if opts.OnLogLine == nil {
			return
		}
		clean := masker.Mask(strings.TrimRight(line, "\r\n"))
		if clean != "" {
			opts.OnLogLine(stream, clean)
		}
	}

	tmpDir, err := os.MkdirTemp("", "gitslice-agent-"+sanitizeTempSegment(opts.RunID)+"-*")
	if err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("create temp dir: %w", err), ExitCode: 1}
	}
	defer os.RemoveAll(tmpDir)

	workDir := filepath.Join(tmpDir, "work")
	configDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}

	// Write isolated GS_CONFIG_DIR/config.json containing ONLY the ephemeral run token.
	cfgPayload := map[string]any{
		"server_addr": opts.ServerAddr,
		"token":       opts.GSToken,
		"insecure":    opts.Insecure,
	}
	cfgBytes, _ := json.MarshalIndent(cfgPayload, "", "  ")
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), cfgBytes, 0o600); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("write isolated gs config: %w", err), ExitCode: 1}
	}

	eventJSON := strings.TrimSpace(opts.EventJSON)
	if eventJSON == "" {
		eventJSON = "{}"
	}
	eventFile := filepath.Join(tmpDir, "event.json")
	if err := os.WriteFile(eventFile, []byte(eventJSON), 0o600); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}

	promptText := strings.TrimSpace(opts.Prompt)
	if promptText == "" {
		promptText = fmt.Sprintf("Handle Gitslice automation %s for event %s. Full event JSON is at %s.", opts.AutomationID, opts.EventKind, eventFile)
	}
	promptFile := filepath.Join(tmpDir, "prompt.md")
	if err := os.WriteFile(promptFile, []byte(promptText+"\n"), 0o600); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}

	baseEnv := buildIsolatedAgentEnv(os.Environ(), configDir, eventFile, promptFile, opts, harness)

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Hydrate disposable workspace if a target slice is specified.
	gsBin := resolveGSBinary(opts.GSBin)
	if !opts.SkipWorkspaceInit && strings.TrimSpace(opts.Slice) != "" && gsBin != "" {
		emitLog("stdout", fmt.Sprintf("[runner] initializing disposable workspace for %s (harness=%s, sandbox=%s)", opts.Slice, harness, sandbox))
		initArgs := []string{"init", opts.Slice, "."}
		if opts.Insecure {
			initArgs = append([]string{"--insecure"}, initArgs...)
		}
		initCmd := exec.CommandContext(runCtx, gsBin, initArgs...)
		initCmd.Dir = workDir
		initCmd.Env = baseEnv
		if out, ierr := initCmd.CombinedOutput(); ierr != nil {
			emitLog("stderr", fmt.Sprintf("[runner] gs init failed: %s", strings.TrimSpace(string(out))))
			return AgentExecResult{
				Harness:  harness,
				Sandbox:  sandbox,
				ExitCode: 1,
				Err:      fmt.Errorf("gs init %s: %w (%s)", opts.Slice, ierr, masker.Mask(strings.TrimSpace(string(out)))),
			}
		}
		setupArgs := []string{"workspace", "agent-setup"}
		if opts.Insecure {
			setupArgs = append([]string{"--insecure"}, setupArgs...)
		}
		setupCmd := exec.CommandContext(runCtx, gsBin, setupArgs...)
		setupCmd.Dir = workDir
		setupCmd.Env = baseEnv
		_ = setupCmd.Run()
	}

	cmd, stdin, err := BuildHarnessCommand(runCtx, HarnessCommandSpec{
		Harness:      harness,
		Model:        opts.Model,
		MaxTurns:     opts.MaxTurns,
		Prompt:       promptText,
		PromptFile:   promptFile,
		EventFile:    eventFile,
		WorkDir:      workDir,
		ConfigDir:    configDir,
		CustomCmd:    opts.CustomCmd,
		Sandbox:      sandbox,
		BinOverrides: opts.BinOverrides,
	})
	if err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}
	cmd.Env = baseEnv
	if stdin != nil {
		cmd.Stdin = stdin
	}
	configureAgentProcessGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}

	emitLog("stdout", fmt.Sprintf("[runner] starting %s agent (run=%s)", harness, opts.RunID))
	if err := cmd.Start(); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("start harness %s: %w", harness, err), ExitCode: 1}
	}

	// Watch context cancellation/timeout to cleanly terminate the entire process group.
	waitDone := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			terminateAgentProcessGroup(cmd, opts.CancelGracePeriod)
		case <-waitDone:
		}
	}()

	var streamWG sync.WaitGroup
	streamWG.Add(2)
	go func() {
		defer streamWG.Done()
		streamHarnessOutput(stdoutPipe, harness, "stdout", emitLog)
	}()
	go func() {
		defer streamWG.Done()
		streamHarnessOutput(stderrPipe, harness, "stderr", emitLog)
	}()

	streamWG.Wait()
	waitErr := cmd.Wait()
	close(waitDone)

	res := AgentExecResult{
		Harness: harness,
		Sandbox: sandbox,
		Outputs: map[string]string{
			"harness": harness,
			"sandbox": sandbox,
		},
	}

	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = 1
		}
		switch {
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			res.TimedOut = true
			res.Err = fmt.Errorf("agent %s timed out after %s", harness, timeout)
		case ctx.Err() != nil:
			res.Canceled = true
			res.Err = fmt.Errorf("agent %s canceled", harness)
		default:
			res.Err = fmt.Errorf("agent %s exited with code %d: %w", harness, res.ExitCode, waitErr)
		}
	}
	res.Outputs["exit_code"] = fmt.Sprintf("%d", res.ExitCode)

	// Best-effort discovery of a changeset created in the disposable workspace.
	if csID := detectWorkspaceChangesetID(workDir); csID != "" {
		res.ChangesetID = csID
		res.Outputs["changeset_id"] = csID
	}

	return res
}

func streamHarnessOutput(r io.Reader, harness, stream string, emit func(stream, line string)) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := FormatHarnessStreamLine(harness, scanner.Text())
		if line != "" {
			emit(stream, line)
		}
	}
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
		if upper == "GS_TOKEN" || upper == "GITSLICE_TOKEN" || upper == "GS_CONFIG_DIR" || upper == "GITSLICE_CONFIG_DIR" || upper == "GITSLICE_API_KEY" {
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
	if opts.Slice != "" {
		env = append(env, "GITSLICE_SLICE="+opts.Slice)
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

func detectWorkspaceChangesetID(workDir string) string {
	data, err := os.ReadFile(filepath.Join(workDir, ".gs", "workspace.json"))
	if err != nil {
		return ""
	}
	var meta struct {
		CurrentChangesetID string `json:"current_changeset_id"`
		ChangesetID        string `json:"changeset_id"`
	}
	if json.Unmarshal(data, &meta) != nil {
		return ""
	}
	if meta.CurrentChangesetID != "" {
		return meta.CurrentChangesetID
	}
	return meta.ChangesetID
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

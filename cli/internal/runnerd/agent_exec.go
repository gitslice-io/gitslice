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

	"gitslice.io/gitslice/cli/internal/checkexec"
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
	AgentRuntime      string // "auto", "container", "docker", "podman"
	Image             string // explicit container image override
	PassEnvKeys       []string
	AllowedHosts      []string
	UseProxy          *bool // nil defaults to true in container sandbox mode
	Memory            string
	CPUs              string
	WarmCache         *bool // nil defaults to true
	CustomCmd         string
	Env               map[string]string
	Secrets           map[string]string
	SecretMaskValues  []string
	Timeout           time.Duration
	GSBin             string                 // optional path to gs binary (defaults to os.Executable / PATH)
	SkipWorkspaceInit bool                   // unit tests without a live server
	BinOverrides      map[string]string      // optional test overrides for harness binaries
	RuntimeOverride   *checkexec.RuntimeInfo // optional test override for container runtime detection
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

type agentLogMasker struct {
	mu     sync.RWMutex
	values []string
	masker *secretmask.Masker
	onLine func(stream, line string)
}

func newAgentLogMasker(opts AgentExecOptions) *agentLogMasker {
	vals := append([]string(nil), opts.SecretMaskValues...)
	if opts.GSToken != "" {
		vals = append(vals, opts.GSToken)
	}
	for _, v := range opts.Secrets {
		if v != "" {
			vals = append(vals, v)
		}
	}
	return &agentLogMasker{
		values: vals,
		masker: secretmask.New(vals),
		onLine: opts.OnLogLine,
	}
}

func (m *agentLogMasker) addValues(vals ...string) {
	added := false
	m.mu.Lock()
	for _, v := range vals {
		if v != "" {
			m.values = append(m.values, v)
			added = true
		}
	}
	if added {
		m.masker = secretmask.New(m.values)
	}
	m.mu.Unlock()
}

func (m *agentLogMasker) mask(s string) string {
	m.mu.RLock()
	masker := m.masker
	m.mu.RUnlock()
	return masker.Mask(s)
}

func (m *agentLogMasker) emit(stream, line string) {
	if m.onLine == nil {
		return
	}
	clean := m.mask(strings.TrimRight(line, "\r\n"))
	if clean != "" {
		m.onLine(stream, clean)
	}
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

	masker := newAgentLogMasker(opts)

	ws, err := prepareAgentWorkspace(opts, sandbox)
	if err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}
	defer os.RemoveAll(ws.tmpDir)

	hostEnviron := os.Environ()
	baseEnv := buildIsolatedAgentEnv(hostEnviron, ws.configDir, ws.eventFile, ws.promptFile, opts, harness)

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Hydrate disposable workspace on the host if a target slice is specified.
	if err := hydrateAgentWorkspace(runCtx, opts, ws, harness, sandbox, baseEnv, masker); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, ExitCode: 1, Err: err}
	}

	var cmd *exec.Cmd
	var stdin io.Reader
	var cleanupContainer func()

	if sandbox == AgentSandboxContainer {
		launch, err := prepareAgentContainerLaunch(runCtx, opts, ws, harness, sandbox, hostEnviron, masker)
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}
		if launch.cleanupDefer != nil {
			defer launch.cleanupDefer()
		}
		cmd = launch.cmd
		stdin = launch.stdin
		cleanupContainer = launch.cleanupContainer
	} else {
		cmd, stdin, err = BuildHarnessCommand(runCtx, HarnessCommandSpec{
			Harness:      harness,
			Model:        opts.Model,
			MaxTurns:     opts.MaxTurns,
			Prompt:       ws.promptText,
			PromptFile:   ws.promptFile,
			EventFile:    ws.eventFile,
			WorkDir:      ws.workDir,
			ConfigDir:    ws.configDir,
			MetaDir:      ws.metaDir,
			CustomCmd:    opts.CustomCmd,
			Sandbox:      sandbox,
			BinOverrides: opts.BinOverrides,
		})
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}
		cmd.Env = baseEnv
	}

	return runAgentCommand(ctx, runCtx, cmd, stdin, cleanupContainer, harness, sandbox, timeout, opts, ws.workDir, masker)
}

func runAgentCommand(
	ctx context.Context,
	runCtx context.Context,
	cmd *exec.Cmd,
	stdin io.Reader,
	cleanupContainer func(),
	harness string,
	sandbox string,
	timeout time.Duration,
	opts AgentExecOptions,
	workDir string,
	masker *agentLogMasker,
) AgentExecResult {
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

	masker.emit("stdout", fmt.Sprintf("[runner] starting %s agent (run=%s)", harness, opts.RunID))
	if err := cmd.Start(); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("start harness %s: %w", harness, err), ExitCode: 1}
	}

	// Watch context cancellation/timeout to cleanly terminate the container/VM
	// and entire local process group.
	waitDone := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			if cleanupContainer != nil {
				cleanupContainer()
			}
			terminateAgentProcessGroup(cmd, opts.CancelGracePeriod)
		case <-waitDone:
		}
	}()

	var streamWG sync.WaitGroup
	streamWG.Add(2)
	go func() {
		defer streamWG.Done()
		streamHarnessOutput(stdoutPipe, harness, "stdout", masker.emit)
	}()
	go func() {
		defer streamWG.Done()
		streamHarnessOutput(stderrPipe, harness, "stderr", masker.emit)
	}()

	streamWG.Wait()
	waitErr := cmd.Wait()
	close(waitDone)

	if cleanupContainer != nil && (waitErr != nil || runCtx.Err() != nil) {
		cleanupContainer()
	}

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

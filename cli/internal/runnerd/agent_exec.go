package runnerd

import (
	"bufio"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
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

	var maskMu sync.RWMutex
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
	addMaskValues := func(vals ...string) {
		added := false
		maskMu.Lock()
		for _, v := range vals {
			if v != "" {
				maskValues = append(maskValues, v)
				added = true
			}
		}
		if added {
			masker = secretmask.New(maskValues)
		}
		maskMu.Unlock()
	}
	maskText := func(s string) string {
		maskMu.RLock()
		m := masker
		maskMu.RUnlock()
		return m.Mask(s)
	}

	emitLog := func(stream, line string) {
		if opts.OnLogLine == nil {
			return
		}
		clean := maskText(strings.TrimRight(line, "\r\n"))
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
	metaDir := filepath.Join(tmpDir, "meta")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}

	// Write isolated GS_CONFIG_DIR/config.json containing ONLY the ephemeral run token.
	if err := writeIsolatedGSConfig(configDir, opts.ServerAddr, opts.GSToken, opts.Insecure); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("write isolated gs config: %w", err), ExitCode: 1}
	}

	eventJSON := strings.TrimSpace(opts.EventJSON)
	if eventJSON == "" {
		eventJSON = "{}"
	}
	eventFile := filepath.Join(metaDir, "event.json")
	if err := os.WriteFile(eventFile, []byte(eventJSON), 0o644); err != nil {
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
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
		return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
	}

	hostEnviron := os.Environ()
	baseEnv := buildIsolatedAgentEnv(hostEnviron, configDir, eventFile, promptFile, opts, harness)

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Hydrate disposable workspace on the host if a target slice is specified.
	gsBin := resolveGSBinary(opts.GSBin)
	if !opts.SkipWorkspaceInit && strings.TrimSpace(opts.Slice) != "" && gsBin != "" {
		emitLog("stdout", fmt.Sprintf("[runner] initializing disposable workspace for %s (harness=%s, sandbox=%s)", opts.Slice, harness, sandbox))
		warmCache := opts.WarmCache == nil || *opts.WarmCache
		initArgs := []string{"init"}
		if warmCache {
			initArgs = append(initArgs, "--warm-cache")
		}
		initArgs = append(initArgs, opts.Slice, ".")
		if opts.Insecure {
			initArgs = append([]string{"--insecure"}, initArgs...)
		}
		initCmd := exec.CommandContext(runCtx, gsBin, initArgs...)
		initCmd.Dir = workDir
		initCmd.Env = baseEnv
		out, ierr := initCmd.CombinedOutput()
		if ierr != nil && warmCache && isUnknownWarmCacheFlag(string(out)) {
			emitLog("stdout", "[runner] gs init --warm-cache not supported by this gs binary; retrying without --warm-cache")
			fallbackArgs := []string{"init", opts.Slice, "."}
			if opts.Insecure {
				fallbackArgs = append([]string{"--insecure"}, fallbackArgs...)
			}
			fallbackCmd := exec.CommandContext(runCtx, gsBin, fallbackArgs...)
			fallbackCmd.Dir = workDir
			fallbackCmd.Env = baseEnv
			out, ierr = fallbackCmd.CombinedOutput()
		}
		if ierr != nil {
			emitLog("stderr", fmt.Sprintf("[runner] gs init failed: %s", strings.TrimSpace(string(out))))
			return AgentExecResult{
				Harness:  harness,
				Sandbox:  sandbox,
				ExitCode: 1,
				Err:      fmt.Errorf("gs init %s: %w (%s)", opts.Slice, ierr, maskText(strings.TrimSpace(string(out)))),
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

	var cmd *exec.Cmd
	var stdin io.Reader
	var cleanupContainer func()

	if sandbox == AgentSandboxContainer {
		var rt checkexec.RuntimeInfo
		if opts.RuntimeOverride != nil {
			rt = *opts.RuntimeOverride
		} else {
			rtPref := strings.TrimSpace(opts.AgentRuntime)
			if rtPref == "" {
				rtPref = strings.TrimSpace(os.Getenv(AgentContainerRuntimeEnv))
			}
			rt = checkexec.DetectAgentSandboxRuntime(runCtx, rtPref)
		}
		if !rt.OK() || strings.TrimSpace(rt.Path) == "" {
			errMsg := "--agent-sandbox container requested, but no usable container runtime is available"
			if rt.Err != nil {
				errMsg = fmt.Sprintf("--agent-sandbox container: %v", rt.Err)
			}
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: errors.New(errMsg), ExitCode: 1}
		}

		imageOverride := strings.TrimSpace(opts.Image)
		if imageOverride == "" {
			imageOverride = strings.TrimSpace(os.Getenv(AgentImageEnv))
		}
		image, err := ResolveAgentSandboxImage(runCtx, rt, harness, imageOverride)
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}

		passEnvKeys, err := ParseAgentPassEnv(opts.PassEnvKeys)
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}
		allowedHosts, err := ParseAgentEgressAllow(opts.AllowedHosts)
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}

		mem := strings.TrimSpace(opts.Memory)
		if mem == "" {
			mem = strings.TrimSpace(os.Getenv(AgentMemoryEnv))
		}
		cpus := strings.TrimSpace(opts.CPUs)
		if cpus == "" {
			cpus = strings.TrimSpace(os.Getenv(AgentCPUsEnv))
		}

		useProxy := true
		if opts.UseProxy != nil {
			useProxy = *opts.UseProxy
		} else if parsed, set, perr := ParseAgentProxyEnv(os.Getenv(AgentProxyEnv)); perr != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: perr, ExitCode: 1}
		} else if set {
			useProxy = parsed
		}

		bindAddr, containerHost := DefaultAgentProxyBindAndHost(rt.Name)
		containerServerAddr := rewriteServerAddrForContainer(opts.ServerAddr, containerHost)
		if containerServerAddr != opts.ServerAddr {
			if err := writeIsolatedGSConfig(configDir, containerServerAddr, opts.GSToken, opts.Insecure); err != nil {
				return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("rewrite isolated container gs config: %w", err), ExitCode: 1}
			}
		}

		// Build a minimal, least-privilege container environment (NEVER forwarding full os.Environ()).
		containerEnv := buildMinimalContainerAgentEnv(containerServerAddr, opts, harness)
		hostEnvMap := parseHostEnvMap(hostEnviron)

		if useProxy {
			proxy, err := StartAgentProxy(AgentProxyConfig{
				BindAddr:          bindAddr,
				ContainerHost:     containerHost,
				ServerAddr:        opts.ServerAddr,
				Insecure:          opts.Insecure,
				ExtraAllowedHosts: allowedHosts,
				HostEnv:           hostEnviron,
				PassEnvKeys:       passEnvKeys,
				OnBlocked: func(host string) {
					emitLog("stderr", fmt.Sprintf("[sandbox] blocked egress to %s", host))
				},
			})
			if err != nil {
				return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("start agent sandbox proxy: %w", err), ExitCode: 1}
			}
			defer func() { _ = proxy.Close() }()

			addMaskValues(proxy.SecretValues()...)

			// Forward any non-LLM extra keys explicitly requested via --agent-pass-env.
			llmKeys := defaultLLMKeySet()
			for _, k := range passEnvKeys {
				if llmKeys[k] {
					continue
				}
				if val, ok := hostEnvMap[k]; ok && val != "" && !strings.ContainsAny(val, "\r\n\x00") {
					containerEnv[k] = val
					addMaskValues(val)
				}
			}
			// Merge proxy env (dummy gsap_* tokens + *_BASE_URL + HTTP_PROXY/HTTPS_PROXY).
			for k, v := range proxy.ContainerEnv() {
				containerEnv[k] = v
			}
		} else {
			allowKeys := make([]string, 0, len(DefaultAgentPassEnvKeys)+len(passEnvKeys))
			allowKeys = append(allowKeys, DefaultAgentPassEnvKeys...)
			allowKeys = append(allowKeys, passEnvKeys...)
			seenKey := make(map[string]bool, len(allowKeys))
			for _, k := range allowKeys {
				if k == "" || seenKey[k] {
					continue
				}
				seenKey[k] = true
				if val, ok := hostEnvMap[k]; ok && val != "" && !strings.ContainsAny(val, "\r\n\x00") {
					containerEnv[k] = val
					addMaskValues(val)
				}
			}
		}

		envFile, cleanupEnvFile, err := checkexec.WriteContainerEnvFile(containerEnv, "")
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: fmt.Errorf("write container env file: %w", err), ExitCode: 1}
		}
		defer cleanupEnvFile()

		containerName, err := newAgentContainerName(opts.RunID)
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}

		cmd, stdin, err = BuildHarnessCommand(runCtx, HarnessCommandSpec{
			Harness:        harness,
			Model:          opts.Model,
			MaxTurns:       opts.MaxTurns,
			Prompt:         promptText,
			PromptFile:     promptFile,
			EventFile:      eventFile,
			WorkDir:        workDir,
			ConfigDir:      configDir,
			MetaDir:        metaDir,
			CustomCmd:      opts.CustomCmd,
			Sandbox:        sandbox,
			Runtime:        rt,
			Image:          image,
			ContainerName:  containerName,
			EnvFile:        envFile,
			Memory:         mem,
			CPUs:           cpus,
			AddHostGateway: useProxy || containerServerAddr != opts.ServerAddr,
			BinOverrides:   opts.BinOverrides,
		})
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}
		cmd.Env = checkexec.ContainerEnvForRuntime(rt)

		var removeOnce sync.Once
		rtPath := rt.Path
		cleanupContainer = func() {
			removeOnce.Do(func() {
				checkexec.RemoveContainer(rtPath, containerName)
			})
		}
	} else {
		cmd, stdin, err = BuildHarnessCommand(runCtx, HarnessCommandSpec{
			Harness:      harness,
			Model:        opts.Model,
			MaxTurns:     opts.MaxTurns,
			Prompt:       promptText,
			PromptFile:   promptFile,
			EventFile:    eventFile,
			WorkDir:      workDir,
			ConfigDir:    configDir,
			MetaDir:      metaDir,
			CustomCmd:    opts.CustomCmd,
			Sandbox:      sandbox,
			BinOverrides: opts.BinOverrides,
		})
		if err != nil {
			return AgentExecResult{Harness: harness, Sandbox: sandbox, Err: err, ExitCode: 1}
		}
		cmd.Env = baseEnv
	}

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
		streamHarnessOutput(stdoutPipe, harness, "stdout", emitLog)
	}()
	go func() {
		defer streamWG.Done()
		streamHarnessOutput(stderrPipe, harness, "stderr", emitLog)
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

func writeIsolatedGSConfig(configDir, serverAddr, token string, insecure bool) error {
	cfgPayload := map[string]any{
		"server_addr": serverAddr,
		"token":       token,
		"insecure":    insecure,
	}
	cfgBytes, err := json.MarshalIndent(cfgPayload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir, "config.json"), cfgBytes, 0o600)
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
	if opts.Slice != "" {
		env["GITSLICE_SLICE"] = opts.Slice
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

func newAgentContainerName(runID string) (string, error) {
	var b [4]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate agent container name: %w", err)
	}
	seg := sanitizeContainerNameSegment(runID)
	return "gitslice-agent-" + seg + "-" + hex.EncodeToString(b[:]), nil
}

func sanitizeContainerNameSegment(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			if b.Len() >= 24 {
				break
			}
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

func isUnknownWarmCacheFlag(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "warm-cache") &&
		(strings.Contains(lower, "unknown flag") ||
			strings.Contains(lower, "unknown shorthand") ||
			strings.Contains(lower, "flag provided but not defined") ||
			strings.Contains(lower, "unrecognized"))
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// rewriteServerAddrForContainer replaces loopback hostnames (localhost,
// 127.0.0.1, ::1) with containerHost so `gs` inside a container/microVM can
// reach a local dev server, while leaving remote hosts (e.g. api.gitslice.io)
// untouched.
func rewriteServerAddrForContainer(serverAddr, containerHost string) string {
	addr := strings.TrimSpace(serverAddr)
	hostTarget := strings.TrimSpace(containerHost)
	if addr == "" || hostTarget == "" || isLoopbackHostname(hostTarget) {
		return serverAddr
	}
	if strings.Contains(addr, "://") {
		u, err := url.Parse(addr)
		if err != nil || u.Host == "" {
			return serverAddr
		}
		if !isLoopbackHostname(u.Hostname()) {
			return serverAddr
		}
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(hostTarget, port)
		} else {
			u.Host = hostTarget
		}
		return u.String()
	}
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if isLoopbackHostname(host) {
			return net.JoinHostPort(hostTarget, port)
		}
		return serverAddr
	}
	if isLoopbackHostname(addr) {
		return hostTarget
	}
	return serverAddr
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

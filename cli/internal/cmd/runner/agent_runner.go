package runner

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/contracts/checks"
)

type runnerClaimAgent struct {
	Harness        string   `json:"harness"`
	Model          string   `json:"model,omitempty"`
	Slice          string   `json:"slice,omitempty"`
	Role           string   `json:"role"`
	WritePaths     []string `json:"write_paths,omitempty"`
	MaxChangesets  int32    `json:"max_changesets"`
	MaxTurns       int32    `json:"max_turns"`
	Prompt         string   `json:"prompt"`
	GSToken        string   `json:"gs_token"`
	Image          string   `json:"image,omitempty"`
	AllowedHosts   []string `json:"allowed_hosts,omitempty"`
	WarmCache      *bool    `json:"warm_cache,omitempty"`
	PinnedCommitID string   `json:"pinned_commit_id,omitempty"`
}

type activeRunTracker struct {
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	onIdle  func()
}

func newActiveRunTracker() *activeRunTracker {
	return &activeRunTracker{cancels: map[string]context.CancelFunc{}}
}

func (t *activeRunTracker) SetOnIdle(fn func()) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.onIdle = fn
	t.mu.Unlock()
}

func (t *activeRunTracker) Register(runID string, cancel context.CancelFunc) {
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	t.cancels[runID] = cancel
	t.mu.Unlock()
}

func (t *activeRunTracker) Unregister(runID string) {
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	delete(t.cancels, runID)
	idle := len(t.cancels) == 0
	onIdle := t.onIdle
	t.mu.Unlock()
	if idle && onIdle != nil {
		onIdle()
	}
}

func (t *activeRunTracker) Cancel(runID string) bool {
	if t == nil || runID == "" {
		return false
	}
	t.mu.Lock()
	cancel := t.cancels[runID]
	t.mu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

func (t *activeRunTracker) Count() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.cancels)
}

type pollAgentOptions struct {
	Harnesses            []string
	CustomCmd            string
	Sandbox              string
	AgentRuntime         string
	Image                string
	PassEnv              []string
	EgressAllow          []string
	UseProxy             *bool
	Memory               string
	CPUs                 string
	SkipPermissions      bool
	ServerAddr           string
	Insecure             bool
	WakeCh               <-chan struct{}
	PushConnected        func() bool
	PushFallbackInterval time.Duration
	ActiveRuns           *activeRunTracker
}

type agentFlagInput struct {
	Harnesses          []string
	Cmd                string
	Sandbox            string
	SandboxSet         bool
	Runtime            string
	Image              string
	PassEnv            []string
	EgressAllow        []string
	Proxy              bool
	ProxySet           bool
	Memory             string
	MemorySet          bool
	CPUs               string
	CPUsSet            bool
	SkipPermissions    bool
	SkipPermissionsSet bool
}

type resolvedAgentConfig struct {
	Harnesses       []string
	CustomCmd       string
	Sandbox         string
	AgentRuntime    string
	Image           string
	PassEnv         []string
	EgressAllow     []string
	Proxy           bool
	Memory          string
	CPUs            string
	SkipPermissions bool
}

func resolveAgentFlagConfig(in agentFlagInput) (resolvedAgentConfig, error) {
	agentCmd := strings.TrimSpace(in.Cmd)
	if agentCmd == "" {
		agentCmd = strings.TrimSpace(os.Getenv("GITSLICE_AGENT_CMD"))
	}
	rawHarnesses := append([]string(nil), in.Harnesses...)
	if len(rawHarnesses) == 0 {
		if envH := strings.TrimSpace(os.Getenv("GITSLICE_AGENT_HARNESS")); envH != "" {
			rawHarnesses = append(rawHarnesses, envH)
		}
	}
	enabledHarnesses, err := runnerd.ParseAgentHarnesses(rawHarnesses, agentCmd != "")
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "Use --agent-harness auto, claude, codex, opencode, agy, or custom (with --agent-cmd).")
	}

	rawSandbox := strings.TrimSpace(in.Sandbox)
	if !in.SandboxSet {
		if envS := strings.TrimSpace(os.Getenv("GITSLICE_AGENT_SANDBOX")); envS != "" {
			rawSandbox = envS
		}
	}
	agentSandbox, err := runnerd.ValidateAgentSandbox(rawSandbox)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "Use --agent-sandbox host or container.")
	}

	rawRuntime := strings.TrimSpace(in.Runtime)
	if rawRuntime == "" {
		rawRuntime = strings.TrimSpace(os.Getenv(runnerd.AgentContainerRuntimeEnv))
	}
	agentRuntime, err := checkexec.ValidateRuntimePreference(rawRuntime)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "Use --agent-runtime auto, container, docker, or podman.")
	}

	agentImage := strings.TrimSpace(in.Image)
	if agentImage == "" {
		agentImage = strings.TrimSpace(os.Getenv(runnerd.AgentImageEnv))
	}
	if agentImage != "" {
		if err := checks.ValidateImageRef(agentImage); err != nil {
			return resolvedAgentConfig{}, clibase.UserError("invalid_args", "invalid --agent-image: "+err.Error(), "")
		}
	}

	rawPassEnv := append([]string(nil), in.PassEnv...)
	if len(rawPassEnv) == 0 {
		if envP := strings.TrimSpace(os.Getenv(runnerd.AgentPassEnvVar)); envP != "" {
			rawPassEnv = append(rawPassEnv, envP)
		}
	}
	passEnv, err := runnerd.ParseAgentPassEnv(rawPassEnv)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	rawEgress := append([]string(nil), in.EgressAllow...)
	if len(rawEgress) == 0 {
		if envE := strings.TrimSpace(os.Getenv(runnerd.AgentEgressAllowEnv)); envE != "" {
			rawEgress = append(rawEgress, envE)
		}
	}
	egressAllow, err := runnerd.ParseAgentEgressAllow(rawEgress)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	useProxy := true
	if in.ProxySet {
		useProxy = in.Proxy
	} else if parsed, set, perr := runnerd.ParseAgentProxyEnv(os.Getenv(runnerd.AgentProxyEnv)); perr != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", perr.Error(), "Set GITSLICE_AGENT_PROXY to true or false.")
	} else if set {
		useProxy = parsed
	}

	rawMemory := strings.TrimSpace(in.Memory)
	if !in.MemorySet {
		if envM := strings.TrimSpace(os.Getenv(runnerd.AgentMemoryEnv)); envM != "" {
			rawMemory = envM
		}
	}
	agentMemory, err := runnerd.ValidateAgentMemory(rawMemory)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	rawCPUs := strings.TrimSpace(in.CPUs)
	if !in.CPUsSet {
		if envC := strings.TrimSpace(os.Getenv(runnerd.AgentCPUsEnv)); envC != "" {
			rawCPUs = envC
		}
	}
	agentCPUs, err := runnerd.ValidateAgentCPUs(rawCPUs)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	skipPermissions := false
	if in.SkipPermissionsSet {
		skipPermissions = in.SkipPermissions
	} else if parsed, set, serr := runnerd.ParseAgentSkipPermissionsEnv(os.Getenv(runnerd.AgentSkipPermissionsEnv)); serr != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", serr.Error(), "Set GITSLICE_AGENT_SKIP_PERMISSIONS to true or false.")
	} else if set {
		skipPermissions = parsed
	}

	return resolvedAgentConfig{
		Harnesses:       enabledHarnesses,
		CustomCmd:       agentCmd,
		Sandbox:         agentSandbox,
		AgentRuntime:    agentRuntime,
		Image:           agentImage,
		PassEnv:         passEnv,
		EgressAllow:     egressAllow,
		Proxy:           useProxy,
		Memory:          agentMemory,
		CPUs:            agentCPUs,
		SkipPermissions: skipPermissions,
	}, nil
}

func executeAgentRunnerJob(ctx context.Context, client *http.Client, baseURL string, job *runnerClaimJob, agentOpts pollAgentOptions) error {
	if job == nil || job.Agent == nil {
		return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
			"runToken": job.RunToken,
			"outcome":  "errored",
			"error":    "runner claimed action.agent job without agent payload",
			"finish":   true,
		})
	}

	jobCtx, cancelJob := context.WithCancel(ctx)
	defer cancelJob()
	agentOpts.ActiveRuns.Register(job.RunID, cancelJob)
	defer agentOpts.ActiveRuns.Unregister(job.RunID)

	logStreamer := newAsyncRunLogStreamer(client, baseURL, job.RunToken)

	timeout := 20 * time.Minute
	if job.TimeoutMs > 0 {
		timeout = time.Duration(job.TimeoutMs) * time.Millisecond
	}

	var maskVals []string
	if job.RunToken != "" {
		maskVals = append(maskVals, job.RunToken)
	}

	// Prefer job.Agent.Image over runner default --agent-image.
	image := strings.TrimSpace(job.Agent.Image)
	if image == "" {
		image = strings.TrimSpace(agentOpts.Image)
	}
	// Merge runner-level --agent-egress-allow with job-level allowed_hosts.
	allowedHosts := make([]string, 0, len(agentOpts.EgressAllow)+len(job.Agent.AllowedHosts))
	allowedHosts = append(allowedHosts, agentOpts.EgressAllow...)
	allowedHosts = append(allowedHosts, job.Agent.AllowedHosts...)

	res := runnerd.ExecuteAgentJob(jobCtx, runnerd.AgentExecOptions{
		RunID:            job.RunID,
		Account:          job.Account,
		AutomationID:     job.AutomationID,
		Folder:           job.Folder,
		EventKind:        job.EventKind,
		EventJSON:        job.EventJSON,
		Harness:          job.Agent.Harness,
		EnabledHarnesses: agentOpts.Harnesses,
		Model:            job.Agent.Model,
		Slice:            clibase.FirstNonEmpty(job.Agent.Slice, job.TargetSliceHandle),
		PinnedCommitID:   clibase.FirstNonEmpty(job.Agent.PinnedCommitID, job.PinnedCommitID),
		MaxTurns:         job.Agent.MaxTurns,
		Prompt:           job.Agent.Prompt,
		GSToken:          job.Agent.GSToken,
		ServerAddr:       agentOpts.ServerAddr,
		Insecure:         agentOpts.Insecure,
		Sandbox:          agentOpts.Sandbox,
		SkipPermissions:  agentOpts.SkipPermissions,
		AgentRuntime:     agentOpts.AgentRuntime,
		Image:            image,
		PassEnvKeys:      agentOpts.PassEnv,
		AllowedHosts:     allowedHosts,
		UseProxy:         agentOpts.UseProxy,
		Memory:           agentOpts.Memory,
		CPUs:             agentOpts.CPUs,
		WarmCache:        job.Agent.WarmCache,
		CustomCmd:        agentOpts.CustomCmd,
		Env:              job.Env,
		Secrets:          job.Secrets,
		SecretMaskValues: maskVals,
		Timeout:          timeout,
		OnLogLine: func(stream, line string) {
			logStreamer.Enqueue(stream, line)
		},
	})

	logStreamer.Close()

	for k, v := range res.Outputs {
		if k == "" || v == "" {
			continue
		}
		_ = callRunnerRPC(context.Background(), client, baseURL, "SetRunOutput", map[string]any{
			"runToken": job.RunToken,
			"key":      k,
			"value":    v,
		})
	}

	outcome := "succeeded"
	errText := ""
	if res.Err != nil {
		if res.Canceled {
			outcome = "failed"
		} else {
			outcome = "failed"
		}
		errText = res.Err.Error()
	}
	return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
		"runToken": job.RunToken,
		"outcome":  outcome,
		"error":    errText,
		"finish":   true,
	})
}

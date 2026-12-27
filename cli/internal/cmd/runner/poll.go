package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/secretmask"
)

type runnerClaimCache struct {
	Key   string   `json:"key,omitempty"`
	Paths []string `json:"paths,omitempty"`
}

type runnerClaimJob struct {
	RunID              string                    `json:"run_id"`
	RunToken           string                    `json:"run_token"`
	Action             string                    `json:"action,omitempty"`
	Account            string                    `json:"account"`
	AutomationID       string                    `json:"automation_id"`
	Folder             string                    `json:"folder"`
	EventKind          string                    `json:"event_kind"`
	CommitID           string                    `json:"commit_id"`
	DefinitionCommitID string                    `json:"definition_commit_id"`
	PinnedCommitID     string                    `json:"pinned_commit_id,omitempty"`
	TargetRef          string                    `json:"target_ref"`
	TargetSliceID      string                    `json:"target_slice_id,omitempty"`
	TargetSliceHandle  string                    `json:"target_slice_handle,omitempty"`
	TargetSliceVersion int64                     `json:"target_slice_version,omitempty"`
	CheckoutLayout     string                    `json:"checkout_layout,omitempty"`
	CheckoutPrefixes   []string                  `json:"checkout_prefixes,omitempty"`
	CheckoutScopeHash  string                    `json:"checkout_scope_hash,omitempty"`
	EventJSON          string                    `json:"event_json"`
	Script             string                    `json:"script"`
	Checkout           string                    `json:"checkout"`
	WorkingDir         string                    `json:"working_dir"`
	Env                map[string]string         `json:"env"`
	Secrets            map[string]string         `json:"secrets"`
	Inputs             map[string]string         `json:"inputs"`
	TimeoutMs          int64                     `json:"timeout_ms"`
	Caches             []runnerClaimCache        `json:"caches,omitempty"`
	Image              string                    `json:"image,omitempty"`
	Build              *checks.Build             `json:"build,omitempty"`
	Setup              []string                  `json:"setup,omitempty"`
	Services           map[string]checks.Service `json:"services,omitempty"`
	Memory             string                    `json:"memory,omitempty"`
	CPUs               string                    `json:"cpus,omitempty"`
	AllowNetwork       bool                      `json:"allow_network,omitempty"`
	Agent              *runnerClaimAgent         `json:"agent,omitempty"`
}

func (j *runnerClaimJob) hasContainer() bool {
	return j != nil && (strings.TrimSpace(j.Image) != "" || j.Build != nil || len(j.Setup) > 0 || len(j.Services) > 0)
}

func newPollCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var accounts []string
	var daemonID string
	var labels []string
	var agentHarnesses []string
	var agentCmd string
	var agentSandbox string
	var agentRuntime string
	var agentImage string
	var agentPassEnv []string
	var agentEgressAllow []string
	var agentProxy bool
	var agentMemory string
	var agentCPUs string
	var agentSkipPermissions bool
	var pollInterval time.Duration
	var once bool
	var serverURL string
	var noAutoUpgrade bool
	var autoUpgradeInterval time.Duration

	cmd := &cobra.Command{
		Use:    "poll",
		Hidden: true,
		Short:  "Run a lightweight HTTP poller for action.bash and action.agent runs_on jobs (prefer gs runner start --account --label)",
		Long: `Poll Gitslice over outbound HTTPS for queued action.bash and action.agent runs_on jobs
matching this runner's labels or identity. For normal runners, prefer the
primary unified command:
  gs runner start --account <account> --label <label> [--agent-harness ...]`,
		Args: clibase.NoArgs("gs runner poll --account <account> [--account <account>]... [--daemon-id <id>] [--label <label>]... [--agent-harness HARNESS]... [--agent-cmd CMD] [--agent-sandbox host|container] [--agent-runtime auto|container|docker|podman] [--agent-image IMAGE] [--agent-pass-env KEY]... [--agent-egress-allow HOST]... [--agent-proxy=true|false] [--agent-memory 4g] [--agent-cpus 2] [--agent-skip-permissions] [--poll-interval 5s] [--once] [--no-auto-upgrade] [--auto-upgrade-interval DURATION]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentCfg, err := resolveAgentFlagConfig(agentFlagInput{
				Harnesses:          agentHarnesses,
				Cmd:                agentCmd,
				Sandbox:            agentSandbox,
				SandboxSet:         cmd.Flags().Changed("agent-sandbox"),
				Runtime:            agentRuntime,
				Image:              agentImage,
				PassEnv:            agentPassEnv,
				EgressAllow:        agentEgressAllow,
				Proxy:              agentProxy,
				ProxySet:           cmd.Flags().Changed("agent-proxy"),
				Memory:             agentMemory,
				MemorySet:          cmd.Flags().Changed("agent-memory"),
				CPUs:               agentCPUs,
				CPUsSet:            cmd.Flags().Changed("agent-cpus"),
				SkipPermissions:    agentSkipPermissions,
				SkipPermissionsSet: cmd.Flags().Changed("agent-skip-permissions"),
			})
			if err != nil {
				return err
			}
			useProxy := agentCfg.Proxy
			return runPoll(cmd.Context(), app, deps, *opts, accounts, daemonID, labels, pollInterval, once, serverURL, noAutoUpgrade, autoUpgradeInterval, cmd.Flags().Changed("auto-upgrade-interval"), pollAgentOptions{
				Harnesses:       agentCfg.Harnesses,
				CustomCmd:       agentCfg.CustomCmd,
				Sandbox:         agentCfg.Sandbox,
				AgentRuntime:    agentCfg.AgentRuntime,
				Image:           agentCfg.Image,
				PassEnv:         agentCfg.PassEnv,
				EgressAllow:     agentCfg.EgressAllow,
				UseProxy:        &useProxy,
				Memory:          agentCfg.Memory,
				CPUs:            agentCfg.CPUs,
				SkipPermissions: agentCfg.SkipPermissions,
			})
		},
	}
	cmd.Flags().StringArrayVar(&accounts, "account", nil, "account slug(s) to claim runs_on jobs for (repeatable or comma-separated)")
	cmd.Flags().StringVar(&daemonID, "daemon-id", "", "optional runner daemon ID to claim jobs targeted at that runner")
	cmd.Flags().StringArrayVar(&labels, "label", nil, "optional runner label(s) matching runs_on (admin-authorized)")
	cmd.Flags().StringArrayVar(&agentHarnesses, "agent-harness", nil, "opt in to local action.agent jobs for one or more harnesses (auto, claude, codex, opencode, agy, custom; env GITSLICE_AGENT_HARNESS)")
	cmd.Flags().StringVar(&agentCmd, "agent-cmd", "", "custom headless agent shell command for --agent-harness custom (env GITSLICE_AGENT_CMD)")
	cmd.Flags().StringVar(&agentSandbox, "agent-sandbox", runnerd.AgentSandboxHost, "sandbox mode for action.agent runs: host (default) or container (env GITSLICE_AGENT_SANDBOX)")
	cmd.Flags().StringVar(&agentRuntime, "agent-runtime", "", "container runtime for --agent-sandbox container: auto, container, docker, or podman (env GITSLICE_AGENT_CONTAINER_RUNTIME)")
	cmd.Flags().StringVar(&agentImage, "agent-image", "", "custom container image for --agent-sandbox container (env GITSLICE_AGENT_IMAGE)")
	cmd.Flags().StringArrayVar(&agentPassEnv, "agent-pass-env", nil, "extra host env key(s) allowed for sandboxed agents (repeatable or comma-separated; env GITSLICE_AGENT_PASS_ENV)")
	cmd.Flags().StringArrayVar(&agentEgressAllow, "agent-egress-allow", nil, "extra allowed egress host(s) for the agent sandbox proxy (repeatable or comma-separated; env GITSLICE_AGENT_EGRESS_ALLOW)")
	cmd.Flags().BoolVar(&agentProxy, "agent-proxy", true, "enable host-side credential-injecting & egress-allowlist proxy in --agent-sandbox container mode (env GITSLICE_AGENT_PROXY)")
	cmd.Flags().StringVar(&agentMemory, "agent-memory", runnerd.DefaultAgentMemory, "memory limit for sandboxed container agents (env GITSLICE_AGENT_MEMORY)")
	cmd.Flags().StringVar(&agentCPUs, "agent-cpus", runnerd.DefaultAgentCPUs, "CPU limit for sandboxed container agents (env GITSLICE_AGENT_CPUS)")
	cmd.Flags().BoolVar(&agentSkipPermissions, "agent-skip-permissions", false, "pass harness-native permission bypass flags (e.g. agy --dangerously-skip-permissions) for headless host agent runs (env GITSLICE_AGENT_SKIP_PERMISSIONS)")
	cmd.Flags().DurationVar(&pollInterval, "poll-interval", 5*time.Second, "poll interval when no job is queued")
	cmd.Flags().BoolVar(&once, "once", false, "claim and run at most one job, then exit")
	cmd.Flags().StringVar(&serverURL, "server-url", "", "override HTTP(S) base URL (defaults to signed-in server)")
	cmd.Flags().BoolVar(&noAutoUpgrade, "no-auto-upgrade", false, "disable automatic self-upgrade to newer gs releases while idle (env GS_RUNNER_AUTO_UPGRADE=0)")
	cmd.Flags().DurationVar(&autoUpgradeInterval, "auto-upgrade-interval", runnerd.DefaultAutoUpgradeInterval, "how often to check for a newer gs release while idle (env GS_RUNNER_AUTO_UPGRADE_INTERVAL)")
	return cmd
}

func runPoll(ctx context.Context, app clibase.App, deps Deps, opts clibase.Options, rawAccounts []string, daemonID string, labels []string, pollInterval time.Duration, once bool, serverURL string, noAutoUpgrade bool, autoUpgradeInterval time.Duration, autoUpgradeIntervalSet bool, agentOpts ...pollAgentOptions) error {
	accounts := runnerd.NormalizeRunnerAccounts("", rawAccounts)
	daemonID = strings.TrimSpace(daemonID)
	if len(accounts) == 0 && daemonID == "" {
		return clibase.UserError("invalid_args", "--account is required", "Usage: gs runner poll --account <account> [--account <account>]... [--daemon-id <id>] [--label <label>]")
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return clibase.UserError("not_logged_in", "no saved auth token", "Sign in with gs auth login or gs auth use-key first.")
	}
	var upgrader *runnerd.AutoUpgrader
	if !once {
		upgradeCfg, err := runnerd.ResolveAutoUpgradeConfig(
			noAutoUpgrade,
			autoUpgradeInterval,
			autoUpgradeIntervalSet,
			app.Version(),
			app.HomeDir(),
			deps.ReleasePublicKey,
			app.Stderr(),
			opts.Quiet,
		)
		if err != nil {
			return err
		}
		upgrader = runnerd.NewAutoUpgrader(upgradeCfg)
	}
	var aOpts pollAgentOptions
	if len(agentOpts) > 0 {
		aOpts = agentOpts[0]
	}
	aOpts.ServerAddr = cfg.ServerAddr
	aOpts.Insecure = opts.Insecure || deps.Insecure
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runPollLoop(runCtx, app, deps, opts, cfg, accounts, daemonID, labels, pollInterval, once, serverURL, upgrader, nil, aOpts)
}

func runPollLoop(runCtx context.Context, app clibase.App, deps Deps, opts clibase.Options, cfg workspace.UserConfig, accounts []string, daemonID string, labels []string, pollInterval time.Duration, once bool, serverURL string, upgrader *runnerd.AutoUpgrader, onJobDone func(), agentOpts ...pollAgentOptions) error {
	accounts = runnerd.NormalizeRunnerAccounts("", accounts)
	implicitAutoDiscovery := len(accounts) == 0 && strings.TrimSpace(daemonID) != ""
	if pollInterval < 250*time.Millisecond {
		pollInterval = 250 * time.Millisecond
	}
	baseURL := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if baseURL == "" {
		baseURL = ServerHTTPBaseURL(cfg.ServerAddr, opts.Insecure || deps.Insecure)
	}
	var aOpts pollAgentOptions
	if len(agentOpts) > 0 {
		aOpts = agentOpts[0]
	}
	if aOpts.ServerAddr == "" {
		aOpts.ServerAddr = cfg.ServerAddr
	}
	aOpts.Insecure = opts.Insecure || deps.Insecure

	client := &http.Client{Timeout: 60 * time.Second}
	var objCache *clientcache.ObjectCache
	if openCache := deps.objectCache(app); openCache != nil {
		if c, cerr := openCache(); cerr == nil {
			objCache = c
		}
	}
	if !opts.Quiet && len(accounts) > 0 {
		acctLabel := strings.Join(accounts, ", ")
		if len(aOpts.Harnesses) > 0 {
			fmt.Fprintf(app.Stderr(), "runner listening for %s against %s (agent harnesses: %s, sandbox: %s)\n", acctLabel, baseURL, strings.Join(aOpts.Harnesses, ","), clibase.FirstNonEmpty(aOpts.Sandbox, runnerd.AgentSandboxHost))
		} else {
			fmt.Fprintf(app.Stderr(), "runner listening for %s against %s\n", acctLabel, baseURL)
		}
	}

	for {
		shouldClaim := true
		if implicitAutoDiscovery && aOpts.PushConnected != nil && !aOpts.PushConnected() {
			// When running in implicit daemon_id discovery mode (no explicit
			// --account), let StandbyPoll/doorbell wake the runner rather than
			// polling HTTP while detached.
			shouldClaim = false
		}
		if shouldClaim {
			job, latestCLI, err := claimRunnerJob(runCtx, client, baseURL, app.Version(), cfg.Token, accounts, daemonID, labels, aOpts.Harnesses, aOpts.Sandbox)
			if latestCLI != "" && upgrader != nil {
				upgrader.NotifyAvailable(latestCLI)
			}
			if err != nil {
				if runCtx.Err() != nil {
					return nil
				}
				if !opts.Quiet && !implicitAutoDiscovery {
					fmt.Fprintf(app.Stderr(), "runner claim error: %v\n", err)
				}
				if once {
					return err
				}
			} else if job != nil {
				if !opts.Quiet {
					fmt.Fprintf(app.Stderr(), "running %s (%s)\n", job.AutomationID, job.RunID)
				}
				var execErr error
				if job.Action == automationspec.ActionAgent || job.Agent != nil {
					execErr = executeAgentRunnerJob(runCtx, client, baseURL, job, aOpts)
				} else {
					jobCtx, cancelJob := context.WithCancel(runCtx)
					aOpts.ActiveRuns.Register(job.RunID, cancelJob)
					execErr = executeRunnerJobWithCache(jobCtx, client, baseURL, job, objCache)
					aOpts.ActiveRuns.Unregister(job.RunID)
					cancelJob()
				}
				if execErr != nil && !opts.Quiet {
					fmt.Fprintf(app.Stderr(), "run %s error: %v\n", job.RunID, execErr)
				}
				if onJobDone != nil {
					onJobDone()
					return nil
				}
				if once {
					return nil
				}
				if upgrader != nil && upgrader.HasPending() {
					if _, binPath, upgraded := upgrader.MaybeUpgrade(runCtx); upgraded {
						return runnerd.RestartUpgradedRunner(binPath, os.Args, os.Environ())
					}
				}
				continue
			} else if once {
				return nil
			} else if upgrader != nil {
				if _, binPath, upgraded := upgrader.MaybeUpgrade(runCtx); upgraded {
					return runnerd.RestartUpgradedRunner(binPath, os.Args, os.Environ())
				}
			}
		}

		waitDur := effectivePollInterval(pollInterval, aOpts)
		if implicitAutoDiscovery && waitDur < pushConnectedFallbackPollInterval {
			waitDur = pushConnectedFallbackPollInterval
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-runCtx.Done():
			timer.Stop()
			return nil
		case <-aOpts.WakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

const pushConnectedFallbackPollInterval = 2 * time.Minute

func effectivePollInterval(pollInterval time.Duration, aOpts pollAgentOptions) time.Duration {
	if aOpts.WakeCh != nil && aOpts.PushConnected != nil && aOpts.PushConnected() {
		fallback := aOpts.PushFallbackInterval
		if fallback <= 0 {
			fallback = pushConnectedFallbackPollInterval
		}
		if fallback > pollInterval {
			return fallback
		}
	}
	return pollInterval
}

// ServerHTTPBaseURL resolves a Gitslice gRPC/HTTP server address into its
// canonical HTTP(S) base URL without a trailing slash.
func ServerHTTPBaseURL(serverAddr string, allowInsecure bool) string {
	addr := strings.TrimSpace(serverAddr)
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "https://" + addr
	}
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if allowInsecure || isLoopback {
		return "http://" + addr
	}
	if port == "443" {
		return "https://" + host
	}
	return "https://" + addr
}

const latestCLIVersionHeader = "X-Gitslice-Latest-CLI-Version"

func claimRunnerJob(ctx context.Context, client *http.Client, baseURL, version, token string, accounts []string, daemonID string, labels []string, agentHarnesses []string, agentSandbox string) (*runnerClaimJob, string, error) {
	payload := map[string]any{
		"version": version,
	}
	accounts = runnerd.NormalizeRunnerAccounts("", accounts)
	if len(accounts) > 0 {
		payload["account"] = accounts[0]
		payload["accounts"] = accounts
	}
	if daemonID != "" {
		payload["daemon_id"] = daemonID
	}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	if len(agentHarnesses) > 0 {
		payload["agent_harnesses"] = agentHarnesses
	}
	if strings.TrimSpace(agentSandbox) != "" {
		payload["agent_sandbox"] = agentSandbox
	}
	if meta := metadataToOutput(runnerd.CollectRunnerMetadata(labels, runnerd.DetectContainerRuntimes(), !checkexec.RequireContainerChecks(), 1)); meta != nil {
		meta.AgentHarnesses = append([]string(nil), agentHarnesses...)
		meta.AgentSandbox = agentSandbox
		payload["metadata"] = meta
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/automation-runner/claim", bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	latestCLI := strings.TrimSpace(resp.Header.Get(latestCLIVersionHeader))
	if resp.StatusCode == http.StatusNoContent {
		return nil, latestCLI, nil
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, latestCLI, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var job runnerClaimJob
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		return nil, latestCLI, err
	}
	return &job, latestCLI, nil
}

func executeRunnerJob(ctx context.Context, client *http.Client, baseURL string, job *runnerClaimJob) error {
	return executeRunnerJobWithCache(ctx, client, baseURL, job, nil)
}

func executeRunnerJobWithCache(ctx context.Context, client *http.Client, baseURL string, job *runnerClaimJob, objCache *clientcache.ObjectCache) error {
	secretVals := make([]string, 0, len(job.Secrets)+1)
	for _, v := range job.Secrets {
		secretVals = append(secretVals, v)
	}
	if job.RunToken != "" {
		secretVals = append(secretVals, job.RunToken)
	}
	masker := secretmask.New(secretVals)

	bridgeSrv, bridgeURL, err := startRunnerBridge(client, baseURL, job.RunToken, masker)
	if err != nil {
		_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
			"runToken": job.RunToken, "outcome": "errored", "error": "start runner bridge: " + err.Error(), "finish": true,
		})
		return err
	}
	defer bridgeSrv.Close()

	tmpDir, err := os.MkdirTemp(checkexec.CheckTempDirRoot(), checkexec.CheckTempDirPattern("gitslice-runner"))
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	workRoot := filepath.Join(tmpDir, "work")
	secretDir := filepath.Join(tmpDir, "secrets")
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		return err
	}
	for name, val := range job.Secrets {
		if name == "" || strings.ContainsAny(name, "/\\") {
			continue
		}
		_ = os.WriteFile(filepath.Join(secretDir, name), []byte(val), 0o400)
	}
	eventPath := filepath.Join(tmpDir, "event.json")
	eventJSON := job.EventJSON
	if strings.TrimSpace(eventJSON) == "" {
		eventJSON = "{}"
	}
	_ = os.WriteFile(eventPath, []byte(eventJSON), 0o600)

	if job.Checkout != "" && job.Checkout != "none" {
		if err := checkoutRunnerWorkspace(ctx, client, baseURL, job.RunToken, workRoot, objCache); err != nil {
			_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
				"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask("checkout failed: " + err.Error()), "finish": true,
			})
			return err
		}
	}

	workDir, err := resolveRunnerWorkDir(workRoot, job)
	if err != nil {
		_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
			"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask(err.Error()), "finish": true,
		})
		return err
	}
	if !job.hasContainer() {
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
				"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask("prepare working_dir: " + err.Error()), "finish": true,
			})
			return err
		}
	}

	timeout := 5 * time.Minute
	if job.TimeoutMs > 0 {
		timeout = time.Duration(job.TimeoutMs) * time.Millisecond
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if job.hasContainer() {
		return executeContainerRunnerJob(runCtx, client, baseURL, workRoot, job, timeout, masker)
	}

	cmd, _, err := checkexec.HostScriptCommand(runCtx, tmpDir, job.Script)
	if err != nil {
		_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
			"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask("prepare host shell: " + err.Error()), "finish": true,
		})
		return err
	}
	cmd.Dir = workDir
	env := runnerd.SanitizedRuntimeEnv(os.Environ())
	env = append(env,
		"GITSLICE_BRIDGE_URL="+bridgeURL,
		"GITSLICE_EVENT_FILE="+eventPath,
		"GITSLICE_SECRETS_DIR="+secretDir,
		"GITSLICE_RUN_ID="+job.RunID,
		"GITSLICE_ACCOUNT="+job.Account,
		"GITSLICE_AUTOMATION_ID="+job.AutomationID,
		"GITSLICE_FOLDER="+job.Folder,
		"GITSLICE_EVENT="+job.EventKind,
	)
	commitID := clibase.FirstNonEmpty(job.PinnedCommitID, job.CommitID, job.DefinitionCommitID)
	if commitID != "" {
		env = append(env, "GITSLICE_COMMIT="+commitID)
	}
	if job.PinnedCommitID != "" {
		env = append(env, "GITSLICE_PINNED_COMMIT="+job.PinnedCommitID)
	}
	if job.DefinitionCommitID != "" {
		env = append(env, "GITSLICE_DEFINITION_COMMIT="+job.DefinitionCommitID)
	}
	if job.TargetRef != "" {
		env = append(env, "GITSLICE_REF="+job.TargetRef)
	}
	if job.TargetSliceHandle != "" {
		env = append(env, "GITSLICE_TARGET_SLICE="+job.TargetSliceHandle)
	}
	for k, v := range job.Env {
		env = append(env, k+"="+v)
	}
	for k, v := range job.Inputs {
		envName := "INPUT_" + strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(k), "-", "_"))
		env = append(env, envName+"="+v)
	}
	for k, v := range job.Secrets {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	logStreamer := newAsyncRunLogStreamer(client, baseURL, job.RunToken)
	stdoutW := newLineLogWriter("stdout", masker, logStreamer)
	stderrW := newLineLogWriter("stderr", masker, logStreamer)
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	runStart := time.Now()
	runErr := checkexec.RunManagedCommand(cmd)
	runMs := time.Since(runStart).Milliseconds()

	stdoutW.Flush()
	stderrW.Flush()
	logStreamer.Close()

	outcome := "succeeded"
	errText := ""
	if runErr != nil {
		outcome = "failed"
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			errText = fmt.Sprintf("bash runner timed out after %s", timeout)
		} else {
			errText = masker.Mask(runErr.Error())
		}
	}
	return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
		"runToken": job.RunToken,
		"outcome":  outcome,
		"error":    errText,
		"finish":   true,
		"metrics": map[string]any{
			"runMs":   runMs,
			"runtime": "host",
		},
	})
}

const (
	runLogBatchMaxLines   = 200
	runLogBatchMaxBytes   = 512 << 10
	runLogFlushInterval   = time.Second
	runLogMaxPendingLines = 10000
	runLogMaxLineBytes    = 64 * 1024
)

// asyncRunLogStreamer batches run log lines asynchronously in a single
// background goroutine so neither bash nor agent subprocess stdio pipes ever
// block on HTTP AppendRunLog latency or retry backoff.
type asyncRunLogStreamer struct {
	client        *http.Client
	baseURL       string
	runToken      string
	batchSize     int
	flushInterval time.Duration
	maxPending    int

	mu      sync.Mutex
	pending []map[string]string
	dropped int

	flushCh   chan struct{}
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

func newAsyncRunLogStreamer(client *http.Client, baseURL, runToken string) *asyncRunLogStreamer {
	return newAsyncRunLogStreamerWithConfig(client, baseURL, runToken, runLogBatchMaxLines, runLogFlushInterval, runLogMaxPendingLines)
}

func newAsyncRunLogStreamerWithConfig(client *http.Client, baseURL, runToken string, batchSize int, flushInterval time.Duration, maxPending int) *asyncRunLogStreamer {
	if batchSize <= 0 {
		batchSize = runLogBatchMaxLines
	}
	if flushInterval <= 0 {
		flushInterval = runLogFlushInterval
	}
	if maxPending < batchSize {
		maxPending = batchSize * 4
	}
	s := &asyncRunLogStreamer{
		client:        client,
		baseURL:       baseURL,
		runToken:      runToken,
		batchSize:     batchSize,
		flushInterval: flushInterval,
		maxPending:    maxPending,
		flushCh:       make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go s.run()
	return s
}

func (s *asyncRunLogStreamer) Enqueue(stream, text string) {
	s.mu.Lock()
	if len(s.pending) >= s.maxPending {
		s.dropped++
		s.mu.Unlock()
		return
	}
	s.pending = append(s.pending, map[string]string{"stream": stream, "text": text})
	shouldSignal := len(s.pending) >= s.batchSize
	s.mu.Unlock()
	if shouldSignal {
		select {
		case s.flushCh <- struct{}{}:
		default:
		}
	}
}

func (s *asyncRunLogStreamer) Close() {
	s.closeOnce.Do(func() {
		close(s.stopCh)
	})
	<-s.doneCh
}

func (s *asyncRunLogStreamer) run() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.flushCh:
			s.drain(false)
		case <-ticker.C:
			s.drain(true)
		case <-s.stopCh:
			s.drain(true)
			return
		}
	}
}

func (s *asyncRunLogStreamer) drain(flushPartial bool) {
	for {
		s.mu.Lock()
		if !flushPartial && len(s.pending) < s.batchSize {
			s.mu.Unlock()
			return
		}
		if len(s.pending) == 0 && s.dropped == 0 {
			s.mu.Unlock()
			return
		}
		var batch []map[string]string
		if s.dropped > 0 {
			batch = append(batch, map[string]string{
				"stream": "stderr",
				"text":   fmt.Sprintf("[runner] dropped %d log line(s) while log upload was backed up", s.dropped),
			})
			s.dropped = 0
		}
		maxTake := min(len(s.pending), s.batchSize-len(batch))
		take := 0
		batchBytes := 0
		for take < maxTake {
			lineBytes := len(s.pending[take]["text"]) + 32
			if take > 0 && batchBytes+lineBytes > runLogBatchMaxBytes {
				break
			}
			batchBytes += lineBytes
			take++
		}
		if take > 0 {
			batch = append(batch, s.pending[:take]...)
			remaining := len(s.pending) - take
			if remaining == 0 {
				s.pending = nil
			} else {
				copy(s.pending, s.pending[take:])
				for i := remaining; i < len(s.pending); i++ {
					s.pending[i] = nil
				}
				s.pending = s.pending[:remaining]
			}
		}
		s.mu.Unlock()
		if len(batch) > 0 {
			_ = callRunnerRPC(context.Background(), s.client, s.baseURL, "AppendRunLog", map[string]any{
				"runToken": s.runToken,
				"lines":    batch,
			})
		}
	}
}

type lineLogWriter struct {
	stream       string
	masker       *secretmask.Masker
	streamer     *asyncRunLogStreamer
	mu           sync.Mutex
	partial      []byte
	bytesWritten int64
}

func newLineLogWriter(stream string, masker *secretmask.Masker, streamer *asyncRunLogStreamer) *lineLogWriter {
	return &lineLogWriter{
		stream:   stream,
		masker:   masker,
		streamer: streamer,
	}
}

func (w *lineLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	total := len(p)
	w.bytesWritten += int64(total)
	for len(p) > 0 {
		if nl := bytes.IndexByte(p, '\n'); nl >= 0 {
			w.partial = append(w.partial, p[:nl]...)
			w.emitLocked()
			p = p[nl+1:]
			continue
		}
		room := runLogMaxLineBytes - len(w.partial)
		if len(p) >= room {
			w.partial = append(w.partial, p[:room]...)
			w.emitLocked()
			p = p[room:]
			continue
		}
		w.partial = append(w.partial, p...)
		break
	}
	return total, nil
}

func (w *lineLogWriter) BytesWritten() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bytesWritten
}

func (w *lineLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.partial) > 0 {
		w.emitLocked()
	}
}

func (w *lineLogWriter) emitLocked() {
	line := strings.TrimSuffix(string(w.partial), "\r")
	w.partial = w.partial[:0]
	if w.masker != nil {
		line = w.masker.Mask(line)
	}
	w.streamer.Enqueue(w.stream, line)
}

var checkexecRun = checkexec.Run

func streamRunnerLogs(client *http.Client, baseURL, runToken, text string, masker *secretmask.Masker) {
	if text == "" {
		return
	}
	var lines []map[string]string
	batchBytes := 0
	flush := func() {
		if len(lines) == 0 {
			return
		}
		_ = callRunnerRPC(context.Background(), client, baseURL, "AppendRunLog", map[string]any{
			"runToken": runToken, "lines": lines,
		})
		lines = nil
		batchBytes = 0
	}
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		masked := masker.Mask(scanner.Text())
		lineBytes := len(masked) + 32
		if len(lines) > 0 && (len(lines) >= runLogBatchMaxLines || batchBytes+lineBytes > runLogBatchMaxBytes) {
			flush()
		}
		lines = append(lines, map[string]string{"stream": "stdout", "text": masked})
		batchBytes += lineBytes
	}
	flush()
}

func containerBridgeHostForRuntime(rt checkexec.RuntimeInfo) string {
	if strings.EqualFold(rt.Name, "podman") {
		return "host.containers.internal"
	}
	return "host.docker.internal"
}

func executeContainerRunnerJob(ctx context.Context, client *http.Client, baseURL, workRoot string, job *runnerClaimJob, timeout time.Duration, masker *secretmask.Masker) error {
	extraEnv := make(map[string]string, len(job.Inputs)+len(job.Secrets)+9)
	for k, v := range job.Inputs {
		extraEnv["INPUT_"+strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(k), "-", "_"))] = v
	}
	for k, v := range job.Secrets {
		extraEnv[k] = v
	}
	extraEnv["GITSLICE_RUN_ID"] = job.RunID
	extraEnv["GITSLICE_ACCOUNT"] = job.Account
	extraEnv["GITSLICE_AUTOMATION_ID"] = job.AutomationID
	extraEnv["GITSLICE_FOLDER"] = job.Folder
	extraEnv["GITSLICE_EVENT"] = job.EventKind
	if commitID := clibase.FirstNonEmpty(job.PinnedCommitID, job.CommitID, job.DefinitionCommitID); commitID != "" {
		extraEnv["GITSLICE_COMMIT"] = commitID
	}
	if job.PinnedCommitID != "" {
		extraEnv["GITSLICE_PINNED_COMMIT"] = job.PinnedCommitID
	}
	if job.TargetRef != "" {
		extraEnv["GITSLICE_REF"] = job.TargetRef
	}
	if job.TargetSliceHandle != "" {
		extraEnv["GITSLICE_TARGET_SLICE"] = job.TargetSliceHandle
	}

	// Expose the per-job run bridge (codeintel, artifacts, cache, outputs) to
	// networked container jobs so self-hosted container workflows can upload SCIP
	// indexes and artifacts with zero user tokens. Offline (--network=none) jobs
	// intentionally stay network-isolated and do not receive a bridge listener.
	hasContainerNet := job.AllowNetwork || len(job.Services) > 0 || checkexec.HostNetwork()
	if hasContainerNet && strings.TrimSpace(job.RunToken) != "" {
		useLoopback := checkexec.HostNetwork()
		bridgeHost := "127.0.0.1"
		if !useLoopback {
			bridgeHost = containerBridgeHostForRuntime(checkexec.DetectRuntime(ctx))
		}
		if bridgeSrv, containerBridgeURL, bridgeSecret, berr := startRunnerBridgeForContainer(
			client, baseURL, job.RunToken, masker, bridgeHost, useLoopback,
		); berr == nil {
			defer bridgeSrv.Close()
			extraEnv["GITSLICE_BRIDGE_URL"] = containerBridgeURL
			if bridgeSecret != "" {
				secretVals := make([]string, 0, len(job.Secrets)+2)
				for _, v := range job.Secrets {
					secretVals = append(secretVals, v)
				}
				secretVals = append(secretVals, job.RunToken, bridgeSecret)
				masker = secretmask.New(secretVals)
			}
		}
	}

	var caches []automationspec.BashCacheSpec
	for _, c := range job.Caches {
		caches = append(caches, automationspec.BashCacheSpec{Key: c.Key, Paths: c.Paths})
	}
	specFolder := job.Folder
	effectiveWorkingDir := job.WorkingDir
	effectiveBuild := job.Build
	if isAccountRelativeLayout(job) {
		sub, werr := resolveAccountRelativeSubpath(job.WorkingDir, "working_dir")
		if werr != nil {
			_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
				"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask(werr.Error()), "finish": true,
			})
			return werr
		}
		if sub != "" {
			if serr := ensurePathWithinWorkspaceRoot(workRoot, filepath.Join(workRoot, filepath.FromSlash(sub)), job.WorkingDir); serr != nil {
				_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
					"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask(serr.Error()), "finish": true,
				})
				return serr
			}
		}
		effectiveWorkingDir = sub
		specFolder = "/" + strings.Trim(strings.TrimSpace(job.Account), "/")
		if job.Build != nil && strings.TrimSpace(job.Build.Context) != "" {
			ctxSub, cerr := resolveAccountRelativeSubpath(job.Build.Context, "build.context")
			if cerr != nil {
				_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
					"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask(cerr.Error()), "finish": true,
				})
				return cerr
			}
			cloned := *job.Build
			if ctxSub == "" {
				cloned.Context = "."
			} else {
				cloned.Context = ctxSub
			}
			effectiveBuild = &cloned
		}
	}
	bash := &automationspec.BashAction{
		WorkingDir:       effectiveWorkingDir,
		Env:              job.Env,
		Cache:            caches,
		Image:            job.Image,
		Build:            effectiveBuild,
		Setup:            job.Setup,
		ServiceSpecs:     job.Services,
		Memory:           job.Memory,
		CPUs:             job.CPUs,
		ContainerNetwork: job.AllowNetwork,
	}
	spec := automationspec.BashToCheckSpec(job.Account, specFolder, job.AutomationID, job.Script, timeout, bash, extraEnv, false)

	logStreamer := newAsyncRunLogStreamer(client, baseURL, job.RunToken)
	liveW := newLineLogWriter("stdout", masker, logStreamer)
	runCtx := checkexec.WithLiveOutput(ctx, liveW)

	result, err := checkexecRun(runCtx, workRoot, spec)
	liveW.Flush()
	if liveW.BytesWritten() == 0 && result.Log != "" {
		_, _ = io.WriteString(liveW, result.Log)
		liveW.Flush()
	}
	logStreamer.Close()
	outcome := "succeeded"
	errText := ""
	switch {
	case err != nil:
		outcome = "errored"
		errText = masker.Mask(err.Error())
	case result.Status == "passed":
		outcome = "succeeded"
	case result.Status == "failed":
		outcome = "failed"
		errText = masker.Mask(clibase.FirstNonEmpty(result.Summary, fmt.Sprintf("exit %d", result.ExitCode)))
	default:
		outcome = "errored"
		errText = masker.Mask(clibase.FirstNonEmpty(result.Summary, "container run errored"))
	}
	payload := map[string]any{
		"runToken": job.RunToken,
		"outcome":  outcome,
		"error":    errText,
		"finish":   true,
	}
	if metrics := runMetricsPayload(result); metrics != nil {
		payload["metrics"] = metrics
	}
	return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", payload)
}

func runMetricsPayload(result checkexec.Result) map[string]any {
	if result.SetupMs <= 0 && result.RunMs <= 0 && !result.Cached && result.CacheHits <= 0 && result.CacheMisses <= 0 && result.Runtime == "" {
		return nil
	}
	m := map[string]any{}
	if result.SetupMs > 0 {
		m["setupMs"] = result.SetupMs
	}
	if result.RunMs > 0 {
		m["runMs"] = result.RunMs
	}
	if result.Cached {
		m["imageCached"] = true
	}
	if result.CacheHits > 0 {
		m["cacheHits"] = result.CacheHits
	}
	if result.CacheMisses > 0 {
		m["cacheMisses"] = result.CacheMisses
	}
	if result.Runtime != "" {
		m["runtime"] = result.Runtime
	}
	return m
}

const checkoutLayoutAccountRelative = "account_relative"

func isAccountRelativeLayout(job *runnerClaimJob) bool {
	return job != nil && strings.EqualFold(strings.TrimSpace(job.CheckoutLayout), checkoutLayoutAccountRelative)
}

func resolveAccountRelativeSubpath(raw, fieldName string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == "/" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%s %q escapes workspace root", fieldName, raw)
	}
	rel := strings.TrimLeft(trimmed, "/")
	if rel == "" || rel == "." {
		return "", nil
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%s %q escapes workspace root", fieldName, raw)
		}
	}
	cleaned := path.Clean(rel)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%s %q escapes workspace root", fieldName, raw)
	}
	return cleaned, nil
}

func ensurePathWithinWorkspaceRoot(workRoot, candidate, rawWorkingDir string) error {
	realRoot, err := filepath.EvalSymlinks(workRoot)
	if err != nil {
		// If workRoot does not exist yet on disk, lexical validation already passed.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
	}
	cur := filepath.Clean(candidate)
	for {
		realCur, serr := filepath.EvalSymlinks(cur)
		if serr == nil {
			rel, rerr := filepath.Rel(realRoot, realCur)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
			}
			return nil
		}
		if !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
		}
		cur = parent
	}
}

func resolveRunnerWorkDir(workRoot string, job *runnerClaimJob) (string, error) {
	if isAccountRelativeLayout(job) {
		sub, err := resolveAccountRelativeSubpath(job.WorkingDir, "working_dir")
		if err != nil {
			return "", err
		}
		workDir := workRoot
		if sub != "" {
			workDir = filepath.Join(workRoot, filepath.FromSlash(sub))
		}
		if rel, rerr := filepath.Rel(workRoot, workDir); rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "", fmt.Errorf("working_dir %q escapes workspace root", job.WorkingDir)
		}
		if err := ensurePathWithinWorkspaceRoot(workRoot, workDir, job.WorkingDir); err != nil {
			return "", err
		}
		return workDir, nil
	}

	workDir := workRoot
	folderRel := strings.TrimPrefix(strings.TrimPrefix(job.Folder, "/"+job.Account), "/")
	if folderRel != "" {
		workDir = filepath.Join(workDir, filepath.FromSlash(folderRel))
	}
	if wd := strings.TrimSpace(job.WorkingDir); wd != "" && wd != "." {
		workDir = filepath.Join(workDir, filepath.FromSlash(path.Clean("/"+wd)))
	}
	if rel, rerr := filepath.Rel(workRoot, workDir); rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("working_dir %q escapes workspace root", job.WorkingDir)
	}
	return workDir, nil
}

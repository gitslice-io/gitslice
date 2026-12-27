package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// StartOptions configures `gs runner start`.
type StartOptions struct {
	Name                    string
	Account                 string
	Accounts                []string
	Labels                  []string
	AgentHarnesses          []string
	AgentCmd                string
	AgentSandbox            string
	AgentSandboxSet         bool
	AgentRuntime            string
	AgentImage              string
	AgentPassEnv            []string
	AgentEgressAllow        []string
	AgentProxy              bool
	AgentProxySet           bool
	AgentMemory             string
	AgentMemorySet          bool
	AgentCPUs               string
	AgentCPUsSet            bool
	AgentSkipPermissions    bool
	AgentSkipPermissionsSet bool
	PollInterval            time.Duration
	PollIntervalSet         bool
	Concurrency             int
	ContainerRuntime        string
	IdleTimeout             time.Duration
	DetachAfter             time.Duration
	DetachSet               bool
	EventsOnly              bool
	EventsSocket            string
	Once                    bool
	NoAutoUpgrade           bool
	AutoUpgradeInterval     time.Duration
	AutoUpgradeIntervalSet  bool
}

func newStartCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	start := StartOptions{}
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start a local CI & automation runner daemon (or --events-only push listener)",
		Long: `Start a local CI and automation runner daemon connected to Gitslice.

Primary recommended flow (account-scoped, label-routed):
  gs runner start --account <account> --label <label>

Pass --account multiple times (or comma-separated) to serve multiple accounts
from a single runner, or omit --account to automatically serve every account
this runner is enrolled in or exposed to.

Within the same account, automations and checks with runs_on: [<label>] route
directly to matching labeled runners without calling gs runner expose. You can
also manage server-side trusted labels at any time with gs runner label.

Pass --events-only for a lightweight push-event listener (no Docker/Podman).`,
		Args: clibase.NoArgs("gs runner start [--account ACCOUNT]... [--label LABEL]... [--name NAME] [--events-only] [--once] [--agent-harness HARNESS]... [--agent-cmd CMD] [--agent-sandbox host|container] [--agent-runtime auto|container|docker|podman] [--agent-image IMAGE] [--agent-pass-env KEY]... [--agent-egress-allow HOST]... [--agent-proxy=true|false] [--agent-memory 4g] [--agent-cpus 2] [--agent-skip-permissions] [--container-runtime auto|docker|podman|container] [--concurrency N] [--poll-interval DURATION] [--detach-after DURATION] [--events-socket PATH|none] [--no-auto-upgrade] [--auto-upgrade-interval DURATION]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			start.DetachSet = cmd.Flags().Changed("detach-after")
			start.PollIntervalSet = cmd.Flags().Changed("poll-interval")
			start.AutoUpgradeIntervalSet = cmd.Flags().Changed("auto-upgrade-interval")
			start.AgentSandboxSet = cmd.Flags().Changed("agent-sandbox")
			start.AgentProxySet = cmd.Flags().Changed("agent-proxy")
			start.AgentMemorySet = cmd.Flags().Changed("agent-memory")
			start.AgentCPUsSet = cmd.Flags().Changed("agent-cpus")
			start.AgentSkipPermissionsSet = cmd.Flags().Changed("agent-skip-permissions")
			return runStart(cmd.Context(), app, deps, *opts, start)
		},
	}
	startCmd.Flags().StringVar(&start.Name, "name", start.Name, "name the runner registers with; starting again with the same name finds the same runner, with the slices that use it and the name gs runner rename gave it")
	startCmd.Flags().BoolVar(&start.EventsOnly, "events-only", false, "listen for push events over a persistent connection without executing CI checks (no Docker/Podman required; recommended default for coding agents)")
	startCmd.Flags().BoolVar(&start.Once, "once", false, "run a single CI check batch or runs_on job and exit (ephemeral mode for disposable VMs or autoscaled containers)")
	startCmd.Flags().StringArrayVar(&start.Accounts, "account", nil, "account(s) to execute CI checks and runs_on jobs for (repeatable or comma-separated; omit to auto-serve enrolled/exposed accounts; env GITSLICE_RUNNER_ACCOUNT)")
	startCmd.Flags().StringArrayVar(&start.Labels, "label", nil, "runner label(s) matched by runs_on within --account (repeatable, no gs runner expose needed; env GITSLICE_RUNNER_LABELS)")
	startCmd.Flags().StringArrayVar(&start.AgentHarnesses, "agent-harness", nil, "opt in to executing local action.agent jobs for one or more harnesses (auto, claude, codex, opencode, agy, custom; env GITSLICE_AGENT_HARNESS)")
	startCmd.Flags().StringVar(&start.AgentCmd, "agent-cmd", "", "custom headless agent command template when using --agent-harness custom (env GITSLICE_AGENT_CMD)")
	startCmd.Flags().StringVar(&start.AgentSandbox, "agent-sandbox", runnerd.AgentSandboxHost, "execution mode for action.agent runs: host (default) or container (env GITSLICE_AGENT_SANDBOX)")
	startCmd.Flags().StringVar(&start.AgentRuntime, "agent-runtime", "", "container runtime for --agent-sandbox container: auto, container, docker, or podman (env GITSLICE_AGENT_CONTAINER_RUNTIME)")
	startCmd.Flags().StringVar(&start.AgentImage, "agent-image", "", "custom container image for --agent-sandbox container (env GITSLICE_AGENT_IMAGE)")
	startCmd.Flags().StringArrayVar(&start.AgentPassEnv, "agent-pass-env", nil, "extra host env key(s) allowed for sandboxed agents (repeatable or comma-separated; env GITSLICE_AGENT_PASS_ENV)")
	startCmd.Flags().StringArrayVar(&start.AgentEgressAllow, "agent-egress-allow", nil, "extra allowed egress host(s) for the agent sandbox proxy (repeatable or comma-separated; env GITSLICE_AGENT_EGRESS_ALLOW)")
	startCmd.Flags().BoolVar(&start.AgentProxy, "agent-proxy", true, "enable host-side credential-injecting & egress-allowlist proxy in --agent-sandbox container mode (env GITSLICE_AGENT_PROXY)")
	startCmd.Flags().StringVar(&start.AgentMemory, "agent-memory", runnerd.DefaultAgentMemory, "memory limit for sandboxed container agents (env GITSLICE_AGENT_MEMORY)")
	startCmd.Flags().StringVar(&start.AgentCPUs, "agent-cpus", runnerd.DefaultAgentCPUs, "CPU limit for sandboxed container agents (env GITSLICE_AGENT_CPUS)")
	startCmd.Flags().BoolVar(&start.AgentSkipPermissions, "agent-skip-permissions", false, "pass harness-native permission bypass flags (e.g. agy --dangerously-skip-permissions) for headless host agent runs (env GITSLICE_AGENT_SKIP_PERMISSIONS)")
	startCmd.Flags().DurationVar(&start.PollInterval, "poll-interval", 5*time.Second, "poll interval for runs_on jobs when --account is set")
	startCmd.Flags().IntVar(&start.Concurrency, "concurrency", 0, "maximum concurrent check runs (0 = auto based on host CPU/RAM; env GITSLICE_CHECK_CONCURRENCY)")
	startCmd.Flags().StringVar(&start.ContainerRuntime, "container-runtime", "", "container runtime to use: auto, docker, podman, or container (env GITSLICE_CONTAINER_RUNTIME)")
	startCmd.Flags().DurationVar(&start.IdleTimeout, "idle-timeout", start.IdleTimeout, "disconnect and exit after this much inactivity (0 = never)")
	startCmd.Flags().DurationVar(&start.DetachAfter, "detach-after", runnerd.DefaultDetachAfter, "detach from the server after this long with nothing to run, and poll for queued work (0 = stay connected; env GITSLICE_RUNNER_DETACH_AFTER). The server then has no stream to hold open and can scale to zero")
	startCmd.Flags().StringVar(&start.EventsSocket, "events-socket", "", "local Unix socket path for multiplexing gs auto watch push events over this runner's connection (default ~/.gitslice/runner-events.sock; \"none\" to disable; env GITSLICE_RUNNER_EVENTS_SOCK)")
	startCmd.Flags().BoolVar(&start.NoAutoUpgrade, "no-auto-upgrade", false, "disable automatic self-upgrade to newer gs releases while idle (env GS_RUNNER_AUTO_UPGRADE=0)")
	startCmd.Flags().DurationVar(&start.AutoUpgradeInterval, "auto-upgrade-interval", runnerd.DefaultAutoUpgradeInterval, "how often to check for a newer gs release while idle (env GS_RUNNER_AUTO_UPGRADE_INTERVAL)")
	_ = startCmd.Flags().MarkHidden("idle-timeout")
	return startCmd
}

func runStart(ctx context.Context, app clibase.App, deps Deps, opts clibase.Options, in StartOptions) error {
	if in.EventsOnly && in.Once {
		return clibase.UserError("invalid_args", "--once cannot be combined with --events-only", "Use --once for ephemeral CI/automation runners that execute one job and exit.")
	}
	explicitAccounts := runnerd.NormalizeRunnerAccounts(in.Account, in.Accounts)
	if in.EventsOnly && len(explicitAccounts) > 0 {
		return clibase.UserError("invalid_args", "--events-only cannot be combined with --account", "Omit --events-only if you want this runner to execute CI checks and runs_on jobs.")
	}
	agentCfg, err := resolveAgentFlagConfig(agentFlagInput{
		Harnesses:          in.AgentHarnesses,
		Cmd:                in.AgentCmd,
		Sandbox:            in.AgentSandbox,
		SandboxSet:         in.AgentSandboxSet,
		Runtime:            in.AgentRuntime,
		Image:              in.AgentImage,
		PassEnv:            in.AgentPassEnv,
		EgressAllow:        in.AgentEgressAllow,
		Proxy:              in.AgentProxy,
		ProxySet:           in.AgentProxySet,
		Memory:             in.AgentMemory,
		MemorySet:          in.AgentMemorySet,
		CPUs:               in.AgentCPUs,
		CPUsSet:            in.AgentCPUsSet,
		SkipPermissions:    in.AgentSkipPermissions,
		SkipPermissionsSet: in.AgentSkipPermissionsSet,
	})
	if err != nil {
		return err
	}
	if strings.TrimSpace(in.ContainerRuntime) != "" {
		pref, err := checkexec.ValidateRuntimePreference(in.ContainerRuntime)
		if err != nil {
			return clibase.UserError("invalid_args", err.Error(), "Use --container-runtime auto, docker, podman, or container.")
		}
		prev, hadPrev := os.LookupEnv(checkexec.ContainerRuntimeEnv)
		if pref == "" {
			_ = os.Unsetenv(checkexec.ContainerRuntimeEnv)
		} else {
			_ = os.Setenv(checkexec.ContainerRuntimeEnv, pref)
		}
		defer func() {
			if hadPrev {
				_ = os.Setenv(checkexec.ContainerRuntimeEnv, prev)
			} else {
				_ = os.Unsetenv(checkexec.ContainerRuntimeEnv)
			}
		}()
	}
	if !in.EventsOnly {
		maybePromptInstallContainerRuntime(ctx, app, deps, opts, in.ContainerRuntime, in.EventsOnly)
		checks := doctorChecks(ctx, app, deps)
		if !opts.Quiet {
			for _, check := range checks {
				if check.Status != "ok" {
					fmt.Fprintf(app.Stderr(), "%s  %s  %s\n", check.Status, check.Name, check.Detail)
				}
			}
		}
	}
	idleTimeout := in.IdleTimeout
	if idleTimeout <= 0 {
		if value, ok := os.LookupEnv("GITSLICE_RUNNER_IDLE_TIMEOUT"); ok {
			if parsed, err := time.ParseDuration(value); err == nil {
				idleTimeout = parsed
			}
		}
	}

	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}

	if !in.EventsOnly && !in.Once {
		maybeHintRunnerInstall(app, deps, opts, in)
	}

	runtimeName := runnerd.AutomationRuntimeName
	if in.EventsOnly {
		runtimeName = runnerd.EventsRuntimeName
	}

	root := app.Cwd()
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}

	detachAfter := time.Duration(0)
	if !in.EventsOnly && !in.Once {
		detachAfter, err = runnerd.DetachAfterFor(in.DetachSet, in.DetachAfter)
		if err != nil {
			return err
		}
	}
	var upgradeCfg runnerd.AutoUpgradeConfig
	if !in.Once {
		upgradeCfg, err = runnerd.ResolveAutoUpgradeConfig(
			in.NoAutoUpgrade,
			in.AutoUpgradeInterval,
			in.AutoUpgradeIntervalSet,
			app.Version(),
			app.HomeDir(),
			deps.ReleasePublicKey,
			app.Stderr(),
			opts.Quiet,
		)
		if err != nil {
			return err
		}
	}

	signalCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	runCtx, cancelRun := context.WithCancel(signalCtx)
	defer cancelRun()
	pollCtx, cancelPoll := context.WithCancel(runCtx)
	defer cancelPoll()

	var runnerAccounts []string
	if !in.EventsOnly {
		runnerAccounts = explicitAccounts
		if len(runnerAccounts) == 0 {
			runnerAccounts = runnerd.NormalizeRunnerAccounts(os.Getenv("GITSLICE_RUNNER_ACCOUNT"), nil)
		}
	}
	runnerLabels := append([]string(nil), in.Labels...)
	if len(runnerLabels) == 0 {
		if raw := strings.TrimSpace(os.Getenv("GITSLICE_RUNNER_LABELS")); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					runnerLabels = append(runnerLabels, trimmed)
				}
			}
		}
	}

	wakeCh := make(chan struct{}, 1)
	activeRuns := newActiveRunTracker()
	host := buildHostCallbacks(app, deps, cfg, opts, runnerAccounts, runnerLabels)
	var daemon *runnerd.Daemon
	var runnerOnce sync.Once
	var runnerWG sync.WaitGroup
	if !in.EventsOnly {
		origReportOnline := host.ReportOnline
		host.ReportOnline = func(daemonID string) error {
			runnerOnce.Do(func() {
				runnerWG.Add(1)
				go func() {
					defer runnerWG.Done()
					var onJobDone func()
					if in.Once {
						onJobDone = func() {
							if !opts.Quiet {
								fmt.Fprintln(app.Stderr(), "runner completed single runs_on job (--once); exiting")
							}
							cancelRun()
						}
					}
					useProxy := agentCfg.Proxy
					_ = runPollLoop(pollCtx, app, deps, opts, cfg, runnerAccounts, daemonID, runnerLabels, in.PollInterval, false, "", nil, onJobDone, pollAgentOptions{
						Harnesses:            agentCfg.Harnesses,
						CustomCmd:            agentCfg.CustomCmd,
						Sandbox:              agentCfg.Sandbox,
						AgentRuntime:         agentCfg.AgentRuntime,
						Image:                agentCfg.Image,
						PassEnv:              agentCfg.PassEnv,
						EgressAllow:          agentCfg.EgressAllow,
						UseProxy:             &useProxy,
						Memory:               agentCfg.Memory,
						CPUs:                 agentCfg.CPUs,
						SkipPermissions:      agentCfg.SkipPermissions,
						ServerAddr:           cfg.ServerAddr,
						Insecure:             opts.Insecure || deps.Insecure,
						WakeCh:               wakeCh,
						PushConnected:        func() bool { return daemon != nil && daemon.Connected() },
						PushFallbackInterval: pushConnectedFallbackPollInterval,
						ActiveRuns:           activeRuns,
					})
				}()
			})
			if origReportOnline != nil {
				return origReportOnline(daemonID)
			}
			return nil
		}
	}

	daemon = runnerd.NewDaemon(runCtx, host)
	daemon.WorkingDir = root
	daemon.Name = in.Name
	daemon.Runtime = runtimeName
	daemon.EventsOnly = in.EventsOnly
	daemon.Once = in.Once
	daemon.Labels = runnerLabels
	daemon.AgentHarnesses = agentCfg.Harnesses
	if len(agentCfg.Harnesses) > 0 {
		daemon.AgentSandbox = agentCfg.Sandbox
	}
	daemon.AgentRuntime = agentCfg.AgentRuntime
	daemon.AgentImage = agentCfg.Image
	daemon.AgentPassEnv = agentCfg.PassEnv
	daemon.AgentEgressAllow = agentCfg.EgressAllow
	daemon.AgentProxy = agentCfg.Proxy
	daemon.AgentMemory = agentCfg.Memory
	daemon.AgentCPUs = agentCfg.CPUs
	daemon.AgentSkipPermissions = agentCfg.SkipPermissions
	if !in.EventsOnly {
		daemon.OnRunnerJobReady = func(notice *corev1.RunnerJobReady) {
			if notice != nil && len(runnerAccounts) > 0 && !containsAccountFold(runnerAccounts, notice.GetAccount()) {
				return
			}
			select {
			case wakeCh <- struct{}{}:
			default:
			}
		}
		daemon.OnCancelAutomationRun = func(notice *corev1.CancelAutomationRun) {
			if notice != nil && notice.GetRunId() != "" {
				activeRuns.Cancel(notice.GetRunId())
			}
		}
		daemon.OnStandbyChange = func() {
			select {
			case wakeCh <- struct{}{}:
			default:
			}
		}
		daemon.ExternalBusy = func() bool {
			return activeRuns.Count() > 0
		}
		activeRuns.SetOnIdle(func() {
			runnerd.InvalidateRunnerCacheUsageCache()
			daemon.NotifyIdle()
		})
	}
	if !in.EventsOnly {
		concurrency := in.Concurrency
		if in.Once && concurrency == 0 {
			concurrency = 1
		}
		daemon.CheckSlots = runnerd.CheckSlotsFor(concurrency)
	}
	daemon.DetachAfter = detachAfter
	daemon.EventsSocket = runnerd.ResolveEventsSocketPath(in.EventsSocket, app.HomeDir(), os.Getenv)
	if !in.Once {
		daemon.AutoUpgrade = runnerd.NewAutoUpgrader(upgradeCfg)
	}
	daemon.Quiet = opts.Quiet
	runErr := daemon.Run(runCtx, runtimeName, idleTimeout, true)
	cancelPoll()
	cancelRun()
	stopSignals()
	if !waitForWaitGroup(&runnerWG, runnerPollShutdownTimeout) && !opts.Quiet {
		fmt.Fprintf(app.Stderr(), "runner poll loop did not exit within %s; continuing shutdown\n", runnerPollShutdownTimeout)
	}
	if errors.Is(runErr, runnerd.ErrUpgradeRestart) {
		return runnerd.RestartUpgradedRunner(daemon.UpgradedBinaryPath(), os.Args, os.Environ())
	}
	return runErr
}

// runnerPollShutdownTimeout bounds how long runStart waits for the background
// automation poll goroutine to unwind after cancelPoll() during shutdown or
// auto-upgrade restart. Without a bound, a wedged subprocess in the poll loop
// leaves the runner permanently offline after closing its Connect stream.
var runnerPollShutdownTimeout = 15 * time.Second

func waitForWaitGroup(wg *sync.WaitGroup, timeout time.Duration) bool {
	if wg == nil {
		return true
	}
	if timeout <= 0 {
		wg.Wait()
		return true
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func containsAccountFold(accounts []string, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return true
	}
	for _, acct := range accounts {
		if strings.EqualFold(strings.TrimSpace(acct), target) {
			return true
		}
	}
	return false
}

func buildHostCallbacks(app clibase.App, deps Deps, cfg workspace.UserConfig, opts clibase.Options, accounts []string, labels []string) runnerd.HostCallbacks {
	accounts = runnerd.NormalizeRunnerAccounts("", accounts)
	return runnerd.HostCallbacks{
		ServerAddr:          cfg.ServerAddr,
		Token:               cfg.Token,
		Home:                app.HomeDir(),
		Insecure:            deps.Insecure || opts.Insecure,
		Version:             app.Version(),
		Stdout:              app.Stdout(),
		Stderr:              app.Stderr(),
		Dial:                deps.dial(app),
		DialStream:          deps.dialStream(app),
		DialLazy:            deps.DialLazy,
		AuthContext:         deps.authContext(cfg),
		UsesNonLoopbackTLS:  deps.UsesNonLoopbackTLS,
		InsecureFromContext: deps.InsecureFromContext,
		EnvServerAddr:       deps.envServerAddr(app),
		ObjectCache:         deps.objectCache(app),
		FetchCheckBatch: func(ctx context.Context, rf runnerd.BatchReadClient, cache *clientcache.ObjectCache, rootTreeID string, targets []runnerd.BatchReadTarget, workers int) error {
			readTargets := make([]transfer.RemoteReadTarget, len(targets))
			for i, t := range targets {
				readTargets[i] = transfer.RemoteReadTarget{Path: t.Path, ContentHash: t.ContentHash, Size: t.Size}
			}
			_, err := transfer.NewManager(rf, nil, nil, cache).FetchFilesToCache(ctx, transfer.FetchRequest{
				RootTreeID: rootTreeID,
				Targets:    readTargets,
				Workers:    workers,
			})
			return err
		},
		// Leave CheckTreeWriter zero so runnerd.MaterializeCheckTree reuses a
		// single workspace.ConfinedWriter (one os.Root, memoized directories,
		// and CoW/kernel cloning from ObjectCache) per check tree.
		ReportOnline: func(daemonID string) error {
			if opts.JSONOutput() {
				payload := map[string]any{
					"daemon_id": daemonID,
					"status":    "online",
				}
				if len(accounts) > 0 {
					payload["account"] = accounts[0]
					payload["accounts"] = accounts
				}
				if len(labels) > 0 {
					payload["labels"] = labels
				}
				return app.WriteJSONOutput(opts, payload)
			}
			if !opts.Quiet {
				switch {
				case len(accounts) == 1 && len(labels) > 0:
					fmt.Fprintf(app.Stdout(), "runner %s online (account %s, labels: %s; matches runs_on within %s without gs runner expose)\n",
						daemonID, accounts[0], strings.Join(labels, ", "), accounts[0])
				case len(accounts) > 1 && len(labels) > 0:
					acctList := strings.Join(accounts, ", ")
					fmt.Fprintf(app.Stdout(), "runner %s online (accounts %s, labels: %s; matches runs_on within %s)\n",
						daemonID, acctList, strings.Join(labels, ", "), acctList)
				case len(accounts) == 1 && len(labels) == 0:
					fmt.Fprintf(app.Stdout(), "runner %s online (account %s)\n", daemonID, accounts[0])
				case len(accounts) > 1 && len(labels) == 0:
					fmt.Fprintf(app.Stdout(), "runner %s online (accounts %s)\n", daemonID, strings.Join(accounts, ", "))
				case len(labels) > 0:
					fmt.Fprintf(app.Stdout(), "runner %s online (labels: %s)\n", daemonID, strings.Join(labels, ", "))
				default:
					fmt.Fprintf(app.Stdout(), "runner %s online\n", daemonID)
				}
			}
			return nil
		},
	}
}

func newDoctorCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check whether this machine can run a CI & automation runner",
		Args:  clibase.NoArgs("gs runner doctor [--json]"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(cmd.Context(), app, deps, *opts)
		},
	}
}

func runDoctor(ctx context.Context, app clibase.App, deps Deps, opts clibase.Options) error {
	checks := doctorChecks(ctx, app, deps)
	if opts.JSONOutput() {
		if err := app.WriteJSONOutput(opts, runnerd.DoctorOutput{Checks: checks}); err != nil {
			return err
		}
	} else if !opts.Quiet {
		for _, check := range checks {
			fmt.Fprintf(app.Stdout(), "%s  %s  %s\n", check.Status, check.Name, check.Detail)
		}
	}
	return runnerd.DoctorFailure(checks)
}

func doctorChecks(ctx context.Context, app clibase.App, deps Deps) []runnerd.DoctorCheck {
	cfg, cfgErr := app.ReadPartialUserConfig()
	return runnerd.RunDoctorChecks(ctx, runnerd.DoctorConfig{
		Token:         cfg.Token,
		SubjectID:     cfg.SubjectID,
		ConfigPath:    app.UserConfigPath(),
		ConfigErr:     cfgErr,
		DescribeToken: deps.DescribeToken,
	}, runnerd.MergeDoctorProbes(deps.DoctorProbes))
}

func maybeHintRunnerInstall(app clibase.App, deps Deps, opts clibase.Options, in StartOptions) {
	if opts.Quiet || opts.JSONOutput() {
		return
	}
	p := runnerd.MergeServiceProbes(deps.ServiceProbes)
	if p.OSName != "linux" && p.OSName != "darwin" {
		return
	}
	if runnerd.RunningUnderServiceManager(p.Environ()) {
		return
	}
	if runnerd.IsServiceInstalled(p, app.HomeDir(), in.Name) {
		return
	}
	installOpts := runnerd.InstallOptions{
		Name:                    in.Name,
		Account:                 in.Account,
		Accounts:                in.Accounts,
		Labels:                  in.Labels,
		AgentHarnesses:          in.AgentHarnesses,
		AgentCmd:                in.AgentCmd,
		AgentSandbox:            in.AgentSandbox,
		AgentRuntime:            in.AgentRuntime,
		AgentImage:              in.AgentImage,
		AgentPassEnv:            in.AgentPassEnv,
		AgentEgressAllow:        in.AgentEgressAllow,
		AgentProxy:              in.AgentProxy,
		AgentProxySet:           in.AgentProxySet,
		AgentMemory:             in.AgentMemory,
		AgentCPUs:               in.AgentCPUs,
		AgentSkipPermissions:    in.AgentSkipPermissions,
		AgentSkipPermissionsSet: in.AgentSkipPermissionsSet,
		Concurrency:             in.Concurrency,
		ContainerRuntime:        in.ContainerRuntime,
		NoAutoUpgrade:           in.NoAutoUpgrade,
	}
	if in.PollIntervalSet {
		installOpts.PollInterval = in.PollInterval
	}
	fmt.Fprintf(app.Stderr(), "hint: runner service is not installed on this machine; run %q to configure all container and host runtimes and keep the runner active in the background.\n", runnerd.FormatInstallCommand(installOpts))
}

func newInstallCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	in := runnerd.InstallOptions{AgentProxy: true}
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install a CI & automation runner (or --events-only listener) as a background user service",
		Long: `Install a CI and automation runner as a background user service (systemd on
Linux, launchd on macOS).

Primary recommended flow (account-scoped, label-routed):
  gs runner install --account <account> --label <label>

Pass --account multiple times (or comma-separated) to serve multiple accounts
from one service, or omit --account to auto-serve every enrolled/exposed
account. Within the same account, runners match runs_on: [<label>] directly
without calling gs runner expose. Reserve gs runner expose for cross-account sharing.`,
		Args: clibase.NoArgs("gs runner install [--account ACCOUNT]... [--label LABEL]... [--name NAME] [--events-only] [--agent-harness HARNESS]... [--agent-cmd CMD] [--agent-sandbox host|container] [--agent-runtime auto|container|docker|podman] [--agent-image IMAGE] [--agent-pass-env KEY]... [--agent-egress-allow HOST]... [--agent-proxy=true|false] [--agent-memory 4g] [--agent-cpus 2] [--agent-skip-permissions] [--concurrency N] [--container-runtime auto|docker|podman|container] [--poll-interval DURATION] [--detach-after DURATION] [--no-auto-upgrade] [--print]"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			in.DetachSet = cmd.Flags().Changed("detach-after")
			in.AgentProxySet = cmd.Flags().Changed("agent-proxy")
			in.AgentSkipPermissionsSet = cmd.Flags().Changed("agent-skip-permissions")
			return runInstall(cmd.Context(), app, deps, *opts, in)
		},
	}
	cmd.Flags().StringVar(&in.Name, "name", "", "runner name (defaults to this machine name)")
	cmd.Flags().BoolVar(&in.EventsOnly, "events-only", false, "install an event-listener-only daemon (no Docker/Podman required; never executes CI checks)")
	cmd.Flags().StringArrayVar(&in.Accounts, "account", nil, "account(s) to execute CI checks and runs_on jobs for (repeatable or comma-separated; recommended: pair with --label)")
	cmd.Flags().StringArrayVar(&in.Labels, "label", nil, "runner label(s) matched by runs_on within --account (repeatable, no gs runner expose needed)")
	cmd.Flags().StringArrayVar(&in.AgentHarnesses, "agent-harness", nil, "opt in to executing local action.agent jobs for one or more harnesses (auto, claude, codex, opencode, agy, custom; env GITSLICE_AGENT_HARNESS)")
	cmd.Flags().StringVar(&in.AgentCmd, "agent-cmd", "", "custom headless agent command template when using --agent-harness custom (env GITSLICE_AGENT_CMD)")
	cmd.Flags().StringVar(&in.AgentSandbox, "agent-sandbox", "", "execution mode for action.agent runs: host (default) or container (env GITSLICE_AGENT_SANDBOX)")
	cmd.Flags().StringVar(&in.AgentRuntime, "agent-runtime", "", "container runtime for --agent-sandbox container: auto, container, docker, or podman (env GITSLICE_AGENT_CONTAINER_RUNTIME)")
	cmd.Flags().StringVar(&in.AgentImage, "agent-image", "", "custom container image for --agent-sandbox container (env GITSLICE_AGENT_IMAGE)")
	cmd.Flags().StringArrayVar(&in.AgentPassEnv, "agent-pass-env", nil, "extra host env key(s) allowed for sandboxed agents (repeatable or comma-separated; env GITSLICE_AGENT_PASS_ENV)")
	cmd.Flags().StringArrayVar(&in.AgentEgressAllow, "agent-egress-allow", nil, "extra allowed egress host(s) for the agent sandbox proxy (repeatable or comma-separated; env GITSLICE_AGENT_EGRESS_ALLOW)")
	cmd.Flags().BoolVar(&in.AgentProxy, "agent-proxy", true, "enable host-side credential-injecting & egress-allowlist proxy in --agent-sandbox container mode (env GITSLICE_AGENT_PROXY)")
	cmd.Flags().StringVar(&in.AgentMemory, "agent-memory", "", "memory limit for sandboxed container agents (default 4g; env GITSLICE_AGENT_MEMORY)")
	cmd.Flags().StringVar(&in.AgentCPUs, "agent-cpus", "", "CPU limit for sandboxed container agents (default 2; env GITSLICE_AGENT_CPUS)")
	cmd.Flags().BoolVar(&in.AgentSkipPermissions, "agent-skip-permissions", false, "pass harness-native permission bypass flags (e.g. agy --dangerously-skip-permissions) for headless host agent runs (env GITSLICE_AGENT_SKIP_PERMISSIONS)")
	cmd.Flags().DurationVar(&in.PollInterval, "poll-interval", 0, "optional poll interval for action.bash runs_on jobs when --account is set")
	cmd.Flags().IntVar(&in.Concurrency, "concurrency", 0, "maximum concurrent check runs (0 = auto based on host CPU/RAM)")
	cmd.Flags().StringVar(&in.ContainerRuntime, "container-runtime", "", "container runtime to use: auto, docker, podman, or container (env GITSLICE_CONTAINER_RUNTIME)")
	cmd.Flags().DurationVar(&in.DetachAfter, "detach-after", runnerd.DefaultDetachAfter, "detach from the server after this long idle (0 = stay connected)")
	cmd.Flags().BoolVar(&in.NoAutoUpgrade, "no-auto-upgrade", false, "disable automatic self-upgrade to newer gs releases while idle")
	cmd.Flags().BoolVar(&in.Print, "print", false, "print the service definition without installing it")
	return cmd
}

func newUninstallCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall [NAME]",
		Short: "Stop and remove an installed runner service",
		Args:  clibase.MaxArgs(1, "gs runner uninstall [NAME]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			return runUninstall(cmd.Context(), app, deps, *opts, name)
		},
	}
}

func runInstall(ctx context.Context, app clibase.App, deps Deps, opts clibase.Options, in runnerd.InstallOptions) error {
	if _, err := runnerd.NormalizedServiceName(in.Name); err != nil {
		return err
	}
	if _, err := checkexec.ValidateRuntimePreference(in.ContainerRuntime); err != nil {
		return clibase.UserError("invalid_args", err.Error(), "Use --container-runtime auto, docker, podman, or container.")
	}
	if _, err := checkexec.ValidateRuntimePreference(in.AgentRuntime); err != nil {
		return clibase.UserError("invalid_args", err.Error(), "Use --agent-runtime auto, container, docker, or podman.")
	}
	if !in.Print && !in.EventsOnly {
		maybePromptInstallContainerRuntime(ctx, app, deps, opts, in.ContainerRuntime, in.EventsOnly)
	}
	workingDir, err := filepath.Abs(app.HomeDir())
	if err != nil {
		return err
	}
	if err := runnerd.InstallService(ctx, runnerd.MergeServiceProbes(deps.ServiceProbes), app.HomeDir(), workingDir, in, opts.Quiet, app.Stdout()); err != nil {
		return err
	}
	accounts := runnerd.NormalizeRunnerAccounts(in.Account, in.Accounts)
	if !in.Print && !opts.Quiet && len(accounts) > 0 && len(in.Labels) > 0 {
		if len(accounts) == 1 {
			fmt.Fprintf(app.Stdout(), "routing: matches runs_on labels [%s] within account %s directly (no gs runner expose needed)\n",
				strings.Join(in.Labels, ", "), accounts[0])
		} else {
			fmt.Fprintf(app.Stdout(), "routing: matches runs_on labels [%s] within accounts %s\n",
				strings.Join(in.Labels, ", "), strings.Join(accounts, ", "))
		}
	}
	return nil
}

func runUninstall(ctx context.Context, app clibase.App, deps Deps, opts clibase.Options, requestedName string) error {
	return runnerd.UninstallService(ctx, runnerd.MergeServiceProbes(deps.ServiceProbes), app.HomeDir(), requestedName, opts.Quiet, app.Stdout())
}

package cli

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
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/cmd/doctor"
	"gitslice.io/gitslice/cli/internal/runnerd"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type runnerStartOptions struct {
	Name                   string
	Account                string
	Labels                 []string
	PollInterval           time.Duration
	PollIntervalSet        bool
	Concurrency            int
	ContainerRuntime       string
	IdleTimeout            time.Duration
	DetachAfter            time.Duration
	DetachSet              bool
	EventsOnly             bool
	EventsSocket           string
	Once                   bool
	NoAutoUpgrade          bool
	AutoUpgradeInterval    time.Duration
	AutoUpgradeIntervalSet bool
}

type runnerMetadataOutput struct {
	OS                string   `json:"os,omitempty"`
	Arch              string   `json:"arch,omitempty"`
	OSVersion         string   `json:"os_version,omitempty"`
	CPUCores          int32    `json:"cpu_cores,omitempty"`
	CPUModel          string   `json:"cpu_model,omitempty"`
	MemoryBytes       int64    `json:"memory_bytes,omitempty"`
	DiskFreeBytes     int64    `json:"disk_free_bytes,omitempty"`
	ContainerRuntimes []string `json:"container_runtimes,omitempty"`
	AllowHostExec     bool     `json:"allow_host_exec,omitempty"`
	CheckConcurrency  int32    `json:"check_concurrency,omitempty"`
	Labels            []string `json:"labels,omitempty"`
	Hostname          string   `json:"hostname,omitempty"`
	UptimeSeconds     int64    `json:"uptime_seconds,omitempty"`
}

type runnerStatsSummaryOutput struct {
	TotalRuns    int32 `json:"total_runs"`
	PassedRuns   int32 `json:"passed_runs"`
	FailedRuns   int32 `json:"failed_runs"`
	ErroredRuns  int32 `json:"errored_runs"`
	CanceledRuns int32 `json:"canceled_runs"`
	RunningRuns  int32 `json:"running_runs"`
	QueuedRuns   int32 `json:"queued_runs"`
	QueueP50Ms   int64 `json:"queue_p50_ms"`
	QueueP95Ms   int64 `json:"queue_p95_ms"`
	QueueMeanMs  int64 `json:"queue_mean_ms"`
	RunP50Ms     int64 `json:"run_p50_ms"`
	RunP95Ms     int64 `json:"run_p95_ms"`
	RunMeanMs    int64 `json:"run_mean_ms"`
	TotalP50Ms   int64 `json:"total_p50_ms"`
	TotalP95Ms   int64 `json:"total_p95_ms"`
	TotalMeanMs  int64 `json:"total_mean_ms"`
	TotalExecMs  int64 `json:"total_exec_ms"`
}

type runnerDaemonOutput struct {
	ID          string                    `json:"id"`
	Name        string                    `json:"name"`
	Runtime     string                    `json:"runtime"`
	Version     string                    `json:"version,omitempty"`
	Status      string                    `json:"status"`
	LastSeenAt  string                    `json:"last_seen_at"`
	DisplayName string                    `json:"display_name,omitempty"`
	Account     string                    `json:"account,omitempty"`
	Mine        bool                      `json:"mine"`
	CISlices    []string                  `json:"ci_slices,omitempty"`
	Manageable  bool                      `json:"manageable"`
	ExposedTo   []string                  `json:"exposed_to,omitempty"`
	Labels      []string                  `json:"labels,omitempty"`
	Groups      []string                  `json:"groups,omitempty"`
	Metadata    *runnerMetadataOutput     `json:"metadata,omitempty"`
	Stats24H    *runnerStatsSummaryOutput `json:"stats_24h,omitempty"`
	specSummary string                    `json:"-"`
}

func (d runnerDaemonOutput) shownName() string { return firstNonEmpty(d.DisplayName, d.Name) }

func runnerMetadataToOutput(m *corev1.RunnerMetadata) *runnerMetadataOutput {
	if m == nil {
		return nil
	}
	return &runnerMetadataOutput{
		OS:                m.GetOs(),
		Arch:              m.GetArch(),
		OSVersion:         m.GetOsVersion(),
		CPUCores:          m.GetCpuCores(),
		CPUModel:          m.GetCpuModel(),
		MemoryBytes:       m.GetMemoryBytes(),
		DiskFreeBytes:     m.GetDiskFreeBytes(),
		ContainerRuntimes: append([]string(nil), m.GetContainerRuntimes()...),
		AllowHostExec:     m.GetAllowHostExec(),
		CheckConcurrency:  m.GetCheckConcurrency(),
		Labels:            append([]string(nil), m.GetLabels()...),
		Hostname:          m.GetHostname(),
		UptimeSeconds:     m.GetUptimeSeconds(),
	}
}

func runnerStatsSummaryToOutput(s *corev1.RunnerStatsSummary) *runnerStatsSummaryOutput {
	if s == nil {
		return nil
	}
	return &runnerStatsSummaryOutput{
		TotalRuns:    s.GetTotalRuns(),
		PassedRuns:   s.GetPassedRuns(),
		FailedRuns:   s.GetFailedRuns(),
		ErroredRuns:  s.GetErroredRuns(),
		CanceledRuns: s.GetCanceledRuns(),
		RunningRuns:  s.GetRunningRuns(),
		QueuedRuns:   s.GetQueuedRuns(),
		QueueP50Ms:   s.GetQueueP50Ms(),
		QueueP95Ms:   s.GetQueueP95Ms(),
		QueueMeanMs:  s.GetQueueMeanMs(),
		RunP50Ms:     s.GetRunP50Ms(),
		RunP95Ms:     s.GetRunP95Ms(),
		RunMeanMs:    s.GetRunMeanMs(),
		TotalP50Ms:   s.GetTotalP50Ms(),
		TotalP95Ms:   s.GetTotalP95Ms(),
		TotalMeanMs:  s.GetTotalMeanMs(),
		TotalExecMs:  s.GetTotalExecMs(),
	}
}

func runnerDaemonToOutput(daemon *corev1.AgentDaemon) runnerDaemonOutput {
	out := runnerDaemonOutput{
		ID:          daemon.GetId(),
		Name:        daemon.GetName(),
		DisplayName: daemon.GetDisplayName(),
		Account:     daemon.GetAccount(),
		Runtime:     daemon.GetRuntime(),
		Version:     daemon.GetVersion(),
		Status:      daemon.GetStatus(),
		LastSeenAt:  daemon.GetLastSeenAt(),
		Mine:        daemon.GetMine(),
		Manageable:  daemon.GetManageable(),
		Labels:      append([]string(nil), daemon.GetLabels()...),
		Groups:      append([]string(nil), daemon.GetGroups()...),
		Metadata:    runnerMetadataToOutput(daemon.GetMetadata()),
		Stats24H:    runnerStatsSummaryToOutput(daemon.GetStats_24H()),
		specSummary: runnerd.FormatRunnerSpec(daemon.GetMetadata()),
	}
	for _, ref := range daemon.GetExposedTo() {
		out.ExposedTo = append(out.ExposedTo, sliceRefLabel(ref))
	}
	for _, ref := range daemon.GetCiSlices() {
		out.CISlices = append(out.CISlices, sliceRefLabel(ref))
	}
	return out
}

type runnerStatusOutput struct {
	Daemons []runnerDaemonOutput `json:"daemons"`
}

func (r Runner) runnerCommand(opts *commandOptions) *cobra.Command {
	start := runnerStartOptions{}
	runnerCmd := &cobra.Command{
		Use:   "runner",
		Short: "Run, install, and manage local CI & automation runners",
		RunE:  requireSubcommand("runner"),
	}
	markSchemaGroup(runnerCmd)

	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start a local CI & automation runner daemon (or --events-only push listener)",
		Args:  noArgs("gs runner start [--name NAME] [--events-only] [--once] [--account ACCOUNT] [--label LABEL]... [--container-runtime auto|docker|podman] [--concurrency N] [--poll-interval DURATION] [--detach-after DURATION] [--events-socket PATH|none] [--no-auto-upgrade] [--auto-upgrade-interval DURATION]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			start.DetachSet = cmd.Flags().Changed("detach-after")
			start.PollIntervalSet = cmd.Flags().Changed("poll-interval")
			start.AutoUpgradeIntervalSet = cmd.Flags().Changed("auto-upgrade-interval")
			return r.runRunnerStart(cmd.Context(), *opts, start)
		},
	}
	startCmd.Flags().StringVar(&start.Name, "name", start.Name, "name the runner registers with; starting again with the same name finds the same runner, with the slices that use it and the name gs runner rename gave it")
	startCmd.Flags().BoolVar(&start.EventsOnly, "events-only", false, "listen for push events over a persistent connection without executing CI checks (no Docker/Podman required; recommended default for coding agents)")
	startCmd.Flags().BoolVar(&start.Once, "once", false, "run a single CI check batch or runs_on job and exit (ephemeral mode for disposable VMs or autoscaled containers)")
	startCmd.Flags().StringVar(&start.Account, "account", "", "also poll action.bash runs_on jobs for this account in the same runner process (env GITSLICE_RUNNER_ACCOUNT)")
	startCmd.Flags().StringArrayVar(&start.Labels, "label", nil, "optional runner label(s) matching action.bash.runs_on (admin-authorized)")
	startCmd.Flags().DurationVar(&start.PollInterval, "poll-interval", 5*time.Second, "poll interval for action.bash runs_on jobs when --account is set")
	startCmd.Flags().IntVar(&start.Concurrency, "concurrency", 0, "maximum concurrent check runs (0 = auto based on host CPU/RAM; env GITSLICE_CHECK_CONCURRENCY)")
	startCmd.Flags().StringVar(&start.ContainerRuntime, "container-runtime", "", "container runtime to use: auto, docker, or podman (env GITSLICE_CONTAINER_RUNTIME)")
	startCmd.Flags().DurationVar(&start.IdleTimeout, "idle-timeout", start.IdleTimeout, "disconnect and exit after this much inactivity (0 = never)")
	startCmd.Flags().DurationVar(&start.DetachAfter, "detach-after", runnerd.DefaultDetachAfter, "detach from the server after this long with nothing to run, and poll for queued work (0 = stay connected; env GITSLICE_RUNNER_DETACH_AFTER). The server then has no stream to hold open and can scale to zero")
	startCmd.Flags().StringVar(&start.EventsSocket, "events-socket", "", "local Unix socket path for multiplexing gs auto watch push events over this runner's connection (default ~/.gitslice/runner-events.sock; \"none\" to disable; env GITSLICE_RUNNER_EVENTS_SOCK)")
	startCmd.Flags().BoolVar(&start.NoAutoUpgrade, "no-auto-upgrade", false, "disable automatic self-upgrade to newer gs releases while idle (env GS_RUNNER_AUTO_UPGRADE=0)")
	startCmd.Flags().DurationVar(&start.AutoUpgradeInterval, "auto-upgrade-interval", runnerd.DefaultAutoUpgradeInterval, "how often to check for a newer gs release while idle (env GS_RUNNER_AUTO_UPGRADE_INTERVAL)")
	_ = startCmd.Flags().MarkHidden("idle-timeout")

	statusSlice := ""
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "List runners for the signed-in account",
		Long: `List the runners you started and those of agents you own, with the slices that
use each as their runner and the slices each is exposed to. With --slice, also
list the runners their owners exposed to that slice: the ones you can choose from
with gs slice set-runner.`,
		Args: noArgs("gs runner status [--slice <slice>] [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runRunnerStatus(cmd.Context(), *opts, statusSlice)
		},
	}
	statusCmd.Flags().StringVar(&statusSlice, "slice", "", "also list the runners exposed to this slice, which you own or administer")

	exposeCmd := &cobra.Command{
		Use:   "expose <runner> <slice>",
		Short: "Let a slice's owners choose a runner of yours for CI & automations",
		Long: `A runner executes a slice's checks and receives its secrets, so you decide which
slices yours is exposed to. Once you expose it, the owners and admins of that
slice can choose it with gs slice set-runner. You must be able to read the
slice. gs runner unexpose withdraws it: the slice's checks are then refused until
it names another runner.`,
		Args: exactArgs(2, "gs runner expose <runner> <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runRunnerExpose(cmd.Context(), *opts, args[0], args[1], true)
		},
	}
	unexposeCmd := &cobra.Command{
		Use:   "unexpose <runner> <slice>",
		Short: "Stop offering a runner of yours to a slice",
		Args:  exactArgs(2, "gs runner unexpose <runner> <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runRunnerExpose(cmd.Context(), *opts, args[0], args[1], false)
		},
	}

	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Explain how to stop the local runner daemon",
		Args:  noArgs("gs runner stop"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runRunnerStop(*opts)
		},
	}

	renameClear := false
	renameCmd := &cobra.Command{
		Use:   "rename <runner> [new-name]",
		Short: "Name a runner, shown in the web app, slice settings, and check runs",
		Long: `Give a runner a name to be shown by. The runner is found by its id or by the
name it shows (gs runner status lists them). The name it registers with, gs
runner start --name, is unchanged, so restarting the runner finds the same one
and keeps the new name. Names are unique among an account's runners, up to 64
characters. --clear shows the registered name again.

You can rename the runners you started and those of agents you own.`,
		Args: rangeArgs(1, 2, "gs runner rename <runner> <new-name>  |  gs runner rename <runner> --clear"),
		RunE: func(cmd *cobra.Command, args []string) error {
			newName := ""
			if len(args) == 2 {
				newName = args[1]
			}
			if (len(args) == 2) == renameClear {
				return userError("invalid_args", "give a new name, or --clear to drop the name", "Usage: gs runner rename <runner> <new-name> | gs runner rename <runner> --clear")
			}
			return r.runRunnerRename(cmd.Context(), *opts, args[0], newName)
		},
	}
	renameCmd.Flags().BoolVar(&renameClear, "clear", false, "drop the name, showing the registered one again")

	labelClear := false
	labelAdd := false
	labelRemove := false
	labelCmd := &cobra.Command{
		Use:   "label <runner> [label...]",
		Short: "Set, add, remove, or clear server-managed purpose labels on a runner",
		Long: `Manage trusted purpose labels (such as ci, deploy, prod-vm, macos, gpu) on a
runner without restarting it. Labels assigned here are honored by automation
runs_on routing and label-filtered CI checks even for non-admin runner agents.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			labels := args[1:]
			if labelClear && (len(labels) > 0 || labelAdd || labelRemove) {
				return userError("invalid_args", "--clear cannot be combined with labels, --add, or --remove", "Usage: gs runner label <runner> <label>... | gs runner label <runner> --clear")
			}
			if labelAdd && labelRemove {
				return userError("invalid_args", "--add and --remove cannot both be set", "Pass either --add or --remove.")
			}
			if !labelClear && len(labels) == 0 {
				return userError("invalid_args", "give at least one label, or --clear to remove all labels", "Usage: gs runner label <runner> <label>... | gs runner label <runner> --clear")
			}
			return r.runRunnerLabel(cmd.Context(), *opts, args[0], labels, labelAdd, labelRemove, labelClear)
		},
	}
	labelCmd.Flags().BoolVar(&labelAdd, "add", false, "add label(s) to the runner's existing labels")
	labelCmd.Flags().BoolVar(&labelRemove, "remove", false, "remove label(s) from the runner's existing labels")
	labelCmd.Flags().BoolVar(&labelClear, "clear", false, "clear all server-managed labels on the runner")

	statsWindow := "24h"
	statsCmd := &cobra.Command{
		Use:   "stats [runner]",
		Short: "Show run throughput, queue/execution latencies, and per-check stats for a runner",
		Long: `Inspect check run volume, pass/error rates, queue and execution latency
percentiles (p50/p95/mean), per-check breakdown, and recent runs for a runner
over a rolling window (24h, 7d, or 30d). If runner is omitted, selects your
only manageable runner (or only online manageable runner).`,
		Args: maxArgs(1, "gs runner stats [runner] [--window 24h|7d|30d] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			return r.runRunnerStats(cmd.Context(), *opts, selector, statsWindow)
		},
	}
	statsCmd.Flags().StringVar(&statsWindow, "window", "24h", "rolling window: 24h, 7d, or 30d")

	runnerCmd.AddCommand(
		startCmd,
		statusCmd,
		statsCmd,
		stopCmd,
		renameCmd,
		labelCmd,
		exposeCmd,
		unexposeCmd,
		r.runnerDoctorCommand(opts),
		r.runnerInstallCommand(opts),
		r.runnerUninstallCommand(opts),
		r.runnerPollCommand(opts),
	)
	return runnerCmd
}

func (r Runner) runRunnerStart(ctx context.Context, opts commandOptions, in runnerStartOptions) error {
	if in.EventsOnly && in.Once {
		return userError("invalid_args", "--once cannot be combined with --events-only", "Use --once for ephemeral CI/automation runners that execute one job and exit.")
	}
	if in.EventsOnly && strings.TrimSpace(in.Account) != "" {
		return userError("invalid_args", "--events-only cannot be combined with --account", "Omit --events-only if you want this runner to execute CI checks and runs_on jobs.")
	}
	if strings.TrimSpace(in.ContainerRuntime) != "" {
		pref, err := checkexec.ValidateRuntimePreference(in.ContainerRuntime)
		if err != nil {
			return userError("invalid_args", err.Error(), "Use --container-runtime auto, docker, or podman.")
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
		r.maybePromptInstallContainerRuntime(ctx, opts, in.ContainerRuntime, in.EventsOnly)
		checks := r.runnerDoctorChecks(ctx)
		if !opts.Quiet {
			for _, check := range checks {
				if check.Status != "ok" {
					fmt.Fprintf(r.stderr(), "%s  %s  %s\n", check.Status, check.Name, check.Detail)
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

	cfg, err := r.readUserConfig()
	if err != nil {
		return err
	}

	if !in.EventsOnly && !in.Once {
		r.maybeHintRunnerInstall(opts, in)
	}

	runtimeName := runnerd.AutomationRuntimeName
	if in.EventsOnly {
		runtimeName = runnerd.EventsRuntimeName
	}

	root := r.cwd()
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
			cliVersionInfo().Version,
			r.homeDir(),
			ReleasePublicKey,
			r.stderr(),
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

	runnerAccount := ""
	if !in.EventsOnly {
		runnerAccount = strings.TrimSpace(in.Account)
		if runnerAccount == "" {
			runnerAccount = strings.TrimSpace(os.Getenv("GITSLICE_RUNNER_ACCOUNT"))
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

	host := r.runnerHost(cfg, opts)
	var runnerOnce sync.Once
	var runnerWG sync.WaitGroup
	if runnerAccount != "" {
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
								fmt.Fprintln(r.stderr(), "runner completed single runs_on job (--once); exiting")
							}
							cancelRun()
						}
					}
					_ = r.runRunnerPollLoop(pollCtx, opts, cfg, runnerAccount, daemonID, runnerLabels, in.PollInterval, false, "", nil, onJobDone)
				}()
			})
			if origReportOnline != nil {
				return origReportOnline(daemonID)
			}
			return nil
		}
	}

	daemon := runnerd.NewDaemon(runCtx, host)
	daemon.WorkingDir = root
	daemon.Name = in.Name
	daemon.Runtime = runtimeName
	daemon.EventsOnly = in.EventsOnly
	daemon.Once = in.Once
	daemon.Labels = runnerLabels
	if !in.EventsOnly {
		concurrency := in.Concurrency
		if in.Once && concurrency == 0 {
			concurrency = 1
		}
		daemon.CheckSlots = runnerd.CheckSlotsFor(concurrency)
	}
	daemon.DetachAfter = detachAfter
	daemon.EventsSocket = runnerd.ResolveEventsSocketPath(in.EventsSocket, r.homeDir(), os.Getenv)
	if !in.Once {
		daemon.AutoUpgrade = runnerd.NewAutoUpgrader(upgradeCfg)
	}
	daemon.Quiet = opts.Quiet
	runErr := daemon.Run(runCtx, runtimeName, idleTimeout, true)
	cancelPoll()
	cancelRun()
	stopSignals()
	runnerWG.Wait()
	if errors.Is(runErr, runnerd.ErrUpgradeRestart) {
		return runnerd.RestartUpgradedRunner(daemon.UpgradedBinaryPath(), os.Args, os.Environ())
	}
	return runErr
}

func (r Runner) runnerHost(cfg UserConfig, opts commandOptions) runnerd.HostCallbacks {
	return runnerd.HostCallbacks{
		ServerAddr:          cfg.ServerAddr,
		Token:               cfg.Token,
		Home:                r.homeDir(),
		Insecure:            r.Insecure || opts.Insecure,
		Version:             cliVersionInfo().Version,
		Stdout:              r.Stdout,
		Stderr:              r.stderr(),
		Dial:                dial,
		DialStream:          dialAgentStream,
		DialLazy:            dialLazy,
		AuthContext:         func(ctx context.Context) context.Context { return authContext(ctx, cfg) },
		UsesNonLoopbackTLS:  serverUsesNonLoopbackTLS,
		InsecureFromContext: insecureFromContext,
		EnvServerAddr:       envServerAddrOverride,
		ObjectCache:         r.objectCache,
		FetchCheckBatch: func(ctx context.Context, rf runnerd.BatchReadClient, cache *clientcache.ObjectCache, rootTreeID string, targets []runnerd.BatchReadTarget, workers int) error {
			readTargets := make([]remoteReadTarget, len(targets))
			for i, t := range targets {
				readTargets[i] = remoteReadTarget{Path: t.Path, ContentHash: t.ContentHash, Size: t.Size}
			}
			_, err := NewTransferManager(rf, nil, nil, cache).FetchFilesToCache(ctx, TransferFetchRequest{
				RootTreeID: rootTreeID,
				Targets:    readTargets,
				Workers:    workers,
			})
			return err
		},
		CheckTreeWriter: runnerd.CheckTreeWriter{
			EnsureDir: ensureConfinedDir,
			WriteFile: writeConfinedWorkspaceFile,
		},
		ReportOnline: func(daemonID string) error {
			if opts.JSONOutput() {
				return r.writeJSONOutput(opts, map[string]string{
					"daemon_id": daemonID,
					"status":    "online",
				})
			}
			if !opts.Quiet {
				fmt.Fprintf(r.Stdout, "runner %s online\n", daemonID)
			}
			return nil
		},
	}
}

func (r Runner) runnerDoctorCommand(opts *commandOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check whether this machine can run a CI & automation runner",
		Args:  noArgs("gs runner doctor [--json]"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return r.runRunnerDoctor(cmd.Context(), *opts)
		},
	}
}

func (r Runner) runRunnerDoctor(ctx context.Context, opts commandOptions) error {
	checks := r.runnerDoctorChecks(ctx)
	if opts.JSONOutput() {
		if err := r.writeJSONOutput(opts, runnerd.DoctorOutput{Checks: checks}); err != nil {
			return err
		}
	} else if !opts.Quiet {
		for _, check := range checks {
			fmt.Fprintf(r.stdout(), "%s  %s  %s\n", check.Status, check.Name, check.Detail)
		}
	}
	return runnerd.DoctorFailure(checks)
}

func (r Runner) runnerDoctorChecks(ctx context.Context) []runnerd.DoctorCheck {
	cfg, cfgErr := r.readPartialUserConfig()
	return runnerd.RunDoctorChecks(ctx, runnerd.DoctorConfig{
		Token:         cfg.Token,
		SubjectID:     cfg.SubjectID,
		ConfigPath:    r.userConfigPath(),
		ConfigErr:     cfgErr,
		DescribeToken: doctor.DescribeToken,
	}, runnerd.MergeDoctorProbes(r.RunnerDoctorProbes))
}

func (r Runner) maybeHintRunnerInstall(opts commandOptions, in runnerStartOptions) {
	if opts.Quiet || opts.JSONOutput() {
		return
	}
	p := runnerd.MergeServiceProbes(r.RunnerService)
	if p.OSName != "linux" && p.OSName != "darwin" {
		return
	}
	if runnerd.RunningUnderServiceManager(p.Environ()) {
		return
	}
	if runnerd.IsServiceInstalled(p, r.homeDir(), in.Name) {
		return
	}
	installOpts := runnerd.InstallOptions{
		Name:             in.Name,
		Account:          in.Account,
		Labels:           in.Labels,
		Concurrency:      in.Concurrency,
		ContainerRuntime: in.ContainerRuntime,
		NoAutoUpgrade:    in.NoAutoUpgrade,
	}
	if in.PollIntervalSet {
		installOpts.PollInterval = in.PollInterval
	}
	fmt.Fprintf(r.stderr(), "hint: runner service is not installed on this machine; run %q to configure all container and host runtimes and keep the runner active in the background.\n", runnerd.FormatInstallCommand(installOpts))
}

func (r Runner) runnerInstallCommand(opts *commandOptions) *cobra.Command {
	in := runnerd.InstallOptions{}
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install a CI & automation runner (or --events-only listener) as a background user service",
		Args:  noArgs("gs runner install [--name NAME] [--events-only] [--account ACCOUNT] [--label LABEL]... [--concurrency N] [--container-runtime auto|docker|podman] [--poll-interval DURATION] [--detach-after DURATION] [--no-auto-upgrade] [--print]"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			in.DetachSet = cmd.Flags().Changed("detach-after")
			return r.runRunnerInstall(cmd.Context(), *opts, in)
		},
	}
	cmd.Flags().StringVar(&in.Name, "name", "", "runner name (defaults to this machine name)")
	cmd.Flags().BoolVar(&in.EventsOnly, "events-only", false, "install an event-listener-only daemon (no Docker/Podman required; never executes CI checks)")
	cmd.Flags().StringVar(&in.Account, "account", "", "also poll action.bash runs_on jobs for this account in the same runner service")
	cmd.Flags().StringArrayVar(&in.Labels, "label", nil, "optional runner label(s) matching action.bash.runs_on (admin-authorized)")
	cmd.Flags().DurationVar(&in.PollInterval, "poll-interval", 0, "optional poll interval for action.bash runs_on jobs when --account is set")
	cmd.Flags().IntVar(&in.Concurrency, "concurrency", 0, "maximum concurrent check runs (0 = auto based on host CPU/RAM)")
	cmd.Flags().StringVar(&in.ContainerRuntime, "container-runtime", "", "container runtime to use: auto, docker, or podman (env GITSLICE_CONTAINER_RUNTIME)")
	cmd.Flags().DurationVar(&in.DetachAfter, "detach-after", runnerd.DefaultDetachAfter, "detach from the server after this long idle (0 = stay connected)")
	cmd.Flags().BoolVar(&in.NoAutoUpgrade, "no-auto-upgrade", false, "disable automatic self-upgrade to newer gs releases while idle")
	cmd.Flags().BoolVar(&in.Print, "print", false, "print the service definition without installing it")
	return cmd
}

func (r Runner) runnerUninstallCommand(opts *commandOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall [NAME]",
		Short: "Stop and remove an installed runner service",
		Args:  maxArgs(1, "gs runner uninstall [NAME]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			return r.runRunnerUninstall(cmd.Context(), *opts, name)
		},
	}
}

func (r Runner) runRunnerInstall(ctx context.Context, opts commandOptions, in runnerd.InstallOptions) error {
	if _, err := runnerd.NormalizedServiceName(in.Name); err != nil {
		return err
	}
	if _, err := checkexec.ValidateRuntimePreference(in.ContainerRuntime); err != nil {
		return userError("invalid_args", err.Error(), "Use --container-runtime auto, docker, or podman.")
	}
	if !in.Print && !in.EventsOnly {
		r.maybePromptInstallContainerRuntime(ctx, opts, in.ContainerRuntime, in.EventsOnly)
	}
	workingDir, err := filepath.Abs(r.homeDir())
	if err != nil {
		return err
	}
	return runnerd.InstallService(ctx, runnerd.MergeServiceProbes(r.RunnerService), r.homeDir(), workingDir, in, opts.Quiet, r.stdout())
}

func (r Runner) runRunnerUninstall(ctx context.Context, opts commandOptions, requestedName string) error {
	return runnerd.UninstallService(ctx, runnerd.MergeServiceProbes(r.RunnerService), r.homeDir(), requestedName, opts.Quiet, r.stdout())
}

package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/internal/agentd"
	"gitslice.io/gitslice/internal/checkexec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type agentStartOptions struct {
	Name             string
	Automation       bool
	CI               bool
	Account          string
	Labels           []string
	PollInterval     time.Duration
	PollIntervalSet  bool
	Concurrency      int
	ConcurrencySet   bool
	ContainerRuntime string
	IdleTimeout      time.Duration
	DetachAfter      time.Duration
	DetachSet        bool
}

type agentDaemonMetadataOutput struct {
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
}

type agentDaemonOutput struct {
	ID          string                     `json:"id"`
	Name        string                     `json:"name"`
	Runtime     string                     `json:"runtime"`
	Version     string                     `json:"version,omitempty"`
	Status      string                     `json:"status"`
	LastSeenAt  string                     `json:"last_seen_at"`
	DisplayName string                     `json:"display_name,omitempty"`
	Account     string                     `json:"account,omitempty"`
	Mine        bool                       `json:"mine"`
	CISlices    []string                   `json:"ci_slices,omitempty"`
	Manageable  bool                       `json:"manageable"`
	ExposedTo   []string                   `json:"exposed_to,omitempty"`
	Labels      []string                   `json:"labels,omitempty"`
	Groups      []string                   `json:"groups,omitempty"`
	Metadata    *agentDaemonMetadataOutput `json:"metadata,omitempty"`
	specSummary string                     `json:"-"`
}

func (d agentDaemonOutput) shownName() string { return firstNonEmpty(d.DisplayName, d.Name) }

func runnerMetadataToOutput(m *corev1.RunnerMetadata) *agentDaemonMetadataOutput {
	if m == nil {
		return nil
	}
	return &agentDaemonMetadataOutput{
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
	}
}

func agentDaemonToOutput(daemon *corev1.AgentDaemon) agentDaemonOutput {
	out := agentDaemonOutput{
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
		specSummary: agentd.FormatRunnerSpec(daemon.GetMetadata()),
	}
	for _, ref := range daemon.GetExposedTo() {
		out.ExposedTo = append(out.ExposedTo, sliceRefLabel(ref))
	}
	for _, ref := range daemon.GetCiSlices() {
		out.CISlices = append(out.CISlices, sliceRefLabel(ref))
	}
	return out
}

type agentStatusOutput struct {
	Daemons []agentDaemonOutput `json:"daemons"`
}

func (r Runner) agentCommand(opts *commandOptions) *cobra.Command {
	start := agentStartOptions{}
	agentCmd := &cobra.Command{
		Use:   "agent",
		Short: "Run and inspect local automation/CI agent daemons",
		RunE:  requireSubcommand("agent"),
	}
	markSchemaGroup(agentCmd)
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start a unified local automation & CI agent daemon",
		Args:  noArgs("gs agent start --concurrency N [--name NAME] [--account ACCOUNT] [--label LABEL]... [--container-runtime auto|docker|podman] [--automation] [--detach-after DURATION]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			start.DetachSet = cmd.Flags().Changed("detach-after")
			start.PollIntervalSet = cmd.Flags().Changed("poll-interval")
			start.ConcurrencySet = cmd.Flags().Changed("concurrency")
			return r.runAgentStart(cmd.Context(), *opts, start)
		},
	}
	startCmd.Flags().StringVar(&start.Name, "name", start.Name, "name the daemon registers with; starting again with the same name finds the same daemon, with the slices that use it and the name gs agent rename gave it")
	startCmd.Flags().StringVar(&start.Account, "account", "", "also poll action.bash runs_on jobs for this account in the same daemon process (env GITSLICE_RUNNER_ACCOUNT)")
	startCmd.Flags().StringArrayVar(&start.Labels, "label", nil, "optional runner label(s) matching action.bash.runs_on (admin-authorized)")
	startCmd.Flags().DurationVar(&start.PollInterval, "poll-interval", 5*time.Second, "poll interval for action.bash runs_on jobs when --account is set")
	startCmd.Flags().IntVar(&start.Concurrency, "concurrency", 0, "maximum concurrent check runs (required; positive integer)")
	startCmd.Flags().StringVar(&start.ContainerRuntime, "container-runtime", "", "container runtime to use: auto, docker, or podman (env GITSLICE_CONTAINER_RUNTIME)")
	startCmd.Flags().DurationVar(&start.IdleTimeout, "idle-timeout", start.IdleTimeout, "disconnect and exit after this much inactivity (0 = never)")
	startCmd.Flags().DurationVar(&start.DetachAfter, "detach-after", agentd.DefaultDetachAfter, "detach from the server after this long with nothing to run, and poll for queued work (0 = stay connected; env GITSLICE_AGENT_DETACH_AFTER). The server then has no stream to hold open and can scale to zero")
	startCmd.Flags().BoolVar(&start.Automation, "automation", false, "run as an automation agent (checks and automation jobs; default)")
	startCmd.Flags().BoolVar(&start.CI, "ci", false, "deprecated alias for --automation")
	_ = startCmd.Flags().MarkHidden("ci")
	_ = startCmd.Flags().MarkHidden("idle-timeout")

	statusSlice := ""
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "List agent daemons for the signed-in account",
		Long: `List the daemons you started and those of agents you own, with the slices that
use each as their CI daemon and the slices each is exposed to. With --slice, also
list the daemons their owners exposed to that slice: the ones you can choose from
with gs slice set-runner.`,
		Args: noArgs("gs agent status [--slice <slice>] [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAgentStatus(cmd.Context(), *opts, statusSlice)
		},
	}
	statusCmd.Flags().StringVar(&statusSlice, "slice", "", "also list the daemons exposed to this slice, which you own or administer")

	exposeCmd := &cobra.Command{
		Use:   "expose <daemon> <slice>",
		Short: "Let a slice's owners choose a daemon of yours as its automation daemon",
		Long: `An automation daemon runs a slice's checks and receives its secrets, so you decide which
slices yours is exposed to. Once you expose it, the owners and admins of that
slice can choose it with gs slice set-runner. You must be able to read the
slice. gs agent unexpose withdraws it: the slice's checks are then refused until
it names another daemon.`,
		Args: exactArgs(2, "gs agent expose <daemon> <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAgentExpose(cmd.Context(), *opts, args[0], args[1], true)
		},
	}
	unexposeCmd := &cobra.Command{
		Use:   "unexpose <daemon> <slice>",
		Short: "Stop offering a daemon of yours to a slice",
		Args:  exactArgs(2, "gs agent unexpose <daemon> <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAgentExpose(cmd.Context(), *opts, args[0], args[1], false)
		},
	}

	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Explain how to stop the local agent daemon",
		Args:  noArgs("gs agent stop"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAgentStop(*opts)
		},
	}

	renameClear := false
	renameCmd := &cobra.Command{
		Use:   "rename <daemon> [new-name]",
		Short: "Name an agent daemon, shown in the web app, slice settings and check runs",
		Long: `Give an agent daemon a name to be shown by. The daemon is found by its id or by
the name it shows (gs agent status lists them). The name it registers with, gs
agent start --name, is unchanged, so restarting the daemon finds the same one and
keeps the new name. Names are unique among an account's daemons, up to 64
characters. --clear shows the registered name again.

You can rename the daemons you started and those of agents you own.`,
		Args: rangeArgs(1, 2, "gs agent rename <daemon> <new-name>  |  gs agent rename <daemon> --clear"),
		RunE: func(cmd *cobra.Command, args []string) error {
			newName := ""
			if len(args) == 2 {
				newName = args[1]
			}
			if (len(args) == 2) == renameClear {
				return userError("invalid_args", "give a new name, or --clear to drop the name", "Usage: gs agent rename <daemon> <new-name> | gs agent rename <daemon> --clear")
			}
			return r.runAgentRename(cmd.Context(), *opts, args[0], newName)
		},
	}
	renameCmd.Flags().BoolVar(&renameClear, "clear", false, "drop the name, showing the registered one again")

	labelClear := false
	labelAdd := false
	labelRemove := false
	labelCmd := &cobra.Command{
		Use:   "label <daemon> [label...]",
		Short: "Set, add, remove, or clear server-managed purpose labels on a runner",
		Long: `Manage trusted purpose labels (such as ci, deploy, prod-vm, macos, gpu) on a
runner without restarting it. Labels assigned here are honored by automation
runs_on routing and label-filtered CI checks even for non-admin runner agents.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			labels := args[1:]
			if labelClear && (len(labels) > 0 || labelAdd || labelRemove) {
				return userError("invalid_args", "--clear cannot be combined with labels, --add, or --remove", "Usage: gs agent label <daemon> <label>... | gs agent label <daemon> --clear")
			}
			if labelAdd && labelRemove {
				return userError("invalid_args", "--add and --remove cannot both be set", "Pass either --add or --remove.")
			}
			if !labelClear && len(labels) == 0 {
				return userError("invalid_args", "give at least one label, or --clear to remove all labels", "Usage: gs agent label <daemon> <label>... | gs agent label <daemon> --clear")
			}
			return r.runAgentLabel(cmd.Context(), *opts, args[0], labels, labelAdd, labelRemove, labelClear)
		},
	}
	labelCmd.Flags().BoolVar(&labelAdd, "add", false, "add label(s) to the runner's existing labels")
	labelCmd.Flags().BoolVar(&labelRemove, "remove", false, "remove label(s) from the runner's existing labels")
	labelCmd.Flags().BoolVar(&labelClear, "clear", false, "clear all server-managed labels on the runner")

	agentCmd.AddCommand(r.agentCreateCommand(opts), startCmd, statusCmd, stopCmd, renameCmd, labelCmd, exposeCmd, unexposeCmd, r.agentDoctorCommand(opts), r.agentInstallCommand(opts), r.agentUninstallCommand(opts), r.agentRunnerCommand(opts))
	return agentCmd
}

func (r Runner) runAgentStart(ctx context.Context, opts commandOptions, in agentStartOptions) error {
	if !in.ConcurrencySet && in.Concurrency == 0 {
		return userError(
			"invalid_args",
			"--concurrency is required",
			"Pass --concurrency <N> with a positive integer (for example: gs agent start --concurrency 1 --name <name>).",
		)
	}
	if in.Concurrency < 1 {
		return userError(
			"invalid_args",
			"--concurrency must be a positive integer",
			"Pass --concurrency 1 or higher.",
		)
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
	checks := r.agentDoctorChecks(ctx, true)
	if !opts.Quiet {
		for _, check := range checks {
			if check.Status != "ok" {
				fmt.Fprintf(r.stderr(), "%s  %s  %s\n", check.Status, check.Name, check.Detail)
			}
		}
	}
	idleTimeout := in.IdleTimeout
	if idleTimeout <= 0 {
		if value, ok := os.LookupEnv("GITSLICE_AGENT_IDLE_TIMEOUT"); ok {
			if parsed, err := time.ParseDuration(value); err == nil {
				idleTimeout = parsed
			}
		}
	}

	cfg, err := r.readUserConfig()
	if err != nil {
		return err
	}

	r.maybeHintAgentInstall(opts, in)

	runtimeName := agentd.AutomationRuntimeName

	root := r.cwd()
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}

	detachAfter, err := agentd.DetachAfterFor(true, in.DetachSet, in.DetachAfter)
	if err != nil {
		return err
	}

	signalCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	runnerAccount := strings.TrimSpace(in.Account)
	if runnerAccount == "" {
		runnerAccount = strings.TrimSpace(os.Getenv("GITSLICE_RUNNER_ACCOUNT"))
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

	host := r.agentHost(cfg, opts)
	var runnerOnce sync.Once
	var runnerWG sync.WaitGroup
	if runnerAccount != "" {
		origReportOnline := host.ReportOnline
		host.ReportOnline = func(daemonID string) error {
			runnerOnce.Do(func() {
				runnerWG.Add(1)
				go func() {
					defer runnerWG.Done()
					_ = r.runAgentRunnerLoop(signalCtx, opts, cfg, runnerAccount, daemonID, runnerLabels, in.PollInterval, false, "")
				}()
			})
			if origReportOnline != nil {
				return origReportOnline(daemonID)
			}
			return nil
		}
	}

	daemon := agentd.NewDaemon(signalCtx, host)
	daemon.WorkingDir = root
	daemon.Name = in.Name
	daemon.Labels = runnerLabels
	daemon.CheckSlots = agentd.CheckSlotsFor(in.Concurrency)
	daemon.DetachAfter = detachAfter
	daemon.Quiet = opts.Quiet
	runErr := daemon.Run(signalCtx, runtimeName, idleTimeout, true)
	stopSignals()
	runnerWG.Wait()
	return runErr
}

func (r Runner) agentHost(cfg UserConfig, opts commandOptions) agentd.HostCallbacks {
	return agentd.HostCallbacks{
		ServerAddr:          cfg.ServerAddr,
		Token:               cfg.Token,
		Home:                r.Home,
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
		FetchCheckBatch: func(ctx context.Context, rf agentd.BatchReadClient, cache *clientcache.ObjectCache, rootTreeID string, targets []agentd.BatchReadTarget, workers int) error {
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
		CheckTreeWriter: agentd.CheckTreeWriter{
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
				fmt.Fprintf(r.Stdout, "agent daemon %s online\n", daemonID)
			}
			return nil
		},
	}
}

func (r Runner) agentDoctorCommand(opts *commandOptions) *cobra.Command {
	automation := false
	ci := false
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check whether this machine can run an agent daemon",
		Args:  noArgs("gs agent doctor [--automation] [--json]"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return r.runAgentDoctor(cmd.Context(), *opts, true)
		},
	}
	cmd.Flags().BoolVar(&automation, "automation", false, "check an automation agent daemon")
	cmd.Flags().BoolVar(&ci, "ci", false, "deprecated alias for --automation")
	_ = cmd.Flags().MarkHidden("ci")
	return cmd
}

func (r Runner) runAgentDoctor(ctx context.Context, opts commandOptions, ci bool) error {
	checks := r.agentDoctorChecks(ctx, ci)
	if opts.JSONOutput() {
		if err := r.writeJSONOutput(opts, agentd.DoctorOutput{Checks: checks}); err != nil {
			return err
		}
	} else if !opts.Quiet {
		for _, check := range checks {
			fmt.Fprintf(r.stdout(), "%s  %s  %s\n", check.Status, check.Name, check.Detail)
		}
	}
	return agentd.DoctorFailure(checks)
}

func (r Runner) agentDoctorChecks(ctx context.Context, ci bool) []agentd.DoctorCheck {
	cfg, cfgErr := r.readPartialUserConfig()
	return agentd.RunDoctorChecks(ctx, ci, agentd.DoctorConfig{
		Token:         cfg.Token,
		SubjectID:     cfg.SubjectID,
		ConfigPath:    r.userConfigPath(),
		ConfigErr:     cfgErr,
		DescribeToken: describeToken,
	}, agentd.MergeDoctorProbes(r.AgentDoctorProbes))
}

func (r Runner) maybeHintAgentInstall(opts commandOptions, in agentStartOptions) {
	if opts.Quiet || opts.JSONOutput() {
		return
	}
	p := agentd.MergeServiceProbes(r.AgentService)
	if p.OSName != "linux" && p.OSName != "darwin" {
		return
	}
	if agentd.RunningUnderServiceManager(p.Environ()) {
		return
	}
	if agentd.IsServiceInstalled(p, r.homeDir(), in.Name) {
		return
	}
	installOpts := agentd.InstallOptions{
		Name:             in.Name,
		Account:          in.Account,
		Labels:           in.Labels,
		Concurrency:      in.Concurrency,
		ContainerRuntime: in.ContainerRuntime,
	}
	if in.PollIntervalSet {
		installOpts.PollInterval = in.PollInterval
	}
	fmt.Fprintf(r.stderr(), "hint: agent service is not installed on this machine; run %q to configure all container and host runtimes and keep the agent running in the background.\n", agentd.FormatInstallCommand(installOpts))
}

func (r Runner) agentInstallCommand(opts *commandOptions) *cobra.Command {
	in := agentd.InstallOptions{Automation: true}
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install a unified automation & CI agent daemon as a user service",
		Args:  noArgs("gs agent install --concurrency N [--name NAME] [--account ACCOUNT] [--label LABEL]... [--container-runtime auto|docker|podman] [--poll-interval DURATION] [--print]"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !cmd.Flags().Changed("concurrency") {
				return userError(
					"invalid_args",
					"--concurrency is required",
					"Pass --concurrency <N> with a positive integer (for example: gs agent install --concurrency 1 --name <name>).",
				)
			}
			if in.Concurrency < 1 {
				return userError(
					"invalid_args",
					"--concurrency must be a positive integer",
					"Pass --concurrency 1 or higher.",
				)
			}
			return r.runAgentInstall(cmd.Context(), *opts, in)
		},
	}
	cmd.Flags().BoolVar(&in.Automation, "automation", true, "install an automation agent daemon")
	cmd.Flags().BoolVar(&in.CI, "ci", false, "deprecated alias for --automation")
	_ = cmd.Flags().MarkHidden("ci")
	cmd.Flags().StringVar(&in.Name, "name", "", "daemon name (defaults to this machine name)")
	cmd.Flags().StringVar(&in.Account, "account", "", "also poll action.bash runs_on jobs for this account in the same daemon service")
	cmd.Flags().StringArrayVar(&in.Labels, "label", nil, "optional runner label(s) matching action.bash.runs_on (admin-authorized)")
	cmd.Flags().DurationVar(&in.PollInterval, "poll-interval", 0, "optional poll interval for action.bash runs_on jobs when --account is set")
	cmd.Flags().IntVar(&in.Concurrency, "concurrency", 0, "maximum concurrent check runs (required; positive integer)")
	cmd.Flags().StringVar(&in.ContainerRuntime, "container-runtime", "", "container runtime to use: auto, docker, or podman (env GITSLICE_CONTAINER_RUNTIME)")
	cmd.Flags().BoolVar(&in.Print, "print", false, "print the service definition without installing it")
	return cmd
}

func (r Runner) agentUninstallCommand(opts *commandOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall [NAME]",
		Short: "Stop and remove an installed agent daemon",
		Args:  maxArgs(1, "gs agent uninstall [NAME]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			return r.runAgentUninstall(cmd.Context(), *opts, name)
		},
	}
}

func (r Runner) runAgentInstall(ctx context.Context, opts commandOptions, in agentd.InstallOptions) error {
	workingDir, err := filepath.Abs(r.homeDir())
	if err != nil {
		return err
	}
	return agentd.InstallService(ctx, agentd.MergeServiceProbes(r.AgentService), r.homeDir(), workingDir, in, nil, opts.Quiet, r.stdout())
}

func (r Runner) runAgentUninstall(ctx context.Context, opts commandOptions, requestedName string) error {
	return agentd.UninstallService(ctx, agentd.MergeServiceProbes(r.AgentService), r.homeDir(), requestedName, opts.Quiet, r.stdout())
}

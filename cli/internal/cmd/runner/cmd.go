package runner

import (
	"context"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Deps supplies host CLI callbacks and optional test probes for `gs runner`
// commands without importing the root cli package or sibling command packages.
// Every field is optional and falls back to a standalone default when unset.
type Deps struct {
	// DescribeToken describes a saved auth token and its optional expiration
	// for `gs runner doctor`.
	DescribeToken func(token string) (string, time.Time)
	// ReleasePublicKey is the optional compiled-in Ed25519 release signing key
	// for idle runner auto-upgrades.
	ReleasePublicKey string
	// ObjectCache opens or returns the local content-addressed object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)
	// Dial opens a gRPC connection to addr. When nil, falls back to app.DialServer.
	Dial func(ctx context.Context, addr string) (*grpc.ClientConn, error)
	// DialStream opens a keepalive-configured gRPC connection for long-lived
	// runner streams. When nil, falls back to Dial / app.DialServer.
	DialStream func(ctx context.Context, addr string) (*grpc.ClientConn, error)
	// DialLazy opens a lazy gRPC connection for daemon operations.
	DialLazy func(addr string, insecure bool) (*grpc.ClientConn, error)
	// AuthContext attaches bearer token credentials from cfg onto ctx.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// UsesNonLoopbackTLS reports whether addr uses TLS to a non-loopback host.
	UsesNonLoopbackTLS func(addr string) bool
	// InsecureFromContext reports whether ctx carries an explicit --insecure flag.
	InsecureFromContext func(ctx context.Context) bool
	// EnvServerAddr returns any server address override configured via env vars.
	EnvServerAddr func() string
	// CheckTreeWriter overrides confined check tree directory/file writes.
	// When unset, falls back to workspace.EnsureConfinedDir / workspace.WriteConfinedFile.
	CheckTreeWriter runnerd.CheckTreeWriter
	// Insecure mirrors Runner.Insecure for callers that allow plaintext transport.
	Insecure bool

	// DoctorProbes, ServiceProbes, and ContainerInstallProbes are optional host
	// inspection/operation seams (primarily for deterministic unit tests).
	DoctorProbes           *runnerd.DoctorProbes
	ServiceProbes          *runnerd.ServiceProbes
	ContainerInstallProbes *runnerd.ContainerInstallProbes
}

func (d Deps) objectCache(app clibase.App) func() (*clientcache.ObjectCache, error) {
	if d.ObjectCache != nil {
		return d.ObjectCache
	}
	return func() (*clientcache.ObjectCache, error) {
		root := app.Getenv("GS_CLIENT_CACHE_DIR")
		if root == "" {
			root = app.Getenv("GITSLICE_CLIENT_CACHE_DIR")
		}
		if root == "" {
			root = clientcache.DefaultRoot(app.HomeDir(), app.Getenv)
		}
		return clientcache.New(root)
	}
}

func (d Deps) dial(app clibase.App) func(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if d.Dial != nil {
		return d.Dial
	}
	return app.DialServer
}

func (d Deps) dialStream(app clibase.App) func(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if d.DialStream != nil {
		return d.DialStream
	}
	return d.dial(app)
}

func (d Deps) authContext(cfg workspace.UserConfig) func(ctx context.Context) context.Context {
	if d.AuthContext != nil {
		return func(ctx context.Context) context.Context {
			return d.AuthContext(ctx, cfg)
		}
	}
	return func(ctx context.Context) context.Context {
		if token := strings.TrimSpace(cfg.Token); token != "" {
			return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		}
		return ctx
	}
}

func (d Deps) envServerAddr(app clibase.App) func() string {
	if d.EnvServerAddr != nil {
		return d.EnvServerAddr
	}
	return func() string {
		for _, key := range []string{"GS_SERVER_ADDR", "GITSLICE_GRPC_ADDR", "GITSLICE_SERVER_ADDR"} {
			if value := strings.TrimSpace(app.Getenv(key)); value != "" {
				return value
			}
		}
		return ""
	}
}

// MetadataOutput is the structured JSON representation of runner host metadata.
type MetadataOutput struct {
	OS                    string   `json:"os,omitempty"`
	Arch                  string   `json:"arch,omitempty"`
	OSVersion             string   `json:"os_version,omitempty"`
	CPUCores              int32    `json:"cpu_cores,omitempty"`
	CPUModel              string   `json:"cpu_model,omitempty"`
	MemoryBytes           int64    `json:"memory_bytes,omitempty"`
	DiskFreeBytes         int64    `json:"disk_free_bytes,omitempty"`
	ContainerRuntimes     []string `json:"container_runtimes,omitempty"`
	AllowHostExec         bool     `json:"allow_host_exec,omitempty"`
	CheckConcurrency      int32    `json:"check_concurrency,omitempty"`
	Labels                []string `json:"labels,omitempty"`
	Hostname              string   `json:"hostname,omitempty"`
	UptimeSeconds         int64    `json:"uptime_seconds,omitempty"`
	AgentHarnesses        []string `json:"agent_harnesses,omitempty"`
	AgentSandbox          string   `json:"agent_sandbox,omitempty"`
	CheckCacheMaxBytes    *int64   `json:"check_cache_max_bytes,omitempty"`
	CheckCacheUsedBytes   *int64   `json:"check_cache_used_bytes,omitempty"`
	BuilderCacheMaxBytes  *int64   `json:"builder_cache_max_bytes,omitempty"`
	BuilderCacheUsedBytes *int64   `json:"builder_cache_used_bytes,omitempty"`
}

// StatsSummaryOutput is the structured JSON summary of runner check statistics.
type StatsSummaryOutput struct {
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

// DaemonOutput is the structured JSON representation of a runner daemon.
type DaemonOutput struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Runtime     string              `json:"runtime"`
	Version     string              `json:"version,omitempty"`
	Status      string              `json:"status"`
	LastSeenAt  string              `json:"last_seen_at"`
	DisplayName string              `json:"display_name,omitempty"`
	Account     string              `json:"account,omitempty"`
	Mine        bool                `json:"mine"`
	CIAccounts  []string            `json:"ci_accounts,omitempty"`
	CISlices    []string            `json:"ci_slices,omitempty"`
	Manageable  bool                `json:"manageable"`
	ExposedTo   []string            `json:"exposed_to,omitempty"`
	Labels      []string            `json:"labels,omitempty"`
	Groups      []string            `json:"groups,omitempty"`
	Metadata    *MetadataOutput     `json:"metadata,omitempty"`
	Stats24H    *StatsSummaryOutput `json:"stats_24h,omitempty"`
	specSummary string              `json:"-"`
}

func (d DaemonOutput) shownName() string { return clibase.FirstNonEmpty(d.DisplayName, d.Name) }

// StatusOutput is the structured JSON output of `gs runner status`.
type StatusOutput struct {
	Daemons []DaemonOutput `json:"daemons"`
}

// ServerHTTPBaseURL resolves a Gitslice gRPC/HTTP server address into its
// canonical HTTP(S) base URL without a trailing slash.
func ServerHTTPBaseURL(serverAddr string, allowInsecure bool) string {
	return runnerd.ServerHTTPBaseURL(serverAddr, allowInsecure)
}

func metadataToOutput(m *corev1.RunnerMetadata) *MetadataOutput {
	if m == nil {
		return nil
	}
	return &MetadataOutput{
		OS:                    m.GetOs(),
		Arch:                  m.GetArch(),
		OSVersion:             m.GetOsVersion(),
		CPUCores:              m.GetCpuCores(),
		CPUModel:              m.GetCpuModel(),
		MemoryBytes:           m.GetMemoryBytes(),
		DiskFreeBytes:         m.GetDiskFreeBytes(),
		ContainerRuntimes:     append([]string(nil), m.GetContainerRuntimes()...),
		AllowHostExec:         m.GetAllowHostExec(),
		CheckConcurrency:      m.GetConcurrency(),
		Labels:                append([]string(nil), m.GetLabels()...),
		Hostname:              m.GetHostname(),
		UptimeSeconds:         m.GetUptimeSeconds(),
		AgentHarnesses:        append([]string(nil), m.GetAgentHarnesses()...),
		AgentSandbox:          m.GetAgentSandbox(),
		CheckCacheMaxBytes:    cloneOptionalInt64(m.CheckCacheMaxBytes),
		CheckCacheUsedBytes:   cloneOptionalInt64(m.CheckCacheUsedBytes),
		BuilderCacheMaxBytes:  cloneOptionalInt64(m.BuilderCacheMaxBytes),
		BuilderCacheUsedBytes: cloneOptionalInt64(m.BuilderCacheUsedBytes),
	}
}

func cloneOptionalInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func statsSummaryToOutput(s *corev1.RunnerStatsSummary) *StatsSummaryOutput {
	if s == nil {
		return nil
	}
	return &StatsSummaryOutput{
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

func daemonToOutput(daemon *corev1.Runner) DaemonOutput {
	out := DaemonOutput{
		ID:          daemon.GetId(),
		Name:        daemon.GetName(),
		DisplayName: daemon.GetDisplayName(),
		Account:     daemon.GetAccount(),
		Runtime:     daemon.GetRuntime(),
		Version:     daemon.GetVersion(),
		Status:      daemon.GetStatus(),
		LastSeenAt:  daemon.GetLastSeenAt(),
		Mine:        daemon.GetMine(),
		CIAccounts:  append([]string(nil), daemon.GetPoolAccounts()...),
		Manageable:  daemon.GetManageable(),
		Labels:      append([]string(nil), daemon.GetLabels()...),
		Groups:      append([]string(nil), daemon.GetGroups()...),
		Metadata:    metadataToOutput(daemon.GetMetadata()),
		Stats24H:    statsSummaryToOutput(daemon.GetStats_24H()),
		specSummary: runnerd.FormatRunnerSpec(daemon.GetMetadata()),
	}
	for _, ref := range daemon.GetExposedTo() {
		out.ExposedTo = append(out.ExposedTo, clibase.SliceRefLabel(ref))
	}
	for _, ref := range daemon.GetPoolSlices() {
		out.CISlices = append(out.CISlices, clibase.SliceRefLabel(ref))
	}
	return out
}

// NewCommand builds the `gs runner` command tree.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	runnerCmd := &cobra.Command{
		Use:   "runner",
		Short: "Run, install, and manage local CI & automation runners",
		Long: `Run, install, and manage CI and automation runners for an account.

Primary label-first flow:
  gs runner start --account <account> --label <label>
  gs runner install --account <account> --label <label>

Within the same account, runners match runs_on labels directly without calling
gs runner expose. Use gs runner label to update trusted labels without restart,
and reserve gs runner expose for cross-account sharing only.`,
		RunE: clibase.RequireSubcommand("runner"),
	}
	clibase.MarkSchemaGroup(runnerCmd)

	runnerCmd.AddCommand(
		newStartCommand(app, opts, deps),
		newStatusCommand(app, opts),
		newStatsCommand(app, opts),
		newStopCommand(app, opts, deps),
		newRestartCommand(app, opts, deps),
		newRenameCommand(app, opts),
		newLabelCommand(app, opts),
		newExposeCommand(app, opts),
		newUnexposeCommand(app, opts),
		newDoctorCommand(app, opts, deps),
		newInstallCommand(app, opts, deps),
		newUninstallCommand(app, opts, deps),
	)
	return runnerCmd
}

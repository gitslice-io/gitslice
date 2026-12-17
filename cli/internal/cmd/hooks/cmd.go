package hooks

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	hookcontract "gitslice.io/gitslice/contracts/hooks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Deps supplies host CLI callbacks that the hooks command domain needs
// without importing the root cli package or sibling command packages.
type Deps struct {
	// ObjectCache opens this machine's shared client object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)
	// AuthContext attaches bearer credentials from cfg onto ctx.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// LoadBaseSnapshot loads the workspace's landed base snapshot (checking lazy
	// workspace manifests before falling back to .gs/base_snapshot.json). When
	// nil, defaults to workspace.ReadBaseSnapshot(root).
	LoadBaseSnapshot func(ws workspace.Config) (workspace.BaseSnapshot, error)
	// RemoteFileBytes optionally overrides reading a base snapshot file from
	// cache or the repository service. When nil, a built-in cache+RPC reader is used.
	RemoteFileBytes func(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, commitID string, file workspace.BaseSnapshotFile, exists bool) ([]byte, bool, error)
	// ChangedPaths scans the workspace and returns sorted slice paths of current
	// uncommitted changes (used by `gs hooks run`).
	ChangedPaths func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, base workspace.BaseSnapshot) ([]string, error)
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	return ctx
}

func (d Deps) objectCache() (*clientcache.ObjectCache, error) {
	if d.ObjectCache == nil {
		return nil, clibase.UserError("cache_unavailable", "object cache is not configured", "")
	}
	return d.ObjectCache()
}

// StatusOutput is the structured JSON output for `gs hooks`, `gs hooks status`,
// and `gs hooks trust`.
type StatusOutput struct {
	Workspace string            `json:"workspace,omitempty"`
	Slice     string            `json:"slice,omitempty"`
	Configs   []ConfigStatusOut `json:"configs"`
}

// ConfigStatusOut describes one discovered .gitslice/hooks.yaml file in the
// workspace base snapshot.
type ConfigStatusOut struct {
	Path       string   `json:"path"`
	Dir        string   `json:"dir"`
	Hash       string   `json:"hash"`
	Trusted    bool     `json:"trusted"`
	TrustScope string   `json:"trust_scope,omitempty"`
	Hooks      []string `json:"hooks,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// UntrustOutput is the structured JSON output for `gs hooks untrust`.
type UntrustOutput struct {
	Workspace string `json:"workspace,omitempty"`
	Slice     string `json:"slice,omitempty"`
	Trusted   bool   `json:"trusted"`
}

// ManualRunOutput is the structured JSON output for `gs hooks run`.
type ManualRunOutput struct {
	Event string `json:"event"`
	Ran   int    `json:"ran"`
}

// NewCommand constructs the `gs hooks` command and its subcommands
// (status, trust, untrust, run).
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	hooksCmd := &cobra.Command{
		Use:   "hooks",
		Short: "Inspect, trust, or run local workspace hooks (.gitslice/config.yaml)",
		Long: "Manage local workspace hooks defined in .gitslice/config.yaml (or legacy .gitslice/hooks.yaml).\n\n" +
			"Hooks are always read from the workspace's landed base snapshot (never unreviewed\n" +
			"local edits) and must be explicitly trusted per workspace with 'gs hooks trust'\n" +
			"(or per slice on this machine with 'gs hooks trust --slice <account/slice>')\n" +
			"before 'gs push' / 'gs create' / 'gs modify' will run them. Trust is pinned to\n" +
			"the SHA-256 hash of each hook config file and re-prompts whenever the config\n" +
			"changes. Pass --no-verify to bypass hooks for a single command.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunStatus(app, deps, cmd.Context(), *opts)
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "List hook configs in the workspace base and their trust status",
		Args:  clibase.NoArgs("gs hooks status [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunStatus(app, deps, cmd.Context(), *opts)
		},
	}

	trustSlice := ""
	trustCmd := &cobra.Command{
		Use:   "trust",
		Short: "Trust the current base hook config file(s) for this workspace or slice",
		Args:  clibase.NoArgs("gs hooks trust [--slice <account/slice>] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunTrustWithSlice(app, deps, cmd.Context(), *opts, trustSlice)
		},
	}
	trustCmd.Flags().StringVar(&trustSlice, "slice", "", "trust landed hook config hashes for all workspaces of account/slice on this machine")

	untrustSlice := ""
	untrustCmd := &cobra.Command{
		Use:   "untrust",
		Short: "Revoke local hook trust for this workspace or slice",
		Args:  clibase.NoArgs("gs hooks untrust [--slice <account/slice>] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunUntrustWithSlice(app, *opts, untrustSlice)
		},
	}
	untrustCmd.Flags().StringVar(&untrustSlice, "slice", "", "revoke slice-level hook trust for account/slice")

	runMsg := ""
	runCmd := &cobra.Command{
		Use:   "run [pre-create|pre-modify|commit-msg]",
		Short: "Run trusted matching hooks against current workspace changes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			evName := string(hookcontract.EventPreCreate)
			if len(args) == 1 {
				evName = args[0]
			}
			ev, ok := hookcontract.ParseEvent(evName)
			if !ok {
				return clibase.UserError("invalid_args", fmt.Sprintf("unknown hook event %q", evName), "Use pre-create, pre-modify, or commit-msg.")
			}
			return RunManual(app, deps, cmd.Context(), *opts, ev, runMsg)
		},
	}
	runCmd.Flags().StringVarP(&runMsg, "message", "m", "", "changeset message to pass as GS_MESSAGE (for commit-msg hooks)")

	hooksCmd.AddCommand(statusCmd, trustCmd, untrustCmd, runCmd)
	return hooksCmd
}

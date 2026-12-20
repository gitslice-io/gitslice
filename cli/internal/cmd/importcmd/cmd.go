package importcmd

import (
	"context"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// Deps supplies host CLI callbacks that `gs import` and `gs migrate` need
// without importing the root cli package.
type Deps struct {
	// DialStream dials the server with long-lived streaming keepalive parameters.
	// When nil, falls back to app.DialServer.
	DialStream func(ctx context.Context, addr string) (*grpc.ClientConn, error)

	// AuthContext attaches bearer token credentials from cfg onto ctx.
	// When nil, returns ctx unchanged.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context

	// ResolveSliceRefInput resolves an explicit account/slice / legacy account:slice or
	// bare slice slug against the signed-in account. When nil, falls back to
	// parsing qualified refs and querying AuthService for bare slice slugs.
	ResolveSliceRefInput func(ctx context.Context, cfg workspace.UserConfig, conn *grpc.ClientConn, value string) (*corev1.SliceRef, error)
}

func (d Deps) dialStream(app clibase.App, ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if d.DialStream != nil {
		return d.DialStream(ctx, addr)
	}
	return app.DialServer(ctx, addr)
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	return ctx
}

func (d Deps) resolveSliceRefInput(ctx context.Context, cfg workspace.UserConfig, conn *grpc.ClientConn, value string) (*corev1.SliceRef, error) {
	if d.ResolveSliceRefInput != nil {
		return d.ResolveSliceRefInput(ctx, cfg, conn, value)
	}
	value = strings.TrimSpace(value)
	if strings.ContainsAny(value, ":/") {
		return clibase.ParseSliceRef(value)
	}
	slug, err := clibase.NormalizeSlug(value, "slice")
	if err != nil {
		return nil, err
	}
	account, err := defaultSliceAccount(ctx, cfg, conn)
	if err != nil {
		if clibase.IsUserErrorCode(err, "account_required") {
			return nil, clibase.UserError("account_required", "account is required for bare slice ref "+slug, "Use account/slice or run gs auth status to check the signed-in account.")
		}
		return nil, err
	}
	return &corev1.SliceRef{Account: account, Slice: slug}, nil
}

func defaultSliceAccount(ctx context.Context, cfg workspace.UserConfig, conn *grpc.ClientConn) (string, error) {
	if conn == nil {
		return "", clibase.UserError("account_required", "account is required", "Run gs slice list <account>.")
	}
	status, err := corev1.NewAuthServiceClient(conn).GetAuthStatus(ctx, &corev1.GetAuthStatusRequest{})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(cfg.ActiveAccount) != "" && clibase.ContainsFold(status.Accounts, cfg.ActiveAccount) {
		return strings.TrimSpace(cfg.ActiveAccount), nil
	}
	if len(status.Accounts) == 0 || status.NeedsUsername {
		return "", clibase.UserError("account_required", "account is required", "Run gs slice list <account>.")
	}
	return status.Accounts[0], nil
}

// NewImportCommand builds `gs import`, the Git history importer.
func NewImportCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	importMountPath := ""
	importSlice := ""
	importMode := "shallow"
	importDeep := false
	importMaxCommits := 0
	importResume := true
	importRetries := defaultImportRetries
	importLocal := false
	importBatchSize := defaultLocalImportBatchSize
	importDryRun := false
	importForce := false
	importCacheDir := ""
	importNoCache := false
	importFollow := false
	importCmd := &cobra.Command{
		Use:   "import <source>",
		Short: "Import a Git repository under a mounted path",
		Args:  clibase.ExactArgs(1, "gs import <source> --mount //acme/payment/vendor/repo [--slice payment|acme/payment] [--mode shallow|deep] [--local] [--dry-run] [--follow]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := importMode
			if importDeep {
				mode = "deep"
			}
			runOpts := importRunOptions{
				Source:     args[0],
				MountPath:  importMountPath,
				SliceRef:   importSlice,
				Mode:       mode,
				MaxCommits: importMaxCommits,
				Resume:     importResume,
				Retries:    importRetries,
				Local:      importLocal,
				BatchSize:  importBatchSize,
				DryRun:     importDryRun,
				Force:      importForce,
				CacheDir:   importCacheDir,
				NoCache:    importNoCache,
				Follow:     importFollow,
			}
			if importLocal {
				return runLocalGitImport(app, deps, cmd.Context(), *opts, runOpts)
			}
			return runImportGitRepository(app, deps, cmd.Context(), *opts, runOpts)
		},
	}
	importCmd.Flags().StringVar(&importMountPath, "mount", importMountPath, "absolute Gitslice path where the repository should be mounted")
	importCmd.Flags().StringVar(&importSlice, "slice", importSlice, "authoring slice; defaults to the mount path's account home slice (e.g. //nic/... -> nic/home)")
	importCmd.Flags().StringVar(&importMode, "mode", importMode, "import mode: shallow or deep")
	importCmd.Flags().BoolVar(&importDeep, "deep", importDeep, "import every reachable Git commit")
	importCmd.Flags().IntVar(&importMaxCommits, "max-commits", importMaxCommits, "maximum recent commits to import in deep mode")
	importCmd.Flags().BoolVar(&importResume, "resume", importResume, "resume previously completed commits for the same import")
	importCmd.Flags().IntVar(&importRetries, "retries", importRetries, "when the connection drops, reconnect and resume up to this many times in a row without progress (0 = never)")
	importCmd.Flags().BoolVar(&importLocal, "local", importLocal, "clone/read the repository locally, upload blobs in batches, and publish commits in batches")
	importCmd.Flags().IntVar(&importBatchSize, "batch-size", importBatchSize, "commits per server publish batch with --local (max 1000)")
	importCmd.Flags().BoolVar(&importDryRun, "dry-run", importDryRun, "preview pending commits without publishing blobs or commits")
	importCmd.Flags().BoolVar(&importForce, "force", importForce, "allow fresh import onto an occupied mount or mismatched prior import")
	importCmd.Flags().StringVar(&importCacheDir, "cache-dir", importCacheDir, "directory for cached bare Git clones in --local mode (default ~/.cache/gitslice/imports)")
	importCmd.Flags().BoolVar(&importNoCache, "no-cache", importNoCache, "disable bare Git clone caching in --local mode")
	importCmd.Flags().BoolVar(&importFollow, "follow", importFollow, "configure a follow Git mirror on the target slice after import completes")

	syncSource := ""
	syncMode := ""
	syncMaxCommits := 0
	syncResume := true
	syncRetries := defaultImportRetries
	syncLocal := true
	syncBatchSize := defaultLocalImportBatchSize
	syncDryRun := false
	syncForce := false
	syncCacheDir := ""
	syncNoCache := false
	syncFollow := false
	syncCmd := &cobra.Command{
		Use:   "sync <slice|mount>",
		Short: "Incrementally sync an existing Git import without re-specifying source or mount",
		Args:  clibase.ExactArgs(1, "gs import sync <slice|mount> [--dry-run] [--source <url>] [--follow] [--cache-dir <dir>] [--no-cache]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			syncOpts := importRunOptions{
				Source:     syncSource,
				Mode:       syncMode,
				MaxCommits: syncMaxCommits,
				Resume:     syncResume,
				Retries:    syncRetries,
				Local:      syncLocal,
				BatchSize:  syncBatchSize,
				DryRun:     syncDryRun,
				Force:      syncForce,
				CacheDir:   syncCacheDir,
				NoCache:    syncNoCache,
				Follow:     syncFollow,
			}
			return runImportSync(app, deps, cmd.Context(), *opts, args[0], syncOpts, cmd.Flags().Changed("mode"))
		},
	}
	syncCmd.Flags().StringVar(&syncSource, "source", syncSource, "override the recorded Git source repository URL")
	syncCmd.Flags().StringVar(&syncMode, "mode", syncMode, "override the recorded import mode: shallow or deep")
	syncCmd.Flags().IntVar(&syncMaxCommits, "max-commits", syncMaxCommits, "maximum recent commits to import in deep mode")
	syncCmd.Flags().BoolVar(&syncResume, "resume", syncResume, "resume from previously imported commits")
	syncCmd.Flags().IntVar(&syncRetries, "retries", syncRetries, "reconnect and retry up to this many times without progress (0 = never)")
	syncCmd.Flags().BoolVar(&syncLocal, "local", syncLocal, "sync locally using cached bare clones and batched uploads")
	syncCmd.Flags().IntVar(&syncBatchSize, "batch-size", syncBatchSize, "commits per server publish batch with --local (max 1000)")
	syncCmd.Flags().BoolVar(&syncDryRun, "dry-run", syncDryRun, "preview pending commits without publishing blobs or commits")
	syncCmd.Flags().BoolVar(&syncForce, "force", syncForce, "allow fresh import even if resume misses prior commits")
	syncCmd.Flags().StringVar(&syncCacheDir, "cache-dir", syncCacheDir, "directory for cached bare Git clones (default ~/.cache/gitslice/imports)")
	syncCmd.Flags().BoolVar(&syncNoCache, "no-cache", syncNoCache, "disable bare Git clone caching")
	syncCmd.Flags().BoolVar(&syncFollow, "follow", syncFollow, "configure a follow Git mirror on the target slice after sync completes")
	importCmd.AddCommand(syncCmd)

	return importCmd
}

// NewMigrateCommand builds `gs migrate` and its subcommands.
func NewMigrateCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Migrate an existing repository to Gitslice with zero lock-in",
		RunE:  clibase.RequireSubcommand("migrate"),
	}
	var m migrateGitHubOptions
	ghCmd := &cobra.Command{
		Use:   "github <owner/repo|https-url>",
		Short: "Import a GitHub repo, enable draft mirroring, and generate GitHub Actions CI gating config",
		Long: "Zero-risk migration wizard for GitHub repositories:\n" +
			"  1. Imports the GitHub repository into a Gitslice folder (--deep by default).\n" +
			"  2. Creates a dedicated slice over that folder.\n" +
			"  3. Stores your GitHub PAT as a slice secret (when --token-env or --token-file is given).\n" +
			"  4. Configures continuous Git mirroring back to GitHub (with --mirror-changesets enabled).\n" +
			"  5. Prints the exact 2-line GitHub Actions branch rule and .gitslice/config.yaml snippet\n" +
			"     to keep your existing GitHub Actions gating gs land / gs submit.\n\n" +
			"Everything is reversible with `gs slice mirror rm <account>/<slice>`.",
		Args: clibase.ExactArgs(1, "gs migrate github <owner/repo|https://github.com/owner/repo>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMigrateGitHub(app, deps, cmd.Context(), *opts, args[0], m)
		},
	}
	ghCmd.Flags().StringVar(&m.account, "account", "", "target Gitslice account (defaults to your active account)")
	ghCmd.Flags().StringVar(&m.slice, "slice", "", "slice slug to create (defaults to the GitHub repository name)")
	ghCmd.Flags().StringVar(&m.mountPath, "path", "", "mount path in Gitslice (defaults to //<account>/<slice>)")
	ghCmd.Flags().StringVar(&m.branch, "branch", "main", "GitHub default branch to mirror")
	ghCmd.Flags().StringVar(&m.visibility, "visibility", "private", "slice visibility: private or public")
	ghCmd.Flags().StringVar(&m.tokenSecret, "token-secret", "GITHUB_MIRROR_TOKEN", "slice secret name for the GitHub fine-grained PAT")
	ghCmd.Flags().StringVar(&m.tokenEnv, "token-env", "", "read the GitHub PAT value from this environment variable and store it in --token-secret")
	ghCmd.Flags().StringVar(&m.tokenFile, "token-file", "", "read the GitHub PAT value from this file and store it in --token-secret")
	ghCmd.Flags().BoolVar(&m.mirrorChangesets, "mirror-changesets", true, "mirror open draft changesets to temporary branches for GitHub Actions CI")
	ghCmd.Flags().StringVar(&m.changesetRefPrefix, "changeset-ref-prefix", defaultChangesetRefPrefix, "branch prefix for mirrored draft changesets")
	ghCmd.Flags().StringVar(&m.checkName, "check-name", "github-ci", "Gitslice check name reported by the github-actions-ci automation")
	ghCmd.Flags().StringVar(&m.ghChecks, "gh-checks", "", "optional comma-separated GitHub Actions job/check names to require (empty requires all)")
	ghCmd.Flags().StringVar(&m.templateRef, "template-ref", defaultGitHubActionsTemplateRef, "reusable github-actions-ci template reference")
	ghCmd.Flags().BoolVar(&m.skipImport, "skip-import", false, "skip gs import (use when the repository is already imported)")
	ghCmd.Flags().BoolVar(&m.shallow, "shallow", false, "import only the latest snapshot instead of full Git history")
	ghCmd.Flags().BoolVar(&m.dryRun, "dry-run", false, "print planned migration steps and config snippets without making changes")
	cmd.AddCommand(ghCmd)
	return cmd
}

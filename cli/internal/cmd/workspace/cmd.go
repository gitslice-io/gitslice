package workspace

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/worktree"
)

// NewCommands builds gs init, gs workspace, and gs sync.
func NewCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	initLazy, initEager, initPreserveRoot, initReadOnly, initBackend := false, false, false, false, "auto"
	initChangeset := ""
	initAt := ""
	initWarmCache := false
	initTrustHooks := false
	var initPrefetch, initRedirects []string
	initCmd := &cobra.Command{
		Use:   "init <slice|account/slice> [dir]",
		Short: "Create a workspace for a slice (auto-sizes eager checkout vs --lazy mount)",
		Long: `Create a workspace for one slice.

By default, gs init checks the slice's size and automatically chooses a fast
eager checkout for normal slices or a unified --lazy mount for large slices
(50,000+ files or 1 GiB+). Pass --eager to force a full checkout or --lazy to
force a lazy mount.

Single-path slices (for example //acme/app) check out flat at the workspace root
by default so files appear directly at ./README.md. Pass --preserve-root to nest
files under ./<account>/<folder> (the default for multi-path slices).

With --changeset <id-or-handle>, gs init materializes an open changeset directly
into the new workspace at its base commit with its effective edits applied and
sets it as the active changeset (inferring the slice when omitted).

With --warm-cache, gs init automatically hydrates warm build-cache mounts
declared in .gitslice/config.yaml (or legacy .gitslice/cache.yaml) after
workspace creation (best-effort on cache miss).

With --trust-hooks, gs init immediately trusts any landed base hooks in
.gitslice/config.yaml (or legacy .gitslice/hooks.yaml) so local pre-push hooks
(such as formatters) run automatically.

With --lazy, gs init mounts the slice at dir (default: the current, empty
directory) as a unified lazy workspace (Linux FUSE; macOS kext-less local NFSv3
by default, or macFUSE with --backend fuse). Directories and file contents load
on demand and share the local cache across every workspace on this machine. Your
edits stay in the workspace's local layer until you run gs push. After a reboot
or gs unmount, gs mount <dir> brings the workspace back with its edits.
--prefetch <glob> (relative to the mount, repeatable) fetches matching files in
the background; --redirect <path> (relative to the mount, repeatable) redirects
heavy build-output directories onto native local disk; --read-only refuses
writes.`,
		Args: clibase.MaxArgs(2, "gs init <slice|account/slice> [dir] [--at <commit>] [--eager|--lazy] [--preserve-root] [--changeset <id-or-handle>] [--warm-cache] [--trust-hooks]  |  gs init --changeset <id-or-handle> [dir]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			sliceArg, dirArg, err := ParseInitPositionalArgs(args, initChangeset)
			if err != nil {
				return err
			}
			if initAt != "" && initChangeset != "" {
				return clibase.UserError("invalid_args", "cannot combine --at and --changeset", "Use --at <commit> to pin a workspace to a specific commit, or --changeset <id> to materialize an open changeset at its base commit.")
			}
			if initLazy && initEager {
				return clibase.UserError("invalid_args", "cannot combine --lazy and --eager", "Pass either --lazy or --eager (or omit both for auto-sizing).")
			}
			if initLazy && initAt != "" {
				return clibase.UserError("invalid_args", "cannot combine --lazy and --at", "Use an eager checkout (omit --lazy) to pin a workspace to a specific commit with --at.")
			}
			useLazy := initLazy
			if !initLazy {
				if initReadOnly || len(initPrefetch) > 0 || len(initRedirects) > 0 || cmd.Flags().Changed("backend") {
					return clibase.UserError("invalid_args", "--read-only, --prefetch, --redirect, and --backend apply to lazy workspaces only", "Add --lazy.")
				}
				if !initEager && !initPreserveRoot && initAt == "" && deps.RunInitLazyWithChangeset != nil {
					if autoLazy, estFiles, estBytes := shouldAutoSelectLazy(cmd.Context(), app, deps, sliceArg, initChangeset); autoLazy {
						useLazy = true
						if !opts.Quiet && !opts.JSONOutput() {
							fmt.Fprintf(app.Stderr(), "auto-selecting --lazy mount for large slice (%d files, %s); pass --eager to force a full checkout\n",
								estFiles, formatAutoLazyBytes(estBytes))
						}
					}
				}
			}
			if !useLazy {
				initOpts := InitOptions{
					ChangesetSelector: initChangeset,
					CommitID:          initAt,
					WarmCache:         initWarmCache,
					TrustHooks:        initTrustHooks,
					PreserveRoot:      initPreserveRoot,
				}
				if dirArg != "" {
					into, err := PrepareInitDir(app.Cwd(), dirArg)
					if err != nil {
						return err
					}
					subApp, subDeps, err := deps.withDir(app, into)
					if err != nil {
						return err
					}
					return RunInitWithOptions(subApp, subDeps, cmd.Context(), *opts, sliceArg, initOpts)
				}
				return RunInitWithOptions(app, deps, cmd.Context(), *opts, sliceArg, initOpts)
			}
			if initReadOnly && initWarmCache {
				return clibase.UserError("invalid_args", "--warm-cache cannot be combined with --read-only", "Omit --read-only to hydrate warm build-cache mounts.")
			}
			if deps.RunInitLazyWithChangeset == nil {
				return fmt.Errorf("lazy workspace init handler is not configured")
			}
			var readOnlySetting *bool
			if cmd.Flags().Changed("read-only") {
				readOnlySetting = &initReadOnly
			}
			var backendSetting *string
			if cmd.Flags().Changed("backend") {
				backendSetting = &initBackend
			}
			if err := deps.RunInitLazyWithChangeset(cmd.Context(), *opts, sliceArg, dirArg, readOnlySetting, initPrefetch, initRedirects, backendSetting, initChangeset); err != nil {
				return err
			}
			targetDir := app.Cwd()
			if dirArg != "" {
				targetDir = dirArg
				if !filepath.IsAbs(targetDir) {
					targetDir = filepath.Join(app.Cwd(), targetDir)
				}
				targetDir = filepath.Clean(targetDir)
			}
			if initWarmCache {
				if subApp, subDeps, werr := deps.withDir(app, targetDir); werr == nil {
					HydrateWarmCacheBestEffort(subApp, subDeps, cmd.Context(), *opts)
				}
			}
			if initTrustHooks && deps.TrustWorkspaceHooks != nil {
				trusted, terr := deps.TrustWorkspaceHooks(cmd.Context(), targetDir)
				if terr != nil {
					return terr
				}
				if !opts.Quiet && !opts.JSONOutput() {
					for _, p := range trusted {
						fmt.Fprintf(app.Stdout(), "trusted workspace hooks: %s\n", p)
					}
				}
			}
			return nil
		},
	}
	initCmd.Flags().StringVar(&initAt, "at", "", "pin the initial workspace checkout to this exact commit ID instead of the slice head")
	initCmd.Flags().StringVar(&initChangeset, "changeset", "", "materialize an open changeset (id or handle) into the new workspace")
	initCmd.Flags().BoolVar(&initWarmCache, "warm-cache", false, "automatically hydrate warm build-cache mounts declared in .gitslice/config.yaml (or .gitslice/cache.yaml) after init (best-effort on cache miss)")
	initCmd.Flags().BoolVar(&initTrustHooks, "trust-hooks", false, "immediately trust landed base hooks in .gitslice/config.yaml (or .gitslice/hooks.yaml) in the new workspace")
	initCmd.Flags().BoolVar(&initLazy, "lazy", false, "mount the slice as a unified lazy workspace (FUSE or local NFSv3) instead of checking it out")
	initCmd.Flags().BoolVar(&initEager, "eager", false, "force a full eager checkout even for large slices")
	initCmd.Flags().BoolVar(&initPreserveRoot, "preserve-root", false, "nest single-path slice files under ./<account>/<folder> instead of flat at workspace root")
	initCmd.Flags().BoolVar(&initReadOnly, "read-only", false, "with --lazy, refuse writes")
	initCmd.Flags().StringArrayVar(&initPrefetch, "prefetch", nil, "with --lazy, fetch files matching this glob (relative to the mount, such as '**/*.go') in the background; repeatable")
	initCmd.Flags().StringArrayVar(&initRedirects, "redirect", nil, "with --lazy, redirect a mount-relative build-output path (such as 'target') onto native local disk; repeatable")
	initCmd.Flags().StringVar(&initBackend, "backend", "auto", "with --lazy, mount backend: auto, fuse, or nfs (macOS auto defaults to local NFSv3; Linux auto uses FUSE)")

	workspaceCmd := &cobra.Command{
		Use:     "workspace",
		Aliases: []string{"ws"},
		Short:   "Manage the current single-slice workspace",
		RunE:    clibase.RequireSubcommand("workspace"),
	}
	clibase.MarkSchemaGroup(workspaceCmd)
	workspaceInitConvID := ""
	workspaceInitPreserveRoot := false
	workspaceInitCmd := &cobra.Command{
		Use:    "init <slice|account/slice>",
		Short:  "Bind the current directory to a slice",
		Hidden: true,
		Args:   clibase.ExactArgs(1, "gs workspace init <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunInitWithOptions(app, deps, cmd.Context(), *opts, args[0], InitOptions{
				AgentConversationID: workspaceInitConvID,
				PreserveRoot:        workspaceInitPreserveRoot,
			})
		},
	}
	workspaceInitCmd.Flags().BoolVar(&workspaceInitPreserveRoot, "preserve-root", false, "nest single-path slice files under ./<account>/<folder> instead of flat at workspace root")
	workspaceInitCmd.Flags().StringVar(&workspaceInitConvID, "agent-conversation", "", "link changesets in this workspace to an agent conversation id")
	_ = workspaceInitCmd.Flags().MarkHidden("agent-conversation")
	workspaceHydrateCmd := &cobra.Command{
		Use:   "hydrate <path> [path...]",
		Short: "Hydrate workspace files through the client object cache",
		Args:  clibase.MinArgs(1, "gs workspace hydrate <path> [path...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunHydrate(app, deps, cmd.Context(), *opts, args)
		},
	}
	workspaceSyncMerge := DefaultSyncMergeStrategy
	workspaceSyncNoRegen := false
	workspaceSyncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync the workspace to the latest remote base",
		Args:  clibase.NoArgs("gs workspace sync"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunSyncWithOptions(app, deps, cmd.Context(), *opts, SyncOptions{
				MergeStrategy: workspaceSyncMerge,
				NoRegenerate:  workspaceSyncNoRegen,
			})
		},
	}
	workspaceSyncCmd.Flags().StringVar(&workspaceSyncMerge, "merge", DefaultSyncMergeStrategy, "merge strategy for same-path changes: line, manual, ours, or theirs")
	workspaceSyncCmd.Flags().BoolVar(&workspaceSyncNoRegen, "no-regenerate", false, "skip running merge: regenerate commands from .gitslice/config.yaml (or .gitslice/merge.yaml)")
	workspaceDeleteForce := false
	workspaceDeleteCmd := &cobra.Command{
		Use:     "delete [dir]",
		Aliases: []string{"rm", "remove"},
		Short:   "Delete a workspace from this machine: unmount a lazy one, or remove a checkout",
		Long: `Delete a workspace from this machine (default: the one at the current
directory). A lazy workspace is unmounted, its local state (local edits)
deleted, and its mount directory removed if it is empty. A checkout's directory
is removed, with everything in it.

It refuses while the workspace has local edits that no changeset holds, and
names them: run gs push to keep them, or pass --force to discard them.
Changesets already created or landed are on the server and are not touched.
Pass the workspace's own directory, not a folder inside it.`,
		Args: clibase.MaxArgs(1, "gs workspace delete [dir] [--force]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := ""
			if len(args) > 0 {
				dir = args[0]
			}
			return RunDelete(app, deps, cmd.Context(), *opts, dir, workspaceDeleteForce)
		},
	}
	workspaceDeleteCmd.Flags().BoolVar(&workspaceDeleteForce, "force", false, "delete even when there are local edits no changeset holds, discarding them")

	var agentSetupHarnesses []string
	agentSetupConfig := ""
	agentSetupDryRun := false
	agentSetupConvHooks := false
	workspaceAgentSetupCmd := &cobra.Command{
		Use:   "agent-setup",
		Short: "Project .gitslice/config.yaml agent section (or .gitslice/agent.yaml) into local coding agent harness settings and skill links",
		Long: `Project a slice's agent configuration from .gitslice/config.yaml (or legacy
.gitslice/agent.yaml) into local coding agent harness files while preserving
existing user settings.

For Claude Code (--harness claude, the default unless harnesses is set in
the agent config), merges ignore globs into .claude/settings.json
permissions.deny and sets MCP hints without overwriting existing keys.

With --conversation-hooks, also projects lightweight cursor-tracking hooks
(gs workspace agent-hook) for Claude Code, Codex CLI, and Cursor so attached
patchset conversations stay strictly scoped to the active changeset.

For configured skills, creates relative symlinks into each selected harness's
skill directory:
  claude   -> .claude/skills/<name>/SKILL.md
  codex    -> .agents/skills/<name>/SKILL.md and .codex/skills/<name>/SKILL.md
  agy      -> .agent/skills/<name>/SKILL.md
  opencode -> .opencode/skills/<name>/SKILL.md
  pi       -> .pi/skills/<name>/SKILL.md`,
		Args: clibase.NoArgs("gs workspace agent-setup [--harness claude|codex|agy|opencode|pi|all] [--config <path>] [--conversation-hooks] [--dry-run] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAgentSetup(app, deps, *opts, worktree.AgentSetupParams{
				ConfigPath:        agentSetupConfig,
				Harnesses:         agentSetupHarnesses,
				DryRun:            agentSetupDryRun,
				ConversationHooks: agentSetupConvHooks,
			})
		},
	}
	workspaceAgentSetupCmd.Flags().StringArrayVar(&agentSetupHarnesses, "harness", nil, "target harness(es): claude, codex, agy, opencode, pi, or all (repeatable or comma-separated)")
	workspaceAgentSetupCmd.Flags().StringVar(&agentSetupConfig, "config", "", "path to .gitslice/config.yaml or .gitslice/agent.yaml (defaults to current dir or workspace slice root)")
	workspaceAgentSetupCmd.Flags().BoolVar(&agentSetupConvHooks, "conversation-hooks", false, "install lightweight local hooks to track changeset conversation boundaries (Claude Code, Codex CLI, Cursor)")
	workspaceAgentSetupCmd.Flags().BoolVar(&agentSetupDryRun, "dry-run", false, "preview changes without writing settings, hooks, or skill symlinks")
	clibase.WithSchemaOutput[worktree.AgentSetupOutput](workspaceAgentSetupCmd)

	workspaceAgentHookCmd := &cobra.Command{
		Use:   "agent-hook <harness> <event>",
		Short: "Record a coding-agent lifecycle hook event for conversation scoping",
		Long: "Invoked by coding-agent lifecycle hooks (Claude Code, Codex CLI, Cursor) with the hook JSON payload on stdin " +
			"to record transcript cursor watermarks in .gs/transcript_cursor.json. Always exits 0 so hooks never block the agent.",
		Args: clibase.ExactArgs(2, "gs workspace agent-hook <claude|codex|cursor|opencode|agy> <session-start|prompt|edit|stop>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunAgentHook(app, *opts, args[0], args[1])
		},
	}

	workspaceInfoLocal := true
	workspaceInfoCmd := &cobra.Command{
		Use:   "info [dir]",
		Short: "Inspect local workspace metadata (kind, slice, root, mount state, active changeset) without network calls",
		Long: `Inspect local Gitslice workspace metadata for dir (default: current directory)
without making any network calls. Works from any directory inside either a lazy
mount (mounted or unmounted) or an eager checkout workspace.`,
		Args: clibase.MaxArgs(1, "gs workspace info [dir] [--local] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := ""
			if len(args) > 0 {
				dir = args[0]
			}
			_ = workspaceInfoLocal
			return RunInfo(app, deps, *opts, dir)
		},
	}
	workspaceInfoCmd.Flags().BoolVar(&workspaceInfoLocal, "local", true, "inspect local metadata only without contacting the server (always local)")
	clibase.WithSchemaOutput[InfoOutput](workspaceInfoCmd)

	workspaceCmd.AddCommand(workspaceInitCmd, workspaceInfoCmd, workspaceHydrateCmd, workspaceSyncCmd, workspaceDeleteCmd, workspaceAgentSetupCmd, workspaceAgentHookCmd)

	syncMerge := DefaultSyncMergeStrategy
	syncNoRegen := false
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync the workspace to the latest remote base",
		Args:  clibase.NoArgs("gs sync"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunSyncWithOptions(app, deps, cmd.Context(), *opts, SyncOptions{
				MergeStrategy: syncMerge,
				NoRegenerate:  syncNoRegen,
			})
		},
	}
	syncCmd.Flags().StringVar(&syncMerge, "merge", DefaultSyncMergeStrategy, "merge strategy for same-path changes: line, manual, ours, or theirs")
	syncCmd.Flags().BoolVar(&syncNoRegen, "no-regenerate", false, "skip running merge: regenerate commands from .gitslice/config.yaml (or .gitslice/merge.yaml)")

	return []*cobra.Command{initCmd, workspaceCmd, syncCmd}
}

// NewStatusCommand builds the gs status command (alias: gs st).
func NewStatusCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	statusLocal, statusRelative := false, false
	statusCmd := &cobra.Command{
		Use:     "status",
		Aliases: []string{"st"},
		Short:   "Show workspace changes against the local base snapshot",
		Long: "Show workspace changes against the local base snapshot. Offline, or when the server refuses the caller " +
			"(no write access to the slice, signed out), gs status still lists the workspace's own edits and says so; " +
			"--local never asks the server for anything it can do without.",
		Args: clibase.NoArgs("gs status [--local] [--relative] [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunStatus(app, deps, cmd.Context(), *opts, statusLocal, statusRelative)
		},
	}
	statusCmd.Flags().BoolVar(&statusLocal, "local", false, "list the workspace's own edits without asking the server to validate them")
	statusCmd.Flags().BoolVar(&statusRelative, "relative", false, "print paths relative to the current directory instead of their slice paths (text output)")
	return statusCmd
}

func runAgentSetup(app clibase.App, deps Deps, opts clibase.Options, params worktree.AgentSetupParams) error {
	out, err := worktree.RunAgentSetup(deps.worktreeHost(app), params)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	worktree.FormatAgentSetupText(app.Stdout(), out)
	return nil
}

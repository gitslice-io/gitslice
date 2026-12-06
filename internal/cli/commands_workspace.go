package cli

import (
	"github.com/spf13/cobra"
	"gitslice.io/gitslice/internal/cli/clibase"
)

// workspaceCommands builds gs init, gs workspace and gs sync.
func (r Runner) workspaceCommands(opts *commandOptions) []*cobra.Command {
	initLazy, initReadOnly, initLazyTree, initBackend := false, false, false, "auto"
	initChangeset := ""
	var initPrefetch, initRedirects []string
	initCmd := &cobra.Command{
		Use:   "init <slice|account:slice> [dir]",
		Short: "Create a workspace for a slice: check it out here, or with --lazy mount it",
		Long: `Create a workspace for one slice.

Without --lazy, gs init checks the slice out into dir (created if missing) or
the current directory, which must be empty: every file is downloaded, which
grows with the slice.

With --changeset <id-or-handle>, gs init materializes an open changeset directly
into the new workspace at its base commit with its effective edits applied and
sets it as the active changeset (inferring the slice when omitted).

With --lazy, gs init mounts the slice at dir (default: the current, empty
directory) as a lazy workspace (Linux FUSE; macOS kext-less local NFSv3 by
default, or macFUSE with --backend fuse). Only the listing
is fetched, which takes seconds and grows with the number of files, not their
size (2.6 s for 4,500 files, cold); a file's content is fetched the first time
something reads it, and kept in the local cache shared by every workspace on
this machine. A walk of the tree (grep -r, rg, a build) is read ahead of; for
work that reads everything, gs fetch first is fastest. Your edits stay on this machine, in the workspace's
local layer, until you run gs create. Every other command works as in a checkout
(status, diff, create, sync, switch). The workspace is served by one background
process shared by all your lazy workspaces, which exits when the last is
unmounted. After a reboot or gs unmount, gs mount <dir> brings the workspace back
with its edits. --prefetch <glob> (relative to the mount, repeatable) fetches
matching files in the background; --redirect <path> (relative to the mount,
repeatable) redirects heavy build-output directories onto native local disk;
--read-only refuses writes.`,
		Args: maxArgs(2, "gs init <slice|account:slice> [dir] [--changeset <id-or-handle>]  |  gs init --changeset <id-or-handle> [dir]  |  gs init --lazy <slice|account:slice> [dir]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			sliceArg, dirArg, err := parseInitPositionalArgs(args, initChangeset)
			if err != nil {
				return err
			}
			if !initLazy {
				if initReadOnly || len(initPrefetch) > 0 || len(initRedirects) > 0 || cmd.Flags().Changed("backend") || initLazyTree {
					return userError("invalid_args", "--read-only, --prefetch, --redirect, --backend, and --lazy-tree apply to lazy workspaces only", "Add --lazy.")
				}
				if dirArg != "" {
					into, err := r.prepareInitDir(dirArg)
					if err != nil {
						return err
					}
					sub := r
					sub.Dir = into
					return sub.runWorkspaceInitWithChangeset(cmd.Context(), *opts, sliceArg, "", initChangeset)
				}
				return r.runWorkspaceInitWithChangeset(cmd.Context(), *opts, sliceArg, "", initChangeset)
			}
			var readOnlySetting *bool
			if cmd.Flags().Changed("read-only") {
				readOnlySetting = &initReadOnly
			}
			var backendSetting *string
			if cmd.Flags().Changed("backend") {
				backendSetting = &initBackend
			}
			var lazyTreeSetting *bool
			if cmd.Flags().Changed("lazy-tree") {
				lazyTreeSetting = &initLazyTree
			}
			return r.runInitLazyWithChangeset(cmd.Context(), *opts, sliceArg, dirArg, readOnlySetting, initPrefetch, initRedirects, backendSetting, lazyTreeSetting, initChangeset)
		},
	}
	initCmd.Flags().StringVar(&initChangeset, "changeset", "", "materialize an open changeset (id or handle) into the new workspace")
	initCmd.Flags().BoolVar(&initLazy, "lazy", false, "mount the slice as a lazy workspace (FUSE or local NFSv3) instead of checking it out")
	initCmd.Flags().BoolVar(&initReadOnly, "read-only", false, "with --lazy, refuse writes")
	initCmd.Flags().StringArrayVar(&initPrefetch, "prefetch", nil, "with --lazy, fetch files matching this glob (relative to the mount, such as 'acme/app/**/*.go') in the background; repeatable")
	initCmd.Flags().StringArrayVar(&initRedirects, "redirect", nil, "with --lazy, redirect a mount-relative build-output path (such as 'acme/app/target') onto native local disk; repeatable")
	initCmd.Flags().StringVar(&initBackend, "backend", "auto", "with --lazy, mount backend: auto, fuse, or nfs (macOS auto defaults to local NFSv3; Linux auto uses FUSE)")
	initCmd.Flags().BoolVar(&initLazyTree, "lazy-tree", false, "with --lazy, load subdirectories on demand via ListDirectory")

	workspaceCmd := &cobra.Command{
		Use:     "workspace",
		Aliases: []string{"ws"},
		Short:   "Manage the current single-slice workspace",
		RunE:    requireSubcommand("workspace"),
	}
	markSchemaGroup(workspaceCmd)
	workspaceInitConvID := ""
	workspaceInitCmd := &cobra.Command{
		Use:    "init <slice|account:slice>",
		Short:  "Bind the current directory to a slice",
		Hidden: true,
		Args:   exactArgs(1, "gs workspace init <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runWorkspaceInit(cmd.Context(), *opts, args[0], workspaceInitConvID)
		},
	}
	workspaceInitCmd.Flags().StringVar(&workspaceInitConvID, "agent-conversation", "", "link changesets in this workspace to an agent conversation id")
	_ = workspaceInitCmd.Flags().MarkHidden("agent-conversation")
	workspaceHydrateCmd := &cobra.Command{
		Use:   "hydrate <path> [path...]",
		Short: "Hydrate workspace files through the client object cache",
		Args:  clibase.MinArgs(1, "gs workspace hydrate <path> [path...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runWorkspaceHydrate(cmd.Context(), *opts, args)
		},
	}
	workspaceSyncMerge := defaultWorkspaceSyncMergeStrategy
	workspaceSyncNoRegen := false
	workspaceSyncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync the workspace to the latest remote base",
		Args:  noArgs("gs workspace sync"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runWorkspaceSyncWithOptions(cmd.Context(), *opts, workspaceSyncOptions{
				MergeStrategy: workspaceSyncMerge,
				NoRegenerate:  workspaceSyncNoRegen,
			})
		},
	}
	workspaceSyncCmd.Flags().StringVar(&workspaceSyncMerge, "merge", defaultWorkspaceSyncMergeStrategy, "merge strategy for same-path changes: line, manual, ours, or theirs")
	workspaceSyncCmd.Flags().BoolVar(&workspaceSyncNoRegen, "no-regenerate", false, "skip running merge: regenerate commands from .gitslice/merge.yaml")
	workspaceDeleteForce := false
	workspaceDeleteCmd := &cobra.Command{
		Use:     "delete [dir]",
		Aliases: []string{"rm", "remove"},
		Short:   "Delete a workspace from this machine: unmount a lazy one, or remove a checkout",
		Long: `Delete a workspace from this machine (default: the one at the current
directory). A lazy workspace is unmounted, its local state (edits, checkpoints)
deleted, and its mount directory removed if it is empty. A checkout's directory
is removed, with everything in it.

It refuses while the workspace has local edits that no changeset holds, and
names them: run gs create to keep them, or pass --force to discard them.
Changesets already created or submitted are on the server and are not touched.
Pass the workspace's own directory, not a folder inside it.`,
		Args: maxArgs(1, "gs workspace delete [dir] [--force]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := ""
			if len(args) > 0 {
				dir = args[0]
			}
			return r.runWorkspaceDelete(cmd.Context(), *opts, dir, workspaceDeleteForce)
		},
	}
	workspaceDeleteCmd.Flags().BoolVar(&workspaceDeleteForce, "force", false, "delete even when there are local edits no changeset holds, discarding them")

	var agentSetupHarnesses []string
	agentSetupConfig := ""
	agentSetupDryRun := false
	workspaceAgentSetupCmd := &cobra.Command{
		Use:   "agent-setup",
		Short: "Project .gitslice/agent.yaml into local coding agent harness settings and skill links",
		Long: `Project a slice's .gitslice/agent.yaml configuration into local coding agent
harness files while preserving existing user settings.

For Claude Code (--harness claude, the default unless harnesses is set in
.gitslice/agent.yaml), merges ignore globs into .claude/settings.json
permissions.deny and sets MCP hints without overwriting existing keys.

For configured skills, creates relative symlinks into each selected harness's
skill directory:
  claude   -> .claude/skills/<name>/SKILL.md
  codex    -> .agents/skills/<name>/SKILL.md and .codex/skills/<name>/SKILL.md
  agy      -> .agent/skills/<name>/SKILL.md
  opencode -> .opencode/skills/<name>/SKILL.md
  pi       -> .pi/skills/<name>/SKILL.md`,
		Args: noArgs("gs workspace agent-setup [--harness claude|codex|agy|opencode|pi|all] [--config <path>] [--dry-run] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runWorkspaceAgentSetup(*opts, workspaceAgentSetupParams{
				ConfigPath: agentSetupConfig,
				Harnesses:  agentSetupHarnesses,
				DryRun:     agentSetupDryRun,
			})
		},
	}
	workspaceAgentSetupCmd.Flags().StringArrayVar(&agentSetupHarnesses, "harness", nil, "target harness(es): claude, codex, agy, opencode, pi, or all (repeatable or comma-separated)")
	workspaceAgentSetupCmd.Flags().StringVar(&agentSetupConfig, "config", "", "path to .gitslice/agent.yaml (defaults to current dir or workspace slice root)")
	workspaceAgentSetupCmd.Flags().BoolVar(&agentSetupDryRun, "dry-run", false, "preview changes without writing settings or skill symlinks")
	withSchemaOutput[workspaceAgentSetupOutput](workspaceAgentSetupCmd)

	workspaceInfoLocal := true
	workspaceInfoCmd := &cobra.Command{
		Use:   "info [dir]",
		Short: "Inspect local workspace metadata (kind, slice, root, mount state, active changeset) without network calls",
		Long: `Inspect local Gitslice workspace metadata for dir (default: current directory)
without making any network calls. Works from any directory inside either a lazy
mount (mounted or unmounted) or an eager checkout workspace.`,
		Args: maxArgs(1, "gs workspace info [dir] [--local] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := ""
			if len(args) > 0 {
				dir = args[0]
			}
			_ = workspaceInfoLocal
			return r.runWorkspaceInfo(*opts, dir)
		},
	}
	workspaceInfoCmd.Flags().BoolVar(&workspaceInfoLocal, "local", true, "inspect local metadata only without contacting the server (always local)")
	withSchemaOutput[workspaceInfoOutput](workspaceInfoCmd)

	workspaceCmd.AddCommand(workspaceInitCmd, workspaceInfoCmd, workspaceHydrateCmd, workspaceSyncCmd, workspaceDeleteCmd, workspaceAgentSetupCmd)

	syncMerge := defaultWorkspaceSyncMergeStrategy
	syncNoRegen := false
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync the workspace to the latest remote base",
		Args:  noArgs("gs sync"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runWorkspaceSyncWithOptions(cmd.Context(), *opts, workspaceSyncOptions{
				MergeStrategy: syncMerge,
				NoRegenerate:  syncNoRegen,
			})
		},
	}
	syncCmd.Flags().StringVar(&syncMerge, "merge", defaultWorkspaceSyncMergeStrategy, "merge strategy for same-path changes: line, manual, ours, or theirs")
	syncCmd.Flags().BoolVar(&syncNoRegen, "no-regenerate", false, "skip running merge: regenerate commands from .gitslice/merge.yaml")

	return []*cobra.Command{initCmd, workspaceCmd, syncCmd}
}

// statusCommands builds gs status and gs context.
func (r Runner) statusCommands(opts *commandOptions) []*cobra.Command {
	statusLocal, statusRelative := false, false
	statusCmd := &cobra.Command{
		Use:     "status",
		Aliases: []string{"st"},
		Short:   "Show workspace changes against the local base snapshot",
		Long: "Show workspace changes against the local base snapshot. Offline, or when the server refuses the caller " +
			"(no write access to the slice, signed out), gs status still lists the workspace's own edits and says so; " +
			"--local never asks the server for anything it can do without.",
		Args: noArgs("gs status [--local] [--relative] [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runStatus(cmd.Context(), *opts, statusLocal, statusRelative)
		},
	}
	statusCmd.Flags().BoolVar(&statusLocal, "local", false, "list the workspace's own edits without asking the server to validate them")
	statusCmd.Flags().BoolVar(&statusRelative, "relative", false, "print paths relative to the current directory instead of their slice paths (text output)")
	contextCmd := &cobra.Command{
		Use:     "context",
		Aliases: []string{"ctx"},
		Short:   "Show resolved CLI context",
		Args:    noArgs("gs context [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runContext(cmd.Context(), *opts)
		},
	}

	return []*cobra.Command{statusCmd, contextCmd}
}

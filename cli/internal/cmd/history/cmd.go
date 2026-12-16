package history

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// LocalEdits holds a workspace's uncommitted edits and base/current file state
// needed by workspace diff and diff --against.
type LocalEdits struct {
	Base    workspace.BaseSnapshot
	Edits   []*corev1.FileEdit
	Current map[string]WorkingFile
}

// OverlapWarningOutput is the structured representation of an advisory peer
// open-draft overlap warning emitted by `gs diff`.
type OverlapWarningOutput struct {
	Kind         string   `json:"kind"`
	ID           string   `json:"id"`
	Owner        string   `json:"owner,omitempty"`
	Message      string   `json:"message,omitempty"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
	Summary      string   `json:"summary"`
}

// Deps supplies host CLI callbacks that are not on clibase.App so package
// history stays isolated from root cli and sibling command packages.
type Deps struct {
	// AuthContext attaches the user's bearer token to ctx for direct gRPC calls.
	// Optional: falls back to attaching Bearer <cfg.Token> metadata when nil.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// DialServerLazy dials a lazy gRPC connection so offline --stat / --name-only
	// workspace diffs do not block on server reachability.
	// Optional: falls back to app.DialServer when nil.
	DialServerLazy func(ctx context.Context, addr string) (*grpc.ClientConn, error)
	// ObjectCache opens this machine's shared client object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)
	// WorkspaceInputToGlobalPath converts a workspace-relative or global path
	// inside ws to a canonical global path.
	// Optional: falls back to local workspace path resolution when nil.
	WorkspaceInputToGlobalPath func(ws workspace.Config, value string) (string, error)
	// LoadLocalState loads user config, workspace config, and workspace state.
	// Optional: falls back to reading user/workspace config and .gs/state.json when nil.
	LoadLocalState func() (workspace.UserConfig, workspace.Config, workspace.State, error)
	// LoadWorkspaceEdits computes uncommitted workspace edits against base.
	LoadWorkspaceEdits func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, state workspace.State) (LocalEdits, error)
	// ReadWorkingFile reads a WorkingFile from disk (confined) or cache.
	// Optional: falls back to reading AbsPath or cache when nil.
	ReadWorkingFile WorkingFileReader
	// ShowChangeset renders a changeset for `gs show <changeset>` (or commit fallback).
	ShowChangeset func(ctx context.Context, opts clibase.Options, requestedID string, showOpts CommitShowOptions) error
	// DiffChangeset renders a changeset diff for `gs diff <changeset>` (or --from/--to / commit fallback).
	DiffChangeset func(ctx context.Context, opts clibase.Options, requestedID, patchset, from, to string, pathArgs []string, nameOnly, stat bool, diffCtx clibase.DiffContext) error
	// CollectPathOverlapWarnings queries peer open draft changesets on sliceRef
	// for edits overlapping targetPaths (best-effort, non-blocking).
	CollectPathOverlapWarnings func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []OverlapWarningOutput
}

// NewCommands builds the gs log, gs show, and gs diff commands.
func NewCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	logLimit := 20
	logPath := ""
	logSlice := ""
	logPageToken := ""
	logNoFollowMoves := false
	logFollow := false
	logAll := false
	logFull := false
	logOneline := false
	logNameOnly := false
	logStat := false
	logPatch := false
	logCmd := &cobra.Command{
		Use:   "log [-- <path>]",
		Short: "List native commits",
		Args:  clibase.MaxArgs(1, "gs log [-- <path>] [--slice slice|account:slice] [--limit 20]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			pathFilter := logPath
			if len(args) == 1 {
				if strings.TrimSpace(pathFilter) != "" {
					return clibase.UserError("invalid_args", "path was provided twice", "Pass either gs log -- <path> or gs log --path <path>.")
				}
				pathFilter = args[0]
			}
			return RunCommitLog(app, deps, cmd.Context(), *opts, CommitLogOptions{
				Limit:         logLimit,
				Path:          pathFilter,
				Slice:         logSlice,
				PageToken:     logPageToken,
				NoFollowMoves: logNoFollowMoves,
				Follow:        logFollow,
				All:           logAll,
				Full:          logFull,
				Oneline:       logOneline,
				NameOnly:      logNameOnly,
				Stat:          logStat,
				Patch:         logPatch,
				IncludeScope:  true,
			})
		},
	}
	logCmd.Flags().IntVarP(&logLimit, "limit", "n", logLimit, "maximum commits to list")
	logCmd.Flags().StringVar(&logPath, "path", logPath, "absolute path, or workspace-relative path inside a workspace")
	logCmd.Flags().StringVar(&logSlice, "slice", logSlice, "slice to filter commits, defaults to workspace slice or personal home slice")
	logCmd.Flags().StringVar(&logPageToken, "page-token", logPageToken, "opaque pagination token from a previous log")
	logCmd.Flags().BoolVar(&logNoFollowMoves, "no-follow-moves", logNoFollowMoves, "show literal path history without following moves")
	logCmd.Flags().BoolVar(&logFollow, "follow", logFollow, "follow file or directory identity across moves")
	logCmd.Flags().BoolVar(&logAll, "all", logAll, "list all readable history instead of defaulting to a slice")
	logCmd.Flags().BoolVar(&logFull, "full", logFull, "show full native commit ids")
	logCmd.Flags().BoolVar(&logOneline, "oneline", logOneline, "use the default one-line format")
	logCmd.Flags().BoolVar(&logNameOnly, "name-only", logNameOnly, "show only changed path names under each commit")
	logCmd.Flags().BoolVar(&logStat, "stat", logStat, "show a compact changed-path summary under each commit")
	logCmd.Flags().BoolVarP(&logPatch, "patch", "p", logPatch, "show patches for each commit")

	showContext := 0
	showFull := false
	showNameOnly := false
	showStat := false
	showPatch := false
	showCmd := &cobra.Command{
		Use:   "show <commit-id-or-prefix|changeset>",
		Short: "Show a native commit, or a changeset",
		Long: "Show a native commit by id or prefix. When no commit matches, or the id starts with cs_, " +
			"gs show shows the changeset with that id or handle instead (as gs cs show).",
		Args: clibase.ExactArgs(1, "gs show <commit-id-or-prefix|changeset>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			showOpts := CommitShowOptions{
				Full:        showFull,
				NameOnly:    showNameOnly,
				Stat:        showStat,
				Patch:       showPatch,
				DiffContext: clibase.DiffContextFromFlag(cmd, showContext),
			}
			if LooksLikeChangesetID(args[0]) {
				return deps.showChangeset(cmd.Context(), *opts, args[0], showOpts)
			}
			err := RunCommitShow(app, deps, cmd.Context(), *opts, args[0], showOpts)
			if err != nil && CommitNotFound(err) && deps.ShowChangeset != nil {
				if csErr := deps.ShowChangeset(cmd.Context(), *opts, args[0], showOpts); csErr == nil {
					return nil
				}
			}
			return err
		},
	}
	showCmd.Flags().BoolVar(&showFull, "full", showFull, "show full native commit ids")
	showCmd.Flags().BoolVar(&showNameOnly, "name-only", showNameOnly, "show only changed path names")
	showCmd.Flags().BoolVar(&showStat, "stat", showStat, "show a compact changed-path summary")
	showCmd.Flags().BoolVarP(&showPatch, "patch", "p", showPatch, "show the commit patch")
	clibase.AddDiffContextFlag(showCmd, &showContext)

	diffContext := 0
	diffNameOnly := false
	diffStat := false
	diffFrom := ""
	diffTo := ""
	diffAgainst := ""
	diffCmd := &cobra.Command{
		Use:   "diff [commit-or-changeset] [commit-id-or-prefix] [-- path...]",
		Short: "Show workspace, changeset, or commit diffs",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			refArgs, pathArgs, err := SplitDiffArgs(args, cmd.ArgsLenAtDash())
			if err != nil {
				return err
			}
			if strings.TrimSpace(diffAgainst) != "" {
				if len(refArgs) > 1 || len(pathArgs) > 0 || strings.TrimSpace(diffFrom) != "" || strings.TrimSpace(diffTo) != "" {
					return clibase.UserError("invalid_args", "--against takes at most one source changeset and cannot be combined with --from/--to or path filters", "Usage: gs diff [changeset] --against <other-changeset>")
				}
				src := ""
				if len(refArgs) == 1 {
					src = refArgs[0]
				}
				return RunDiffAgainst(app, deps, cmd.Context(), *opts, src, diffAgainst, diffNameOnly, diffStat, clibase.DiffContextFromFlag(cmd, diffContext))
			}
			return RunDiff(app, deps, cmd.Context(), *opts, refArgs, pathArgs, diffFrom, diffTo, diffNameOnly, diffStat, clibase.DiffContextFromFlag(cmd, diffContext))
		},
	}
	diffCmd.Flags().StringVar(&diffFrom, "from", diffFrom, "patchset number or id to diff from")
	diffCmd.Flags().StringVar(&diffTo, "to", diffTo, "patchset number or id to diff to")
	diffCmd.Flags().StringVar(&diffAgainst, "against", diffAgainst, "compare overlapping paths against another open changeset")
	diffCmd.Flags().BoolVar(&diffNameOnly, "name-only", diffNameOnly, "show only changed path names")
	diffCmd.Flags().BoolVar(&diffStat, "stat", diffStat, "show a compact changed-path summary")
	clibase.AddDiffContextFlag(diffCmd, &diffContext)

	return []*cobra.Command{logCmd, showCmd, diffCmd}
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

func (d Deps) dialServerLazy(app clibase.App, ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if d.DialServerLazy != nil {
		return d.DialServerLazy(ctx, addr)
	}
	return app.DialServer(ctx, addr)
}

func (d Deps) objectCache() (*clientcache.ObjectCache, error) {
	if d.ObjectCache != nil {
		return d.ObjectCache()
	}
	return nil, nil
}

func (d Deps) readWorkingFile(file WorkingFile, cache *clientcache.ObjectCache) ([]byte, error) {
	if d.ReadWorkingFile != nil {
		return d.ReadWorkingFile(file, cache)
	}
	return defaultReadWorkingFile(file, cache)
}

func (d Deps) loadLocalState(app clibase.App) (workspace.UserConfig, workspace.Config, workspace.State, error) {
	if d.LoadLocalState != nil {
		return d.LoadLocalState()
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, err
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, err
	}
	root, err := workspace.FindRoot(app.Cwd())
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
	}
	var state workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, err
	}
	return cfg, ws, state, nil
}

func (d Deps) loadWorkspaceEdits(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, state workspace.State) (LocalEdits, error) {
	if d.LoadWorkspaceEdits == nil {
		return LocalEdits{}, fmt.Errorf("workspace edits loader is not configured")
	}
	return d.LoadWorkspaceEdits(ctx, conn, cfg, ws, state)
}

func (d Deps) showChangeset(ctx context.Context, opts clibase.Options, requestedID string, showOpts CommitShowOptions) error {
	if d.ShowChangeset == nil {
		return fmt.Errorf("changeset show handler is not configured")
	}
	return d.ShowChangeset(ctx, opts, requestedID, showOpts)
}

func (d Deps) diffChangeset(ctx context.Context, opts clibase.Options, requestedID, patchset, from, to string, pathArgs []string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
	if d.DiffChangeset == nil {
		return fmt.Errorf("changeset diff handler is not configured")
	}
	return d.DiffChangeset(ctx, opts, requestedID, patchset, from, to, pathArgs, nameOnly, stat, diffCtx)
}

func (d Deps) workspaceInputToGlobalPath(ws workspace.Config, value string) (string, error) {
	if d.WorkspaceInputToGlobalPath != nil {
		return d.WorkspaceInputToGlobalPath(ws, value)
	}
	return defaultWorkspaceInputToGlobalPath(ws, value)
}

func defaultWorkspaceInputToGlobalPath(ws workspace.Config, value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(ws.IncludedPaths) == 0 {
		return "", fmt.Errorf("workspace has no included paths")
	}
	if value == "" || value == "." {
		cleaned, err := workspace.CleanGlobalPath(ws.IncludedPaths[0])
		if err != nil {
			return "", err
		}
		if cleaned == "/" {
			return "/", nil
		}
		return strings.TrimSuffix(cleaned, "/"), nil
	}
	if strings.HasPrefix(value, "/") {
		globalPath, err := workspace.CleanGlobalPath(value)
		if err != nil {
			return "", err
		}
		if err := checkNotReservedGsPath(globalPath); err != nil {
			return "", err
		}
		if !paths.InAnyPrefix(ws.IncludedPaths, globalPath) {
			return "", clibase.UserError("outside_slice", "path is outside the workspace slice: "+globalPath, "Use a path under the workspace's bound slice.")
		}
		return globalPath, nil
	}
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	if err := checkNotReservedGsPath(value); err != nil {
		return "", err
	}
	canonicalRel, err := workspace.CleanGlobalPath(value)
	if err == nil && paths.InAnyPrefix(ws.IncludedPaths, canonicalRel) {
		if err := checkNotReservedGsPath(canonicalRel); err != nil {
			return "", err
		}
		return canonicalRel, nil
	}
	globalPath, err := paths.FromWorkspacePath(ws.IncludedPaths[0], value)
	if err != nil {
		return "", err
	}
	if err := checkNotReservedGsPath(globalPath); err != nil {
		return "", err
	}
	if !paths.InAnyPrefix(ws.IncludedPaths, globalPath) {
		return "", clibase.UserError("outside_slice", "path is outside the workspace slice: "+globalPath, "Use a path under the workspace's bound slice.")
	}
	return globalPath, nil
}

func checkNotReservedGsPath(p string) error {
	err := workspace.EnsureNotReservedGsPath(p)
	if err == nil {
		return nil
	}
	var reserved *workspace.ReservedPathError
	if errors.As(err, &reserved) {
		return clibase.UserError("reserved_path", reserved.Error(), "Choose a path outside .gs.")
	}
	return err
}

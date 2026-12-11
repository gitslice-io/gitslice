// Package changeset implements `gs cs` (`gs changeset`) and top-level
// `gs create`, `gs modify`, and `gs submit`.
package changeset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	hookcontract "gitslice.io/gitslice/contracts/hooks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Target holds the resolved changeset selector and optional local workspace
// state for a changeset CLI command.
type Target struct {
	Config                workspace.UserConfig
	Workspace             workspace.Config
	State                 workspace.State
	HasWorkspace          bool
	ChangesetID           string
	UsingWorkspaceCurrent bool
}

// SliceResolveOptions configures how an optional or required slice reference is
// resolved from a CLI flag/argument or the current workspace.
type SliceResolveOptions struct {
	FallbackToWorkspace bool
	MissingCode         string
	MissingMessage      string
	MissingHint         string
}

// OverlapWarningOutput is the structured representation of an advisory overlap
// warning emitted by gs create / gs cs create.
type OverlapWarningOutput struct {
	Kind         string   `json:"kind"`
	ID           string   `json:"id"`
	Owner        string   `json:"owner,omitempty"`
	Pattern      string   `json:"pattern,omitempty"`
	Message      string   `json:"message,omitempty"`
	ExpiresAt    string   `json:"expires_at,omitempty"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
	Summary      string   `json:"summary"`
}

// ShowOptions mirrors history.CommitShowOptions for `gs show <changeset>`.
type ShowOptions struct {
	Full        bool
	NameOnly    bool
	Stat        bool
	Patch       bool
	DiffContext clibase.DiffContext
}

// ModifySyncPrepared holds the precomputed edits and conflicts for
// `gs modify --sync`, plus a Commit callback to apply the sync plan and persist
// workspace metadata after UpdateChangeset succeeds.
type ModifySyncPrepared struct {
	Edits     []*corev1.FileEdit
	Conflicts []workspace.Conflict
	Commit    func(ctx context.Context, ws workspace.Config, state workspace.State, patchsetID string, conflicts []workspace.Conflict) error
}

// LazyWorkspace abstracts a mounted lazy workspace for submit-landing and
// cross-workspace stack attachment without importing internal/cmd/mount.
type LazyWorkspace interface {
	WorkspaceID() string
	BaseCommit() string
	BaseManifest() (*lazyfs.Manifest, error)
	ListingAt(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, commitID string) (*lazyfs.Manifest, error)
	Rebase(newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error)
	ManifestPath(commitID string) string
	ApplyCrossWorkspaceEdits(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, combinedEdits []*corev1.FileEdit) error
}

// CheckDaemonWatcher inspects whether the CI daemon assigned to a queued check
// is offline and prints a one-time notice while waiting.
type CheckDaemonWatcher interface {
	Look(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, check string, force bool)
}

// Deps supplies host CLI callbacks and cross-domain integrations that are not
// on clibase.App so package changeset stays isolated from root cli and sibling
// command packages.
type Deps struct {
	// AuthContext attaches bearer credentials from cfg onto ctx.
	// Optional: falls back to attaching Bearer <cfg.Token> metadata when nil.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// ObjectCache opens this machine's shared client object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)
	// WorktreeHost returns a configured worktree.Host for scanning, snapshotting,
	// and conflict inspection. ExcludePatterns on Deps are overlaid on top when set.
	WorktreeHost func() worktree.Host

	// ExcludePatterns filters workspace paths out of snapshot edits when
	// --exclude is passed to create/modify/update commands.
	ExcludePatterns []string
	// WaitAllChecks keeps submit waiting for remaining in-flight required checks
	// to settle before reporting failures (--wait-all).
	WaitAllChecks bool
	// OverrideChecks names required checks an account admin explicitly overrides
	// on submit (--override-check).
	OverrideChecks []string
	// OverrideReason is an optional audit reason paired with OverrideChecks
	// (--override-reason).
	OverrideReason string
	// CheckAdminOverride enables admin override for `gs cs check` (--override).
	CheckAdminOverride bool
	// CheckOverrideReason records an optional audit reason for `gs cs check --override`.
	CheckOverrideReason string
	// LocalCI runs containerized local checks before uploading a patchset
	// (`gs create --local-ci` / `gs modify --local-ci`).
	LocalCI bool
	// NoLocalCI skips attaching cached local container check results (`--no-local-ci`).
	NoLocalCI bool
	// ChangesetWait overrides polling intervals and sleep for tests.
	ChangesetWait *WaitConfig
	// Conversation configures optional scoped agent-conversation attachment
	// during create/modify/update commands.
	Conversation ConversationAttachOptions

	// Workspace state & session helpers.
	WorkspaceRoot               func() (string, error)
	LoadLocalState              func() (workspace.UserConfig, workspace.Config, workspace.State, error)
	ReadWorkspaceState          func() (workspace.State, error)
	WriteWorkspaceState         func(workspace.State) error
	ReadBaseSnapshot            func() (workspace.BaseSnapshot, error)
	WriteBaseSnapshot           func(workspace.BaseSnapshot) error
	CommitWorkspaceBase         func(ws workspace.Config, state workspace.State, snapshot workspace.BaseSnapshot) error
	ReadWorkspaceConflictState  func() (workspace.ConflictState, bool, error)
	WriteWorkspaceConflictState func(workspace.ConflictState) error
	ClearWorkspaceConflictState func() error
	ResolveChangesetTarget      func(requestedID string) (Target, error)
	WithChangesetSession        func(ctx context.Context, requestedID string, fn func(s clibase.Session, target Target) error) error
	WithSliceSessionOpts        func(ctx context.Context, rawSlice string, opts SliceResolveOptions, fn func(s clibase.Session, ref *corev1.SliceRef) error) error

	// Lazy workspace hook (returns nil, nil in eager workspaces).
	CurrentLazyWorkspace func() (LazyWorkspace, error)

	// Hooks integration (`gs create` / `gs modify`).
	LoadBaseSnapshotForHooks func(ws workspace.Config) (workspace.BaseSnapshot, error)
	RunWorkspaceHooks        func(ctx context.Context, opts clibase.Options, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, root string, base workspace.BaseSnapshot, events []hookcontract.Event, changedPaths []string, message string, noVerify bool) (int, bool, error)

	// Advisory path overlap warnings (`gs create` / `gs cs create`).
	CollectPathOverlapWarnings func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []OverlapWarningOutput

	// Auto / CI checks integration (`capture`, `create`, `modify`, `submit`, `wait`).
	CaptureBundledCheckRuns             func(ctx context.Context, opts clibase.Options, ws workspace.Config, changedPaths []string) ([]*corev1.BundledCheckRun, error)
	ResolveBundledCheckRuns             func(ctx context.Context, opts clibase.Options, ws workspace.Config, cacheBaseCommitID string, cacheEdits, patchsetEdits []*corev1.FileEdit, runLocalCI, noLocalCI bool) ([]*corev1.BundledCheckRun, error)
	ReportFailingChecks                 func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, res *corev1.SubmitStackResponse)
	ReportSingleFailingCheck            func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, changesetID, blockedReason string)
	NewCheckDaemonWatch                 func(out io.Writer) CheckDaemonWatcher
	StartChangesetPushWakeup            func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string) (<-chan struct{}, func())
	PrintCheckRunLogTail                func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, run *corev1.CheckRun)
	WorkspaceRequiredChecksForChangeset func(ctx context.Context, cs *corev1.Changeset) map[string]bool

	// Diff formatting helpers from history package (used by `gs cs diff`).
	FilterDiffPaths           func(ws workspace.Config, hasWS bool, allPaths []string, pathArgs []string) []string
	FilterUnifiedDiffByPaths  func(diffText string, keep map[string]bool) string
	PrintPathListColor        func(w io.Writer, paths []string, color bool)
	PrintUnifiedDiffStatColor func(w io.Writer, paths []string, diffText string, color bool)
	CompactUnifiedDiff        func(diff string, contextLines int) string

	// Stack / workspace materialization and sync helpers.
	MaterializeWorkspaceSnapshot func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, snapshot workspace.BaseSnapshot) error
	MaterializeSnapshotDeltaAt   func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, root string, currentBase, targetSnapshot workspace.BaseSnapshot, pathsToMaterialize map[string]bool) error
	RunWorkspaceSync             func(ctx context.Context, opts clibase.Options, mergeStrategy string) error
	PrepareModifySync            func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, state workspace.State, oldBaseCommitID, newBaseCommitID string, excludePatterns []string, landedAncestorEdits []*corev1.FileEdit) (ModifySyncPrepared, error)
}

// ValidateExcludePatterns validates --exclude glob patterns and maps syntax
// errors into a structured invalid_exclude user error.
func ValidateExcludePatterns(raw []string) ([]string, error) {
	patterns, err := worktree.ValidateExcludePatterns(raw)
	if err != nil {
		var invalid *worktree.InvalidExcludeError
		if errors.As(err, &invalid) {
			return nil, clibase.UserError("invalid_exclude", invalid.Error(), "Use a path or glob such as design/draft.md or scratch/**.")
		}
		return nil, err
	}
	return patterns, nil
}

func (d Deps) withExcludePatterns(raw []string) (Deps, error) {
	patterns, err := ValidateExcludePatterns(raw)
	if err != nil {
		return d, err
	}
	d.ExcludePatterns = patterns
	return d, nil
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

func (d Deps) objectCache() (*clientcache.ObjectCache, error) {
	if d.ObjectCache != nil {
		return d.ObjectCache()
	}
	return nil, clibase.UserError("cache_unavailable", "object cache is not configured", "")
}

func (d Deps) worktreeHost(app clibase.App) worktree.Host {
	var h worktree.Host
	if d.WorktreeHost != nil {
		h = d.WorktreeHost()
	} else {
		h = worktree.Host{
			Dir:         app.Cwd(),
			Home:        app.HomeDir(),
			Stdout:      app.Stdout(),
			Stderr:      app.Stderr(),
			AuthContext: d.authContext,
			Cwd:         app.Cwd,
			HomeDir:     func() (string, error) { return app.HomeDir(), nil },
			ObjectCache: d.ObjectCache,
		}
	}
	if len(d.ExcludePatterns) > 0 {
		h.ExcludePatterns = d.ExcludePatterns
	}
	return h
}

func (d Deps) workspaceRoot(app clibase.App) (string, error) {
	if d.WorkspaceRoot != nil {
		return d.WorkspaceRoot()
	}
	root, err := workspace.FindRoot(app.Cwd())
	if err != nil {
		return "", clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
	}
	return root, nil
}

func (d Deps) readWorkspaceState(app clibase.App) (workspace.State, error) {
	if d.ReadWorkspaceState != nil {
		return d.ReadWorkspaceState()
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return workspace.State{}, err
	}
	var state workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return workspace.State{}, err
	}
	return state, nil
}

func (d Deps) writeWorkspaceState(app clibase.App, state workspace.State) error {
	if d.WriteWorkspaceState != nil {
		return d.WriteWorkspaceState(state)
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	return workspace.WriteJSONFile(filepath.Join(root, ".gs", "state.json"), state, 0o644)
}

func (d Deps) readBaseSnapshot(app clibase.App) (workspace.BaseSnapshot, error) {
	if d.ReadBaseSnapshot != nil {
		return d.ReadBaseSnapshot()
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return workspace.BaseSnapshot{}, err
	}
	return workspace.ReadBaseSnapshot(root)
}

func (d Deps) writeBaseSnapshot(app clibase.App, snap workspace.BaseSnapshot) error {
	if d.WriteBaseSnapshot != nil {
		return d.WriteBaseSnapshot(snap)
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	return workspace.WriteBaseSnapshot(root, snap)
}

func (d Deps) commitWorkspaceBase(app clibase.App, ws workspace.Config, state workspace.State, snap workspace.BaseSnapshot) error {
	if d.CommitWorkspaceBase != nil {
		return d.CommitWorkspaceBase(ws, state, snap)
	}
	if err := d.writeBaseSnapshot(app, snap); err != nil {
		return err
	}
	ws.BaseCommitID = snap.CommitID
	state.BaseCommitID = snap.CommitID
	if root, err := d.workspaceRoot(app); err == nil {
		if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "slice.json"), ws, 0o644); err != nil {
			return err
		}
	}
	return d.writeWorkspaceState(app, state)
}

func (d Deps) readWorkspaceConflictState(app clibase.App) (workspace.ConflictState, bool, error) {
	if d.ReadWorkspaceConflictState != nil {
		return d.ReadWorkspaceConflictState()
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return workspace.ConflictState{}, false, err
	}
	var st workspace.ConflictState
	err = workspace.ReadJSONFile(filepath.Join(root, ".gs", "conflicts.json"), &st)
	if errors.Is(err, os.ErrNotExist) {
		return workspace.ConflictState{}, false, nil
	}
	if err != nil {
		return workspace.ConflictState{}, false, err
	}
	return st, len(st.Conflicts) > 0, nil
}

func (d Deps) writeWorkspaceConflictState(app clibase.App, st workspace.ConflictState) error {
	if d.WriteWorkspaceConflictState != nil {
		return d.WriteWorkspaceConflictState(st)
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	return workspace.WriteJSONFile(filepath.Join(root, ".gs", "conflicts.json"), st, 0o644)
}

func (d Deps) clearWorkspaceConflictState(app clibase.App) error {
	if d.ClearWorkspaceConflictState != nil {
		return d.ClearWorkspaceConflictState()
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	err = os.Remove(filepath.Join(root, ".gs", "conflicts.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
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
	state, err := d.readWorkspaceState(app)
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, err
	}
	return cfg, ws, state, nil
}

func (d Deps) currentLazyWorkspace() (LazyWorkspace, error) {
	if d.CurrentLazyWorkspace != nil {
		return d.CurrentLazyWorkspace()
	}
	return nil, nil
}

func (d Deps) resolveChangesetTarget(app clibase.App, requestedID string) (Target, error) {
	if d.ResolveChangesetTarget != nil {
		return d.ResolveChangesetTarget(requestedID)
	}
	requestedID = strings.TrimSpace(requestedID)
	if requestedID == "" {
		cfg, ws, state, err := d.loadLocalState(app)
		if err != nil {
			return Target{}, err
		}
		if state.CurrentChangesetID == "" {
			return Target{}, clibase.UserError("no_current_changeset", "no current changeset in workspace", "Run gs cs create first or pass a changeset id.")
		}
		return Target{
			Config:                cfg,
			Workspace:             ws,
			State:                 state,
			HasWorkspace:          true,
			ChangesetID:           state.CurrentChangesetID,
			UsingWorkspaceCurrent: true,
		}, nil
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return Target{}, err
	}
	var ws workspace.Config
	var state workspace.State
	hasWorkspace := false
	usingWorkspaceCurrent := false
	if workspaceCfg, err := app.ReadWorkspaceConfig(); err == nil {
		ws = workspaceCfg
		state, err = d.readWorkspaceState(app)
		if err != nil {
			return Target{}, err
		}
		hasWorkspace = true
		usingWorkspaceCurrent = requestedID == state.CurrentChangesetID || SameChangesetSelector(requestedID, state.CurrentChangesetID)
	} else if !clibase.IsUserErrorCode(err, "not_in_workspace") {
		return Target{}, err
	}
	return Target{
		Config:                cfg,
		Workspace:             ws,
		State:                 state,
		HasWorkspace:          hasWorkspace,
		ChangesetID:           requestedID,
		UsingWorkspaceCurrent: usingWorkspaceCurrent,
	}, nil
}

func (d Deps) withChangesetSession(app clibase.App, ctx context.Context, requestedID string, fn func(s clibase.Session, target Target) error) error {
	if d.WithChangesetSession != nil {
		return d.WithChangesetSession(ctx, requestedID, fn)
	}
	target, err := d.resolveChangesetTarget(app, requestedID)
	if err != nil {
		return err
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		return fn(s, target)
	})
}

func (d Deps) withSliceSessionOpts(app clibase.App, ctx context.Context, rawSlice string, opts SliceResolveOptions, fn func(s clibase.Session, ref *corev1.SliceRef) error) error {
	if d.WithSliceSessionOpts != nil {
		return d.WithSliceSessionOpts(ctx, rawSlice, opts, fn)
	}
	var preResolved *corev1.SliceRef
	if strings.TrimSpace(rawSlice) == "" && opts.FallbackToWorkspace {
		ws, err := app.ReadWorkspaceConfig()
		if err != nil || strings.TrimSpace(ws.Account) == "" || strings.TrimSpace(ws.Slice) == "" {
			if err != nil && !clibase.IsUserErrorCode(err, "not_in_workspace") && opts.MissingCode == "" {
				return err
			}
			return clibase.UserError(
				clibase.FirstNonEmpty(opts.MissingCode, "slice_required"),
				clibase.FirstNonEmpty(opts.MissingMessage, "--slice is required outside a workspace"),
				clibase.FirstNonEmpty(opts.MissingHint, "Pass --slice account/slice."),
			)
		}
		preResolved = &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		ref := preResolved
		if ref == nil {
			var err error
			ref, err = s.ResolveSliceRef(rawSlice, opts.FallbackToWorkspace)
			if err != nil {
				return err
			}
		}
		return fn(s, ref)
	})
}

// NewCSCommand builds `gs cs` (`gs changeset`) and all of its subcommands.
func NewCSCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csCmd := &cobra.Command{
		Use:     "cs",
		Aliases: []string{"changeset"},
		Short:   "Manage changesets: list, show, status, edit, collaborators, handoff, link, update, submit",
		RunE:    clibase.RequireSubcommand("cs"),
	}
	clibase.MarkSchemaGroup(csCmd)

	createTitle := "CLI changeset"
	createMessage := ""
	createDescription := ""
	createDescriptionFile := ""
	createAll := false
	createExclude := []string(nil)
	createSubmit := false
	createWatchTimeout := "15m"
	csCreateEmpty := EmptyChangesetOptions{}
	csCreateReview := ReviewOptions{}
	csCreateConv := ConversationAttachOptions{}
	csCreateCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a changeset from workspace edits",
		Args:  clibase.NoArgs("gs cs create [-m|--title title] [--description text] [--all] [--exclude glob]... [--submit] [--if-changed | --allow-empty] [--yes]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = createAll
			if err := csCreateConv.Validate(); err != nil {
				return err
			}
			title, err := clibase.ReconcileTitleMessageFlags(cmd, "message", createMessage, "title", createTitle)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("message") && !cmd.Flags().Changed("title") {
				title = createMessage
			}
			submit := CreateSubmitOptions{}
			if createSubmit {
				timeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", createWatchTimeout)
				if err != nil {
					return err
				}
				submit = CreateSubmitOptions{Enabled: true, Timeout: timeout}
			}
			description, err := ChangesetDescriptionFlag(app.Stdin(), createDescription, createDescriptionFile)
			if err != nil {
				return err
			}
			d, err := deps.withExcludePatterns(createExclude)
			if err != nil {
				return err
			}
			d.Conversation = csCreateConv
			return RunChangesetCreateWithOptions(app, d, cmd.Context(), *opts, title, description, submit, csCreateEmpty, csCreateReview)
		},
	}
	csCreateCmd.Flags().StringVar(&createTitle, "title", createTitle, "changeset title")
	csCreateCmd.Flags().StringVarP(&createMessage, "message", "m", createMessage, "changeset title (alias for --title)")
	csCreateCmd.Flags().StringVarP(&createDescription, "description", "d", createDescription, "changeset description (Markdown)")
	csCreateCmd.Flags().StringVar(&createDescriptionFile, "description-file", createDescriptionFile, "read the description from a file, or standard input with -")
	csCreateCmd.Flags().BoolVar(&createAll, "all", createAll, "snapshot all current workspace edits")
	csCreateCmd.Flags().StringArrayVar(&createExclude, "exclude", nil, "exclude matching path or glob from the changeset (repeatable)")
	csCreateCmd.Flags().BoolVar(&createSubmit, "submit", createSubmit, "submit the changeset once required checks pass, and wait for it to land")
	csCreateCmd.Flags().StringVar(&createWatchTimeout, "watch-timeout", createWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	csCreateEmpty.AddFlags(csCreateCmd)
	csCreateReview.AddFlags(csCreateCmd)
	csCreateConv.AddFlags(csCreateCmd)

	captureTitle := "agent changeset"
	captureNoChecks := false
	csCaptureCmd := &cobra.Command{
		Use:    "capture",
		Short:  "Capture current workspace edits as a patchset (create or update)",
		Hidden: true,
		Args:   clibase.NoArgs("gs cs capture [--title title]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunChangesetCapture(app, deps, cmd.Context(), *opts, captureTitle, captureNoChecks)
		},
	}
	csCaptureCmd.Flags().StringVar(&captureTitle, "title", captureTitle, "changeset title used when creating")
	csCaptureCmd.Flags().BoolVar(&captureNoChecks, "no-checks", captureNoChecks, "skip capture-time checks")

	csUpdateExclude := []string(nil)
	csUpdateConv := ConversationAttachOptions{}
	csUpdateCmd := &cobra.Command{
		Use:   "update",
		Short: "Create a new patchset for the current changeset",
		Args:  clibase.NoArgs("gs cs update [--exclude glob]..."),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := csUpdateConv.Validate(); err != nil {
				return err
			}
			d, err := deps.withExcludePatterns(csUpdateExclude)
			if err != nil {
				return err
			}
			d.Conversation = csUpdateConv
			return RunChangesetUpdate(app, d, cmd.Context(), *opts)
		},
	}
	csUpdateCmd.Flags().StringArrayVar(&csUpdateExclude, "exclude", nil, "exclude matching path or glob from the patchset (repeatable)")
	csUpdateConv.AddFlags(csUpdateCmd)

	csSubmitNoWatch := false
	csSubmitWaitAll := false
	csSubmitWatchTimeout := "15m"
	var csSubmitOverrideChecks []string
	csSubmitOverrideReason := ""
	csSubmitCmd := &cobra.Command{
		Use:   "submit [changeset]",
		Short: "Submit the current changeset",
		Args:  clibase.MaxArgs(1, "gs cs submit [changeset] [--no-watch] [--wait-all] [--watch-timeout 15m] [--override-check <check>] [--override-reason <reason>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", csSubmitWatchTimeout)
			if err != nil {
				return err
			}
			d := deps
			d.WaitAllChecks = csSubmitWaitAll
			d.OverrideChecks = csSubmitOverrideChecks
			d.OverrideReason = csSubmitOverrideReason
			return RunChangesetSubmit(app, d, cmd.Context(), *opts, id, !csSubmitNoWatch, watchTimeout)
		},
	}
	csSubmitCmd.Flags().BoolVar(&csSubmitNoWatch, "no-watch", csSubmitNoWatch, "return after submit is accepted without waiting for publish")
	csSubmitCmd.Flags().BoolVar(&csSubmitWaitAll, "wait-all", csSubmitWaitAll, "wait for all in-flight required checks to finish before reporting failures")
	csSubmitCmd.Flags().StringVar(&csSubmitWatchTimeout, "watch-timeout", csSubmitWatchTimeout, "maximum time to wait for required checks that have not reported, and for publish")
	csSubmitCmd.Flags().StringArrayVar(&csSubmitOverrideChecks, "override-check", nil, "account-admin override for a specific required check on this submit (repeatable)")
	csSubmitCmd.Flags().StringVar(&csSubmitOverrideReason, "override-reason", csSubmitOverrideReason, "optional audit reason recorded with --override-check")

	csStatusWatch := false
	csStatusWatchTimeout := "5m"
	csStatusCmd := &cobra.Command{
		Use:   "status [changeset]",
		Short: "Show the current changeset status",
		Args:  clibase.MaxArgs(1, "gs cs status [changeset] [--watch] [--watch-timeout 5m] [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", csStatusWatchTimeout)
			if err != nil {
				return err
			}
			return RunChangesetStatus(app, deps, cmd.Context(), *opts, id, csStatusWatch, watchTimeout)
		},
	}
	csStatusCmd.Flags().BoolVar(&csStatusWatch, "watch", csStatusWatch, "wait until the changeset reaches a terminal submitted state")
	csStatusCmd.Flags().StringVar(&csStatusWatchTimeout, "watch-timeout", csStatusWatchTimeout, "maximum time to wait for status changes")

	csShowCmd := &cobra.Command{
		Use:   "show [changeset]",
		Short: "Show changeset details",
		Args:  clibase.MaxArgs(1, "gs cs show [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetShow(app, deps, cmd.Context(), *opts, id)
		},
	}

	csLinkCmd := &cobra.Command{
		Use:   "link [changeset]",
		Short: "Print a changeset's web link, checked to exist (default: the workspace's changeset)",
		Args:  clibase.MaxArgs(1, "gs cs link [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetLink(app, deps, cmd.Context(), *opts, id)
		},
	}

	csExplainCmd := &cobra.Command{
		Use:   "explain [changeset]",
		Short: "Explain changeset validation inputs",
		Args:  clibase.MaxArgs(1, "gs cs explain [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetExplain(app, deps, cmd.Context(), *opts, id)
		},
	}

	csVersionsCmd := &cobra.Command{
		Use:     "versions [changeset]",
		Aliases: []string{"patchsets"},
		Short:   "List patchsets for a changeset",
		Args:    clibase.MaxArgs(1, "gs cs versions [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetVersions(app, deps, cmd.Context(), *opts, id)
		},
	}

	csDiffPatchset := ""
	csDiffFrom := ""
	csDiffTo := ""
	csDiffContext := 0
	csDiffNameOnly := false
	csDiffStat := false
	csDiffCmd := &cobra.Command{
		Use:   "diff [changeset]",
		Short: "Show a server-side changeset diff",
		Args:  clibase.MaxArgs(1, "gs cs diff [changeset] [--patchset n|id] [--from n|id --to n|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetDiff(app, deps, cmd.Context(), *opts, id, csDiffPatchset, csDiffFrom, csDiffTo, nil, csDiffNameOnly, csDiffStat, clibase.DiffContextFromFlag(cmd, csDiffContext))
		},
	}
	csDiffCmd.Flags().StringVar(&csDiffPatchset, "patchset", csDiffPatchset, "patchset number or id to diff against its base")
	csDiffCmd.Flags().StringVar(&csDiffFrom, "from", csDiffFrom, "patchset number or id to diff from")
	csDiffCmd.Flags().StringVar(&csDiffTo, "to", csDiffTo, "patchset number or id to diff to")
	csDiffCmd.Flags().BoolVar(&csDiffNameOnly, "name-only", csDiffNameOnly, "show only changed path names")
	csDiffCmd.Flags().BoolVar(&csDiffStat, "stat", csDiffStat, "show a compact changed-path summary")
	clibase.AddDiffContextFlag(csDiffCmd, &csDiffContext)

	csApproveCmd := &cobra.Command{
		Use:   "approve <changeset>",
		Short: "Approve the current patchset of a changeset",
		Args:  clibase.ExactArgs(1, "gs cs approve <changeset>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunChangesetApprove(app, deps, cmd.Context(), *opts, args[0])
		},
	}

	csCheckStatus := ""
	csCheckOverride := false
	csCheckReason := ""
	csCheckCmd := &cobra.Command{
		Use:   "check <changeset> <check-name>",
		Short: "Report a changeset check result",
		Args:  clibase.ExactArgs(2, "gs cs check <changeset> <check-name> --status pass|fail [--override] [--reason <text>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			d := deps
			d.CheckAdminOverride = csCheckOverride
			d.CheckOverrideReason = csCheckReason
			return RunChangesetCheck(app, d, cmd.Context(), *opts, args[0], args[1], csCheckStatus)
		},
	}
	csCheckCmd.Flags().StringVar(&csCheckStatus, "status", csCheckStatus, "check status: pass or fail")
	csCheckCmd.Flags().BoolVar(&csCheckOverride, "override", csCheckOverride, "account-admin override for a CI- or automation-gated required check on the current patchset")
	csCheckCmd.Flags().StringVar(&csCheckReason, "reason", csCheckReason, "optional audit reason recorded with --override")

	csAbandonReason := ""
	csAbandonCmd := &cobra.Command{
		Use:   "abandon [changeset]",
		Short: "Abandon a changeset",
		Args:  clibase.MaxArgs(1, "gs cs abandon [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetAbandon(app, deps, cmd.Context(), *opts, id, csAbandonReason)
		},
	}
	csAbandonCmd.Flags().StringVar(&csAbandonReason, "reason", csAbandonReason, "abandon reason")

	csListSlice := ""
	csListStatus := ""
	csListLimit := 20
	csListCmd := &cobra.Command{
		Use:   "list",
		Short: "List changesets for a slice",
		Args:  clibase.NoArgs("gs cs list [--slice slice|account:slice] [--status status]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunChangesetList(app, deps, cmd.Context(), *opts, csListSlice, csListStatus, csListLimit)
		},
	}
	csListCmd.Flags().StringVar(&csListSlice, "slice", csListSlice, "authoring slice, defaults to current workspace slice")
	csListCmd.Flags().StringVar(&csListStatus, "status", csListStatus, "status filter")
	csListCmd.Flags().IntVarP(&csListLimit, "limit", "n", csListLimit, "maximum changesets to list")

	editTitle, editMessage, editDescription, editDescriptionFile := "", "", "", ""
	csEditCmd := &cobra.Command{
		Use:   "edit [changeset]",
		Short: "Change an open changeset's title or description",
		Long: "Change the title (one line, like a commit subject) or the description (Markdown) of an open changeset: " +
			"the workspace's current one, or the one named. Together they are the message of the commit it lands as, " +
			"so they cannot be changed once it is submitted. Pass --description-file - to read the description from standard input.",
		Args: clibase.MaxArgs(1, "gs cs edit [changeset] [-m|--title title] [--description text | --description-file file]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			resolvedTitle, err := clibase.ReconcileTitleMessageFlags(cmd, "message", editMessage, "title", editTitle)
			if err != nil {
				return err
			}
			titleChanged := cmd.Flags().Changed("title") || cmd.Flags().Changed("message")
			text, err := ChangesetDescriptionFlag(app.Stdin(), editDescription, editDescriptionFile)
			if err != nil {
				return err
			}
			descriptionSet := cmd.Flags().Changed("description") || cmd.Flags().Changed("description-file")
			return RunChangesetEdit(app, deps, cmd.Context(), *opts, id, OptionalString(titleChanged, resolvedTitle), OptionalString(descriptionSet, text))
		},
	}
	csEditCmd.Flags().StringVar(&editTitle, "title", "", "the new title")
	csEditCmd.Flags().StringVarP(&editMessage, "message", "m", "", "alias for --title")
	csEditCmd.Flags().StringVar(&editDescription, "description", "", "the new description; --description '' clears it")
	csEditCmd.Flags().StringVar(&editDescriptionFile, "description-file", "", "read the new description from a file, or standard input with -")

	attachConvPatchset := ""
	attachConvHarness := ""
	attachConvTranscript := ""
	attachConvMode := ""
	attachConvFromCursor := ""
	attachConvFromStdin := false
	attachConvDryRun := false
	csAttachConvCmd := &cobra.Command{
		Use:     "attach-conversation [changeset]",
		Aliases: []string{"attach-conv"},
		Short:   "Attach the scoped coding-agent conversation slice to a patchset",
		Long: "Extract strictly the turns of your coding-agent session (Claude Code, Codex CLI, Cursor, OpenCode, or Antigravity) " +
			"that generated the target changeset patchset, scrub common credentials, and attach them with harness/version and per-reply model metadata. " +
			"In headless/remote environments without on-disk transcripts, pass --from-stdin to pipe JSON, JSONL, or Markdown directly.",
		Args: clibase.MaxArgs(1, "gs cs attach-conversation [changeset] [--patchset n|id] [--harness claude|codex|cursor|opencode|agy] [--transcript path | --from-stdin] [--mode messages|full] [--from-cursor id] [--dry-run]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunAttachConversation(app, deps, cmd.Context(), *opts, id, attachConvPatchset, attachConvHarness, attachConvTranscript, attachConvMode, attachConvFromCursor, attachConvFromStdin, attachConvDryRun)
		},
	}
	csAttachConvCmd.Flags().StringVar(&attachConvPatchset, "patchset", "", "target patchset number or id (defaults to current patchset)")
	csAttachConvCmd.Flags().StringVar(&attachConvHarness, "harness", "", "coding-agent harness: claude, codex, cursor, opencode, or agy (auto-detected if omitted)")
	csAttachConvCmd.Flags().StringVar(&attachConvTranscript, "transcript", "", "explicit path to session transcript file or OpenCode storage directory")
	csAttachConvCmd.Flags().StringVar(&attachConvMode, "mode", "", "capture verbosity: messages (default) or full")
	csAttachConvCmd.Flags().StringVar(&attachConvFromCursor, "from-cursor", "", "explicit starting event ID inside the session transcript")
	csAttachConvCmd.Flags().BoolVar(&attachConvFromStdin, "from-stdin", false, "read conversation turns (JSON, JSONL, or plain text/Markdown) from standard input")
	csAttachConvCmd.Flags().BoolVar(&attachConvDryRun, "dry-run", false, "preview the extracted conversation slice without uploading or advancing the workspace cursor")
	clibase.WithSchemaOutput[AttachConversationOutput](csAttachConvCmd)

	detachConvPatchset := ""
	csDetachConvCmd := &cobra.Command{
		Use:     "detach-conversation [changeset]",
		Aliases: []string{"detach-conv"},
		Short:   "Remove an attached coding-agent conversation from a patchset",
		Args:    clibase.MaxArgs(1, "gs cs detach-conversation [changeset] [--patchset n|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunDetachConversation(app, deps, cmd.Context(), *opts, id, detachConvPatchset)
		},
	}
	csDetachConvCmd.Flags().StringVar(&detachConvPatchset, "patchset", "", "target patchset number or id (defaults to current patchset)")
	clibase.WithSchemaOutput[DetachConversationOutput](csDetachConvCmd)

	clibase.MarkSchemaExcluded(csCreateCmd, csUpdateCmd, csSubmitCmd, csDiffCmd)
	csCmd.AddCommand(csEditCmd, csAttachConvCmd, csDetachConvCmd, collaboratorsCommand(app, opts, deps), handoffCommand(app, opts, deps))
	csCmd.AddCommand(csCreateCmd, csCaptureCmd, csUpdateCmd, csSubmitCmd, csStatusCmd, csShowCmd, csLinkCmd, csExplainCmd, csVersionsCmd, csDiffCmd, csApproveCmd, csCheckCmd, csAbandonCmd, csListCmd)

	return csCmd
}

// NewTopLevelCommands builds the top-level `gs create`, `gs modify`, and
// `gs submit` commands.
func NewTopLevelCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	createMessage := ""
	createTitle := ""
	createDescription := ""
	createDescriptionFile := ""
	createParent := ""
	createRoot := false
	createSibling := false
	createAll := false
	createExclude := []string(nil)
	createSubmit := false
	createNoVerify := false
	createLocalCI := false
	createNoLocalCI := false
	createWatchTimeout := "15m"
	createEmpty := EmptyChangesetOptions{}
	createReview := ReviewOptions{}
	createConv := ConversationAttachOptions{}
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a changeset from workspace edits",
		Long: "Create a changeset from workspace edits. With --submit, also submit it: gs create waits for " +
			"required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land. " +
			"A file's path in the changeset is its path in the workspace; no flag re-bases paths. When files would be " +
			"added to a directory that is new, gs create lists those directories first, and asks before adding " +
			"100 or more files to one (--yes skips the question); it refuses when files would repeat the slice's own path.",
		Args: clibase.NoArgs("gs create --message title [--description text] [--all] [--exclude glob]... [--local-ci | --no-local-ci] [--submit] [--no-verify] [--if-changed | --allow-empty] [--base changeset] [--sibling] [--root] [--yes]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := createConv.Validate(); err != nil {
				return err
			}
			msg, err := clibase.ReconcileTitleMessageFlags(cmd, "message", createMessage, "title", createTitle)
			if err != nil {
				return err
			}
			submit := CreateSubmitOptions{}
			if createSubmit {
				timeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", createWatchTimeout)
				if err != nil {
					return err
				}
				submit = CreateSubmitOptions{Enabled: true, Timeout: timeout}
			}
			description, err := ChangesetDescriptionFlag(app.Stdin(), createDescription, createDescriptionFile)
			if err != nil {
				return err
			}
			d, err := deps.withExcludePatterns(createExclude)
			if err != nil {
				return err
			}
			d.LocalCI = createLocalCI
			d.NoLocalCI = createNoLocalCI
			d.Conversation = createConv
			return RunStackCreateWithVerify(app, d, cmd.Context(), *opts, msg, description, createParent, createRoot, createSibling, createAll, submit, createEmpty, createReview, createNoVerify)
		},
	}
	createCmd.Flags().StringVarP(&createMessage, "message", "m", createMessage, "changeset title: one line, like a commit subject. A message of several lines is split: the first line is the title, the rest the description")
	createCmd.Flags().StringVar(&createTitle, "title", createTitle, "alias for --message")
	createCmd.Flags().StringVarP(&createDescription, "description", "d", createDescription, "changeset description (Markdown): what and why, shown on its page and, after the title, in the commit message")
	createCmd.Flags().StringVar(&createDescriptionFile, "description-file", createDescriptionFile, "read the description from a file, or from standard input with -")
	createCmd.Flags().StringVar(&createParent, "base", createParent, "base changeset id or handle")
	createCmd.Flags().BoolVar(&createRoot, "root", createRoot, "start a new dependency tree instead of stacking on the active changeset (file paths are not affected)")
	createCmd.Flags().BoolVar(&createSibling, "sibling", createSibling, "create a sibling of the active changeset")
	createCmd.Flags().BoolVar(&createAll, "all", createAll, "snapshot all current workspace edits")
	createCmd.Flags().StringArrayVar(&createExclude, "exclude", nil, "exclude matching path or glob from the changeset (repeatable)")
	createCmd.Flags().BoolVar(&createLocalCI, "local-ci", createLocalCI, "run containerized CI checks locally (.gitslice/Dockerfile) and upload results + logs with the patchset")
	createCmd.Flags().BoolVar(&createNoLocalCI, "no-local-ci", createNoLocalCI, "do not attach cached local container check results from gs ci")
	createCmd.Flags().BoolVar(&createSubmit, "submit", createSubmit, "submit the changeset once required checks pass, and wait for it to land")
	createCmd.Flags().BoolVar(&createNoVerify, "no-verify", createNoVerify, "skip local .gitslice/hooks.yaml hooks")
	createCmd.Flags().StringVar(&createWatchTimeout, "watch-timeout", createWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	createEmpty.AddFlags(createCmd)
	createReview.AddFlags(createCmd)
	createConv.AddFlags(createCmd)

	modifyMessage := ""
	modifyTitle := ""
	modifyNoRestack := false
	modifyAll := false
	modifyExclude := []string(nil)
	modifySync := false
	modifySubmit := false
	modifyNoVerify := false
	modifyLocalCI := false
	modifyNoLocalCI := false
	modifyWatchTimeout := "15m"
	modifyConv := ConversationAttachOptions{}
	modifyCmd := &cobra.Command{
		Use:   "modify",
		Short: "Create a new patchset for the active changeset",
		Long: "Create a new patchset for the active changeset from workspace edits. With --sync, sync onto the latest remote base and upload one patchset in a single step. With --submit, also submit it: " +
			"gs modify waits for required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land.",
		Args: clibase.NoArgs("gs modify [--all] [--exclude glob]... [-m title] [--local-ci | --no-local-ci] [--sync] [--no-update-dependents] [--no-verify] [--submit] [--watch-timeout 15m]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := modifyConv.Validate(); err != nil {
				return err
			}
			msg, err := clibase.ReconcileTitleMessageFlags(cmd, "message", modifyMessage, "title", modifyTitle)
			if err != nil {
				return err
			}
			var timeout time.Duration
			if modifySubmit {
				if timeout, err = clibase.ParsePositiveDurationFlag("watch-timeout", modifyWatchTimeout); err != nil {
					return err
				}
			}
			d, err := deps.withExcludePatterns(modifyExclude)
			if err != nil {
				return err
			}
			d.LocalCI = modifyLocalCI
			d.NoLocalCI = modifyNoLocalCI || (modifySubmit && !modifyLocalCI)
			d.Conversation = modifyConv
			if modifySync {
				if err := RunStackModifyWithSync(app, d, cmd.Context(), *opts, msg, modifyNoRestack, modifyAll); err != nil {
					return err
				}
			} else {
				if err := RunStackModifyWithVerify(app, d, cmd.Context(), *opts, msg, modifyNoRestack, modifyAll, modifyNoVerify); err != nil {
					return err
				}
			}
			if !modifySubmit {
				return nil
			}
			return RunStackSubmit(app, d, cmd.Context(), *opts, "", false, "", true, timeout)
		},
	}
	modifyCmd.Flags().StringVarP(&modifyMessage, "message", "m", modifyMessage, "new title for the changeset (as gs cs edit --title)")
	modifyCmd.Flags().StringVar(&modifyTitle, "title", modifyTitle, "alias for --message")
	modifyCmd.Flags().BoolVar(&modifySync, "sync", modifySync, "sync workspace onto the latest remote base and upload one patchset")
	modifyCmd.Flags().BoolVar(&modifySubmit, "submit", modifySubmit, "submit the changeset once required checks pass, and wait for it to land")
	modifyCmd.Flags().BoolVar(&modifyNoVerify, "no-verify", modifyNoVerify, "skip local .gitslice/hooks.yaml hooks")
	modifyCmd.Flags().BoolVar(&modifyLocalCI, "local-ci", modifyLocalCI, "run containerized CI checks locally (.gitslice/Dockerfile) and upload results + logs with the patchset")
	modifyCmd.Flags().BoolVar(&modifyNoLocalCI, "no-local-ci", modifyNoLocalCI, "do not attach cached local container check results from gs ci")
	modifyCmd.Flags().StringVar(&modifyWatchTimeout, "watch-timeout", modifyWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	modifyCmd.Flags().BoolVar(&modifyNoRestack, "no-update-dependents", modifyNoRestack, "do not update dependent changesets after modifying")
	modifyCmd.Flags().BoolVar(&modifyAll, "all", modifyAll, "snapshot all current workspace edits")
	modifyCmd.Flags().StringArrayVar(&modifyExclude, "exclude", nil, "exclude matching path or glob from the patchset (repeatable)")
	modifyConv.AddFlags(modifyCmd)

	submitStack := false
	submitStackAlias := false
	submitSubtree := ""
	submitNoWatch := false
	submitWaitAll := false
	submitWatchTimeout := "15m"
	var submitOverrideChecks []string
	submitOverrideReason := ""
	submitCmd := &cobra.Command{
		Use:   "submit [changeset]",
		Short: "Submit the active changeset or dependent changesets",
		Args:  clibase.MaxArgs(1, "gs submit [changeset] [--stack | --with-dependencies] [--subtree changeset] [--no-watch] [--wait-all] [--override-check <check>] [--override-reason <reason>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", submitWatchTimeout)
			if err != nil {
				return err
			}
			d := deps
			d.WaitAllChecks = submitWaitAll
			d.OverrideChecks = submitOverrideChecks
			d.OverrideReason = submitOverrideReason
			return RunStackSubmit(app, d, cmd.Context(), *opts, id, submitStack || submitStackAlias, submitSubtree, !submitNoWatch, watchTimeout)
		},
	}
	submitCmd.Flags().BoolVar(&submitStackAlias, "stack", submitStackAlias, "submit the entire stack together (alias for --with-dependencies)")
	submitCmd.Flags().BoolVar(&submitStack, "with-dependencies", submitStack, "submit dependent changesets together")
	submitCmd.Flags().StringVar(&submitSubtree, "subtree", submitSubtree, "submit one dependency subtree")
	submitCmd.Flags().BoolVar(&submitNoWatch, "no-watch", submitNoWatch, "return after submit is accepted without waiting for publish")
	submitCmd.Flags().BoolVar(&submitWaitAll, "wait-all", submitWaitAll, "wait for all in-flight required checks to finish before reporting failures")
	submitCmd.Flags().StringVar(&submitWatchTimeout, "watch-timeout", submitWatchTimeout, "maximum time to wait for required checks that have not reported, and for publish")
	submitCmd.Flags().StringArrayVar(&submitOverrideChecks, "override-check", nil, "account-admin override for a specific required check on this submit (repeatable)")
	submitCmd.Flags().StringVar(&submitOverrideReason, "override-reason", submitOverrideReason, "optional audit reason recorded with --override-check")

	return []*cobra.Command{createCmd, modifyCmd, submitCmd}
}

// recordLayerView is an optional worktree.LayerView extension implemented by
// mount.DaemonLayerView so changeset creation/modification can read BaseCommit
// without importing internal/cmd/mount.
type recordLayerView interface {
	Record() mountd.Record
}

func layerViewBaseCommit(view worktree.LayerView) string {
	if rv, ok := view.(recordLayerView); ok {
		return rv.Record().BaseCommit
	}
	return ""
}

func requireHostCallback(name string) error {
	return fmt.Errorf("changeset %s handler is not configured", name)
}

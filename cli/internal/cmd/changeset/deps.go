package changeset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	hookcontract "gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/model"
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
	// AllowSecrets calls CheckService.AllowPatchsetSecrets on the newly created,
	// updated, or landed patchset using the caller's credentials (--allow).
	AllowSecrets bool
	// AllowConflictMarkers bypasses the pre-upload merge conflict marker check
	// for files that intentionally contain conflict-marker fixtures
	// (--allow-conflict-markers).
	AllowConflictMarkers bool
	// LocalCI runs containerized local checks before uploading a patchset
	// (`gs create --local-ci` / `gs modify --local-ci`).
	LocalCI bool
	// NoLocalCI skips attaching cached local container check results (`--no-local-ci`).
	NoLocalCI bool
	// SkipLocalCIByDefault skips reusing cached local CI results when submitting/landing
	// unless LocalCI, config local_ci, or GITSLICE_LOCAL_CI explicitly requests local CI.
	SkipLocalCIByDefault bool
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

	// Workflow / CI checks integration (`capture`, `create`, `modify`, `submit`, `wait`).
	CaptureLocalAttestations            func(ctx context.Context, opts clibase.Options, ws workspace.Config, changedPaths []string) ([]*corev1.LocalCheckAttestation, error)
	ResolveLocalAttestations            func(ctx context.Context, opts clibase.Options, ws workspace.Config, cacheBaseCommitID string, cacheEdits, patchsetEdits []*corev1.FileEdit, runLocalCI, noLocalCI bool) ([]*corev1.LocalCheckAttestation, error)
	ReportFailingChecks                 func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, res *corev1.SubmitStackResponse)
	ReportSingleFailingCheck            func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, changesetID, blockedReason string)
	NewCheckDaemonWatch                 func(out io.Writer) CheckDaemonWatcher
	StartChangesetPushWakeup            func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string) (<-chan struct{}, func())
	PrintCheckVerdictLogTail            func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, verdict *corev1.CheckVerdict)
	WorkspaceRequiredChecksForChangeset func(ctx context.Context, cs *corev1.Changeset) map[string]bool
	RerunFailedChecks                   func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, cs *corev1.Changeset) (RetryFailedResult, error)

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

func parseEnvBool(raw string) (val, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// resolveEffectiveLocalCI computes whether this push/create/modify should run
// local containerized checks, skip local CI altogether, or fail-soft when
// enabled via config/env default rather than an explicit --local-ci flag.
func (d Deps) resolveEffectiveLocalCI(cfg workspace.UserConfig, submitEnabled bool) (runLocalCI, noLocalCI, bestEffort bool) {
	if d.NoLocalCI {
		return false, true, false
	}
	if d.LocalCI {
		return true, false, false
	}
	if envVal, envSet := parseEnvBool(os.Getenv("GITSLICE_LOCAL_CI")); envSet {
		if envVal {
			return true, false, true
		}
		return false, true, false
	}
	if cfg.LocalCIEnabled() {
		return true, false, true
	}
	if submitEnabled || d.SkipLocalCIByDefault {
		return false, true, false
	}
	return false, false, false
}

func (d Deps) resolveLocalAttestations(
	app clibase.App,
	ctx context.Context,
	opts clibase.Options,
	cfg workspace.UserConfig,
	ws workspace.Config,
	cacheBaseCommitID string,
	cacheEdits []*corev1.FileEdit,
	patchsetEdits []*corev1.FileEdit,
	submitEnabled bool,
) ([]*corev1.LocalCheckAttestation, error) {
	if d.ResolveLocalAttestations == nil {
		return nil, nil
	}
	runLocalCI, noLocalCI, bestEffort := d.resolveEffectiveLocalCI(cfg, submitEnabled)
	atts, err := d.ResolveLocalAttestations(ctx, opts, ws, cacheBaseCommitID, cacheEdits, patchsetEdits, runLocalCI, noLocalCI)
	if err != nil {
		if bestEffort {
			if !opts.Quiet && !opts.JSONOutput() {
				fmt.Fprintf(app.Stderr(), "warning: local CI skipped (%v); leaving checks to hosted CI\n", err)
			}
			return nil, nil
		}
		return nil, err
	}
	return atts, nil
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
	if d.AllowConflictMarkers {
		h.AllowConflictMarkers = true
	}
	return h
}

func (d Deps) workspaceRoot(app clibase.App) (string, error) {
	if d.WorkspaceRoot != nil {
		return d.WorkspaceRoot()
	}
	root, err := workspace.FindRoot(app.Cwd())
	if err != nil {
		return "", clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account/slice>.")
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

// allowPatchsetSecrets invokes CheckService.AllowPatchsetSecrets for the given
// changeset and patchset using the caller's credentials, preserving server-side
// RBAC and account-admin permission checks.
func allowPatchsetSecrets(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	changesetID, patchsetID string,
) (*corev1.AllowPatchsetSecretsResponse, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" {
		return nil, nil
	}
	res, err := corev1.NewCheckServiceClient(conn).AllowPatchsetSecrets(
		deps.authContext(ctx, cfg),
		&corev1.AllowPatchsetSecretsRequest{
			ChangesetId: changesetID,
			PatchsetId:  patchsetID,
		},
	)
	if err != nil {
		return nil, err
	}
	if !opts.Quiet && !opts.JSONOutput() {
		label := clibase.FirstNonEmpty(model.ShortChangesetID(changesetID), changesetID)
		rerunCount := len(res.GetRetriggeredRunIds())
		if rerunCount > 0 {
			fmt.Fprintf(app.Stdout(), "allowed secrets for %s (re-triggered %d workflow run(s))\n", label, rerunCount)
		} else {
			fmt.Fprintf(app.Stdout(), "allowed secrets for %s\n", label)
		}
	}
	return res, nil
}

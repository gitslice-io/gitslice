package checkpoint

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
)

var forkMountRunner ForkMountFunc

// SetForkMountRunnerForTest overrides the mount runner used by RunFork and
// returns a restore function.
func SetForkMountRunnerForTest(fn ForkMountFunc) func() {
	prev := forkMountRunner
	forkMountRunner = fn
	return func() {
		forkMountRunner = prev
	}
}

func runForkMount(deps Deps, ctx context.Context, opts clibase.Options, sliceArg, dirArg, workspaceID string) error {
	if forkMountRunner != nil {
		return forkMountRunner(ctx, opts, sliceArg, dirArg, workspaceID)
	}
	if deps.MountFork == nil {
		return clibase.UserError("unsupported", "mount fork is not configured", "")
	}
	return deps.MountFork(ctx, opts, sliceArg, dirArg, workspaceID)
}

func requireLazyWorkspace(app clibase.App, deps Deps, command string) (*LazyHandle, workspace.Config, error) {
	if deps.CurrentLazyWorkspace == nil {
		return nil, workspace.Config{}, clibase.UserError("unsupported", "lazy workspace lookup is not configured", "")
	}
	lw, err := deps.CurrentLazyWorkspace(app.Cwd())
	if err != nil {
		return nil, workspace.Config{}, err
	}
	if lw == nil {
		return nil, workspace.Config{}, clibase.UserError("checkpoints_unsupported", command+" works in lazy workspaces (gs init --lazy, gs mount) for now", "Mount the slice with gs init --lazy <slice> <dir>.")
	}
	ws, err := app.ReadWorkspaceConfig()
	return lw, ws, err
}

// RunCheckpoint executes `gs checkpoint [-m message]`.
func RunCheckpoint(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, message string) error {
	lw, ws, err := requireLazyWorkspace(app, deps, "gs checkpoint")
	if err != nil {
		return err
	}
	cp, _, err := TakeCheckpoint(app, deps, ctx, lw, ws, message, false)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, Summary(cp))
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "checkpoint %d: %s; gs rewind %d puts the workspace back to it\n", cp.Number, editCountText(len(cp.Edits)), cp.Number)
	}
	return nil
}

// RunCheckpointList executes `gs checkpoint list`.
func RunCheckpointList(app clibase.App, deps Deps, opts clibase.Options) error {
	lw, _, err := requireLazyWorkspace(app, deps, "gs checkpoint list")
	if err != nil {
		return err
	}
	all, err := ListCheckpoints(deps, lw.ID)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		out := make([]SummaryOutput, 0, len(all))
		for _, cp := range all {
			out = append(out, Summary(cp))
		}
		return app.WriteJSONOutput(opts, ListOutput{Checkpoints: out})
	}
	if len(all) == 0 {
		fmt.Fprintln(app.Stdout(), "no checkpoints yet; gs checkpoint saves one")
		return nil
	}
	baseCommit := lw.EffectiveBaseCommit()
	for i := len(all) - 1; i >= 0; i-- {
		cp := all[i]
		label := cp.Message
		if label == "" {
			label = "(no message)"
		}
		base := ""
		if cp.BaseCommit != baseCommit {
			base = " (older base; gs fork it)"
		}
		fmt.Fprintf(app.Stdout(), "%d\t%s\t%s\t%s%s\n", cp.Number, cp.CreatedAt, editCountText(len(cp.Edits)), label, base)
	}
	return nil
}

// Summary converts a checkpoint Record into its structured JSON summary.
func Summary(cp Record) SummaryOutput {
	return SummaryOutput{
		Number:     cp.Number,
		CreatedAt:  cp.CreatedAt,
		Message:    cp.Message,
		Auto:       cp.Auto,
		BaseCommit: cp.BaseCommit,
		Edits:      len(cp.Edits),
	}
}

func editCountText(n int) string {
	if n == 1 {
		return "1 edit"
	}
	return fmt.Sprintf("%d edits", n)
}

// RunRewind puts the workspace back to a checkpoint: the newest one that
// differs from now, unless one is named. What it replaces is checkpointed
// first, so a rewind can itself be undone.
func RunRewind(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector string) error {
	lw, ws, err := requireLazyWorkspace(app, deps, "gs rewind")
	if err != nil {
		return err
	}
	if deps.FetchEditsSnapshot == nil || deps.ComputeReportedEdits == nil || deps.LazyRemote == nil || deps.LazyCheckpointEditsDiff == nil || deps.SwitchLazyWorkspaceWithDiff == nil {
		return clibase.UserError("unsupported", "rewind dependencies are not configured", "")
	}
	all, err := ListCheckpoints(deps, lw.ID)
	if err != nil {
		return err
	}
	baseCommit := lw.EffectiveBaseCommit()
	var (
		target     Record
		editsSnap  any
		reported   *ReportedEdits
		switchOpts SwitchOptions
	)
	if strings.TrimSpace(selector) != "" {
		if target, err = FindCheckpointIn(all, selector); err != nil {
			return err
		}
		if target.BaseCommit != baseCommit {
			return clibase.UserError("checkpoint_on_older_base", fmt.Sprintf("checkpoint %d was taken on an older base, before the workspace moved (gs sync)", target.Number), fmt.Sprintf("Open it in a new workspace: gs fork %d <dir>.", target.Number))
		}
		editsSnap, err = deps.FetchEditsSnapshot(lw)
		if err != nil {
			return err
		}
		reported, err = deps.ComputeReportedEdits(ctx, lw, ws, editsSnap)
		if err != nil {
			return err
		}
		reportedPaths := reportedPathsMap(reported)
		switchOpts = SwitchOptions{
			EditsSnap:                 editsSnap,
			ReportedEditPaths:         reportedPaths,
			ReportedPayload:           reportedPayload(reported),
			ExistingCheckpoints:       all,
			ExistingCheckpointsLoaded: true,
			SkipAutoCheckpoint:        false,
		}
	} else {
		editsSnap, err = deps.FetchEditsSnapshot(lw)
		if err != nil {
			return err
		}
		reported, err = deps.ComputeReportedEdits(ctx, lw, ws, editsSnap)
		if err != nil {
			return err
		}
		current, _, allAfter, err := TakeCheckpointWithState(app, deps, ctx, lw, ws, "before gs rewind", true, all, true, reported)
		if err != nil {
			return err
		}
		found := false
		for i := len(allAfter) - 1; i >= 0; i-- {
			cp := allAfter[i]
			if cp.BaseCommit == baseCommit && !SameEdits(cp.Edits, current.Edits) {
				target, found = cp, true
				break
			}
		}
		if !found {
			return clibase.UserError("no_checkpoint_to_rewind_to", "no earlier checkpoint on this base differs from the workspace now", "gs checkpoint list shows them; gs fork <n> <dir> opens one taken on an older base.")
		}
		if target.BaseCommit != baseCommit {
			return clibase.UserError("checkpoint_on_older_base", fmt.Sprintf("checkpoint %d was taken on an older base, before the workspace moved (gs sync)", target.Number), fmt.Sprintf("Open it in a new workspace: gs fork %d <dir>.", target.Number))
		}
		// We already took the "before gs rewind" checkpoint above.
		reportedPaths := reportedPathsMap(reported)
		switchOpts = SwitchOptions{
			EditsSnap:                 editsSnap,
			ReportedEditPaths:         reportedPaths,
			ReportedPayload:           reportedPayload(reported),
			ExistingCheckpoints:       allAfter,
			ExistingCheckpointsLoaded: true,
			SkipAutoCheckpoint:        true,
		}
	}
	cfg, conn, err := deps.LazyRemote()
	if err != nil {
		return err
	}
	if conn != nil {
		defer conn.Close()
	}
	diff, err := deps.LazyCheckpointEditsDiff(ctx, conn, cfg, ws, lw, nil, target.Edits)
	if err != nil {
		return err
	}
	if err := deps.SwitchLazyWorkspaceWithDiff(ctx, lw, ws, nil, diff, switchOpts); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, Summary(target))
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "rewound to checkpoint %d (%s); what was here is a checkpoint too, gs checkpoint list shows it\n", target.Number, editCountText(len(target.Edits)))
	}
	return nil
}

func reportedPathsMap(reported *ReportedEdits) map[string]bool {
	if reported == nil {
		return map[string]bool{}
	}
	paths := make(map[string]bool, len(reported.Edits))
	for _, edit := range reported.Edits {
		paths[edit.GetPath()] = true
	}
	return paths
}

// RunFork mounts a new lazy workspace at dir showing a checkpoint, on the
// base it was taken on.
func RunFork(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector, dir string) error {
	lw, _, err := requireLazyWorkspace(app, deps, "gs fork")
	if err != nil {
		return err
	}
	cp, err := FindCheckpoint(deps, lw.ID, selector)
	if err != nil {
		return err
	}
	var abs string
	if filepath.IsAbs(dir) {
		abs, err = filepath.Abs(dir)
	} else {
		abs, err = filepath.Abs(filepath.Join(app.Cwd(), dir))
	}
	if err != nil {
		return err
	}
	quiet := opts
	quiet.Quiet = true
	existedBefore := false
	if deps.LazyWorkspaceAt != nil {
		_, existedBefore = deps.LazyWorkspaceAt(abs)
	}
	if !existedBefore {
		if deps.isMounted(abs) {
			return clibase.UserError("already_mounted", abs+" is already a mount point", "Run gs mount list, or gs unmount "+abs+" first.")
		}
		if deps.CheckMountDir != nil {
			if err := deps.CheckMountDir(abs); err != nil {
				return err
			}
		}
		rec, base, err := prepareForkMountRecord(app, deps, ctx, lw, cp, abs)
		if err != nil {
			return err
		}
		cleanup := true
		defer func() {
			if !cleanup {
				return
			}
			if deps.isMounted(abs) && deps.UnmountLazyWorkspace != nil {
				_ = deps.UnmountLazyWorkspace(rec)
			}
			_ = os.RemoveAll(deps.mountStateDir(rec.ID))
		}()
		if err := runForkMount(deps, ctx, quiet, "", abs, rec.ID); err != nil {
			return err
		}
		fw, err := deps.CurrentLazyWorkspace(abs)
		if err != nil || fw == nil {
			return fmt.Errorf("the fork mounted at %s but gs cannot open it: %v", abs, err)
		}
		fw.Manifest = base
		if len(cp.Edits) > 0 {
			ws, err := readWorkspaceConfigAt(app, deps, abs)
			if err != nil {
				return err
			}
			cfg, conn, err := deps.LazyRemote()
			if err != nil {
				return err
			}
			if conn != nil {
				defer conn.Close()
			}
			diff, err := deps.LazyCheckpointEditsDiff(ctx, conn, cfg, ws, fw, base, cp.Edits)
			if err != nil {
				return err
			}
			if err := deps.SwitchLazyWorkspaceWithDiff(ctx, fw, ws, nil, diff, SwitchOptions{SkipAutoCheckpoint: true}); err != nil {
				return err
			}
		}
		cleanup = false
		return writeForkOutput(app, opts, cp, abs)
	}

	if err := runForkMount(deps, ctx, quiet, lw.Rec.Account+":"+lw.Rec.Slice, abs, ""); err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if !cleanup {
			return
		}
		if deps.LazyWorkspaceAt != nil {
			if rec, ok := deps.LazyWorkspaceAt(abs); ok && deps.UnmountLazyWorkspace != nil {
				_ = deps.UnmountLazyWorkspace(rec)
				return
			}
		}
		if deps.isMounted(abs) {
			_ = deps.forceUnmount(abs)
		}
	}()
	fw, err := deps.CurrentLazyWorkspace(abs)
	if err != nil || fw == nil {
		return fmt.Errorf("the fork mounted at %s but gs cannot open it: %v", abs, err)
	}
	cfg, conn, err := deps.LazyRemote()
	if err != nil {
		return err
	}
	if conn != nil {
		defer conn.Close()
	}
	var (
		base       *lazyfs.Manifest
		switchBase *lazyfs.Manifest
	)
	if cp.BaseCommit == fw.EffectiveBaseCommit() {
		if base, err = loadHandleManifest(deps, fw); err != nil {
			return err
		}
	} else if copiedBase, ok := copyLocalManifestToWorkspace(deps, lw, fw.ID, cp.BaseCommit); ok {
		base = copiedBase
		switchBase = copiedBase
	} else {
		if base, err = lazyListingAt(deps, ctx, conn, cfg, fw, cp.BaseCommit); err != nil {
			return err
		}
		switchBase = base
	}
	ws, err := readWorkspaceConfigAt(app, deps, abs)
	if err != nil {
		return err
	}
	origBaseCommit := ws.BaseCommitID
	diff, err := deps.LazyCheckpointEditsDiff(ctx, conn, cfg, ws, fw, base, cp.Edits)
	if err != nil {
		return err
	}
	if err := deps.SwitchLazyWorkspaceWithDiff(ctx, fw, ws, switchBase, diff, SwitchOptions{}); err != nil {
		return err
	}
	if base.CommitID() != lw.EffectiveBaseCommit() || base.CommitID() != origBaseCommit {
		if err := commitWorkspaceBaseAt(deps, abs, ws, workspace.State{BaseCommitID: base.CommitID()}, ManifestSnapshot(base)); err != nil {
			return err
		}
	}
	cleanup = false
	return writeForkOutput(app, opts, cp, abs)
}

func loadHandleManifest(deps Deps, lw *LazyHandle) (*lazyfs.Manifest, error) {
	if lw.Manifest != nil {
		return lw.Manifest, nil
	}
	if deps.LoadManifest == nil {
		return nil, clibase.UserError("unsupported", "manifest loader is not configured", "")
	}
	m, err := deps.LoadManifest(lw.Rec)
	if err != nil {
		return nil, err
	}
	lw.Manifest = m
	return m, nil
}

func lazyListingAt(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, lw *LazyHandle, commitID string) (*lazyfs.Manifest, error) {
	if deps.LazyListingAt != nil {
		return deps.LazyListingAt(ctx, conn, cfg, lw, commitID)
	}
	if commitID == lw.EffectiveBaseCommit() {
		return loadHandleManifest(deps, lw)
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	if deps.ReceiveCheckoutListingAt == nil {
		return nil, clibase.UserError("unsupported", "checkout listing callback is not configured", "")
	}
	checkout, err := deps.ReceiveCheckoutListingAt(deps.authContext(ctx, cfg), conn, lw.Rec.Ref(), commitID, cache)
	if err != nil {
		return nil, err
	}
	entries := mountd.ManifestEntries(checkout.Entries)
	manifest, err := lazyfs.NewManifest(checkout.CommitID, entries)
	if err != nil {
		return nil, err
	}
	if err := deps.writeManifest(deps.mountManifestPath(lw.ID, checkout.CommitID), entries); err != nil {
		return nil, err
	}
	return manifest, nil
}

func commitWorkspaceBaseAt(deps Deps, dir string, ws workspace.Config, state workspace.State, snapshot workspace.BaseSnapshot) error {
	if deps.CommitWorkspaceBase != nil {
		return deps.CommitWorkspaceBase(dir, ws, state, snapshot)
	}
	root, err := workspace.FindRoot(dir)
	if err != nil {
		return translateWorkspaceError(err)
	}
	commitID := clibase.FirstNonEmpty(snapshot.CommitID, state.BaseCommitID, ws.BaseCommitID)
	if commitID != "" {
		ws.BaseCommitID = commitID
		state.BaseCommitID = commitID
		snapshot.CommitID = commitID
	}
	if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "slice.json"), ws, 0o644); err != nil {
		return err
	}
	if err := workspace.WriteBaseSnapshot(root, snapshot); err != nil {
		return err
	}
	return workspace.WriteJSONFile(filepath.Join(root, ".gs", "state.json"), state, 0o644)
}

func writeForkOutput(app clibase.App, opts clibase.Options, cp Record, abs string) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, ForkOutput{
			SummaryOutput: Summary(cp),
			MountPath:     abs,
		})
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "forked checkpoint %d into a new lazy workspace at %s (%s on base %s); gs unmount %s to stop\n", cp.Number, abs, editCountText(len(cp.Edits)), ShortCommitLabel(cp.BaseCommit), abs)
	}
	return nil
}

// localManifestPathForCommit returns the local manifest file path in lw for
// commitID if it exists on disk.
func localManifestPathForCommit(deps Deps, lw *LazyHandle, commitID string) (string, bool) {
	if commitID == "" {
		return "", false
	}
	p := deps.mountManifestPath(lw.ID, commitID)
	if _, err := os.Stat(p); err == nil {
		return p, true
	}
	if commitID == lw.Rec.BaseCommit {
		legacy := filepath.Join(deps.mountStateDir(lw.ID), "manifest")
		if _, err := os.Stat(legacy); err == nil {
			return legacy, true
		}
	}
	return "", false
}

// copyLocalManifestToWorkspace copies a cached manifest-<commitID> from lw into
// targetID's state directory and returns the parsed manifest if available.
func copyLocalManifestToWorkspace(deps Deps, lw *LazyHandle, targetID, commitID string) (*lazyfs.Manifest, bool) {
	srcPath, ok := localManifestPathForCommit(deps, lw, commitID)
	if !ok {
		return nil, false
	}
	base, err := mountd.ReadManifest(srcPath, commitID)
	if err != nil {
		return nil, false
	}
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, false
	}
	if err := workspace.WriteAtomicFile(deps.mountManifestPath(targetID, commitID), raw, 0o600); err != nil {
		return nil, false
	}
	return base, true
}

// prepareForkMountRecord creates a new lazy mount record directly at
// cp.BaseCommit, reusing lw's local manifest-<cp.BaseCommit> when available on
// disk or fetching the listing directly at cp.BaseCommit without first mounting
// slice HEAD.
func prepareForkMountRecord(app clibase.App, deps Deps, ctx context.Context, lw *LazyHandle, cp Record, abs string) (rec mountd.Record, base *lazyfs.Manifest, err error) {
	id, err := mountd.NewID()
	if err != nil {
		return rec, nil, err
	}
	stateDir := deps.mountStateDir(id)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return rec, nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(stateDir)
		}
	}()

	if localBase, ok := copyLocalManifestToWorkspace(deps, lw, id, cp.BaseCommit); ok {
		serverAddr := lw.Rec.ServerAddr
		if serverAddr == "" {
			if cfg, cfgErr := app.ReadUserConfig(); cfgErr == nil {
				serverAddr = cfg.ServerAddr
			}
		}
		rec = mountd.Record{
			ID:             id,
			Account:        lw.Rec.Account,
			Slice:          lw.Rec.Slice,
			MountPath:      abs,
			ServerAddr:     serverAddr,
			BaseCommit:     localBase.CommitID(),
			Files:          mountd.ManifestFileCount(localBase),
			CreatedAt:      time.Now().UTC().Format(time.RFC3339),
			SliceID:        lw.Rec.SliceID,
			DefinitionHash: lw.Rec.DefinitionHash,
			IncludedPaths:  append([]string(nil), lw.Rec.IncludedPaths...),
			ConversationID: lw.Rec.ConversationID,
		}
		if deps.WriteMountRecord == nil || deps.WriteLazyWorkspaceState == nil {
			return rec, nil, clibase.UserError("unsupported", "mount record writers are not configured", "")
		}
		if err = deps.WriteMountRecord(rec); err != nil {
			return rec, nil, err
		}
		if err = deps.WriteLazyWorkspaceState(rec, localBase); err != nil {
			return rec, nil, err
		}
		return rec, localBase, nil
	}

	cfg, err := app.ReadUserConfig()
	if err != nil {
		return rec, nil, err
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return rec, nil, err
	}
	if conn != nil {
		defer conn.Close()
	}
	callCtx := deps.authContext(ctx, cfg)
	cache, err := deps.objectCache()
	if err != nil {
		return rec, nil, err
	}
	if deps.ReceiveCheckoutListingAt == nil {
		return rec, nil, clibase.UserError("unsupported", "checkout listing callback is not configured", "")
	}
	var checkout *CheckoutListing
	if err = mountd.RetryUnavailable(callCtx, deps.listingRetryBackoff(), func() (err error) {
		checkout, err = deps.ReceiveCheckoutListingAt(callCtx, conn, lw.Rec.Ref(), cp.BaseCommit, cache)
		return err
	}); err != nil {
		return rec, nil, err
	}
	entries := mountd.ManifestEntries(checkout.Entries)
	base, err = lazyfs.NewManifest(checkout.CommitID, entries)
	if err != nil {
		return rec, nil, err
	}
	if err = deps.writeManifest(deps.mountManifestPath(id, checkout.CommitID), entries); err != nil {
		return rec, nil, err
	}
	files := 0
	for _, entry := range entries {
		if entry.Kind != lazyfs.KindDir {
			files++
		}
	}
	rec = mountd.Record{
		ID:             id,
		Account:        checkout.Slice.GetRef().GetAccount(),
		Slice:          checkout.Slice.GetRef().GetSlice(),
		MountPath:      abs,
		ServerAddr:     cfg.ServerAddr,
		BaseCommit:     checkout.CommitID,
		Files:          files,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		SliceID:        checkout.Slice.GetId(),
		DefinitionHash: checkout.Slice.GetDefinitionHash(),
		IncludedPaths:  checkout.Slice.GetDefinition().GetIncludedPaths(),
		ConversationID: lw.Rec.ConversationID,
	}
	if deps.WriteMountRecord == nil || deps.WriteLazyWorkspaceState == nil {
		return rec, nil, clibase.UserError("unsupported", "mount record writers are not configured", "")
	}
	if err = deps.WriteMountRecord(rec); err != nil {
		return rec, nil, err
	}
	if err = deps.WriteLazyWorkspaceState(rec, base); err != nil {
		return rec, nil, err
	}
	return rec, base, nil
}

// ShortCommitLabel truncates a commit ID (stripping any "sha256:" prefix) to 12 chars.
func ShortCommitLabel(commit string) string {
	trimmed := strings.TrimPrefix(commit, "sha256:")
	if len(trimmed) > 12 {
		trimmed = trimmed[:12]
	}
	return trimmed
}

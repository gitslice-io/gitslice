package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"

	"gitslice.io/gitslice/client/lazyfs"
)

var forkMountRunner func(r Runner, ctx context.Context, opts commandOptions, sliceArg, dirArg, workspaceID string) error

func runForkMount(r Runner, ctx context.Context, opts commandOptions, sliceArg, dirArg, workspaceID string) error {
	if forkMountRunner != nil {
		return forkMountRunner(r, ctx, opts, sliceArg, dirArg, workspaceID)
	}
	return r.runMount(ctx, opts, sliceArg, dirArg, workspaceID, false, false, nil, nil, "")
}

func (r Runner) requireLazyWorkspace(command string) (*lazyWorkspace, WorkspaceConfig, error) {
	lw, err := r.currentLazyWorkspace()
	if err != nil {
		return nil, WorkspaceConfig{}, err
	}
	if lw == nil {
		return nil, WorkspaceConfig{}, userError("checkpoints_unsupported", command+" works in lazy workspaces (gs init --lazy, gs mount) for now", "Mount the slice with gs init --lazy <slice> <dir>.")
	}
	ws, err := r.readWorkspaceConfig()
	return lw, ws, err
}

func (r Runner) runCheckpoint(ctx context.Context, opts commandOptions, message string) error {
	lw, ws, err := r.requireLazyWorkspace("gs checkpoint")
	if err != nil {
		return err
	}
	cp, _, err := r.takeCheckpoint(ctx, lw, ws, message, false)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, checkpointSummary(cp))
	}
	if !opts.Quiet {
		fmt.Fprintf(r.Stdout, "checkpoint %d: %s; gs rewind %d puts the workspace back to it\n", cp.Number, editCountText(len(cp.Edits)), cp.Number)
	}
	return nil
}

func (r Runner) runCheckpointList(opts commandOptions) error {
	lw, _, err := r.requireLazyWorkspace("gs checkpoint list")
	if err != nil {
		return err
	}
	all, err := r.checkpoints(lw.ID)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		out := make([]map[string]any, 0, len(all))
		for _, cp := range all {
			out = append(out, checkpointSummary(cp))
		}
		return r.writeJSONOutput(opts, map[string]any{"checkpoints": out})
	}
	if len(all) == 0 {
		fmt.Fprintln(r.Stdout, "no checkpoints yet; gs checkpoint saves one")
		return nil
	}
	for i := len(all) - 1; i >= 0; i-- {
		cp := all[i]
		label := cp.Message
		if label == "" {
			label = "(no message)"
		}
		base := ""
		if cp.BaseCommit != lw.BaseCommit() {
			base = " (older base; gs fork it)"
		}
		fmt.Fprintf(r.Stdout, "%d\t%s\t%s\t%s%s\n", cp.Number, cp.CreatedAt, editCountText(len(cp.Edits)), label, base)
	}
	return nil
}

func checkpointSummary(cp checkpointRecord) map[string]any {
	return map[string]any{"number": cp.Number, "created_at": cp.CreatedAt, "message": cp.Message, "auto": cp.Auto, "base_commit": cp.BaseCommit, "edits": len(cp.Edits)}
}

func editCountText(n int) string {
	if n == 1 {
		return "1 edit"
	}
	return fmt.Sprintf("%d edits", n)
}

// runRewind puts the workspace back to a checkpoint: the newest one that
// differs from now, unless one is named. What it replaces is checkpointed
// first, so a rewind can itself be undone.
func (r Runner) runRewind(ctx context.Context, opts commandOptions, selector string) error {
	lw, ws, err := r.requireLazyWorkspace("gs rewind")
	if err != nil {
		return err
	}
	all, err := r.checkpoints(lw.ID)
	if err != nil {
		return err
	}
	var (
		target     checkpointRecord
		editsSnap  *lazyEditsSnapshot
		reported   *workspaceEdits
		switchOpts lazySwitchOptions
	)
	if strings.TrimSpace(selector) != "" {
		if target, err = findCheckpointIn(all, selector); err != nil {
			return err
		}
		if target.BaseCommit != lw.BaseCommit() {
			return userError("checkpoint_on_older_base", fmt.Sprintf("checkpoint %d was taken on an older base, before the workspace moved (gs sync)", target.Number), fmt.Sprintf("Open it in a new workspace: gs fork %d <dir>.", target.Number))
		}
		editsSnap, err = lw.FetchEditsSnapshot()
		if err != nil {
			return err
		}
		reported, err = reportedEditsFromSnapshot(ctx, lw, ws, editsSnap)
		if err != nil {
			return err
		}
		reportedPaths := make(map[string]bool, len(reported.edits))
		for _, edit := range reported.edits {
			reportedPaths[edit.Path] = true
		}
		switchOpts = lazySwitchOptions{
			EditsSnap:                 editsSnap,
			ReportedEditPaths:         reportedPaths,
			ReportedPayload:           reported,
			ExistingCheckpoints:       all,
			ExistingCheckpointsLoaded: true,
			SkipAutoCheckpoint:        false,
		}
	} else {
		editsSnap, err = lw.FetchEditsSnapshot()
		if err != nil {
			return err
		}
		reported, err = reportedEditsFromSnapshot(ctx, lw, ws, editsSnap)
		if err != nil {
			return err
		}
		current, _, allAfter, err := r.takeCheckpointWithState(ctx, lw, ws, "before gs rewind", true, all, true, reported)
		if err != nil {
			return err
		}
		found := false
		for i := len(allAfter) - 1; i >= 0; i-- {
			cp := allAfter[i]
			if cp.BaseCommit == lw.BaseCommit() && !sameCheckpointEdits(cp.Edits, current.Edits) {
				target, found = cp, true
				break
			}
		}
		if !found {
			return userError("no_checkpoint_to_rewind_to", "no earlier checkpoint on this base differs from the workspace now", "gs checkpoint list shows them; gs fork <n> <dir> opens one taken on an older base.")
		}
		if target.BaseCommit != lw.BaseCommit() {
			return userError("checkpoint_on_older_base", fmt.Sprintf("checkpoint %d was taken on an older base, before the workspace moved (gs sync)", target.Number), fmt.Sprintf("Open it in a new workspace: gs fork %d <dir>.", target.Number))
		}
		// We already took the "before gs rewind" checkpoint above.
		reportedPaths := make(map[string]bool, len(reported.edits))
		for _, edit := range reported.edits {
			reportedPaths[edit.Path] = true
		}
		switchOpts = lazySwitchOptions{
			EditsSnap:                 editsSnap,
			ReportedEditPaths:         reportedPaths,
			ReportedPayload:           reported,
			ExistingCheckpoints:       allAfter,
			ExistingCheckpointsLoaded: true,
			SkipAutoCheckpoint:        true,
		}
	}
	cfg, conn, err := r.lazyRemote()
	if err != nil {
		return err
	}
	defer conn.Close()
	diff, err := r.lazyCheckpointEditsDiff(ctx, conn, cfg, ws, lw, nil, target.Edits)
	if err != nil {
		return err
	}
	if err := r.switchLazyWorkspaceWithDiff(ctx, lw, ws, nil, diff, switchOpts); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, checkpointSummary(target))
	}
	if !opts.Quiet {
		fmt.Fprintf(r.Stdout, "rewound to checkpoint %d (%s); what was here is a checkpoint too, gs checkpoint list shows it\n", target.Number, editCountText(len(target.Edits)))
	}
	return nil
}

// runFork mounts a new lazy workspace at dir showing a checkpoint, on the
// base it was taken on.
func (r Runner) runFork(ctx context.Context, opts commandOptions, selector, dir string) error {
	lw, _, err := r.requireLazyWorkspace("gs fork")
	if err != nil {
		return err
	}
	cp, err := r.findCheckpoint(lw.ID, selector)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(filepath.Join(r.cwd(), dir))
	if filepath.IsAbs(dir) {
		abs, err = filepath.Abs(dir)
	}
	if err != nil {
		return err
	}
	quiet := opts
	quiet.Quiet = true
	_, existedBefore := r.lazyWorkspaceAt(abs)
	if !existedBefore {
		if isMounted(abs) {
			return userError("already_mounted", abs+" is already a mount point", "Run gs mount list, or gs unmount "+abs+" first.")
		}
		if err := checkMountDir(abs); err != nil {
			return err
		}
		rec, base, err := r.prepareForkMountRecord(ctx, lw, cp, abs)
		if err != nil {
			return err
		}
		cleanup := true
		defer func() {
			if !cleanup {
				return
			}
			if isMounted(abs) {
				_ = r.unmountLazyWorkspace(rec)
			}
			_ = os.RemoveAll(r.mountStateDir(rec.ID))
		}()
		if err := runForkMount(r, ctx, quiet, "", abs, rec.ID); err != nil {
			return err
		}
		forked := r
		forked.Dir = abs
		fw, err := forked.currentLazyWorkspace()
		if err != nil || fw == nil {
			return fmt.Errorf("the fork mounted at %s but gs cannot open it: %v", abs, err)
		}
		fw.Manifest = base
		if len(cp.Edits) > 0 {
			ws, err := forked.readWorkspaceConfig()
			if err != nil {
				return err
			}
			cfg, conn, err := forked.lazyRemote()
			if err != nil {
				return err
			}
			defer conn.Close()
			diff, err := forked.lazyCheckpointEditsDiff(ctx, conn, cfg, ws, fw, base, cp.Edits)
			if err != nil {
				return err
			}
			if err := forked.switchLazyWorkspaceWithDiff(ctx, fw, ws, nil, diff, lazySwitchOptions{SkipAutoCheckpoint: true}); err != nil {
				return err
			}
		}
		cleanup = false
		return r.writeForkOutput(opts, cp, abs)
	}

	if err := runForkMount(r, ctx, quiet, lw.Rec.Account+":"+lw.Rec.Slice, abs, ""); err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if !cleanup {
			return
		}
		if rec, ok := r.lazyWorkspaceAt(abs); ok {
			_ = r.unmountLazyWorkspace(rec)
		} else if isMounted(abs) {
			_ = forceUnmount(abs)
		}
	}()
	forked := r
	forked.Dir = abs
	fw, err := forked.currentLazyWorkspace()
	if err != nil || fw == nil {
		return fmt.Errorf("the fork mounted at %s but gs cannot open it: %v", abs, err)
	}
	cfg, conn, err := forked.lazyRemote()
	if err != nil {
		return err
	}
	defer conn.Close()
	var (
		base       *lazyfs.Manifest
		switchBase *lazyfs.Manifest
	)
	if cp.BaseCommit == fw.BaseCommit() {
		if base, err = fw.BaseManifest(); err != nil {
			return err
		}
	} else if copiedBase, ok := r.copyLocalManifestToWorkspace(lw, fw.ID, cp.BaseCommit); ok {
		base = copiedBase
		switchBase = copiedBase
	} else {
		if base, err = forked.lazyListingAt(ctx, conn, cfg, fw, cp.BaseCommit); err != nil {
			return err
		}
		switchBase = base
	}
	ws, err := forked.readWorkspaceConfig()
	if err != nil {
		return err
	}
	origBaseCommit := ws.BaseCommitID
	diff, err := forked.lazyCheckpointEditsDiff(ctx, conn, cfg, ws, fw, base, cp.Edits)
	if err != nil {
		return err
	}
	if err := forked.switchLazyWorkspaceWithDiff(ctx, fw, ws, switchBase, diff, lazySwitchOptions{}); err != nil {
		return err
	}
	if base.CommitID() != lw.BaseCommit() || base.CommitID() != origBaseCommit {
		if err := forked.commitWorkspaceBase(ws, WorkspaceState{BaseCommitID: base.CommitID()}, manifestSnapshot(base)); err != nil {
			return err
		}
	}
	cleanup = false
	return r.writeForkOutput(opts, cp, abs)
}

func (r Runner) writeForkOutput(opts commandOptions, cp checkpointRecord, abs string) error {
	if opts.JSONOutput() {
		out := checkpointSummary(cp)
		out["mount_path"] = abs
		return r.writeJSONOutput(opts, out)
	}
	if !opts.Quiet {
		fmt.Fprintf(r.Stdout, "forked checkpoint %d into a new lazy workspace at %s (%s on base %s); gs unmount %s to stop\n", cp.Number, abs, editCountText(len(cp.Edits)), shortCommitLabel(cp.BaseCommit), abs)
	}
	return nil
}

// localManifestPathForCommit returns the local manifest file path in lw for
// commitID if it exists on disk.
func (r Runner) localManifestPathForCommit(lw *lazyWorkspace, commitID string) (string, bool) {
	if commitID == "" {
		return "", false
	}
	p := r.mountManifestPath(lw.ID, commitID)
	if _, err := os.Stat(p); err == nil {
		return p, true
	}
	if commitID == lw.Rec.BaseCommit {
		legacy := filepath.Join(r.mountStateDir(lw.ID), "manifest")
		if _, err := os.Stat(legacy); err == nil {
			return legacy, true
		}
	}
	return "", false
}

// copyLocalManifestToWorkspace copies a cached manifest-<commitID> from lw into
// targetID's state directory and returns the parsed manifest if available.
func (r Runner) copyLocalManifestToWorkspace(lw *lazyWorkspace, targetID, commitID string) (*lazyfs.Manifest, bool) {
	srcPath, ok := r.localManifestPathForCommit(lw, commitID)
	if !ok {
		return nil, false
	}
	base, err := readManifest(srcPath, commitID)
	if err != nil {
		return nil, false
	}
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, false
	}
	if err := writeAtomicFile(r.mountManifestPath(targetID, commitID), raw, 0o600); err != nil {
		return nil, false
	}
	return base, true
}

// prepareForkMountRecord creates a new lazy mount record directly at
// cp.BaseCommit, reusing lw's local manifest-<cp.BaseCommit> when available on
// disk or fetching the listing directly at cp.BaseCommit without first mounting
// slice HEAD.
func (r Runner) prepareForkMountRecord(ctx context.Context, lw *lazyWorkspace, cp checkpointRecord, abs string) (rec mountRecord, base *lazyfs.Manifest, err error) {
	id, err := newMountID()
	if err != nil {
		return rec, nil, err
	}
	stateDir := r.mountStateDir(id)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return rec, nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(stateDir)
		}
	}()

	if localBase, ok := r.copyLocalManifestToWorkspace(lw, id, cp.BaseCommit); ok {
		serverAddr := lw.Rec.ServerAddr
		if serverAddr == "" {
			if cfg, cfgErr := r.readUserConfig(); cfgErr == nil {
				serverAddr = cfg.ServerAddr
			}
		}
		rec = mountRecord{
			ID:             id,
			Account:        lw.Rec.Account,
			Slice:          lw.Rec.Slice,
			MountPath:      abs,
			ServerAddr:     serverAddr,
			BaseCommit:     localBase.CommitID(),
			Files:          manifestFileCount(localBase),
			CreatedAt:      time.Now().UTC().Format(time.RFC3339),
			SliceID:        lw.Rec.SliceID,
			DefinitionHash: lw.Rec.DefinitionHash,
			IncludedPaths:  append([]string(nil), lw.Rec.IncludedPaths...),
			ConversationID: lw.Rec.ConversationID,
		}
		if err = r.writeMountRecord(rec); err != nil {
			return rec, nil, err
		}
		if err = r.writeLazyWorkspaceState(rec, localBase); err != nil {
			return rec, nil, err
		}
		return rec, localBase, nil
	}

	cfg, conn, callCtx, err := r.authenticatedConn(ctx)
	if err != nil {
		return rec, nil, err
	}
	defer conn.Close()
	cache, err := r.objectCache()
	if err != nil {
		return rec, nil, err
	}
	var checkout *receivedCheckout
	if err = retryUnavailable(callCtx, listingRetryBackoff, func() (err error) {
		checkout, err = receiveCheckoutListingAt(callCtx, conn, lw.Rec.Ref(), cp.BaseCommit, cache)
		return err
	}); err != nil {
		return rec, nil, err
	}
	entries := manifestEntries(checkout.entries)
	base, err = lazyfs.NewManifest(checkout.commitID, entries)
	if err != nil {
		return rec, nil, err
	}
	if err = writeManifest(r.mountManifestPath(id, checkout.commitID), entries); err != nil {
		return rec, nil, err
	}
	files := 0
	for _, entry := range entries {
		if entry.Kind != lazyfs.KindDir {
			files++
		}
	}
	rec = mountRecord{
		ID:             id,
		Account:        checkout.slice.GetRef().GetAccount(),
		Slice:          checkout.slice.GetRef().GetSlice(),
		MountPath:      abs,
		ServerAddr:     cfg.ServerAddr,
		BaseCommit:     checkout.commitID,
		Files:          files,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		SliceID:        checkout.slice.GetId(),
		DefinitionHash: checkout.slice.GetDefinitionHash(),
		IncludedPaths:  checkout.slice.GetDefinition().GetIncludedPaths(),
		ConversationID: lw.Rec.ConversationID,
	}
	if err = r.writeMountRecord(rec); err != nil {
		return rec, nil, err
	}
	if err = r.writeLazyWorkspaceState(rec, base); err != nil {
		return rec, nil, err
	}
	return rec, base, nil
}

// lazyRemote is the connection a lazy workspace command uses to read what the
// cache lacks: made without waiting, so a rewind works offline when the cache
// has everything.
func (r Runner) lazyRemote() (UserConfig, *grpc.ClientConn, error) {
	cfg, err := r.readUserConfig()
	if err != nil {
		return cfg, nil, err
	}
	conn, err := r.dialServerLazy(context.Background(), cfg.ServerAddr)
	return cfg, conn, err
}

func shortCommitLabel(commit string) string {
	trimmed := strings.TrimPrefix(commit, "sha256:")
	if len(trimmed) > 12 {
		trimmed = trimmed[:12]
	}
	return trimmed
}

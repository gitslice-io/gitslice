package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/internal/mountd"
)

type mountRunOptions struct {
	sliceArg            string
	dirArg              string
	workspaceID         string
	foreground          bool
	debug               bool
	readOnly            *bool
	prefetch            []string
	redirects           []string
	agentConversationID string
	backend             *string
	lazyTree            *bool
	changesetArg        string
	ensure              bool
}

func parseMountFlagRedirects(raw []string) ([]mountd.Redirect, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]mountd.Redirect, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, item := range raw {
		norm, err := mountd.NormalizeRedirectPath(item)
		if err != nil {
			return nil, userError("invalid_redirect_path", "invalid --redirect path "+item+": "+err.Error(), "Use a clean mount-relative path, such as 'acme/app/target' (not /, .., or .gs).")
		}
		if seen[norm] {
			continue
		}
		if err := mountd.CheckRedirectOverlap(out, norm); err != nil {
			return nil, userError("invalid_redirect_path", err.Error(), "Remove overlapping --redirect paths.")
		}
		seen[norm] = true
		out = append(out, mountd.Redirect{Path: norm, Type: mountd.RedirectTypeAuto})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func mergeMountRedirects(rec mountRecord, requested []mountd.Redirect) ([]mountd.Redirect, []mountd.Redirect, bool, error) {
	if len(requested) == 0 {
		return rec.Redirects, nil, false, nil
	}
	merged := append([]mountd.Redirect(nil), rec.Redirects...)
	existing := make(map[string]bool, len(merged))
	for _, r := range merged {
		existing[r.Path] = true
	}
	var added []mountd.Redirect
	for _, cand := range requested {
		validated, err := mountd.ValidateRedirect(rec, cand)
		if err != nil {
			return nil, nil, false, userError("invalid_redirect_path", err.Error(), "Use a clean mount-relative path, such as 'acme/app/target'.")
		}
		if err := mountd.CheckRedirectOverlap(merged, validated.Path); err != nil {
			return nil, nil, false, userError("invalid_redirect_path", err.Error(), "Remove the overlapping redirect first.")
		}
		if existing[validated.Path] {
			continue
		}
		existing[validated.Path] = true
		merged = append(merged, validated)
		added = append(added, validated)
	}
	if len(added) == 0 {
		return rec.Redirects, nil, false, nil
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Path < merged[j].Path })
	return merged, added, true, nil
}

func isLazyTreeEnv(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(getenv("GS_LAZY_TREE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (r Runner) runMount(ctx context.Context, opts commandOptions, sliceArg, dirArg, workspaceID string, foreground, debug bool, readOnly *bool, prefetch []string, agentConversationID string) error {
	return r.runMountWithOptions(ctx, opts, mountRunOptions{
		sliceArg:            sliceArg,
		dirArg:              dirArg,
		workspaceID:         workspaceID,
		foreground:          foreground,
		debug:               debug,
		readOnly:            readOnly,
		prefetch:            prefetch,
		agentConversationID: agentConversationID,
	})
}

func (r Runner) runMountWithOptions(ctx context.Context, opts commandOptions, cfg mountRunOptions) (err error) {
	sliceArg, dirArg, workspaceID := cfg.sliceArg, cfg.dirArg, cfg.workspaceID
	foreground, debug, readOnly, prefetch, agentConversationID := cfg.foreground, cfg.debug, cfg.readOnly, cfg.prefetch, cfg.agentConversationID
	if cfg.ensure && foreground {
		return userError("invalid_args", "--ensure cannot be used with --foreground", "Remove --foreground to ensure a background mount.")
	}
	for _, pattern := range prefetch {
		if !doublestar.ValidatePattern(pattern) {
			return userError("invalid_args", "invalid --prefetch pattern "+pattern, "Use a glob relative to the mount, such as 'acme/app/**/*.go'.")
		}
	}
	requestedRedirects, err := parseMountFlagRedirects(cfg.redirects)
	if err != nil {
		return err
	}
	var normalizedBackend *string
	if cfg.backend != nil {
		b, bErr := mountd.NormalizeMountBackend(*cfg.backend)
		if bErr != nil {
			return bErr
		}
		normalizedBackend = &b
	}
	if !filepath.IsAbs(dirArg) {
		dirArg = filepath.Join(r.cwd(), dirArg)
	}
	dir, err := filepath.Abs(dirArg)
	if err != nil {
		return err
	}
	// Refuse a directory that cannot be mounted before anything is created, so
	// a refusal leaves no workspace behind.
	mounted := isMounted(dir)
	if !mounted {
		if err := checkMountDir(dir); err != nil {
			return err
		}
	}
	wantLazyTree := (cfg.lazyTree != nil && *cfg.lazyTree) || isLazyTreeEnv(r.Getenv)
	rec, created, target, err := r.mountRecordForWithChangeset(ctx, sliceArg, dir, workspaceID, strings.TrimSpace(agentConversationID), strings.TrimSpace(cfg.changesetArg), wantLazyTree, !opts.Quiet && !opts.JSONOutput())
	if err != nil {
		return err
	}
	if created {
		// A workspace this call made has no edits: if it cannot be mounted, it
		// is not worth keeping in gs mount list.
		defer func() {
			if err != nil {
				_ = os.RemoveAll(r.mountStateDir(rec.ID))
			}
		}()
	}
	prevMountPath := rec.MountPath
	if mounted {
		// Only treat dir as a stale mount of rec if rec was already mounted at
		// dir (and is not newly created); never force-unmount an unrelated mount.
		if created || prevMountPath != dir {
			return userError("already_mounted", dir+" is already a mount point", "Run gs mount list, or gs unmount "+dir+" first.")
		}
		if status, statusErr := r.callMountDaemon(rec.ID, mountControlRequest{Op: "status"}); statusErr == nil || foreground {
			if cfg.ensure && statusErr == nil && !foreground {
				if len(requestedRedirects) > 0 {
					merged, added, _, mergeErr := mergeMountRedirects(rec, requestedRedirects)
					if mergeErr != nil {
						return mergeErr
					}
					for _, cand := range added {
						candCopy := cand
						reply, applyErr := r.callMountDaemon(rec.ID, mountControlRequest{Op: "redirect_apply", Redirect: &candCopy})
						if applyErr != nil {
							return applyErr
						}
						if reply.Error != "" {
							return userError("redirect_failed", reply.Error, "Check gs mount redirect list.")
						}
					}
					rec.Redirects = merged
				}
				return r.writeMountOutput(opts, rec, target, &status, true)
			}
			return userError("already_mounted", dir+" is already a mount point", "Run gs mount list, or gs unmount "+dir+" first.")
		}
		// The daemon is gone and left its mount behind ("transport endpoint
		// is not connected"): tear down any bind redirects, clear it and serve
		// the workspace again. Its local layer is on disk, edits included.
		mountd.TeardownRecordBindMounts(rec)
		if err := forceUnmount(dir); err != nil {
			return userError("stale_mount", "a dead mount is left at "+dir+": "+err.Error(), "Run fusermount3 -u "+dir+" and try again.")
		}
	}
	if err := prepareMountDir(dir); err != nil {
		return err
	}
	recChanged := false
	if rec.MountPath != dir {
		rec.MountPath = dir
		recChanged = true
	}
	if readOnly != nil && *readOnly != rec.ReadOnly {
		rec.ReadOnly = *readOnly
		recChanged = true
	}
	if prefetch != nil {
		rec.Prefetch = prefetch
		recChanged = true
	}
	if len(requestedRedirects) > 0 {
		merged, _, changed, mergeErr := mergeMountRedirects(rec, requestedRedirects)
		if mergeErr != nil {
			return mergeErr
		}
		if changed {
			rec.Redirects = merged
			recChanged = true
		}
	}
	if normalizedBackend != nil && *normalizedBackend != rec.Backend {
		rec.Backend = *normalizedBackend
		recChanged = true
	}
	if cfg.lazyTree != nil && *cfg.lazyTree != rec.LazyTree {
		rec.LazyTree = *cfg.lazyTree
		recChanged = true
	}
	if recChanged {
		if err := r.writeMountRecord(rec); err != nil {
			return err
		}
	}
	if foreground {
		return r.serveMount(ctx, rec, debug, func() {
			if !opts.Quiet && !opts.JSONOutput() {
				fmt.Fprintf(r.stderr(), "mounted %s:%s at %s; serving until gs unmount\n", rec.Account, rec.Slice, dir)
			}
		})
	}
	if !opts.Quiet && !opts.JSONOutput() {
		fmt.Fprintf(r.stderr(), "mounting %s:%s (%d files) at %s...\n", rec.Account, rec.Slice, rec.Files, dir)
	}
	if err := r.attachViaSupervisor(rec); err != nil {
		return err
	}
	if target != nil {
		sub := r
		sub.Dir = rec.MountPath
		if err := sub.applyInitChangesetToLazyWorkspace(ctx, rec, target); err != nil {
			return err
		}
	}
	var liveStatus *mountControlReply
	if opts.JSONOutput() {
		if got, statusErr := r.callMountDaemon(rec.ID, mountControlRequest{Op: "status"}); statusErr == nil {
			liveStatus = &got
		}
	}
	return r.writeMountOutput(opts, rec, target, liveStatus, false)
}

func (r Runner) writeMountOutput(opts commandOptions, rec mountRecord, target *initChangesetTarget, liveStatus *mountControlReply, alreadyMounted bool) error {
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, r.buildMountJSONPayload(rec, target, liveStatus, alreadyMounted))
	}
	if !opts.Quiet {
		mode := "edits stay on this machine until gs create"
		if rec.ReadOnly {
			mode = "read-only"
		}
		verb := "mounted"
		if alreadyMounted {
			verb = "already mounted"
		}
		fmt.Fprintf(r.Stdout, "%s %s:%s at %s (%d files, fetched on first read; %s)\n", verb, rec.Account, rec.Slice, rec.MountPath, rec.Files, mode)
		if target != nil {
			fmt.Fprintf(r.Stdout, "active changeset: %s\n", firstNonEmpty(displayChangesetID(target.cs), target.cs.Id))
			if target.cs.StackId != "" {
				fmt.Fprintf(r.Stdout, "dependencies: %s\n", target.cs.StackId)
			}
		}
		fmt.Fprintf(r.Stdout, "workspace %s; gs unmount %s to stop\n", rec.ID, rec.MountPath)
	}
	return nil
}

func (r Runner) buildMountJSONPayload(rec mountRecord, target *initChangesetTarget, liveStatus *mountControlReply, alreadyMounted bool) map[string]any {
	backend := firstNonEmpty(rec.Backend, mountd.BackendAuto)
	if liveStatus != nil && liveStatus.Backend != "" {
		backend = liveStatus.Backend
	}
	payload := map[string]any{
		"kind":           "lazy",
		"root":           rec.MountPath,
		"id":             rec.ID,
		"ref":            rec.Account + ":" + rec.Slice,
		"workspace":      rec.Account + ":" + rec.Slice,
		"slice_ref":      rec.Account + "/" + rec.Slice,
		"mount_path":     rec.MountPath,
		"base_commit":    rec.BaseCommit,
		"base_commit_id": rec.BaseCommit,
		"files":          rec.Files,
		"backend":        backend,
	}
	if rec.SliceID != "" {
		payload["slice_id"] = rec.SliceID
	}
	if len(rec.IncludedPaths) > 0 {
		payload["included_paths"] = rec.IncludedPaths
		if where := workspaceFilesLocation(rec.IncludedPaths); where != "" {
			payload["files_under"] = where
		}
	}
	if rec.ReadOnly {
		payload["read_only"] = true
	}
	if rec.LazyTree {
		payload["lazy_tree"] = true
	}
	if alreadyMounted {
		payload["already_mounted"] = true
	}
	if redirects := mountRedirectPaths(rec.Redirects); len(redirects) > 0 {
		payload["redirects"] = redirects
	}
	if target != nil {
		payload["changeset_id"] = target.cs.Id
		if handle := displayChangesetID(target.cs); handle != "" {
			payload["changeset_handle"] = handle
		}
		if target.cs.CurrentPatchsetId != "" {
			payload["patchset_id"] = target.cs.CurrentPatchsetId
		}
		if target.cs.StackId != "" {
			payload["stack_id"] = target.cs.StackId
		}
	} else {
		var wsState WorkspaceState
		if err := readJSONFile(filepath.Join(r.mountGsDir(rec.ID), "state.json"), &wsState); err == nil {
			if wsState.CurrentChangesetID != "" {
				payload["changeset_id"] = wsState.CurrentChangesetID
			}
			if wsState.CurrentPatchsetID != "" {
				payload["patchset_id"] = wsState.CurrentPatchsetID
			}
			if wsState.ActiveStackID != "" {
				payload["stack_id"] = wsState.ActiveStackID
			}
		}
	}
	if guides := discoverWorkspaceAgentGuidesAt(rec.MountPath, rec.IncludedPaths); len(guides) > 0 {
		payload["agent_guides"] = guides
	}
	if ancGuides := listLocalAncestorAgentGuides(r.mountGsDir(rec.ID)); len(ancGuides) > 0 {
		payload["ancestor_agent_guides"] = ancGuides
	}
	if agentCfgs := discoverWorkspaceAgentConfigsAt(rec.MountPath, rec.IncludedPaths); len(agentCfgs) > 0 {
		payload["agent_configs"] = agentCfgs
	}
	return payload
}

func (r Runner) applyInitChangesetToLazyWorkspace(ctx context.Context, rec mountRecord, target *initChangesetTarget) error {
	userCfg, conn, _, err := r.authenticatedConn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	ws := WorkspaceConfig{
		Account:        rec.Account,
		Slice:          rec.Slice,
		SliceID:        rec.SliceID,
		DefinitionHash: rec.DefinitionHash,
		IncludedPaths:  rec.IncludedPaths,
		BaseCommitID:   rec.BaseCommit,
		ConversationID: rec.ConversationID,
	}
	ancestorEdits, err := r.resolveStackAncestorEdits(ctx, conn, userCfg, rec.BaseCommit, target.stack, target.cs.Id)
	if err != nil {
		return err
	}
	lw := &lazyWorkspace{r: r, rec: rec, root: rec.MountPath}
	diff, err := r.lazyFileEditsDiff(ctx, conn, userCfg, ws, lw, nil, ancestorEdits)
	if err != nil {
		return err
	}
	if err := r.switchLazyWorkspaceWithDiff(ctx, lw, ws, nil, diff, lazySwitchOptions{skipAutoCheckpoint: true}); err != nil {
		return err
	}
	gsDir := r.mountGsDir(rec.ID)
	wsState := WorkspaceState{
		BaseCommitID:       rec.BaseCommit,
		ActiveStackID:      target.cs.StackId,
		CurrentChangesetID: target.cs.Id,
		CurrentPatchsetID:  target.cs.CurrentPatchsetId,
	}
	if err := writeJSONFile(filepath.Join(gsDir, "state.json"), wsState, 0o644); err != nil {
		return err
	}
	if target.cs.StackId != "" {
		_ = writeJSONFile(filepath.Join(gsDir, "dependency-tree.json"), target.stack, 0o644)
	}
	return nil
}

// mountRecordForWithChangeset returns the workspace to mount at dir: the one
// named, the one last mounted at dir, or a new one for the slice.
func (r Runner) mountRecordForWithChangeset(ctx context.Context, sliceArg, dir, workspaceID, conversationID, changesetArg string, lazyTree, progress bool) (rec mountRecord, created bool, target *initChangesetTarget, err error) {
	if workspaceID != "" {
		found, err := r.readMountRecord(workspaceID)
		if err != nil {
			return rec, false, nil, userError("not_a_lazy_workspace", "no lazy workspace "+workspaceID, "Run gs mount list.")
		}
		if found.MountPath != "" && found.MountPath != dir {
			if isMounted(found.MountPath) {
				return rec, false, nil, userError("already_mounted", "lazy workspace "+found.ID+" is already mounted at "+found.MountPath, "Run gs unmount "+found.MountPath+" before mounting it at another path.")
			}
			if _, err := r.callMountDaemon(found.ID, mountControlRequest{Op: "status"}); err == nil {
				return rec, false, nil, userError("already_mounted", "lazy workspace "+found.ID+" is already mounted at "+found.MountPath, "Run gs unmount "+found.MountPath+" before mounting it at another path.")
			}
		}
		records, err := r.mountRecords()
		if err != nil {
			return rec, false, nil, err
		}
		for _, existing := range records {
			if existing.MountPath == dir && existing.ID != found.ID {
				return rec, false, nil, userError("mount_path_in_use", dir+" belongs to the lazy workspace of "+existing.Account+":"+existing.Slice, "Use another directory, or discard the other workspace first.")
			}
		}
		return found, false, nil, nil
	}
	records, err := r.mountRecords()
	if err != nil {
		return rec, false, nil, err
	}
	for _, existing := range records {
		if existing.MountPath == dir {
			if sliceArg != "" && !strings.EqualFold(strings.ReplaceAll(sliceArg, "/", ":"), existing.Account+":"+existing.Slice) && !strings.EqualFold(sliceArg, existing.Slice) {
				return rec, false, nil, userError("mount_path_in_use", dir+" belongs to the lazy workspace of "+existing.Account+":"+existing.Slice, "Use another directory, or gs mount "+existing.Account+":"+existing.Slice+" "+dir+" to re-attach it.")
			}
			return existing, false, nil, nil
		}
	}
	if sliceArg == "" && changesetArg == "" {
		return rec, false, nil, userError("slice_required", "no lazy workspace at "+dir, "Run gs mount <slice|account:slice> "+dir+".")
	}
	cfg, conn, callCtx, err := r.authenticatedConn(ctx)
	if err != nil {
		return rec, false, nil, err
	}
	defer conn.Close()
	target, ref, err := r.resolveInitChangesetTarget(callCtx, cfg, conn, sliceArg, changesetArg)
	if err != nil {
		return rec, false, nil, err
	}
	if progress {
		fmt.Fprintf(r.stderr(), "listing %s:%s...\n", ref.Account, ref.Slice)
	}
	checkoutCommitID := ""
	if target != nil {
		checkoutCommitID = target.baseCommitID
	}
	if lazyTree {
		var hdr *receivedCheckout
		if err = retryUnavailable(callCtx, listingRetryBackoff, func() (err error) {
			hdr, err = receiveCheckoutHeaderAt(callCtx, conn, ref, checkoutCommitID)
			return err
		}); err != nil {
			return rec, false, nil, err
		}
		loader := mountd.NewConnTreeLoader(conn, ref)
		rootEntries, listErr := loader.ListDir(callCtx, hdr.commitID, "/")
		if listErr != nil {
			return rec, false, nil, listErr
		}
		rec, created, err = r.createLazyTreeMountRecord(cfg.ServerAddr, dir, conversationID, hdr, rootEntries)
		return rec, created, target, err
	}
	cache, err := r.objectCache()
	if err != nil {
		return rec, false, nil, err
	}
	var checkout *receivedCheckout
	if err = retryUnavailable(callCtx, listingRetryBackoff, func() (err error) {
		checkout, err = receiveCheckoutListingAt(callCtx, conn, ref, checkoutCommitID, cache)
		return err
	}); err != nil {
		return rec, false, nil, err
	}
	rec, created, err = r.createMountRecord(cfg.ServerAddr, dir, conversationID, checkout)
	return rec, created, target, err
}

func (r Runner) createLazyTreeMountRecord(serverAddr, dir, conversationID string, hdr *receivedCheckout, rootEntries []lazyfs.BaseEntry) (rec mountRecord, created bool, err error) {
	manifest, err := lazyfs.NewManifest(hdr.commitID, rootEntries)
	if err != nil {
		return rec, false, err
	}
	id, err := newMountID()
	if err != nil {
		return rec, false, err
	}
	state := r.mountStateDir(id)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return rec, false, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(state)
		}
	}()
	if err := writeManifest(r.mountManifestPath(id, hdr.commitID), rootEntries); err != nil {
		return rec, false, err
	}
	files := 0
	for _, entry := range rootEntries {
		if entry.Kind != lazyfs.KindDir {
			files++
		}
	}
	rec = mountRecord{
		ID:             id,
		Account:        hdr.slice.GetRef().GetAccount(),
		Slice:          hdr.slice.GetRef().GetSlice(),
		MountPath:      dir,
		ServerAddr:     serverAddr,
		BaseCommit:     hdr.commitID,
		Files:          files,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		SliceID:        hdr.slice.GetId(),
		DefinitionHash: hdr.slice.GetDefinitionHash(),
		IncludedPaths:  hdr.slice.GetDefinition().GetIncludedPaths(),
		LazyTree:       true,
		ConversationID: conversationID,
	}
	if err = r.writeMountRecord(rec); err != nil {
		return rec, false, err
	}
	if err = r.writeLazyWorkspaceState(rec, manifest); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

func (r Runner) createMountRecord(serverAddr, dir, conversationID string, checkout *receivedCheckout) (rec mountRecord, created bool, err error) {
	entries := manifestEntries(checkout.entries)
	manifest, err := lazyfs.NewManifest(checkout.commitID, entries)
	if err != nil {
		return rec, false, err
	}
	id, err := newMountID()
	if err != nil {
		return rec, false, err
	}
	state := r.mountStateDir(id)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return rec, false, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(state)
		}
	}()
	if err := writeManifest(r.mountManifestPath(id, checkout.commitID), entries); err != nil {
		return rec, false, err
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
		MountPath:      dir,
		ServerAddr:     serverAddr,
		BaseCommit:     checkout.commitID,
		Files:          files,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		SliceID:        checkout.slice.GetId(),
		DefinitionHash: checkout.slice.GetDefinitionHash(),
		IncludedPaths:  checkout.slice.GetDefinition().GetIncludedPaths(),
		ConversationID: conversationID,
	}
	if err = r.writeMountRecord(rec); err != nil {
		return rec, false, err
	}
	if err = r.writeLazyWorkspaceState(rec, manifest); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

// listingRetryBackoff paces the retries of the listing a new mount fetches.
var listingRetryBackoff = []time.Duration{250 * time.Millisecond, 750 * time.Millisecond, 2 * time.Second}

// checkMountDir checks that dir can be mounted before anything is made for it:
// it is not inside a workspace (a gs init checkout or another mount, whose .gs
// the new mount would hide from every command run in it), and it either does
// not exist or is an empty directory.
func checkMountDir(dir string) error {
	if root, err := workspaceRootFrom(filepath.Dir(dir)); err == nil {
		return userError("already_in_workspace", "cannot mount inside the gitslice workspace at "+root, "Mount at a directory outside any workspace.")
	} else if !isUserErrorCode(err, "not_in_workspace") {
		return err
	}
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return userError("mount_dir_unusable", "cannot use "+dir+": "+err.Error(), "Mount at an empty directory.")
	case len(entries) > 0:
		return userError("mount_dir_not_empty", dir+" is not empty", "Mount at an empty directory.")
	}
	return nil
}

// prepareMountDir makes dir, or checks that it is an empty directory.
func prepareMountDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return userError("mount_dir_not_empty", dir+" is not empty", "Mount at an empty directory.")
	}
	return nil
}

func (r Runner) runUnmount(ctx context.Context, opts commandOptions, selector string) error {
	rec, err := r.findMountRecord(selector)
	if err != nil {
		return err
	}
	if !isMounted(rec.MountPath) {
		return userError("not_mounted", rec.MountPath+" is not mounted", "Its workspace is kept; gs mount list shows it.")
	}
	if err := r.unmountLazyWorkspace(rec); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, map[string]any{"id": rec.ID, "mount_path": rec.MountPath, "unmounted": true})
	}
	if !opts.Quiet {
		fmt.Fprintf(r.Stdout, "unmounted %s; the workspace is kept (gs mount %s:%s %s re-attaches it, gs workspace delete %s deletes it)\n", rec.MountPath, rec.Account, rec.Slice, rec.MountPath, rec.MountPath)
	}
	return nil
}

// unmountLazyWorkspace asks rec's daemon to unmount, or unmounts directly
// when it is gone, and waits until the mount is.
func (r Runner) unmountLazyWorkspace(rec mountRecord) error {
	if _, err := r.callMountDaemon(rec.ID, mountControlRequest{Op: "unmount"}); err != nil {
		mountd.TeardownRecordBindMounts(rec)
		if err := forceUnmount(rec.MountPath); err != nil {
			return err
		}
	}
	stillMounted := true
	for i := 0; i < 100; i++ {
		if !isMounted(rec.MountPath) {
			stillMounted = false
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if stillMounted && isMounted(rec.MountPath) {
		return userError("unmount_failed", rec.MountPath+" is still mounted", "A program may be using it (lsof +D "+rec.MountPath+"); close it and try again.")
	}
	// Wait for the daemon or supervisor to finish closing the workspace and
	// removing its control socket so an immediate gs mount can re-attach cleanly.
	for i := 0; i < 100; i++ {
		if _, err := r.callMountDaemon(rec.ID, mountControlRequest{Op: "status"}); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// lazyWorkspaceAt returns the lazy workspace last mounted at dir.
func (r Runner) lazyWorkspaceAt(dir string) (mountRecord, bool) {
	records, err := r.mountRecords()
	if err != nil {
		return mountRecord{}, false
	}
	for _, rec := range records {
		if rec.MountPath == dir {
			return rec, true
		}
	}
	return mountRecord{}, false
}

type mountListEntry struct {
	ID            string   `json:"id"`
	Ref           string   `json:"ref"`
	SliceRef      string   `json:"slice_ref"`
	MountPath     string   `json:"mount_path"`
	Mounted       bool     `json:"mounted"`
	BaseCommit    string   `json:"base_commit"`
	BaseCommitID  string   `json:"base_commit_id"`
	Files         int      `json:"files"`
	IncludedPaths []string `json:"included_paths,omitempty"`
	FilesUnder    string   `json:"files_under,omitempty"`
	Backend       string   `json:"backend,omitempty"`
	ReadOnly      bool     `json:"read_only,omitempty"`
	LazyTree      bool     `json:"lazy_tree,omitempty"`
	ChangesetID   string   `json:"changeset_id,omitempty"`
	StackID       string   `json:"stack_id,omitempty"`
	Redirects     []string `json:"redirects,omitempty"`
}

func (r Runner) runMountList(opts commandOptions) error {
	records, err := r.mountRecords()
	if err != nil {
		return err
	}
	out := make([]mountListEntry, 0, len(records))
	for _, rec := range records {
		var wsState WorkspaceState
		_ = readJSONFile(filepath.Join(r.mountGsDir(rec.ID), "state.json"), &wsState)
		out = append(out, mountListEntry{
			ID:            rec.ID,
			Ref:           rec.Account + ":" + rec.Slice,
			SliceRef:      rec.Account + "/" + rec.Slice,
			MountPath:     rec.MountPath,
			Mounted:       isMounted(rec.MountPath),
			BaseCommit:    rec.BaseCommit,
			BaseCommitID:  rec.BaseCommit,
			Files:         rec.Files,
			IncludedPaths: rec.IncludedPaths,
			FilesUnder:    workspaceFilesLocation(rec.IncludedPaths),
			Backend:       firstNonEmpty(rec.Backend, mountd.BackendAuto),
			ReadOnly:      rec.ReadOnly,
			LazyTree:      rec.LazyTree,
			ChangesetID:   wsState.CurrentChangesetID,
			StackID:       wsState.ActiveStackID,
			Redirects:     mountRedirectPaths(rec.Redirects),
		})
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, map[string]any{"workspaces": out})
	}
	if opts.Quiet {
		return nil
	}
	if len(out) == 0 {
		fmt.Fprintln(r.Stdout, "no lazy workspaces; gs mount <slice> <dir> makes one")
		return nil
	}
	for _, entry := range out {
		state := "not mounted"
		if entry.Mounted {
			state = "mounted"
		}
		fmt.Fprintf(r.Stdout, "%s  %s  %s  (%s, %d files, commit %s)\n", entry.ID, entry.Ref, entry.MountPath, state, entry.Files, shortCommit(entry.BaseCommit))
	}
	return nil
}

func shortCommit(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func (r Runner) runMountStatus(ctx context.Context, opts commandOptions, selector string) error {
	rec, err := r.findMountRecord(selector)
	if err != nil {
		return err
	}
	mounted := isMounted(rec.MountPath)
	var status *mountControlReply
	localEdits := -1
	if mounted {
		if got, err := r.callMountDaemon(rec.ID, mountControlRequest{Op: "status"}); err == nil {
			status = &got
		}
		if got, err := r.callMountDaemon(rec.ID, mountControlRequest{Op: "edits"}); err == nil {
			count := 0
			for _, edit := range got.Edits {
				if mountd.IsRedirectedPath(rec.Redirects, edit.Path) {
					continue
				}
				count++
			}
			localEdits = count
		}
	}
	if opts.JSONOutput() {
		payload := map[string]any{"id": rec.ID, "ref": rec.Account + ":" + rec.Slice, "mount_path": rec.MountPath, "mounted": mounted, "read_only": rec.ReadOnly, "base_commit": rec.BaseCommit, "files": rec.Files, "prefetch": rec.Prefetch, "daemon": status}
		if localEdits >= 0 {
			payload["local_edits"] = localEdits
		}
		return r.writeJSONOutput(opts, payload)
	}
	if opts.Quiet {
		return nil
	}
	state := "not mounted"
	switch {
	case mounted && rec.ReadOnly:
		state = "mounted read-only"
	case mounted:
		state = "mounted"
	}
	fmt.Fprintf(r.Stdout, "%s:%s at %s: %s\n", rec.Account, rec.Slice, rec.MountPath, state)
	fmt.Fprintf(r.Stdout, "workspace %s, base commit %s, %d files\n", rec.ID, shortCommit(rec.BaseCommit), rec.Files)
	if localEdits >= 0 {
		fmt.Fprintf(r.Stdout, "%d local edit(s), on this machine only until gs create (gs status lists them)\n", localEdits)
	}
	if len(rec.Prefetch) > 0 {
		fmt.Fprintf(r.Stdout, "prefetch: %s\n", strings.Join(rec.Prefetch, " "))
	}
	if status != nil {
		if status.Backend != "" {
			fmt.Fprintf(r.Stdout, "backend %s (pid %d)\n", status.Backend, status.PID)
		}
		fmt.Fprintf(r.Stdout, "opens %d, of which %d fetched; %d files (%s) fetched in all\n", status.Opens, status.Fetches, status.FetchedFiles, humanBytes(status.FetchedBytes))
		if status.Errors > 0 {
			fmt.Fprintf(r.Stdout, "errors %d, last: %s\n", status.Errors, status.LastError)
		}
	}
	return nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

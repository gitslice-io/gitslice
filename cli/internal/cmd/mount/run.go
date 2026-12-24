package mount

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
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// RunOptions holds all flags and positional parameters for `gs mount` / `gs init --lazy`.
type RunOptions struct {
	SliceArg            string
	DirArg              string
	WorkspaceID         string
	Foreground          bool
	Debug               bool
	ReadOnly            *bool
	Prefetch            []string
	Redirects           []string
	AgentConversationID string
	Backend             *string
	ChangesetArg        string
	Ensure              bool
}

// ParseFlagRedirects validates, deduplicates, checks overlap, and sorts `--redirect` flag values.
func ParseFlagRedirects(raw []string) ([]mountd.Redirect, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]mountd.Redirect, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, item := range raw {
		norm, err := mountd.NormalizeRedirectPath(item)
		if err != nil {
			return nil, clibase.UserError("invalid_redirect_path", "invalid --redirect path "+item+": "+err.Error(), "Use a clean mount-relative path, such as 'target' (not /, .., or .gs).")
		}
		if seen[norm] {
			continue
		}
		if err := mountd.CheckRedirectOverlap(out, norm); err != nil {
			return nil, clibase.UserError("invalid_redirect_path", err.Error(), "Remove overlapping --redirect paths.")
		}
		seen[norm] = true
		out = append(out, mountd.Redirect{Path: norm, Type: mountd.RedirectTypeAuto})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// MergeRedirects merges requested redirects into rec.Redirects, checking validity and overlaps.
func MergeRedirects(rec mountd.Record, requested []mountd.Redirect) ([]mountd.Redirect, []mountd.Redirect, bool, error) {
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
			return nil, nil, false, clibase.UserError("invalid_redirect_path", err.Error(), "Use a clean mount-relative path, such as 'target'.")
		}
		if err := mountd.CheckRedirectOverlap(merged, validated.Path); err != nil {
			return nil, nil, false, clibase.UserError("invalid_redirect_path", err.Error(), "Remove the overlapping redirect first.")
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

// RunMount mounts or re-attaches a lazy workspace using common positional and flag parameters.
func RunMount(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceArg, dirArg, workspaceID string, foreground, debug bool, readOnly *bool, prefetch []string, agentConversationID string) error {
	return RunMountWithOptions(app, deps, ctx, opts, RunOptions{
		SliceArg:            sliceArg,
		DirArg:              dirArg,
		WorkspaceID:         workspaceID,
		Foreground:          foreground,
		Debug:               debug,
		ReadOnly:            readOnly,
		Prefetch:            prefetch,
		AgentConversationID: agentConversationID,
	})
}

// RunMountWithOptions creates or re-attaches and mounts a lazy workspace.
func RunMountWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cfg RunOptions) (err error) {
	sliceArg, dirArg, workspaceID := cfg.SliceArg, cfg.DirArg, cfg.WorkspaceID
	foreground, debug, readOnly, prefetch, agentConversationID := cfg.Foreground, cfg.Debug, cfg.ReadOnly, cfg.Prefetch, cfg.AgentConversationID
	if cfg.Ensure && foreground {
		return clibase.UserError("invalid_args", "--ensure cannot be used with --foreground", "Remove --foreground to ensure a background mount.")
	}
	for _, pattern := range prefetch {
		if !doublestar.ValidatePattern(pattern) {
			return clibase.UserError("invalid_args", "invalid --prefetch pattern "+pattern, "Use a glob relative to the mount, such as 'src/**/*.go'.")
		}
	}
	requestedRedirects, err := ParseFlagRedirects(cfg.Redirects)
	if err != nil {
		return err
	}
	var normalizedBackend *string
	if cfg.Backend != nil {
		b, bErr := mountd.NormalizeMountBackend(*cfg.Backend)
		if bErr != nil {
			return bErr
		}
		normalizedBackend = &b
	}
	if !filepath.IsAbs(dirArg) {
		dirArg = filepath.Join(app.Cwd(), dirArg)
	}
	dir, err := filepath.Abs(dirArg)
	if err != nil {
		return err
	}
	// Refuse a directory that cannot be mounted before anything is created, so
	// a refusal leaves no workspace behind.
	mounted := IsMounted(dir)
	if !mounted {
		if err := CheckMountDir(dir); err != nil {
			return err
		}
	}
	rec, created, target, err := mountRecordForWithChangeset(app, deps, ctx, sliceArg, dir, workspaceID, strings.TrimSpace(agentConversationID), strings.TrimSpace(cfg.ChangesetArg), !opts.Quiet && !opts.JSONOutput())
	if err != nil {
		return err
	}
	if created {
		// A workspace this call made has no edits: if it cannot be mounted, it
		// is not worth keeping in gs mount list.
		defer func() {
			if err != nil {
				_ = os.RemoveAll(StateDir(app, deps, rec.ID))
			}
		}()
	}
	prevMountPath := rec.MountPath
	if mounted {
		// Only treat dir as a stale mount of rec if rec was already mounted at
		// dir (and is not newly created); never force-unmount an unrelated mount.
		if created || prevMountPath != dir {
			return clibase.UserError("already_mounted", dir+" is already a mount point", "Run gs mount list, or gs unmount "+dir+" first.")
		}
		if status, statusErr := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "status"}); statusErr == nil || foreground {
			if cfg.Ensure && statusErr == nil && !foreground {
				if len(requestedRedirects) > 0 {
					merged, added, _, mergeErr := MergeRedirects(rec, requestedRedirects)
					if mergeErr != nil {
						return mergeErr
					}
					for _, cand := range added {
						candCopy := cand
						reply, applyErr := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "redirect_apply", Redirect: &candCopy})
						if applyErr != nil {
							return applyErr
						}
						if reply.Error != "" {
							return clibase.UserError("redirect_failed", reply.Error, "Check gs mount redirect list.")
						}
					}
					rec.Redirects = merged
				}
				return writeMountOutput(app, deps, opts, rec, target, &status, true)
			}
			return clibase.UserError("already_mounted", dir+" is already a mount point", "Run gs mount list, or gs unmount "+dir+" first.")
		}
		// The daemon is gone and left its mount behind ("transport endpoint
		// is not connected"): tear down any bind redirects, clear it and serve
		// the workspace again. Its local layer is on disk, edits included.
		mountd.TeardownRecordBindMounts(rec)
		if err := ForceUnmount(dir); err != nil {
			return clibase.UserError("stale_mount", "a dead mount is left at "+dir+": "+err.Error(), "Run fusermount3 -u "+dir+" and try again.")
		}
	}
	if err := PrepareMountDir(dir); err != nil {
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
		merged, _, changed, mergeErr := MergeRedirects(rec, requestedRedirects)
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
	if recChanged {
		if err := WriteRecord(app, deps, rec); err != nil {
			return err
		}
	}
	if foreground {
		return ServeMount(app, deps, ctx, rec, debug, func() {
			if !opts.Quiet && !opts.JSONOutput() {
				fmt.Fprintf(app.Stderr(), "mounted %s/%s at %s; serving until gs unmount\n", rec.Account, rec.Slice, dir)
			}
		})
	}
	if !opts.Quiet && !opts.JSONOutput() {
		fmt.Fprintf(app.Stderr(), "mounting %s/%s (%d files) at %s...\n", rec.Account, rec.Slice, rec.Files, dir)
	}
	if err := AttachViaSupervisor(app, deps, rec); err != nil {
		return err
	}
	if target != nil {
		subApp := withCwdApp{App: app, cwd: rec.MountPath}
		if err := applyInitChangesetToLazyWorkspace(subApp, deps, ctx, rec, target); err != nil {
			return err
		}
	}
	var liveStatus *mountd.ControlReply
	if opts.JSONOutput() {
		if got, statusErr := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "status"}); statusErr == nil {
			liveStatus = &got
		}
	}
	return writeMountOutput(app, deps, opts, rec, target, liveStatus, false)
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

func writeMountOutput(app clibase.App, deps Deps, opts clibase.Options, rec mountd.Record, target *InitChangesetTarget, liveStatus *mountd.ControlReply, alreadyMounted bool) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, buildMountJSONPayload(app, deps, rec, target, liveStatus, alreadyMounted))
	}
	if !opts.Quiet {
		mode := "edits stay on this machine until gs push"
		if rec.ReadOnly {
			mode = "read-only"
		}
		verb := "mounted"
		if alreadyMounted {
			verb = "already mounted"
		}
		fmt.Fprintf(app.Stdout(), "%s %s/%s at %s (%d files, fetched on first read; %s)\n", verb, rec.Account, rec.Slice, rec.MountPath, rec.Files, mode)
		if target != nil {
			fmt.Fprintf(app.Stdout(), "active changeset: %s\n", clibase.FirstNonEmpty(displayChangesetID(target.Changeset), target.Changeset.Id))
			if target.Changeset.StackId != "" {
				fmt.Fprintf(app.Stdout(), "dependencies: %s\n", target.Changeset.StackId)
			}
		}
		fmt.Fprintf(app.Stdout(), "workspace %s; gs unmount %s to stop\n", rec.ID, rec.MountPath)
	}
	return nil
}

func buildMountJSONPayload(app clibase.App, deps Deps, rec mountd.Record, target *InitChangesetTarget, liveStatus *mountd.ControlReply, alreadyMounted bool) map[string]any {
	backend := clibase.FirstNonEmpty(rec.Backend, mountd.BackendAuto)
	if liveStatus != nil && liveStatus.Backend != "" {
		backend = liveStatus.Backend
	}
	payload := map[string]any{
		"kind":           "lazy",
		"root":           rec.MountPath,
		"id":             rec.ID,
		"ref":            rec.Account + "/" + rec.Slice,
		"workspace":      rec.Account + "/" + rec.Slice,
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
		if where := workspaceFilesLocationForRecord(rec); where != "" {
			payload["files_under"] = where
		}
	}
	if rec.Layout != "" {
		payload["layout"] = rec.Layout
	}
	if rec.RootPrefix != "" {
		payload["root_prefix"] = rec.RootPrefix
	}
	if rec.ReadOnly {
		payload["read_only"] = true
	}
	if alreadyMounted {
		payload["already_mounted"] = true
	}
	if redirects := RedirectPaths(rec.Redirects); len(redirects) > 0 {
		payload["redirects"] = redirects
	}
	if target != nil {
		payload["changeset_id"] = target.Changeset.Id
		if handle := displayChangesetID(target.Changeset); handle != "" {
			payload["changeset_handle"] = handle
		}
		if target.Changeset.CurrentPatchsetId != "" {
			payload["patchset_id"] = target.Changeset.CurrentPatchsetId
		}
		if target.Changeset.StackId != "" {
			payload["stack_id"] = target.Changeset.StackId
		}
	} else {
		var wsState workspace.State
		if err := workspace.ReadJSONFile(filepath.Join(GsDir(app, deps, rec.ID), "state.json"), &wsState); err == nil {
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
	if deps.DiscoverAgentMetadata != nil {
		meta := deps.DiscoverAgentMetadata(rec.MountPath, GsDir(app, deps, rec.ID), rec.IncludedPaths)
		if len(meta.AgentGuides) > 0 {
			payload["agent_guides"] = meta.AgentGuides
		}
		if len(meta.AncestorAgentGuides) > 0 {
			payload["ancestor_agent_guides"] = meta.AncestorAgentGuides
		}
		if len(meta.AgentConfigs) > 0 {
			payload["agent_configs"] = meta.AgentConfigs
		}
	}
	return payload
}

func applyInitChangesetToLazyWorkspace(app clibase.App, deps Deps, ctx context.Context, rec mountd.Record, target *InitChangesetTarget) error {
	userCfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	conn, err := app.DialServer(ctx, userCfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	ws := workspace.Config{
		Account:        rec.Account,
		Slice:          rec.Slice,
		SliceID:        rec.SliceID,
		DefinitionHash: rec.DefinitionHash,
		IncludedPaths:  rec.IncludedPaths,
		BaseCommitID:   rec.BaseCommit,
		Layout:         rec.Layout,
		RootPrefix:     rec.RootPrefix,
		ConversationID: rec.ConversationID,
	}
	if deps.ResolveStackAncestorEdits == nil {
		return clibase.UserError("unsupported", "stack ancestor resolution is not configured", "")
	}
	ancestorEdits, err := deps.ResolveStackAncestorEdits(ctx, conn, userCfg, rec.BaseCommit, target.Stack, target.Changeset.Id)
	if err != nil {
		return err
	}
	lw := NewLazyWorkspace(app, deps, rec, rec.MountPath)
	diff, err := LazyFileEditsDiff(deps, ctx, conn, userCfg, ws, lw, nil, ancestorEdits)
	if err != nil {
		return err
	}
	if err := SwitchLazyWorkspaceWithDiff(app, deps, ctx, lw, ws, nil, diff, SwitchOptions{}); err != nil {
		return err
	}
	gsDir := GsDir(app, deps, rec.ID)
	wsState := workspace.State{
		BaseCommitID:       rec.BaseCommit,
		ActiveStackID:      target.Changeset.StackId,
		CurrentChangesetID: target.Changeset.Id,
		CurrentPatchsetID:  target.Changeset.CurrentPatchsetId,
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "state.json"), wsState, 0o644); err != nil {
		return err
	}
	if target.Changeset.StackId != "" {
		_ = workspace.WriteJSONFile(filepath.Join(gsDir, "dependency-tree.json"), target.Stack, 0o644)
	}
	return nil
}

// mountRecordForWithChangeset returns the workspace to mount at dir: the one
// named, the one last mounted at dir, or a new one for the slice.
func mountRecordForWithChangeset(app clibase.App, deps Deps, ctx context.Context, sliceArg, dir, workspaceID, conversationID, changesetArg string, progress bool) (rec mountd.Record, created bool, target *InitChangesetTarget, err error) {
	if workspaceID != "" {
		found, err := ReadRecord(app, deps, workspaceID)
		if err != nil {
			return rec, false, nil, clibase.UserError("not_a_lazy_workspace", "no lazy workspace "+workspaceID, "Run gs mount list.")
		}
		if found.MountPath != "" && found.MountPath != dir {
			if IsMounted(found.MountPath) {
				return rec, false, nil, clibase.UserError("already_mounted", "lazy workspace "+found.ID+" is already mounted at "+found.MountPath, "Run gs unmount "+found.MountPath+" before mounting it at another path.")
			}
			if _, err := CallDaemon(app, deps, found.ID, mountd.ControlRequest{Op: "status"}); err == nil {
				return rec, false, nil, clibase.UserError("already_mounted", "lazy workspace "+found.ID+" is already mounted at "+found.MountPath, "Run gs unmount "+found.MountPath+" before mounting it at another path.")
			}
		}
		records, err := Records(app, deps)
		if err != nil {
			return rec, false, nil, err
		}
		for _, existing := range records {
			if existing.MountPath == dir && existing.ID != found.ID {
				return rec, false, nil, clibase.UserError("mount_path_in_use", dir+" belongs to the lazy workspace of "+existing.Account+"/"+existing.Slice, "Use another directory, or discard the other workspace first.")
			}
		}
		return found, false, nil, nil
	}
	records, err := Records(app, deps)
	if err != nil {
		return rec, false, nil, err
	}
	for _, existing := range records {
		if existing.MountPath == dir {
			if sliceArg != "" && !strings.EqualFold(strings.ReplaceAll(sliceArg, "/", ":"), existing.Account+":"+existing.Slice) && !strings.EqualFold(sliceArg, existing.Slice) {
				return rec, false, nil, clibase.UserError("mount_path_in_use", dir+" belongs to the lazy workspace of "+existing.Account+"/"+existing.Slice, "Use another directory, or gs mount "+existing.Account+"/"+existing.Slice+" "+dir+" to re-attach it.")
			}
			return existing, false, nil, nil
		}
	}
	if sliceArg == "" && changesetArg == "" {
		return rec, false, nil, clibase.UserError("slice_required", "no lazy workspace at "+dir, "Run gs mount <slice|account/slice> "+dir+".")
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return rec, false, nil, err
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return rec, false, nil, err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	if deps.ResolveInitChangesetTarget == nil {
		return rec, false, nil, clibase.UserError("unsupported", "slice resolution is not configured", "")
	}
	target, ref, err := deps.ResolveInitChangesetTarget(callCtx, cfg, conn, sliceArg, changesetArg)
	if err != nil {
		return rec, false, nil, err
	}
	if progress {
		fmt.Fprintf(app.Stderr(), "listing %s/%s...\n", ref.Account, ref.Slice)
	}
	checkoutCommitID := ""
	if target != nil {
		checkoutCommitID = target.BaseCommitID
	}
	headerFn := receiveCheckoutHeaderAt
	if deps.ReceiveCheckoutHeaderAt != nil {
		headerFn = deps.ReceiveCheckoutHeaderAt
	}
	var hdr *CheckoutListing
	if err = mountd.RetryUnavailable(callCtx, ListingRetryBackoff, func() (err error) {
		hdr, err = headerFn(callCtx, conn, ref, checkoutCommitID)
		return err
	}); err != nil {
		return rec, false, nil, err
	}
	includedPaths := hdr.Slice.GetDefinition().GetIncludedPaths()
	_, rootPrefix := workspace.DefaultLayout(includedPaths)
	var loaderOpts []mountd.TreeLoaderOption
	if rootPrefix != "" {
		loaderOpts = append(loaderOpts, mountd.WithTreeLoaderRootPrefix(rootPrefix))
	}
	loader := mountd.NewConnTreeLoader(conn, ref, loaderOpts...)
	rootEntries, listErr := loader.ListDir(callCtx, hdr.CommitID, "/")
	if listErr != nil {
		return rec, false, nil, listErr
	}
	rec, created, err = CreateLazyTreeMountRecord(app, deps, cfg.ServerAddr, dir, conversationID, hdr, rootEntries)
	if err == nil {
		loader.PersistCacheToDisk(filepath.Join(StateDir(app, deps, rec.ID), "dircache"))
	}
	return rec, created, target, err
}

func receiveCheckoutHeaderAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string) (*CheckoutListing, error) {
	slice, err := corev1.NewSliceServiceClient(conn).ResolveSlice(ctx, &corev1.ResolveSliceRequest{
		Ref: ref,
	})
	if err != nil {
		return nil, err
	}
	resolvedCommit := strings.TrimSpace(commitID)
	if resolvedCommit == "" {
		resolvedCommit = strings.TrimSpace(slice.GetHeadCommitId())
	}
	if resolvedCommit == "" {
		head, err := corev1.NewRepositoryServiceClient(conn).GetRef(ctx, &corev1.GetRefRequest{
			RefName: model.DefaultTargetRef,
			Slice:   ref,
		})
		if err != nil {
			return nil, err
		}
		resolvedCommit = strings.TrimSpace(head.GetCommitId())
	}
	if slice.GetDefinition() == nil || resolvedCommit == "" {
		return nil, fmt.Errorf("resolved slice header is incomplete")
	}
	return &CheckoutListing{
		Slice:    slice,
		CommitID: resolvedCommit,
	}, nil
}

// CreateLazyTreeMountRecord writes the mount record, root manifest, and .gs
// metadata for a newly initialized lazy workspace.
func CreateLazyTreeMountRecord(app clibase.App, deps Deps, serverAddr, dir, conversationID string, hdr *CheckoutListing, rootEntries []lazyfs.BaseEntry) (rec mountd.Record, created bool, err error) {
	includedPaths := hdr.Slice.GetDefinition().GetIncludedPaths()
	layout, rootPrefix := workspace.DefaultLayout(includedPaths)
	id, err := mountd.NewID()
	if err != nil {
		return rec, false, err
	}
	state := StateDir(app, deps, id)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return rec, false, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(state)
		}
	}()
	// Store global-path entries in the on-disk manifest so loadWorkspaceManifest's
	// FilterEntriesForRootPrefix works consistently with CreateMountRecord.
	globalEntries := make([]lazyfs.BaseEntry, len(rootEntries))
	for i, entry := range rootEntries {
		if rootPrefix != "" && entry.Path != rootPrefix && !strings.HasPrefix(entry.Path, rootPrefix+"/") {
			entry.Path = rootPrefix + "/" + strings.TrimPrefix(entry.Path, "/")
		}
		globalEntries[i] = entry
	}
	vfsEntries := mountd.FilterEntriesForRootPrefix(rootPrefix, globalEntries)
	manifest, err := lazyfs.NewManifest(hdr.CommitID, vfsEntries)
	if err != nil {
		return rec, false, err
	}
	if err := WriteManifest(ManifestPath(app, deps, id, hdr.CommitID), globalEntries); err != nil {
		return rec, false, err
	}
	files := int(hdr.Slice.GetEstimatedFileCount())
	if files <= 0 {
		for _, entry := range vfsEntries {
			if entry.Kind != lazyfs.KindDir {
				files++
			}
		}
	}
	rec = mountd.Record{
		ID:             id,
		Account:        hdr.Slice.GetRef().GetAccount(),
		Slice:          hdr.Slice.GetRef().GetSlice(),
		MountPath:      dir,
		ServerAddr:     serverAddr,
		BaseCommit:     hdr.CommitID,
		Files:          files,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		SliceID:        hdr.Slice.GetId(),
		DefinitionHash: hdr.Slice.GetDefinitionHash(),
		IncludedPaths:  includedPaths,
		Layout:         layout,
		RootPrefix:     rootPrefix,
		ConversationID: conversationID,
	}
	if err = WriteRecord(app, deps, rec); err != nil {
		return rec, false, err
	}
	if err = WriteLazyWorkspaceState(MountsRoot(app, deps), rec, manifest); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

// CreateMountRecord writes the mount record, manifest, and .gs metadata for a newly initialized lazy workspace.
func CreateMountRecord(app clibase.App, deps Deps, serverAddr, dir, conversationID string, checkout *CheckoutListing) (rec mountd.Record, created bool, err error) {
	entries := mountd.ManifestEntries(checkout.Entries)
	manifest, err := lazyfs.NewManifest(checkout.CommitID, entries)
	if err != nil {
		return rec, false, err
	}
	id, err := mountd.NewID()
	if err != nil {
		return rec, false, err
	}
	state := StateDir(app, deps, id)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return rec, false, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(state)
		}
	}()
	if err := WriteManifest(ManifestPath(app, deps, id, checkout.CommitID), entries); err != nil {
		return rec, false, err
	}
	files := 0
	for _, entry := range entries {
		if entry.Kind != lazyfs.KindDir {
			files++
		}
	}
	includedPaths := checkout.Slice.GetDefinition().GetIncludedPaths()
	layout, rootPrefix := workspace.DefaultLayout(includedPaths)
	rec = mountd.Record{
		ID:             id,
		Account:        checkout.Slice.GetRef().GetAccount(),
		Slice:          checkout.Slice.GetRef().GetSlice(),
		MountPath:      dir,
		ServerAddr:     serverAddr,
		BaseCommit:     checkout.CommitID,
		Files:          files,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		SliceID:        checkout.Slice.GetId(),
		DefinitionHash: checkout.Slice.GetDefinitionHash(),
		IncludedPaths:  includedPaths,
		Layout:         layout,
		RootPrefix:     rootPrefix,
		ConversationID: conversationID,
	}
	if err = WriteRecord(app, deps, rec); err != nil {
		return rec, false, err
	}
	if err = WriteLazyWorkspaceState(MountsRoot(app, deps), rec, manifest); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

// CheckMountDir checks that dir can be mounted before anything is made for it:
// it is not inside a workspace (a gs init checkout or another mount, whose .gs
// the new mount would hide from every command run in it), and it either does
// not exist or is an empty directory.
func CheckMountDir(dir string) error {
	if root, err := workspaceRootFrom(filepath.Dir(dir)); err == nil {
		return clibase.UserError("already_in_workspace", "cannot mount inside the gitslice workspace at "+root, "Mount at a directory outside any workspace.")
	} else if !clibase.IsUserErrorCode(err, "not_in_workspace") {
		return err
	}
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return clibase.UserError("mount_dir_unusable", "cannot use "+dir+": "+err.Error(), "Mount at an empty directory.")
	case len(entries) > 0:
		return clibase.UserError("mount_dir_not_empty", dir+" is not empty", "Mount at an empty directory.")
	}
	return nil
}

// PrepareMountDir makes dir, or checks that it is an empty directory.
func PrepareMountDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return clibase.UserError("mount_dir_not_empty", dir+" is not empty", "Mount at an empty directory.")
	}
	return nil
}

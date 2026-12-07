package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// DeleteOutput is what `gs workspace delete --json` prints.
type DeleteOutput struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"` // "lazy" or "checkout"
	Slice   string `json:"slice"`
	Deleted bool   `json:"deleted"`
	// Discarded is how many local edits went with it (only with --force).
	Discarded int `json:"discarded_edits"`
}

// RunDelete removes a workspace from this machine: a lazy one is unmounted,
// its state (local edits, checkpoints) deleted and its empty mount directory
// removed; a checkout's directory is removed. It refuses while the workspace
// has local edits no changeset holds, unless force says to discard them: what
// was created or submitted is on the server and is not lost.
func RunDelete(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, dirArg string, force bool) error {
	dir := strings.TrimSpace(dirArg)
	if dir == "" {
		dir = app.Cwd()
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(app.Cwd(), dir)
	}
	dir = filepath.Clean(dir)

	if deps.LazyWorkspaceAt != nil {
		if rec, ok := deps.LazyWorkspaceAt(dir); ok {
			return deleteLazyWorkspace(app, deps, ctx, opts, rec, force)
		}
	}
	root, err := workspaceRootFrom(dir)
	if err != nil {
		return err
	}
	if root != dir {
		return clibase.UserError("not_workspace_root", dir+" is inside the workspace at "+root, "Pass the workspace's own directory: gs workspace delete "+root)
	}
	return deleteCheckoutWorkspace(app, deps, ctx, opts, root, force)
}

func deleteLazyWorkspace(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, rec mountd.Record, force bool) error {
	mounted := deps.isMounted(rec.MountPath)
	edits, err := LazyWorkspaceEdits(app, deps, ctx, rec, mounted)
	if err == nil && len(edits) > 0 {
		// A lazy workspace keeps its edits in its local layer after gs
		// create: those a changeset holds are on the server.
		edits, err = unheldLazyEdits(app, deps, ctx, rec, edits)
	}
	if err != nil && !force {
		return clibase.UserError("edits_unknown", "cannot tell whether "+rec.MountPath+" has local edits: "+err.Error(), "Run gs workspace delete "+rec.MountPath+" --force to delete it anyway, discarding any.")
	}
	if len(edits) > 0 && !force {
		paths := make([]string, len(edits))
		for i, edit := range edits {
			paths[i] = edit.Path
		}
		return localEditsError(rec.MountPath, paths)
	}
	if mounted {
		if deps.UnmountLazyWorkspace == nil {
			return fmt.Errorf("lazy workspace unmount callback is not configured")
		}
		if err := deps.UnmountLazyWorkspace(rec); err != nil {
			return err
		}
	}
	if deps.MountStateDir == nil {
		return fmt.Errorf("mount state dir callback is not configured")
	}
	if err := os.RemoveAll(deps.MountStateDir(rec.ID)); err != nil {
		return err
	}
	// The mount directory itself, now that nothing is mounted on it: only if
	// it is empty, never what someone put there.
	removedDir := os.Remove(rec.MountPath) == nil || errors.Is(statErr(rec.MountPath), os.ErrNotExist)
	return reportWorkspaceDelete(app, opts, DeleteOutput{Path: rec.MountPath, Kind: "lazy", Slice: rec.Account + ":" + rec.Slice, Deleted: true, Discarded: len(edits)}, removedDir)
}

// unheldLazyEdits drops the edits that a changeset of the workspace's
// dependency tree holds, the same, in its current patchset.
func unheldLazyEdits(app clibase.App, deps Deps, ctx context.Context, rec mountd.Record, edits []lazyfs.Edit) ([]lazyfs.Edit, error) {
	if deps.MountGsDir == nil {
		return edits, nil
	}
	var state wsmeta.State
	err := wsmeta.ReadJSONFile(filepath.Join(deps.MountGsDir(rec.ID), "state.json"), &state)
	if errors.Is(err, os.ErrNotExist) || (err == nil && state.ActiveStackID == "") {
		return edits, nil
	}
	if err != nil {
		return nil, err
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return nil, err
	}
	conn, err := deps.dialServerLazy(app, ctx, cfg.ServerAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	held, err := heldEdits(app, deps, ctx, conn, cfg, state)
	if err != nil {
		return nil, err
	}
	var out []lazyfs.Edit
	for _, edit := range edits {
		if !held[editKey(&corev1.FileEdit{Op: edit.Op, Path: edit.Path, ContentHash: edit.ContentHash})] {
			out = append(out, edit)
		}
	}
	return out, nil
}

// FilterRedirectedLazyEdits drops edits under any configured mount redirection.
func FilterRedirectedLazyEdits(rec mountd.Record, edits []lazyfs.Edit) []lazyfs.Edit {
	if len(rec.Redirects) == 0 || len(edits) == 0 {
		return edits
	}
	out := make([]lazyfs.Edit, 0, len(edits))
	for _, edit := range edits {
		if mountd.IsRedirectedPath(rec.Redirects, edit.Path) {
			continue
		}
		out = append(out, edit)
	}
	return out
}

// LazyWorkspaceEdits lists a lazy workspace's local edits: from its mount
// daemon while mounted, else from its local layer on disk.
//
// Files its .gitignore files leave out (node_modules, build output) and
// configured build-output redirections are not edits, as in gs status.
func LazyWorkspaceEdits(app clibase.App, deps Deps, ctx context.Context, rec mountd.Record, mounted bool) ([]lazyfs.Edit, error) {
	if mounted {
		if deps.CallMountDaemon == nil {
			return nil, fmt.Errorf("mount daemon RPC callback is not configured")
		}
		reply, err := deps.CallMountDaemon(rec.ID, mountd.ControlRequest{Op: "edits"})
		if err == nil && reply.Error == "" {
			edits := FilterRedirectedLazyEdits(rec, reply.Edits)
			if len(edits) == 0 {
				return nil, nil
			}
			var ws wsmeta.Config
			if deps.MountGsDir == nil {
				return edits, nil
			}
			if err := wsmeta.ReadJSONFile(filepath.Join(deps.MountGsDir(rec.ID), "slice.json"), &ws); err != nil {
				return edits, nil
			}
			var isTracked func(string) bool
			if reply.BaseFilesDigest != "" {
				isTracked = func(p string) bool {
					_, ok := reply.BaseFiles[p]
					return ok
				}
			} else if deps.LoadMountManifest != nil {
				if manifest, err := deps.LoadMountManifest(rec); err == nil {
					isTracked = func(p string) bool {
						entry, ok := manifest.Lookup(p)
						return ok && entry.Kind != lazyfs.KindDir
					}
				}
			}
			return DropIgnoredLazyEditsWithTracked(ws, edits, isTracked, func(rel string) []byte {
				data, err := os.ReadFile(filepath.Join(rec.MountPath, filepath.FromSlash(rel)))
				if err != nil {
					return nil
				}
				return data
			}), nil
		}
		if err == nil {
			err = errors.New(reply.Error)
		}
		return nil, err
	}
	if deps.MountStateDir == nil || deps.LoadMountManifest == nil {
		return nil, fmt.Errorf("mount state callbacks are not configured")
	}
	local := filepath.Join(deps.MountStateDir(rec.ID), "local")
	if recorded, err := lazyfs.RecordedBase(local); err == nil && recorded != "" && recorded != rec.BaseCommit && deps.MountManifestPath != nil {
		if _, err := os.Stat(deps.MountManifestPath(rec.ID, recorded)); err == nil {
			rec.BaseCommit = recorded
		}
	}
	manifest, err := deps.LoadMountManifest(rec)
	if err != nil {
		return nil, err
	}
	cache, err := deps.objectCache(app)
	if err != nil {
		return nil, err
	}
	layer, err := lazyfs.Open(local, manifest, worktree.CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		return nil, err
	}
	defer layer.Close()
	edits, err := layer.Edits()
	if err != nil {
		return nil, err
	}
	edits = FilterRedirectedLazyEdits(rec, edits)
	if len(edits) == 0 {
		return nil, nil
	}
	var ws wsmeta.Config
	if deps.MountGsDir == nil {
		return edits, nil
	}
	if err := wsmeta.ReadJSONFile(filepath.Join(deps.MountGsDir(rec.ID), "slice.json"), &ws); err != nil {
		return edits, nil
	}
	isTracked := func(p string) bool {
		entry, ok := manifest.Lookup(p)
		return ok && entry.Kind != lazyfs.KindDir
	}
	return DropIgnoredLazyEditsWithTracked(ws, edits, isTracked, func(rel string) []byte {
		globalPath, err := worktree.RelativePathToGlobalPath(ws, rel)
		if err != nil {
			return nil
		}
		data, err := layer.ReadFile(ctx, globalPath)
		if err != nil {
			return nil
		}
		return data
	}), nil
}

// DropIgnoredLazyEdits leaves out the edits of untracked files that the
// workspace's .gitignore files ignore. read returns a workspace-relative
// file's content, or nil.
func DropIgnoredLazyEdits(deps Deps, rec mountd.Record, edits []lazyfs.Edit, read func(rel string) []byte) []lazyfs.Edit {
	edits = FilterRedirectedLazyEdits(rec, edits)
	if len(edits) == 0 {
		return edits
	}
	if deps.MountGsDir == nil {
		return edits
	}
	var ws wsmeta.Config
	if err := wsmeta.ReadJSONFile(filepath.Join(deps.MountGsDir(rec.ID), "slice.json"), &ws); err != nil {
		return edits
	}
	var isTracked func(string) bool
	if deps.LoadMountManifest != nil {
		if manifest, err := deps.LoadMountManifest(rec); err == nil {
			isTracked = func(p string) bool {
				entry, ok := manifest.Lookup(p)
				return ok && entry.Kind != lazyfs.KindDir
			}
		}
	}
	return DropIgnoredLazyEditsWithTracked(ws, edits, isTracked, read)
}

// DropIgnoredLazyEditsWithTracked filters out untracked edits matched by
// .gitignore files read via read.
func DropIgnoredLazyEditsWithTracked(ws wsmeta.Config, edits []lazyfs.Edit, isTracked func(string) bool, read func(rel string) []byte) []lazyfs.Edit {
	if len(edits) == 0 {
		return edits
	}
	var ig *wsmeta.Ignore
	out := edits[:0:0]
	for _, edit := range edits {
		if isTracked != nil && isTracked(edit.Path) {
			out = append(out, edit)
			continue
		}
		rel, err := worktree.RelPath(ws, edit.Path)
		if err != nil {
			out = append(out, edit)
			continue
		}
		if ig == nil {
			ig = wsmeta.NewIgnore("", ws)
			ig.Read = func(dir string) []byte {
				return read(path.Join(dir, ".gitignore"))
			}
		}
		if !ig.Skip(filepath.ToSlash(rel), false) {
			out = append(out, edit)
		}
	}
	return out
}

func deleteCheckoutWorkspace(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, root string, force bool) error {
	if home, err := os.UserHomeDir(); err == nil && filepath.Clean(home) == root {
		return clibase.UserError("refuse_home", "refusing to delete your home directory", "Move the workspace out of your home directory's root first.")
	}
	if filepath.Dir(root) == root {
		return clibase.UserError("refuse_root", "refusing to delete "+root, "")
	}
	inApp, inDeps, err := deps.withDir(app, root)
	if err != nil {
		return err
	}
	ws, err := inApp.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	paths, err := checkoutEditPaths(inApp, inDeps, ctx)
	if err != nil && !force {
		return clibase.UserError("edits_unknown", "cannot tell whether "+root+" has local edits: "+err.Error(), "Run gs workspace delete "+root+" --force to delete it anyway, discarding any.")
	}
	if len(paths) > 0 && !force {
		return localEditsError(root, paths)
	}
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	return reportWorkspaceDelete(app, opts, DeleteOutput{Path: root, Kind: "checkout", Slice: ws.Account + ":" + ws.Slice, Deleted: true, Discarded: len(paths)}, true)
}

// checkoutEditPaths lists the paths a checkout workspace changed that no
// changeset holds: its edits against its base, less those that a changeset
// of its dependency tree has, the same, in its current patchset (created,
// submitted or landed, they are on the server). An edit a changeset holds
// differently, or only as part of a rename or copy, counts as not held.
func checkoutEditPaths(app clibase.App, deps Deps, ctx context.Context) ([]string, error) {
	cfg, ws, state, err := loadLocalState(app)
	if err != nil {
		return nil, err
	}
	conn, err := deps.dialServerLazy(app, ctx, cfg.ServerAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	base, err := readBaseSnapshot(app)
	if err != nil {
		return nil, err
	}
	edits, _, err := worktree.SnapshotEditsAgainstBase(ctx, deps.worktreeHost(app), conn, cfg, ws, base, false)
	if err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		return nil, nil
	}
	held, err := heldEdits(app, deps, ctx, conn, cfg, state)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, edit := range edits {
		if !held[editKey(edit)] {
			paths = append(paths, edit.Path)
		}
	}
	return paths, nil
}

// heldEdits is every upsert and delete in the current patchset of a
// changeset of the workspace's dependency tree.
func heldEdits(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, state wsmeta.State) (map[string]bool, error) {
	held := map[string]bool{}
	if state.ActiveStackID == "" {
		return held, nil
	}
	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), StatusServerTimeout)
	defer cancel()
	stack, err := corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		if !IsOfflineError(err) {
			return nil, err
		}
		if stack = ReadCachedDependencyTree(app, state.ActiveStackID); stack == nil {
			return nil, err
		}
	}
	changesets := corev1.NewChangesetServiceClient(conn)
	for _, entry := range stack.GetEntries() {
		cs := entry.GetChangeset()
		if cs == nil && entry.GetChangesetId() != "" {
			if cs, err = changesets.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: entry.GetChangesetId()}); err != nil {
				return nil, err
			}
		}
		patchset := worktree.CurrentPatchset(cs)
		if patchset == nil {
			continue
		}
		for _, edit := range patchset.GetFileEdits() {
			if edit.GetOp() == "delete" || edit.GetOp() == "upsert" || edit.GetOp() == "" {
				held[editKey(edit)] = true
			}
		}
	}
	return held, nil
}

func editKey(edit *corev1.FileEdit) string {
	op := edit.GetOp()
	if op == "" {
		op = "upsert"
	}
	if op == "delete" {
		return "delete\x00" + edit.GetPath()
	}
	return op + "\x00" + edit.GetPath() + "\x00" + edit.GetContentHash()
}

func localEditsError(dir string, paths []string) error {
	shown := paths
	if len(shown) > 5 {
		shown = shown[:5]
	}
	more := ""
	if len(paths) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(paths)-len(shown))
	}
	noun := "edit"
	if len(paths) != 1 {
		noun = "edits"
	}
	return clibase.UserError("local_edits",
		fmt.Sprintf("%s has %d local %s that no changeset holds: %s%s", dir, len(paths), noun, strings.Join(shown, ", "), more),
		"Run gs create to keep them (or gs checkpoint, in a lazy workspace), or gs workspace delete "+dir+" --force to discard them.")
}

func reportWorkspaceDelete(app clibase.App, opts clibase.Options, out DeleteOutput, removedDir bool) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	stdout := app.Stdout()
	fmt.Fprintf(stdout, "deleted %s workspace %s (%s)", out.Kind, out.Path, out.Slice)
	if out.Discarded > 0 {
		fmt.Fprintf(stdout, ", discarding %d local edit(s)", out.Discarded)
	}
	fmt.Fprintln(stdout)
	if !removedDir {
		fmt.Fprintf(stdout, "%s is not empty, so it was left in place\n", out.Path)
	}
	if cwd := app.Cwd(); cwd == out.Path || strings.HasPrefix(cwd, out.Path+string(filepath.Separator)) {
		fmt.Fprintln(stdout, "your shell was in it: cd somewhere else")
	}
	return nil
}

func statErr(p string) error {
	_, err := os.Stat(p)
	return err
}

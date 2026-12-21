package mount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func isOutsideRel(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
}

func runMountFetch(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, workspaceSelector string, args []string) error {
	selector := workspaceSelector
	if selector == "" {
		selector = app.Cwd()
	}
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	manifest, err := LoadManifest(app, deps, rec)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		args = []string{rec.MountPath}
	}
	var prefixes []string
	for _, arg := range args {
		abs := arg
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(app.Cwd(), arg)
		}
		rel, err := filepath.Rel(rec.MountPath, filepath.Clean(abs))
		if err != nil || isOutsideRel(rel) {
			return clibase.UserError("outside_workspace", arg+" is outside the lazy workspace at "+rec.MountPath, "Name paths inside it.")
		}
		prefixes = append(prefixes, rec.VFSToGlobalPath("/"+filepath.ToSlash(strings.TrimPrefix(rel, "."))))
	}
	var wanted []lazyfs.BaseEntry
	manifest.Files(func(entry lazyfs.BaseEntry) {
		if entry.Kind != lazyfs.KindFile {
			return
		}
		for _, prefix := range prefixes {
			if prefix == "/" || entry.Path == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(entry.Path, strings.TrimSuffix(prefix, "/")+"/") {
				wanted = append(wanted, entry)
				return
			}
		}
	})
	cache, err := deps.objectCache()
	if err != nil {
		return err
	}
	cached := 0
	var missing []lazyfs.BaseEntry
	seen := map[string]bool{}
	for _, entry := range wanted {
		if seen[entry.ContentHash] || cache.Exists(entry.ContentHash) {
			cached++
			continue
		}
		seen[entry.ContentHash] = true
		missing = append(missing, entry)
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	conn, err := app.DialServer(ctx, rec.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	fetched, bytes, err := FetchConcurrently(deps.authContext(ctx, cfg), conn, &corev1.SliceRef{Account: rec.Account, Slice: rec.Slice}, rec.BaseCommit, missing, cache)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"files": len(wanted), "fetched": fetched, "fetched_bytes": bytes, "already_cached": cached})
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "fetched %d files (%s); %d were already here\n", fetched, HumanBytes(bytes), cached)
	}
	return nil
}

// RunRestore drops local edits in a workspace, so the base shows again.
func RunRestore(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, args []string, all bool) error {
	if all == (len(args) > 0) {
		return clibase.UserError("invalid_args", "name paths to restore, or pass --all", "Usage: gs restore <path>... | gs restore --all")
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	reqPaths := []string{"/"}
	if !all {
		reqPaths = make([]string, 0, len(args))
		for _, arg := range args {
			abs := arg
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(app.Cwd(), arg)
			}
			absClean, absErr := filepath.Abs(abs)
			if absErr != nil {
				return clibase.UserError("outside_workspace", arg+" is not a path of this workspace", "Name paths inside "+root+".")
			}
			rel, relErr := filepath.Rel(absRoot, filepath.Clean(absClean))
			slashRel := filepath.ToSlash(rel)
			if relErr != nil || isOutsideRel(rel) || rel == ".gs" || strings.HasPrefix(rel, ".gs"+string(filepath.Separator)) || (rel != "." && workspace.HasReservedGsSegment(slashRel)) {
				return clibase.UserError("outside_workspace", arg+" is not a path of this workspace", "Name paths inside "+root+".")
			}
			if rel == "." {
				reqPaths = append(reqPaths, "/")
			} else {
				reqPaths = append(reqPaths, "/"+slashRel)
			}
		}
	}

	var changed int
	if id := mountd.LazyWorkspaceID(absRoot); id != "" {
		req := mountd.ControlRequest{Op: "restore", Paths: reqPaths}
		reply, err := CallDaemon(app, deps, id, req)
		if err != nil {
			return clibase.UserError("restore_failed", err.Error(), "Is the workspace mounted? gs mount status "+root)
		}
		changed = reply.Changed
		if all || slices.Contains(reqPaths, "/") {
			err := os.Remove(filepath.Join(absRoot, ".gs", "conflicts.json"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	} else {
		changed, err = runRestoreEager(app, deps, ctx, absRoot, reqPaths, all)
		if err != nil {
			return err
		}
	}

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"restored": reqPaths, "dropped": changed})
	}
	if !opts.Quiet {
		scope := ""
		if !all {
			scope = " under " + strings.Join(args, ", ")
		}
		switch changed {
		case 0:
			fmt.Fprintf(app.Stdout(), "nothing to restore: no local edits%s\n", scope)
		// Undoing an edit puts a changed or deleted file back as the base
		// has it, and removes a file the base never had.
		case 1:
			fmt.Fprintf(app.Stdout(), "undid 1 local edit%s; it matches the base again\n", scope)
		default:
			fmt.Fprintf(app.Stdout(), "undid %d local edits%s; they match the base again\n", changed, scope)
		}
	}
	return nil
}

// runMountDiscard deletes an unmounted lazy workspace and its local edits.
func runMountDiscard(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector string, yes bool) error {
	_ = ctx
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	if IsMounted(rec.MountPath) {
		return clibase.UserError("still_mounted", rec.MountPath+" is mounted", "Run gs unmount "+rec.MountPath+" first.")
	}
	if !yes {
		return clibase.UserError("confirmation_required", "discarding deletes the workspace and every local edit in it, which no changeset holds", "Run gs mount discard "+selector+" --yes to confirm.")
	}
	if err := os.RemoveAll(StateDir(app, deps, rec.ID)); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"id": rec.ID, "discarded": true})
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "discarded lazy workspace %s (%s/%s at %s)\n", rec.ID, rec.Account, rec.Slice, rec.MountPath)
	}
	return nil
}

// RunInitLazyWithChangeset implements `gs init --lazy`: it creates a lazy
// workspace for the slice and mounts it at dir, or at the current directory
// when none is given.
func RunInitLazyWithChangeset(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceArg, dirArg string, readOnly *bool, prefetch, redirects []string, backend *string, changeset string) error {
	atCurrent := strings.TrimSpace(dirArg) == ""
	if atCurrent {
		dirArg = app.Cwd()
	}
	if err := RunMountWithOptions(app, deps, ctx, opts, RunOptions{
		SliceArg:     sliceArg,
		DirArg:       dirArg,
		ReadOnly:     readOnly,
		Prefetch:     prefetch,
		Redirects:    redirects,
		Backend:      backend,
		ChangesetArg: changeset,
	}); err != nil {
		return err
	}
	if atCurrent && !opts.JSONOutput() && !opts.Quiet {
		// The shell that ran this is still in the directory underneath the mount.
		fmt.Fprintf(app.Stdout(), "your shell is still in the directory under the mount: run  cd \"$PWD\"  to see it\n")
	}
	return nil
}

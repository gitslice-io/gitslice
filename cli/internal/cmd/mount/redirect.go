package mount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
)

// RedirectListOutput is the structured JSON output of `gs mount redirect list` and `fixup`.
type RedirectListOutput struct {
	ID        string                  `json:"id"`
	Ref       string                  `json:"ref"`
	MountPath string                  `json:"mount_path"`
	Mounted   bool                    `json:"mounted"`
	Redirects []mountd.RedirectStatus `json:"redirects"`
}

// RedirectChangeOutput is the structured JSON output of `gs mount redirect add` and `remove`.
type RedirectChangeOutput struct {
	ID        string                  `json:"id"`
	Ref       string                  `json:"ref"`
	MountPath string                  `json:"mount_path"`
	Mounted   bool                    `json:"mounted"`
	Path      string                  `json:"path"`
	Action    string                  `json:"action"`
	Redirect  *mountd.RedirectStatus  `json:"redirect,omitempty"`
	Redirects []mountd.RedirectStatus `json:"redirects"`
}

func resolveRedirectRelPath(app clibase.App, rec mountd.Record, rawArg string) (string, error) {
	trimmed := strings.TrimSpace(rawArg)
	if trimmed == "" {
		return "", clibase.UserError("invalid_redirect_path", "redirect path is required", "Pass a relative path inside the mount, such as build or target.")
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.ContainsRune(trimmed, '\\') {
		return "", clibase.UserError("invalid_redirect_path", "redirect path contains invalid characters: "+trimmed, "Use a clean slash-separated path inside the mount.")
	}
	for _, seg := range strings.Split(filepath.ToSlash(trimmed), "/") {
		if seg == ".." {
			return "", clibase.UserError("invalid_redirect_path", "redirect path cannot contain '..': "+trimmed, "Pass a path strictly inside "+rec.MountPath+".")
		}
	}
	mountClean := filepath.Clean(rec.MountPath)
	if filepath.IsAbs(trimmed) {
		rel, err := filepath.Rel(mountClean, filepath.Clean(trimmed))
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return "", clibase.UserError("invalid_redirect_path", trimmed+" is outside the lazy mount "+rec.MountPath, "Pass a path strictly inside "+rec.MountPath+".")
		}
		norm, err := mountd.NormalizeRedirectPath(filepath.ToSlash(rel))
		if err != nil {
			return "", clibase.UserError("invalid_redirect_path", err.Error(), "Pass a path strictly inside the mount (not /, .., or .gs).")
		}
		return norm, nil
	}
	cwd := filepath.Clean(app.Cwd())
	cwdInsideMount := cwd == mountClean || strings.HasPrefix(cwd, mountClean+string(filepath.Separator))
	if cwdInsideMount {
		abs := filepath.Clean(filepath.Join(cwd, trimmed))
		rel, err := filepath.Rel(mountClean, abs)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return "", clibase.UserError("invalid_redirect_path", trimmed+" escapes the lazy mount "+rec.MountPath, "Pass a path strictly inside "+rec.MountPath+".")
		}
		norm, err := mountd.NormalizeRedirectPath(filepath.ToSlash(rel))
		if err != nil {
			return "", clibase.UserError("invalid_redirect_path", err.Error(), "Pass a path strictly inside the mount (not /, .., or .gs).")
		}
		return norm, nil
	}
	norm, err := mountd.NormalizeRedirectPath(filepath.ToSlash(trimmed))
	if err != nil {
		return "", clibase.UserError("invalid_redirect_path", err.Error(), "Pass a path strictly inside the mount (not /, .., or .gs).")
	}
	return norm, nil
}

func runMountRedirectAdd(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, workspaceSelector, pathArg, redirectType, target string) error {
	_ = ctx
	selector := workspaceSelector
	if selector == "" {
		selector = app.Cwd()
	}
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	relPath, err := resolveRedirectRelPath(app, rec, pathArg)
	if err != nil {
		return err
	}
	if target != "" && !filepath.IsAbs(target) {
		target = filepath.Join(app.Cwd(), target)
	}
	candidate, err := mountd.ValidateRedirect(rec, mountd.Redirect{
		Path:   relPath,
		Type:   redirectType,
		Target: target,
	})
	if err != nil {
		return clibase.UserError("invalid_redirect", err.Error(), "Use --type auto|bind|symlink and a clean mount-relative path.")
	}
	if err := mountd.CheckRedirectOverlap(rec.Redirects, candidate.Path); err != nil {
		return clibase.UserError("invalid_redirect_path", err.Error(), "Remove the overlapping redirect first.")
	}

	reply, callErr := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{
		Op:       "redirect_apply",
		Redirect: &candidate,
	})
	if callErr == nil {
		redirects := reply.Redirects
		if redirects == nil {
			redirects = []mountd.RedirectStatus{}
		}
		var added *mountd.RedirectStatus
		for i := range redirects {
			if redirects[i].Path == candidate.Path {
				copied := redirects[i]
				added = &copied
				break
			}
		}
		out := RedirectChangeOutput{
			ID:        rec.ID,
			Ref:       rec.Account + ":" + rec.Slice,
			MountPath: rec.MountPath,
			Mounted:   true,
			Path:      candidate.Path,
			Action:    "added",
			Redirect:  added,
			Redirects: redirects,
		}
		return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
			if added != nil {
				fmt.Fprintf(app.Stdout(), "redirected %s (%s -> %s) [%s]\n", added.Path, added.EffectiveType, added.Target, added.State)
			} else {
				fmt.Fprintf(app.Stdout(), "redirected %s\n", candidate.Path)
			}
			return nil
		})
	}
	if !errors.Is(callErr, mountd.ErrUnreachable) {
		return clibase.UserError("redirect_failed", callErr.Error(), "Check that the target path is empty and does not conflict with an existing file.")
	}

	// Unmounted workspace: persist configuration and prepare backing target directory.
	resolvedTarget := mountd.ResolveRedirectTarget(MountsRoot(app, deps), rec.ID, candidate)
	if err := mountd.EnsureRedirectTargetDir(resolvedTarget); err != nil {
		return clibase.UserError("redirect_failed", err.Error(), "Choose an external directory outside the mount.")
	}
	updated := false
	for i := range rec.Redirects {
		if rec.Redirects[i].Path == candidate.Path {
			rec.Redirects[i] = candidate
			updated = true
			break
		}
	}
	if !updated {
		rec.Redirects = append(rec.Redirects, candidate)
		sort.Slice(rec.Redirects, func(i, j int) bool {
			return rec.Redirects[i].Path < rec.Redirects[j].Path
		})
	}
	if err := WriteRecord(app, deps, rec); err != nil {
		return err
	}
	statuses := offlineRedirectStatuses(app, deps, rec)
	var added *mountd.RedirectStatus
	for i := range statuses {
		if statuses[i].Path == candidate.Path {
			copied := statuses[i]
			added = &copied
			break
		}
	}
	out := RedirectChangeOutput{
		ID:        rec.ID,
		Ref:       rec.Account + ":" + rec.Slice,
		MountPath: rec.MountPath,
		Mounted:   false,
		Path:      candidate.Path,
		Action:    "added",
		Redirect:  added,
		Redirects: statuses,
	}
	return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
		fmt.Fprintf(app.Stdout(), "configured redirect %s (%s -> %s); will be applied on next gs mount\n", candidate.Path, candidate.Type, resolvedTarget)
		return nil
	})
}

func runMountRedirectList(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector string) error {
	_ = ctx
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	mounted := false
	var statuses []mountd.RedirectStatus
	if reply, err := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "redirect_list"}); err == nil {
		mounted = true
		statuses = reply.Redirects
	} else {
		statuses = offlineRedirectStatuses(app, deps, rec)
	}
	if statuses == nil {
		statuses = []mountd.RedirectStatus{}
	}
	out := RedirectListOutput{
		ID:        rec.ID,
		Ref:       rec.Account + ":" + rec.Slice,
		MountPath: rec.MountPath,
		Mounted:   mounted,
		Redirects: statuses,
	}
	return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
		if len(out.Redirects) == 0 {
			fmt.Fprintf(app.Stdout(), "no redirects configured for %s (%s)\n", out.Ref, out.MountPath)
			return nil
		}
		tw := tabwriter.NewWriter(app.Stdout(), 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "PATH\tTYPE\tEFFECTIVE\tSTATE\tTARGET")
		for _, st := range out.Redirects {
			eff := st.EffectiveType
			if eff == "" {
				eff = "-"
			}
			state := st.State
			if st.Error != "" {
				state = state + " (" + st.Error + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", st.Path, st.Type, eff, state, st.Target)
		}
		_ = tw.Flush()
		return nil
	})
}

func runMountRedirectRemove(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, workspaceSelector, pathArg string) error {
	_ = ctx
	selector := workspaceSelector
	if selector == "" {
		selector = app.Cwd()
	}
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	relPath, err := resolveRedirectRelPath(app, rec, pathArg)
	if err != nil {
		return err
	}

	reply, callErr := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{
		Op:       "redirect_remove",
		Redirect: &mountd.Redirect{Path: relPath},
	})
	if callErr == nil {
		redirects := reply.Redirects
		if redirects == nil {
			redirects = []mountd.RedirectStatus{}
		}
		out := RedirectChangeOutput{
			ID:        rec.ID,
			Ref:       rec.Account + ":" + rec.Slice,
			MountPath: rec.MountPath,
			Mounted:   true,
			Path:      relPath,
			Action:    "removed",
			Redirects: redirects,
		}
		return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
			fmt.Fprintf(app.Stdout(), "removed redirect %s\n", relPath)
			return nil
		})
	}
	if !errors.Is(callErr, mountd.ErrUnreachable) {
		return clibase.UserError("redirect_failed", callErr.Error(), "Run gs mount redirect list to inspect configured redirects.")
	}

	// Unmounted workspace: remove from record and clean up offline redirect symlink if present.
	var removed *mountd.Redirect
	remaining := make([]mountd.Redirect, 0, len(rec.Redirects))
	for _, existing := range rec.Redirects {
		if existing.Path == relPath {
			copied := existing
			removed = &copied
			continue
		}
		remaining = append(remaining, existing)
	}
	if removed == nil {
		return clibase.UserError("not_found", "no redirect configured for "+relPath, "Run gs mount redirect list to see configured redirects.")
	}
	removeOfflineRedirectSymlink(app, deps, rec, *removed)
	rec.Redirects = remaining
	if err := WriteRecord(app, deps, rec); err != nil {
		return err
	}
	out := RedirectChangeOutput{
		ID:        rec.ID,
		Ref:       rec.Account + ":" + rec.Slice,
		MountPath: rec.MountPath,
		Mounted:   false,
		Path:      relPath,
		Action:    "removed",
		Redirects: offlineRedirectStatuses(app, deps, rec),
	}
	return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
		fmt.Fprintf(app.Stdout(), "removed redirect %s\n", relPath)
		return nil
	})
}

func runMountRedirectFixup(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector string) error {
	_ = ctx
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	reply, err := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "redirect_apply"})
	if err != nil {
		if errors.Is(err, mountd.ErrUnreachable) {
			return clibase.UserError("not_mounted", rec.MountPath+" is not mounted", "Run gs mount "+rec.MountPath+" to mount and apply redirects.")
		}
		return err
	}
	redirects := reply.Redirects
	if redirects == nil {
		redirects = []mountd.RedirectStatus{}
	}
	out := RedirectListOutput{
		ID:        rec.ID,
		Ref:       rec.Account + ":" + rec.Slice,
		MountPath: rec.MountPath,
		Mounted:   true,
		Redirects: redirects,
	}
	return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
		if len(out.Redirects) == 0 {
			fmt.Fprintf(app.Stdout(), "no redirects configured for %s (%s)\n", out.Ref, out.MountPath)
			return nil
		}
		tw := tabwriter.NewWriter(app.Stdout(), 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "PATH\tTYPE\tEFFECTIVE\tSTATE\tTARGET")
		for _, st := range out.Redirects {
			eff := st.EffectiveType
			if eff == "" {
				eff = "-"
			}
			state := st.State
			if st.Error != "" {
				state = state + " (" + st.Error + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", st.Path, st.Type, eff, state, st.Target)
		}
		_ = tw.Flush()
		return nil
	})
}

func offlineRedirectStatuses(app clibase.App, deps Deps, rec mountd.Record) []mountd.RedirectStatus {
	out := make([]mountd.RedirectStatus, 0, len(rec.Redirects))
	for _, redir := range rec.Redirects {
		out = append(out, mountd.RedirectStatus{
			Path:   redir.Path,
			Type:   redir.Type,
			Target: mountd.ResolveRedirectTarget(MountsRoot(app, deps), rec.ID, redir),
			State:  mountd.RedirectStateNotMounted,
		})
	}
	return out
}

func removeOfflineRedirectSymlink(app clibase.App, deps Deps, rec mountd.Record, redir mountd.Redirect) {
	local := filepath.Join(StateDir(app, deps, rec.ID), "local")
	if info, err := os.Lstat(local); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	manifest, err := LoadManifest(app, deps, rec)
	if err != nil {
		return
	}
	cache, err := deps.objectCache()
	if err != nil {
		return
	}
	layer, err := lazyfs.Open(local, manifest, mountd.CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		return
	}
	defer layer.Close()
	mgr := mountd.NewRedirectManager(MountsRoot(app, deps), rec, layer)
	_ = mgr.Remove(redir, nil)
}

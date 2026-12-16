package mount

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
)

// RunUnmount unmounts a lazy workspace while keeping its local state.
func RunUnmount(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector string) error {
	_ = ctx
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	if !IsMounted(rec.MountPath) {
		return clibase.UserError("not_mounted", rec.MountPath+" is not mounted", "Its workspace is kept; gs mount list shows it.")
	}
	if err := UnmountLazyWorkspace(app, deps, rec); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"id": rec.ID, "mount_path": rec.MountPath, "unmounted": true})
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "unmounted %s; the workspace is kept (gs mount %s:%s %s re-attaches it, gs workspace delete %s deletes it)\n", rec.MountPath, rec.Account, rec.Slice, rec.MountPath, rec.MountPath)
	}
	return nil
}

// UnmountLazyWorkspace asks rec's daemon to unmount, or unmounts directly
// when it is gone, and waits until the mount is cleared.
func UnmountLazyWorkspace(app clibase.App, deps Deps, rec mountd.Record) error {
	if _, err := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "unmount"}); err != nil {
		mountd.TeardownRecordBindMounts(rec)
		if err := ForceUnmount(rec.MountPath); err != nil {
			return err
		}
	}
	stillMounted := true
	for i := 0; i < 100; i++ {
		if !IsMounted(rec.MountPath) {
			stillMounted = false
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if stillMounted && IsMounted(rec.MountPath) {
		return clibase.UserError("unmount_failed", rec.MountPath+" is still mounted", "A program may be using it (lsof +D "+rec.MountPath+"); close it and try again.")
	}
	// Wait for the daemon or supervisor to finish closing the workspace and
	// removing its control socket so an immediate gs mount can re-attach cleanly.
	for i := 0; i < 100; i++ {
		if _, err := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "status"}); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// LazyWorkspaceAt returns the lazy workspace last mounted at dir.
func LazyWorkspaceAt(app clibase.App, deps Deps, dir string) (mountd.Record, bool) {
	records, err := Records(app, deps)
	if err != nil {
		return mountd.Record{}, false
	}
	for _, rec := range records {
		if rec.MountPath == dir {
			return rec, true
		}
	}
	return mountd.Record{}, false
}

// ListEntry is one workspace row in `gs mount list --json`.
type ListEntry struct {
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
	Layout        string   `json:"layout,omitempty"`
	RootPrefix    string   `json:"root_prefix,omitempty"`
	Backend       string   `json:"backend,omitempty"`
	ReadOnly      bool     `json:"read_only,omitempty"`
	ChangesetID   string   `json:"changeset_id,omitempty"`
	StackID       string   `json:"stack_id,omitempty"`
	Redirects     []string `json:"redirects,omitempty"`
}

func runMountList(app clibase.App, deps Deps, opts clibase.Options) error {
	records, err := Records(app, deps)
	if err != nil {
		return err
	}
	out := make([]ListEntry, 0, len(records))
	for _, rec := range records {
		var wsState workspace.State
		_ = workspace.ReadJSONFile(filepath.Join(GsDir(app, deps, rec.ID), "state.json"), &wsState)
		out = append(out, ListEntry{
			ID:            rec.ID,
			Ref:           rec.Account + ":" + rec.Slice,
			SliceRef:      rec.Account + "/" + rec.Slice,
			MountPath:     rec.MountPath,
			Mounted:       IsMounted(rec.MountPath),
			BaseCommit:    rec.BaseCommit,
			BaseCommitID:  rec.BaseCommit,
			Files:         rec.Files,
			IncludedPaths: rec.IncludedPaths,
			FilesUnder:    workspaceFilesLocationForRecord(rec),
			Layout:        rec.Layout,
			RootPrefix:    rec.RootPrefix,
			Backend:       clibase.FirstNonEmpty(rec.Backend, mountd.BackendAuto),
			ReadOnly:      rec.ReadOnly,
			ChangesetID:   wsState.CurrentChangesetID,
			StackID:       wsState.ActiveStackID,
			Redirects:     RedirectPaths(rec.Redirects),
		})
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"workspaces": out})
	}
	if opts.Quiet {
		return nil
	}
	if len(out) == 0 {
		fmt.Fprintln(app.Stdout(), "no lazy workspaces; gs mount <slice> <dir> makes one")
		return nil
	}
	for _, entry := range out {
		state := "not mounted"
		if entry.Mounted {
			state = "mounted"
		}
		fmt.Fprintf(app.Stdout(), "%s  %s  %s  (%s, %d files, commit %s)\n", entry.ID, entry.Ref, entry.MountPath, state, entry.Files, clibase.ShortID(entry.BaseCommit))
	}
	return nil
}

func runMountStatus(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector string) error {
	_ = ctx
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	mounted := IsMounted(rec.MountPath)
	var status *mountd.ControlReply
	localEdits := -1
	if mounted {
		if got, err := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "status"}); err == nil {
			status = &got
		}
		if got, err := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "edits"}); err == nil {
			count := 0
			for _, edit := range got.Edits {
				checkPath := edit.Path
				if vfsPath, ok := rec.GlobalToVFSPath(edit.Path); ok {
					checkPath = vfsPath
				}
				if mountd.IsRedirectedPath(rec.Redirects, checkPath) {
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
		return app.WriteJSONOutput(opts, payload)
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
	fmt.Fprintf(app.Stdout(), "%s:%s at %s: %s\n", rec.Account, rec.Slice, rec.MountPath, state)
	fmt.Fprintf(app.Stdout(), "workspace %s, base commit %s, %d files\n", rec.ID, clibase.ShortID(rec.BaseCommit), rec.Files)
	if localEdits >= 0 {
		fmt.Fprintf(app.Stdout(), "%d local edit(s), on this machine only until gs create (gs status lists them)\n", localEdits)
	}
	if len(rec.Prefetch) > 0 {
		fmt.Fprintf(app.Stdout(), "prefetch: %s\n", strings.Join(rec.Prefetch, " "))
	}
	if status != nil {
		if status.Backend != "" {
			fmt.Fprintf(app.Stdout(), "backend %s (pid %d)\n", status.Backend, status.PID)
		}
		fmt.Fprintf(app.Stdout(), "opens %d, of which %d fetched; %d files (%s) fetched in all\n", status.Opens, status.Fetches, status.FetchedFiles, HumanBytes(status.FetchedBytes))
		if status.Errors > 0 {
			fmt.Fprintf(app.Stdout(), "errors %d, last: %s\n", status.Errors, status.LastError)
		}
	}
	return nil
}

// HumanBytes formats n in binary units (B, KiB, MiB, GiB).
func HumanBytes(n int64) string {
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

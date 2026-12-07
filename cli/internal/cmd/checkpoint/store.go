package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/client/lazyfs"
)

// Checkpoints (design/30_lazy_workspaces.md, "Checkpoints") are a lazy
// workspace's edits saved on this machine: what gs status would report, by
// content hash, with the content in the local object cache. Nothing is
// uploaded. gs takes one before anything replaces the local layer (sync,
// switch, restore, rewind), and gs checkpoint takes one on demand. gs rewind
// puts the workspace back to one; gs fork mounts a new workspace from one.

// MaxAutoCheckpoints is how many automatic checkpoints a workspace keeps;
// ones taken with gs checkpoint are kept until deleted with the workspace.
const MaxAutoCheckpoints = 50

const maxCheckpointAllocAttempts = 10000

var readCheckpointsDirHook func()

// SetReadCheckpointsDirHookForTest installs a hook invoked each time
// ListCheckpoints scans the checkpoints directory and returns a restore func.
func SetReadCheckpointsDirHookForTest(fn func()) func() {
	prev := readCheckpointsDirHook
	readCheckpointsDirHook = fn
	return func() {
		readCheckpointsDirHook = prev
	}
}

// CheckpointDir returns the directory holding checkpoint JSON files for id.
func CheckpointDir(deps Deps, id string) string {
	return filepath.Join(deps.mountStateDir(id), "checkpoints")
}

// ListCheckpoints reads and returns all checkpoints for lazy workspace id,
// sorted by ascending checkpoint Number.
func ListCheckpoints(deps Deps, id string) ([]Record, error) {
	if readCheckpointsDirHook != nil {
		readCheckpointsDirHook()
	}
	dir := CheckpointDir(deps, id)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var cp Record
		if err := workspace.ReadJSONFile(filepath.Join(dir, entry.Name()), &cp); err != nil {
			continue
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

// TakeCheckpoint saves the workspace's edits. An automatic checkpoint that
// would repeat the newest one is not taken.
func TakeCheckpoint(app clibase.App, deps Deps, ctx context.Context, lw *LazyHandle, ws workspace.Config, message string, auto bool) (Record, bool, error) {
	cp, created, _, err := TakeCheckpointWithState(app, deps, ctx, lw, ws, message, auto, nil, false, nil)
	return cp, created, err
}

// TakeCheckpointWithState saves the workspace's edits while optionally reusing
// already-computed workspace edits and an already-loaded checkpoint list to
// avoid redundant daemon IPCs and checkpoints/ directory scans.
func TakeCheckpointWithState(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	lw *LazyHandle,
	ws workspace.Config,
	message string,
	auto bool,
	existing []Record,
	existingLoaded bool,
	precomputed *ReportedEdits,
) (Record, bool, []Record, error) {
	baseCommit := lw.EffectiveBaseCommit()
	var reported *ReportedEdits
	if precomputed != nil {
		reported = precomputed
	} else {
		if deps.ComputeReportedEdits == nil {
			return Record{}, false, existing, clibase.UserError("unsupported", "workspace edit scanner is not configured", "")
		}
		var err error
		reported, err = deps.ComputeReportedEdits(ctx, lw, ws, nil)
		if err != nil {
			return Record{}, false, existing, err
		}
	}
	var rawEditsLen int
	if reported != nil {
		rawEditsLen = len(reported.Edits)
	}
	if auto && rawEditsLen == 0 {
		return Record{}, false, existing, nil
	}
	cache, err := deps.objectCache()
	if err != nil {
		return Record{}, false, existing, err
	}
	var mountRoot *os.Root
	defer func() {
		if mountRoot != nil {
			_ = mountRoot.Close()
		}
	}()
	edits := make([]Edit, 0, rawEditsLen)
	if reported != nil {
		for _, edit := range reported.Edits {
			cp := Edit{Op: edit.GetOp(), Path: edit.GetPath(), ContentHash: edit.GetContentHash(), Mode: edit.GetMode()}
			if err := ensureNotReservedGsPath(cp.Path); err != nil {
				return Record{}, false, existing, err
			}
			if cp.Op != "delete" {
				cp.Op = "upsert"
				// The content must outlive the file: keep it in the cache.
				if !cache.Exists(cp.ContentHash) {
					rel, err := cleanConfinedRelPath(strings.TrimPrefix(cp.Path, "/"))
					if err != nil {
						return Record{}, false, existing, err
					}
					if cp.Mode == lazyfs.ModeSymlink {
						target, err := os.Readlink(filepath.Join(lw.Root, filepath.FromSlash(rel)))
						if err != nil {
							return Record{}, false, existing, err
						}
						if _, err := cache.PutBytes([]byte(target)); err != nil {
							return Record{}, false, existing, err
						}
					} else {
						if mountRoot == nil {
							if mountRoot, err = os.OpenRoot(lw.Root); err != nil {
								return Record{}, false, existing, err
							}
						}
						file, err := mountRoot.Open(filepath.FromSlash(rel))
						if err != nil {
							return Record{}, false, existing, err
						}
						info, sErr := file.Stat()
						if sErr != nil {
							_ = file.Close()
							return Record{}, false, existing, sErr
						}
						if !info.Mode().IsRegular() {
							_ = file.Close()
							return Record{}, false, existing, fmt.Errorf("checkpoint source %s is not a regular file", cp.Path)
						}
						_, pErr := cache.PutReader(file)
						_ = file.Close()
						if pErr != nil {
							return Record{}, false, existing, pErr
						}
					}
				}
			}
			edits = append(edits, cp)
		}
	}
	if !existingLoaded {
		existing, err = ListCheckpoints(deps, lw.ID)
		if err != nil {
			return Record{}, false, nil, err
		}
	}
	if auto {
		if n := len(existing); n > 0 && existing[n-1].BaseCommit == baseCommit && SameEdits(existing[n-1].Edits, edits) {
			return existing[n-1], false, existing, nil
		}
	}
	number := 1
	if n := len(existing); n > 0 {
		number = existing[n-1].Number + 1
	}
	cp := Record{
		Number:     number,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		Message:    strings.TrimSpace(message),
		Auto:       auto,
		BaseCommit: baseCommit,
		Edits:      edits,
	}
	if err := WriteExclusiveCheckpointFile(CheckpointDir(deps, lw.ID), number, &cp); err != nil {
		return cp, false, existing, err
	}
	var all []Record
	if cp.Number != number {
		// Another command allocated concurrently; refresh before pruning.
		if refreshed, rErr := ListCheckpoints(deps, lw.ID); rErr == nil {
			all = refreshed
		} else {
			all = append(append([]Record(nil), existing...), cp)
		}
	} else {
		all = append(append([]Record(nil), existing...), cp)
	}
	all = PruneCheckpoints(deps, lw.ID, all)
	return cp, true, all, nil
}

// WriteExclusiveCheckpointFile allocates a unique checkpoint number starting at
// startNumber using O_CREATE|O_EXCL so concurrent commands cannot clobber the
// same checkpoint file.
func WriteExclusiveCheckpointFile(dir string, startNumber int, cp *Record) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if startNumber < 1 {
		startNumber = 1
	}
	for attempt := 0; attempt < maxCheckpointAllocAttempts; attempt++ {
		number := startNumber + attempt
		cp.Number = number
		data, err := json.MarshalIndent(cp, "", "  ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
		target := filepath.Join(dir, strconv.Itoa(number)+".json")
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return err
		}
		_, writeErr := f.Write(data)
		closeErr := f.Close()
		if writeErr != nil {
			_ = os.Remove(target)
			return writeErr
		}
		if closeErr != nil {
			_ = os.Remove(target)
			return closeErr
		}
		return nil
	}
	return fmt.Errorf("could not allocate unique checkpoint number after %d attempts", maxCheckpointAllocAttempts)
}

// AutoCheckpoint takes a checkpoint before reason replaces the layer. A
// failure is logged to stderr and not fatal: it must not stop the command it protects.
func AutoCheckpoint(app clibase.App, deps Deps, ctx context.Context, lw *LazyHandle, reason string) {
	AutoCheckpointWithEdits(app, deps, ctx, lw, reason, nil)
}

// AutoCheckpointWithEdits takes a best-effort automatic checkpoint, optionally
// reusing already-computed workspace edits.
func AutoCheckpointWithEdits(app clibase.App, deps Deps, ctx context.Context, lw *LazyHandle, reason string, precomputed *ReportedEdits) {
	ws, err := app.ReadWorkspaceConfig()
	if err == nil {
		_, _, _, err = TakeCheckpointWithState(app, deps, ctx, lw, ws, reason, true, nil, false, precomputed)
	}
	if err != nil {
		fmt.Fprintf(app.Stderr(), "warning: no checkpoint before %s: %v\n", reason, err)
	}
}

// PruneCheckpoints deletes the oldest automatic checkpoints once more than
// MaxAutoCheckpoints exist, keeping all manual checkpoints intact.
func PruneCheckpoints(deps Deps, id string, all []Record) []Record {
	var auto []Record
	for _, cp := range all {
		if cp.Auto {
			auto = append(auto, cp)
		}
	}
	if len(auto) <= MaxAutoCheckpoints {
		return all
	}
	removed := make(map[int]bool, len(auto)-MaxAutoCheckpoints)
	for len(auto) > MaxAutoCheckpoints {
		_ = os.Remove(filepath.Join(CheckpointDir(deps, id), strconv.Itoa(auto[0].Number)+".json"))
		removed[auto[0].Number] = true
		auto = auto[1:]
	}
	kept := make([]Record, 0, len(all)-len(removed))
	for _, cp := range all {
		if !removed[cp.Number] {
			kept = append(kept, cp)
		}
	}
	return kept
}

// SameEdits reports whether two checkpoint edit slices are identical.
func SameEdits(a, b []Edit) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ManifestSnapshot converts a lazyfs.Manifest into a workspace.BaseSnapshot.
func ManifestSnapshot(manifest *lazyfs.Manifest) workspace.BaseSnapshot {
	snapshot := workspace.BaseSnapshot{CommitID: manifest.CommitID(), Files: map[string]workspace.BaseSnapshotFile{}}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		snapshot.Files[entry.Path] = workspace.BaseSnapshotFile{
			Path:        entry.Path,
			RelPath:     strings.TrimPrefix(entry.Path, "/"),
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
	})
	return snapshot
}

// CheckpointSnapshot is the workspace as the checkpoint saw it: base with
// the checkpoint's edits applied.
func CheckpointSnapshot(base *lazyfs.Manifest, cp Record) (workspace.BaseSnapshot, error) {
	snapshot := ManifestSnapshot(base)
	for _, edit := range cp.Edits {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
			return workspace.BaseSnapshot{}, err
		}
		if edit.Op == "delete" {
			delete(snapshot.Files, edit.Path)
			continue
		}
		snapshot.Files[edit.Path] = workspace.BaseSnapshotFile{
			Path:        edit.Path,
			RelPath:     strings.TrimPrefix(edit.Path, "/"),
			ContentHash: edit.ContentHash,
			Mode:        edit.Mode,
		}
	}
	return snapshot, nil
}

// FindCheckpoint looks up selector among lazy workspace id's checkpoints.
func FindCheckpoint(deps Deps, id, selector string) (Record, error) {
	all, err := ListCheckpoints(deps, id)
	if err != nil {
		return Record{}, err
	}
	return FindCheckpointIn(all, selector)
}

// FindCheckpointIn looks up selector (number or #number) in all.
func FindCheckpointIn(all []Record, selector string) (Record, error) {
	if len(all) == 0 {
		return Record{}, clibase.UserError("no_checkpoints", "this workspace has no checkpoints", "gs checkpoint saves one; gs takes one before sync, switch, restore and rewind.")
	}
	number, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(selector), "#"))
	if err != nil {
		return Record{}, clibase.UserError("invalid_checkpoint", "a checkpoint is named by its number: "+selector, "gs checkpoint list shows them.")
	}
	for _, cp := range all {
		if cp.Number == number {
			return cp, nil
		}
	}
	return Record{}, clibase.UserError("checkpoint_not_found", "no checkpoint "+selector+" in this workspace", "gs checkpoint list shows them.")
}

package cli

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

	"gitslice.io/gitslice/internal/lazyfs"
)

// Checkpoints (design/30_lazy_workspaces.md, "Checkpoints") are a lazy
// workspace's edits saved on this machine: what gs status would report, by
// content hash, with the content in the local object cache. Nothing is
// uploaded. gs takes one before anything replaces the local layer (sync,
// switch, restore, rewind), and gs checkpoint takes one on demand. gs rewind
// puts the workspace back to one; gs fork mounts a new workspace from one.

// maxAutoCheckpoints is how many automatic checkpoints a workspace keeps;
// ones taken with gs checkpoint are kept until deleted with the workspace.
const maxAutoCheckpoints = 50

type checkpointRecord struct {
	Number     int              `json:"number"`
	CreatedAt  string           `json:"created_at"`
	Message    string           `json:"message,omitempty"`
	Auto       bool             `json:"auto,omitempty"`
	BaseCommit string           `json:"base_commit"`
	Edits      []checkpointEdit `json:"edits"`
}

type checkpointEdit struct {
	Op          string `json:"op"` // upsert or delete
	Path        string `json:"path"`
	ContentHash string `json:"content_hash,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
}

var readCheckpointsDirHook func()

func (r Runner) checkpointDir(id string) string {
	return filepath.Join(r.mountStateDir(id), "checkpoints")
}

func (r Runner) checkpoints(id string) ([]checkpointRecord, error) {
	if readCheckpointsDirHook != nil {
		readCheckpointsDirHook()
	}
	entries, err := os.ReadDir(r.checkpointDir(id))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []checkpointRecord
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var cp checkpointRecord
		if err := readJSONFile(filepath.Join(r.checkpointDir(id), entry.Name()), &cp); err != nil {
			continue
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

// takeCheckpoint saves the workspace's edits. An automatic checkpoint that
// would repeat the newest one is not taken.
func (r Runner) takeCheckpoint(ctx context.Context, lw *lazyWorkspace, ws WorkspaceConfig, message string, auto bool) (checkpointRecord, bool, error) {
	cp, created, _, err := r.takeCheckpointWithState(ctx, lw, ws, message, auto, nil, false, nil)
	return cp, created, err
}

// takeCheckpointWithState saves the workspace's edits while optionally reusing
// already-computed workspace edits and an already-loaded checkpoint list to
// avoid redundant daemon IPCs and checkpoints/ directory scans.
func (r Runner) takeCheckpointWithState(
	ctx context.Context,
	lw *lazyWorkspace,
	ws WorkspaceConfig,
	message string,
	auto bool,
	existing []checkpointRecord,
	existingLoaded bool,
	precomputed *workspaceEdits,
) (checkpointRecord, bool, []checkpointRecord, error) {
	baseCommit := lw.baseCommit()
	var reported workspaceEdits
	if precomputed != nil {
		reported = *precomputed
	} else {
		source := overlayEditSource{fs: lw.layerView(), ws: ws, mountRoot: lw.root, useLayerBase: true}
		var err error
		reported, err = source.edits(ctx, BaseSnapshot{CommitID: baseCommit}, 0)
		if err != nil {
			return checkpointRecord{}, false, existing, err
		}
	}
	if auto && len(reported.edits) == 0 {
		return checkpointRecord{}, false, existing, nil
	}
	cache, err := r.objectCache()
	if err != nil {
		return checkpointRecord{}, false, existing, err
	}
	var mountRoot *os.Root
	defer func() {
		if mountRoot != nil {
			_ = mountRoot.Close()
		}
	}()
	edits := make([]checkpointEdit, 0, len(reported.edits))
	for _, edit := range reported.edits {
		cp := checkpointEdit{Op: edit.GetOp(), Path: edit.GetPath(), ContentHash: edit.GetContentHash(), Mode: edit.GetMode()}
		if err := ensureNotReservedGsPath(cp.Path); err != nil {
			return checkpointRecord{}, false, existing, err
		}
		if cp.Op != "delete" {
			cp.Op = "upsert"
			// The content must outlive the file: keep it in the cache.
			if !cache.Exists(cp.ContentHash) {
				rel, err := cleanConfinedRelPath(strings.TrimPrefix(cp.Path, "/"))
				if err != nil {
					return checkpointRecord{}, false, existing, err
				}
				if cp.Mode == lazyfs.ModeSymlink {
					target, err := os.Readlink(filepath.Join(lw.root, filepath.FromSlash(rel)))
					if err != nil {
						return checkpointRecord{}, false, existing, err
					}
					if _, err := cache.PutBytes([]byte(target)); err != nil {
						return checkpointRecord{}, false, existing, err
					}
				} else {
					if mountRoot == nil {
						if mountRoot, err = os.OpenRoot(lw.root); err != nil {
							return checkpointRecord{}, false, existing, err
						}
					}
					file, err := mountRoot.Open(filepath.FromSlash(rel))
					if err != nil {
						return checkpointRecord{}, false, existing, err
					}
					info, sErr := file.Stat()
					if sErr != nil {
						_ = file.Close()
						return checkpointRecord{}, false, existing, sErr
					}
					if !info.Mode().IsRegular() {
						_ = file.Close()
						return checkpointRecord{}, false, existing, fmt.Errorf("checkpoint source %s is not a regular file", cp.Path)
					}
					_, pErr := cache.PutReader(file)
					_ = file.Close()
					if pErr != nil {
						return checkpointRecord{}, false, existing, pErr
					}
				}
			}
		}
		edits = append(edits, cp)
	}
	if !existingLoaded {
		existing, err = r.checkpoints(lw.id)
		if err != nil {
			return checkpointRecord{}, false, nil, err
		}
	}
	if auto {
		if n := len(existing); n > 0 && existing[n-1].BaseCommit == baseCommit && sameCheckpointEdits(existing[n-1].Edits, edits) {
			return existing[n-1], false, existing, nil
		}
	}
	number := 1
	if n := len(existing); n > 0 {
		number = existing[n-1].Number + 1
	}
	cp := checkpointRecord{
		Number:     number,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		Message:    strings.TrimSpace(message),
		Auto:       auto,
		BaseCommit: baseCommit,
		Edits:      edits,
	}
	if err := writeExclusiveCheckpointFile(r.checkpointDir(lw.id), number, &cp); err != nil {
		return cp, false, existing, err
	}
	var all []checkpointRecord
	if cp.Number != number {
		// Another command allocated concurrently; refresh before pruning.
		if refreshed, rErr := r.checkpoints(lw.id); rErr == nil {
			all = refreshed
		} else {
			all = append(append([]checkpointRecord(nil), existing...), cp)
		}
	} else {
		all = append(append([]checkpointRecord(nil), existing...), cp)
	}
	all = r.pruneCheckpoints(lw.id, all)
	return cp, true, all, nil
}

const maxCheckpointAllocAttempts = 10000

// writeExclusiveCheckpointFile allocates a unique checkpoint number starting at
// startNumber using O_CREATE|O_EXCL so concurrent commands cannot clobber the
// same checkpoint file.
func writeExclusiveCheckpointFile(dir string, startNumber int, cp *checkpointRecord) error {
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

// autoCheckpoint takes a checkpoint before reason replaces the layer. A
// failure is said, not fatal: it must not stop the command it protects.
func (r Runner) autoCheckpoint(ctx context.Context, lw *lazyWorkspace, reason string) {
	r.autoCheckpointWithEdits(ctx, lw, reason, nil)
}

func (r Runner) autoCheckpointWithEdits(ctx context.Context, lw *lazyWorkspace, reason string, precomputed *workspaceEdits) {
	ws, err := r.readWorkspaceConfig()
	if err == nil {
		_, _, _, err = r.takeCheckpointWithState(ctx, lw, ws, reason, true, nil, false, precomputed)
	}
	if err != nil {
		fmt.Fprintf(r.stderr(), "warning: no checkpoint before %s: %v\n", reason, err)
	}
}

func (r Runner) pruneCheckpoints(id string, all []checkpointRecord) []checkpointRecord {
	var auto []checkpointRecord
	for _, cp := range all {
		if cp.Auto {
			auto = append(auto, cp)
		}
	}
	if len(auto) <= maxAutoCheckpoints {
		return all
	}
	removed := make(map[int]bool, len(auto)-maxAutoCheckpoints)
	for len(auto) > maxAutoCheckpoints {
		_ = os.Remove(filepath.Join(r.checkpointDir(id), strconv.Itoa(auto[0].Number)+".json"))
		removed[auto[0].Number] = true
		auto = auto[1:]
	}
	kept := make([]checkpointRecord, 0, len(all)-len(removed))
	for _, cp := range all {
		if !removed[cp.Number] {
			kept = append(kept, cp)
		}
	}
	return kept
}

func sameCheckpointEdits(a, b []checkpointEdit) bool {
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

// checkpointSnapshot is the workspace as the checkpoint saw it: base with
// the checkpoint's edits.
func checkpointSnapshot(base *lazyfs.Manifest, cp checkpointRecord) (BaseSnapshot, error) {
	snapshot := manifestSnapshot(base)
	for _, edit := range cp.Edits {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
			return BaseSnapshot{}, err
		}
		if edit.Op == "delete" {
			delete(snapshot.Files, edit.Path)
			continue
		}
		snapshot.Files[edit.Path] = BaseSnapshotFile{Path: edit.Path, RelPath: strings.TrimPrefix(edit.Path, "/"), ContentHash: edit.ContentHash, Mode: edit.Mode}
	}
	return snapshot, nil
}

func (r Runner) findCheckpoint(id, selector string) (checkpointRecord, error) {
	all, err := r.checkpoints(id)
	if err != nil {
		return checkpointRecord{}, err
	}
	return findCheckpointIn(all, selector)
}

func findCheckpointIn(all []checkpointRecord, selector string) (checkpointRecord, error) {
	if len(all) == 0 {
		return checkpointRecord{}, userError("no_checkpoints", "this workspace has no checkpoints", "gs checkpoint saves one; gs takes one before sync, switch, restore and rewind.")
	}
	number, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(selector), "#"))
	if err != nil {
		return checkpointRecord{}, userError("invalid_checkpoint", "a checkpoint is named by its number: "+selector, "gs checkpoint list shows them.")
	}
	for _, cp := range all {
		if cp.Number == number {
			return cp, nil
		}
	}
	return checkpointRecord{}, userError("checkpoint_not_found", "no checkpoint "+selector+" in this workspace", "gs checkpoint list shows them.")
}

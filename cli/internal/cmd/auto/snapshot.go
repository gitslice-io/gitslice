package auto

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/workspace"
)

const localCISnapshotWorkers = 8

type snapshotFileEntry struct {
	rel     string
	srcPath string
	info    os.FileInfo
	symlink bool
}

func isHostDependencyDirName(name string) bool {
	switch name {
	case "node_modules", ".venv", "venv", "__pycache__":
		return true
	default:
		return false
	}
}

// materializeCleanLocalCISnapshot creates an isolated temporary directory
// containing ONLY the tracked and non-ignored files from root (skipping .gs/,
// .git/, and any untracked .gitignore'd build outputs or host artifacts).
// Regular files are cloned via workspace.ConfinedWriter (APFS clonefile /
// Linux FICLONE copy-on-write with transparent fallback to streamed copy) so
// containerized local CI runs against a clean tree matching hosted CI without
// ever mutating the live workspace. It also returns paths of any untracked
// host dependency directories (such as node_modules) that were not ignored by
// .gitignore and therefore copied into the snapshot.
func materializeCleanLocalCISnapshot(root string, ws workspace.Config) (string, []string, func(), error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", nil, nil, err
	}
	tempDir, err := os.MkdirTemp("", checkexec.CheckTempDirPattern("gitslice-local-ci"))
	if err != nil {
		return "", nil, nil, fmt.Errorf("create local CI snapshot dir: %w", err)
	}
	_ = os.Chmod(tempDir, 0o700)
	cleanup := func() {
		removeSnapshotDir(tempDir)
	}

	var tracked map[string]workspace.BaseSnapshotFile
	if snap, snapErr := workspace.ReadBaseSnapshot(absRoot); snapErr == nil {
		tracked = snap.Files
	}
	ig := workspace.NewIgnore(absRoot, ws, tracked)

	var files []snapshotFileEntry
	var symlinks []snapshotFileEntry
	var untrackedDepDirs []string
	walkErr := filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == absRoot {
			return nil
		}
		relOS, err := filepath.Rel(absRoot, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		name := d.Name()
		if d.IsDir() {
			if name == ".gs" || name == ".git" {
				return filepath.SkipDir
			}
			if ig.Skip(rel, true) {
				return filepath.SkipDir
			}
			if isHostDependencyDirName(name) && !ig.IsTrackedDir(rel) {
				untrackedDepDirs = append(untrackedDepDirs, rel)
			}
			return nil
		}
		if workspace.HasReservedGsSegment(rel) || ig.Skip(rel, false) {
			return nil
		}
		info, lerr := d.Info()
		if lerr != nil {
			return lerr
		}
		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			symlinks = append(symlinks, snapshotFileEntry{rel: rel, srcPath: p, info: info, symlink: true})
		case mode.IsRegular():
			files = append(files, snapshotFileEntry{rel: rel, srcPath: p, info: info})
		}
		return nil
	})
	if walkErr != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("scan workspace for local CI snapshot: %w", walkErr)
	}

	writer, err := workspace.NewConfinedWriter(tempDir)
	if err != nil {
		cleanup()
		return "", nil, nil, err
	}
	writer.SetFreshRoot(true)
	defer writer.Close()

	// Clone regular files in parallel using CoW reflinks where supported.
	workers := localCISnapshotWorkers
	if len(files) < workers {
		workers = len(files)
	}
	var firstErr error
	var errOnce sync.Once
	setErr := func(e error) {
		if e != nil {
			errOnce.Do(func() { firstErr = e })
		}
	}
	if workers > 0 {
		ch := make(chan snapshotFileEntry, workers*2)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for item := range ch {
					perm := uint32(item.info.Mode().Perm())
					if perm == 0 {
						perm = 0o644
					}
					if _, _, _, cerr := writer.CloneFromFileWithInfo(item.rel, perm, item.srcPath, item.info); cerr != nil {
						setErr(fmt.Errorf("snapshot %s: %w", item.rel, cerr))
					}
				}
			}()
		}
		for _, item := range files {
			ch <- item
		}
		close(ch)
		wg.Wait()
	}
	if firstErr != nil {
		cleanup()
		return "", nil, nil, firstErr
	}

	// Preserve non-ignored symlinks (confined inside snapshot root).
	for _, item := range symlinks {
		target, lerr := os.Readlink(item.srcPath)
		if lerr != nil {
			cleanup()
			return "", nil, nil, fmt.Errorf("readlink %s: %w", item.rel, lerr)
		}
		parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(item.rel)))
		if parent != "." && parent != "" {
			if _, derr := writer.EnsureDir(parent); derr != nil {
				cleanup()
				return "", nil, nil, fmt.Errorf("mkdir %s: %w", parent, derr)
			}
		}
		dstPath := filepath.Join(tempDir, filepath.FromSlash(item.rel))
		if serr := os.Symlink(target, dstPath); serr != nil {
			cleanup()
			return "", nil, nil, fmt.Errorf("symlink %s: %w", item.rel, serr)
		}
	}

	return tempDir, untrackedDepDirs, cleanup, nil
}

func removeSnapshotDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if err := os.RemoveAll(dir); err == nil {
		return
	}
	// Make read-only files/dirs (e.g. Go module cache artifacts) writable and retry.
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else if d.Type()&os.ModeSymlink == 0 {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

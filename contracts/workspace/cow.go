package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// ConfinedWriter materializes workspace files strictly inside a single root
// directory using one opened os.Root handle, a memoized set of verified parent
// directories, and automatic copy-on-write cloning (APFS clonefile on macOS,
// FICLONE on Linux) with a one-time fallback when the filesystem does not
// support reflinks. Safe for concurrent use by multiple goroutines.
type ConfinedWriter struct {
	absRoot        string
	osRoot         *os.Root
	mu             sync.RWMutex
	ensuredDirs    map[string]struct{}
	cowUnsupported atomic.Bool
	freshRoot      atomic.Bool
}

// SetFreshRoot tells the writer that the workspace root started empty, allowing
// CloneFromFileWithInfo to skip per-file existence Lstat probes (concurrent
// collisions are still handled atomically via EEXIST retry).
func (w *ConfinedWriter) SetFreshRoot(fresh bool) {
	if w != nil {
		w.freshRoot.Store(fresh)
	}
}

// NewConfinedWriter opens a confined writer rooted at root.
func NewConfinedWriter(root string) (*ConfinedWriter, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return nil, err
	}
	osRoot, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, err
	}
	w := &ConfinedWriter{
		absRoot: absRoot,
		osRoot:  osRoot,
		ensuredDirs: map[string]struct{}{
			"":  {},
			".": {},
		},
	}
	if strings.TrimSpace(os.Getenv("GS_DISABLE_COW")) == "1" {
		w.cowUnsupported.Store(true)
	}
	return w, nil
}

// Close releases the underlying os.Root file descriptor.
func (w *ConfinedWriter) Close() error {
	if w == nil || w.osRoot == nil {
		return nil
	}
	return w.osRoot.Close()
}

// EnsureDir creates relDir under the workspace root while rejecting .gs
// segments and ancestor symlinks, caching verified directories so repeated
// writes in the same subtree avoid redundant Lstat/Mkdir walks.
func (w *ConfinedWriter) EnsureDir(relDir string) (string, error) {
	normalized := strings.TrimSpace(strings.ReplaceAll(relDir, "\\", "/"))
	normalized = strings.Trim(normalized, "/")
	if normalized == "" || normalized == "." {
		return w.absRoot, nil
	}
	osRel, err := CleanConfinedRelPath(normalized)
	if err != nil {
		return "", err
	}
	w.mu.RLock()
	_, ok := w.ensuredDirs[osRel]
	w.mu.RUnlock()
	if ok {
		return filepath.Join(w.absRoot, osRel), nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.ensuredDirs[osRel]; ok {
		return filepath.Join(w.absRoot, osRel), nil
	}
	if err := MkdirAllNoSymlinksInRoot(w.osRoot, osRel); err != nil {
		return "", err
	}
	// Record osRel and every ancestor so siblings skip locking too.
	for cur := osRel; cur != "" && cur != "."; cur = filepath.Dir(cur) {
		w.ensuredDirs[cur] = struct{}{}
	}
	return filepath.Join(w.absRoot, osRel), nil
}

// CloneFromFile materializes rel from an existing local regular file srcPath
// (typically in the shared client object cache), using copy-on-write cloning
// when supported by the underlying filesystem and falling back transparently
// to a kernel/streamed copy otherwise.
func (w *ConfinedWriter) CloneFromFile(rel string, mode uint32, srcPath string) (string, os.FileInfo, bool, error) {
	return w.CloneFromFileWithInfo(rel, mode, srcPath, nil)
}

// CloneFromFileWithInfo behaves like CloneFromFile while reusing a caller-
// provided os.FileInfo for srcPath (for example from ObjectCache.Lookup) to
// avoid redundant stat syscalls on hot hydration paths.
func (w *ConfinedWriter) CloneFromFileWithInfo(rel string, mode uint32, srcPath string, srcInfo os.FileInfo) (string, os.FileInfo, bool, error) {
	osRel, err := CleanConfinedRelPath(rel)
	if err != nil {
		return "", nil, false, err
	}
	parentRel := filepath.Dir(osRel)
	if parentRel != "." {
		if _, err := w.EnsureDir(parentRel); err != nil {
			return "", nil, false, err
		}
	}
	absTarget := filepath.Join(w.absRoot, osRel)

	dstExists := false
	if !w.freshRoot.Load() {
		if info, err := w.osRoot.Lstat(osRel); err == nil {
			if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
				return "", nil, false, fmt.Errorf("cannot overwrite directory %q with file", rel)
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				if err := w.osRoot.Remove(osRel); err != nil && !errors.Is(err, os.ErrNotExist) {
					return "", nil, false, err
				}
			} else {
				dstExists = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", nil, false, err
		}
	}

	if IsSymlinkMode(mode) {
		f, err := os.Open(srcPath)
		if err != nil {
			return "", nil, false, err
		}
		defer f.Close()
		target, info, _, err := w.writeConfinedPrepared(osRel, parentRel, absTarget, mode, f)
		return target, info, false, err
	}

	fileMode := regularFileMode(mode)
	if !w.cowUnsupported.Load() {
		cloned, unsupported, info, err := cloneFileIntoRoot(w.osRoot, w.absRoot, osRel, absTarget, dstExists, fileMode, srcPath, srcInfo)
		if unsupported {
			w.cowUnsupported.Store(true)
		}
		if err != nil {
			return absTarget, nil, false, err
		}
		if cloned {
			return absTarget, info, true, nil
		}
		if info != nil {
			// Platform clone helper already completed the fallback copy (e.g. Linux).
			return absTarget, info, false, nil
		}
	}

	info, err := w.copyFromFile(osRel, fileMode, srcPath)
	return absTarget, info, false, err
}

// WriteFromReader writes a regular file or validated relative symlink strictly
// inside the workspace root using the open os.Root and memoized directories.
func (w *ConfinedWriter) WriteFromReader(rel string, mode uint32, r io.Reader) (string, os.FileInfo, int64, error) {
	osRel, err := CleanConfinedRelPath(rel)
	if err != nil {
		return "", nil, 0, err
	}
	parentRel := filepath.Dir(osRel)
	if parentRel != "." {
		if _, err := w.EnsureDir(parentRel); err != nil {
			return "", nil, 0, err
		}
	}
	absTarget := filepath.Join(w.absRoot, osRel)

	if info, err := w.osRoot.Lstat(osRel); err == nil {
		if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
			return "", nil, 0, fmt.Errorf("cannot overwrite directory %q with file", rel)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if err := w.osRoot.Remove(osRel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", nil, 0, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, 0, err
	}

	return w.writeConfinedPrepared(osRel, parentRel, absTarget, mode, r)
}

func (w *ConfinedWriter) writeConfinedPrepared(osRel, parentRel, absTarget string, mode uint32, r io.Reader) (string, os.FileInfo, int64, error) {
	if IsSymlinkMode(mode) {
		data, err := io.ReadAll(r)
		if err != nil {
			return "", nil, 0, err
		}
		link := string(data)
		if IsSafeRelativeSymlink(w.absRoot, absTarget, link) {
			if parentRel != "." {
				if err := EnsureNoAncestorSymlinksInRoot(w.osRoot, parentRel); err != nil {
					return "", nil, 0, err
				}
			}
			if err := w.osRoot.Remove(osRel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", nil, 0, err
			}
			if err := os.Symlink(link, absTarget); err == nil {
				info, _ := os.Lstat(absTarget)
				return absTarget, info, int64(len(data)), nil
			}
		}
		r = bytes.NewReader(data)
		mode = 0o100644
	}

	fileMode := regularFileMode(mode)
	f, err := w.osRoot.OpenFile(osRel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, fileMode)
	if err != nil {
		return "", nil, 0, err
	}
	n, copyErr := io.Copy(f, r)
	chmodErr := f.Chmod(fileMode)
	info, _ := f.Stat()
	closeErr := f.Close()
	if copyErr != nil {
		return absTarget, nil, n, copyErr
	}
	if chmodErr != nil {
		return absTarget, nil, n, chmodErr
	}
	if closeErr != nil {
		return absTarget, nil, n, closeErr
	}
	return absTarget, info, n, nil
}

func (w *ConfinedWriter) copyFromFile(osRel string, fileMode fs.FileMode, srcPath string) (os.FileInfo, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	dst, err := w.osRoot.OpenFile(osRel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, fileMode)
	if err != nil {
		return nil, err
	}
	_, copyErr := io.Copy(dst, src)
	chmodErr := dst.Chmod(fileMode)
	info, _ := dst.Stat()
	closeErr := dst.Close()
	if copyErr != nil {
		return nil, copyErr
	}
	if chmodErr != nil {
		return nil, chmodErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return info, nil
}

func regularFileMode(mode uint32) fs.FileMode {
	if mode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// CloneConfinedFile is a convenience one-shot wrapper around ConfinedWriter.CloneFromFile.
func CloneConfinedFile(root, rel string, mode uint32, srcPath string) (string, int64, bool, error) {
	w, err := NewConfinedWriter(root)
	if err != nil {
		return "", 0, false, err
	}
	defer w.Close()
	target, info, cloned, err := w.CloneFromFile(rel, mode, srcPath)
	if err != nil {
		return target, 0, cloned, err
	}
	var size int64
	if info != nil {
		size = info.Size()
	}
	return target, size, cloned, nil
}

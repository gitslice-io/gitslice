//go:build darwin

package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

type clonedFileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

func (c clonedFileInfo) Name() string       { return c.name }
func (c clonedFileInfo) Size() int64        { return c.size }
func (c clonedFileInfo) Mode() fs.FileMode  { return c.mode }
func (c clonedFileInfo) ModTime() time.Time { return c.modTime }
func (c clonedFileInfo) IsDir() bool        { return false }
func (c clonedFileInfo) Sys() any           { return nil }

// cloneFileIntoRoot attempts an APFS copy-on-write clone of srcPath into
// osRoot/osRel using clonefile(2). The caller (ConfinedWriter.CloneFromFileWithInfo)
// has already verified and memoized parentRel via EnsureDir, so this hot path
// executes only clonefile(2) + fchmodat(AT_SYMLINK_NOFOLLOW) on the common path.
// When dstExists is true or a concurrent creator races with EEXIST (for example,
// case-colliding paths on case-insensitive APFS), it clones to a sibling temp
// file, chmods it, and atomically renames over absTarget.
func cloneFileIntoRoot(osRoot *os.Root, absRoot, osRel, absTarget string, dstExists bool, fileMode fs.FileMode, srcPath string, srcInfo os.FileInfo) (cloned bool, unsupported bool, info os.FileInfo, err error) {
	if srcInfo == nil {
		linfo, err := os.Lstat(srcPath)
		if err != nil {
			return false, false, nil, err
		}
		srcInfo = linfo
	}
	if !srcInfo.Mode().IsRegular() {
		return false, false, nil, errors.New("cow source is not a regular file")
	}

	parentRel := filepath.Dir(osRel)
	cloneRel := osRel
	cloneAbs := absTarget
	useTemp := dstExists
	makeTemp := func() {
		var suffix [8]byte
		_, _ = rand.Read(suffix[:])
		tmpBase := ".gs-cow-" + hex.EncodeToString(suffix[:])
		if parentRel == "." {
			cloneRel = tmpBase
		} else {
			cloneRel = filepath.Join(parentRel, tmpBase)
		}
		cloneAbs = filepath.Join(absRoot, cloneRel)
	}
	if useTemp {
		makeTemp()
	}

	if err := unix.Clonefile(srcPath, cloneAbs, unix.CLONE_NOFOLLOW); err != nil {
		if isCowUnsupportedErr(err) {
			return false, true, nil, nil
		}
		// If a concurrent creator raced on !dstExists (for example, two
		// case-colliding paths on case-insensitive APFS), retry via a temp
		// clone + chmod + atomic rename instead of falling back to O_WRONLY
		// over a momentarily 0400 sibling clone.
		if errors.Is(err, unix.EEXIST) && !useTemp {
			useTemp = true
			makeTemp()
			if retryErr := unix.Clonefile(srcPath, cloneAbs, unix.CLONE_NOFOLLOW); retryErr != nil {
				if isCowUnsupportedErr(retryErr) {
					return false, true, nil, nil
				}
				return false, false, nil, retryErr
			}
		} else {
			return false, false, nil, err
		}
	}

	// Cached objects are 0400 read-only; workspace files must be writable.
	// Use AT_SYMLINK_NOFOLLOW so a racing symlink is never followed.
	if err := unix.Fchmodat(unix.AT_FDCWD, cloneAbs, uint32(fileMode), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		_ = osRoot.Remove(cloneRel)
		return false, false, nil, err
	}

	if useTemp {
		if err := os.Rename(cloneAbs, absTarget); err != nil {
			_ = osRoot.Remove(cloneRel)
			return false, false, nil, err
		}
	}

	// APFS clonefile(2) preserves the source file's exact size and mtime, and
	// fchmodat does not modify either; synthesize FileInfo to avoid extra open/stat calls.
	info = clonedFileInfo{
		name:    filepath.Base(osRel),
		size:    srcInfo.Size(),
		mode:    fileMode,
		modTime: srcInfo.ModTime(),
	}
	return true, false, info, nil
}

func isCowUnsupportedErr(err error) bool {
	return errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EPERM) ||
		errors.Is(err, unix.EROFS)
}

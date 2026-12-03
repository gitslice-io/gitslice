//go:build darwin

package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// cloneFileIntoRoot attempts an APFS copy-on-write clone of srcPath into
// osRoot/osRel using clonefile(2). When dstExists is true, it clones to a
// sibling temp file and atomically renames over osRel so an EXDEV/ENOTSUP
// fallback never clobbers the existing file.
func cloneFileIntoRoot(osRoot *os.Root, absRoot, osRel, absTarget string, dstExists bool, fileMode fs.FileMode, srcPath string) (cloned bool, unsupported bool, info os.FileInfo, err error) {
	linfo, err := os.Lstat(srcPath)
	if err != nil {
		return false, false, nil, err
	}
	if !linfo.Mode().IsRegular() {
		return false, false, nil, errors.New("cow source is not a regular file")
	}

	parentRel := filepath.Dir(osRel)
	if parentRel != "." {
		if err := EnsureNoAncestorSymlinksInRoot(osRoot, parentRel); err != nil {
			return false, false, nil, err
		}
	}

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

	f, err := osRoot.Open(cloneRel)
	if err != nil {
		_ = osRoot.Remove(cloneRel)
		return false, false, nil, err
	}
	cinfo, statErr := f.Stat()
	if statErr != nil || !cinfo.Mode().IsRegular() {
		_ = f.Close()
		_ = osRoot.Remove(cloneRel)
		if statErr != nil {
			return false, false, nil, statErr
		}
		return false, false, nil, errors.New("cloned file is not a regular file")
	}
	// Cached objects are 0400 read-only; workspace files must be writable.
	if err := f.Chmod(fileMode); err != nil {
		_ = f.Close()
		_ = osRoot.Remove(cloneRel)
		return false, false, nil, err
	}
	if st, err := f.Stat(); err == nil {
		info = st
	}
	if err := f.Close(); err != nil {
		_ = osRoot.Remove(cloneRel)
		return false, false, nil, err
	}

	if useTemp {
		if err := os.Rename(cloneAbs, absTarget); err != nil {
			_ = osRoot.Remove(cloneRel)
			return false, false, nil, err
		}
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

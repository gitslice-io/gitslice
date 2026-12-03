//go:build darwin

package lazyfs

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// cloneLocalFile attempts an APFS copy-on-write clone of src into
// dstDir/dstName. dstName must not exist yet. It returns (true, nil) on
// success, (false, nil) when cloning is unsupported or cannot be used safely
// (caller should fall back to io.Copy), or (false, err) on a hard I/O error
// after cloning.
func cloneLocalFile(src *os.File, filesRoot *os.Root, dstDir, dstName string, noSync bool) (bool, error) {
	srcPath := src.Name()
	if srcPath == "" {
		return false, nil
	}
	linfo, err := os.Lstat(srcPath)
	if err != nil || !linfo.Mode().IsRegular() {
		return false, nil
	}
	sinfo, err := src.Stat()
	if err != nil || !sinfo.Mode().IsRegular() || !os.SameFile(linfo, sinfo) {
		return false, nil
	}
	if err := verifyRealDir(dstDir); err != nil {
		return false, nil
	}
	dstPath := filepath.Join(dstDir, dstName)
	if err := unix.Clonefile(srcPath, dstPath, unix.CLONE_NOFOLLOW); err != nil {
		return false, nil
	}
	cloned, err := filesRoot.Open(dstName)
	if err != nil {
		_ = filesRoot.Remove(dstName)
		return false, nil
	}
	cinfo, err := cloned.Stat()
	if err != nil || !cinfo.Mode().IsRegular() {
		_ = cloned.Close()
		_ = filesRoot.Remove(dstName)
		return false, nil
	}
	// Cached base objects may be read-only (e.g. 0400); local layer files must
	// be writable by the owner.
	if err := cloned.Chmod(0o600); err != nil {
		_ = cloned.Close()
		_ = filesRoot.Remove(dstName)
		return false, nil
	}
	if !noSync {
		if err := cloned.Sync(); err != nil {
			_ = cloned.Close()
			_ = filesRoot.Remove(dstName)
			return false, err
		}
	}
	if err := cloned.Close(); err != nil {
		_ = filesRoot.Remove(dstName)
		return false, err
	}
	return true, nil
}

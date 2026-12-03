//go:build linux

package lazyfs

import (
	"os"

	"golang.org/x/sys/unix"
)

// cloneLocalFile attempts a Linux FICLONE copy-on-write reflink of src into
// filesRoot/dstName. It returns (true, nil) on success, (false, nil) when the
// filesystem does not support reflinks (caller should fall back to io.Copy),
// or (false, err) on a hard I/O error.
func cloneLocalFile(src *os.File, filesRoot *os.Root, _ string, dstName string, noSync bool) (bool, error) {
	sinfo, err := src.Stat()
	if err != nil || !sinfo.Mode().IsRegular() {
		return false, nil
	}
	dstFile, err := filesRoot.OpenFile(dstName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	if err := unix.IoctlFileClone(int(dstFile.Fd()), int(src.Fd())); err != nil {
		_ = dstFile.Close()
		_ = filesRoot.Remove(dstName)
		return false, nil
	}
	if !noSync {
		if err := dstFile.Sync(); err != nil {
			_ = dstFile.Close()
			_ = filesRoot.Remove(dstName)
			return false, err
		}
	}
	if err := dstFile.Close(); err != nil {
		_ = filesRoot.Remove(dstName)
		return false, err
	}
	return true, nil
}

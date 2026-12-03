//go:build linux

package workspace

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// cloneMetadataFile atomically materializes dstPath from srcPath (inside .gs/)
// using FICLONE when supported, falling back to kernel copy_file_range.
func cloneMetadataFile(srcPath, dstPath string, fileMode fs.FileMode) error {
	src, err := os.OpenFile(srcPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer src.Close()

	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, ".gs-meta-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	cloned := false
	if strings.TrimSpace(os.Getenv("GS_DISABLE_COW")) != "1" {
		if err := unix.IoctlFileClone(int(tmp.Fd()), int(src.Fd())); err == nil {
			cloned = true
		} else if !isCowUnsupportedErr(err) {
			_ = tmp.Close()
			return err
		}
	}
	if !cloned {
		if _, err := io.Copy(tmp, src); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

//go:build darwin

package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// cloneMetadataFile atomically materializes dstPath from srcPath (inside .gs/)
// using APFS clonefile(2) when supported, falling back to a regular copy.
func cloneMetadataFile(srcPath, dstPath string, fileMode fs.FileMode) error {
	dir := filepath.Dir(dstPath)
	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	tmpPath := filepath.Join(dir, ".gs-meta-"+hex.EncodeToString(suffix[:])+".tmp")
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	cloned := false
	if strings.TrimSpace(os.Getenv("GS_DISABLE_COW")) != "1" {
		if err := unix.Clonefile(srcPath, tmpPath, unix.CLONE_NOFOLLOW); err == nil {
			if err := os.Chmod(tmpPath, fileMode); err != nil {
				return err
			}
			cloned = true
		} else if !isCowUnsupportedErr(err) {
			return err
		}
	}
	if !cloned {
		src, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		defer src.Close()
		tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileMode)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tmp, src)
		chmodErr := tmp.Chmod(fileMode)
		closeErr := tmp.Close()
		if copyErr != nil {
			return copyErr
		}
		if chmodErr != nil {
			return chmodErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

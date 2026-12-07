//go:build linux

package workspace

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// cloneFileIntoRoot attempts a Linux FICLONE copy-on-write reflink of srcPath
// into osRoot/osRel. If the filesystem or cross-device mount does not support
// reflinks, it falls back immediately to copying through the already-open fds
// (which uses copy_file_range in the kernel) and reports unsupported=true so
// subsequent writes in the same ConfinedWriter skip the ioctl.
func cloneFileIntoRoot(osRoot *os.Root, _, osRel, _ string, _ bool, fileMode fs.FileMode, srcPath string, srcInfo os.FileInfo) (cloned bool, unsupported bool, info os.FileInfo, err error) {
	if srcInfo != nil && !srcInfo.Mode().IsRegular() {
		return false, false, nil, errors.New("cow source is not a regular file")
	}
	src, err := os.OpenFile(srcPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, false, nil, err
	}
	defer src.Close()
	if srcInfo == nil {
		sinfo, err := src.Stat()
		if err != nil {
			return false, false, nil, err
		}
		if !sinfo.Mode().IsRegular() {
			return false, false, nil, errors.New("cow source is not a regular file")
		}
	}

	dst, err := osRoot.OpenFile(osRel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, fileMode)
	if err != nil {
		return false, false, nil, err
	}
	if cloneErr := unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())); cloneErr == nil {
		chmodErr := dst.Chmod(fileMode)
		st, statErr := dst.Stat()
		closeErr := dst.Close()
		if chmodErr != nil {
			return false, false, nil, chmodErr
		}
		if closeErr != nil {
			return false, false, nil, closeErr
		}
		if statErr == nil {
			info = st
		}
		return true, false, info, nil
	} else if !isCowUnsupportedErr(cloneErr) {
		_ = dst.Close()
		return false, false, nil, cloneErr
	}

	// Reflink unsupported (e.g. ext4, tmpfs, or cross-device EXDEV): copy using
	// the open file descriptors so Go's io.Copy can use copy_file_range(2).
	_, copyErr := io.Copy(dst, src)
	chmodErr := dst.Chmod(fileMode)
	st, statErr := dst.Stat()
	closeErr := dst.Close()
	if copyErr != nil {
		return false, true, nil, copyErr
	}
	if chmodErr != nil {
		return false, true, nil, chmodErr
	}
	if closeErr != nil {
		return false, true, nil, closeErr
	}
	if statErr == nil {
		info = st
	}
	return false, true, info, nil
}

func isCowUnsupportedErr(err error) bool {
	return errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.ETXTBSY) ||
		errors.Is(err, unix.EPERM) ||
		errors.Is(err, unix.EACCES) ||
		errors.Is(err, unix.EROFS) ||
		errors.Is(err, unix.EBADF)
}

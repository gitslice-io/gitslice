//go:build linux

package mountd

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const bindRedirectSupported = true

var (
	osBindMount     = linuxBindMount
	osBindUnmount   = linuxBindUnmount
	osIsBindMounted = IsMounted
)

func linuxBindMount(source, target string) error {
	return unix.Mount(source, target, "", unix.MS_BIND, "")
}

func linuxBindUnmount(target string) error {
	err := unix.Unmount(target, 0)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	if errors.Is(err, unix.EBUSY) {
		if detachErr := unix.Unmount(target, unix.MNT_DETACH); detachErr == nil {
			return nil
		}
	}
	return err
}

func isBindPermissionErr(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, os.ErrPermission)
}

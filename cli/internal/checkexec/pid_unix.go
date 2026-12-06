//go:build unix

package checkexec

import (
	"errors"
	"syscall"
)

func isHostPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

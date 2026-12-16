//go:build !windows

package cache

import (
	"os/exec"
	"syscall"
)

func detachAutoPruneCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

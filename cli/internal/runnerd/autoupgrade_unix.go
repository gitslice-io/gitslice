//go:build !windows

package runnerd

import (
	"os"
	"syscall"
)

// RestartUpgradedRunner hands execution over to the newly installed gs binary.
// Under launchd/systemd, it returns nil so the runner exits cleanly and the
// service manager immediately restarts the new binary. In a foreground terminal
// on Unix, it replaces the current process image in-place via syscall.Exec.
func RestartUpgradedRunner(binaryPath string, args, env []string) error {
	if RunningUnderServiceManager(env) {
		return nil
	}
	if len(args) == 0 {
		args = os.Args
	}
	if len(args) == 0 {
		args = []string{binaryPath}
	}
	return syscall.Exec(binaryPath, args, env)
}

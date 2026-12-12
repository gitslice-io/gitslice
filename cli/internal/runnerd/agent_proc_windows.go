//go:build windows

package runnerd

import (
	"os/exec"
	"time"
)

func configureAgentProcessGroup(_ *exec.Cmd) {}

func terminateAgentProcessGroup(cmd *exec.Cmd, _ time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

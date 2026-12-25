package checkexec

import (
	"errors"
	"os/exec"
	"time"
)

// runtimeCommandWaitDelay bounds how long short-lived container-runtime CLI
// commands (info, system df, inspect, ls, rm, prune, network/volume helpers)
// wait for stdout/stderr pipes to close after the direct child exits or its
// context is canceled. Rootless Podman can fork a long-lived userns/pause
// process that inherits stdout/stderr and survives after the podman CLI exits;
// without WaitDelay, Go's os/exec.Cmd.Wait blocks indefinitely in
// awaitGoroutines waiting for EOF on those pipes.
var runtimeCommandWaitDelay = 500 * time.Millisecond

func isBenignWaitDelay(cmd *exec.Cmd, err error) bool {
	return errors.Is(err, exec.ErrWaitDelay) && cmd != nil && cmd.ProcessState != nil && cmd.ProcessState.Success()
}

func ensureRuntimeWaitDelay(cmd *exec.Cmd) {
	if cmd != nil && cmd.WaitDelay == 0 {
		cmd.WaitDelay = runtimeCommandWaitDelay
	}
}

func runRuntimeCmd(cmd *exec.Cmd) error {
	ensureRuntimeWaitDelay(cmd)
	err := cmd.Run()
	if isBenignWaitDelay(cmd, err) {
		return nil
	}
	return err
}

func outputRuntimeCmd(cmd *exec.Cmd) ([]byte, error) {
	ensureRuntimeWaitDelay(cmd)
	out, err := cmd.Output()
	if isBenignWaitDelay(cmd, err) {
		return out, nil
	}
	return out, err
}

func combinedOutputRuntimeCmd(cmd *exec.Cmd) ([]byte, error) {
	ensureRuntimeWaitDelay(cmd)
	out, err := cmd.CombinedOutput()
	if isBenignWaitDelay(cmd, err) {
		return out, nil
	}
	return out, err
}

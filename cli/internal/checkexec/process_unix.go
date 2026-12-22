//go:build unix

package checkexec

import (
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type processGroup struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	exited bool
	timer  *time.Timer
}

func newProcessGroup(cmd *exec.Cmd) *processGroup {
	pg := &processGroup{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return pg.Kill()
	}
	return pg
}

// newGracefulProcessGroup configures cmd in its own process group and sends
// SIGTERM on context cancellation, escalating to SIGKILL only if the process
// group has not exited after grace. This prevents abruptly SIGKILLing rootless
// Podman while it holds libpod BoltDB or SHM semaphore locks.
func newGracefulProcessGroup(cmd *exec.Cmd, grace time.Duration) *processGroup {
	pg := &processGroup{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if grace <= 0 {
			return pg.Kill()
		}
		err := pg.Terminate()
		pg.mu.Lock()
		if !pg.exited && pg.timer == nil {
			pg.timer = time.AfterFunc(grace, func() {
				_ = pg.Kill()
			})
		}
		pg.mu.Unlock()
		return err
	}
	return pg
}

func (pg *processGroup) Run(cmd *exec.Cmd) error {
	err := cmd.Run()
	pg.markExited()
	return err
}

func (pg *processGroup) markExited() {
	if pg == nil {
		return
	}
	pg.mu.Lock()
	pg.exited = true
	if pg.timer != nil {
		pg.timer.Stop()
		pg.timer = nil
	}
	pg.mu.Unlock()
}

func (pg *processGroup) Terminate() error {
	return pg.signal(syscall.SIGTERM)
}

func (pg *processGroup) Kill() error {
	return pg.signal(syscall.SIGKILL)
}

func (pg *processGroup) signal(sig syscall.Signal) error {
	if pg == nil {
		return nil
	}
	pg.mu.Lock()
	exited := pg.exited
	cmd := pg.cmd
	pg.mu.Unlock()
	if exited || cmd == nil || cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-cmd.Process.Pid, sig)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

func (pg *processGroup) Close() {
	pg.markExited()
}

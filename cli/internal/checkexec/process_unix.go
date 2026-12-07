//go:build unix

package checkexec

import (
	"os/exec"
	"syscall"
)

type processGroup struct {
	cmd *exec.Cmd
}

func newProcessGroup(cmd *exec.Cmd) *processGroup {
	pg := &processGroup{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return pg.Kill()
	}
	return pg
}

func (pg *processGroup) Run(cmd *exec.Cmd) error {
	return cmd.Run()
}

func (pg *processGroup) Kill() error {
	if pg == nil || pg.cmd == nil || pg.cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-pg.cmd.Process.Pid, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

func (pg *processGroup) Close() {}

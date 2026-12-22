//go:build !unix && !windows

package checkexec

import (
	"os/exec"
	"time"
)

type processGroup struct {
	cmd *exec.Cmd
}

func newProcessGroup(cmd *exec.Cmd) *processGroup {
	pg := &processGroup{cmd: cmd}
	cmd.Cancel = func() error {
		return pg.Kill()
	}
	return pg
}

func newGracefulProcessGroup(cmd *exec.Cmd, _ time.Duration) *processGroup {
	return newProcessGroup(cmd)
}

func (pg *processGroup) Run(cmd *exec.Cmd) error {
	return cmd.Run()
}

func (pg *processGroup) Terminate() error {
	return pg.Kill()
}

func (pg *processGroup) Kill() error {
	if pg == nil || pg.cmd == nil || pg.cmd.Process == nil {
		return nil
	}
	return pg.cmd.Process.Kill()
}

func (pg *processGroup) Close() {}

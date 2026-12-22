//go:build windows

package checkexec

import (
	"os/exec"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processGroup struct {
	mu  sync.Mutex
	cmd *exec.Cmd
	job windows.Handle
}

func newProcessGroup(cmd *exec.Cmd) *processGroup {
	pg := &processGroup{cmd: cmd}
	if job, err := createKillOnCloseJob(); err == nil {
		pg.job = job
	}
	cmd.Cancel = func() error {
		return pg.Kill()
	}
	return pg
}

func newGracefulProcessGroup(cmd *exec.Cmd, _ time.Duration) *processGroup {
	return newProcessGroup(cmd)
}

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func (pg *processGroup) Run(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	pg.assignProcess(cmd)
	return cmd.Wait()
}

func (pg *processGroup) assignProcess(cmd *exec.Cmd) {
	pg.mu.Lock()
	job := pg.job
	pg.mu.Unlock()
	if job == 0 || cmd == nil || cmd.Process == nil {
		return
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(proc)
	_ = windows.AssignProcessToJobObject(job, proc)
}

func (pg *processGroup) Terminate() error {
	return pg.Kill()
}

func (pg *processGroup) Kill() error {
	pg.mu.Lock()
	job := pg.job
	cmd := pg.cmd
	pg.mu.Unlock()

	var termErr error
	if job != 0 {
		termErr = windows.TerminateJobObject(job, 1)
	}
	if cmd != nil && cmd.Process != nil {
		if killErr := cmd.Process.Kill(); termErr != nil {
			return killErr
		}
	}
	return termErr
}

func (pg *processGroup) Close() {
	pg.mu.Lock()
	job := pg.job
	pg.job = 0
	pg.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

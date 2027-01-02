//go:build !linux

package exec

import (
	"bytes"
	"context"
	"errors"
	osexec "os/exec"
	"time"
)

func runTracedCommand(ctx context.Context, req CommandRequest, resolvedBin string, envSlice []string, waitDelay time.Duration) CommandResult {
	cmd := osexec.CommandContext(ctx, resolvedBin, req.Argv[1:]...)
	cmd.Dir = req.WorkDir
	cmd.WaitDelay = waitDelay
	cmd.Env = envSlice
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	code := 0
	if err != nil && !errors.Is(err, osexec.ErrWaitDelay) {
		var exitErr *osexec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = 1
		}
	} else if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() != 0 {
		code = cmd.ProcessState.ExitCode()
	}
	return CommandResult{
		ExitCode: code,
		Output:   out.String(),
		Trace: &TraceResult{
			Incomplete: true,
			Reason:     "live strace dependency tracing is only supported on Linux",
		},
	}
}

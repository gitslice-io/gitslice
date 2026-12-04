//go:build !linux && !darwin

package mountd

import (
	"context"
	"errors"
)

// ErrTakeoverUnsupported reports that mount takeover is not supported on this platform.
var ErrTakeoverUnsupported = errors.New("mount takeover is not supported")

// TakeoverResult summarizes a completed or skipped supervisor restart.
type TakeoverResult struct {
	OldPID     int      `json:"old_pid,omitempty"`
	NewPID     int      `json:"new_pid,omitempty"`
	Workspaces []string `json:"workspaces,omitempty"`
	TookOver   bool     `json:"took_over"`
}

// RunSupervisorWithTakeover is unsupported on non-Unix platforms.
func (e Env) RunSupervisorWithTakeover(ctx context.Context) error { return errUnsupported() }

// RestartSupervisor is unsupported on non-Unix platforms.
func (e Env) RestartSupervisor(ctx context.Context) (TakeoverResult, error) {
	return TakeoverResult{}, errUnsupported()
}

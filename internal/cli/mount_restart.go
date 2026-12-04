package cli

import (
	"context"
	"fmt"
)

type mountRestartOutput struct {
	Restarted  bool     `json:"restarted"`
	OldPID     int      `json:"old_pid,omitempty"`
	NewPID     int      `json:"new_pid,omitempty"`
	Workspaces []string `json:"workspaces,omitempty"`
	Message    string   `json:"message,omitempty"`
}

func (r Runner) runMountRestart(ctx context.Context, opts commandOptions) error {
	res, err := r.mountEnv(ctx).RestartSupervisor(ctx)
	if err != nil {
		return err
	}
	out := mountRestartOutput{
		Restarted:  res.TookOver,
		OldPID:     res.OldPID,
		NewPID:     res.NewPID,
		Workspaces: res.Workspaces,
	}
	if !res.TookOver {
		out.Message = "no mount supervisor is running"
	}
	return writeSchemaOutput(r, opts, out, func() error {
		if !res.TookOver {
			fmt.Fprintln(r.Stdout, "no mount supervisor is running")
			return nil
		}
		noun := "workspaces"
		if len(res.Workspaces) == 1 {
			noun = "workspace"
		}
		fmt.Fprintf(r.Stdout, "restarted mount supervisor (pid %d -> %d, %d %s transferred)\n", res.OldPID, res.NewPID, len(res.Workspaces), noun)
		return nil
	})
}

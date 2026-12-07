package mount

import (
	"context"
	"fmt"

	"gitslice.io/gitslice/cli/clibase"
)

// RestartOutput is the structured JSON output of `gs mount restart`.
type RestartOutput struct {
	Restarted  bool     `json:"restarted"`
	OldPID     int      `json:"old_pid,omitempty"`
	NewPID     int      `json:"new_pid,omitempty"`
	Workspaces []string `json:"workspaces,omitempty"`
	Message    string   `json:"message,omitempty"`
}

func runMountRestart(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	res, err := MountEnv(app, deps, ctx).RestartSupervisor(ctx)
	if err != nil {
		return err
	}
	out := RestartOutput{
		Restarted:  res.TookOver,
		OldPID:     res.OldPID,
		NewPID:     res.NewPID,
		Workspaces: res.Workspaces,
	}
	if !res.TookOver {
		out.Message = "no mount supervisor is running"
	}
	return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
		if !res.TookOver {
			fmt.Fprintln(app.Stdout(), "no mount supervisor is running")
			return nil
		}
		noun := "workspaces"
		if len(res.Workspaces) == 1 {
			noun = "workspace"
		}
		fmt.Fprintf(app.Stdout(), "restarted mount supervisor (pid %d -> %d, %d %s transferred)\n", res.OldPID, res.NewPID, len(res.Workspaces), noun)
		return nil
	})
}

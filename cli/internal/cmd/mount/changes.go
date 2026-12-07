package mount

import (
	"context"
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/mountd"
)

// ChangesOutput is the structured JSON output of `gs mount changes`.
type ChangesOutput struct {
	ID         string               `json:"id"`
	Ref        string               `json:"ref"`
	MountPath  string               `json:"mount_path"`
	CurrentSeq uint64               `json:"current_seq"`
	Truncated  bool                 `json:"truncated"`
	Events     []mountd.ChangeEvent `json:"events"`
}

func runMountChanges(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector string, since uint64) error {
	_ = ctx
	rec, err := FindRecord(app, deps, selector)
	if err != nil {
		return err
	}
	reply, err := CallDaemon(app, deps, rec.ID, mountd.ControlRequest{Op: "changes", Since: since})
	if err != nil {
		if errors.Is(err, mountd.ErrUnreachable) {
			return clibase.UserError("not_mounted", rec.MountPath+" is not mounted", "Run gs mount "+rec.MountPath+" first.")
		}
		return err
	}
	events := reply.Events
	if events == nil {
		events = []mountd.ChangeEvent{}
	}
	out := ChangesOutput{
		ID:         rec.ID,
		Ref:        rec.Account + ":" + rec.Slice,
		MountPath:  rec.MountPath,
		CurrentSeq: reply.CurrentSeq,
		Truncated:  reply.Truncated,
		Events:     events,
	}
	return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
		if out.Truncated {
			fmt.Fprintf(app.Stdout(), "note: change journal wrapped since sequence %d; older events were evicted\n", since)
		}
		if len(out.Events) == 0 {
			fmt.Fprintf(app.Stdout(), "no changes since sequence %d (current sequence: %d)\n", since, out.CurrentSeq)
			return nil
		}
		tw := tabwriter.NewWriter(app.Stdout(), 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SEQ\tTIME\tOP\tPATH")
		for _, ev := range out.Events {
			ts := "-"
			if !ev.Time.IsZero() {
				ts = ev.Time.UTC().Format(time.RFC3339)
			}
			displayPath := ev.Path
			if ev.OldPath != "" {
				displayPath = ev.OldPath + " -> " + ev.Path
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", ev.Seq, ts, ev.Op, displayPath)
		}
		_ = tw.Flush()
		fmt.Fprintf(app.Stdout(), "current sequence: %d\n", out.CurrentSeq)
		return nil
	})
}

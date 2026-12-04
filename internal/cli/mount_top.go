package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"gitslice.io/gitslice/internal/mountd"
)

type mountTopOutput struct {
	ID        string                     `json:"id"`
	Ref       string                     `json:"ref"`
	MountPath string                     `json:"mount_path"`
	PID       int                        `json:"pid"`
	Processes []mountd.ProcessAccessStat `json:"processes"`
	InFlight  []mountd.InFlightOp        `json:"in_flight"`
}

func (r Runner) runMountTop(ctx context.Context, opts commandOptions, selector string, interval time.Duration, sortBy string) error {
	if interval < 0 {
		return userError("invalid_args", "interval must not be negative", "Pass a positive duration such as --interval 1s, or omit it for a single snapshot.")
	}
	sortBy = strings.ToLower(strings.TrimSpace(sortBy))
	if sortBy == "" {
		sortBy = "fetches"
	}
	switch sortBy {
	case "fetches", "bytes", "opens":
	default:
		return userError("invalid_args", "unsupported --sort value "+sortBy, "Use --sort fetches, --sort bytes, or --sort opens.")
	}
	rec, err := r.findMountRecord(selector)
	if err != nil {
		return err
	}

	fetchOnce := func() (mountTopOutput, error) {
		reply, err := r.callMountDaemon(rec.ID, mountControlRequest{Op: "top"})
		if err != nil {
			if errors.Is(err, errMountUnreachable) {
				return mountTopOutput{}, userError("not_mounted", rec.MountPath+" is not mounted", "Run gs mount "+rec.MountPath+" first.")
			}
			return mountTopOutput{}, err
		}
		procs := append([]mountd.ProcessAccessStat(nil), reply.Processes...)
		mountd.SortProcessStats(procs, sortBy)
		if procs == nil {
			procs = []mountd.ProcessAccessStat{}
		}
		inFlight := append([]mountd.InFlightOp(nil), reply.InFlight...)
		if inFlight == nil {
			inFlight = []mountd.InFlightOp{}
		}
		return mountTopOutput{
			ID:        rec.ID,
			Ref:       rec.Account + ":" + rec.Slice,
			MountPath: rec.MountPath,
			PID:       reply.PID,
			Processes: procs,
			InFlight:  inFlight,
		}, nil
	}

	renderText := func(out mountTopOutput) error {
		fmt.Fprintf(r.Stdout, "%s (%s) daemon pid %d  sorted by %s\n", out.Ref, out.MountPath, out.PID, sortBy)
		if len(out.Processes) == 0 {
			fmt.Fprintln(r.Stdout, "no process activity recorded yet")
		} else {
			tw := tabwriter.NewWriter(r.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "PID\tPROCESS\tOPENS\tFETCHES\tHITS\tBYTES\tERRORS\tLAST PATH")
			for _, p := range out.Processes {
				name := p.Process
				if name == "" {
					name = "-"
				}
				lastPath := p.LastPath
				if lastPath == "" {
					lastPath = "-"
				}
				fmt.Fprintf(tw, "%d\t%s\t%d\t%d\t%d\t%s\t%d\t%s\n",
					p.PID, name, p.Opens, p.Fetches, p.CacheHits, humanBytes(p.FetchedBytes), p.Errors, lastPath)
			}
			_ = tw.Flush()
		}
		if len(out.InFlight) > 0 {
			fmt.Fprintf(r.Stdout, "\nIn-flight (%d):\n", len(out.InFlight))
			tw := tabwriter.NewWriter(r.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "PID\tPROCESS\tOP\tDURATION\tPATH")
			for _, op := range out.InFlight {
				name := op.Process
				if name == "" {
					name = "-"
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%dms\t%s\n", op.PID, name, op.Op, op.DurationMs, op.Path)
			}
			_ = tw.Flush()
		}
		return nil
	}

	if interval == 0 {
		out, err := fetchOnce()
		if err != nil {
			return err
		}
		return writeSchemaOutput(r, opts, out, func() error {
			return renderText(out)
		})
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	first := true
	for {
		out, err := fetchOnce()
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			enc := json.NewEncoder(r.Stdout)
			if err := enc.Encode(out); err != nil {
				return err
			}
		} else if !opts.Quiet {
			if !first {
				fmt.Fprintln(r.Stdout)
			}
			if err := renderText(out); err != nil {
				return err
			}
		}
		first = false
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

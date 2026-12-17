package fs

import (
	"context"
	"fmt"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type diffOptions struct {
	Exclude     []string
	Concurrency int
}

// DiffOutput is the structured JSON output for `gs fs diff`.
type DiffOutput struct {
	LocalPath      string   `json:"local_path"`
	RemotePath     string   `json:"remote_path"`
	Slice          string   `json:"slice"`
	CommitID       string   `json:"commit_id"`
	InSync         bool     `json:"in_sync"`
	Added          []string `json:"added"`
	Modified       []string `json:"modified"`
	Deleted        []string `json:"deleted"`
	UnchangedCount int      `json:"unchanged_count"`
}

func runDiff(app clibase.App, ctx context.Context, opts clibase.Options, localPath, remotePath string, diffOpts diffOptions) error {
	return withHomeReadScope(app, ctx, func(s clibase.Session, slice *corev1.Slice, commitID string) error {
		source := localUploadSourcePath(app.Cwd(), localPath)
		// Always walk directories recursively for diff.
		plan, err := BuildLocalUploadPlan(slice, source, remotePath, true, diffOpts.Exclude)
		if err != nil {
			return err
		}
		if len(plan.Files) > 0 {
			concurrency := diffOpts.Concurrency
			if concurrency <= 0 {
				concurrency = transfer.DefaultUploadConcurrency()
			}
			if err := hashLocalUploadFiles(ctx, plan.Files, transfer.BoundedUploadConcurrency(concurrency, len(plan.Files))); err != nil {
				return err
			}
		}

		remoteEntries, _, err := ListRemoteEntriesMap(s.Ctx(), s.Repository(), commitID, plan.RemoteRoot)
		if err != nil {
			return err
		}

		diff := ComputeUploadDiff(plan, remoteEntries, false, plan.IsDir)
		added := nonNilStrings(diff.AddedPaths)
		modified := nonNilStrings(diff.ModifiedPaths)
		deleted := nonNilStrings(diff.DeletedPaths)
		inSync := len(added) == 0 && len(modified) == 0 && len(deleted) == 0

		out := DiffOutput{
			LocalPath:      source,
			RemotePath:     plan.RemoteRoot,
			Slice:          slice.Ref.Account + "/" + slice.Ref.Slice,
			CommitID:       commitID,
			InSync:         inSync,
			Added:          added,
			Modified:       modified,
			Deleted:        deleted,
			UnchangedCount: diff.UnchangedCount,
		}

		return clibase.WriteSchemaOutput(app.Stdout(), opts, out, func() error {
			color := app.ColorEnabled(opts)
			for _, p := range out.Added {
				fmt.Fprintf(app.Stdout(), "%s  %s\n", clibase.Colorize(color, clibase.AnsiGreen, "A"), clibase.FormatDepotPath(p))
			}
			for _, p := range out.Modified {
				fmt.Fprintf(app.Stdout(), "%s  %s\n", clibase.Colorize(color, clibase.AnsiYellow, "M"), clibase.FormatDepotPath(p))
			}
			for _, p := range out.Deleted {
				fmt.Fprintf(app.Stdout(), "%s  %s\n", clibase.Colorize(color, clibase.AnsiRed, "D"), clibase.FormatDepotPath(p))
			}
			if inSync {
				fmt.Fprintf(app.Stdout(), "in sync (%d unchanged)\n", out.UnchangedCount)
				return nil
			}
			fmt.Fprintf(app.Stdout(), "%d added, %d modified, %d deleted, %d unchanged\n",
				len(out.Added), len(out.Modified), len(out.Deleted), out.UnchangedCount)
			return nil
		})
	})
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

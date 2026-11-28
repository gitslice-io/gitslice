package cli

import (
	"context"
	"fmt"
)

type fsDiffOptions struct {
	Exclude     []string
	Concurrency int
}

type fsDiffOutput struct {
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

func (r Runner) runFSDiff(ctx context.Context, opts commandOptions, localPath, remotePath string, diffOpts fsDiffOptions) error {
	cfg, conn, slice, repo, commitID, err := r.homeFSReadScope(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	source := localUploadSourcePath(r.cwd(), localPath)
	// Always walk directories recursively for diff.
	plan, err := buildLocalUploadPlan(slice, source, remotePath, true, diffOpts.Exclude)
	if err != nil {
		return err
	}
	if len(plan.Files) > 0 {
		concurrency := diffOpts.Concurrency
		if concurrency <= 0 {
			concurrency = defaultUploadConcurrency()
		}
		if err := hashLocalUploadFiles(ctx, plan.Files, boundedUploadConcurrency(concurrency, len(plan.Files))); err != nil {
			return err
		}
	}

	callCtx := authContext(ctx, cfg)
	remoteEntries, _, err := listRemoteEntriesMap(callCtx, repo, commitID, plan.RemoteRoot)
	if err != nil {
		return err
	}

	diff := computeFSUploadDiff(plan, remoteEntries, false, plan.IsDir)
	added := nonNilStrings(diff.AddedPaths)
	modified := nonNilStrings(diff.ModifiedPaths)
	deleted := nonNilStrings(diff.DeletedPaths)
	inSync := len(added) == 0 && len(modified) == 0 && len(deleted) == 0

	out := fsDiffOutput{
		LocalPath:      source,
		RemotePath:     plan.RemoteRoot,
		Slice:          slice.Ref.Account + ":" + slice.Ref.Slice,
		CommitID:       commitID,
		InSync:         inSync,
		Added:          added,
		Modified:       modified,
		Deleted:        deleted,
		UnchangedCount: diff.UnchangedCount,
	}

	return writeSchemaOutput(r, opts, out, func() error {
		color := r.colorEnabled(opts)
		for _, p := range out.Added {
			fmt.Fprintf(r.stdout(), "%s  %s\n", colorize(color, ansiGreen, "A"), p)
		}
		for _, p := range out.Modified {
			fmt.Fprintf(r.stdout(), "%s  %s\n", colorize(color, ansiYellow, "M"), p)
		}
		for _, p := range out.Deleted {
			fmt.Fprintf(r.stdout(), "%s  %s\n", colorize(color, ansiRed, "D"), p)
		}
		if inSync {
			fmt.Fprintf(r.stdout(), "in sync (%d unchanged)\n", out.UnchangedCount)
			return nil
		}
		fmt.Fprintf(r.stdout(), "%d added, %d modified, %d deleted, %d unchanged\n",
			len(out.Added), len(out.Modified), len(out.Deleted), out.UnchangedCount)
		return nil
	})
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

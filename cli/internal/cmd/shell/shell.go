package shell

import (
	"context"
	"os"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/remoteshell"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func runShell(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, commitID, sliceRef string) error {
	if opts.JSONOutput() {
		return clibase.UserError("unsupported_format", "gs shell only supports text output", "Run gs shell without --json or --format json.")
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		callCtx := s.Ctx()
		rootPath, scopeLabel, workspaceScoped, syntheticDirs, mutationSlice, err := shellScope(app, deps, s, sliceRef)
		if err != nil {
			return err
		}
		repo := s.Repository()
		pinnedCommit := commitID != ""
		var targetSlice *corev1.SliceRef
		if mutationSlice != nil {
			targetSlice = mutationSlice.GetRef()
		}
		if commitID == "" && mutationSlice != nil {
			commitID = mutationSlice.GetHeadCommitId()
		}
		if commitID == "" {
			ref, err := repo.GetRef(callCtx, &corev1.GetRefRequest{
				RefName: model.DefaultTargetRef,
				Slice:   targetSlice,
			})
			if err != nil {
				return err
			}
			commitID = ref.CommitId
		}
		var mutator remoteshell.Mutator
		if mutationSlice != nil && !pinnedCommit && deps.NewMutator != nil {
			mutator = deps.NewMutator(s, mutationSlice)
		}
		projectionRoots, err := shellProjectionRoots(sliceRef, mutationSlice, workspaceScoped)
		if err != nil {
			return err
		}
		sh := remoteshell.New(remoteshell.Config{
			Stdout:        app.Stdout(),
			Stderr:        app.Stderr(),
			Repo:          repo,
			Mutator:       mutator,
			TargetSlice:   targetSlice,
			Root:          rootPath,
			Cwd:           rootPath,
			CommitID:      commitID,
			Scope:         scopeLabel,
			Scoped:        workspaceScoped,
			SyntheticDirs: syntheticDirs,
			Projection:    projectionRoots,
			Color:         app.ColorEnabled(opts),
			StickyHeader:  stickyHeaderEnabled(app, opts),
			OutsideSliceError: func(message, hint string) error {
				return clibase.UserError("outside_slice", message, hint)
			},
		})
		if !opts.Quiet {
			sh.PrintHeader()
			defer sh.RestoreHeader()
		}
		if lineEditorEnabled(app, opts) {
			return sh.RunLineEditor(callCtx)
		}
		return sh.RunScanner(callCtx, app.Stdin(), opts.Quiet)
	})
}

func stickyHeaderEnabled(app clibase.App, opts clibase.Options) bool {
	if opts.NoColor || opts.Quiet || app.Getenv("NO_COLOR") != "" || app.Getenv("TERM") == "dumb" {
		return false
	}
	return clibase.IsTerminal(app.Stdout()) && clibase.IsTerminal(app.Stdin())
}

func lineEditorEnabled(app clibase.App, opts clibase.Options) bool {
	if opts.Quiet || opts.NonInteractive || app.Getenv("TERM") == "dumb" {
		return false
	}
	return app.Stdin() == os.Stdin && app.Stdout() == os.Stdout && clibase.IsTerminal(os.Stdin) && clibase.IsTerminal(os.Stdout)
}

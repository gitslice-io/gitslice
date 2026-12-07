package slice

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// newLifecycleCommands builds gs slice rename, archive and unarchive.
func newLifecycleCommands(app clibase.App, opts *clibase.Options) []*cobra.Command {
	renameCmd := &cobra.Command{
		Use:   "rename <slice|account:slice> <new-name>",
		Short: "Rename a slice",
		Long: "Rename a slice within its account. Its history, members, settings and changesets move with it. " +
			"The old name keeps working: it resolves to the slice, so Git URLs, Go import paths and existing " +
			"workspaces do not break, and it stays reserved so no other slice can take it.",
		Args: clibase.ExactArgs(2, "gs slice rename <slice|account:slice> <new-name>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRename(app, cmd.Context(), *opts, args[0], args[1])
		},
	}
	archiveCmd := &cobra.Command{
		Use:   "archive <slice|account:slice>",
		Short: "Archive a slice",
		Long: "Hide a slice from listings and make it read-only. Its history stays readable and its name stays " +
			"reserved. gs slice unarchive restores it; gs slice list --archived lists archived slices.",
		Args: clibase.ExactArgs(1, "gs slice archive <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runArchive(app, cmd.Context(), *opts, args[0], true)
		},
	}
	unarchiveCmd := &cobra.Command{
		Use:   "unarchive <slice|account:slice>",
		Short: "Restore an archived slice",
		Args:  clibase.ExactArgs(1, "gs slice unarchive <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runArchive(app, cmd.Context(), *opts, args[0], false)
		},
	}
	return []*cobra.Command{renameCmd, archiveCmd, unarchiveCmd}
}

func runRename(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef, newName string) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		normalizedName, err := clibase.NormalizeSlug(newName, "new slice name")
		if err != nil {
			return err
		}
		renamed, err := s.Slice().RenameSlice(s.Ctx(), &corev1.RenameSliceRequest{Slice: ref, NewName: normalizedName})
		if err != nil {
			return err
		}
		followRenamedWorkspace(app, ref, renamed.GetRef())
		if opts.JSONOutput() {
			out := ToOutput(renamed)
			return app.WriteJSONOutput(opts, struct {
				Output
				PreviousRef string `json:"previous_ref"`
			}{out, clibase.SliceRefLabel(ref)})
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "renamed slice %s to %s\n", clibase.SliceRefLabel(ref), clibase.SliceRefLabel(renamed.GetRef()))
		fmt.Fprintf(app.Stdout(), "the old name %s still resolves to it and stays reserved\n", clibase.SliceRefLabel(ref))
		return nil
	})
}

func runArchive(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string, archived bool) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		updated, err := s.Slice().SetSliceArchived(s.Ctx(), &corev1.SetSliceArchivedRequest{Slice: ref, Archived: archived})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"id":       updated.Id,
				"ref":      clibase.SliceRefLabel(updated.Ref),
				"archived": updated.Archived,
			})
		}
		if opts.Quiet {
			return nil
		}
		if archived {
			fmt.Fprintf(app.Stdout(), "archived slice %s: hidden from listings and read-only; gs slice unarchive restores it\n", clibase.SliceRefLabel(updated.Ref))
		} else {
			fmt.Fprintf(app.Stdout(), "unarchived slice %s\n", clibase.SliceRefLabel(updated.Ref))
		}
		return nil
	})
}

// followRenamedWorkspace points the current workspace at the slice's new name
// when it was made from the old one. The old name keeps working, so a failure
// here is not worth reporting.
func followRenamedWorkspace(app clibase.App, old, renamed *corev1.SliceRef) {
	root, err := workspace.FindRoot(app.Cwd())
	if err != nil {
		return
	}
	var cfg workspace.Config
	path := filepath.Join(root, ".gs", "slice.json")
	if err := workspace.ReadJSONFile(path, &cfg); err != nil {
		return
	}
	if cfg.Account != old.GetAccount() || cfg.Slice != old.GetSlice() {
		return
	}
	cfg.Slice = renamed.GetSlice()
	_ = workspace.WriteJSONFile(path, cfg, 0o644)
}

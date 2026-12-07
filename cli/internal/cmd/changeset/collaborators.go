package changeset

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func collaboratorsCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	collaboratorsCmd := &cobra.Command{
		Use:     "collaborators [changeset]",
		Aliases: []string{"collaborator"},
		Short:   "List, add or remove collaborators on a changeset",
		Args:    clibase.MaxArgs(1, "gs cs collaborators [list|add|rm] ..."),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetCollaboratorsList(app, deps, cmd.Context(), *opts, id)
		},
	}

	listCmd := &cobra.Command{
		Use:     "list [changeset]",
		Aliases: []string{"ls"},
		Short:   "List collaborators on a changeset",
		Args:    clibase.MaxArgs(1, "gs cs collaborators list [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetCollaboratorsList(app, deps, cmd.Context(), *opts, id)
		},
	}

	addCmd := &cobra.Command{
		Use:   "add [changeset] <user>",
		Short: "Add a collaborator to an open changeset",
		Args:  clibase.RangeArgs(1, 2, "gs cs collaborators add [changeset] <user>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, user := SplitOptionalChangesetAndUserArgs(args)
			return RunChangesetCollaboratorAdd(app, deps, cmd.Context(), *opts, id, user)
		},
	}

	rmCmd := &cobra.Command{
		Use:     "rm [changeset] <user>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove a collaborator from an open changeset",
		Args:    clibase.RangeArgs(1, 2, "gs cs collaborators rm [changeset] <user>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, user := SplitOptionalChangesetAndUserArgs(args)
			return RunChangesetCollaboratorRemove(app, deps, cmd.Context(), *opts, id, user)
		},
	}

	collaboratorsCmd.AddCommand(listCmd, addCmd, rmCmd)
	return collaboratorsCmd
}

func handoffCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "handoff [changeset] <user>",
		Short: "Hand off an open changeset to a new author, preserving the original author",
		Args:  clibase.RangeArgs(1, 2, "gs cs handoff [changeset] <user>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, user := SplitOptionalChangesetAndUserArgs(args)
			return RunChangesetHandoff(app, deps, cmd.Context(), *opts, id, user)
		},
	}
}

// SplitOptionalChangesetAndUserArgs unpacks `[changeset] <user>` positional args.
func SplitOptionalChangesetAndUserArgs(args []string) (string, string) {
	if len(args) == 1 {
		return "", args[0]
	}
	return args[0], args[1]
}

// NonNilCollaborators returns a non-nil copy of cs's collaborators slice.
func NonNilCollaborators(cs *corev1.Changeset) []string {
	if cs == nil || len(cs.GetCollaborators()) == 0 {
		return []string{}
	}
	return append([]string{}, cs.GetCollaborators()...)
}

// RunChangesetCollaboratorsList lists collaborators on a changeset.
func RunChangesetCollaboratorsList(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		handle := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.GetId())
		collaborators := NonNilCollaborators(cs)
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset":       handle,
				"changeset_id":    cs.GetId(),
				"author":          cs.GetAuthor(),
				"original_author": cs.GetOriginalAuthor(),
				"collaborators":   collaborators,
			})
		}
		if opts.Quiet {
			return nil
		}
		if len(collaborators) == 0 {
			fmt.Fprintln(app.Stdout(), "no collaborators")
			return nil
		}
		for _, collab := range collaborators {
			fmt.Fprintln(app.Stdout(), collab)
		}
		return nil
	})
}

// RunChangesetCollaboratorAdd adds user as a collaborator on an open changeset.
func RunChangesetCollaboratorAdd(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, user string) error {
	user = strings.TrimSpace(user)
	if user == "" {
		return clibase.UserError("invalid_args", "user is required", "Pass a username or subject id.")
	}
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.Changeset().AddChangesetCollaborator(s.Ctx(), &corev1.AddChangesetCollaboratorRequest{
			ChangesetId: target.ChangesetID,
			Username:    user,
		})
		if err != nil {
			return err
		}
		handle := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.GetId())
		collaborators := NonNilCollaborators(cs)
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset":     handle,
				"changeset_id":  cs.GetId(),
				"collaborators": collaborators,
			})
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "added %s as collaborator on %s\n", user, handle)
		}
		return nil
	})
}

// RunChangesetCollaboratorRemove removes user from an open changeset's collaborators.
func RunChangesetCollaboratorRemove(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, user string) error {
	user = strings.TrimSpace(user)
	if user == "" {
		return clibase.UserError("invalid_args", "user is required", "Pass a username or subject id.")
	}
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.Changeset().RemoveChangesetCollaborator(s.Ctx(), &corev1.RemoveChangesetCollaboratorRequest{
			ChangesetId: target.ChangesetID,
			Username:    user,
		})
		if err != nil {
			return err
		}
		handle := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.GetId())
		collaborators := NonNilCollaborators(cs)
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset":     handle,
				"changeset_id":  cs.GetId(),
				"collaborators": collaborators,
			})
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "removed %s from collaborators on %s\n", user, handle)
		}
		return nil
	})
}

// RunChangesetHandoff hands off an open changeset to a new author.
func RunChangesetHandoff(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, user string) error {
	user = strings.TrimSpace(user)
	if user == "" {
		return clibase.UserError("invalid_args", "user is required", "Pass a username or subject id.")
	}
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.Changeset().HandoffChangeset(s.Ctx(), &corev1.HandoffChangesetRequest{
			ChangesetId: target.ChangesetID,
			Username:    user,
		})
		if err != nil {
			return err
		}
		handle := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.GetId())
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset":       handle,
				"changeset_id":    cs.GetId(),
				"author":          cs.GetAuthor(),
				"original_author": cs.GetOriginalAuthor(),
			})
		}
		if !opts.Quiet {
			if cs.GetOriginalAuthor() != "" {
				fmt.Fprintf(app.Stdout(), "handed off %s to %s (original author: %s)\n", handle, cs.GetAuthor(), cs.GetOriginalAuthor())
			} else {
				fmt.Fprintf(app.Stdout(), "handed off %s to %s\n", handle, cs.GetAuthor())
			}
		}
		return nil
	})
}

package changeset

import (
	"context"
	"fmt"
	"io"
	"os"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ChangesetDescriptionFlag reads a description given as --description or
// --description-file (- is standard input). Giving both is an error.
func ChangesetDescriptionFlag(stdin io.Reader, text, file string) (string, error) {
	if text != "" && file != "" {
		return "", clibase.UserError("invalid_args", "pass --description or --description-file, not both", "")
	}
	if file == "" {
		return text, nil
	}
	var data []byte
	var err error
	if file == "-" {
		if stdin == nil {
			return "", clibase.UserError("invalid_args", "--description-file - needs standard input", "")
		}
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return "", clibase.UserError("description_unreadable", "cannot read the description: "+err.Error(), "")
	}
	return string(data), nil
}

// RunChangesetEdit changes the title and description of an open changeset:
// the workspace's current one, or the one named.
func RunChangesetEdit(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, title, description *string) error {
	if title == nil && description == nil {
		return clibase.UserError("invalid_args", "nothing to change", "Pass --title, --description or --description-file.")
	}
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.Changeset().UpdateChangesetInfo(s.Ctx(), &corev1.UpdateChangesetInfoRequest{
			ChangesetId: target.ChangesetID,
			Title:       title,
			Description: description,
		})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset":   clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id),
				"title":       cs.Title,
				"description": cs.Description,
			})
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "updated %s\n", clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id))
			fmt.Fprintf(app.Stdout(), "title: %s\n", cs.Title)
			if cs.Description != "" {
				fmt.Fprintf(app.Stdout(), "description:\n%s\n", IndentLines(cs.Description, "  "))
			}
		}
		return nil
	})
}

// OptionalString returns &value when set is true, or nil otherwise.
func OptionalString(set bool, value string) *string {
	if !set {
		return nil
	}
	return &value
}

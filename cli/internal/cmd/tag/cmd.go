package tag

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

type Output struct {
	Slice             string `json:"slice"`
	Name              string `json:"name"`
	CommitID          string `json:"commit_id"`
	DefinitionVersion int64  `json:"definition_version"`
	Message           string `json:"message,omitempty"`
	CreatedBy         string `json:"created_by,omitempty"`
	CreatedAt         string `json:"created_at,omitempty"`
}

// NewCommand builds the `gs tag` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	tagCmd := &cobra.Command{
		Use:   "tag",
		Short: "Create and list immutable slice tags (releases)",
		RunE:  clibase.RequireSubcommand("tag"),
	}
	clibase.MarkSchemaGroup(tagCmd)
	createSlice, createCommit, createMessage := "", "", ""
	createCmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Tag a commit (default: the current head) for a slice",
		Args:  clibase.ExactArgs(1, "gs tag create <name> [--slice account/slice] [--commit id] [--message text]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCreate(app, cmd.Context(), *opts, createSlice, args[0], createCommit, createMessage)
		},
	}
	createCmd.Flags().StringVar(&createSlice, "slice", createSlice, "slice to tag; defaults to the workspace slice")
	createCmd.Flags().StringVar(&createCommit, "commit", createCommit, "native commit id; defaults to the current head")
	createCmd.Flags().StringVarP(&createMessage, "message", "m", createMessage, "tag message")
	clibase.WithSchemaOutput[Output](createCmd)
	listSlice := ""
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List a slice's tags, newest first",
		Args:  clibase.NoArgs("gs tag list [--slice account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(app, cmd.Context(), *opts, listSlice)
		},
	}
	listCmd.Flags().StringVar(&listSlice, "slice", listSlice, "slice; defaults to the workspace slice")
	tagCmd.AddCommand(createCmd, listCmd)
	return tagCmd
}

func runCreate(app clibase.App, ctx context.Context, opts clibase.Options, slice, name, commitID, message string) error {
	return clibase.WithSliceSession(app, ctx, slice, true, func(s clibase.Session, ref *corev1.SliceRef) error {
		tag, err := s.Slice().CreateTag(s.Ctx(), &corev1.CreateTagRequest{
			Slice:    ref,
			Name:     strings.TrimSpace(name),
			CommitId: strings.TrimSpace(commitID),
			Message:  message,
		})
		if err != nil {
			return wrapError(err)
		}
		out := toOutput(tag)
		return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
			fmt.Fprintf(app.Stdout(), "tagged %s as %s in %s\n", clibase.ShortID(out.CommitID), out.Name, out.Slice)
			return nil
		})
	})
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options, slice string) error {
	return clibase.WithSliceSession(app, ctx, slice, true, func(s clibase.Session, ref *corev1.SliceRef) error {
		resp, err := s.Slice().ListTags(s.Ctx(), &corev1.ListTagsRequest{Slice: ref})
		if err != nil {
			return wrapError(err)
		}
		out := make([]Output, 0, len(resp.Tags))
		for _, tag := range resp.Tags {
			out = append(out, toOutput(tag))
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{"tags": out})
		}
		for _, tag := range out {
			if ref.GetSlice() == "home" && tag.Slice != "" {
				fmt.Fprintf(app.Stdout(), "%s\t%s\t%s\t%s\n", tag.Name, tag.Slice, clibase.ShortID(tag.CommitID), tag.CreatedAt)
			} else {
				fmt.Fprintf(app.Stdout(), "%s\t%s\t%s\n", tag.Name, clibase.ShortID(tag.CommitID), tag.CreatedAt)
			}
		}
		return nil
	})
}

func toOutput(tag *corev1.Tag) Output {
	slice := ""
	if tag.GetSlice() != nil {
		slice = tag.Slice.Account + "/" + tag.Slice.Slice
	}
	return Output{
		Slice:             slice,
		Name:              tag.GetName(),
		CommitID:          tag.GetCommitId(),
		DefinitionVersion: tag.GetDefinitionVersion(),
		Message:           tag.GetMessage(),
		CreatedBy:         tag.GetCreatedBy(),
		CreatedAt:         tag.GetCreatedAt(),
	}
}

var errorHints = clibase.DomainErrorOverrides{
	codes.AlreadyExists: {
		Code: "tag_exists",
		Hint: "Tags are immutable; pick a new name.",
	},
	codes.PermissionDenied: {
		Hint: "Creating tags needs write access to the slice.",
	},
}

func wrapError(err error) error {
	return clibase.WithDomainErrorHints(err, errorHints)
}

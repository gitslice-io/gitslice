package group

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

type MemberOutput struct {
	Username    string `json:"username"`
	SubjectID   string `json:"subject_id"`
	DisplayName string `json:"display_name,omitempty"`
	Kind        string `json:"kind,omitempty"`
	AddedBy     string `json:"added_by,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

type Output struct {
	ID          string         `json:"id,omitempty"`
	Account     string         `json:"account"`
	Name        string         `json:"name"`
	Handle      string         `json:"handle"`
	Description string         `json:"description,omitempty"`
	CreatedBy   string         `json:"created_by,omitempty"`
	CreatedAt   string         `json:"created_at,omitempty"`
	UpdatedAt   string         `json:"updated_at,omitempty"`
	MemberCount int32          `json:"member_count"`
	Members     []MemberOutput `json:"members"`
}

// NewCommand builds the `gs group` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	groupCmd := &cobra.Command{
		Use:   "group",
		Short: "Create and manage account groups (@account/name)",
		RunE:  clibase.RequireSubcommand("group"),
	}
	clibase.MarkSchemaGroup(groupCmd)

	var createDescription string
	createCmd := &cobra.Command{
		Use:   "create <@account/name>",
		Short: "Create an account group (account owner or admin only)",
		Args:  clibase.ExactArgs(1, "gs group create <@account/name> [--description text]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCreate(app, cmd.Context(), *opts, args[0], createDescription)
		},
	}
	createCmd.Flags().StringVar(&createDescription, "description", "", "optional group description (up to 500 characters)")

	listCmd := &cobra.Command{
		Use:   "list [account]",
		Short: "List groups in an account",
		Args:  clibase.MaxArgs(1, "gs group list [account]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			account := ""
			if len(args) == 1 {
				account = args[0]
			}
			return runList(app, cmd.Context(), *opts, account)
		},
	}

	showCmd := &cobra.Command{
		Use:   "show <@account/name>",
		Short: "Show a group and its members",
		Args:  clibase.ExactArgs(1, "gs group show <@account/name>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShow(app, cmd.Context(), *opts, args[0])
		},
	}

	deleteCmd := &cobra.Command{
		Use:   "delete <@account/name>",
		Short: "Delete an account group (account owner or admin only)",
		Args:  clibase.ExactArgs(1, "gs group delete <@account/name>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDelete(app, cmd.Context(), *opts, args[0])
		},
	}

	addCmd := &cobra.Command{
		Use:   "add <@account/name> <username>",
		Short: "Add a user or agent to a group (account owner or admin only)",
		Args:  clibase.ExactArgs(2, "gs group add <@account/name> <username>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAddMember(app, cmd.Context(), *opts, args[0], args[1])
		},
	}

	rmCmd := &cobra.Command{
		Use:     "rm <@account/name> <username>",
		Aliases: []string{"remove"},
		Short:   "Remove a user or agent from a group (account owner or admin only)",
		Args:    clibase.ExactArgs(2, "gs group rm <@account/name> <username>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRemoveMember(app, cmd.Context(), *opts, args[0], args[1])
		},
	}

	clibase.WithSchemaOutput[Output](createCmd, showCmd, addCmd, rmCmd)
	groupCmd.AddCommand(createCmd, listCmd, showCmd, deleteCmd, addCmd, rmCmd)
	return groupCmd
}

func runCreate(app clibase.App, ctx context.Context, opts clibase.Options, rawGroup, description string) error {
	var out Output
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account, name, err := resolveTarget(s, rawGroup)
		if err != nil {
			return err
		}
		resp, err := s.Auth().CreateGroup(s.Ctx(), &corev1.CreateGroupRequest{
			Account:     account,
			Name:        name,
			Description: description,
		})
		if err != nil {
			return WrapError(err)
		}
		out = fromProto(resp)
		return nil
	}); err != nil {
		return err
	}
	return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
		fmt.Fprintf(app.Stdout(), "created group %s\n", out.Handle)
		return nil
	})
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options, rawAccount string) error {
	var resp *corev1.ListGroupsResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account := strings.TrimPrefix(strings.TrimSpace(rawAccount), "@")
		var err error
		if account == "" {
			account, err = s.DefaultAccount()
			if err != nil {
				return err
			}
		}
		resp, err = s.Auth().ListGroups(s.Ctx(), &corev1.ListGroupsRequest{Account: account})
		return WrapError(err)
	}); err != nil {
		return err
	}
	groups := make([]Output, 0, len(resp.GetGroups()))
	for _, g := range resp.GetGroups() {
		groups = append(groups, fromProto(g))
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"account": resp.GetAccount(),
			"groups":  groups,
		})
	}
	if opts.Quiet {
		return nil
	}
	if len(groups) == 0 {
		fmt.Fprintf(app.Stdout(), "no groups in %s\n", resp.GetAccount())
		return nil
	}
	for _, g := range groups {
		noun := "members"
		if g.MemberCount == 1 {
			noun = "member"
		}
		if g.Description != "" {
			fmt.Fprintf(app.Stdout(), "%s\t%d %s\t%s\n", g.Handle, g.MemberCount, noun, g.Description)
		} else {
			fmt.Fprintf(app.Stdout(), "%s\t%d %s\n", g.Handle, g.MemberCount, noun)
		}
	}
	return nil
}

func runShow(app clibase.App, ctx context.Context, opts clibase.Options, rawGroup string) error {
	var out Output
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account, name, err := resolveTarget(s, rawGroup)
		if err != nil {
			return err
		}
		resp, err := s.Auth().GetGroup(s.Ctx(), &corev1.GetGroupRequest{
			Account: account,
			Name:    name,
		})
		if err != nil {
			return WrapError(err)
		}
		out = fromProto(resp)
		return nil
	}); err != nil {
		return err
	}
	return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
		fmt.Fprintln(app.Stdout(), out.Handle)
		if out.Description != "" {
			fmt.Fprintf(app.Stdout(), "description: %s\n", out.Description)
		}
		fmt.Fprintf(app.Stdout(), "members (%d):\n", out.MemberCount)
		if len(out.Members) == 0 {
			fmt.Fprintln(app.Stdout(), "  (none)")
			return nil
		}
		for _, m := range out.Members {
			label := m.Username
			if label == "" {
				label = m.SubjectID
			}
			var notes []string
			if m.DisplayName != "" {
				notes = append(notes, m.DisplayName)
			}
			if m.Kind != "" {
				notes = append(notes, m.Kind)
			}
			if len(notes) > 0 {
				fmt.Fprintf(app.Stdout(), "  %s\t(%s)\n", label, strings.Join(notes, ", "))
			} else {
				fmt.Fprintf(app.Stdout(), "  %s\n", label)
			}
		}
		return nil
	})
}

func runDelete(app clibase.App, ctx context.Context, opts clibase.Options, rawGroup string) error {
	var account, name string
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		account, name, err = resolveTarget(s, rawGroup)
		if err != nil {
			return err
		}
		_, err = s.Auth().DeleteGroup(s.Ctx(), &corev1.DeleteGroupRequest{
			Account: account,
			Name:    name,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	handle := model.FormatGroupHandle(account, name)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"account": account,
			"name":    name,
			"handle":  handle,
			"deleted": true,
		})
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "deleted group %s\n", handle)
	}
	return nil
}

func runAddMember(app clibase.App, ctx context.Context, opts clibase.Options, rawGroup, rawUsername string) error {
	username := strings.TrimPrefix(strings.TrimSpace(rawUsername), "@")
	if username == "" {
		return clibase.UserError("invalid_username", "username is required", "Pass the username of an existing user or agent.")
	}
	var out Output
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account, name, err := resolveTarget(s, rawGroup)
		if err != nil {
			return err
		}
		resp, err := s.Auth().AddGroupMember(s.Ctx(), &corev1.AddGroupMemberRequest{
			Account:  account,
			Name:     name,
			Username: username,
		})
		if err != nil {
			return WrapError(err)
		}
		out = fromProto(resp)
		return nil
	}); err != nil {
		return err
	}
	return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
		fmt.Fprintf(app.Stdout(), "added %s to %s\n", username, out.Handle)
		return nil
	})
}

func runRemoveMember(app clibase.App, ctx context.Context, opts clibase.Options, rawGroup, rawUsername string) error {
	username := strings.TrimPrefix(strings.TrimSpace(rawUsername), "@")
	if username == "" {
		return clibase.UserError("invalid_username", "username is required", "Pass the username of the group member to remove.")
	}
	var out Output
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account, name, err := resolveTarget(s, rawGroup)
		if err != nil {
			return err
		}
		resp, err := s.Auth().RemoveGroupMember(s.Ctx(), &corev1.RemoveGroupMemberRequest{
			Account:  account,
			Name:     name,
			Username: username,
		})
		if err != nil {
			return WrapError(err)
		}
		out = fromProto(resp)
		return nil
	}); err != nil {
		return err
	}
	return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
		fmt.Fprintf(app.Stdout(), "removed %s from %s\n", username, out.Handle)
		return nil
	})
}

func resolveTarget(s clibase.Session, raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", clibase.UserError("invalid_group", "group reference is required", "Use @account/name, for example @acme/api.")
	}
	if strings.HasPrefix(trimmed, "@") || strings.Contains(trimmed, "/") {
		ref := trimmed
		if !strings.HasPrefix(ref, "@") {
			ref = "@" + ref
		}
		account, name, err := model.ParseGroupRefStrict(ref)
		if err != nil {
			return "", "", clibase.UserError("invalid_group", err.Error(), "Use @account/name, for example @acme/api.")
		}
		return account, name, nil
	}
	name, err := model.NormalizeGroupName(trimmed)
	if err != nil {
		return "", "", clibase.UserError("invalid_group", err.Error(), "Use @account/name, for example @acme/api.")
	}
	account, err := s.DefaultAccount()
	if err != nil {
		return "", "", err
	}
	return account, name, nil
}

func fromProto(g *corev1.AccountGroup) Output {
	if g == nil {
		return Output{Members: []MemberOutput{}}
	}
	members := make([]MemberOutput, 0, len(g.GetMembers()))
	for _, m := range g.GetMembers() {
		members = append(members, MemberOutput{
			Username:    m.GetUsername(),
			SubjectID:   m.GetSubjectId(),
			DisplayName: m.GetDisplayName(),
			Kind:        m.GetKind(),
			AddedBy:     m.GetAddedBy(),
			CreatedAt:   m.GetCreatedAt(),
		})
	}
	count := g.GetMemberCount()
	if count == 0 && len(members) > 0 {
		count = int32(len(members))
	}
	return Output{
		ID:          g.GetId(),
		Account:     g.GetAccount(),
		Name:        g.GetName(),
		Handle:      g.GetHandle(),
		Description: g.GetDescription(),
		CreatedBy:   g.GetCreatedBy(),
		CreatedAt:   g.GetCreatedAt(),
		UpdatedAt:   g.GetUpdatedAt(),
		MemberCount: count,
		Members:     members,
	}
}

var errorHints = clibase.DomainErrorOverrides{
	codes.PermissionDenied: {
		Hint: "Account groups are managed by account owners and admins.",
	},
	codes.NotFound: {
		Hint: "Check the @account/name group handle and username.",
	},
	codes.AlreadyExists: {
		Hint: "Pick another group name.",
	},
}

// WrapError attaches group-specific error hints to err.
func WrapError(err error) error {
	return clibase.WithDomainErrorHints(err, errorHints)
}

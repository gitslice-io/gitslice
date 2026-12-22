package slice

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// Slice members (design/26_slice_members.md): share one slice with a person
// or agent, without adding them to the account that owns it.

type MemberOutput struct {
	Username    string `json:"username"`
	SubjectID   string `json:"subject_id"`
	Role        string `json:"role"`
	DisplayName string `json:"display_name,omitempty"`
	Kind        string `json:"kind,omitempty"`
	AddedBy     string `json:"added_by,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

type GroupMemberOutput struct {
	GroupID   string `json:"group_id"`
	Account   string `json:"account"`
	Name      string `json:"name"`
	Handle    string `json:"handle"`
	Role      string `json:"role"`
	AddedBy   string `json:"added_by,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

type MembersOutput struct {
	Slice        string              `json:"slice"`
	Members      []MemberOutput      `json:"members"`
	GroupMembers []GroupMemberOutput `json:"group_members,omitempty"`
}

type SharedOutput struct {
	Output
	Role string `json:"role"`
}

func newMemberCommands(app clibase.App, opts *clibase.Options) []*cobra.Command {
	var shareRole string
	shareCmd := &cobra.Command{
		Use:   "share <slice|account/slice> <username|@account/group>",
		Short: "Give a person, agent, or account group a role on one slice (reader, contributor, writer or admin)",
		Long: "Give a person, agent, or account group (@account/name) a role on one slice, without adding them to the account that owns it:\n" +
			"reader (read and clone), contributor (default; propose changesets and patchsets with secretless CI),\n" +
			"writer (submit, approve, tag, run eligible CI with secrets, and run permitted manual automations) or admin (also manage the slice's\n" +
			"members). Changing the role runs share again. The slice's definition, CI daemon\n" +
			"and secrets stay with the account's owners and admins.",
		Args: clibase.ExactArgs(2, "gs slice share <slice|account/slice> <username|@account/group> [--role reader|contributor|writer|admin]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShare(app, cmd.Context(), *opts, args[0], args[1], shareRole)
		},
	}
	shareCmd.Flags().StringVar(&shareRole, "role", "contributor", "reader, contributor (default), writer or admin")

	unshareCmd := &cobra.Command{
		Use:     "unshare <slice|account/slice> <username|@account/group>",
		Aliases: []string{"revoke"},
		Short:   "Take away a user's, agent's, or group's role on a slice",
		Args:    clibase.ExactArgs(2, "gs slice unshare <slice|account/slice> <username|@account/group>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRemoveMember(app, cmd.Context(), *opts, args[0], args[1])
		},
	}
	leaveCmd := &cobra.Command{
		Use:   "leave <slice|account/slice>",
		Short: "Give up your role on a slice shared with you",
		Args:  clibase.ExactArgs(1, "gs slice leave <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRemoveMember(app, cmd.Context(), *opts, args[0], "")
		},
	}
	membersCmd := &cobra.Command{
		Use:   "members <slice|account/slice>",
		Short: "List who a slice is shared with",
		Args:  clibase.ExactArgs(1, "gs slice members <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMembers(app, cmd.Context(), *opts, args[0])
		},
	}
	clibase.WithSchemaOutput[MemberOutput](shareCmd)
	clibase.WithSchemaOutput[MembersOutput](membersCmd)
	return []*cobra.Command{shareCmd, unshareCmd, leaveCmd, membersCmd}
}

func runShare(app clibase.App, ctx context.Context, opts clibase.Options, sliceValue, username, role string) error {
	normalizedRole := strings.ToLower(strings.TrimSpace(role))
	if model.SliceRoleRank(normalizedRole) >= len(model.SliceRoles) {
		return clibase.UserError("invalid_role", fmt.Sprintf("role must be one of %s", strings.Join(model.SliceRoles, ", ")), "Pass --role reader, contributor, writer or admin.")
	}
	return clibase.WithSliceSession(app, ctx, sliceValue, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		member, err := s.Slice().SetSliceMember(s.Ctx(), &corev1.SetSliceMemberRequest{Slice: ref, Username: strings.TrimSpace(username), Role: normalizedRole})
		if err != nil {
			return sliceMemberError(err, ref)
		}
		out := memberFromProto(member)
		return clibase.WriteSchemaOutput[MemberOutput](app.Stdout(), opts, out, func() error {
			label := ref.Account + "/" + ref.Slice
			fmt.Fprintf(app.Stdout(), "shared %s with %s as %s\n", label, out.Username, out.Role)
			if ref.Slice == "home" {
				fmt.Fprintf(app.Stdout(), "note: %s/home covers everything in //%s; a narrower slice shares less\n", ref.Account, ref.Account)
			}
			if strings.HasPrefix(out.Username, "@") {
				fmt.Fprintf(app.Stdout(), "members of %s can now run: gs init %s\n", out.Username, label)
			} else {
				fmt.Fprintf(app.Stdout(), "%s can now run: gs init %s\n", out.Username, label)
			}
			return nil
		})
	})
}

func runRemoveMember(app clibase.App, ctx context.Context, opts clibase.Options, sliceValue, username string) error {
	return clibase.WithSliceSession(app, ctx, sliceValue, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		if _, err := s.Slice().RemoveSliceMember(s.Ctx(), &corev1.RemoveSliceMemberRequest{Slice: ref, Username: strings.TrimSpace(username)}); err != nil {
			return sliceMemberError(err, ref)
		}
		label := ref.Account + "/" + ref.Slice
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{"slice": label, "removed": clibase.FirstNonEmpty(strings.TrimSpace(username), "you")})
		}
		if opts.Quiet {
			return nil
		}
		if strings.TrimSpace(username) == "" {
			fmt.Fprintf(app.Stdout(), "left %s\n", label)
			return nil
		}
		fmt.Fprintf(app.Stdout(), "%s no longer has a role on %s\n", strings.TrimSpace(username), label)
		return nil
	})
}

func runMembers(app clibase.App, ctx context.Context, opts clibase.Options, sliceValue string) error {
	return clibase.WithSliceSession(app, ctx, sliceValue, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		res, err := s.Slice().ListSliceMembers(s.Ctx(), &corev1.ListSliceMembersRequest{Slice: ref})
		if err != nil {
			return sliceMemberError(err, ref)
		}
		label := ref.Account + "/" + ref.Slice
		out := MembersOutput{
			Slice:        label,
			Members:      []MemberOutput{},
			GroupMembers: []GroupMemberOutput{},
		}
		for _, member := range res.GetMembers() {
			out.Members = append(out.Members, memberFromProto(member))
		}
		for _, groupMember := range res.GetGroupMembers() {
			out.GroupMembers = append(out.GroupMembers, GroupMemberOutput{
				GroupID:   groupMember.GetGroupId(),
				Account:   groupMember.GetAccount(),
				Name:      groupMember.GetName(),
				Handle:    groupMember.GetHandle(),
				Role:      groupMember.GetRole(),
				AddedBy:   groupMember.GetAddedBy(),
				CreatedAt: groupMember.GetCreatedAt(),
			})
		}
		return clibase.WriteSchemaOutput[MembersOutput](app.Stdout(), opts, out, func() error {
			if len(out.Members) == 0 && len(out.GroupMembers) == 0 {
				fmt.Fprintf(app.Stdout(), "%s is not shared with anyone outside account %s\n", label, ref.Account)
			} else {
				for _, member := range out.Members {
					notes := []string{}
					if member.DisplayName != "" {
						notes = append(notes, member.DisplayName)
					}
					if member.Kind != "" {
						notes = append(notes, member.Kind)
					}
					if member.AddedBy != "" {
						notes = append(notes, "added by "+member.AddedBy)
					}
					fmt.Fprintf(app.Stdout(), "%s\t%s\t(%s)\n", clibase.FirstNonEmpty(member.Username, member.SubjectID), member.Role, strings.Join(notes, ", "))
				}
				for _, groupMember := range out.GroupMembers {
					notes := []string{"group"}
					if groupMember.AddedBy != "" {
						notes = append(notes, "added by "+groupMember.AddedBy)
					}
					handle := groupMember.Handle
					if handle == "" && groupMember.Account != "" && groupMember.Name != "" {
						handle = model.FormatGroupHandle(groupMember.Account, groupMember.Name)
					}
					fmt.Fprintf(app.Stdout(), "%s\t%s\t(%s)\n", handle, groupMember.Role, strings.Join(notes, ", "))
				}
			}
			fmt.Fprintf(app.Stdout(), "The members of account %s have access too: gs account members %s\n", ref.Account, ref.Account)
			return nil
		})
	})
}

// ListShared lists the slices shared with the caller.
func ListShared(ctx context.Context, client corev1.SliceServiceClient) ([]SharedOutput, error) {
	res, err := client.ListSharedSlices(ctx, &corev1.ListSharedSlicesRequest{})
	if err != nil {
		if grpcstatus.Code(err) == codes.Unimplemented {
			return nil, nil
		}
		return nil, err
	}
	out := make([]SharedOutput, 0, len(res.GetSlices()))
	for _, shared := range res.GetSlices() {
		out = append(out, SharedOutput{Output: ToOutput(shared.GetSlice()), Role: shared.GetRole()})
	}
	return out, nil
}

func writeSharedSlicesText(w io.Writer, shared []SharedOutput) {
	fmt.Fprintln(w, "shared with you:")
	for _, sl := range shared {
		fmt.Fprintf(w, "  %s (%s)\n", sl.Ref, sl.Role)
		fmt.Fprintf(w, "    included paths: %s\n", strings.Join(clibase.FormatDepotPaths(sl.IncludedPaths), ", "))
	}
}

func memberFromProto(m *corev1.SliceMember) MemberOutput {
	return MemberOutput{
		Username:    m.GetUsername(),
		SubjectID:   m.GetSubjectId(),
		Role:        m.GetRole(),
		DisplayName: m.GetDisplayName(),
		Kind:        m.GetKind(),
		AddedBy:     m.GetAddedBy(),
		CreatedAt:   m.GetCreatedAt(),
	}
}

func sliceMemberError(err error, ref *corev1.SliceRef) error {
	message := grpcstatus.Convert(err).Message()
	label := ref.GetAccount() + "/" + ref.GetSlice()
	switch grpcstatus.Code(err) {
	case codes.Unimplemented:
		return clibase.UserError("slice_members_unavailable", "this server does not support slice members yet", "Upgrade the server, or share through an organization (gs account create-org).")
	case codes.PermissionDenied:
		return clibase.UserError("permission_denied", message, "Sharing "+label+" takes an owner or admin of account "+ref.GetAccount()+" or of the slice.")
	case codes.NotFound, codes.InvalidArgument:
		return clibase.UserError("slice_member_rejected", message, "")
	}
	return err
}

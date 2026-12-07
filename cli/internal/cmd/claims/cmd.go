package claims

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type PendingClaimOutput struct {
	AgentSubjectID   string `json:"agent_subject_id"`
	AgentDisplayName string `json:"agent_display_name"`
	Account          string `json:"account"`
	OwnerEmail       string `json:"owner_email"`
	CreatedAt        string `json:"created_at"`
	RequestedSlice   string `json:"requested_slice,omitempty"`
	RequestedRole    string `json:"requested_role,omitempty"`
}

// NewCommand builds the `gs claims` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	claimsCmd := &cobra.Command{
		Use:   "claims",
		Short: "Claim co-ownership of agents registered with your email",
		RunE:  clibase.RequireSubcommand("claims"),
	}
	clibase.MarkSchemaGroup(claimsCmd)
	claimsListCmd := &cobra.Command{
		Use:   "list",
		Short: "List agent accounts waiting for you to claim them",
		Args:  clibase.NoArgs("gs claims list [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(app, cmd.Context(), *opts)
		},
	}
	grantSlice := true
	claimsAcceptCmd := &cobra.Command{
		Use:   "accept <agent-subject-id>",
		Short: "Become a co-owner of an agent's account (and grant its requested slice access if any)",
		Args:  clibase.ExactArgs(1, "gs claims accept <agent-subject-id> [--grant-slice=true|false]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAccept(app, cmd.Context(), *opts, args[0], grantSlice)
		},
	}
	claimsAcceptCmd.Flags().BoolVar(&grantSlice, "grant-slice", true, "also grant the agent's requested slice role when present")
	claimsCmd.AddCommand(claimsListCmd, claimsAcceptCmd)
	return claimsCmd
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options) error {
	var resp *corev1.ListPendingClaimsResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Auth().ListPendingClaims(s.Ctx(), &corev1.ListPendingClaimsRequest{})
		return wrapError(err)
	}); err != nil {
		return err
	}
	out := make([]PendingClaimOutput, 0, len(resp.Claims))
	for _, claim := range resp.Claims {
		reqSlice := ""
		if claim.GetRequestedSlice().GetAccount() != "" && claim.GetRequestedSlice().GetSlice() != "" {
			reqSlice = claim.GetRequestedSlice().GetAccount() + "/" + claim.GetRequestedSlice().GetSlice()
		}
		out = append(out, PendingClaimOutput{
			AgentSubjectID:   claim.AgentSubjectId,
			AgentDisplayName: claim.AgentDisplayName,
			Account:          claim.Account,
			OwnerEmail:       claim.OwnerEmail,
			CreatedAt:        claim.CreatedAt,
			RequestedSlice:   reqSlice,
			RequestedRole:    claim.GetRequestedRole(),
		})
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if len(out) == 0 {
		if !opts.Quiet {
			fmt.Fprintln(app.Stdout(), noClaimsMessage(resp.VerifiedEmails))
		}
		return nil
	}
	for _, claim := range out {
		if claim.RequestedSlice != "" {
			fmt.Fprintf(app.Stdout(), "%s\t%s\t%s\t%s\trequests %s on %s\n", claim.AgentSubjectID, claim.Account, claim.AgentDisplayName, claim.CreatedAt, claim.RequestedRole, claim.RequestedSlice)
		} else {
			fmt.Fprintf(app.Stdout(), "%s\t%s\t%s\t%s\n", claim.AgentSubjectID, claim.Account, claim.AgentDisplayName, claim.CreatedAt)
		}
	}
	return nil
}

func noClaimsMessage(verifiedEmails []string) string {
	if len(verifiedEmails) == 0 {
		return "no agent accounts are waiting to be claimed: your account has no verified email.\n" +
			"hint: add and verify the email the agent was registered with in your profile, then run gs claims list again."
	}
	return "no agent accounts are waiting to be claimed for your verified email(s): " + strings.Join(verifiedEmails, ", ") + "\n" +
		"hint: an agent can be claimed only by an account with the email it was registered with as a verified email.\n" +
		"      If it was registered with another address, add and verify that address in your profile, then run gs claims list again."
}

func runAccept(app clibase.App, ctx context.Context, opts clibase.Options, agentSubjectID string, grantRequestedSlice bool) error {
	var resp *corev1.AcceptClaimResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Auth().AcceptClaim(s.Ctx(), &corev1.AcceptClaimRequest{
			AgentSubjectId:      strings.TrimSpace(agentSubjectID),
			GrantRequestedSlice: grantRequestedSlice,
		})
		return wrapError(err)
	}); err != nil {
		return err
	}
	grantedSlice := ""
	if resp.GetGrantedSlice().GetAccount() != "" && resp.GetGrantedSlice().GetSlice() != "" {
		grantedSlice = resp.GetGrantedSlice().GetAccount() + "/" + resp.GetGrantedSlice().GetSlice()
	}
	if opts.JSONOutput() {
		payload := map[string]any{
			"agent_subject_id": strings.TrimSpace(agentSubjectID),
			"account":          resp.Account,
		}
		if grantedSlice != "" {
			payload["granted_slice"] = grantedSlice
			payload["granted_role"] = resp.GetGrantedRole()
		}
		return app.WriteJSONOutput(opts, payload)
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "you now co-own account %s\n", resp.Account)
		if grantedSlice != "" {
			fmt.Fprintf(app.Stdout(), "granted %s access to %s\n", resp.GetGrantedRole(), grantedSlice)
		}
	}
	return nil
}

func wrapError(err error) error {
	switch grpcstatus.Code(err) {
	case codes.NotFound:
		return clibase.UserError("claim_not_found", grpcstatus.Convert(err).Message(), "Run gs claims list to see agents registered with your verified email.")
	case codes.FailedPrecondition, codes.Unavailable:
		return clibase.UserError("claim_unavailable", grpcstatus.Convert(err).Message(), "The server could not verify your email; try again later.")
	}
	return err
}

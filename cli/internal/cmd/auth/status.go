package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// StatusOutput is the structured output of `gs auth status` and ProbeAuthStatus.
type StatusOutput struct {
	SignedIn   bool     `json:"signed_in"`
	ServerAddr string   `json:"server_addr,omitempty"`
	SubjectID  string   `json:"subject_id,omitempty"`
	Accounts   []string `json:"accounts,omitempty"`
	// Memberships are the same accounts with what each is and the subject's
	// role in it.
	Memberships []MembershipOutput `json:"memberships,omitempty"`
	// SharedSlices are the slices shared with the subject from accounts it
	// may not belong to (design/26_slice_members.md); only gs auth status
	// looks them up.
	SharedSlices []SharedSliceOutput `json:"shared_slices,omitempty"`
	// PendingInvitations are pending organization invitations for the signed-in
	// user or any co-owned agents.
	PendingInvitations []InvitationOutput `json:"pending_invitations,omitempty"`
	// ActiveAccount is set by gs account use, while the user belongs to it.
	ActiveAccount string `json:"active_account,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// InvitationOutput describes a pending organization invitation.
type InvitationOutput struct {
	Account  string `json:"account"`
	Role     string `json:"role,omitempty"`
	Username string `json:"username,omitempty"`
}

// MembershipOutput describes an account membership for the authenticated subject.
type MembershipOutput struct {
	Account string `json:"account"`
	// personal, organization or agent.
	Kind string `json:"kind,omitempty"`
	Role string `json:"role,omitempty"`
}

// SharedSliceOutput describes a slice shared with the authenticated subject.
type SharedSliceOutput struct {
	Slice string `json:"slice"`
	Role  string `json:"role"`
}

type authTokenOutput struct {
	Token      string `json:"token"`
	ServerAddr string `json:"server_addr"`
	SubjectID  string `json:"subject_id,omitempty"`
}

func runStatus(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	status, err := ProbeAuthStatus(ctx, app, deps)
	if err != nil {
		return err
	}
	// Everything the subject can reach in one answer: its accounts, and the
	// slices shared with it from elsewhere.
	if status.SignedIn {
		if shared, err := sharedSlicesForStatus(app, ctx); err == nil {
			status.SharedSlices = shared
		}
	}
	return writeAuthStatus(app, opts, status)
}

func sharedSlicesForStatus(app clibase.App, ctx context.Context) ([]SharedSliceOutput, error) {
	var out []SharedSliceOutput
	err := app.WithSession(ctx, func(s clibase.Session) error {
		res, err := s.Slice().ListSharedSlices(s.Ctx(), &corev1.ListSharedSlicesRequest{})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unimplemented {
				return nil
			}
			return err
		}
		out = make([]SharedSliceOutput, 0, len(res.GetSlices()))
		for _, shared := range res.GetSlices() {
			out = append(out, SharedSliceOutput{
				Slice: clibase.SliceRefLabel(shared.GetSlice().GetRef()),
				Role:  shared.GetRole(),
			})
		}
		return nil
	})
	return out, err
}

func runToken(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	cfg, subjectID, err := validatedAuthToken(app, deps, ctx)
	if err != nil {
		return err
	}
	out := authTokenOutput{
		Token:      cfg.Token,
		ServerAddr: cfg.ServerAddr,
		SubjectID:  subjectID,
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	fmt.Fprintln(app.Stdout(), cfg.Token)
	return nil
}

func runLogout(app clibase.App, opts clibase.Options) error {
	path := app.UserConfigPath()
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return err
	}
	existed := true
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		existed = false
	}
	wasSignedIn := cfg.Token != "" || cfg.SubjectID != ""
	if existed {
		cfg.Token = ""
		cfg.SubjectID = ""
		if err := app.WriteUserConfig(cfg); err != nil {
			return err
		}
	}
	out := map[string]any{
		"signed_in":     false,
		"was_signed_in": wasSignedIn,
		"config_path":   path,
	}
	if cfg.ServerAddr != "" {
		out["server_addr"] = cfg.ServerAddr
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if wasSignedIn {
		fmt.Fprintln(app.Stdout(), "logged out")
	} else {
		fmt.Fprintln(app.Stdout(), "already logged out")
	}
	if cfg.ServerAddr != "" {
		fmt.Fprintf(app.Stdout(), "server: %s\n", cfg.ServerAddr)
	}
	return nil
}

func validatedAuthToken(app clibase.App, deps Deps, ctx context.Context) (workspace.UserConfig, string, error) {
	var cfg workspace.UserConfig
	var subjectID string
	err := app.WithSession(ctx, func(s clibase.Session) error {
		cfg = s.Config()
		res, err := s.Auth().GetAuthStatus(s.Ctx(), &corev1.GetAuthStatusRequest{})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unauthenticated {
				return clibase.UserError("invalid_token", "saved auth token is invalid", deps.authRecoveryHint())
			}
			return err
		}
		subjectID = res.SubjectId
		return nil
	})
	if err != nil {
		return workspace.UserConfig{}, "", err
	}
	return cfg, subjectID, nil
}

// ProbeAuthStatus inspects the saved or environment-provided credentials and
// queries the server for the current authentication status.
func ProbeAuthStatus(ctx context.Context, app clibase.App, deps Deps) (StatusOutput, error) {
	cfg, ok, err := deps.readEnvUserConfig(app)
	if err != nil {
		return StatusOutput{}, err
	}
	if !ok {
		if err := workspace.ReadJSONFile(app.UserConfigPath(), &cfg); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return StatusOutput{}, err
			}
			return StatusOutput{Reason: "not_logged_in"}, nil
		}
	}
	if cfg.ServerAddr == "" || cfg.Token == "" {
		return StatusOutput{ServerAddr: cfg.ServerAddr, Reason: "invalid_config"}, nil
	}
	if deps.WithConfigSession == nil {
		return StatusOutput{}, fmt.Errorf("config session provider is not configured")
	}
	var out StatusOutput
	dialFailed := true
	err = deps.WithConfigSession(ctx, cfg, func(s clibase.Session) error {
		dialFailed = false
		res, rpcErr := s.Auth().GetAuthStatus(s.Ctx(), &corev1.GetAuthStatusRequest{})
		if rpcErr != nil {
			if grpcstatus.Code(rpcErr) == codes.Unauthenticated {
				out = StatusOutput{
					ServerAddr: cfg.ServerAddr,
					Reason:     "invalid_token",
				}
				return nil
			}
			out = StatusOutput{ServerAddr: cfg.ServerAddr, Reason: "auth_check_failed"}
			return rpcErr
		}
		active := ""
		if clibase.ContainsFold(res.Accounts, cfg.ActiveAccount) {
			active = cfg.ActiveAccount
		}
		memberships := make([]MembershipOutput, 0, len(res.GetMemberships()))
		for _, m := range res.GetMemberships() {
			memberships = append(memberships, MembershipOutput{Account: m.GetAccount(), Kind: m.GetKind(), Role: m.GetRole()})
		}
		var pendingInvites []InvitationOutput
		if invRes, invErr := s.Auth().ListMyInvitations(s.Ctx(), &corev1.ListMyInvitationsRequest{}); invErr == nil {
			for _, inv := range invRes.GetInvitations() {
				if inv == nil {
					continue
				}
				pendingInvites = append(pendingInvites, InvitationOutput{
					Account:  inv.GetAccount(),
					Role:     inv.GetRole(),
					Username: inv.GetUsername(),
				})
			}
		}
		out = StatusOutput{
			SignedIn:           true,
			ServerAddr:         cfg.ServerAddr,
			SubjectID:          res.SubjectId,
			Accounts:           res.Accounts,
			Memberships:        memberships,
			PendingInvitations: pendingInvites,
			ActiveAccount:      active,
		}
		return nil
	})
	if err != nil {
		if dialFailed {
			return StatusOutput{ServerAddr: cfg.ServerAddr, Reason: "server_unavailable"}, err
		}
		return out, err
	}
	return out, nil
}

func writeAuthStatus(app clibase.App, opts clibase.Options, status StatusOutput) error {
	return clibase.WriteSchemaOutput[StatusOutput](app.Stdout(), opts, status, func() error {
		if !status.SignedIn {
			fmt.Fprintln(app.Stdout(), "not logged in")
			if status.ServerAddr != "" {
				fmt.Fprintf(app.Stdout(), "server: %s\n", status.ServerAddr)
			}
			if status.Reason != "" && status.Reason != "not_logged_in" {
				fmt.Fprintf(app.Stdout(), "reason: %s\n", strings.ReplaceAll(status.Reason, "_", " "))
			}
			return nil
		}
		if status.SubjectID != "" {
			fmt.Fprintf(app.Stdout(), "signed in as %s\n", status.SubjectID)
		} else {
			fmt.Fprintln(app.Stdout(), "signed in")
		}
		fmt.Fprintf(app.Stdout(), "server: %s\n", status.ServerAddr)
		if status.ActiveAccount != "" {
			fmt.Fprintf(app.Stdout(), "active account: %s\n", status.ActiveAccount)
		}
		if len(status.Memberships) > 0 {
			parts := make([]string, 0, len(status.Memberships))
			for _, m := range status.Memberships {
				parts = append(parts, fmt.Sprintf("%s (%s)", m.Account, strings.Trim(m.Kind+", "+m.Role, ", ")))
			}
			fmt.Fprintf(app.Stdout(), "accounts: %s\n", strings.Join(parts, ", "))
		}
		if len(status.SharedSlices) > 0 {
			parts := make([]string, 0, len(status.SharedSlices))
			for _, s := range status.SharedSlices {
				parts = append(parts, fmt.Sprintf("%s (%s)", s.Slice, s.Role))
			}
			fmt.Fprintf(app.Stdout(), "shared with you: %s\n", strings.Join(parts, ", "))
		}
		if notice := FormatPendingInvitationsNotice(status.PendingInvitations, status.Accounts); notice != "" {
			fmt.Fprintf(app.Stdout(), "pending invitations: %s\n", notice)
		}
		return nil
	})
}

// FormatPendingInvitationsNotice formats pending organization invitations into a
// one-line human-readable summary with the appropriate accept hint.
func FormatPendingInvitationsNotice(invites []InvitationOutput, ownAccounts []string) string {
	if len(invites) == 0 {
		return ""
	}
	parts := make([]string, 0, len(invites))
	for _, inv := range invites {
		label := inv.Account
		detail := inv.Role
		if inv.Username != "" && (len(ownAccounts) == 0 || !strings.EqualFold(inv.Username, ownAccounts[0])) {
			if detail != "" {
				detail += " for " + inv.Username
			} else {
				detail = "for " + inv.Username
			}
		}
		if detail != "" {
			label = fmt.Sprintf("%s (%s)", label, detail)
		}
		parts = append(parts, label)
	}
	hint := "run `gs account invitations`"
	if len(invites) == 1 && (invites[0].Username == "" || (len(ownAccounts) > 0 && strings.EqualFold(invites[0].Username, ownAccounts[0]))) {
		hint = fmt.Sprintf("run `gs account accept %s`", invites[0].Account)
	}
	return fmt.Sprintf("%s — %s", strings.Join(parts, ", "), hint)
}

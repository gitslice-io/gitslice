package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type authStatusOutput struct {
	SignedIn   bool     `json:"signed_in"`
	ServerAddr string   `json:"server_addr,omitempty"`
	SubjectID  string   `json:"subject_id,omitempty"`
	Accounts   []string `json:"accounts,omitempty"`
	// Memberships are the same accounts with what each is and the subject's
	// role in it.
	Memberships []authMembershipOutput `json:"memberships,omitempty"`
	// SharedSlices are the slices shared with the subject from accounts it
	// may not belong to (design/26_slice_members.md); only gs auth status
	// looks them up.
	SharedSlices []authSharedSliceOutput `json:"shared_slices,omitempty"`
	// PendingInvitations are pending organization invitations for the signed-in
	// user or any co-owned agents.
	PendingInvitations []authInvitationOutput `json:"pending_invitations,omitempty"`
	// ActiveAccount is set by gs account use, while the user belongs to it.
	ActiveAccount string `json:"active_account,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

type authInvitationOutput struct {
	Account  string `json:"account"`
	Role     string `json:"role,omitempty"`
	Username string `json:"username,omitempty"`
}

type authMembershipOutput struct {
	Account string `json:"account"`
	// personal, organization or agent.
	Kind string `json:"kind,omitempty"`
	Role string `json:"role,omitempty"`
}

type authSharedSliceOutput struct {
	Slice string `json:"slice"`
	Role  string `json:"role"`
}

type authTokenOutput struct {
	Token      string `json:"token"`
	ServerAddr string `json:"server_addr"`
	SubjectID  string `json:"subject_id,omitempty"`
}

func (r Runner) runAuthStatus(ctx context.Context, opts commandOptions) error {
	status, err := r.probeAuthStatus(ctx)
	if err != nil {
		return err
	}
	// Everything the subject can reach in one answer: its accounts, and the
	// slices shared with it from elsewhere.
	if status.SignedIn {
		if shared, err := r.sharedSlicesForStatus(ctx); err == nil {
			status.SharedSlices = shared
		}
	}
	return r.writeAuthStatus(opts, status)
}

func (r Runner) sharedSlicesForStatus(ctx context.Context) ([]authSharedSliceOutput, error) {
	var out []authSharedSliceOutput
	err := r.withSession(ctx, func(s *Session) error {
		shared, err := listSharedSlices(s.Ctx(), s.Slice())
		if err != nil {
			return err
		}
		out = make([]authSharedSliceOutput, 0, len(shared))
		for _, sl := range shared {
			out = append(out, authSharedSliceOutput{Slice: sl.Ref, Role: sl.Role})
		}
		return nil
	})
	return out, err
}

func (r Runner) runAuthToken(ctx context.Context, opts commandOptions) error {
	cfg, subjectID, err := r.validatedAuthToken(ctx)
	if err != nil {
		return err
	}
	out := authTokenOutput{
		Token:      cfg.Token,
		ServerAddr: cfg.ServerAddr,
		SubjectID:  subjectID,
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	fmt.Fprintln(r.Stdout, cfg.Token)
	return nil
}

func (r Runner) runAuthLogout(opts commandOptions) error {
	path := r.userConfigPath()
	cfg, err := r.readPartialUserConfig()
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
		if err := r.writeUserConfig(cfg); err != nil {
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
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if wasSignedIn {
		fmt.Fprintln(r.Stdout, "logged out")
	} else {
		fmt.Fprintln(r.Stdout, "already logged out")
	}
	if cfg.ServerAddr != "" {
		fmt.Fprintf(r.Stdout, "server: %s\n", cfg.ServerAddr)
	}
	return nil
}

func (r Runner) validatedAuthToken(ctx context.Context) (UserConfig, string, error) {
	var cfg UserConfig
	var subjectID string
	err := r.withSession(ctx, func(s *Session) error {
		cfg = s.Config()
		res, err := s.Auth().GetAuthStatus(s.Ctx(), &corev1.GetAuthStatusRequest{})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unauthenticated {
				return userError("invalid_token", "saved auth token is invalid", r.authRecoveryHint())
			}
			return err
		}
		subjectID = res.SubjectId
		return nil
	})
	if err != nil {
		return UserConfig{}, "", err
	}
	return cfg, subjectID, nil
}

func (r Runner) probeAuthStatus(ctx context.Context) (authStatusOutput, error) {
	cfg, ok, err := r.readEnvUserConfig()
	if err != nil {
		return authStatusOutput{}, err
	}
	if !ok {
		if err := readJSONFile(r.userConfigPath(), &cfg); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return authStatusOutput{}, err
			}
			return authStatusOutput{Reason: "not_logged_in"}, nil
		}
	}
	if cfg.ServerAddr == "" || cfg.Token == "" {
		return authStatusOutput{ServerAddr: cfg.ServerAddr, Reason: "invalid_config"}, nil
	}
	var out authStatusOutput
	dialFailed := true
	err = r.withConfigSession(ctx, cfg, func(s *Session) error {
		dialFailed = false
		res, rpcErr := s.Auth().GetAuthStatus(s.Ctx(), &corev1.GetAuthStatusRequest{})
		if rpcErr != nil {
			if grpcstatus.Code(rpcErr) == codes.Unauthenticated {
				out = authStatusOutput{
					ServerAddr: cfg.ServerAddr,
					Reason:     "invalid_token",
				}
				return nil
			}
			out = authStatusOutput{ServerAddr: cfg.ServerAddr, Reason: "auth_check_failed"}
			return rpcErr
		}
		active := ""
		if containsFold(res.Accounts, cfg.ActiveAccount) {
			active = cfg.ActiveAccount
		}
		memberships := make([]authMembershipOutput, 0, len(res.GetMemberships()))
		for _, m := range res.GetMemberships() {
			memberships = append(memberships, authMembershipOutput{Account: m.GetAccount(), Kind: m.GetKind(), Role: m.GetRole()})
		}
		var pendingInvites []authInvitationOutput
		if invRes, invErr := s.Auth().ListMyInvitations(s.Ctx(), &corev1.ListMyInvitationsRequest{}); invErr == nil {
			for _, inv := range invRes.GetInvitations() {
				if inv == nil {
					continue
				}
				pendingInvites = append(pendingInvites, authInvitationOutput{
					Account:  inv.GetAccount(),
					Role:     inv.GetRole(),
					Username: inv.GetUsername(),
				})
			}
		}
		out = authStatusOutput{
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
			return authStatusOutput{ServerAddr: cfg.ServerAddr, Reason: "server_unavailable"}, err
		}
		return out, err
	}
	return out, nil
}

func (r Runner) writeAuthStatus(opts commandOptions, status authStatusOutput) error {
	return writeSchemaOutput[authStatusOutput](r, opts, status, func() error {
		if !status.SignedIn {
			fmt.Fprintln(r.Stdout, "not logged in")
			if status.ServerAddr != "" {
				fmt.Fprintf(r.Stdout, "server: %s\n", status.ServerAddr)
			}
			if status.Reason != "" && status.Reason != "not_logged_in" {
				fmt.Fprintf(r.Stdout, "reason: %s\n", strings.ReplaceAll(status.Reason, "_", " "))
			}
			return nil
		}
		if status.SubjectID != "" {
			fmt.Fprintf(r.Stdout, "signed in as %s\n", status.SubjectID)
		} else {
			fmt.Fprintln(r.Stdout, "signed in")
		}
		fmt.Fprintf(r.Stdout, "server: %s\n", status.ServerAddr)
		if status.ActiveAccount != "" {
			fmt.Fprintf(r.Stdout, "active account: %s\n", status.ActiveAccount)
		}
		if len(status.Memberships) > 0 {
			parts := make([]string, 0, len(status.Memberships))
			for _, m := range status.Memberships {
				parts = append(parts, fmt.Sprintf("%s (%s)", m.Account, strings.Trim(m.Kind+", "+m.Role, ", ")))
			}
			fmt.Fprintf(r.Stdout, "accounts: %s\n", strings.Join(parts, ", "))
		}
		if len(status.SharedSlices) > 0 {
			parts := make([]string, 0, len(status.SharedSlices))
			for _, s := range status.SharedSlices {
				parts = append(parts, fmt.Sprintf("%s (%s)", s.Slice, s.Role))
			}
			fmt.Fprintf(r.Stdout, "shared with you: %s\n", strings.Join(parts, ", "))
		}
		if notice := formatPendingInvitationsNotice(status.PendingInvitations, status.Accounts); notice != "" {
			fmt.Fprintf(r.Stdout, "pending invitations: %s\n", notice)
		}
		return nil
	})
}

func formatPendingInvitationsNotice(invites []authInvitationOutput, ownAccounts []string) string {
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

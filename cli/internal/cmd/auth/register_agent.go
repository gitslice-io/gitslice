package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/usernames"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type registerAgentOptions struct {
	serverAddr     string
	webURL         string
	username       string
	email          string
	displayName    string
	requestedSlice string
	requestedRole  string
}

type registerAgentOutput struct {
	ServerAddr        string `json:"server_addr"`
	SubjectID         string `json:"subject_id"`
	Account           string `json:"account"`
	OwnerEmail        string `json:"owner_email"`
	ClaimURL          string `json:"claim_url"`
	ClaimInstructions string `json:"claim_instructions"`
	RequestedSlice    string `json:"requested_slice,omitempty"`
	RequestedRole     string `json:"requested_role,omitempty"`
	Resumed           bool   `json:"resumed"`
}

// PendingAgentRegistration is persisted before RegisterAgent is called so an
// interrupted registration (timeout, cold start, lost response) can be resumed
// with the same registration token instead of failing on the taken username.
type PendingAgentRegistration struct {
	ServerAddr string `json:"server_addr"`
	Username   string `json:"username"`
	OwnerEmail string `json:"owner_email"`
	Token      string `json:"registration_token"`
	CreatedAt  string `json:"created_at"`
}

const (
	registerAgentAttempts       = 3
	registerAgentAttemptTimeout = 60 * time.Second
)

// registerAgentRetryDelay is a variable so tests can shorten it.
var registerAgentRetryDelay = 2 * time.Second

// SetRegisterAgentRetryDelayForTest overrides the retry delay used by
// `gs auth register-agent` and returns a restore function.
func SetRegisterAgentRetryDelayForTest(d time.Duration) func() {
	prev := registerAgentRetryDelay
	registerAgentRetryDelay = d
	return func() { registerAgentRetryDelay = prev }
}

// PendingAgentRegistrationPath returns the pending registration state file path
// next to the given user config file path.
func PendingAgentRegistrationPath(userConfigPath string) string {
	return filepath.Join(filepath.Dir(userConfigPath), "pending-agent-registration.json")
}

func readPendingAgentRegistration(app clibase.App) (PendingAgentRegistration, bool) {
	raw, err := os.ReadFile(PendingAgentRegistrationPath(app.UserConfigPath()))
	if err != nil {
		return PendingAgentRegistration{}, false
	}
	var pending PendingAgentRegistration
	if err := json.Unmarshal(raw, &pending); err != nil || len(pending.Token) < model.MinRegistrationTokenLength {
		return PendingAgentRegistration{}, false
	}
	return pending, true
}

func writePendingAgentRegistration(app clibase.App, pending PendingAgentRegistration) error {
	return SavePendingAgentRegistration(PendingAgentRegistrationPath(app.UserConfigPath()), pending)
}

// SavePendingAgentRegistration writes a pending agent registration file with
// owner-only directory (0700) and file (0600) permissions.
func SavePendingAgentRegistration(path string, pending PendingAgentRegistration) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	return workspace.WriteJSONFile(path, pending, 0o600)
}

func clearPendingAgentRegistration(app clibase.App) {
	_ = os.Remove(PendingAgentRegistrationPath(app.UserConfigPath()))
}

// runRegisterAgent self-registers an agent via the unauthenticated
// AuthService.RegisterAgent RPC and saves the returned API key as the CLI's
// bearer credential, so later commands run as the agent. The key itself is never
// printed; use `gs auth token` when a script needs it.
func runRegisterAgent(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in registerAgentOptions) error {
	out, err := registerAgent(app, deps, ctx, opts, in)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "registered agent %s with account %s; API key saved to %s\n", out.SubjectID, out.Account, app.UserConfigPath())
	if out.RequestedSlice != "" {
		fmt.Fprintf(app.Stdout(), "requested %s access to %s (pending owner approval)\n", out.RequestedRole, out.RequestedSlice)
	}
	fmt.Fprintf(app.Stdout(), "\nTell your owner (%s) how to claim this agent:\n%s\n", out.OwnerEmail, out.ClaimInstructions)
	fmt.Fprintf(app.Stdout(), "\nStart working in your home slice:\n  gs init %s:home\n", out.Account)
	return nil
}

func registerAgent(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in registerAgentOptions) (registerAgentOutput, error) {
	if strings.TrimSpace(in.username) == "" || strings.TrimSpace(in.email) == "" {
		return registerAgentOutput{}, clibase.UserError("invalid_args", "--username and --email are required", "Run gs auth register-agent --username NAME --email OWNER_EMAIL.")
	}
	// Validate locally with the server's own rules so mistakes fail fast.
	username, err := usernames.Normalize(in.username)
	if err != nil {
		return registerAgentOutput{}, clibase.UserError("invalid_username", err.Error(), "Usernames are 4-63 characters of lowercase letters, digits and '-', must not start or end with '-', and must be unique. See gs auth register-agent --help.")
	}
	email, err := model.NormalizeOwnerEmail(in.email)
	if err != nil {
		return registerAgentOutput{}, clibase.UserError("invalid_email", strings.TrimPrefix(err.Error(), "invalid: "), "Pass the email of the human who should be able to claim this agent, e.g. --email you@example.com.")
	}
	var requestedRef *corev1.SliceRef
	requestedRole := strings.TrimSpace(in.requestedRole)
	requestedSliceLabel := ""
	if rawSlice := strings.TrimSpace(in.requestedSlice); rawSlice != "" {
		account, sliceName, ok := parseSimpleSliceRef(rawSlice)
		if !ok {
			return registerAgentOutput{}, clibase.UserError("invalid_slice", "invalid --request-slice "+rawSlice, "Use account/slice, e.g. --request-slice gitslice/gitslice.")
		}
		requestedRef = &corev1.SliceRef{Account: account, Slice: sliceName}
		requestedSliceLabel = account + "/" + sliceName
		if requestedRole == "" {
			requestedRole = "contributor"
		}
	} else if requestedRole != "" {
		return registerAgentOutput{}, clibase.UserError("invalid_args", "--request-role requires --request-slice", "Pass --request-slice account/slice alongside --request-role.")
	}

	serverAddr := strings.TrimSpace(in.serverAddr)
	if serverAddr == "" {
		serverAddr = deps.defaultServerAddr()
	}

	pending, resuming := readPendingAgentRegistration(app)
	if !resuming || pending.ServerAddr != serverAddr || pending.Username != username || pending.OwnerEmail != email {
		token, err := objectid.RandomID("reg")
		if err != nil {
			return registerAgentOutput{}, err
		}
		pending = PendingAgentRegistration{
			ServerAddr: serverAddr,
			Username:   username,
			OwnerEmail: email,
			Token:      token,
			CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		}
		resuming = false
		if err := writePendingAgentRegistration(app, pending); err != nil {
			return registerAgentOutput{}, err
		}
	} else if !opts.Quiet {
		fmt.Fprintf(app.Stderr(), "resuming an earlier registration attempt for %s\n", username)
	}

	var resp *corev1.RegisterAgentResponse
	var lastErr error
	for attempt := 1; attempt <= registerAgentAttempts; attempt++ {
		resp, lastErr = registerAgentOnce(app, ctx, serverAddr, &corev1.RegisterAgentRequest{
			Username:          username,
			OwnerEmail:        email,
			DisplayName:       in.displayName,
			RegistrationToken: pending.Token,
			RequestedSlice:    requestedRef,
			RequestedRole:     requestedRole,
		})
		if lastErr == nil || !retryableRegisterError(lastErr) || attempt == registerAgentAttempts {
			break
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stderr(), "registration attempt %d did not complete (%v); retrying safely...\n", attempt, lastErr)
		}
		select {
		case <-ctx.Done():
			lastErr = ctx.Err()
		case <-time.After(registerAgentRetryDelay):
		}
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr != nil {
		if retryableRegisterError(lastErr) {
			// Keep the pending token: the account may exist, and re-running the
			// command resumes it.
			return registerAgentOutput{}, clibase.UserError("registration_incomplete",
				fmt.Sprintf("could not confirm the registration with %s: %v", serverAddr, lastErr),
				"The account may or may not have been created. Re-run the same command: it resumes this registration safely instead of failing on the username.")
		}
		clearPendingAgentRegistration(app)
		switch grpcstatus.Code(lastErr) {
		case codes.FailedPrecondition:
			return registerAgentOutput{}, clibase.UserError("agent_signup_failed", grpcstatus.Convert(lastErr).Message(), "The username may be taken (pick another), or the server may not allow agent sign-up (GITSLICE_AGENT_SIGNUP_ENABLED).")
		case codes.InvalidArgument:
			return registerAgentOutput{}, clibase.UserError("invalid_args", grpcstatus.Convert(lastErr).Message(), "Check the username and email and try again. See gs auth register-agent --help.")
		case codes.ResourceExhausted:
			return registerAgentOutput{}, clibase.UserError("rate_limited", grpcstatus.Convert(lastErr).Message(), "Too many agent registrations from this address; try again later.")
		}
		return registerAgentOutput{}, lastErr
	}
	if strings.TrimSpace(resp.ApiKey) == "" || strings.TrimSpace(resp.SubjectId) == "" {
		return registerAgentOutput{}, clibase.UserError("agent_signup_failed", "server registered the agent without returning an API key", "Re-run the same command to resume the registration.")
	}

	cfg := workspace.UserConfig{ServerAddr: serverAddr, Token: resp.ApiKey, SubjectID: resp.SubjectId}
	if existing, err := app.ReadPartialUserConfig(); err == nil {
		cfg.Aliases = existing.Aliases
	}
	if err := app.WriteUserConfig(cfg); err != nil {
		return registerAgentOutput{}, err
	}
	clearPendingAgentRegistration(app)

	claimURL := agentClaimURL(in.webURL, email, resp.Account)
	return registerAgentOutput{
		ServerAddr:        serverAddr,
		SubjectID:         resp.SubjectId,
		Account:           resp.Account,
		OwnerEmail:        email,
		ClaimURL:          claimURL,
		ClaimInstructions: agentClaimInstructionsWithSlice(email, claimURL, resp.SubjectId, requestedSliceLabel, requestedRole),
		RequestedSlice:    requestedSliceLabel,
		RequestedRole:     requestedRole,
		Resumed:           resuming,
	}, nil
}

// agentClaimURL returns the /claims web link with optional client-side email
// and agent hints so the claims page can detect signed-in account mismatches
// and preserve context across sign-in/sign-up.
func agentClaimURL(webURL, email, account string) string {
	base, _ := clibase.WebRouteURL(webURL, "claims")
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	if trimmed := strings.TrimSpace(email); trimmed != "" {
		q.Set("email", trimmed)
	}
	if trimmed := strings.TrimSpace(account); trimmed != "" {
		q.Set("agent", trimmed)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func parseSimpleSliceRef(raw string) (account, slice string, ok bool) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "/") {
		account, slice, ok = strings.Cut(raw, "/")
	} else if strings.Contains(raw, ":") {
		account, slice, ok = strings.Cut(raw, ":")
	}
	account = strings.TrimSpace(account)
	slice = strings.TrimSpace(slice)
	if !ok || account == "" || slice == "" || strings.ContainsAny(account+slice, "/:") {
		return "", "", false
	}
	return account, slice, true
}

// agentClaimInstructionsWithSlice builds the instructions an agent passes on
// to its human owner. The email must match the one given at registration
// exactly, and it must be a verified email of the account the human signs in
// with. A person who signed up under another address is the usual reason a
// claim never shows up.
func agentClaimInstructionsWithSlice(email, claimURL, agentSubjectID, requestedSlice, requestedRole string) string {
	sliceLine := ""
	if requestedSlice != "" {
		sliceLine = fmt.Sprintf("\n     (Accepting will also grant %s access to %s in one click.)", requestedRole, requestedSlice)
	}
	return fmt.Sprintf("  1. Sign up or sign in at %s with an account whose verified email is exactly %s.\n"+
		"     (Already have an account under another email? Add and verify %s in your profile first;\n"+
		"     agents registered to an email can be claimed only by an account that has it verified.)\n"+
		"  2. Click Accept next to this agent, or run: gs claims accept %s%s\n"+
		"  Not showing up? gs claims list prints the emails it looked for.", claimURL, email, email, agentSubjectID, sliceLine)
}

func registerAgentOnce(app clibase.App, ctx context.Context, serverAddr string, req *corev1.RegisterAgentRequest) (*corev1.RegisterAgentResponse, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, registerAgentAttemptTimeout)
	defer cancel()
	conn, err := app.DialServer(attemptCtx, serverAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return corev1.NewAuthServiceClient(conn).RegisterAgent(attemptCtx, req)
}

// retryableRegisterError reports failures after which the registration may or
// may not have happened (timeouts, dropped connections, cold starts).
func retryableRegisterError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch grpcstatus.Code(err) {
	case codes.DeadlineExceeded, codes.Unavailable, codes.Aborted:
		return true
	}
	return false
}

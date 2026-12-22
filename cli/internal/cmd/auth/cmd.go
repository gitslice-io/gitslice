package auth

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/servicetoken"
)

const defaultAuthRecoveryHint = "The token may have expired or been revoked, or be for another server. Run gs auth status to inspect the saved token; if it is invalid, run gs auth login (or gs auth register-agent for an agent). gs doctor checks the whole setup."

// Deps supplies host CLI callbacks that `gs auth` and `gs onboard` need without
// importing the root cli package.
type Deps struct {
	// DefaultServerAddr returns the default server gRPC address. When nil, falls
	// back to GS_SERVER_ADDR / GITSLICE_GRPC_ADDR / GITSLICE_SERVER_ADDR /
	// "api.gitslice.io:443".
	DefaultServerAddr func() string

	// AuthContext attaches bearer token credentials from cfg onto ctx.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context

	// WithConfigSession dials cfg.ServerAddr and invokes fn with an authenticated
	// session for cfg.
	WithConfigSession func(ctx context.Context, cfg workspace.UserConfig, fn func(s clibase.Session) error) error

	// ReadEnvUserConfig reads environment-variable user config (e.g. GS_TOKEN).
	// When nil, falls back to reading GS_TOKEN and server addr env vars via app.
	ReadEnvUserConfig func() (workspace.UserConfig, bool, error)

	// AuthRecoveryHint returns the hint shown when a saved auth token is invalid.
	// When nil, falls back to the standard recovery hint.
	AuthRecoveryHint func() string

	// OpenBrowserURL opens a validated http/https URL in the local browser. When
	// nil, falls back to the platform browser launcher.
	OpenBrowserURL func(rawURL string) error

	// InstallSkill installs the canonical Gitslice SKILL.md and returns installed
	// file paths. Used by `gs onboard --install-skill`.
	InstallSkill func(ctx context.Context, target string, project bool, webURL string) ([]string, error)

	// InitWorkspace initializes a workspace for sliceRef in dir. Used by
	// `gs onboard --dir`.
	InitWorkspace func(ctx context.Context, dir string, opts clibase.Options, sliceRef string) error
}

func (d Deps) defaultServerAddr() string {
	if d.DefaultServerAddr != nil {
		return d.DefaultServerAddr()
	}
	if value := os.Getenv("GS_SERVER_ADDR"); value != "" {
		return value
	}
	if value := os.Getenv("GITSLICE_GRPC_ADDR"); value != "" {
		return value
	}
	if value := os.Getenv("GITSLICE_SERVER_ADDR"); value != "" {
		return value
	}
	return "api.gitslice.io:443"
}

func (d Deps) authRecoveryHint() string {
	if d.AuthRecoveryHint != nil {
		return d.AuthRecoveryHint()
	}
	return defaultAuthRecoveryHint
}

func (d Deps) readEnvUserConfig(app clibase.App) (workspace.UserConfig, bool, error) {
	if d.ReadEnvUserConfig != nil {
		return d.ReadEnvUserConfig()
	}
	token := strings.TrimSpace(app.Getenv("GS_TOKEN"))
	if token == "" {
		return workspace.UserConfig{}, false, nil
	}
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return workspace.UserConfig{}, false, err
	}
	serverAddr := ""
	for _, key := range []string{"GS_SERVER_ADDR", "GITSLICE_GRPC_ADDR", "GITSLICE_SERVER_ADDR"} {
		if value := strings.TrimSpace(app.Getenv(key)); value != "" {
			serverAddr = value
			break
		}
	}
	if serverAddr == "" {
		serverAddr = strings.TrimSpace(cfg.ServerAddr)
	}
	if serverAddr == "" {
		serverAddr = d.defaultServerAddr()
	}
	return workspace.UserConfig{
		ServerAddr: serverAddr,
		Token:      token,
		Aliases:    cfg.Aliases,
	}, true, nil
}

func (d Deps) openBrowserURL(rawURL string) error {
	if d.OpenBrowserURL != nil {
		return d.OpenBrowserURL(rawURL)
	}
	return defaultOpenBrowserURL(rawURL)
}

func validateBrowserURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("browser URL is empty")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("browser URL must not start with '-'")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", fmt.Errorf("browser URL contains control characters")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid browser URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("browser URL must use http or https")
	}
	if strings.TrimSpace(parsed.Host) == "" || strings.HasPrefix(parsed.Host, "-") {
		return "", fmt.Errorf("browser URL must include a valid host")
	}
	return parsed.String(), nil
}

func defaultOpenBrowserURL(rawURL string) error {
	safeURL, err := validateBrowserURL(rawURL)
	if err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", safeURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", safeURL)
	default:
		cmd = exec.Command("xdg-open", safeURL)
	}
	return cmd.Start()
}

// NewAuthCommand builds `gs auth` and its subcommands: login, status, token,
// logout, github, register-agent, web-login, service-key tools, invites, keys,
// and use-key.
func NewAuthCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Authenticate with a Gitslice server",
		RunE:  clibase.RequireSubcommand("auth"),
	}
	clibase.MarkSchemaGroup(authCmd)
	loginServer := deps.defaultServerAddr()
	loginClerkToken := ""
	loginClerkBrowser := false
	loginWebURL := clibase.DefaultWebURL()
	loginCmd := &cobra.Command{
		Use:   "login",
		Short: "Log in to a Gitslice server (Clerk browser flow by default)",
		Args:  clibase.NoArgs("gs auth login [--server addr] [--clerk | --clerk-token JWT]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLogin(app, deps, cmd.Context(), *opts, authLoginOptions{
				serverAddr:   loginServer,
				clerkToken:   loginClerkToken,
				clerkBrowser: loginClerkBrowser,
				webURL:       loginWebURL,
			})
		},
	}
	loginCmd.Flags().StringVar(&loginServer, "server", loginServer, "server gRPC address")
	loginCmd.Flags().StringVar(&loginClerkToken, "clerk-token", loginClerkToken, "log in with a Clerk session JWT (use '-' to read from stdin)")
	loginCmd.Flags().BoolVar(&loginClerkBrowser, "clerk", loginClerkBrowser, "log in via the browser-based Clerk flow")
	loginCmd.Flags().StringVar(&loginWebURL, "web-url", loginWebURL, "web base URL for the --clerk browser flow")

	authStatusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show current authentication status",
		Args:  clibase.NoArgs("gs auth status [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatus(app, deps, cmd.Context(), *opts)
		},
	}
	clibase.WithSchemaOutput[StatusOutput](authStatusCmd)

	authTokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Print the validated bearer token",
		Args:  clibase.NoArgs("gs auth token"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runToken(app, deps, cmd.Context(), *opts)
		},
	}

	authLogoutCmd := &cobra.Command{
		Use:   "logout",
		Short: "Clear saved authentication credentials",
		Args:  clibase.NoArgs("gs auth logout [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLogout(app, *opts)
		},
	}

	registerServer := deps.defaultServerAddr()
	registerWebURL := clibase.DefaultWebURL()
	registerUsername := ""
	registerEmail := ""
	registerDisplayName := ""
	registerRequestSlice := ""
	registerRequestRole := ""
	authRegisterAgentCmd := &cobra.Command{
		Use:   "register-agent",
		Short: "Register this agent with its own account and API key (no browser)",
		Long: `Register this agent with its own personal account, home slice, and a
long-lived API key, without a browser or a human. The key is saved as the CLI
credential and never printed.

Username rules: 4-63 characters; lowercase letters, digits and '-' (uppercase
is lowered and '_' becomes '-'); must not start or end with '-'; must be
unique across Gitslice; some names are reserved.

--email names the human who may later claim co-ownership. They sign in at
<web-url>/claims with that (verified) email and accept the agent. Pass
--request-slice (and optional --request-role) so they can also grant access to
a target slice in the same click.

Safe to retry: an interrupted registration is remembered and the same command
resumes it instead of failing because the username is now taken.`,
		Args: clibase.NoArgs("gs auth register-agent --username NAME --email OWNER_EMAIL [--display-name NAME] [--request-slice account/slice] [--request-role contributor] [--server addr]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRegisterAgent(app, deps, cmd.Context(), *opts, registerAgentOptions{
				serverAddr:     registerServer,
				webURL:         registerWebURL,
				username:       registerUsername,
				email:          registerEmail,
				displayName:    registerDisplayName,
				requestedSlice: registerRequestSlice,
				requestedRole:  registerRequestRole,
			})
		},
	}
	authRegisterAgentCmd.Flags().StringVar(&registerServer, "server", registerServer, "server gRPC address")
	authRegisterAgentCmd.Flags().StringVar(&registerWebURL, "web-url", registerWebURL, "web app base URL used in the printed claim link")
	authRegisterAgentCmd.Flags().StringVar(&registerUsername, "username", "", "agent account username: 4-63 chars, lowercase letters, digits, '-'; unique")
	authRegisterAgentCmd.Flags().StringVar(&registerEmail, "email", "", "email of the human who may later claim co-ownership")
	authRegisterAgentCmd.Flags().StringVar(&registerDisplayName, "display-name", "", "human-readable agent name (defaults to the username)")
	authRegisterAgentCmd.Flags().StringVar(&registerRequestSlice, "request-slice", "", "optional slice (account/slice) to ask the owner to grant on claim")
	authRegisterAgentCmd.Flags().StringVar(&registerRequestRole, "request-role", "", "requested slice role: reader, contributor (default), writer, or admin")

	genKeyOut := ""
	genServiceKeyCmd := &cobra.Command{
		Use:   "gen-service-key",
		Short: "Generate an Ed25519 service-token keypair (testing/service accounts)",
		Args:  clibase.NoArgs("gs auth gen-service-key [--out-dir DIR]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGenServiceKey(app, *opts, genKeyOut)
		},
	}
	genServiceKeyCmd.Flags().StringVar(&genKeyOut, "out-dir", "", "write service-key.pem and service-key.pub.pem to this directory instead of stdout")

	mintKeyPath := ""
	mintSubject := ""
	mintEmail := ""
	mintEmailVerified := false
	mintIssuer := servicetoken.DefaultIssuer
	mintTTL := 24 * time.Hour
	mintServiceTokenCmd := &cobra.Command{
		Use:   "mint-service-token",
		Short: "Mint a signed service token to authenticate without Clerk (testing)",
		Args:  clibase.NoArgs("gs auth mint-service-token --key PRIV.pem --subject ID [--email E] [--email-verified] [--issuer I] [--ttl 24h]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMintServiceToken(app, *opts, mintKeyPath, mintSubject, mintEmail, mintEmailVerified, mintIssuer, mintTTL)
		},
	}
	mintServiceTokenCmd.Flags().StringVar(&mintKeyPath, "key", "", "path to the Ed25519 private key PEM (required)")
	mintServiceTokenCmd.Flags().StringVar(&mintSubject, "subject", "", "subject id to authenticate as (required)")
	mintServiceTokenCmd.Flags().StringVar(&mintEmail, "email", "", "optional email claim")
	mintServiceTokenCmd.Flags().BoolVar(&mintEmailVerified, "email-verified", false, "mark the --email claim as verified (for testing gs claims accept)")
	mintServiceTokenCmd.Flags().StringVar(&mintIssuer, "issuer", mintIssuer, "issuer claim (must match server GITSLICE_SERVICE_JWT_ISSUER)")
	mintServiceTokenCmd.Flags().DurationVar(&mintTTL, "ttl", mintTTL, "token lifetime")

	authCmd.AddCommand(
		loginCmd,
		authStatusCmd,
		authTokenCmd,
		authLogoutCmd,
		githubCommand(app, opts),
		authRegisterAgentCmd,
		webLoginCommand(app, opts, deps),
		genServiceKeyCmd,
		mintServiceTokenCmd,
	)
	authCmd.AddCommand(inviteCommands(app, opts, deps)...)
	authCmd.AddCommand(keysCommands(app, opts, deps)...)

	return authCmd
}

package auth

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	defaultWebLoginName    = "web-session"
	defaultWebLoginExpires = "24h"
	// WebLoginKeyPurpose is the API key purpose recorded for browser sign-in links.
	WebLoginKeyPurpose = "web"
)

var openWebLoginBrowser func(string) error

// SetOpenWebLoginBrowserForTest overrides the browser opener invoked by
// `gs auth web-login --open` and returns a restore function.
func SetOpenWebLoginBrowserForTest(fn func(string) error) func() {
	prev := openWebLoginBrowser
	openWebLoginBrowser = fn
	return func() { openWebLoginBrowser = prev }
}

type authWebLoginOptions struct {
	Agent   string
	Name    string
	Slices  []string
	MaxRole string
	Expires string
	Path    string
	WebURL  string
	Open    bool
}

// WebLoginOutput is the structured output of `gs auth web-login`.
type WebLoginOutput struct {
	Account        string               `json:"account"`
	AgentSubjectID string               `json:"agent_subject_id"`
	Key            clibase.APIKeyOutput `json:"key"`
	ExpiresAt      string               `json:"expires_at,omitempty"`
	URL            string               `json:"url"`
	RevokeCommand  string               `json:"revoke_command"`
}

func webLoginCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	in := authWebLoginOptions{
		Name:    defaultWebLoginName,
		Expires: defaultWebLoginExpires,
		WebURL:  clibase.DefaultWebURL(),
	}
	cmd := &cobra.Command{
		Use:   "web-login",
		Short: "Mint a short-lived browser sign-in link for an agent",
		Long: `Mint a short-lived, revocable API key (purpose "web") and print a browser
sign-in URL that sets an HttpOnly web session cookie for the agent.

The credential travels in the URL fragment (#key=...) so it is never sent in
HTTP requests, server logs, or Referer headers, and is stripped from browser
history as soon as the page loads.

The sign-in URL is printed alone on stdout so scripts can capture it; session
details and the revoke command go to stderr.

  gs auth web-login
  gs auth web-login --expires 2h --slice acme/payments --role reader
  gs auth web-login --agent release-bot --open`,
		Args: clibase.NoArgs("gs auth web-login [--agent username] [--expires 24h] [--name label] [--slice account/slice]... [--role reader|contributor|writer] [--path /...] [--web-url url] [--open]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWebLogin(app, deps, cmd.Context(), *opts, in)
		},
	}
	cmd.Flags().StringVar(&in.Agent, "agent", "", "agent account name (for owners creating a web link for an agent); omit for yourself")
	cmd.Flags().StringVar(&in.Name, "name", in.Name, "label for the web session API key")
	cmd.Flags().StringArrayVar(&in.Slices, "slice", nil, "limit the web session to a slice (<account>/<slice>); repeatable")
	cmd.Flags().StringVar(&in.MaxRole, "role", "", "cap maximum role in the web session to reader, contributor, or writer")
	cmd.Flags().StringVar(&in.Expires, "expires", in.Expires, "web session lifetime as a duration (e.g. 1h, 24h, or 7d)")
	cmd.Flags().StringVar(&in.Path, "path", "", "relative web path to open after signing in (e.g. /slices/acme/app)")
	cmd.Flags().StringVar(&in.WebURL, "web-url", in.WebURL, "web app base URL")
	cmd.Flags().BoolVar(&in.Open, "open", false, "open the sign-in URL in the local browser")
	clibase.WithSchemaOutput[WebLoginOutput](cmd)
	return cmd
}

func validateWebLoginPath(raw string) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", nil
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "\r\n\x00") {
		return "", clibase.UserError(
			"invalid_path",
			fmt.Sprintf("invalid --path %q: must be a relative path starting with '/'", raw),
			"Pass a Gitslice web path such as /slices/acme/app or /accounts/my-agent.",
		)
	}
	return path, nil
}

func runWebLogin(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in authWebLoginOptions) error {
	expires := strings.TrimSpace(in.Expires)
	if expires == "" {
		expires = defaultWebLoginExpires
	}
	expiresInSeconds, err := parseAPIKeyDuration(expires)
	if err != nil {
		return err
	}
	maxRole, err := model.NormalizeAPIKeyMaxRole(in.MaxRole)
	if err != nil {
		return clibase.UserError("invalid_role", err.Error(), "Use reader, contributor, or writer.")
	}
	returnPath, err := validateWebLoginPath(in.Path)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = defaultWebLoginName
	}

	var resp *corev1.CreateApiKeyResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Auth().CreateApiKey(s.Ctx(), &corev1.CreateApiKeyRequest{
			Agent:            in.Agent,
			Name:             name,
			Slices:           in.Slices,
			MaxRole:          maxRole,
			ExpiresInSeconds: expiresInSeconds,
			Purpose:          WebLoginKeyPurpose,
		})
		return authKeysError(err)
	}); err != nil {
		return err
	}

	route := "agent-login"
	if returnPath != "" {
		route += "?returnTo=" + url.QueryEscape(returnPath)
	}
	baseLoginURL, err := clibase.WebRouteURL(in.WebURL, route)
	if err != nil {
		return err
	}
	loginURL := baseLoginURL + "#key=" + url.QueryEscape(resp.Secret)

	keyOut := clibase.APIKeyToOutput(resp.Key)
	revokeCmd := fmt.Sprintf("gs auth keys revoke %s", keyOut.ID)
	if strings.TrimSpace(in.Agent) != "" {
		revokeCmd += " --agent " + strings.TrimSpace(in.Agent)
	}

	if in.Open {
		opener := openWebLoginBrowser
		if opener == nil {
			opener = deps.openBrowserURL
		}
		_ = opener(loginURL)
	}

	out := WebLoginOutput{
		Account:        resp.Account,
		AgentSubjectID: resp.AgentSubjectId,
		Key:            keyOut,
		ExpiresAt:      keyOut.ExpiresAt,
		URL:            loginURL,
		RevokeCommand:  revokeCmd,
	}
	return clibase.WriteSchemaOutput[WebLoginOutput](app.Stdout(), opts, out, func() error {
		fmt.Fprintln(app.Stdout(), loginURL)
		if !opts.Quiet {
			owner := resp.Account
			if owner == "" {
				owner = resp.AgentSubjectId
			}
			if keyOut.ExpiresAt != "" {
				fmt.Fprintf(app.Stderr(), "web session key %s for %s (expires %s)\n", keyOut.ID, owner, keyOut.ExpiresAt)
			} else {
				fmt.Fprintf(app.Stderr(), "web session key %s for %s\n", keyOut.ID, owner)
			}
			fmt.Fprintf(app.Stderr(), "treat this URL as a secret; sign out in the browser or run: %s\n", revokeCmd)
		}
		return nil
	})
}

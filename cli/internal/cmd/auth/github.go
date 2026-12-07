package auth

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type authGitHubOptions struct {
	host       string
	token      string
	tokenStdin bool
	fromGH     bool
	status     bool
	delete     bool
}

type authGitHubOutput struct {
	Host         string `json:"host"`
	Connected    bool   `json:"connected"`
	GitHubUserID int64  `json:"github_user_id,omitempty"`
	GitHubLogin  string `json:"github_login,omitempty"`
	GitHubEmail  string `json:"github_email,omitempty"`
	AuthKind     string `json:"auth_kind,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	Deleted      bool   `json:"deleted,omitempty"`
}

func githubCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var ghOpts authGitHubOptions
	cmd := &cobra.Command{
		Use:   "github [--from-gh | --token TOKEN | --token-stdin | --status | --delete] [--host github.com]",
		Short: "Link or inspect your GitHub identity for per-user pull request attribution",
		Long: "Link a personal GitHub token (encrypted at rest on the server) so slices with\n" +
			"--open-prs open pull requests and push draft branches under your own GitHub account\n" +
			"instead of a shared slice bot token.\n\n" +
			"Examples:\n" +
			"  gs auth github --from-gh              # import token from GitHub CLI (gh auth token)\n" +
			"  gs auth github --token-stdin < tok    # read fine-grained PAT from stdin\n" +
			"  gs auth github --status               # check linked GitHub account\n" +
			"  gs auth github --delete               # disconnect linked GitHub account",
		Args: clibase.NoArgs("gs auth github [--from-gh | --token TOKEN | --token-stdin | --status | --delete] [--host github.com]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGitHub(app, cmd.Context(), *opts, ghOpts)
		},
	}
	cmd.Flags().StringVar(&ghOpts.host, "host", "github.com", "GitHub hostname (github.com or GitHub Enterprise Server host)")
	cmd.Flags().StringVar(&ghOpts.token, "token", "", "GitHub personal access token (use '-' or --token-stdin to read from stdin)")
	cmd.Flags().BoolVar(&ghOpts.tokenStdin, "token-stdin", false, "read GitHub personal access token from stdin")
	cmd.Flags().BoolVar(&ghOpts.fromGH, "from-gh", false, "import the current token from GitHub CLI ('gh auth token')")
	cmd.Flags().BoolVar(&ghOpts.status, "status", false, "show current linked GitHub identity")
	cmd.Flags().BoolVar(&ghOpts.delete, "delete", false, "disconnect your linked GitHub identity for this host")
	return cmd
}

func runGitHub(app clibase.App, ctx context.Context, opts clibase.Options, ghOpts authGitHubOptions) error {
	host := strings.TrimSpace(ghOpts.host)
	if host == "" {
		host = "github.com"
	}
	writeModes := 0
	if ghOpts.fromGH {
		writeModes++
	}
	if ghOpts.tokenStdin || ghOpts.token != "" {
		writeModes++
	}
	if ghOpts.delete {
		writeModes++
	}
	if writeModes > 1 {
		return clibase.UserError("invalid_args", "choose only one of --from-gh, --token/--token-stdin, or --delete", "")
	}
	if ghOpts.status && writeModes > 0 {
		return clibase.UserError("invalid_args", "--status cannot be combined with --from-gh, --token, or --delete", "")
	}

	return app.WithSession(ctx, func(s clibase.Session) error {
		authClient := s.Auth()
		callCtx := s.Ctx()

		// Default to --status when no mutating flag is provided.
		if writeModes == 0 || ghOpts.status {
			res, err := authClient.GetGitHubIdentity(callCtx, &corev1.GetGitHubIdentityRequest{Host: host})
			if err != nil {
				return err
			}
			out := authGitHubOutput{
				Host:         clibase.FirstNonEmpty(res.GetHost(), host),
				Connected:    res.GetConnected(),
				GitHubUserID: res.GetGithubUserId(),
				GitHubLogin:  res.GetGithubLogin(),
				GitHubEmail:  res.GetGithubEmail(),
				AuthKind:     res.GetAuthKind(),
				UpdatedAt:    res.GetUpdatedAt(),
			}
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, out)
			}
			if opts.Quiet {
				return nil
			}
			if !out.Connected {
				fmt.Fprintf(app.Stdout(), "GitHub (%s): not linked\n", out.Host)
				fmt.Fprintln(app.Stdout(), "Run 'gs auth github --from-gh' or 'gs auth github --token-stdin' to connect.")
				return nil
			}
			fmt.Fprintf(app.Stdout(), "GitHub (%s): connected as @%s", out.Host, out.GitHubLogin)
			if out.GitHubEmail != "" {
				fmt.Fprintf(app.Stdout(), " <%s>", out.GitHubEmail)
			}
			fmt.Fprintln(app.Stdout())
			return nil
		}

		if ghOpts.delete {
			if _, err := authClient.DeleteGitHubIdentity(callCtx, &corev1.DeleteGitHubIdentityRequest{Host: host}); err != nil {
				return err
			}
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, authGitHubOutput{Host: host, Connected: false, Deleted: true})
			}
			if !opts.Quiet {
				fmt.Fprintf(app.Stdout(), "disconnected GitHub identity for %s\n", host)
			}
			return nil
		}

		token := strings.TrimSpace(ghOpts.token)
		switch {
		case ghOpts.fromGH:
			var ghErr error
			token, ghErr = readTokenFromGHCLI(ctx, host)
			if ghErr != nil {
				return ghErr
			}
		case ghOpts.tokenStdin || token == "-":
			raw, readErr := io.ReadAll(io.LimitReader(app.Stdin(), 16<<10))
			if readErr != nil {
				return fmt.Errorf("read token from stdin: %w", readErr)
			}
			token = strings.TrimSpace(string(raw))
		}
		if token == "" {
			return clibase.UserError("invalid_args", "GitHub token is empty", "Pass --from-gh or pipe a fine-grained PAT to --token-stdin.")
		}

		saved, err := authClient.SetGitHubIdentity(callCtx, &corev1.SetGitHubIdentityRequest{
			Host:  host,
			Token: token,
		})
		if err != nil {
			return err
		}
		out := authGitHubOutput{
			Host:         saved.GetHost(),
			Connected:    saved.GetConnected(),
			GitHubUserID: saved.GetGithubUserId(),
			GitHubLogin:  saved.GetGithubLogin(),
			GitHubEmail:  saved.GetGithubEmail(),
			AuthKind:     saved.GetAuthKind(),
			UpdatedAt:    saved.GetUpdatedAt(),
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "linked GitHub (%s) as @%s", out.Host, out.GitHubLogin)
		if out.GitHubEmail != "" {
			fmt.Fprintf(app.Stdout(), " <%s>", out.GitHubEmail)
		}
		fmt.Fprintln(app.Stdout())
		return nil
	})
}

func readTokenFromGHCLI(ctx context.Context, host string) (string, error) {
	args := []string{"auth", "token"}
	if host != "" && host != "github.com" {
		args = append(args, "--hostname", host)
	}
	cmd := exec.CommandContext(ctx, "gh", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", clibase.UserError("gh_auth_failed", "could not read token from GitHub CLI: "+msg,
			"Sign in with 'gh auth login', or pass a fine-grained PAT via 'gs auth github --token-stdin'.")
	}
	token := strings.TrimSpace(stdout.String())
	if token == "" {
		return "", clibase.UserError("gh_auth_failed", "gh auth token returned an empty token",
			"Sign in with 'gh auth login', or pass a fine-grained PAT via 'gs auth github --token-stdin'.")
	}
	return token, nil
}

package slice

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const defaultChangesetRefPrefix = "gitslice/cs-"

// newMirrorCommand builds gs slice mirror (design/35_git_mirrors.md).
func newMirrorCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	mirrorCmd := &cobra.Command{
		Use:   "mirror <slice|account/slice>",
		Short: "Show, set or push the slice's Git mirror (a copy on GitHub or elsewhere)",
		Long: "A slice can keep a copy of itself in a Git repository elsewhere, such as GitHub, as a backup\n" +
			"and for people who read code there. The server pushes every landing and every tag within\n" +
			"moments, fast-forward only: it stops with an error if the remote has commits that did not\n" +
			"come from the slice. A slice with one root folder is pushed with that folder as the\n" +
			"repository root.\n\n" +
			"The token is a secret of the slice's account that its folders see, for example:\n" +
			"  gs slice secret set acme/app GITHUB_MIRROR_TOKEN < token.txt\n" +
			"  gs slice mirror set acme/app --url https://github.com/acme/app.git --token-secret GITHUB_MIRROR_TOKEN\n" +
			"For GitHub, use a fine-grained token with Contents read and write on that one repository.\n" +
			"Owners and admins of the slice's account manage mirrors.",
		Args: clibase.ExactArgs(1, "gs slice mirror <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMirrorShow(app, cmd.Context(), *opts, args[0])
		},
	}
	var url, branch, username, tokenSecret, mode, webhookSecret, changesetRefPrefix, prIdentity string
	var pollInterval int32
	var mirrorChangesets, openPRs, requireUserIdentity bool
	setCmd := &cobra.Command{
		Use:   "set <slice|account/slice> --url <https-url> [--mode push|follow] [--token-secret NAME] [--branch main] [--username name] [--webhook-secret NAME] [--poll-interval SECONDS] [--mirror-changesets] [--open-prs] [--pr-identity author|controller|mirror] [--require-user-identity] [--changeset-ref-prefix PREFIX]",
		Short: "Configure a slice's Git mirror (push Gitslice -> Git or follow Git -> Gitslice)",
		Args:  clibase.ExactArgs(1, "gs slice mirror set <slice|account/slice> --url https://github.com/acme/app.git --token-secret GITHUB_MIRROR_TOKEN"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if url == "" {
				return clibase.UserError("invalid_args", "--url is required", "Pass the repository's https URL, such as --url https://github.com/acme/app.git.")
			}
			return runMirrorSet(app, cmd.Context(), *opts, args[0], &corev1.SetSliceGitMirrorRequest{
				Url:                 url,
				Branch:              branch,
				Username:            username,
				TokenSecret:         tokenSecret,
				Mode:                mode,
				WebhookSecret:       webhookSecret,
				PollIntervalSeconds: pollInterval,
				MirrorChangesets:    mirrorChangesets || openPRs,
				ChangesetRefPrefix:  changesetRefPrefix,
				OpenPullRequests:    openPRs,
				PrIdentity:          prIdentity,
				RequireUserIdentity: requireUserIdentity,
			})
		},
	}
	setCmd.Flags().StringVar(&url, "url", "", "the repository's https URL")
	setCmd.Flags().StringVar(&mode, "mode", "", "mirror direction: push (default, Gitslice -> Git) or follow (Git -> Gitslice)")
	setCmd.Flags().StringVar(&tokenSecret, "token-secret", "", "name of the account secret holding the access token (none: sync without credentials)")
	setCmd.Flags().StringVar(&branch, "branch", "", "remote branch to push to or follow (default main)")
	setCmd.Flags().StringVar(&username, "username", "", "user name sent with the token (default x-access-token, for GitHub)")
	setCmd.Flags().StringVar(&webhookSecret, "webhook-secret", "", "name of the account secret holding the GitHub webhook HMAC secret (follow mode)")
	setCmd.Flags().Int32Var(&pollInterval, "poll-interval", 0, "polling interval in seconds in follow mode (default 60)")
	setCmd.Flags().BoolVar(&mirrorChangesets, "mirror-changesets", false, "mirror draft changesets to ephemeral refs on the remote")
	setCmd.Flags().BoolVar(&openPRs, "open-prs", false, "automatically open and update GitHub pull requests for draft changesets and mark them submitted on merge (implies --mirror-changesets)")
	setCmd.Flags().StringVar(&prIdentity, "pr-identity", "", "PR author identity when --open-prs is set: author (default: humans use own linked GitHub token, agents use mirror token and request controller review), controller (claimed agents also use controller token), or mirror (shared token)")
	setCmd.Flags().BoolVar(&requireUserIdentity, "require-user-identity", false, "require authors to link a GitHub identity via 'gs auth github' instead of falling back to the shared mirror token")
	setCmd.Flags().StringVar(&changesetRefPrefix, "changeset-ref-prefix", "", "branch prefix for mirrored draft changesets (default "+defaultChangesetRefPrefix+")")
	pushCmd := &cobra.Command{
		Use:     "push <slice|account/slice>",
		Aliases: []string{"sync"},
		Short:   "Push or sync the slice's mirror now, without waiting for a retry or poll",
		Args:    clibase.ExactArgs(1, "gs slice mirror push <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMirrorPush(app, cmd.Context(), *opts, args[0])
		},
	}
	pauseCmd := &cobra.Command{
		Use:   "pause <slice|account/slice>",
		Short: "Pause automatic syncing and clear mirror alerts without removing configuration",
		Args:  clibase.ExactArgs(1, "gs slice mirror pause <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMirrorPaused(app, cmd.Context(), *opts, args[0], true)
		},
	}
	resumeCmd := &cobra.Command{
		Use:   "resume <slice|account/slice>",
		Short: "Resume a paused mirror and queue an immediate sync",
		Args:  clibase.ExactArgs(1, "gs slice mirror resume <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMirrorPaused(app, cmd.Context(), *opts, args[0], false)
		},
	}
	removeCmd := &cobra.Command{
		Use:     "rm <slice|account/slice>",
		Aliases: []string{"remove", "delete"},
		Short:   "Stop mirroring the slice (the remote keeps what it has)",
		Args:    clibase.ExactArgs(1, "gs slice mirror rm <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMirrorRemove(app, cmd.Context(), *opts, args[0])
		},
	}
	mirrorCmd.AddCommand(setCmd, pushCmd, pauseCmd, resumeCmd, removeCmd)
	return mirrorCmd
}

func noMirrorError(sliceRef string) error {
	return clibase.UserError("mirror_not_found", "slice "+sliceRef+" has no Git mirror", "Set one with gs slice mirror set "+sliceRef+" --url https://github.com/<owner>/<repo>.git --token-secret <NAME>.")
}

func runMirrorShow(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		mirror, err := s.Slice().GetSliceGitMirror(s.Ctx(), &corev1.GetSliceGitMirrorRequest{Slice: ref})
		if grpcstatus.Code(err) == codes.NotFound {
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, map[string]any{"mirror": nil})
			}
			return noMirrorError(sliceRef)
		}
		if err != nil {
			return err
		}
		return writeSliceMirror(app, opts, mirror, "")
	})
}

func runMirrorSet(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string, req *corev1.SetSliceGitMirrorRequest) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		req.Slice = ref
		mirror, err := s.Slice().SetSliceGitMirror(s.Ctx(), req)
		if grpcstatus.Code(err) == codes.FailedPrecondition {
			secretName := req.TokenSecret
			if secretName == "" {
				secretName = req.WebhookSecret
			}
			return clibase.UserError("secret_not_found", grpcstatus.Convert(err).Message(), "Create the secret first, for example: gs slice secret set "+sliceRef+" "+secretName+" < token.txt")
		}
		if err != nil {
			return err
		}
		note := "mirror set; the first push starts in a moment"
		if mirror.GetMode() == "follow" {
			note = "follower mirror set; initial sync starts in a moment"
		}
		return writeSliceMirror(app, opts, mirror, note)
	})
}

func runMirrorPush(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		mirror, err := s.Slice().PushSliceGitMirror(s.Ctx(), &corev1.PushSliceGitMirrorRequest{Slice: ref})
		if grpcstatus.Code(err) == codes.NotFound {
			return noMirrorError(sliceRef)
		}
		if err != nil {
			return err
		}
		note := "push queued; run gs slice mirror " + sliceRef + " to see how it went"
		if mirror.GetMode() == "follow" {
			note = "sync queued; run gs slice mirror " + sliceRef + " to see how it went"
		}
		return writeSliceMirror(app, opts, mirror, note)
	})
}

func runMirrorPaused(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string, paused bool) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		mirror, err := s.Slice().SetSliceGitMirrorPaused(s.Ctx(), &corev1.SetSliceGitMirrorPausedRequest{Slice: ref, Paused: paused})
		if grpcstatus.Code(err) == codes.NotFound {
			return noMirrorError(sliceRef)
		}
		if err != nil {
			return err
		}
		note := "mirror resumed; sync queued"
		if paused {
			note = "mirror paused; automatic syncing and alerts stopped"
		}
		return writeSliceMirror(app, opts, mirror, note)
	})
}

func runMirrorRemove(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		if _, err := s.Slice().DeleteSliceGitMirror(s.Ctx(), &corev1.DeleteSliceGitMirrorRequest{Slice: ref}); err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{"removed": true})
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "stopped mirroring %s; the remote keeps what it has\n", sliceRef)
		}
		return nil
	})
}

type MirrorOutput struct {
	Slice                  string                  `json:"slice"`
	URL                    string                  `json:"url"`
	Branch                 string                  `json:"branch"`
	Username               string                  `json:"username,omitempty"`
	TokenSecret            string                  `json:"token_secret,omitempty"`
	Mode                   string                  `json:"mode,omitempty"`
	WebhookSecret          string                  `json:"webhook_secret,omitempty"`
	WebhookPath            string                  `json:"webhook_path,omitempty"`
	PollIntervalSeconds    int32                   `json:"poll_interval_seconds,omitempty"`
	MirrorChangesets       bool                    `json:"mirror_changesets"`
	ChangesetRefPrefix     string                  `json:"changeset_ref_prefix,omitempty"`
	OpenPullRequests       bool                    `json:"open_pull_requests"`
	PRIdentity             string                  `json:"pr_identity,omitempty"`
	RequireUserIdentity    bool                    `json:"require_user_identity,omitempty"`
	Root                   string                  `json:"root,omitempty"`
	Pending                bool                    `json:"pending"`
	Paused                 bool                    `json:"paused,omitempty"`
	AlertDismissed         bool                    `json:"alert_dismissed,omitempty"`
	LastAttemptAt          string                  `json:"last_attempt_at,omitempty"`
	LastPushedAt           string                  `json:"last_pushed_at,omitempty"`
	LastPushedCommit       string                  `json:"last_pushed_commit,omitempty"`
	LastPushedNativeCommit string                  `json:"last_pushed_native_commit,omitempty"`
	LastError              string                  `json:"last_error,omitempty"`
	NextAttemptAt          string                  `json:"next_attempt_at,omitempty"`
	Failures               int32                   `json:"failures,omitempty"`
	ChangesetMirrors       []MirrorChangesetOutput `json:"changeset_mirrors,omitempty"`
}

type MirrorChangesetOutput struct {
	ChangesetID      string `json:"changeset_id"`
	Action           string `json:"action,omitempty"`
	Ref              string `json:"ref,omitempty"`
	Pending          bool   `json:"pending"`
	LastGitSHA       string `json:"last_git_sha,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	Failures         int32  `json:"failures,omitempty"`
	NextAttemptAt    string `json:"next_attempt_at,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`
	PRNumber         int32  `json:"pr_number,omitempty"`
	PRURL            string `json:"pr_url,omitempty"`
	PRState          string `json:"pr_state,omitempty"`
	PRMergeCommitSHA string `json:"pr_merge_commit_sha,omitempty"`
}

func writeSliceMirror(app clibase.App, opts clibase.Options, m *corev1.SliceGitMirror, note string) error {
	out := MirrorOutput{
		Slice: clibase.SliceRefLabel(m.GetSlice()), URL: m.GetUrl(), Branch: m.GetBranch(), Username: m.GetUsername(),
		TokenSecret: m.GetTokenSecret(), Mode: m.GetMode(), WebhookSecret: m.GetWebhookSecret(),
		WebhookPath: m.GetWebhookPath(), PollIntervalSeconds: m.GetPollIntervalSeconds(),
		MirrorChangesets: m.GetMirrorChangesets(), ChangesetRefPrefix: m.GetChangesetRefPrefix(),
		OpenPullRequests: m.GetOpenPullRequests(), PRIdentity: m.GetPrIdentity(), RequireUserIdentity: m.GetRequireUserIdentity(),
		Root: m.GetRoot(), Pending: m.GetPending(), Paused: m.GetPaused(), AlertDismissed: m.GetAlertDismissed(),
		LastAttemptAt: m.GetLastAttemptAt(), LastPushedAt: m.GetLastPushedAt(), LastPushedCommit: m.GetLastPushedCommit(),
		LastPushedNativeCommit: m.GetLastPushedNativeCommit(), LastError: m.GetLastError(), NextAttemptAt: m.GetNextAttemptAt(),
		Failures: m.GetFailures(),
	}
	for _, task := range m.GetChangesetMirrors() {
		if task == nil {
			continue
		}
		out.ChangesetMirrors = append(out.ChangesetMirrors, MirrorChangesetOutput{
			ChangesetID:      task.GetChangesetId(),
			Action:           task.GetAction(),
			Ref:              task.GetRef(),
			Pending:          task.GetPending(),
			LastGitSHA:       task.GetLastGitSha(),
			LastError:        task.GetLastError(),
			Failures:         task.GetFailures(),
			NextAttemptAt:    task.GetNextAttemptAt(),
			UpdatedAt:        task.GetUpdatedAt(),
			PRNumber:         task.GetPrNumber(),
			PRURL:            task.GetPrUrl(),
			PRState:          task.GetPrState(),
			PRMergeCommitSHA: task.GetPrMergeCommitSha(),
		})
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if note != "" {
		fmt.Fprintln(app.Stdout(), note)
	}
	writeSliceMirrorText(app.Stdout(), out)
	return nil
}

func writeSliceMirrorText(w io.Writer, m MirrorOutput) {
	isFollow := m.Mode == "follow"
	fmt.Fprintf(w, "mirror:  %s (branch %s)\n", m.URL, m.Branch)
	if isFollow {
		fmt.Fprintln(w, "mode:    follow (Git -> Gitslice; direct submit to main disabled)")
	} else if m.Mode != "" {
		fmt.Fprintf(w, "mode:    %s (Gitslice -> Git)\n", m.Mode)
	}
	if m.Root != "" {
		if isFollow {
			fmt.Fprintf(w, "root:    remote root maps to %s\n", m.Root)
		} else {
			fmt.Fprintf(w, "root:    %s becomes the repository root\n", m.Root)
		}
	}
	token := "none (syncs without credentials)"
	if !isFollow {
		token = "none (pushes without credentials)"
	}
	if m.TokenSecret != "" {
		token = "secret " + m.TokenSecret
		if m.Username != "" {
			token += " as " + m.Username
		}
	}
	fmt.Fprintf(w, "token:   %s\n", token)
	if isFollow {
		interval := m.PollIntervalSeconds
		if interval <= 0 {
			interval = 60
		}
		fmt.Fprintf(w, "poll:    every %ds\n", interval)
		if m.WebhookSecret != "" {
			fmt.Fprintf(w, "webhook: %s (secret %s)\n", m.WebhookPath, m.WebhookSecret)
		} else if m.WebhookPath != "" {
			fmt.Fprintf(w, "webhook: %s (set --webhook-secret to enable instant push wakeups)\n", m.WebhookPath)
		}
	}
	if m.MirrorChangesets {
		prefix := m.ChangesetRefPrefix
		if prefix == "" {
			prefix = defaultChangesetRefPrefix
		}
		fmt.Fprintf(w, "drafts:  mirrored (prefix %s)\n", prefix)
	} else if m.ChangesetRefPrefix != "" {
		fmt.Fprintf(w, "drafts:  off (prefix %s)\n", m.ChangesetRefPrefix)
	}
	if m.OpenPullRequests {
		prLine := "auto-opened on GitHub (land through GitHub PRs)"
		if m.PRIdentity != "" {
			prLine += "; identity: " + m.PRIdentity
			if m.RequireUserIdentity {
				prLine += " (required)"
			}
		}
		fmt.Fprintf(w, "prs:     %s\n", prLine)
	}
	switch {
	case m.Paused:
		fmt.Fprintln(w, "status:  paused")
	case m.LastError != "" && m.NextAttemptAt != "":
		fmt.Fprintf(w, "status:  failing (%d in a row); next try %s\n", m.Failures, m.NextAttemptAt)
	case m.Pending:
		if isFollow {
			fmt.Fprintln(w, "status:  sync pending")
		} else {
			fmt.Fprintln(w, "status:  push pending")
		}
	default:
		fmt.Fprintln(w, "status:  up to date")
	}
	if m.LastPushedCommit != "" {
		verb := "pushed"
		if isFollow {
			verb = "synced"
		}
		fmt.Fprintf(w, "%s:  %s at %s\n", verb, shortMirrorCommit(m.LastPushedCommit), m.LastPushedAt)
	}
	if m.LastError != "" {
		fmt.Fprintf(w, "error:   %s\n", m.LastError)
	}
	if len(m.ChangesetMirrors) > 0 {
		fmt.Fprintln(w, "drafts (recent):")
		for _, task := range m.ChangesetMirrors {
			state := "mirrored"
			switch {
			case task.LastError != "":
				state = fmt.Sprintf("failing (%d): %s", task.Failures, task.LastError)
			case task.Pending:
				state = task.Action + " pending"
			case task.Action == "delete":
				state = "deleted"
			}
			sha := ""
			if task.LastGitSHA != "" {
				sha = " " + shortMirrorCommit(task.LastGitSHA)
			}
			pr := ""
			if task.PRNumber > 0 {
				prState := task.PRState
				if prState == "" {
					prState = "open"
				}
				pr = fmt.Sprintf("  PR #%d (%s)", task.PRNumber, prState)
				if task.PRURL != "" {
					pr += " " + task.PRURL
				}
			}
			fmt.Fprintf(w, "  %s  %s%s  (%s)%s\n", task.ChangesetID, task.Ref, sha, state, pr)
		}
	}
}

func shortMirrorCommit(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

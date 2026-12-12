package decision

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// NewCommand builds `gs decision` for creating, listing, resolving, and
// zero-token waiting on Human-in-the-Loop (HITL) decisions.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "decision",
		Short: "Human-in-the-Loop (HITL) decision requests (create, list, view, resolve, wait)",
		RunE:  clibase.RequireSubcommand("decision"),
	}
	cmd.AddCommand(
		newCreateCommand(app, opts),
		newListCommand(app, opts),
		newViewCommand(app, opts),
		newResolveCommand(app, opts),
		newWaitCommand(app, opts),
	)
	return cmd
}

func resolveDecisionScope(app clibase.App, accountFlag, sliceFlag string) (string, *corev1.SliceRef, error) {
	if s := strings.TrimSpace(sliceFlag); s != "" {
		ref, err := clibase.ParseSliceRef(s)
		if err != nil {
			return "", nil, err
		}
		return ref.GetAccount(), ref, nil
	}
	if a := strings.TrimSpace(accountFlag); a != "" {
		return a, nil, nil
	}
	if cfg, err := app.ReadWorkspaceConfig(); err == nil && strings.TrimSpace(cfg.Slice) != "" {
		if ref, perr := clibase.ParseSliceRef(cfg.Slice); perr == nil {
			return ref.GetAccount(), ref, nil
		}
	}
	return "", nil, clibase.UserError(
		"missing_scope",
		"specify --account <account> or --slice <account>/<slice> (or run inside a workspace)",
		"Pass --account <account> or --slice <account>/<slice>.",
	)
}

func newCreateCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var accountFlag, sliceFlag, title, question, issueID, changesetID, runID, risk, cost, commitTo string
	var options, links []string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a Human-in-the-Loop decision request",
		RunE: func(cmd *cobra.Command, _ []string) error {
			account, sliceRef, err := resolveDecisionScope(app, accountFlag, sliceFlag)
			if err != nil {
				return err
			}
			if strings.TrimSpace(title) == "" || strings.TrimSpace(question) == "" {
				return clibase.UserError("invalid_args", "--title and --question are required", "Pass --title and --question.")
			}
			var dec *corev1.Decision
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				dec, err = s.Decision().CreateDecision(s.Ctx(), &corev1.CreateDecisionRequest{
					Account:       account,
					Slice:         sliceRef,
					Title:         strings.TrimSpace(title),
					Question:      strings.TrimSpace(question),
					Options:       options,
					IssueId:       strings.TrimSpace(issueID),
					ChangesetId:   strings.TrimSpace(changesetID),
					RunId:         strings.TrimSpace(runID),
					ContextLinks:  links,
					RiskLevel:     strings.TrimSpace(risk),
					EstimatedCost: strings.TrimSpace(cost),
					CommitToPath:  strings.TrimSpace(commitTo),
				})
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, dec)
			}
			fmt.Fprintf(app.Stdout(), "created decision %s (%s)\noptions: %s\n", dec.GetId(), dec.GetTitle(), strings.Join(dec.GetOptions(), ", "))
			fmt.Fprintf(app.Stdout(), "hint: Run 'gs decision wait %s' to block until resolved.\n", dec.GetId())
			return nil
		},
	}
	cmd.Flags().StringVar(&accountFlag, "account", "", "account slug")
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice; defaults to current workspace)")
	cmd.Flags().StringVar(&title, "title", "", "short decision title")
	cmd.Flags().StringVar(&question, "question", "", "detailed question and context for the human reviewer")
	cmd.Flags().StringArrayVar(&options, "option", nil, "allowed option (repeatable; defaults to approve, reject)")
	cmd.Flags().StringVar(&issueID, "issue", "", "optional related issue ID")
	cmd.Flags().StringVar(&changesetID, "changeset", "", "optional related changeset ID")
	cmd.Flags().StringVar(&runID, "run-id", "", "optional automation run ID")
	cmd.Flags().StringArrayVar(&links, "link", nil, "optional context URL (repeatable)")
	cmd.Flags().StringVar(&risk, "risk", "", "optional risk level (e.g. low, medium, high)")
	cmd.Flags().StringVar(&cost, "cost", "", "optional estimated cost (e.g. $500/mo)")
	cmd.Flags().StringVar(&commitTo, "commit-to", "", "optional canonical repo path to commit the resolved decision record")
	return cmd
}

func newListCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var accountFlag, sliceFlag, statusFlag string
	var limit int32
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List pending or resolved decisions",
		RunE: func(cmd *cobra.Command, _ []string) error {
			account, sliceRef, err := resolveDecisionScope(app, accountFlag, sliceFlag)
			if err != nil {
				return err
			}
			var resp *corev1.ListDecisionsResponse
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				resp, err = s.Decision().ListDecisions(s.Ctx(), &corev1.ListDecisionsRequest{
					Account: account,
					Slice:   sliceRef,
					Status:  strings.TrimSpace(statusFlag),
					Limit:   limit,
				})
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, resp)
			}
			if len(resp.GetDecisions()) == 0 {
				fmt.Fprintln(app.Stdout(), "no decisions")
				return nil
			}
			for _, d := range resp.GetDecisions() {
				extra := ""
				if d.GetChosenOption() != "" {
					extra = " -> " + d.GetChosenOption()
				}
				fmt.Fprintf(app.Stdout(), "%s\t%s\t%s%s\n", d.GetId(), d.GetStatus(), d.GetTitle(), extra)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&accountFlag, "account", "", "account slug")
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice)")
	cmd.Flags().StringVar(&statusFlag, "status", "pending", "status filter: pending, resolved, canceled, or all")
	cmd.Flags().Int32Var(&limit, "limit", 50, "maximum number of decisions to return")
	return cmd
}

func newViewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "view <decision-id>",
		Short: "Inspect a decision request and its resolution",
		Args:  clibase.ExactArgs(1, "gs decision view <decision-id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			var dec *corev1.Decision
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				dec, err = s.Decision().GetDecision(s.Ctx(), &corev1.GetDecisionRequest{Id: strings.TrimSpace(args[0])})
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, dec)
			}
			printDecisionText(app, dec)
			return nil
		},
	}
	return cmd
}

func newResolveCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var option, comment string
	var cancel bool
	cmd := &cobra.Command{
		Use:   "resolve <decision-id>",
		Short: "Resolve or cancel a pending Human-in-the-Loop decision",
		Args:  clibase.ExactArgs(1, "gs decision resolve <decision-id> --option <choice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cancel && strings.TrimSpace(option) == "" {
				return clibase.UserError("invalid_args", "--option is required unless --cancel is set", "Pass --option <choice> or --cancel.")
			}
			var dec *corev1.Decision
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				dec, err = s.Decision().ResolveDecision(s.Ctx(), &corev1.ResolveDecisionRequest{
					Id:           strings.TrimSpace(args[0]),
					ChosenOption: strings.TrimSpace(option),
					Comment:      strings.TrimSpace(comment),
					Cancel:       cancel,
				})
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, dec)
			}
			printDecisionText(app, dec)
			return nil
		},
	}
	cmd.Flags().StringVar(&option, "option", "", "chosen option from the decision's allowed options")
	cmd.Flags().StringVar(&comment, "comment", "", "optional rationale comment")
	cmd.Flags().BoolVar(&cancel, "cancel", false, "cancel/dismiss the decision without picking an option")
	return cmd
}

func newWaitCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wait <decision-id>",
		Short: "Park at zero tokens via WatchEvents until a human resolves the decision",
		Args:  clibase.ExactArgs(1, "gs decision wait <decision-id> [--timeout 1h]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			waitCtx := cmd.Context()
			var cancel context.CancelFunc
			if timeout > 0 {
				waitCtx, cancel = context.WithTimeout(waitCtx, timeout)
				defer cancel()
			}
			var resolved *corev1.Decision
			err := app.WithSession(waitCtx, func(s clibase.Session) error {
				// Immediate check before opening the watch stream.
				dec, err := s.Decision().GetDecision(s.Ctx(), &corev1.GetDecisionRequest{Id: id})
				if err != nil {
					return err
				}
				if dec.GetStatus() != "pending" {
					resolved = dec
					return nil
				}
				// Open WatchEvents stream for instant push wakeups on decision resolution.
				wakeCh := make(chan struct{}, 1)
				streamCtx, stopStream := context.WithCancel(s.Ctx())
				defer stopStream()
				if stream, serr := s.Notification().WatchEvents(streamCtx, &corev1.WatchEventsRequest{
					IncludeInbox: true,
				}); serr == nil {
					go func() {
						for {
							_, rerr := stream.Recv()
							if rerr != nil {
								return
							}
							select {
							case wakeCh <- struct{}{}:
							default:
							}
						}
					}()
				}
				ticker := time.NewTicker(15 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-s.Ctx().Done():
						return s.Ctx().Err()
					case <-wakeCh:
					case <-ticker.C:
					}
					cur, gerr := s.Decision().GetDecision(s.Ctx(), &corev1.GetDecisionRequest{Id: id})
					if gerr != nil {
						return gerr
					}
					if cur.GetStatus() != "pending" {
						resolved = cur
						return nil
					}
				}
			})
			if err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, resolved)
			}
			printDecisionText(app, resolved)
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "optional maximum wait duration (0 = wait indefinitely)")
	return cmd
}

func printDecisionText(app clibase.App, d *corev1.Decision) {
	fmt.Fprintf(app.Stdout(), "%s (%s): %s\n", d.GetId(), d.GetStatus(), d.GetTitle())
	fmt.Fprintf(app.Stdout(), "question: %s\n", d.GetQuestion())
	if len(d.GetOptions()) > 0 {
		fmt.Fprintf(app.Stdout(), "options:  %s\n", strings.Join(d.GetOptions(), ", "))
	}
	if d.GetChosenOption() != "" {
		fmt.Fprintf(app.Stdout(), "chosen:   %s\n", d.GetChosenOption())
	}
	if d.GetResolutionComment() != "" {
		fmt.Fprintf(app.Stdout(), "comment:  %s\n", d.GetResolutionComment())
	}
	if d.GetCommittedCommitId() != "" {
		fmt.Fprintf(app.Stdout(), "commit:   %s (%s)\n", d.GetCommittedCommitId(), d.GetCommitToPath())
	}
}

package changeset

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func newCSReviewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var approve, requestChanges, comment bool
	var message, bodyFile string
	cmd := &cobra.Command{
		Use:   "review [changeset]",
		Short: "Submit a structured review verdict (approve, request changes, or comment)",
		Args:  clibase.MaxArgs(1, "gs cs review [changeset] (--approve | --request-changes | --comment) [-m BODY | --body-file FILE]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			verdictCount := 0
			verdict := ""
			if approve {
				verdictCount++
				verdict = "approved"
			}
			if requestChanges {
				verdictCount++
				verdict = "changes_requested"
			}
			if comment {
				verdictCount++
				verdict = "commented"
			}
			if verdictCount == 0 {
				return clibase.UserError("invalid_args", "a review verdict is required", "Pass --approve, --request-changes, or --comment.")
			}
			if verdictCount > 1 {
				return clibase.UserError("invalid_args", "specify only one of --approve, --request-changes, or --comment", "Choose a single verdict flag.")
			}
			body, err := readTextFlagOrFile(app.Stdin(), message, bodyFile)
			if err != nil {
				return err
			}
			return deps.withChangesetSession(app, cmd.Context(), id, func(s clibase.Session, target Target) error {
				res, err := s.Changeset().SubmitChangesetReview(s.Ctx(), &corev1.SubmitChangesetReviewRequest{
					ChangesetId: target.ChangesetID,
					Verdict:     verdict,
					Body:        body,
				})
				if err != nil {
					return err
				}
				if opts.JSONOutput() {
					return app.WriteJSONOutput(*opts, res)
				}
				if !opts.Quiet {
					fmt.Fprintf(app.Stdout(), "submitted %s review on changeset %s (patchset %s)\n", res.GetVerdict(), target.ChangesetID, res.GetPatchsetId())
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&approve, "approve", false, "approve the current patchset")
	cmd.Flags().BoolVar(&requestChanges, "request-changes", false, "request changes on the current patchset")
	cmd.Flags().BoolVar(&comment, "comment", false, "leave a review summary comment without changing approval state")
	cmd.Flags().StringVarP(&message, "message", "m", "", "review summary message (Markdown)")
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "read review message from file (or - for stdin)")
	return cmd
}

func newCSCommentCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var filePath, side, severity, message, bodyFile, suggestion, reproPatchFile string
	var line, endLine int32
	cmd := &cobra.Command{
		Use:   "comment [changeset]",
		Short: "Create an inline or general review thread (with optional severity and repro patch)",
		Args:  clibase.MaxArgs(1, "gs cs comment [changeset] [-m BODY | --body-file FILE] [--file PATH --line N [--end-line M] [--side new|old]] [--severity p0|p1|p2|p3|nit] [--repro-patch FILE]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			body, err := readTextFlagOrFile(app.Stdin(), message, bodyFile)
			if err != nil {
				return err
			}
			reproPatch := ""
			if strings.TrimSpace(reproPatchFile) != "" {
				raw, err := readFileOrStdin(app.Stdin(), reproPatchFile)
				if err != nil {
					return err
				}
				reproPatch = raw
			}
			if strings.TrimSpace(body) == "" && strings.TrimSpace(suggestion) == "" && strings.TrimSpace(reproPatch) == "" {
				return clibase.UserError("invalid_args", "comment body, --suggestion, or --repro-patch is required", "Pass -m \"...\" or --body-file <path>.")
			}
			if endLine == 0 && line > 0 {
				endLine = line
			}
			return deps.withChangesetSession(app, cmd.Context(), id, func(s clibase.Session, target Target) error {
				res, err := s.Changeset().CreateReviewThread(s.Ctx(), &corev1.CreateReviewThreadRequest{
					ChangesetId: target.ChangesetID,
					Path:        strings.TrimSpace(filePath),
					Side:        strings.TrimSpace(side),
					StartLine:   line,
					EndLine:     endLine,
					Body:        body,
					Suggestion:  suggestion,
					Severity:    strings.ToLower(strings.TrimSpace(severity)),
					ReproPatch:  reproPatch,
				})
				if err != nil {
					return err
				}
				if opts.JSONOutput() {
					return app.WriteJSONOutput(*opts, res)
				}
				if !opts.Quiet {
					sev := ""
					if res.GetSeverity() != "" {
						sev = " [" + strings.ToUpper(res.GetSeverity()) + "]"
					}
					fmt.Fprintf(app.Stdout(), "created review thread %s%s on changeset %s\n", res.GetId(), sev, target.ChangesetID)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "comment body (Markdown)")
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "read comment body from file (or - for stdin)")
	cmd.Flags().StringVar(&filePath, "file", "", "file path for an inline comment")
	cmd.Flags().Int32Var(&line, "line", 0, "1-based start line for an inline comment")
	cmd.Flags().Int32Var(&endLine, "end-line", 0, "1-based end line (defaults to --line)")
	cmd.Flags().StringVar(&side, "side", "new", "diff side for inline comment: new or old")
	cmd.Flags().StringVar(&severity, "severity", "", "optional finding severity: p0, p1, p2, p3, or nit")
	cmd.Flags().StringVar(&suggestion, "suggestion", "", "optional suggested code replacement")
	cmd.Flags().StringVar(&reproPatchFile, "repro-patch", "", "optional unified diff file reproducing the finding (or - for stdin)")
	return cmd
}

func newCSThreadCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var statusVal, patchsetID, reply string
	cmd := &cobra.Command{
		Use:   "thread [changeset] <thread-id>",
		Short: "Update a review thread status (open, addressed, resolved) or reply to it",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			csID, threadID := "", ""
			if len(args) == 1 {
				threadID = strings.TrimSpace(args[0])
			} else {
				csID = strings.TrimSpace(args[0])
				threadID = strings.TrimSpace(args[1])
			}
			if threadID == "" {
				return clibase.UserError("invalid_args", "thread id is required", "Usage: gs cs thread [changeset] <thread-id> [--status open|addressed|resolved] [--patchset ID] [--reply TEXT]")
			}
			if strings.TrimSpace(statusVal) == "" && strings.TrimSpace(reply) == "" {
				return clibase.UserError("invalid_args", "pass --status and/or --reply", "Usage: gs cs thread [changeset] <thread-id> --status addressed|resolved|open [--patchset ID] [--reply TEXT]")
			}
			return deps.withChangesetSession(app, cmd.Context(), csID, func(s clibase.Session, target Target) error {
				var updated *corev1.ReviewThread
				var replyComment *corev1.ReviewComment
				if strings.TrimSpace(reply) != "" {
					var err error
					replyComment, err = s.Changeset().ReplyReviewThread(s.Ctx(), &corev1.ReplyReviewThreadRequest{
						ChangesetId: target.ChangesetID,
						ThreadId:    threadID,
						Body:        reply,
					})
					if err != nil {
						return err
					}
				}
				if strings.TrimSpace(statusVal) != "" {
					var err error
					updated, err = s.Changeset().SetReviewThreadStatus(s.Ctx(), &corev1.SetReviewThreadStatusRequest{
						ChangesetId:           target.ChangesetID,
						ThreadId:              threadID,
						Status:                strings.ToLower(strings.TrimSpace(statusVal)),
						AddressedInPatchsetId: strings.TrimSpace(patchsetID),
					})
					if err != nil {
						return err
					}
				}
				if opts.JSONOutput() {
					return app.WriteJSONOutput(*opts, map[string]any{
						"thread":  updated,
						"comment": replyComment,
					})
				}
				if !opts.Quiet {
					if updated != nil {
						fmt.Fprintf(app.Stdout(), "thread %s status -> %s\n", updated.GetId(), updated.GetStatus())
					} else if replyComment != nil {
						fmt.Fprintf(app.Stdout(), "replied to thread %s (%s)\n", threadID, replyComment.GetId())
					}
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&statusVal, "status", "", "new thread status: open, addressed, or resolved")
	cmd.Flags().StringVar(&patchsetID, "patchset", "", "patchset ID where the finding was addressed (for --status addressed)")
	cmd.Flags().StringVar(&reply, "reply", "", "optional reply comment to post on the thread")
	return cmd
}

func newCSReviewContextCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var fromPatchset string
	cmd := &cobra.Command{
		Use:     "review-context [changeset]",
		Aliases: []string{"rctx"},
		Short:   "Fetch compact structured review context (threads, verdicts, loop state, interdiff range)",
		Args:    clibase.MaxArgs(1, "gs cs review-context [changeset] [--from PATCHSET]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return deps.withChangesetSession(app, cmd.Context(), id, func(s clibase.Session, target Target) error {
				res, err := s.Changeset().GetChangesetReviewContext(s.Ctx(), &corev1.GetChangesetReviewContextRequest{
					ChangesetId:    target.ChangesetID,
					FromPatchsetId: strings.TrimSpace(fromPatchset),
				})
				if err != nil {
					return err
				}
				if opts.JSONOutput() {
					return app.WriteJSONOutput(*opts, res)
				}
				if opts.Quiet {
					return nil
				}
				fmt.Fprintf(app.Stdout(), "Changeset: %s (patchset %s", res.GetChangesetId(), res.GetToPatchsetId())
				if res.GetFromPatchsetId() != "" {
					fmt.Fprintf(app.Stdout(), ", since %s", res.GetFromPatchsetId())
				}
				fmt.Fprintln(app.Stdout(), ")")
				if res.GetWaitingOn() != "" {
					fmt.Fprintf(app.Stdout(), "Waiting on: %s\n", res.GetWaitingOn())
				}
				if loop := res.GetReviewLoop(); loop != nil {
					fmt.Fprintf(app.Stdout(), "Review loop: %s (round %d/%d, gate=%s)\n", loop.GetStatus(), loop.GetRound(), loop.GetMaxRounds(), loop.GetSeverityGate())
				}
				fmt.Fprintf(app.Stdout(), "Open threads: %d | Addressed: %d | Resolved: %d\n",
					len(res.GetOpenThreads()), len(res.GetAddressedThreads()), len(res.GetResolvedThreadSummaries()))
				for _, th := range res.GetOpenThreads() {
					sev := strings.ToUpper(th.GetSeverity())
					if sev == "" {
						sev = "NOTE"
					}
					loc := th.GetPath()
					if loc != "" && th.GetStartLine() > 0 {
						loc = fmt.Sprintf("%s:%d", loc, th.GetStartLine())
					}
					if loc == "" {
						loc = "(general)"
					}
					summary := ""
					if len(th.GetComments()) > 0 {
						summary = strings.SplitN(strings.TrimSpace(th.GetComments()[0].GetBody()), "\n", 2)[0]
					}
					fmt.Fprintf(app.Stdout(), "  [%s] %s %s — %s\n", sev, th.GetId(), loc, summary)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&fromPatchset, "from", "", "interdiff baseline patchset ID")
	return cmd
}

func newCSApplyReproCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "apply-repro [changeset] <thread-id>",
		Short: "Apply a reviewer's repro patch from a review thread to the current workspace",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			csID, threadID := "", ""
			if len(args) == 1 {
				threadID = strings.TrimSpace(args[0])
			} else {
				csID = strings.TrimSpace(args[0])
				threadID = strings.TrimSpace(args[1])
			}
			if threadID == "" {
				return clibase.UserError("invalid_args", "thread id is required", "Usage: gs cs apply-repro [changeset] <thread-id> [--dry-run]")
			}
			return deps.withChangesetSession(app, cmd.Context(), csID, func(s clibase.Session, target Target) error {
				resp, err := s.Changeset().ListReviewThreads(s.Ctx(), &corev1.ListReviewThreadsRequest{
					ChangesetId: target.ChangesetID,
				})
				if err != nil {
					return err
				}
				var patchText string
				found := false
				for _, th := range resp.GetThreads() {
					if th.GetId() == threadID {
						found = true
						patchText = th.GetReproPatch()
						break
					}
				}
				if !found {
					return clibase.UserError("thread_not_found", fmt.Sprintf("review thread %s not found on changeset %s", threadID, target.ChangesetID), "Inspect threads with gs cs review-context.")
				}
				if strings.TrimSpace(patchText) == "" {
					return clibase.UserError("no_repro_patch", fmt.Sprintf("review thread %s has no attached repro patch", threadID), "Only threads created with --repro-patch can be applied.")
				}
				if dryRun {
					if opts.JSONOutput() {
						return app.WriteJSONOutput(*opts, map[string]any{"thread_id": threadID, "dry_run": true, "repro_patch": patchText})
					}
					fmt.Fprint(app.Stdout(), patchText)
					return nil
				}
				if err := applyUnifiedPatchInDir(cmd.Context(), app.Cwd(), patchText); err != nil {
					return err
				}
				if opts.JSONOutput() {
					return app.WriteJSONOutput(*opts, map[string]any{"thread_id": threadID, "applied": true})
				}
				if !opts.Quiet {
					fmt.Fprintf(app.Stdout(), "applied repro patch from thread %s\n", threadID)
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the repro patch without modifying the workspace")
	return cmd
}

func newCSLoopCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	loopCmd := &cobra.Command{
		Use:   "loop",
		Short: "Control autonomous multi-agent review loops on a changeset",
		RunE:  clibase.RequireSubcommand("cs loop"),
	}
	clibase.MarkSchemaGroup(loopCmd)

	var maxRounds int32
	var severityGate, authorWF string
	var reviewerWFs []string
	startCmd := &cobra.Command{
		Use:   "start [changeset]",
		Short: "Start an autonomous review loop on a draft changeset",
		Args:  clibase.MaxArgs(1, "gs cs loop start [changeset] [--max-rounds 5] [--severity-gate p1]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return deps.withChangesetSession(app, cmd.Context(), id, func(s clibase.Session, target Target) error {
				res, err := s.Changeset().StartReviewLoop(s.Ctx(), &corev1.StartReviewLoopRequest{
					ChangesetId:         target.ChangesetID,
					MaxRounds:           maxRounds,
					SeverityGate:        severityGate,
					AuthorWorkflowId:    strings.TrimSpace(authorWF),
					ReviewerWorkflowIds: reviewerWFs,
				})
				if err != nil {
					return err
				}
				return printReviewLoopResult(app, *opts, res)
			})
		},
	}
	startCmd.Flags().Int32Var(&maxRounds, "max-rounds", 5, "maximum review rounds before escalating to humans")
	startCmd.Flags().StringVar(&severityGate, "severity-gate", "p1", "severity threshold for convergence: p0, p1, p2, or all")
	startCmd.Flags().StringVar(&authorWF, "author-workflow", "", "optional author/fixer workflow ID")
	startCmd.Flags().StringArrayVar(&reviewerWFs, "reviewer-workflow", nil, "optional reviewer workflow ID(s) (repeatable)")

	statusCmd := &cobra.Command{
		Use:   "status [changeset]",
		Short: "Show current review loop state",
		Args:  clibase.MaxArgs(1, "gs cs loop status [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return deps.withChangesetSession(app, cmd.Context(), id, func(s clibase.Session, target Target) error {
				res, err := s.Changeset().GetReviewLoop(s.Ctx(), &corev1.GetReviewLoopRequest{
					ChangesetId: target.ChangesetID,
				})
				if err != nil {
					return err
				}
				return printReviewLoopResult(app, *opts, res)
			})
		},
	}

	var pauseReason string
	pauseCmd := &cobra.Command{
		Use:   "pause [changeset]",
		Short: "Pause an active review loop so humans can take over",
		Args:  clibase.MaxArgs(1, "gs cs loop pause [changeset] [--reason TEXT]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return deps.withChangesetSession(app, cmd.Context(), id, func(s clibase.Session, target Target) error {
				res, err := s.Changeset().PauseReviewLoop(s.Ctx(), &corev1.PauseReviewLoopRequest{
					ChangesetId: target.ChangesetID,
					Reason:      strings.TrimSpace(pauseReason),
				})
				if err != nil {
					return err
				}
				return printReviewLoopResult(app, *opts, res)
			})
		},
	}
	pauseCmd.Flags().StringVar(&pauseReason, "reason", "", "optional reason for pausing the loop")

	var addRounds int32
	resumeCmd := &cobra.Command{
		Use:   "resume [changeset]",
		Short: "Resume a paused or escalated review loop (optionally granting extra rounds)",
		Args:  clibase.MaxArgs(1, "gs cs loop resume [changeset] [--add-rounds 3]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return deps.withChangesetSession(app, cmd.Context(), id, func(s clibase.Session, target Target) error {
				res, err := s.Changeset().ResumeReviewLoop(s.Ctx(), &corev1.ResumeReviewLoopRequest{
					ChangesetId: target.ChangesetID,
					AddRounds:   addRounds,
				})
				if err != nil {
					return err
				}
				return printReviewLoopResult(app, *opts, res)
			})
		},
	}
	resumeCmd.Flags().Int32Var(&addRounds, "add-rounds", 0, "additional rounds to add to max_rounds")

	loopCmd.AddCommand(startCmd, statusCmd, pauseCmd, resumeCmd)
	return loopCmd
}

func printReviewLoopResult(app clibase.App, opts clibase.Options, loop *corev1.ChangesetReviewLoop) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, loop)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "review loop %s: %s (round %d/%d, gate=%s",
		loop.GetChangesetId(), loop.GetStatus(), loop.GetRound(), loop.GetMaxRounds(), loop.GetSeverityGate())
	if loop.GetWaitingOn() != "" {
		fmt.Fprintf(app.Stdout(), ", waiting_on=%s", loop.GetWaitingOn())
	}
	if loop.GetEscalationReason() != "" {
		fmt.Fprintf(app.Stdout(), ", reason=%s", loop.GetEscalationReason())
	}
	fmt.Fprintln(app.Stdout(), ")")
	return nil
}

func readTextFlagOrFile(stdin io.Reader, inline, filePath string) (string, error) {
	if strings.TrimSpace(inline) != "" && strings.TrimSpace(filePath) != "" {
		return "", clibase.UserError("invalid_args", "cannot pass both -m/--message and --body-file", "Use only one of -m or --body-file.")
	}
	if strings.TrimSpace(filePath) != "" {
		return readFileOrStdin(stdin, filePath)
	}
	return inline, nil
}

func readFileOrStdin(stdin io.Reader, path string) (string, error) {
	p := strings.TrimSpace(path)
	if p == "-" {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func applyUnifiedPatchInDir(ctx context.Context, dir, patchText string) error {
	if gitPath, err := exec.LookPath("git"); err == nil {
		cmd := exec.CommandContext(ctx, gitPath, "apply", "--whitespace=nowarn", "-")
		if strings.TrimSpace(dir) != "" {
			cmd.Dir = dir
		}
		cmd.Stdin = strings.NewReader(patchText)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil {
			return nil
		} else if patchPath, perr := exec.LookPath("patch"); perr == nil {
			pcmd := exec.CommandContext(ctx, patchPath, "-p1")
			if strings.TrimSpace(dir) != "" {
				pcmd.Dir = dir
			}
			pcmd.Stdin = strings.NewReader(patchText)
			var pstderr bytes.Buffer
			pcmd.Stderr = &pstderr
			if perr2 := pcmd.Run(); perr2 == nil {
				return nil
			}
			return fmt.Errorf("failed to apply repro patch (git apply: %s; patch: %s)", strings.TrimSpace(stderr.String()), strings.TrimSpace(pstderr.String()))
		} else {
			return fmt.Errorf("failed to apply repro patch: %s", strings.TrimSpace(stderr.String()))
		}
	}
	patchPath, err := exec.LookPath("patch")
	if err != nil {
		return clibase.UserError("patch_tool_missing", "neither git nor patch is installed on PATH", "Install git or patch, or run with --dry-run to view the repro patch.")
	}
	pcmd := exec.CommandContext(ctx, patchPath, "-p1")
	if strings.TrimSpace(dir) != "" {
		pcmd.Dir = dir
	}
	pcmd.Stdin = strings.NewReader(patchText)
	var stderr bytes.Buffer
	pcmd.Stderr = &stderr
	if err := pcmd.Run(); err != nil {
		return fmt.Errorf("patch -p1 failed: %s", strings.TrimSpace(stderr.String()))
	}
	return nil
}

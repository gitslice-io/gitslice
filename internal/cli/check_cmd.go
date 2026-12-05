package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/internal/mcpserver"
	"gitslice.io/gitslice/internal/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// checkCommand builds gs check: list a changeset's check runs, print a run's
// log, rerun one, or allow secrets on a contributor's patchset. A check is
// named by its run id (run_...), or by its name (full, such as gitslice/e2e,
// or the part after the last /) on the workspace's changeset or the one given
// with --changeset.
func (r Runner) checkCommand(opts *commandOptions) *cobra.Command {
	checkCmd := &cobra.Command{
		Use:   "check",
		Short: "List a changeset's check runs, print a check's log, rerun a check, allow secrets",
		RunE:  requireSubcommand("check"),
	}
	markSchemaGroup(checkCmd)
	listChangeset := ""
	listCmd := &cobra.Command{
		Use:     "list [changeset]",
		Aliases: []string{"ls", "status"},
		Short:   "List the latest run of each check on a changeset's current patchset",
		Args:    maxArgs(1, "gs check list [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs := strings.TrimSpace(listChangeset)
			if len(args) > 0 {
				if cs != "" {
					return userError("invalid_args", "changeset was provided twice", "Pass either gs check list <changeset> or gs check list --changeset <changeset>.")
				}
				cs = args[0]
			}
			return r.runCheckList(cmd.Context(), *opts, cs)
		},
	}
	listCmd.Flags().StringVar(&listChangeset, "changeset", "", "changeset whose checks to list (default: the workspace's)")
	logsChangeset := ""
	logsFollow := false
	logsTail := 0
	logsGrep := ""
	logsContext := 0
	logsCmd := &cobra.Command{
		Use:   "logs [changeset] <check|run-id>",
		Short: "Print a check run's log (--follow streams it until the run ends)",
		Args:  rangeArgs(1, 2, "gs check logs [changeset] <check|run-id> [--changeset c] [--follow] [--tail n] [--grep pattern] [--context n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, target, err := resolveCheckCommandArgs(logsChangeset, args, "gs check logs [changeset] <check|run-id>")
			if err != nil {
				return err
			}
			return r.runCheckLogs(cmd.Context(), *opts, cs, target, logsFollow, logsTail, logsGrep, logsContext)
		},
	}
	logsCmd.Flags().StringVar(&logsChangeset, "changeset", "", "changeset whose check to read (default: the workspace's)")
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "keep streaming until the run ends")
	logsCmd.Flags().IntVar(&logsTail, "tail", 0, "print only the last n lines")
	logsCmd.Flags().StringVar(&logsGrep, "grep", "", "print only lines matching this regular expression")
	logsCmd.Flags().IntVar(&logsContext, "context", 0, "with --grep, include n lines of surrounding context")
	rerunChangeset := ""
	rerunFailed := false
	rerunCmd := &cobra.Command{
		Use:   "rerun [changeset] [check|run-id]",
		Short: "Run a check (or all --failed checks) again on the changeset's current patchset",
		Args:  rangeArgs(0, 2, "gs check rerun [changeset] <check|run-id> [--changeset c] | gs check rerun [changeset] --failed"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rerunFailed {
				cs := strings.TrimSpace(rerunChangeset)
				if len(args) > 1 {
					return userError("invalid_args", "cannot pass a specific check name together with --failed", "Usage: gs check rerun [changeset] --failed")
				}
				if len(args) == 1 {
					if cs != "" {
						return userError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs check rerun [changeset] --failed")
					}
					cs = strings.TrimSpace(args[0])
				}
				return r.runCheckRerunFailed(cmd.Context(), *opts, cs)
			}
			cs, target, err := resolveCheckCommandArgs(rerunChangeset, args, "gs check rerun [changeset] <check|run-id>")
			if err != nil {
				return err
			}
			return r.runCheckRerun(cmd.Context(), *opts, cs, target)
		},
	}
	rerunCmd.Flags().StringVar(&rerunChangeset, "changeset", "", "changeset whose check to rerun (default: the workspace's)")
	rerunCmd.Flags().BoolVar(&rerunFailed, "failed", false, "rerun all failed, errored, or canceled checks on the changeset's current patchset")
	allowPatchset := ""
	allowCmd := &cobra.Command{
		Use:   "allow [changeset]",
		Short: "Allow a contributor patchset's CI checks to run with secrets and rerun them",
		Args:  maxArgs(1, "gs check allow [changeset] [--patchset id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			requested := ""
			if len(args) > 0 {
				requested = args[0]
			}
			return r.runCheckAllow(cmd.Context(), *opts, requested, allowPatchset)
		},
	}
	allowCmd.Flags().StringVar(&allowPatchset, "patchset", "", "patchset id to allow secrets on (default: current patchset)")
	withSchemaOutput[allowPatchsetSecretsOutput](allowCmd)
	checkCmd.AddCommand(listCmd, logsCmd, rerunCmd, allowCmd)
	return checkCmd
}

func resolveCheckCommandArgs(flagChangeset string, args []string, usage string) (changeset, target string, err error) {
	flagChangeset = strings.TrimSpace(flagChangeset)
	switch len(args) {
	case 1:
		return flagChangeset, args[0], nil
	case 2:
		if flagChangeset != "" {
			return "", "", userError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: "+usage)
		}
		return strings.TrimSpace(args[0]), args[1], nil
	default:
		return "", "", userError("invalid_args", fmt.Sprintf("expected 1 to 2 argument(s), got %d", len(args)), "Usage: "+usage)
	}
}

type allowPatchsetSecretsOutput struct {
	Changeset   string           `json:"changeset"`
	ChangesetID string           `json:"changeset_id"`
	PatchsetID  string           `json:"patchset_id"`
	AllowedBy   string           `json:"allowed_by"`
	AllowedAt   string           `json:"allowed_at,omitempty"`
	RerunChecks []checkRunOutput `json:"rerun_checks,omitempty"`
}

type checkRunOutput struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	RunID      string `json:"run_id"`
	Attempt    int32  `json:"attempt"`
	Summary    string `json:"summary,omitempty"`
	Daemon     string `json:"daemon,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

// latestCheckRuns is the latest attempt of each check on the changeset's
// current patchset, by name.
func (r Runner) latestCheckRuns(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, requested string) (*corev1.Changeset, []*corev1.CheckRun, error) {
	return newSession(r, cfg, conn, authContext(ctx, cfg)).latestCheckRuns(requested)
}

func (s *Session) latestCheckRuns(requested string) (*corev1.Changeset, []*corev1.CheckRun, error) {
	target, err := s.ResolveChangesetTarget(requested)
	if err != nil {
		return nil, nil, err
	}
	cs, err := s.GetChangeset(target.ChangesetID)
	if err != nil {
		return nil, nil, err
	}
	patchsetID := cs.GetCurrentPatchsetId()
	res, err := s.Check().ListCheckRuns(s.Ctx(), &corev1.ListCheckRunsRequest{ChangesetId: cs.GetId(), PatchsetId: patchsetID})
	if err != nil {
		return nil, nil, err
	}
	return cs, mcpserver.LatestPatchsetCheckRuns(res.GetRuns(), patchsetID), nil
}

func (r Runner) runCheckList(ctx context.Context, opts commandOptions, requested string) error {
	return r.withSession(ctx, func(s *Session) error {
		cs, runs, err := s.latestCheckRuns(requested)
		if err != nil {
			return err
		}
		out := make([]checkRunOutput, 0, len(runs))
		for _, run := range runs {
			out = append(out, checkRunOutput{Name: run.GetCheckName(), Status: run.GetStatus(), RunID: run.GetId(), Attempt: run.GetAttempt(), Summary: run.GetSummary(), Daemon: run.GetDaemonName(), DurationMs: run.GetDurationMs()})
		}
		if opts.JSONOutput() {
			return r.writeJSONOutput(opts, map[string]any{"changeset": firstNonEmpty(displayChangesetID(cs), cs.GetId()), "checks": out})
		}
		if opts.Quiet {
			return nil
		}
		if len(out) == 0 {
			fmt.Fprintf(r.Stdout, "no check runs on %s's current patchset\n", firstNonEmpty(displayChangesetID(cs), cs.GetId()))
			return nil
		}
		for _, c := range out {
			line := fmt.Sprintf("%-10s %-24s %s", c.Status, c.Name, c.RunID)
			if c.Summary != "" && c.Status != "passed" {
				line += "  " + c.Summary
			}
			fmt.Fprintln(r.Stdout, line)
		}
		return nil
	})
}

// resolveCheckRun finds the run a gs check argument names.
func (r Runner) resolveCheckRun(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changeset, target string) (*corev1.CheckRun, error) {
	return newSession(r, cfg, conn, authContext(ctx, cfg)).resolveCheckRun(changeset, target)
}

func (s *Session) resolveCheckRun(changeset, target string) (*corev1.CheckRun, error) {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(target, "run_") {
		return s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: target})
	}
	_, runs, err := s.latestCheckRuns(changeset)
	if err != nil {
		return nil, err
	}
	var matches []*corev1.CheckRun
	for _, run := range runs {
		name := run.GetCheckName()
		if name == target || name[strings.LastIndex(name, "/")+1:] == target {
			matches = append(matches, run)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		names := make([]string, 0, len(runs))
		for _, run := range runs {
			names = append(names, run.GetCheckName())
		}
		return nil, userError("check_not_found", "no check "+target+" on the changeset's current patchset", "Checks there: "+firstNonEmpty(strings.Join(names, ", "), "none")+". gs check list shows them.")
	default:
		return nil, userError("ambiguous_check", "more than one check is called "+target, "Use the full name or the run id from gs check list.")
	}
}

func (r Runner) runCheckLogs(ctx context.Context, opts commandOptions, changeset, target string, follow bool, tail int, grepPattern string, grepContext int) error {
	var re *regexp.Regexp
	if strings.TrimSpace(grepPattern) != "" {
		var err error
		re, err = regexp.Compile(grepPattern)
		if err != nil {
			return userError("invalid_args", fmt.Sprintf("invalid --grep regular expression %q: %v", grepPattern, err), "Pass a valid Go regular expression to --grep.")
		}
		if grepContext < 0 {
			return userError("invalid_args", "--context must be zero or greater", "Pass a non-negative integer to --context.")
		}
	}
	return r.withSession(ctx, func(s *Session) error {
		run, err := s.resolveCheckRun(changeset, target)
		if err != nil {
			return err
		}
		if re != nil || tail > 0 {
			text, err := r.checkRunLog(ctx, s.Conn(), s.Config(), run, follow)
			if err != nil {
				return err
			}
			if re != nil {
				text = grepLines(text, re, grepContext)
			}
			if tail > 0 {
				text = tailLines(text, tail)
			}
			_, err = io.WriteString(r.Stdout, text)
			return err
		}
		return r.streamCheckRunLog(ctx, s.Conn(), s.Config(), run, follow, r.Stdout)
	})
}

// checkRunLog reads a run's whole log (until it ends when follow is set).
func (r Runner) checkRunLog(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, run *corev1.CheckRun, follow bool) (string, error) {
	var b strings.Builder
	err := r.streamCheckRunLog(ctx, conn, cfg, run, follow, &b)
	return b.String(), err
}

// streamCheckRunLog writes a run's log to w. The server follows a run that
// has not ended; without follow, reading stops once the stored log has been
// sent (nothing new for a second).
func (r Runner) streamCheckRunLog(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, run *corev1.CheckRun, follow bool, w io.Writer) error {
	streamCtx, cancel := context.WithCancel(authContext(ctx, cfg))
	defer cancel()
	stream, err := corev1.NewCheckServiceClient(conn).StreamCheckRun(streamCtx, &corev1.StreamCheckRunRequest{RunId: run.GetId()})
	if err != nil {
		return err
	}
	terminal := model.IsTerminalCheckRunStatus(run.GetStatus())
	type recvResult struct {
		log *corev1.CheckRunLog
		err error
	}
	results := make(chan recvResult, 1)
	go func() {
		for {
			log, err := stream.Recv()
			results <- recvResult{log, err}
			if err != nil {
				return
			}
		}
	}()
	for {
		var res recvResult
		if follow || terminal {
			res = <-results
		} else {
			select {
			case res = <-results:
			case <-time.After(time.Second):
				return nil
			}
		}
		if errors.Is(res.err, io.EOF) {
			return nil
		}
		if res.err != nil {
			return res.err
		}
		if _, err := io.WriteString(w, res.log.GetChunk()); err != nil {
			return err
		}
	}
}

func tailLines(text string, n int) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n") + "\n"
}

func grepLines(text string, re *regexp.Regexp, contextLines int) string {
	text = strings.TrimRight(text, "\n")
	if text == "" || re == nil {
		return ""
	}
	lines := strings.Split(text, "\n")
	keep := make([]bool, len(lines))
	matched := false
	for i, line := range lines {
		if !re.MatchString(line) {
			continue
		}
		matched = true
		lo := max(0, i-contextLines)
		hi := min(len(lines)-1, i+contextLines)
		for j := lo; j <= hi; j++ {
			keep[j] = true
		}
	}
	if !matched {
		return ""
	}
	var out []string
	prev := -1
	for i, ok := range keep {
		if !ok {
			continue
		}
		if prev >= 0 && i > prev+1 && contextLines > 0 {
			out = append(out, "--")
		}
		out = append(out, lines[i])
		prev = i
	}
	return strings.Join(out, "\n") + "\n"
}

func isCheckFailureMarkerLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	for _, marker := range []string{
		"--- FAIL:",
		"FAIL:",
		"panic:",
		"fatal error:",
		"AssertionError",
	} {
		if strings.HasPrefix(trimmed, marker) || strings.Contains(trimmed, "--- FAIL:") {
			return true
		}
	}
	return false
}

// extractFailureExcerpts pulls failure blocks (such as Go `--- FAIL:` or
// `panic:` stanzas with following context) when they appeared earlier in a
// noisy log and are absent from the final tailLinesCount lines.
func extractFailureExcerpts(text string, tailLinesCount, maxExcerptLines int) string {
	text = strings.TrimRight(text, "\n")
	if text == "" || maxExcerptLines <= 0 {
		return ""
	}
	lines := strings.Split(text, "\n")
	tailStart := max(0, len(lines)-tailLinesCount)
	for i := tailStart; i < len(lines); i++ {
		if isCheckFailureMarkerLine(lines[i]) {
			// The tail already shows a failure marker.
			return ""
		}
	}
	var out []string
	const afterContext = 8
	for i := 0; i < tailStart && len(out) < maxExcerptLines; i++ {
		if !isCheckFailureMarkerLine(lines[i]) {
			continue
		}
		if len(out) > 0 {
			out = append(out, "--")
		}
		end := min(tailStart, i+1+afterContext)
		for j := i; j < end && len(out) < maxExcerptLines; j++ {
			// Stop before another unrelated timestamped INFO log line once we've
			// captured the marker line itself.
			if j > i && strings.Contains(lines[j], " INFO ") && !isCheckFailureMarkerLine(lines[j]) {
				break
			}
			out = append(out, lines[j])
		}
		i = end - 1
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

func (r Runner) runCheckRerun(ctx context.Context, opts commandOptions, changeset, target string) error {
	return r.withSession(ctx, func(s *Session) error {
		run, err := s.resolveCheckRun(changeset, target)
		if err != nil {
			return err
		}
		next, err := s.Check().RerunCheck(s.Ctx(), &corev1.RerunCheckRequest{RunId: run.GetId()})
		if err != nil {
			return err
		}
		out := checkRunOutput{Name: next.GetCheckName(), Status: next.GetStatus(), RunID: next.GetId(), Attempt: next.GetAttempt()}
		if opts.JSONOutput() {
			return r.writeJSONOutput(opts, out)
		}
		if !opts.Quiet {
			fmt.Fprintf(r.Stdout, "rerunning %s as %s (attempt %d); gs check logs %s --follow to watch\n", out.Name, out.RunID, out.Attempt, out.RunID)
		}
		return nil
	})
}

func (r Runner) runCheckRerunFailed(ctx context.Context, opts commandOptions, changeset string) error {
	return r.withSession(ctx, func(s *Session) error {
		cs, runs, err := s.latestCheckRuns(changeset)
		if err != nil {
			return err
		}
		csLabel := firstNonEmpty(displayChangesetID(cs), cs.GetId())
		var failed []*corev1.CheckRun
		for _, run := range runs {
			if run != nil && isFailedCheckStatus(run.GetStatus()) {
				failed = append(failed, run)
			}
		}
		if len(failed) == 0 {
			if opts.JSONOutput() {
				return r.writeJSONOutput(opts, map[string]any{
					"changeset":    csLabel,
					"rerun_checks": []checkRunOutput{},
				})
			}
			if !opts.Quiet {
				fmt.Fprintf(r.Stdout, "no failed checks on %s's current patchset\n", csLabel)
			}
			return nil
		}
		type skippedCheck struct {
			Name  string `json:"name"`
			RunID string `json:"run_id"`
			Error string `json:"error"`
		}
		rerun := make([]checkRunOutput, 0, len(failed))
		var skipped []skippedCheck
		for _, run := range failed {
			next, rerr := s.Check().RerunCheck(s.Ctx(), &corev1.RerunCheckRequest{RunId: run.GetId()})
			if rerr != nil {
				skipped = append(skipped, skippedCheck{
					Name:  run.GetCheckName(),
					RunID: run.GetId(),
					Error: cliSubmitBlockReason(rerr),
				})
				continue
			}
			rerun = append(rerun, checkRunOutput{
				Name:    next.GetCheckName(),
				Status:  next.GetStatus(),
				RunID:   next.GetId(),
				Attempt: next.GetAttempt(),
			})
		}
		if opts.JSONOutput() {
			payload := map[string]any{
				"changeset":    csLabel,
				"rerun_checks": rerun,
			}
			if len(skipped) > 0 {
				payload["skipped"] = skipped
			}
			if err := r.writeJSONOutput(opts, payload); err != nil {
				return err
			}
		} else if !opts.Quiet {
			for _, out := range rerun {
				fmt.Fprintf(r.Stdout, "rerunning %s as %s (attempt %d); gs check logs %s --follow to watch\n", out.Name, out.RunID, out.Attempt, out.RunID)
			}
			for _, sk := range skipped {
				fmt.Fprintf(r.stderr(), "could not rerun %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
			}
		}
		if len(rerun) == 0 && len(skipped) > 0 {
			return userError("rerun_failed",
				fmt.Sprintf("could not rerun any of the %d failed check(s) on %s", len(skipped), csLabel),
				"External checks such as github-ci require a new patchset or retrying from their provider.")
		}
		return nil
	})
}

func (r Runner) runCheckAllow(ctx context.Context, opts commandOptions, requested, patchsetID string) error {
	return r.withChangesetSession(ctx, requested, func(s *Session, target ChangesetTarget) error {
		changesetID := target.ChangesetID
		res, err := s.Check().AllowPatchsetSecrets(s.Ctx(), &corev1.AllowPatchsetSecretsRequest{
			ChangesetId: changesetID,
			PatchsetId:  strings.TrimSpace(patchsetID),
		})
		if err != nil {
			return err
		}
		runs := make([]checkRunOutput, 0, len(res.GetRerunChecks()))
		for _, run := range res.GetRerunChecks() {
			runs = append(runs, checkRunOutput{
				Name:       run.GetCheckName(),
				Status:     run.GetStatus(),
				RunID:      run.GetId(),
				Attempt:    run.GetAttempt(),
				Summary:    run.GetSummary(),
				Daemon:     run.GetDaemonName(),
				DurationMs: run.GetDurationMs(),
			})
		}
		csLabel := firstNonEmpty(model.ShortChangesetID(res.GetChangesetId()), res.GetChangesetId(), changesetID)
		out := allowPatchsetSecretsOutput{
			Changeset:   csLabel,
			ChangesetID: res.GetChangesetId(),
			PatchsetID:  res.GetPatchsetId(),
			AllowedBy:   res.GetAllowedBySubjectId(),
			AllowedAt:   res.GetAllowedAt(),
			RerunChecks: runs,
		}
		return writeSchemaOutput[allowPatchsetSecretsOutput](r, opts, out, func() error {
			if len(runs) == 0 {
				fmt.Fprintf(r.Stdout, "allowed secrets for %s (%s)\n", csLabel, out.PatchsetID)
				return nil
			}
			fmt.Fprintf(r.Stdout, "allowed secrets for %s (%s); running %d check(s):\n", csLabel, out.PatchsetID, len(runs))
			for _, c := range runs {
				fmt.Fprintf(r.Stdout, "  %-10s %-24s %s\n", c.Status, c.Name, c.RunID)
			}
			return nil
		})
	})
}

var failingCheckPattern = regexp.MustCompile(`required check "([^"]+)" is failing`)

// reportFailingChecks prints the end of each failing required check's log
// after a blocked submit, so the reason is on screen without another command.
func (r Runner) reportFailingChecks(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, opts commandOptions, res *corev1.SubmitStackResponse) {
	if res == nil || opts.Quiet {
		return
	}
	for _, result := range res.GetResults() {
		r.reportSingleFailingCheck(ctx, conn, cfg, opts, result.GetChangesetId(), result.GetBlockedReason())
	}
}

func (r Runner) reportSingleFailingCheck(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, opts commandOptions, changesetID, blockedReason string) {
	if opts.Quiet || strings.TrimSpace(changesetID) == "" || strings.TrimSpace(blockedReason) == "" {
		return
	}
	match := failingCheckPattern.FindStringSubmatch(blockedReason)
	if match == nil {
		return
	}
	run, err := r.resolveCheckRun(ctx, conn, cfg, changesetID, match[1])
	if err != nil {
		return
	}
	r.printCheckRunLogTail(ctx, conn, cfg, run)
}

func (r Runner) printCheckRunLogTail(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, run *corev1.CheckRun) {
	if run == nil {
		return
	}
	text, err := r.checkRunLog(ctx, conn, cfg, run, false)
	if err != nil || strings.TrimSpace(text) == "" {
		if run.GetId() != "" {
			detail := ""
			if summary := strings.TrimSpace(run.GetSummary()); summary != "" {
				detail = " (" + summary + ")"
			}
			fmt.Fprintf(r.stderr(), "failing check %s (%s)%s; inspect: gs check logs %s | rerun: gs check rerun %s\n", run.GetCheckName(), run.GetId(), detail, run.GetId(), run.GetId())
		}
		return
	}
	if excerpts := extractFailureExcerpts(text, 30, 30); excerpts != "" {
		fmt.Fprintf(r.stderr(), "--- failure excerpts from %s (%s); full log: gs check logs %s | rerun: gs check rerun %s ---\n", run.GetCheckName(), run.GetId(), run.GetId(), run.GetId())
		fmt.Fprint(r.stderr(), excerpts)
		fmt.Fprintf(r.stderr(), "--- last lines of %s (%s) ---\n", run.GetCheckName(), run.GetId())
		fmt.Fprint(r.stderr(), tailLines(text, 10))
		return
	}
	fmt.Fprintf(r.stderr(), "--- last lines of %s (%s); full log: gs check logs %s | rerun: gs check rerun %s ---\n", run.GetCheckName(), run.GetId(), run.GetId(), run.GetId())
	fmt.Fprint(r.stderr(), tailLines(text, 30))
}

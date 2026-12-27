package auto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func checkRunFailureError(run *corev1.CheckRun) error {
	name := strings.TrimSpace(run.GetCheckName())
	if name == "" {
		name = run.GetId()
	}
	msg := fmt.Sprintf("check run %s (%s) ended with status %s", run.GetId(), name, run.GetStatus())
	if sum := strings.TrimSpace(run.GetSummary()); sum != "" {
		msg += ": " + oneLineSummary(sum)
	}
	hint := ""
	if webURL := runWebURL(run.GetId()); webURL != "" {
		hint = "view: " + webURL
	}
	return clibase.UserError("check_failed", msg, hint)
}

func runCheckLogs(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changeset, target string, follow bool, filter LogFilterOptions) error {
	return runCheckLogsWithOptions(app, deps, ctx, opts, changeset, target, follow, 0, false, filter)
}

func runCheckLogsWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changeset, target string, follow bool, timeout time.Duration, jsonl bool, filter LogFilterOptions) error {
	re, err := filter.Validate()
	if err != nil {
		return err
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if follow && timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	err = app.WithSession(runCtx, func(s clibase.Session) error {
		run, err := resolveCheckRun(app, deps, s, changeset, target)
		if err != nil {
			return err
		}
		refreshFinalRun := func() {
			if !follow || run == nil || strings.TrimSpace(run.GetId()) == "" {
				return
			}
			if latest, gerr := s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: run.GetId()}); gerr == nil && latest != nil {
				run = latest
			}
		}
		if jsonl {
			if err := streamCheckRunLogWithCallback(deps, runCtx, s.Conn(), s.Config(), run, follow, func(l *corev1.CheckRunLog) error {
				streamName := strings.TrimSpace(l.GetStream())
				if streamName == "" {
					streamName = "stdout"
				}
				emitFollowJSONL(app, FollowJSONLEvent{
					Type:          "log",
					Timestamp:     l.GetCreatedAt(),
					RunID:         run.GetId(),
					Seq:           l.GetSeq(),
					Stream:        streamName,
					Chunk:         l.GetChunk(),
					SourceRunID:   run.GetId(),
					SourceKind:    "check",
					SourceAttempt: run.GetAttempt(),
				})
				return nil
			}); err != nil {
				return err
			}
			refreshFinalRun()
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:       "summary",
				RunID:      run.GetId(),
				Automation: run.GetCheckName(),
				Status:     run.GetStatus(),
				WebURL:     runWebURL(run.GetId()),
				Error:      run.GetSummary(),
				DurationMs: run.GetDurationMs(),
			})
			if follow && isFailedCheckStatus(run.GetStatus()) {
				return checkRunFailureError(run)
			}
			return nil
		}
		if filter.Active() || opts.JSONOutput() {
			raw, err := checkRunLog(deps, runCtx, s.Conn(), s.Config(), run, follow)
			if err != nil {
				return err
			}
			refreshFinalRun()
			text := FilterLogText(raw, filter, re)
			if opts.JSONOutput() {
				payload := map[string]any{
					"run_id":     run.GetId(),
					"check_name": run.GetCheckName(),
					"status":     run.GetStatus(),
					"web_url":    runWebURL(run.GetId()),
					"log":        text,
				}
				if filter.Failures {
					payload["failures_only"] = true
				}
				if err := app.WriteJSONOutput(opts, payload); err != nil {
					return err
				}
				if follow && isFailedCheckStatus(run.GetStatus()) {
					return checkRunFailureError(run)
				}
				return nil
			}
			if !opts.Quiet {
				if filter.Failures && text == "" && strings.TrimSpace(raw) != "" {
					fmt.Fprintln(app.Stderr(), "note: no failure lines matched; omit --failures or pass --tail <n> to inspect the log")
				}
				if _, err := io.WriteString(app.Stdout(), text); err != nil {
					return err
				}
			}
			if follow && isFailedCheckStatus(run.GetStatus()) {
				return checkRunFailureError(run)
			}
			return nil
		}
		outWriter := app.Stdout()
		if opts.Quiet {
			if !follow {
				return nil
			}
			outWriter = io.Discard
		}
		if err := streamCheckRunLog(deps, runCtx, s.Conn(), s.Config(), run, follow, outWriter); err != nil {
			return err
		}
		refreshFinalRun()
		if follow && isFailedCheckStatus(run.GetStatus()) {
			return checkRunFailureError(run)
		}
		return nil
	})
	if err != nil && follow && timeout > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return clibase.UserError("timeout", fmt.Sprintf("timed out after %s waiting for check run %s", timeout, strings.TrimSpace(target)), "")
	}
	return err
}

// checkRunLog reads a run's whole log (until it ends when follow is set).
func checkRunLog(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, run *corev1.CheckRun, follow bool) (string, error) {
	var b strings.Builder
	err := streamCheckRunLog(deps, ctx, conn, cfg, run, follow, &b)
	return b.String(), err
}

// streamCheckRunLog writes a run's log to w. The server follows a run that
// has not ended (emitting periodic heartbeat frames to survive proxy idle
// timeouts); without follow, reading stops once the stored log has been sent
// (nothing new for a second). When follow is set, transient stream drops
// transparently reconnect from the last received sequence number.
func streamCheckRunLog(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, run *corev1.CheckRun, follow bool, w io.Writer) error {
	return streamCheckRunLogWithCallback(deps, ctx, conn, cfg, run, follow, func(l *corev1.CheckRunLog) error {
		_, err := io.WriteString(w, l.GetChunk())
		return err
	})
}

func streamCheckRunLogWithCallback(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, run *corev1.CheckRun, follow bool, onLog func(*corev1.CheckRunLog) error) error {
	client := corev1.NewCheckServiceClient(conn)
	terminal := model.IsTerminalCheckRunStatus(run.GetStatus())
	var lastSeq int64
	const maxReconnects = 5
	reconnects := 0

	for {
		streamCtx, cancel := context.WithCancel(deps.authContext(ctx, cfg))
		stream, err := client.StreamCheckRun(streamCtx, &corev1.StreamCheckRunRequest{
			RunId:    run.GetId(),
			AfterSeq: lastSeq,
		})
		if err != nil {
			cancel()
			return err
		}
		type recvResult struct {
			log *corev1.CheckRunLog
			err error
		}
		results := make(chan recvResult, 1)
		go func() {
			for {
				log, rerr := stream.Recv()
				select {
				case results <- recvResult{log, rerr}:
				case <-streamCtx.Done():
					return
				}
				if rerr != nil {
					return
				}
			}
		}()

		var streamErr error
		var idleTimer *time.Timer
		var idleC <-chan time.Time
		if !follow && !terminal {
			idleTimer = time.NewTimer(time.Second)
			idleC = idleTimer.C
		}
		for {
			var res recvResult
			if follow || terminal {
				select {
				case res = <-results:
				case <-ctx.Done():
					cancel()
					return ctx.Err()
				}
			} else {
				select {
				case res = <-results:
				case <-idleC:
					cancel()
					return nil
				case <-ctx.Done():
					cancel()
					return ctx.Err()
				}
			}
			if errors.Is(res.err, io.EOF) {
				if idleTimer != nil {
					idleTimer.Stop()
				}
				cancel()
				return nil
			}
			if res.err != nil {
				if idleTimer != nil {
					idleTimer.Stop()
				}
				cancel()
				streamErr = res.err
				break
			}
			// Skip server keepalive heartbeat frames without printing or resetting the non-follow cutoff.
			if res.log.GetStream() == "heartbeat" || (res.log.GetSeq() == 0 && res.log.GetChunk() == "") {
				continue
			}
			reconnects = 0
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(time.Second)
			}
			if seq := res.log.GetSeq(); seq > lastSeq {
				lastSeq = seq
			}
			if err := onLog(res.log); err != nil {
				if idleTimer != nil {
					idleTimer.Stop()
				}
				cancel()
				return err
			}
		}

		if !follow || ctx.Err() != nil || reconnects >= maxReconnects {
			return streamErr
		}
		// Before retrying, check if the run finished while the stream dropped.
		if latest, gerr := client.GetCheckRun(deps.authContext(ctx, cfg), &corev1.GetCheckRunRequest{RunId: run.GetId()}); gerr == nil && model.IsTerminalCheckRunStatus(latest.GetStatus()) {
			return nil
		}
		reconnects++
		backoff := time.Duration(reconnects) * time.Second
		if err := sleepWithContext(ctx, backoff); err != nil {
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

// GrepLines returns lines matching re along with contextLines of surrounding context.
func GrepLines(text string, re *regexp.Regexp, contextLines int) string {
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

// ExtractFailureExcerpts pulls failure blocks (such as Go `--- FAIL:` or
// `panic:` stanzas with following context) when they appeared earlier in a
// noisy log and are absent from the final tailLinesCount lines.
func ExtractFailureExcerpts(text string, tailLinesCount, maxExcerptLines int) string {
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

var failingCheckPattern = regexp.MustCompile(`required check "([^"]+)" is failing`)

// ReportFailingChecks prints the end of each failing required check's log
// after a blocked submit, so the reason is on screen without another command.
func ReportFailingChecks(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, res *corev1.SubmitStackResponse) {
	if res == nil || opts.Quiet {
		return
	}
	for _, result := range res.GetResults() {
		ReportSingleFailingCheck(app, deps, ctx, conn, cfg, opts, result.GetChangesetId(), result.GetBlockedReason())
	}
}

// ReportSingleFailingCheck prints the end of a single failing required check's log
// extracted from a submit blockedReason.
func ReportSingleFailingCheck(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, changesetID, blockedReason string) {
	if opts.Quiet || strings.TrimSpace(changesetID) == "" || strings.TrimSpace(blockedReason) == "" {
		return
	}
	match := failingCheckPattern.FindStringSubmatch(blockedReason)
	if match == nil {
		return
	}
	run, err := resolveCheckRunConn(deps, ctx, conn, cfg, changesetID, match[1])
	if err != nil {
		return
	}
	PrintCheckRunLogTail(app, deps, ctx, conn, cfg, run)
}

// PrintCheckRunLogTail prints failure excerpts and/or trailing log lines of a failing check run to stderr.
func PrintCheckRunLogTail(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, run *corev1.CheckRun) {
	if run == nil {
		return
	}
	text, err := checkRunLog(deps, ctx, conn, cfg, run, false)
	if err != nil || strings.TrimSpace(text) == "" {
		if run.GetId() != "" {
			detail := ""
			if summary := strings.TrimSpace(run.GetSummary()); summary != "" {
				detail = " (" + summary + ")"
			}
			fmt.Fprintf(app.Stderr(), "failing check %s (%s)%s; inspect: gs auto logs %s | rerun: gs auto rerun %s\n", run.GetCheckName(), run.GetId(), detail, run.GetId(), run.GetId())
		}
		return
	}
	if excerpts := ExtractFailureExcerpts(text, 30, 30); excerpts != "" {
		fmt.Fprintf(app.Stderr(), "--- failure excerpts from %s (%s); full log: gs auto logs %s | rerun: gs auto rerun %s ---\n", run.GetCheckName(), run.GetId(), run.GetId(), run.GetId())
		fmt.Fprint(app.Stderr(), excerpts)
		fmt.Fprintf(app.Stderr(), "--- last lines of %s (%s) ---\n", run.GetCheckName(), run.GetId())
		fmt.Fprint(app.Stderr(), tailLines(text, 10))
		return
	}
	fmt.Fprintf(app.Stderr(), "--- last lines of %s (%s); full log: gs auto logs %s | rerun: gs auto rerun %s ---\n", run.GetCheckName(), run.GetId(), run.GetId(), run.GetId())
	fmt.Fprint(app.Stderr(), tailLines(text, 30))
}

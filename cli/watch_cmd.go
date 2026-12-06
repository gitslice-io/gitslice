package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type automationWatchOptions struct {
	Changeset string
	RunID     string
	EventKind string
	FailFast  bool
	Timeout   time.Duration
	Inbox     bool
	Once      bool
	Direct    bool
}

// watchAppearGrace is how long `gs auto watch --changeset ...` waits after the
// initial snapshot when no matching runs exist yet (for example immediately
// after `gs submit` while async push fan-out creates runs). Variable for tests.
var watchAppearGrace = 15 * time.Second

func isTerminalAutomationStatus(st string) bool {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "succeeded", "failed", "errored", "canceled", "timed_out":
		return true
	default:
		return false
	}
}

func isFailedAutomationStatus(st string) bool {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "failed", "errored", "canceled", "timed_out":
		return true
	default:
		return false
	}
}

func isNonRetryableWatchCode(code codes.Code) bool {
	switch code {
	case codes.InvalidArgument, codes.Unauthenticated, codes.PermissionDenied, codes.NotFound, codes.Unimplemented, codes.FailedPrecondition:
		return true
	default:
		return false
	}
}

// openPushEventStream opens a resilient push event stream for req. Unless
// direct is true, it first tries multiplexing through a local running runner's
// Unix domain socket (reusing its RunnerService.Connect stream) and falls back
// transparently to NotificationService.WatchEvents with automatic reconnects.
func (r Runner) openPushEventStream(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	direct bool,
	req *corev1.WatchEventsRequest,
) (<-chan *corev1.WatchEvent, <-chan error) {
	events := make(chan *corev1.WatchEvent, 64)
	errCh := make(chan error, 1)

	go func() {
		defer close(events)
		defer close(errCh)

		// 1. Try local runner socket reuse when permitted.
		if !direct {
			sockPath := runnerd.ResolveEventsSocketPath("", r.homeDir(), os.Getenv)
			if sockPath != "" && strings.TrimSpace(cfg.Token) != "" {
				localCh, closeLocal, derr := runnerd.DialEventsSocket(ctx, sockPath, cfg.ServerAddr, cfg.Token, runnerd.LocalEventSubscribeRequest{
					ChangesetIDs:     append([]string(nil), req.GetChangesetIds()...),
					AutomationRunIDs: append([]string(nil), req.GetAutomationRunIds()...),
					IncludeInbox:     req.GetIncludeInbox(),
					IncludeSnapshot:  req.GetIncludeSnapshot(),
				})
				if derr == nil {
					for ev := range localCh {
						if ev.GetKind() == "heartbeat" {
							continue
						}
						select {
						case events <- ev:
						case <-ctx.Done():
							closeLocal()
							return
						}
					}
					closeLocal()
					if ctx.Err() != nil {
						return
					}
					// Runner disconnected mid-watch; seamlessly fall through to direct WatchEvents.
				}
			}
		}

		// 2. Direct NotificationService.WatchEvents with reconnect + backoff.
		client := corev1.NewNotificationServiceClient(conn)
		backoff := time.Second
		reconnectReq := &corev1.WatchEventsRequest{
			ChangesetIds:     append([]string(nil), req.GetChangesetIds()...),
			AutomationRunIds: append([]string(nil), req.GetAutomationRunIds()...),
			IncludeInbox:     req.GetIncludeInbox(),
			IncludeSnapshot:  req.GetIncludeSnapshot(),
		}
		for {
			if ctx.Err() != nil {
				return
			}
			streamCtx, cancel := context.WithCancel(authContext(ctx, cfg))
			stream, err := client.WatchEvents(streamCtx, reconnectReq)
			if err != nil {
				cancel()
				if ctx.Err() != nil {
					return
				}
				if isNonRetryableWatchCode(grpcstatus.Code(err)) {
					errCh <- err
					return
				}
				if serr := sleepWithContext(ctx, backoff); serr != nil {
					return
				}
				backoff = min(backoff*2, 5*time.Second)
				continue
			}

			receivedAny := false
			var recvErr error
			for {
				ev, rerr := stream.Recv()
				if rerr != nil {
					recvErr = rerr
					break
				}
				receivedAny = true
				backoff = time.Second
				if ev.GetKind() == "heartbeat" {
					continue
				}
				select {
				case events <- ev:
				case <-ctx.Done():
					cancel()
					return
				}
			}
			cancel()

			if ctx.Err() != nil {
				return
			}
			if recvErr != nil && !errors.Is(recvErr, io.EOF) && isNonRetryableWatchCode(grpcstatus.Code(recvErr)) {
				errCh <- recvErr
				return
			}
			// On reconnect, request a snapshot for changeset/run watches so transitions
			// during the drop are never missed.
			if len(reconnectReq.ChangesetIds) > 0 || len(reconnectReq.AutomationRunIds) > 0 {
				reconnectReq.IncludeSnapshot = true
			}
			wait := backoff
			if !receivedAny {
				backoff = min(backoff*2, 5*time.Second)
			}
			if serr := sleepWithContext(ctx, wait); serr != nil {
				return
			}
		}
	}()

	return events, errCh
}

// startChangesetPushWakeup opens a best-effort push listener for changesetID
// and signals the returned channel whenever checks or changeset status update.
// Used by `gs submit` to react immediately instead of waiting on a 5s poll timer.
func (r Runner) startChangesetPushWakeup(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID string) (<-chan struct{}, func()) {
	subCtx, cancel := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	events, _ := r.openPushEventStream(subCtx, conn, cfg, false, &corev1.WatchEventsRequest{
		ChangesetIds:    []string{changesetID},
		IncludeSnapshot: false,
	})
	go func() {
		for ev := range events {
			switch ev.GetKind() {
			case "check.updated", "changeset.updated", "automation.updated":
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	return wake, cancel
}

func (r Runner) runAutomationWatch(ctx context.Context, opts commandOptions, in automationWatchOptions) error {
	if in.Once && !in.Inbox {
		return userError("invalid_args", "--once can only be used with --inbox", "Usage: gs auto watch --inbox [--once] [--timeout 30m] [--json]")
	}
	if in.Inbox && (in.Changeset != "" || in.RunID != "" || in.EventKind != "") {
		return userError("invalid_args", "--inbox cannot be combined with changeset, --run, or --event", "Use either --inbox or watch a changeset / --run.")
	}
	if in.RunID != "" && in.Changeset != "" {
		return userError("invalid_args", "cannot pass both a changeset and --run", "Usage: gs auto watch --run <arun_...|run_...>")
	}
	if in.Timeout < 0 {
		return userError("invalid_args", "--timeout must be zero or positive", "Pass a duration such as --timeout 20m or --timeout 0.")
	}
	watchCtx := ctx
	var cancel context.CancelFunc
	if in.Timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}

	return r.withSession(watchCtx, func(s *Session) error {
		switch {
		case in.Inbox:
			return r.watchInbox(watchCtx, s, opts, in)
		case in.RunID != "":
			return r.watchSingleRun(watchCtx, s, opts, in)
		default:
			return r.watchChangeset(watchCtx, s, opts, in)
		}
	})
}

type watchNotificationOutput struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Actor       string `json:"actor,omitempty"`
	Title       string `json:"title"`
	Body        string `json:"body,omitempty"`
	ChangesetID string `json:"changeset_id,omitempty"`
	Href        string `json:"href,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

func (r Runner) watchInbox(ctx context.Context, s *Session, opts commandOptions, in automationWatchOptions) error {
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	events, errCh := r.openPushEventStream(streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		IncludeInbox:    true,
		IncludeSnapshot: false,
	})
	for {
		select {
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				return err
			}
		case ev, ok := <-events:
			if !ok {
				if errCh != nil {
					if err := <-errCh; err != nil {
						return err
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return userError("watch_timeout", fmt.Sprintf("timed out after %s waiting for inbox notification", in.Timeout), "Increase --timeout or run without --timeout.")
				}
				return nil
			}
			if ev.GetKind() != "notification.created" || ev.GetNotification() == nil {
				continue
			}
			n := ev.GetNotification()
			out := watchNotificationOutput{
				ID:          n.GetId(),
				Kind:        n.GetKind(),
				Actor:       firstNonEmpty(n.GetActorUsername(), n.GetActorSubjectId()),
				Title:       n.GetTitle(),
				Body:        n.GetBody(),
				ChangesetID: n.GetChangesetId(),
				Href:        n.GetHref(),
				CreatedAt:   n.GetCreatedAt(),
			}
			if opts.JSONOutput() {
				if in.Once {
					return r.writeJSONOutput(opts, out)
				}
				if raw, merr := json.Marshal(out); merr == nil {
					fmt.Fprintln(r.Stdout, string(raw))
				}
			} else if !opts.Quiet {
				line := fmt.Sprintf("[%s] %s", out.Kind, out.Title)
				if out.Body != "" {
					line += " — " + out.Body
				}
				fmt.Fprintln(r.Stdout, line)
			}
			if in.Once {
				return nil
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return userError("watch_timeout", fmt.Sprintf("timed out after %s waiting for inbox notification", in.Timeout), "Increase --timeout or run without --timeout.")
			}
			return nil
		}
	}
}

func (r Runner) watchSingleRun(ctx context.Context, s *Session, opts commandOptions, in automationWatchOptions) error {
	runID := strings.TrimSpace(in.RunID)
	if strings.HasPrefix(runID, "run_") {
		cr, err := s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: runID})
		if err != nil {
			return err
		}
		streamCtx, cancelStream := context.WithCancel(ctx)
		defer cancelStream()
		events, errCh := r.openPushEventStream(streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
			ChangesetIds:    []string{cr.GetChangesetId()},
			IncludeSnapshot: true,
		})
		lastStatus := ""
		for {
			select {
			case err, ok := <-errCh:
				if !ok {
					errCh = nil
					continue
				}
				if err != nil {
					return err
				}
			case ev, ok := <-events:
				if !ok {
					if errCh != nil {
						if err := <-errCh; err != nil {
							return err
						}
					}
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						return userError("watch_timeout", fmt.Sprintf("timed out after %s waiting for check run %s", in.Timeout, runID), "")
					}
					return nil
				}
				if ev.GetKind() != "check.updated" || ev.GetCheckRun().GetId() != runID {
					continue
				}
				cur := ev.GetCheckRun()
				st := strings.ToLower(strings.TrimSpace(cur.GetStatus()))
				if st != lastStatus {
					lastStatus = st
					if !opts.Quiet && !opts.JSONOutput() {
						r.printWatchCheckLine(cur)
					}
				}
				if model.IsTerminalCheckRunStatus(st) {
					if isFailedCheckStatus(st) && !opts.Quiet && !opts.JSONOutput() {
						r.printCheckRunLogTail(ctx, s.Conn(), s.Config(), cur)
					}
					if opts.JSONOutput() {
						_ = r.writeJSONOutput(opts, checkRunOutput{
							Name:       cur.GetCheckName(),
							Status:     cur.GetStatus(),
							RunID:      cur.GetId(),
							Attempt:    cur.GetAttempt(),
							Summary:    cur.GetSummary(),
							Daemon:     cur.GetDaemonName(),
							DurationMs: cur.GetDurationMs(),
						})
					}
					if isFailedCheckStatus(st) {
						return userError("watch_failed", fmt.Sprintf("check %s %s (%s)", cur.GetCheckName(), st, cur.GetId()), fmt.Sprintf("Inspect logs with: gs auto logs %s", cur.GetId()))
					}
					return nil
				}
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return userError("watch_timeout", fmt.Sprintf("timed out after %s waiting for check run %s", in.Timeout, runID), "")
				}
				return nil
			}
		}
	}

	// Automation run (arun_...)
	run, err := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: runID})
	if err != nil {
		return automationError(err)
	}
	resolved, collapsedFrom := resolveSupersedingRun(s, run)
	if resolved != nil {
		runID = resolved.GetId()
	}
	if collapsedFrom != "" && !opts.Quiet && !opts.JSONOutput() {
		fmt.Fprintf(r.stderr(), "note: run %s was collapsed into %s (watching %s)\n", collapsedFrom, runID, runID)
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	events, errCh := r.openPushEventStream(streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		AutomationRunIds: []string{runID},
		IncludeSnapshot:  true,
	})
	seenStatus := map[string]string{}
	for {
		select {
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				return err
			}
		case ev, ok := <-events:
			if !ok {
				if errCh != nil {
					if err := <-errCh; err != nil {
						return err
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return userError("watch_timeout", fmt.Sprintf("timed out after %s waiting for automation run %s", in.Timeout, runID), "")
				}
				return nil
			}
			if ev.GetKind() != "automation.updated" || ev.GetAutomationRun() == nil {
				continue
			}
			ar := ev.GetAutomationRun()
			st := strings.ToLower(strings.TrimSpace(ar.GetStatus()))
			if seenStatus[ar.GetId()] != st {
				seenStatus[ar.GetId()] = st
				if !opts.Quiet && !opts.JSONOutput() {
					r.printWatchAutoLine(ar)
				}
			}
			if ar.GetId() == runID && isTerminalAutomationStatus(st) {
				if isFailedAutomationStatus(st) && !opts.Quiet && !opts.JSONOutput() {
					r.printAutomationRunLogTail(ctx, s, ar)
				}
				if opts.JSONOutput() {
					_ = r.writeJSONOutput(opts, automationRunToOutput(ar))
				}
				if isFailedAutomationStatus(st) {
					return userError("watch_failed", fmt.Sprintf("automation %s %s (%s)", ar.GetAutomationId(), st, ar.GetId()), fmt.Sprintf("Inspect logs with: gs auto logs %s", ar.GetId()))
				}
				return nil
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return userError("watch_timeout", fmt.Sprintf("timed out after %s waiting for automation run %s", in.Timeout, runID), "")
			}
			return nil
		}
	}
}

type watchChangesetSummary struct {
	Changeset   string                `json:"changeset"`
	ChangesetID string                `json:"changeset_id"`
	Status      string                `json:"status"`
	Checks      []checkRunOutput      `json:"checks,omitempty"`
	Automations []automationRunOutput `json:"automations,omitempty"`
}

func (r Runner) watchChangeset(ctx context.Context, s *Session, opts commandOptions, in automationWatchOptions) error {
	target, err := s.ResolveChangesetTarget(in.Changeset)
	if err != nil {
		return err
	}
	cs, err := s.GetChangeset(target.ChangesetID)
	if err != nil {
		return err
	}
	fullID := cs.GetId()
	shortID := firstNonEmpty(displayChangesetID(cs), fullID)
	eventFilter := strings.ToLower(strings.TrimSpace(in.EventKind))

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	events, errCh := r.openPushEventStream(streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		ChangesetIds:    []string{fullID},
		IncludeSnapshot: true,
	})

	checksByID := map[string]*corev1.CheckRun{}
	autosByID := map[string]*corev1.AutomationRun{}
	seenCheckStatus := map[string]string{}
	seenAutoStatus := map[string]string{}
	snapshotComplete := false

	var graceTimer *time.Timer
	var graceC <-chan time.Time
	stopGrace := func() {
		if graceTimer != nil {
			graceTimer.Stop()
			graceTimer = nil
			graceC = nil
		}
	}
	defer stopGrace()

	evaluate := func() (done bool, failedChecks []*corev1.CheckRun, failedAutos []*corev1.AutomationRun) {
		if !snapshotComplete {
			return false, nil, nil
		}
		total := 0
		pending := 0
		if eventFilter == "" {
			for _, cr := range checksByID {
				total++
				st := strings.ToLower(strings.TrimSpace(cr.GetStatus()))
				if !model.IsTerminalCheckRunStatus(st) {
					pending++
				} else if isFailedCheckStatus(st) {
					failedChecks = append(failedChecks, cr)
				}
			}
		}
		for _, ar := range autosByID {
			if eventFilter != "" && !strings.EqualFold(ar.GetEventKind(), eventFilter) {
				continue
			}
			total++
			st := strings.ToLower(strings.TrimSpace(ar.GetStatus()))
			if !isTerminalAutomationStatus(st) {
				pending++
			} else if isFailedAutomationStatus(st) {
				failedAutos = append(failedAutos, ar)
			}
		}
		if in.FailFast && (len(failedChecks) > 0 || len(failedAutos) > 0) {
			return true, failedChecks, failedAutos
		}
		if total == 0 {
			return false, nil, nil
		}
		stopGrace()
		return pending == 0, failedChecks, failedAutos
	}

	finish := func(failedChecks []*corev1.CheckRun, failedAutos []*corev1.AutomationRun) error {
		sort.Slice(failedChecks, func(i, j int) bool { return failedChecks[i].GetCheckName() < failedChecks[j].GetCheckName() })
		sort.Slice(failedAutos, func(i, j int) bool { return failedAutos[i].GetAutomationId() < failedAutos[j].GetAutomationId() })

		if !opts.Quiet && !opts.JSONOutput() {
			for _, cr := range failedChecks {
				r.printCheckRunLogTail(ctx, s.Conn(), s.Config(), cr)
			}
			for _, ar := range failedAutos {
				r.printAutomationRunLogTail(ctx, s, ar)
			}
		}

		overall := "passed"
		if len(failedChecks) > 0 || len(failedAutos) > 0 {
			overall = "failed"
		}
		if opts.JSONOutput() {
			summary := watchChangesetSummary{
				Changeset:   shortID,
				ChangesetID: fullID,
				Status:      overall,
			}
			if eventFilter == "" {
				for _, cr := range checksByID {
					summary.Checks = append(summary.Checks, checkRunOutput{
						Name:       cr.GetCheckName(),
						Status:     cr.GetStatus(),
						RunID:      cr.GetId(),
						Attempt:    cr.GetAttempt(),
						Summary:    cr.GetSummary(),
						Daemon:     cr.GetDaemonName(),
						DurationMs: cr.GetDurationMs(),
					})
				}
				sort.Slice(summary.Checks, func(i, j int) bool { return summary.Checks[i].Name < summary.Checks[j].Name })
			}
			for _, ar := range autosByID {
				if eventFilter != "" && !strings.EqualFold(ar.GetEventKind(), eventFilter) {
					continue
				}
				summary.Automations = append(summary.Automations, automationRunToOutput(ar))
			}
			sort.Slice(summary.Automations, func(i, j int) bool { return summary.Automations[i].Automation < summary.Automations[j].Automation })
			_ = r.writeJSONOutput(opts, summary)
		}

		if overall == "failed" {
			var names []string
			for _, cr := range failedChecks {
				names = append(names, fmt.Sprintf("%s (%s)", cr.GetCheckName(), cr.GetStatus()))
			}
			for _, ar := range failedAutos {
				names = append(names, fmt.Sprintf("%s (%s)", ar.GetAutomationId(), ar.GetStatus()))
			}
			return userError("watch_failed",
				fmt.Sprintf("watched run(s) failed on %s: %s", shortID, strings.Join(names, ", ")),
				fmt.Sprintf("Inspect runs with: gs auto runs --changeset %s", shortID))
		}
		return nil
	}

	for {
		select {
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				return err
			}
		case <-graceC:
			if opts.JSONOutput() {
				return r.writeJSONOutput(opts, watchChangesetSummary{
					Changeset:   shortID,
					ChangesetID: fullID,
					Status:      "no_runs",
				})
			}
			if !opts.Quiet {
				fmt.Fprintf(r.Stdout, "no matching runs for changeset %s\n", shortID)
			}
			return nil
		case ev, ok := <-events:
			if !ok {
				if errCh != nil {
					if err := <-errCh; err != nil {
						return err
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return userError("watch_timeout", fmt.Sprintf("timed out after %s watching %s", in.Timeout, shortID), "")
				}
				return nil
			}
			switch ev.GetKind() {
			case "check.updated":
				if eventFilter != "" || ev.GetCheckRun() == nil {
					continue
				}
				cr := ev.GetCheckRun()
				checksByID[cr.GetId()] = cr
				st := strings.ToLower(strings.TrimSpace(cr.GetStatus()))
				if seenCheckStatus[cr.GetId()] != st {
					seenCheckStatus[cr.GetId()] = st
					if !opts.Quiet && !opts.JSONOutput() {
						r.printWatchCheckLine(cr)
					}
				}
			case "automation.updated":
				ar := ev.GetAutomationRun()
				if ar == nil {
					continue
				}
				if eventFilter != "" && !strings.EqualFold(ar.GetEventKind(), eventFilter) {
					continue
				}
				autosByID[ar.GetId()] = ar
				st := strings.ToLower(strings.TrimSpace(ar.GetStatus()))
				if seenAutoStatus[ar.GetId()] != st {
					seenAutoStatus[ar.GetId()] = st
					if !opts.Quiet && !opts.JSONOutput() {
						r.printWatchAutoLine(ar)
					}
				}
			case "snapshot":
				snapshotComplete = true
			}

			if done, fc, fa := evaluate(); done {
				return finish(fc, fa)
			}
			if snapshotComplete && graceTimer == nil {
				hasAny := false
				if eventFilter == "" && len(checksByID) > 0 {
					hasAny = true
				}
				for _, ar := range autosByID {
					if eventFilter == "" || strings.EqualFold(ar.GetEventKind(), eventFilter) {
						hasAny = true
						break
					}
				}
				if !hasAny {
					graceTimer = time.NewTimer(watchAppearGrace)
					graceC = graceTimer.C
				}
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return userError("watch_timeout", fmt.Sprintf("timed out after %s watching %s", in.Timeout, shortID), "")
			}
			return nil
		}
	}
}

func (r Runner) printWatchCheckLine(cr *corev1.CheckRun) {
	parts := []string{cr.GetId()}
	if dur := formatCheckRunDuration(cr.GetDurationMs()); dur != "" {
		parts = append(parts, dur)
	}
	if sum := strings.TrimSpace(cr.GetSummary()); sum != "" && isFailedCheckStatus(strings.ToLower(cr.GetStatus())) {
		parts = append(parts, oneLineSummary(sum))
	}
	fmt.Fprintf(r.Stdout, "check %s: %s (%s)\n", cr.GetCheckName(), cr.GetStatus(), strings.Join(parts, "; "))
}

func (r Runner) printWatchAutoLine(ar *corev1.AutomationRun) {
	name := ar.GetAutomationId()
	if ar.GetStepId() != "" {
		name += " [" + ar.GetStepId() + "]"
	}
	parts := []string{ar.GetId()}
	if ar.GetEventKind() != "" {
		parts = append(parts, ar.GetEventKind())
	}
	if out := automationRunToOutput(ar); out.Duration != "" {
		parts = append(parts, out.Duration)
	}
	if msg := strings.TrimSpace(ar.GetError()); msg != "" && isFailedAutomationStatus(ar.GetStatus()) {
		parts = append(parts, oneLineSummary(msg))
	}
	fmt.Fprintf(r.Stdout, "automation %s: %s (%s)\n", name, ar.GetStatus(), strings.Join(parts, "; "))
}

func (r Runner) printAutomationRunLogTail(ctx context.Context, s *Session, ar *corev1.AutomationRun) {
	if ar == nil {
		return
	}
	if linked := r.linkedCheckRunForAutomation(ctx, ar.GetId()); linked != "" {
		if cr, err := s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: linked}); err == nil && cr != nil {
			r.printCheckRunLogTail(ctx, s.Conn(), s.Config(), cr)
			return
		}
	}
	resp, err := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{RunId: ar.GetId()})
	if err != nil || len(resp.GetLogs()) == 0 {
		return
	}
	var b strings.Builder
	for _, l := range resp.GetLogs() {
		b.WriteString(l.GetChunk())
	}
	tail := tailLines(b.String(), 40)
	if tail == "" {
		return
	}
	fmt.Fprintf(r.stderr(), "\n--- %s (%s) log tail ---\n%s", ar.GetAutomationId(), ar.GetId(), tail)
}

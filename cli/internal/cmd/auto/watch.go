package auto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/events"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type automationWatchOptions struct {
	Changeset string
	RunID     string
	EventKind string
	Kinds     []string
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

// SetWatchAppearGraceForTest overrides watchAppearGrace for tests and returns
// a restore function.
func SetWatchAppearGraceForTest(d time.Duration) func() {
	prev := watchAppearGrace
	watchAppearGrace = d
	return func() { watchAppearGrace = prev }
}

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

// openPushEventStream opens a resilient push event stream for req.
func openPushEventStream(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	direct bool,
	req *corev1.WatchEventsRequest,
) (<-chan *corev1.WatchEvent, <-chan error) {
	return events.OpenPushEventStream(
		ctx,
		conn,
		func(c context.Context) context.Context { return deps.authContext(c, cfg) },
		cfg.ServerAddr,
		cfg.Token,
		app.HomeDir(),
		direct,
		req,
	)
}

// StartChangesetPushWakeup opens a best-effort push listener for changesetID
// and signals the returned channel whenever checks or changeset status update.
func StartChangesetPushWakeup(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string) (<-chan struct{}, func()) {
	return events.StartChangesetPushWakeup(
		ctx,
		conn,
		func(c context.Context) context.Context { return deps.authContext(c, cfg) },
		cfg.ServerAddr,
		cfg.Token,
		app.HomeDir(),
		changesetID,
	)
}

func runWatch(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in automationWatchOptions) error {
	if in.Once && !in.Inbox {
		return clibase.UserError("invalid_args", "--once can only be used with --inbox", "Usage: gs auto watch --inbox [--changeset <id>] [--kind <kind>...] [--once] [--timeout 30m] [--json]")
	}
	if len(buildWatchKindFilter(in.Kinds)) > 0 && !in.Inbox {
		return clibase.UserError("invalid_args", "--kind can only be used with --inbox", "Usage: gs auto watch --inbox [--changeset <id>] [--kind changeset.approved,changeset.ci_approved] [--once] [--json]")
	}
	if in.Inbox && (in.RunID != "" || in.EventKind != "") {
		return clibase.UserError("invalid_args", "--inbox cannot be combined with --run or --event", "Use --inbox (with optional --changeset / --kind) or watch a changeset / --run.")
	}
	if in.RunID != "" && in.Changeset != "" {
		return clibase.UserError("invalid_args", "cannot pass both a changeset and a run id", "Usage: gs auto watch <arun_...|run_...>")
	}
	if in.Timeout < 0 {
		return clibase.UserError("invalid_args", "--timeout must be zero or positive", "Pass a duration such as --timeout 20m or --timeout 0.")
	}
	watchCtx := ctx
	var cancel context.CancelFunc
	if in.Timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}

	return app.WithSession(watchCtx, func(s clibase.Session) error {
		switch {
		case in.Inbox:
			return watchInbox(app, deps, watchCtx, s, opts, in)
		case in.RunID != "":
			return watchSingleRun(app, deps, watchCtx, s, opts, in)
		default:
			return watchChangeset(app, deps, watchCtx, s, opts, in)
		}
	})
}

func buildWatchKindFilter(raw []string) map[string]struct{} {
	var out map[string]struct{}
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			k := strings.ToLower(strings.TrimSpace(part))
			if k == "" {
				continue
			}
			if out == nil {
				out = make(map[string]struct{})
			}
			out[k] = struct{}{}
		}
	}
	return out
}

func matchesInboxNotification(n *corev1.Notification, filterChangesetID string, kindFilter map[string]struct{}) bool {
	if n == nil {
		return false
	}
	if filterChangesetID != "" && strings.TrimSpace(n.GetChangesetId()) != filterChangesetID {
		return false
	}
	if len(kindFilter) > 0 {
		if _, ok := kindFilter[strings.ToLower(strings.TrimSpace(n.GetKind()))]; !ok {
			return false
		}
	}
	return true
}

// WatchNotificationOutput is the JSON output emitted for an inbox notification by `gs auto watch --inbox`.
type WatchNotificationOutput struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Actor       string `json:"actor,omitempty"`
	Title       string `json:"title"`
	Body        string `json:"body,omitempty"`
	ChangesetID string `json:"changeset_id,omitempty"`
	Href        string `json:"href,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

func watchInbox(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, opts clibase.Options, in automationWatchOptions) error {
	filterChangesetID := strings.TrimSpace(in.Changeset)
	if filterChangesetID != "" && deps.ResolveChangesetID != nil {
		resolved, err := deps.resolveChangesetID(app, s, filterChangesetID)
		if err != nil {
			return err
		}
		filterChangesetID = strings.TrimSpace(resolved)
	}
	kindFilter := buildWatchKindFilter(in.Kinds)

	const maxSeenNotifIDs = 4096
	seenNotifIDs := map[string]struct{}{}
	seenNotifOrder := make([]string, 0, 128)
	markSeenNotif := func(id string) bool {
		id = strings.TrimSpace(id)
		if id == "" {
			return true
		}
		if _, dup := seenNotifIDs[id]; dup {
			return false
		}
		if len(seenNotifOrder) >= maxSeenNotifIDs {
			evict := seenNotifOrder[0]
			seenNotifOrder = seenNotifOrder[1:]
			delete(seenNotifIDs, evict)
		}
		seenNotifIDs[id] = struct{}{}
		seenNotifOrder = append(seenNotifOrder, id)
		return true
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	evCh, errCh := openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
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
		case ev, ok := <-evCh:
			if !ok {
				if errCh != nil {
					if err := <-errCh; err != nil {
						return err
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for matching inbox notification", in.Timeout), "Increase --timeout or run without --timeout.")
				}
				return nil
			}
			if ev.GetKind() == "resync" {
				continue
			}
			if ev.GetKind() != "notification.created" || ev.GetNotification() == nil {
				continue
			}
			n := ev.GetNotification()
			if !markSeenNotif(n.GetId()) {
				continue
			}
			if !matchesInboxNotification(n, filterChangesetID, kindFilter) {
				continue
			}
			out := WatchNotificationOutput{
				ID:          n.GetId(),
				Kind:        n.GetKind(),
				Actor:       clibase.FirstNonEmpty(n.GetActorUsername(), n.GetActorSubjectId()),
				Title:       n.GetTitle(),
				Body:        n.GetBody(),
				ChangesetID: n.GetChangesetId(),
				Href:        n.GetHref(),
				CreatedAt:   n.GetCreatedAt(),
			}
			if opts.JSONOutput() {
				if in.Once {
					return app.WriteJSONOutput(opts, out)
				}
				if raw, merr := json.Marshal(out); merr == nil {
					fmt.Fprintln(app.Stdout(), string(raw))
				}
			} else if !opts.Quiet {
				line := fmt.Sprintf("[%s] %s", out.Kind, out.Title)
				if out.Body != "" {
					line += " — " + out.Body
				}
				fmt.Fprintln(app.Stdout(), line)
			}
			if in.Once {
				return nil
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for matching inbox notification", in.Timeout), "Increase --timeout or run without --timeout.")
			}
			return nil
		}
	}
}

func watchSingleRun(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, opts clibase.Options, in automationWatchOptions) error {
	runID := strings.TrimSpace(in.RunID)
	if strings.HasPrefix(runID, "run_") {
		cr, err := s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: runID})
		if err != nil {
			return err
		}
		streamCtx, cancelStream := context.WithCancel(ctx)
		defer cancelStream()
		evCh, errCh := openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
			ChangesetIds:    []string{cr.GetChangesetId()},
			IncludeSnapshot: true,
		})
		lastStatus := ""
		handleCheckUpdate := func(cur *corev1.CheckRun) (bool, error) {
			if cur == nil || cur.GetId() != runID {
				return false, nil
			}
			st := strings.ToLower(strings.TrimSpace(cur.GetStatus()))
			if st != lastStatus {
				lastStatus = st
				if !opts.Quiet && !opts.JSONOutput() {
					printWatchCheckLine(app, cur)
				}
			}
			if model.IsTerminalCheckRunStatus(st) {
				if isFailedCheckStatus(st) && !opts.Quiet && !opts.JSONOutput() {
					PrintCheckRunLogTail(app, deps, ctx, s.Conn(), s.Config(), cur)
				}
				if opts.JSONOutput() {
					_ = app.WriteJSONOutput(opts, CheckRunOutput{
						Name:       cur.GetCheckName(),
						Status:     cur.GetStatus(),
						RunID:      cur.GetId(),
						Attempt:    cur.GetAttempt(),
						Summary:    cur.GetSummary(),
						Daemon:     cur.GetDaemonName(),
						DurationMs: cur.GetDurationMs(),
						WebURL:     runWebURL(cur.GetId()),
					})
				}
				if isFailedCheckStatus(st) {
					return true, clibase.UserError("watch_failed", fmt.Sprintf("check %s %s (%s)", cur.GetCheckName(), st, cur.GetId()), fmt.Sprintf("Inspect logs with: gs auto logs %s", cur.GetId()))
				}
				return true, nil
			}
			return false, nil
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
			case ev, ok := <-evCh:
				if !ok {
					if errCh != nil {
						if err := <-errCh; err != nil {
							return err
						}
					}
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for check run %s", in.Timeout, runID), "")
					}
					return nil
				}
				if ev.GetKind() == "resync" {
					if s.Check() != nil {
						if refreshed, rerr := s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: runID}); rerr == nil && refreshed != nil {
							if done, herr := handleCheckUpdate(refreshed); done {
								return herr
							}
						}
					}
					continue
				}
				if ev.GetKind() != "check.updated" {
					continue
				}
				if done, herr := handleCheckUpdate(ev.GetCheckRun()); done {
					return herr
				}
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for check run %s", in.Timeout, runID), "")
				}
				return nil
			}
		}
	}

	// Automation run (arun_...)
	run, err := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: runID})
	if err != nil {
		return WrapError(err)
	}
	resolved, collapsedFrom := resolveSupersedingRun(s, run)
	if resolved != nil {
		runID = resolved.GetId()
	}
	if collapsedFrom != "" && !opts.Quiet && !opts.JSONOutput() {
		fmt.Fprintf(app.Stderr(), "note: run %s was collapsed into %s (watching %s)\n", collapsedFrom, runID, runID)
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	evCh, errCh := openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		AutomationRunIds: []string{runID},
		IncludeSnapshot:  true,
	})
	seenStatus := map[string]string{}
	handleAutoUpdate := func(ar *corev1.AutomationRun) (bool, error) {
		if ar == nil {
			return false, nil
		}
		st := strings.ToLower(strings.TrimSpace(ar.GetStatus()))
		if seenStatus[ar.GetId()] != st {
			seenStatus[ar.GetId()] = st
			if !opts.Quiet && !opts.JSONOutput() {
				printWatchAutoLine(app, ar)
			}
		}
		if ar.GetId() == runID && isTerminalAutomationStatus(st) {
			if isFailedAutomationStatus(st) && !opts.Quiet && !opts.JSONOutput() {
				printAutomationRunLogTail(app, deps, ctx, s, ar)
			}
			if opts.JSONOutput() {
				_ = app.WriteJSONOutput(opts, automationRunToOutput(ar))
			}
			if isFailedAutomationStatus(st) {
				return true, clibase.UserError("watch_failed", fmt.Sprintf("automation %s %s (%s)", ar.GetAutomationId(), st, ar.GetId()), fmt.Sprintf("Inspect logs with: gs auto logs %s", ar.GetId()))
			}
			return true, nil
		}
		return false, nil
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
		case ev, ok := <-evCh:
			if !ok {
				if errCh != nil {
					if err := <-errCh; err != nil {
						return err
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for automation run %s", in.Timeout, runID), "")
				}
				return nil
			}
			if ev.GetKind() == "resync" {
				if s.Automation() != nil {
					if refreshed, rerr := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: runID}); rerr == nil && refreshed != nil {
						if done, herr := handleAutoUpdate(refreshed); done {
							return herr
						}
					}
				}
				continue
			}
			if ev.GetKind() != "automation.updated" {
				continue
			}
			if done, herr := handleAutoUpdate(ev.GetAutomationRun()); done {
				return herr
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for automation run %s", in.Timeout, runID), "")
			}
			return nil
		}
	}
}

// WatchChangesetSummary is the structured JSON summary emitted by `gs auto watch [changeset] --json`.
type WatchChangesetSummary struct {
	Changeset   string                `json:"changeset"`
	ChangesetID string                `json:"changeset_id"`
	Status      string                `json:"status"`
	Checks      []CheckRunOutput      `json:"checks,omitempty"`
	Automations []AutomationRunOutput `json:"automations,omitempty"`
}

func watchChangeset(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, opts clibase.Options, in automationWatchOptions) error {
	csID, err := deps.resolveChangesetID(app, s, in.Changeset)
	if err != nil {
		return err
	}
	cs, err := s.GetChangeset(csID)
	if err != nil {
		return err
	}
	fullID := cs.GetId()
	shortID := clibase.FirstNonEmpty(displayChangesetID(cs), fullID)
	eventFilter := strings.ToLower(strings.TrimSpace(in.EventKind))
	currentPatchsetID := strings.TrimSpace(cs.GetCurrentPatchsetId())
	supersededPatchsets := map[string]struct{}{}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	evCh, errCh := openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		ChangesetIds:    []string{fullID},
		IncludeSnapshot: true,
	})

	checksByID := map[string]*corev1.CheckRun{}
	autosByID := map[string]*corev1.AutomationRun{}
	seenCheckStatus := map[string]string{}
	seenAutoStatus := map[string]string{}
	snapshotComplete := false

	isActivePatchsetCheck := func(cr *corev1.CheckRun) bool {
		if cr == nil {
			return false
		}
		psID := strings.TrimSpace(cr.GetPatchsetId())
		if psID == "" {
			return true
		}
		if _, superseded := supersededPatchsets[psID]; superseded {
			return false
		}
		if currentPatchsetID != "" && psID != currentPatchsetID {
			return false
		}
		return true
	}

	maybePrintCheck := func(cr *corev1.CheckRun) {
		if cr == nil {
			return
		}
		st := strings.ToLower(strings.TrimSpace(cr.GetStatus()))
		if seenCheckStatus[cr.GetId()] != st {
			seenCheckStatus[cr.GetId()] = st
			if !opts.Quiet && !opts.JSONOutput() {
				printWatchCheckLine(app, cr)
			}
		}
	}

	recordCheckRun := func(cr *corev1.CheckRun) {
		if eventFilter != "" || cr == nil {
			return
		}
		psID := strings.TrimSpace(cr.GetPatchsetId())
		if psID != "" {
			if _, superseded := supersededPatchsets[psID]; superseded {
				return
			}
		}
		checksByID[cr.GetId()] = cr
		if isActivePatchsetCheck(cr) {
			maybePrintCheck(cr)
		}
	}

	applyCurrentPatchset := func(nextPS string) {
		nextPS = strings.TrimSpace(nextPS)
		if nextPS == "" || nextPS == currentPatchsetID {
			return
		}
		if currentPatchsetID != "" {
			supersededPatchsets[currentPatchsetID] = struct{}{}
		}
		currentPatchsetID = nextPS
		for id, cr := range checksByID {
			psID := strings.TrimSpace(cr.GetPatchsetId())
			if psID != "" {
				if _, superseded := supersededPatchsets[psID]; superseded {
					delete(checksByID, id)
					continue
				}
			}
			if isActivePatchsetCheck(cr) {
				maybePrintCheck(cr)
			}
		}
	}

	recordAutoRun := func(ar *corev1.AutomationRun) {
		if ar == nil {
			return
		}
		if eventFilter != "" && !strings.EqualFold(ar.GetEventKind(), eventFilter) {
			return
		}
		autosByID[ar.GetId()] = ar
		st := strings.ToLower(strings.TrimSpace(ar.GetStatus()))
		if seenAutoStatus[ar.GetId()] != st {
			seenAutoStatus[ar.GetId()] = st
			if !opts.Quiet && !opts.JSONOutput() {
				printWatchAutoLine(app, ar)
			}
		}
	}

	refreshOnResync := func() {
		if refreshedCS, rerr := s.GetChangeset(fullID); rerr == nil && refreshedCS != nil {
			applyCurrentPatchset(refreshedCS.GetCurrentPatchsetId())
		}
		if eventFilter == "" && s.Check() != nil {
			if resp, cerr := s.Check().ListCheckRuns(s.Ctx(), &corev1.ListCheckRunsRequest{
				ChangesetId: fullID,
				PatchsetId:  currentPatchsetID,
			}); cerr == nil && resp != nil {
				for _, cr := range resp.GetRuns() {
					recordCheckRun(cr)
				}
			}
		}
		if s.Automation() != nil {
			if resp, aerr := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
				ChangesetId: fullID,
			}); aerr == nil && resp != nil {
				for _, ar := range resp.GetRuns() {
					recordAutoRun(ar)
				}
			}
		}
	}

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
				if !isActivePatchsetCheck(cr) {
					continue
				}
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
				PrintCheckRunLogTail(app, deps, ctx, s.Conn(), s.Config(), cr)
			}
			for _, ar := range failedAutos {
				printAutomationRunLogTail(app, deps, ctx, s, ar)
			}
		}

		overall := "passed"
		if len(failedChecks) > 0 || len(failedAutos) > 0 {
			overall = "failed"
		}
		if opts.JSONOutput() {
			summary := WatchChangesetSummary{
				Changeset:   shortID,
				ChangesetID: fullID,
				Status:      overall,
			}
			if eventFilter == "" {
				for _, cr := range checksByID {
					if !isActivePatchsetCheck(cr) {
						continue
					}
					summary.Checks = append(summary.Checks, CheckRunOutput{
						Name:       cr.GetCheckName(),
						Status:     cr.GetStatus(),
						RunID:      cr.GetId(),
						Attempt:    cr.GetAttempt(),
						Summary:    cr.GetSummary(),
						Daemon:     cr.GetDaemonName(),
						DurationMs: cr.GetDurationMs(),
						WebURL:     runWebURL(cr.GetId()),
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
			_ = app.WriteJSONOutput(opts, summary)
		}

		if overall == "failed" {
			var names []string
			for _, cr := range failedChecks {
				names = append(names, fmt.Sprintf("%s (%s)", cr.GetCheckName(), cr.GetStatus()))
			}
			for _, ar := range failedAutos {
				names = append(names, fmt.Sprintf("%s (%s)", ar.GetAutomationId(), ar.GetStatus()))
			}
			return clibase.UserError("watch_failed",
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
				return app.WriteJSONOutput(opts, WatchChangesetSummary{
					Changeset:   shortID,
					ChangesetID: fullID,
					Status:      "no_runs",
				})
			}
			if !opts.Quiet {
				fmt.Fprintf(app.Stdout(), "no matching runs for changeset %s\n", shortID)
			}
			return nil
		case ev, ok := <-evCh:
			if !ok {
				if errCh != nil {
					if err := <-errCh; err != nil {
						return err
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s watching %s", in.Timeout, shortID), "")
				}
				return nil
			}
			switch ev.GetKind() {
			case "changeset.updated":
				if updated := ev.GetChangeset(); updated != nil && (updated.GetId() == "" || updated.GetId() == fullID) {
					applyCurrentPatchset(updated.GetCurrentPatchsetId())
				}
			case "check.updated":
				recordCheckRun(ev.GetCheckRun())
			case "automation.updated":
				recordAutoRun(ev.GetAutomationRun())
			case "resync":
				refreshOnResync()
			case "snapshot":
				snapshotComplete = true
			}

			if done, fc, fa := evaluate(); done {
				return finish(fc, fa)
			}
			if snapshotComplete && graceTimer == nil {
				hasAny := false
				if eventFilter == "" {
					for _, cr := range checksByID {
						if isActivePatchsetCheck(cr) {
							hasAny = true
							break
						}
					}
				}
				if !hasAny {
					for _, ar := range autosByID {
						if eventFilter == "" || strings.EqualFold(ar.GetEventKind(), eventFilter) {
							hasAny = true
							break
						}
					}
				}
				if !hasAny {
					graceTimer = time.NewTimer(watchAppearGrace)
					graceC = graceTimer.C
				}
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s watching %s", in.Timeout, shortID), "")
			}
			return nil
		}
	}
}

func printWatchCheckLine(app clibase.App, cr *corev1.CheckRun) {
	parts := []string{cr.GetId()}
	if dur := formatCheckRunDuration(cr.GetDurationMs()); dur != "" {
		parts = append(parts, dur)
	}
	if sum := strings.TrimSpace(cr.GetSummary()); sum != "" && isFailedCheckStatus(strings.ToLower(cr.GetStatus())) {
		parts = append(parts, oneLineSummary(sum))
	}
	fmt.Fprintf(app.Stdout(), "check %s: %s (%s)\n", cr.GetCheckName(), cr.GetStatus(), strings.Join(parts, "; "))
}

func printWatchAutoLine(app clibase.App, ar *corev1.AutomationRun) {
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
	fmt.Fprintf(app.Stdout(), "automation %s: %s (%s)\n", name, ar.GetStatus(), strings.Join(parts, "; "))
}

func printAutomationRunLogTail(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, ar *corev1.AutomationRun) {
	if ar == nil {
		return
	}
	if linked := linkedCheckRunForAutomation(app, ctx, ar.GetId()); linked != "" {
		if cr, err := s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: linked}); err == nil && cr != nil {
			PrintCheckRunLogTail(app, deps, ctx, s.Conn(), s.Config(), cr)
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
	fmt.Fprintf(app.Stderr(), "\n--- %s (%s) log tail ---\n%s", ar.GetAutomationId(), ar.GetId(), tail)
}

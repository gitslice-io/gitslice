package changeset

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
	"gitslice.io/gitslice/contracts/mcpserver"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// pendingCheckPattern matches a submit blocked only because a required check
// has no result yet (model.EvaluateSubmitRequirements).
var pendingCheckPattern = regexp.MustCompile(`required check "([^"]+)" has no result`)

// SubmitRetryInterval is how often gs create --submit and gs submit retry
// while required checks have not reported.
var SubmitRetryInterval = 5 * time.Second

// SetSubmitRetryIntervalForTest overrides SubmitRetryInterval and returns a restore callback.
func SetSubmitRetryIntervalForTest(d time.Duration) func() {
	prev := SubmitRetryInterval
	SubmitRetryInterval = d
	return func() { SubmitRetryInterval = prev }
}

// DefaultPublishPollSteps is the exponential-ish backoff schedule used when
// waiting for a submitted changeset to finish publishing.
var DefaultPublishPollSteps = []time.Duration{
	50 * time.Millisecond,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2 * time.Second,
}

// DefaultDraftPublishPollCap caps polling delay while a changeset is still draft.
const DefaultDraftPublishPollCap = 5 * time.Second

// WaitConfig overrides polling intervals and sleep behavior for submit/publish waits.
type WaitConfig struct {
	PublishSteps    []time.Duration
	DraftPublishCap time.Duration
	CheckRetryDelay time.Duration
	Sleep           func(context.Context, time.Duration) error
}

// ResolveWaitConfig returns WaitConfig with defaults filled in from override.
func ResolveWaitConfig(override *WaitConfig) WaitConfig {
	return resolveWaitConfig(override)
}

func resolveWaitConfig(override *WaitConfig) WaitConfig {
	cfg := WaitConfig{
		PublishSteps:    DefaultPublishPollSteps,
		DraftPublishCap: DefaultDraftPublishPollCap,
		CheckRetryDelay: SubmitRetryInterval,
		Sleep:           SleepWithContext,
	}
	if override == nil {
		return cfg
	}
	if len(override.PublishSteps) > 0 {
		cfg.PublishSteps = override.PublishSteps
	}
	if override.DraftPublishCap > 0 {
		cfg.DraftPublishCap = override.DraftPublishCap
	}
	if override.CheckRetryDelay > 0 {
		cfg.CheckRetryDelay = override.CheckRetryDelay
	}
	if override.Sleep != nil {
		cfg.Sleep = override.Sleep
	}
	return cfg
}

// PublishPollDelay returns the polling delay for step and changeset status.
func (c WaitConfig) PublishPollDelay(step int, status string) time.Duration {
	steps := c.PublishSteps
	if len(steps) == 0 {
		steps = DefaultPublishPollSteps
	}
	if step < 0 {
		step = 0
	}
	var delay time.Duration
	if step < len(steps) {
		delay = steps[step]
	} else {
		delay = steps[len(steps)-1]
		if status == "draft" && c.DraftPublishCap > delay {
			delay = c.DraftPublishCap
		}
	}
	if status == "draft" && c.DraftPublishCap > 0 && delay > c.DraftPublishCap {
		delay = c.DraftPublishCap
	}
	return delay
}

// SleepWithContext pauses for d or until ctx is cancelled.
func SleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// SleepOrWakeWithContext pauses for up to d, returning early on wake or ctx cancellation.
func SleepOrWakeWithContext(ctx context.Context, d time.Duration, wake <-chan struct{}) error {
	if d <= 0 {
		return SleepWithContext(ctx, 0)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
		return nil
	case <-timer.C:
		return nil
	}
}

// PendingRequiredCheckName extracts the check name from a "required check \"...\" has no result" message.
func PendingRequiredCheckName(reason string) string {
	match := pendingCheckPattern.FindStringSubmatch(reason)
	if len(match) < 2 {
		return ""
	}
	return match[1]
}

// RetrySubmitWhileChecksPending runs attempt and, while it reports a required
// check with no result yet, waits up to timeout and tries again. It streams
// check state transitions and fails fast if any required check fails.
func RetrySubmitWhileChecksPending(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	timeout time.Duration,
	attempt func(remaining time.Duration) (pendingCheck, pendingChangesetID string, err error),
) error {
	waitCfg := resolveWaitConfig(deps.ChangesetWait)
	deadline := time.Now().Add(timeout)
	waitingFor := ""
	var daemons CheckDaemonWatcher
	var progressOut io.Writer
	if !opts.Quiet {
		progressOut = app.Stderr()
		if deps.NewCheckDaemonWatch != nil {
			daemons = deps.NewCheckDaemonWatch(progressOut)
		}
	}
	progress := NewCheckProgressWatch(progressOut)
	progress.WaitAll = deps.WaitAllChecks
	progress.LocalRequired = deps.WorkspaceRequiredChecksForChangeset
	progress.AuthContext = deps.authContext
	var (
		pushWakeChangeset string
		pushWakeCh        <-chan struct{}
		stopPushWake      func()
	)
	defer func() {
		if stopPushWake != nil {
			stopPushWake()
		}
	}()
	for {
		check, checkChangeset, err := attempt(time.Until(deadline))
		if err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if check == "" || remaining <= 0 {
			return nil
		}
		if checkChangeset != "" && checkChangeset != pushWakeChangeset && conn != nil && deps.ChangesetWait == nil && deps.StartChangesetPushWakeup != nil {
			if stopPushWake != nil {
				stopPushWake()
			}
			pushWakeChangeset = checkChangeset
			pushWakeCh, stopPushWake = deps.StartChangesetPushWakeup(ctx, conn, cfg, checkChangeset)
		}
		if check != waitingFor && progressOut != nil {
			fmt.Fprintf(progressOut, "waiting for required check %q to pass...\n", check)
		}
		if err := progress.Poll(ctx, conn, cfg, checkChangeset, check); err != nil {
			if progressOut != nil && deps.PrintCheckRunLogTail != nil {
				for _, failedRun := range progress.FailedRuns {
					deps.PrintCheckRunLogTail(ctx, conn, cfg, failedRun)
				}
			}
			return err
		}
		if daemons != nil {
			daemons.Look(ctx, conn, cfg, checkChangeset, check, check != waitingFor)
		}
		waitingFor = check
		if pushWakeCh != nil {
			if err := SleepOrWakeWithContext(ctx, min(waitCfg.CheckRetryDelay, remaining), pushWakeCh); err != nil {
				return err
			}
		} else if err := waitCfg.Sleep(ctx, min(waitCfg.CheckRetryDelay, remaining)); err != nil {
			return err
		}
	}
}

type watchedChangesetChecks struct {
	patchsetID string
	required   map[string]bool
	loaded     bool
}

// CheckProgressWatch streams check-run state transitions and fails fast (or
// waits for all in-flight required checks when WaitAll is set) on failure.
type CheckProgressWatch struct {
	out           io.Writer
	startedAt     time.Time
	WaitAll       bool
	LocalRequired func(context.Context, *corev1.Changeset) map[string]bool
	AuthContext   func(context.Context, workspace.UserConfig) context.Context
	meta          map[string]*watchedChangesetChecks
	seen          map[string]map[string]string // changesetID -> checkName -> last status
	LastFailed    *corev1.CheckRun
	FailedRuns    []*corev1.CheckRun
}

// NewCheckProgressWatch creates a CheckProgressWatch writing progress lines to out.
func NewCheckProgressWatch(out io.Writer) *CheckProgressWatch {
	return &CheckProgressWatch{
		out:       out,
		startedAt: time.Now(),
		meta:      map[string]*watchedChangesetChecks{},
		seen:      map[string]map[string]string{},
	}
}

// Poll fetches the latest check runs for changesetID and passes them to Observe.
func (w *CheckProgressWatch) Poll(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, pendingCheck string) error {
	if w == nil || conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	callCtx := (Deps{AuthContext: w.AuthContext}).authContext(ctx, cfg)
	meta := w.meta[changesetID]
	if meta == nil {
		meta = &watchedChangesetChecks{required: map[string]bool{}}
		w.meta[changesetID] = meta
	}
	if !meta.loaded {
		meta.loaded = true
		if cs, err := corev1.NewChangesetServiceClient(conn).GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: changesetID}); err == nil && cs != nil {
			meta.patchsetID = cs.GetCurrentPatchsetId()
			if req := CurrentPatchsetSubmitRequirements(cs); req != nil {
				for _, name := range req.GetRequiredChecks() {
					if trimmed := strings.TrimSpace(name); trimmed != "" {
						meta.required[trimmed] = true
					}
				}
			}
			if w.LocalRequired != nil {
				for name := range w.LocalRequired(ctx, cs) {
					meta.required[name] = true
				}
			}
		}
	}
	res, err := corev1.NewCheckServiceClient(conn).ListCheckRuns(callCtx, &corev1.ListCheckRunsRequest{
		ChangesetId: changesetID,
		PatchsetId:  meta.patchsetID,
	})
	if err != nil {
		return nil
	}
	return w.Observe(changesetID, pendingCheck, meta.required, mcpserver.LatestPatchsetCheckRuns(res.GetRuns(), meta.patchsetID))
}

// Observe inspects a snapshot of check runs, prints transitions, and returns
// a required_check_failed error when required checks have failed.
func (w *CheckProgressWatch) Observe(changesetID, pendingCheck string, required map[string]bool, runs []*corev1.CheckRun) error {
	if len(runs) == 0 {
		return nil
	}
	seen := w.seen[changesetID]
	if seen == nil {
		seen = map[string]string{}
		w.seen[changesetID] = seen
	}
	totalRuns := 0
	passedRuns := 0
	for _, run := range runs {
		if run == nil || strings.TrimSpace(run.GetCheckName()) == "" {
			continue
		}
		totalRuns++
		st := strings.ToLower(strings.TrimSpace(run.GetStatus()))
		if st == "passed" || st == "skipped" {
			passedRuns++
		}
	}
	var failed []*corev1.CheckRun
	hasPendingRequired := false
	for _, run := range runs {
		if run == nil {
			continue
		}
		name := strings.TrimSpace(run.GetCheckName())
		st := strings.ToLower(strings.TrimSpace(run.GetStatus()))
		if name == "" || st == "" {
			continue
		}
		prev := seen[name]
		if st != prev {
			seen[name] = st
			if w.out != nil && !(prev == "" && st == "queued") {
				parts := []string{}
				if IsFailedCheckStatus(st) {
					if id := strings.TrimSpace(run.GetId()); id != "" {
						parts = append(parts, id)
					}
					if summary := strings.TrimSpace(run.GetSummary()); summary != "" {
						parts = append(parts, summary)
					}
				}
				if dur := FormatCheckRunDuration(run.GetDurationMs()); dur != "" {
					if totalRuns > 1 {
						parts = append(parts, fmt.Sprintf("%s, %d/%d passed", dur, passedRuns, totalRuns))
					} else {
						parts = append(parts, dur)
					}
				}
				detail := ""
				if len(parts) > 0 {
					detail = " (" + strings.Join(parts, "; ") + ")"
				}
				fmt.Fprintf(w.out, "check %s: %s%s\n", name, st, detail)
			}
		}
		isReq := required[name] || name == pendingCheck
		if isReq && (st == "queued" || st == "running") {
			hasPendingRequired = true
		}
		if isReq && IsFailedCheckStatus(st) {
			failed = append(failed, run)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	if w.WaitAll && hasPendingRequired {
		return nil
	}
	w.LastFailed = failed[0]
	w.FailedRuns = failed
	shortCS := clibase.FirstNonEmpty(model.ShortChangesetID(changesetID), changesetID)
	if len(failed) == 1 {
		firstFailure := failed[0]
		name := strings.TrimSpace(firstFailure.GetCheckName())
		st := strings.ToLower(strings.TrimSpace(firstFailure.GetStatus()))
		hint := fmt.Sprintf("Run gs auto rerun --changeset %s %s to retry.", shortCS, name)
		if runID := strings.TrimSpace(firstFailure.GetId()); runID != "" {
			hint = fmt.Sprintf("Run gs auto logs %s to inspect, or gs auto rerun --changeset %s %s to retry.", runID, shortCS, name)
		}
		msg := fmt.Sprintf("required check %q %s", name, st)
		if summary := strings.TrimSpace(firstFailure.GetSummary()); summary != "" {
			msg += " (" + summary + ")"
		}
		return clibase.UserError("required_check_failed", msg, hint)
	}
	names := make([]string, 0, len(failed))
	for _, run := range failed {
		names = append(names, strings.TrimSpace(run.GetCheckName()))
	}
	msg := fmt.Sprintf("%d required checks failed: %s", len(failed), strings.Join(names, ", "))
	hint := fmt.Sprintf("Run gs auto rerun --changeset %s --failed to retry all failed checks, or gs auto runs --changeset %s to inspect.", shortCS, shortCS)
	return clibase.UserError("required_check_failed", msg, hint)
}

// FormatCheckRunDuration formats a check run duration in milliseconds.
func FormatCheckRunDuration(durationMs int64) string {
	if durationMs <= 0 {
		return ""
	}
	d := time.Duration(durationMs) * time.Millisecond
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// IsFailedCheckStatus reports whether status represents a failed/errored/canceled check run.
func IsFailedCheckStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "errored", "canceled":
		return true
	default:
		return false
	}
}

// WaitForChangesetPublished polls until changesetID reaches "submitted" with a
// CommitId and returns (commitID, refCommitID).
func WaitForChangesetPublished(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, changesetLabel string, timeout time.Duration, progress bool) (string, string, error) {
	cs, refCommitID, err := WaitForChangesetSubmitted(app, deps, ctx, conn, cfg, changesetID, changesetLabel, nil, timeout, progress, true)
	if err != nil {
		return "", "", err
	}
	return cs.GetCommitId(), refCommitID, nil
}

// WaitForChangesetSubmitted polls until changesetID reaches "submitted" with a
// CommitId, optionally fetching the updated target ref commit id.
func WaitForChangesetSubmitted(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	changesetID, changesetLabel string,
	initial *corev1.Changeset,
	timeout time.Duration,
	progress bool,
	fetchRef bool,
) (*corev1.Changeset, string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	waitCfg := resolveWaitConfig(deps.ChangesetWait)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	repoClient := corev1.NewRepositoryServiceClient(conn)
	lastStatus := ""
	prevPollStatus := ""
	step := 0
	cs := initial
	for {
		if cs == nil {
			var err error
			cs, err = changesetClient.GetChangeset(deps.authContext(waitCtx, cfg), &corev1.GetChangesetRequest{ChangesetId: changesetID})
			if err != nil {
				if ctx.Err() == nil && (errors.Is(waitCtx.Err(), context.DeadlineExceeded) || grpcstatus.Code(err) == codes.DeadlineExceeded) {
					return nil, "", clibase.UserError("publish_timeout", "changeset accepted but not published before timeout", "Run gs cs status to check publish progress.")
				}
				return nil, "", err
			}
		}
		if progress && cs.Status != lastStatus {
			fmt.Fprintf(app.Stderr(), "changeset %s status: %s\n", clibase.FirstNonEmpty(changesetLabel, DisplayChangesetID(cs), changesetID), cs.Status)
			lastStatus = cs.Status
		}
		if cs.Status == "submitted" && cs.CommitId != "" {
			if !fetchRef {
				return cs, "", nil
			}
			ref, err := repoClient.GetRef(deps.authContext(waitCtx, cfg), &corev1.GetRefRequest{RefName: model.DefaultTargetRef})
			if err != nil {
				return nil, "", err
			}
			return cs, ref.CommitId, nil
		}
		if cs.Status != "pending_publish" && cs.Status != "draft" {
			return nil, "", clibase.UserError("publish_failed", "changeset publish failed with status "+cs.Status, "Run gs cs status for details.")
		}
		if prevPollStatus != "" && cs.Status != prevPollStatus {
			step = 0
		}
		prevPollStatus = cs.Status
		delay := waitCfg.PublishPollDelay(step, cs.Status)
		step++
		cs = nil
		if err := waitCfg.Sleep(waitCtx, delay); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, "", ctx.Err()
			}
			return nil, "", clibase.UserError("publish_timeout", "changeset accepted but not published before timeout", "Run gs cs status to check publish progress.")
		}
	}
}

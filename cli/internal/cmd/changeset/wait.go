package changeset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// pendingCheckPattern matches a submit blocked only because a required check
// has not completed yet (no verdict yet, or status pending/queued/running).
var pendingCheckPattern = regexp.MustCompile(`required check "([^"]+)" (?:has no result|has not completed yet|status is (?:pending|queued|running))`)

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
			if progressOut != nil && deps.PrintCheckVerdictLogTail != nil {
				for _, failedVerdict := range progress.FailedVerdicts {
					deps.PrintCheckVerdictLogTail(ctx, conn, cfg, failedVerdict)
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
	changesetID   string
	patchsetID    string
	handle        string
	required      map[string]bool
	ciApproval    *corev1.PatchsetCIApprovalStatus
	ciHintPrinted bool
	loaded        bool
}

// CheckProgressWatch streams check-verdict state transitions and fails fast (or
// waits for all in-flight required checks when WaitAll is set) on failure.
type CheckProgressWatch struct {
	out            io.Writer
	startedAt      time.Time
	WaitAll        bool
	LocalRequired  func(context.Context, *corev1.Changeset) map[string]bool
	AuthContext    func(context.Context, workspace.UserConfig) context.Context
	meta           map[string]*watchedChangesetChecks
	seen           map[string]map[string]string               // changesetID -> checkKey -> last status
	latestVerdicts map[string]map[string]*corev1.CheckVerdict // changesetID -> checkKey -> latest verdict
	latestRequired map[string]map[string]bool                 // changesetID -> required check keys
	observed       map[string]bool                            // changesetID -> observed at least one snapshot
	LastFailed     *corev1.CheckVerdict
	FailedVerdicts []*corev1.CheckVerdict
}

// NewCheckProgressWatch creates a CheckProgressWatch writing progress lines to out.
func NewCheckProgressWatch(out io.Writer) *CheckProgressWatch {
	return &CheckProgressWatch{
		out:            out,
		startedAt:      time.Now(),
		meta:           map[string]*watchedChangesetChecks{},
		seen:           map[string]map[string]string{},
		latestVerdicts: map[string]map[string]*corev1.CheckVerdict{},
		latestRequired: map[string]map[string]bool{},
		observed:       map[string]bool{},
	}
}

// Poll fetches the latest check runs for changesetID and passes them to Observe.
func (w *CheckProgressWatch) Poll(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, pendingCheck string) error {
	if w == nil || conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	callCtx := (Deps{AuthContext: w.AuthContext}).authContext(ctx, cfg)
	if w.meta == nil {
		w.meta = map[string]*watchedChangesetChecks{}
	}
	meta := w.meta[changesetID]
	if meta == nil {
		meta = &watchedChangesetChecks{required: map[string]bool{}}
		w.meta[changesetID] = meta
	}
	if !meta.loaded {
		meta.loaded = true
		meta.changesetID = changesetID
		meta.handle = clibase.FirstNonEmpty(model.ShortChangesetID(changesetID), changesetID)
		if cs, err := corev1.NewChangesetServiceClient(conn).GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: changesetID}); err == nil && cs != nil {
			if canonical := strings.TrimSpace(cs.GetId()); canonical != "" {
				meta.changesetID = canonical
			}
			meta.patchsetID = cs.GetCurrentPatchsetId()
			meta.handle = clibase.FirstNonEmpty(DisplayChangesetID(cs), meta.handle)
			meta.ciApproval = cs.GetCiApprovalStatus()
			for _, req := range []*corev1.SubmitRequirements{cs.GetSubmitRequirements(), CurrentPatchsetSubmitRequirements(cs)} {
				if req == nil {
					continue
				}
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
	if !meta.ciHintPrinted && w.out != nil {
		if hint := formatCIApprovalHint(meta.handle, meta.ciApproval); hint != "" {
			meta.ciHintPrinted = true
			fmt.Fprintln(w.out, hint)
		}
	}
	queryChangesetID := clibase.FirstNonEmpty(meta.changesetID, changesetID)
	res, err := corev1.NewCheckServiceClient(conn).ListChecks(callCtx, &corev1.ListChecksRequest{
		ChangesetId: queryChangesetID,
		PatchsetId:  meta.patchsetID,
	})
	if err != nil {
		return nil
	}
	return w.Observe(changesetID, pendingCheck, meta.required, res.GetChecks())
}

// CIApprovalHint returns an actionable hint if changesetID is waiting for CI
// approval, or "" otherwise.
func (w *CheckProgressWatch) CIApprovalHint(changesetID string) string {
	if w == nil || strings.TrimSpace(changesetID) == "" {
		return ""
	}
	meta := w.meta[changesetID]
	if meta == nil {
		return ""
	}
	handle := clibase.FirstNonEmpty(meta.handle, model.ShortChangesetID(changesetID), changesetID)
	return formatCIApprovalHint(handle, meta.ciApproval)
}

func formatCIApprovalHint(handle string, status *corev1.PatchsetCIApprovalStatus) string {
	if status == nil || !status.GetRequired() || status.GetApproved() {
		return ""
	}
	cmd := fmt.Sprintf("gs cs approve-ci %s", handle)
	if status.GetTouchesSensitiveConfig() || strings.TrimSpace(status.GetSensitivePath()) != "" {
		return fmt.Sprintf("waiting for account admin CI approval — run '%s'", cmd)
	}
	return fmt.Sprintf("waiting for CI approval — run '%s'", cmd)
}

// RequiredSummary returns a concise one-line status of required checks for
// changesetID (for example "7/12 passed; running: src/e2e-cli, src/test"), or
// "" when no check snapshot has been observed yet.
func (w *CheckProgressWatch) RequiredSummary(changesetID string) string {
	if w == nil || strings.TrimSpace(changesetID) == "" {
		return ""
	}
	verdicts := w.latestVerdicts[changesetID]
	if len(verdicts) == 0 && !w.observed[changesetID] {
		return ""
	}
	targetSet := map[string]bool{}
	if meta := w.meta[changesetID]; meta != nil {
		for name, ok := range meta.required {
			if ok && strings.TrimSpace(name) != "" {
				targetSet[strings.TrimSpace(name)] = true
			}
		}
	}
	for name, ok := range w.latestRequired[changesetID] {
		if ok && strings.TrimSpace(name) != "" {
			targetSet[strings.TrimSpace(name)] = true
		}
	}
	if len(targetSet) == 0 {
		for name := range verdicts {
			if strings.TrimSpace(name) != "" {
				targetSet[strings.TrimSpace(name)] = true
			}
		}
	}
	if len(targetSet) == 0 {
		return ""
	}
	names := make([]string, 0, len(targetSet))
	for name := range targetSet {
		names = append(names, name)
	}
	sort.Strings(names)

	passed := 0
	var failed, running, queued, pending []string
	for _, name := range names {
		st := ""
		if v := verdicts[name]; v != nil {
			st = strings.ToLower(strings.TrimSpace(v.GetStatus()))
		}
		switch {
		case st == "passed" || st == "overridden" || st == "not_applicable" || st == "skipped":
			passed++
		case IsFailedCheckStatus(st) || st == "timed_out":
			failed = append(failed, name)
		case st == "running":
			running = append(running, name)
		case st == "queued":
			queued = append(queued, name)
		default:
			pending = append(pending, name)
		}
	}

	total := len(names)
	parts := make([]string, 0, 3)
	if len(failed) > 0 {
		if passed > 0 {
			parts = append(parts, fmt.Sprintf("%d/%d passed", passed, total))
		}
		parts = append(parts, "failed: "+formatCheckNameList(failed, 3))
		if len(running) > 0 {
			parts = append(parts, "running: "+formatCheckNameList(running, 3))
		}
		return strings.Join(parts, "; ")
	}
	parts = append(parts, fmt.Sprintf("%d/%d passed", passed, total))
	switch {
	case len(running) > 0:
		parts = append(parts, "running: "+formatCheckNameList(running, 3))
	case len(queued) > 0:
		parts = append(parts, "queued: "+formatCheckNameList(queued, 3))
	case len(pending) > 0:
		parts = append(parts, "pending: "+formatCheckNameList(pending, 3))
	}
	return strings.Join(parts, "; ")
}

func formatCheckNameList(names []string, limit int) string {
	if limit <= 0 || len(names) <= limit {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s +%d more", strings.Join(names[:limit], ", "), len(names)-limit)
}

// Observe inspects a snapshot of check verdicts, prints transitions, and returns
// a required_check_failed error when required checks have failed.
func (w *CheckProgressWatch) Observe(changesetID, pendingCheck string, required map[string]bool, verdicts []*corev1.CheckVerdict) error {
	if w.latestRequired == nil {
		w.latestRequired = map[string]map[string]bool{}
	}
	if w.latestVerdicts == nil {
		w.latestVerdicts = map[string]map[string]*corev1.CheckVerdict{}
	}
	if w.observed == nil {
		w.observed = map[string]bool{}
	}
	reqMap := w.latestRequired[changesetID]
	if reqMap == nil {
		reqMap = map[string]bool{}
		w.latestRequired[changesetID] = reqMap
	}
	for name, isReq := range required {
		if isReq {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				reqMap[trimmed] = true
			}
		}
	}
	if trimmed := strings.TrimSpace(pendingCheck); trimmed != "" {
		reqMap[trimmed] = true
	}
	latestSnapshot := make(map[string]*corev1.CheckVerdict, len(verdicts))
	for _, verdict := range verdicts {
		if verdict == nil {
			continue
		}
		if name := strings.TrimSpace(verdict.GetCheckKey()); name != "" {
			latestSnapshot[name] = verdict
			if verdict.GetRequired() {
				reqMap[name] = true
			}
		}
	}
	w.latestVerdicts[changesetID] = latestSnapshot
	w.observed[changesetID] = true
	if len(verdicts) == 0 {
		return nil
	}
	if w.seen == nil {
		w.seen = map[string]map[string]string{}
	}
	seen := w.seen[changesetID]
	if seen == nil {
		seen = map[string]string{}
		w.seen[changesetID] = seen
	}
	totalChecks := 0
	passedChecks := 0
	for _, verdict := range verdicts {
		if verdict == nil || strings.TrimSpace(verdict.GetCheckKey()) == "" {
			continue
		}
		totalChecks++
		st := strings.ToLower(strings.TrimSpace(verdict.GetStatus()))
		if st == "passed" || st == "overridden" || st == "not_applicable" || st == "skipped" {
			passedChecks++
		}
	}
	var failed []*corev1.CheckVerdict
	hasPendingRequired := false
	for _, verdict := range verdicts {
		if verdict == nil {
			continue
		}
		name := strings.TrimSpace(verdict.GetCheckKey())
		st := strings.ToLower(strings.TrimSpace(verdict.GetStatus()))
		if name == "" || st == "" {
			continue
		}
		ev := verdict.GetActiveEvidence()
		prev := seen[name]
		if st != prev {
			seen[name] = st
			if w.out != nil && !(prev == "" && (st == "queued" || st == "pending")) {
				parts := []string{}
				if IsFailedCheckStatus(st) {
					if id := strings.TrimSpace(ev.GetRunId()); id != "" {
						parts = append(parts, id)
					}
					if summary := strings.TrimSpace(ev.GetSummary()); summary != "" {
						parts = append(parts, summary)
					}
				}
				if totalChecks > 1 && (st == "passed" || st == "overridden" || st == "not_applicable") {
					parts = append(parts, fmt.Sprintf("%d/%d passed", passedChecks, totalChecks))
				}
				detail := ""
				if len(parts) > 0 {
					detail = " (" + strings.Join(parts, "; ") + ")"
				}
				fmt.Fprintf(w.out, "check %s: %s%s\n", name, st, detail)
			}
		}
		isReq := verdict.GetRequired() || required[name] || name == pendingCheck
		if isReq && (st == "pending" || st == "queued" || st == "running") {
			hasPendingRequired = true
		}
		if isReq && IsFailedCheckStatus(st) {
			failed = append(failed, verdict)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	if w.WaitAll && hasPendingRequired {
		return nil
	}
	w.LastFailed = failed[0]
	w.FailedVerdicts = failed
	shortCS := clibase.FirstNonEmpty(model.ShortChangesetID(changesetID), changesetID)
	if len(failed) == 1 {
		firstFailure := failed[0]
		name := strings.TrimSpace(firstFailure.GetCheckKey())
		st := strings.ToLower(strings.TrimSpace(firstFailure.GetStatus()))
		runID := strings.TrimSpace(firstFailure.GetActiveEvidence().GetRunId())
		producerWF := strings.TrimSpace(firstFailure.GetProducerWorkflowId())
		hint := fmt.Sprintf("Run gs cs checks %s to inspect.", shortCS)
		switch {
		case runID != "":
			hint = fmt.Sprintf("Run gs workflow logs %s to inspect, or gs workflow rerun %s to retry.", runID, runID)
		case producerWF != "":
			hint = fmt.Sprintf("Run gs workflow rerun --changeset %s %s to retry.", shortCS, producerWF)
		}
		msg := fmt.Sprintf("required check %q %s", name, st)
		if summary := strings.TrimSpace(firstFailure.GetActiveEvidence().GetSummary()); summary != "" {
			msg += " (" + summary + ")"
		}
		return clibase.UserError("required_check_failed", msg, hint)
	}
	names := make([]string, 0, len(failed))
	for _, verdict := range failed {
		names = append(names, strings.TrimSpace(verdict.GetCheckKey()))
	}
	msg := fmt.Sprintf("%d required checks failed: %s", len(failed), strings.Join(names, ", "))
	hint := fmt.Sprintf("Run gs workflow rerun --changeset %s --failed to retry all failed workflows, or gs cs checks %s to inspect.", shortCS, shortCS)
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

// IsFailedCheckStatus reports whether status represents a failed/errored/canceled/timed_out check verdict or run.
func IsFailedCheckStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "failure", "errored", "infra_error", "canceled", "timed_out":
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
			refReq := &corev1.GetRefRequest{
				RefName: clibase.FirstNonEmpty(cs.GetTargetRef(), model.DefaultTargetRef),
				Slice:   cs.GetAuthoringSlice(),
			}
			ref, err := repoClient.GetRef(deps.authContext(waitCtx, cfg), refReq)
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

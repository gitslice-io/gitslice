package service

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/keylock"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

// DefaultMaxFlakeAutoRetries is the default maximum number of automatic retries
// enqueued per (changeset, patchset, check_name) for classified transient
// infrastructure failures.
const DefaultMaxFlakeAutoRetries = 1

const (
	flakeAsyncMaxConcurrency = 8
	flakeAsyncMaxPending     = 64
)

// FlakeCategory identifies the class of transient infrastructure failure.
type FlakeCategory string

const (
	FlakeCategoryNone              FlakeCategory = ""
	FlakeCategoryRunnerLost        FlakeCategory = "runner_lost"
	FlakeCategoryContainerStartup  FlakeCategory = "container_startup"
	FlakeCategoryExternalCITimeout FlakeCategory = "external_ci_start_timeout"
	FlakeCategoryTransientNetwork  FlakeCategory = "transient_network"
)

// FlakeClassification is the output of classifying a failed/errored check run.
type FlakeClassification struct {
	IsTransient bool
	Category    FlakeCategory
	Reason      string
	MatchedRule string
}

// FlakeRetryPolicy controls bounded automatic retries of transient flakes.
type FlakeRetryPolicy struct {
	// MaxAutoRetries bounds automatic retries per (changeset, patchset, check).
	// Default: DefaultMaxFlakeAutoRetries (1). Values <= 0 disable auto-retry.
	MaxAutoRetries int
	// RequiredOnly limits auto-retry to required checks when true (default).
	RequiredOnly bool
}

// DefaultFlakeRetryPolicy returns the default bounded flake retry policy.
func DefaultFlakeRetryPolicy() FlakeRetryPolicy {
	return FlakeRetryPolicy{
		MaxAutoRetries: DefaultMaxFlakeAutoRetries,
		RequiredOnly:   true,
	}
}

// FlakeRetryRecord captures one enqueued automatic retry for observability and
// auditability.
type FlakeRetryRecord struct {
	ChangesetID   string
	PatchsetID    string
	CheckName     string
	FailedRunID   string
	RetryRunID    string
	FailedAttempt int32
	RetryAttempt  int32
	RetryNumber   int
	MaxRetries    int
	Category      FlakeCategory
	Reason        string
	CreatedAt     time.Time
}

// FlakeRetryResult reports the outcome of evaluating a terminal failed/errored
// check run for bounded flake auto-retry.
type FlakeRetryResult struct {
	Classification FlakeClassification
	Retried        bool
	RetryRun       *corev1.CheckRun
	Record         *FlakeRetryRecord
	SkipReason     string
}

// ExternalFlakeRetryHook handles re-triggering a non-CI (e.g., automation or
// external GitHub Actions) check that failed with a transient infra flake.
// Returning a nil error signals that the retry was scheduled; the returned
// CheckRun (if any) is recorded on the FlakeRetryResult.
type ExternalFlakeRetryHook func(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset, failedRun *corev1.CheckRun, cls FlakeClassification) (*corev1.CheckRun, error)

// FlakeRetryTracker records auto-retry history in a bounded, thread-safe ring.
type FlakeRetryTracker struct {
	mu      sync.Mutex
	maxSize int
	records []FlakeRetryRecord
}

// NewFlakeRetryTracker constructs a bounded FlakeRetryTracker.
func NewFlakeRetryTracker(maxSize int) *FlakeRetryTracker {
	if maxSize <= 0 {
		maxSize = 512
	}
	return &FlakeRetryTracker{maxSize: maxSize}
}

// Record appends a FlakeRetryRecord.
func (t *FlakeRetryTracker) Record(rec FlakeRetryRecord) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.records) >= t.maxSize {
		drop := t.maxSize / 4
		if drop < 1 {
			drop = 1
		}
		t.records = append(t.records[:0], t.records[drop:]...)
	}
	t.records = append(t.records, rec)
}

// List returns matching retry records (empty filter fields match everything).
func (t *FlakeRetryTracker) List(changesetID, patchsetID, checkName string) []FlakeRetryRecord {
	if t == nil {
		return nil
	}
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	checkName = strings.TrimSpace(checkName)

	t.mu.Lock()
	defer t.mu.Unlock()
	var out []FlakeRetryRecord
	for _, rec := range t.records {
		if changesetID != "" && rec.ChangesetID != changesetID {
			continue
		}
		if patchsetID != "" && rec.PatchsetID != patchsetID {
			continue
		}
		if checkName != "" && rec.CheckName != checkName {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// Count returns how many auto-retries have been recorded for a specific check
// on a specific patchset.
func (t *FlakeRetryTracker) Count(changesetID, patchsetID, checkName string) int {
	return len(t.List(changesetID, patchsetID, checkName))
}

var (
	externalCIStartTimeoutRe = regexp.MustCompile(`(?i)timed out after [0-9a-z.\s]+ waiting for required .*checks? to start`)
	serviceNotReadyRe        = regexp.MustCompile(`(?i)\bservice\s+[a-z0-9._-]+(?:\s+\([^)]+\))?\s+was not ready after\b`)

	// Regex markers for deterministic failures across Go, pytest, jest/vitest,
	// TypeScript (tsc), and Rust (rustc/cargo).
	deterministicFailureRegexes = []*regexp.Regexp{
		regexp.MustCompile(`(?im)^fail\s+\S+`),      // jest/vitest/go "FAIL src/a.test.ts"
		regexp.MustCompile(`(?im)^failed\s+\S+::`),  // pytest "FAILED tests/x.py::test_fn"
		regexp.MustCompile(`(?i)\b\d+\s+failed\b`),  // pytest/jest "1 failed, 10 passed"
		regexp.MustCompile(`(?i)\berror\s+ts\d+\b`), // TypeScript "error TS2322"
		regexp.MustCompile(`(?i)\berror\[e\d+\]`),   // Rust "error[E0308]"
		regexp.MustCompile(`(?i)\bexit status 2\b`), // Go compiler/test build exit 2
	}

	// deterministicFailureMarkers identify deterministic build, compile, lint,
	// test assertion, or permanent authorization/configuration failures that
	// must NEVER be auto-retried.
	deterministicFailureMarkers = []string{
		"--- fail:",
		"fail\t",
		"failed tests/",
		"could not compile",
		"assertionerror",
		"assertion failed",
		"warning: data race",
		"data race",
		"panic:",
		"fatal error:",
		"syntax error",
		"compile error",
		"compilation failed",
		"build failed",
		"cannot use ",
		"undefined: ",
		"cannot find package",
		"does not implement",
		"imported and not used",
		"declared and not used",
		"type error",
		"typecheck failed",
		"test failed",
		"tests failed",
		"failed tests:",
		"no ci runner configured",
		"not exposed to this slice",
		"is no longer defined",
		"permission denied",
		"401 unauthorized",
		"403 forbidden",
		"404 not found",
		"http 401",
		"http 403",
		"http 404",
		"invalid checks.yaml",
	}

	runnerLostPatterns = []struct {
		needle string
		reason string
	}{
		{needle: "stopped responding", reason: "CI runner stopped responding"},
		{needle: "runner heartbeat timeout", reason: "CI runner heartbeat timeout"},
		{needle: "heartbeat timeout", reason: "worker heartbeat timeout"},
		{needle: "heartbeat expired", reason: "worker heartbeat expired"},
		{needle: "lost worker", reason: "CI worker lost"},
		{needle: "worker lost", reason: "CI worker lost"},
		{needle: "runner lost", reason: "CI runner lost"},
		{needle: "runner disconnected", reason: "CI runner disconnected"},
		{needle: "daemon disconnected", reason: "CI daemon disconnected"},
		{needle: "claim lapsed", reason: "CI runner claim lapsed"},
		{needle: "lease expired", reason: "CI runner lease expired"},
		{needle: "spot instance terminated", reason: "runner spot instance terminated"},
		{needle: "instance preempted", reason: "runner instance preempted"},
	}

	containerStartupPatterns = []struct {
		needle string
		reason string
	}{
		{needle: "container startup failed", reason: "container startup failure"},
		{needle: "container failed to start", reason: "container failed to start"},
		{needle: "failed to start container", reason: "failed to start container"},
		{needle: "failed to create container", reason: "failed to create container"},
		{needle: "oci runtime create failed", reason: "OCI runtime container create failure"},
		{needle: "oci runtime start failed", reason: "OCI runtime container start failure"},
		{needle: "oci runtime exec failed", reason: "OCI runtime exec failure"},
		{needle: "oci runtime error", reason: "OCI runtime error"},
		{needle: "error executing setns process", reason: "OCI container namespace setup failure"},
		{needle: "failed to pull image", reason: "container image pull failure"},
		{needle: "error pulling image", reason: "container image pull failure"},
		{needle: "imagepullbackoff", reason: "container image pull backoff"},
		{needle: "image pull backoff", reason: "container image pull backoff"},
		{needle: "toomanyrequests", reason: "container registry rate limit"},
		{needle: "cannot connect to the docker daemon", reason: "Docker daemon unavailable"},
		{needle: "docker daemon is not running", reason: "Docker daemon unavailable"},
		{needle: "sandbox creation failed", reason: "runner sandbox creation failure"},
		{needle: "failed to create sandbox", reason: "runner sandbox creation failure"},
		{needle: "containerd: ", reason: "containerd runtime error"},
		{needle: "database is locked", reason: "container runtime database lock contention"},
		{needle: "timeout waiting for lock", reason: "container runtime lock contention"},
	}

	externalCITimeoutPatterns = []struct {
		needle string
		reason string
	}{
		{needle: "waiting for required github actions checks to start", reason: "timed out waiting for required GitHub Actions checks to start"},
		{needle: "timed out waiting for external ci", reason: "timed out waiting for external CI to start"},
		{needle: "external ci failed to start", reason: "external CI failed to start"},
		{needle: "github actions workflow failed to start", reason: "GitHub Actions workflow failed to start"},
	}

	transientNetworkPatterns = []struct {
		needle string
		reason string
	}{
		{needle: "502 bad gateway", reason: "transient HTTP 502 Bad Gateway"},
		{needle: "503 service unavailable", reason: "transient HTTP 503 Service Unavailable"},
		{needle: "504 gateway timeout", reason: "transient HTTP 504 Gateway Timeout"},
		{needle: "500 internal server error", reason: "transient HTTP 500 Internal Server Error"},
		{needle: "http 502", reason: "transient HTTP 502 error"},
		{needle: "http 503", reason: "transient HTTP 503 error"},
		{needle: "http 504", reason: "transient HTTP 504 error"},
		{needle: "http 500", reason: "transient HTTP 500 error"},
		{needle: "status 502", reason: "transient HTTP 502 error"},
		{needle: "status 503", reason: "transient HTTP 503 error"},
		{needle: "status 504", reason: "transient HTTP 504 error"},
		{needle: "status code 502", reason: "transient HTTP 502 error"},
		{needle: "status code 503", reason: "transient HTTP 503 error"},
		{needle: "status code 504", reason: "transient HTTP 504 error"},
		{needle: "bad gateway", reason: "transient Bad Gateway error"},
		{needle: "service unavailable", reason: "transient Service Unavailable error"},
		{needle: "gateway timeout", reason: "transient Gateway Timeout error"},
		{needle: "429 too many requests", reason: "transient HTTP 429 rate limit"},
		{needle: "rate limit exceeded", reason: "transient API rate limit"},
		{needle: "connection reset by peer", reason: "transient network connection reset"},
		{needle: "connection refused", reason: "transient network connection refused"},
		{needle: "tls handshake timeout", reason: "transient TLS handshake timeout"},
		{needle: "i/o timeout", reason: "transient network I/O timeout"},
		{needle: "dial tcp", reason: "transient TCP dial failure"},
		{needle: "unexpected eof", reason: "transient unexpected EOF"},
		{needle: "temporary failure in name resolution", reason: "transient DNS resolution failure"},
		{needle: "no such host", reason: "transient DNS lookup failure"},
		{needle: "network is unreachable", reason: "transient network unreachable"},
	}
)

// ClassifyCheckRun classifies a CheckRun (plus optional persisted log tail) as
// either a transient infrastructure flake or a deterministic/non-retryable failure.
func ClassifyCheckRun(run *corev1.CheckRun, logTail string) FlakeClassification {
	if run == nil {
		return FlakeClassification{}
	}
	return ClassifyCheckFailure(run.GetStatus(), run.GetExitCode(), run.GetSummary(), logTail)
}

// ClassifyCheckFailure classifies a check failure by status, exit code, summary,
// and log output. Deterministic build/compile/test/config failures always return
// IsTransient=false so they fail fast without wasting CI capacity.
//
// For status="failed" (the user's command exited non-zero), transient network
// patterns are matched ONLY against the runner/server-authored summary, never
// against the user command's log output, so failing unit tests that print
// connection errors or 5xx responses never auto-retry.
func ClassifyCheckFailure(status string, _ int32, summary, logTail string) FlakeClassification {
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "failed" && status != "errored" {
		return FlakeClassification{}
	}
	summary = strings.TrimSpace(summary)
	logTail = strings.TrimSpace(logTail)
	combined := summary
	if logTail != "" {
		if combined != "" {
			combined += "\n" + logTail
		} else {
			combined = logTail
		}
	}
	if combined == "" {
		return FlakeClassification{}
	}
	combinedLower := strings.ToLower(combined)
	summaryLower := strings.ToLower(summary)

	// Unambiguous GitHub Actions hosted-runner acquisition failure (summary only,
	// checked before generic "<N> failed" regex because the wrapper summary includes
	// "(1/5 failed: ...)").
	if strings.Contains(summaryLower, "the job was not acquired by runner of type hosted") {
		return FlakeClassification{
			IsTransient: true,
			Category:    FlakeCategoryRunnerLost,
			Reason:      "GitHub hosted runner acquisition failed",
			MatchedRule: "github_hosted_runner_not_acquired",
		}
	}

	// Deterministic build/test/auth/config failures ALWAYS fail fast across
	// Go, pytest, jest/vitest, tsc, rustc, and config errors.
	for _, marker := range deterministicFailureMarkers {
		if strings.Contains(combinedLower, marker) {
			return FlakeClassification{}
		}
	}
	for _, re := range deterministicFailureRegexes {
		if re.MatchString(combined) {
			return FlakeClassification{}
		}
	}

	// External CI start timeout (runner/automation summary).
	if externalCIStartTimeoutRe.MatchString(combined) {
		return FlakeClassification{
			IsTransient: true,
			Category:    FlakeCategoryExternalCITimeout,
			Reason:      "timed out waiting for required external CI checks to start",
			MatchedRule: "external_ci_start_timeout_regex",
		}
	}
	for _, p := range externalCITimeoutPatterns {
		if strings.Contains(combinedLower, p.needle) {
			return FlakeClassification{
				IsTransient: true,
				Category:    FlakeCategoryExternalCITimeout,
				Reason:      p.reason,
				MatchedRule: p.needle,
			}
		}
	}

	// Runner lost / heartbeat timeout & container startup failures.
	infraScope := strings.ToLower(summary)
	if status == "errored" {
		infraScope = combinedLower
	}
	for _, p := range runnerLostPatterns {
		if strings.Contains(infraScope, p.needle) {
			return FlakeClassification{
				IsTransient: true,
				Category:    FlakeCategoryRunnerLost,
				Reason:      p.reason,
				MatchedRule: p.needle,
			}
		}
	}
	if serviceNotReadyRe.MatchString(infraScope) {
		return FlakeClassification{
			IsTransient: true,
			Category:    FlakeCategoryContainerStartup,
			Reason:      "service container readiness probe timed out",
			MatchedRule: "service_not_ready_regex",
		}
	}
	for _, p := range containerStartupPatterns {
		if strings.Contains(infraScope, p.needle) {
			return FlakeClassification{
				IsTransient: true,
				Category:    FlakeCategoryContainerStartup,
				Reason:      p.reason,
				MatchedRule: p.needle,
			}
		}
	}

	// Transient network / 5xx errors: for status="errored" inspect summary+logs;
	// for status="failed" inspect ONLY summary (never user command logTail).
	for _, p := range transientNetworkPatterns {
		if strings.Contains(infraScope, p.needle) {
			return FlakeClassification{
				IsTransient: true,
				Category:    FlakeCategoryTransientNetwork,
				Reason:      p.reason,
				MatchedRule: p.needle,
			}
		}
	}
	return FlakeClassification{}
}

// formatFlakeRetrySummary formats the summary stored on an automatically
// enqueued retry CheckRun so operators and clients see why it was retried.
func formatFlakeRetrySummary(retryNum, maxRetries int, failedRunID string, cls FlakeClassification) string {
	return fmt.Sprintf("auto-retry %d/%d after transient flake [category=%s from_run=%s]: %s",
		retryNum,
		maxRetries,
		cls.Category,
		strings.TrimSpace(failedRunID),
		cls.Reason,
	)
}

// dispatcherFlakeState associates configurable flake retry policy, lock,
// history, and a bounded async retry worker pool with a checkDispatcher (or a
// standalone CheckService when dispatcher is nil).
type dispatcherFlakeState struct {
	mu      sync.RWMutex
	policy  FlakeRetryPolicy
	tracker *FlakeRetryTracker
	locks   keylock.Locker
	extHook ExternalFlakeRetryHook

	asyncSem     chan struct{}
	asyncPending chan struct{}
	asyncWG      sync.WaitGroup
}

func newDispatcherFlakeState() *dispatcherFlakeState {
	return &dispatcherFlakeState{
		policy:       DefaultFlakeRetryPolicy(),
		tracker:      NewFlakeRetryTracker(512),
		asyncSem:     make(chan struct{}, flakeAsyncMaxConcurrency),
		asyncPending: make(chan struct{}, flakeAsyncMaxPending),
	}
}

// enqueueAsync runs fn on a bounded background goroutine without blocking the
// caller (e.g., the daemon Connect receive loop). Returns false if saturated.
func (st *dispatcherFlakeState) enqueueAsync(fn func()) bool {
	if st == nil || fn == nil {
		return false
	}
	select {
	case st.asyncPending <- struct{}{}:
	default:
		return false
	}
	st.asyncWG.Add(1)
	go func() {
		defer st.asyncWG.Done()
		defer func() { <-st.asyncPending }()
		st.asyncSem <- struct{}{}
		defer func() { <-st.asyncSem }()
		fn()
	}()
	return true
}

func (st *dispatcherFlakeState) waitAsync() {
	if st == nil {
		return
	}
	st.asyncWG.Wait()
}

var (
	dispatcherFlakeMu    sync.Mutex
	dispatcherFlakeByPtr = map[*checkDispatcher]*dispatcherFlakeState{}
)

// flakeStateForDispatcher returns the persistent state for a non-nil
// checkDispatcher. Entries are never silently cleared, so configured policies,
// trackers, and locks remain intact for the lifetime of the dispatcher.
func flakeStateForDispatcher(d *checkDispatcher) *dispatcherFlakeState {
	if d == nil {
		return nil
	}
	dispatcherFlakeMu.Lock()
	defer dispatcherFlakeMu.Unlock()
	if st, ok := dispatcherFlakeByPtr[d]; ok {
		return st
	}
	st := newDispatcherFlakeState()
	dispatcherFlakeByPtr[d] = st
	return st
}

// FlakeRetryController evaluates terminal failed/errored check runs and
// enqueues bounded automatic retries for classified transient infra flakes.
type FlakeRetryController struct {
	Checks      storage.CheckStore
	Changesets  storage.ChangesetStore
	Slices      storage.SliceStore
	Repository  storage.RepositoryStore
	ObjectStore ObjectStore
	Dispatcher  *checkDispatcher
	Policy      FlakeRetryPolicy
	Tracker     *FlakeRetryTracker
	// OnExternalRetry handles retrying non-CI (automation/external) checks.
	// When nil, non-CI checks are skipped so we never create unrunnable queued runs.
	OnExternalRetry ExternalFlakeRetryHook

	locks *keylock.Locker
}

// EvaluateAndRetry classifies run and, when eligible under Policy, enqueues a
// single bounded retry attempt and dispatches it.
func (c *FlakeRetryController) EvaluateAndRetry(ctx context.Context, run *corev1.CheckRun) (FlakeRetryResult, error) {
	var res FlakeRetryResult
	if c == nil || c.Checks == nil || c.Changesets == nil || c.Slices == nil || run == nil {
		res.SkipReason = "flake retry controller not configured"
		return res, nil
	}
	if c.Policy.MaxAutoRetries <= 0 {
		res.SkipReason = "flake auto-retry is disabled"
		return res, nil
	}

	logTail := c.readRunLogTail(ctx, run.GetId())
	cls := ClassifyCheckRun(run, logTail)
	res.Classification = cls
	if !cls.IsTransient {
		res.SkipReason = "failure classified as deterministic (non-transient)"
		return res, nil
	}

	if run.GetIsPreview() {
		res.SkipReason = "preview check runs are not auto-retried"
		return res, nil
	}

	lockKey := run.GetChangesetId() + "\x00" + run.GetPatchsetId() + "\x00" + run.GetCheckName()
	if c.locks != nil {
		unlock := c.locks.Lock(lockKey)
		defer unlock()
	}

	attempt := run.GetAttempt()
	if attempt < 1 {
		attempt = 1
	}

	// Enforce the durable per-patchset retry cap using both Attempt (persisted
	// in CheckStore across restarts) and in-memory tracker count.
	if int(attempt) > c.Policy.MaxAutoRetries {
		res.SkipReason = fmt.Sprintf("auto-retry cap reached (attempt %d, max auto-retries %d)", attempt, c.Policy.MaxAutoRetries)
		return res, nil
	}
	if c.Tracker != nil && c.Tracker.Count(run.GetChangesetId(), run.GetPatchsetId(), run.GetCheckName()) >= c.Policy.MaxAutoRetries {
		res.SkipReason = fmt.Sprintf("auto-retry cap reached (%d/%d)", c.Policy.MaxAutoRetries, c.Policy.MaxAutoRetries)
		return res, nil
	}

	cs, err := c.Changesets.Get(ctx, run.GetChangesetId())
	if err != nil {
		return res, err
	}
	if cs.GetStatus() != "draft" {
		res.SkipReason = fmt.Sprintf("changeset status is %q (not draft)", cs.GetStatus())
		return res, nil
	}
	if cs.GetCurrentPatchsetId() != run.GetPatchsetId() {
		res.SkipReason = "patchset has been superseded"
		return res, nil
	}
	patchset := patchsetByID(cs, run.GetPatchsetId())
	if patchset == nil {
		res.SkipReason = "patchset not found"
		return res, nil
	}
	slice, err := c.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if err != nil {
		return res, err
	}

	// Guard against duplicate retries if another attempt is already queued/running
	// or has a higher attempt number.
	existing, err := c.Checks.ListCheckRuns(ctx, cs.GetId(), patchset.GetId())
	if err != nil {
		return res, err
	}
	for _, r := range existing {
		if r == nil || r.GetIsPreview() || strings.TrimSpace(r.GetCheckName()) != strings.TrimSpace(run.GetCheckName()) {
			continue
		}
		if r.GetId() == run.GetId() {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(r.GetStatus()))
		if st == "queued" || st == "running" || r.GetAttempt() > run.GetAttempt() {
			res.SkipReason = "check already has an active or newer attempt"
			return res, nil
		}
	}

	if c.Policy.RequiredOnly && !c.isCheckRequired(ctx, cs, slice, patchset, run.GetCheckName()) {
		res.SkipReason = fmt.Sprintf("check %q is not required", run.GetCheckName())
		return res, nil
	}

	retryNum := int(attempt)
	retrySummary := formatFlakeRetrySummary(retryNum, c.Policy.MaxAutoRetries, run.GetId(), cls)

	provenance := strings.TrimSpace(run.GetProvenance())
	if provenance == "" {
		provenance = "ci"
	}

	var next *corev1.CheckRun
	if provenance == "ci" {
		if c.Dispatcher == nil {
			res.SkipReason = "check dispatcher not configured"
			return res, nil
		}
		daemonID, refusal := c.Dispatcher.pickDaemon(ctx, slice)
		if daemonID == "" || refusal != "" {
			res.SkipReason = firstNonEmptyString(refusal, "no eligible CI daemon available for retry")
			return res, nil
		}
		created, err := c.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
			ChangesetID:     cs.GetId(),
			PatchsetID:      patchset.GetId(),
			CheckName:       run.GetCheckName(),
			DaemonID:        daemonID,
			Provenance:      provenance,
			Status:          "queued",
			AutomationRunID: run.GetAutomationRunId(),
		})
		if err != nil {
			return res, err
		}
		if updated, detErr := c.Checks.SetCheckRunDetails(ctx, created.GetId(), storage.CheckRunDetails{
			Summary: retrySummary,
		}); detErr == nil && updated != nil {
			created = updated
		}
		next = created
		c.Dispatcher.handOut(ctx, daemonID)
	} else {
		// Never create an unrunnable queued check run for non-CI provenance when
		// no external retry hook is registered to execute it.
		if c.OnExternalRetry == nil {
			res.SkipReason = fmt.Sprintf("non-ci provenance %q has no external retry hook configured", provenance)
			return res, nil
		}
		extRun, err := c.OnExternalRetry(ctx, cs, patchset, run, cls)
		if err != nil {
			return res, err
		}
		next = extRun
	}

	rec := FlakeRetryRecord{
		ChangesetID:   cs.GetId(),
		PatchsetID:    patchset.GetId(),
		CheckName:     run.GetCheckName(),
		FailedRunID:   run.GetId(),
		RetryRunID:    next.GetId(),
		FailedAttempt: attempt,
		RetryAttempt:  next.GetAttempt(),
		RetryNumber:   retryNum,
		MaxRetries:    c.Policy.MaxAutoRetries,
		Category:      cls.Category,
		Reason:        cls.Reason,
		CreatedAt:     time.Now().UTC(),
	}
	if c.Tracker != nil {
		c.Tracker.Record(rec)
	}

	slog.Info("auto-retried flaky check run",
		"changeset_id", cs.GetId(),
		"patchset_id", patchset.GetId(),
		"check", run.GetCheckName(),
		"failed_run_id", run.GetId(),
		"retry_run_id", next.GetId(),
		"attempt", next.GetAttempt(),
		"category", cls.Category,
		"reason", cls.Reason,
	)

	res.Retried = true
	res.RetryRun = next
	res.Record = &rec
	return res, nil
}

func (c *FlakeRetryController) readRunLogTail(ctx context.Context, runID string) string {
	if c == nil || c.Checks == nil || strings.TrimSpace(runID) == "" {
		return ""
	}
	logs, err := c.Checks.ListCheckRunLogs(ctx, runID, 0)
	if err != nil || len(logs) == 0 {
		return ""
	}
	const maxTailBytes = 16 << 10
	var b strings.Builder
	start := len(logs)
	total := 0
	for i := len(logs) - 1; i >= 0; i-- {
		chunk := logs[i].GetChunk()
		total += len(chunk)
		start = i
		if total >= maxTailBytes {
			break
		}
	}
	for i := start; i < len(logs); i++ {
		b.WriteString(logs[i].GetChunk())
	}
	out := b.String()
	if len(out) > maxTailBytes {
		out = out[len(out)-maxTailBytes:]
	}
	return out
}

func (c *FlakeRetryController) isCheckRequired(
	ctx context.Context,
	cs *corev1.Changeset,
	slice *corev1.Slice,
	patchset *corev1.Patchset,
	checkName string,
) bool {
	checkName = strings.TrimSpace(checkName)
	if checkName == "" {
		return false
	}
	for _, req := range cs.GetSubmitRequirements().GetRequiredChecks() {
		if strings.TrimSpace(req) == checkName {
			return true
		}
	}
	for _, req := range patchset.GetSubmitRequirements().GetRequiredChecks() {
		if strings.TrimSpace(req) == checkName {
			return true
		}
	}
	if c.Repository != nil && c.ObjectStore != nil && cs != nil && patchset != nil {
		account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
		ref := strings.TrimSpace(cs.GetTargetRef())
		if ref == "" {
			ref = storage.DefaultTargetRef
		}
		if head, err := c.Repository.GetRef(ctx, ref); err == nil && head.GetCommitId() != "" {
			if rootTree, err := c.Repository.RootTreeForCommit(ctx, head.GetCommitId()); err == nil && rootTree != "" {
				changes := automations.ChangesFromPatchset(patchset)
				if required, err := automations.RequiredForChanges(ctx, TreeFiles{Repository: c.Repository, Objects: c.ObjectStore}, rootTree, account, ref, changes); err == nil {
					for _, name := range required {
						if name == checkName {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// maybeAutoRetryFlakyCheckAsync schedules bounded asynchronous flake evaluation
// so RunnerService.handleCheckRunUpdate never blocks the daemon Connect receive
// loop (preserving heartbeats and lease renewals).
func (s *RunnerService) maybeAutoRetryFlakyCheckAsync(ctx context.Context, failedRun *corev1.CheckRun) {
	if s == nil || failedRun == nil || s.Checks == nil || s.Changesets == nil || s.Slices == nil || s.dispatcher == nil {
		return
	}
	st := strings.ToLower(strings.TrimSpace(failedRun.GetStatus()))
	if st != "failed" && st != "errored" {
		return
	}
	state := flakeStateForDispatcher(s.dispatcher)
	if state == nil {
		return
	}
	bgCtx := context.WithoutCancel(ctx)
	scheduled := state.enqueueAsync(func() {
		evalCtx, cancel := context.WithTimeout(bgCtx, 30*time.Second)
		defer cancel()

		state.mu.RLock()
		policy := state.policy
		tracker := state.tracker
		extHook := state.extHook
		state.mu.RUnlock()

		ctrl := &FlakeRetryController{
			Checks:          s.Checks,
			Changesets:      s.Changesets,
			Slices:          s.Slices,
			Repository:      s.Repository,
			ObjectStore:     s.ObjectStore,
			Dispatcher:      s.dispatcher,
			Policy:          policy,
			Tracker:         tracker,
			OnExternalRetry: extHook,
			locks:           &state.locks,
		}
		if _, err := ctrl.EvaluateAndRetry(evalCtx, failedRun); err != nil {
			slog.Warn("flake auto-retry evaluation failed", "run_id", failedRun.GetId(), "changeset_id", failedRun.GetChangesetId(), "check", failedRun.GetCheckName(), "error", err)
		}
	})
	if !scheduled {
		slog.Warn("flake auto-retry queue saturated; skipping async evaluation", "run_id", failedRun.GetId(), "check", failedRun.GetCheckName())
	}
}

// maybeAutoRetryAutomationFlake evaluates a failed/errored automation check
// (for example, external GitHub Actions start timeout) and reruns the backing
// automation run via Engine.Rerun within the bounded flake retry policy.
func (s *AutomationRunService) maybeAutoRetryAutomationFlake(ctx context.Context, automationRunID string, failedCheck *corev1.CheckRun) {
	if s == nil || s.Engine == nil || s.Automations == nil || s.Checks == nil || s.Changesets == nil || s.Slices == nil || failedCheck == nil {
		return
	}
	st := strings.ToLower(strings.TrimSpace(failedCheck.GetStatus()))
	if st != "failed" && st != "errored" {
		return
	}
	if !ClassifyCheckRun(failedCheck, "").IsTransient {
		return
	}

	var disp *checkDispatcher
	if s.ChangesetService != nil {
		disp = s.ChangesetService.dispatcher
	}
	state := flakeStateForDispatcher(disp)
	if state == nil {
		state = newDispatcherFlakeState()
	}

	bgCtx := context.WithoutCancel(ctx)
	state.enqueueAsync(func() {
		evalCtx, cancel := context.WithTimeout(bgCtx, 30*time.Second)
		defer cancel()

		state.mu.RLock()
		policy := state.policy
		tracker := state.tracker
		state.mu.RUnlock()

		ctrl := &FlakeRetryController{
			Checks:     s.Checks,
			Changesets: s.Changesets,
			Slices:     s.Slices,
			Repository: s.Repository,
			Dispatcher: disp,
			Policy:     policy,
			Tracker:    tracker,
			locks:      &state.locks,
			OnExternalRetry: func(rctx context.Context, _ *corev1.Changeset, _ *corev1.Patchset, _ *corev1.CheckRun, _ FlakeClassification) (*corev1.CheckRun, error) {
				arun, err := s.Automations.GetAutomationRun(rctx, automationRunID)
				if err != nil {
					return nil, err
				}
				if !storage.AutomationRunFinal(arun.Status) {
					return nil, nil
				}
				if _, err := s.Engine.Rerun(rctx, *arun); err != nil {
					return nil, err
				}
				return nil, nil
			},
		}
		if disp != nil {
			ctrl.ObjectStore = disp.ObjectStore
		}
		if _, err := ctrl.EvaluateAndRetry(evalCtx, failedCheck); err != nil {
			slog.Warn("automation flake auto-retry failed", "automation_run_id", automationRunID, "check_run_id", failedCheck.GetId(), "check", failedCheck.GetCheckName(), "error", err)
		}
	})
}

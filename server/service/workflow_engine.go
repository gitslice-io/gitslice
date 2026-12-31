package service

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

const (
	// WorkflowProjectorName is the FileProjector checkpoint name for v2 workflows.
	WorkflowProjectorName    = "workflows_v2"
	workflowProjectorVersion = 3

	defaultDispatchTTL      = 90 * time.Second
	defaultHostedLeaseTTL   = 20 * time.Minute
	defaultRunnerLeaseTTL   = 3 * time.Minute
	defaultPendingHoldDur   = 30 * time.Second
	defaultCallbackTimeout  = 24 * time.Hour
	defaultQueueWaitTTL     = 2 * time.Hour
	defaultRetryBaseBackoff = 5 * time.Second
	defaultRetryMaxBackoff  = 60 * time.Second
)

// queuedRunDeadline computes the initial deadline for a newly queued run so
// runs waiting on a busy runner pool do not expire against their execution
// timeout before starting, while still bounding abandoned queued runs.
func queuedRunDeadline(now time.Time, execTimeout time.Duration) time.Time {
	waitTTL := defaultQueueWaitTTL
	if execTimeout > waitTTL {
		waitTTL = execTimeout
	}
	return now.Add(waitTTL)
}

// workflowRunExecutionTimeout returns the execution timeout for a root or child
// step run once it transitions from queued to running.
func workflowRunExecutionTimeout(wf workflowspec.CompiledWorkflow, stepKey string) time.Duration {
	if stepKey != "" {
		for _, st := range wf.Steps {
			if st.ID == stepKey && st.TimeoutMS > 0 {
				return time.Duration(st.TimeoutMS) * time.Millisecond
			}
		}
	}
	if wf.TimeoutMS > 0 {
		return time.Duration(wf.TimeoutMS) * time.Millisecond
	}
	return workflowspec.DefaultTimeout
}

// retryBackoff returns the bounded exponential backoff delay before dispatching
// the next automatic retry attempt after failedAttempt (1-indexed).
func (e *WorkflowEngine) retryBackoff(failedAttempt int) time.Duration {
	var base, maxBackoff time.Duration
	if e != nil {
		base = e.opts.RetryBaseBackoff
		maxBackoff = e.opts.RetryMaxBackoff
	}
	if base < 0 {
		return 0
	}
	if base == 0 {
		base = defaultRetryBaseBackoff
	}
	if maxBackoff <= 0 {
		maxBackoff = defaultRetryMaxBackoff
	}
	if maxBackoff < base {
		maxBackoff = base
	}
	shift := failedAttempt - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 6 {
		shift = 6
	}
	d := base << shift
	if d > maxBackoff || d < 0 {
		return maxBackoff
	}
	return d
}

// WorkflowEngineStores holds persistence dependencies for WorkflowEngine.
type WorkflowEngineStores struct {
	Auth          storage.AuthStore
	Workflows     storage.WorkflowV2Store
	Changesets    storage.ChangesetStore
	Slices        storage.SliceStore
	Repository    storage.RepositoryStore
	Issues        storage.IssueStore
	Runners       storage.RunnerStore
	Projectors    storage.ProjectorStore
	Notifications storage.NotificationStore
	CodeIntel     *CodeIntelService
	Objects       ObjectStore
}

// WorkflowEngineOptions configures hosted dispatch, capability signing, outbound
// SSRF policy, and scale-to-zero Doorbell alarm coordination.
type WorkflowEngineOptions struct {
	DispatchURL         string
	CallbackBaseURL     string
	DispatchSecret      string
	TokenKey            []byte
	AllowPrivateTargets bool
	OutboundPolicy      outbound.Policy
	WebBaseURL          string
	Doorbell            *doorbell.Client
	Watch               *notification.WatchHub
	EmitEvent           func(ctx context.Context, ev storage.Event) error
	NudgeDispatcher     func()
	RetryBaseBackoff    time.Duration
	RetryMaxBackoff     time.Duration
}

// WorkflowEngine orchestrates Gitslice v2 workflows, check requirement sets,
// strict trust-class placement, hosted/runner/server execution, multi-step
// pipelines, PK-fenced deadline scheduling, and downstream completion events.
type WorkflowEngine struct {
	stores WorkflowEngineStores
	opts   WorkflowEngineOptions

	tree   TreeFiles
	alarms *workflows.AlarmCoordinator

	mu             sync.RWMutex
	runnerSvc      *RunnerService
	httpClient     *http.Client
	alarmsSeeded   bool
	doorbellSeeded bool
	alarmsFloor    int64
}

// NewWorkflowEngine builds a clean v2 workflow execution engine.
func NewWorkflowEngine(stores WorkflowEngineStores, opts WorkflowEngineOptions) *WorkflowEngine {
	opts.DispatchURL = strings.TrimRight(strings.TrimSpace(opts.DispatchURL), "/")
	opts.CallbackBaseURL = strings.TrimRight(strings.TrimSpace(opts.CallbackBaseURL), "/")
	opts.DispatchSecret = strings.TrimSpace(opts.DispatchSecret)
	opts.WebBaseURL = strings.TrimRight(strings.TrimSpace(opts.WebBaseURL), "/")
	if len(opts.TokenKey) == 0 && opts.DispatchSecret != "" {
		sum := sha256.Sum256([]byte("gitslice-wf-v2-token:" + opts.DispatchSecret))
		opts.TokenKey = sum[:]
	}
	if len(opts.TokenKey) == 0 {
		sum := sha256.Sum256([]byte("gitslice-wf-v2-dev-token"))
		opts.TokenKey = sum[:]
	}
	return &WorkflowEngine{
		stores: stores,
		opts:   opts,
		tree:   TreeFiles{Repository: stores.Repository, Objects: stores.Objects},
		alarms: workflows.NewAlarmCoordinator(nil),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// SetRunnerService attaches the unified RunnerService for push assignment and cancel delivery.
func (e *WorkflowEngine) SetRunnerService(r *RunnerService) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.runnerSvc = r
	e.mu.Unlock()
}

// SetDoorbell updates the Doorbell client used for runner wake-ups and SchedulerAlarm coordination.
func (e *WorkflowEngine) SetDoorbell(bell *doorbell.Client) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.opts.Doorbell = bell
	e.mu.Unlock()
}

// SetWatchHub wires real-time WatchHub notifications from engine transitions.
func (e *WorkflowEngine) SetWatchHub(w *notification.WatchHub) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.opts.Watch = w
	e.mu.Unlock()
}

// SetCodeIntel wires CodeIntelService for staged SCIP promotion on fenced run success.
func (e *WorkflowEngine) SetCodeIntel(ci *CodeIntelService) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stores.CodeIntel = ci
	e.mu.Unlock()
}

// HasHostedDispatcher reports whether Cloudflare hosted worker/bash dispatch is configured.
func (e *WorkflowEngine) HasHostedDispatcher() bool {
	if e == nil {
		return false
	}
	return e.opts.DispatchURL != "" && e.opts.DispatchSecret != ""
}

// TokenKey returns the HMAC key used for centrally minted operation-scoped run capability tokens.
func (e *WorkflowEngine) TokenKey() []byte {
	if e == nil {
		return nil
	}
	return e.opts.TokenKey
}

// DispatchSecret returns the shared secret validating StartRun / StartCallback calls.
func (e *WorkflowEngine) DispatchSecret() string {
	if e == nil {
		return ""
	}
	return e.opts.DispatchSecret
}

// CallbackBaseURL returns the base URL for external async callback URLs.
func (e *WorkflowEngine) CallbackBaseURL() string {
	if e == nil {
		return ""
	}
	if e.opts.CallbackBaseURL != "" {
		return e.opts.CallbackBaseURL
	}
	return e.opts.DispatchURL
}

// Doorbell returns the configured Doorbell client (may be nil).
func (e *WorkflowEngine) Doorbell() *doorbell.Client {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.opts.Doorbell
}

// MayHaveWorkflows implements events.Workflows.
func (e *WorkflowEngine) MayHaveWorkflows(_ context.Context) bool {
	return e != nil && e.stores.Workflows != nil
}

// ensureAlarmsSeeded initializes both the local AlarmCoordinator and Doorbell
// SchedulerAlarm DO strictly above persisted scheduler_watermarks / claims so
// restarts and Doorbell cutovers never collide with previously fenced sequences.
func (e *WorkflowEngine) ensureAlarmsSeeded(ctx context.Context, force bool) int64 {
	if e == nil {
		return 0
	}
	e.mu.RLock()
	seeded := e.alarmsSeeded
	floor := e.alarmsFloor
	e.mu.RUnlock()
	if !seeded || force {
		if e.stores.Workflows != nil {
			qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			dbFloor, err := e.stores.Workflows.MaxSchedulerAlarmSeq(qctx)
			cancel()
			if err == nil {
				e.mu.Lock()
				if dbFloor > e.alarmsFloor {
					e.alarmsFloor = dbFloor
				}
				floor = e.alarmsFloor
				e.alarmsSeeded = true
				if force {
					e.doorbellSeeded = false
				}
				e.mu.Unlock()
				if floor > 0 {
					e.alarms.SeedNextPendingSeq(floor)
				}
			}
		}
	}
	return floor
}

func (e *WorkflowEngine) noteAlarmSeq(seq int64) {
	if e == nil || seq <= 0 {
		return
	}
	e.mu.Lock()
	if seq > e.alarmsFloor {
		e.alarmsFloor = seq
	}
	e.mu.Unlock()
	e.alarms.SeedNextPendingSeq(seq)
}

func (e *WorkflowEngine) reseedAlarms(ctx context.Context) int64 {
	floor := e.ensureAlarmsSeeded(ctx, true)
	if bell := e.Doorbell(); bell != nil && floor > 0 {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := bell.SeedAlarm(sctx, floor)
		cancel()
		if err == nil {
			e.mu.Lock()
			e.doorbellSeeded = true
			e.mu.Unlock()
		}
	}
	return floor
}

// preArmAlarm executes Phase 1 of the scale-to-zero scheduler alarm protocol.
func (e *WorkflowEngine) preArmAlarm(ctx context.Context, wakeAt time.Time) (int64, error) {
	if e == nil || wakeAt.IsZero() {
		return 0, nil
	}
	floor := e.ensureAlarmsSeeded(ctx, false)
	bell := e.Doorbell()
	if bell != nil {
		e.mu.RLock()
		dbellSeeded := e.doorbellSeeded
		curFloor := e.alarmsFloor
		e.mu.RUnlock()
		if !dbellSeeded && curFloor > 0 {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			serr := bell.SeedAlarm(sctx, curFloor)
			cancel()
			if serr == nil {
				e.mu.Lock()
				e.doorbellSeeded = true
				e.mu.Unlock()
			}
		}
		seq, _, err := bell.PreArmAlarm(ctx, wakeAt, defaultPendingHoldDur)
		if err == nil && seq <= floor && floor > 0 {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = bell.SeedAlarm(sctx, floor)
			cancel()
			seq, _, err = bell.PreArmAlarm(ctx, wakeAt, defaultPendingHoldDur)
		}
		if err != nil {
			slog.WarnContext(ctx, "doorbell pre-arm alarm failed; falling back to local coordinator", "error", err)
		} else {
			e.noteAlarmSeq(seq)
			return seq, nil
		}
	}
	seq, _ := e.alarms.PreArm(wakeAt, defaultPendingHoldDur)
	e.noteAlarmSeq(seq)
	return seq, nil
}

// resolveAlarm executes Phase 3 of the scale-to-zero scheduler alarm protocol.
func (e *WorkflowEngine) resolveAlarm(ctx context.Context, pendingSeq int64, committed bool, wakeAt time.Time) {
	if e == nil || pendingSeq <= 0 {
		return
	}
	bell := e.Doorbell()
	if bell != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := bell.ResolveAlarm(rctx, pendingSeq, committed, wakeAt); err != nil {
			slog.WarnContext(rctx, "doorbell resolve alarm failed", "pending_seq", pendingSeq, "error", err)
			e.alarms.Resolve(pendingSeq, committed, wakeAt)
		}
		return
	}
	e.alarms.Resolve(pendingSeq, committed, wakeAt)
}

// Drain implements events.Workflows: dispatches queued runs and sweeps expired leases/schedules.
func (e *WorkflowEngine) Drain(ctx context.Context) {
	if e == nil || e.stores.Workflows == nil {
		return
	}
	if e.HasHostedDispatcher() {
		if runs, err := e.stores.Workflows.ListHostedDispatchableRuns(ctx, 20); err == nil {
			for _, r := range runs {
				_ = e.DispatchRun(ctx, r)
			}
		}
	}
	_, _ = e.HandleSchedulerTick(ctx, workflows.TickRequest{})
}

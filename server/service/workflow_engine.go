package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

const (
	// WorkflowProjectorName is the FileProjector checkpoint name for v2 workflows.
	WorkflowProjectorName    = "workflows_v2"
	workflowProjectorVersion = 3

	defaultDispatchTTL     = 90 * time.Second
	defaultHostedLeaseTTL  = 20 * time.Minute
	defaultRunnerLeaseTTL  = 3 * time.Minute
	defaultPendingHoldDur  = 30 * time.Second
	defaultCallbackTimeout = 24 * time.Hour
	defaultQueueWaitTTL    = 2 * time.Hour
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

// FanOut implements events.Workflows: routes durable repository/changeset/issue/completion
// events to matching v2 workflows and evaluates check requirement sets for changeset patchsets.
func (e *WorkflowEngine) FanOut(ctx context.Context, event storage.Event, entities storage.EventEntities, envelope []byte) error {
	if e == nil || e.stores.Workflows == nil || e.stores.Repository == nil {
		return nil
	}
	// Targeted single-workflow triggers (manual, schedule, webhook) are dispatched
	// exclusively by their dedicated entrypoints with role/confirmation/signature
	// enforcement and must NEVER be broadcast-fanned out across an account.
	switch strings.TrimSpace(event.Kind) {
	case "manual", "schedule", "webhook":
		return nil
	}
	account := strings.TrimSpace(event.AccountID)
	if account == "" && entities.Changeset != nil && entities.Changeset.GetAuthoringSlice() != nil {
		account = strings.TrimSpace(entities.Changeset.GetAuthoringSlice().GetAccount())
	}
	if account == "" {
		return nil
	}

	// Ensure a matching workflow_events row exists for FK integrity.
	wfEvent := storage.WorkflowEventRecord{
		ID:             event.ID,
		AccountID:      account,
		Kind:           event.Kind,
		RootEventID:    event.ID,
		CausalDepth:    0,
		TrustLevel:     "trusted",
		ActorSubjectID: event.ActorSubjectID,
		ChangesetID:    event.ChangesetID,
		PatchsetID:     event.PatchsetID,
		CommitID:       event.CommitID,
		TargetRef:      event.TargetRef,
		TagName:        event.TagName,
		SliceID:        event.SliceID,
		IssueID:        event.IssueID,
		PayloadJSON:    string(envelope),
		CreatedAt:      event.CreatedAt,
	}
	if len(event.ChangedPaths) > 0 {
		if raw, err := json.Marshal(event.ChangedPaths); err == nil {
			wfEvent.ChangedPathsJSON = string(raw)
		}
	}
	if wfEvent.ID == "" {
		id, _ := objectid.RandomID("wev")
		wfEvent.ID = id
		wfEvent.RootEventID = id
	}
	if entities.Changeset != nil && entities.Slice != nil && e.stores.Auth != nil {
		actor := event.ActorSubjectID
		if actor == "" {
			actor = entities.Changeset.GetAuthor()
		}
		az := authz.New(e.stores.Auth)
		allowedAuto, err := az.AllowsPublicSliceAutoCompute(ctx, actor, entities.Changeset.GetAuthor(), entities.Slice)
		if err == nil && !allowedAuto {
			wfEvent.TrustLevel = "external"
		} else if az.Authorize(ctx, actor, entities.Slice, authz.ActionUseSecrets) != nil {
			wfEvent.TrustLevel = "secretless"
		}
		// Non-admin patchsets touching sensitive CI config/Dockerfile paths run secretless until an admin allows secrets.
		if wfEvent.TrustLevel == "trusted" && e.stores.Repository != nil && az.AuthorizeAccount(ctx, actor, account, authz.ActionAdmin) != nil {
			ps := currentPatchset(entities.Changeset)
			if wfEvent.PatchsetID != "" {
				for _, cand := range entities.Changeset.GetPatchsets() {
					if cand != nil && cand.GetId() == wfEvent.PatchsetID {
						ps = cand
						break
					}
				}
			}
			if ps != nil {
				headCommitID, _ := targetRefHeadCommitID(ctx, e.stores.Repository, entities.Changeset)
				if headCommitID == "" {
					headCommitID = ps.GetBaseCommitId()
				}
				if touched, serr := patchsetTouchedSensitiveCIPathAt(ctx, e.stores.Repository, headCommitID, ps); serr == nil && touched != "" {
					wfEvent.TrustLevel = "secretless"
				}
			}
		}
		if wfEvent.TrustLevel != "trusted" && entities.Changeset.GetId() != "" && wfEvent.PatchsetID != "" {
			if _, serr := e.stores.Workflows.GetPatchsetSecretAllowance(ctx, entities.Changeset.GetId(), wfEvent.PatchsetID); serr == nil {
				wfEvent.TrustLevel = "trusted"
			}
		}
	}
	// Persist deduplicated workflow event (idempotent on event ID).
	dedupeKey := "evt:" + wfEvent.ID
	effectiveEventID, _, err := e.stores.Workflows.IngestDeduplicatedEvent(ctx, wfEvent, "", "platform_event", dedupeKey, 24*time.Hour)
	if err != nil {
		return err
	}
	wfEvent.ID = effectiveEventID

	// For changeset patchset events, evaluate immutable ValidationSubject & CheckRequirementSet first.
	if (event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated) &&
		entities.Changeset != nil && entities.Slice != nil {
		var ps *corev1.Patchset
		if event.PatchsetID != "" {
			for _, candidate := range entities.Changeset.GetPatchsets() {
				if candidate != nil && candidate.GetId() == event.PatchsetID {
					ps = candidate
					break
				}
			}
		}
		if ps == nil {
			ps = currentPatchset(entities.Changeset)
		}
		if ps != nil {
			if err := e.EvaluateValidationSubject(ctx, entities.Changeset, entities.Slice, ps, wfEvent); err != nil {
				slog.WarnContext(ctx, "evaluate validation subject failed", "changeset_id", entities.Changeset.GetId(), "patchset_id", ps.GetId(), "error", err)
			}
		}
	}

	// Route non-check (and post-submit / tag / issue / completion) workflows from projected catalog.
	defs, err := e.stores.Workflows.ListWorkflowDefinitionsByEvent(ctx, account, event.Kind)
	if err != nil {
		return err
	}
	var extraEventKinds []string
	if event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated {
		extraEventKinds = append(extraEventKinds, "changeset")
	}
	if event.Kind == storage.EventChangesetSubmitted {
		extraEventKinds = append(extraEventKinds, "push")
	}
	if len(extraEventKinds) > 0 {
		seen := make(map[string]bool, len(defs))
		for _, d := range defs {
			seen[d.WorkflowID] = true
		}
		for _, kind := range extraEventKinds {
			if extraDefs, cerr := e.stores.Workflows.ListWorkflowDefinitionsByEvent(ctx, account, kind); cerr == nil && len(extraDefs) > 0 {
				for _, d := range extraDefs {
					if !seen[d.WorkflowID] {
						seen[d.WorkflowID] = true
						defs = append(defs, d)
					}
				}
			}
		}
	}
	if len(defs) == 0 {
		return nil
	}

	targetRef := strings.TrimSpace(event.TargetRef)
	if targetRef == "" {
		if resolved, rerr := resolveAccountTargetRef(ctx, e.stores.Auth, account, ""); rerr == nil && resolved != "" {
			targetRef = resolved
		} else {
			targetRef = storage.DefaultTargetRef
		}
	}
	headCommit := strings.TrimSpace(event.CommitID)
	if headCommit == "" {
		if head, herr := e.stores.Repository.GetRef(ctx, targetRef); herr == nil && head != nil {
			headCommit = head.GetCommitId()
		}
	}

	// Gate external public-slice proposals before dispatching non-check workflows on any changeset.* event.
	if strings.HasPrefix(event.Kind, "changeset.") &&
		wfEvent.TrustLevel == "external" && entities.Changeset != nil {
		psID := firstNonEmptyString(wfEvent.PatchsetID, entities.Changeset.GetCurrentPatchsetId())
		_, ciErr := e.stores.Workflows.GetPatchsetCIAllowance(ctx, entities.Changeset.GetId(), psID)
		_, secErr := e.stores.Workflows.GetPatchsetSecretAllowance(ctx, entities.Changeset.GetId(), psID)
		if ciErr != nil && secErr != nil {
			return nil
		}
	}

	var boundSubjectID, boundReqSetID string
	if entities.Changeset != nil && (event.Kind == storage.EventChangesetMirrored || event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated) {
		psID := firstNonEmptyString(wfEvent.PatchsetID, entities.Changeset.GetCurrentPatchsetId())
		if psID != "" {
			if subj, serr := e.stores.Workflows.GetValidationSubjectByPatchset(ctx, entities.Changeset.GetId(), psID); serr == nil {
				boundSubjectID = subj.ID
				boundReqSetID = subj.ActiveRequirementSetID
			}
		}
	}

	for _, def := range defs {
		if !def.Enabled {
			continue
		}
		rev, err := e.stores.Workflows.GetRevision(ctx, def.CurrentRevisionDigest)
		if err != nil {
			continue
		}
		var wf workflowspec.CompiledWorkflow
		if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
			continue
		}
		// Pre-submit check producers for changeset.created/updated are handled atomically inside EvaluateValidationSubject.
		if (event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated) && len(wf.Checks) > 0 {
			continue
		}
		if !workflowMatchesEvent(wf, event, entities) {
			continue
		}
		if _, err := e.LaunchWorkflowForEvent(ctx, wf, def, rev, wfEvent, boundSubjectID, boundReqSetID, headCommit, targetRef, nil, false, "", ""); err != nil {
			slog.WarnContext(ctx, "launch workflow for event failed", "workflow_id", wf.ID, "event_id", wfEvent.ID, "error", err)
		}
	}
	return nil
}

// EvaluateValidationSubject snapshots the immutable ValidationSubject and
// CheckRequirementSet at landed HEAD policy commit, evaluates semantic carryover
// and existing evidence, and launches check-producing workflows.
func (e *WorkflowEngine) EvaluateValidationSubject(
	ctx context.Context,
	cs *corev1.Changeset,
	slice *corev1.Slice,
	patchset *corev1.Patchset,
	wfEvent storage.WorkflowEventRecord,
) error {
	if e == nil || e.stores.Workflows == nil || e.stores.Repository == nil || cs == nil || slice == nil || patchset == nil {
		return nil
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return nil
	}
	// Never evaluate or dispatch checks for an already-superseded patchset.
	if curID := strings.TrimSpace(cs.GetCurrentPatchsetId()); curID != "" && patchset.GetId() != curID {
		return nil
	}
	// Cancel older open runs on superseded patchsets of this changeset.
	if canceledIDs, err := e.stores.Workflows.CancelOpenRunsForChangesetBeforePatchset(ctx, cs.GetId(), patchset.GetId()); err == nil {
		for _, rid := range canceledIDs {
			e.notifyRunCanceled(ctx, account, rid, "superseded")
		}
	}
	_ = e.stores.Workflows.SupersedeValidationSubjectsForChangeset(ctx, cs.GetId(), patchset.GetId())

	targetRef := strings.TrimSpace(cs.GetTargetRef())
	if targetRef == "" {
		if resolved, rerr := resolveAccountTargetRef(ctx, e.stores.Auth, account, ""); rerr == nil && resolved != "" {
			targetRef = resolved
		} else {
			targetRef = storage.DefaultTargetRef
		}
	}
	headCommitID := ""
	if head, err := e.stores.Repository.GetRef(ctx, targetRef); err == nil && head != nil {
		headCommitID = head.GetCommitId()
	}
	if headCommitID == "" {
		headCommitID = strings.TrimSpace(patchset.GetBaseCommitId())
	}
	headTreeID := ""
	if headCommitID != "" {
		headTreeID, _ = e.stores.Repository.RootTreeForCommit(ctx, headCommitID)
	}

	// Create or load ValidationSubject for this patchset.
	subjID, _ := objectid.RandomID("vsub")
	subj, err := e.stores.Workflows.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
		ID:           subjID,
		AccountID:    account,
		SliceID:      slice.GetId(),
		SubjectKind:  "patchset",
		SubjectKey:   cs.GetId() + ":" + patchset.GetId(),
		ChangesetID:  cs.GetId(),
		PatchsetID:   patchset.GetId(),
		BaseCommitID: patchset.GetBaseCommitId(),
		ResultTreeID: patchset.GetResultTreeId(),
		Status:       "active",
	})
	if err != nil {
		return err
	}

	// Compile governing folders from landed HEAD tree along every changed path's folder spine.
	changedPaths := collectPatchsetEditedPaths(patchset)
	if len(changedPaths) == 0 {
		changedPaths = append([]string(nil), patchset.GetChangedPaths()...)
	}
	folderSet := map[string]struct{}{}
	for _, p := range changedPaths {
		for _, dir := range gitslicecfg.FolderSpine(account, p) {
			folderSet[dir] = struct{}{}
		}
	}
	if len(folderSet) == 0 && slice.GetDefinition() != nil {
		for _, inc := range slice.GetDefinition().GetIncludedPaths() {
			for _, dir := range gitslicecfg.FolderSpine(account, inc+"/_") {
				folderSet[dir] = struct{}{}
			}
		}
	}
	folders := make([]string, 0, len(folderSet))
	for dir := range folderSet {
		folders = append(folders, dir)
	}
	sort.Strings(folders)

	// Evaluate hot-file merge rules (recheck / regenerate) on merged/restacked patchsets.
	mergeEval, _ := evaluateMergedPatchsetRules(ctx, e.stores.Repository, e.stores.Objects, cs, patchset)
	regenForced := map[string]bool{}
	for _, n := range mergeEval.RegenerateCheckNames() {
		if n = strings.TrimSpace(n); n != "" {
			regenForced[n] = true
		}
	}
	recheckForced := map[string]bool{}
	for _, n := range mergeEval.RecheckChecks {
		if n = strings.TrimSpace(n); n != "" {
			recheckForced[n] = true
		}
	}
	forcedChecks := map[string]bool{}
	for n := range recheckForced {
		forcedChecks[n] = true
	}
	for n := range regenForced {
		forcedChecks[n] = true
	}
	hasPendingRegen := len(regenForced) > 0

	type compiledProducer struct {
		wf            workflowspec.CompiledWorkflow
		revDigest     string
		defaultInputs map[string]string
		check         workflowspec.CompiledCheck
		matches       bool
		shouldLaunch  bool
		forceRun      bool
	}
	producersByCheck := map[string]compiledProducer{}
	var configErrors []string
	var policyParts []string

	for _, dir := range folders {
		cf, loadErr := workflowspec.LoadFolder(ctx, e.tree, headTreeID, account, dir, workflowspec.ErrNotFound)
		if loadErr != nil {
			configErrors = append(configErrors, fmt.Sprintf("%s: %v", dir, loadErr))
			continue
		}
		if cf == nil {
			continue
		}
		for _, prob := range cf.Problems {
			configErrors = append(configErrors, fmt.Sprintf("%s: %s", prob.File, prob.Message))
		}
		wfNames := make([]string, 0, len(cf.Workflows))
		for k := range cf.Workflows {
			wfNames = append(wfNames, k)
		}
		sort.Strings(wfNames)
		for _, name := range wfNames {
			wf := cf.Workflows[name]
			if !wf.Enabled {
				continue
			}
			wfRegen := regenForced[wf.ID] || regenForced[wf.LocalName]
			wfRecheck := recheckForced[wf.ID] || recheckForced[wf.LocalName]
			wfForced := wfRegen || wfRecheck
			if len(wf.Checks) == 0 && !wfForced {
				continue
			}
			var (
				defaultInputs map[string]string
				pinsJSON      string
			)
			if wf.ExecutorKind == workflowspec.ExecutorUses && wf.Uses != nil {
				if expandedWF, pins, tplInputs, terr := e.expandUsesWorkflow(ctx, wf, headCommitID, headTreeID); terr == nil {
					wf = expandedWF
					defaultInputs = tplInputs
					if len(pins) > 0 {
						if pinsBytes, merr := json.Marshal(pins); merr == nil {
							pinsJSON = string(pinsBytes)
						}
					}
				}
			}
			revDigest := workflowspec.ComputeRevisionDigest(&wf)
			wf.RevisionDigest = revDigest
			specBytes, _ := json.Marshal(wf)
			_ = e.stores.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
				RevisionDigest:   revDigest,
				AccountID:        account,
				WorkflowID:       wf.ID,
				CompiledSpecJSON: string(specBytes),
				AuthorityDigest:  computeWorkflowAuthorityDigest(&wf, slice.GetId(), slice.GetDefinition().GetVersion(), ""),
				TemplatePinsJSON: pinsJSON,
			})
			matches := workflowMatchesPaths(wf, changedPaths)
			launchNow := workflowTriggersOnEventKind(wf, wfEvent.Kind)
			if len(wf.Checks) == 0 && wfForced {
				chk := workflowspec.CompiledCheck{
					Key:          wf.ID,
					LocalName:    wf.LocalName,
					ProducerMode: workflowspec.ProducerWorkflow,
					Required:     true,
					LocalCI:      workflowspec.LocalCIOff,
				}
				// When regeneration is pending on this merged patchset, run regenerate
				// workflows first; recheck workflows run on the resulting submit_regenerate patchset.
				shouldLaunch := true
				if hasPendingRegen && !wfRegen {
					shouldLaunch = false
				}
				producersByCheck[chk.Key] = compiledProducer{
					wf:            wf,
					revDigest:     revDigest,
					defaultInputs: defaultInputs,
					check:         chk,
					matches:       true,
					shouldLaunch:  shouldLaunch,
					forceRun:      true,
				}
				policyParts = append(policyParts, chk.Key+"="+revDigest)
				continue
			}
			cKeys := make([]string, 0, len(wf.Checks))
			for ck := range wf.Checks {
				cKeys = append(cKeys, ck)
			}
			sort.Strings(cKeys)
			for _, ck := range cKeys {
				chk := wf.Checks[ck]
				isRegen := wfRegen || regenForced[chk.Key] || regenForced[chk.LocalName]
				isRecheck := wfRecheck || recheckForced[chk.Key] || recheckForced[chk.LocalName]
				isForced := isRegen || isRecheck
				if isForced {
					chk.Required = true
				}
				shouldLaunch := launchNow || isForced
				if hasPendingRegen && !isRegen {
					shouldLaunch = false
				}
				producersByCheck[chk.Key] = compiledProducer{
					wf:            wf,
					revDigest:     revDigest,
					defaultInputs: defaultInputs,
					check:         chk,
					matches:       matches || isForced,
					shouldLaunch:  shouldLaunch,
					forceRun:      isForced,
				}
				policyParts = append(policyParts, chk.Key+"="+revDigest)
			}
		}
	}

	sort.Strings(policyParts)
	pSum := sha256.Sum256([]byte(strings.Join(policyParts, "\n")))
	policyDigest := "sha256:" + hex.EncodeToString(pSum[:])

	evalStatus := "ok"
	errMsg := ""
	if len(configErrors) > 0 {
		evalStatus = "config_error"
		errMsg = strings.Join(configErrors, "; ")
	}

	checkKeys := make([]string, 0, len(producersByCheck))
	for ck := range producersByCheck {
		checkKeys = append(checkKeys, ck)
	}
	sort.Strings(checkKeys)

	reqs := make([]storage.CheckRequirementRecord, 0, len(producersByCheck))
	for _, ck := range checkKeys {
		prod := producersByCheck[ck]
		appl := "applicable"
		applReason := ""
		if !prod.matches {
			appl = "not_applicable"
			applReason = "changed paths do not match workflow trigger paths"
		}
		reqs = append(reqs, storage.CheckRequirementRecord{
			CheckKey:               prod.check.Key,
			ProducerWorkflowID:     prod.wf.ID,
			ProducerRevisionDigest: prod.revDigest,
			ProducerMode:           string(prod.check.ProducerMode),
			ProducerStepID:         prod.check.ProducerStepID,
			Required:               prod.check.Required,
			LocalCI:                string(prod.check.LocalCI),
			Applicability:          appl,
			ApplicabilityReason:    applReason,
		})
	}

	var reqSetID string
	reusedReqSet := false
	if subj.ActiveRequirementSetID != "" {
		if existingSet, existingReqs, rerr := e.stores.Workflows.GetRequirementSet(ctx, subj.ActiveRequirementSetID); rerr == nil &&
			existingSet.PolicyCommitID == headCommitID &&
			existingSet.PolicyDigest == policyDigest &&
			existingSet.EvaluationStatus == evalStatus &&
			existingSet.ErrorMessage == errMsg &&
			requirementSetsEqual(existingReqs, reqs) {
			reqSetID = existingSet.ID
			reusedReqSet = true
		}
	}
	if !reusedReqSet {
		reqSetID, _ = objectid.RandomID("rset")
		for i := range reqs {
			reqs[i].RequirementSetID = reqSetID
		}
		reqSet := storage.CheckRequirementSetRecord{
			ID:                   reqSetID,
			SubjectID:            subj.ID,
			PolicyCommitID:       headCommitID,
			PolicyDigest:         policyDigest,
			EvaluationGeneration: subj.ActiveGeneration + 1,
			EvaluationStatus:     evalStatus,
			ErrorMessage:         errMsg,
		}
		if err := e.stores.Workflows.CreateRequirementSet(ctx, reqSet, reqs); err != nil {
			return err
		}
	}
	if evalStatus != "ok" {
		return nil
	}

	// Gate external contributor auto-compute on public slices unless approved via ApprovePatchsetCI or AllowPatchsetSecrets.
	if wfEvent.TrustLevel == "external" {
		_, ciErr := e.stores.Workflows.GetPatchsetCIAllowance(ctx, cs.GetId(), patchset.GetId())
		_, secErr := e.stores.Workflows.GetPatchsetSecretAllowance(ctx, cs.GetId(), patchset.GetId())
		if ciErr != nil && secErr != nil {
			// Leave verdicts pending until a maintainer approves CI.
			return nil
		}
	}

	// Precompute mechanical rebase diff for semantic carryover (C6) when patchset is a server merge/restack.
	var (
		isMechanicalRebase  bool
		prevRebaseSubjID    string
		prevRebaseTreeID    string
		changedBetweenBases []string
	)
	if isMergedPatchsetKind(patchset.GetKind()) && patchset.GetKind() != storage.SubmitRegenerateKind {
		if prevPS := previousPatchsetForBase(cs, patchset); prevPS != nil && prevPS.GetBaseCommitId() != "" && prevPS.GetBaseCommitId() != patchset.GetBaseCommitId() {
			if prevSubj, serr := e.stores.Workflows.GetValidationSubjectByPatchset(ctx, cs.GetId(), prevPS.GetId()); serr == nil && prevSubj.ID != "" {
				prevTree, err1 := e.stores.Repository.RootTreeForCommit(ctx, prevPS.GetBaseCommitId())
				curTree, err2 := e.stores.Repository.RootTreeForCommit(ctx, patchset.GetBaseCommitId())
				if err1 == nil && err2 == nil && prevTree != "" && curTree != "" {
					changedEntries, removedPaths, derr := e.stores.Repository.DiffTreeAtTree(ctx, prevTree, curTree, "/"+account)
					if derr == nil {
						isMechanicalRebase = true
						prevRebaseSubjID = prevSubj.ID
						prevRebaseTreeID = prevPS.GetResultTreeId()
						for _, ce := range changedEntries {
							changedBetweenBases = append(changedBetweenBases, ce.Path)
						}
						changedBetweenBases = append(changedBetweenBases, removedPaths...)
					}
				}
			}
		}
	}

	// Group applicable checks by producer workflow and check semantic carryover or existing local attestation.
	wfsToLaunch := map[string]workflowspec.CompiledWorkflow{}
	wfRevByID := map[string]string{}
	wfInputsByID := map[string]map[string]string{}
	for _, ck := range checkKeys {
		prod := producersByCheck[ck]
		if !prod.matches {
			continue
		}
		// Check if an accepted local user_attestation or prior attestation already exists on this subject.
		existingEvs, _ := e.stores.Workflows.ListCheckEvidence(ctx, subj.ID, ck)
		satisfied := false
		for _, ev := range existingEvs {
			if ev.ReportedStatus != "passed" {
				continue
			}
			if ev.EvidenceKind == "user_attestation" && prod.check.LocalCI == workflowspec.LocalCIOff {
				continue
			}
			if ev.RequirementSetID == reqSetID {
				satisfied = true
				break
			}
			// Only carry over prior run evidence across requirement set generations
			// when it was produced by the exact same workflow revision digest.
			if ev.InvocationID != "" {
				priorInv, ierr := e.stores.Workflows.GetInvocation(ctx, ev.InvocationID)
				if ierr != nil || (prod.revDigest != "" && priorInv.RevisionDigest != "" && priorInv.RevisionDigest != prod.revDigest) {
					continue
				}
			}
			boundEv := ev
			boundEv.ID, _ = objectid.RandomID("cev")
			boundEv.RequirementSetID = reqSetID
			_, _ = e.stores.Workflows.RecordCheckEvidenceAndVerdict(ctx, boundEv, false)
			satisfied = true
			break
		}
		if satisfied {
			continue
		}

		// Evaluate strict semantic carryover (C6) from prior execution evidence (unless forced recheck/regenerate).
		if !prod.forceRun {
			fpInput := buildEvidenceFingerprintInput(prod.wf, prod.check, patchset)
			carried := false
			if fp, valid := workflowspec.ComputeEvidenceFingerprint(fpInput); valid {
				if prior, ferr := e.stores.Workflows.FindReusableEvidenceByFingerprint(ctx, ck, fp); ferr == nil && prior.ID != "" {
					if newFP, ok := workflows.CanCarryOverEvidence(prior, prod.check, fpInput, false, nil); ok {
						reusedID, _ := objectid.RandomID("cev")
						_, _ = e.stores.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
							ID:                  reusedID,
							SubjectID:           subj.ID,
							RequirementSetID:    reqSetID,
							CheckKey:            ck,
							EvidenceKind:        prior.EvidenceKind,
							ReportedStatus:      "passed",
							Conclusion:          "success",
							Reason:              "semantic_carryover",
							Summary:             "Reused verified check evidence from " + prior.SubjectID,
							EvidenceFingerprint: newFP,
							ReusedFromSubjectID: prior.SubjectID,
						}, false)
						carried = true
					}
				}
			}
			if !carried && isMechanicalRebase && prevRebaseSubjID != "" {
				if prevEvs, perr := e.stores.Workflows.ListCheckEvidence(ctx, prevRebaseSubjID, ck); perr == nil {
					prevFPInput := fpInput
					prevFPInput.ResultTreeID = prevRebaseTreeID
					folderPrefix := strings.TrimRight(prod.wf.Folder, "/") + "/"
					relChanged := make([]string, 0, len(changedBetweenBases))
					for _, ch := range changedBetweenBases {
						if folderPrefix != "/" && strings.HasPrefix(ch, folderPrefix) {
							relChanged = append(relChanged, strings.TrimPrefix(ch, folderPrefix))
						} else {
							relChanged = append(relChanged, ch)
						}
					}
					for i := len(prevEvs) - 1; i >= 0; i-- {
						prior := prevEvs[i]
						if prior.ReportedStatus != "passed" {
							continue
						}
						if _, ok := workflows.CanCarryOverEvidence(prior, prod.check, prevFPInput, true, relChanged); ok {
							rebasedFPInput := fpInput
							if !prod.check.BaseSensitive {
								rebasedFPInput.BaseCommitID = ""
							}
							rebasedFP, _ := workflowspec.ComputeEvidenceFingerprint(rebasedFPInput)
							if rebasedFP == "" {
								rebasedFP = prior.EvidenceFingerprint
							}
							reusedID, _ := objectid.RandomID("cev")
							_, _ = e.stores.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
								ID:                  reusedID,
								SubjectID:           subj.ID,
								RequirementSetID:    reqSetID,
								CheckKey:            ck,
								EvidenceKind:        prior.EvidenceKind,
								ReportedStatus:      "passed",
								Conclusion:          "success",
								Reason:              "semantic_carryover",
								Summary:             "Reused verified check evidence from " + prior.SubjectID,
								EvidenceFingerprint: rebasedFP,
								ReusedFromSubjectID: prior.SubjectID,
							}, false)
							carried = true
							break
						}
					}
				}
			}
			if carried {
				continue
			}
		}

		if !prod.shouldLaunch {
			continue
		}
		wfsToLaunch[prod.wf.ID] = prod.wf
		wfRevByID[prod.wf.ID] = prod.revDigest
		if len(prod.defaultInputs) > 0 {
			wfInputsByID[prod.wf.ID] = prod.defaultInputs
		}
	}

	// Launch each applicable check-producing workflow (deduplicating against any
	// root run already created for this patchset + workflow).
	existingByWF := map[string]bool{}
	if existingRuns, _, lerr := e.stores.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		ChangesetID: cs.GetId(),
		PatchsetID:  patchset.GetId(),
		Limit:       200,
	}); lerr == nil {
		for _, r := range existingRuns {
			if !r.IsRoot || r.SupersededByRunID != "" {
				continue
			}
			if inv, ierr := e.stores.Workflows.GetInvocation(ctx, r.InvocationID); ierr == nil && inv.RequirementSetID != "" && inv.RequirementSetID != reqSetID {
				continue
			}
			existingByWF[r.WorkflowID] = true
		}
	}
	wfIDs := make([]string, 0, len(wfsToLaunch))
	for id := range wfsToLaunch {
		if existingByWF[id] {
			continue
		}
		wfIDs = append(wfIDs, id)
	}
	sort.Strings(wfIDs)
	for _, wfID := range wfIDs {
		wf := wfsToLaunch[wfID]
		revDigest := wfRevByID[wfID]
		rev, _ := e.stores.Workflows.GetRevision(ctx, revDigest)
		def := storage.WorkflowDefinitionRecord{
			AccountID:             account,
			WorkflowID:            wf.ID,
			Name:                  wf.LocalName,
			Folder:                wf.Folder,
			ConfigFile:            wf.ConfigFile,
			CurrentRevisionDigest: revDigest,
			DefinitionCommit:      headCommitID,
			TargetSliceID:         slice.GetId(),
			TargetSliceHandle:     slice.GetRef().GetAccount() + "/" + slice.GetRef().GetSlice(),
			Enabled:               true,
		}
		if _, err := e.LaunchWorkflowForEvent(ctx, wf, def, rev, wfEvent, subj.ID, reqSetID, headCommitID, targetRef, wfInputsByID[wfID], false, "", ""); err != nil {
			slog.WarnContext(ctx, "launch check workflow failed", "workflow_id", wf.ID, "subject_id", subj.ID, "error", err)
		}
	}
	return nil
}

// buildWorkflowInvocationKey builds a deterministic invocation_key guaranteed
// to fit inside workflow_invocations.invocation_key (VARCHAR(128)) for any
// account_id and workflow_id length (both of which are already part of the
// table's UNIQUE (account_id, workflow_id, event_id, invocation_key) key).
func buildWorkflowInvocationKey(account, workflowID, eventID, subjectID, requirementSetID string, isPreview bool) string {
	var raw string
	if subjectID != "" && requirementSetID != "" && !isPreview {
		raw = fmt.Sprintf("subj:%s:rset:%s", subjectID, requirementSetID)
	} else {
		raw = fmt.Sprintf("ev:%s:subj:%s", eventID, subjectID)
	}
	if len(raw) <= 128 {
		return raw
	}
	sum := sha256.Sum256([]byte(account + "\x00" + workflowID + "\x00" + raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// expandUsesWorkflow transitively resolves a uses: template workflow against
// callerCommit/callerTreeID, returning the expanded CompiledWorkflow, its
// transitive TemplatePins, and the merged template default + with: inputs.
func (e *WorkflowEngine) expandUsesWorkflow(
	ctx context.Context,
	wf workflowspec.CompiledWorkflow,
	callerCommit string,
	callerTreeID string,
) (workflowspec.CompiledWorkflow, []workflowspec.TemplatePin, map[string]string, error) {
	if wf.ExecutorKind != workflowspec.ExecutorUses || wf.Uses == nil {
		return wf, wf.TemplatePins, nil, nil
	}
	if callerTreeID == "" && callerCommit != "" && e.stores.Repository != nil {
		if tid, terr := e.stores.Repository.RootTreeForCommit(ctx, callerCommit); terr == nil {
			callerTreeID = tid
		}
	}
	loader := &sliceTemplateLoader{
		Repository:       e.stores.Repository,
		Slices:           e.stores.Slices,
		Auth:             e.stores.Auth,
		Tree:             e.tree,
		CallerCommitID:   callerCommit,
		CallerRootTreeID: callerTreeID,
	}
	chain, err := workflowspec.ResolveTemplateChain(ctx, loader, wf, *wf.Uses)
	if err != nil {
		return wf, nil, nil, err
	}
	if chain == nil || chain.Leaf == nil {
		return wf, nil, nil, nil
	}
	leaf := chain.Leaf
	wf.ExecutorKind = leaf.ExecutorKind
	if wf.RunsOn == nil && leaf.RunsOn != nil {
		ro := *leaf.RunsOn
		wf.RunsOn = &ro
	}
	wf.Bash = leaf.Bash
	wf.Worker = leaf.Worker
	wf.HTTP = leaf.HTTP
	wf.Agent = leaf.Agent
	wf.TemplatePins = chain.Pins
	wf.TemplateSourceFolder = chain.LeafSourceFolder
	wf.TemplateTreeID = chain.LeafTreeID
	if chain.EffectiveTimeout > 0 {
		wf.TimeoutMS = chain.EffectiveTimeout
	}
	if len(wf.Capabilities) == 0 && len(leaf.Capabilities) > 0 {
		wf.Capabilities = append([]string(nil), leaf.Capabilities...)
	}
	defaultInputs := map[string]string{}
	for k, spec := range leaf.Inputs {
		if spec.HasDefault {
			defaultInputs[k] = spec.Default
		}
	}
	for k, v := range wf.Uses.With {
		defaultInputs[k] = fmt.Sprint(v)
	}
	return wf, chain.Pins, defaultInputs, nil
}

// LaunchWorkflowForEvent creates a deduplicated WorkflowInvocation and initial
// root WorkflowRun attempt, enforcing strict trust-class placement (C4) and
// cross-folder slice grant checks (C9).
func (e *WorkflowEngine) LaunchWorkflowForEvent(
	ctx context.Context,
	wf workflowspec.CompiledWorkflow,
	def storage.WorkflowDefinitionRecord,
	rev storage.WorkflowRevisionRecord,
	wfEvent storage.WorkflowEventRecord,
	subjectID string,
	requirementSetID string,
	commitID string,
	targetRef string,
	inputs map[string]string,
	isPreview bool,
	previewChangesetID string,
	previewPatchsetID string,
) (storage.WorkflowRunRecord, error) {
	if e == nil || e.stores.Workflows == nil {
		return storage.WorkflowRunRecord{}, storage.ErrInvalid
	}
	account := wf.Account
	if account == "" {
		account = def.AccountID
	}
	// Resolve uses: template chains before placement routing and revision persistence
	// so template-backed workflows inherit the leaf template's executor, runs_on,
	// timeout ceiling, default inputs, and template source coordinates.
	var (
		resolvedTemplateID     string
		resolvedTemplateCommit string
		templateResolveErr     error
	)
	if wf.ExecutorKind == workflowspec.ExecutorUses && wf.Uses != nil {
		callerCommit := firstNonEmptyString(commitID, def.DefinitionCommit)
		expandedWF, pins, tplInputs, terr := e.expandUsesWorkflow(ctx, wf, callerCommit, "")
		if terr != nil {
			templateResolveErr = terr
		} else {
			wf = expandedWF
			if len(pins) > 0 {
				resolvedTemplateID = pins[0].Ref
				resolvedTemplateCommit = pins[0].CommitID
			}
			// Merge template input defaults -> workflow with: bindings -> explicit trigger inputs.
			mergedInputs := map[string]string{}
			for k, v := range tplInputs {
				mergedInputs[k] = v
			}
			for k, v := range inputs {
				mergedInputs[k] = v
			}
			inputs = mergedInputs

			// Persist the expanded compiled workflow revision so hosted/runner/server
			// executors read the resolved executor and template source coordinates.
			expandedDigest := workflowspec.ComputeRevisionDigest(&wf)
			wf.RevisionDigest = expandedDigest
			specBytes, _ := json.Marshal(wf)
			pinsBytes, _ := json.Marshal(pins)
			rev = storage.WorkflowRevisionRecord{
				RevisionDigest:   expandedDigest,
				AccountID:        account,
				WorkflowID:       wf.ID,
				CompiledSpecJSON: string(specBytes),
				AuthorityDigest:  computeWorkflowAuthorityDigest(&wf, def.TargetSliceID, 0, ""),
				TemplatePinsJSON: string(pinsBytes),
			}
			_ = e.stores.Workflows.PutRevision(ctx, rev)
		}
	} else if len(wf.TemplatePins) > 0 {
		resolvedTemplateID = wf.TemplatePins[0].Ref
		resolvedTemplateCommit = wf.TemplatePins[0].CommitID
	}

	revDigest := firstNonEmptyString(rev.RevisionDigest, def.CurrentRevisionDigest, wf.RevisionDigest)
	if revDigest == "" {
		revDigest = workflowspec.ComputeRevisionDigest(&wf)
	}
	if rev.RevisionDigest == "" {
		specBytes, _ := json.Marshal(wf)
		rev = storage.WorkflowRevisionRecord{
			RevisionDigest:   revDigest,
			AccountID:        account,
			WorkflowID:       wf.ID,
			CompiledSpecJSON: string(specBytes),
			AuthorityDigest:  computeWorkflowAuthorityDigest(&wf, def.TargetSliceID, 0, ""),
		}
		_ = e.stores.Workflows.PutRevision(ctx, rev)
	}

	// Resolve cross-folder slice grant binding if workflow targets a slice outside its defining folder.
	var (
		targetSliceID      = def.TargetSliceID
		targetSliceHandle  = firstNonEmptyString(def.TargetSliceHandle, wf.Slice)
		targetSliceVersion int64
		checkoutPrefixes   []string
		checkoutScopeHash  string
		authorityDigest    string
		grantBlockedReason string
	)
	if strings.TrimSpace(wf.Slice) != "" && e.stores.Slices != nil {
		acct, slug, ok := strings.Cut(strings.TrimSpace(wf.Slice), "/")
		if ok && strings.EqualFold(acct, account) {
			if sl, serr := e.stores.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slug}); serr == nil && sl != nil {
				targetSliceID = sl.GetId()
				targetSliceHandle = acct + "/" + slug
				targetSliceVersion = sl.GetDefinition().GetVersion()
				if targetSliceVersion <= 0 {
					targetSliceVersion = 1
				}
				if prefs, perr := normalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths()); perr == nil {
					checkoutPrefixes = prefs
					checkoutScopeHash = computeCheckoutScopeHash(prefs)
					// Check if any slice prefix escapes defining folder; ONLY cross-folder
					// slice bindings pin authority_digest to an explicit admin grant.
					crossFolder := false
					for _, p := range prefs {
						if !pathWithinFolder(p, wf.Folder) {
							crossFolder = true
							break
						}
					}
					if crossFolder {
						authorityDigest = computeWorkflowAuthorityDigest(&wf, targetSliceID, targetSliceVersion, checkoutScopeHash)
						okGrant, gerr := e.stores.Workflows.HasActiveSliceBinding(ctx, account, wf.ID, targetSliceID, targetSliceVersion, checkoutScopeHash, authorityDigest)
						if gerr != nil || !okGrant {
							grantBlockedReason = "grant_required"
						}
					}
				}
			}
		}
	} else if wfEvent.SliceID != "" {
		// Same-folder slice context for slice runner pool routing (no cross-folder grant required).
		targetSliceID = wfEvent.SliceID
	}

	// Enforce strict trust-class placement without silent fallback (C4).
	execTarget, trustClass, placeErr := workflows.ResolveExecutionTarget(wf.ExecutorKind, wf.RunsOn, e.HasHostedDispatcher())
	if templateResolveErr != nil {
		placeErr = templateResolveErr
	}

	invID, _ := objectid.RandomID("winv")
	invKey := buildWorkflowInvocationKey(account, wf.ID, wfEvent.ID, subjectID, requirementSetID, isPreview)
	maxAttempts := wf.Retry.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	inv, created, err := e.stores.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:                 invID,
		AccountID:          account,
		WorkflowID:         wf.ID,
		EventID:            wfEvent.ID,
		InvocationKey:      invKey,
		RevisionDigest:     revDigest,
		SubjectID:          subjectID,
		RequirementSetID:   requirementSetID,
		AttemptsUsed:       1,
		MaxAttempts:        maxAttempts,
		IsPreview:          isPreview,
		PreviewChangesetID: previewChangesetID,
		PreviewPatchsetID:  previewPatchsetID,
		TrustLevel:         firstNonEmptyString(wfEvent.TrustLevel, "trusted"),
		Status:             "active",
	})
	if err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if !created && inv.CurrentRunID != "" {
		return e.stores.Workflows.GetRun(ctx, inv.CurrentRunID)
	}

	runID, _ := objectid.RandomID("wrun")
	inputsJSON := ""
	if len(inputs) > 0 {
		if raw, merr := json.Marshal(inputs); merr == nil {
			inputsJSON = string(raw)
		}
	}
	prefixesJSON := ""
	if len(checkoutPrefixes) > 0 {
		if raw, merr := json.Marshal(checkoutPrefixes); merr == nil {
			prefixesJSON = string(raw)
		}
	}
	now := time.Now().UTC()
	timeoutDur := workflowRunExecutionTimeout(wf, "")
	deadline := queuedRunDeadline(now, timeoutDur)

	run := storage.WorkflowRunRecord{
		ID:                   runID,
		AccountID:            account,
		WorkflowID:           wf.ID,
		InvocationID:         inv.ID,
		ParentScopeID:        "root",
		RootRunID:            runID,
		ScopeKey:             "root",
		IsRoot:               true,
		Attempt:              1,
		ExecutionEpoch:       1,
		Folder:               wf.Folder,
		Action:               string(wf.ExecutorKind),
		TemplateID:           resolvedTemplateID,
		TemplateCommitID:     resolvedTemplateCommit,
		EventID:              wfEvent.ID,
		EventKind:            wfEvent.Kind,
		ChangesetID:          wfEvent.ChangesetID,
		PatchsetID:           wfEvent.PatchsetID,
		SubjectID:            subjectID,
		CommitID:             commitID,
		TargetRef:            targetRef,
		DefinitionCommitID:   firstNonEmptyString(def.DefinitionCommit, commitID),
		ConfigFile:           wf.ConfigFile,
		TriggeredBy:          wfEvent.ActorSubjectID,
		TriggeredByKind:      "user",
		InputsJSON:           inputsJSON,
		Phase:                "queued",
		Conclusion:           "none",
		ExecutionTarget:      execTarget,
		TrustClass:           string(trustClass),
		TargetSliceID:        targetSliceID,
		TargetSliceHandle:    targetSliceHandle,
		TargetSliceVersion:   targetSliceVersion,
		CheckoutPrefixesJSON: prefixesJSON,
		CheckoutScopeHash:    checkoutScopeHash,
		AuthorityDigest:      authorityDigest,
		PinnedCommitID:       commitID,
		Deadline:             &deadline,
		CreatedAt:            now,
	}

	// Fail closed immediately on placement refusal (hosted_unavailable) or missing cross-folder grant.
	if placeErr != nil {
		run.Phase = "completed"
		run.Conclusion = "infra_error"
		run.Reason = "hosted_unavailable"
		run.ErrorMessage = placeErr.Error()
		run.ExecutionTarget = "hosted"
		run.TrustClass = string(workflowspec.TrustClassHosted)
		run.FinishedAt = &now
	} else if grantBlockedReason != "" {
		run.Phase = "completed"
		run.Conclusion = "failure"
		run.Reason = grantBlockedReason
		run.ErrorMessage = fmt.Sprintf("cross-folder slice binding grant required for %s targeting %s", wf.ID, targetSliceHandle)
		run.FinishedAt = &now
	}

	if err := e.stores.Workflows.CreateRootRun(ctx, run); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	e.notifyRunUpdated(ctx, run)

	if run.Phase == "completed" {
		e.OnRunFinalized(ctx, run)
		return run, nil
	}

	// Trigger immediate dispatch asynchronously (non-blocking for request latency).
	go func(r storage.WorkflowRunRecord) {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := e.DispatchRun(dctx, r); err != nil {
			slog.WarnContext(dctx, "dispatch workflow run failed", "run_id", r.ID, "workflow_id", r.WorkflowID, "target", r.ExecutionTarget, "error", err)
		}
	}(run)

	return run, nil
}

// DispatchRun delivers a queued WorkflowRun to its designated execution_target:
// hosted (Cloudflare workflow-dispatch), runner (unified RunnerService push / Doorbell),
// or server (outbound HTTP / multi-step pipeline coordinator).
func (e *WorkflowEngine) DispatchRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	if e == nil || e.stores.Workflows == nil || run.Phase != "queued" {
		return nil
	}
	switch run.ExecutionTarget {
	case "hosted":
		return e.dispatchHostedRun(ctx, run)
	case "runner":
		return e.dispatchRunnerRun(ctx, run)
	case "server":
		return e.dispatchServerRun(ctx, run)
	default:
		return nil
	}
}

func (e *WorkflowEngine) dispatchHostedRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	if !e.HasHostedDispatcher() {
		now := time.Now().UTC()
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, run.ID, run.ExecutionEpoch, "infra_error", "hosted_unavailable", nil)
		_ = now
		if updated, err := e.stores.Workflows.GetRun(ctx, run.ID); err == nil {
			e.OnRunFinalized(ctx, updated)
		}
		return workflows.ErrHostedUnavailable
	}
	body, err := json.Marshal(map[string]any{
		"run_id":  run.ID,
		"attempt": run.Attempt,
		"action":  run.Action,
		"account": run.AccountID,
		"ts":      time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.opts.DispatchURL+"/run", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitslice-Dispatch-Signature", signDispatchHMAC(e.opts.DispatchSecret, body))
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("hosted dispatch returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// DispatchCallback forwards an incoming verified async HTTP callback to the hosted dispatcher.
func (e *WorkflowEngine) DispatchCallback(ctx context.Context, run storage.WorkflowRunRecord, callbackToken string, rawBody []byte, headers map[string]string) error {
	if !e.HasHostedDispatcher() {
		return workflows.ErrHostedUnavailable
	}
	payload := map[string]any{
		"run_id":         run.ID,
		"callback_token": callbackToken,
		"body":           string(rawBody),
		"headers":        headers,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.opts.DispatchURL+"/callback", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitslice-Dispatch-Signature", signDispatchHMAC(e.opts.DispatchSecret, body))
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("hosted callback dispatch returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func signDispatchHMAC(secret string, body []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte("dispatch"))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

func (e *WorkflowEngine) dispatchRunnerRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	e.mu.RLock()
	rsvc := e.runnerSvc
	e.mu.RUnlock()
	if rsvc == nil {
		return nil
	}
	rsvc.NotifyWorkflowRunReady(ctx, run)
	return nil
}

func (e *WorkflowEngine) dispatchServerRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	inv, err := e.stores.Workflows.GetInvocation(ctx, run.InvocationID)
	if err != nil {
		return err
	}
	rev, err := e.stores.Workflows.GetRevision(ctx, inv.RevisionDigest)
	if err != nil {
		return err
	}
	var wf workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
		return err
	}
	switch wf.ExecutorKind {
	case workflowspec.ExecutorSteps:
		return e.startPipelineSteps(ctx, run, inv, wf)
	case workflowspec.ExecutorHTTP:
		return e.executeHTTPWorkflow(ctx, run, inv, wf)
	default:
		return nil
	}
}

func (e *WorkflowEngine) startPipelineSteps(ctx context.Context, parent storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) error {
	leaseID, _ := objectid.RandomID("wls")
	wakeAt := time.Now().UTC().Add(defaultHostedLeaseTTL)
	pendingSeq, _ := e.preArmAlarm(ctx, wakeAt)
	started, _, err := e.stores.Workflows.StartHostedRun(ctx, parent.ID, leaseID, pendingSeq, defaultHostedLeaseTTL)
	e.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	if err != nil {
		return err
	}
	startedAt := time.Now().UTC()
	if started.StartedAt != nil && !started.StartedAt.IsZero() {
		startedAt = started.StartedAt.UTC()
	}
	execDeadline := startedAt.Add(workflowRunExecutionTimeout(wf, ""))
	started.Deadline = &execDeadline
	if len(wf.Steps) == 0 {
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "success", "", nil)
		if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return nil
	}
	_ = e.stores.Workflows.SetRunWaitingForSteps(ctx, started.ID, started.ExecutionEpoch, started.Deadline)
	return e.launchPipelineStep(ctx, started, inv, wf, 0)
}

func (e *WorkflowEngine) launchPipelineStep(ctx context.Context, parent storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow, idx int) error {
	if idx < 0 || idx >= len(wf.Steps) {
		return nil
	}
	step := wf.Steps[idx]
	execTarget, trustClass, placeErr := workflows.ResolveExecutionTarget(step.ExecutorKind, step.RunsOn, e.HasHostedDispatcher())
	childID, _ := objectid.RandomID("wrun")
	now := time.Now().UTC()
	timeoutDur := workflowRunExecutionTimeout(wf, step.ID)
	deadline := queuedRunDeadline(now, timeoutDur)
	child := storage.WorkflowRunRecord{
		ID:                   childID,
		AccountID:            parent.AccountID,
		WorkflowID:           parent.WorkflowID,
		InvocationID:         parent.InvocationID,
		ParentRunID:          parent.ID,
		ParentScopeID:        parent.ID,
		RootRunID:            firstNonEmptyString(parent.RootRunID, parent.ID),
		ScopeKey:             "step:" + step.ID,
		StepKey:              step.ID,
		StepIndex:            idx,
		IsRoot:               false,
		Attempt:              1,
		ExecutionEpoch:       1,
		Folder:               parent.Folder,
		Action:               string(step.ExecutorKind),
		EventID:              parent.EventID,
		EventKind:            parent.EventKind,
		ChangesetID:          parent.ChangesetID,
		PatchsetID:           parent.PatchsetID,
		SubjectID:            parent.SubjectID,
		CommitID:             parent.CommitID,
		TargetRef:            parent.TargetRef,
		DefinitionCommitID:   parent.DefinitionCommitID,
		ConfigFile:           parent.ConfigFile,
		TriggeredBy:          parent.TriggeredBy,
		TriggeredByKind:      parent.TriggeredByKind,
		InputsJSON:           parent.InputsJSON,
		Phase:                "queued",
		Conclusion:           "none",
		ExecutionTarget:      execTarget,
		TrustClass:           string(trustClass),
		TargetSliceID:        parent.TargetSliceID,
		TargetSliceHandle:    parent.TargetSliceHandle,
		TargetSliceVersion:   parent.TargetSliceVersion,
		CheckoutPrefixesJSON: parent.CheckoutPrefixesJSON,
		CheckoutScopeHash:    parent.CheckoutScopeHash,
		AuthorityDigest:      parent.AuthorityDigest,
		PinnedCommitID:       parent.PinnedCommitID,
		Deadline:             &deadline,
		CreatedAt:            now,
	}
	if placeErr != nil {
		child.Phase = "completed"
		child.Conclusion = "infra_error"
		child.Reason = "hosted_unavailable"
		child.ErrorMessage = placeErr.Error()
		child.FinishedAt = &now
	}
	if err := e.stores.Workflows.CreateChildRun(ctx, parent.ID, child); err != nil {
		return err
	}
	e.notifyRunUpdated(ctx, child)
	if child.Phase == "completed" {
		e.OnRunFinalized(ctx, child)
		return nil
	}
	return e.DispatchRun(ctx, child)
}

func (e *WorkflowEngine) executeHTTPWorkflow(ctx context.Context, run storage.WorkflowRunRecord, _ storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) error {
	if wf.HTTP == nil {
		return nil
	}
	leaseID, _ := objectid.RandomID("wls")
	wakeAt := time.Now().UTC().Add(5 * time.Minute)
	pendingSeq, _ := e.preArmAlarm(ctx, wakeAt)
	started, _, err := e.stores.Workflows.StartHostedRun(ctx, run.ID, leaseID, pendingSeq, 5*time.Minute)
	e.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	if err != nil {
		return err
	}
	startedAt := time.Now().UTC()
	if started.StartedAt != nil && !started.StartedAt.IsZero() {
		startedAt = started.StartedAt.UTC()
	}
	execDeadline := startedAt.Add(workflowRunExecutionTimeout(wf, started.StepKey))
	if derr := e.stores.Workflows.SetRunDeadline(ctx, started.ID, started.ExecutionEpoch, &execDeadline); derr == nil {
		started.Deadline = &execDeadline
	}

	ev, _ := e.stores.Workflows.GetWorkflowEvent(ctx, started.EventID)
	payload := []byte(ev.PayloadJSON)
	if len(payload) == 0 {
		payload = []byte("{}")
	}

	client := e.httpClient
	if !e.opts.AllowPrivateTargets {
		client = e.opts.OutboundPolicy.NewClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wf.HTTP.URL, bytes.NewReader(payload))
	if err != nil {
		_ = e.stores.Workflows.SetRunFailureDetails(ctx, started.ID, started.ExecutionEpoch, err.Error(), 0, "")
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "failure", "invalid_url", nil)
		if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitslice-Workflow-Run-ID", started.ID)
	for k, v := range wf.HTTP.Headers {
		req.Header.Set(k, v)
	}

	if wf.HTTP.WaitForCallback {
		nonce, _ := objectid.RandomID("cbn")
		rawToken, tokenHash := workflows.MintCallbackTokenHash(e.TokenKey(), started.ID, started.ExecutionEpoch, nonce)
		_ = e.stores.Workflows.SetRunCallbackTokenHash(ctx, started.ID, started.ExecutionEpoch, tokenHash)
		if base := e.CallbackBaseURL(); base != "" {
			req.Header.Set("X-Gitslice-Callback-URL", fmt.Sprintf("%s/v1/runs/callback/%s/%s", base, started.ID, rawToken))
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		_ = e.stores.Workflows.SetRunFailureDetails(ctx, started.ID, started.ExecutionEpoch, err.Error(), 0, "")
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "infra_error", "http_error", nil)
		if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if wf.HTTP.WaitForCallback {
			cbDeadline := time.Now().UTC().Add(defaultCallbackTimeout)
			_ = e.stores.Workflows.ReleaseLeaseForCallback(ctx, started.ID, started.ExecutionEpoch, cbDeadline)
			if updated, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
				e.notifyRunUpdated(ctx, updated)
			}
			return nil
		}
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "success", "", nil)
	} else {
		_ = e.stores.Workflows.SetRunFailureDetails(ctx, started.ID, started.ExecutionEpoch, fmt.Sprintf("HTTP %d", resp.StatusCode), resp.StatusCode, "")
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "failure", "http_status", nil)
	}
	if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
		e.OnRunFinalized(ctx, done)
	}
	return nil
}

// OnRunFinalized runs after any WorkflowRun reaches phase="completed":
// revokes ephemeral BYOA keys, updates check verdicts owned by workflow/step,
// advances multi-step pipelines, schedules bounded retries on transient infra
// errors, emits downstream workflow.completed / check.completed events, and
// dispatches operational inbox notifications.
func (e *WorkflowEngine) OnRunFinalized(ctx context.Context, run storage.WorkflowRunRecord) {
	if e == nil || e.stores.Workflows == nil || run.Phase != "completed" {
		return
	}
	e.revokeEphemeralAgentKeyForRun(ctx, run)
	e.notifyRunUpdated(ctx, run)

	inv, invErr := e.stores.Workflows.GetInvocation(ctx, run.InvocationID)
	var wf workflowspec.CompiledWorkflow
	hasSpec := false
	if invErr == nil {
		if rev, rerr := e.stores.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
			if json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf) == nil {
				hasSpec = true
			}
		}
	}

	// 1. Update check verdicts for checks owned by this workflow or step (producer_mode=workflow|step).
	if hasSpec && run.SubjectID != "" && invErr == nil && !inv.IsPreview && inv.RequirementSetID != "" {
		e.recordWorkflowCheckEvidence(ctx, run, inv, wf)
	}

	// 2. If this is a child step run, advance or conclude the parent pipeline run.
	if run.ParentRunID != "" && hasSpec {
		e.advancePipelineOnChildComplete(ctx, run, inv, wf)
		return
	}

	// 3. Root run completed: update invocation status & emit operational notification.
	if invErr == nil {
		_ = e.stores.Workflows.UpdateInvocationStatus(ctx, inv.ID, run.Conclusion)
	}
	if e.stores.Notifications != nil {
		notification.NotifyWorkflowRunFinished(ctx, notification.WorkflowNotificationDeps{
			Auth:          e.stores.Auth,
			Slices:        e.stores.Slices,
			Workflows:     e.stores.Workflows,
			Notifications: e.stores.Notifications,
		}, run)
	}

	// 4. Emit downstream workflow.completed event guarded by causal depth / fan-out / monotonic trust (H7, H17).
	if e.opts.EmitEvent != nil && invErr == nil && !inv.IsPreview {
		parentEv, _ := e.stores.Workflows.GetWorkflowEvent(ctx, run.EventID)
		rootEventID := firstNonEmptyString(parentEv.RootEventID, run.EventID)
		fanout, _ := e.stores.Workflows.CountEventsByRoot(ctx, rootEventID)
		if parentEv.CausalDepth+1 <= workflowspec.MaxCausalDepth && fanout+1 <= workflowspec.MaxCausalFanout {
			_ = e.opts.EmitEvent(ctx, storage.Event{
				Kind:           storage.EventWorkflowCompleted,
				AccountID:      run.AccountID,
				ActorSubjectID: workflowActorPrefix + run.ID,
				ChangesetID:    run.ChangesetID,
				PatchsetID:     run.PatchsetID,
				CommitID:       run.CommitID,
				TargetRef:      run.TargetRef,
				SliceID:        run.TargetSliceID,
			})
		}
	}
}

func (e *WorkflowEngine) recordWorkflowCheckEvidence(ctx context.Context, run storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) {
	evKind := "platform_execution"
	if run.ExecutionTarget == "runner" {
		evKind = "runner_execution"
	}
	reportedStatus := "failed"
	switch run.Conclusion {
	case "success":
		reportedStatus = "passed"
	case "skipped":
		reportedStatus = "skipped"
	case "canceled":
		reportedStatus = "canceled"
	case "infra_error", "timed_out":
		reportedStatus = "errored"
	}
	var patchset *corev1.Patchset
	if run.ChangesetID != "" && e.stores.Changesets != nil {
		if cs, err := e.stores.Changesets.Get(ctx, run.ChangesetID); err == nil && cs != nil {
			for _, ps := range cs.GetPatchsets() {
				if ps != nil && ps.GetId() == run.PatchsetID {
					patchset = ps
					break
				}
			}
		}
	}

	epoch := run.ExecutionEpoch
	checksToRecord := make([]workflowspec.CompiledCheck, 0, len(wf.Checks))
	seenCheck := map[string]bool{}
	for _, chk := range wf.Checks {
		checksToRecord = append(checksToRecord, chk)
		seenCheck[chk.Key] = true
	}
	// Also include checks synthesized by hot-file merge rules (recheck:/regenerate:)
	// in the active CheckRequirementSet that target this workflow/step.
	if _, reqs, rerr := e.stores.Workflows.GetRequirementSet(ctx, inv.RequirementSetID); rerr == nil {
		for _, req := range reqs {
			if req.ProducerWorkflowID != run.WorkflowID || seenCheck[req.CheckKey] {
				continue
			}
			checksToRecord = append(checksToRecord, workflowspec.CompiledCheck{
				Key:            req.CheckKey,
				ProducerMode:   workflowspec.CheckProducerMode(req.ProducerMode),
				ProducerStepID: req.ProducerStepID,
				Required:       req.Required,
				LocalCI:        workflowspec.LocalCIPolicy(req.LocalCI),
			})
			seenCheck[req.CheckKey] = true
		}
	}
	for _, chk := range checksToRecord {
		if run.IsRoot && chk.ProducerMode != workflowspec.ProducerWorkflow {
			continue
		}
		if !run.IsRoot && (chk.ProducerMode != workflowspec.ProducerStep || chk.ProducerStepID != run.StepKey) {
			continue
		}
		targetReqSetID := e.resolveCheckTargetRequirementSetID(ctx, run, inv, chk.Key)
		fp := ""
		if patchset != nil && reportedStatus == "passed" {
			if computed, ok := workflowspec.ComputeEvidenceFingerprint(buildEvidenceFingerprintInput(wf, chk, patchset)); ok {
				fp = computed
			}
		}
		evID, _ := objectid.RandomID("cev")
		_, err := e.stores.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID:                  evID,
			SubjectID:           run.SubjectID,
			RequirementSetID:    targetReqSetID,
			CheckKey:            chk.Key,
			EvidenceKind:        evKind,
			ReportedStatus:      reportedStatus,
			Conclusion:          run.Conclusion,
			Reason:              run.Reason,
			InvocationID:        run.InvocationID,
			RunID:               run.ID,
			ExecutionEpoch:      &epoch,
			Summary:             run.ErrorMessage,
			DetailsURL:          run.DetailsURL,
			EvidenceFingerprint: fp,
		}, false)
		if err == nil && e.opts.Watch != nil && run.ChangesetID != "" {
			e.opts.Watch.NotifyChangeset(ctx, run.ChangesetID, "check.updated")
		}
	}
}

// resolveCheckTargetRequirementSetID returns inv.RequirementSetID, or advances to
// subj.ActiveRequirementSetID when the subject re-evaluated while the run was in
// flight and the active requirement set still expects the exact same producer
// workflow and revision digest for checkKey.
func (e *WorkflowEngine) resolveCheckTargetRequirementSetID(ctx context.Context, run storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, checkKey string) string {
	target := inv.RequirementSetID
	if e == nil || e.stores.Workflows == nil || run.SubjectID == "" {
		return target
	}
	subj, err := e.stores.Workflows.GetValidationSubject(ctx, run.SubjectID)
	if err != nil || subj.ActiveRequirementSetID == "" || subj.ActiveRequirementSetID == target {
		return target
	}
	_, activeReqs, err := e.stores.Workflows.GetRequirementSet(ctx, subj.ActiveRequirementSetID)
	if err != nil {
		return target
	}
	for _, req := range activeReqs {
		if req.CheckKey != checkKey || req.ProducerWorkflowID != run.WorkflowID {
			continue
		}
		if req.ProducerRevisionDigest != "" && inv.RevisionDigest != "" && req.ProducerRevisionDigest != inv.RevisionDigest {
			return target
		}
		return subj.ActiveRequirementSetID
	}
	return target
}

func requirementSetsEqual(existingReqs, candidateReqs []storage.CheckRequirementRecord) bool {
	if len(existingReqs) != len(candidateReqs) {
		return false
	}
	byKey := make(map[string]storage.CheckRequirementRecord, len(candidateReqs))
	for _, r := range candidateReqs {
		byKey[r.CheckKey] = r
	}
	for _, existing := range existingReqs {
		want, ok := byKey[existing.CheckKey]
		if !ok {
			return false
		}
		if existing.ProducerWorkflowID != want.ProducerWorkflowID ||
			existing.ProducerRevisionDigest != want.ProducerRevisionDigest ||
			existing.ProducerMode != want.ProducerMode ||
			existing.ProducerStepID != want.ProducerStepID ||
			existing.Required != want.Required ||
			existing.LocalCI != want.LocalCI ||
			existing.Applicability != want.Applicability ||
			existing.ApplicabilityReason != want.ApplicabilityReason {
			return false
		}
	}
	return true
}

func (e *WorkflowEngine) advancePipelineOnChildComplete(ctx context.Context, child storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) {
	parent, err := e.stores.Workflows.GetRun(ctx, child.ParentRunID)
	if err != nil || parent.Phase == "completed" {
		return
	}
	curStepIdx := child.StepIndex
	stepFailed := child.Conclusion != "success" && child.Conclusion != "skipped"
	continueOnErr := curStepIdx >= 0 && curStepIdx < len(wf.Steps) && wf.Steps[curStepIdx].ContinueOnError

	if stepFailed && !continueOnErr {
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, parent.ID, parent.ExecutionEpoch, child.Conclusion, "step_failed:"+child.StepKey, child.ExitCode)
		if done, gerr := e.stores.Workflows.GetRun(ctx, parent.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return
	}
	nextIdx := curStepIdx + 1
	if nextIdx < len(wf.Steps) {
		_ = e.launchPipelineStep(ctx, parent, inv, wf, nextIdx)
		return
	}
	// All steps finished!
	finalConclusion := "success"
	children, _ := e.stores.Workflows.ListChildRuns(ctx, parent.ID)
	for _, ch := range children {
		if ch.Conclusion != "success" && ch.Conclusion != "skipped" {
			finalConclusion = ch.Conclusion
			break
		}
	}
	_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, parent.ID, parent.ExecutionEpoch, finalConclusion, "", nil)
	if done, gerr := e.stores.Workflows.GetRun(ctx, parent.ID); gerr == nil {
		e.OnRunFinalized(ctx, done)
	}
}

func (e *WorkflowEngine) revokeEphemeralAgentKeyForRun(ctx context.Context, run storage.WorkflowRunRecord) {
	if e == nil || e.stores.Auth == nil || strings.TrimSpace(run.StateJSON) == "" {
		return
	}
	var st struct {
		EphemeralKeyID          string `json:"ephemeral_key_id"`
		EphemeralActorSubjectID string `json:"ephemeral_actor_subject_id"`
		EphemeralAgentAccount   string `json:"ephemeral_agent_account"`
	}
	if json.Unmarshal([]byte(run.StateJSON), &st) != nil || strings.TrimSpace(st.EphemeralKeyID) == "" {
		return
	}
	// Revoke with a clean server context so an incoming runner API key principal
	// on Connect never blocks server-side revocation of the ephemeral agent key.
	rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := e.stores.Auth.RevokeAPIKey(rctx, st.EphemeralActorSubjectID, st.EphemeralAgentAccount, st.EphemeralKeyID); err != nil {
		// Backward compatibility for runs persisted with a human personal account
		// slug in ephemeral_agent_account before runner.go cleared it.
		if st.EphemeralAgentAccount != "" {
			if _, ferr := e.stores.Auth.RevokeAPIKey(rctx, st.EphemeralActorSubjectID, "", st.EphemeralKeyID); ferr == nil {
				return
			}
		}
		slog.Warn("revoke ephemeral agent API key failed", "run_id", run.ID, "key_id", st.EphemeralKeyID, "error", err)
	}
}

func (e *WorkflowEngine) notifyRunUpdated(ctx context.Context, run storage.WorkflowRunRecord) {
	if e == nil {
		return
	}
	e.mu.RLock()
	w := e.opts.Watch
	e.mu.RUnlock()
	if w != nil {
		w.NotifyWorkflowRun(ctx, run)
	}
}

func (e *WorkflowEngine) notifyRunCanceled(ctx context.Context, account, runID, reason string) {
	if e == nil {
		return
	}
	e.mu.RLock()
	rsvc := e.runnerSvc
	e.mu.RUnlock()
	if rsvc != nil {
		rsvc.NotifyCancelWorkflowRun(ctx, account, runID, 0, reason)
	}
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

// HandleSchedulerTick executes the PK-fenced deadline sweep, lease expiration,
// due cron schedule advancement, and next-deadline watermark calculation (H26).
func (e *WorkflowEngine) HandleSchedulerTick(ctx context.Context, req workflows.TickRequest) (workflows.TickResponse, error) {
	if e == nil || e.stores.Workflows == nil {
		return workflows.TickResponse{}, nil
	}
	now := time.Now().UTC()

	// 1. Fence expired pending sequences and GC old alarm claims via HandleServerTick.
	resp, err := workflows.HandleServerTick(ctx, e.stores.Workflows, req, req.MinActiveSeq > 0, now.Add(-15*time.Minute))
	if err != nil {
		return resp, err
	}

	// 2. Sweep expired execution leases and unacknowledged dispatches.
	if leases, lerr := e.stores.Workflows.ListExpiredLeases(ctx, now, 50); lerr == nil {
		for _, l := range leases {
			if expired, err := e.stores.Workflows.ExpireStaleLease(ctx, l.RunID, l.ExecutionEpoch, "lease_expired"); err == nil && expired {
				if done, gerr := e.stores.Workflows.GetRun(ctx, l.RunID); gerr == nil {
					e.OnRunFinalized(ctx, done)
				}
			}
		}
	}
	if dispatches, derr := e.stores.Workflows.ListExpiredDispatches(ctx, now, 50); derr == nil {
		for _, d := range dispatches {
			_, _ = e.stores.Workflows.ExpireStaleLease(ctx, d.RunID, d.ExecutionEpoch, "dispatch_timeout")
		}
	}
	if overdue, oerr := e.stores.Workflows.ListExpiredRunDeadlines(ctx, now, 50); oerr == nil {
		for _, r := range overdue {
			if _, ferr := e.stores.Workflows.FinishRunAndPromoteStaged(ctx, r.ID, r.ExecutionEpoch, "timed_out", "deadline_exceeded", nil); ferr == nil {
				if done, gerr := e.stores.Workflows.GetRun(ctx, r.ID); gerr == nil {
					e.OnRunFinalized(ctx, done)
				}
			}
		}
	}

	// 3. Advance due cron schedules deterministically.
	e.TickSchedules(ctx)

	// 4. Recompute earliest remaining deadline.
	if next, nerr := e.stores.Workflows.NextEarliestDeadline(ctx); nerr == nil && next != nil {
		u := next.UTC()
		resp.NextWakeAt = &u
	} else {
		resp.NextWakeAt = nil
	}
	return resp, nil
}

// TickSchedules claims and fires due cron schedules with schedule-generation dedupe keys.
func (e *WorkflowEngine) TickSchedules(ctx context.Context) int {
	if e == nil || e.stores.Workflows == nil {
		return 0
	}
	now := time.Now().UTC()
	due, err := e.stores.Workflows.ListDueSchedules(ctx, now, 25)
	if err != nil || len(due) == 0 {
		return 0
	}
	fired := 0
	for _, sched := range due {
		nextFire := nextCronFire(sched.CronExpr, sched.Timezone, now)
		advanced, err := e.stores.Workflows.AdvanceSchedule(ctx, sched.AccountID, sched.WorkflowID, sched.ScheduleGen, now, nextFire)
		if err != nil || !advanced {
			continue
		}
		fired++
		dedupeKey := workflows.DeriveScheduleDedupeKey(sched.ScheduleGen, sched.NextFireAt.UTC().Unix())
		evID, _ := objectid.RandomID("wev")
		ev := storage.WorkflowEventRecord{
			ID:             evID,
			AccountID:      sched.AccountID,
			Kind:           storage.EventSchedule,
			RootEventID:    evID,
			TrustLevel:     "trusted",
			ActorSubjectID: "system:schedule",
			PayloadJSON:    fmt.Sprintf(`{"schedule":{"cron":%q,"timezone":%q,"scheduled_at":%q}}`, sched.CronExpr, sched.Timezone, sched.NextFireAt.UTC().Format(time.RFC3339)),
			CreatedAt:      now,
		}
		effID, deduped, ierr := e.stores.Workflows.IngestDeduplicatedEvent(ctx, ev, sched.WorkflowID, "schedule", dedupeKey, 24*time.Hour)
		if ierr != nil || deduped {
			continue
		}
		ev.ID = effID
		def, derr := e.stores.Workflows.GetWorkflowDefinition(ctx, sched.AccountID, sched.WorkflowID)
		if derr != nil || !def.Enabled {
			continue
		}
		rev, rerr := e.stores.Workflows.GetRevision(ctx, def.CurrentRevisionDigest)
		if rerr != nil {
			continue
		}
		var wf workflowspec.CompiledWorkflow
		if json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf) != nil {
			continue
		}
		targetRef := storage.DefaultTargetRef
		if resolved, aerr := resolveAccountTargetRef(ctx, e.stores.Auth, sched.AccountID, ""); aerr == nil && resolved != "" {
			targetRef = resolved
		}
		commitID := def.DefinitionCommit
		if e.stores.Repository != nil {
			if head, herr := e.stores.Repository.GetRef(ctx, targetRef); herr == nil && head != nil {
				commitID = head.GetCommitId()
			}
		}
		_, _ = e.LaunchWorkflowForEvent(ctx, wf, def, rev, ev, "", "", commitID, targetRef, nil, false, "", "")
	}
	return fired
}

func nextCronFire(expr, tz string, from time.Time) time.Time {
	loc := time.UTC
	if strings.TrimSpace(tz) != "" {
		if loaded, err := time.LoadLocation(strings.TrimSpace(tz)); err == nil {
			loc = loaded
		}
	}
	sched, err := parseCron5(strings.TrimSpace(expr))
	if err != nil {
		return from.Add(time.Hour).UTC()
	}
	return sched.next(from.In(loc)).UTC()
}

type cron5Schedule struct {
	minutes [60]bool
	hours   [24]bool
	doms    [32]bool
	months  [13]bool
	dows    [7]bool
	domAny  bool
	dowAny  bool
}

func parseCron5(expr string) (cron5Schedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cron5Schedule{}, fmt.Errorf("expected 5 cron fields, got %d", len(fields))
	}
	var s cron5Schedule
	s.domAny = fields[2] == "*"
	s.dowAny = fields[4] == "*"
	if err := parseCronField(fields[0], 0, 59, s.minutes[:]); err != nil {
		return s, err
	}
	if err := parseCronField(fields[1], 0, 23, s.hours[:]); err != nil {
		return s, err
	}
	if err := parseCronField(fields[2], 1, 31, s.doms[:]); err != nil {
		return s, err
	}
	if err := parseCronField(fields[3], 1, 12, s.months[:]); err != nil {
		return s, err
	}
	var dowBits [8]bool
	if err := parseCronField(fields[4], 0, 7, dowBits[:]); err != nil {
		return s, err
	}
	for i := 0; i < 7; i++ {
		s.dows[i] = dowBits[i]
	}
	if dowBits[7] {
		s.dows[0] = true
	}
	return s, nil
}

func parseCronField(field string, minVal, maxVal int, out []bool) error {
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty cron list item")
		}
		step := 1
		rangeExpr := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			rangeExpr = part[:idx]
			n, err := parseCronInt(part[idx+1:])
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid cron step %q", part)
			}
			step = n
		}
		lo, hi := minVal, maxVal
		if rangeExpr != "*" {
			if idx := strings.IndexByte(rangeExpr, '-'); idx >= 0 {
				var err error
				lo, err = parseCronInt(rangeExpr[:idx])
				if err != nil {
					return err
				}
				hi, err = parseCronInt(rangeExpr[idx+1:])
				if err != nil {
					return err
				}
			} else {
				v, err := parseCronInt(rangeExpr)
				if err != nil {
					return err
				}
				lo = v
				if !strings.Contains(part, "/") {
					hi = v
				}
			}
		}
		if lo < minVal || hi > maxVal || lo > hi {
			return fmt.Errorf("cron value out of range [%d,%d]: %q", minVal, maxVal, part)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	return nil
}

func parseCronInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty cron integer")
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid cron integer %q", s)
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

func (s cron5Schedule) matchDay(t time.Time) bool {
	domMatch := s.doms[t.Day()]
	dowMatch := s.dows[int(t.Weekday())]
	if s.domAny && s.dowAny {
		return true
	}
	if s.domAny {
		return dowMatch
	}
	if s.dowAny {
		return domMatch
	}
	return domMatch || dowMatch
}

func (s cron5Schedule) next(from time.Time) time.Time {
	t := from.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for !t.After(limit) {
		if !s.months[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !s.matchDay(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !s.hours[t.Hour()] {
			t = t.Add(time.Hour).Truncate(time.Hour)
			continue
		}
		if !s.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return from.Add(time.Hour)
}

// NewWorkflowProjector returns a commit-watermark FileProjector that compiles
// .gitslice/config.yaml and .gitslice/workflows/*.yaml into the SQL workflow catalog.
func (e *WorkflowEngine) NewWorkflowProjector() projector.FileProjector {
	return &workflowCatalogProjector{engine: e}
}

type workflowCatalogProjector struct {
	engine *WorkflowEngine
}

func (p *workflowCatalogProjector) Name() string { return WorkflowProjectorName }
func (p *workflowCatalogProjector) Version() int { return workflowProjectorVersion }

func (p *workflowCatalogProjector) MatchPath(filePath string) bool {
	clean := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(filePath), "/"))
	if strings.HasSuffix(clean, "/.gitslice/config.yaml") {
		return true
	}
	if strings.Contains(clean, "/.gitslice/workflows/") && (strings.HasSuffix(clean, ".yaml") || strings.HasSuffix(clean, ".yml")) {
		return true
	}
	if strings.Contains(clean, "/.gitslice/automations/") {
		return true
	}
	return false
}

func workflowProblemKey(folder, file, name string, idx int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", folder, file, name, idx)))
	return "prob_" + hex.EncodeToString(sum[:20])
}

func clampVARCHAR(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

// ScanTree implements projector.FullScanProjector so full reconciliations skip
// accounts owned by per-account refs when scanning refs/global/main and avoid
// scanning the repository tree twice.
func (p *workflowCatalogProjector) ScanTree(ctx context.Context, repo storage.RepositoryStore, rootTreeID, account string) ([]string, error) {
	if repo == nil || strings.TrimSpace(rootTreeID) == "" {
		return nil, nil
	}
	var acctPrefixes []string
	if acct := strings.Trim(strings.TrimSpace(account), "/"); acct != "" {
		acctPrefixes = []string{"/" + acct}
	} else {
		roots, err := repo.ListDirectoryAtTree(ctx, rootTreeID, "/")
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range roots {
			if entry.Kind != "directory" || entry.Path == "" {
				continue
			}
			acct := projector.AccountFromPath(entry.Path)
			if acct == "" {
				continue
			}
			// On refs/global/main, skip accounts whose authoritative ref has
			// migrated to refs/accounts/<acct>/main so we neither waste I/O
			// walking frozen trees nor clobber their per-account catalog.
			if p.engine != nil && p.engine.stores.Auth != nil {
				ownerRef, rerr := storage.ResolveAccountTargetRef(ctx, p.engine.stores.Auth, acct)
				if rerr != nil && !errors.Is(rerr, storage.ErrNotFound) {
					return nil, rerr
				}
				if ownerRef != "" && ownerRef != storage.DefaultTargetRef {
					continue
				}
			}
			acctPrefixes = append(acctPrefixes, entry.Path)
		}
	}
	matched := map[string]struct{}{}
	var matchedMu sync.Mutex
	var walkTargets []string
	for _, prefix := range acctPrefixes {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		children, lerr := repo.ListDirectoryAtTree(ctx, rootTreeID, prefix)
		if errors.Is(lerr, storage.ErrNotFound) {
			continue
		}
		if lerr != nil {
			walkTargets = append(walkTargets, prefix)
			continue
		}
		for _, child := range children {
			if child.Kind == "directory" {
				walkTargets = append(walkTargets, child.Path)
			} else if p.MatchPath(child.Path) {
				matched[child.Path] = struct{}{}
			}
		}
	}
	if len(walkTargets) > 0 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for _, target := range walkTargets {
			target := target
			g.Go(func() error {
				var local []string
				err := repo.WalkTreeAtTree(gctx, rootTreeID, target, "", func(ent storage.TreeEntry) (bool, error) {
					if ent.Kind != "directory" && p.MatchPath(ent.Path) {
						local = append(local, ent.Path)
					}
					return true, nil
				})
				if errors.Is(err, storage.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				if len(local) > 0 {
					matchedMu.Lock()
					for _, fp := range local {
						matched[fp] = struct{}{}
					}
					matchedMu.Unlock()
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(matched))
	for fp := range matched {
		out = append(out, fp)
	}
	sort.Strings(out)
	return out, nil
}

func (p *workflowCatalogProjector) Project(ctx context.Context, req projector.ProjectRequest) error {
	if p.engine == nil || p.engine.stores.Workflows == nil || p.engine.stores.Repository == nil {
		return nil
	}
	targetRef := strings.TrimSpace(req.Ref)
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	accountsSet := map[string]struct{}{}
	matchedByAcct := map[string][]string{}
	if acct := strings.TrimSpace(req.Account); acct != "" {
		accountsSet[acct] = struct{}{}
	}
	for _, fp := range req.ChangedPaths {
		if acct := projector.AccountFromPath(fp); acct != "" {
			if req.Account == "" || req.Account == acct {
				accountsSet[acct] = struct{}{}
				matchedByAcct[acct] = append(matchedByAcct[acct], fp)
			}
		}
	}
	for _, fp := range req.RemovedPaths {
		if acct := projector.AccountFromPath(fp); acct != "" {
			if req.Account == "" || req.Account == acct {
				accountsSet[acct] = struct{}{}
			}
		}
	}
	accounts := make([]string, 0, len(accountsSet))
	for acct := range accountsSet {
		accounts = append(accounts, acct)
	}
	sort.Strings(accounts)

	for _, acct := range accounts {
		if p.engine.stores.Auth != nil {
			ownerRef, err := storage.ResolveAccountTargetRef(ctx, p.engine.stores.Auth, acct)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			if ownerRef != "" && ownerRef != targetRef {
				continue
			}
		}
		acctCtx := storage.WithExpectedAccountRef(ctx, acct, targetRef)
		prefetched := matchedByAcct[acct]
		usePrefetched := req.Full && req.ChangedPaths != nil
		if err := p.projectAccount(acctCtx, acct, targetRef, req.CommitID, req.RootTreeID, usePrefetched, prefetched); err != nil {
			return err
		}
	}
	return nil
}

func (p *workflowCatalogProjector) projectAccount(ctx context.Context, account, ref, commitID, rootTreeID string, usePrefetched bool, prefetchedPaths []string) error {
	folderSet := map[string]struct{}{}
	if usePrefetched {
		for _, fp := range prefetchedPaths {
			if !p.MatchPath(fp) {
				continue
			}
			if idx := strings.Index(fp, "/.gitslice/"); idx > 0 {
				folderSet[fp[:idx]] = struct{}{}
			}
		}
	} else {
		err := p.engine.stores.Repository.WalkTreeAtTree(ctx, rootTreeID, "/"+account, "", func(ent storage.TreeEntry) (bool, error) {
			if ent.Kind == "directory" || !p.MatchPath(ent.Path) {
				return true, nil
			}
			if idx := strings.Index(ent.Path, "/.gitslice/"); idx > 0 {
				folderSet[ent.Path[:idx]] = struct{}{}
			}
			return true, nil
		})
		if errors.Is(err, storage.ErrNotFound) {
			return p.engine.stores.Workflows.ReplaceAccountCatalog(ctx, account, storage.WorkflowCatalogSnapshot{
				SourceRef:        ref,
				DefinitionCommit: commitID,
			})
		}
		if err != nil {
			return err
		}
	}
	folders := make([]string, 0, len(folderSet))
	for f := range folderSet {
		folders = append(folders, f)
	}
	sort.Strings(folders)

	now := time.Now().UTC()
	snap := storage.WorkflowCatalogSnapshot{
		SourceRef:        ref,
		DefinitionCommit: commitID,
	}
	for _, folder := range folders {
		cf, loadErr := workflowspec.LoadFolder(ctx, p.engine.tree, rootTreeID, account, folder, workflowspec.ErrNotFound)
		if loadErr != nil {
			cfgFile := folder + "/.gitslice/config.yaml"
			snap.Problems = append(snap.Problems, storage.WorkflowDefinitionProblemRecord{
				AccountID:        account,
				ProblemKey:       workflowProblemKey(folder, cfgFile, "load", 0),
				Folder:           clampVARCHAR(folder, 255),
				ConfigFile:       clampVARCHAR(cfgFile, 512),
				Message:          loadErr.Error(),
				DefinitionCommit: commitID,
				UpdatedAt:        now,
			})
			continue
		}
		if cf == nil {
			continue
		}
		for i, prob := range cf.Problems {
			snap.Problems = append(snap.Problems, storage.WorkflowDefinitionProblemRecord{
				AccountID:        account,
				ProblemKey:       workflowProblemKey(prob.Folder, prob.File, prob.Name, i),
				Folder:           clampVARCHAR(prob.Folder, 255),
				ConfigFile:       clampVARCHAR(prob.File, 512),
				Name:             clampVARCHAR(prob.Name, 128),
				Message:          prob.Message,
				DefinitionCommit: commitID,
				UpdatedAt:        now,
			})
		}
		names := make([]string, 0, len(cf.Workflows))
		for k := range cf.Workflows {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			wf := cf.Workflows[k]
			revDigest := workflowspec.ComputeRevisionDigest(&wf)
			wf.RevisionDigest = revDigest
			specBytes, _ := json.Marshal(wf)

			var targetSliceID, targetSliceHandle, bindingStatus string
			var sliceVersion int64
			var scopeHash string
			if strings.TrimSpace(wf.Slice) != "" && p.engine.stores.Slices != nil {
				acct, slug, ok := strings.Cut(strings.TrimSpace(wf.Slice), "/")
				if ok && strings.EqualFold(acct, account) {
					if sl, serr := p.engine.stores.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slug}); serr == nil && sl != nil {
						targetSliceID = sl.GetId()
						targetSliceHandle = acct + "/" + slug
						sliceVersion = sl.GetDefinition().GetVersion()
						if prefs, perr := normalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths()); perr == nil {
							scopeHash = computeCheckoutScopeHash(prefs)
						}
						bindingStatus = "bound"
					} else {
						bindingStatus = "unresolved"
					}
				}
			}
			authDigest := computeWorkflowAuthorityDigest(&wf, targetSliceID, sliceVersion, scopeHash)

			wfID := clampVARCHAR(wf.ID, 191)
			snap.Revisions = append(snap.Revisions, storage.WorkflowRevisionRecord{
				RevisionDigest:   revDigest,
				AccountID:        account,
				WorkflowID:       wfID,
				CompiledSpecJSON: string(specBytes),
				AuthorityDigest:  authDigest,
				CreatedAt:        now,
			})

			hasManual, hasSched, hasWebhook := false, false, false
			seenTriggerKinds := map[string]struct{}{}
			for _, tr := range wf.Triggers {
				if _, dup := seenTriggerKinds[tr.Event]; !dup {
					seenTriggerKinds[tr.Event] = struct{}{}
					snap.Triggers = append(snap.Triggers, storage.WorkflowDefinitionTriggerRecord{
						AccountID:  account,
						WorkflowID: wfID,
						EventKind:  clampVARCHAR(tr.Event, 64),
						Folder:     clampVARCHAR(wf.Folder, 255),
					})
				}
				if tr.Event == "manual" {
					hasManual = true
				}
				if tr.Event == "schedule" && !hasSched {
					hasSched = true
					snap.Schedules = append(snap.Schedules, storage.WorkflowScheduleRecord{
						AccountID:    account,
						WorkflowID:   wfID,
						Folder:       clampVARCHAR(wf.Folder, 255),
						CronExpr:     clampVARCHAR(tr.Cron, 128),
						Timezone:     clampVARCHAR(firstNonEmptyString(tr.Timezone, "UTC"), 64),
						MissedPolicy: clampVARCHAR(firstNonEmptyString(tr.MissedPolicy, "skip"), 16),
						NextFireAt:   nextCronFire(tr.Cron, tr.Timezone, now),
						ScheduleGen:  1,
						UpdatedAt:    now,
					})
				}
				if tr.Event == "webhook" && !hasWebhook {
					hasWebhook = true
					snap.InboundWebhooks = append(snap.InboundWebhooks, storage.WorkflowInboundWebhookRecord{
						AccountID:         account,
						WorkflowID:        wfID,
						Folder:            clampVARCHAR(wf.Folder, 255),
						SecretName:        clampVARCHAR(tr.WebhookSecret, 128),
						SignatureHeader:   clampVARCHAR(tr.SignatureHeader, 128),
						SignatureScheme:   clampVARCHAR(tr.SignatureScheme, 32),
						DeliveryIDHeader:  clampVARCHAR(tr.DeliveryIDHeader, 128),
						RequireDeliveryID: tr.RequireDeliveryID,
						DedupeTTLSec:      tr.DedupeTTLSec,
						UpdatedAt:         now,
					})
				}
			}

			for _, chk := range wf.Checks {
				snap.Checks = append(snap.Checks, storage.WorkflowDefinitionCheckRecord{
					AccountID:    account,
					WorkflowID:   wfID,
					CheckKey:     clampVARCHAR(chk.Key, 191),
					Folder:       clampVARCHAR(wf.Folder, 255),
					ProducerMode: string(chk.ProducerMode),
					Required:     chk.Required,
					LocalCI:      string(chk.LocalCI),
				})
			}

			origin := "workflow_file"
			if wf.SourceOrigin == "checks_sugar" {
				origin = "config_checks"
			}
			snap.Definitions = append(snap.Definitions, storage.WorkflowDefinitionRecord{
				AccountID:             account,
				WorkflowID:            wfID,
				Name:                  clampVARCHAR(wf.LocalName, 128),
				Folder:                clampVARCHAR(wf.Folder, 255),
				ConfigFile:            clampVARCHAR(wf.ConfigFile, 512),
				SourceOrigin:          origin,
				DisplayName:           clampVARCHAR(wf.Name, 255),
				Description:           wf.Description,
				CurrentRevisionDigest: revDigest,
				TargetSliceID:         targetSliceID,
				TargetSliceHandle:     clampVARCHAR(targetSliceHandle, 191),
				BindingStatus:         bindingStatus,
				Enabled:               wf.Enabled,
				HasManual:             hasManual,
				HasSchedule:           hasSched,
				IsCheckProducer:       len(wf.Checks) > 0,
				SourceRef:             clampVARCHAR(ref, 128),
				DefinitionCommit:      clampVARCHAR(commitID, 128),
				UpdatedAt:             now,
			})
		}
	}

	if err := p.engine.stores.Workflows.ReplaceAccountCatalog(ctx, account, snap); err != nil {
		return err
	}
	if len(snap.Schedules) > 0 {
		earliest := snap.Schedules[0].NextFireAt
		for _, sc := range snap.Schedules[1:] {
			if sc.NextFireAt.Before(earliest) {
				earliest = sc.NextFireAt
			}
		}
		if seq, err := p.engine.preArmAlarm(ctx, earliest); err == nil && seq > 0 {
			p.engine.resolveAlarm(ctx, seq, true, earliest)
		}
	}
	return nil
}

func triggerEventMatchesKind(triggerEvent, eventKind string) bool {
	if triggerEvent == eventKind {
		return true
	}
	if triggerEvent == "changeset" && (eventKind == storage.EventChangesetCreated || eventKind == storage.EventChangesetUpdated) {
		return true
	}
	if triggerEvent == "push" && eventKind == storage.EventChangesetSubmitted {
		return true
	}
	return false
}

func workflowTriggersOnEventKind(wf workflowspec.CompiledWorkflow, eventKind string) bool {
	for _, tr := range wf.Triggers {
		if triggerEventMatchesKind(tr.Event, eventKind) {
			return true
		}
	}
	return false
}

func workflowMatchesEvent(wf workflowspec.CompiledWorkflow, ev storage.Event, entities storage.EventEntities) bool {
	matchedTrigger := false
	for _, tr := range wf.Triggers {
		if !triggerEventMatchesKind(tr.Event, ev.Kind) {
			continue
		}
		if len(tr.Paths) > 0 && len(ev.ChangedPaths) > 0 {
			if !anyPathMatchesPatterns(wf.Folder, ev.ChangedPaths, tr.Paths) {
				continue
			}
		}
		if tr.Filter != nil && len(tr.Filter.Slices) > 0 && entities.Slice != nil && entities.Slice.GetRef() != nil {
			handle := entities.Slice.GetRef().GetAccount() + "/" + entities.Slice.GetRef().GetSlice()
			ok := false
			for _, allowed := range tr.Filter.Slices {
				if strings.EqualFold(strings.TrimSpace(allowed), handle) || strings.EqualFold(strings.TrimSpace(allowed), entities.Slice.GetRef().GetSlice()) {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		matchedTrigger = true
		break
	}
	return matchedTrigger
}

func workflowMatchesPaths(wf workflowspec.CompiledWorkflow, changedPaths []string) bool {
	if len(changedPaths) == 0 {
		return true
	}
	var allPatterns []string
	for _, tr := range wf.Triggers {
		if len(tr.Paths) > 0 {
			allPatterns = append(allPatterns, tr.Paths...)
		}
	}
	if len(allPatterns) == 0 {
		// Default folder containment match.
		for _, p := range changedPaths {
			if pathWithinFolder(p, wf.Folder) {
				return true
			}
		}
		return false
	}
	return anyPathMatchesPatterns(wf.Folder, changedPaths, allPatterns)
}

func anyPathMatchesPatterns(folder string, changedPaths, patterns []string) bool {
	folderPrefix := strings.TrimRight(folder, "/") + "/"
	for _, p := range changedPaths {
		canon := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(p), "/"))
		if !pathWithinFolder(canon, folder) {
			continue
		}
		rel := strings.TrimPrefix(canon, folderPrefix)
		for _, pat := range patterns {
			cleanPat := strings.TrimPrefix(strings.TrimSpace(pat), "/")
			if ok, _ := doublestar.Match(cleanPat, rel); ok {
				return true
			}
			if ok, _ := doublestar.Match(cleanPat, canon); ok {
				return true
			}
		}
	}
	return false
}

func buildEvidenceFingerprintInput(wf workflowspec.CompiledWorkflow, chk workflowspec.CompiledCheck, patchset *corev1.Patchset) workflowspec.EvidenceFingerprintInput {
	containerDigest := "none"
	serviceDigests := map[string]string{}
	if wf.Bash != nil && wf.Bash.Container != nil {
		raw, _ := json.Marshal(wf.Bash.Container)
		sum := sha256.Sum256(raw)
		containerDigest = "sha256:" + hex.EncodeToString(sum[:])
		for name, svc := range wf.Bash.Container.ResolvedServices {
			serviceDigests[name] = svc.ImageDigest
		}
	} else if wf.Bash != nil {
		raw, _ := json.Marshal(wf.Bash)
		sum := sha256.Sum256(raw)
		containerDigest = "sha256:" + hex.EncodeToString(sum[:])
	}
	trustClass := workflowspec.TrustClassHosted
	if wf.RunsOn != nil {
		trustClass = wf.RunsOn.TrustClass
	}
	baseCommit := ""
	if chk.BaseSensitive {
		baseCommit = patchset.GetBaseCommitId()
	}
	return workflowspec.EvidenceFingerprintInput{
		ResultTreeID:           patchset.GetResultTreeId(),
		BaseCommitID:           baseCommit,
		ProducerRevisionDigest: wf.RevisionDigest,
		ServiceImageDigests:    serviceDigests,
		ContainerSpecDigest:    containerDigest,
		CheckoutScopeHash:      computeCheckoutScopeHash([]string{wf.Folder}),
		RunnerTrustClass:       trustClass,
		SecurityPolicyDigest:   string(wf.Egress),
	}
}

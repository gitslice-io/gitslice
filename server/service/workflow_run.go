package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WorkflowRunService implements gitslice.core.v1.WorkflowRunService (all 13 RPCs)
// plus the v2 /v1/runs/*, /v1/webhooks/*, and /internal/scheduler-tick HTTP APIs.
type WorkflowRunService struct {
	Auth             storage.AuthStore
	Runners          storage.RunnerStore
	Changesets       storage.ChangesetStore
	Blobs            storage.BlobStore
	Slices           storage.SliceStore
	Issues           storage.IssueStore
	Repository       storage.RepositoryStore
	Workflows        storage.WorkflowV2Store
	Tree             TreeFiles
	ChangesetService *ChangesetService
	CodeIntel        *CodeIntelService
	Engine           *WorkflowEngine
	watch            *notification.WatchHub
	latestCLIVersion func(context.Context) string

	archiveManifestMu sync.Mutex
	archiveManifests  map[string]cachedArchiveManifest
}

var _ corev1.WorkflowRunServiceServer = (*WorkflowRunService)(nil)

type verifiedRunCall struct {
	claims workflows.RunTokenClaims
	run    storage.WorkflowRunRecord
	inv    storage.WorkflowInvocationRecord
	wf     workflowspec.CompiledWorkflow
}

func (s *WorkflowRunService) verifyDispatcherKey(provided string) error {
	if s == nil || s.Engine == nil || s.Engine.DispatchSecret() == "" {
		return status.Error(codes.FailedPrecondition, "hosted workflow dispatch secret is not configured")
	}
	expected := s.Engine.DispatchSecret()
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(provided)), []byte(expected)) != 1 {
		return status.Error(codes.Unauthenticated, "invalid workflow dispatcher key")
	}
	return nil
}

func (s *WorkflowRunService) verifyRunToken(ctx context.Context, rawToken string, op workflows.CapabilityOp, checkKey string) (*verifiedRunCall, error) {
	if s == nil || s.Workflows == nil || s.Engine == nil {
		return nil, status.Error(codes.Unavailable, "workflow runtime is not configured")
	}
	claims, err := workflows.VerifyRunToken(s.Engine.TokenKey(), strings.TrimSpace(rawToken), time.Now().UTC(), op, checkKey)
	if err != nil {
		switch {
		case errors.Is(err, workflows.ErrCapabilityDeny), errors.Is(err, workflows.ErrCheckNotAllowed):
			return nil, status.Error(codes.PermissionDenied, err.Error())
		default:
			return nil, status.Error(codes.Unauthenticated, err.Error())
		}
	}
	if err := s.Workflows.VerifyActiveRunAccess(ctx, claims.RunID, claims.ExecutionEpoch); err != nil {
		if errors.Is(err, storage.ErrStaleEpoch) {
			return nil, status.Error(codes.FailedPrecondition, "execution epoch stale or lease revoked")
		}
		return nil, grpcError(err)
	}
	run, err := s.Workflows.GetRun(ctx, claims.RunID)
	if err != nil {
		return nil, grpcError(err)
	}
	inv, err := s.Workflows.GetInvocation(ctx, run.InvocationID)
	if err != nil {
		return nil, grpcError(err)
	}
	var wf workflowspec.CompiledWorkflow
	if rev, rerr := s.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
		_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
		wf = effectiveWorkflowForRun(wf, run)
	}
	return &verifiedRunCall{claims: claims, run: run, inv: inv, wf: wf}, nil
}

func (s *WorkflowRunService) mintRunTokenFor(run storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) (string, []string, error) {
	wf = effectiveWorkflowForRun(wf, run)
	ops := []workflows.CapabilityOp{
		workflows.OpHeartbeat,
		workflows.OpAppendLog,
		workflows.OpSetOutput,
		workflows.OpSetDetailsURL,
		workflows.OpFinishRun,
		workflows.OpReadTree,
		workflows.OpReadState,
		workflows.OpWriteState,
		workflows.OpStageArtifact,
		workflows.OpReadCache,
		workflows.OpWriteCache,
	}
	for _, capName := range wf.Capabilities {
		switch capName {
		case "codeintel_publish":
			ops = append(ops, workflows.OpStageCodeIntel)
		case "regeneration_writeback":
			ops = append(ops, workflows.OpRegenWriteback)
		}
	}
	var allowedChecks []string
	for _, chk := range wf.Checks {
		if run.IsRoot && (chk.ProducerMode == workflowspec.ProducerWorkflow || chk.ProducerMode == workflowspec.ProducerExplicit) {
			allowedChecks = append(allowedChecks, chk.Key)
		} else if !run.IsRoot && chk.ProducerMode == workflowspec.ProducerStep && chk.ProducerStepID == run.StepKey {
			allowedChecks = append(allowedChecks, chk.Key)
		} else if !run.IsRoot && chk.ProducerMode == workflowspec.ProducerExplicit {
			allowedChecks = append(allowedChecks, chk.Key)
		}
	}
	if len(allowedChecks) > 0 {
		ops = append(ops, workflows.OpReportCheck)
	}

	exp := time.Now().UTC().Add(2 * time.Hour)
	if run.Deadline != nil && run.Deadline.After(time.Now().UTC()) {
		exp = run.Deadline.Add(5 * time.Minute)
	}
	claims := workflows.RunTokenClaims{
		RunID:            run.ID,
		InvocationID:     run.InvocationID,
		Attempt:          run.Attempt,
		ExecutionEpoch:   run.ExecutionEpoch,
		StepID:           run.StepKey,
		AccountID:        run.AccountID,
		SubjectID:        run.SubjectID,
		RequirementSetID: inv.RequirementSetID,
		AllowedOps:       ops,
		AllowedChecks:    allowedChecks,
		IsPreview:        inv.IsPreview,
		TrustLevel:       firstNonEmptyString(inv.TrustLevel, "trusted"),
		ExpiresAtUnix:    exp.Unix(),
	}
	tok, err := workflows.MintRunToken(s.Engine.TokenKey(), claims)
	if err != nil {
		return "", nil, err
	}
	opStrs := make([]string, 0, len(ops))
	for _, o := range ops {
		opStrs = append(opStrs, string(o))
	}
	return tok, opStrs, nil
}

// StartRun atomically starts a queued hosted run and mints its epoch-scoped capability token.
func (s *WorkflowRunService) StartRun(ctx context.Context, req *corev1.StartWorkflowRunRequest) (*corev1.StartWorkflowRunResponse, error) {
	if err := s.verifyDispatcherKey(req.GetDispatcherKey()); err != nil {
		return nil, err
	}
	runID := strings.TrimSpace(req.GetRunId())
	if runID == "" {
		return nil, status.Error(codes.InvalidArgument, "run_id is required")
	}
	leaseID, _ := objectid.RandomID("wls")
	wakeAt := time.Now().UTC().Add(defaultHostedLeaseTTL)
	pendingSeq, _ := s.Engine.preArmAlarm(ctx, wakeAt)
	run, lease, err := s.Workflows.StartHostedRun(ctx, runID, leaseID, pendingSeq, defaultHostedLeaseTTL)
	s.Engine.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	if err != nil {
		return nil, grpcError(err)
	}
	return s.buildStartRunResponse(ctx, run, lease, true)
}

// StartCallback atomically resumes a waiting run using its single-use callback token.
func (s *WorkflowRunService) StartCallback(ctx context.Context, req *corev1.StartWorkflowCallbackRequest) (*corev1.StartWorkflowRunResponse, error) {
	if err := s.verifyDispatcherKey(req.GetDispatcherKey()); err != nil {
		return nil, err
	}
	runID := strings.TrimSpace(req.GetRunId())
	cbToken := strings.TrimSpace(req.GetCallbackToken())
	if runID == "" || cbToken == "" {
		return nil, status.Error(codes.InvalidArgument, "run_id and callback_token are required")
	}
	existing, err := s.Workflows.GetRun(ctx, runID)
	if err != nil {
		return nil, grpcError(err)
	}
	if existing.CallbackTokenHash == "" || !workflows.VerifyCallbackTokenHash(cbToken, existing.CallbackTokenHash) {
		return nil, status.Error(codes.Unauthenticated, "invalid or already consumed callback token")
	}
	leaseID, _ := objectid.RandomID("wls")
	wakeAt := time.Now().UTC().Add(defaultHostedLeaseTTL)
	pendingSeq, _ := s.Engine.preArmAlarm(ctx, wakeAt)
	run, lease, err := s.Workflows.StartCallbackWithToken(ctx, runID, existing.CallbackTokenHash, leaseID, pendingSeq, defaultHostedLeaseTTL)
	s.Engine.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	if err != nil {
		return nil, grpcError(err)
	}
	return s.buildStartRunResponse(ctx, run, lease, false)
}

func (s *WorkflowRunService) buildStartRunResponse(ctx context.Context, run storage.WorkflowRunRecord, lease storage.WorkflowLeaseRecord, resetExecutionDeadline bool) (*corev1.StartWorkflowRunResponse, error) {
	inv, err := s.Workflows.GetInvocation(ctx, run.InvocationID)
	if err != nil {
		return nil, grpcError(err)
	}
	rev, err := s.Workflows.GetRevision(ctx, inv.RevisionDigest)
	if err != nil {
		return nil, grpcError(err)
	}
	var wf workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
		return nil, status.Errorf(codes.Internal, "decode revision spec: %v", err)
	}
	wf = effectiveWorkflowForRun(wf, run)
	if resetExecutionDeadline {
		startedAt := time.Now().UTC()
		if run.StartedAt != nil && !run.StartedAt.IsZero() {
			startedAt = run.StartedAt.UTC()
		}
		execDeadline := startedAt.Add(workflowRunExecutionTimeout(wf, run.StepKey))
		if derr := s.Workflows.SetRunDeadline(ctx, run.ID, run.ExecutionEpoch, &execDeadline); derr == nil {
			run.Deadline = &execDeadline
		}
	}
	runToken, allowedOps, err := s.mintRunTokenFor(run, inv, wf)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "mint run token: %v", err)
	}
	ev, _ := s.Workflows.GetWorkflowEvent(ctx, run.EventID)

	// Resolve folder secrets (withholding for untrusted or preview runs unless explicitly allowed).
	secretsMap := map[string]string{}
	if canInjectRunSecrets(ctx, s.Workflows, inv, run) && (len(wf.Secrets) > 0 || len(wf.SecretBindings) > 0) {
		var serr error
		secretsMap, _, serr = resolveAuthorizedRunSecrets(ctx, s.Slices, wf, run.Folder)
		if serr != nil {
			errMsg := serr.Error()
			_ = s.Workflows.SetRunFailureDetails(ctx, run.ID, run.ExecutionEpoch, errMsg, 0, "")
			_, _ = s.Workflows.FinishRunAndPromoteStaged(ctx, run.ID, run.ExecutionEpoch, "infra_error", "config_error", nil)
			if s.Engine != nil {
				if done, gerr := s.Workflows.GetRun(ctx, run.ID); gerr == nil {
					s.Engine.OnRunFinalized(ctx, done)
				}
			}
			return nil, status.Error(codes.FailedPrecondition, errMsg)
		}
	}

	// Load worker modules if worker action (checking expanded template source
	// tree first, then <folder>/.gitslice/<entry>, then <folder>/<entry>).
	modules := map[string]string{}
	mainMod := ""
	if wf.ExecutorKind == workflowspec.ExecutorWorker && wf.Worker != nil && s.Repository != nil {
		if wf.TemplateTreeID != "" && wf.TemplateSourceFolder != "" {
			candidate := path.Clean(path.Join(wf.TemplateSourceFolder, wf.Worker.Entry))
			if data, rerr := s.Tree.ReadFile(ctx, wf.TemplateTreeID, candidate); rerr == nil {
				mainMod = wf.Worker.Entry
				modules[mainMod] = string(data)
			}
		}
		if mainMod == "" && run.DefinitionCommitID != "" {
			if treeID, terr := s.Repository.RootTreeForCommit(ctx, run.DefinitionCommitID); terr == nil && treeID != "" {
				for _, candidate := range []string{
					path.Clean(path.Join(run.Folder, ".gitslice", wf.Worker.Entry)),
					path.Clean(path.Join(run.Folder, wf.Worker.Entry)),
				} {
					if data, rerr := s.Tree.ReadFile(ctx, treeID, candidate); rerr == nil {
						mainMod = wf.Worker.Entry
						modules[mainMod] = string(data)
						break
					}
				}
			}
		}
	}

	resp := &corev1.StartWorkflowRunResponse{
		Run:            workflowRunRecordToProto(run, &inv, nil, nil),
		ExecutionEpoch: int32(run.ExecutionEpoch),
		LeaseId:        lease.LeaseID,
		EventJson:      ev.PayloadJSON,
		Modules:        modules,
		MainModule:     mainMod,
		CodeHash:       rev.RevisionDigest,
		Secrets:        secretsMap,
		Reveal:         resolveWorkflowReveal(wf),
		Network:        append([]string(nil), wf.Network...),
		RunToken:       runToken,
		AllowedOps:     allowedOps,
		StateJson:      run.StateJSON,
		Action:         run.Action,
		Egress:         string(wf.Egress),
		TimeoutMs:      wf.TimeoutMS,
		PinnedCommitId: run.PinnedCommitID,
	}
	if s.Engine != nil {
		if base := s.Engine.CallbackBaseURL(); base != "" {
			nonce, _ := objectid.RandomID("cbn")
			rawToken, tokenHash := workflows.MintCallbackTokenHash(s.Engine.TokenKey(), run.ID, run.ExecutionEpoch, nonce)
			if err := s.Workflows.SetRunCallbackTokenHash(ctx, run.ID, run.ExecutionEpoch, tokenHash); err == nil {
				resp.CallbackUrl = base + "/cb/" + run.ID + "/" + rawToken
			}
		}
	}
	if run.Deadline != nil {
		resp.DeadlineUnixMs = run.Deadline.UTC().UnixMilli()
	}
	if strings.TrimSpace(run.InputsJSON) != "" {
		var inputs map[string]string
		if json.Unmarshal([]byte(run.InputsJSON), &inputs) == nil {
			resp.Inputs = inputs
		}
	}
	// Enrich EventJson with resolved inputs and workflow/run metadata so hosted
	// worker scripts (onEvent(event, gs)) can read event.inputs, event.workflow,
	// and event.automation across both domain events and manual/template runs.
	eventObj := map[string]any{}
	if strings.TrimSpace(resp.EventJson) != "" {
		_ = json.Unmarshal([]byte(resp.EventJson), &eventObj)
	}
	if _, ok := eventObj["event"]; !ok && run.EventKind != "" {
		eventObj["event"] = run.EventKind
	}
	if _, ok := eventObj["workflow"]; !ok && run.WorkflowID != "" {
		eventObj["workflow"] = map[string]any{
			"id":      run.WorkflowID,
			"folder":  run.Folder,
			"account": run.AccountID,
		}
	}
	if _, ok := eventObj["automation"]; !ok && run.WorkflowID != "" {
		eventObj["automation"] = map[string]any{
			"id":     run.WorkflowID,
			"folder": run.Folder,
		}
	}
	if _, ok := eventObj["run"]; !ok && run.ID != "" {
		eventObj["run"] = map[string]any{
			"id":      run.ID,
			"attempt": run.Attempt,
		}
	}
	if len(resp.Inputs) > 0 {
		eventObj["inputs"] = resp.Inputs
	}
	if encoded, merr := json.Marshal(eventObj); merr == nil {
		resp.EventJson = string(encoded)
	}
	if strings.TrimSpace(run.CheckoutPrefixesJSON) != "" {
		var prefs []string
		if json.Unmarshal([]byte(run.CheckoutPrefixesJSON), &prefs) == nil {
			resp.CheckoutPrefixes = prefs
			if len(prefs) > 0 {
				resp.CheckoutLayout = "account_relative"
			}
		}
	}
	if wf.Bash != nil {
		resp.BashScript = wf.Bash.Run
		if resp.BashScript == "" && wf.Bash.Script != "" && s.Repository != nil {
			if wf.TemplateTreeID != "" && wf.TemplateSourceFolder != "" {
				candidate := path.Clean(path.Join(wf.TemplateSourceFolder, wf.Bash.Script))
				if data, rerr := s.Tree.ReadFile(ctx, wf.TemplateTreeID, candidate); rerr == nil {
					resp.BashScript = string(data)
				}
			}
			if resp.BashScript == "" && run.DefinitionCommitID != "" {
				if treeID, terr := s.Repository.RootTreeForCommit(ctx, run.DefinitionCommitID); terr == nil && treeID != "" {
					for _, candidate := range []string{
						path.Clean(path.Join(run.Folder, ".gitslice", wf.Bash.Script)),
						path.Clean(path.Join(run.Folder, wf.Bash.Script)),
					} {
						if data, rerr := s.Tree.ReadFile(ctx, treeID, candidate); rerr == nil {
							resp.BashScript = string(data)
							break
						}
					}
				}
			}
		}
		resp.BashRuntime = wf.Bash.Runtime
		resp.BashSize = wf.Bash.Size
		resp.BashCheckout = wf.Bash.Checkout
		resp.BashInclude = append([]string(nil), wf.Bash.Include...)
		resp.BashWorkingDir = wf.Bash.WorkingDir
		resp.BashEnv = wf.Bash.Env
	}
	if s.Engine != nil {
		s.Engine.notifyRunUpdated(ctx, run)
	}
	return resp, nil
}

// FinishRun atomically concludes an active run attempt, promoting staged artifacts
// and staged SCIP code intelligence ONLY on fenced conclusion == "success".
func (s *WorkflowRunService) FinishRun(ctx context.Context, req *corev1.FinishWorkflowRunRequest) (*corev1.WorkflowRun, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpFinishRun, "")
	if err != nil {
		return nil, err
	}
	if req.GetWaitForCallback() {
		nonce, _ := objectid.RandomID("cbn")
		_, tokenHash := workflows.MintCallbackTokenHash(s.Engine.TokenKey(), call.run.ID, call.run.ExecutionEpoch, nonce)
		_ = s.Workflows.SetRunCallbackTokenHash(ctx, call.run.ID, call.run.ExecutionEpoch, tokenHash)
		deadline := time.Now().UTC().Add(defaultCallbackTimeout)
		if err := s.Workflows.ReleaseLeaseForCallback(ctx, call.run.ID, call.run.ExecutionEpoch, deadline); err != nil {
			return nil, grpcError(err)
		}
		updated, err := s.Workflows.GetRun(ctx, call.run.ID)
		if err != nil {
			return nil, grpcError(err)
		}
		s.Engine.notifyRunUpdated(ctx, updated)
		return workflowRunRecordToProto(updated, &call.inv, nil, nil), nil
	}

	conclusion := strings.TrimSpace(req.GetConclusion())
	if conclusion == "" {
		conclusion = "success"
	}
	var metricsJSON string
	if req.GetMetrics() != nil {
		if raw, merr := json.Marshal(req.GetMetrics()); merr == nil {
			metricsJSON = string(raw)
		}
	}
	errMsg := ""
	if conclusion != "success" && conclusion != "skipped" {
		errMsg = strings.TrimSpace(req.GetError())
	}
	if errMsg != "" || metricsJSON != "" {
		_ = s.Workflows.SetRunFailureDetails(ctx, call.run.ID, call.claims.ExecutionEpoch, errMsg, 0, metricsJSON)
	}
	exitCode := int(req.GetExitCode())
	promotedCodeIntel, err := s.Workflows.FinishRunAndPromoteStaged(ctx, call.run.ID, call.claims.ExecutionEpoch, conclusion, strings.TrimSpace(req.GetReason()), &exitCode)
	if err != nil {
		return nil, grpcError(err)
	}

	// Promote staged SCIP uploads to public CodeIntelService ONLY after fenced finish succeeds (H28).
	if conclusion == "success" && len(promotedCodeIntel) > 0 && s.CodeIntel != nil && s.Tree.Objects != nil {
		for _, staged := range promotedCodeIntel {
			s.promoteStagedCodeIntel(ctx, call.run, staged)
		}
	}

	finished, err := s.Workflows.GetRun(ctx, call.run.ID)
	if err != nil {
		return nil, grpcError(err)
	}
	if s.Engine != nil {
		s.Engine.OnRunFinalized(ctx, finished)
	}
	return workflowRunRecordToProto(finished, &call.inv, nil, nil), nil
}

func (s *WorkflowRunService) promoteStagedCodeIntel(ctx context.Context, run storage.WorkflowRunRecord, staged storage.StagedCodeIntelRecord) {
	if s.CodeIntel == nil || s.Slices == nil || s.Tree.Objects == nil {
		return
	}
	sl, err := s.Slices.Get(ctx, staged.SliceID)
	if err != nil || sl == nil {
		return
	}
	rc, err := s.Tree.Objects.Get(ctx, staged.ObjectKey, 0, 0)
	if err != nil {
		return
	}
	defer rc.Close()
	data, err := readAllBounded(rc, 256<<20)
	if err != nil {
		return
	}
	allowPath := func(canonicalPath string) bool {
		return ensureRepositoryPathInSlice(sl, canonicalPath) == nil && pathWithinFolder(canonicalPath, run.Folder)
	}
	if _, err := s.CodeIntel.IngestSCIPIndex(ctx, sl, staged.CommitID, staged.PathPrefix, staged.Indexer, "", data, workflowActorPrefix+run.ID, allowPath); err != nil {
		slog.WarnContext(ctx, "failed to promote staged codeintel index; retaining staged object",
			"run_id", run.ID,
			"slice_id", staged.SliceID,
			"object_key", staged.ObjectKey,
			"error", err,
		)
		return
	}
	if strings.HasPrefix(staged.ObjectKey, "staged-codeintel/") {
		if delErr := s.Tree.Objects.Delete(ctx, staged.ObjectKey); delErr != nil && !errors.Is(delErr, storage.ErrNotFound) && !errors.Is(delErr, os.ErrNotExist) {
			slog.WarnContext(ctx, "best-effort delete of promoted staged codeintel object failed",
				"run_id", run.ID,
				"object_key", staged.ObjectKey,
				"error", delErr,
			)
		}
	}
}

// AppendRunLog appends epoch-fenced log lines and notifies live WatchHub subscribers.
func (s *WorkflowRunService) AppendRunLog(ctx context.Context, req *corev1.AppendWorkflowRunLogRequest) (*corev1.Empty, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpAppendLog, "")
	if err != nil {
		return nil, err
	}
	for _, line := range req.GetLines() {
		if line == nil || line.GetText() == "" {
			continue
		}
		stream := firstNonEmptyString(strings.TrimSpace(line.GetStream()), "stdout")
		_, seq, err := s.Workflows.AppendRunLog(ctx, call.run.ID, call.claims.ExecutionEpoch, 0, stream, line.GetText())
		if err != nil {
			return nil, grpcError(err)
		}
		if s.watch != nil {
			s.watch.NotifyRunLog(ctx, call.run.ID, notification.RunLogSignal{
				Seq:            seq,
				ExecutionEpoch: int32(call.claims.ExecutionEpoch),
				Stream:         stream,
				Chunk:          line.GetText(),
			})
		}
	}
	return &corev1.Empty{}, nil
}

// GetRunState reads durable state_json for an active run.
func (s *WorkflowRunService) GetRunState(ctx context.Context, req *corev1.WorkflowRunTokenRequest) (*corev1.WorkflowRunState, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpReadState, "")
	if err != nil {
		return nil, err
	}
	if call.wf.Agent != nil {
		return nil, status.Error(codes.PermissionDenied, "run state is server-managed for agent workflows")
	}
	st, err := s.Workflows.GetRunState(ctx, call.run.ID, call.claims.ExecutionEpoch)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.WorkflowRunState{StateJson: st}, nil
}

// SetRunState updates durable state_json for an active run.
func (s *WorkflowRunService) SetRunState(ctx context.Context, req *corev1.SetWorkflowRunStateRequest) (*corev1.Empty, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpWriteState, "")
	if err != nil {
		return nil, err
	}
	if call.wf.Agent != nil {
		return nil, status.Error(codes.PermissionDenied, "run state is server-managed for agent workflows")
	}
	if err := s.Workflows.SetRunState(ctx, call.run.ID, call.claims.ExecutionEpoch, req.GetStateJson()); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

// SetRunDetailsUrl updates details_url for an active run.
func (s *WorkflowRunService) SetRunDetailsUrl(ctx context.Context, req *corev1.SetWorkflowRunDetailsUrlRequest) (*corev1.Empty, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpSetDetailsURL, "")
	if err != nil {
		return nil, err
	}
	if err := s.Workflows.SetRunDetailsURL(ctx, call.run.ID, call.claims.ExecutionEpoch, strings.TrimSpace(req.GetDetailsUrl())); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

// SetRunOutput records a named output key/value on an active run.
func (s *WorkflowRunService) SetRunOutput(ctx context.Context, req *corev1.SetWorkflowRunOutputRequest) (*corev1.Empty, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpSetOutput, "")
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(req.GetKey())
	if !workflowspec.ValidOutputKey(key) {
		return nil, status.Errorf(codes.InvalidArgument, "invalid output key %q", key)
	}
	if err := s.Workflows.SetRunOutput(ctx, call.run.ID, call.claims.ExecutionEpoch, key, req.GetValue()); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

// ReportCheck records append-only CheckEvidence and updates CheckVerdict strictly
// for a check owned by this run's declared check producer scope (C2, H17).
func (s *WorkflowRunService) ReportCheck(ctx context.Context, req *corev1.ReportWorkflowCheckRequest) (*corev1.CheckVerdict, error) {
	rawKey := strings.TrimSpace(req.GetCheckKey())
	if rawKey == "" {
		return nil, status.Error(codes.InvalidArgument, "check_key is required")
	}
	// First verify OpReportCheck to get folder context, then qualify local check name if needed.
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpReportCheck, "")
	if err != nil {
		return nil, err
	}
	checkKey := rawKey
	if !strings.Contains(checkKey, "/") {
		if qualified, qerr := workflowspec.QualifyID(call.run.AccountID, call.run.Folder, checkKey); qerr == nil {
			checkKey = qualified
		}
	}
	if !call.claims.CanReportCheck(checkKey) {
		return nil, status.Errorf(codes.PermissionDenied, "run %s is not authorized to report check %q", call.run.ID, checkKey)
	}
	if call.run.SubjectID == "" || call.inv.RequirementSetID == "" {
		return nil, status.Error(codes.FailedPrecondition, "run is not bound to a validation subject")
	}

	reportedStatus := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	switch reportedStatus {
	case "running", "passed", "failed", "skipped":
	default:
		return nil, status.Errorf(codes.InvalidArgument, "invalid check status %q", reportedStatus)
	}
	evKind := "platform_execution"
	if call.run.ExecutionTarget == "runner" {
		evKind = "runner_execution"
	}
	annsJSON := ""
	if len(req.GetAnnotations()) > 0 {
		if raw, merr := json.Marshal(req.GetAnnotations()); merr == nil {
			annsJSON = string(raw)
		}
	}
	targetReqSetID := call.inv.RequirementSetID
	if s.Engine != nil {
		targetReqSetID = s.Engine.resolveCheckTargetRequirementSetID(ctx, call.run, call.inv, checkKey)
	}
	evID, _ := objectid.RandomID("cev")
	epoch := call.claims.ExecutionEpoch
	ev := storage.CheckEvidenceRecord{
		ID:               evID,
		SubjectID:        call.run.SubjectID,
		RequirementSetID: targetReqSetID,
		CheckKey:         checkKey,
		EvidenceKind:     evKind,
		ReportedStatus:   reportedStatus,
		InvocationID:     call.run.InvocationID,
		RunID:            call.run.ID,
		ExecutionEpoch:   &epoch,
		Summary:          strings.TrimSpace(req.GetSummary()),
		DetailsURL:       strings.TrimSpace(req.GetDetailsUrl()),
		AnnotationsJSON:  annsJSON,
	}
	verdict, err := s.Workflows.RecordCheckEvidenceAndVerdict(ctx, ev, false)
	if err != nil {
		return nil, grpcError(err)
	}
	if s.watch != nil && call.run.ChangesetID != "" {
		s.watch.NotifyChangeset(ctx, call.run.ChangesetID, "check.updated")
	}
	subj, _ := s.Workflows.GetValidationSubject(ctx, call.run.SubjectID)
	_, reqs, _ := s.Workflows.GetRequirementSet(ctx, targetReqSetID)
	var matchedReq storage.CheckRequirementRecord
	for _, r := range reqs {
		if r.CheckKey == checkKey {
			matchedReq = r
			break
		}
	}
	return checkVerdictToProto(subj, matchedReq, &verdict, &ev, nil, 1, false, false), nil
}

// ReadFile reads one file within the run's authorized checkout scope.
func (s *WorkflowRunService) ReadFile(ctx context.Context, req *corev1.WorkflowReadFileRequest) (*corev1.WorkflowReadFileResponse, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpReadTree, "")
	if err != nil {
		return nil, err
	}
	targetPath, err := s.resolveScopedRunPath(call, req.GetPath())
	if err != nil {
		return nil, err
	}
	rootTreeID, err := s.resolveRunReadTree(ctx, call, req.GetAt())
	if err != nil {
		return nil, err
	}
	data, err := s.Tree.ReadFile(ctx, rootTreeID, targetPath)
	if errors.Is(err, workflowspec.ErrNotFound) {
		return &corev1.WorkflowReadFileResponse{Found: false}, nil
	}
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.WorkflowReadFileResponse{Found: true, Content: data}, nil
}

// ListDirectory lists entries in a directory within the run's authorized checkout scope.
func (s *WorkflowRunService) ListDirectory(ctx context.Context, req *corev1.WorkflowListDirectoryRequest) (*corev1.WorkflowListDirectoryResponse, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpReadTree, "")
	if err != nil {
		return nil, err
	}
	targetPath, err := s.resolveScopedRunPath(call, req.GetPath())
	if err != nil {
		return nil, err
	}
	rootTreeID, err := s.resolveRunReadTree(ctx, call, req.GetAt())
	if err != nil {
		return nil, err
	}
	entries, err := s.Repository.ListDirectoryAtTree(ctx, rootTreeID, targetPath)
	if errors.Is(err, storage.ErrNotFound) {
		return &corev1.WorkflowListDirectoryResponse{Found: false}, nil
	}
	if err != nil {
		return nil, grpcError(err)
	}
	resp := &corev1.WorkflowListDirectoryResponse{Found: true}
	for _, ent := range entries {
		resp.Entries = append(resp.Entries, &corev1.WorkflowDirectoryEntry{
			Name: path.Base(ent.Path),
			Path: ent.Path,
			Kind: ent.Kind,
		})
	}
	return resp, nil
}

// GetChangeset returns the changeset associated with this run.
func (s *WorkflowRunService) GetChangeset(ctx context.Context, req *corev1.WorkflowRunTokenRequest) (*corev1.Changeset, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpReadTree, "")
	if err != nil {
		return nil, err
	}
	if call.run.ChangesetID == "" || s.Changesets == nil {
		return nil, status.Error(codes.FailedPrecondition, "run is not associated with a changeset")
	}
	cs, err := s.Changesets.Get(ctx, call.run.ChangesetID)
	if err != nil {
		return nil, grpcError(err)
	}
	return cs, nil
}

// DiffChangeset computes the unified diff for the run's associated changeset.
func (s *WorkflowRunService) DiffChangeset(ctx context.Context, req *corev1.WorkflowDiffChangesetRequest) (*corev1.DiffChangesetResponse, error) {
	call, err := s.verifyRunToken(ctx, req.GetRunToken(), workflows.OpReadTree, "")
	if err != nil {
		return nil, err
	}
	if call.run.ChangesetID == "" || s.ChangesetService == nil {
		return nil, status.Error(codes.FailedPrecondition, "run is not associated with a changeset")
	}
	internalCtx := authctx.WithoutAuth(ctx)
	if call.run.TriggeredBy != "" {
		internalCtx = authctx.WithSubjectID(internalCtx, call.run.TriggeredBy)
	}
	return s.ChangesetService.DiffChangeset(internalCtx, &corev1.DiffChangesetRequest{
		ChangesetId:  call.run.ChangesetID,
		Patchset:     call.run.PatchsetID,
		FromPatchset: req.GetFromPatchset(),
		Paths:        req.GetPaths(),
	})
}

func (s *WorkflowRunService) resolveScopedRunPath(call *verifiedRunCall, rawPath string) (string, error) {
	target := strings.TrimSpace(rawPath)
	if target == "" || target == "." {
		target = call.run.Folder
	} else if !strings.HasPrefix(target, "/") {
		target = path.Join(call.run.Folder, target)
	}
	canon, err := gspaths.CanonicalPrefix(target)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "invalid path %q: %v", rawPath, err)
	}
	acctRoot := "/" + strings.Trim(call.run.AccountID, "/")
	if !gspaths.Contains(acctRoot, canon) {
		return "", status.Errorf(codes.PermissionDenied, "path %q escapes account %s", rawPath, call.run.AccountID)
	}

	var boundPrefixes []string
	if strings.TrimSpace(call.run.CheckoutPrefixesJSON) != "" {
		_ = json.Unmarshal([]byte(call.run.CheckoutPrefixesJSON), &boundPrefixes)
	}
	if len(boundPrefixes) > 0 {
		if !pathWithinPrefixes(canon, boundPrefixes) {
			return "", status.Errorf(codes.PermissionDenied, "path %q is outside run slice checkout scope", rawPath)
		}
		return canon, nil
	}

	bash := call.wf.Bash
	if bash == nil && !call.run.IsRoot {
		for _, st := range call.wf.Steps {
			if st.ID == call.run.StepKey && st.Bash != nil {
				bash = st.Bash
				break
			}
		}
	}
	if bash != nil && strings.EqualFold(strings.TrimSpace(bash.Checkout), "account") {
		return canon, nil
	}

	allowed := []string{call.run.Folder}
	if bash != nil {
		for _, rawInc := range bash.Include {
			inc := strings.TrimSpace(rawInc)
			if inc == "" {
				continue
			}
			if !strings.HasPrefix(inc, "/") {
				inc = path.Join(call.run.Folder, inc)
			}
			if incCanon, cerr := gspaths.CanonicalPrefix(inc); cerr == nil && gspaths.Contains(acctRoot, incCanon) {
				allowed = append(allowed, incCanon)
			}
		}
	}
	if !pathWithinPrefixes(canon, allowed) {
		return "", status.Errorf(codes.PermissionDenied, "path %q is outside run folder scope %s", rawPath, call.run.Folder)
	}
	return canon, nil
}

func (s *WorkflowRunService) resolveRunReadTree(ctx context.Context, call *verifiedRunCall, at string) (string, error) {
	if s.Repository == nil {
		return "", status.Error(codes.Unavailable, "repository store unavailable")
	}
	atNorm := strings.ToLower(strings.TrimSpace(at))
	if (atNorm == "" || atNorm == "patchset") && call.run.ChangesetID != "" && call.run.PatchsetID != "" && s.Changesets != nil {
		if cs, err := s.Changesets.Get(ctx, call.run.ChangesetID); err == nil && cs != nil {
			for _, ps := range cs.GetPatchsets() {
				if ps != nil && ps.GetId() == call.run.PatchsetID && ps.GetResultTreeId() != "" {
					return ps.GetResultTreeId(), nil
				}
			}
		}
	}
	commitID := firstNonEmptyString(call.run.PinnedCommitID, call.run.CommitID, call.run.DefinitionCommitID)
	if commitID == "" {
		return "", status.Error(codes.FailedPrecondition, "run has no pinned commit")
	}
	treeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return "", grpcError(err)
	}
	return treeID, nil
}

var errWorkflowSecretConfig = errors.New("workflow secret configuration error")

type workflowSecretConfigError struct {
	msg string
}

func (e workflowSecretConfigError) Error() string {
	return e.msg
}

func (e workflowSecretConfigError) Is(target error) bool {
	return target == errWorkflowSecretConfig
}

// resolveAuthorizedRunSecrets loads and resolves all declared secrets for an
// authorized run at folder, failing closed if the secret store errors or any
// declared secret is not provisioned at folder.
func resolveAuthorizedRunSecrets(ctx context.Context, slices storage.SliceStore, wf workflowspec.CompiledWorkflow, folder string) (map[string]string, []string, error) {
	if len(wf.Secrets) == 0 && len(wf.SecretBindings) == 0 {
		return map[string]string{}, nil, nil
	}
	folderLabel := firstNonEmptyString(strings.TrimSpace(folder), "/")
	if slices == nil {
		return nil, nil, workflowSecretConfigError{
			msg: fmt.Sprintf("secret store unavailable while resolving declared secrets at folder %s", folderLabel),
		}
	}
	folderVals, err := slices.SecretValuesAt(ctx, folder)
	if err != nil {
		return nil, nil, workflowSecretConfigError{
			msg: fmt.Sprintf("resolve declared secrets at folder %s: %v", folderLabel, err),
		}
	}
	out, names, missing := resolveWorkflowSecrets(wf, folderVals)
	if len(missing) > 0 {
		return nil, nil, workflowSecretConfigError{
			msg: fmt.Sprintf("missing declared secret(s) %s at folder %s", strings.Join(missing, ", "), folderLabel),
		}
	}
	return out, names, nil
}

// resolveWorkflowSecrets maps a workflow's declared secrets (and optional
// alias -> folder-secret SecretBindings) from folder secret values into the
// env/secret map delivered to the executor, returning the map, the sorted list
// of injected env keys for masking, and the sorted list of missing folder
// secret names.
func resolveWorkflowSecrets(wf workflowspec.CompiledWorkflow, folderVals map[string]string) (map[string]string, []string, []string) {
	if len(wf.Secrets) == 0 && len(wf.SecretBindings) == 0 {
		return map[string]string{}, nil, nil
	}
	out := map[string]string{}
	missingSet := map[string]bool{}
	if len(wf.SecretBindings) > 0 {
		for slot, secretName := range wf.SecretBindings {
			if val, ok := folderVals[secretName]; ok {
				out[slot] = val
			} else {
				missingSet[secretName] = true
			}
		}
	} else {
		for _, name := range wf.Secrets {
			if val, ok := folderVals[name]; ok {
				out[name] = val
			} else {
				missingSet[name] = true
			}
		}
	}
	names := make([]string, 0, len(out))
	for k := range out {
		names = append(names, k)
	}
	sort.Strings(names)
	var missing []string
	if len(missingSet) > 0 {
		missing = make([]string, 0, len(missingSet))
		for k := range missingSet {
			missing = append(missing, k)
		}
		sort.Strings(missing)
	}
	return out, names, missing
}

func resolveWorkflowReveal(wf workflowspec.CompiledWorkflow) []string {
	if len(wf.Reveal) == 0 {
		return nil
	}
	if len(wf.SecretBindings) == 0 {
		return append([]string(nil), wf.Reveal...)
	}
	revSet := make(map[string]bool, len(wf.Reveal))
	for _, r := range wf.Reveal {
		revSet[r] = true
	}
	var out []string
	for slot, secretName := range wf.SecretBindings {
		if revSet[secretName] || revSet[slot] {
			out = append(out, slot)
		}
	}
	if revSet["RUN_TOKEN"] {
		out = append(out, "RUN_TOKEN")
	}
	sort.Strings(out)
	return out
}

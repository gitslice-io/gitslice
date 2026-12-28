package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/secretmask"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Limits of what a running trigger may do (design/34_triggers.md).
const (
	maxTriggerModules     = 50
	maxTriggerModuleBytes = 1 << 20
	maxTriggerStateBytes  = 64 << 10
	maxTriggerLogLine     = 4 << 10
	maxTriggerLogLines    = 500
	maxTriggerSummary     = 64 << 10
	maxTriggerDiffBytes   = 4 << 20
)

// AutomationRunService is what a running trigger calls: the dispatcher, with
// its key, to start a run or a callback, and the run's script, with the run
// token, for everything else.
type AutomationRunService struct {
	Auth             storage.AuthStore
	Agents           storage.AgentStore
	Changesets       storage.ChangesetStore
	Blobs            storage.BlobStore
	Slices           storage.SliceStore
	Issues           storage.IssueStore
	Repository       storage.RepositoryStore
	Checks           storage.CheckStore
	Automations      storage.AutomationStore
	Tree             TreeFiles
	Engine           *automations.Engine
	ChangesetService *ChangesetService
	CodeIntel        CodeIntelIngester

	runnerPresenceMu   sync.Mutex
	runnerPresenceSeen map[string]time.Time

	archiveManifestMu sync.Mutex
	archiveManifests  map[string]cachedArchiveManifest

	latestCLIVersion func(context.Context) string
	watch            *notification.WatchHub
}

const maxAutomationSliceFanout = 16

func notifyAutomationRunSlices(ctx context.Context, slices storage.SliceStore, changesets storage.ChangesetStore, watch *notification.WatchHub, run storage.AutomationRun) {
	if watch == nil || strings.TrimSpace(run.ID) == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	seen := make(map[string]struct{}, 4)
	emit := func(account, slice string) {
		acct := strings.ToLower(strings.TrimSpace(account))
		sl := strings.ToLower(strings.TrimSpace(slice))
		if acct == "" || sl == "" {
			return
		}
		key := acct + "/" + sl
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		watch.NotifySlice(nctx, acct, sl, "automation.updated", run.ID)
	}
	if csID := strings.TrimSpace(run.ChangesetID); csID != "" && changesets != nil {
		if cs, err := changesets.Get(nctx, csID); err == nil && cs != nil && cs.GetAuthoringSlice() != nil {
			emit(cs.GetAuthoringSlice().GetAccount(), cs.GetAuthoringSlice().GetSlice())
		}
	}
	if folder := strings.TrimSpace(run.Folder); folder != "" && slices != nil {
		if covering, err := slices.CoveringIDsByPath(nctx, []string{folder}); err == nil {
			for i, sliceID := range covering[folder] {
				if i >= maxAutomationSliceFanout {
					break
				}
				if sl, err := slices.Get(nctx, sliceID); err == nil && sl != nil && sl.GetRef() != nil {
					emit(sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
				}
			}
		}
	}
	if run.TargetSliceHandle != "" {
		if acct, sl, ok := strings.Cut(run.TargetSliceHandle, "/"); ok {
			emit(acct, sl)
		}
	}
	if len(run.Spec) > 0 {
		var spec automations.RunSpec
		if json.Unmarshal(run.Spec, &spec) == nil {
			emitTargetSlice := func(raw string) {
				raw = strings.TrimSpace(raw)
				if raw == "" {
					return
				}
				if acct, sl, ok := strings.Cut(raw, "/"); ok {
					emit(acct, sl)
					return
				}
				if slices != nil {
					if sl, err := slices.Get(nctx, raw); err == nil && sl != nil && sl.GetRef() != nil {
						emit(sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
						return
					}
				}
				if acct := strings.TrimSpace(run.Account); acct != "" {
					emit(acct, raw)
				}
			}
			emitTargetSlice(spec.Automation.Slice)
			if spec.Automation.Action.Agent != nil {
				emitTargetSlice(spec.Automation.Action.Agent.Slice)
			}
		}
	}
}

func (s *AutomationRunService) notifyRunSlice(ctx context.Context, run storage.AutomationRun) {
	if s == nil || s.watch == nil {
		return
	}
	notifyAutomationRunSlices(ctx, s.Slices, s.Changesets, s.watch, run)
}

func (s *AutomationRunService) ready() error {
	if s == nil || s.Automations == nil || s.Engine == nil {
		return status.Error(codes.Unavailable, "triggers are not enabled on this server")
	}
	return nil
}

// runCall is an authenticated call of one run.
type runCall struct {
	run  *storage.AutomationRun
	spec automations.RunSpec
	// ctx carries the run as the subject, so the events its writes cause can
	// be traced back to it.
	ctx context.Context
}

func (s *AutomationRunService) call(ctx context.Context, token string) (*runCall, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	runID, err := s.Engine.ParseRunToken(token)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	run, err := s.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		return nil, grpcError(err)
	}
	if storage.AutomationRunFinal(run.Status) {
		return nil, status.Errorf(codes.FailedPrecondition, "run %s has finished (%s)", run.ID, run.Status)
	}
	var spec automations.RunSpec
	if err := json.Unmarshal(run.Spec, &spec); err != nil {
		return nil, status.Errorf(codes.Internal, "run %s has an unreadable spec", run.ID)
	}
	if run.Status == storage.AutomationRunRunning {
		// Any call is a sign of life.
		_ = s.Automations.ExtendAutomationRunLease(ctx, run.ID, automations.LeaseFor(spec))
	}
	return &runCall{run: run, spec: spec, ctx: authctx.WithSubjectID(ctx, automations.ActorPrefix+run.ID)}, nil
}

func (s *AutomationRunService) StartRun(ctx context.Context, req *corev1.StartAutomationRunRequest) (*corev1.StartAutomationRunResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if !s.Engine.CheckDispatcherKey(req.GetDispatcherKey()) {
		return nil, status.Error(codes.Unauthenticated, "not the trigger dispatcher")
	}
	run, err := s.Automations.ClaimAutomationRun(ctx, strings.TrimSpace(req.GetRunId()), automations.RunLease)
	if errors.Is(err, storage.ErrConflict) {
		return nil, status.Errorf(codes.FailedPrecondition, "run %s is not queued", req.GetRunId())
	}
	if errors.Is(err, storage.ErrUnauthorized) {
		if erroredRun, gerr := s.Automations.GetAutomationRun(ctx, strings.TrimSpace(req.GetRunId())); gerr == nil && erroredRun != nil {
			s.notifyRunSlice(ctx, *erroredRun)
			s.Engine.OnRunFinished(ctx, *erroredRun)
		}
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunSlice(ctx, *run)
	if berr := s.Engine.ValidateSliceBindingForClaim(ctx, *run); berr != nil {
		reason := berr.Error()
		if updated, uerr := s.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{Status: storage.AutomationRunErrored, Error: reason}); uerr == nil {
			s.notifyRunSlice(ctx, *updated)
			s.Engine.CloseChecks(ctx, *updated, "errored", reason)
			s.Engine.OnRunFinished(ctx, *updated)
		}
		return nil, status.Error(codes.PermissionDenied, reason)
	}
	var spec automations.RunSpec
	if json.Unmarshal(run.Spec, &spec) == nil {
		if lease := automations.LeaseFor(spec); lease != automations.RunLease {
			_ = s.Automations.ExtendAutomationRunLease(ctx, run.ID, lease)
		}
	}
	resp, err := s.startResponse(ctx, run)
	if err != nil {
		// The run cannot start: say why on the run, and stop.
		reason := status.Convert(err).Message()
		if updated, uerr := s.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{Status: storage.AutomationRunErrored, Error: reason}); uerr == nil {
			s.notifyRunSlice(ctx, *updated)
			s.Engine.CloseChecks(ctx, *updated, "errored", reason)
			s.Engine.OnRunFinished(ctx, *updated)
		}
		return nil, err
	}
	s.Engine.MarkProjectedChecksRunning(ctx, *run)
	return resp, nil
}

func (s *AutomationRunService) StartCallback(ctx context.Context, req *corev1.StartAutomationRunRequest) (*corev1.StartAutomationRunResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if !s.Engine.CheckDispatcherKey(req.GetDispatcherKey()) {
		return nil, status.Error(codes.Unauthenticated, "not the trigger dispatcher")
	}
	runID := strings.TrimSpace(req.GetRunId())
	if !hmac.Equal([]byte(req.GetCallbackSignature()), []byte(s.Engine.CallbackSignature(runID))) {
		return nil, status.Error(codes.PermissionDenied, "the callback URL is not genuine")
	}
	run, err := s.Automations.UpdateAutomationRun(ctx, runID, []string{storage.AutomationRunWaiting}, storage.AutomationRunUpdate{
		Status:     storage.AutomationRunRunning,
		LeaseUntil: time.Now().UTC().Add(automations.RunLease),
	})
	if errors.Is(err, storage.ErrConflict) {
		current, gerr := s.Automations.GetAutomationRun(ctx, runID)
		if gerr != nil {
			return nil, grpcError(gerr)
		}
		return nil, status.Errorf(codes.FailedPrecondition, "run %s is not waiting for callbacks (%s)", current.ID, current.Status)
	}
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunSlice(ctx, *run)
	if berr := s.Engine.ValidateSliceBindingForClaim(ctx, *run); berr != nil {
		reason := berr.Error()
		if updated, uerr := s.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{Status: storage.AutomationRunErrored, Error: reason}); uerr == nil {
			s.notifyRunSlice(ctx, *updated)
			s.Engine.CloseChecks(ctx, *updated, "errored", reason)
			s.Engine.OnRunFinished(ctx, *updated)
		}
		return nil, status.Error(codes.PermissionDenied, reason)
	}
	resp, err := s.startResponse(ctx, run)
	if err != nil {
		_, _ = s.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
			Status:   storage.AutomationRunWaiting,
			Deadline: run.Deadline,
		})
		return nil, err
	}
	return resp, nil
}

// startResponse gathers what the dispatcher needs to execute a worker or bash
// automation: the event, modules or bash script, secrets, run token and state.
func (s *AutomationRunService) startResponse(ctx context.Context, run *storage.AutomationRun) (*corev1.StartAutomationRunResponse, error) {
	var spec automations.RunSpec
	if err := json.Unmarshal(run.Spec, &spec); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "run %s has an unreadable spec", run.ID)
	}
	kind := spec.Automation.Action.Kind
	if kind != automations.ActionWorker && kind != automations.ActionBash {
		return nil, status.Errorf(codes.FailedPrecondition, "run %s has no worker or bash action", run.ID)
	}
	tree := spec.DefinitionTree
	if tree == "" {
		var err error
		if tree, err = s.Repository.RootTreeForCommit(ctx, run.DefinitionCommitID); err != nil {
			return nil, grpcError(err)
		}
	}
	scriptTree := tree
	if spec.TemplateTreeID != "" {
		scriptTree = spec.TemplateTreeID
	} else if spec.TemplateCommitID != "" {
		var err error
		if scriptTree, err = s.Repository.RootTreeForCommit(ctx, spec.TemplateCommitID); err != nil {
			return nil, grpcError(err)
		}
	}
	rawSecrets, missing, err := s.Engine.SecretsFor(ctx, run.Folder, spec.Automation.Secrets)
	if err != nil {
		return nil, grpcError(err)
	}
	if len(missing) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "no secret %s applies at %s", strings.Join(missing, ", "), run.Folder)
	}
	secrets := rawSecrets
	if len(spec.Automation.SecretBindings) > 0 {
		secrets = make(map[string]string, len(spec.Automation.SecretBindings))
		for slot, callerName := range spec.Automation.SecretBindings {
			if val, ok := rawSecrets[callerName]; ok {
				secrets[slot] = val
			}
		}
	}
	deadline := run.Deadline
	if deadline.IsZero() {
		deadline = time.Now().Add(spec.Automation.Timeout)
	}
	resp := &corev1.StartAutomationRunResponse{
		Run:            automationRunProto(*run),
		Action:         kind,
		EventJson:      string(run.Payload),
		Secrets:        secrets,
		Reveal:         spec.Automation.Reveal,
		Network:        spec.Automation.Network,
		Egress:         spec.Automation.Egress,
		RunToken:       s.Engine.RunToken(run.ID, deadline.Add(time.Hour)),
		CallbackUrl:    s.Engine.CallbackURL(run.ID),
		StateJson:      string(run.State),
		DeadlineUnixMs: deadline.UnixMilli(),
		Inputs:         spec.Inputs,
		TimeoutMs:      spec.Automation.Timeout.Milliseconds(),
	}
	scriptDir := run.Folder + "/.gitslice"
	if spec.TemplateFolder != "" {
		scriptDir = spec.TemplateFolder
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "account\x00%s\x00folder\x00%s\x00action\x00%s\x00", run.Account, run.Folder, kind)
	if kind == automations.ActionWorker {
		modules, err := loadTriggerModules(ctx, s.Tree, scriptTree, scriptDir, spec.Automation.Action.Worker)
		if err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		names := make([]string, 0, len(modules))
		for name := range modules {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(hash, "%s\x00%s\x00", name, modules[name])
		}
		fmt.Fprintf(hash, "network\x00%s", strings.Join(spec.Automation.Network, ","))
		resp.Modules = modules
		resp.MainModule = spec.Automation.Action.Worker
		resp.CodeHash = hex.EncodeToString(hash.Sum(nil))
		return resp, nil
	}

	bash := spec.Automation.Action.Bash
	if bash == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "run %s has no bash action", run.ID)
	}
	scriptBody := bash.Run
	if bash.Script != "" {
		rawScript, err := s.Tree.ReadFile(ctx, scriptTree, scriptDir+"/"+bash.Script)
		if errors.Is(err, automations.ErrNotFound) {
			return nil, status.Errorf(codes.FailedPrecondition, "bash script %s/%s not found", scriptDir, bash.Script)
		}
		if err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		if len(rawScript) > automations.MaxBashRunBytes {
			return nil, status.Errorf(codes.FailedPrecondition, "bash script %s exceeds %d KiB", bash.Script, automations.MaxBashRunBytes>>10)
		}
		scriptBody = string(rawScript)
	}
	fmt.Fprintf(hash, "runtime\x00%s\x00egress\x00%s\x00network\x00%s\x00script\x00%s", bash.Runtime, spec.Automation.Egress, strings.Join(spec.Automation.Network, ","), scriptBody)
	resp.CodeHash = hex.EncodeToString(hash.Sum(nil))
	resp.BashScript = scriptBody
	resp.BashRuntime = bash.Runtime
	resp.BashSize = bash.Size
	resp.BashCheckout = bash.Checkout
	resp.BashInclude = bash.Include
	resp.BashWorkingDir = bash.WorkingDir
	resp.BashEnv = bash.Env
	return resp, nil
}

// loadTriggerModules reads a script and the modules it imports by relative
// path, all inside the .gitslice folder, keyed by path relative to it.
func loadTriggerModules(ctx context.Context, tree automations.TreeReader, rootTreeID, dotGitslice, entry string) (map[string]string, error) {
	return automations.LoadModules(ctx, tree, rootTreeID, dotGitslice, entry, maxTriggerModules, maxTriggerModuleBytes)
}

func (s *AutomationRunService) FinishRun(ctx context.Context, req *corev1.FinishAutomationRunRequest) (*corev1.AutomationRun, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	runID, err := s.Engine.ParseRunToken(req.GetRunToken())
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	existing, err := s.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		return nil, grpcError(err)
	}
	// Idempotent FinishRun retry: if the run already finished with the same
	// terminal outcome (for example after a dropped response during a server
	// restart), return the persisted run rather than failing the caller.
	if storage.AutomationRunFinal(existing.Status) {
		want := req.GetOutcome()
		if want == "" {
			want = storage.AutomationRunSucceeded
		}
		if existing.Status == want && (want == storage.AutomationRunSucceeded || want == storage.AutomationRunFailed || want == storage.AutomationRunErrored) {
			return automationRunProto(*existing), nil
		}
		return nil, status.Errorf(codes.FailedPrecondition, "run %s has finished (%s)", existing.ID, existing.Status)
	}
	call, err := s.call(ctx, req.GetRunToken())
	if err != nil {
		return nil, err
	}
	run := call.run
	from := []string{storage.AutomationRunRunning, storage.AutomationRunWaiting}
	update := storage.AutomationRunUpdate{
		Metrics: storage.NormalizeRunMetrics(req.GetMetrics()),
	}
	switch outcome := req.GetOutcome(); outcome {
	case "failed", "errored":
		// A script's error may quote a value it revealed; it is shown to
		// readers of the changeset, as logs are.
		message := req.GetError()
		if secrets, _, err := s.Engine.SecretsFor(ctx, run.Folder, call.spec.Automation.Secrets); err == nil {
			message = secretmask.New(secretValuesOf(secrets)).Mask(message)
		}
		update.Status, update.Error = outcome, truncate(message, 2000)
	case "", "succeeded":
		open := call.spec.Automation.Action.Kind != automations.ActionBash && len(s.Engine.OpenChecks(ctx, *run)) > 0
		switch {
		case req.GetFinish():
			update.Status = s.checksOutcome(ctx, *run)
		case req.GetWait() || open || (req.GetCallback() && (run.Status == storage.AutomationRunWaiting || !run.Deadline.IsZero())):
			update.Status = storage.AutomationRunWaiting
			if run.Deadline.IsZero() {
				update.Deadline = time.Now().Add(call.spec.Automation.Timeout)
			} else {
				update.Deadline = run.Deadline
			}
		default:
			update.Status = s.checksOutcome(ctx, *run)
		}
	default:
		return nil, status.Errorf(codes.InvalidArgument, "outcome %q (use succeeded, failed or errored)", outcome)
	}
	updated, err := s.Automations.UpdateAutomationRun(ctx, run.ID, from, update)
	if errors.Is(err, storage.ErrConflict) {
		return nil, status.Errorf(codes.FailedPrecondition, "run %s has finished", run.ID)
	}
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunSlice(ctx, *updated)
	if storage.AutomationRunFinal(updated.Status) {
		if call.spec.Automation.Action.Kind == automations.ActionBash {
			s.Engine.SettleBashChecks(call.ctx, *updated)
		} else {
			reason := "the trigger run ended without a result"
			if updated.Status != storage.AutomationRunSucceeded {
				reason = "the trigger run " + updated.Status + ": " + updated.Error
			}
			s.Engine.CloseChecks(call.ctx, *updated, "errored", truncate(reason, 500))
		}
		CleanupAutomationAgentRunWithWatch(ctx, s.Auth, s.Issues, s.Slices, s.watch, *updated)
		s.Engine.OnRunFinished(ctx, *updated)
	}
	return automationRunProto(*updated), nil
}

// checksOutcome is how a run ends that its script says is done: failed if a
// check it reported did not pass, else succeeded.
func (s *AutomationRunService) checksOutcome(ctx context.Context, run storage.AutomationRun) string {
	return s.Engine.ChecksOutcome(ctx, run)
}

func (s *AutomationRunService) AppendRunLog(ctx context.Context, req *corev1.AppendAutomationRunLogRequest) (*corev1.Empty, error) {
	call, err := s.call(ctx, req.GetRunToken())
	if err != nil {
		return nil, err
	}
	if len(req.GetLines()) > maxTriggerLogLines {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d lines at a time", maxTriggerLogLines)
	}
	secrets, _, err := s.Engine.SecretsFor(ctx, call.run.Folder, call.spec.Automation.Secrets)
	if err != nil {
		return nil, grpcError(err)
	}
	masker := secretmask.New(secretValuesOf(secrets))
	var b strings.Builder
	stream := "stdout"
	flush := func() error {
		if b.Len() == 0 {
			return nil
		}
		_, err := s.Automations.AppendAutomationRunLog(ctx, call.run.ID, stream, b.String())
		b.Reset()
		return err
	}
	for _, line := range req.GetLines() {
		lineStream := "stdout"
		if line.GetStream() == "stderr" {
			lineStream = "stderr"
		}
		if lineStream != stream {
			if err := flush(); err != nil {
				return nil, grpcError(err)
			}
			stream = lineStream
		}
		b.WriteString(masker.Mask(truncate(strings.ToValidUTF8(line.GetText(), "?"), maxTriggerLogLine)))
		b.WriteString("\n")
	}
	if err := flush(); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

func secretValuesOf(secrets map[string]string) []string {
	out := make([]string, 0, len(secrets))
	for _, value := range secrets {
		out = append(out, value)
	}
	return out
}

func (s *AutomationRunService) GetRunState(ctx context.Context, req *corev1.AutomationRunTokenRequest) (*corev1.AutomationRunState, error) {
	call, err := s.call(ctx, req.GetRunToken())
	if err != nil {
		return nil, err
	}
	if call.run.Action == automations.ActionAgent {
		return nil, status.Error(codes.PermissionDenied, "run state is server-managed for agent automations")
	}
	return &corev1.AutomationRunState{StateJson: string(call.run.State)}, nil
}

// SetRunDetailsUrl links the run to an outside page (gs.setDetailsUrl).
func (s *AutomationRunService) SetRunDetailsUrl(ctx context.Context, req *corev1.SetAutomationRunDetailsUrlRequest) (*corev1.Empty, error) {
	call, err := s.call(ctx, req.GetRunToken())
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(req.GetDetailsUrl())
	if len(raw) > maxTriggerDetailsURLBytes {
		return nil, status.Errorf(codes.InvalidArgument, "details URL is longer than %d bytes", maxTriggerDetailsURLBytes)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, status.Error(codes.InvalidArgument, "details URL must be an https URL without credentials")
	}
	if err := s.Automations.SetAutomationRunDetailsURL(ctx, call.run.ID, u.String()); err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunSlice(ctx, *call.run)
	return &corev1.Empty{}, nil
}

// SetRunOutput records a named output key/value on the run (gs.setOutput /
// gs-auto set-output), masking any secrets belonging to the run's folder.
func (s *AutomationRunService) SetRunOutput(ctx context.Context, req *corev1.SetAutomationRunOutputRequest) (*corev1.Empty, error) {
	call, err := s.call(ctx, req.GetRunToken())
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(req.GetKey())
	if !automations.ValidOutputKey(key) {
		return nil, status.Errorf(codes.InvalidArgument, "output key %q must match ^[A-Za-z_][A-Za-z0-9_-]{0,63}$", key)
	}
	val := strings.ToValidUTF8(req.GetValue(), "?")
	if len(val) > automations.MaxRunOutputBytes {
		return nil, status.Errorf(codes.InvalidArgument, "output %s exceeds %d bytes", key, automations.MaxRunOutputBytes)
	}
	existing := call.run.Outputs
	if _, already := existing[key]; !already && len(existing) >= automations.MaxRunOutputs {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d outputs per run", automations.MaxRunOutputs)
	}
	totalBytes := len(key) + len(val)
	for k, v := range existing {
		if k == key {
			continue
		}
		totalBytes += len(k) + len(v)
	}
	if totalBytes > automations.MaxRunOutputsTotal {
		return nil, status.Errorf(codes.InvalidArgument, "total outputs exceed %d bytes", automations.MaxRunOutputsTotal)
	}
	if s.Slices != nil && call.run.Folder != "" {
		if folderSecrets, err := s.Slices.SecretValuesAt(ctx, call.run.Folder); err == nil && len(folderSecrets) > 0 {
			val = secretmask.New(secretValuesOf(folderSecrets)).Mask(val)
		}
	}
	if key == "changeset_id" && strings.TrimSpace(val) != "" && strings.TrimSpace(existing["changeset_id"]) != "" {
		primaryID, joinedIDs := mergeAutomationChangesetOutputs(existing, val)
		if primaryID != "" && existing["changeset_id"] != primaryID {
			if err := s.Automations.SetAutomationRunOutput(ctx, call.run.ID, "changeset_id", primaryID); err != nil {
				return nil, grpcError(err)
			}
		}
		if joinedIDs != "" && existing["changeset_ids"] != joinedIDs {
			if err := s.Automations.SetAutomationRunOutput(ctx, call.run.ID, "changeset_ids", joinedIDs); err != nil {
				return nil, grpcError(err)
			}
		}
		return &corev1.Empty{}, nil
	}
	if err := s.Automations.SetAutomationRunOutput(ctx, call.run.ID, key, val); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

const maxTriggerDetailsURLBytes = 2048

func (s *AutomationRunService) SetRunState(ctx context.Context, req *corev1.SetAutomationRunStateRequest) (*corev1.Empty, error) {
	call, err := s.call(ctx, req.GetRunToken())
	if err != nil {
		return nil, err
	}
	if call.run.Action == automations.ActionAgent {
		return nil, status.Error(codes.PermissionDenied, "run state is server-managed for agent automations")
	}
	state := req.GetStateJson()
	if len(state) > maxTriggerStateBytes {
		return nil, status.Errorf(codes.InvalidArgument, "state is larger than %d KiB", maxTriggerStateBytes>>10)
	}
	if state != "" && !json.Valid([]byte(state)) {
		return nil, status.Error(codes.InvalidArgument, "state must be JSON")
	}
	if err := s.Automations.SetAutomationRunState(ctx, call.run.ID, []byte(state)); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

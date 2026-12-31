package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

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
		AttemptsUsed:       0, // CreateRootRun atomically increments AttemptsUsed from 0 to 1.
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

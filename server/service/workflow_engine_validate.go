package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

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

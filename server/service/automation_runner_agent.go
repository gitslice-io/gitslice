package service

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

// RunnerAgentSpec carries the BYOA local agent execution payload inside
// RunnerJob when RunnerJob.Action == "agent".
type RunnerAgentSpec struct {
	Harness        string   `json:"harness"`
	Model          string   `json:"model,omitempty"`
	Slice          string   `json:"slice,omitempty"`
	Role           string   `json:"role"`
	WritePaths     []string `json:"write_paths,omitempty"`
	MaxChangesets  int32    `json:"max_changesets"`
	MaxTurns       int32    `json:"max_turns"`
	Prompt         string   `json:"prompt"`
	GSToken        string   `json:"gs_token"`
	Image          string   `json:"image,omitempty"`
	AllowedHosts   []string `json:"allowed_hosts,omitempty"`
	WarmCache      *bool    `json:"warm_cache,omitempty"`
	PinnedCommitID string   `json:"pinned_commit_id,omitempty"`
}

type agentRunEphemeralKeyState struct {
	EphemeralKeyID      string `json:"ephemeral_key_id,omitempty"`
	EphemeralKeyActor   string `json:"ephemeral_key_actor,omitempty"`
	EphemeralKeyAccount string `json:"ephemeral_key_account,omitempty"`
	ClaimedIssueID      string `json:"claimed_issue_id,omitempty"`
}

func callerMatchesAgentHarness(requested string, advertised []string) bool {
	if len(advertised) == 0 {
		return false
	}
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" || req == "auto" {
		return true
	}
	for _, h := range advertised {
		if strings.EqualFold(strings.TrimSpace(h), req) {
			return true
		}
	}
	return false
}

// prepareAgentRunnerJob resolves secrets, renders the prompt template, locates
// the target slice, and mints a run-scoped ephemeral API key bound to the run.
func (s *AutomationRunService) prepareAgentRunnerJob(
	ctx context.Context,
	claimed *storage.AutomationRun,
	spec automations.RunSpec,
	caller *runnerCallerIdentity,
	subjectID string,
) (RunnerJob, error) {
	agentSpec := spec.Automation.Action.Agent
	if agentSpec == nil {
		return RunnerJob{}, fmt.Errorf("run %s has no agent action", claimed.ID)
	}
	rawSecrets, missing, err := s.Engine.SecretsFor(ctx, claimed.Folder, spec.Automation.Secrets)
	if err != nil {
		return RunnerJob{}, err
	}
	if len(missing) > 0 {
		return RunnerJob{}, fmt.Errorf("no secret %s applies at %s", strings.Join(missing, ", "), claimed.Folder)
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

	payloadMap := map[string]any{}
	if len(claimed.Payload) > 0 {
		_ = json.Unmarshal(claimed.Payload, &payloadMap)
	}

	// Resolve prompt (inline or prompt_file from definition tree).
	promptTmpl := agentSpec.Prompt
	if promptTmpl == "" && agentSpec.PromptFile != "" {
		treeID := spec.DefinitionTree
		if treeID == "" && claimed.DefinitionCommitID != "" && s.Repository != nil {
			treeID, err = s.Repository.RootTreeForCommit(ctx, claimed.DefinitionCommitID)
			if err != nil {
				return RunnerJob{}, fmt.Errorf("load definition tree for prompt_file: %w", err)
			}
		}
		promptPath := strings.TrimRight(claimed.Folder, "/") + "/" + path.Clean(agentSpec.PromptFile)
		data, rerr := s.Tree.ReadFile(ctx, treeID, promptPath)
		if rerr != nil {
			return RunnerJob{}, fmt.Errorf("read prompt_file %s: %w", agentSpec.PromptFile, rerr)
		}
		promptTmpl = string(data)
	}
	renderedPrompt := automations.RenderTemplate(promptTmpl, payloadMap)

	// Resolve target slice (reconciling top-level slice: binding with action.agent.slice).
	targetSlice, sliceFullName, err := s.resolveAgentTargetSlice(ctx, claimed, spec, agentSpec, payloadMap)
	if err != nil {
		return RunnerJob{}, err
	}

	// Mint ephemeral scoped API key for this run only.
	timeout := spec.Automation.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}

	// Auto-claim triggering issue so concurrent runs/agents cannot duplicate work.
	var claimedIssueID string
	var claimedIssueSlice *corev1.SliceRef
	if s.Issues != nil {
		if issMap, ok := payloadMap["issue"].(map[string]any); ok {
			if issID, _ := issMap["id"].(string); strings.TrimSpace(issID) != "" {
				issID = strings.TrimSpace(issID)
				existingIssue, gerr := s.Issues.GetIssue(ctx, issID)
				if gerr != nil {
					return RunnerJob{}, fmt.Errorf("load triggering issue %s: %w", issID, gerr)
				}
				if existingIssue == nil || existingIssue.GetSlice() == nil ||
					!strings.EqualFold(strings.TrimSpace(existingIssue.GetSlice().GetAccount()), strings.TrimSpace(claimed.Account)) {
					return RunnerJob{}, fmt.Errorf("triggering issue %s is outside automation account %s", issID, claimed.Account)
				}
				claimedIssue, cerr := s.Issues.ClaimIssue(ctx, storage.ClaimIssueInput{
					ID:             issID,
					ActorSubjectID: subjectID,
					RunID:          claimed.ID,
					LeaseDuration:  timeout + 5*time.Minute,
				})
				if cerr != nil {
					return RunnerJob{}, fmt.Errorf("auto-claim issue %s: %w", issID, cerr)
				}
				claimedIssueID = issID
				claimedIssueSlice = issueSliceRef(ctx, s.Slices, claimedIssue, targetSlice)
				if s.watch != nil && claimedIssueSlice != nil {
					s.watch.NotifySlice(ctx, claimedIssueSlice.GetAccount(), claimedIssueSlice.GetSlice(), "issue.updated", issID)
				}
			}
		}
	}
	releaseOnErr := func() {
		if claimedIssueID != "" && s.Issues != nil {
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			released, rerr := s.Issues.ReleaseIssueClaim(rctx, storage.ReleaseIssueClaimInput{
				ID:             claimedIssueID,
				ActorSubjectID: subjectID,
				Force:          true,
			})
			if rerr == nil && s.watch != nil {
				ref := claimedIssueSlice
				if ref == nil {
					ref = issueSliceRef(rctx, s.Slices, released, targetSlice)
				}
				if ref != nil {
					s.watch.NotifySlice(rctx, ref.GetAccount(), ref.GetSlice(), "issue.updated", claimedIssueID)
				}
			}
		}
	}

	role := strings.ToLower(strings.TrimSpace(agentSpec.Role))
	if role == "" || role == "admin" {
		role = "writer"
	}
	maxCS := agentSpec.MaxChangesets
	if maxCS <= 0 {
		maxCS = automations.DefaultAgentMaxChangesets
	}
	var delegatorSubjectID string
	if sender, ok := payloadMap["sender"].(map[string]any); ok {
		if sid, _ := sender["subject_id"].(string); strings.TrimSpace(sid) != "" {
			delegatorSubjectID = strings.TrimSpace(sid)
		}
	}
	var writePathGlobs []string
	boundPrefixes, isSliceBound := runBoundCheckoutPrefixes(claimed, spec)
	if len(agentSpec.WritePaths) > 0 {
		folderPrefix := "/" + strings.Trim(path.Clean("/"+strings.TrimLeft(claimed.Folder, "/")), "/")
		accountPrefix := "/" + strings.Trim(claimed.Account, "/")
		writePathGlobs = make([]string, 0, len(agentSpec.WritePaths))
		for _, wp := range agentSpec.WritePaths {
			wp = strings.TrimSpace(wp)
			if wp == "" {
				continue
			}
			if strings.Contains(wp, "..") || strings.ContainsRune(wp, '\\') {
				releaseOnErr()
				return RunnerJob{}, fmt.Errorf("action.agent.write_paths entry %q is invalid", wp)
			}
			if !strings.HasPrefix(wp, "/") {
				if isSliceBound {
					wp = accountPrefix + "/" + strings.TrimLeft(wp, "/")
				} else {
					wp = folderPrefix + "/" + strings.TrimLeft(wp, "/")
				}
			} else {
				wp = path.Clean(wp)
			}
			if isSliceBound {
				if !automations.PathWithinPrefixes(wp, boundPrefixes) {
					releaseOnErr()
					return RunnerJob{}, fmt.Errorf("action.agent.write_paths entry %q escapes target slice checkout prefixes", wp)
				}
			} else if folderPrefix != "/" && !paths.Contains(folderPrefix, wp) {
				releaseOnErr()
				return RunnerJob{}, fmt.Errorf("action.agent.write_paths entry %q escapes automation folder %s", wp, claimed.Folder)
			}
			writePathGlobs = append(writePathGlobs, wp)
		}
	} else if isSliceBound && len(boundPrefixes) > 0 {
		writePathGlobs = make([]string, 0, len(boundPrefixes))
		for _, p := range boundPrefixes {
			writePathGlobs = append(writePathGlobs, strings.TrimRight(p, "/")+"/**")
		}
	}
	keyIn := storage.CreateAPIKeyInput{
		ActorID:            subjectID,
		Name:               "auto-" + claimed.ID,
		MaxRole:            role,
		WritePathGlobs:     writePathGlobs,
		MaxChangesets:      maxCS,
		DelegatorSubjectID: delegatorSubjectID,
		ExpiresAt:          time.Now().UTC().Add(timeout + 5*time.Minute),
		Purpose:            automations.ActorPrefix + claimed.ID,
		DaemonID:           caller.verifiedDaemonID,
	}
	if targetSlice != nil && targetSlice.GetId() != "" {
		keyIn.HasSliceScope = true
		keyIn.SliceIDs = []string{targetSlice.GetId()}
	}
	key, secretToken, _, _, err := s.Auth.CreateAPIKey(ctx, keyIn)
	if err != nil {
		releaseOnErr()
		return RunnerJob{}, fmt.Errorf("mint ephemeral agent API key: %w", err)
	}

	// Persist ephemeral key ID and auto-claimed issue in run state so FinishRun /
	// Cancel / expiry always revoke the token and release the issue claim.
	if stateBytes, merr := json.Marshal(agentRunEphemeralKeyState{
		EphemeralKeyID:      key.ID,
		EphemeralKeyActor:   subjectID,
		EphemeralKeyAccount: keyIn.AgentAccount,
		ClaimedIssueID:      claimedIssueID,
	}); merr == nil {
		_ = s.Automations.SetAutomationRunState(ctx, claimed.ID, stateBytes)
	}

	deadline := claimed.Deadline
	if deadline.IsZero() {
		deadline = time.Now().Add(timeout)
	}
	var warmCache *bool
	if agentSpec.WarmCache != nil {
		v := *agentSpec.WarmCache
		warmCache = &v
	}
	checkoutLayout := ""
	if isSliceBound {
		checkoutLayout = "account_relative"
	}
	pinnedCommit := strings.TrimSpace(claimed.PinnedCommitID)
	if pinnedCommit == "" {
		pinnedCommit = strings.TrimSpace(claimed.CommitID)
	}
	if pinnedCommit == "" {
		pinnedCommit = strings.TrimSpace(claimed.DefinitionCommitID)
	}
	return RunnerJob{
		RunID:              claimed.ID,
		RunToken:           s.Engine.RunToken(claimed.ID, deadline.Add(time.Hour)),
		Action:             automations.ActionAgent,
		Account:            claimed.Account,
		AutomationID:       claimed.AutomationID,
		Folder:             claimed.Folder,
		EventKind:          claimed.EventKind,
		CommitID:           claimed.CommitID,
		DefinitionCommitID: claimed.DefinitionCommitID,
		PinnedCommitID:     pinnedCommit,
		TargetRef:          claimed.TargetRef,
		TargetSliceID:      claimed.TargetSliceID,
		TargetSliceHandle:  claimed.TargetSliceHandle,
		TargetSliceVersion: claimed.TargetSliceVersion,
		CheckoutLayout:     checkoutLayout,
		CheckoutPrefixes:   boundPrefixes,
		CheckoutScopeHash:  runCheckoutScopeHash(claimed, spec),
		EventJSON:          string(claimed.Payload),
		Env:                agentSpec.Env,
		Secrets:            secrets,
		Inputs:             spec.Inputs,
		TimeoutMs:          timeout.Milliseconds(),
		Agent: &RunnerAgentSpec{
			Harness:        agentSpec.Harness,
			Model:          agentSpec.Model,
			Slice:          sliceFullName,
			Role:           role,
			WritePaths:     append([]string(nil), agentSpec.WritePaths...),
			MaxChangesets:  maxCS,
			MaxTurns:       agentSpec.MaxTurns,
			Prompt:         renderedPrompt,
			GSToken:        secretToken,
			Image:          agentSpec.Image,
			AllowedHosts:   append([]string(nil), agentSpec.AllowedHosts...),
			WarmCache:      warmCache,
			PinnedCommitID: pinnedCommit,
		},
	}, nil
}

func sliceOverlapsFolder(slice *corev1.Slice, folder string) bool {
	if slice == nil {
		return false
	}
	cleanFolder := "/" + strings.Trim(path.Clean("/"+strings.TrimLeft(folder, "/")), "/")
	if cleanFolder == "/" {
		return false
	}
	if sliceIncludesPath(slice, cleanFolder) {
		return true
	}
	for _, inc := range slice.GetDefinition().GetIncludedPaths() {
		cleanInc := "/" + strings.Trim(path.Clean("/"+strings.TrimLeft(inc, "/")), "/")
		if cleanInc != "/" && paths.Contains(cleanFolder, cleanInc) {
			return true
		}
	}
	return false
}

func validateAgentTargetSlice(slice *corev1.Slice, claimed *storage.AutomationRun) error {
	if slice == nil || slice.GetRef() == nil {
		return fmt.Errorf("agent target slice is missing ref")
	}
	if !strings.EqualFold(strings.TrimSpace(slice.GetRef().GetAccount()), strings.TrimSpace(claimed.Account)) {
		return fmt.Errorf("agent target slice %s/%s belongs to account %q, outside automation account %q",
			slice.GetRef().GetAccount(), slice.GetRef().GetSlice(), slice.GetRef().GetAccount(), claimed.Account)
	}
	if !sliceOverlapsFolder(slice, claimed.Folder) {
		return fmt.Errorf("agent target slice %s/%s does not overlap automation folder %s",
			slice.GetRef().GetAccount(), slice.GetRef().GetSlice(), model.FormatDepotPath(claimed.Folder))
	}
	return nil
}

func (s *AutomationRunService) resolveAgentTargetSlice(
	ctx context.Context,
	claimed *storage.AutomationRun,
	spec automations.RunSpec,
	agentSpec *automations.AgentAction,
	payloadMap map[string]any,
) (*corev1.Slice, string, error) {
	if s.Slices == nil {
		return nil, agentSpec.Slice, nil
	}
	topSlice := strings.TrimSpace(spec.Automation.Slice)
	agentSlice := strings.TrimSpace(agentSpec.Slice)
	if topSlice != "" && agentSlice != "" && !strings.EqualFold(topSlice, agentSlice) {
		return nil, "", fmt.Errorf("slice %q conflicts with action.agent.slice %q", topSlice, agentSlice)
	}
	if strings.TrimSpace(claimed.TargetSliceID) != "" {
		if err := s.Engine.ValidateSliceBindingForClaim(ctx, *claimed); err != nil {
			return nil, "", err
		}
		slice, err := s.Slices.Get(storage.WithPrimaryRead(ctx), claimed.TargetSliceID)
		if err != nil {
			return nil, "", fmt.Errorf("resolve bound target slice %s: %w", claimed.TargetSliceID, err)
		}
		if slice == nil || slice.GetRef() == nil {
			return nil, "", fmt.Errorf("bound target slice %s is missing ref", claimed.TargetSliceID)
		}
		if !strings.EqualFold(strings.TrimSpace(slice.GetRef().GetAccount()), strings.TrimSpace(claimed.Account)) {
			return nil, "", fmt.Errorf("bound target slice %s/%s belongs to account %q, outside automation account %q",
				slice.GetRef().GetAccount(), slice.GetRef().GetSlice(), slice.GetRef().GetAccount(), claimed.Account)
		}
		if slice.GetArchived() {
			return nil, "", fmt.Errorf("bound target slice %s/%s is archived", slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
		}
		return slice, slice.GetRef().GetAccount() + "/" + slice.GetRef().GetSlice(), nil
	}
	candidate := agentSlice
	if candidate == "" {
		candidate = topSlice
	}
	if candidate == "" {
		if sl, ok := payloadMap["slice"].(map[string]any); ok {
			if full, _ := sl["full_name"].(string); strings.TrimSpace(full) != "" {
				candidate = strings.TrimSpace(full)
			}
		}
	}
	if candidate != "" {
		if acct, name, ok := model.SplitSliceHandle(candidate); ok {
			slice, err := s.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: name})
			if err != nil {
				return nil, "", fmt.Errorf("resolve agent target slice %s: %w", candidate, err)
			}
			if err := validateAgentTargetSlice(slice, claimed); err != nil {
				return nil, "", err
			}
			return slice, slice.GetRef().GetAccount() + "/" + slice.GetRef().GetSlice(), nil
		}
	}
	// Fallback: find covering slice for the automation's folder (preferring non-home slice if present).
	if covering, err := s.Slices.CoveringIDsByPath(ctx, []string{claimed.Folder}); err == nil {
		var fallback *corev1.Slice
		for _, id := range covering[claimed.Folder] {
			sl, gerr := s.Slices.Get(ctx, id)
			if gerr != nil || sl == nil || sl.GetRef() == nil {
				continue
			}
			if validateAgentTargetSlice(sl, claimed) != nil {
				continue
			}
			if fallback == nil {
				fallback = sl
			}
			if sl.GetRef().GetSlice() != "home" {
				return sl, sl.GetRef().GetAccount() + "/" + sl.GetRef().GetSlice(), nil
			}
		}
		if fallback != nil {
			return fallback, fallback.GetRef().GetAccount() + "/" + fallback.GetRef().GetSlice(), nil
		}
	}
	return nil, "", fmt.Errorf("action.agent could not resolve a target slice for %s; set action.agent.slice explicitly", model.FormatDepotPath(claimed.Folder))
}

// RevokeAutomationRunEphemeralKey revokes the ephemeral API key minted for an
// action.agent run as soon as the run finishes, cancels, or expires.
func RevokeAutomationRunEphemeralKey(ctx context.Context, auth storage.AuthStore, run storage.AutomationRun) {
	CleanupAutomationAgentRun(ctx, auth, nil, run)
}

// CleanupAutomationAgentRun revokes the ephemeral API key and releases any
// auto-claimed issue lease held by an action.agent run once it finishes,
// cancels, or expires.
func CleanupAutomationAgentRun(ctx context.Context, auth storage.AuthStore, issues storage.IssueStore, run storage.AutomationRun) {
	CleanupAutomationAgentRunWithWatch(ctx, auth, issues, nil, nil, run)
}

// CleanupAutomationAgentRunWithWatch revokes the ephemeral API key, releases
// any auto-claimed issue lease, and emits an issue.updated watch signal on the
// issue's slice when watch is configured.
func CleanupAutomationAgentRunWithWatch(_ context.Context, auth storage.AuthStore, issues storage.IssueStore, slices storage.SliceStore, watch *notification.WatchHub, run storage.AutomationRun) {
	if run.Action != automations.ActionAgent || len(run.State) == 0 {
		return
	}
	var st agentRunEphemeralKeyState
	if json.Unmarshal(run.State, &st) != nil {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if auth != nil && strings.TrimSpace(st.EphemeralKeyID) != "" {
		_, _ = auth.RevokeAPIKey(cleanCtx, st.EphemeralKeyActor, st.EphemeralKeyAccount, st.EphemeralKeyID)
	}
	if issues != nil && strings.TrimSpace(st.ClaimedIssueID) != "" {
		issueID := strings.TrimSpace(st.ClaimedIssueID)
		released, err := issues.ReleaseIssueClaim(cleanCtx, storage.ReleaseIssueClaimInput{
			ID:             issueID,
			ActorSubjectID: st.EphemeralKeyActor,
			Force:          true,
		})
		if err == nil && watch != nil {
			if ref := issueSliceRef(cleanCtx, slices, released, nil); ref != nil {
				watch.NotifySlice(cleanCtx, ref.GetAccount(), ref.GetSlice(), "issue.updated", issueID)
			}
		}
	}
}

func issueSliceRef(_ context.Context, _ storage.SliceStore, issue *corev1.Issue, fallback *corev1.Slice) *corev1.SliceRef {
	if issue != nil && issue.GetSlice() != nil && issue.GetSlice().GetAccount() != "" && issue.GetSlice().GetSlice() != "" {
		return issue.GetSlice()
	}
	if fallback != nil && fallback.GetRef() != nil {
		return fallback.GetRef()
	}
	return nil
}

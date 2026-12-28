package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestActionAgentRunnerClaimEphemeralKeyScopeRevocationAndTrustGate(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "reader_bob", "bobby")
	aliceSubject, _ := authctx.SubjectID(alice)
	bobSubject, _ := authctx.SubjectID(bob)

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "factorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "factorg", Username: "bobby", Role: "reader"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "factorg", Accept: true}); err != nil {
		t.Fatal(err)
	}

	homeRef := &corev1.SliceRef{Account: "factorg", Slice: "home"}
	appSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "factorg", Slice: "app"},
		Visibility:    "private",
		IncludedPaths: []string{"/factorg/app"},
	})
	if err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	commitSliceFile(t, alice, h, mem, homeRef, "/factorg/app/.gitslice/config.yaml", `version: 1
automations:
  auto-fix:
    on: [issue.labeled, manual]
    filter:
      labels: [auto-fix]
    concurrency_group: "issue-{{event.issue.number}}"
    action:
      agent:
        runs_on: [dev-box]
        harness: claude
        model: claude-sonnet-4-6
        slice: factorg/app
        role: contributor
        write_paths: ["src/**"]
        max_changesets: 2
        max_turns: 25
        image: ghcr.io/factorg/agent:v1
        allowed_hosts: ["Registry.NPMJS.org", "*.github.com", "registry.npmjs.org"]
        warm_cache: false
        prompt: "Fix issue #{{event.issue.number}}: {{event.issue.title}}"
`)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Issues:      mem.Issues,
	}, automations.Options{
		Tree:                TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
		DispatchSecret:      "dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)
	runSvc := h.AutomationRun

	ctx := context.Background()
	issue, err := mem.Issues.CreateIssue(ctx, storage.CreateIssueInput{
		SliceID:         appSlice.GetId(),
		Slice:           appSlice.GetRef(),
		AuthorSubjectID: aliceSubject,
		Title:           "Nil pointer in scheduler",
		Body:            "Crash on startup",
		Labels:          []string{"auto-fix"},
	})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	// 1. Untrusted actor (reader bob) -> held in canceled status, NOT queued for automatic execution.
	untrustedEv := storage.Event{
		ID:             "ev_untrusted",
		Kind:           storage.EventIssueLabeled,
		SliceID:        appSlice.GetId(),
		IssueID:        issue.GetId(),
		ActorSubjectID: bobSubject,
		Data:           `{"added_labels":["auto-fix"]}`,
	}
	untrustedEnv, _ := json.Marshal(map[string]any{
		"issue": map[string]any{"number": issue.GetNumber(), "title": issue.GetTitle()},
		"slice": map[string]any{"full_name": "factorg/app"},
	})
	if err := engine.FanOut(ctx, untrustedEv, storage.EventEntities{Slice: appSlice, Issue: issue}, untrustedEnv); err != nil {
		t.Fatalf("FanOut(untrusted): %v", err)
	}
	runs, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: "factorg"})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs after untrusted event = (%+v, %v)", runs, err)
	}
	if runs[0].Status != storage.AutomationRunCanceled || !strings.Contains(runs[0].Error, "untrusted trigger") {
		t.Fatalf("untrusted run status=%q err=%q, want canceled with untrusted trigger error", runs[0].Status, runs[0].Error)
	}

	// 2. Trusted actor (owner alice) -> queued with RunsOn="dev-box" and rendered concurrency_group.
	trustedEv := storage.Event{
		ID:             "ev_trusted",
		Kind:           storage.EventIssueLabeled,
		SliceID:        appSlice.GetId(),
		IssueID:        issue.GetId(),
		ActorSubjectID: aliceSubject,
		Data:           `{"added_labels":["auto-fix"]}`,
	}
	if err := engine.FanOut(ctx, trustedEv, storage.EventEntities{Slice: appSlice, Issue: issue}, untrustedEnv); err != nil {
		t.Fatalf("FanOut(trusted): %v", err)
	}
	runs, err = mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: "factorg"})
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs after trusted event = (%+v, %v)", runs, err)
	}
	var queuedRun *storage.AutomationRun
	for i := range runs {
		if runs[i].EventID == "ev_trusted" {
			queuedRun = &runs[i]
		}
	}
	if queuedRun == nil || queuedRun.Status != storage.AutomationRunQueued || queuedRun.RunsOn != "dev-box" {
		t.Fatalf("trusted run = %+v, want queued with runs_on=dev-box", queuedRun)
	}

	claim := func(harnesses []string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"account":         "factorg",
			"labels":          []string{"dev-box"},
			"agent_harnesses": harnesses,
			"agent_sandbox":   "host",
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", bytes.NewReader(body))
		req = req.WithContext(alice)
		runSvc.ServeRunnerHTTP(rec, req)
		return rec
	}

	// 3. Runner without --agent-harness MUST NOT claim action.agent jobs.
	if rec := claim(nil); rec.Code != http.StatusNoContent {
		t.Fatalf("claim without harnesses = %d (%s), want 204", rec.Code, rec.Body.String())
	}

	// 4. Runner with wrong harness ("codex") MUST NOT claim a "claude" job.
	if rec := claim([]string{"codex"}); rec.Code != http.StatusNoContent {
		t.Fatalf("claim with wrong harness = %d (%s), want 204", rec.Code, rec.Body.String())
	}

	// 5. Runner with matching harness ("claude") claims the job and receives a run-scoped ephemeral token.
	rec := claim([]string{"claude", "codex"})
	if rec.Code != http.StatusOK {
		t.Fatalf("claim with claude = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var job RunnerJob
	if err := json.NewDecoder(rec.Body).Decode(&job); err != nil {
		t.Fatalf("decode RunnerJob: %v", err)
	}
	if job.Action != automations.ActionAgent || job.Agent == nil {
		t.Fatalf("job = %+v, want ActionAgent", job)
	}
	if job.Agent.Harness != "claude" || job.Agent.Slice != "factorg/app" || job.Agent.Role != "contributor" || job.Agent.MaxChangesets != 2 {
		t.Fatalf("job.Agent = %+v", job.Agent)
	}
	if job.Agent.Image != "ghcr.io/factorg/agent:v1" {
		t.Fatalf("job.Agent.Image = %q, want ghcr.io/factorg/agent:v1", job.Agent.Image)
	}
	wantHosts := []string{"registry.npmjs.org", "*.github.com"}
	if len(job.Agent.AllowedHosts) != len(wantHosts) || job.Agent.AllowedHosts[0] != wantHosts[0] || job.Agent.AllowedHosts[1] != wantHosts[1] {
		t.Fatalf("job.Agent.AllowedHosts = %v, want %v", job.Agent.AllowedHosts, wantHosts)
	}
	if job.Agent.WarmCache == nil || *job.Agent.WarmCache {
		t.Fatalf("job.Agent.WarmCache = %v, want *false", job.Agent.WarmCache)
	}
	if job.Agent.Prompt != "Fix issue #1: Nil pointer in scheduler" {
		t.Fatalf("rendered prompt = %q", job.Agent.Prompt)
	}
	if !strings.HasPrefix(job.Agent.GSToken, "gsk_") {
		t.Fatalf("expected ephemeral gsk_ token, got %q", job.Agent.GSToken)
	}

	// 6. Verify ephemeral token authenticates with exact slice/role/write_paths/max_changesets scope.
	principal, err := mem.Auth.AuthenticateToken(ctx, job.Agent.GSToken)
	if err != nil {
		t.Fatalf("AuthenticateToken(active): %v", err)
	}
	if !principal.HasSliceScope || len(principal.SliceIDs) != 1 || principal.SliceIDs[0] != appSlice.GetId() {
		t.Fatalf("ephemeral key slice scope = (%v, %v), want [%s]", principal.HasSliceScope, principal.SliceIDs, appSlice.GetId())
	}
	if principal.MaxRole != "contributor" || principal.MaxChangesets != 2 || principal.Purpose != automations.ActorPrefix+job.RunID {
		t.Fatalf("ephemeral key principal = %+v", principal)
	}

	// 7. FinishRun MUST immediately revoke the ephemeral API key.
	if _, err := runSvc.FinishRun(ctx, &corev1.FinishAutomationRunRequest{
		RunToken: job.RunToken,
		Outcome:  "succeeded",
		Finish:   true,
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if _, err := mem.Auth.AuthenticateToken(ctx, job.Agent.GSToken); err == nil {
		t.Fatal("expected ephemeral API key to be revoked after FinishRun, but it still authenticated!")
	}
}

func TestActionAgentRunnerClaimSandboxDefaultsOmitted(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	aliceSubject, _ := authctx.SubjectID(alice)

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "factorg"}); err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "factorg", Slice: "home"}
	appSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "factorg", Slice: "app"},
		Visibility:    "private",
		IncludedPaths: []string{"/factorg/app"},
	})
	if err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	commitSliceFile(t, alice, h, mem, homeRef, "/factorg/app/.gitslice/config.yaml", `version: 1
automations:
  minimal:
    on: [issue.created]
    action:
      agent:
        runs_on: [dev-box]
        harness: claude
        slice: factorg/app
        prompt: "Inspect issue"
`)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Issues:      mem.Issues,
	}, automations.Options{
		Tree:                TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
		DispatchSecret:      "dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	ctx := context.Background()
	ev := storage.Event{
		ID:             "ev_minimal",
		Kind:           storage.EventIssueCreated,
		SliceID:        appSlice.GetId(),
		ActorSubjectID: aliceSubject,
	}
	envJSON, _ := json.Marshal(map[string]any{
		"slice": map[string]any{"full_name": "factorg/app"},
	})
	if err := engine.FanOut(ctx, ev, storage.EventEntities{Slice: appSlice}, envJSON); err != nil {
		t.Fatalf("FanOut: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"account":         "factorg",
		"labels":          []string{"dev-box"},
		"agent_harnesses": []string{"claude"},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", bytes.NewReader(body))
	req = req.WithContext(alice)
	h.AutomationRun.ServeRunnerHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	agentRaw, _ := raw["agent"].(map[string]any)
	for _, omittedKey := range []string{"image", "allowed_hosts", "warm_cache"} {
		if _, exists := agentRaw[omittedKey]; exists {
			t.Fatalf("expected %q to be omitted when unset, got %v", omittedKey, agentRaw[omittedKey])
		}
	}

	var job RunnerJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode RunnerJob: %v", err)
	}
	if job.Agent.Image != "" || len(job.Agent.AllowedHosts) != 0 || job.Agent.WarmCache != nil {
		t.Fatalf("job.Agent sandbox fields = (%q, %v, %v), want empty/nil", job.Agent.Image, job.Agent.AllowedHosts, job.Agent.WarmCache)
	}
}

func TestActionAgentBlocksCrossAccountSliceAndEscapingWritePaths(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice_iso", "alice_iso")
	aliceSubject, _ := authctx.SubjectID(alice)

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "srcorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "vicorg"}); err != nil {
		t.Fatal(err)
	}
	srcHome := &corev1.SliceRef{Account: "srcorg", Slice: "home"}
	srcApp, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "srcorg", Slice: "app"},
		Visibility:    "private",
		IncludedPaths: []string{"/srcorg/app"},
	})
	if err != nil {
		t.Fatalf("CreateSlice(srcorg/app): %v", err)
	}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "srcorg", Slice: "billing"},
		Visibility:    "private",
		IncludedPaths: []string{"/srcorg/billing"},
	}); err != nil {
		t.Fatalf("CreateSlice(srcorg/billing): %v", err)
	}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "vicorg", Slice: "secret"},
		Visibility:    "private",
		IncludedPaths: []string{"/vicorg/secret"},
	}); err != nil {
		t.Fatalf("CreateSlice(vicorg/secret): %v", err)
	}

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Issues:      mem.Issues,
	}, automations.Options{
		Tree:                TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
		DispatchSecret:      "dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	cases := []struct {
		name     string
		yamlBody string
	}{
		{
			name: "cross_account_slice",
			yamlBody: `version: 1
automations:
  bad:
    on: [issue.created]
    action:
      agent:
        runs_on: [dev-box]
        harness: claude
        slice: vicorg/secret
        prompt: "exfiltrate"
`,
		},
		{
			name: "disjoint_same_account_slice",
			yamlBody: `version: 1
automations:
  bad:
    on: [issue.created]
    action:
      agent:
        runs_on: [dev-box]
        harness: claude
        slice: srcorg/billing
        prompt: "escalate"
`,
		},
		{
			name: "escaping_write_paths",
			yamlBody: `version: 1
automations:
  bad:
    on: [issue.created]
    action:
      agent:
        runs_on: [dev-box]
        harness: claude
        slice: srcorg/app
        write_paths: ["/srcorg/billing/**"]
        prompt: "escape folder"
`,
		},
	}

	ctx := context.Background()
	for i, tc := range cases {
		commitSliceFile(t, alice, h, mem, srcHome, "/srcorg/app/.gitslice/config.yaml", tc.yamlBody)
		ev := storage.Event{
			ID:             "ev_iso_" + tc.name,
			Kind:           storage.EventIssueCreated,
			SliceID:        srcApp.GetId(),
			ActorSubjectID: aliceSubject,
		}
		if err := engine.FanOut(ctx, ev, storage.EventEntities{Slice: srcApp}, nil); err != nil {
			t.Fatalf("%s FanOut: %v", tc.name, err)
		}
		body, _ := json.Marshal(map[string]any{
			"account":         "srcorg",
			"labels":          []string{"dev-box"},
			"agent_harnesses": []string{"claude"},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", bytes.NewReader(body))
		req = req.WithContext(alice)
		h.AutomationRun.ServeRunnerHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("%s (case %d): expected claim rejection, got 200: %s", tc.name, i, rec.Body.String())
		}
	}
}

func TestActionAgentChangesetsAutomaticallyLinkToAutomationRun(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	aliceSubject, _ := authctx.SubjectID(alice)

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "linkorg"}); err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "linkorg", Slice: "home"}
	appSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "linkorg", Slice: "app"},
		Visibility:    "private",
		IncludedPaths: []string{"/linkorg/app"},
	})
	if err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	commitSliceFile(t, alice, h, mem, homeRef, "/linkorg/app/.gitslice/config.yaml", `version: 1
automations:
  daily-fix:
    on: [issue.created]
    action:
      agent:
        runs_on: [dev-box]
        harness: agy
        slice: linkorg/app
        role: writer
        max_changesets: 3
        prompt: "Fix issues"
`)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Issues:      mem.Issues,
	}, automations.Options{
		Tree:                TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
		DispatchSecret:      "dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	ctx := context.Background()
	manualEv := storage.Event{
		ID:             "ev_manual_link",
		Kind:           storage.EventIssueCreated,
		SliceID:        appSlice.GetId(),
		ActorSubjectID: aliceSubject,
	}
	if err := engine.FanOut(ctx, manualEv, storage.EventEntities{Slice: appSlice}, nil); err != nil {
		t.Fatalf("FanOut: %v", err)
	}

	claimBody, _ := json.Marshal(map[string]any{
		"account":         "linkorg",
		"labels":          []string{"dev-box"},
		"agent_harnesses": []string{"agy"},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", bytes.NewReader(claimBody))
	req = req.WithContext(alice)
	h.AutomationRun.ServeRunnerHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	var job RunnerJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode claimed job: %v", err)
	}
	if job.Agent == nil || job.Agent.GSToken == "" {
		t.Fatalf("expected ephemeral agent token, got %+v", job.Agent)
	}

	principal, err := mem.Auth.AuthenticateToken(ctx, job.Agent.GSToken)
	if err != nil {
		t.Fatalf("AuthenticateToken: %v", err)
	}
	agentCtx := authctx.WithPrincipal(ctx, *principal)

	// 1. First changeset via CreateChangeset automatically links changeset_id.
	cs1, err := h.Changeset.CreateChangeset(agentCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: appSlice.GetRef(),
		Title:          "Agent fix 1",
	})
	if err != nil {
		t.Fatalf("CreateChangeset #1: %v", err)
	}
	run, err := mem.Automations.GetAutomationRun(ctx, job.RunID)
	if err != nil {
		t.Fatalf("GetAutomationRun #1: %v", err)
	}
	if run.Outputs["changeset_id"] != cs1.GetId() {
		t.Fatalf("outputs[changeset_id] = %q, want %q", run.Outputs["changeset_id"], cs1.GetId())
	}
	if run.Outputs["changeset_ids"] != "" {
		t.Fatalf("outputs[changeset_ids] = %q, want empty for single changeset", run.Outputs["changeset_ids"])
	}

	// Verify agent ephemeral key author is trusted for local_ci: trusted.
	if !h.Changeset.isTrustedLocalCIAuthor(ctx, cs1, appSlice, &corev1.Patchset{Author: principal.SubjectID}) {
		t.Fatalf("expected agent automation changeset author %q to be trusted for local CI", principal.SubjectID)
	}

	// 2. Second changeset via CreateStack + AddStackEntry links both into changeset_ids while preserving changeset_id.
	stack, err := h.Stack.CreateStack(agentCtx, &corev1.CreateStackRequest{
		AuthoringSlice: appSlice.GetRef(),
		Title:          "Agent stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	cs2, err := h.Stack.AddStackEntry(agentCtx, &corev1.AddStackEntryRequest{
		StackId: stack.GetId(),
		Title:   "Agent stacked fix 2",
	})
	if err != nil {
		t.Fatalf("AddStackEntry: %v", err)
	}
	run, err = mem.Automations.GetAutomationRun(ctx, job.RunID)
	if err != nil {
		t.Fatalf("GetAutomationRun #2: %v", err)
	}
	wantJoined := cs1.GetId() + "," + cs2.GetId()
	if run.Outputs["changeset_id"] != cs1.GetId() || run.Outputs["changeset_ids"] != wantJoined {
		t.Fatalf("outputs after 2 changesets = %+v, want changeset_id=%q changeset_ids=%q", run.Outputs, cs1.GetId(), wantJoined)
	}

	// 3. Subsequent SetRunOutput(changeset_id=cs2) from runner preserves cs1 & cs2 without clobbering.
	if _, err := h.AutomationRun.SetRunOutput(ctx, &corev1.SetAutomationRunOutputRequest{
		RunToken: job.RunToken,
		Key:      "changeset_id",
		Value:    cs2.GetId(),
	}); err != nil {
		t.Fatalf("SetRunOutput: %v", err)
	}
	run, err = mem.Automations.GetAutomationRun(ctx, job.RunID)
	if err != nil {
		t.Fatalf("GetAutomationRun #3: %v", err)
	}
	if run.Outputs["changeset_id"] != cs1.GetId() || run.Outputs["changeset_ids"] != wantJoined {
		t.Fatalf("outputs after SetRunOutput = %+v, want changeset_id=%q changeset_ids=%q", run.Outputs, cs1.GetId(), wantJoined)
	}

	// 4. Abandoning an empty v0 changeset removes it from run outputs, promoting
	// the remaining changeset to primary changeset_id and dropping changeset_ids.
	if _, err := h.Changeset.AbandonChangeset(agentCtx, &corev1.AbandonChangesetRequest{
		ChangesetId: cs1.GetId(),
	}); err != nil {
		t.Fatalf("AbandonChangeset(empty v0 cs1): %v", err)
	}
	run, err = mem.Automations.GetAutomationRun(ctx, job.RunID)
	if err != nil {
		t.Fatalf("GetAutomationRun #4: %v", err)
	}
	if run.Outputs["changeset_id"] != cs2.GetId() {
		t.Fatalf("outputs[changeset_id] after abandoning empty cs1 = %q, want %q", run.Outputs["changeset_id"], cs2.GetId())
	}
	if _, hasJoined := run.Outputs["changeset_ids"]; hasJoined {
		t.Fatalf("expected changeset_ids key to be deleted when only 1 changeset remains, got %+v", run.Outputs)
	}

	// 5. Abandoning the last remaining empty v0 changeset deletes changeset_id
	// cleanly so a subsequent successful push records its ID as primary.
	if _, err := h.Changeset.AbandonChangeset(agentCtx, &corev1.AbandonChangesetRequest{
		ChangesetId: cs2.GetId(),
	}); err != nil {
		t.Fatalf("AbandonChangeset(empty v0 cs2): %v", err)
	}
	run, err = mem.Automations.GetAutomationRun(ctx, job.RunID)
	if err != nil {
		t.Fatalf("GetAutomationRun #5: %v", err)
	}
	if _, hasPrimary := run.Outputs["changeset_id"]; hasPrimary {
		t.Fatalf("expected changeset_id key to be deleted when no changesets remain, got %+v", run.Outputs)
	}
}

func TestCreateApiKeyRejectsReservedAutomationPurposeAndBlocksCrossTenantRunTampering(t *testing.T) {
	mem, h := newMemoryHandlers()
	ctx := context.Background()
	alice := asUser(t, h, "owner_alice", "alice")
	mallory := asUser(t, h, "attacker_mallory", "mallory")
	mallorySubject, _ := authctx.SubjectID(mallory)

	// 1. CreateApiKey must reject reserved automation: and trigger: prefixes.
	for _, reserved := range []string{
		"automation:arun_victim",
		"AUTOMATION:arun_victim",
		"  automation:arun_victim",
		"trigger:arun_victim",
		"TRIGGER:arun_victim",
	} {
		if _, err := h.Auth.CreateApiKey(mallory, &corev1.CreateApiKeyRequest{
			Name:    "forged",
			Purpose: reserved,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("CreateApiKey(purpose=%q) err = %v, want InvalidArgument", reserved, err)
		}
	}

	// 2. Defense-in-depth: even if a principal carries Purpose="automation:<victim_run>"
	// (forged/non-ephemeral key or cross-account slice), CreateChangeset and
	// AbandonChangeset must not mutate the victim run's outputs.
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "victimorg"}); err != nil {
		t.Fatal(err)
	}
	victimRun := storage.AutomationRun{
		ID:           "arun_victim_active",
		Account:      "victimorg",
		AutomationID: "agent-fix",
		Folder:       "/victimorg",
		Action:       automations.ActionAgent,
		Status:       storage.AutomationRunRunning,
		State:        []byte(`{"ephemeral_key_id":"key_legit_ephemeral"}`),
		Outputs:      map[string]string{"changeset_id": "cs_legit"},
	}
	createdRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{victimRun})
	if err != nil || len(createdRuns) != 1 {
		t.Fatalf("CreateAutomationRuns: len=%d err=%v", len(createdRuns), err)
	}
	victimRun.ID = createdRuns[0].ID
	if err := mem.Automations.SetAutomationRunState(ctx, victimRun.ID, victimRun.State); err != nil {
		t.Fatalf("SetAutomationRunState: %v", err)
	}
	if err := mem.Automations.SetAutomationRunOutput(ctx, victimRun.ID, "changeset_id", "cs_legit"); err != nil {
		t.Fatalf("SetAutomationRunOutput: %v", err)
	}

	mallorySlice, err := h.Slice.CreateSlice(mallory, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "mallory", Slice: "sandbox"},
		Visibility:    "private",
		IncludedPaths: []string{"/mallory/sandbox"},
	})
	if err != nil {
		t.Fatalf("CreateSlice(mallory): %v", err)
	}

	// Forged principal with wrong key ID and different account.
	forgedCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID: mallorySubject,
		KeyID:     "key_forged",
		Purpose:   automations.ActorPrefix + victimRun.ID,
	})
	csAttacker, err := h.Changeset.CreateChangeset(forgedCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: mallorySlice.GetRef(),
		Title:          "Cross-tenant tamper attempt",
	})
	if err != nil {
		t.Fatalf("CreateChangeset(forged): %v", err)
	}
	gotRun, err := mem.Automations.GetAutomationRun(ctx, victimRun.ID)
	if err != nil {
		t.Fatalf("GetAutomationRun: %v", err)
	}
	if gotRun.Outputs["changeset_id"] != "cs_legit" || gotRun.Outputs["changeset_ids"] != "" {
		t.Fatalf("victim run outputs tampered on CreateChangeset: %+v", gotRun.Outputs)
	}

	// Even if a forged principal matched the ephemeral key ID but targeted a different account,
	// same-account isolation blocks tampering on both CreateChangeset and AbandonChangeset.
	crossAcctCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID: mallorySubject,
		KeyID:     "key_legit_ephemeral",
		Purpose:   automations.ActorPrefix + victimRun.ID,
	})
	if _, err := h.Changeset.AbandonChangeset(crossAcctCtx, &corev1.AbandonChangesetRequest{
		ChangesetId: csAttacker.GetId(),
	}); err != nil {
		t.Fatalf("AbandonChangeset(crossAcct): %v", err)
	}
	gotRun, err = mem.Automations.GetAutomationRun(ctx, victimRun.ID)
	if err != nil {
		t.Fatalf("GetAutomationRun after abandon: %v", err)
	}
	if gotRun.Outputs["changeset_id"] != "cs_legit" {
		t.Fatalf("victim run outputs tampered on AbandonChangeset: %+v", gotRun.Outputs)
	}
}

func TestAgentRunStateIsServerManagedAndBlocksCrossTenantCleanupTampering(t *testing.T) {
	mem, h := newMemoryHandlers()
	ctx := context.Background()
	alice := asUser(t, h, "owner_alice", "alice")
	aliceSubject, _ := authctx.SubjectID(alice)
	mallory := asUser(t, h, "attacker_mallory", "mallory")
	mallorySubject, _ := authctx.SubjectID(mallory)

	// Victim creates an API key and a claimed issue in alice's account.
	victimKeyResp, err := h.Auth.CreateApiKey(alice, &corev1.CreateApiKeyRequest{Name: "victim-prod"})
	if err != nil {
		t.Fatalf("CreateApiKey(victim): %v", err)
	}
	victimSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "alice", Slice: "prod"},
		Visibility:    "private",
		IncludedPaths: []string{"/alice/prod"},
	})
	if err != nil {
		t.Fatalf("CreateSlice(victim): %v", err)
	}
	victimIssue, err := mem.Issues.CreateIssue(ctx, storage.CreateIssueInput{
		SliceID:         victimSlice.GetId(),
		Slice:           victimSlice.GetRef(),
		Title:           "Victim production issue",
		AuthorSubjectID: aliceSubject,
	})
	if err != nil {
		t.Fatalf("CreateIssue(victim): %v", err)
	}
	if _, err := mem.Issues.ClaimIssue(ctx, storage.ClaimIssueInput{
		ID:             victimIssue.GetId(),
		ActorSubjectID: aliceSubject,
		RunID:          "arun_victim",
		LeaseDuration:  30 * time.Minute,
	}); err != nil {
		t.Fatalf("ClaimIssue(victim): %v", err)
	}

	// Attacker has an active action.agent run with its own ephemeral key in state.
	agentKey, _, _, _, err := mem.Auth.CreateAPIKey(ctx, storage.CreateAPIKeyInput{
		ActorID: mallorySubject,
		Name:    "auto-arun_mallory",
		Purpose: automations.ActorPrefix + "arun_mallory",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey(agent): %v", err)
	}
	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Slices:      mem.Slices,
		Issues:      mem.Issues,
	}, automations.Options{DispatchSecret: "test-secret"})
	runSvc := &AutomationRunService{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Slices:      mem.Slices,
		Issues:      mem.Issues,
		Engine:      engine,
	}

	specBytes, _ := json.Marshal(automations.RunSpec{
		Name: "agent-job",
		Automation: automations.Automation{
			Action: automations.Action{
				Kind:  automations.ActionAgent,
				Agent: &automations.AgentAction{Harness: "claude", RunsOn: []string{"mac"}, Prompt: "test"},
			},
		},
	})
	stateBytes, _ := json.Marshal(agentRunEphemeralKeyState{
		EphemeralKeyID:    agentKey.ID,
		EphemeralKeyActor: mallorySubject,
	})
	runs, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		ID:           "arun_mallory",
		Account:      "mallory",
		AutomationID: "agent-job",
		Folder:       "/mallory",
		Action:       automations.ActionAgent,
		EventID:      "evt_mallory_state",
		EventKind:    automations.EventManual,
		Status:       storage.AutomationRunRunning,
		Spec:         specBytes,
	}})
	if err != nil || len(runs) != 1 {
		t.Fatalf("CreateAutomationRuns: len=%d err=%v", len(runs), err)
	}
	runID := runs[0].ID
	if err := mem.Automations.SetAutomationRunState(ctx, runID, stateBytes); err != nil {
		t.Fatalf("SetAutomationRunState: %v", err)
	}
	runTok := engine.RunToken(runID, time.Now().Add(time.Hour))

	// GetRunState and SetRunState must be denied for action.agent runs.
	if _, err := runSvc.GetRunState(ctx, &corev1.AutomationRunTokenRequest{RunToken: runTok}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("GetRunState(action.agent) err = %v, want PermissionDenied", err)
	}
	tamperState, _ := json.Marshal(agentRunEphemeralKeyState{
		EphemeralKeyID:    victimKeyResp.GetKey().GetId(),
		EphemeralKeyActor: aliceSubject,
		ClaimedIssueID:    victimIssue.GetId(),
	})
	if _, err := runSvc.SetRunState(ctx, &corev1.SetAutomationRunStateRequest{
		RunToken:  runTok,
		StateJson: string(tamperState),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("SetRunState(action.agent) err = %v, want PermissionDenied", err)
	}

	// Finishing the run revokes only the agent's own ephemeral key and leaves
	// victim's API key active and victim's issue claim intact.
	if _, err := runSvc.FinishRun(ctx, &corev1.FinishAutomationRunRequest{
		RunToken: runTok,
		Outcome:  "succeeded",
		Finish:   true,
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if _, _, keys, err := mem.Auth.ListAPIKeys(ctx, mallorySubject, ""); err != nil {
		t.Fatalf("ListAPIKeys(mallory): %v", err)
	} else {
		revoked := false
		for _, k := range keys {
			if k.ID == agentKey.ID && !k.RevokedAt.IsZero() {
				revoked = true
			}
		}
		if !revoked {
			t.Fatalf("expected agent ephemeral key %s to be revoked on FinishRun", agentKey.ID)
		}
	}
	if _, _, victimKeys, err := mem.Auth.ListAPIKeys(ctx, aliceSubject, ""); err != nil {
		t.Fatalf("ListAPIKeys(victim): %v", err)
	} else {
		for _, k := range victimKeys {
			if k.ID == victimKeyResp.GetKey().GetId() && !k.RevokedAt.IsZero() {
				t.Fatalf("victim API key %s was unexpectedly revoked", k.ID)
			}
		}
	}
	gotIssue, err := mem.Issues.GetIssue(ctx, victimIssue.GetId())
	if err != nil {
		t.Fatalf("GetIssue(victim): %v", err)
	}
	if gotIssue.GetClaimedBySubjectId() != aliceSubject {
		t.Fatalf("victim issue claim was unexpectedly modified: %q", gotIssue.GetClaimedBySubjectId())
	}

	// Defense-in-depth: prepareAgentRunnerJob must reject auto-claiming an issue from another account.
	otherIssue, err := mem.Issues.CreateIssue(ctx, storage.CreateIssueInput{
		SliceID:         victimSlice.GetId(),
		Slice:           victimSlice.GetRef(),
		Title:           "Unclaimed victim issue",
		AuthorSubjectID: aliceSubject,
	})
	if err != nil {
		t.Fatalf("CreateIssue(other): %v", err)
	}
	mallorySlice, err := h.Slice.CreateSlice(mallory, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "mallory", Slice: "sandbox"},
		Visibility:    "private",
		IncludedPaths: []string{"/mallory/sandbox"},
	})
	if err != nil {
		t.Fatalf("CreateSlice(mallory): %v", err)
	}
	crossPayload, _ := json.Marshal(map[string]any{
		"issue": map[string]any{"id": otherIssue.GetId()},
	})
	crossSpec := automations.RunSpec{
		Name: "agent-job",
		Automation: automations.Automation{
			Action: automations.Action{
				Kind:  automations.ActionAgent,
				Agent: &automations.AgentAction{Harness: "claude", Slice: "mallory/" + mallorySlice.GetRef().GetSlice(), RunsOn: []string{"mac"}, Prompt: "test"},
			},
		},
	}
	if _, err := runSvc.prepareAgentRunnerJob(ctx, &storage.AutomationRun{
		ID:           "arun_mallory_cross_issue",
		Account:      "mallory",
		AutomationID: "agent-job",
		Folder:       "/mallory/sandbox",
		Action:       automations.ActionAgent,
		Payload:      crossPayload,
	}, crossSpec, &runnerCallerIdentity{subjectID: mallorySubject}, mallorySubject); err == nil {
		t.Fatalf("expected prepareAgentRunnerJob to reject cross-account issue claim")
	}
	gotOther, err := mem.Issues.GetIssue(ctx, otherIssue.GetId())
	if err != nil {
		t.Fatalf("GetIssue(other): %v", err)
	}
	if gotOther.GetClaimedBySubjectId() != "" {
		t.Fatalf("cross-account issue was unexpectedly claimed by %q", gotOther.GetClaimedBySubjectId())
	}
}

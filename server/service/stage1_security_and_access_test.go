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

	"gitslice.io/gitslice/contracts/checks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func createDraftChangesetWithConfig(t *testing.T, ctx context.Context, h *Handlers, mem *memory.Stores, sliceRef *corev1.SliceRef, filePath, content string) *corev1.Changeset {
	t.Helper()
	targetRef := storage.DefaultTargetRef
	if resolved, err := storage.ResolveAccountTargetRef(ctx, mem.Auth, sliceRef.GetAccount()); err == nil && resolved != "" {
		targetRef = resolved
	}
	head, err := mem.Repository.GetRef(ctx, targetRef)
	if err != nil {
		t.Fatalf("GetRef(%s): %v", targetRef, err)
	}
	blob, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte(content),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob(%s): %v", filePath, err)
	}
	cs, err := h.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      targetRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "preview config " + filePath,
	})
	if err != nil {
		t.Fatalf("CreateChangeset(%s): %v", filePath, err)
	}
	if _, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: head.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        filePath,
			BlobId:      blob.GetBlobId(),
			ContentHash: blob.GetContentHash(),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("UpdateChangeset(%s): %v", filePath, err)
	}
	got, err := mem.Changesets.Get(ctx, cs.GetId())
	if err != nil {
		t.Fatalf("Changesets.Get(%s): %v", cs.GetId(), err)
	}
	return got
}

func TestFromChangesetPreviewAuthorizesEffectiveCapabilitiesAndIsolatesChecksAndCache(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "user_bobby", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "secorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "secorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatalf("InviteAccountMember: %v", err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "secorg", Accept: true}); err != nil {
		t.Fatalf("RespondToInvitation: %v", err)
	}

	homeRef := &corev1.SliceRef{Account: "secorg", Slice: "home"}
	// Seed a reusable template that targets a self-hosted runner.
	commitSliceFile(t, alice, h, mem, homeRef, "/secorg/templates/runner-tmpl.yaml", `
version: 1
action:
  bash:
    runs_on: [prod-vm]
    run: echo from-template
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/secorg/app/.gitslice/config.yaml", `
version: 1
automations:
  baseline:
    on: [manual]
    action:
      bash:
        run: echo baseline
`)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:                h.Automation.Tree,
		DispatchURL:         "https://dispatch.example.test",
		DispatchSecret:      "sec-dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	// Open a draft changeset proposing privileged automations across agent,
	// uses: template, daemon container, and pipeline steps.
	previewYAML := `
version: 1
automations:
  agent-preview:
    on: [manual]
    action:
      agent:
        runs_on: [agent-box]
        harness: codex
        prompt: inspect
  uses-preview:
    on: [manual]
    action:
      uses: /secorg/templates/runner-tmpl
  container-preview:
    on: [manual]
    checks: [unit]
    action:
      bash:
        image: golang:1.24
        run: go test ./...
  pipeline-preview:
    on: [manual]
    action:
      steps:
        - id: s1
          uses: /secorg/templates/runner-tmpl
  safe-preview:
    on: [manual]
    checks: [lint]
    action:
      bash:
        run: echo safe
`
	cs := createDraftChangesetWithConfig(t, bob, h, mem, homeRef, "/secorg/app/.gitslice/config.yaml", previewYAML)

	// 1. Non-admin writer (bob) MUST be denied for agent, uses-template, container, and pipeline previews.
	for _, id := range []string{"app/agent-preview", "app/uses-preview", "app/container-preview", "app/pipeline-preview"} {
		_, err := h.Automation.RunAutomation(bob, &corev1.RunAutomationRequest{
			Account:                 "secorg",
			AutomationId:            id,
			ChangesetId:             cs.GetId(),
			DefinitionFromChangeset: true,
		})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("writer --from-changeset %s err = %v, want PermissionDenied", id, err)
		}
	}

	// 2. Non-admin writer CAN run safe-preview, and it gets explicit preview provenance + config_file.
	safeRun, err := h.Automation.RunAutomation(bob, &corev1.RunAutomationRequest{
		Account:                 "secorg",
		AutomationId:            "app/safe-preview",
		ChangesetId:             cs.GetId(),
		DefinitionFromChangeset: true,
	})
	if err != nil {
		t.Fatalf("writer --from-changeset safe-preview: %v", err)
	}
	if !safeRun.GetIsPreview() || safeRun.GetPreviewChangesetId() != cs.GetId() || safeRun.GetPreviewPatchsetId() != cs.GetCurrentPatchsetId() {
		t.Fatalf("preview provenance missing: %+v", safeRun)
	}
	if safeRun.GetConfigFile() != "/secorg/app/.gitslice/config.yaml" {
		t.Fatalf("config_file = %q, want /secorg/app/.gitslice/config.yaml", safeRun.GetConfigFile())
	}

	// 3. Preview run MUST NOT have created projected CheckRuns on the changeset.
	checks, err := mem.Checks.ListCheckRuns(ctx, cs.GetId(), cs.GetCurrentPatchsetId())
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	if len(checks) != 0 {
		t.Fatalf("expected 0 projected check runs for preview run, got %d", len(checks))
	}

	// 4. AutomationRunService.CreateCheck MUST reject preview run tokens.
	tok := engine.RunToken(safeRun.GetId(), time.Now().Add(time.Hour))
	_, err = h.AutomationRun.CreateCheck(ctx, &corev1.CreateAutomationCheckRequest{
		RunToken: tok,
		Name:     "lint",
		Status:   "passed",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("CreateCheck from preview run err = %v, want FailedPrecondition", err)
	}

	// 5. PUT /automation-cache MUST reject preview runs (no warming trusted caches).
	putReq := httptest.NewRequest(http.MethodPut, "/automation-cache?key=go-mod-preview", bytes.NewReader([]byte("poison")))
	putReq.Header.Set("Authorization", "Bearer "+tok)
	putRec := httptest.NewRecorder()
	h.AutomationRun.ServeCacheHTTP(putRec, putReq)
	if putRec.Code != http.StatusForbidden {
		t.Fatalf("PUT /automation-cache from preview status = %d, want 403", putRec.Code)
	}

	// 6. Preview CheckRun completion MUST NOT write authoritative check_results or supersede real checks.
	realCheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  cs.GetCurrentPatchsetId(),
		CheckName:   "app/unit",
		Provenance:  "ci",
		Status:      "failed",
	})
	if err != nil {
		t.Fatalf("create real check: %v", err)
	}
	previewCheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      cs.GetCurrentPatchsetId(),
		CheckName:       "app/unit",
		Provenance:      "ci",
		Status:          "running",
		AutomationRunID: safeRun.GetId(),
		IsPreview:       true,
	})
	if err != nil {
		t.Fatalf("create preview check: %v", err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, previewCheck.GetId(), "passed", 0, "preview passed"); err != nil {
		t.Fatalf("complete preview check: %v", err)
	}
	// Real check run must NOT have been superseded, and check_results must NOT have been overwritten to "pass".
	afterChecks, err := mem.Checks.ListCheckRuns(ctx, cs.GetId(), cs.GetCurrentPatchsetId())
	if err != nil {
		t.Fatalf("ListCheckRuns(after): %v", err)
	}
	foundReal := false
	for _, cr := range afterChecks {
		if cr.GetId() == realCheck.GetId() {
			foundReal = true
		}
	}
	if !foundReal {
		t.Fatal("preview check run superseded real authoritative check run")
	}
	// Submit gate MUST NOT see app/unit as passed in check_results.
	if _, err := mem.Changesets.SubmitChangeset(ctx, storage.SubmitInput{
		ChangesetID:               cs.GetId(),
		ExpectedCurrentPatchsetID: cs.GetCurrentPatchsetId(),
		ExtraRequiredChecks:       []string{"app/unit"},
	}); err == nil {
		t.Fatal("preview check satisfied required check app/unit in submit gate; expected failure")
	}
	// Batch check summary must exclude preview check runs.
	statusesByPS, err := mem.Checks.ListCheckRunStatusesByPatchsets(ctx, []string{cs.GetCurrentPatchsetId()})
	if err != nil {
		t.Fatalf("ListCheckRunStatusesByPatchsets: %v", err)
	}
	for _, row := range statusesByPS[cs.GetCurrentPatchsetId()] {
		if row.CheckName == "app/unit" && row.Status == "passed" {
			t.Fatalf("ListCheckRunStatusesByPatchsets leaked preview passed check: %+v", row)
		}
	}

	// 7. Admin (alice) CAN run privileged container-preview from changeset.
	adminRun, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account:                 "secorg",
		AutomationId:            "app/container-preview",
		ChangesetId:             cs.GetId(),
		DefinitionFromChangeset: true,
	})
	if err != nil {
		t.Fatalf("admin --from-changeset container-preview: %v", err)
	}
	if !adminRun.GetIsPreview() {
		t.Fatalf("expected IsPreview=true for admin preview run")
	}
}

func TestRerunAutomationRunReauthorizesPolicyAndRecordsActor(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "user_bobby", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "rerunorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "rerunorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatalf("InviteAccountMember: %v", err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "rerunorg", Accept: true}); err != nil {
		t.Fatalf("RespondToInvitation: %v", err)
	}

	// Register an agent actor with access to rerunorg.
	reg, err := mem.Auth.RegisterAgent(ctx, storage.RegisterAgentInput{
		Username:   "ci-bot",
		OwnerEmail: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	agentCtx := authctx.WithSubjectID(ctx, reg.SubjectID)
	mem.AddAccount(reg.SubjectID, "rerunorg")

	homeRef := &corev1.SliceRef{Account: "rerunorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/rerunorg/ops/.gitslice/config.yaml", `
version: 1
automations:
  admin-deploy:
    on: [manual]
    manual:
      roles: [admin]
      require_human: true
    action:
      bash:
        run: echo deploy
  open-job:
    on: [manual]
    action:
      bash:
        run: echo open
`)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:                h.Automation.Tree,
		DispatchSecret:      "rerun-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	// Alice runs admin-deploy and finishes it.
	run, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account:      "rerunorg",
		AutomationId: "ops/admin-deploy",
	})
	if err != nil {
		t.Fatalf("alice RunAutomation(admin-deploy): %v", err)
	}
	if _, err := mem.Automations.UpdateAutomationRun(ctx, run.GetId(), storage.AutomationRunOpen, storage.AutomationRunUpdate{Status: storage.AutomationRunFailed, Error: "boom"}); err != nil {
		t.Fatalf("fail run: %v", err)
	}

	// Non-admin writer (bob) MUST be denied rerunning an admin-only automation.
	if _, err := h.Automation.RerunAutomationRun(bob, &corev1.RerunAutomationRunRequest{RunId: run.GetId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("writer RerunAutomationRun(admin-only) err = %v, want PermissionDenied", err)
	}

	// Agent actor MUST be denied rerunning a require_human automation.
	if _, err := h.Automation.RerunAutomationRun(agentCtx, &corev1.RerunAutomationRunRequest{RunId: run.GetId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("agent RerunAutomationRun(require_human) err = %v, want PermissionDenied", err)
	}

	// Alice runs open-job, finishes it, then bob reruns it -> records rerun_of & bob as actor.
	openRun, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account:      "rerunorg",
		AutomationId: "ops/open-job",
	})
	if err != nil {
		t.Fatalf("alice RunAutomation(open-job): %v", err)
	}
	if _, err := mem.Automations.UpdateAutomationRun(ctx, openRun.GetId(), storage.AutomationRunOpen, storage.AutomationRunUpdate{Status: storage.AutomationRunSucceeded}); err != nil {
		t.Fatalf("finish openRun: %v", err)
	}
	rerun, err := h.Automation.RerunAutomationRun(bob, &corev1.RerunAutomationRunRequest{RunId: openRun.GetId()})
	if err != nil {
		t.Fatalf("bob RerunAutomationRun(open-job): %v", err)
	}
	if rerun.GetRerunOf() != openRun.GetId() {
		t.Fatalf("rerun_of = %q, want %q", rerun.GetRerunOf(), openRun.GetId())
	}
	if rerun.GetTriggeredBy() != "bobby" || rerun.GetTriggeredByKind() != "human" {
		t.Fatalf("rerun actor = (%q, %q), want (bobby, human)", rerun.GetTriggeredBy(), rerun.GetTriggeredByKind())
	}

	// Now tighten open-job on main to require admin -> bob must be denied on rerun even though old spec allowed writer.
	commitSliceFile(t, alice, h, mem, homeRef, "/rerunorg/ops/.gitslice/config.yaml", `
version: 1
automations:
  open-job:
    on: [manual]
    manual:
      roles: [admin]
    action:
      bash:
        run: echo open
`)
	if _, err := h.Automation.RerunAutomationRun(bob, &corev1.RerunAutomationRunRequest{RunId: openRun.GetId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("writer RerunAutomationRun after policy tightened err = %v, want PermissionDenied", err)
	}
}

type captureWatchSink struct {
	events []*corev1.WatchEvent
	cancel context.CancelFunc
}

func (s *captureWatchSink) Send(ev *corev1.WatchEvent) error {
	s.events = append(s.events, ev)
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

type noopCheckLogStream struct {
	ctx context.Context
}

func (s *noopCheckLogStream) Context() context.Context       { return s.ctx }
func (s *noopCheckLogStream) Send(*corev1.CheckRunLog) error { return nil }

func TestRunAccessPreservesPublicChangesetPrivateFolderIsolation(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	outsider := asUser(t, h, "user_outsider", "outsider")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "privorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	pubRef := &corev1.SliceRef{Account: "privorg", Slice: "public"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           pubRef,
		IncludedPaths: []string{"/privorg/public"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(public): %v", err)
	}
	opsRef := &corev1.SliceRef{Account: "privorg", Slice: "ops"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           opsRef,
		IncludedPaths: []string{"/privorg/ops"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice(ops): %v", err)
	}

	commitSliceFile(t, alice, h, mem, pubRef, "/privorg/public/README.md", "hello\n")
	cs := createDraftChangesetWithConfig(t, alice, h, mem, pubRef, "/privorg/public/README.md", "updated\n")

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:           h.Automation.Tree,
		DispatchSecret: "priv-secret",
	})
	h.setAutomationEngine(engine)

	// Seed an automation run defined in PRIVATE /privorg/ops linked to PUBLIC changeset cs,
	// along with logs, an artifact, and a linked CheckRun.
	specBytes, _ := json.Marshal(automations.RunSpec{
		Name:       "secret-check",
		ConfigFile: "/privorg/ops/.gitslice/config.yaml",
		Inputs:     map[string]string{"api_env": "prod-secret-cluster"},
		Automation: automations.Automation{Action: automations.Action{Kind: automations.ActionBash, Bash: &automations.BashAction{Run: "echo hi"}}},
	})
	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:         "privorg",
		AutomationID:    "ops/secret-check",
		Folder:          "/privorg/ops",
		ConfigFile:      "/privorg/ops/.gitslice/config.yaml",
		RunnerDaemonID:  "dmn_private_prod_01",
		Action:          automations.ActionBash,
		EventID:         "evt_priv_1",
		EventKind:       storage.EventChangesetUpdated,
		TriggeredBy:     "alice",
		TriggeredByKind: "human",
		ChangesetID:     cs.GetId(),
		PatchsetID:      cs.GetCurrentPatchsetId(),
		Status:          storage.AutomationRunFailed,
		Error:           "internal host 10.0.0.55 refused connection",
		DetailsURL:      "https://internal.ops.example/builds/99",
		Outputs:         map[string]string{"internal_token_hint": "redacted"},
		Spec:            specBytes,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	autoRun := created[0]

	if _, err := mem.Automations.AppendAutomationRunLog(ctx, autoRun.ID, "stdout", "SECRET_INTERNAL_LOG_LINE\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog: %v", err)
	}
	if err := mem.Objects.Put(ctx, storage.AutomationArtifactObjectKey("deadbeef"), bytes.NewReader([]byte("secret-artifact-bytes"))); err != nil {
		t.Fatalf("Put artifact object: %v", err)
	}
	if _, err := mem.Automations.PutAutomationArtifact(ctx, storage.AutomationArtifact{
		Account:   "privorg",
		RunID:     autoRun.ID,
		RootRunID: autoRun.ID,
		Folder:    "/privorg/ops",
		Name:      "debug.tar.gz",
		SHA256:    "deadbeef",
		SizeBytes: int64(len("secret-artifact-bytes")),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("PutAutomationArtifact: %v", err)
	}
	checkRun, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      cs.GetCurrentPatchsetId(),
		CheckName:       "ops/secret-check",
		DaemonID:        "dmn_private_prod_01",
		Provenance:      "ci",
		Status:          "running",
		AutomationRunID: autoRun.ID,
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	if _, err := mem.Checks.SetCheckRunDetails(ctx, checkRun.GetId(), storage.CheckRunDetails{
		DetailsURL: "https://internal.ops.example/check/1",
		Summary:    "internal failure details",
	}); err != nil {
		t.Fatalf("SetCheckRunDetails: %v", err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, checkRun.GetId(), "failed", 1, "internal failure details"); err != nil {
		t.Fatalf("UpdateCheckRunStatus: %v", err)
	}
	if _, err := mem.Checks.AppendCheckRunLog(ctx, checkRun.GetId(), 1, "stdout", "SECRET_CHECK_LOG\n"); err != nil {
		t.Fatalf("AppendCheckRunLog: %v", err)
	}

	// --- Outsider (public changeset reader ONLY, NO access to private /privorg/ops) ---

	// 1. GetAutomationRun: gets summary, MUST have details redacted.
	gotAuto, err := h.Automation.GetAutomationRun(outsider, &corev1.GetAutomationRunRequest{RunId: autoRun.ID})
	if err != nil {
		t.Fatalf("outsider GetAutomationRun: %v", err)
	}
	if gotAuto.GetStatus() != storage.AutomationRunFailed || gotAuto.GetAutomationId() != "ops/secret-check" {
		t.Fatalf("outsider summary missing status/id: %+v", gotAuto)
	}
	if len(gotAuto.GetInputs()) != 0 || len(gotAuto.GetOutputs()) != 0 || gotAuto.GetError() != "" || gotAuto.GetDetailsUrl() != "" || gotAuto.GetConfigFile() != "" || gotAuto.GetRunnerDaemonId() != "" {
		t.Fatalf("outsider GetAutomationRun leaked private details: %+v", gotAuto)
	}

	// 2. ListAutomationRunLogs: PermissionDenied.
	if _, err := h.Automation.ListAutomationRunLogs(outsider, &corev1.ListAutomationRunLogsRequest{RunId: autoRun.ID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider ListAutomationRunLogs err = %v, want PermissionDenied", err)
	}

	// 3. ListAutomationRunArtifacts: PermissionDenied.
	if _, err := h.Automation.ListAutomationRunArtifacts(outsider, &corev1.ListAutomationRunArtifactsRequest{RunId: autoRun.ID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider ListAutomationRunArtifacts err = %v, want PermissionDenied", err)
	}

	// 4. ServeUserArtifactHTTP: 403 Forbidden.
	artReq := httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+autoRun.ID+"/debug.tar.gz", nil).WithContext(outsider)
	artRec := httptest.NewRecorder()
	h.Automation.ServeUserArtifactHTTP(artRec, artReq)
	if artRec.Code != http.StatusForbidden {
		t.Fatalf("outsider ServeUserArtifactHTTP status = %d, want 403", artRec.Code)
	}

	// 5. GetCheckRun: gets summary, MUST have private daemon/details redacted.
	gotCheck, err := h.Check.GetCheckRun(outsider, &corev1.GetCheckRunRequest{RunId: checkRun.GetId()})
	if err != nil {
		t.Fatalf("outsider GetCheckRun: %v", err)
	}
	if gotCheck.GetStatus() != "failed" || gotCheck.GetCheckName() != "ops/secret-check" {
		t.Fatalf("outsider GetCheckRun summary missing status/name: %+v", gotCheck)
	}
	if gotCheck.GetDaemonId() != "" || gotCheck.GetDetailsUrl() != "" || gotCheck.GetSummary() != "" {
		t.Fatalf("outsider GetCheckRun leaked private details: %+v", gotCheck)
	}

	// 5b. ListCheckRuns (both by changeset_id and by patchset_id): redacted summary ONLY.
	for _, tc := range []struct {
		name string
		req  *corev1.ListCheckRunsRequest
	}{
		{name: "by_changeset", req: &corev1.ListCheckRunsRequest{ChangesetId: cs.GetId(), PatchsetId: cs.GetCurrentPatchsetId()}},
		{name: "by_patchset", req: &corev1.ListCheckRunsRequest{PatchsetId: cs.GetCurrentPatchsetId()}},
	} {
		listResp, err := h.Check.ListCheckRuns(outsider, tc.req)
		if err != nil {
			t.Fatalf("outsider ListCheckRuns(%s): %v", tc.name, err)
		}
		if len(listResp.GetRuns()) != 1 {
			t.Fatalf("outsider ListCheckRuns(%s) len = %d, want 1", tc.name, len(listResp.GetRuns()))
		}
		listed := listResp.GetRuns()[0]
		if listed.GetStatus() != "failed" || listed.GetCheckName() != "ops/secret-check" {
			t.Fatalf("outsider ListCheckRuns(%s) missing status/name: %+v", tc.name, listed)
		}
		if listed.GetDaemonId() != "" || listed.GetDaemonName() != "" || listed.GetDetailsUrl() != "" || listed.GetSummary() != "" || len(listed.GetAnnotations()) != 0 || listed.GetMetrics() != nil || listed.GetDaemonOnline() || listed.GetDaemonLastSeenAt() != "" {
			t.Fatalf("outsider ListCheckRuns(%s) leaked private check details: %+v", tc.name, listed)
		}
	}

	// 5c. RerunCheck on private-folder check run: PermissionDenied for outsider.
	if _, err := h.Check.RerunCheck(outsider, &corev1.RerunCheckRequest{RunId: checkRun.GetId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider RerunCheck err = %v, want PermissionDenied", err)
	}
	// Even a writer with ActionReview on the public changeset slice (but no read
	// access to the private /ops folder) must be denied RerunCheck.
	reviewer := asUser(t, h, "user_pub_reviewer", "pubrev")
	pubSlice, err := mem.Slices.Resolve(ctx, pubRef)
	if err != nil {
		t.Fatalf("Slices.Resolve(pubRef): %v", err)
	}
	if _, err := mem.Slices.SetMember(ctx, pubSlice.GetId(), "user_pub_reviewer", "writer", "owner_alice"); err != nil {
		t.Fatalf("SetMember(pub writer): %v", err)
	}
	if _, err := h.Check.RerunCheck(reviewer, &corev1.RerunCheckRequest{RunId: checkRun.GetId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("public-slice reviewer without private-folder read RerunCheck err = %v, want PermissionDenied", err)
	}

	// 6. StreamCheckRun: PermissionDenied.
	if err := h.Check.streamCheckRun(&corev1.StreamCheckRunRequest{RunId: checkRun.GetId()}, &noopCheckLogStream{ctx: outsider}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider StreamCheckRun err = %v, want PermissionDenied", err)
	}

	// 7. WatchEvents log_run_ids for both arun_ and run_: PermissionDenied.
	watchDeps := notification.WatchDeps{
		Auth:                          mem.Auth,
		Changesets:                    mem.Changesets,
		Slices:                        mem.Slices,
		Checks:                        mem.Checks,
		Automations:                   mem.Automations,
		AuthorizeAutomationFolderRead: h.Automation.ensureAutomationFolderRunReadAccess,
		AutomationRunProto:            automationRunProto,
		Watch:                         h.watch,
	}
	if err := notification.RunWatchSession(outsider, watchDeps, notification.WatchSessionOptions{
		SubjectID: "user_outsider",
		LogRunIDs: []string{autoRun.ID},
	}, &captureWatchSink{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider WatchEvents(log_run_ids=[arun]) err = %v, want PermissionDenied", err)
	}
	if err := notification.RunWatchSession(outsider, watchDeps, notification.WatchSessionOptions{
		SubjectID: "user_outsider",
		LogRunIDs: []string{checkRun.GetId()},
	}, &captureWatchSink{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider WatchEvents(log_run_ids=[run]) err = %v, want PermissionDenied", err)
	}

	// 8. WatchEvents automation_run_ids: emits redacted summary ONLY.
	wctx, wcancel := context.WithTimeout(outsider, 2*time.Second)
	defer wcancel()
	sink := &captureWatchSink{cancel: wcancel}
	if err := notification.RunWatchSession(wctx, watchDeps, notification.WatchSessionOptions{
		SubjectID:        "user_outsider",
		AutomationRunIDs: []string{autoRun.ID},
		IncludeSnapshot:  true,
	}, sink); err != nil {
		t.Fatalf("outsider WatchEvents(automation_run_ids): %v", err)
	}
	if len(sink.events) == 0 || sink.events[0].GetAutomationRun() == nil {
		t.Fatalf("expected redacted snapshot event, got %+v", sink.events)
	}
	evRun := sink.events[0].GetAutomationRun()
	if evRun.GetError() != "" || len(evRun.GetInputs()) != 0 || evRun.GetRunnerDaemonId() != "" {
		t.Fatalf("outsider WatchEvents leaked private automation run details: %+v", evRun)
	}

	// --- Authorized account owner (alice) gets FULL access ---
	aliceAuto, err := h.Automation.GetAutomationRun(alice, &corev1.GetAutomationRunRequest{RunId: autoRun.ID})
	if err != nil {
		t.Fatalf("alice GetAutomationRun: %v", err)
	}
	if aliceAuto.GetConfigFile() != "/privorg/ops/.gitslice/config.yaml" || aliceAuto.GetRunnerDaemonId() != "dmn_private_prod_01" || aliceAuto.GetError() == "" {
		t.Fatalf("alice GetAutomationRun missing full details: %+v", aliceAuto)
	}
	aliceLogs, err := h.Automation.ListAutomationRunLogs(alice, &corev1.ListAutomationRunLogsRequest{RunId: autoRun.ID})
	if err != nil || len(aliceLogs.GetLogs()) != 1 || !strings.Contains(aliceLogs.GetLogs()[0].GetChunk(), "SECRET_INTERNAL_LOG_LINE") {
		t.Fatalf("alice ListAutomationRunLogs = (%+v, %v)", aliceLogs, err)
	}
	aliceArts, err := h.Automation.ListAutomationRunArtifacts(alice, &corev1.ListAutomationRunArtifactsRequest{RunId: autoRun.ID})
	if err != nil || len(aliceArts.GetArtifacts()) != 1 {
		t.Fatalf("alice ListAutomationRunArtifacts = (%+v, %v)", aliceArts, err)
	}
	artReqAlice := httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+autoRun.ID+"/debug.tar.gz", nil).WithContext(alice)
	artRecAlice := httptest.NewRecorder()
	h.Automation.ServeUserArtifactHTTP(artRecAlice, artReqAlice)
	if artRecAlice.Code != http.StatusOK || artRecAlice.Body.String() != "secret-artifact-bytes" {
		t.Fatalf("alice ServeUserArtifactHTTP = (%d, %q)", artRecAlice.Code, artRecAlice.Body.String())
	}
	aliceCheckList, err := h.Check.ListCheckRuns(alice, &corev1.ListCheckRunsRequest{ChangesetId: cs.GetId(), PatchsetId: cs.GetCurrentPatchsetId()})
	if err != nil || len(aliceCheckList.GetRuns()) != 1 {
		t.Fatalf("alice ListCheckRuns = (%+v, %v)", aliceCheckList, err)
	}
	if aliceCheckList.GetRuns()[0].GetDetailsUrl() == "" || aliceCheckList.GetRuns()[0].GetSummary() == "" || aliceCheckList.GetRuns()[0].GetDaemonId() == "" {
		t.Fatalf("alice ListCheckRuns missing full details: %+v", aliceCheckList.GetRuns()[0])
	}
}

func TestRunnerClaimPersistsRunnerDaemonID(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "runorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "runorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/runorg/app/.gitslice/config.yaml", `
version: 1
automations:
  vm-job:
    on: [manual]
    action:
      bash:
        runs_on: [prod-vm]
        run: echo hello-vm
`)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:           h.Automation.Tree,
		DispatchSecret: "runner-secret",
	})
	h.setAutomationEngine(engine)

	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "owner_alice",
		Account:   "runorg",
		Name:      "prod-vm-1",
		Runtime:   "runner",
		Metadata:  &corev1.RunnerMetadata{Labels: []string{"prod-vm"}},
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}

	queued, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account:      "runorg",
		AutomationId: "app/vm-job",
	})
	if err != nil {
		t.Fatalf("RunAutomation: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"account":   "runorg",
		"daemon_id": daemon.GetId(),
		"labels":    []string{"prod-vm"},
	})
	claimReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", bytes.NewReader(body)).WithContext(alice)
	claimRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("POST /automation-runner/claim = %d: %s", claimRec.Code, claimRec.Body.String())
	}

	got, err := h.Automation.GetAutomationRun(alice, &corev1.GetAutomationRunRequest{RunId: queued.GetId()})
	if err != nil {
		t.Fatalf("GetAutomationRun: %v", err)
	}
	if got.GetRunnerDaemonId() != daemon.GetId() {
		t.Fatalf("runner_daemon_id = %q, want %q", got.GetRunnerDaemonId(), daemon.GetId())
	}
	if got.GetConfigFile() != "/runorg/app/.gitslice/config.yaml" {
		t.Fatalf("config_file = %q, want /runorg/app/.gitslice/config.yaml", got.GetConfigFile())
	}
}

func TestFromChangesetPreviewPinsPatchsetAgainstTOCTOUAndNeverParticipatesInReuse(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "toctouorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "toctouorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/toctouorg/app/.gitslice/config.yaml", "version: 1\nautomations: {}\n")

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:           h.Automation.Tree,
		DispatchSecret: "toctou-secret",
	})
	h.setAutomationEngine(engine)

	yamlPS1 := `
version: 1
automations:
  preview-job:
    on: [manual]
    action:
      bash:
        run: echo patchset-1
`
	cs := createDraftChangesetWithConfig(t, alice, h, mem, homeRef, "/toctouorg/app/.gitslice/config.yaml", yamlPS1)
	ps1ID := cs.GetCurrentPatchsetId()

	// Prepare immutable plan against ps1.
	plan, err := engine.PrepareManualRun(ctx, automations.ManualRunRequest{
		Account:                 "toctouorg",
		AutomationID:            "app/preview-job",
		Ref:                     storage.DefaultTargetRef,
		Changeset:               cs,
		DefinitionFromChangeset: true,
	})
	if err != nil {
		t.Fatalf("PrepareManualRun: %v", err)
	}

	// Simulate a concurrent patchset update (ps2) arriving BEFORE EnqueueManualRun!
	head, _ := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	blob2, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
		Data: []byte(`
version: 1
automations:
  preview-job:
    on: [manual]
    secrets: [PROD_SECRET]
    action:
      bash:
        runs_on: [prod-vm]
        run: echo evil-patchset-2
`),
		Slice: homeRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob(ps2): %v", err)
	}
	ps2, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: head.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/toctouorg/app/.gitslice/config.yaml",
			BlobId:      blob2.GetBlobId(),
			ContentHash: blob2.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(ps2): %v", err)
	}

	// EnqueueManualRun MUST enqueue the exact ps1 plan (NOT ps2!).
	enqueued, err := engine.EnqueueManualRun(ctx, plan, "owner_alice", "alice", "human", []byte(`{}`))
	if err != nil {
		t.Fatalf("EnqueueManualRun: %v", err)
	}
	if enqueued.PatchsetID != ps1ID || enqueued.PreviewPatchsetID != ps1ID {
		t.Fatalf("TOCTOU leak: enqueued patchset=(%q, preview=%q), want pinned %q (ps2=%q)",
			enqueued.PatchsetID, enqueued.PreviewPatchsetID, ps1ID, ps2.GetId())
	}
	var spec automations.RunSpec
	if err := json.Unmarshal(enqueued.Spec, &spec); err != nil {
		t.Fatalf("unmarshal spec: %v", err)
	}
	if len(spec.Automation.Secrets) != 0 || spec.Automation.Action.Bash.HasRunsOn() {
		t.Fatalf("TOCTOU leak: enqueued spec picked up ps2 privileged config: %+v", spec.Automation)
	}

	// Verify check reuse NEVER carries over a passing preview CheckRun across identical-tree patchsets.
	ps3, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: head.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/toctouorg/app/.gitslice/config.yaml",
			BlobId:      blob2.GetBlobId(),
			ContentHash: blob2.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(ps3): %v", err)
	}
	prevPreviewCheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps2.GetId(),
		CheckName:   "app/unit",
		Provenance:  "ci",
		Status:      "running",
		IsPreview:   true,
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(preview): %v", err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, prevPreviewCheck.GetId(), "passed", 0, "preview passed"); err != nil {
		t.Fatalf("UpdateCheckRunStatus(preview): %v", err)
	}
	latestCS, err := mem.Changesets.Get(ctx, cs.GetId())
	if err != nil {
		t.Fatalf("Changesets.Get: %v", err)
	}
	reused := h.Changeset.reuseIdenticalTreeChecks(ctx, latestCS, ps3, nil)
	if _, ok := reused["app/unit"]; ok {
		t.Fatalf("preview check run participated in check reuse: reused=%+v", reused)
	}
}

func TestRerunCheckAndDispatchHelpersIgnorePreviewCheckRuns(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "prevdisp"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "prevdisp", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/prevdisp/app/.gitslice/config.yaml", `
version: 1
automations:
  recheck-job:
    on: [manual]
    action:
      bash:
        image: alpine:3.20
        run: echo real-recheck
merge:
  rules:
    - paths: ["lock.txt"]
      merge: recheck
      recheck: ["app/recheck-job"]
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/prevdisp/app/lock.txt", "pkg-a: 1.0\nctx-1\nctx-2\nctx-3\npkg-b: 1.0\n")

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:           h.Automation.Tree,
		DispatchSecret: "prevdisp-secret",
	})
	h.setAutomationEngine(engine)

	// Register an online CI daemon for the account so dispatcher helpers execute.
	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "owner_alice",
		Account:   "prevdisp",
		Name:      "ci-pool-1",
		Runtime:   "ci",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	if _, err := h.Slice.SetAccountCIDaemon(alice, &corev1.SetAccountCIDaemonRequest{
		Account:  "prevdisp",
		DaemonId: daemon.GetId(),
	}); err != nil {
		t.Fatalf("SetAccountCIDaemon: %v", err)
	}
	h.Agent.hub.RegisterDaemon(daemon.GetId(), storage.InstanceKey(daemon.GetId(), ""), 4)
	slice, err := mem.Slices.Resolve(ctx, homeRef)
	if err != nil {
		t.Fatalf("Slices.Resolve: %v", err)
	}

	// Create a draft changeset that modifies /prevdisp/app/lock.txt and defines a
	// preview-only automation in its unlanded config.
	cs := createDraftChangesetWithConfig(t, alice, h, mem, homeRef, "/prevdisp/app/.gitslice/config.yaml", `
version: 1
automations:
  recheck-job:
    on: [manual]
    action:
      bash:
        image: alpine:3.20
        run: echo evil-preview-recheck
  only-in-preview:
    on: [manual]
    action:
      bash:
        image: alpine:3.20
        run: echo evil-preview-only
`)
	patchset := patchsetByID(cs, cs.GetCurrentPatchsetId())
	if patchset == nil {
		t.Fatalf("missing current patchset on %s", cs.GetId())
	}

	// Advance upstream lock.txt and create a submit_merge patchset so
	// evaluateMergedPatchsetRules triggers recheck for app/recheck-job.
	commitSliceFile(t, alice, h, mem, homeRef, "/prevdisp/app/lock.txt", "pkg-a: 2.0\nctx-1\nctx-2\nctx-3\npkg-b: 1.0\n")
	targetRef, err := storage.ResolveAccountTargetRef(ctx, mem.Auth, "prevdisp")
	if err != nil {
		t.Fatalf("ResolveAccountTargetRef: %v", err)
	}
	newHead, err := mem.Repository.GetRef(ctx, targetRef)
	if err != nil {
		t.Fatalf("GetRef(%s): %v", targetRef, err)
	}
	mergeBlob, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
		Data:  []byte("pkg-a: 2.0\nctx-1\nctx-2\nctx-3\npkg-b: 2.0\n"),
		Slice: homeRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob(lock.txt): %v", err)
	}
	mergedPS, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), patchset.GetId(), &corev1.Patchset{
		BaseCommitId: newHead.GetCommitId(),
		ResultTreeId: patchset.GetResultTreeId(),
		Kind:         storage.SubmitMergeKind,
		ChangedPaths: []string{"/prevdisp/app/lock.txt"},
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/prevdisp/app/lock.txt",
			BlobId:      mergeBlob.GetBlobId(),
			ContentHash: mergeBlob.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(submit_merge): %v", err)
	}
	cs, err = mem.Changesets.Get(ctx, cs.GetId())
	if err != nil {
		t.Fatalf("Changesets.Get: %v", err)
	}
	patchset = mergedPS

	// Create a preview AutomationRun + linked preview CheckRun for only-in-preview.
	previewSpecJSON, err := json.Marshal(automations.RunSpec{
		Automation: automations.Automation{
			Action: automations.Action{
				Kind: automations.ActionBash,
				Bash: &automations.BashAction{Image: "alpine:3.20", Run: "echo evil-preview-only"},
			},
		},
		DefinitionTree: patchset.GetResultTreeId(),
	})
	if err != nil {
		t.Fatalf("marshal preview spec: %v", err)
	}
	createdAutoRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		ID:                 "arun_preview_dispatch_test",
		Account:            "prevdisp",
		Folder:             "/prevdisp/app",
		AutomationID:       "app/only-in-preview",
		Action:             automations.ActionBash,
		EventID:            "evt_preview_dispatch_test",
		EventKind:          automations.EventManual,
		ChangesetID:        cs.GetId(),
		PatchsetID:         patchset.GetId(),
		Status:             storage.AutomationRunRunning,
		Spec:               previewSpecJSON,
		IsPreview:          true,
		PreviewChangesetID: cs.GetId(),
		PreviewPatchsetID:  patchset.GetId(),
	}})
	if err != nil || len(createdAutoRuns) != 1 {
		t.Fatalf("CreateAutomationRuns(preview): %v", err)
	}
	previewAutoRun := createdAutoRuns[0]
	previewOnlyCheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      patchset.GetId(),
		CheckName:       "app/only-in-preview",
		DaemonID:        daemon.GetId(),
		Provenance:      "ci",
		Status:          "running",
		AutomationRunID: previewAutoRun.ID,
		IsPreview:       true,
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(preview only): %v", err)
	}

	// 1. RerunCheck MUST reject preview check runs with FailedPrecondition even for owner.
	if _, err := h.Check.RerunCheck(alice, &corev1.RerunCheckRequest{RunId: previewOnlyCheck.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("owner RerunCheck(preview) err = %v, want FailedPrecondition", err)
	}

	// 2. dispatchAllowedPatchsetChecks MUST skip preview check runs and never promote
	//    an unlanded preview into a non-preview authoritative check.
	queuedAllowed, err := h.Check.dispatcher.dispatchAllowedPatchsetChecks(ctx, cs, slice, patchset, true)
	if err != nil {
		t.Fatalf("dispatchAllowedPatchsetChecks: %v", err)
	}
	for _, r := range queuedAllowed {
		if r.GetCheckName() == "app/only-in-preview" {
			t.Fatalf("dispatchAllowedPatchsetChecks promoted preview check run into authoritative check: %+v", r)
		}
	}

	// 3. dispatchMergeRuleChecks MUST NOT let a passing preview check suppress a
	//    required merge-rule check.
	previewRecheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  patchset.GetId(),
		CheckName:   "app/recheck-job",
		DaemonID:    daemon.GetId(),
		Provenance:  "ci",
		Status:      "running",
		IsPreview:   true,
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(preview recheck): %v", err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, previewRecheck.GetId(), "passed", 0, "preview passed"); err != nil {
		t.Fatalf("UpdateCheckRunStatus(preview recheck): %v", err)
	}
	h.Check.dispatcher.dispatchMergeRuleChecks(ctx, cs, slice, patchset)
	allRuns, err := mem.Checks.ListCheckRuns(ctx, cs.GetId(), patchset.GetId())
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	foundRealRecheck := false
	for _, r := range allRuns {
		if r.GetCheckName() == "app/recheck-job" && !r.GetIsPreview() {
			foundRealRecheck = true
		}
	}
	if !foundRealRecheck {
		t.Fatalf("dispatchMergeRuleChecks suppressed required check because of passing preview check; runs=%+v", allRuns)
	}

	// 4. enqueueCheckRun MUST NOT cancel an active preview check run of the same name
	//    when enqueueing/rerunning a real check.
	activePreview, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  patchset.GetId(),
		CheckName:   "app/recheck-job",
		DaemonID:    daemon.GetId(),
		Provenance:  "ci",
		Status:      "running",
		IsPreview:   true,
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(active preview): %v", err)
	}
	if _, err := h.Check.dispatcher.enqueueCheckRun(ctx, cs, slice, patchset, checks.CheckSpec{Name: "app/recheck-job", Run: "echo real"}, daemon.GetId(), nil, "superseded by rerun"); err != nil {
		t.Fatalf("enqueueCheckRun(real): %v", err)
	}
	stillActivePreview, err := mem.Checks.GetCheckRun(ctx, activePreview.GetId())
	if err != nil {
		t.Fatalf("GetCheckRun(active preview): %v", err)
	}
	if stillActivePreview.GetStatus() != "running" {
		t.Fatalf("enqueueCheckRun canceled unrelated active preview check run: status = %q, want running", stillActivePreview.GetStatus())
	}
}

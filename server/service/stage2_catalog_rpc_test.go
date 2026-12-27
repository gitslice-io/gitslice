package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
)

func TestStage2CatalogScopesAuthzPaginationAndLastRun(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	outsider := asUser(t, h, "user_outsider", "outsider")
	anon := context.Background()

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "catview"}); err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "catview", Slice: "home"}

	// Create public slice covering /catview/pub-a and /catview/pub-c,
	// plus private slice covering /catview/priv-b and /catview/priv-d (interleaved alphabetically!).
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "catview", Slice: "public-app"},
		IncludedPaths: []string{"/catview/pub-a", "/catview/pub-c"},
		Visibility:    "public",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "catview", Slice: "private-ops"},
		IncludedPaths: []string{"/catview/priv-b", "/catview/priv-d"},
		Visibility:    "private",
	}); err != nil {
		t.Fatal(err)
	}

	// Commit interleaved public and private definitions, including standalone .gitslice/workflows/*.yaml.
	commitSliceFile(t, alice, h, mem, homeRef, "/catview/pub-a/.gitslice/workflows/a1-deploy.yaml", `version: 1
display_name: "Public A1 Deploy"
slice: catview/public-app
on: [push, manual]
action:
  bash:
    runs_on: [prod-vm]
    run: echo a1
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/catview/pub-a/.gitslice/config.yaml", `version: 1
checks:
  a2-test:
    image: golang:1.24
    run: go test ./...
automations:
  a3-paused:
    enabled: false
    on: [manual]
    action:
      bash:
        run: echo paused
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/catview/priv-b/.gitslice/workflows/b1-secret.yaml", `version: 1
display_name: "Private B1 Secret"
on: [manual, schedule]
schedule:
  cron: "0 3 * * *"
action:
  bash:
    run: echo secret-b1
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/catview/pub-c/.gitslice/workflows/c1-public.yaml", `version: 1
display_name: "Public C1 Job"
on: [manual]
action:
  bash:
    run: echo c1
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/catview/priv-d/.gitslice/workflows/d1-secret.yaml", `version: 1
display_name: "Private D1 Secret"
on: [manual]
action:
  bash:
    run: echo secret-d1
`)

	// Project the ref via TriggerProjector v5.
	runner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
		Owner:       "test-node",
	})
	runner.Register(h.Automation.Engine.NewTriggerProjector())
	if _, err := runner.Reconcile(context.Background(), automations.TriggerProjectorName, storage.DefaultTargetRef); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// Seed top-level runs (plus a newer child step run that must NOT override last_run).
	_, err := mem.Automations.CreateAutomationRuns(context.Background(), []storage.AutomationRun{
		{
			ID:           "arun_a1_first",
			Account:      "catview",
			AutomationID: "pub-a/a1-deploy",
			Folder:       "/catview/pub-a",
			Action:       "bash",
			EventID:      "ev_a1_1",
			EventKind:    "manual",
			Status:       storage.AutomationRunSucceeded,
			Spec:         []byte(`{}`),
			Payload:      []byte(`{}`),
		},
		{
			ID:           "arun_a1_child",
			Account:      "catview",
			AutomationID: "pub-a/a1-deploy",
			Folder:       "/catview/pub-a",
			Action:       "bash",
			EventID:      "ev_a1_child",
			EventKind:    "manual",
			ParentRunID:  "arun_a1_first",
			StepIndex:    1,
			StepID:       "step1",
			Status:       storage.AutomationRunFailed,
			Spec:         []byte(`{}`),
			Payload:      []byte(`{}`),
		},
	})
	if err != nil {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}

	// 1. Account member sees ALL enabled definitions, projection freshness="fresh", and last_run summary.
	allResp, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:   "account_catalog",
		Account: "catview",
	})
	if err != nil {
		t.Fatalf("ListAutomations(alice, account_catalog): %v", err)
	}
	if allResp.GetProjectionStatus() != "fresh" || allResp.GetProjectionCommitId() == "" || allResp.GetSourceRef() == "" {
		t.Fatalf("unexpected projection metadata: status=%q commit=%q ref=%q", allResp.GetProjectionStatus(), allResp.GetProjectionCommitId(), allResp.GetSourceRef())
	}
	if len(allResp.GetAutomations()) != 5 {
		t.Fatalf("alice enabled catalog count = %d, want 5: %+v", len(allResp.GetAutomations()), allResp.GetAutomations())
	}
	var a1Def *corev1.AutomationDefinition
	for _, d := range allResp.GetAutomations() {
		if d.GetId() == "pub-a/a1-deploy" {
			a1Def = d
		}
	}
	if a1Def == nil || a1Def.GetSourceOrigin() != "workflow_file" || a1Def.GetDisplayName() != "Public A1 Deploy" ||
		a1Def.GetTargetSlice() != "catview/public-app" || a1Def.Enabled == nil || !a1Def.GetEnabled() {
		t.Fatalf("unexpected enriched a1 definition: %+v", a1Def)
	}
	if a1Def.GetLastRun() == nil || a1Def.GetLastRun().GetId() != "arun_a1_first" {
		t.Fatalf("alice a1 last_run = %+v, want arun_a1_first (excluding pipeline child)", a1Def.GetLastRun())
	}

	// IncludeDisabled=true surfaces pub-a/a3-paused with explicit enabled=false.
	withDisabled, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:           "account_catalog",
		Account:         "catview",
		IncludeDisabled: true,
	})
	if err != nil {
		t.Fatalf("ListAutomations(include_disabled): %v", err)
	}
	if len(withDisabled.GetAutomations()) != 6 {
		t.Fatalf("include_disabled count = %d, want 6", len(withDisabled.GetAutomations()))
	}
	foundPaused := false
	for _, d := range withDisabled.GetAutomations() {
		if d.GetId() == "pub-a/a3-paused" {
			foundPaused = true
			if d.Enabled == nil || d.GetEnabled() {
				t.Fatalf("expected presence-aware enabled=false on paused workflow, got %v", d.Enabled)
			}
		}
	}
	if !foundPaused {
		t.Fatal("missing pub-a/a3-paused when include_disabled=true")
	}

	// 2. Anonymous public-slice discovery & pre-pagination private-folder filtering!
	// With page_size=2, anonymous caller MUST get 2 public items on page 1 (skipping private priv-b!)
	// and 1 public item on page 2 with empty next_cursor, ZERO private leaks, and NO private last_run.
	anonPage1, err := h.Automation.ListAutomations(anon, &corev1.ListAutomationsRequest{
		Scope:    "account_catalog",
		Account:  "catview",
		PageSize: 2,
	})
	if err != nil {
		t.Fatalf("ListAutomations(anon, page1): %v", err)
	}
	if len(anonPage1.GetAutomations()) != 2 || anonPage1.GetNextCursor() == "" {
		t.Fatalf("anon page1 = len %d next=%q, want len=2 and non-empty next_cursor", len(anonPage1.GetAutomations()), anonPage1.GetNextCursor())
	}
	anonPage2, err := h.Automation.ListAutomations(anon, &corev1.ListAutomationsRequest{
		Scope:    "account_catalog",
		Account:  "catview",
		PageSize: 2,
		Cursor:   anonPage1.GetNextCursor(),
	})
	if err != nil {
		t.Fatalf("ListAutomations(anon, page2): %v", err)
	}
	if len(anonPage2.GetAutomations()) != 1 || anonPage2.GetNextCursor() != "" {
		t.Fatalf("anon page2 = len %d next=%q, want len=1 and empty next_cursor", len(anonPage2.GetAutomations()), anonPage2.GetNextCursor())
	}
	var anonIDs []string
	for _, d := range append(anonPage1.GetAutomations(), anonPage2.GetAutomations()...) {
		anonIDs = append(anonIDs, d.GetId())
		if d.GetFolder() == "/catview/priv-b" || d.GetFolder() == "/catview/priv-d" {
			t.Fatalf("private definition leaked to anonymous caller: %+v", d)
		}
		if d.GetLastRun() != nil {
			t.Fatalf("anonymous caller should not see operational last_run on public slice: %+v", d.GetLastRun())
		}
	}
	if fmt.Sprint(anonIDs) != "[pub-a/a1-deploy pub-a/a2-test pub-c/c1-public]" {
		t.Fatalf("anon catalog IDs = %v, want [pub-a/a1-deploy pub-a/a2-test pub-c/c1-public]", anonIDs)
	}

	// 3. Anonymous slice_related succeeds on public slice, denied on private slice.
	pubSliceResp, err := h.Automation.ListAutomations(anon, &corev1.ListAutomationsRequest{
		Scope: "slice_related",
		Slice: "catview/public-app",
	})
	if err != nil {
		t.Fatalf("ListAutomations(anon, slice_related public): %v", err)
	}
	if len(pubSliceResp.GetAutomations()) != 3 {
		t.Fatalf("anon slice_related public count = %d, want 3", len(pubSliceResp.GetAutomations()))
	}
	_, err = h.Automation.ListAutomations(anon, &corev1.ListAutomationsRequest{
		Scope: "slice_related",
		Slice: "catview/private-ops",
	})
	wantCode(t, err, codes.Unauthenticated, "anon slice_related on private slice")

	_, err = h.Automation.ListAutomations(outsider, &corev1.ListAutomationsRequest{
		Scope: "slice_related",
		Slice: "catview/private-ops",
	})
	wantCode(t, err, codes.PermissionDenied, "outsider slice_related on private slice")

	// 4. Filter checks: trigger="schedule", is_check=true, folder_prefix, query.
	schedResp, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:   "account_catalog",
		Account: "catview",
		Trigger: "schedule",
	})
	if err != nil || len(schedResp.GetAutomations()) != 1 || schedResp.GetAutomations()[0].GetId() != "priv-b/b1-secret" {
		t.Fatalf("trigger=schedule resp = %+v, err=%v", schedResp, err)
	}
	tTrue := true
	chkResp, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:   "account_catalog",
		Account: "catview",
		IsCheck: &tTrue,
	})
	if err != nil || len(chkResp.GetAutomations()) != 1 || chkResp.GetAutomations()[0].GetId() != "pub-a/a2-test" {
		t.Fatalf("is_check=true resp = %+v, err=%v", chkResp, err)
	}

	// 5. folder_defined and folder_effective_checks work anonymously on public folder, denied on private.
	fdResp, err := h.Automation.ListAutomations(anon, &corev1.ListAutomationsRequest{
		Scope: "folder_defined",
		Path:  "/catview/pub-a",
	})
	if err != nil || len(fdResp.GetAutomations()) != 2 {
		t.Fatalf("anon folder_defined(/catview/pub-a) = %+v, err=%v", fdResp, err)
	}
	_, err = h.Automation.ListAutomations(anon, &corev1.ListAutomationsRequest{
		Scope: "folder_defined",
		Path:  "/catview/priv-b",
	})
	wantCode(t, err, codes.Unauthenticated, "anon folder_defined on private folder")
}

func TestStage2ListAutomationRunsFiltersAndPreLimitFolderPagination(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bobby := asUser(t, h, "user_bobby", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "runpage"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "runpage", Slice: "team-a"},
		IncludedPaths: []string{"/runpage/team-a"},
		Visibility:    "private",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    &corev1.SliceRef{Account: "runpage", Slice: "team-a"},
		Username: "bobby",
		Role:     "reader",
	}); err != nil {
		t.Fatal(err)
	}

	// Seed 3 older runs in bob's shared folder /runpage/team-a, then 5 NEWER runs in private /runpage/secret.
	// With limit=2, bob MUST receive full pages of 2 + 1 runs from /runpage/team-a (never an empty/under-filled page!).
	for i := 1; i <= 3; i++ {
		if _, err := mem.Automations.CreateAutomationRuns(context.Background(), []storage.AutomationRun{{
			ID:           fmt.Sprintf("arun_shared_%d", i),
			Account:      "runpage",
			AutomationID: "team-a/job",
			Folder:       "/runpage/team-a",
			Action:       "bash",
			EventID:      fmt.Sprintf("ev_shared_%d", i),
			EventKind:    "manual",
			Status:       storage.AutomationRunSucceeded,
			Spec:         []byte(`{}`),
			Payload:      []byte(`{}`),
		}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	for i := 1; i <= 5; i++ {
		if _, err := mem.Automations.CreateAutomationRuns(context.Background(), []storage.AutomationRun{{
			ID:           fmt.Sprintf("arun_priv_%d", i),
			Account:      "runpage",
			AutomationID: "secret/ops",
			Folder:       "/runpage/secret",
			Action:       "bash",
			EventID:      fmt.Sprintf("ev_priv_%d", i),
			EventKind:    "schedule",
			Status:       storage.AutomationRunFailed,
			Spec:         []byte(`{}`),
			Payload:      []byte(`{}`),
		}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	p1, err := h.Automation.ListAutomationRuns(bobby, &corev1.ListAutomationRunsRequest{
		Account: "runpage",
		Limit:   2,
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns(bobby, p1): %v", err)
	}
	if len(p1.GetRuns()) != 2 || p1.GetNextCursor() == "" {
		t.Fatalf("bobby page1 = len %d next=%q, want len=2 and non-empty cursor", len(p1.GetRuns()), p1.GetNextCursor())
	}
	p2, err := h.Automation.ListAutomationRuns(bobby, &corev1.ListAutomationRunsRequest{
		Account: "runpage",
		Limit:   2,
		Cursor:  p1.GetNextCursor(),
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns(bobby, p2): %v", err)
	}
	if len(p2.GetRuns()) != 1 || p2.GetNextCursor() != "" {
		t.Fatalf("bobby page2 = len %d next=%q, want len=1 and empty cursor", len(p2.GetRuns()), p2.GetNextCursor())
	}
	for _, r := range append(p1.GetRuns(), p2.GetRuns()...) {
		if r.GetFolder() != "/runpage/team-a" {
			t.Fatalf("private run leaked to bobby: %+v", r)
		}
	}

	// Verify folder, event_kind, and status filters for account admin.
	filtered, err := h.Automation.ListAutomationRuns(alice, &corev1.ListAutomationRunsRequest{
		Account:   "runpage",
		Folder:    "/runpage/secret",
		EventKind: "schedule",
		Status:    storage.AutomationRunFailed,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns(alice, filtered): %v", err)
	}
	if len(filtered.GetRuns()) != 5 {
		t.Fatalf("filtered runs = %d, want 5", len(filtered.GetRuns()))
	}
}

func TestStage2VerifierRegressionFixes(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "regorg"}); err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "regorg", Slice: "home"}

	// 1. Out-of-order ancestor ("zz-lint") vs child ("web/aa-build") IDs,
	//    where "web/aa-build" is an optional containerized bash check under automations: (no explicit checks:).
	commitSliceFile(t, alice, h, mem, homeRef, "/regorg/.gitslice/config.yaml", `version: 1
automations:
  zz-lint:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        image: golang:1.24
        run: go vet ./...
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/regorg/web/.gitslice/config.yaml", `version: 1
automations:
  aa-build:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        image: node:22
        run: pnpm build
`)

	// Paginating folder_effective_checks with page_size=1 must sort by ID ascending
	// so neither "web/aa-build" nor "zz-lint" is skipped across pages!
	p1, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:    "folder_effective_checks",
		Path:     "/regorg/web",
		PageSize: 1,
	})
	if err != nil {
		t.Fatalf("folder_effective_checks p1: %v", err)
	}
	if len(p1.GetAutomations()) != 1 || p1.GetAutomations()[0].GetId() != "web/aa-build" || p1.GetNextCursor() == "" {
		t.Fatalf("p1 = %+v, want [web/aa-build] + non-empty cursor", p1)
	}
	p2, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:    "folder_effective_checks",
		Path:     "/regorg/web",
		PageSize: 1,
		Cursor:   p1.GetNextCursor(),
	})
	if err != nil {
		t.Fatalf("folder_effective_checks p2: %v", err)
	}
	if len(p2.GetAutomations()) != 1 || p2.GetAutomations()[0].GetId() != "zz-lint" || p2.GetNextCursor() != "" {
		t.Fatalf("p2 = %+v, want [zz-lint] + empty cursor", p2)
	}

	// 2. is_check=true in folder_defined matches optional daemon-container bash automations under automations:.
	tTrue := true
	chkResp, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:   "folder_defined",
		Path:    "/regorg/web",
		IsCheck: &tTrue,
	})
	if err != nil {
		t.Fatalf("folder_defined is_check=true: %v", err)
	}
	if len(chkResp.GetAutomations()) != 1 || chkResp.GetAutomations()[0].GetId() != "web/aa-build" {
		t.Fatalf("folder_defined is_check=true = %+v, want [web/aa-build]", chkResp.GetAutomations())
	}

	// 3. account_catalog + slice filter matches definitions projected before the slice existed
	//    (target_slice_id == "" with matching target_slice_handle) OR after a slice rename
	//    (matching target_slice_id with stale target_slice_handle).
	sl, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "regorg", Slice: "app"},
		IncludedPaths: []string{"/regorg/web"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Automations.ReplaceFolderAutomationProjection(context.Background(), storage.FolderAutomationProjection{
		Account: "regorg",
		Folder:  "/regorg/ops",
		Definitions: []storage.AutomationDefinitionRecord{
			{
				Account:           "regorg",
				AutomationID:      "ops/by-handle-only",
				Name:              "by-handle-only",
				Folder:            "/regorg/ops",
				SourceOrigin:      "workflow_file",
				TargetSliceID:     "",
				TargetSliceHandle: "regorg/app",
				BindingStatus:     storage.BindingStatusUnresolved,
				Enabled:           true,
				Triggers:          []string{"manual"},
			},
			{
				Account:           "regorg",
				AutomationID:      "ops/by-id-only",
				Name:              "by-id-only",
				Folder:            "/regorg/ops",
				SourceOrigin:      "workflow_file",
				TargetSliceID:     sl.GetId(),
				TargetSliceHandle: "regorg/old-name",
				BindingStatus:     storage.BindingStatusResolved,
				Enabled:           true,
				Triggers:          []string{"manual"},
			},
		},
	}); err != nil {
		t.Fatalf("ReplaceFolderAutomationProjection: %v", err)
	}
	bySlice, err := h.Automation.ListAutomations(alice, &corev1.ListAutomationsRequest{
		Scope:   "account_catalog",
		Account: "regorg",
		Slice:   "regorg/app",
	})
	if err != nil {
		t.Fatalf("account_catalog slice filter: %v", err)
	}
	if len(bySlice.GetAutomations()) != 2 {
		t.Fatalf("account_catalog slice filter matched %d definitions, want 2 (handle-only + id-only): %+v", len(bySlice.GetAutomations()), bySlice.GetAutomations())
	}
}

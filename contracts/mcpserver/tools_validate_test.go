package mcpserver

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestValidateChangeset_DryRunConfigsAndLegacyRejected(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-head"] = map[string][]byte{
		"/acme/app/.gitslice/config.yaml": []byte("version: 2\nchecks:\n  unit:\n    required: true\n    runs_on: hosted\n    run: go test ./...\n"),
	}
	b := f.backend()

	// 1. Valid unified v2 .gitslice/config.yaml and standalone .gitslice/workflows/deploy.yaml dry-run.
	validRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"edits": []map[string]any{
			{"op": "write", "path": ".gitslice/config.yaml", "content": "version: 2\nowners:\n  - paths: ['**']\n    owners: ['alice']\nmerge:\n  - paths: ['go.sum']\n    merge: union\nhooks:\n  - name: fmt\n    events: [pre-create]\n    run: gofmt -l .\nagent:\n  guides:\n    - AGENTS.md\nservices:\n  postgres:\n    image: postgres:16\nchecks:\n  unit:\n    runs_on: hosted\n    run: go test ./...\n"},
			{"op": "write", "path": ".gitslice/workflows/deploy.yaml", "content": "version: 2\non: [changeset.submitted]\nruns_on: hosted\nbash:\n  run: echo deploy\n"},
		},
	}))
	if err != nil {
		t.Fatalf("validateChangeset valid dry-run failed: %v", err)
	}
	out := validRes.(map[string]any)
	if out["mode"] != "dry_run" || out["valid"] != true {
		t.Fatalf("expected valid dry_run, got %+v", out)
	}
	cfg := out["config_validation"].(map[string]any)
	if cfg["valid"] != true || cfg["schema_version"] != "v2" || cfg["error_count"] != 0 || len(cfg["files"].([]map[string]any)) != 2 {
		t.Fatalf("unexpected config_validation: %+v", cfg)
	}
	foundConfigKind := false
	foundWorkflowKind := false
	for _, fr := range cfg["files"].([]map[string]any) {
		if fr["path"] == "/acme/app/.gitslice/config.yaml" && fr["kind"] == "config" && fr["valid"] == true {
			foundConfigKind = true
		}
		if fr["path"] == "/acme/app/.gitslice/workflows/deploy.yaml" && fr["kind"] == "workflow" && fr["valid"] == true {
			foundWorkflowKind = true
		}
	}
	if !foundConfigKind || !foundWorkflowKind {
		t.Fatalf("expected validated config and workflow entries, got %+v", cfg["files"])
	}
	// Must never mutate server state or upload blobs.
	if len(f.createCalls) != 0 || len(f.updateCalls) != 0 || len(f.uploadedBlobs) != 0 {
		t.Fatalf("dry-run validate mutated state: creates=%d updates=%d blobs=%d", len(f.createCalls), len(f.updateCalls), len(f.uploadedBlobs))
	}

	// 1b. Invalid unified .gitslice/config.yaml with unknown top-level key is caught.
	badUnifiedRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"edits": []map[string]any{
			{"op": "write", "path": ".gitslice/config.yaml", "content": "version: 2\nbogus_section: true\n"},
		},
	}))
	if err != nil {
		t.Fatalf("validateChangeset invalid config.yaml failed: %v", err)
	}
	out = badUnifiedRes.(map[string]any)
	if out["valid"] != false {
		t.Fatalf("expected valid=false for invalid config.yaml, got %+v", out)
	}
	cfg = out["config_validation"].(map[string]any)
	issues := cfg["issues"].([]map[string]any)
	if len(issues) == 0 || issues[0]["code"] != "unknown_field" || issues[0]["kind"] != "config" {
		t.Fatalf("expected unknown_field issue on config.yaml, got %+v", issues)
	}

	// 1c. Legacy standalone .gitslice/owners.yaml and retired .gitslice/automations/deploy.yaml are rejected as unsupported_config.
	for _, legacyPath := range []string{".gitslice/owners.yaml", ".gitslice/automations/deploy.yaml"} {
		legacyRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
			"edits": []map[string]any{
				{"op": "write", "path": legacyPath, "content": "version: 1\nowners: []\n"},
			},
		}))
		if err != nil {
			t.Fatalf("validateChangeset legacy %s failed: %v", legacyPath, err)
		}
		out = legacyRes.(map[string]any)
		if out["valid"] != false {
			t.Fatalf("expected valid=false for legacy %s, got %+v", legacyPath, out)
		}
		legacyIssues := out["config_validation"].(map[string]any)["issues"].([]map[string]any)
		if len(legacyIssues) == 0 || legacyIssues[0]["code"] != "unsupported_config" {
			t.Fatalf("expected unsupported_config issue on legacy %s, got %+v", legacyPath, legacyIssues)
		}
	}

	// 2. Invalid config.yaml via op: "patch" dry-run catches unknown field without mutating server state.
	invalidRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"edits": []map[string]any{
			{
				"op":   "patch",
				"path": ".gitslice/config.yaml",
				"replacements": []map[string]any{
					{"old_text": "required: true", "new_text": "required: true\n    bogus_key: 123"},
				},
			},
		},
	}))
	if err != nil {
		t.Fatalf("validateChangeset invalid patch dry-run returned error: %v", err)
	}
	out = invalidRes.(map[string]any)
	if out["valid"] != false {
		t.Fatalf("expected valid=false for invalid config.yaml, got %+v", out)
	}
	cfg = out["config_validation"].(map[string]any)
	if cfg["valid"] != false || cfg["error_count"].(int) == 0 {
		t.Fatalf("expected config_validation errors, got %+v", cfg)
	}
	issues = cfg["issues"].([]map[string]any)
	if len(issues) == 0 || issues[0]["code"] != "unknown_field" || issues[0]["kind"] != "config" {
		t.Fatalf("expected unknown_field issue on config.yaml, got %+v", issues)
	}
	if len(f.uploadedBlobs) != 0 {
		t.Fatalf("dry-run patch must not upload blobs")
	}

	// 3. Retired v1 automations section in config.yaml is rejected as unknown_field.
	retiredRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"edits": []map[string]any{
			{
				"op":      "write",
				"path":    ".gitslice/config.yaml",
				"content": "version: 2\nautomations:\n  ci:\n    on: [push]\n",
			},
		},
	}))
	if err != nil {
		t.Fatalf("retired automations validate failed: %v", err)
	}
	out = retiredRes.(map[string]any)
	if out["valid"] != false {
		t.Fatalf("expected valid=false for retired automations section, got %+v", out)
	}
	retiredIssues := out["config_validation"].(map[string]any)["issues"].([]map[string]any)
	foundUnknown := false
	for _, iss := range retiredIssues {
		if iss["code"] == "unknown_field" {
			foundUnknown = true
		}
	}
	if !foundUnknown {
		t.Fatalf("expected unknown_field issue, got %+v", retiredIssues)
	}
}

func TestValidateChangeset_PathBoundsOverlapsAndEditErrors(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-head"] = map[string][]byte{
		"/acme/app/src/main.go": []byte("package main\n"),
	}
	f.openList = []*corev1.Changeset{
		{
			Id:            "cs_other9999999",
			Title:         "Refactor main",
			Author:        "bob",
			Status:        "draft",
			AffectedPaths: []string{"/acme/app/src/main.go"},
		},
	}
	b := f.backend()

	// 1. Out-of-slice path + overlap against open draft changeset.
	res, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"edits": []map[string]any{
			{"op": "write", "path": "src/main.go", "content": "package main\nfunc main() {}\n"},
			{"op": "write", "path": "/other/repo/escape.go", "content": "nope"},
		},
	}))
	if err != nil {
		t.Fatalf("validateChangeset failed: %v", err)
	}
	out := res.(map[string]any)
	if out["valid"] != false {
		t.Fatalf("expected valid=false when path is outside slice, got %+v", out)
	}
	bounds := out["path_bounds"].(map[string]any)
	if bounds["valid"] != false {
		t.Fatalf("expected path_bounds.valid=false, got %+v", bounds)
	}
	violations := bounds["violations"].([]map[string]any)
	if len(violations) != 1 || violations[0]["code"] != "outside_slice_bounds" || violations[0]["path"] != "/other/repo/escape.go" {
		t.Fatalf("unexpected path_bounds violations: %+v", violations)
	}
	overlaps := out["overlaps"].([]map[string]any)
	if len(overlaps) != 1 {
		t.Fatalf("expected 1 overlap (draft changeset), got %d: %+v", len(overlaps), overlaps)
	}
	if overlaps[0]["kind"] != "changeset" || overlaps[0]["id"] != "cs_other9999999" {
		t.Fatalf("unexpected overlap entry: %+v", overlaps[0])
	}

	// 2. Dry-run patch mismatch records edit_errors and still reports overlaps.
	patchErrRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"edits": []map[string]any{
			{"op": "patch", "path": "src/main.go", "replacements": []map[string]any{{"old_text": "NOT_THERE", "new_text": "x"}}},
		},
	}))
	if err != nil {
		t.Fatalf("validateChangeset dry-run patch error returned unexpected Go error: %v", err)
	}
	out = patchErrRes.(map[string]any)
	if out["valid"] != false {
		t.Fatalf("expected valid=false on dry-run patch failure")
	}
	editErrs := out["edit_errors"].([]map[string]any)
	if len(editErrs) != 1 || editErrs[0]["code"] != "patch_not_found" {
		t.Fatalf("expected patch_not_found in edit_errors, got %+v", editErrs)
	}
	if len(out["overlaps"].([]map[string]any)) != 1 {
		t.Fatalf("expected overlaps even when dry-run patch failed, got %+v", out["overlaps"])
	}
}

func TestValidateChangeset_ExistingChangesetReadinessAndOverlayDryRun(t *testing.T) {
	f := newFakeChangesetMCP()
	f.treeFiles["tree-ps1"] = map[string][]byte{
		"/acme/app/.gitslice/config.yaml": []byte("version: 2\nchecks:\n  unit:\n    required: true\n    runs_on: hosted\n    run: go test ./...\n"),
		"/acme/app/main.go":               []byte("package main\n"),
	}
	cs := &corev1.Changeset{
		Id:                  "cs_existing1234",
		AuthoringSlice:      &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:        "commit-head",
		Title:               "Existing draft",
		Status:              "draft",
		CurrentPatchsetId:   "ps_1",
		SubmitBlockedReason: `required check "lint" has no result`,
		AffectedPaths:       []string{"/acme/app/.gitslice/config.yaml", "/acme/app/main.go"},
		ApprovalStatus: &corev1.ApprovalStatus{
			Satisfied: false,
			Requirements: []*corev1.ApprovalRequirement{{
				Kind:      "slice_approvals",
				Satisfied: false,
				Required:  1,
				Current:   0,
				Label:     "Slice approvals",
			}},
		},
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_1",
			Number:       1,
			BaseCommitId: "commit-head",
			ResultTreeId: "tree-ps1",
			ChangedPaths: []string{"/acme/app/.gitslice/config.yaml", "/acme/app/main.go"},
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/app/.gitslice/config.yaml", BlobId: "b1"},
				{Op: "upsert", Path: "/acme/app/main.go", BlobId: "b2"},
			},
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks:    []string{"unit", "lint"},
				RequiredApprovals: 1,
			},
			Conflicts: []*corev1.PatchsetConflict{{
				Path:          "/acme/app/main.go",
				ConflictClass: "modify_modify",
			}},
		}},
	}
	f.changesets[cs.Id] = cs
	// Also put self in openList to verify self-exclusion from overlaps!
	f.openList = []*corev1.Changeset{cs}
	f.checkVerdicts[cs.Id] = []*corev1.CheckVerdict{
		{PatchsetId: "ps_1", CheckKey: "unit", Status: "passed", Required: true},
	}
	b := f.backend()

	// 1. Existing changeset blocked by approvals, missing lint check, conflict, and submit_blocked_reason.
	res, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": cs.Id,
	}))
	if err != nil {
		t.Fatalf("validateChangeset existing failed: %v", err)
	}
	out := res.(map[string]any)
	if out["mode"] != "changeset" || out["valid"] != true {
		t.Fatalf("expected structurally valid existing changeset, got %+v", out)
	}
	if len(out["overlaps"].([]map[string]any)) != 0 {
		t.Fatalf("expected self excluded from overlaps, got %+v", out["overlaps"])
	}
	if out["submit_blocked_reason"] != `required check "lint" has no result` {
		t.Fatalf("missing top-level submit_blocked_reason: %+v", out)
	}
	readiness := out["readiness"].(map[string]any)
	if readiness["submit_ready"] != false {
		t.Fatalf("expected submit_ready=false, got %+v", readiness)
	}
	if readiness["approvals"].(map[string]any)["satisfied"] != false {
		t.Fatalf("expected approvals.satisfied=false, got %+v", readiness["approvals"])
	}
	checksMap := readiness["checks"].(map[string]any)
	missing := checksMap["missing_required"].([]map[string]any)
	if len(missing) != 1 || missing[0]["name"] != "lint" || missing[0]["status"] != "missing" {
		t.Fatalf("expected lint missing_required, got %+v", missing)
	}
	conflicts := readiness["conflicts"].([]map[string]any)
	if len(conflicts) != 1 || conflicts[0]["path"] != "/acme/app/main.go" {
		t.Fatalf("expected conflict on main.go, got %+v", conflicts)
	}

	// 2. Once approvals satisfied, lint passed, conflict cleared, and blocked reason empty -> submit_ready: true!
	cs.SubmitBlockedReason = ""
	cs.ApprovalStatus.Satisfied = true
	cs.ApprovalStatus.Requirements[0].Satisfied = true
	cs.ApprovalStatus.Requirements[0].Current = 1
	cs.Approvals = []*corev1.ChangesetApproval{{PatchsetId: "ps_1", Username: "alice"}}
	cs.Patchsets[0].Conflicts = nil
	f.checkVerdicts[cs.Id] = append(f.checkVerdicts[cs.Id], &corev1.CheckVerdict{PatchsetId: "ps_1", CheckKey: "lint", Status: "passed", Required: true})

	readyRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": cs.Id,
	}))
	if err != nil {
		t.Fatalf("validateChangeset ready failed: %v", err)
	}
	readyOut := readyRes.(map[string]any)
	readyMap := readyOut["readiness"].(map[string]any)
	if readyMap["submit_ready"] != true {
		t.Fatalf("expected submit_ready=true, got %+v", readyMap)
	}
	if readyMap["approvals"].(map[string]any)["count"] != 1 {
		t.Fatalf("expected approvals.count=1, got %+v", readyMap["approvals"])
	}

	// 3. Combined existing changeset + dry-run overlay edit introducing bad config reports valid=false without mutating server.
	overlayRes, err := b.validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": cs.Id,
		"edits": []map[string]any{
			{
				"op":   "patch",
				"path": ".gitslice/config.yaml",
				"replacements": []map[string]any{
					{"old_text": "required: true", "new_text": "unknown_flag: true"},
				},
			},
		},
	}))
	if err != nil {
		t.Fatalf("validateChangeset overlay dry-run failed: %v", err)
	}
	overlayOut := overlayRes.(map[string]any)
	if overlayOut["mode"] != "changeset_overlay_dry_run" || overlayOut["valid"] != false {
		t.Fatalf("expected invalid changeset_overlay_dry_run, got %+v", overlayOut)
	}
	if overlayOut["readiness"].(map[string]any)["submit_ready"] != false {
		t.Fatalf("expected submit_ready=false when overlay introduces config error")
	}
	if len(f.updateCalls) != 0 || len(f.uploadedBlobs) != 0 {
		t.Fatalf("overlay dry-run must not mutate server state")
	}
}

func TestValidateChangeset_RequiresTarget(t *testing.T) {
	f := newFakeChangesetMCP()
	_, err := f.backend().validateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{}))
	requireUserErrCode(t, err, "target_required")
}

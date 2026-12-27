package postgres

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestMigration0116SliceWorkflowBindingsValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	pg := findMigration(loadMigrationsFor(defaultDialect), "0116_slice_workflow_bindings.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"automation_slice_grants",
		"defining_folder",
		"target_slice_id",
		"target_slice_version",
		"checkout_scope_hash",
		"approved_by",
		"approved_at",
		"revoked_at",
		"target_slice_handle",
		"checkout_prefixes_json",
		"pinned_commit_id",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres 0116_slice_workflow_bindings.sql missing %q:\n%s", want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0116_slice_workflow_bindings.sql")
	if len(my.statements) == 0 {
		t.Fatal("mysql 0116_slice_workflow_bindings.sql has no statements")
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"automation_slice_grants",
		"COLLATE=utf8mb4_bin",
		"DATETIME(6)",
		"KEY idx_automation_slice_grants_active",
		"KEY idx_automation_slice_grants_slice",
		"target_slice_id",
		"target_slice_handle",
		"target_slice_version",
		"checkout_prefixes_json",
		"checkout_scope_hash",
		"pinned_commit_id",
	} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql 0116_slice_workflow_bindings.sql missing %q:\n%s", want, myJoined)
		}
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql 0116 statement %d is comment-only: %q", i, stmt)
		}
		upper := strings.ToUpper(strings.Join(sqlLines, " "))
		for _, forbidden := range []string{
			"CREATE INDEX IF NOT EXISTS",
			"TEXT DEFAULT",
			"LONGTEXT DEFAULT",
			"GENERATED ALWAYS",
			" WHERE ",
		} {
			if strings.Contains(upper, forbidden) {
				t.Fatalf("mysql 0116 statement %d uses forbidden %q:\n%s", i, forbidden, stmt)
			}
		}
	}
}

func TestPostgresSliceGrantsAndClaimTimeRevalidation(t *testing.T) {
	ctx, store := newPostgresTestStore(t)
	account := "acme"
	adminID := "user_admin_s4"

	sl, err := store.Slices().Create(ctx, adminID, &corev1.SliceRef{Account: account, Slice: "checkout"}, []string{"/acme/services/checkout"}, "private", 0)
	if err != nil {
		t.Fatalf("Create slice: %v", err)
	}
	scopeHash := "hash_v1_scope"
	grant, err := store.Automations().UpsertAutomationSliceGrant(ctx, storage.AutomationSliceGrant{
		Account:            account,
		AutomationID:       "ops/deploy-checkout",
		DefiningFolder:     "/acme/ops",
		TargetSliceID:      sl.GetId(),
		TargetSliceVersion: sl.GetDefinition().GetVersion(),
		CheckoutScopeHash:  scopeHash,
		ApprovedBy:         adminID,
	})
	if err != nil {
		t.Fatalf("UpsertAutomationSliceGrant: %v", err)
	}
	if !grant.IsActive() || grant.ApprovedBy != adminID {
		t.Fatalf("unexpected grant: %+v", grant)
	}

	// Create a privileged cross-folder run and verify claim succeeds while grant is active.
	specBytes, _ := json.Marshal(map[string]any{
		"name": "deploy-checkout",
		"slice_binding": map[string]any{
			"trigger_slice_id":     sl.GetId(),
			"trigger_slice_handle": "acme/checkout",
			"requires_admin_grant": true,
		},
	})
	created, err := store.Automations().CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:            account,
		AutomationID:       "ops/deploy-checkout",
		Folder:             "/acme/ops",
		Action:             "bash",
		EventID:            "ev_s4_ok",
		EventKind:          "push",
		RunsOn:             "prod-vm",
		TargetSliceID:      sl.GetId(),
		TargetSliceHandle:  "acme/checkout",
		TargetSliceVersion: sl.GetDefinition().GetVersion(),
		CheckoutPrefixes:   []string{"/acme/services/checkout"},
		CheckoutScopeHash:  scopeHash,
		PinnedCommitID:     "sha256:pinned1",
		Spec:               specBytes,
		Payload:            []byte(`{}`),
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v, len=%d", err, len(created))
	}
	if created[0].TargetSliceID != sl.GetId() || created[0].PinnedCommitID != "sha256:pinned1" || len(created[0].CheckoutPrefixes) != 1 {
		t.Fatalf("persisted run provenance mismatch: %+v", created[0])
	}
	claimed, err := store.Automations().ClaimAutomationRunForRunner(ctx, created[0].ID, time.Minute, "agent_runner1")
	if err != nil || claimed.Status != storage.AutomationRunRunning {
		t.Fatalf("ClaimAutomationRunForRunner(valid): %v, run=%+v", err, claimed)
	}

	// Enqueue second run, then revoke grant BEFORE claim -> must fail closed!
	created2, err := store.Automations().CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:            account,
		AutomationID:       "ops/deploy-checkout",
		Folder:             "/acme/ops",
		Action:             "bash",
		EventID:            "ev_s4_revoked",
		EventKind:          "push",
		RunsOn:             "prod-vm",
		TargetSliceID:      sl.GetId(),
		TargetSliceHandle:  "acme/checkout",
		TargetSliceVersion: sl.GetDefinition().GetVersion(),
		CheckoutPrefixes:   []string{"/acme/services/checkout"},
		CheckoutScopeHash:  scopeHash,
		PinnedCommitID:     "sha256:pinned2",
		Spec:               specBytes,
		Payload:            []byte(`{}`),
	}})
	if err != nil || len(created2) != 1 {
		t.Fatalf("CreateAutomationRuns(2): %v", err)
	}
	revokedCount, err := store.Automations().RevokeAutomationSliceGrants(ctx, storage.AutomationSliceGrantFilter{
		Account:      account,
		AutomationID: "ops/deploy-checkout",
	})
	if err != nil || revokedCount != 1 {
		t.Fatalf("RevokeAutomationSliceGrants: count=%d err=%v", revokedCount, err)
	}
	if _, err := store.Automations().ClaimAutomationRunForRunner(ctx, created2[0].ID, time.Minute, "agent_runner1"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("ClaimAutomationRunForRunner(revoked) err = %v, want ErrUnauthorized", err)
	}
	erroredRun, err := store.Automations().GetAutomationRun(ctx, created2[0].ID)
	if err != nil || erroredRun.Status != storage.AutomationRunErrored || !strings.Contains(erroredRun.Error, "revoked") {
		t.Fatalf("expected run transitioned to errored on revocation, got %+v (err=%v)", erroredRun, err)
	}

	// Re-approve grant for v1, enqueue run 3, then mutate slice (bumping version to v2) -> must fail closed!
	if _, err := store.Automations().UpsertAutomationSliceGrant(ctx, storage.AutomationSliceGrant{
		Account:            account,
		AutomationID:       "ops/deploy-checkout",
		DefiningFolder:     "/acme/ops",
		TargetSliceID:      sl.GetId(),
		TargetSliceVersion: sl.GetDefinition().GetVersion(),
		CheckoutScopeHash:  scopeHash,
		ApprovedBy:         adminID,
	}); err != nil {
		t.Fatalf("re-approve grant: %v", err)
	}
	created3, err := store.Automations().CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:            account,
		AutomationID:       "ops/deploy-checkout",
		Folder:             "/acme/ops",
		Action:             "bash",
		EventID:            "ev_s4_mutated",
		EventKind:          "push",
		RunsOn:             "prod-vm",
		TargetSliceID:      sl.GetId(),
		TargetSliceHandle:  "acme/checkout",
		TargetSliceVersion: sl.GetDefinition().GetVersion(),
		CheckoutPrefixes:   []string{"/acme/services/checkout"},
		CheckoutScopeHash:  scopeHash,
		PinnedCommitID:     "sha256:pinned3",
		Spec:               specBytes,
		Payload:            []byte(`{}`),
	}})
	if err != nil || len(created3) != 1 {
		t.Fatalf("CreateAutomationRuns(3): %v", err)
	}
	if _, err := store.Slices().UpdateDefinition(ctx, adminID, sl.GetId(), sl.GetDefinitionHash(), &corev1.SliceDefinition{
		Visibility:    "private",
		IncludedPaths: []string{"/acme/services/checkout", "/acme/lib/payments"},
	}); err != nil {
		t.Fatalf("UpdateDefinition: %v", err)
	}
	if _, err := store.Automations().ClaimAutomationRunForRunner(ctx, created3[0].ID, time.Minute, "agent_runner1"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("ClaimAutomationRunForRunner(mutated slice) err = %v, want ErrUnauthorized", err)
	}
	erroredRun3, err := store.Automations().GetAutomationRun(ctx, created3[0].ID)
	if err != nil || erroredRun3.Status != storage.AutomationRunErrored || !strings.Contains(erroredRun3.Error, "version changed") {
		t.Fatalf("expected run transitioned to errored on version change, got %+v (err=%v)", erroredRun3, err)
	}
}

func TestStage4RunSpecRequiresSliceGrantFailsClosed(t *testing.T) {
	if req, err := runSpecRequiresSliceGrant([]byte(`{not valid json`)); !req || err == nil {
		t.Fatalf("expected malformed spec to fail closed (req=true, err!=nil), got req=%v err=%v", req, err)
	}
	if req, err := runSpecRequiresSliceGrant([]byte(`{"slice_binding":{"requires_admin_grant":true}}`)); !req || err != nil {
		t.Fatalf("expected requires_admin_grant=true -> (true, nil), got req=%v err=%v", req, err)
	}
	if req, err := runSpecRequiresSliceGrant([]byte(`{"slice_binding":{"requires_admin_grant":false}}`)); req || err != nil {
		t.Fatalf("expected requires_admin_grant=false -> (false, nil), got req=%v err=%v", req, err)
	}
	if req, err := runSpecRequiresSliceGrant(nil); req || err != nil {
		t.Fatalf("expected empty spec -> (false, nil), got req=%v err=%v", req, err)
	}
}

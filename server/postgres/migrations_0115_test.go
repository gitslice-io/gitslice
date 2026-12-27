package postgres

import (
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func TestMigration0115WorkflowCatalogValidForPostgresAndMySQL(t *testing.T) {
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

	pg := findMigration(loadMigrationsFor(defaultDialect), "0115_workflow_catalog.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"automation_definitions",
		"automation_definition_triggers",
		"automation_definition_checks",
		"automation_definition_problems",
		"idx_automation_runs_top_level_account",
		"idx_automation_runs_top_level_auto",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres 0115_workflow_catalog.sql missing %q:\n%s", want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0115_workflow_catalog.sql")
	if len(my.statements) == 0 {
		t.Fatal("mysql 0115_workflow_catalog.sql has no statements")
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"MODIFY COLUMN automation_id VARCHAR(255) NOT NULL",
		"MODIFY COLUMN folder VARCHAR(512) NOT NULL",
		"automation_definitions",
		"automation_definition_triggers",
		"automation_definition_checks",
		"automation_definition_problems",
		"COLLATE=utf8mb4_bin",
		"DATETIME(6)",
	} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql 0115_workflow_catalog.sql missing %q:\n%s", want, myJoined)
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
			t.Fatalf("mysql 0115 statement %d is comment-only: %q", i, stmt)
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
				t.Fatalf("mysql 0115 statement %d uses forbidden %q:\n%s", i, forbidden, stmt)
			}
		}
	}
}

func TestPostgresReplaceFolderAutomationProjectionAndCatalogQueries(t *testing.T) {
	ctx, store := newPostgresTestStore(t)
	account := "acme"
	folder := "/" + account + "/ops"
	now := time.Now().UTC().Truncate(time.Microsecond)
	initialNextFire := now.Add(30 * time.Minute)

	// 1. Atomic initial projection inserts definitions, triggers, checks, problems, schedules, and webhooks.
	if err := store.Automations().ReplaceFolderAutomationProjection(ctx, storage.FolderAutomationProjection{
		Account: account,
		Folder:  folder,
		Definitions: []storage.AutomationDefinitionRecord{
			{
				Account:           account,
				AutomationID:      "ops/deploy",
				Name:              "deploy",
				Folder:            folder,
				ConfigFile:        folder + "/.gitslice/workflows/deploy.yaml",
				SourceOrigin:      "workflow_file",
				DisplayName:       "Deploy Prod",
				Description:       "Deploy service",
				TargetSliceHandle: account + "/web",
				BindingStatus:     storage.BindingStatusUnresolved,
				ActionKind:        "bash",
				RunsOn:            []string{"prod-vm"},
				HasManual:         true,
				HasSchedule:       true,
				CronExpr:          "0 * * * *",
				Timezone:          "UTC",
				Enabled:           true,
				SourceRef:         storage.DefaultTargetRef,
				DefinitionCommit:  "sha256:c1",
				ConfigHash:        "h1",
				Triggers:          []string{"manual", "schedule"},
			},
			{
				Account:          account,
				AutomationID:     "ops/unit",
				Name:             "unit",
				Folder:           folder,
				ConfigFile:       folder + "/.gitslice/config.yaml",
				SourceOrigin:     "checks",
				ActionKind:       "bash",
				IsCheckProducer:  true,
				IsRequired:       true,
				Enabled:          true,
				SourceRef:        storage.DefaultTargetRef,
				DefinitionCommit: "sha256:c1",
				ConfigHash:       "h2",
				Triggers:         []string{"changeset.created", "changeset.updated"},
				Checks: []storage.AutomationDefinitionCheck{
					{Account: account, AutomationID: "ops/unit", Folder: folder, CheckName: "ops/unit", Required: true},
				},
			},
		},
		Schedules: []storage.AutomationSchedule{{
			Account:            account,
			Folder:             folder,
			AutomationID:       "ops/deploy",
			CronExpr:           "0 * * * *",
			Timezone:           "UTC",
			NextFireAt:         initialNextFire,
			DefinitionCommitID: "sha256:c1",
		}},
		Webhooks: []storage.InboundWebhook{{
			Account:            account,
			Folder:             folder,
			AutomationID:       "ops/deploy",
			SecretName:         "HOOK_SECRET",
			SignatureHeader:    "X-Gitslice-Signature-256",
			SignatureScheme:    "hmac-sha256",
			DefinitionCommitID: "sha256:c1",
		}},
	}); err != nil {
		t.Fatalf("ReplaceFolderAutomationProjection(1): %v", err)
	}

	// 2. Re-projecting with the same cron/timezone must NOT clobber next_fire_at.
	if err := store.Automations().ReplaceFolderAutomationProjection(ctx, storage.FolderAutomationProjection{
		Account: account,
		Folder:  folder,
		Definitions: []storage.AutomationDefinitionRecord{{
			Account:          account,
			AutomationID:     "ops/deploy",
			Name:             "deploy",
			Folder:           folder,
			ConfigFile:       folder + "/.gitslice/workflows/deploy.yaml",
			SourceOrigin:     "workflow_file",
			DisplayName:      "Deploy Prod v2",
			ActionKind:       "bash",
			HasManual:        true,
			HasSchedule:      true,
			CronExpr:         "0 * * * *",
			Timezone:         "UTC",
			Enabled:          true,
			DefinitionCommit: "sha256:c2",
			Triggers:         []string{"manual", "schedule"},
		}},
		Schedules: []storage.AutomationSchedule{{
			Account:            account,
			Folder:             folder,
			AutomationID:       "ops/deploy",
			CronExpr:           "0 * * * *",
			Timezone:           "UTC",
			NextFireAt:         now.Add(90 * time.Minute),
			DefinitionCommitID: "sha256:c2",
		}},
	}); err != nil {
		t.Fatalf("ReplaceFolderAutomationProjection(2): %v", err)
	}

	defs, err := store.Automations().ListAutomationDefinitions(ctx, storage.AutomationDefinitionFilter{
		Account: account,
		Trigger: "schedule",
	})
	if err != nil {
		t.Fatalf("ListAutomationDefinitions: %v", err)
	}
	if len(defs) != 1 || defs[0].AutomationID != "ops/deploy" || !defs[0].NextFireAt.Equal(initialNextFire) {
		t.Fatalf("defs = %+v, want ops/deploy with preserved next_fire_at=%v", defs, initialNextFire)
	}
	// ListTriggerFolders includes definition-only folders even when schedules/webhooks are absent.
	if err := store.Automations().ReplaceFolderAutomationProjection(ctx, storage.FolderAutomationProjection{
		Account: account,
		Folder:  "/" + account + "/manual-only",
		Definitions: []storage.AutomationDefinitionRecord{{
			Account:      account,
			AutomationID: "manual-only/runbook",
			Name:         "runbook",
			Folder:       "/" + account + "/manual-only",
			SourceOrigin: "workflow_file",
			HasManual:    true,
			Enabled:      true,
			Triggers:     []string{"manual"},
		}},
	}); err != nil {
		t.Fatalf("ReplaceFolderAutomationProjection(manual-only): %v", err)
	}
	folders, err := store.Automations().ListTriggerFolders(ctx, account)
	if err != nil {
		t.Fatalf("ListTriggerFolders: %v", err)
	}
	if len(folders) != 2 {
		t.Fatalf("ListTriggerFolders = %+v, want 2 folders (ops + manual-only)", folders)
	}

	// 3. LatestAutomationRunSummaries picks top-level (parent_run_id = '') ordered by (created_at DESC, id DESC).
	_, err = store.Automations().CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:           "arun_older",
			Account:      account,
			AutomationID: "ops/deploy",
			Folder:       folder,
			Action:       "bash",
			EventID:      "ev_1",
			EventKind:    "manual",
			Status:       storage.AutomationRunFailed,
			Spec:         []byte(`{}`),
			Payload:      []byte(`{}`),
		},
		{
			ID:           "arun_child",
			Account:      account,
			AutomationID: "ops/deploy",
			Folder:       folder,
			Action:       "bash",
			EventID:      "ev_child",
			EventKind:    "manual",
			ParentRunID:  "arun_older",
			StepIndex:    1,
			StepID:       "s1",
			Status:       storage.AutomationRunSucceeded,
			Spec:         []byte(`{}`),
			Payload:      []byte(`{}`),
		},
	})
	if err != nil {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	sums, err := store.Automations().LatestAutomationRunSummaries(ctx, account, []string{"ops/deploy"})
	if err != nil {
		t.Fatalf("LatestAutomationRunSummaries: %v", err)
	}
	if sums["ops/deploy"].ID != "arun_older" {
		t.Fatalf("latest summary = %+v, want arun_older (excluding child arun_child)", sums["ops/deploy"])
	}
}

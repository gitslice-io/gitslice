package server

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestCompareProjectedGitHeads(t *testing.T) {
	pre := map[string]string{"home": "aaaa1111", "api": "bbbb2222"}
	if err := compareProjectedGitHeads(pre, map[string]string{"home": "aaaa1111", "api": "bbbb2222"}); err != nil {
		t.Fatalf("identical heads returned error: %v", err)
	}
	if err := compareProjectedGitHeads(pre, map[string]string{"home": "aaaa1111", "api": "cccc3333"}); err == nil {
		t.Fatalf("expected error on mismatched SHA")
	}
	if err := compareProjectedGitHeads(pre, map[string]string{"home": "aaaa1111"}); err == nil {
		t.Fatalf("expected error on missing slice")
	}
	if err := compareProjectedGitHeads(pre, map[string]string{"home": "aaaa1111", "api": "bbbb2222", "extra": "dddd4444"}); err == nil {
		t.Fatalf("expected error on extra slice")
	}
}

func createIsolatedPostgresTestDB(t *testing.T, baseURL string) string {
	t.Helper()
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse GITSLICE_TEST_DATABASE_URL: %v", err)
	}
	suffix, err := objectid.RandomID("mig")
	if err != nil {
		t.Fatalf("RandomID: %v", err)
	}
	dbName := "gitslice_migcmd_" + strings.ToLower(strings.ReplaceAll(suffix, "_", ""))
	if len(dbName) > 48 {
		dbName = dbName[:48]
	}
	adminURL := *parsed
	adminURL.Path = "/postgres"
	adminDB, err := sql.Open("pgx", adminURL.String())
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	defer adminDB.Close()
	if _, err := adminDB.Exec(`CREATE DATABASE "` + dbName + `"`); err != nil {
		t.Fatalf("create database %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		cleanupDB, err := sql.Open("pgx", adminURL.String())
		if err != nil {
			return
		}
		defer cleanupDB.Close()
		_, _ = cleanupDB.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName)
		_, _ = cleanupDB.Exec(`DROP DATABASE IF EXISTS "` + dbName + `"`)
	})
	testURL := *parsed
	testURL.Path = "/" + dbName
	return testURL.String()
}

// TestRunAccountRefMigrationCommandGitSHAContinuity runs the actual server
// migration command (-migrate-account-refs -dry-run, -apply -verify, and
// -rollback-account-ref) against an isolated PostgreSQL test database and
// verifies bit-for-bit projected Git HEAD SHA identity before and after
// migration.
func TestRunAccountRefMigrationCommandGitSHAContinuity(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("GITSLICE_TEST_DATABASE_URL"))
	if baseURL == "" {
		t.Skip("set GITSLICE_TEST_DATABASE_URL to run Postgres server migration command test")
	}

	ctx := context.Background()
	testDBURL := createIsolatedPostgresTestDB(t, baseURL)
	objDir := t.TempDir()
	cfg := ConfigFromEnv()
	cfg.Storage.DatabaseDriver = "postgres"
	cfg.Storage.DatabaseURL = testDBURL
	cfg.Storage.ObjectStoreRoot = objDir
	cfg.Storage.PerAccountRefs = false

	// Open infra, run migrations, and seed a legacy account with commits.
	inf, err := openInfra(ctx, cfg)
	if err != nil {
		t.Fatalf("openInfra: %v", err)
	}
	if err := inf.db.Migrate(ctx); err != nil {
		_ = inf.Close()
		t.Fatalf("Migrate: %v", err)
	}
	slug := "cmdmigacct"
	subj, err := inf.db.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_"+slug, slug+"@example.com")
	if err != nil {
		_ = inf.Close()
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := inf.db.Auth().ChooseUsername(ctx, subj, slug); err != nil {
		_ = inf.Close()
		t.Fatalf("ChooseUsername: %v", err)
	}
	homeSlice, err := inf.db.Slices().Resolve(ctx, &corev1.SliceRef{Account: slug, Slice: "home"})
	if err != nil {
		_ = inf.Close()
		t.Fatalf("Resolve(home): %v", err)
	}

	migrator := inf.db.(storage.AccountRefMigrator)
	for i, content := range []string{"hello v1\n", "hello v2\n"} {
		raw := []byte(content)
		h := objectid.RawContentHash(raw)
		bid := objectid.BlobID(raw)
		if err := inf.objectStore.Put(ctx, objectstore.BlobKey(h), bytes.NewReader(raw)); err != nil {
			_ = inf.Close()
			t.Fatalf("Put blob %d: %v", i, err)
		}
		if err := inf.db.Blobs().Upsert(ctx, bid, h, int64(len(raw)), objectstore.BlobKey(h)); err != nil {
			_ = inf.Close()
			t.Fatalf("Upsert blob %d: %v", i, err)
		}
		head, err := inf.db.Repository().GetRef(ctx, storage.DefaultTargetRef)
		if err != nil {
			_ = inf.Close()
			t.Fatalf("GetRef: %v", err)
		}
		cs, err := inf.db.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
			AuthoringSlice: homeSlice.Ref,
			TargetRef:      storage.DefaultTargetRef,
			BaseCommitId:   head.CommitId,
			Title:          "commit " + content,
		})
		if err != nil {
			_ = inf.Close()
			t.Fatalf("Create: %v", err)
		}
		ps, err := inf.db.Changesets().AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
			BaseCommitId: head.CommitId,
			Author:       subj,
			ChangedPaths: []string{"/" + slug + "/readme.md"},
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        "/" + slug + "/readme.md",
				BlobId:      bid,
				ContentHash: h,
				Mode:        0o100644,
			}},
		})
		if err != nil {
			_ = inf.Close()
			t.Fatalf("AddPatchset: %v", err)
		}
		if _, err := inf.db.Changesets().Submit(ctx, cs.Id, ps.Id); err != nil {
			_ = inf.Close()
			t.Fatalf("Submit: %v", err)
		}
		if _, err := inf.db.Changesets().PublishPending(ctx, 10); err != nil {
			_ = inf.Close()
			t.Fatalf("PublishPending: %v", err)
		}
		if err := inf.db.Changesets().WaitForOutboxDrain(ctx); err != nil {
			_ = inf.Close()
			t.Fatalf("WaitForOutboxDrain: %v", err)
		}
	}
	legacy, err := migrator.ListLegacyAccounts(ctx)
	if err != nil {
		_ = inf.Close()
		t.Fatalf("ListLegacyAccounts: %v", err)
	}
	foundLegacy := false
	for _, a := range legacy {
		if a.Slug == slug {
			foundLegacy = true
			if a.Tier != "active" {
				_ = inf.Close()
				t.Fatalf("expected %s tier=active (recent commits/changesets), got %+v", slug, a)
			}
		}
	}
	if !foundLegacy {
		_ = inf.Close()
		t.Fatalf("expected %s in ListLegacyAccounts, got %+v", slug, legacy)
	}
	if err := inf.Close(); err != nil {
		t.Fatalf("Close setup infra: %v", err)
	}

	// 1. Dry-run does not mutate the account.
	var dryBuf bytes.Buffer
	dryReport, err := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account: slug,
		Apply:   false,
		Verify:  true,
		JSON:    true,
	}, &dryBuf)
	if err != nil {
		t.Fatalf("dry-run failed: %v (output=%s)", err, dryBuf.String())
	}
	if len(dryReport.Items) != 1 || dryReport.Items[0].Result == nil || dryReport.Items[0].Result.State != "dry_run" {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}

	// 2. Staging overlay MUST fail closed when -expected-database is missing or wrong.
	parsedTestURL, err := url.Parse(testDBURL)
	if err != nil {
		t.Fatalf("parse testDBURL: %v", err)
	}
	expectedDBName := strings.TrimPrefix(parsedTestURL.Path, "/")

	rehearsalCfg := cfg
	rehearsalCfg.Storage.ObjectStoreOverlayDir = t.TempDir()
	if _, err := RunAccountRefMigrationCommand(ctx, rehearsalCfg, AccountRefMigrationCommandOptions{
		Account: slug,
		Apply:   true,
		Verify:  true,
		JSON:    true,
	}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected staging overlay without ExpectedDatabase to fail closed")
	}
	if _, err := RunAccountRefMigrationCommand(ctx, rehearsalCfg, AccountRefMigrationCommandOptions{
		Account:          slug,
		Apply:            true,
		Verify:           true,
		ExpectedDatabase: "wrong_database_name",
		JSON:             true,
	}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected mismatched ExpectedDatabase to fail closed")
	}

	// 3. Apply + Verify with an isolated writable object-store overlay (zero
	// writes to backing object store) and matching ExpectedDatabase checks
	// VerifyAccountRef, exact Pre==Post Git HEAD SHA, strict rebuild, projectors,
	// and persists verification status.
	var applyBuf bytes.Buffer
	applyReport, err := RunAccountRefMigrationCommand(ctx, rehearsalCfg, AccountRefMigrationCommandOptions{
		Account:          slug,
		Apply:            true,
		Verify:           true,
		VerifyRebuild:    true,
		ExpectedDatabase: expectedDBName,
		JSON:             true,
	}, &applyBuf)
	if err != nil {
		t.Fatalf("apply+verify failed: %v (output=%s)", err, applyBuf.String())
	}
	if len(applyReport.Items) != 1 {
		t.Fatalf("expected 1 report item, got %d", len(applyReport.Items))
	}
	item := applyReport.Items[0]
	if item.Result == nil || item.Result.State != "migrated" {
		t.Fatalf("expected state=migrated, got %+v", item.Result)
	}
	if item.IntegrityOK == nil || !*item.IntegrityOK {
		t.Fatalf("expected IntegrityOK=true, got %+v", item)
	}
	if item.PreGitHeads["home"] == "" || item.PreGitHeads["home"] != item.PostGitHeads["home"] {
		t.Fatalf("Git HEAD SHA continuity failed: pre=%v post=%v", item.PreGitHeads, item.PostGitHeads)
	}
	if !item.ProjectorReconciled {
		t.Fatalf("expected ProjectorReconciled=true")
	}
	if !item.VerificationPersisted || item.Result.VerificationStatus != "verified" {
		t.Fatalf("expected persisted verification_status=verified, got %+v", item)
	}

	// 4. Retry on already_migrated MUST compare against journaled PreMigrationGitHeads
	// (never recomputing preHeads from the already-migrated ref to turn false-green).
	sqlConn, err := sql.Open("pgx", testDBURL)
	if err != nil {
		t.Fatalf("open sqlConn: %v", err)
	}
	defer sqlConn.Close()
	if _, err := sqlConn.Exec(`update account_ref_migrations set pre_migration_git_heads = '{"home":"0000000000000000000000000000000000000000"}' where id = $1`, item.Result.MigrationID); err != nil {
		t.Fatalf("tamper journal pre_migration_git_heads: %v", err)
	}
	if retryReport, retryErr := RunAccountRefMigrationCommand(ctx, rehearsalCfg, AccountRefMigrationCommandOptions{
		Account:          slug,
		Apply:            true,
		Verify:           true,
		ExpectedDatabase: expectedDBName,
		JSON:             true,
	}, &bytes.Buffer{}); retryErr == nil {
		t.Fatalf("expected retry with mismatched journaled pre_migration_git_heads to fail, got report=%+v", retryReport)
	}
	var persistedStatus string
	if err := sqlConn.QueryRow(`select verification_status from account_ref_migrations where id = $1`, item.Result.MigrationID).Scan(&persistedStatus); err != nil {
		t.Fatalf("query verification_status: %v", err)
	}
	if persistedStatus != "failed" {
		t.Fatalf("expected verification_status=failed after mismatch retry, got %q", persistedStatus)
	}
	// Restore the real journaled head and verify retry passes cleanly.
	if _, err := sqlConn.Exec(`update account_ref_migrations set pre_migration_git_heads = $2 where id = $1`, item.Result.MigrationID, `{"home":"`+item.PreGitHeads["home"]+`"}`); err != nil {
		t.Fatalf("restore journal pre_migration_git_heads: %v", err)
	}
	if _, retryErr := RunAccountRefMigrationCommand(ctx, rehearsalCfg, AccountRefMigrationCommandOptions{
		Account:          slug,
		Apply:            true,
		Verify:           true,
		ExpectedDatabase: expectedDBName,
		JSON:             true,
	}, &bytes.Buffer{}); retryErr != nil {
		t.Fatalf("expected retry after restoring journaled head to succeed: %v", retryErr)
	}

	// 5. Rollback succeeds cleanly since no post-cutover mutations occurred.
	var rbBuf bytes.Buffer
	rbReport, err := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account:          slug,
		Apply:            true,
		Rollback:         true,
		ExpectedDatabase: expectedDBName,
		JSON:             true,
	}, &rbBuf)
	if err != nil {
		t.Fatalf("rollback failed: %v (output=%s)", err, rbBuf.String())
	}
	if len(rbReport.Items) != 1 || rbReport.Items[0].Result == nil || rbReport.Items[0].Result.State != "rolled_back" {
		t.Fatalf("unexpected rollback report: %+v", rbReport)
	}
	if !rbReport.Items[0].ProjectorReconciled {
		t.Fatalf("expected post-rollback source-ref projector reconciliation to succeed")
	}
}

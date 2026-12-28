package server

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/commitgraph"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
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

func TestTreeVerifiedSlicesFromHeads(t *testing.T) {
	heads := map[string]string{
		"api":  "1111222233334444555566667777888899990000",
		"home": "tree-sha256:abcdef0123456789",
	}
	got := treeVerifiedSlicesFromHeads(heads)
	if !got["home"] || got["api"] || len(got) != 1 {
		t.Fatalf("unexpected treeVerifiedSlicesFromHeads: %+v", got)
	}
	if empty := treeVerifiedSlicesFromHeads(map[string]string{"api": "11112222"}); len(empty) != 0 {
		t.Fatalf("expected empty map for git-only heads, got %+v", empty)
	}
}

type stubFileProjector struct {
	name string
	refs map[string]string
}

func (p *stubFileProjector) Name() string          { return p.name }
func (p *stubFileProjector) Version() int          { return 1 }
func (p *stubFileProjector) MatchPath(string) bool { return false }
func (p *stubFileProjector) Project(_ context.Context, req projector.ProjectRequest) error {
	if p.refs == nil {
		p.refs = map[string]string{}
	}
	p.refs[req.Ref] = req.CommitID
	return nil
}

// TestProjectorRunnerWithCommitGraphDiscoversPerAccountRefs is a regression
// test ensuring server.go's commitgraph.WrapRepository(db.Repository(), graph)
// forwards ListRefs() so projector.Runner reconciles per-account refs as well
// as refs/global/main.
func TestProjectorRunnerWithCommitGraphDiscoversPerAccountRefs(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	if _, _, err := mem.Repository.EnsureAccountRef(ctx, "acme"); err != nil {
		t.Fatalf("EnsureAccountRef(acme): %v", err)
	}

	wrapped := commitgraph.WrapRepository(mem.Repository, commitgraph.New())
	proj := &stubFileProjector{name: "test_proj"}
	runner := projector.NewRunner(projector.Config{
		Repo:        wrapped,
		Checkpoints: mem.Projectors,
	})
	runner.Register(proj)

	stats, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.RefsScanned < 2 {
		t.Fatalf("RefsScanned = %d, want >= 2 (refs/global/main and refs/accounts/acme/main)", stats.RefsScanned)
	}
	if _, ok := proj.refs["refs/accounts/acme/main"]; !ok {
		t.Fatalf("projector missed refs/accounts/acme/main through commitgraph wrapper; projected=%+v", proj.refs)
	}
	cp, err := mem.Projectors.GetProjectorCheckpoint(ctx, "test_proj", "refs/accounts/acme/main")
	if err != nil || cp == nil || cp.LastCommitID == "" {
		t.Fatalf("missing synced checkpoint for refs/accounts/acme/main: cp=%+v err=%v", cp, err)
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

	// Verify read-only inventory audits projector checkpoints across all accounts.
	invReport, err := RunAccountRefMigrationCommand(ctx, rehearsalCfg, AccountRefMigrationCommandOptions{
		All:              true,
		Apply:            false,
		Verify:           true,
		ExpectedDatabase: expectedDBName,
		JSON:             true,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("inventory audit failed: %v", err)
	}
	if invReport.ProjectorCheckpoints == nil || invReport.ProjectorCheckpoints.TotalAccounts == 0 {
		t.Fatalf("expected non-empty ProjectorCheckpoints audit, got %+v", invReport.ProjectorCheckpoints)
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

// TestRunAccountRefMigrationOversizedTreeVerifyAndStaleImports verifies:
//  1. Oversized unmirrored slices (> maxUnmirroredSliceEntitiesForGitVerify)
//     are verified via deterministic SHA-256 tree-content digest + parent-link
//     continuity without skipping slices or failing closed.
//  2. Tampered journaled tree-sha256 digests fail closed on already_migrated retries.
//  3. Dry-run reports full git_imports diagnostics and -fail-stale-git-imports
//     remediates only running imports older than minAge while preserving history
//     and untouched fresh running imports.
func TestRunAccountRefMigrationOversizedTreeVerifyAndStaleImports(t *testing.T) {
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

	inf, err := openInfra(ctx, cfg)
	if err != nil {
		t.Fatalf("openInfra: %v", err)
	}
	if err := inf.db.Migrate(ctx); err != nil {
		_ = inf.Close()
		t.Fatalf("Migrate: %v", err)
	}
	slug := "treeveracct"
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

	// Commit 2 files so the slice has > 1 current_path_entities row.
	var edits []*corev1.FileEdit
	var changed []string
	for _, f := range []struct{ name, body string }{
		{"a.txt", "alpha file\n"},
		{"sub/b.txt", "beta file\n"},
	} {
		raw := []byte(f.body)
		h := objectid.RawContentHash(raw)
		bid := objectid.BlobID(raw)
		if err := inf.objectStore.Put(ctx, objectstore.BlobKey(h), bytes.NewReader(raw)); err != nil {
			_ = inf.Close()
			t.Fatalf("Put blob %s: %v", f.name, err)
		}
		if err := inf.db.Blobs().Upsert(ctx, bid, h, int64(len(raw)), objectstore.BlobKey(h)); err != nil {
			_ = inf.Close()
			t.Fatalf("Upsert blob %s: %v", f.name, err)
		}
		p := "/" + slug + "/" + f.name
		changed = append(changed, p)
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			BlobId:      bid,
			ContentHash: h,
			Mode:        0o100644,
		})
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
		Title:          "seed two files",
	})
	if err != nil {
		_ = inf.Close()
		t.Fatalf("Create: %v", err)
	}
	ps, err := inf.db.Changesets().AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: head.CommitId,
		Author:       subj,
		ChangedPaths: changed,
		FileEdits:    edits,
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
	headAfter, err := inf.db.Repository().GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		_ = inf.Close()
		t.Fatalf("GetRef after: %v", err)
	}
	// Seed one stale running import (with recorded commit), one fresh running import, and one completed import.
	staleImp, err := inf.db.Repository().GetOrCreateGitImport(ctx, subj, "https://github.com/acme/repo.git", "/"+slug+"/stale", homeSlice.Ref, homeSlice.Id, storage.DefaultTargetRef, "history", 10)
	if err != nil {
		_ = inf.Close()
		t.Fatalf("GetOrCreateGitImport(stale): %v", err)
	}
	if err := inf.db.Repository().RecordGitImportCommit(ctx, storage.GitImportedCommitRecord{
		ImportID:         staleImp.ID,
		GitCommitID:      "1111111111111111111111111111111111111111",
		NativeCommitID:   headAfter.CommitId,
		Message:          "historical imported commit",
		Position:         1,
		ChangedPathCount: 1,
	}); err != nil {
		_ = inf.Close()
		t.Fatalf("RecordGitImportCommit(stale): %v", err)
	}
	freshImp, err := inf.db.Repository().GetOrCreateGitImport(ctx, subj, "https://github.com/acme/fresh", "/"+slug+"/fresh", homeSlice.Ref, homeSlice.Id, storage.DefaultTargetRef, "incremental", 5)
	if err != nil {
		_ = inf.Close()
		t.Fatalf("GetOrCreateGitImport(fresh): %v", err)
	}
	doneImp, err := inf.db.Repository().GetOrCreateGitImport(ctx, subj, "https://github.com/acme/done", "/"+slug+"/done", homeSlice.Ref, homeSlice.Id, storage.DefaultTargetRef, "incremental", 1)
	if err != nil {
		_ = inf.Close()
		t.Fatalf("GetOrCreateGitImport(done): %v", err)
	}
	if err := inf.db.Repository().CompleteGitImport(ctx, doneImp.ID, headAfter.CommitId); err != nil {
		_ = inf.Close()
		t.Fatalf("CompleteGitImport: %v", err)
	}
	// Attach an inbound follow-mode mirror to homeSlice so the test also proves
	// oversized follow-only mirrors use cryptographic tree-digest verification
	// (only outbound push mirrors require full Git HEAD projection).
	if _, err := inf.db.GitMirrors().PutGitMirror(ctx, storage.GitMirror{
		SliceID:   homeSlice.Id,
		Account:   slug,
		Slice:     "home",
		URL:       "https://github.com/acme/repo.git",
		Branch:    "main",
		Mode:      storage.GitMirrorModeFollow,
		CreatedBy: subj,
	}); err != nil {
		_ = inf.Close()
		t.Fatalf("PutGitMirror(follow): %v", err)
	}
	if err := inf.Close(); err != nil {
		t.Fatalf("Close setup infra: %v", err)
	}

	sqlConn, err := sql.Open("pgx", testDBURL)
	if err != nil {
		t.Fatalf("open sqlConn: %v", err)
	}
	defer sqlConn.Close()
	if _, err := sqlConn.Exec(`update git_imports set updated_at = now() - interval '48 hours' where id = $1`, staleImp.ID); err != nil {
		t.Fatalf("backdate stale git_import: %v", err)
	}

	parsedTestURL, err := url.Parse(testDBURL)
	if err != nil {
		t.Fatalf("parse testDBURL: %v", err)
	}
	expectedDBName := strings.TrimPrefix(parsedTestURL.Path, "/")

	// 1. Dry-run reports all 3 git_imports with diagnostic metadata and blocks on 2 running imports.
	dryReport, dryErr := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account:          slug,
		Apply:            false,
		Verify:           true,
		ExpectedDatabase: expectedDBName,
		JSON:             true,
	}, &bytes.Buffer{})
	if dryErr == nil {
		t.Fatalf("expected single-account dry-run to fail closed on running git_imports")
	}
	if len(dryReport.Items) != 1 || dryReport.Items[0].Result == nil || len(dryReport.Items[0].Result.GitImports) != 3 {
		t.Fatalf("expected 3 git_imports diagnostics in dry-run, got %+v", dryReport)
	}
	foundStaleDiag := false
	for _, d := range dryReport.Items[0].Result.GitImports {
		if d.ID == staleImp.ID {
			foundStaleDiag = true
			if d.RecordedCommitRows != 1 || d.StaleAgeSeconds < 3600*47 || d.NormalizedSource != "https://github.com/acme/repo" {
				t.Fatalf("unexpected stale diagnostic: %+v", d)
			}
		}
	}
	if !foundStaleDiag {
		t.Fatalf("missing stale import diagnostic for %s", staleImp.ID)
	}

	// 2. Fail-stale-git-imports rejects sub-hour age thresholds (fail closed).
	if _, err := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account:             slug,
		Apply:               false,
		FailStaleGitImports: true,
		MinStaleImportAge:   30 * time.Minute,
		ExpectedDatabase:    expectedDBName,
		JSON:                true,
	}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected sub-hour MinStaleImportAge to fail closed")
	}

	// 3. Dry-run fail-stale-git-imports identifies ONLY the 48h stale import without mutating DB.
	staleDry, err := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account:             slug,
		Apply:               false,
		FailStaleGitImports: true,
		MinStaleImportAge:   24 * time.Hour,
		ExpectedDatabase:    expectedDBName,
		JSON:                true,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("fail-stale dry-run: %v", err)
	}
	if len(staleDry.Items) != 1 || len(staleDry.Items[0].StaleGitImports) != 1 || staleDry.Items[0].StaleGitImports[0].ID != staleImp.ID {
		t.Fatalf("unexpected fail-stale dry-run items: %+v", staleDry)
	}
	var staleStatus string
	if err := sqlConn.QueryRow(`select status from git_imports where id = $1`, staleImp.ID).Scan(&staleStatus); err != nil || staleStatus != "running" {
		t.Fatalf("expected stale import still running after dry-run, got status=%q err=%v", staleStatus, err)
	}

	// 4. Apply fail-stale-git-imports marks ONLY staleImp as failed, leaves freshImp running, preserves commits.
	staleApply, err := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account:             slug,
		Apply:               true,
		FailStaleGitImports: true,
		MinStaleImportAge:   24 * time.Hour,
		ExpectedDatabase:    expectedDBName,
		JSON:                true,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("fail-stale apply: %v", err)
	}
	if len(staleApply.Items) != 1 || len(staleApply.Items[0].StaleGitImports) != 1 || staleApply.Items[0].StaleGitImports[0].Status != "failed" {
		t.Fatalf("unexpected fail-stale apply items: %+v", staleApply)
	}
	var freshStatus string
	var commitCount int
	if err := sqlConn.QueryRow(`select status from git_imports where id = $1`, staleImp.ID).Scan(&staleStatus); err != nil || staleStatus != "failed" {
		t.Fatalf("expected stale import status=failed, got %q err=%v", staleStatus, err)
	}
	if err := sqlConn.QueryRow(`select status from git_imports where id = $1`, freshImp.ID).Scan(&freshStatus); err != nil || freshStatus != "running" {
		t.Fatalf("expected fresh import still running, got %q err=%v", freshStatus, err)
	}
	if err := sqlConn.QueryRow(`select count(*) from git_import_commits where import_id = $1`, staleImp.ID).Scan(&commitCount); err != nil || commitCount != 1 {
		t.Fatalf("expected git_import_commits preserved (count=1), got %d err=%v", commitCount, err)
	}

	// Mark freshImp completed so migration can proceed, then force oversized tree-digest verification.
	if _, err := sqlConn.Exec(`update git_imports set status = 'completed' where id = $1`, freshImp.ID); err != nil {
		t.Fatalf("complete freshImp: %v", err)
	}

	prevLimit := maxUnmirroredSliceEntitiesForGitVerify
	maxUnmirroredSliceEntitiesForGitVerify = 1
	defer func() { maxUnmirroredSliceEntitiesForGitVerify = prevLimit }()

	var applyBuf bytes.Buffer
	applyReport, err := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account:            slug,
		Apply:              true,
		Verify:             true,
		VerifyRebuild:      true,
		AllowSkippedSlices: false,
		ExpectedDatabase:   expectedDBName,
		JSON:               true,
	}, &applyBuf)
	if err != nil {
		t.Fatalf("oversized tree-verify apply failed: %v (output=%s)", err, applyBuf.String())
	}
	item := applyReport.Items[0]
	if len(item.SkippedSlices) != 0 {
		t.Fatalf("expected 0 skipped slices, got %v", item.SkippedSlices)
	}
	if len(item.TreeVerifiedSlices) != 1 || item.TreeVerifiedSlices[0] != "home" {
		t.Fatalf("expected home in TreeVerifiedSlices, got %v", item.TreeVerifiedSlices)
	}
	if !strings.HasPrefix(item.PreGitHeads["home"], sliceTreeDigestPrefix) || item.PreGitHeads["home"] != item.PostGitHeads["home"] {
		t.Fatalf("expected matching tree-sha256 digest, got pre=%v post=%v", item.PreGitHeads, item.PostGitHeads)
	}
	if !item.RebuildVerified || !item.VerificationPersisted || item.Result.VerificationStatus != "verified" {
		t.Fatalf("expected rebuild + persisted verified status, got %+v", item)
	}
	if len(item.Result.RetargetedGitImportIDs) != 3 {
		t.Fatalf("expected all 3 git_imports retargeted (including failed stale import), got %v", item.Result.RetargetedGitImportIDs)
	}

	// 5. Tampered journaled tree-sha256 digest MUST fail closed on already_migrated retry.
	if _, err := sqlConn.Exec(`update account_ref_migrations set pre_migration_git_heads = '{"home":"tree-sha256:0000000000000000000000000000000000000000000000000000000000000000"}' where id = $1`, item.Result.MigrationID); err != nil {
		t.Fatalf("tamper journal tree digest: %v", err)
	}
	if _, retryErr := RunAccountRefMigrationCommand(ctx, cfg, AccountRefMigrationCommandOptions{
		Account:          slug,
		Apply:            true,
		Verify:           true,
		ExpectedDatabase: expectedDBName,
		JSON:             true,
	}, &bytes.Buffer{}); retryErr == nil {
		t.Fatalf("expected tampered tree-sha256 digest retry to fail closed")
	}
}

package postgres

import (
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func TestGitImportStoreMySQLRebindCompatibility(t *testing.T) {
	t.Parallel()
	queries := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name: "list_by_mount",
			query: `
				select ` + gitImportColumns + `
				from git_imports
				where mount_path = $1 and target_ref = $2
				order by imported_count desc, updated_at desc, created_at desc, id desc
			`,
			args: []any{"/acme/repo", DefaultTargetRef},
		},
		{
			name: "get_by_mount_slice_ref_mode",
			query: `
				select ` + gitImportColumns + `
				from git_imports
				where mount_path = $1 and authoring_slice_id = $2 and target_ref = $3 and mode = $4
				order by imported_count desc, updated_at desc, created_at desc, id desc
			`,
			args: []any{"/acme/repo", "slice_1", DefaultTargetRef, "deep"},
		},
		{
			name: "resume_git_import",
			query: `
				update git_imports
				set status = 'running',
				    total_commits = case when $1 > 0 then $1 else total_commits end,
				    updated_at = now()
				where id = $2
			`,
			args: []any{42, "gimp_1"},
		},
	}

	for _, tc := range queries {
		rewritten, slots := sqldb.RebindQuestionWithSlots(tc.query, true)
		if strings.Contains(rewritten, "$1") || strings.Contains(rewritten, "$2") {
			t.Errorf("%s: unrewritten placeholder in %q", tc.name, rewritten)
		}
		if len(slots) < len(tc.args) {
			t.Errorf("%s: got %d slots, want >= %d", tc.name, len(slots), len(tc.args))
		}
		if tc.name == "resume_git_import" && !strings.Contains(strings.ToLower(rewritten), "now(6)") {
			t.Errorf("%s: expected now(6) rewrite for MySQL/TiDB, got %q", tc.name, rewritten)
		}
	}
}

func TestPostgresGitImportURLNormalizationAndMountListing(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}

	// Insert a legacy row with an unnormalized ".git" URL directly to verify
	// backwards compatibility with pre-existing SQL data.
	_, err := store.db.ExecContext(ctx, `
		insert into git_imports (
			id, subject_id, source, mount_path, authoring_account, authoring_slice,
			authoring_slice_id, target_ref, mode, status, total_commits, imported_count
		) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'completed', 5, 5)
	`, "gimp_legacy_pg", "user_alice", "https://GitHub.com/acme/payment.git/", "/acme/payment", "acme", "payment", "slice_acme_payment", DefaultTargetRef, "deep")
	if err != nil {
		t.Fatalf("seed legacy git_imports row: %v", err)
	}

	// Lookup with normalized URL matches the legacy row.
	got, err := store.Repository().GetGitImport(ctx, "https://github.com/acme/payment", "/acme/payment", "slice_acme_payment", DefaultTargetRef, "deep")
	if err != nil {
		t.Fatalf("GetGitImport normalized: %v", err)
	}
	if got.ID != "gimp_legacy_pg" {
		t.Fatalf("GetGitImport ID = %q, want gimp_legacy_pg", got.ID)
	}

	// GetOrCreateGitImport updates the legacy row in place instead of inserting a duplicate.
	resumed, err := store.Repository().GetOrCreateGitImport(ctx, "user_alice", "https://github.com/acme/payment", "/acme/payment", sliceRef, "slice_acme_payment", DefaultTargetRef, "deep", 9)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport normalized: %v", err)
	}
	if resumed.ID != "gimp_legacy_pg" || resumed.TotalCommits != 9 || resumed.Status != "running" {
		t.Fatalf("unexpected resumed row: %+v", resumed)
	}

	list, err := store.Repository().ListGitImportsByMount(ctx, "/acme/payment", DefaultTargetRef)
	if err != nil {
		t.Fatalf("ListGitImportsByMount: %v", err)
	}
	if len(list) != 1 || list[0].ID != "gimp_legacy_pg" {
		t.Fatalf("ListGitImportsByMount = %+v, want 1 row gimp_legacy_pg", list)
	}

	// Fresh row stores normalized URL.
	fresh, err := store.Repository().GetOrCreateGitImport(ctx, "user_alice", "HTTPS://GitHub.COM/acme/other.git/", "/acme/payment", sliceRef, "slice_acme_payment", DefaultTargetRef, "shallow", 1)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport fresh: %v", err)
	}
	if fresh.Source != storage.NormalizeGitImportSource("https://github.com/acme/other") {
		t.Fatalf("fresh.Source = %q, want normalized URL", fresh.Source)
	}
}

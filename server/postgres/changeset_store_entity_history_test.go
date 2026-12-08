package postgres

import (
	"context"
	"sort"
	"testing"
	"time"

	"gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
)

func TestEntityHistoryBatchedMixedPatchsetMatchesRowSemantics(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	prefix := "/acme/payment/entity_batch"
	addPath := prefix + "/added.txt"
	modifyPath := prefix + "/modified.txt"
	renameOldPath := prefix + "/rename_old.txt"
	renameNewPath := prefix + "/rename_new.txt"
	deletePath := prefix + "/deleted.txt"
	dirPath := prefix + "/created_dir"
	exactOldPath := prefix + "/exact_old.txt"
	exactNewPath := prefix + "/exact_new.txt"

	modifyOldID, modifyOldHash := upsertTestBlob(t, ctx, store, "modify old\n")
	renameID, renameHash := upsertTestBlob(t, ctx, store, "rename me\n")
	deleteID, deleteHash := upsertTestBlob(t, ctx, store, "delete me\n")
	exactID, exactHash := upsertTestBlob(t, ctx, store, "same exact content\n")
	seed := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: modifyPath, BlobId: modifyOldID, ContentHash: modifyOldHash, Mode: 0o100644},
		{Op: "upsert", Path: renameOldPath, BlobId: renameID, ContentHash: renameHash, Mode: 0o100755},
		{Op: "upsert", Path: deletePath, BlobId: deleteID, ContentHash: deleteHash, Mode: 0o100600},
		{Op: "upsert", Path: exactOldPath, BlobId: exactID, ContentHash: exactHash, Mode: 0o100644},
	})
	publishAndDrainEntityHistoryPatchset(t, ctx, store, seed)
	seedRows := currentEntityRowsForTest(t, ctx, store, prefix)

	addID, addHash := upsertTestBlob(t, ctx, store, "added\n")
	modifyNewID, modifyNewHash := upsertTestBlob(t, ctx, store, "modify new\n")
	base = getTestRef(t, ctx, store)
	patchset := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: addPath, BlobId: addID, ContentHash: addHash, Mode: 0o100644},
		{Op: "upsert", Path: modifyPath, BlobId: modifyNewID, ContentHash: modifyNewHash, Mode: 0o100755},
		{Op: "rename", OldPath: renameOldPath, Path: renameNewPath},
		{Op: "delete", Path: deletePath},
		{Op: "mkdir", Path: dirPath},
		{Op: "delete", Path: exactOldPath},
		{Op: "upsert", Path: exactNewPath, BlobId: exactID, ContentHash: exactHash, Mode: 0o100644},
	})
	commitID := publishAndDrainEntityHistoryPatchset(t, ctx, store, patchset)

	current := currentEntityRowsForTest(t, ctx, store, prefix)
	assertCurrentEntityRows(t, current, map[string]entityHistoryCurrentWant{
		addPath:       {Kind: "file", ContentHash: addHash, Mode: 0o100644},
		modifyPath:    {EntityID: seedRows[modifyPath].EntityID, Kind: "file", ContentHash: modifyNewHash, Mode: 0o100755},
		renameNewPath: {EntityID: seedRows[renameOldPath].EntityID, Kind: "file", ContentHash: renameHash, Mode: 0o100755},
		dirPath:       {Kind: "directory"},
		exactNewPath:  {EntityID: seedRows[exactOldPath].EntityID, Kind: "file", ContentHash: exactHash, Mode: 0o100644},
	})

	changes := entityChangeRowsForTest(t, ctx, store, commitID, prefix)
	assertEntityChangeRows(t, changes, []entityHistoryChangeRow{
		{Path: addPath, EntityID: current[addPath].EntityID, Kind: "file", ChangeKind: "added", Source: "explicit", Confidence: 100, ContentHash: addHash, Mode: 0o100644},
		{Path: modifyPath, EntityID: seedRows[modifyPath].EntityID, Kind: "file", ChangeKind: "modified", Source: "explicit", Confidence: 100, ContentHash: modifyNewHash, Mode: 0o100755},
		{Path: renameNewPath, EntityID: seedRows[renameOldPath].EntityID, Kind: "file", ChangeKind: "moved", OldPath: renameOldPath, Source: "explicit", Confidence: 100, ContentHash: renameHash, Mode: 0o100755},
		{Path: deletePath, EntityID: seedRows[deletePath].EntityID, Kind: "file", ChangeKind: "deleted", Source: "explicit", Confidence: 100, ContentHash: deleteHash, Mode: 0o100600},
		{Path: dirPath, EntityID: current[dirPath].EntityID, Kind: "directory", ChangeKind: "added", Source: "explicit", Confidence: 100},
		{Path: exactNewPath, EntityID: seedRows[exactOldPath].EntityID, Kind: "file", ChangeKind: "moved", OldPath: exactOldPath, Source: "exact_content_match", Confidence: 100, ContentHash: exactHash, Mode: 0o100644},
	})
}

func TestEntityHistoryBatchedAddThenRenameSamePatchset(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	prefix := "/acme/payment/entity_add_rename"
	oldPath := prefix + "/created.txt"
	newPath := prefix + "/renamed.txt"
	blobID, contentHash := upsertTestBlob(t, ctx, store, "created then renamed\n")
	patchset := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: oldPath, BlobId: blobID, ContentHash: contentHash, Mode: 0o100644},
		{Op: "rename", OldPath: oldPath, Path: newPath},
	})
	commitID := publishAndDrainEntityHistoryPatchset(t, ctx, store, patchset)

	current := currentEntityRowsForTest(t, ctx, store, prefix)
	assertCurrentEntityRows(t, current, map[string]entityHistoryCurrentWant{
		newPath: {Kind: "file", ContentHash: contentHash, Mode: 0o100644},
	})
	entityID := current[newPath].EntityID
	changes := entityChangeRowsForTest(t, ctx, store, commitID, prefix)
	assertEntityChangeRows(t, changes, []entityHistoryChangeRow{
		{Path: oldPath, EntityID: entityID, Kind: "file", ChangeKind: "added", Source: "explicit", Confidence: 100, ContentHash: contentHash, Mode: 0o100644},
		{Path: newPath, EntityID: entityID, Kind: "file", ChangeKind: "moved", OldPath: oldPath, Source: "explicit", Confidence: 100, ContentHash: contentHash, Mode: 0o100644},
	})
}

func publishAndDrainEntityHistoryPatchset(t *testing.T, ctx context.Context, store *DB, patchset *corev1.Patchset) string {
	t.Helper()
	if _, err := store.Changesets().Submit(ctx, patchset.ChangesetId, patchset.Id); err != nil {
		t.Fatal(err)
	}
	if published, err := store.Changesets().PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	} else if published != 1 {
		t.Fatalf("published = %d, want 1", published)
	}
	commitID := getTestRef(t, ctx, store).CommitId
	drainCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := store.Changesets().WaitForOutboxDrain(drainCtx); err != nil {
		t.Fatal(err)
	}
	return commitID
}

type entityHistoryCurrentRow struct {
	Path        string
	AccountID   string
	EntityID    string
	Kind        string
	ContentHash string
	Mode        uint32
}

type entityHistoryCurrentWant struct {
	EntityID    string
	Kind        string
	ContentHash string
	Mode        uint32
}

func currentEntityRowsForTest(t *testing.T, ctx context.Context, store *DB, prefix string) map[string]entityHistoryCurrentRow {
	t.Helper()
	rows, err := store.db.QueryContext(ctx, `
		select path, account_id, entity_id, kind, coalesce(content_hash, ''), coalesce(mode, 0)
		from current_path_entities
		where target_ref = $1
		  and (path = $2 or path like $3)
		order by path
	`, DefaultTargetRef, prefix, prefix+"/%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]entityHistoryCurrentRow{}
	for rows.Next() {
		var row entityHistoryCurrentRow
		var mode int
		if err := rows.Scan(&row.Path, &row.AccountID, &row.EntityID, &row.Kind, &row.ContentHash, &mode); err != nil {
			t.Fatal(err)
		}
		if mode > 0 {
			row.Mode = uint32(mode)
		}
		out[row.Path] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertCurrentEntityRows(t *testing.T, got map[string]entityHistoryCurrentRow, want map[string]entityHistoryCurrentWant) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("current rows = %#v, want %#v", got, want)
	}
	for p, wantRow := range want {
		gotRow, ok := got[p]
		if !ok {
			t.Fatalf("missing current row %s in %#v", p, got)
		}
		if gotRow.AccountID != "acct_acme" {
			t.Fatalf("current row %s account = %q, want acct_acme", p, gotRow.AccountID)
		}
		if wantRow.EntityID != "" && gotRow.EntityID != wantRow.EntityID {
			t.Fatalf("current row %s entity = %q, want %q", p, gotRow.EntityID, wantRow.EntityID)
		}
		if gotRow.EntityID == "" {
			t.Fatalf("current row %s has empty entity id", p)
		}
		if gotRow.Kind != wantRow.Kind || gotRow.ContentHash != wantRow.ContentHash || gotRow.Mode != wantRow.Mode {
			t.Fatalf("current row %s = %#v, want kind=%s hash=%s mode=%#o", p, gotRow, wantRow.Kind, wantRow.ContentHash, wantRow.Mode)
		}
	}
}

type entityHistoryChangeRow struct {
	Path        string
	EntityID    string
	Kind        string
	ChangeKind  string
	OldPath     string
	Source      string
	Confidence  int
	ContentHash string
	Mode        uint32
}

func entityChangeRowsForTest(t *testing.T, ctx context.Context, store *DB, commitID, prefix string) []entityHistoryChangeRow {
	t.Helper()
	rows, err := store.db.QueryContext(ctx, `
		select path, entity_id, kind, change_kind, coalesce(old_path, ''),
		       source, confidence, coalesce(content_hash, ''), coalesce(mode, 0)
		from commit_entity_changes
		where target_ref = $1
		  and commit_id = $2
		  and (path = $3 or path like $4)
		order by path, change_kind, old_path, entity_id
	`, DefaultTargetRef, commitID, prefix, prefix+"/%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []entityHistoryChangeRow
	for rows.Next() {
		var row entityHistoryChangeRow
		var mode int
		if err := rows.Scan(&row.Path, &row.EntityID, &row.Kind, &row.ChangeKind, &row.OldPath, &row.Source, &row.Confidence, &row.ContentHash, &mode); err != nil {
			t.Fatal(err)
		}
		if mode > 0 {
			row.Mode = uint32(mode)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertEntityChangeRows(t *testing.T, got, want []entityHistoryChangeRow) {
	t.Helper()
	sortEntityChangeRows(got)
	sortEntityChangeRows(want)
	if len(got) != len(want) {
		t.Fatalf("entity change rows = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entity change row[%d] = %#v, want %#v; all rows %#v", i, got[i], want[i], got)
		}
	}
}

func sortEntityChangeRows(rows []entityHistoryChangeRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Path != rows[j].Path {
			return rows[i].Path < rows[j].Path
		}
		if rows[i].ChangeKind != rows[j].ChangeKind {
			return rows[i].ChangeKind < rows[j].ChangeKind
		}
		if rows[i].OldPath != rows[j].OldPath {
			return rows[i].OldPath < rows[j].OldPath
		}
		return rows[i].EntityID < rows[j].EntityID
	})
}

func TestContentSimilarityScoringAndSuffixTieBreak(t *testing.T) {
	t.Parallel()
	orig := []byte(`package vfs

import (
	"context"
	"io/fs"

	"gitslice.io/gitslice/src/core/objectid"
)

func Open(ctx context.Context, path string) (fs.File, error) {
	id := objectid.Clean(path)
	return openByID(ctx, id)
}
`)
	edited := []byte(`package vfs

import (
	"context"
	"io/fs"

	"gitslice.io/gitslice/core/objectid"
)

func Open(ctx context.Context, path string) (fs.File, error) {
	id := objectid.Clean(path)
	return openByID(ctx, id)
}
`)
	unrelated := []byte(`package main

func main() {
	println("hello world")
}
`)
	fpOrig, ok := buildSimilarityFingerprint(orig)
	if !ok {
		t.Fatal("expected orig fingerprint")
	}
	fpEdited, ok := buildSimilarityFingerprint(edited)
	if !ok {
		t.Fatal("expected edited fingerprint")
	}
	fpUnrelated, ok := buildSimilarityFingerprint(unrelated)
	if !ok {
		t.Fatal("expected unrelated fingerprint")
	}
	if sim := computeFingerprintSimilarity(fpOrig, fpEdited); sim < 0.80 {
		t.Fatalf("edited Go file similarity = %.3f, want >= 0.80", sim)
	}
	if sim := computeFingerprintSimilarity(fpOrig, fpUnrelated); sim >= minMoveSimilarity {
		t.Fatalf("unrelated file similarity = %.3f, want < %.2f", sim, minMoveSimilarity)
	}
	if got := commonPathSuffixSegments("/gitslice/src/vfs/iofs.go", "/gitslice/vfs/iofs.go"); got != 2 {
		t.Fatalf("commonPathSuffixSegments = %d, want 2", got)
	}
}

func TestCommitEntityRefWhereBoundedSQL(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 7, 5, 49, 0, 0, time.UTC)
	refs := []HistoryEntityRef{
		{AccountID: "acct_1", EntityID: "ent_child"},
		{AccountID: "acct_1", EntityID: "ent_parent", BeforeCommittedAt: &cutoff},
	}

	pgWhere, pgArgs := commitEntityRefWhere(sqldb.NewPostgresDialect(nil), DefaultTargetRef, refs)
	if len(pgArgs) != 4 {
		t.Fatalf("postgres bounded args len = %d, want 4", len(pgArgs))
	}
	if pgWhere == "" || !containsAll(pgWhere, "unnest($2::text[], $3::text[], $4::text[])", "ce.committed_at < r.before_at::timestamptz") {
		t.Fatalf("unexpected postgres bounded where: %s", pgWhere)
	}

	mysqlWhere, mysqlArgs := commitEntityRefWhere(sqldb.NewMySQLDialect("mysql", nil), DefaultTargetRef, refs)
	if len(mysqlArgs) != 6 {
		t.Fatalf("mysql bounded args len = %d, want 6", len(mysqlArgs))
	}
	if !containsAll(mysqlWhere, "ce.committed_at < $6") {
		t.Fatalf("unexpected mysql bounded where: %s", mysqlWhere)
	}

	// Deduplication keeps wider bound (nil dominates bounded; later dominates earlier).
	earlier := cutoff.Add(-time.Hour)
	deduped := normalizeHistoryEntityRefs([]HistoryEntityRef{
		{AccountID: "acct_1", EntityID: "ent_parent", BeforeCommittedAt: &earlier},
		{AccountID: "acct_1", EntityID: "ent_parent", BeforeCommittedAt: &cutoff},
		{AccountID: "acct_1", EntityID: "ent_child", BeforeCommittedAt: &cutoff},
		{AccountID: "acct_1", EntityID: "ent_child"},
	})
	if len(deduped) != 2 {
		t.Fatalf("deduped len = %d, want 2", len(deduped))
	}
	if deduped[0].BeforeCommittedAt != nil {
		t.Fatalf("ent_child bound = %v, want nil (unbounded)", deduped[0].BeforeCommittedAt)
	}
	if deduped[1].BeforeCommittedAt == nil || !deduped[1].BeforeCommittedAt.Equal(cutoff) {
		t.Fatalf("ent_parent bound = %v, want %v", deduped[1].BeforeCommittedAt, cutoff)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestEntityHistoryMoveWithEditPreservesEntityID(t *testing.T) {
	t.Parallel()
	ctx, store, objStore := newPostgresTestStoreWithObjects(t)
	store.SetLogObjectStore(objStore)
	base := getTestRef(t, ctx, store)
	prefix := "/acme/payment/entity_move_edit"
	oldPath := prefix + "/old/iofs.go"
	newPath := prefix + "/new/iofs.go"

	origContent := `package vfs

import (
	"context"
	"io/fs"

	"gitslice.io/gitslice/src/core/objectid"
)

func Open(ctx context.Context, path string) (fs.File, error) {
	id := objectid.Clean(path)
	return openByID(ctx, id)
}
`
	editedContent := `package vfs

import (
	"context"
	"io/fs"

	"gitslice.io/gitslice/core/objectid"
)

func Open(ctx context.Context, path string) (fs.File, error) {
	id := objectid.Clean(path)
	return openByID(ctx, id)
}
`
	origID, origHash := upsertTestBlobObject(t, ctx, store, objStore, origContent)
	ps1 := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: oldPath, BlobId: origID, ContentHash: origHash, Mode: 0o100644},
	})
	commit1 := publishAndDrainEntityHistoryPatchset(t, ctx, store, ps1)
	seedRows := currentEntityRowsForTest(t, ctx, store, prefix)
	origEntityID := seedRows[oldPath].EntityID
	if origEntityID == "" {
		t.Fatal("missing seed entity id")
	}

	editedID, editedHash := upsertTestBlobObject(t, ctx, store, objStore, editedContent)
	base = getTestRef(t, ctx, store)
	ps2 := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "delete", Path: oldPath},
		{Op: "upsert", Path: newPath, BlobId: editedID, ContentHash: editedHash, Mode: 0o100644},
	})
	commit2 := publishAndDrainEntityHistoryPatchset(t, ctx, store, ps2)

	current := currentEntityRowsForTest(t, ctx, store, prefix)
	if current[newPath].EntityID != origEntityID {
		t.Fatalf("moved+edited entity_id = %q, want original %q", current[newPath].EntityID, origEntityID)
	}
	changes := entityChangeRowsForTest(t, ctx, store, commit2, prefix)
	if len(changes) != 1 || changes[0].ChangeKind != "moved" || changes[0].OldPath != oldPath || changes[0].Source != "content_similarity" || changes[0].Confidence < 80 {
		t.Fatalf("unexpected move+edit changes: %#v", changes)
	}

	page, err := store.Repository().ListCommitPageByEntityRefs(ctx, DefaultTargetRef, []HistoryEntityRef{
		{AccountID: current[newPath].AccountID, EntityID: current[newPath].EntityID},
	}, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Commits) != 2 || page.Commits[0].Id != commit2 || page.Commits[1].Id != commit1 {
		t.Fatalf("commits = %v, want [%s %s]", page.Commits, commit2, commit1)
	}
}

func TestEntityHistoryExplicitCopyAndTwoPhaseExtractionLineage(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	prefix := "/acme/payment/entity_copy_lineage"

	bodyV1 := "package vfs\n\n// Long enough file body (>= 128 bytes) for unambiguous exact copy lineage detection across slices.\nfunc Version() string {\n\treturn \"v1\"\n}\n"
	bodyV2 := "package vfs\n\n// Long enough file body (>= 128 bytes) for unambiguous exact copy lineage detection across slices.\nfunc Version() string {\n\treturn \"v2\"\n}\n"
	bodySrcAfter := "package vfs\n\n// Source-only edit after copy must NOT appear in copied file history.\nfunc Version() string {\n\treturn \"src-only\"\n}\n"
	bodyDstAfter := "package vfs\n\n// Destination-only edit after copy.\nfunc Version() string {\n\treturn \"dst-v3\"\n}\n"

	// 1. Seed source file in two commits (c1, c2).
	srcFile := prefix + "/src/iofs.go"
	b1ID, b1Hash := upsertTestBlob(t, ctx, store, bodyV1)
	c1 := publishAndDrainEntityHistoryPatchset(t, ctx, store, createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: srcFile, BlobId: b1ID, ContentHash: b1Hash, Mode: 0o100644},
	}))
	time.Sleep(5 * time.Millisecond)

	b2ID, b2Hash := upsertTestBlob(t, ctx, store, bodyV2)
	base = getTestRef(t, ctx, store)
	c2 := publishAndDrainEntityHistoryPatchset(t, ctx, store, createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: srcFile, BlobId: b2ID, ContentHash: b2Hash, Mode: 0o100644},
	}))
	time.Sleep(5 * time.Millisecond)

	// 2. Two-phase extraction via plain upsert copy (without deleting srcFile) + explicit copy.
	extractedFile := prefix + "/extracted/iofs.go"
	explicitCopyFile := prefix + "/copied/iofs.go"
	base = getTestRef(t, ctx, store)
	c3 := publishAndDrainEntityHistoryPatchset(t, ctx, store, createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: extractedFile, BlobId: b2ID, ContentHash: b2Hash, Mode: 0o100644},
		{Op: "copy", OldPath: srcFile, Path: explicitCopyFile},
	}))
	time.Sleep(5 * time.Millisecond)

	// 3. Edit and later delete srcFile after extraction (c4) — must NOT leak into copied history!
	bSrcID, bSrcHash := upsertTestBlob(t, ctx, store, bodySrcAfter)
	base = getTestRef(t, ctx, store)
	c4 := publishAndDrainEntityHistoryPatchset(t, ctx, store, createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: srcFile, BlobId: bSrcID, ContentHash: bSrcHash, Mode: 0o100644},
	}))
	time.Sleep(5 * time.Millisecond)

	// 4. Edit extractedFile (c5).
	bDstID, bDstHash := upsertTestBlob(t, ctx, store, bodyDstAfter)
	base = getTestRef(t, ctx, store)
	c5 := publishAndDrainEntityHistoryPatchset(t, ctx, store, createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: extractedFile, BlobId: bDstID, ContentHash: bDstHash, Mode: 0o100644},
	}))

	current := currentEntityRowsForTest(t, ctx, store, prefix)

	// Verify exact-copy extractedFile history: [c5, c3, c2, c1] (excludes c4!).
	extractedExpanded, err := store.Repository().ExpandEntityLineage(ctx, []HistoryEntityRef{
		{AccountID: current[extractedFile].AccountID, EntityID: current[extractedFile].EntityID},
	}, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(extractedExpanded) != 2 {
		t.Fatalf("extracted expanded refs = %#v, want 2 (self + parent)", extractedExpanded)
	}
	extractedPage, err := store.Repository().ListCommitPageByEntityRefs(ctx, DefaultTargetRef, extractedExpanded, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	gotExtracted := make([]string, 0, len(extractedPage.Commits))
	for _, c := range extractedPage.Commits {
		gotExtracted = append(gotExtracted, c.Id)
	}
	wantExtracted := []string{c5, c3, c2, c1}
	if len(gotExtracted) != len(wantExtracted) {
		t.Fatalf("extracted history = %v, want %v (c4=%s must be excluded)", gotExtracted, wantExtracted, c4)
	}
	for i := range wantExtracted {
		if gotExtracted[i] != wantExtracted[i] {
			t.Fatalf("extracted history[%d] = %s, want %s (all=%v)", i, gotExtracted[i], wantExtracted[i], gotExtracted)
		}
	}

	// Verify explicit copy history: [c3, c2, c1] (excludes c4 and c5!).
	copiedExpanded, err := store.Repository().ExpandEntityLineage(ctx, []HistoryEntityRef{
		{AccountID: current[explicitCopyFile].AccountID, EntityID: current[explicitCopyFile].EntityID},
	}, 16)
	if err != nil {
		t.Fatal(err)
	}
	copiedPage, err := store.Repository().ListCommitPageByEntityRefs(ctx, DefaultTargetRef, copiedExpanded, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	gotCopied := make([]string, 0, len(copiedPage.Commits))
	for _, c := range copiedPage.Commits {
		gotCopied = append(gotCopied, c.Id)
	}
	wantCopied := []string{c3, c2, c1}
	if len(gotCopied) != len(wantCopied) {
		t.Fatalf("explicit copy history = %v, want %v", gotCopied, wantCopied)
	}
	for i := range wantCopied {
		if gotCopied[i] != wantCopied[i] {
			t.Fatalf("explicit copy history[%d] = %s, want %s (all=%v)", i, gotCopied[i], wantCopied[i], gotCopied)
		}
	}
}

package postgres

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func assertValidPlaceholdersAndRebind(t *testing.T, query string, args []any) {
	t.Helper()
	rewritten, slots := sqldb.RebindQuestionWithSlots(query, true)
	if len(slots) == 0 {
		t.Fatalf("expected placeholders in query:\n%s", query)
	}
	for _, slot := range slots {
		if slot < 1 || slot > len(args) {
			t.Fatalf("placeholder $%d out of range for %d args in query:\n%s", slot, len(args), query)
		}
	}
	if strings.Contains(rewritten, "$") {
		t.Fatalf("rebound query still contains $: %s", rewritten)
	}
	_, rebound := sqldb.RebindQuestion(query, args)
	if len(rebound) != len(slots) {
		t.Fatalf("rebound args len = %d, want %d", len(rebound), len(slots))
	}
}

func TestCommitHistoryQueryCursorPushdownAndRebind(t *testing.T) {
	t.Parallel()
	cursorTime := time.Date(2026, 6, 15, 12, 0, 0, 123456000, time.UTC)
	cursor := &storage.CommitPageCursor{
		CommitID:    "sha256:0000cursor",
		CommittedAt: cursorTime.Format(time.RFC3339Nano),
	}
	refs := []HistoryEntityRef{
		{AccountID: "acct_acme", EntityID: "ent_1"},
		{AccountID: "acct_acme", EntityID: "ent_2"},
	}
	prefixes := []string{"/acme/payment"}

	t.Run("path prefixes without cursor", func(t *testing.T) {
		query, args, err := buildListCommitPageByPathPrefixesQuery(DefaultTargetRef, prefixes, nil, 20)
		if err != nil {
			t.Fatal(err)
		}
		assertValidPlaceholdersAndRebind(t, query, args)
		if strings.Contains(query, "committed_at <=") {
			t.Fatalf("unexpected cursor bound without cursor:\n%s", query)
		}
		if strings.Index(query, "limit $") > strings.Index(query, "join commits c") {
			t.Fatalf("expected LIMIT before JOIN commits:\n%s", query)
		}
	})

	t.Run("path prefixes with cursor", func(t *testing.T) {
		query, args, err := buildListCommitPageByPathPrefixesQuery(DefaultTargetRef, prefixes, cursor, 20)
		if err != nil {
			t.Fatal(err)
		}
		assertValidPlaceholdersAndRebind(t, query, args)
		innerIdx := strings.Index(query, "cp.committed_at <= $")
		groupIdx := strings.Index(query, "group by cp.commit_id")
		outerIdx := strings.Index(query, "grouped.committed_at < $")
		limitIdx := strings.Index(query, "limit $")
		joinIdx := strings.Index(query, "join commits c")
		if innerIdx < 0 || groupIdx < 0 || innerIdx > groupIdx {
			t.Fatalf("expected cp.committed_at <= $ inside GROUP BY:\n%s", query)
		}
		if outerIdx < groupIdx || limitIdx < outerIdx || joinIdx < limitIdx {
			t.Fatalf("expected GROUP BY -> outer tie-break -> LIMIT -> JOIN commits:\n%s", query)
		}
	})

	for _, tc := range []struct {
		name    string
		dialect sqldb.Dialect
	}{
		{name: "postgres", dialect: defaultDialect},
		{name: "mysql", dialect: mysqlDialect},
	} {
		t.Run("entity refs "+tc.name, func(t *testing.T) {
			query, args, err := buildListCommitPageByEntityRefsQuery(tc.dialect, DefaultTargetRef, refs, cursor, 15)
			if err != nil {
				t.Fatal(err)
			}
			assertValidPlaceholdersAndRebind(t, query, args)
			innerIdx := strings.Index(query, "ce.committed_at <= $")
			groupIdx := strings.Index(query, "group by ce.commit_id")
			outerIdx := strings.Index(query, "grouped.committed_at < $")
			limitIdx := strings.Index(query, "limit $")
			joinIdx := strings.Index(query, "join commits c")
			if innerIdx < 0 || groupIdx < 0 || innerIdx > groupIdx {
				t.Fatalf("expected ce.committed_at <= $ inside GROUP BY:\n%s", query)
			}
			if outerIdx < groupIdx || limitIdx < outerIdx || joinIdx < limitIdx {
				t.Fatalf("expected GROUP BY -> outer tie-break -> LIMIT -> JOIN commits:\n%s", query)
			}
		})

		t.Run("entity refs or path prefixes "+tc.name, func(t *testing.T) {
			query, args, err := buildListCommitPageByEntityRefsOrPathPrefixesQuery(tc.dialect, DefaultTargetRef, refs, prefixes, cursor, 15)
			if err != nil {
				t.Fatal(err)
			}
			assertValidPlaceholdersAndRebind(t, query, args)
			ceIdx := strings.Index(query, "ce.committed_at <= $")
			cpIdx := strings.Index(query, "cp.committed_at <= $")
			groupIdx := strings.Index(query, "group by source.commit_id")
			outerIdx := strings.Index(query, "grouped.committed_at < $")
			limitIdx := strings.Index(query, "limit $")
			joinIdx := strings.Index(query, "join commits c")
			if ceIdx < 0 || cpIdx < 0 || groupIdx < 0 || ceIdx > groupIdx || cpIdx > groupIdx {
				t.Fatalf("expected both UNION ALL branches to push committed_at <= $ inside GROUP BY:\n%s", query)
			}
			if outerIdx < groupIdx || limitIdx < outerIdx || joinIdx < limitIdx {
				t.Fatalf("expected GROUP BY -> outer tie-break -> LIMIT -> JOIN commits:\n%s", query)
			}
		})
	}
}

func TestResolveCommitCandidatesQueryPushdownAndRebind(t *testing.T) {
	t.Parallel()
	refs := []HistoryEntityRef{{AccountID: "acct_acme", EntityID: "ent_1"}}
	prefixes := []string{"/acme/payment"}

	for _, dialect := range []sqldb.Dialect{defaultDialect, mysqlDialect} {
		for _, tc := range []struct {
			name            string
			prefixes        []string
			refs            []HistoryEntityRef
			includePrefixes bool
			wantInnerLikes  int
		}{
			{name: "entities_and_prefixes", prefixes: prefixes, refs: refs, includePrefixes: true, wantInnerLikes: 2},
			{name: "entities_only", refs: refs, wantInnerLikes: 1},
			{name: "prefixes_only", prefixes: prefixes, wantInnerLikes: 1},
			{name: "default_ref_only", wantInnerLikes: 1},
		} {
			t.Run(dialect.Name()+"/"+tc.name, func(t *testing.T) {
				query, args := buildResolveCommitCandidatesQuery(dialect, DefaultTargetRef, tc.prefixes, tc.refs, tc.includePrefixes, "sha256:abcd", 4)
				assertValidPlaceholdersAndRebind(t, query, args)
				groupIdx := strings.Index(query, "group by source.commit_id")
				if groupIdx < 0 {
					t.Fatalf("missing GROUP BY in query:\n%s", query)
				}
				beforeGroup := query[:groupIdx]
				innerLikes := strings.Count(beforeGroup, "commit_id like $")
				if innerLikes != tc.wantInnerLikes {
					t.Fatalf("inner commit_id like count = %d, want %d:\n%s", innerLikes, tc.wantInnerLikes, query)
				}
				if strings.Index(query, "limit $") > strings.Index(query, "join commits c") {
					t.Fatalf("expected LIMIT before JOIN commits:\n%s", query)
				}
			})
		}
	}
}

func TestCommitHistoryMultiPageCursorWithIdenticalTimestamps(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)

	// Create 9 commits touching the same path and entity across 3 timestamps,
	// with 5 commits sharing the exact same middle timestamp (T2) so paging
	// splits right across identical timestamps.
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	type seedCommit struct {
		id          string
		committedAt time.Time
	}
	seeded := []seedCommit{
		{id: "sha256:tie_t3_b", committedAt: t3},
		{id: "sha256:tie_t3_a", committedAt: t3},
		{id: "sha256:tie_t2_e", committedAt: t2},
		{id: "sha256:tie_t2_d", committedAt: t2},
		{id: "sha256:tie_t2_c", committedAt: t2},
		{id: "sha256:tie_t2_b", committedAt: t2},
		{id: "sha256:tie_t2_a", committedAt: t2},
		{id: "sha256:tie_t1_b", committedAt: t1},
		{id: "sha256:tie_t1_a", committedAt: t1},
	}
	wantOrder := make([]string, len(seeded))
	for i, c := range seeded {
		wantOrder[i] = c.id
	}

	targetPath := "/acme/payment/tiebreak/file.txt"
	entityID := "ent_tiebreak_file"
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		insert into fs_entities(account_id, entity_id, kind, created_at)
		values ('acct_acme', $1, 'file', now())
	`, entityID); err != nil {
		t.Fatal(err)
	}
	parentID := base.CommitId
	for i := len(seeded) - 1; i >= 0; i-- {
		c := seeded[i]
		parentJSON, err := encodeJSON([]string{parentID})
		if err != nil {
			t.Fatal(err)
		}
		changedJSON, err := encodeJSON([]string{targetPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			insert into commits(id, parent_ids, first_parent_id, root_tree_id, author_subject_id, message, created_at, changed_paths, metadata)
			values ($1, $2, $3, $4, 'user_alice', $5, $6, $7, '{}')
		`, c.id, parentJSON, parentID, objectid.EmptyTreeID(), "commit "+c.id, c.committedAt, changedJSON); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			insert into commit_changed_paths(target_ref, commit_id, path, committed_at)
			values ($1, $2, $3, $4)
		`, DefaultTargetRef, c.id, targetPath, c.committedAt); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			insert into commit_entity_changes(target_ref, commit_id, account_id, entity_id, kind, path, change_kind, committed_at)
			values ($1, $2, 'acct_acme', $3, 'file', $4, 'modified', $5)
		`, DefaultTargetRef, c.id, entityID, targetPath, c.committedAt); err != nil {
			t.Fatal(err)
		}
		parentID = c.id
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	entityRefs := []HistoryEntityRef{{AccountID: "acct_acme", EntityID: entityID}}
	prefixes := []string{"/acme/payment/tiebreak"}

	collectAll := func(t *testing.T, label string, pageSize int, fetch func(token string) (*CommitListPage, error)) {
		t.Helper()
		var got []string
		token := ""
		for pageNum := 0; pageNum < 20; pageNum++ {
			page, err := fetch(token)
			if err != nil {
				t.Fatalf("%s (limit=%d page=%d): %v", label, pageSize, pageNum, err)
			}
			if len(page.Commits) > pageSize {
				t.Fatalf("%s (limit=%d page=%d): got %d commits, exceeds limit", label, pageSize, pageNum, len(page.Commits))
			}
			for _, c := range page.Commits {
				got = append(got, c.Id)
			}
			if page.NextPageToken == "" {
				break
			}
			if pageNum == 19 {
				t.Fatalf("%s (limit=%d): pagination did not terminate", label, pageSize)
			}
			token = page.NextPageToken
		}
		if !reflect.DeepEqual(got, wantOrder) {
			t.Fatalf("%s (limit=%d):\n  got:  %v\n  want: %v", label, pageSize, got, wantOrder)
		}
	}

	for _, limit := range []int{1, 2, 3, 4, 9, 20} {
		collectAll(t, "ByPathPrefixes", limit, func(token string) (*CommitListPage, error) {
			return store.Repository().ListCommitPageByPathPrefixes(ctx, DefaultTargetRef, prefixes, limit, token)
		})
		collectAll(t, "ByEntityRefs", limit, func(token string) (*CommitListPage, error) {
			return store.Repository().ListCommitPageByEntityRefs(ctx, DefaultTargetRef, entityRefs, limit, token)
		})
		collectAll(t, "ByEntityRefsOrPathPrefixes", limit, func(token string) (*CommitListPage, error) {
			return store.Repository().ListCommitPageByEntityRefsOrPathPrefixes(ctx, DefaultTargetRef, entityRefs, prefixes, limit, token)
		})
	}

	// Verify pushed-down ResolveCommitCandidates across all 4 filter modes.
	for _, tc := range []struct {
		name   string
		filter storage.CommitResolveFilter
	}{
		{
			name:   "entities_and_prefixes",
			filter: storage.CommitResolveFilter{RefName: DefaultTargetRef, IDPrefix: "sha256:tie_t2_", EntityRefs: entityRefs, PathPrefixes: prefixes, IncludePrefixesWithEntities: true, Limit: 3},
		},
		{
			name:   "entities_only",
			filter: storage.CommitResolveFilter{RefName: DefaultTargetRef, IDPrefix: "sha256:tie_t2_", EntityRefs: entityRefs, Limit: 3},
		},
		{
			name:   "prefixes_only",
			filter: storage.CommitResolveFilter{RefName: DefaultTargetRef, IDPrefix: "sha256:tie_t2_", PathPrefixes: prefixes, Limit: 3},
		},
		{
			name:   "default_ref_only",
			filter: storage.CommitResolveFilter{RefName: DefaultTargetRef, IDPrefix: "sha256:tie_t2_", Limit: 3},
		},
	} {
		commits, err := store.Repository().ResolveCommitCandidates(ctx, tc.filter)
		if err != nil {
			t.Fatalf("ResolveCommitCandidates(%s): %v", tc.name, err)
		}
		gotIDs := make([]string, 0, len(commits))
		for _, c := range commits {
			gotIDs = append(gotIDs, c.Id)
		}
		want := []string{"sha256:tie_t2_e", "sha256:tie_t2_d", "sha256:tie_t2_c"}
		if !reflect.DeepEqual(gotIDs, want) {
			t.Fatalf("ResolveCommitCandidates(%s) = %v, want %v", tc.name, gotIDs, want)
		}
	}
}

func TestCurrentPathEntitiesByPrefixesLimited(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	paths := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		paths = append(paths, fmt.Sprintf("/acme/bounded/f_%02d.txt", i))
	}
	insertCurrentPathEntitiesForTest(t, ctx, store, paths)

	got3, err := store.Repository().CurrentPathEntitiesByPrefixesLimited(ctx, DefaultTargetRef, []string{"/acme/bounded"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	assertCurrentEntityPaths(t, got3, paths[:3])

	gotAll, err := store.Repository().CurrentPathEntitiesByPrefixesLimited(ctx, DefaultTargetRef, []string{"/acme/bounded"}, 25)
	if err != nil {
		t.Fatal(err)
	}
	assertCurrentEntityPaths(t, gotAll, paths)

	gotUnlimited, err := store.Repository().CurrentPathEntitiesByPrefixesLimited(ctx, DefaultTargetRef, []string{"/acme/bounded"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	assertCurrentEntityPaths(t, gotUnlimited, paths)
}

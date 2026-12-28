package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func makeSearchEdit(t *testing.T, ctx context.Context, objects ObjectStore, p, body string) treestore.FileEdit {
	t.Helper()
	data := []byte(body)
	contentHash := objectid.RawContentHash(data)
	if err := objects.Put(ctx, objectstore.BlobKey(contentHash), strings.NewReader(body)); err != nil {
		t.Fatalf("put blob: %v", err)
	}
	return treestore.FileEdit{
		Op:   "upsert",
		Path: p,
		File: &treestore.FileEntry{
			Path:        p,
			BlobID:      objectid.BlobID(data),
			ContentHash: contentHash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		},
	}
}

type searchTestRepoStore struct {
	*treeBackedRepoStore
	perRefHeads map[string]string
}

func (r *searchTestRepoStore) GetRef(ctx context.Context, name string) (*corev1.Ref, error) {
	if name == "" {
		name = storage.DefaultTargetRef
	}
	r.mu.RLock()
	if r.perRefHeads != nil {
		cid, ok := r.perRefHeads[name]
		r.mu.RUnlock()
		if !ok || cid == "" {
			return nil, storage.ErrNotFound
		}
		return &corev1.Ref{Name: name, CommitId: cid}, nil
	}
	r.mu.RUnlock()
	return r.treeBackedRepoStore.GetRef(ctx, name)
}

func (r *searchTestRepoStore) applyCommitOnRef(t *testing.T, ctx context.Context, refName, baseCommitID string, edits ...treestore.FileEdit) *corev1.Commit {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	baseTree := treestore.EmptyRootID()
	var parents []string
	if baseCommitID != "" {
		baseTree = r.commits[baseCommitID].RootTreeId
		parents = []string{baseCommitID}
	}
	rootID, err := r.trees.ApplyEdits(ctx, baseTree, edits)
	if err != nil {
		t.Fatal(err)
	}
	commitID := objectid.CommitID(objectid.CommitObject{
		ParentIDs:  parents,
		RootTreeID: rootID,
		Author:     "user_alice",
		Message:    "test commit on " + refName,
		CreatedAt:  time.Now().UTC(),
	})
	c := &corev1.Commit{
		Id:         commitID,
		ParentIds:  parents,
		RootTreeId: rootID,
	}
	r.commits[commitID] = c
	if r.perRefHeads == nil {
		r.perRefHeads = map[string]string{storage.DefaultTargetRef: r.head}
	}
	r.perRefHeads[refName] = commitID
	return c
}

func (r *searchTestRepoStore) ListDirectoryAtTree(ctx context.Context, rootTreeID, p string) ([]storage.TreeEntry, error) {
	entries, err := r.trees.ListDirectory(ctx, rootTreeID, p)
	if err != nil {
		if err == treestore.ErrNotFound {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	out := make([]storage.TreeEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, storage.TreeEntry{
			Path:        entry.Path,
			Name:        entry.Name,
			Kind:        entry.Kind,
			Mode:        entry.Mode,
			TreeID:      entry.TreeID,
			BlobID:      entry.BlobID,
			ContentHash: entry.ContentHash,
			Size:        entry.Size,
		})
	}
	return out, nil
}

func setupSearchCodeFixture(t *testing.T, indexShards bool) (*RepositoryService, *searchTestRepoStore, *memory.Stores, *corev1.Commit) {
	t.Helper()
	ctx := context.Background()
	mem := memory.New()
	repo := &searchTestRepoStore{treeBackedRepoStore: newTreeBackedRepoStore(mem.Repository, mem.Objects)}

	// Accounts: acme (alice member), secretorg (bob member), sharedorg (bob member, one slice shared with alice).
	mem.AddAccount("user_alice", "acme")
	mem.AddAccount("user_bob", "secretorg")
	mem.AddAccount("user_bob", "sharedorg")

	// Slices in acme: home (private), app (public), secret (private).
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "home"}, []string{"/acme"}, "private")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "secret"}, []string{"/acme/secret"}, "private")
	// Slice in secretorg: private.
	mem.PutSlice(&corev1.SliceRef{Account: "secretorg", Slice: "vault"}, []string{"/secretorg/vault"}, "private")
	// Slice in sharedorg: private, shared with user_alice.
	sharedSlice := mem.PutSlice(&corev1.SliceRef{Account: "sharedorg", Slice: "sdk"}, []string{"/sharedorg/sdk"}, "private")
	if _, err := mem.Slices.SetMember(ctx, sharedSlice.Id, "user_alice", "reader", "user_bob"); err != nil {
		t.Fatal(err)
	}

	commit := repo.applyCommit(t, ctx,
		makeSearchEdit(t, ctx, mem.Objects, "/acme/app/main.go", "package app\n\nfunc LaunchRocket() string {\n\treturn \"WidgetToken\"\n}\n"),
		makeSearchEdit(t, ctx, mem.Objects, "/acme/app/web/index.tsx", "export const title = 'widgettoken';\n"),
		makeSearchEdit(t, ctx, mem.Objects, "/acme/app/node_modules/pkg/index.js", "const ignored = 'WidgetToken';\n"),
		makeSearchEdit(t, ctx, mem.Objects, "/acme/secret/keys.go", "package secret\nconst PrivateKey = \"WidgetToken\"\n"),
		makeSearchEdit(t, ctx, mem.Objects, "/secretorg/vault/secret.go", "package vault\nconst TenantSecret = \"WidgetToken\"\n"),
		makeSearchEdit(t, ctx, mem.Objects, "/sharedorg/sdk/client.go", "package sdk\nconst SharedToken = \"WidgetToken\"\n"),
	)

	var searchSvc *searchshard.Service
	if indexShards {
		var err error
		searchSvc, err = searchshard.NewService(searchshard.ServiceConfig{
			Objects: mem.Objects,
			Commits: repo,
			Trees:   repo.trees,
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		if _, err := searchSvc.IndexCommit(ctx, commit.Id); err != nil {
			t.Fatalf("IndexCommit: %v", err)
		}
	}

	svc := &RepositoryService{
		Auth:        mem.Auth,
		Repository:  repo,
		Slices:      mem.Slices,
		ObjectStore: mem.Objects,
		SearchIndex: searchSvc,
	}
	return svc, repo, mem, commit
}

func TestRepositoryServiceSearchCode_ShardAndLiveScan(t *testing.T) {
	for _, tc := range []struct {
		name       string
		useShards  bool
		wantSource string
	}{
		{name: "searchshard", useShards: true, wantSource: "searchshard"},
		{name: "live_scan_fallback", useShards: false, wantSource: "live_scan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _, commit := setupSearchCodeFixture(t, tc.useShards)
			aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
			anonCtx := context.Background()

			// 1. Anonymous user can search a public slice and skips node_modules by default.
			pubResp, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
				Query: "WidgetToken",
				Slice: &corev1.SliceRef{Account: "acme", Slice: "app"},
			})
			if err != nil {
				t.Fatalf("public slice search: %v", err)
			}
			if pubResp.IndexSource != tc.wantSource {
				t.Fatalf("IndexSource = %q, want %q", pubResp.IndexSource, tc.wantSource)
			}
			if pubResp.CommitId != commit.Id {
				t.Fatalf("CommitId = %q, want %q", pubResp.CommitId, commit.Id)
			}
			if len(pubResp.Matches) != 2 {
				t.Fatalf("got %d matches (%+v), want 2 (main.go + index.tsx, excluding node_modules)", len(pubResp.Matches), pubResp.Matches)
			}
			for _, m := range pubResp.Matches {
				if m.GetSlice().GetAccount() != "acme" || m.GetSlice().GetSlice() != "app" {
					t.Fatalf("match %s slice = %+v, want acme:app", m.Path, m.Slice)
				}
			}

			// 2. IncludeIgnored=true surfaces node_modules.
			ignoredResp, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
				Query:          "WidgetToken",
				Slice:          &corev1.SliceRef{Account: "acme", Slice: "app"},
				IncludeIgnored: true,
			})
			if err != nil {
				t.Fatalf("include_ignored search: %v", err)
			}
			if len(ignoredResp.Matches) != 3 {
				t.Fatalf("include_ignored got %d matches, want 3", len(ignoredResp.Matches))
			}

			// 3. CaseSensitive + Glob filters.
			filteredResp, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
				Query:         "WidgetToken",
				Slice:         &corev1.SliceRef{Account: "acme", Slice: "app"},
				CaseSensitive: true,
				Glob:          "*.go",
			})
			if err != nil {
				t.Fatalf("filtered search: %v", err)
			}
			if len(filteredResp.Matches) != 1 || filteredResp.Matches[0].Path != "/acme/app/main.go" {
				t.Fatalf("filtered matches = %+v, want only /acme/app/main.go", filteredResp.Matches)
			}

			// 4. Relative path_prefix inside slice.
			relResp, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
				Query:      "widgettoken",
				Slice:      &corev1.SliceRef{Account: "acme", Slice: "app"},
				PathPrefix: "web",
			})
			if err != nil {
				t.Fatalf("relative path_prefix search: %v", err)
			}
			if len(relResp.Matches) != 1 || relResp.Matches[0].Path != "/acme/app/web/index.tsx" {
				t.Fatalf("relative path_prefix matches = %+v, want /acme/app/web/index.tsx", relResp.Matches)
			}

			// 5. Regex search.
			reResp, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
				Query: `func\s+Launch\w+`,
				Slice: &corev1.SliceRef{Account: "acme", Slice: "app"},
				Regex: true,
			})
			if err != nil {
				t.Fatalf("regex search: %v", err)
			}
			if len(reResp.Matches) != 1 || reResp.Matches[0].Line != 3 {
				t.Fatalf("regex matches = %+v, want main.go line 3", reResp.Matches)
			}

			// 6. Anonymous cannot search a private slice (Unauthenticated), and non-member bob gets PermissionDenied.
			if _, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
				Query: "WidgetToken",
				Slice: &corev1.SliceRef{Account: "acme", Slice: "secret"},
			}); status.Code(err) != codes.Unauthenticated {
				t.Fatalf("anon private slice err = %v, want Unauthenticated", err)
			}
			bobCtx := authctx.WithSubjectID(context.Background(), "user_bob")
			if _, err := svc.SearchCode(bobCtx, &corev1.SearchCodeRequest{
				Query: "WidgetToken",
				Slice: &corev1.SliceRef{Account: "acme", Slice: "secret"},
			}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("bob private slice err = %v, want PermissionDenied", err)
			}

			// 7. Anonymous account search on "acme" sees ONLY public slice paths, never /acme/secret.
			anonAcctResp, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
				Query:   "WidgetToken",
				Account: "acme",
			})
			if err != nil {
				t.Fatalf("anon account search: %v", err)
			}
			for _, m := range anonAcctResp.Matches {
				if strings.HasPrefix(m.Path, "/acme/secret") {
					t.Fatalf("leaked private path to anonymous account search: %s", m.Path)
				}
				if m.GetSlice().GetSlice() != "app" {
					t.Fatalf("expected public slice acme:app attached to %s, got %+v", m.Path, m.Slice)
				}
			}
			if len(anonAcctResp.Matches) != 2 {
				t.Fatalf("anon account matches = %d, want 2", len(anonAcctResp.Matches))
			}

			// 8. Member (alice) global search sees acme (public + private) and sharedorg/sdk,
			//    NEVER secretorg/vault, and prefers dedicated non-home slices for links.
			globalResp, err := svc.SearchCode(aliceCtx, &corev1.SearchCodeRequest{
				Query: "WidgetToken",
			})
			if err != nil {
				t.Fatalf("alice global search: %v", err)
			}
			seen := make(map[string]*corev1.SliceRef, len(globalResp.Matches))
			for _, m := range globalResp.Matches {
				if strings.HasPrefix(m.Path, "/secretorg/") {
					t.Fatalf("tenant isolation breach: alice saw %s", m.Path)
				}
				seen[m.Path] = m.Slice
			}
			if len(seen) != 4 {
				t.Fatalf("alice global matched paths = %+v, want 4 (/acme/app/*, /acme/secret/*, /sharedorg/sdk/*)", seen)
			}
			if seen["/acme/app/main.go"].GetSlice() != "app" {
				t.Fatalf("expected dedicated slice acme:app over home, got %+v", seen["/acme/app/main.go"])
			}
			if seen["/acme/secret/keys.go"].GetSlice() != "secret" {
				t.Fatalf("expected acme:secret for /acme/secret/keys.go, got %+v", seen["/acme/secret/keys.go"])
			}
			if seen["/sharedorg/sdk/client.go"].GetAccount() != "sharedorg" || seen["/sharedorg/sdk/client.go"].GetSlice() != "sdk" {
				t.Fatalf("expected sharedorg:sdk for shared file, got %+v", seen["/sharedorg/sdk/client.go"])
			}

			// 9. Path prefix escape attempt (/secretorg) returns 0 matches, never leaks.
			escapeResp, err := svc.SearchCode(aliceCtx, &corev1.SearchCodeRequest{
				Query:      "WidgetToken",
				PathPrefix: "/secretorg",
			})
			if err != nil {
				t.Fatalf("escape attempt err: %v", err)
			}
			if len(escapeResp.Matches) != 0 {
				t.Fatalf("path_prefix escape leaked %+v", escapeResp.Matches)
			}
		})
	}
}

func TestRepositoryServiceSearchCode_ValidationAndScopedKey(t *testing.T) {
	svc, _, mem, _ := setupSearchCodeFixture(t, true)
	anonCtx := context.Background()

	// Empty query -> InvalidArgument.
	if _, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
		Query: "   ",
		Slice: &corev1.SliceRef{Account: "acme", Slice: "app"},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty query err = %v, want InvalidArgument", err)
	}

	// Anonymous global search without slice or account -> InvalidArgument.
	if _, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
		Query: "WidgetToken",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("anon global search err = %v, want InvalidArgument", err)
	}

	// Invalid regex -> InvalidArgument.
	if _, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
		Query: "[unclosed",
		Regex: true,
		Slice: &corev1.SliceRef{Account: "acme", Slice: "app"},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid regex err = %v, want InvalidArgument", err)
	}

	// Short 2-char query on a narrow small slice still works cleanly.
	shortResp, err := svc.SearchCode(anonCtx, &corev1.SearchCodeRequest{
		Query: "Wi",
		Slice: &corev1.SliceRef{Account: "acme", Slice: "app"},
	})
	if err != nil {
		t.Fatalf("short narrow query err = %v", err)
	}
	if len(shortResp.Matches) != 2 {
		t.Fatalf("short narrow query got %d matches, want 2", len(shortResp.Matches))
	}

	// Slice-scoped API key for alice restricted ONLY to acme:app cannot see /acme/secret.
	appSlice, err := mem.Slices.Resolve(context.Background(), &corev1.SliceRef{Account: "acme", Slice: "app"})
	if err != nil {
		t.Fatal(err)
	}
	scopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:     "user_alice",
		KeyID:         "key_scoped",
		HasSliceScope: true,
		SliceIDs:      []string{appSlice.Id},
	})
	resp, err := svc.SearchCode(scopedCtx, &corev1.SearchCodeRequest{
		Query: "WidgetToken",
	})
	if err != nil {
		t.Fatalf("scoped key global search: %v", err)
	}
	if len(resp.Matches) != 2 {
		t.Fatalf("scoped key got %d matches (%+v), want 2 (only acme:app)", len(resp.Matches), resp.Matches)
	}
	for _, m := range resp.Matches {
		if strings.HasPrefix(m.Path, "/acme/secret") || strings.HasPrefix(m.Path, "/sharedorg") {
			t.Fatalf("scoped key leaked path outside allowed slice: %s", m.Path)
		}
	}
}

func TestRepositoryServiceSearchCode_MultiAccountScopedFallback(t *testing.T) {
	ctx := context.Background()
	svc, repo, mem, commit := setupSearchCodeFixture(t, false)

	// Give alice 25 extra empty accounts (like bot/agent accounts with no files in tree)
	// in addition to acme + sharedorg/sdk to verify empty roots are pruned before fanout caps.
	for i := 0; i < 25; i++ {
		mem.AddAccount("user_alice", "emptyacct"+string(rune('a'+i)))
	}

	// Build ONLY per-account scoped manifests (no unified global manifest).
	searchSvc, err := searchshard.NewService(searchshard.ServiceConfig{
		Objects: mem.Objects,
		Commits: repo,
		Trees:   repo.trees,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := searchSvc.IndexScopeCommit(ctx, "acme", commit.Id); err != nil {
		t.Fatalf("IndexScopeCommit(acme): %v", err)
	}
	if _, err := searchSvc.IndexScopeCommit(ctx, "sharedorg", commit.Id); err != nil {
		t.Fatalf("IndexScopeCommit(sharedorg): %v", err)
	}
	svc.SearchIndex = searchSvc

	aliceCtx := authctx.WithSubjectID(ctx, "user_alice")
	resp, err := svc.SearchCode(aliceCtx, &corev1.SearchCodeRequest{
		Query: "WidgetToken",
	})
	if err != nil {
		t.Fatalf("multi-account scoped global search: %v", err)
	}
	if resp.IndexSource != "searchshard" {
		t.Fatalf("IndexSource = %q, want searchshard", resp.IndexSource)
	}
	if len(resp.Matches) != 4 {
		t.Fatalf("got %d matches (%+v), want 4 across acme + sharedorg/sdk (ignoring empty alicepersonal)", len(resp.Matches), resp.Matches)
	}
	for _, m := range resp.Matches {
		if strings.HasPrefix(m.Path, "/secretorg/") {
			t.Fatalf("leaked unauthorized tenant path: %s", m.Path)
		}
	}
}

// TestRepositoryServiceSearchCode_MultiAccountPerAccountRefs verifies that
// unscoped cross-account search (`gs search --all`) fans out to each readable
// account's authoritative per-account ref (instead of falling back to a frozen
// refs/global/main) and merges matches cleanly without cross-tenant leakage.
func TestRepositoryServiceSearchCode_MultiAccountPerAccountRefs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		useShards bool
		wantSrc   string
	}{
		{name: "live_scan", useShards: false, wantSrc: "live_scan"},
		{name: "searchshard", useShards: true, wantSrc: "searchshard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, repo, mem, frozenGlobal := setupSearchCodeFixture(t, false)
			mem.AddAccount("user_alice", "emptyacct")

			// Migrate every account onto its own per-account ref while leaving
			// refs/global/main frozen at the pre-migration commit.
			for _, acct := range []string{"acme", "sharedorg", "secretorg", "emptyacct"} {
				if _, _, err := mem.Repository.EnsureAccountRef(ctx, acct); err != nil {
					t.Fatalf("EnsureAccountRef(%s): %v", acct, err)
				}
			}

			// Land new post-migration commits ONLY on each account's ref.
			acmeCommit := repo.applyCommitOnRef(t, ctx, "refs/accounts/acme/main", frozenGlobal.Id,
				makeSearchEdit(t, ctx, mem.Objects, "/acme/app/post_mig.go", "package app\nconst PostMigrationNeedle = \"acme-v2\"\n"),
			)
			sharedCommit := repo.applyCommitOnRef(t, ctx, "refs/accounts/sharedorg/main", frozenGlobal.Id,
				makeSearchEdit(t, ctx, mem.Objects, "/sharedorg/sdk/post_mig.go", "package sdk\nconst PostMigrationNeedle = \"shared-v2\"\n"),
			)
			secretCommit := repo.applyCommitOnRef(t, ctx, "refs/accounts/secretorg/main", frozenGlobal.Id,
				makeSearchEdit(t, ctx, mem.Objects, "/secretorg/vault/post_mig.go", "package vault\nconst PostMigrationNeedle = \"secret-v2\"\n"),
			)
			// Leave refs/accounts/emptyacct/main absent (ErrNotFound) to verify
			// uninitialized per-account refs are skipped gracefully.

			if tc.useShards {
				searchSvc, err := searchshard.NewService(searchshard.ServiceConfig{
					Objects: mem.Objects,
					Commits: repo,
					Trees:   repo.trees,
				})
				if err != nil {
					t.Fatalf("NewService: %v", err)
				}
				if _, err := searchSvc.IndexScopeCommit(ctx, "acme", acmeCommit.Id); err != nil {
					t.Fatalf("IndexScopeCommit(acme): %v", err)
				}
				if _, err := searchSvc.IndexScopeCommit(ctx, "sharedorg", sharedCommit.Id); err != nil {
					t.Fatalf("IndexScopeCommit(sharedorg): %v", err)
				}
				if _, err := searchSvc.IndexScopeCommit(ctx, "secretorg", secretCommit.Id); err != nil {
					t.Fatalf("IndexScopeCommit(secretorg): %v", err)
				}
				svc.SearchIndex = searchSvc
			}

			aliceCtx := authctx.WithSubjectID(ctx, "user_alice")
			resp, err := svc.SearchCode(aliceCtx, &corev1.SearchCodeRequest{
				Query: "PostMigrationNeedle",
			})
			if err != nil {
				t.Fatalf("cross-account SearchCode failed: %v", err)
			}
			if resp.IndexSource != tc.wantSrc {
				t.Fatalf("IndexSource = %q, want %q", resp.IndexSource, tc.wantSrc)
			}
			if len(resp.Matches) != 2 {
				t.Fatalf("got %d matches (%+v), want 2 across acme and sharedorg/sdk", len(resp.Matches), resp.Matches)
			}
			if resp.Matches[0].Path != "/acme/app/post_mig.go" || resp.Matches[1].Path != "/sharedorg/sdk/post_mig.go" {
				t.Fatalf("unexpected match paths: %+v", resp.Matches)
			}
			for _, m := range resp.Matches {
				if strings.HasPrefix(m.Path, "/secretorg/") {
					t.Fatalf("leaked unauthorized tenant match: %s", m.Path)
				}
			}
		})
	}
}

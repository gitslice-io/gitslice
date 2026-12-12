package cache_test

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/service/cache"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type cacheTestEnv struct {
	mem         *memory.Stores
	svc         *cache.Service
	now         time.Time
	ownerCtx    context.Context
	writerCtx   context.Context
	contribCtx  context.Context
	contrib2Ctx context.Context
	readerCtx   context.Context
	outsiderCtx context.Context
	privateRef  *corev1.SliceRef
	otherRef    *corev1.SliceRef
	publicRef   *corev1.SliceRef
}

func newCacheTestEnv(t *testing.T) *cacheTestEnv {
	t.Helper()
	mem := memory.New()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	env := &cacheTestEnv{
		mem:        mem,
		now:        now,
		privateRef: &corev1.SliceRef{Account: "acme", Slice: "app"},
		otherRef:   &corev1.SliceRef{Account: "otherorg", Slice: "secret"},
		publicRef:  &corev1.SliceRef{Account: "acme", Slice: "oss"},
	}
	env.svc = &cache.Service{
		Auth:       mem.Auth,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Caches:     mem.Caches,
		Now:        func() time.Time { return env.now },
	}

	makeUser := func(id, username string) context.Context {
		mem.AddPersonalAccount(id, username)
		return authctx.WithSubjectID(context.Background(), id)
	}

	env.ownerCtx = makeUser("subj_owner", "alice")
	env.writerCtx = makeUser("subj_writer", "bob")
	env.contribCtx = makeUser("subj_contrib", "carol")
	env.contrib2Ctx = makeUser("subj_contrib2", "dave")
	env.readerCtx = makeUser("subj_reader", "erin")
	env.outsiderCtx = makeUser("subj_outsider", "mallory")

	mem.AddAccountRole("subj_owner", "acme", "owner")
	mem.AddAccountRole("subj_writer", "acme", "writer")
	mem.AddAccountRole("subj_contrib", "acme", "contributor")
	mem.AddAccountRole("subj_contrib2", "acme", "contributor")
	mem.AddAccountRole("subj_reader", "acme", "reader")
	mem.AddAccountRole("subj_outsider", "otherorg", "owner")

	mem.PutSlice(env.privateRef, []string{"/acme/app"}, "private")
	mem.PutSlice(env.publicRef, []string{"/acme/oss"}, "public")
	mem.PutSlice(env.otherRef, []string{"/otherorg/secret"}, "private")
	return env
}

func TestCacheServiceExactFallbackTTLExpiryAndEviction(t *testing.T) {
	env := newCacheTestEnv(t)

	// Commit snapshot #1 with 1h retention and max_snapshots=2.
	c1, err := env.svc.CommitCacheSnapshot(env.writerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:            env.privateRef,
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-lock1",
		Scope:            "main",
		RootTreeId:       "tree_lock1",
		TotalBytes:       10_000,
		FileCount:        42,
		RetentionSeconds: 3600,
		MaxSnapshots:     2,
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #1: %v", err)
	}
	if c1.GetSnapshot().GetCreatedByUsername() != "bob" {
		t.Fatalf("CreatedByUsername = %q, want bob", c1.GetSnapshot().GetCreatedByUsername())
	}

	// Commit snapshot #2 10s later with 2h retention.
	env.now = env.now.Add(10 * time.Second)
	c2, err := env.svc.CommitCacheSnapshot(env.writerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:            env.privateRef,
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-lock2",
		Scope:            "main",
		RootTreeId:       "tree_lock2",
		TotalBytes:       20_000,
		FileCount:        84,
		RetentionSeconds: 7200,
		MaxSnapshots:     2,
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #2: %v", err)
	}

	// Reader gets exact hit for lock1.
	env.now = env.now.Add(10 * time.Second)
	res, err := env.svc.ResolveCache(env.readerCtx, &corev1.ResolveCacheRequest{
		Slice:        env.privateRef,
		MountName:    "cargo-target",
		Key:          "rust-linux-amd64-lock1",
		FallbackKeys: []string{"rust-linux-amd64-"},
	})
	if err != nil {
		t.Fatalf("ResolveCache exact: %v", err)
	}
	if !res.GetHit() || !res.GetExactMatch() || res.GetSnapshot().GetId() != c1.GetSnapshot().GetId() {
		t.Fatalf("unexpected exact ResolveCache response: %+v", res)
	}

	// Reader misses exact lock3 and falls back to newest prefix match (lock2).
	res, err = env.svc.ResolveCache(env.readerCtx, &corev1.ResolveCacheRequest{
		Slice:        env.privateRef,
		MountName:    "cargo-target",
		Key:          "rust-linux-amd64-lock3",
		FallbackKeys: []string{"rust-darwin-arm64-", "rust-linux-amd64-"},
	})
	if err != nil {
		t.Fatalf("ResolveCache fallback: %v", err)
	}
	if !res.GetHit() || res.GetExactMatch() || res.GetSnapshot().GetId() != c2.GetSnapshot().GetId() || res.GetMatchedFallbackPrefix() != "rust-linux-amd64-" {
		t.Fatalf("unexpected fallback ResolveCache response: %+v", res)
	}

	// Advance past c1's 1h TTL: lock1 is expired and resolves via fallback to lock2.
	env.now = env.now.Add(3600 * time.Second)
	res, err = env.svc.ResolveCache(env.readerCtx, &corev1.ResolveCacheRequest{
		Slice:        env.privateRef,
		MountName:    "cargo-target",
		Key:          "rust-linux-amd64-lock1",
		FallbackKeys: []string{"rust-linux-amd64-"},
	})
	if err != nil {
		t.Fatalf("ResolveCache after expiry: %v", err)
	}
	if !res.GetHit() || res.GetExactMatch() || res.GetSnapshot().GetId() != c2.GetSnapshot().GetId() {
		t.Fatalf("expected fallback to c2 after c1 expiry, got: %+v", res)
	}

	// Commit lock3 with max_snapshots=2 -> prunes expired c1 (1 pruned, 0 evicted).
	c3, err := env.svc.CommitCacheSnapshot(env.writerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:            env.privateRef,
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-lock3",
		RootTreeId:       "tree_lock3",
		RetentionSeconds: 7200,
		MaxSnapshots:     2,
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #3: %v", err)
	}
	if c3.GetPrunedExpiredCount() != 1 || c3.GetEvictedOverflowCount() != 0 {
		t.Fatalf("c3 prune/evict = (%d, %d), want (1, 0)", c3.GetPrunedExpiredCount(), c3.GetEvictedOverflowCount())
	}

	// Commit lock4 with max_snapshots=2 -> evicts oldest live snapshot c2.
	env.now = env.now.Add(5 * time.Second)
	c4, err := env.svc.CommitCacheSnapshot(env.writerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:            env.privateRef,
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-lock4",
		RootTreeId:       "tree_lock4",
		RetentionSeconds: 7200,
		MaxSnapshots:     2,
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #4: %v", err)
	}
	if c4.GetPrunedExpiredCount() != 0 || c4.GetEvictedOverflowCount() != 1 {
		t.Fatalf("c4 prune/evict = (%d, %d), want (0, 1)", c4.GetPrunedExpiredCount(), c4.GetEvictedOverflowCount())
	}

	listed, err := env.svc.ListCacheSnapshots(env.readerCtx, &corev1.ListCacheSnapshotsRequest{
		Slice:     env.privateRef,
		MountName: "cargo-target",
	})
	if err != nil {
		t.Fatalf("ListCacheSnapshots: %v", err)
	}
	if len(listed.GetSnapshots()) != 2 || listed.GetSnapshots()[0].GetKey() != "rust-linux-amd64-lock4" || listed.GetSnapshots()[1].GetKey() != "rust-linux-amd64-lock3" {
		t.Fatalf("unexpected listed snapshots: %+v", listed.GetSnapshots())
	}
}

func TestCacheServiceDraftVsMainIsolationAndPoisoningPrevention(t *testing.T) {
	env := newCacheTestEnv(t)

	// Writer commits trusted main snapshot.
	mainResp, err := env.svc.CommitCacheSnapshot(env.writerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:      env.privateRef,
		MountName:  "node-modules",
		Key:        "pnpm-linux-amd64-base",
		Scope:      "main",
		RootTreeId: "tree_main",
	})
	if err != nil {
		t.Fatalf("commit main: %v", err)
	}

	// Contributor CANNOT write into main (cache-poisoning prevention).
	_, err = env.svc.CommitCacheSnapshot(env.contribCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:      env.privateRef,
		MountName:  "node-modules",
		Key:        "pnpm-linux-amd64-base",
		Scope:      "main",
		RootTreeId: "tree_poison",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("contributor main write err = %v, want PermissionDenied", err)
	}

	// Even a writer CANNOT commit an unlanded draft changeset into main scope.
	openCS, err := env.mem.Changesets.Create(context.Background(), "subj_writer", &corev1.CreateChangesetRequest{
		AuthoringSlice: env.privateRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "mem_root",
		Title:          "WIP draft",
	})
	if err != nil {
		t.Fatalf("create open changeset: %v", err)
	}
	_, err = env.svc.CommitCacheSnapshot(env.writerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:       env.privateRef,
		MountName:   "node-modules",
		Key:         "pnpm-linux-amd64-base",
		Scope:       "main",
		RootTreeId:  "tree_unlanded",
		ChangesetId: openCS.GetId(),
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unlanded changeset main write err = %v, want PermissionDenied", err)
	}

	// Contributor CAN write into their isolated draft scope.
	env.now = env.now.Add(5 * time.Second)
	draft1, err := env.svc.CommitCacheSnapshot(env.contribCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:       env.privateRef,
		MountName:   "node-modules",
		Key:         "pnpm-linux-amd64-base",
		Scope:       "draft:" + openCS.GetId(),
		RootTreeId:  "tree_draft1",
		ChangesetId: openCS.GetId(),
	})
	if err != nil {
		t.Fatalf("contributor draft write: %v", err)
	}

	// Another draft writes a unique key.
	env.now = env.now.Add(5 * time.Second)
	_, err = env.svc.CommitCacheSnapshot(env.contrib2Ctx, &corev1.CommitCacheSnapshotRequest{
		Slice:      env.privateRef,
		MountName:  "node-modules",
		Key:        "pnpm-linux-amd64-draft2-only",
		Scope:      "draft:cs_other",
		RootTreeId: "tree_draft2",
	})
	if err != nil {
		t.Fatalf("contrib2 draft write: %v", err)
	}

	// Main lookup still resolves main snapshot (never poisoned by draft1).
	mainRes, err := env.svc.ResolveCache(env.readerCtx, &corev1.ResolveCacheRequest{
		Slice:     env.privateRef,
		MountName: "node-modules",
		Key:       "pnpm-linux-amd64-base",
		Scope:     "main",
	})
	if err != nil || !mainRes.GetHit() || mainRes.GetSnapshot().GetId() != mainResp.GetSnapshot().GetId() {
		t.Fatalf("main resolve = %+v, err=%v", mainRes, err)
	}

	// Draft1 reads its own exact match first.
	d1Res, err := env.svc.ResolveCache(env.contribCtx, &corev1.ResolveCacheRequest{
		Slice:     env.privateRef,
		MountName: "node-modules",
		Key:       "pnpm-linux-amd64-base",
		Scope:     "draft:" + openCS.GetId(),
	})
	if err != nil || !d1Res.GetHit() || d1Res.GetSnapshot().GetId() != draft1.GetSnapshot().GetId() {
		t.Fatalf("draft1 exact resolve = %+v, err=%v", d1Res, err)
	}

	// Draft1 can read main snapshots via fallback, but NEVER sees draft:cs_other.
	d1MissOther, err := env.svc.ResolveCache(env.contribCtx, &corev1.ResolveCacheRequest{
		Slice:        env.privateRef,
		MountName:    "node-modules",
		Key:          "pnpm-linux-amd64-draft2-only",
		FallbackKeys: []string{"pnpm-linux-amd64-draft2-"},
		Scope:        "draft:" + openCS.GetId(),
	})
	if err != nil || d1MissOther.GetHit() {
		t.Fatalf("draft1 must not see draft:cs_other, got %+v, err=%v", d1MissOther, err)
	}

	// Draft with no own snapshot reads main snapshot seamlessly.
	d3Res, err := env.svc.ResolveCache(env.contribCtx, &corev1.ResolveCacheRequest{
		Slice:     env.privateRef,
		MountName: "node-modules",
		Key:       "pnpm-linux-amd64-base",
		Scope:     "draft:cs_fresh",
	})
	if err != nil || !d3Res.GetHit() || d3Res.GetSnapshot().GetId() != mainResp.GetSnapshot().GetId() {
		t.Fatalf("fresh draft should inherit main snapshot, got %+v, err=%v", d3Res, err)
	}

	// Once the changeset is submitted/landed, a writer CAN commit it to main scope.
	if _, err := env.mem.Changesets.MarkSubmittedFromExternal(context.Background(), openCS.GetId(), "commit_landed_1"); err != nil {
		t.Fatalf("MarkSubmittedFromExternal: %v", err)
	}
	env.now = env.now.Add(5 * time.Second)
	landedResp, err := env.svc.CommitCacheSnapshot(env.writerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:       env.privateRef,
		MountName:   "node-modules",
		Key:         "pnpm-linux-amd64-landed",
		Scope:       "main",
		RootTreeId:  "tree_landed",
		ChangesetId: openCS.GetId(),
	})
	if err != nil || landedResp.GetSnapshot().GetScope() != "main" {
		t.Fatalf("landed changeset main write failed: %+v, err=%v", landedResp, err)
	}

	// Cross-slice changeset cannot be attached to another slice's cache commit.
	otherCS, err := env.mem.Changesets.Create(context.Background(), "subj_outsider", &corev1.CreateChangesetRequest{
		AuthoringSlice: env.otherRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "mem_root",
		Title:          "Other slice CS",
	})
	if err != nil {
		t.Fatalf("create other changeset: %v", err)
	}
	if _, err := env.svc.CommitCacheSnapshot(env.ownerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice:       env.privateRef,
		MountName:   "node-modules",
		Key:         "pnpm-linux-amd64-xslice",
		Scope:       "draft:" + otherCS.GetId(),
		RootTreeId:  "tree_xslice",
		ChangesetId: otherCS.GetId(),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-slice changeset commit err = %v, want PermissionDenied", err)
	}

	// Contributor can delete their own draft snapshot, NOT main or another contributor's draft.
	if _, err := env.svc.DeleteCacheSnapshot(env.contribCtx, &corev1.DeleteCacheSnapshotRequest{
		Slice:      env.privateRef,
		SnapshotId: mainResp.GetSnapshot().GetId(),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("contributor delete main err = %v, want PermissionDenied", err)
	}
	if _, err := env.svc.DeleteCacheSnapshot(env.contrib2Ctx, &corev1.DeleteCacheSnapshotRequest{
		Slice:      env.privateRef,
		SnapshotId: draft1.GetSnapshot().GetId(),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("contrib2 delete contrib1 draft err = %v, want PermissionDenied", err)
	}
	if _, err := env.svc.DeleteCacheSnapshot(env.contribCtx, &corev1.DeleteCacheSnapshotRequest{
		Slice:      env.privateRef,
		SnapshotId: draft1.GetSnapshot().GetId(),
	}); err != nil {
		t.Fatalf("contrib1 delete own draft failed: %v", err)
	}
}

func TestCacheServiceSliceACLRejection(t *testing.T) {
	env := newCacheTestEnv(t)

	// Seed a snapshot in acme/app (private) and otherorg/secret (private).
	acmeSnap, err := env.svc.CommitCacheSnapshot(env.ownerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice: env.privateRef, MountName: "target", Key: "k1", RootTreeId: "tree_a",
	})
	if err != nil {
		t.Fatalf("seed acme/app: %v", err)
	}
	otherSnap, err := env.svc.CommitCacheSnapshot(env.outsiderCtx, &corev1.CommitCacheSnapshotRequest{
		Slice: env.otherRef, MountName: "target", Key: "k1", RootTreeId: "tree_o",
	})
	if err != nil {
		t.Fatalf("seed otherorg/secret: %v", err)
	}

	// Unauthenticated request rejected.
	if _, err := env.svc.ResolveCache(context.Background(), &corev1.ResolveCacheRequest{
		Slice: env.privateRef, MountName: "target", Key: "k1",
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated ResolveCache err = %v, want Unauthenticated", err)
	}

	// Cross-account outsider rejected on all private slice operations.
	if _, err := env.svc.ResolveCache(env.outsiderCtx, &corev1.ResolveCacheRequest{
		Slice: env.privateRef, MountName: "target", Key: "k1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider ResolveCache err = %v, want PermissionDenied", err)
	}
	if _, err := env.svc.ListCacheSnapshots(env.outsiderCtx, &corev1.ListCacheSnapshotsRequest{
		Slice: env.privateRef,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider ListCacheSnapshots err = %v, want PermissionDenied", err)
	}
	if _, err := env.svc.CommitCacheSnapshot(env.outsiderCtx, &corev1.CommitCacheSnapshotRequest{
		Slice: env.privateRef, MountName: "target", Key: "k2", Scope: "draft:cs_x", RootTreeId: "tree_x",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider CommitCacheSnapshot err = %v, want PermissionDenied", err)
	}
	if _, err := env.svc.DeleteCacheSnapshot(env.outsiderCtx, &corev1.DeleteCacheSnapshotRequest{
		Slice: env.privateRef, SnapshotId: acmeSnap.GetSnapshot().GetId(),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider DeleteCacheSnapshot err = %v, want PermissionDenied", err)
	}

	// Cross-slice delete attempt (owner of acme tries to delete otherorg's snapshot ID via acme/app) returns NotFound.
	if _, err := env.svc.DeleteCacheSnapshot(env.ownerCtx, &corev1.DeleteCacheSnapshotRequest{
		Slice: env.privateRef, SnapshotId: otherSnap.GetSnapshot().GetId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("cross-slice DeleteCacheSnapshot err = %v, want NotFound", err)
	}

	// Reader cannot commit (main or draft) or delete.
	if _, err := env.svc.CommitCacheSnapshot(env.readerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice: env.privateRef, MountName: "target", Key: "k3", Scope: "draft:cs_r", RootTreeId: "tree_r",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reader CommitCacheSnapshot err = %v, want PermissionDenied", err)
	}
	if _, err := env.svc.DeleteCacheSnapshot(env.readerCtx, &corev1.DeleteCacheSnapshotRequest{
		Slice: env.privateRef, SnapshotId: acmeSnap.GetSnapshot().GetId(),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reader DeleteCacheSnapshot err = %v, want PermissionDenied", err)
	}

	// Scoped API key: owner with a reader-capped API key cannot commit.
	readerKeyCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID: "subj_owner",
		KeyID:     "key_ro",
		MaxRole:   "reader",
	})
	if _, err := env.svc.CommitCacheSnapshot(readerKeyCtx, &corev1.CommitCacheSnapshotRequest{
		Slice: env.privateRef, MountName: "target", Key: "k_keyro", Scope: "main", RootTreeId: "tree_ro",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reader-capped key CommitCacheSnapshot err = %v, want PermissionDenied", err)
	}

	// Public slice: non-member can read/resolve, CANNOT write even to a draft scope.
	if _, err := env.svc.CommitCacheSnapshot(env.ownerCtx, &corev1.CommitCacheSnapshotRequest{
		Slice: env.publicRef, MountName: "target", Key: "kpub", RootTreeId: "tree_pub",
	}); err != nil {
		t.Fatalf("seed public slice: %v", err)
	}
	pubRes, err := env.svc.ResolveCache(env.outsiderCtx, &corev1.ResolveCacheRequest{
		Slice: env.publicRef, MountName: "target", Key: "kpub",
	})
	if err != nil || !pubRes.GetHit() {
		t.Fatalf("outsider read on public slice failed: %+v, err=%v", pubRes, err)
	}
	if _, err := env.svc.CommitCacheSnapshot(env.outsiderCtx, &corev1.CommitCacheSnapshotRequest{
		Slice: env.publicRef, MountName: "target", Key: "kpub2", Scope: "draft:cs_pub", RootTreeId: "tree_pub2",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider draft write on public slice err = %v, want PermissionDenied", err)
	}
}

func TestCacheServiceInputValidationAndUnavailable(t *testing.T) {
	env := newCacheTestEnv(t)

	badReqs := []*corev1.CommitCacheSnapshotRequest{
		{Slice: nil, MountName: "target", Key: "k", RootTreeId: "t"},
		{Slice: env.privateRef, MountName: "../bad", Key: "k", RootTreeId: "t"},
		{Slice: env.privateRef, MountName: "target", Key: "bad key", RootTreeId: "t"},
		{Slice: env.privateRef, MountName: "target", Key: "../bad", RootTreeId: "t"},
		{Slice: env.privateRef, MountName: "target", Key: "k", Scope: "other:123", RootTreeId: "t"},
		{Slice: env.privateRef, MountName: "target", Key: "k", Scope: "draft:../evil", RootTreeId: "t"},
		{Slice: env.privateRef, MountName: "target", Key: "k", RootTreeId: ""},
		{Slice: env.privateRef, MountName: "target", Key: "k", RootTreeId: "../etc/passwd"},
		{Slice: env.privateRef, MountName: "target", Key: "k", RootTreeId: "sha256:a/b"},
		{Slice: env.privateRef, MountName: "target", Key: "k", RootTreeId: "t", TotalBytes: -1},
		{Slice: env.privateRef, MountName: "target", Key: "k", RootTreeId: "t", FileCount: -1},
		{Slice: env.privateRef, MountName: "target", Key: "k", RootTreeId: "t", RetentionSeconds: -5},
		{Slice: env.privateRef, MountName: "target", Key: "k", RootTreeId: "t", MaxSnapshots: -1},
	}
	for i, req := range badReqs {
		if _, err := env.svc.CommitCacheSnapshot(env.ownerCtx, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("badReqs[%d] err = %v, want InvalidArgument", i, err)
		}
	}

	unavail := &cache.Service{}
	if _, err := unavail.ResolveCache(env.ownerCtx, &corev1.ResolveCacheRequest{Slice: env.privateRef, MountName: "target", Key: "k"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("nil store ResolveCache err = %v, want Unavailable", err)
	}
}

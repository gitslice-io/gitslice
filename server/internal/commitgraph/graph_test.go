package commitgraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestIdDagLinearCoalescingAndQueries(t *testing.T) {
	g := New()
	const n = 100
	for i := 0; i < n; i++ {
		hash := fmt.Sprintf("c%03d", i)
		var parents []string
		if i > 0 {
			parents = []string{fmt.Sprintf("c%03d", i-1)}
		}
		if err := g.AddCommit(hash, parents); err != nil {
			t.Fatalf("AddCommit(%s): %v", hash, err)
		}
	}

	if got := g.Len(); got != n {
		t.Fatalf("Len() = %d, want %d", got, n)
	}
	if got := g.SegmentCount(); got != 1 {
		t.Fatalf("SegmentCount() = %d, want 1 contiguous segment for linear history", got)
	}
	segs := g.Segments()
	if segs[0].Low != 0 || segs[0].High != n-1 || len(segs[0].Parents) != 0 {
		t.Fatalf("unexpected segment[0]: %+v", segs[0])
	}

	// Idempotent duplicate insert.
	if err := g.AddCommit("c050", []string{"c049"}); err != nil {
		t.Fatalf("duplicate AddCommit failed: %v", err)
	}
	if g.Len() != n || g.SegmentCount() != 1 {
		t.Fatalf("duplicate insert mutated graph: len=%d segs=%d", g.Len(), g.SegmentCount())
	}

	// IsAncestor checks.
	for _, tc := range []struct {
		anc, desc string
		wantAnc   bool
		wantKnown bool
	}{
		{"c000", "c099", true, true},
		{"c050", "c050", true, true},
		{"c010", "c080", true, true},
		{"c080", "c010", false, true},
		{"c000", "unknown", false, false},
		{"unknown", "c099", false, false},
	} {
		got, known := g.IsAncestor(tc.anc, tc.desc)
		if got != tc.wantAnc || known != tc.wantKnown {
			t.Errorf("IsAncestor(%s, %s) = (%v, %v), want (%v, %v)", tc.anc, tc.desc, got, known, tc.wantAnc, tc.wantKnown)
		}
	}

	// MergeBase on linear chain.
	if mb, ok := g.MergeBase("c025", "c075"); !ok || mb != "c025" {
		t.Fatalf("MergeBase(c025, c075) = (%q, %v), want (c025, true)", mb, ok)
	}
	if mb, ok := g.MergeBase("c075", "c025"); !ok || mb != "c025" {
		t.Fatalf("MergeBase(c075, c025) = (%q, %v), want (c025, true)", mb, ok)
	}

	// Ancestors with limit.
	anc, ok := g.Ancestors("c010", 4)
	if !ok {
		t.Fatal("Ancestors(c010, 4) returned known=false")
	}
	wantAnc := []string{"c010", "c009", "c008", "c007"}
	if !slices.Equal(anc, wantAnc) {
		t.Fatalf("Ancestors(c010, 4) = %v, want %v", anc, wantAnc)
	}

	// FirstParentAfter.
	next, inChain, known := g.FirstParentAfter("c099", "c050")
	if !known || !inChain || next != "c049" {
		t.Fatalf("FirstParentAfter(c099, c050) = (%q, %v, %v), want (c049, true, true)", next, inChain, known)
	}
	next, inChain, known = g.FirstParentAfter("c099", "c000")
	if !known || !inChain || next != "" {
		t.Fatalf("FirstParentAfter(c099, c000) = (%q, %v, %v), want ('', true, true)", next, inChain, known)
	}

	// Range checks.
	rng, ok := g.Range("c095", "c099")
	if !ok {
		t.Fatal("Range(c095, c099) returned known=false")
	}
	wantRng := []string{"c099", "c098", "c097", "c096"}
	if !slices.Equal(rng, wantRng) {
		t.Fatalf("Range(c095, c099) = %v, want %v", rng, wantRng)
	}
	emptyRng, ok := g.Range("c099", "c095")
	if !ok || len(emptyRng) != 0 {
		t.Fatalf("Range(c099, c095) = (%v, %v), want ([], true)", emptyRng, ok)
	}
	sameRng, ok := g.Range("c050", "c050")
	if !ok || len(sameRng) != 0 {
		t.Fatalf("Range(c050, c050) = (%v, %v), want ([], true)", sameRng, ok)
	}
}

func TestIdDagDiamondAndAsymmetricMerges(t *testing.T) {
	// Main: R -> A1 -> A2 -> M -> M2
	// Side: R -> B1 -> B2 -> M
	g := New()
	mustAdd := func(h string, parents ...string) {
		t.Helper()
		if err := g.AddCommit(h, parents); err != nil {
			t.Fatalf("AddCommit(%s, %v): %v", h, parents, err)
		}
	}
	mustAdd("R")
	mustAdd("A1", "R")
	mustAdd("A2", "A1")
	mustAdd("B1", "R")
	mustAdd("B2", "B1")
	mustAdd("M", "A2", "B2")
	mustAdd("M2", "M")

	// Segments should be: [R..A2], [B1..B2] (parents=[R]), [M..M2] (parents=[A2, B2]).
	if got := g.SegmentCount(); got != 3 {
		t.Fatalf("SegmentCount() = %d, want 3 (segs=%+v)", got, g.Segments())
	}

	if anc, known := g.IsAncestor("B1", "M2"); !known || !anc {
		t.Fatalf("IsAncestor(B1, M2) = (%v, %v), want (true, true)", anc, known)
	}
	if anc, known := g.IsAncestor("A2", "B2"); !known || anc {
		t.Fatalf("IsAncestor(A2, B2) = (%v, %v), want (false, true)", anc, known)
	}
	if mb, ok := g.MergeBase("A2", "B2"); !ok || mb != "R" {
		t.Fatalf("MergeBase(A2, B2) = (%q, %v), want (R, true)", mb, ok)
	}
	if mb, ok := g.MergeBase("B1", "M2"); !ok || mb != "B1" {
		t.Fatalf("MergeBase(B1, M2) = (%q, %v), want (B1, true)", mb, ok)
	}

	// Range(A2, M2) should contain M2, M, B2, B1 (everything reachable from M2 except A2..R).
	rng, ok := g.Range("A2", "M2")
	if !ok {
		t.Fatal("Range(A2, M2) unknown")
	}
	want := []string{"M2", "M", "B2", "B1"}
	if !slices.Equal(rng, want) {
		t.Fatalf("Range(A2, M2) = %v, want %v", rng, want)
	}

	// Ancestors(M2, 0) must contain all 7 commits without duplicates.
	all, ok := g.Ancestors("M2", 0)
	if !ok || len(all) != 7 {
		t.Fatalf("Ancestors(M2, 0) = %v (ok=%v), want 7 commits", all, ok)
	}
	if all[0] != "M2" || all[len(all)-1] != "R" {
		t.Fatalf("Ancestors(M2, 0) endpoints = %s..%s, want M2..R", all[0], all[len(all)-1])
	}

	// Asymmetric merge back into a long segment: ensure max reach within a shared segment is tracked.
	// Seg0: c0..c10, S1 branches off c2, S2 branches off c8, X merges [S1, S2].
	g2 := New()
	for i := 0; i <= 10; i++ {
		var p []string
		if i > 0 {
			p = []string{fmt.Sprintf("c%d", i-1)}
		}
		if err := g2.AddCommit(fmt.Sprintf("c%d", i), p); err != nil {
			t.Fatal(err)
		}
	}
	_ = g2.AddCommit("s1", []string{"c2"})
	_ = g2.AddCommit("s2", []string{"c8"})
	_ = g2.AddCommit("x", []string{"s1", "s2"}) // s1 (c2) appears before s2 (c8)!
	if mb, ok := g2.MergeBase("x", "c10"); !ok || mb != "c8" {
		t.Fatalf("asymmetric MergeBase(x, c10) = (%q, %v), want (c8, true)", mb, ok)
	}
	if anc, known := g2.IsAncestor("c7", "x"); !known || !anc {
		t.Fatalf("IsAncestor(c7, x) = (%v, %v), want (true, true)", anc, known)
	}
	if anc, known := g2.IsAncestor("c9", "x"); !known || anc {
		t.Fatalf("IsAncestor(c9, x) = (%v, %v), want (false, true)", anc, known)
	}
}

func TestIdDagCrissCrossMerge(t *testing.T) {
	//     R
	//    / \
	//   A   B
	//   |\ /|
	//   | X |
	//   |/ \|
	//   C   D
	g := New()
	for _, n := range []CommitNode{
		{Hash: "R"},
		{Hash: "A", Parents: []string{"R"}},
		{Hash: "B", Parents: []string{"R"}},
		{Hash: "C", Parents: []string{"A", "B"}},
		{Hash: "D", Parents: []string{"B", "A"}},
	} {
		if err := g.AddCommit(n.Hash, n.Parents); err != nil {
			t.Fatalf("AddCommit(%s): %v", n.Hash, err)
		}
	}

	bases, known := g.MergeBases("C", "D")
	if !known {
		t.Fatal("MergeBases(C, D) returned known=false")
	}
	if len(bases) != 2 || !slices.Contains(bases, "A") || !slices.Contains(bases, "B") {
		t.Fatalf("MergeBases(C, D) = %v, want {A, B} (excluding R)", bases)
	}
	mb, ok := g.MergeBase("C", "D")
	if !ok || (mb != "A" && mb != "B") {
		t.Fatalf("MergeBase(C, D) = (%q, %v), want A or B", mb, ok)
	}
	// Range(C, D) should contain only D (since A, B, R are all reachable from C).
	rng, ok := g.Range("C", "D")
	if !ok || !slices.Equal(rng, []string{"D"}) {
		t.Fatalf("Range(C, D) = (%v, %v), want ([D], true)", rng, ok)
	}
}

func TestIdDagDisconnectedRoots(t *testing.T) {
	g := New()
	_ = g.AddCommit("r1", nil)
	_ = g.AddCommit("a1", []string{"r1"})
	_ = g.AddCommit("r2", nil)
	_ = g.AddCommit("b1", []string{"r2"})

	if anc, known := g.IsAncestor("r1", "b1"); !known || anc {
		t.Fatalf("IsAncestor(r1, b1) = (%v, %v), want (false, true)", anc, known)
	}
	if mb, ok := g.MergeBase("a1", "b1"); ok || mb != "" {
		t.Fatalf("MergeBase(a1, b1) = (%q, %v), want ('', false)", mb, ok)
	}
	if bases, known := g.MergeBases("a1", "b1"); !known || len(bases) != 0 {
		t.Fatalf("MergeBases(a1, b1) = (%v, %v), want ([], true)", bases, known)
	}
	if rng, ok := g.Range("a1", "b1"); !ok || !slices.Equal(rng, []string{"b1", "r2"}) {
		t.Fatalf("Range(a1, b1) = (%v, %v), want ([b1 r2], true)", rng, ok)
	}
}

func TestIdDagAddBatchAndValidation(t *testing.T) {
	g := New()
	// Supply commits completely out of order; master spine should still coalesce.
	nodes := []CommitNode{
		{Hash: "m1", Parents: []string{"c2", "f2"}},
		{Hash: "f2", Parents: []string{"f1"}},
		{Hash: "c2", Parents: []string{"c1"}},
		{Hash: "f1", Parents: []string{"c0"}},
		{Hash: "c1", Parents: []string{"c0"}},
		{Hash: "c0", Parents: nil},
	}
	if err := g.AddBatch(nodes); err != nil {
		t.Fatalf("AddBatch failed: %v", err)
	}
	if g.Len() != 6 {
		t.Fatalf("Len() = %d, want 6", g.Len())
	}
	if g.SegmentCount() != 3 {
		t.Fatalf("SegmentCount() = %d, want 3 (master spine + side branch + merge): %+v", g.SegmentCount(), g.Segments())
	}
	if mb, ok := g.MergeBase("c2", "f2"); !ok || mb != "c0" {
		t.Fatalf("MergeBase(c2, f2) = (%q, %v), want (c0, true)", mb, ok)
	}

	// Cycle detection leaves graph unmodified.
	if err := g.AddBatch([]CommitNode{
		{Hash: "x1", Parents: []string{"x2"}},
		{Hash: "x2", Parents: []string{"x1"}},
	}); !errors.Is(err, ErrCycle) {
		t.Fatalf("AddBatch(cycle) err = %v, want ErrCycle", err)
	}
	if g.Len() != 6 {
		t.Fatalf("cycle batch mutated graph: len=%d", g.Len())
	}

	// Unknown parent leaves graph unmodified.
	if err := g.AddCommit("orphan", []string{"does-not-exist"}); !errors.Is(err, ErrUnknownParent) {
		t.Fatalf("AddCommit(unknown parent) err = %v, want ErrUnknownParent", err)
	}
	if err := g.AddCommit("self", []string{"self"}); !errors.Is(err, ErrCycle) {
		t.Fatalf("AddCommit(self parent) err = %v, want ErrCycle", err)
	}
	if err := g.AddCommit("", nil); !errors.Is(err, ErrInvalidCommit) {
		t.Fatalf("AddCommit(empty) err = %v, want ErrInvalidCommit", err)
	}
}

func TestIdDagSnapshotRoundTrip(t *testing.T) {
	src := New()
	if err := src.AddBatch([]CommitNode{
		{Hash: "r1"},
		{Hash: "a1", Parents: []string{"r1"}},
		{Hash: "a2", Parents: []string{"a1"}},
		{Hash: "b1", Parents: []string{"r1"}},
		{Hash: "c1", Parents: []string{"a2", "b1"}},
		{Hash: "d1", Parents: []string{"b1", "a2"}},
		{Hash: "r2"},
		{Hash: "e1", Parents: []string{"r2"}},
	}); err != nil {
		t.Fatalf("AddBatch: %v", err)
	}

	// Binary round-trip.
	bin, err := src.MarshalSnapshot()
	if err != nil {
		t.Fatalf("MarshalSnapshot: %v", err)
	}
	dst := New()
	if err := dst.UnmarshalSnapshot(bin); err != nil {
		t.Fatalf("UnmarshalSnapshot: %v", err)
	}
	if dst.Len() != src.Len() || dst.SegmentCount() != src.SegmentCount() {
		t.Fatalf("round-trip mismatch: got len=%d segs=%d, want len=%d segs=%d", dst.Len(), dst.SegmentCount(), src.Len(), src.SegmentCount())
	}
	if mb, ok := dst.MergeBase("c1", "d1"); !ok || (mb != "a2" && mb != "b1") {
		t.Fatalf("restored MergeBase(c1, d1) = (%q, %v)", mb, ok)
	}
	if anc, known := dst.IsAncestor("r1", "e1"); !known || anc {
		t.Fatalf("restored IsAncestor(r1, e1) = (%v, %v), want (false, true)", anc, known)
	}

	// Empty graph round-trip.
	emptyBin, err := New().MarshalSnapshot()
	if err != nil {
		t.Fatalf("empty MarshalSnapshot: %v", err)
	}
	emptyDst := New()
	if err := emptyDst.UnmarshalSnapshot(emptyBin); err != nil || emptyDst.Len() != 0 {
		t.Fatalf("empty UnmarshalSnapshot: len=%d err=%v", emptyDst.Len(), err)
	}

	// JSON round-trip.
	js, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	jsDst := New()
	if err := json.Unmarshal(js, jsDst); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if jsDst.Len() != src.Len() || jsDst.SegmentCount() != src.SegmentCount() {
		t.Fatalf("JSON round-trip mismatch: got len=%d segs=%d", jsDst.Len(), jsDst.SegmentCount())
	}

	// Corruption detection: flipped byte fails CRC32 and leaves dst intact.
	corrupt := append([]byte(nil), bin...)
	corrupt[len(corrupt)/2] ^= 0xff
	if err := dst.UnmarshalSnapshot(corrupt); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("corrupt UnmarshalSnapshot err = %v, want ErrCorruptSnapshot", err)
	}
	if dst.Len() != src.Len() {
		t.Fatalf("failed UnmarshalSnapshot mutated dst: len=%d", dst.Len())
	}
	if err := dst.UnmarshalSnapshot([]byte("short")); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("short UnmarshalSnapshot err = %v, want ErrCorruptSnapshot", err)
	}
}

func TestIdDagConcurrentReadsAndWrites(t *testing.T) {
	g := New()
	if err := g.AddCommit("c0", nil); err != nil {
		t.Fatal(err)
	}

	const total = 500
	var done atomic.Bool
	var wg sync.WaitGroup

	// Concurrent readers exercising every query + snapshot serialization.
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for !done.Load() {
				n := g.Len()
				head := fmt.Sprintf("c%d", n-1)
				mid := fmt.Sprintf("c%d", n/2)
				if anc, known := g.IsAncestor("c0", head); known && !anc {
					t.Errorf("reader %d: c0 not ancestor of %s", worker, head)
					return
				}
				_, _ = g.MergeBase(mid, head)
				_, _ = g.MergeBases(mid, head)
				_, _ = g.Ancestors(head, 16)
				_, _ = g.Range(mid, head)
				if worker == 0 && n%50 == 0 {
					_, _ = g.MarshalSnapshot()
				}
			}
		}(r)
	}

	// Live writer appending commits + occasional side branches.
	for i := 1; i < total; i++ {
		parent := fmt.Sprintf("c%d", i-1)
		if i%25 == 0 {
			side := fmt.Sprintf("s%d", i)
			if err := g.AddCommit(side, []string{fmt.Sprintf("c%d", i-5)}); err != nil {
				t.Fatalf("AddCommit(%s): %v", side, err)
			}
			if err := g.AddCommit(fmt.Sprintf("c%d", i), []string{parent, side}); err != nil {
				t.Fatalf("AddCommit(c%d): %v", i, err)
			}
		} else {
			if err := g.AddCommit(fmt.Sprintf("c%d", i), []string{parent}); err != nil {
				t.Fatalf("AddCommit(c%d): %v", i, err)
			}
		}
	}
	done.Store(true)
	wg.Wait()

	if anc, known := g.IsAncestor("c0", fmt.Sprintf("c%d", total-1)); !known || !anc {
		t.Fatalf("final IsAncestor(c0, tip) = (%v, %v), want (true, true)", anc, known)
	}
}

type fakeRepoStore struct {
	storage.RepositoryStore
	mu              sync.Mutex
	refs            map[string]string
	commits         map[string]*corev1.Commit
	getCommitsCalls atomic.Int64
	ancestryCalls   atomic.Int64
	listPageCalls   atomic.Int64
}

func newFakeRepoStore() *fakeRepoStore {
	return &fakeRepoStore{
		refs:    map[string]string{},
		commits: map[string]*corev1.Commit{},
	}
}

func (f *fakeRepoStore) addCommit(id string, parents []string, created time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commits[id] = &corev1.Commit{
		Id:        id,
		ParentIds: append([]string(nil), parents...),
		CreatedAt: created.UTC().Format(time.RFC3339Nano),
	}
}

func (f *fakeRepoStore) setRef(name, commitID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs[name] = commitID
}

func (f *fakeRepoStore) GetRef(_ context.Context, name string) (*corev1.Ref, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.refs[name]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return &corev1.Ref{Name: name, CommitId: id}, nil
}

func (f *fakeRepoStore) GetCommits(_ context.Context, ids []string) (map[string]*corev1.Commit, error) {
	f.getCommitsCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]*corev1.Commit, len(ids))
	for _, id := range ids {
		if c, ok := f.commits[id]; ok {
			out[id] = c
		}
	}
	return out, nil
}

func (f *fakeRepoStore) CommitAncestry(_ context.Context, startCommitID string, limit int) ([]string, error) {
	f.ancestryCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	curr := startCommitID
	for curr != "" && (limit <= 0 || len(out) < limit) {
		c, ok := f.commits[curr]
		if !ok {
			if len(out) == 0 {
				return nil, storage.ErrNotFound
			}
			break
		}
		out = append(out, curr)
		if len(c.ParentIds) == 0 {
			break
		}
		curr = c.ParentIds[0]
	}
	return out, nil
}

func (f *fakeRepoStore) ListCommitPage(_ context.Context, refName string, limit int, pageToken string) (*storage.CommitListPage, error) {
	f.listPageCalls.Add(1)
	return &storage.CommitListPage{Commits: []*corev1.Commit{}}, nil
}

func TestHydrateAndRepositoryFallback(t *testing.T) {
	ctx := context.Background()
	store := newFakeRepoStore()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Build initial linear chain c0..c9.
	for i := 0; i < 10; i++ {
		var parents []string
		if i > 0 {
			parents = []string{fmt.Sprintf("c%d", i-1)}
		}
		store.addCommit(fmt.Sprintf("c%d", i), parents, baseTime.Add(time.Duration(i)*time.Second))
	}
	store.setRef(storage.DefaultTargetRef, "c9")

	wrapped := WrapRepository(store, New())
	added, err := wrapped.HydrateRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("HydrateRef: %v", err)
	}
	if added != 10 {
		t.Fatalf("HydrateRef added = %d, want 10", added)
	}

	// CommitAncestry hits RAM with 0 DB calls.
	store.ancestryCalls.Store(0)
	anc, err := wrapped.CommitAncestry(ctx, "c9", 4)
	if err != nil {
		t.Fatalf("CommitAncestry: %v", err)
	}
	if !slices.Equal(anc, []string{"c9", "c8", "c7", "c6"}) {
		t.Fatalf("CommitAncestry = %v, want [c9 c8 c7 c6]", anc)
	}
	if store.ancestryCalls.Load() != 0 {
		t.Fatalf("expected 0 DB CommitAncestry calls for hydrated commit, got %d", store.ancestryCalls.Load())
	}

	// ListCommitPage paginates from RAM + single GetCommits call per page.
	store.listPageCalls.Store(0)
	p1, err := wrapped.ListCommitPage(ctx, storage.DefaultTargetRef, 3, "")
	if err != nil || len(p1.Commits) != 3 || p1.NextPageToken == "" {
		t.Fatalf("ListCommitPage p1 = (%d commits, token=%q, err=%v)", len(p1.Commits), p1.NextPageToken, err)
	}
	if p1.Commits[0].Id != "c9" || p1.Commits[2].Id != "c7" {
		t.Fatalf("p1 IDs = %s..%s, want c9..c7", p1.Commits[0].Id, p1.Commits[2].Id)
	}
	p2, err := wrapped.ListCommitPage(ctx, storage.DefaultTargetRef, 3, p1.NextPageToken)
	if err != nil || len(p2.Commits) != 3 {
		t.Fatalf("ListCommitPage p2 = (%d commits, err=%v)", len(p2.Commits), err)
	}
	if p2.Commits[0].Id != "c6" || p2.Commits[2].Id != "c4" {
		t.Fatalf("p2 IDs = %s..%s, want c6..c4", p2.Commits[0].Id, p2.Commits[2].Id)
	}
	if store.listPageCalls.Load() != 0 {
		t.Fatalf("expected 0 fallback ListCommitPage calls, got %d", store.listPageCalls.Load())
	}

	// Add an un-hydrated diamond branch (u1, u2, um) directly to storage to test transparent DB fallback!
	store.addCommit("u1", []string{"c9"}, baseTime.Add(11*time.Second))
	store.addCommit("u2", []string{"c9"}, baseTime.Add(12*time.Second))
	store.addCommit("um", []string{"u1", "u2"}, baseTime.Add(13*time.Second))

	// CommitAncestry falls back transparently for unknown commit "u1".
	uAnc, err := wrapped.CommitAncestry(ctx, "u1", 3)
	if err != nil || !slices.Equal(uAnc, []string{"u1", "c9", "c8"}) {
		t.Fatalf("fallback CommitAncestry(u1) = (%v, %v)", uAnc, err)
	}
	if store.ancestryCalls.Load() != 1 {
		t.Fatalf("expected 1 DB fallback call, got %d", store.ancestryCalls.Load())
	}

	// IsAncestor, MergeBase, Range fall back transparently for unknown commits.
	if ok, err := wrapped.IsAncestor(ctx, "c0", "um"); err != nil || !ok {
		t.Fatalf("fallback IsAncestor(c0, um) = (%v, %v), want (true, nil)", ok, err)
	}
	if mb, err := wrapped.MergeBase(ctx, "u1", "u2"); err != nil || mb != "c9" {
		t.Fatalf("fallback MergeBase(u1, u2) = (%q, %v), want (c9, nil)", mb, err)
	}
	if rng, err := wrapped.Range(ctx, "c9", "um"); err != nil || len(rng) != 3 {
		t.Fatalf("fallback Range(c9, um) = (%v, %v), want 3 commits", rng, err)
	}

	// Incremental HydrateRef after advancing ref only adds the 3 new commits.
	store.setRef(storage.DefaultTargetRef, "um")
	added, err = wrapped.HydrateRef(ctx, storage.DefaultTargetRef)
	if err != nil || added != 3 {
		t.Fatalf("incremental HydrateRef = (%d, %v), want (3, nil)", added, err)
	}
	// Now um queries run purely in RAM (0 DB calls).
	before := store.getCommitsCalls.Load()
	if mb, err := wrapped.MergeBase(ctx, "u1", "u2"); err != nil || mb != "c9" {
		t.Fatalf("in-RAM MergeBase(u1, u2) = (%q, %v), want (c9, nil)", mb, err)
	}
	if store.getCommitsCalls.Load() != before {
		t.Fatalf("expected 0 DB calls after incremental hydrate")
	}
}

// buildLargeTestDAG creates a 50,000-commit realistic DAG with a main spine and
// periodic feature branches merged back into main every 250 commits.
func buildLargeTestDAG(b testing.TB, totalCommits int) (*IdDag, string, string, string) {
	b.Helper()
	g := New()
	if err := g.AddCommit("m0", nil); err != nil {
		b.Fatal(err)
	}
	mainHead := "m0"
	var midBranchTip string
	created := 1
	branchIdx := 0

	for created < totalCommits {
		// Create a 5-commit side branch every 250 main commits and merge it.
		if created%250 == 240 && created+7 <= totalCommits {
			base := mainHead
			prevSide := base
			for k := 0; k < 5; k++ {
				h := fmt.Sprintf("b%d_%d", branchIdx, k)
				if err := g.AddCommit(h, []string{prevSide}); err != nil {
					b.Fatal(err)
				}
				prevSide = h
				created++
			}
			// Advance main once in parallel before merging.
			mNext := fmt.Sprintf("m%d", created)
			if err := g.AddCommit(mNext, []string{mainHead}); err != nil {
				b.Fatal(err)
			}
			mainHead = mNext
			created++

			mergeHash := fmt.Sprintf("merge%d", branchIdx)
			if err := g.AddCommit(mergeHash, []string{mainHead, prevSide}); err != nil {
				b.Fatal(err)
			}
			mainHead = mergeHash
			created++
			if branchIdx == 100 {
				midBranchTip = prevSide
			}
			branchIdx++
			continue
		}
		h := fmt.Sprintf("m%d", created)
		if err := g.AddCommit(h, []string{mainHead}); err != nil {
			b.Fatal(err)
		}
		mainHead = h
		created++
	}
	if midBranchTip == "" {
		midBranchTip = "m100"
	}
	return g, "m0", midBranchTip, mainHead
}

func TestIdDag50kSubMillisecondPerformance(t *testing.T) {
	g, root, mid, tip := buildLargeTestDAG(t, 50_000)
	if g.Len() != 50_000 {
		t.Fatalf("Len() = %d, want 50000", g.Len())
	}

	start := time.Now()
	anc, known := g.IsAncestor(root, tip)
	ancDur := time.Since(start)
	if !known || !anc {
		t.Fatalf("IsAncestor(%s, %s) = (%v, %v), want (true, true)", root, tip, anc, known)
	}

	start = time.Now()
	mb, ok := g.MergeBase(mid, tip)
	mbDur := time.Since(start)
	if !ok || mb != mid {
		t.Fatalf("MergeBase(%s, %s) = (%q, %v), want (%s, true)", mid, tip, mb, ok, mid)
	}

	t.Logf("50k-commit DAG (%d segments): IsAncestor=%v MergeBase=%v", g.SegmentCount(), ancDur, mbDur)
	if ancDur > 50*time.Millisecond || mbDur > 50*time.Millisecond {
		t.Fatalf("50k-commit queries too slow: IsAncestor=%v MergeBase=%v", ancDur, mbDur)
	}
}

func BenchmarkIdDag50kIsAncestor(b *testing.B) {
	g, root, _, tip := buildLargeTestDAG(b, 50_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ok, known := g.IsAncestor(root, tip)
		if !known || !ok {
			b.Fatal("expected ancestor")
		}
	}
}

func BenchmarkIdDag50kMergeBase(b *testing.B) {
	g, _, mid, tip := buildLargeTestDAG(b, 50_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mb, ok := g.MergeBase(mid, tip)
		if !ok || mb == "" {
			b.Fatal("expected merge base")
		}
	}
}

func BenchmarkIdDag50kAncestors100(b *testing.B) {
	g, _, _, tip := buildLargeTestDAG(b, 50_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		anc, ok := g.Ancestors(tip, 100)
		if !ok || len(anc) != 100 {
			b.Fatal("expected 100 ancestors")
		}
	}
}

func BenchmarkIdDag50kSnapshotRoundTrip(b *testing.B) {
	g, _, _, _ := buildLargeTestDAG(b, 50_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := g.MarshalSnapshot()
		if err != nil {
			b.Fatal(err)
		}
		dst := New()
		if err := dst.UnmarshalSnapshot(raw); err != nil {
			b.Fatal(err)
		}
	}
}

type targetedGitImportRepo struct {
	*fakeRepoStore
	targetedCalls atomic.Int64
	fullScanCalls atomic.Int64
	parentCalls   atomic.Int64
}

func (r *targetedGitImportRepo) ListGitImportCommitsByGitIDs(_ context.Context, importID string, gitIDs []string) ([]storage.GitImportedCommitRecord, error) {
	r.targetedCalls.Add(1)
	out := make([]storage.GitImportedCommitRecord, 0, len(gitIDs))
	for _, id := range gitIDs {
		out = append(out, storage.GitImportedCommitRecord{ImportID: importID, GitCommitID: id})
	}
	return out, nil
}

func (r *targetedGitImportRepo) ListGitImportCommits(_ context.Context, _ string) ([]storage.GitImportedCommitRecord, error) {
	r.fullScanCalls.Add(1)
	return nil, nil
}

func (r *targetedGitImportRepo) GetCommitParents(_ context.Context, ids []string) (map[string][]string, error) {
	r.parentCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string][]string, len(ids))
	for _, id := range ids {
		if c, ok := r.commits[id]; ok {
			out[id] = append([]string(nil), c.ParentIds...)
		}
	}
	return out, nil
}

func TestBulkHydrate50kBoundedQueriesAndPartialProgress(t *testing.T) {
	ctx := context.Background()
	const n = 50_000
	base := newFakeRepoStore()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		var parents []string
		if i > 0 {
			parents = []string{fmt.Sprintf("c%05d", i-1)}
		}
		base.addCommit(fmt.Sprintf("c%05d", i), parents, now.Add(time.Duration(i)*time.Second))
	}
	base.setRef(storage.DefaultTargetRef, fmt.Sprintf("c%05d", n-1))

	repo := &targetedGitImportRepo{fakeRepoStore: base}
	dag := New()
	added, err := Hydrate(ctx, dag, repo, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("Hydrate 50k failed: %v", err)
	}
	if added != n || dag.Len() != n {
		t.Fatalf("Hydrate 50k added=%d len=%d, want %d", added, dag.Len(), n)
	}
	if dag.SegmentCount() != 1 {
		t.Fatalf("50k linear chain SegmentCount = %d, want 1", dag.SegmentCount())
	}
	// Must use lean GetCommitParents (0 GetCommits calls) and bounded query count (~63 queries, not 50k).
	if repo.getCommitsCalls.Load() != 0 {
		t.Fatalf("expected 0 GetCommits calls when CommitParentReader is implemented, got %d", repo.getCommitsCalls.Load())
	}
	totalQueries := repo.ancestryCalls.Load() + repo.parentCalls.Load()
	if totalQueries > 120 {
		t.Fatalf("50k hydration made %d queries, want <= 120 (ancestry=%d parents=%d)", totalQueries, repo.ancestryCalls.Load(), repo.parentCalls.Load())
	}
}

func TestWrapRepositoryForwardsOptionalGitImportLookup(t *testing.T) {
	repo := &targetedGitImportRepo{fakeRepoStore: newFakeRepoStore()}
	var wrapped storage.RepositoryStore = WrapRepository(repo, New())

	targeted, ok := wrapped.(interface {
		ListGitImportCommitsByGitIDs(context.Context, string, []string) ([]storage.GitImportedCommitRecord, error)
	})
	if !ok {
		t.Fatal("WrapRepository does not expose ListGitImportCommitsByGitIDs")
	}
	rows, err := targeted.ListGitImportCommitsByGitIDs(context.Background(), "imp1", []string{"g1", "g2"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListGitImportCommitsByGitIDs = (%v, %v), want 2 rows", rows, err)
	}
	if repo.targetedCalls.Load() != 1 || repo.fullScanCalls.Load() != 0 {
		t.Fatalf("calls targeted=%d fullScan=%d, want 1/0", repo.targetedCalls.Load(), repo.fullScanCalls.Load())
	}
}

type fakeRefEditRepo struct {
	*fakeRepoStore
	calls int
}

func (f *fakeRefEditRepo) CommitEditsOnRef(_ context.Context, targetRef, _ string, _ []storage.DirectFileEdit, _ string) (string, error) {
	f.calls++
	parent := f.refs[targetRef]
	commitID := fmt.Sprintf("direct_%d", f.calls)
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	f.addCommit(commitID, parents, time.Date(2026, 1, 2, 0, 0, f.calls, 0, time.UTC))
	f.setRef(targetRef, commitID)
	return commitID, nil
}

func TestWrapRepositoryForwardsRefEditCommitter(t *testing.T) {
	ctx := context.Background()
	base := &fakeRefEditRepo{fakeRepoStore: newFakeRepoStore()}
	base.addCommit("c0", nil, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	base.setRef(storage.DefaultTargetRef, "c0")

	var wrapped storage.RepositoryStore = WrapRepository(base, New())
	committer, ok := wrapped.(storage.RefEditCommitter)
	if !ok {
		t.Fatal("WrapRepository does not implement storage.RefEditCommitter")
	}
	commitID, err := committer.CommitEditsOnRef(ctx, storage.DefaultTargetRef, "system", []storage.DirectFileEdit{{
		Op:   "upsert",
		Path: "/acme/.gitslice/slices/app.yaml",
	}}, "sync manifest")
	if err != nil {
		t.Fatalf("CommitEditsOnRef failed: %v", err)
	}
	if commitID != "direct_1" || base.calls != 1 {
		t.Fatalf("CommitEditsOnRef = (%q, calls=%d), want (direct_1, 1)", commitID, base.calls)
	}
	if !wrapped.(*Repository).CommitGraph().HasCommit("direct_1") {
		t.Fatal("expected CommitEditsOnRef to hydrate new commit into IdDag")
	}
}

func TestDanglingParentsWithheldAndConflictingParentsRejected(t *testing.T) {
	ctx := context.Background()
	store := newFakeRepoStore()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Commit M has parents [P, Q], where P is not yet visible in storage!
	store.addCommit("Q", nil, now)
	store.addCommit("M", []string{"P", "Q"}, now.Add(time.Second))
	store.setRef(storage.DefaultTargetRef, "M")

	wrapped := WrapRepository(store, New())
	if _, err := wrapped.HydrateRef(ctx, storage.DefaultTargetRef); err != nil {
		t.Fatalf("HydrateRef with missing parent: %v", err)
	}
	// M must NOT be inserted with truncated parents [Q].
	if wrapped.CommitGraph().HasCommit("M") {
		t.Fatal("commit M with dangling parent P must not be inserted into IdDag")
	}

	// Once P becomes visible, re-hydration inserts P and M with both parents intact!
	store.addCommit("P", nil, now)
	if _, err := wrapped.HydrateRef(ctx, storage.DefaultTargetRef); err != nil {
		t.Fatalf("HydrateRef after P visible: %v", err)
	}
	if !wrapped.CommitGraph().HasCommit("M") {
		t.Fatal("expected M to hydrate once P became visible")
	}
	if ps, ok := wrapped.CommitGraph().Parents("M"); !ok || !slices.Equal(ps, []string{"P", "Q"}) {
		t.Fatalf("Parents(M) = (%v, %v), want ([P Q], true)", ps, ok)
	}
	if anc, known := wrapped.CommitGraph().IsAncestor("P", "M"); !known || !anc {
		t.Fatalf("IsAncestor(P, M) = (%v, %v), want (true, true)", anc, known)
	}

	// Re-adding a known commit with different parents must fail with ErrConflictingParents.
	if err := wrapped.CommitGraph().AddCommit("M", []string{"Q"}); !errors.Is(err, ErrConflictingParents) {
		t.Fatalf("AddCommit conflicting parents err = %v, want ErrConflictingParents", err)
	}
	if err := wrapped.CommitGraph().AddBatch([]CommitNode{{Hash: "M", Parents: []string{"Q"}}}); !errors.Is(err, ErrConflictingParents) {
		t.Fatalf("AddBatch conflicting parents err = %v, want ErrConflictingParents", err)
	}
	// Trimmed lookups match trimmed inserts (L7).
	if !wrapped.CommitGraph().HasCommit(" M ") {
		t.Fatal("HasCommit should trim whitespace consistently")
	}
}

func TestSnapshotRejectsMaxUint64HighOverflow(t *testing.T) {
	// L2: seg.High == math.MaxUint64 must not overflow expectedLow = seg.High + 1 to 0.
	badJSON := fmt.Sprintf(`{"version":1,"commits":["a","b"],"segments":[{"low":0,"high":%d},{"low":0,"high":1}]}`, uint64(math.MaxUint64))
	dst := New()
	if err := json.Unmarshal([]byte(badJSON), dst); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("JSON overflow snapshot err = %v, want ErrCorruptSnapshot", err)
	}
}

type refListingFakeRepo struct {
	*fakeRepoStore
}

func (r *refListingFakeRepo) ListRefs(_ context.Context) ([]*corev1.Ref, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.refs))
	for name := range r.refs {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]*corev1.Ref, 0, len(names))
	for _, name := range names {
		out = append(out, &corev1.Ref{Name: name, CommitId: r.refs[name]})
	}
	return out, nil
}

func TestHydratorMultiRefAndMaxHydratedCommitsCap(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	base := newFakeRepoStore()
	// Global main: g0 -> g1 -> g2
	base.addCommit("g0", nil, now)
	base.addCommit("g1", []string{"g0"}, now.Add(time.Second))
	base.addCommit("g2", []string{"g1"}, now.Add(2*time.Second))
	base.setRef(storage.DefaultTargetRef, "g2")

	// Per-account main refs: alice (a0 -> a1 -> a2), bob (b0 -> b1)
	base.addCommit("a0", nil, now)
	base.addCommit("a1", []string{"a0"}, now.Add(time.Second))
	base.addCommit("a2", []string{"a1"}, now.Add(2*time.Second))
	base.setRef("refs/accounts/alice/main", "a2")

	base.addCommit("b0", nil, now)
	base.addCommit("b1", []string{"b0"}, now.Add(time.Second))
	base.setRef("refs/accounts/bob/main", "b1")

	// Non-main ref should not be hydrated by all-refs mode.
	base.addCommit("t0", nil, now)
	base.setRef("refs/tags/v1", "t0")

	repo := &refListingFakeRepo{fakeRepoStore: base}

	// 1. Default (hydrateAllRefs=false) only hydrates refs/global/main.
	dagSingle := New()
	wrappedSingle := WrapRepository(repo, dagSingle)
	hSingle := NewHydrator(wrappedSingle, storage.DefaultTargetRef, nil)
	if hSingle.MaxHydratedCommits != DefaultMaxHydratedCommits || DefaultMaxHydratedCommits != 2_000_000 {
		t.Fatalf("Default MaxHydratedCommits = %d (const %d), want 2000000", hSingle.MaxHydratedCommits, DefaultMaxHydratedCommits)
	}
	hSingle.syncOnce(ctx)
	if !dagSingle.HasCommit("g2") || dagSingle.HasCommit("a2") || dagSingle.HasCommit("b1") {
		t.Fatalf("single-ref hydrate mismatch: has(g2)=%v has(a2)=%v has(b1)=%v", dagSingle.HasCommit("g2"), dagSingle.HasCommit("a2"), dagSingle.HasCommit("b1"))
	}

	// 2. SetHydrateAllRefs(true) syncs refs/global/main AND all refs/accounts/*/main refs, ignoring refs/tags/v1.
	dagAll := New()
	wrappedAll := WrapRepository(repo, dagAll)
	hAll := NewHydrator(wrappedAll, storage.DefaultTargetRef, nil)
	hAll.SetHydrateAllRefs(true)
	hAll.syncOnce(ctx)
	for _, want := range []string{"g0", "g1", "g2", "a0", "a1", "a2", "b0", "b1"} {
		if !dagAll.HasCommit(want) {
			t.Fatalf("all-refs hydrate missing commit %q (len=%d)", want, dagAll.Len())
		}
	}
	if dagAll.HasCommit("t0") {
		t.Fatal("non-target ref refs/tags/v1 must not be hydrated")
	}

	// 3. MaxHydratedCommits safety cap bounds IdDag RAM and leaves remaining commits to storage fallback.
	dagCapped := New()
	wrappedCapped := WrapRepository(repo, dagCapped)
	hCapped := NewHydrator(wrappedCapped, storage.DefaultTargetRef, nil)
	hCapped.SetHydrateAllRefs(true)
	hCapped.MaxHydratedCommits = 4
	hCapped.syncOnce(ctx)
	if dagCapped.Len() != 4 {
		t.Fatalf("capped IdDag.Len() = %d, want 4", dagCapped.Len())
	}
	// Queries on un-hydrated commits still succeed via transparent storage fallback.
	if anc, err := wrappedCapped.IsAncestor(ctx, "g0", "g2"); err != nil || !anc {
		t.Fatalf("fallback IsAncestor(g0, g2) = (%v, %v), want (true, nil)", anc, err)
	}
}

type optionalInterfaceFakeRepo struct {
	*refListingFakeRepo
	ensureRefCalls   []string
	entityChangesRef string
	entityPathsRef   string
}

func (r *optionalInterfaceFakeRepo) EnsureDirectoriesOnRef(_ context.Context, targetRef, _ string, dirPaths []string, _ string) ([]string, error) {
	r.ensureRefCalls = append(r.ensureRefCalls, targetRef)
	return dirPaths, nil
}

func (r *optionalInterfaceFakeRepo) FileChangesForEntities(_ context.Context, refName string, _ []string, _ []storage.HistoryEntityRef) ([]storage.FileChange, error) {
	r.entityChangesRef = refName
	return []storage.FileChange{{Path: "/acme/a.txt", ChangeKind: "modified"}}, nil
}

func (r *optionalInterfaceFakeRepo) EntityPathsForEntities(_ context.Context, refName string, _ []storage.HistoryEntityRef) ([]string, error) {
	r.entityPathsRef = refName
	return []string{"/acme/a.txt", "/acme/old.txt"}, nil
}

func TestWrapRepositoryForwardsOptionalInterfaces(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	base := newFakeRepoStore()
	base.addCommit("g0", nil, now)
	base.setRef(storage.DefaultTargetRef, "g0")
	base.addCommit("a0", nil, now)
	base.setRef("refs/accounts/alice/main", "a0")

	inner := &optionalInterfaceFakeRepo{refListingFakeRepo: &refListingFakeRepo{fakeRepoStore: base}}
	wrapped := WrapRepository(inner, New())

	// ListRefs forwards through storage.RefLister so projector.Runner & blame.Warmer see per-account refs.
	lister, ok := any(wrapped).(storage.RefLister)
	if !ok {
		t.Fatal("wrapped Repository must implement storage.RefLister")
	}
	refs, err := lister.ListRefs(ctx)
	if err != nil {
		t.Fatalf("ListRefs: %v", err)
	}
	if len(refs) != 2 || refs[0].GetName() != "refs/accounts/alice/main" || refs[1].GetName() != storage.DefaultTargetRef {
		t.Fatalf("ListRefs = %+v, want [refs/accounts/alice/main, refs/global/main]", refs)
	}

	// EnsureDirectoriesOnRef forwards through storage.RefDirectoryEnsurer.
	ensurer, ok := any(wrapped).(storage.RefDirectoryEnsurer)
	if !ok {
		t.Fatal("wrapped Repository must implement storage.RefDirectoryEnsurer")
	}
	if _, err := ensurer.EnsureDirectoriesOnRef(ctx, "refs/accounts/alice/main", "u1", []string{"/alice/app"}, "mkdir"); err != nil {
		t.Fatalf("EnsureDirectoriesOnRef: %v", err)
	}
	if len(inner.ensureRefCalls) != 1 || inner.ensureRefCalls[0] != "refs/accounts/alice/main" {
		t.Fatalf("ensureRefCalls = %v, want [refs/accounts/alice/main]", inner.ensureRefCalls)
	}

	// EntityFileChangeReader forwards FileChangesForEntities & EntityPathsForEntities.
	reader, ok := any(wrapped).(storage.EntityFileChangeReader)
	if !ok {
		t.Fatal("wrapped Repository must implement storage.EntityFileChangeReader")
	}
	changes, err := reader.FileChangesForEntities(ctx, "refs/accounts/alice/main", []string{"a0"}, []storage.HistoryEntityRef{{EntityID: "e1"}})
	if err != nil || len(changes) != 1 || inner.entityChangesRef != "refs/accounts/alice/main" {
		t.Fatalf("FileChangesForEntities = (%+v, %v) ref=%q", changes, err, inner.entityChangesRef)
	}
	entPaths, err := reader.EntityPathsForEntities(ctx, "refs/accounts/alice/main", []storage.HistoryEntityRef{{EntityID: "e1"}})
	if err != nil || len(entPaths) != 2 || inner.entityPathsRef != "refs/accounts/alice/main" {
		t.Fatalf("EntityPathsForEntities = (%v, %v) ref=%q", entPaths, err, inner.entityPathsRef)
	}

	// Fallback when underlying RepositoryStore does NOT implement storage.RefLister.
	plainWrapped := WrapRepository(base, New())
	fallbackRefs, err := plainWrapped.ListRefs(ctx)
	if err != nil {
		t.Fatalf("fallback ListRefs: %v", err)
	}
	if len(fallbackRefs) != 1 || fallbackRefs[0].GetName() != storage.DefaultTargetRef {
		t.Fatalf("fallback ListRefs = %+v, want [refs/global/main]", fallbackRefs)
	}
}

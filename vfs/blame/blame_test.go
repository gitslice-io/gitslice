package blame_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/vfs/blame"
)

type countingObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    map[string]int
}

func newCountingObjectStore() *countingObjectStore {
	return &countingObjectStore{
		objects: map[string][]byte{},
		gets:    map[string]int{},
	}
}

func (s *countingObjectStore) putBlob(content string) string {
	data := []byte(content)
	hash := objectid.RawContentHash(data)
	s.mu.Lock()
	s.objects[objectstore.BlobKey(hash)] = data
	s.mu.Unlock()
	return hash
}

func (s *countingObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.objects[key] = data
	s.mu.Unlock()
	return nil
}

func (s *countingObjectStore) Get(_ context.Context, key string, _, _ int64) (io.ReadCloser, error) {
	s.mu.Lock()
	s.gets[key]++
	data, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (s *countingObjectStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}

func (s *countingObjectStore) getCount(hash string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[objectstore.BlobKey(hash)]
}

type fakeHistoryReader struct {
	files     map[string]blame.FileVersion // commitID + "\x00" + path
	steps     map[string][]blame.HistoryStep
	truncated bool
	commits   map[string]blame.CommitInfo
}

func (f *fakeHistoryReader) ResolveFile(_ context.Context, commitID, path string) (blame.FileVersion, error) {
	fv, ok := f.files[commitID+"\x00"+path]
	if !ok {
		return blame.FileVersion{}, blame.ErrNotFound
	}
	return fv, nil
}

func (f *fakeHistoryReader) WalkFileHistory(_ context.Context, startCommitID, path string, limit int) ([]blame.HistoryStep, bool, error) {
	all := f.steps[startCommitID+"\x00"+path]
	trunc := f.truncated
	if limit > 0 && len(all) > limit {
		all = all[:limit]
		trunc = true
	}
	return all, trunc, nil
}

func (f *fakeHistoryReader) GetCommits(_ context.Context, ids []string) (map[string]blame.CommitInfo, error) {
	out := make(map[string]blame.CommitInfo, len(ids))
	for _, id := range ids {
		if c, ok := f.commits[id]; ok {
			out[id] = c
		}
	}
	return out, nil
}

type memSnapshotStore struct {
	mu    sync.Mutex
	snaps map[string]blame.Snapshot
}

func newMemSnapshotStore() *memSnapshotStore {
	return &memSnapshotStore{snaps: map[string]blame.Snapshot{}}
}

func (m *memSnapshotStore) GetBlameSnapshot(_ context.Context, commitID, path string) (*blame.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.snaps[commitID+"\x00"+path]
	if !ok {
		return nil, os.ErrNotExist
	}
	cp := s
	cp.Ranges = append([]blame.Range(nil), s.Ranges...)
	return &cp, nil
}

func (m *memSnapshotStore) PutBlameSnapshot(_ context.Context, snap blame.Snapshot) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := snap
	cp.Ranges = append([]blame.Range(nil), snap.Ranges...)
	m.snaps[snap.CommitID+"\x00"+snap.Path] = cp
	return nil
}

func TestEngineValidationAndErrorCases(t *testing.T) {
	ctx := context.Background()

	var nilEngine *blame.Engine
	if _, err := nilEngine.Blame(ctx, "c1", "/a.go"); err == nil {
		t.Fatal("expected error from nil Engine")
	}
	if _, err := (&blame.Engine{}).Blame(ctx, "c1", "/a.go"); err == nil {
		t.Fatal("expected error from unconfigured Engine")
	}

	objs := newCountingObjectStore()
	hist := &fakeHistoryReader{
		files:   map[string]blame.FileVersion{},
		steps:   map[string][]blame.HistoryStep{},
		commits: map[string]blame.CommitInfo{},
	}
	eng := &blame.Engine{History: hist, Objects: objs, MaxBytes: 16}

	// Invalid path.
	if _, err := eng.Blame(ctx, "c1", ""); err == nil {
		t.Fatal("expected error for empty path")
	}

	// Missing file.
	if _, err := eng.Blame(ctx, "c1", "/missing.go"); !errors.Is(err, blame.ErrNotFound) {
		t.Fatalf("missing file err = %v, want blame.ErrNotFound", err)
	}

	// ErrTooLarge via FileVersion.Size > MaxBytes.
	hSmall := objs.putBlob("small")
	hist.files["c1\x00/huge-meta.txt"] = blame.FileVersion{Path: "/huge-meta.txt", ContentHash: hSmall, Size: 100}
	if _, err := eng.Blame(ctx, "c1", "/huge-meta.txt"); !errors.Is(err, blame.ErrTooLarge) {
		t.Fatalf("oversized metadata err = %v, want blame.ErrTooLarge", err)
	}

	// ErrTooLarge via actual blob exceeding MaxBytes (even when FileVersion.Size is 0/stale).
	hBig := objs.putBlob("0123456789abcdef-too-long")
	hist.files["c1\x00/huge-blob.txt"] = blame.FileVersion{Path: "/huge-blob.txt", ContentHash: hBig, Size: 1}
	if _, err := eng.Blame(ctx, "c1", "/huge-blob.txt"); !errors.Is(err, blame.ErrTooLarge) {
		t.Fatalf("oversized blob err = %v, want blame.ErrTooLarge", err)
	}

	// ErrBinary.
	hBin := objs.putBlob("abc\x00def")
	hist.files["c1\x00/bin.dat"] = blame.FileVersion{Path: "/bin.dat", ContentHash: hBin, Size: 7}
	if _, err := eng.Blame(ctx, "c1", "/bin.dat"); !errors.Is(err, blame.ErrBinary) {
		t.Fatalf("binary file err = %v, want blame.ErrBinary", err)
	}

	// Empty file returns 0 lines and no ranges.
	hEmpty := objs.putBlob("")
	hist.files["c1\x00/empty.txt"] = blame.FileVersion{Path: "/empty.txt", ContentHash: hEmpty, Size: 0}
	res, err := eng.Blame(ctx, "c1", "/empty.txt")
	if err != nil {
		t.Fatalf("empty file blame: %v", err)
	}
	if res.LineCount != 0 || len(res.Ranges) != 0 {
		t.Fatalf("empty file blame = %+v, want 0 lines", res)
	}

	// Empty steps fallback credits all lines to head commit.
	hFallback := objs.putBlob("a\nb\n")
	hist.files["c1\x00/fallback.txt"] = blame.FileVersion{Path: "/fallback.txt", ContentHash: hFallback, Size: 4}
	hist.commits["c1"] = blame.CommitInfo{ID: "c1", Author: "alice"}
	res, err = eng.Blame(ctx, "c1", "/fallback.txt")
	if err != nil {
		t.Fatalf("fallback blame: %v", err)
	}
	if res.LineCount != 2 || len(res.Ranges) != 1 || res.Ranges[0].CommitID != "c1" || res.Commits["c1"].Author != "alice" {
		t.Fatalf("unexpected fallback blame: %+v", res)
	}
}

func TestEngineMidHistorySnapshotReuseSkipsOlderBlobs(t *testing.T) {
	ctx := context.Background()
	objs := newCountingObjectStore()
	snaps := newMemSnapshotStore()

	h1 := objs.putBlob("l1\nl2\nl3\n")
	h2 := objs.putBlob("l1\nl2-c2\nl3\n")
	h3 := objs.putBlob("l1\nl2-c2\nl3-c3\n")

	c1 := blame.CommitInfo{ID: "c1", Author: "alice"}
	c2 := blame.CommitInfo{ID: "c2", Author: "bob"}
	c3 := blame.CommitInfo{ID: "c3", Author: "carol"}

	hist := &fakeHistoryReader{
		files: map[string]blame.FileVersion{
			"c3\x00/f.txt": {Path: "/f.txt", ContentHash: h3, Size: 15},
		},
		steps: map[string][]blame.HistoryStep{
			"c3\x00/f.txt": {
				{Commit: c3, Path: "/f.txt", ContentHash: h3, Size: 15},
				{Commit: c2, Path: "/f.txt", ContentHash: h2, Size: 12},
				{Commit: c1, Path: "/f.txt", ContentHash: h1, Size: 9},
			},
		},
		commits: map[string]blame.CommitInfo{"c1": c1, "c2": c2, "c3": c3},
	}

	// Pre-seed snapshot at c2 (mid-history): lines 1&3 from c1, line 2 from c2.
	if err := snaps.PutBlameSnapshot(ctx, blame.Snapshot{
		CommitID:    "c2",
		Path:        "/f.txt",
		ContentHash: h2,
		LineCount:   3,
		Ranges: []blame.Range{
			{StartLine: 1, LineCount: 1, CommitID: "c1"},
			{StartLine: 2, LineCount: 1, CommitID: "c2"},
			{StartLine: 3, LineCount: 1, CommitID: "c1"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	eng := &blame.Engine{History: hist, Objects: objs, Snapshots: snaps}
	res, err := eng.Blame(ctx, "c3", "/f.txt")
	if err != nil {
		t.Fatalf("Blame with mid-history snapshot: %v", err)
	}

	// Older blob h1 MUST NOT have been fetched!
	if got := objs.getCount(h1); got != 0 {
		t.Fatalf("expected c1 blob never fetched due to c2 snapshot, got %d reads", got)
	}
	if len(res.Ranges) != 3 ||
		res.Ranges[0] != (blame.Range{StartLine: 1, LineCount: 1, CommitID: "c1"}) ||
		res.Ranges[1] != (blame.Range{StartLine: 2, LineCount: 1, CommitID: "c2"}) ||
		res.Ranges[2] != (blame.Range{StartLine: 3, LineCount: 1, CommitID: "c3"}) {
		t.Fatalf("unexpected ranges: %+v", res.Ranges)
	}

	// Subsequent Blame on c3 hits the exact head snapshot directly without reading ANY blob.
	readsBefore := objs.getCount(h3) + objs.getCount(h2)
	res2, err := eng.Blame(ctx, "c3", "/f.txt")
	if err != nil {
		t.Fatalf("second Blame: %v", err)
	}
	if objs.getCount(h3)+objs.getCount(h2) != readsBefore {
		t.Fatal("expected exact head snapshot hit with 0 blob reads")
	}
	if len(res2.Ranges) != 3 || res2.Commits["c1"].Author != "alice" {
		t.Fatalf("unexpected cached result: %+v", res2)
	}
}

func TestEngineTruncationAndMultiHopRename(t *testing.T) {
	ctx := context.Background()
	objs := newCountingObjectStore()

	h1 := objs.putBlob("line1\nline2\nline3\n")
	h2 := objs.putBlob("line1\nline2-bob\nline3\n")
	h3 := objs.putBlob("line1\nline2-bob\nline3-carol\n")

	c1 := blame.CommitInfo{ID: "c1", Author: "alice"}
	c2 := blame.CommitInfo{ID: "c2", Author: "bob"}
	c3 := blame.CommitInfo{ID: "c3", Author: "carol"}

	hist := &fakeHistoryReader{
		files: map[string]blame.FileVersion{
			"c3\x00/c.go": {Path: "/c.go", ContentHash: h3, Size: int64(len("line1\nline2-bob\nline3-carol\n"))},
		},
		steps: map[string][]blame.HistoryStep{
			"c3\x00/c.go": {
				{Commit: c3, Path: "/c.go", PreviousPath: "/b.go", ContentHash: h3, Size: 28},
				{Commit: c2, Path: "/b.go", PreviousPath: "/a.go", ContentHash: h2, Size: 22},
				{Commit: c1, Path: "/a.go", ContentHash: h1, Size: 18},
			},
		},
		commits: map[string]blame.CommitInfo{"c1": c1, "c2": c2, "c3": c3},
	}

	// Full walk tracks all 3 hops (a.go -> b.go -> c.go).
	eng := &blame.Engine{History: hist, Objects: objs, MaxCommits: 10}
	res, err := eng.Blame(ctx, "c3", "/c.go")
	if err != nil {
		t.Fatalf("full Blame: %v", err)
	}
	if res.Truncated {
		t.Fatal("expected Truncated == false")
	}
	if len(res.Ranges) != 3 ||
		res.Ranges[0].CommitID != "c1" ||
		res.Ranges[1].CommitID != "c2" ||
		res.Ranges[2].CommitID != "c3" {
		t.Fatalf("multi-hop ranges = %+v, want [c1, c2, c3]", res.Ranges)
	}

	// Truncated walk with MaxCommits=2 stops at c2 and sets Truncated=true.
	engTrunc := &blame.Engine{History: hist, Objects: objs, MaxCommits: 2}
	resTrunc, err := engTrunc.Blame(ctx, "c3", "/c.go")
	if err != nil {
		t.Fatalf("truncated Blame: %v", err)
	}
	if !resTrunc.Truncated {
		t.Fatal("expected Truncated == true")
	}
	// Lines 1 & 2 originate at earliest inspected commit c2; line 3 is c3.
	if len(resTrunc.Ranges) != 2 ||
		resTrunc.Ranges[0] != (blame.Range{StartLine: 1, LineCount: 2, CommitID: "c2"}) ||
		resTrunc.Ranges[1] != (blame.Range{StartLine: 3, LineCount: 1, CommitID: "c3"}) {
		t.Fatalf("truncated ranges = %+v", resTrunc.Ranges)
	}
}

package mountd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
)

func refMultisetFileHash(p, contentHash string, mode uint32) (uint64, uint64) {
	var modeBuf [16]byte
	modeBytes := strconv.AppendUint(modeBuf[:0], uint64(mode), 8)
	h1 := fnv.New64a()
	_, _ = h1.Write([]byte(p))
	_, _ = h1.Write([]byte{0})
	_, _ = h1.Write([]byte(contentHash))
	_, _ = h1.Write([]byte{0})
	_, _ = h1.Write(modeBytes)

	h2 := fnv.New64()
	_, _ = h2.Write([]byte("gs-manifest-v1:"))
	_, _ = h2.Write(modeBytes)
	_, _ = h2.Write([]byte{0})
	_, _ = h2.Write([]byte(p))
	_, _ = h2.Write([]byte{0})
	_, _ = h2.Write([]byte(contentHash))
	return h1.Sum64(), h2.Sum64()
}

func TestMultisetFileHashMatchesStdlibFNV(t *testing.T) {
	cases := []struct {
		path string
		hash string
		mode uint32
	}{
		{"", "", 0},
		{"/", "sha256:0000", 0o100644},
		{"/a.txt", "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", 0o100644},
		{"/deep/nested/dir/script.sh", "sha256:abcdef0123456789", 0o100755},
		{"/symlink/to/café-日本語.txt", "sha256:deadbeef", 0o120000},
		{strings.Repeat("/segment", 64), strings.Repeat("f", 128), math.MaxUint32},
	}
	for _, tc := range cases {
		got1, got2 := MultisetFileHash(tc.path, tc.hash, tc.mode)
		want1, want2 := refMultisetFileHash(tc.path, tc.hash, tc.mode)
		if got1 != want1 || got2 != want2 {
			t.Fatalf("MultisetFileHash(%q, %q, %o) = (%016x, %016x), want (%016x, %016x)",
				tc.path, tc.hash, tc.mode, got1, got2, want1, want2)
		}
	}

	allocs := testing.AllocsPerRun(100, func() {
		_, _ = MultisetFileHash("/src/pkg/sub/file.go", "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", 0o100644)
	})
	if allocs != 0 {
		t.Fatalf("MultisetFileHash allocs = %v, want 0", allocs)
	}
}

func TestManifestSummaryMatchesCountAndDigest(t *testing.T) {
	if files, digest := ManifestSummary(nil); files != 0 || digest != "" {
		t.Fatalf("ManifestSummary(nil) = (%d, %q), want (0, \"\")", files, digest)
	}
	entries := []lazyfs.BaseEntry{
		{Path: "/a/one.go", Kind: lazyfs.KindFile, Mode: 0o100644, Size: 10, ContentHash: "sha256:1111"},
		{Path: "/a/two.sh", Kind: lazyfs.KindFile, Mode: 0o100755, Size: 20, ContentHash: "sha256:2222"},
		{Path: "/b/link", Kind: lazyfs.KindSymlink, Mode: 0o120000, Target: "../a/one.go"},
	}
	m, err := lazyfs.NewManifest("commit-summary", entries)
	if err != nil {
		t.Fatal(err)
	}
	files, digest := ManifestSummary(m)
	if wantFiles := ManifestFileCount(m); files != wantFiles {
		t.Fatalf("ManifestSummary files = %d, want %d", files, wantFiles)
	}
	if wantDigest := ManifestDigest(m); digest != wantDigest {
		t.Fatalf("ManifestSummary digest = %q, want %q", digest, wantDigest)
	}
}

func TestReadWriteManifestLongLinesAndNoTrailingNewline(t *testing.T) {
	dir := t.TempDir()

	// Empty manifest round-trip.
	emptyPath := filepath.Join(dir, "manifest-empty")
	if err := WriteManifest(emptyPath, nil); err != nil {
		t.Fatal(err)
	}
	mEmpty, err := ReadManifest(emptyPath, "c0")
	if err != nil {
		t.Fatal(err)
	}
	if got := ManifestFileCount(mEmpty); got != 0 {
		t.Fatalf("empty manifest count = %d, want 0", got)
	}

	// Long line (> 100 KiB, exceeding bufio.Scanner's default 64 KiB limit).
	longTarget := strings.Repeat("x", 100*1024)
	entries := []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: 0o100644, Size: 5, ContentHash: "sha256:aaaa"},
		{Path: "/long-link", Kind: lazyfs.KindSymlink, Mode: 0o120000, Target: longTarget},
	}
	longPath := filepath.Join(dir, "manifest-long")
	if err := WriteManifest(longPath, entries); err != nil {
		t.Fatal(err)
	}
	mLong, err := ReadManifest(longPath, "c1")
	if err != nil {
		t.Fatal(err)
	}
	gotLink, ok := mLong.Lookup("/long-link")
	if !ok || gotLink.Target != longTarget {
		t.Fatalf("long symlink target mismatch: ok=%v len=%d want=%d", ok, len(gotLink.Target), len(longTarget))
	}

	// Legacy NDJSON file without trailing newline (exercises auto-detect fallback).
	var ndjsonLines []string
	for _, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		ndjsonLines = append(ndjsonLines, string(b))
	}
	noNLPath := filepath.Join(dir, "manifest-nonl")
	if err := os.WriteFile(noNLPath, []byte(strings.Join(ndjsonLines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	mNoNL, err := ReadManifest(noNLPath, "c2")
	if err != nil {
		t.Fatal(err)
	}
	if ManifestDigest(mNoNL) != ManifestDigest(mLong) {
		t.Fatalf("legacy NDJSON manifest without trailing newline digest mismatch")
	}
}

func TestWalkOrderPathsMatchesWalkOrder(t *testing.T) {
	var entries []lazyfs.BaseEntry
	for _, p := range []string{"/b.txt", "/a-b/z.txt", "/a/y.txt", "/a/x/w.txt", "/c/d/e.go"} {
		entries = append(entries, lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, ContentHash: "sha256:" + p})
	}
	m, err := lazyfs.NewManifest("c", entries)
	if err != nil {
		t.Fatal(err)
	}
	order := WalkOrder(m)
	paths := walkOrderPaths(m)
	if len(paths) != len(order) {
		t.Fatalf("len(walkOrderPaths) = %d, want %d", len(paths), len(order))
	}
	for i := range order {
		if paths[i] != order[i].Path {
			t.Fatalf("walkOrderPaths[%d] = %q, want %q", i, paths[i], order[i].Path)
		}
	}
}

func TestFetcherWarmHitSkipsObserveReadAndWalkOrder(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("warm content"))
	if err != nil {
		t.Fatal(err)
	}
	entries := []lazyfs.BaseEntry{
		{Path: "/src/a.go", Kind: lazyfs.KindFile, Size: 12, ContentHash: obj.ContentHash},
		{Path: "/src/b.go", Kind: lazyfs.KindFile, Size: 12, ContentHash: obj.ContentHash},
	}
	m, err := lazyfs.NewManifest("c-warm", entries)
	if err != nil {
		t.Fatal(err)
	}
	var fetchCalls atomic.Int32
	f := NewFetcher(nil, nil, cache, m, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		fetchCalls.Add(1)
		return 0, 0, errors.New("unexpected fetch")
	})

	for i := 0; i < 10; i++ {
		p, fetched, err := f.Fetch(context.Background(), "/src/a.go", lazyfs.Attr{Kind: lazyfs.KindFile, Size: 12, ContentHash: obj.ContentHash})
		if err != nil || fetched || p == "" {
			t.Fatalf("warm Fetch = (%q, %v, %v), want cached hit", p, fetched, err)
		}
	}
	if fetchCalls.Load() != 0 {
		t.Fatalf("fetchCalls = %d, want 0", fetchCalls.Load())
	}
	if f.ahead.active.Load() {
		t.Fatal("readAhead.active should remain false on warm hits")
	}
	f.ahead.mu.Lock()
	indexBuilt := f.ahead.index != nil
	f.ahead.mu.Unlock()
	if indexBuilt {
		t.Fatal("warm hits should not build WalkOrder / readAhead.index")
	}
}

func TestReadAheadDeactivatesOnWarmRegion(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := map[string][]byte{}
	var entries []lazyfs.BaseEntry
	const totalFiles = 300
	for i := 0; i < totalFiles; i++ {
		p := fmt.Sprintf("/src/file%03d.go", i)
		data := []byte("package warm // " + p)
		obj, err := server.PutBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		content[obj.ContentHash] = data
		// Pre-populate files 10..299 in cache so the warm region is larger than
		// the maximum doubled readahead window reachable during cold misses 0..9.
		if i >= 10 {
			if _, err := cache.PutBytes(data); err != nil {
				t.Fatal(err)
			}
		}
		entries = append(entries, lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, Size: 100 << 10, ContentHash: obj.ContentHash})
	}
	m, err := lazyfs.NewManifest("c-warm-region", entries)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFetcher(nil, nil, cache, m, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		for _, e := range batch {
			if _, err := cache.PutBytes(content[e.ContentHash]); err != nil {
				return 0, 0, err
			}
		}
		return len(batch), 0, nil
	})

	// Walk files 0..9 (cold) -> activates readahead and fetches 0..9.
	for _, entry := range entries[:10] {
		if _, _, err := f.Fetch(context.Background(), entry.Path, lazyfs.Attr{Kind: lazyfs.KindFile, Size: entry.Size, ContentHash: entry.ContentHash}); err != nil {
			t.Fatal(err)
		}
	}
	// Let workers spawned during the cold misses drain so warm-region reads below
	// are not throttled by readAheadMaxWorkersPerPID on 1-2 CPU runners.
	f.WaitReadAhead()
	// Then walk 10..200 (already warm) -> window sees 0 uncached and resets active=false.
	for _, entry := range entries[10:200] {
		if _, _, err := f.Fetch(context.Background(), entry.Path, lazyfs.Attr{Kind: lazyfs.KindFile, Size: entry.Size, ContentHash: entry.ContentHash}); err != nil {
			t.Fatal(err)
		}
	}
	f.WaitReadAhead()
	if f.ahead.active.Load() {
		t.Fatal("expected readAhead.active to reset to false after encountering a warm region")
	}
}

func TestFetcherDecouplesForegroundBatchFromLargeDirectory(t *testing.T) {
	t.Setenv("GS_READAHEAD", "off")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := map[string][]byte{}
	const count = 60
	entries := make([]lazyfs.BaseEntry, 0, count)
	for i := 0; i < count; i++ {
		p := fmt.Sprintf("/bigdir/f%03d.txt", i)
		data := []byte(fmt.Sprintf("content-%03d", i))
		obj, err := server.PutBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		content[obj.ContentHash] = data
		entries = append(entries, lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, Size: 4 << 10, ContentHash: obj.ContentHash})
	}
	m, err := lazyfs.NewManifest("c-bigdir", entries)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var batchSizes []int
	fetched := map[string]int{}
	bgDone := make(chan struct{})
	var bgOnce sync.Once
	f := NewFetcher(nil, nil, cache, m, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		mu.Lock()
		batchSizes = append(batchSizes, len(batch))
		mu.Unlock()
		for _, e := range batch {
			if _, err := cache.PutBytes(content[e.ContentHash]); err != nil {
				return 0, 0, err
			}
			mu.Lock()
			fetched[e.Path]++
			done := len(fetched) == count
			mu.Unlock()
			if done {
				bgOnce.Do(func() { close(bgDone) })
			}
		}
		return len(batch), int64(len(batch)) * (4 << 10), nil
	})

	gotFetched, err := f.FetchContent(context.Background(), entries[0].Path, entries[0].ContentHash, entries[0].Size)
	if err != nil || !gotFetched {
		t.Fatalf("FetchContent = (%v, %v), want (true, nil)", gotFetched, err)
	}
	select {
	case <-bgDone:
	case <-time.After(2 * time.Second):
		t.Fatal("background sibling batch did not warm remaining directory entries")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(batchSizes) < 2 {
		t.Fatalf("expected foreground + background sibling split, got batchSizes=%v", batchSizes)
	}
	minBatch := batchSizes[0]
	for _, sz := range batchSizes {
		if sz < minBatch {
			minBatch = sz
		}
	}
	if minBatch > ForegroundSiblingMaxFiles {
		t.Fatalf("foreground batch size = %d, want <= %d (all batches=%v)", minBatch, ForegroundSiblingMaxFiles, batchSizes)
	}
	for p, n := range fetched {
		if n != 1 {
			t.Fatalf("file %s fetched %d times, want 1", p, n)
		}
	}
}

func TestFetcherBoundsForegroundConcurrency(t *testing.T) {
	t.Setenv("GS_READAHEAD", "off")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	total := FetchConcurrency * 4
	content := map[string][]byte{}
	entries := make([]lazyfs.BaseEntry, 0, total)
	for i := 0; i < total; i++ {
		p := fmt.Sprintf("/d%02d/file.bin", i)
		data := []byte(fmt.Sprintf("payload-%d", i))
		obj, err := server.PutBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		content[obj.ContentHash] = data
		entries = append(entries, lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, Size: int64(len(data)), ContentHash: obj.ContentHash})
	}
	m, err := lazyfs.NewManifest("c-conc", entries)
	if err != nil {
		t.Fatal(err)
	}

	var cur, peak atomic.Int32
	f := NewFetcher(nil, nil, cache, m, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		n := cur.Add(1)
		for {
			prev := peak.Load()
			if n <= prev || peak.CompareAndSwap(prev, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		for _, e := range batch {
			if _, err := cache.PutBytes(content[e.ContentHash]); err != nil {
				cur.Add(-1)
				return 0, 0, err
			}
		}
		cur.Add(-1)
		return len(batch), 0, nil
	})

	var wg sync.WaitGroup
	errCh := make(chan error, total)
	for _, e := range entries {
		wg.Add(1)
		go func(e lazyfs.BaseEntry) {
			defer wg.Done()
			if _, err := f.FetchContent(context.Background(), e.Path, e.ContentHash, e.Size); err != nil {
				errCh <- err
			}
		}(e)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := int(peak.Load()); got > FetchConcurrency*2 {
		t.Fatalf("peak concurrent foreground RPCs = %d, want <= %d", got, FetchConcurrency*2)
	}
}

func TestFetchConcurrentlyUsesContiguousChunks(t *testing.T) {
	entries := make([]lazyfs.BaseEntry, 10)
	for i := range entries {
		entries[i] = lazyfs.BaseEntry{Path: fmt.Sprintf("/dir%02d/file.txt", i), Size: int64(i + 1)}
	}
	var mu sync.Mutex
	var groups [][]string
	files, bytes, err := FetchConcurrently(context.Background(), entries, func(ctx context.Context, group []lazyfs.BaseEntry) (int, int64, error) {
		paths := make([]string, len(group))
		var sum int64
		for i, e := range group {
			paths[i] = e.Path
			sum += e.Size
		}
		mu.Lock()
		groups = append(groups, paths)
		mu.Unlock()
		return len(group), sum, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files != 10 || bytes != 55 {
		t.Fatalf("FetchConcurrently = (%d, %d), want (10, 55)", files, bytes)
	}
	seen := map[string]bool{}
	for _, g := range groups {
		for i := 1; i < len(g); i++ {
			// Contiguous indices mean each consecutive entry differs by +1 in dir number.
			prevNum, _ := strconv.Atoi(g[i-1][4:6])
			curNum, _ := strconv.Atoi(g[i][4:6])
			if curNum != prevNum+1 {
				t.Fatalf("group %v is not contiguous (expected locality-preserving chunks)", g)
			}
		}
		for _, p := range g {
			seen[p] = true
		}
	}
	if len(seen) != len(entries) {
		t.Fatalf("covered %d entries, want %d", len(seen), len(entries))
	}
}

func TestFetcherPrefetchDeduplicatesWithForegroundAndRespectsOutage(t *testing.T) {
	t.Setenv("GS_READAHEAD", "off")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("shared prefetch blob")
	obj, err := server.PutBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	entry := lazyfs.BaseEntry{Path: "/p/a.txt", Kind: lazyfs.KindFile, Size: int64(len(data)), ContentHash: obj.ContentHash}
	m, err := lazyfs.NewManifest("c-prefetch", []lazyfs.BaseEntry{entry})
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var rpcCount atomic.Int32
	f := NewFetcher(nil, nil, cache, m, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		rpcCount.Add(1)
		close(started)
		<-release
		if _, err := cache.PutBytes(data); err != nil {
			return 0, 0, err
		}
		return len(batch), int64(len(data)), nil
	})

	prefetchDone := make(chan error, 1)
	go func() {
		_, _, err := f.Prefetch(context.Background(), "c-prefetch", []lazyfs.BaseEntry{entry})
		prefetchDone <- err
	}()
	<-started

	fgDone := make(chan error, 1)
	go func() {
		_, err := f.FetchContent(context.Background(), entry.Path, entry.ContentHash, entry.Size)
		fgDone <- err
	}()
	time.Sleep(15 * time.Millisecond)
	close(release)

	if err := <-prefetchDone; err != nil {
		t.Fatalf("Prefetch error: %v", err)
	}
	if err := <-fgDone; err != nil {
		t.Fatalf("FetchContent error: %v", err)
	}
	if got := rpcCount.Load(); got != 1 {
		t.Fatalf("rpcCount = %d, want 1 (foreground should join in-flight prefetch)", got)
	}

	// Outage check on Prefetch.
	obj2, err := server.PutBytes([]byte("another blob"))
	if err != nil {
		t.Fatal(err)
	}
	entry2 := lazyfs.BaseEntry{Path: "/p/b.txt", Kind: lazyfs.KindFile, Size: 12, ContentHash: obj2.ContentHash}
	f.mu.Lock()
	f.downUntil = time.Now().Add(time.Minute)
	f.mu.Unlock()
	if _, _, err := f.Prefetch(context.Background(), "c-prefetch", []lazyfs.BaseEntry{entry2}); !errors.Is(err, ErrServerUnreachable) {
		t.Fatalf("Prefetch during outage = %v, want ErrServerUnreachable", err)
	}
}

func BenchmarkMultisetFileHash(b *testing.B) {
	const (
		p    = "/internal/mountd/records.go"
		hash = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		mode = uint32(0o100644)
	)
	b.ReportAllocs()
	var sink uint64
	for i := 0; i < b.N; i++ {
		s1, s2 := MultisetFileHash(p, hash, mode)
		sink ^= s1 ^ s2
	}
	if sink == 1 {
		b.Fatal("unreachable")
	}
}

func BenchmarkReadWriteManifest(b *testing.B) {
	const n = 2000
	entries := make([]lazyfs.BaseEntry, n)
	for i := 0; i < n; i++ {
		entries[i] = lazyfs.BaseEntry{
			Path:        fmt.Sprintf("/src/pkg%02d/sub%02d/file%04d.go", i/200, (i/20)%10, i),
			Kind:        lazyfs.KindFile,
			Mode:        0o100644,
			Size:        4096,
			ContentHash: fmt.Sprintf("sha256:%064x", i+1),
		}
	}
	path := filepath.Join(b.TempDir(), "manifest-bench")
	if err := WriteManifest(path, entries); err != nil {
		b.Fatal(err)
	}

	b.Run("Write", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := WriteManifest(path, entries); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Read", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := ReadManifest(path, "bench-commit"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkFetcherWarmHit(b *testing.B) {
	cache, err := clientcache.New(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("benchmark warm file payload"))
	if err != nil {
		b.Fatal(err)
	}
	entries := []lazyfs.BaseEntry{
		{Path: "/src/main.go", Kind: lazyfs.KindFile, Size: 27, ContentHash: obj.ContentHash},
	}
	m, err := lazyfs.NewManifest("bench-warm", entries)
	if err != nil {
		b.Fatal(err)
	}
	f := NewFetcher(nil, nil, cache, m, nil)
	attr := lazyfs.Attr{Kind: lazyfs.KindFile, Size: 27, ContentHash: obj.ContentHash}
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := f.Fetch(ctx, "/src/main.go", attr); err != nil {
			b.Fatal(err)
		}
	}
}

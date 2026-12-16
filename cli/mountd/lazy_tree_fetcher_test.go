package mountd

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/core/objectid"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type recordingTreeLoader struct {
	mu     sync.Mutex
	dirs   map[string][]lazyfs.BaseEntry
	called []string
}

func (l *recordingTreeLoader) ListDir(_ context.Context, _ string, dirPath string) ([]lazyfs.BaseEntry, error) {
	l.mu.Lock()
	l.called = append(l.called, dirPath)
	entries := append([]lazyfs.BaseEntry(nil), l.dirs[dirPath]...)
	l.mu.Unlock()
	return entries, nil
}

func (l *recordingTreeLoader) calls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.called...)
}

func TestLazyTreeColdReadSkipsFullRepoWalkOrder(t *testing.T) {
	// Ensure GS_READAHEAD is NOT set to "off" so read-ahead code paths run.
	t.Setenv("GS_READAHEAD", "")

	targetData := []byte("hello lazy world")
	targetHash := objectid.RawContentHash(targetData)
	siblingData := []byte("sibling content")
	siblingHash := objectid.RawContentHash(siblingData)
	unrelatedData := []byte("unrelated content")
	unrelatedHash := objectid.RawContentHash(unrelatedData)

	loader := &recordingTreeLoader{
		dirs: map[string][]lazyfs.BaseEntry{
			"/pkg": {
				{Path: "/pkg/a", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir},
				{Path: "/pkg/b", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir},
			},
			"/pkg/a": {
				{Path: "/pkg/a/target.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(targetData)), ContentHash: targetHash},
				{Path: "/pkg/a/sibling.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(siblingData)), ContentHash: siblingHash},
			},
			"/pkg/b": {
				{Path: "/pkg/b/other.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(unrelatedData)), ContentHash: unrelatedHash},
			},
			"/unrelated1": {
				{Path: "/unrelated1/deep", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir},
			},
			"/unrelated2": {
				{Path: "/unrelated2/file.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(unrelatedData)), ContentHash: unrelatedHash},
			},
		},
	}

	rootEntries := []lazyfs.BaseEntry{
		{Path: "/pkg", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir},
		{Path: "/unrelated1", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir},
		{Path: "/unrelated2", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir},
	}
	manifest, err := lazyfs.NewLazyManifest("commit-lazy-1", rootEntries, loader)
	if err != nil {
		t.Fatalf("NewLazyManifest: %v", err)
	}
	if !IsLazyManifest(manifest) {
		t.Fatal("IsLazyManifest returned false for lazy manifest")
	}
	if got := WalkOrder(manifest); len(got) != 0 {
		t.Fatalf("WalkOrder on lazy manifest returned %d entries, want 0", len(got))
	}
	if got := loader.calls(); len(got) != 0 {
		t.Fatalf("WalkOrder on lazy manifest triggered ListDir calls: %v", got)
	}

	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.New: %v", err)
	}
	blobs := map[string][]byte{
		targetHash:  targetData,
		siblingHash: siblingData,
	}
	var fetchedPaths []string
	var fetchMu sync.Mutex
	fetcher := NewFetcher(nil, nil, cache, manifest, func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (int, int64, error) {
		var total int64
		for _, e := range entries {
			data, ok := blobs[e.ContentHash]
			if !ok {
				return 0, 0, errors.New("unexpected blob fetch: " + e.Path)
			}
			if _, err := cache.PutBytes(data); err != nil {
				return 0, 0, err
			}
			total += int64(len(data))
			fetchMu.Lock()
			fetchedPaths = append(fetchedPaths, e.Path)
			fetchMu.Unlock()
		}
		return len(entries), total, nil
	})
	if fetcher.readAheadOff {
		t.Fatal("expected readAheadOff=false for this test")
	}

	// Simulate 1 cold file read of /pkg/a/target.go.
	attr := lazyfs.Attr{Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(targetData)), ContentHash: targetHash}
	_, fetched, err := fetcher.Fetch(context.Background(), "/pkg/a/target.go", attr)
	if err != nil {
		t.Fatalf("Fetch(/pkg/a/target.go): %v", err)
	}
	if !fetched {
		t.Fatal("expected cold fetch to report fetched=true")
	}
	fetcher.WaitReadAhead()

	// Verify ONLY ancestor/parent directories of /pkg/a/target.go were loaded;
	// unrelated directories (/pkg/b, /unrelated1, /unrelated2) MUST NOT be listed.
	for _, dir := range loader.calls() {
		if dir != "/pkg" && dir != "/pkg/a" {
			t.Fatalf("cold read of /pkg/a/target.go unexpectedly called ListDir(%q); all calls: %v", dir, loader.calls())
		}
	}

	// Verify directory-local sibling batching still fetched /pkg/a/sibling.go.
	if !cache.Exists(siblingHash) {
		t.Fatalf("expected sibling /pkg/a/sibling.go to be batched on cold read; fetchedPaths=%v", fetchedPaths)
	}

	// Verify hash-only lookup on lazy manifest does not crawl unrelated dirs.
	unknownData := []byte("hash-only payload")
	unknownHash := objectid.RawContentHash(unknownData)
	blobs[unknownHash] = unknownData
	if _, err := fetcher.FetchContent(context.Background(), "", unknownHash, int64(len(unknownData))); err != nil {
		t.Fatalf("FetchContent(hash-only): %v", err)
	}
	for _, dir := range loader.calls() {
		if dir != "/pkg" && dir != "/pkg/a" {
			t.Fatalf("hash-only fetch unexpectedly called ListDir(%q); all calls: %v", dir, loader.calls())
		}
	}
}

func TestFetcherRetriesTransientErrorsAndShortOutageWindow(t *testing.T) {
	if OutageWindow != 500*time.Millisecond {
		t.Fatalf("OutageWindow = %v, want 500ms", OutageWindow)
	}

	origBackoff := FetchRetryBackoff
	FetchRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { FetchRetryBackoff = origBackoff })

	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.New: %v", err)
	}

	// 1. Transient errors (DeadlineExceeded, EOF, Unavailable) are retried and succeed without tripping outage.
	payload := []byte("recovered payload")
	hash := objectid.RawContentHash(payload)
	var attempts atomic.Int32
	fetcher := NewFetcher(nil, nil, cache, nil, func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (int, int64, error) {
		switch attempts.Add(1) {
		case 1:
			return 0, 0, grpcstatus.Error(codes.DeadlineExceeded, "transient timeout")
		case 2:
			return 0, 0, io.ErrUnexpectedEOF
		default:
			if _, err := cache.PutBytes(payload); err != nil {
				return 0, 0, err
			}
			return 1, int64(len(payload)), nil
		}
	})

	fetched, err := fetcher.FetchContent(context.Background(), "/a.txt", hash, int64(len(payload)))
	if err != nil {
		t.Fatalf("expected transient errors to recover after retry, got: %v", err)
	}
	if !fetched {
		t.Fatal("expected fetched=true")
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}

	// 2. Persistent Unavailable exhausts retries and trips a 500ms OutageWindow (not 5s).
	var failAttempts atomic.Int32
	failFetcher := NewFetcher(nil, nil, cache, nil, func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (int, int64, error) {
		failAttempts.Add(1)
		return 0, 0, grpcstatus.Error(codes.Unavailable, "server down")
	})
	missingHash := objectid.RawContentHash([]byte("missing"))
	_, err = failFetcher.FetchContent(context.Background(), "/missing.txt", missingHash, 7)
	if grpcstatus.Code(err) != codes.Unavailable {
		t.Fatalf("exhausted FetchContent err = %v, want Unavailable", err)
	}
	if got := failAttempts.Load(); got != 3 {
		t.Fatalf("failAttempts = %d, want 3 (1 initial + 2 retries)", got)
	}
	failFetcher.mu.Lock()
	remaining := time.Until(failFetcher.downUntil)
	failFetcher.mu.Unlock()
	if remaining <= 0 || remaining > OutageWindow+50*time.Millisecond {
		t.Fatalf("downUntil remaining = %v, want in (0, %v]", remaining, OutageWindow)
	}
}

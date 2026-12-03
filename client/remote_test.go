package client_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/client"
	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/core/objectid"
)

type stubRemote struct {
	mu          sync.Mutex
	blobs       map[string][]byte
	fetchCalls  atomic.Int32
	gate        chan struct{}
	enteredGate chan struct{}
	enteredOnce sync.Once
	nextErr     error
	lastCommit  string
}

func (r *stubRemote) Head(context.Context, client.ViewRef) (string, error) {
	return "c1", nil
}

func (r *stubRemote) ListManifest(context.Context, client.ViewRef, string) (*lazyfs.Manifest, error) {
	return lazyfs.NewManifest("c1", nil)
}

func (r *stubRemote) FetchBlobs(ctx context.Context, _ client.ViewRef, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error) {
	r.fetchCalls.Add(1)
	if r.enteredGate != nil {
		r.enteredOnce.Do(func() { close(r.enteredGate) })
	}
	if r.gate != nil {
		select {
		case <-r.gate:
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		}
	}
	r.mu.Lock()
	r.lastCommit = commitID
	err := r.nextErr
	r.nextErr = nil
	r.mu.Unlock()
	if err != nil {
		return 0, 0, err
	}
	var total int64
	for _, e := range entries {
		r.mu.Lock()
		data, ok := r.blobs[e.ContentHash]
		r.mu.Unlock()
		if !ok {
			return 0, 0, client.ErrNotFound
		}
		if _, err := dst.PutBytes(data); err != nil {
			return 0, 0, err
		}
		total += int64(len(data))
	}
	return len(entries), total, nil
}

func (r *stubRemote) Commit(context.Context, client.CommitRequest) (client.CommitResult, error) {
	return client.CommitResult{CommitID: "c2"}, nil
}

func TestContentProviderSingleFlightDeduplication(t *testing.T) {
	ctx := context.Background()
	payload := []byte("shared singleflight blob payload")
	hash := objectid.RawContentHash(payload)

	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{{
		Path:        "/pkg/file.go",
		Kind:        lazyfs.KindFile,
		Mode:        lazyfs.ModeFile,
		Size:        int64(len(payload)),
		ContentHash: hash,
	}})
	if err != nil {
		t.Fatal(err)
	}

	gate := make(chan struct{})
	entered := make(chan struct{})
	remote := &stubRemote{
		blobs:       map[string][]byte{hash: payload},
		gate:        gate,
		enteredGate: entered,
	}
	provider := client.NewContentProvider(remote, objCache, client.ViewRef{Name: "test"}, manifest)

	const callers = 16
	results := make([]string, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup

	// Start caller 0 first and wait until it enters FetchBlobs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rc, err := provider.Open(ctx, hash)
		if err != nil {
			errs[0] = err
			return
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		results[0], errs[0] = string(b), err
	}()
	<-entered

	// Launch 15 concurrent waiters while caller 0 is still inflight, plus 1 waiter with a cancelled ctx.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := provider.Open(cancelCtx, hash); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
	}

	for i := 1; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rc, err := provider.Open(ctx, hash)
			if err != nil {
				errs[idx] = err
				return
			}
			defer rc.Close()
			b, err := io.ReadAll(rc)
			results[idx], errs[idx] = string(b), err
		}(i)
	}

	// Release the single inflight fetch.
	close(gate)
	wg.Wait()

	if got := remote.fetchCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 FetchBlobs call across %d callers, got %d", callers, got)
	}
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if results[i] != string(payload) {
			t.Fatalf("caller %d payload = %q, want %q", i, results[i], payload)
		}
	}

	// Subsequent Open hits local cache with 0 additional FetchBlobs calls.
	rc, err := provider.Open(ctx, hash)
	if err != nil {
		t.Fatalf("cached Open: %v", err)
	}
	_ = rc.Close()
	if got := remote.fetchCalls.Load(); got != 1 {
		t.Fatalf("cache hit should not call FetchBlobs, got %d calls", got)
	}
}

func TestContentProviderErrorsRetryManifestSwitchAndHashing(t *testing.T) {
	ctx := context.Background()
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	data1 := []byte("v1 content")
	hash1 := objectid.RawContentHash(data1)
	data2 := []byte("v2 content")
	hash2 := objectid.RawContentHash(data2)

	m1, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{{
		Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(data1)), ContentHash: hash1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := lazyfs.NewManifest("c2", []lazyfs.BaseEntry{{
		Path: "/b.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(data2)), ContentHash: hash2,
	}})
	if err != nil {
		t.Fatal(err)
	}

	boom := errors.New("temporary network outage")
	remote := &stubRemote{
		blobs:   map[string][]byte{hash1: data1, hash2: data2},
		nextErr: boom,
	}
	provider := client.NewContentProvider(remote, objCache, client.ViewRef{Name: "repo"}, m1)

	// Unknown hash returns ErrNotFound.
	if _, err := provider.Open(ctx, "sha256:0000"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("unknown hash err = %v, want client.ErrNotFound", err)
	}

	// Transient error fails first attempt and clears inflight so retry succeeds.
	if _, err := provider.Open(ctx, hash1); !errors.Is(err, boom) {
		t.Fatalf("first Open err = %v, want %v", err, boom)
	}
	rc, err := provider.Open(ctx, hash1)
	if err != nil {
		t.Fatalf("retry Open failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != string(data1) {
		t.Fatalf("retry data = %q, want %q", got, data1)
	}

	// SetManifest(nil) is safe no-op; SetManifest(m2) switches active manifest and commitID.
	provider.SetManifest(nil)
	provider.SetManifest(m2)
	rc2, err := provider.Open(ctx, hash2)
	if err != nil {
		t.Fatalf("Open after SetManifest(m2): %v", err)
	}
	got2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(got2) != string(data2) || remote.lastCommit != "c2" {
		t.Fatalf("m2 fetch = (%q, commit=%q), want (%q, c2)", got2, remote.lastCommit, data2)
	}

	// HashBytes and HashFile store into ObjectCache and match objectid.RawContentHash.
	raw := []byte("hash-me-locally")
	hBytes, err := provider.HashBytes(raw)
	if err != nil {
		t.Fatalf("HashBytes: %v", err)
	}
	if hBytes != objectid.RawContentHash(raw) || !objCache.Exists(hBytes) {
		t.Fatalf("HashBytes = %q, want %q in cache", hBytes, objectid.RawContentHash(raw))
	}

	localFile := filepath.Join(t.TempDir(), "sample.txt")
	if err := os.WriteFile(localFile, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	hFile, err := provider.HashFile(localFile)
	if err != nil {
		t.Fatalf("HashFile: %v", err)
	}
	if hFile != hBytes {
		t.Fatalf("HashFile = %q, want %q", hFile, hBytes)
	}
}

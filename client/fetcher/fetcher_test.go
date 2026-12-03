package fetcher_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/fetcher"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/core/objectid"
)

func makeEntry(p, content string) (lazyfs.BaseEntry, []byte) {
	data := []byte(content)
	return lazyfs.BaseEntry{
		Path:        p,
		Kind:        lazyfs.KindFile,
		Mode:        lazyfs.ModeFile,
		Size:        int64(len(data)),
		ContentHash: objectid.RawContentHash(data),
	}, data
}

func TestFetcherSingleFlightAcrossFetchAndOpen(t *testing.T) {
	ctx := context.Background()
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	entry, data := makeEntry("/pkg/main.go", "package pkg\nfunc Main() {}\n")
	manifest, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{entry})
	if err != nil {
		t.Fatal(err)
	}

	gate := make(chan struct{})
	entered := make(chan struct{})
	var enteredOnce sync.Once
	var remoteCalls atomic.Int32

	f := fetcher.New(objCache, manifest, func(ctx context.Context, _ string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error) {
		remoteCalls.Add(1)
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-gate:
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		}
		var n int64
		for _, e := range entries {
			if _, err := dst.PutBytes(data); err != nil {
				return 0, 0, err
			}
			n += int64(len(data))
			_ = e
		}
		return len(entries), n, nil
	})

	const total = 16
	var wg sync.WaitGroup
	errs := make([]error, total)
	fetchedFlags := make([]bool, total)

	// Start primary Fetch caller and wait until it is inside fetchFn.
	wg.Add(1)
	go func() {
		defer wg.Done()
		p, fetched, err := f.Fetch(ctx, entry.Path, lazyfs.Attr{ContentHash: entry.ContentHash, Size: entry.Size})
		fetchedFlags[0] = fetched
		if err != nil {
			errs[0] = err
			return
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != string(data) {
			errs[0] = fmt.Errorf("read %q = %q, %v", p, got, err)
		}
	}()
	<-entered

	// A waiter with a cancelled context returns ctx.Err() without cancelling the primary fetch.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := f.Fetch(cancelCtx, entry.Path, lazyfs.Attr{ContentHash: entry.ContentHash, Size: entry.Size}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
	}

	// Launch 15 concurrent waiters mixing Fetch() and Open().
	for i := 1; i < total; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				p, fetched, err := f.Fetch(ctx, entry.Path, lazyfs.Attr{ContentHash: entry.ContentHash, Size: entry.Size})
				fetchedFlags[id] = fetched
				if err != nil {
					errs[id] = err
					return
				}
				got, err := os.ReadFile(p)
				if err != nil || string(got) != string(data) {
					errs[id] = fmt.Errorf("mismatch: %q, %v", got, err)
				}
				return
			}
			rc, err := f.Open(ctx, entry.ContentHash)
			if err != nil {
				errs[id] = err
				return
			}
			defer rc.Close()
			got, err := io.ReadAll(rc)
			if err != nil || string(got) != string(data) {
				errs[id] = fmt.Errorf("open mismatch: %q, %v", got, err)
			}
		}(i)
	}

	close(gate)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	if got := remoteCalls.Load(); got != 1 {
		t.Fatalf("expected 1 remote fetch call across %d callers, got %d", total, got)
	}
	if !fetchedFlags[0] {
		t.Fatal("expected primary caller to report fetched=true")
	}
	files, nbytes := f.Stats()
	if files != 1 || nbytes != int64(len(data)) {
		t.Fatalf("Stats() = (%d, %d), want (1, %d)", files, nbytes, len(data))
	}

	// Subsequent cache hit returns fetched=false and does not invoke fetchFn.
	_, fetched, err := f.Fetch(ctx, entry.Path, lazyfs.Attr{ContentHash: entry.ContentHash, Size: entry.Size})
	if err != nil || fetched {
		t.Fatalf("cached Fetch = (fetched=%v, err=%v), want (false, nil)", fetched, err)
	}
	if remoteCalls.Load() != 1 {
		t.Fatal("cache hit triggered remote fetch")
	}
}

func TestFetcherSiblingBatchCaps(t *testing.T) {
	ctx := context.Background()
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	blobs := map[string][]byte{}
	add := func(p, content string) lazyfs.BaseEntry {
		e, data := makeEntry(p, content)
		blobs[e.ContentHash] = data
		return e
	}

	ePrimary := add("/dir/01-primary.txt", strings.Repeat("a", 10))
	eSmall1 := add("/dir/02-small.txt", strings.Repeat("b", 10))
	eAlreadyCached := add("/dir/03-cached.txt", strings.Repeat("c", 10))
	eTooBigFile := add("/dir/04-toobig.txt", strings.Repeat("d", 30)) // > SiblingMaxFileBytes (20)
	eSmall2 := add("/dir/05-small2.txt", strings.Repeat("e", 10))
	eOverBatchBytes := add("/dir/06-overbytes.txt", strings.Repeat("f", 15)) // would exceed SiblingBatchMaxBytes (35)
	eOtherDir := add("/other/z.txt", strings.Repeat("g", 5))

	// Pre-populate eAlreadyCached so sibling batching skips it.
	if _, err := objCache.PutBytes(blobs[eAlreadyCached.ContentHash]); err != nil {
		t.Fatal(err)
	}

	manifest, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		ePrimary, eSmall1, eAlreadyCached, eTooBigFile, eSmall2, eOverBatchBytes, eOtherDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	var batches [][]string
	f := fetcher.New(objCache, manifest, func(_ context.Context, _ string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error) {
		var paths []string
		var total int64
		for _, e := range entries {
			paths = append(paths, e.Path)
			data := blobs[e.ContentHash]
			if _, err := dst.PutBytes(data); err != nil {
				return 0, 0, err
			}
			total += int64(len(data))
		}
		batches = append(batches, paths)
		return len(entries), total, nil
	}, fetcher.Options{
		SiblingBatchMaxFiles: 3,
		SiblingBatchMaxBytes: 35,
		SiblingMaxFileBytes:  20,
	})

	if _, fetched, err := f.Fetch(ctx, ePrimary.Path, lazyfs.Attr{ContentHash: ePrimary.ContentHash, Size: ePrimary.Size}); err != nil || !fetched {
		t.Fatalf("Fetch primary: fetched=%v err=%v", fetched, err)
	}
	if len(batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(batches))
	}
	gotBatch := strings.Join(batches[0], ",")
	// Expected: primary (10B) + small1 (10B) + small2 (10B) = 3 files / 30B.
	// Skips cached, oversized (30B > 20B), over-batch-bytes, and other dir.
	wantBatch := "/dir/01-primary.txt,/dir/02-small.txt,/dir/05-small2.txt"
	if gotBatch != wantBatch {
		t.Fatalf("sibling batch = %q, want %q", gotBatch, wantBatch)
	}
	if objCache.Exists(eTooBigFile.ContentHash) || objCache.Exists(eOverBatchBytes.ContentHash) || objCache.Exists(eOtherDir.ContentHash) {
		t.Fatal("excluded siblings should not have been fetched")
	}
}

func TestFetcherErrorRecoveryValidationManifestAndHashing(t *testing.T) {
	ctx := context.Background()
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	e1, d1 := makeEntry("/a/1.txt", "one")
	e2, d2 := makeEntry("/a/2.txt", "two")
	m1, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{e1, e2})
	if err != nil {
		t.Fatal(err)
	}

	// Nil fetchFn fails cleanly.
	nilFetcher := fetcher.New(objCache, m1, nil)
	if _, _, err := nilFetcher.Fetch(ctx, e1.Path, lazyfs.Attr{ContentHash: e1.ContentHash, Size: e1.Size}); err == nil {
		t.Fatal("expected error with nil fetchFn")
	}

	// Missing ContentHash fails cleanly.
	if _, _, err := nilFetcher.Fetch(ctx, e1.Path, lazyfs.Attr{}); err == nil {
		t.Fatal("expected error for missing ContentHash")
	}

	// Open unknown hash returns os.ErrNotExist.
	if _, err := nilFetcher.Open(ctx, "sha256:unknown"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown Open err = %v, want os.ErrNotExist", err)
	}

	// Transient error clears ALL batched inflight entries (both e1 and sibling e2) so retries work.
	boom := errors.New("rpc timeout")
	failOnce := true
	f := fetcher.New(objCache, m1, func(_ context.Context, _ string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error) {
		if failOnce {
			failOnce = false
			return 0, 0, boom
		}
		var n int64
		for _, e := range entries {
			switch e.ContentHash {
			case e1.ContentHash:
				_, _ = dst.PutBytes(d1)
				n += int64(len(d1))
			case e2.ContentHash:
				_, _ = dst.PutBytes(d2)
				n += int64(len(d2))
			}
		}
		return len(entries), n, nil
	})

	if _, err := f.Open(ctx, e1.ContentHash); !errors.Is(err, boom) {
		t.Fatalf("first Open err = %v, want %v", err, boom)
	}
	// Retry on sibling e2 succeeds (proving its inflight key was also cleaned up).
	rc, err := f.Open(ctx, e2.ContentHash)
	if err != nil {
		t.Fatalf("retry Open on sibling e2 failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "two" {
		t.Fatalf("retry Open e2 = %q, want two", got)
	}

	// SetManifest(nil) is safe no-op; HashBytes and HashFile persist into cache.
	f.SetManifest(nil)
	raw := []byte("fetcher-hash-test")
	hb, err := f.HashBytes(raw)
	if err != nil || hb != objectid.RawContentHash(raw) {
		t.Fatalf("HashBytes = (%q, %v)", hb, err)
	}
	fp := filepath.Join(t.TempDir(), "local.txt")
	if err := os.WriteFile(fp, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	hf, err := f.HashFile(fp)
	if err != nil || hf != hb {
		t.Fatalf("HashFile = (%q, %v), want %q", hf, err, hb)
	}
}

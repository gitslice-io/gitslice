package mountd

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	qos "gitslice.io/gitslice/contracts/qoswire"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

func outgoingPriority(ctx context.Context) string {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(qos.PriorityHeader)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func TestFetcherPriorityTaggingForegroundSiblingPrefetchAndReadAhead(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	serverCache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("new server cache: %v", err)
	}

	var entries []lazyfs.BaseEntry
	contentByHash := map[string][]byte{}
	addFile := func(p string) lazyfs.BaseEntry {
		data := []byte("content:" + p)
		obj, err := serverCache.PutBytes(data)
		if err != nil {
			t.Fatalf("PutBytes(%s): %v", p, err)
		}
		contentByHash[obj.ContentHash] = data
		e := lazyfs.BaseEntry{
			Path:        p,
			Kind:        lazyfs.KindFile,
			Mode:        0o644,
			Size:        int64(len(data)),
			ContentHash: obj.ContentHash,
		}
		entries = append(entries, e)
		return e
	}

	// 25 small files in /dir: f00 triggers fgBatch + bgBatch sibling prefetch!
	var dirFiles []lazyfs.BaseEntry
	for i := 0; i < 25; i++ {
		dirFiles = append(dirFiles, addFile(fmt.Sprintf("/dir/f%02d", i)))
	}
	// 40 small files in /walk for sequential read-ahead.
	var walkFiles []lazyfs.BaseEntry
	for i := 0; i < 40; i++ {
		walkFiles = append(walkFiles, addFile(fmt.Sprintf("/walk/w%02d", i)))
	}
	// 5 files in /pref for explicit --prefetch.
	var prefFiles []lazyfs.BaseEntry
	for i := 0; i < 5; i++ {
		prefFiles = append(prefFiles, addFile(fmt.Sprintf("/pref/p%02d", i)))
	}

	manifest, err := lazyfs.NewManifest("c1", entries)
	if err != nil {
		t.Fatalf("NewManifest: %v", err)
	}

	var mu sync.Mutex
	priorityByPath := map[string]string{}
	siblingBgDone := make(chan struct{}, 1)

	f := NewFetcher(nil, nil, cache, manifest, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		prio := outgoingPriority(ctx)
		if ctxPrio, ok := qos.PriorityFromContext(ctx); !ok || ctxPrio.String() != prio {
			t.Errorf("priority mismatch: ctx=%v (ok=%v) md=%q", ctxPrio, ok, prio)
		}
		var total int64
		for _, e := range batch {
			data := contentByHash[e.ContentHash]
			if _, err := cache.PutBytes(data); err != nil {
				return 0, 0, err
			}
			total += int64(len(data))
		}
		mu.Lock()
		for _, e := range batch {
			priorityByPath[e.Path] = prio
			if e.Path == "/dir/f20" {
				select {
				case siblingBgDone <- struct{}{}:
				default:
				}
			}
		}
		mu.Unlock()
		return len(batch), total, nil
	})
	t.Cleanup(f.WaitReadAhead)

	// 1. Foreground cache miss on /dir/f00: primary + first 15 siblings are
	// fetched interactively, overflow siblings (/dir/f16..f24) in background!
	if _, err := f.FetchContent(context.Background(), dirFiles[0].Path, dirFiles[0].ContentHash, dirFiles[0].Size); err != nil {
		t.Fatalf("FetchContent(/dir/f00): %v", err)
	}
	select {
	case <-siblingBgDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background sibling prefetch")
	}

	mu.Lock()
	if got := priorityByPath["/dir/f00"]; got != "interactive" {
		t.Errorf("foreground cache-miss /dir/f00 priority = %q, want interactive", got)
	}
	if got := priorityByPath["/dir/f20"]; got != "background" {
		t.Errorf("sibling prefetch /dir/f20 priority = %q, want background", got)
	}
	mu.Unlock()

	// 2. Explicit --prefetch via Fetcher.Prefetch must tag background.
	if _, _, err := f.Prefetch(context.Background(), "c1", prefFiles); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	mu.Lock()
	for _, pf := range prefFiles {
		if got := priorityByPath[pf.Path]; got != "background" {
			t.Errorf("--prefetch %s priority = %q, want background", pf.Path, got)
		}
	}
	mu.Unlock()

	// 3. Sequential read-ahead (readAheadFetch) must tag background.
	f.ahead.active.Store(true)
	for i := 0; i < readAheadTrigger+2; i++ {
		f.observeRead(42, walkFiles[i].Path)
	}
	f.WaitReadAhead()

	mu.Lock()
	raChecked := 0
	for i := readAheadTrigger + 2; i < len(walkFiles); i++ {
		if got, ok := priorityByPath[walkFiles[i].Path]; ok {
			raChecked++
			if got != "background" {
				t.Errorf("read-ahead %s priority = %q, want background", walkFiles[i].Path, got)
			}
		}
	}
	mu.Unlock()
	if raChecked == 0 {
		t.Fatal("expected read-ahead to prefetch subsequent walk files")
	}
}

func TestRetryUnavailableRetriesResourceExhausted(t *testing.T) {
	attempts := 0
	err := RetryUnavailable(context.Background(), []time.Duration{time.Millisecond, time.Millisecond}, func() error {
		attempts++
		if attempts < 3 {
			return grpcstatus.Error(codes.ResourceExhausted, "qos: request shed")
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("RetryUnavailable on ResourceExhausted = (attempts=%d, err=%v), want (3, nil)", attempts, err)
	}
}

//go:build linux || darwin

package mountd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
)

type fakeExternalStats struct {
	stats    []ProcessAccessStat
	inFlight []InFlightOp
}

func (f fakeExternalStats) ProcessAccessStats() []ProcessAccessStat { return f.stats }
func (f fakeExternalStats) InFlightOps() []InFlightOp               { return f.inFlight }

func TestProcessAccessTrackerRecordingTTLCacheAndEviction(t *testing.T) {
	var mu sync.Mutex
	curTime := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var resolves atomic.Int32
	names := map[uint32]string{
		101: "rg",
		202: "go",
	}

	tracker := NewProcessAccessTracker()
	tracker.maxPIDs = 3
	tracker.nameTTL = 10 * time.Second
	tracker.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}
	tracker.resolveName = func(pid uint32) string {
		resolves.Add(1)
		mu.Lock()
		defer mu.Unlock()
		return names[pid]
	}

	tracker.RecordFetch(101, "/src/a.go", 1024)
	tracker.RecordCacheHit(101, "/src/b.go")
	tracker.RecordFetch(202, "/src/big.bin", 8192)
	tracker.RecordError(202, "/src/missing.go")

	opID := tracker.BeginInFlight(101, "fetch", "/src/c.go")
	mu.Lock()
	curTime = curTime.Add(250 * time.Millisecond)
	mu.Unlock()

	stats, inFlight := tracker.Snapshot()
	if len(stats) != 2 {
		t.Fatalf("len(stats) = %d, want 2", len(stats))
	}
	// Equal fetch count (1 each): sorted by FetchedBytes desc -> PID 202 first.
	if stats[0].PID != 202 || stats[0].Process != "go" || stats[0].FetchedBytes != 8192 || stats[0].Errors != 1 {
		t.Fatalf("stats[0] = %+v, want PID 202 (go)", stats[0])
	}
	if stats[1].PID != 101 || stats[1].Process != "rg" || stats[1].CacheHits != 1 || stats[1].Opens != 2 || stats[1].LastPath != "/src/b.go" {
		t.Fatalf("stats[1] = %+v, want PID 101 (rg)", stats[1])
	}
	if len(inFlight) != 1 || inFlight[0].PID != 101 || inFlight[0].Process != "rg" || inFlight[0].DurationMs != 250 {
		t.Fatalf("inFlight = %+v, want 1 op for PID 101 at 250ms", inFlight)
	}
	if got := resolves.Load(); got != 2 {
		t.Fatalf("resolveName called %d times, want 2 (cached across stats + inFlight)", got)
	}

	// Second snapshot within TTL must reuse cached process names.
	_, _ = tracker.Snapshot()
	if got := resolves.Load(); got != 2 {
		t.Fatalf("resolveName called %d times within TTL, want 2", got)
	}

	// Advance beyond TTL and simulate PID reuse with a new process name.
	tracker.EndInFlight(opID)
	mu.Lock()
	curTime = curTime.Add(15 * time.Second)
	names[101] = "clang"
	mu.Unlock()

	stats, inFlight = tracker.Snapshot()
	if len(inFlight) != 0 {
		t.Fatalf("expected 0 in-flight ops after EndInFlight, got %d", len(inFlight))
	}
	for _, s := range stats {
		if s.PID == 101 && s.Process != "clang" {
			t.Fatalf("after TTL expiry PID 101 process = %q, want clang", s.Process)
		}
	}

	// Bounded LRU eviction (maxPIDs=3): adding PID 303 and 404 evicts oldest (101 was touched first, 202 second).
	tracker.RecordCacheHit(303, "/src/x.go")
	tracker.RecordCacheHit(101, "/src/keep.go") // touch 101 so 202 becomes LRU
	tracker.RecordCacheHit(404, "/src/y.go")    // evicts 202
	stats, _ = tracker.Snapshot()
	if len(stats) != 3 {
		t.Fatalf("len(stats) = %d, want 3 (bounded LRU)", len(stats))
	}
	for _, s := range stats {
		if s.PID == 202 {
			t.Fatalf("expected LRU PID 202 to be evicted, got %+v", stats)
		}
	}
}

func TestProcessAccessTrackerResolveSelfPID(t *testing.T) {
	tracker := NewProcessAccessTracker()
	name := tracker.ResolveProcessName(uint32(os.Getpid()))
	if name == "" {
		t.Skip("OS process name lookup returned empty for current test binary")
	}
	if got := tracker.ResolveProcessName(0); got != "" {
		t.Fatalf("ResolveProcessName(0) = %q, want empty", got)
	}
}

func TestFetcherAndWorkspaceTopIPCMergesExternalStats(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataA := []byte("file a content")
	dataB := []byte("file b content longer")
	objA, err := server.PutBytes(dataA)
	if err != nil {
		t.Fatal(err)
	}
	objB, err := server.PutBytes(dataB)
	if err != nil {
		t.Fatal(err)
	}
	m, err := lazyfs.NewManifest("commit-top", []lazyfs.BaseEntry{
		{Path: "/dir1/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(dataA)), ContentHash: objA.ContentHash},
		{Path: "/dir2/b.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(dataB)), ContentHash: objB.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	byHash := map[string][]byte{
		objA.ContentHash: dataA,
		objB.ContentHash: dataB,
	}
	fetchBlock := make(chan struct{})
	fetchStarted := make(chan struct{})
	var blockOnce sync.Once
	f := NewFetcher(nil, nil, cache, m, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		for _, e := range batch {
			if e.Path == "/dir2/b.txt" {
				blockOnce.Do(func() { close(fetchStarted) })
				<-fetchBlock
			}
			raw, ok := byHash[e.ContentHash]
			if !ok {
				return 0, 0, errors.New("not found")
			}
			if _, err := cache.PutBytes(raw); err != nil {
				return 0, 0, err
			}
		}
		return len(batch), 0, nil
	})
	f.readAheadOff = true
	f.AccessTracker().resolveName = func(pid uint32) string {
		return fmt.Sprintf("proc-%d", pid)
	}

	// PID 10 fetches /dir1/a.txt then gets a cache hit on /dir1/a.txt.
	if _, fetched, err := f.Fetch(WithCallerPID(context.Background(), 10), "/dir1/a.txt", lazyfs.Attr{Kind: lazyfs.KindFile, Size: int64(len(dataA)), ContentHash: objA.ContentHash}); err != nil || !fetched {
		t.Fatalf("first fetch = (%v, %v), want fetched=true", fetched, err)
	}
	if _, fetched, err := f.Fetch(WithCallerPID(context.Background(), 10), "/dir1/a.txt", lazyfs.Attr{Kind: lazyfs.KindFile, Size: int64(len(dataA)), ContentHash: objA.ContentHash}); err != nil || fetched {
		t.Fatalf("second fetch = (%v, %v), want fetched=false", fetched, err)
	}

	// Start a blocked fetch from PID 20 so we observe it in-flight in Op: "top".
	doneB := make(chan error, 1)
	go func() {
		_, _, err := f.Fetch(WithCallerPID(context.Background(), 20), "/dir2/b.txt", lazyfs.Attr{Kind: lazyfs.KindFile, Size: int64(len(dataB)), ContentHash: objB.ContentHash})
		doneB <- err
	}()
	<-fetchStarted

	layer, err := lazyfs.Open(t.TempDir(), m, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	w := &AttachedWorkspace{
		rec:     Record{ID: "0123456789abcdef", BaseCommit: "commit-top"},
		fetcher: f,
		layer:   layer,
	}
	w.SetExternalStatsProvider(fakeExternalStats{
		stats: []ProcessAccessStat{
			{PID: 10, Opens: 5, Reads: 12, Lookups: 30, LastPath: "/dir1/a.txt", LastSeen: time.Now()},
			{PID: 30, Opens: 4, Writes: 2, Lookups: 8, LastPath: "/local.txt", LastSeen: time.Now()},
		},
		inFlight: []InFlightOp{
			{PID: 30, Op: "open", Path: "/local.txt", StartedAt: time.Now().Add(-50 * time.Millisecond)},
		},
	})

	reply := w.Handle(ControlRequest{Op: "top"})
	if reply.Error != "" {
		t.Fatalf("top IPC error: %s", reply.Error)
	}
	if len(reply.Processes) != 2 {
		t.Fatalf("top processes = %+v, want 2 (PID 10 and PID 30)", reply.Processes)
	}
	if reply.Processes[0].PID != 10 || reply.Processes[0].Process != "proc-10" || reply.Processes[0].Opens != 5 || reply.Processes[0].Fetches != 1 || reply.Processes[0].CacheHits != 1 || reply.Processes[0].Reads != 12 {
		t.Fatalf("merged PID 10 stat = %+v", reply.Processes[0])
	}
	if reply.Processes[1].PID != 30 || reply.Processes[1].Process != "proc-30" || reply.Processes[1].Writes != 2 {
		t.Fatalf("external PID 30 stat = %+v", reply.Processes[1])
	}
	if len(reply.InFlight) != 2 {
		t.Fatalf("top inFlight = %+v, want 2 (fetch for PID 20 + fuse open for PID 30)", reply.InFlight)
	}

	close(fetchBlock)
	if err := <-doneB; err != nil {
		t.Fatalf("fetch /b.txt failed: %v", err)
	}
	replyAfter := w.Handle(ControlRequest{Op: "top"})
	if len(replyAfter.Processes) != 3 {
		t.Fatalf("after completion processes = %+v, want 3", replyAfter.Processes)
	}
}

type fakeJournalDirect struct {
	seq       uint64
	truncated bool
	events    []ChangeEvent
}

func (f fakeJournalDirect) JournalSeq() uint64 { return f.seq }
func (f fakeJournalDirect) ChangesSince(since uint64) ChangeLog {
	var out []ChangeEvent
	for _, ev := range f.events {
		if ev.Seq > since {
			out = append(out, ev)
		}
	}
	return ChangeLog{CurrentSeq: f.seq, Truncated: f.truncated, Events: out}
}

// foreignChangeEvent / foreignChangeLog simulate lazyfs.ChangeEvent / lazyfs.ChangeLog
// from another package to verify automatic activation via queryChangeJournal.
type foreignChangeEvent struct {
	Seq     uint64
	Time    time.Time
	Op      string
	Path    string
	OldPath string
}

type foreignChangeLog struct {
	CurrentSeq uint64
	Truncated  bool
	Events     []foreignChangeEvent
}

type fakeForeignLayerJournal struct {
	log foreignChangeLog
}

func (f *fakeForeignLayerJournal) JournalSeq() uint64 { return f.log.CurrentSeq }
func (f *fakeForeignLayerJournal) ChangesSince(since uint64) foreignChangeLog {
	var filtered []foreignChangeEvent
	for _, ev := range f.log.Events {
		if ev.Seq > since {
			filtered = append(filtered, ev)
		}
	}
	return foreignChangeLog{
		CurrentSeq: f.log.CurrentSeq,
		Truncated:  f.log.Truncated && since < f.log.CurrentSeq,
		Events:     filtered,
	}
}

func TestWorkspaceChangesIPCDirectForeignAndMissing(t *testing.T) {
	ts := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	w := &AttachedWorkspace{rec: Record{ID: "0123456789abcdef"}}

	// Without a journal provider, Op: "changes" returns a clear error.
	rep := w.Handle(ControlRequest{Op: "changes", Since: 0})
	if rep.Error == "" {
		t.Fatalf("expected error when no change journal is available, got %+v", rep)
	}

	// Direct changeJournalProvider implementation.
	w.SetChangeJournal(fakeJournalDirect{
		seq:       5,
		truncated: false,
		events: []ChangeEvent{
			{Seq: 3, Time: ts, Op: "write", Path: "/a.go"},
			{Seq: 5, Time: ts.Add(time.Second), Op: "rename", Path: "/b.go", OldPath: "/old.go"},
		},
	})
	rep = w.Handle(ControlRequest{Op: "changes", Since: 3})
	if rep.Error != "" || rep.CurrentSeq != 5 || rep.Truncated || len(rep.Events) != 1 || rep.Events[0].Op != "rename" || rep.Events[0].OldPath != "/old.go" {
		t.Fatalf("direct journal reply = %+v", rep)
	}

	// Foreign-typed lazyfs-compatible journal implementation.
	w.SetChangeJournal(&fakeForeignLayerJournal{
		log: foreignChangeLog{
			CurrentSeq: 42,
			Truncated:  true,
			Events: []foreignChangeEvent{
				{Seq: 41, Time: ts, Op: "create", Path: "/new.txt"},
				{Seq: 42, Time: ts.Add(2 * time.Second), Op: "unlink", Path: "/gone.txt"},
			},
		},
	})
	rep = w.Handle(ControlRequest{Op: "changes", Since: 10})
	if rep.Error != "" || rep.CurrentSeq != 42 || !rep.Truncated || len(rep.Events) != 2 || rep.Events[0].Path != "/new.txt" || rep.Events[1].Op != "unlink" {
		t.Fatalf("foreign journal reply = %+v", rep)
	}
}

package mountd

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
)

type readAheadFixture struct {
	f       *Fetcher
	order   []lazyfs.BaseEntry
	mu      sync.Mutex
	fetched map[string]int
}

func newReadAheadFixture(t *testing.T, dirs, perDir int) *readAheadFixture {
	t.Helper()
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
	for d := 0; d < dirs; d++ {
		for i := 0; i < perDir; i++ {
			p := fmt.Sprintf("/src/pkg%02d/file%03d.go", d, i)
			data := []byte("package x // " + p)
			obj, err := server.PutBytes(data)
			if err != nil {
				t.Fatal(err)
			}
			hash := obj.ContentHash
			content[hash] = data
			entries = append(entries, lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, Size: 100 << 10, ContentHash: hash})
		}
	}
	m, err := lazyfs.NewManifest("commit1", entries)
	if err != nil {
		t.Fatal(err)
	}
	x := &readAheadFixture{fetched: map[string]int{}}
	x.f = NewFetcher(nil, nil, cache, m, func(ctx context.Context, commitID string, batch []lazyfs.BaseEntry) (int, int64, error) {
		time.Sleep(2 * time.Millisecond)
		for _, entry := range batch {
			if _, err := cache.PutBytes(content[entry.ContentHash]); err != nil {
				return 0, 0, err
			}
			x.mu.Lock()
			x.fetched[entry.Path]++
			x.mu.Unlock()
		}
		return len(batch), 0, nil
	})
	x.order = WalkOrder(m)
	t.Cleanup(x.f.WaitReadAhead)
	return x
}

func (x *readAheadFixture) open(t *testing.T, entry lazyfs.BaseEntry) bool {
	t.Helper()
	return x.openAsPID(t, 0, entry)
}

func (x *readAheadFixture) openAsPID(t *testing.T, pid uint32, entry lazyfs.BaseEntry) bool {
	t.Helper()
	ctx := WithCallerPID(context.Background(), pid)
	_, fetched, err := x.f.Fetch(ctx, entry.Path, lazyfs.Attr{Kind: lazyfs.KindFile, Size: entry.Size, ContentHash: entry.ContentHash})
	if err != nil {
		t.Fatal(err)
	}
	return fetched
}

func (x *readAheadFixture) totals() (files, twice int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, n := range x.fetched {
		files++
		if n > 1 {
			twice++
		}
	}
	return files, twice
}

func TestWalkOrderIsReaddirOrder(t *testing.T) {
	var entries []lazyfs.BaseEntry
	for _, p := range []string{"/b.txt", "/a-b/z.txt", "/a/y.txt", "/a/x/w.txt"} {
		entries = append(entries, lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, ContentHash: "sha256:" + p})
	}
	m, err := lazyfs.NewManifest("c", entries)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range WalkOrder(m) {
		got = append(got, entry.Path)
	}
	want := []string{"/a/x/w.txt", "/a/y.txt", "/a-b/z.txt", "/b.txt"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("WalkOrder = %v, want %v", got, want)
	}
}

func TestReadAheadRunsAheadOfAWalk(t *testing.T) {
	x := newReadAheadFixture(t, 20, 30)
	misses := 0
	for _, entry := range x.order {
		if x.open(t, entry) {
			misses++
		}
	}
	if misses > 40 {
		t.Fatalf("%d of %d opens of a walk were misses; read-ahead should have fetched most first", misses, len(x.order))
	}
	files, twice := x.totals()
	if files != len(x.order) || twice != 0 {
		t.Fatalf("fetched %d distinct files (%d twice), want each of %d once", files, twice, len(x.order))
	}
}

func TestReadAheadRunsAheadOfAWalkFromTheEnd(t *testing.T) {
	x := newReadAheadFixture(t, 20, 30)
	misses := 0
	for i := len(x.order) - 1; i >= 0; i-- {
		if x.open(t, x.order[i]) {
			misses++
		}
	}
	if misses > 40 {
		t.Fatalf("%d of %d opens of a backward walk were misses", misses, len(x.order))
	}
	if files, twice := x.totals(); files != len(x.order) || twice != 0 {
		t.Fatalf("fetched %d distinct files (%d twice), want each of %d once", files, twice, len(x.order))
	}
}

func TestReadAheadToleratesParallelReaders(t *testing.T) {
	x := newReadAheadFixture(t, 20, 30)
	var wg sync.WaitGroup
	var mu sync.Mutex
	misses := 0
	next := make(chan lazyfs.BaseEntry)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for entry := range next {
				if x.open(t, entry) {
					mu.Lock()
					misses++
					mu.Unlock()
				}
			}
		}()
	}
	for _, entry := range x.order {
		next <- entry
	}
	close(next)
	wg.Wait()
	if misses > 80 {
		t.Fatalf("%d of %d opens by parallel readers were misses", misses, len(x.order))
	}
	if _, twice := x.totals(); twice != 0 {
		t.Fatalf("%d files were fetched twice", twice)
	}
}

func TestReadAheadStaysOffForScatteredReads(t *testing.T) {
	x := newReadAheadFixture(t, 20, 30)
	r := rand.New(rand.NewSource(1))
	opened := map[string]bool{}
	for _, i := range r.Perm(len(x.order))[:100] {
		x.open(t, x.order[i])
		opened[x.order[i].Path] = true
	}
	time.Sleep(50 * time.Millisecond)
	x.mu.Lock()
	defer x.mu.Unlock()
	for p := range x.fetched {
		if !opened[p] {
			t.Fatalf("scattered reads fetched %s, which nothing opened (%d fetched for %d opens)", p, len(x.fetched), len(opened))
		}
	}
}

func TestReadAheadCanBeTurnedOff(t *testing.T) {
	t.Setenv("GS_READAHEAD", "off")
	x := newReadAheadFixture(t, 4, 30)
	misses := 0
	for _, entry := range x.order {
		if x.open(t, entry) {
			misses++
		}
	}
	if misses != len(x.order) {
		t.Fatalf("with GS_READAHEAD=off, %d of %d opens were misses, want all", misses, len(x.order))
	}
}

func TestReadAheadPerPIDInterleavedNoiseDoesNotResetSequentialWalk(t *testing.T) {
	x := newReadAheadFixture(t, 20, 30) // 600 files
	const (
		pidSequential = 1001
		pidNoise      = 2002
	)
	// Interleave PID B walking the first half sequentially with PID A jumping
	// around the far end of the tree (well outside readAheadJitter=64).
	walkSlice := x.order[:300]
	noisePool := x.order[400:]
	r := rand.New(rand.NewSource(42))

	seqMisses := 0
	for idx, entry := range walkSlice {
		// Noise PID accesses a random far-away file before every sequential read.
		noise := noisePool[r.Intn(len(noisePool))]
		x.openAsPID(t, pidNoise, noise)
		if x.openAsPID(t, pidSequential, entry) {
			seqMisses++
		}
		// Extra scattered jump every few iterations.
		if idx%3 == 0 {
			noise2 := noisePool[r.Intn(len(noisePool))]
			x.openAsPID(t, pidNoise, noise2)
		}
	}
	if seqMisses > 35 {
		t.Fatalf("sequential PID %d had %d/%d misses despite per-PID read-ahead (interleaved noise PID %d disrupted walk)", pidSequential, seqMisses, len(walkSlice), pidNoise)
	}
	if _, twice := x.totals(); twice != 0 {
		t.Fatalf("%d files were fetched twice", twice)
	}
}

func TestReadAheadPerPIDInterleavedDualSequentialWalks(t *testing.T) {
	x := newReadAheadFixture(t, 24, 25) // 600 files
	const (
		pidForward  = 3001
		pidBackward = 3002
	)
	// Custom ContextPIDFunc (like fusefs.CallerPID) overrides default extractor.
	type customKey struct{}
	x.f.SetContextPIDFunc(func(ctx context.Context) uint32 {
		if v, ok := ctx.Value(customKey{}).(uint32); ok {
			return v
		}
		return 0
	})
	openCustom := func(pid uint32, entry lazyfs.BaseEntry) bool {
		ctx := context.WithValue(context.Background(), customKey{}, pid)
		_, fetched, err := x.f.Fetch(ctx, entry.Path, lazyfs.Attr{Kind: lazyfs.KindFile, Size: entry.Size, ContentHash: entry.ContentHash})
		if err != nil {
			t.Fatal(err)
		}
		return fetched
	}

	// Strictly interleave PID forward (0..249) and PID backward (599..350):
	// separated by >100 indices so a single global tracker would reset on every call!
	fwdMisses, bwdMisses := 0, 0
	for i := 0; i < 250; i++ {
		if openCustom(pidForward, x.order[i]) {
			fwdMisses++
		}
		if openCustom(pidBackward, x.order[len(x.order)-1-i]) {
			bwdMisses++
		}
	}
	if fwdMisses > 35 {
		t.Fatalf("forward PID had %d/250 misses; per-PID read-ahead should stay ahead", fwdMisses)
	}
	if bwdMisses > 35 {
		t.Fatalf("backward PID had %d/250 misses; per-PID read-ahead should stay ahead", bwdMisses)
	}
	if _, twice := x.totals(); twice != 0 {
		t.Fatalf("%d files were fetched twice", twice)
	}
}

func TestReadAheadBoundedLRUEvictionAndConcurrency(t *testing.T) {
	x := newReadAheadFixture(t, 10, 20) // 200 files
	var wg sync.WaitGroup
	// Hammer with 160 distinct PIDs concurrently — well above readAheadMaxPIDs (64).
	for p := uint32(1); p <= 160; p++ {
		p := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			entry := x.order[int(p)%len(x.order)]
			x.openAsPID(t, p, entry)
		}()
	}
	wg.Wait()
	if got := x.f.ahead.trackedPIDCount(); got > readAheadMaxPIDs {
		t.Fatalf("tracked PID count = %d, exceeds bound %d", got, readAheadMaxPIDs)
	}
	// Verify LRU ordering: touching PID 9001..9064 fills the cache; touching
	// 9001 again keeps it alive when 9065 arrives (evicting 9002 instead).
	x.f.ahead.reset()
	x.f.ahead.active.Store(true)
	for pid := uint32(9001); pid <= 9000+readAheadMaxPIDs; pid++ {
		x.f.observeRead(pid, x.order[int(pid)%len(x.order)].Path)
	}
	// Touch 9001 so 9002 becomes LRU tail.
	x.f.observeRead(9001, x.order[1].Path)
	// Insert 9065 -> should evict 9002, keep 9001.
	x.f.observeRead(9065, x.order[2].Path)

	x.f.ahead.mu.Lock()
	defer x.f.ahead.mu.Unlock()
	if len(x.f.ahead.byPID) != readAheadMaxPIDs {
		t.Fatalf("len(byPID) = %d, want %d", len(x.f.ahead.byPID), readAheadMaxPIDs)
	}
	if _, ok := x.f.ahead.byPID[9001]; !ok {
		t.Fatal("recently-touched PID 9001 was evicted")
	}
	if _, ok := x.f.ahead.byPID[9002]; ok {
		t.Fatal("least-recently-used PID 9002 was not evicted")
	}
	if _, ok := x.f.ahead.byPID[9065]; !ok {
		t.Fatal("newly-inserted PID 9065 missing from tracker")
	}
}

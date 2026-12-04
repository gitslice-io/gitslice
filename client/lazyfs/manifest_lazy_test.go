package lazyfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeTreeLoader struct {
	mu     sync.Mutex
	dirs   map[string][]BaseEntry
	calls  map[string]int
	onList func(ctx context.Context, commitID, dirPath string) error
	total  atomic.Int64
}

func newFakeTreeLoader(dirs map[string][]BaseEntry) *fakeTreeLoader {
	return &fakeTreeLoader{
		dirs:  dirs,
		calls: map[string]int{},
	}
}

func (l *fakeTreeLoader) ListDir(ctx context.Context, commitID, dirPath string) ([]BaseEntry, error) {
	l.total.Add(1)
	l.mu.Lock()
	l.calls[dirPath]++
	hook := l.onList
	entries := append([]BaseEntry(nil), l.dirs[dirPath]...)
	l.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, commitID, dirPath); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func (l *fakeTreeLoader) callCount(dirPath string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls[dirPath]
}

func TestLazyManifestOnDemandLoadingAndSingleflight(t *testing.T) {
	content := newMemContent()
	hA := content.put([]byte("package sub\n"))
	hB := content.put([]byte("hello"))
	hRoot := content.put([]byte("readme"))

	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	loader := newFakeTreeLoader(map[string][]BaseEntry{
		"/": {
			{Path: "/README.md", Kind: KindFile, Mode: ModeFile, Size: 6, ContentHash: hRoot},
			{Path: "/pkg", Kind: KindDir},
		},
		"/pkg": {
			{Path: "/pkg/sub", Kind: KindDir},
		},
		"/pkg/sub": {
			{Path: "/pkg/sub/a.go", Kind: KindFile, Mode: ModeFile, Size: 12, ContentHash: hA},
			{Path: "/pkg/sub/b.txt", Kind: KindFile, Mode: ModeFile, Size: 5, ContentHash: hB},
		},
	})
	loader.onList = func(ctx context.Context, commitID, dirPath string) error {
		if commitID != "c1" {
			return fmt.Errorf("unexpected commitID %q", commitID)
		}
		if dirPath == "/pkg/sub" {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	// Root pre-populated: "/" should NOT invoke loader.ListDir.
	m, err := NewLazyManifest("c1", loader.dirs["/"], loader)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Lookup("/README.md"); !ok {
		t.Fatal("expected preloaded /README.md")
	}
	if loader.callCount("/") != 0 {
		t.Fatalf("root ListDir called %d times, want 0", loader.callCount("/"))
	}

	// Fan out 32 concurrent LoadDir("/pkg/sub") calls -> singleflight ensures
	// ListDir("/pkg/sub") runs EXACTLY ONCE!
	const waiters = 32
	var wg sync.WaitGroup
	errs := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- m.LoadDir(context.Background(), "/pkg/sub")
		}()
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ListDir(/pkg/sub)")
	}
	// Give other goroutines a moment to pile onto the inflight request.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("LoadDir(/pkg/sub) error: %v", err)
		}
	}
	if got := loader.callCount("/pkg"); got != 1 {
		t.Fatalf("ListDir(/pkg) called %d times, want 1", got)
	}
	if got := loader.callCount("/pkg/sub"); got != 1 {
		t.Fatalf("ListDir(/pkg/sub) called %d times, want 1 (singleflight)", got)
	}

	// Errors on missing dir and non-dir.
	if err := m.LoadDir(context.Background(), "/does-not-exist"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("LoadDir(missing) = %v, want ErrNotExist", err)
	}
	if err := m.LoadDir(context.Background(), "/README.md"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("LoadDir(file) = %v, want ErrNotDir", err)
	}

	// Lazy manifest with nil rootEntries also loads "/" on demand!
	loader2 := newFakeTreeLoader(loader.dirs)
	m2, err := NewLazyManifest("c1", nil, loader2)
	if err != nil {
		t.Fatal(err)
	}
	f := openFS(t, t.TempDir(), m2, content)
	data, err := f.ReadFile(context.Background(), "/pkg/sub/a.go")
	if err != nil || string(data) != "package sub\n" {
		t.Fatalf("ReadFile through fully lazy manifest = %q, %v", data, err)
	}
	if loader2.callCount("/") != 1 || loader2.callCount("/pkg") != 1 || loader2.callCount("/pkg/sub") != 1 {
		t.Fatalf("unexpected loader2 call counts: /=%d /pkg=%d /pkg/sub=%d",
			loader2.callCount("/"), loader2.callCount("/pkg"), loader2.callCount("/pkg/sub"))
	}
}

func TestLazyManifestEvictDirAndReload(t *testing.T) {
	content := newMemContent()
	h1 := content.put([]byte("one"))
	h2 := content.put([]byte("two"))

	loader := newFakeTreeLoader(map[string][]BaseEntry{
		"/": {
			{Path: "/a", Kind: KindDir},
		},
		"/a": {
			{Path: "/a/b", Kind: KindDir},
			{Path: "/a/root.txt", Kind: KindFile, Mode: ModeFile, Size: 3, ContentHash: h1},
		},
		"/a/b": {
			{Path: "/a/b/c", Kind: KindDir},
			{Path: "/a/b/f1.txt", Kind: KindFile, Mode: ModeFile, Size: 3, ContentHash: h1},
		},
		"/a/b/c": {
			{Path: "/a/b/c/f2.txt", Kind: KindFile, Mode: ModeFile, Size: 3, ContentHash: h2},
		},
	})

	m, err := NewLazyManifest("c1", loader.dirs["/"], loader)
	if err != nil {
		t.Fatal(err)
	}
	f := openFS(t, t.TempDir(), m, content)

	// Populate /a -> /a/b -> /a/b/c.
	stBefore, err := f.Stat("/a/b/c/f2.txt")
	if err != nil {
		t.Fatal(err)
	}
	if loader.callCount("/a/b") != 1 || loader.callCount("/a/b/c") != 1 {
		t.Fatalf("initial load counts: /a/b=%d /a/b/c=%d", loader.callCount("/a/b"), loader.callCount("/a/b/c"))
	}

	// Evict /a/b -> drops /a/b/c, /a/b/c/f2.txt, and /a/b/f1.txt (3 entries),
	// keeping /a/b itself intact inside /a!
	evicted := m.EvictDir("/a/b")
	if evicted != 3 {
		t.Fatalf("EvictDir(/a/b) = %d, want 3", evicted)
	}
	// Evicting again is a no-op returning 0.
	if again := m.EvictDir("/a/b"); again != 0 {
		t.Fatalf("second EvictDir(/a/b) = %d, want 0", again)
	}
	// /a/b itself must still be visible without reloading /a.
	if st, err := f.Stat("/a/b"); err != nil || st.Kind != KindDir {
		t.Fatalf("Stat(/a/b) after EvictDir = %+v, %v", st, err)
	}
	if loader.callCount("/a") != 1 {
		t.Fatalf("/a was unnecessarily reloaded: count=%d", loader.callCount("/a"))
	}

	// Next access to /a/b/c/f2.txt reloads /a/b and /a/b/c and preserves the exact Ino!
	stAfter, err := f.Stat("/a/b/c/f2.txt")
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Ino != stBefore.Ino {
		t.Fatalf("Ino after EvictDir+reload = %d, want %d", stAfter.Ino, stBefore.Ino)
	}
	if loader.callCount("/a/b") != 2 || loader.callCount("/a/b/c") != 2 {
		t.Fatalf("reload counts: /a/b=%d /a/b/c=%d, want 2 each", loader.callCount("/a/b"), loader.callCount("/a/b/c"))
	}

	// Eager manifest EvictDir must be a no-op returning 0.
	eager := newBase(t, content, "c1", map[string]baseFile{"/x/y.txt": {content: "y"}})
	if got := eager.EvictDir("/x"); got != 0 {
		t.Fatalf("eager EvictDir = %d, want 0", got)
	}
	if _, ok := eager.Lookup("/x/y.txt"); !ok {
		t.Fatal("eager manifest lost entry after EvictDir")
	}
}

func TestLazyManifestConcurrentLoadAndEvictRace(t *testing.T) {
	content := newMemContent()
	h := content.put([]byte("payload"))
	dirs := map[string][]BaseEntry{
		"/": {},
	}
	for d := 0; d < 8; d++ {
		dp := fmt.Sprintf("/d%d", d)
		dirs["/"] = append(dirs["/"], BaseEntry{Path: dp, Kind: KindDir})
		for i := 0; i < 10; i++ {
			dirs[dp] = append(dirs[dp], BaseEntry{
				Path:        fmt.Sprintf("%s/f%d.txt", dp, i),
				Kind:        KindFile,
				Mode:        ModeFile,
				Size:        7,
				ContentHash: h,
			})
		}
	}
	loader := newFakeTreeLoader(dirs)
	m, err := NewLazyManifest("c1", dirs["/"], loader)
	if err != nil {
		t.Fatal(err)
	}
	f := openFS(t, t.TempDir(), m, content)

	var wg sync.WaitGroup
	// Readers walking and reading files while another goroutine evicts cold dirs
	// and another writes local overlays.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				dp := fmt.Sprintf("/d%d", (i+id)%8)
				entries, err := f.ReadDir(dp)
				if err != nil {
					t.Errorf("ReadDir(%s): %v", dp, err)
					return
				}
				if len(entries) < 10 {
					t.Errorf("ReadDir(%s) len=%d, want >= 10", dp, len(entries))
					return
				}
				if _, err := f.Stat(fmt.Sprintf("%s/f%d.txt", dp, i%10)); err != nil {
					t.Errorf("Stat: %v", err)
					return
				}
			}
		}(r)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			m.EvictDir(fmt.Sprintf("/d%d", i%8))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			p := fmt.Sprintf("/d%d/local.txt", i%8)
			if err := f.WriteFile(p, []byte("local"), ModeFile); err != nil {
				t.Errorf("WriteFile(%s): %v", p, err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestLazyManifestWithOverlayMutationsAndRename(t *testing.T) {
	content := newMemContent()
	h := content.put([]byte("lazy-file"))
	loader := newFakeTreeLoader(map[string][]BaseEntry{
		"/": {
			{Path: "/cold", Kind: KindDir},
			{Path: "/hot", Kind: KindDir},
		},
		"/cold": {
			{Path: "/cold/deep", Kind: KindDir},
		},
		"/cold/deep": {
			{Path: "/cold/deep/item.txt", Kind: KindFile, Mode: ModeFile, Size: 9, ContentHash: h},
		},
		"/hot": {
			{Path: "/hot/main.go", Kind: KindFile, Mode: ModeFile, Size: 9, ContentHash: h},
		},
	})
	m, err := NewLazyManifest("c1", loader.dirs["/"], loader)
	if err != nil {
		t.Fatal(err)
	}
	f := openFS(t, t.TempDir(), m, content)

	// Rename an UNLOADED base directory /cold -> /moved: BaseOrigin does not
	// even need to fetch /cold/deep from the TreeLoader during Rename!
	if err := f.Rename("/cold", "/moved"); err != nil {
		t.Fatal(err)
	}
	if loader.callCount("/cold") != 0 || loader.callCount("/cold/deep") != 0 {
		t.Fatalf("Rename eagerly loaded /cold: /cold=%d /cold/deep=%d",
			loader.callCount("/cold"), loader.callCount("/cold/deep"))
	}

	// Reading inside /moved transparently lazy-loads /cold and /cold/deep!
	got, err := f.ReadFile(context.Background(), "/moved/deep/item.txt")
	if err != nil || string(got) != "lazy-file" {
		t.Fatalf("ReadFile(/moved/deep/item.txt) = %q, %v", got, err)
	}
	if loader.callCount("/cold") != 1 || loader.callCount("/cold/deep") != 1 {
		t.Fatalf("expected lazy load on read: /cold=%d /cold/deep=%d",
			loader.callCount("/cold"), loader.callCount("/cold/deep"))
	}
}

func TestLazyManifestRenameUnloadedAndEvictBeforeEditsAndRebase(t *testing.T) {
	content := newMemContent()
	h1 := content.put([]byte("alpha"))
	h2 := content.put([]byte("beta"))
	dirs := map[string][]BaseEntry{
		"/": {
			{Path: "/cold", Kind: KindDir},
			{Path: "/keep.txt", Kind: KindFile, Mode: ModeFile, Size: 4, ContentHash: h2},
		},
		"/cold": {
			{Path: "/cold/sub", Kind: KindDir},
			{Path: "/cold/a.txt", Kind: KindFile, Mode: ModeFile, Size: 5, ContentHash: h1},
		},
		"/cold/sub": {
			{Path: "/cold/sub/b.txt", Kind: KindFile, Mode: ModeFile, Size: 4, ContentHash: h2},
		},
	}
	loader := newFakeTreeLoader(dirs)
	m, err := NewLazyManifest("c1", dirs["/"], loader)
	if err != nil {
		t.Fatal(err)
	}
	f := openFS(t, t.TempDir(), m, content)

	// 1. Rename an UNLOADED base directory /cold -> /moved, then call Edits() directly.
	if err := f.Rename("/cold", "/moved"); err != nil {
		t.Fatal(err)
	}
	if loader.callCount("/cold") != 0 {
		t.Fatalf("Rename eagerly loaded /cold (%d calls)", loader.callCount("/cold"))
	}
	edits, err := f.Edits()
	if err != nil {
		t.Fatalf("Edits after unloaded Rename: %v", err)
	}
	wantEdits := []string{
		"delete /cold/a.txt",
		"delete /cold/sub/b.txt",
		"upsert /moved/a.txt",
		"upsert /moved/sub/b.txt",
	}
	gotEdits := make([]string, len(edits))
	for i, e := range edits {
		gotEdits[i] = e.Op + " " + e.Path
	}
	if fmt.Sprint(gotEdits) != fmt.Sprint(wantEdits) {
		t.Fatalf("Edits after unloaded Rename = %v, want %v", gotEdits, wantEdits)
	}

	// 2. Evict /cold from the lazy manifest and call Edits() again -> must reload and report all edits!
	if evicted := m.EvictDir("/cold"); evicted == 0 {
		t.Fatal("expected EvictDir(/cold) to evict entries")
	}
	edits2, err := f.Edits()
	if err != nil {
		t.Fatalf("Edits after EvictDir: %v", err)
	}
	if len(edits2) != 4 {
		t.Fatalf("Edits after EvictDir len = %d (%+v), want 4", len(edits2), edits2)
	}

	// 3. Evict /cold and inject a loader error -> Edits() MUST return the error, never 0 edits!
	m.EvictDir("/cold")
	loaderErr := errors.New("injected rpc outage")
	loader.mu.Lock()
	loader.onList = func(ctx context.Context, commitID, dirPath string) error {
		return loaderErr
	}
	loader.mu.Unlock()
	if _, err := f.Edits(); !errors.Is(err, loaderErr) {
		t.Fatalf("Edits with failing loader = %v, want %v", err, loaderErr)
	}
	loader.mu.Lock()
	loader.onList = nil
	loader.mu.Unlock()

	// 4. Evict /cold and run Rebase onto a new lazy manifest -> moved files survive cleanly!
	m.EvictDir("/cold")
	loader2 := newFakeTreeLoader(dirs)
	base2, err := NewLazyManifest("c2", dirs["/"], loader2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Rebase(context.Background(), base2, nil); err != nil {
		t.Fatalf("Rebase after EvictDir: %v", err)
	}
	if got, err := f.ReadFile(context.Background(), "/moved/sub/b.txt"); err != nil || string(got) != "beta" {
		t.Fatalf("after Rebase /moved/sub/b.txt = %q, %v", got, err)
	}
	if _, err := f.Stat("/cold/a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("after Rebase /cold/a.txt = %v, want ErrNotExist", err)
	}

	// 5. Rmdir on an unloaded non-empty base dir preloads outside f.mu without stalling Stat!
	loader3 := newFakeTreeLoader(dirs)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	loader3.onList = func(ctx context.Context, commitID, dirPath string) error {
		if dirPath == "/cold" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		return nil
	}
	m3, err := NewLazyManifest("c1", dirs["/"], loader3)
	if err != nil {
		t.Fatal(err)
	}
	f3 := openFS(t, t.TempDir(), m3, content)
	rmdirDone := make(chan error, 1)
	go func() {
		rmdirDone <- f3.Rmdir("/cold")
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Rmdir preload")
	}
	// Concurrent Stat must NOT block on f.mu while Rmdir preloads /cold!
	statDone := make(chan error, 1)
	go func() {
		_, err := f3.Stat("/keep.txt")
		statDone <- err
	}()
	select {
	case err := <-statDone:
		if err != nil {
			close(release)
			t.Fatalf("concurrent Stat failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("Stat blocked on f.mu while Rmdir was loading /cold")
	}
	close(release)
	if err := <-rmdirDone; !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Rmdir(/cold) = %v, want ErrNotEmpty", err)
	}
}

func TestLazyManifestLoadDirDeadlineFollowerAndEvictRetry(t *testing.T) {
	content := newMemContent()
	h := content.put([]byte("data"))
	dirs := map[string][]BaseEntry{
		"/": {
			{Path: "/pkg", Kind: KindDir},
		},
		"/pkg": {
			{Path: "/pkg/sub", Kind: KindDir},
		},
		"/pkg/sub": {
			{Path: "/pkg/sub/a.go", Kind: KindFile, Mode: ModeFile, Size: 4, ContentHash: h},
		},
	}

	// Subtest 1: short-deadline leader times out, healthy follower retries and succeeds.
	t.Run("leader deadline exceeded does not fail healthy follower", func(t *testing.T) {
		loader := newFakeTreeLoader(dirs)
		leaderEntered := make(chan struct{}, 1)
		var attempt atomic.Int32
		loader.onList = func(ctx context.Context, commitID, dirPath string) error {
			if dirPath == "/pkg/sub" && attempt.Add(1) == 1 {
				select {
				case leaderEntered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		m, err := NewLazyManifest("c1", dirs["/"], loader)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.LoadDir(context.Background(), "/pkg"); err != nil {
			t.Fatal(err)
		}

		leaderCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		leaderErr := make(chan error, 1)
		go func() {
			leaderErr <- m.LoadDir(leaderCtx, "/pkg/sub")
		}()
		<-leaderEntered

		followerErr := make(chan error, 1)
		go func() {
			followerErr <- m.LoadDir(context.Background(), "/pkg/sub")
		}()

		if err := <-leaderErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("leader err = %v, want context.DeadlineExceeded", err)
		}
		if err := <-followerErr; err != nil {
			t.Fatalf("healthy follower failed after leader DeadlineExceeded: %v", err)
		}
		if _, ok := m.Lookup("/pkg/sub/a.go"); !ok {
			t.Fatal("expected /pkg/sub/a.go loaded after follower retry")
		}
	})

	// Subtest 2: persistent ancestor eviction during LoadDir returns non-nil error (never nil unloaded).
	t.Run("exhausted eviction retries never return nil unloaded", func(t *testing.T) {
		loader := newFakeTreeLoader(dirs)
		m, err := NewLazyManifest("c1", dirs["/"], loader)
		if err != nil {
			t.Fatal(err)
		}
		loader.mu.Lock()
		loader.onList = func(ctx context.Context, commitID, dirPath string) error {
			if dirPath == "/pkg/sub" {
				// Evict ancestor "/" while /pkg/sub is in flight on every attempt.
				m.EvictDir("/")
			}
			return nil
		}
		loader.mu.Unlock()

		err = m.LoadDir(context.Background(), "/pkg/sub")
		if err == nil {
			t.Fatal("LoadDir returned nil even though /pkg/sub was evicted on every attempt")
		}
	})
}

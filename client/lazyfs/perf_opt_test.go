package lazyfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRuntimeJournalCompaction(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "commit-1", map[string]baseFile{
		"/app/a.txt": {content: "initial"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)

	// Write 2,500 updates across a small set of files without closing/reopening.
	// Runtime compaction should trigger at compactAfter (1000) and again around
	// 2000, keeping local/index compact instead of growing to 2,500+ lines.
	const totalWrites = 2500
	for i := 0; i < totalWrites; i++ {
		p := fmt.Sprintf("/app/f%d.txt", i%5)
		if err := f.WriteFile(p, []byte(fmt.Sprintf("val-%d", i)), ModeFile); err != nil {
			t.Fatalf("WriteFile %d: %v", i, err)
		}
	}

	raw, err := os.ReadFile(filepath.Join(dir, journalName))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	lines := bytes.Count(raw, []byte("\n"))
	if lines >= compactAfter {
		t.Fatalf("journal has %d lines after %d writes; expected runtime compaction to keep it < %d", lines, totalWrites, compactAfter)
	}
	// First line must be a snapshot record.
	firstLine, _, _ := bytes.Cut(raw, []byte("\n"))
	if !bytes.Contains(firstLine, []byte(`"snapshot":true`)) {
		t.Fatalf("expected compacted journal to start with snapshot record, got %q", firstLine)
	}

	// Verify state survives reopen cleanly.
	want := tree(t, f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openFS(t, dir, base, content)
	if diff := diffTrees(want, tree(t, reopened)); diff != "" {
		t.Fatalf("reopened tree after runtime compaction differs:\n%s", diff)
	}
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("/app/f%d.txt", i)
		got, err := reopened.ReadFile(context.Background(), p)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
		wantVal := fmt.Sprintf("val-%d", totalWrites-5+i)
		if string(got) != wantVal {
			t.Fatalf("%s = %q, want %q", p, got, wantVal)
		}
	}
}

func TestRuntimeJournalCompactionRespectsReplayedRecords(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "commit-1", map[string]baseFile{
		"/a.txt": {content: "base"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)
	for i := 0; i < 600; i++ {
		if err := f.WriteFile("/a.txt", []byte(fmt.Sprintf("v%d", i)), ModeFile); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen with 601 records (< compactAfter), then write 450 more so the
	// combined count crosses compactAfter and compacts at runtime.
	f2 := openFS(t, dir, base, content)
	for i := 0; i < 450; i++ {
		if err := f2.WriteFile("/a.txt", []byte(fmt.Sprintf("v2-%d", i)), ModeFile); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, journalName))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Count(raw, []byte("\n"))
	if lines >= 200 {
		t.Fatalf("journal has %d lines after reopen + 450 writes; expected runtime compaction", lines)
	}
}

// fileBackedContent stores blobs on disk with 0400 mode (like clientcache.ObjectCache)
// and returns *os.File from Open so copy-up exercises OS CoW cloning.
type fileBackedContent struct {
	dir string
	mu  sync.Mutex
	m   map[string]string // hash -> file path
}

func newFileBackedContent(dir string) *fileBackedContent {
	return &fileBackedContent{dir: dir, m: map[string]string{}}
}

func (c *fileBackedContent) put(t *testing.T, data []byte) string {
	t.Helper()
	hash := hashOf(data)
	p := filepath.Join(c.dir, hash[len("sha256:"):])
	if err := os.WriteFile(p, data, 0o400); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.m[hash] = p
	c.mu.Unlock()
	return hash
}

func (c *fileBackedContent) Open(ctx context.Context, hash string) (io.ReadCloser, error) {
	c.mu.Lock()
	p, ok := c.m[hash]
	c.mu.Unlock()
	if !ok {
		return nil, fs.ErrNotExist
	}
	return os.Open(p)
}

func (c *fileBackedContent) HashFile(p string) (string, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return hashOf(data), nil
}

func (c *fileBackedContent) HashBytes(data []byte) (string, error) {
	return hashOf(data), nil
}

func TestCopyUpCowAndFallback(t *testing.T) {
	payload := bytes.Repeat([]byte("cow-test-payload-"), 4096)

	t.Run("cow reflink path", func(t *testing.T) {
		disableCowClone.Store(false)
		// Put cache and layer inside the same TempDir so they are on the same
		// filesystem (required for APFS clonefile / Linux FICLONE).
		root := t.TempDir()
		cacheDir := filepath.Join(root, "cache")
		layerDir := filepath.Join(root, "layer")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatal(err)
		}
		store := newFileBackedContent(cacheDir)
		hash := store.put(t, payload)
		srcPath := store.m[hash]

		base, err := NewManifest("c1", []BaseEntry{
			{Path: "/big.bin", Kind: KindFile, Mode: ModeFile, Size: int64(len(payload)), ContentHash: hash},
		})
		if err != nil {
			t.Fatal(err)
		}
		f := openFS(t, layerDir, base, store)
		before := cowCloneCount.Load()

		local, err := f.OpenWritable(context.Background(), "/big.bin", false)
		if err != nil {
			t.Fatalf("OpenWritable: %v", err)
		}
		if runtime.GOOS == "darwin" && cowCloneCount.Load() <= before {
			t.Logf("note: APFS clonefile did not trigger on %s (possibly non-APFS temp dir)", root)
		}
		got, err := os.ReadFile(local)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("copied-up content mismatch: err=%v len=%d", err, len(got))
		}
		// Must be writable even though the cached object was 0400.
		wf, err := os.OpenFile(local, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("opening cloned local file writable failed: %v", err)
		}
		if _, err := wf.WriteAt([]byte("MUTATED"), 0); err != nil {
			_ = wf.Close()
			t.Fatal(err)
		}
		if err := wf.Close(); err != nil {
			t.Fatal(err)
		}
		// Original cached object must be completely untouched.
		orig, err := os.ReadFile(srcPath)
		if err != nil || !bytes.Equal(orig, payload) {
			t.Fatalf("cached source file was modified after mutating clone! err=%v", err)
		}
	})

	t.Run("io.Copy fallback path", func(t *testing.T) {
		disableCowClone.Store(true)
		defer disableCowClone.Store(false)

		root := t.TempDir()
		cacheDir := filepath.Join(root, "cache")
		layerDir := filepath.Join(root, "layer")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatal(err)
		}
		store := newFileBackedContent(cacheDir)
		hash := store.put(t, payload)

		base, err := NewManifest("c1", []BaseEntry{
			{Path: "/big.bin", Kind: KindFile, Mode: ModeFile, Size: int64(len(payload)), ContentHash: hash},
		})
		if err != nil {
			t.Fatal(err)
		}
		f := openFS(t, layerDir, base, store)
		before := cowCloneCount.Load()

		local, err := f.OpenWritable(context.Background(), "/big.bin", false)
		if err != nil {
			t.Fatalf("OpenWritable fallback: %v", err)
		}
		if cowCloneCount.Load() != before {
			t.Fatal("expected fallback path, but cowCloneCount incremented")
		}
		got, err := os.ReadFile(local)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("fallback content mismatch: err=%v len=%d", err, len(got))
		}
	})
}

func TestReadDirPureBaseAndMixedAndConcurrent(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/pure/c.txt":  {content: "c"},
		"/pure/a.txt":  {content: "a", executable: true},
		"/pure/b.link": {symlink: "a.txt"},
		"/mix/a.txt":   {content: "base-a"},
		"/mix/b.txt":   {content: "base-b"},
		"/mix/c.txt":   {content: "base-c"},
	})
	f := openFS(t, t.TempDir(), base, content)

	// Pure-base directory: sorted, exact attributes, no local entries.
	entries, err := f.ReadDir("/pure")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || entries[0].Name != "a.txt" || entries[1].Name != "b.link" || entries[2].Name != "c.txt" {
		t.Fatalf("pure ReadDir = %+v", entries)
	}
	if entries[0].Mode != ModeExecutable || entries[0].Size != 1 || entries[0].Local {
		t.Fatalf("pure a.txt = %+v", entries[0])
	}
	if entries[1].Kind != KindSymlink || entries[1].Target != "a.txt" {
		t.Fatalf("pure b.link = %+v", entries[1])
	}

	// Mixed directory: local file edit, local new file, whiteout, local dir, local symlink.
	if err := f.WriteFile("/mix/a.txt", []byte("edited-a"), ModeExecutable); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("/mix/b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/mix/d.txt", []byte("new-d"), ModeFile); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir("/mix/sub"); err != nil {
		t.Fatal(err)
	}
	if err := f.Symlink("c.txt", "/mix/ln"); err != nil {
		t.Fatal(err)
	}
	mixed, err := f.ReadDir("/mix")
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"a.txt", "c.txt", "d.txt", "ln", "sub"}
	if len(mixed) != len(wantNames) {
		t.Fatalf("mixed ReadDir len = %d (%+v), want %v", len(mixed), mixed, wantNames)
	}
	for i, name := range wantNames {
		if mixed[i].Name != name {
			t.Fatalf("mixed[%d] = %q, want %q", i, mixed[i].Name, name)
		}
	}
	if !mixed[0].Local || mixed[0].Size != 8 || mixed[0].Mode != ModeExecutable {
		t.Fatalf("mixed a.txt = %+v", mixed[0])
	}
	if mixed[1].Local || mixed[1].Size != 6 {
		t.Fatalf("mixed c.txt = %+v", mixed[1])
	}

	// Concurrent ReadDir + WriteFile + Remove on /mix under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if err := f.WriteFile("/mix/churn.txt", []byte(fmt.Sprintf("v%d", i)), ModeFile); err != nil {
				t.Errorf("WriteFile: %v", err)
				return
			}
			if err := f.Remove("/mix/churn.txt"); err != nil {
				t.Errorf("Remove: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if _, err := f.ReadDir("/mix"); err != nil {
				t.Errorf("ReadDir: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestWriteFileCleansUpStagedFileOnError(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/dir/a.txt": {content: "a"},
		"/link":      {symlink: "dir/a.txt"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)

	if err := f.WriteFile("/dir", []byte("x"), 0); !errors.Is(err, ErrIsDir) {
		t.Fatalf("WriteFile(/dir) = %v, want ErrIsDir", err)
	}
	if err := f.WriteFile("/link", []byte("x"), 0); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("WriteFile(/link) = %v, want ErrInvalid", err)
	}
	if err := f.WriteFile("/missing/file.txt", []byte("x"), 0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WriteFile(/missing/file.txt) = %v, want ErrNotExist", err)
	}
	files, err := os.ReadDir(filepath.Join(dir, filesDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("expected 0 orphan staged files after failed WriteFile, got %d", len(files))
	}
}

type atomicCountingContent struct {
	*memContent
	hashed atomic.Int64
}

func (c *atomicCountingContent) HashFile(p string) (string, error) {
	c.hashed.Add(1)
	return c.memContent.HashFile(p)
}

func TestEditsParallelHashing(t *testing.T) {
	store := &atomicCountingContent{memContent: newMemContent()}
	base := newBase(t, store.memContent, "c1", map[string]baseFile{
		"/dir/base.txt": {content: "base"},
	})
	f := openFS(t, t.TempDir(), base, store)

	const numFiles = 32
	for i := 0; i < numFiles; i++ {
		p := fmt.Sprintf("/dir/f%02d.txt", i)
		if err := f.WriteFile(p, []byte(fmt.Sprintf("payload-%02d", i)), ModeFile); err != nil {
			t.Fatal(err)
		}
	}

	edits, err := f.Edits()
	if err != nil {
		t.Fatalf("Edits: %v", err)
	}
	if len(edits) != numFiles {
		t.Fatalf("len(edits) = %d, want %d", len(edits), numFiles)
	}
	for i, e := range edits {
		wantPath := fmt.Sprintf("/dir/f%02d.txt", i)
		wantHash := hashOf([]byte(fmt.Sprintf("payload-%02d", i)))
		if e.Path != wantPath || e.ContentHash != wantHash {
			t.Fatalf("edits[%d] = %+v, want path=%s hash=%s", i, e, wantPath, wantHash)
		}
	}
	if got := store.hashed.Load(); got != numFiles {
		t.Fatalf("hashed %d files, want %d", got, numFiles)
	}

	// Second call must hit memo cache with 0 HashFile calls.
	edits2, err := f.Edits()
	if err != nil || len(edits2) != numFiles {
		t.Fatalf("second Edits = %d, %v", len(edits2), err)
	}
	if got := store.hashed.Load(); got != numFiles {
		t.Fatalf("second Edits hashed again: total=%d, want %d", got, numFiles)
	}
}

func TestUnlinkRmdirAndFileMode(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/dir/a.txt":  {content: "a"},
		"/dir/run.sh": {content: "#!/bin/sh", executable: true},
		"/dir/ln":     {symlink: "a.txt"},
	})
	f := openFS(t, t.TempDir(), base, content)

	if mode, ok := f.FileMode("/dir/a.txt"); !ok || mode != ModeFile {
		t.Fatalf("FileMode(a.txt) = %o, %v", mode, ok)
	}
	if mode, ok := f.FileMode("/dir/run.sh"); !ok || mode != ModeExecutable {
		t.Fatalf("FileMode(run.sh) = %o, %v", mode, ok)
	}
	if _, ok := f.FileMode("/dir"); ok {
		t.Fatal("FileMode(dir) should be false")
	}
	if _, ok := f.FileMode("/dir/ln"); ok {
		t.Fatal("FileMode(symlink) should be false")
	}
	if _, ok := f.FileMode("/missing"); ok {
		t.Fatal("FileMode(missing) should be false")
	}
	if err := f.Chmod("/dir/a.txt", ModeExecutable); err != nil {
		t.Fatal(err)
	}
	if mode, ok := f.FileMode("/dir/a.txt"); !ok || mode != ModeExecutable {
		t.Fatalf("FileMode after Chmod = %o, %v", mode, ok)
	}

	// Unlink refuses directories; Rmdir refuses non-directories and non-empty dirs.
	if err := f.Unlink("/dir"); !errors.Is(err, ErrIsDir) {
		t.Fatalf("Unlink(/dir) = %v, want ErrIsDir", err)
	}
	if err := f.Rmdir("/dir/a.txt"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("Rmdir(/dir/a.txt) = %v, want ErrNotDir", err)
	}
	if err := f.Rmdir("/dir"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Rmdir(/dir) = %v, want ErrNotEmpty", err)
	}
	for _, p := range []string{"/dir/a.txt", "/dir/run.sh", "/dir/ln"} {
		if err := f.Unlink(p); err != nil {
			t.Fatalf("Unlink(%s): %v", p, err)
		}
	}
	if err := f.Rmdir("/dir"); err != nil {
		t.Fatalf("Rmdir(/dir): %v", err)
	}
	if _, err := f.Stat("/dir"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(/dir) after Rmdir = %v, want ErrNotExist", err)
	}
}

func TestRebaseManyDeletedDirsAndEntries(t *testing.T) {
	check := checkSubtreeWalk
	checkSubtreeWalk = false
	defer func() { checkSubtreeWalk = check }()

	content := newMemContent()
	files1 := map[string]baseFile{}
	files2 := map[string]baseFile{}
	for d := 0; d < 120; d++ {
		for i := 0; i < 10; i++ {
			p := fmt.Sprintf("/d%03d/f%d.txt", d, i)
			files1[p] = baseFile{content: fmt.Sprintf("v1-%d-%d", d, i)}
			files2[p] = baseFile{content: fmt.Sprintf("v1-%d-%d", d, i)}
		}
	}
	// Remote adds one file to a deleted directory /d000, and updates /d119/f0.txt.
	files2["/d000/added.txt"] = baseFile{content: "added"}
	files2["/d119/f0.txt"] = baseFile{content: "v2"}

	base1 := newBase(t, content, "c1", files1)
	base2 := newBase(t, content, "c2", files2)
	f := openFS(t, t.TempDir(), base1, content)

	// Delete 80 directories, modify 200 files in remaining dirs.
	for d := 0; d < 80; d++ {
		for i := 0; i < 10; i++ {
			if err := f.Remove(fmt.Sprintf("/d%03d/f%d.txt", d, i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Remove(fmt.Sprintf("/d%03d", d)); err != nil {
			t.Fatal(err)
		}
	}
	for d := 80; d < 100; d++ {
		for i := 0; i < 10; i++ {
			if err := f.WriteFile(fmt.Sprintf("/d%03d/f%d.txt", d, i), []byte("edited"), ModeFile); err != nil {
				t.Fatal(err)
			}
		}
	}

	res, err := f.Rebase(context.Background(), base2, func(ctx context.Context, c MergeCase) (MergeResult, error) {
		return MergeResult{}, fmt.Errorf("unexpected merge: %s", c.Path)
	})
	if err != nil {
		t.Fatalf("Rebase: %v", err)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %v", res.Conflicts)
	}
	// /d000 has /d000/added.txt so it reappears with only added.txt.
	entries, err := f.ReadDir("/d000")
	if err != nil || len(entries) != 1 || entries[0].Name != "added.txt" {
		t.Fatalf("ReadDir(/d000) = %+v, %v", entries, err)
	}
	// /d001..d079 stay deleted as a whole.
	if _, err := f.Stat("/d001"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(/d001) = %v, want ErrNotExist", err)
	}
	// /d080/f0.txt keeps local edit, /d119/f0.txt takes v2.
	if got, _ := f.ReadFile(context.Background(), "/d080/f0.txt"); string(got) != "edited" {
		t.Fatalf("/d080/f0.txt = %q", got)
	}
	if got, _ := f.ReadFile(context.Background(), "/d119/f0.txt"); string(got) != "v2" {
		t.Fatalf("/d119/f0.txt = %q", got)
	}
}

func BenchmarkNewManifest(b *testing.B) {
	entries := make([]BaseEntry, 50000)
	for i := range entries {
		entries[i] = BaseEntry{
			Path:        fmt.Sprintf("/pkg%03d/sub%02d/file%04d.go", i/500, (i/50)%10, i),
			Kind:        KindFile,
			Mode:        ModeFile,
			Size:        1024,
			ContentHash: "sha256:0123456789abcdef",
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := NewManifest("c1", entries); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadDirPureBase(b *testing.B) {
	entries := make([]BaseEntry, 500)
	for i := range entries {
		entries[i] = BaseEntry{
			Path:        fmt.Sprintf("/dir/file%04d.go", i),
			Kind:        KindFile,
			Mode:        ModeFile,
			Size:        1024,
			ContentHash: "sha256:0123456789abcdef",
		}
	}
	m, err := NewManifest("c1", entries)
	if err != nil {
		b.Fatal(err)
	}
	f, err := Open(b.TempDir(), m, newMemContent(), Options{NoSync: true})
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := f.ReadDir("/dir"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadDirMixed(b *testing.B) {
	entries := make([]BaseEntry, 500)
	for i := range entries {
		entries[i] = BaseEntry{
			Path:        fmt.Sprintf("/dir/file%04d.go", i),
			Kind:        KindFile,
			Mode:        ModeFile,
			Size:        1024,
			ContentHash: "sha256:0123456789abcdef",
		}
	}
	m, err := NewManifest("c1", entries)
	if err != nil {
		b.Fatal(err)
	}
	f, err := Open(b.TempDir(), m, newMemContent(), Options{NoSync: true})
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	for i := 0; i < 20; i++ {
		if err := f.WriteFile(fmt.Sprintf("/dir/local%02d.go", i), []byte("hello"), ModeFile); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := f.ReadDir("/dir"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteFile(b *testing.B) {
	m, err := NewManifest("c1", nil)
	if err != nil {
		b.Fatal(err)
	}
	f, err := Open(b.TempDir(), m, newMemContent(), Options{NoSync: true})
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	payload := bytes.Repeat([]byte("a"), 4096)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := f.WriteFile("/bench.bin", payload, ModeFile); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEditsParallelCold(b *testing.B) {
	payload := bytes.Repeat([]byte("hash-bench-"), 4096)
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store := newMemContent()
		m, err := NewManifest("c1", nil)
		if err != nil {
			b.Fatal(err)
		}
		f, err := Open(b.TempDir(), m, store, Options{NoSync: true})
		if err != nil {
			b.Fatal(err)
		}
		for j := 0; j < 64; j++ {
			if err := f.WriteFile(fmt.Sprintf("/f%02d.bin", j), payload, ModeFile); err != nil {
				b.Fatal(err)
			}
		}
		b.StartTimer()
		if _, err := f.Edits(); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		_ = f.Close()
	}
}

func BenchmarkRebase(b *testing.B) {
	check := checkSubtreeWalk
	checkSubtreeWalk = false
	defer func() { checkSubtreeWalk = check }()

	entries1 := make([]BaseEntry, 0, 2000)
	entries2 := make([]BaseEntry, 0, 2000)
	for d := 0; d < 200; d++ {
		for j := 0; j < 10; j++ {
			p := fmt.Sprintf("/d%03d/f%d.txt", d, j)
			e := BaseEntry{Path: p, Kind: KindFile, Mode: ModeFile, Size: 5, ContentHash: "sha256:aaa"}
			entries1 = append(entries1, e)
			entries2 = append(entries2, e)
		}
	}
	base1, _ := NewManifest("c1", entries1)
	base2, _ := NewManifest("c2", entries2)

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store := newMemContent()
		f, err := Open(b.TempDir(), base1, store, Options{NoSync: true})
		if err != nil {
			b.Fatal(err)
		}
		for d := 0; d < 100; d++ {
			for j := 0; j < 10; j++ {
				_ = f.Remove(fmt.Sprintf("/d%03d/f%d.txt", d, j))
			}
			_ = f.Remove(fmt.Sprintf("/d%03d", d))
		}
		for d := 100; d < 150; d++ {
			_ = f.WriteFile(fmt.Sprintf("/d%03d/f0.txt", d), []byte("edit"), ModeFile)
		}
		b.StartTimer()
		if _, err := f.Rebase(context.Background(), base2, nil); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		_ = f.Close()
	}
}

package workspace

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestCachedTreeCloneIsolationAndStatCache(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	ws1 := filepath.Join(base, "ws1")
	if err := os.MkdirAll(filepath.Join(ws1, "repo", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("apfs tree clone payload\n"), 512)
	srcFile := filepath.Join(ws1, "repo", "sub", "hello.txt")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("hello.txt", filepath.Join(ws1, "repo", "sub", "link.txt")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	hash := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	snap := BaseSnapshot{
		CommitID: "sha256:c1",
		Files: map[string]BaseSnapshotFile{
			"/repo/sub/hello.txt": {
				Path:        "/repo/sub/hello.txt",
				RelPath:     "repo/sub/hello.txt",
				ContentHash: hash,
				Mode:        0o100644,
				Size:        st.Size(),
			},
		},
	}
	if err := WriteBaseSnapshot(ws1, snap); err != nil {
		t.Fatal(err)
	}
	statEntry, ok := StatCacheEntryFor(st, hash)
	if !ok {
		t.Fatal("StatCacheEntryFor returned false")
	}
	WriteStatCacheWithBase(ws1, map[string]StatCacheEntry{"repo/sub/hello.txt": statEntry}, snap.Files)

	key := TreeTemplateCacheKey("slice_1", "def_1", "sha256:c1", 2, "", "")
	if flatKey := TreeTemplateCacheKey("slice_1", "def_1", "sha256:c1", 2, LayoutFlat, "/repo"); flatKey == key {
		t.Fatalf("TreeTemplateCacheKey collided between nested and flat layouts: %q", key)
	}
	SaveCachedTree(cacheRoot, key, ws1, TreeTemplateMeta{
		SliceID:        "slice_1",
		DefinitionHash: "def_1",
		CommitID:       "sha256:c1",
		FileCount:      2,
		CowClones:      1,
	})

	ws2 := filepath.Join(base, "ws2")
	if err := os.MkdirAll(filepath.Join(ws2, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	meta, hit, err := TryCloneCachedTree(cacheRoot, key, ws2)
	if err != nil {
		t.Fatalf("TryCloneCachedTree: %v", err)
	}
	if runtime.GOOS != "darwin" {
		if hit {
			t.Fatal("expected hit=false on non-darwin")
		}
		return
	}
	if !hit {
		t.Fatal("expected APFS tree template hit on darwin")
	}
	if meta.FileCount != 2 || meta.CowClones != 1 {
		t.Fatalf("meta = %+v, want FileCount=2 CowClones=1", meta)
	}

	ws2File := filepath.Join(ws2, "repo", "sub", "hello.txt")
	got, err := os.ReadFile(ws2File)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("ws2 file mismatch: err=%v len=%d", err, len(got))
	}
	linkTarget, err := os.Readlink(filepath.Join(ws2, "repo", "sub", "link.txt"))
	if err != nil || linkTarget != "hello.txt" {
		t.Fatalf("ws2 symlink = %q (err=%v), want hello.txt", linkTarget, err)
	}

	// Distinct inodes (never hardlinks) + write isolation.
	st1, _ := os.Lstat(srcFile)
	st2, _ := os.Lstat(ws2File)
	if st1.Sys().(*syscall.Stat_t).Ino == st2.Sys().(*syscall.Stat_t).Ino {
		t.Fatal("expected distinct inodes between ws1 and cloned ws2")
	}

	// StatCache in ws2 must trust the cloned file immediately on first scan.
	readSnap, err := ReadBaseSnapshot(ws2)
	if err != nil || len(readSnap.Files) != 1 {
		t.Fatalf("ReadBaseSnapshot(ws2): %v len=%d", err, len(readSnap.Files))
	}
	sc := ReadStatCacheWithBase(ws2, readSnap.Files)
	gotHash, ok := sc.Hash("repo/sub/hello.txt", st2.Size(), st2.ModTime(), 0o100644)
	if !ok || gotHash != hash {
		t.Fatalf("stat cache miss in cloned ws2: ok=%v hash=%q", ok, gotHash)
	}

	// Mutating ws2 must not affect ws1 or the cached template.
	if err := os.WriteFile(ws2File, []byte("mutated by agent 2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ws1After, _ := os.ReadFile(srcFile); !bytes.Equal(ws1After, payload) {
		t.Fatal("mutating ws2 corrupted ws1")
	}

	// GS_DISABLE_COW=1 bypasses tree clone.
	t.Setenv("GS_DISABLE_COW", "1")
	ws3 := filepath.Join(base, "ws3")
	_ = os.MkdirAll(ws3, 0o755)
	if _, hit3, _ := TryCloneCachedTree(cacheRoot, key, ws3); hit3 {
		t.Fatal("expected hit=false when GS_DISABLE_COW=1")
	}
}

func TestProbeCoW(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	targetDir := filepath.Join(base, "ws")

	res := ProbeCoW(cacheRoot, targetDir)
	if runtime.GOOS == "darwin" && !res.Supported {
		t.Fatalf("expected APFS ProbeCoW Supported=true on darwin, got %+v", res)
	}

	t.Setenv("GS_DISABLE_COW", "1")
	disabled := ProbeCoW(cacheRoot, targetDir)
	if disabled.Supported || !disabled.Disabled {
		t.Fatalf("expected Disabled=true when GS_DISABLE_COW=1, got %+v", disabled)
	}
}

func TestFindCaseCollisionsAndDirProbe(t *testing.T) {
	collisions := FindCaseCollisions([]string{
		"/sandbox/linux/include/uapi/linux/netfilter_ipv4/ipt_TTL.h",
		"/sandbox/linux/include/uapi/linux/netfilter_ipv4/ipt_ttl.h",
		"/sandbox/linux/README",
		"/sandbox/linux/Makefile",
		"/sandbox/linux/include/uapi/linux/netfilter/xt_MARK.h",
		"/sandbox/linux/include/uapi/linux/netfilter/xt_mark.h",
	})
	if len(collisions) != 2 {
		t.Fatalf("len(collisions) = %d, want 2: %v", len(collisions), collisions)
	}
	if collisions[0][0] != "/sandbox/linux/include/uapi/linux/netfilter/xt_MARK.h" {
		t.Fatalf("unexpected first collision group: %v", collisions[0])
	}
	// Smoke-test IsCaseInsensitiveDir doesn't leave temp files behind.
	dir := t.TempDir()
	_ = IsCaseInsensitiveDir(dir)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("probe left files behind: err=%v entries=%v", err, entries)
	}
	_ = time.Now()
}

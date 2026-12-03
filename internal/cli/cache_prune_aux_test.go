package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneAuxCaches(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	checkCacheRoot := filepath.Join(cacheRoot, "check-cache")

	oldTime := time.Now().Add(-24 * time.Hour)

	// Create 6 tree templates (maxRetainedTreeTemplates = 4), oldest 2 should prune.
	for i := 0; i < 6; i++ {
		dir := filepath.Join(cacheRoot, "trees", "v1", "tmpl-"+string(rune('a'+i)))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ready := filepath.Join(dir, "ready.json")
		if err := os.WriteFile(ready, []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := oldTime.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(ready, mt, mt)
	}

	// Create a read-only (0555) stale check-cache directory (like Go mod cache).
	staleCheck := filepath.Join(checkCacheRoot, "old-job")
	sub := filepath.Join(staleCheck, "pkg", "mod")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(sub, "big.bin")
	if err := os.WriteFile(f, make([]byte, 4096), 0o444); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(sub, 0o555)
	_ = os.Chtimes(staleCheck, oldTime, oldTime)
	defer func() {
		_ = removeAllWritable(staleCheck)
	}()

	// Dry run reports removals without deleting.
	dry := pruneAuxCaches(cacheRoot, checkCacheRoot, 1024, 0, time.Hour, true)
	if dry.TreesRemoved != 2 || dry.CheckCacheRemoved != 1 || dry.CheckCacheBytes < 4096 {
		t.Fatalf("dry pruneAuxCaches = %+v", dry)
	}
	if _, err := os.Stat(staleCheck); err != nil {
		t.Fatal("dry run deleted check-cache")
	}

	// Real prune deletes oldest 2 tree templates + read-only check-cache dir.
	res := pruneAuxCaches(cacheRoot, checkCacheRoot, 1024, 0, time.Hour, false)
	if res.TreesRemoved != 2 || res.CheckCacheRemoved != 1 {
		t.Fatalf("pruneAuxCaches = %+v", res)
	}
	if _, err := os.Stat(staleCheck); !os.IsNotExist(err) {
		t.Fatalf("expected stale check-cache removed, err=%v", err)
	}
	remainingTrees, _ := os.ReadDir(filepath.Join(cacheRoot, "trees", "v1"))
	if len(remainingTrees) != 4 {
		t.Fatalf("remaining trees = %d, want 4", len(remainingTrees))
	}
}

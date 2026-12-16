package cache

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
)

func TestPruneObjectCachePressurePassFallback15m(t *testing.T) {
	cacheDir := t.TempDir()
	home := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", cacheDir)

	c, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	// Object 1: 1h old (newer than 6h, older than 15m -> evicted by 15m pressure fallback).
	obj1h, err := c.PutBytes([]byte("one-hour-old-object-payload-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	p1, err := c.Path(obj1h.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(p1, t1, t1); err != nil {
		t.Fatal(err)
	}

	// Object 2: 2m old (newer than 15m -> must survive pressure pass).
	obj2m, err := c.PutBytes([]byte("two-minute-old-object-payload-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := c.Path(obj2m.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	t2 := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(p2, t2, t2); err != nil {
		t.Fatal(err)
	}

	app := &stubApp{home: home, env: map[string]string{"GS_CLIENT_CACHE_DIR": cacheDir}}
	res, _, err := PruneObjectCache(app, Deps{Home: home}, 1, false)
	if err != nil {
		t.Fatalf("PruneObjectCache: %v", err)
	}
	if res.Removed != 1 {
		t.Fatalf("Removed = %d, want 1 (1h object evicted by 15m fallback)", res.Removed)
	}
	if c.Exists(obj1h.ContentHash) {
		t.Fatal("1h old object should have been evicted by 15m pressure pass")
	}
	if !c.Exists(obj2m.ContentHash) {
		t.Fatal("2m old object should have survived 15m pressure pass")
	}
}

func TestPruneAuxCachesPrunesListingsByAgeAndCap(t *testing.T) {
	cacheRoot := t.TempDir()
	listingsDir := filepath.Join(cacheRoot, "listings", "acme")
	if err := os.MkdirAll(listingsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	oldFile := filepath.Join(listingsDir, "old.bin")
	if err := os.WriteFile(oldFile, make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-26 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	midFile := filepath.Join(listingsDir, "mid.bin")
	if err := os.WriteFile(midFile, make([]byte, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	midTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(midFile, midTime, midTime)

	freshFile := filepath.Join(listingsDir, "fresh.bin")
	if err := os.WriteFile(freshFile, make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}

	// maxBytes = 1024 -> listingsCap = 256 bytes:
	// old.bin (>24h) is deleted; mid.bin (512B) pushes total >256B so deleted; fresh.bin (200B) kept!
	res := PruneAuxCaches(cacheRoot, "", 1024, 0, CacheMinAge, false)
	if res.ListingsRemoved != 2 {
		t.Fatalf("ListingsRemoved = %d, want 2", res.ListingsRemoved)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("old listing file should have been deleted")
	}
	if _, err := os.Stat(midFile); !os.IsNotExist(err) {
		t.Fatalf("over-cap listing file should have been deleted")
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Fatalf("fresh listing file under cap should have been kept: %v", err)
	}
}

func TestPruneStaleMountsRemovesOldUnmountedAndKeepsRecent(t *testing.T) {
	mountsRoot := t.TempDir()
	staleID := "0123456789abcdef"
	freshID := "fedcba9876543210"

	staleDir := mountd.StateDir(mountsRoot, staleID)
	freshDir := mountd.StateDir(mountsRoot, freshID)
	for _, dir := range []string{staleDir, freshDir} {
		if err := os.MkdirAll(filepath.Join(dir, "local"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := mountd.WriteRecord(mountsRoot, mountd.Record{ID: staleID, MountPath: filepath.Join(t.TempDir(), "unmounted-stale")}); err != nil {
		t.Fatal(err)
	}
	if err := mountd.WriteRecord(mountsRoot, mountd.Record{ID: freshID, MountPath: filepath.Join(t.TempDir(), "unmounted-fresh")}); err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	for _, p := range []string{
		filepath.Join(staleDir, "mount.json"),
		filepath.Join(staleDir, "local"),
		staleDir,
	} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	removed := PruneStaleMounts(mountsRoot, StaleMountMaxAge, false)
	if removed != 1 {
		t.Fatalf("PruneStaleMounts removed = %d, want 1", removed)
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("stale mount dir %s should have been removed", staleDir)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("fresh mount dir %s should have been kept: %v", freshDir, err)
	}
}

func TestSpawnAutoPruneDetachedChildProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test is unix-only")
	}
	cacheDir := t.TempDir()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cacheDir, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran.txt")
	script := filepath.Join(t.TempDir(), "fake-gs")
	body := "#!/bin/sh\necho \"$GS_AUTO_PRUNE_CHILD\" > \"" + marker + "\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	prevExe := autoPruneExecutable
	autoPruneExecutable = func() (string, error) { return script, nil }
	t.Cleanup(func() { autoPruneExecutable = prevExe })

	app := &stubApp{home: home, env: map[string]string{"GS_CLIENT_CACHE_DIR": cacheDir}}
	if !SpawnAutoPrune(app) {
		t.Fatal("expected SpawnAutoPrune to spawn detached child")
	}
	// Second immediate call must skip because prune.stamp was claimed.
	if SpawnAutoPrune(app) {
		t.Fatal("expected second SpawnAutoPrune within interval to skip")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(marker); err == nil && len(raw) > 0 {
			if string(raw) != "1\n" {
				t.Fatalf("child saw GS_AUTO_PRUNE_CHILD=%q, want 1", string(raw))
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("detached auto-prune child did not write marker %s", marker)
}

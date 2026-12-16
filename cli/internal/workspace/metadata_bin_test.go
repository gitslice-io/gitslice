package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBaseSnapshotBinaryRoundTripCachedAndLegacyFallback(t *testing.T) {
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "cache")
	ws1 := filepath.Join(base, "ws1")
	ws2 := filepath.Join(base, "ws2")

	snap := BaseSnapshot{
		CommitID: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Files:    map[string]BaseSnapshotFile{},
	}
	for i := 0; i < 200; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("file-%d", i)))
		hash := "sha256:" + hex.EncodeToString(sum[:])
		p := fmt.Sprintf("/sandbox/linux/drivers/net/ethernet/intel/file_%03d.c", i)
		mode := uint32(0o100644)
		if i%10 == 0 {
			mode = 0o100755
		} else if i%17 == 0 {
			mode = 0o120000
		}
		rel := p[1:]
		if i == 5 {
			rel = "custom/rel/path.c"
		}
		if i == 7 {
			hash = "legacy-non-sha256-hash"
		}
		snap.Files[p] = BaseSnapshotFile{
			Path:        p,
			RelPath:     rel,
			ContentHash: hash,
			Mode:        mode,
			Size:        int64(i * 137),
		}
	}

	key := BaseSnapshotCacheKey("slice-1", "def-1", snap.CommitID, len(snap.Files), "", "")
	flatKey := BaseSnapshotCacheKey("slice-1", "def-1", snap.CommitID, len(snap.Files), LayoutFlat, "/acme/app")
	if key == "" || flatKey == "" || key == flatKey {
		t.Fatalf("expected distinct non-empty cache keys for nested (%q) vs flat (%q)", key, flatKey)
	}
	if err := WriteBaseSnapshotCached(ws1, snap, cacheRoot, key); err != nil {
		t.Fatalf("WriteBaseSnapshotCached ws1: %v", err)
	}
	if err := WriteBaseSnapshotCached(ws2, snap, cacheRoot, key); err != nil {
		t.Fatalf("WriteBaseSnapshotCached ws2: %v", err)
	}

	for name, ws := range map[string]string{"ws1": ws1, "ws2": ws2} {
		got, err := ReadBaseSnapshot(ws)
		if err != nil {
			t.Fatalf("ReadBaseSnapshot(%s): %v", name, err)
		}
		if got.CommitID != snap.CommitID || len(got.Files) != len(snap.Files) {
			t.Fatalf("%s mismatch: commit=%q len=%d", name, got.CommitID, len(got.Files))
		}
		for p, wantFile := range snap.Files {
			if gotFile := got.Files[p]; gotFile != wantFile {
				t.Fatalf("%s[%s] = %+v, want %+v", name, p, gotFile, wantFile)
			}
		}
	}

	// Verify legacy JSON fallback still works when only base_snapshot.json exists.
	legacyWS := filepath.Join(base, "legacy")
	if err := os.MkdirAll(filepath.Join(legacyWS, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteCompactJSONFile(BaseSnapshotJSONPath(legacyWS), snap, 0o644); err != nil {
		t.Fatal(err)
	}
	gotLegacy, err := ReadBaseSnapshot(legacyWS)
	if err != nil {
		t.Fatalf("ReadBaseSnapshot legacy: %v", err)
	}
	if len(gotLegacy.Files) != len(snap.Files) {
		t.Fatalf("legacy files = %d, want %d", len(gotLegacy.Files), len(snap.Files))
	}
}

func TestStatCacheBinaryWithBaseElisionAndLegacyFallback(t *testing.T) {
	ws := t.TempDir()
	now := time.Now().Add(-time.Minute).Truncate(time.Nanosecond)
	baseFiles := map[string]BaseSnapshotFile{}
	entries := map[string]StatCacheEntry{}

	for i := 0; i < 200; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("stat-%d", i)))
		hash := "sha256:" + hex.EncodeToString(sum[:])
		rel := fmt.Sprintf("sandbox/linux/kernel/sched/file_%03d.c", i)
		baseFiles["/"+rel] = BaseSnapshotFile{
			Path:        "/" + rel,
			RelPath:     rel,
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(1000 + i),
		}
		entryHash := hash
		if i == 42 {
			// Simulate one locally edited file whose hash differs from base.
			mod := sha256.Sum256([]byte("modified"))
			entryHash = "sha256:" + hex.EncodeToString(mod[:])
		}
		mode := uint32(0o100644)
		if i%25 == 0 {
			mode = 0o100755
		}
		entries[rel] = StatCacheEntry{
			Size:        int64(1000 + i),
			ModTimeNs:   now.Add(time.Duration(i) * time.Millisecond).UnixNano(),
			Mode:        mode,
			ContentHash: entryHash,
		}
	}

	if err := WriteBaseSnapshot(ws, BaseSnapshot{CommitID: "c1", Files: baseFiles}); err != nil {
		t.Fatal(err)
	}
	WriteStatCacheWithBase(ws, entries, baseFiles)

	// Confirm the encoded binary stat cache is compact because 199/200 hashes are elided.
	info, err := os.Stat(StatCachePath(ws))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 4096 {
		t.Fatalf("stat_cache.bin unexpectedly large: %d bytes (expected <= 4096 for 200 base-matched files)", info.Size())
	}

	// ReadStatCache (without passing baseFiles) resolves elided hashes from base_snapshot.bin.
	got := ReadStatCache(ws)
	if len(got.Files) != len(entries) {
		t.Fatalf("ReadStatCache len = %d, want %d", len(got.Files), len(entries))
	}
	for rel, want := range entries {
		if gotEntry := got.Files[rel]; gotEntry != want {
			t.Fatalf("stat_cache[%s] = %+v, want %+v", rel, gotEntry, want)
		}
	}

	// Legacy stat_cache.json fallback still loads cleanly.
	legacyWS := t.TempDir()
	if err := os.MkdirAll(filepath.Join(legacyWS, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONFile(statCacheJSONPath(legacyWS), StatCache{Files: entries}, 0o600); err != nil {
		t.Fatal(err)
	}
	gotLegacy := ReadStatCache(legacyWS)
	if len(gotLegacy.Files) != len(entries) {
		t.Fatalf("legacy ReadStatCache len = %d, want %d", len(gotLegacy.Files), len(entries))
	}
}

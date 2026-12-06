package gitcompat

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectorPruneCacheEvictsLRUAndSkipsBusyRepos(t *testing.T) {
	cacheRoot := t.TempDir()
	p, err := NewProjector(ProjectorStores{}, nil, cacheRoot)
	if err != nil {
		t.Fatalf("NewProjector: %v", err)
	}

	writeDummyRepo := func(account, slice string, size int, at time.Time) string {
		repoPath := filepath.Join(cacheRoot, account, slice+".git")
		if err := os.MkdirAll(repoPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoPath, "pack.bin"), bytes.Repeat([]byte("a"), size), 0o644); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		if p.lastAccess == nil {
			p.lastAccess = map[string]time.Time{}
		}
		p.lastAccess[repoPath] = at
		p.mu.Unlock()
		return repoPath
	}

	now := time.Now()
	oldestBusy := writeDummyRepo("acme", "busy", 4096, now.Add(-3*time.Hour))
	secondOldest := writeDummyRepo("acme", "stale", 4096, now.Add(-2*time.Hour))
	newest := writeDummyRepo("acme", "fresh", 4096, now.Add(-1*time.Minute))

	// Hold a serve read lock on oldestBusy so eviction must skip it and evict
	// secondOldest instead.
	unlockServe := p.rLockServe(oldestBusy)

	p.SetMaxCacheBytes(9000) // room for 2 repos (8192 bytes), not 3 (12288 bytes)
	evicted, err := p.PruneCache()
	if err != nil {
		t.Fatalf("PruneCache: %v", err)
	}
	if evicted != 1 {
		t.Fatalf("evicted = %d, want 1", evicted)
	}

	if _, err := os.Stat(oldestBusy); err != nil {
		t.Fatalf("busy repo should NOT have been evicted: %v", err)
	}
	if _, err := os.Stat(secondOldest); !os.IsNotExist(err) {
		t.Fatalf("stale idle repo should have been evicted, stat err = %v", err)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest repo should remain: %v", err)
	}

	// After releasing busy lock, locks maps must be empty once serve lock drops.
	unlockServe()
	p.mu.Lock()
	locksLen, serveLen := len(p.locks), len(p.serveLocks)
	p.mu.Unlock()
	if locksLen != 0 || serveLen != 0 {
		t.Fatalf("expected empty lock maps after eviction, got locks=%d serveLocks=%d", locksLen, serveLen)
	}
}

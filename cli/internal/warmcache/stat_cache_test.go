package warmcache

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestWarmCacheStatCacheAndZeroDuplicateChunkHydration(t *testing.T) {
	wsDir := t.TempDir()
	mountDir := filepath.Join(wsDir, "target")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a deterministic 600 KiB file (> 256 KiB chunk threshold -> multiple FastCDC chunks).
	bigData := make([]byte, 600<<10)
	var x uint32 = 0x12345678
	for i := range bigData {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		bigData[i] = byte(x)
	}
	bigPath := filepath.Join(mountDir, "libapp.rlib")
	if err := os.WriteFile(bigPath, bigData, 0o644); err != nil {
		t.Fatal(err)
	}
	smallPath := filepath.Join(mountDir, "small.txt")
	if err := os.WriteFile(smallPath, []byte("small output\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pushCache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wholeHash := objectid.RawContentHash(bigData)

	srv := newFakeWarmCacheServer()
	baseClients, cleanup := startFakeWarmCacheClients(t, srv)
	t.Cleanup(cleanup)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	loc := ConfigLocation{BaseDir: wsDir, ConfigPath: filepath.Join(wsDir, ".gitslice", "cache.yaml")}
	mount := cachecfg.Mount{Name: "cargo", MountPath: "target", Key: "cargo-v1", MaxSnapshots: 4, Retention: 24 * time.Hour}
	pushClients := Clients{
		Cache:       baseClients.Cache,
		Blob:        baseClients.Blob,
		ObjectCache: pushCache,
	}

	// 1. First push: populates stat-cache index and skips objCache.PutFile for >= 256 KiB chunked file.
	res1, err := PushMount(context.Background(), pushClients, wsDir, loc, mount, sliceRef, ScopeMain, PushOptions{})
	if err != nil {
		t.Fatalf("PushMount #1: %v", err)
	}
	if res1.ChunkedFiles != 1 {
		t.Fatalf("ChunkedFiles = %d, want 1", res1.ChunkedFiles)
	}
	if pushCache.Exists(wholeHash) {
		t.Fatalf("chunked file >= 256 KiB should NOT be duplicated as whole-file blob in ObjectCache during PushMount")
	}

	statPath := warmCacheStatIndexPath(pushCache, mountDir)
	if _, err := os.Stat(statPath); err != nil {
		t.Fatalf("expected persisted stat-cache at %s: %v", statPath, err)
	}
	statIdx := loadWarmCacheStatIndex(statPath)
	if entry, ok := statIdx.Entries["libapp.rlib"]; !ok || entry.ContentHash != wholeHash || len(entry.Chunks) <= 1 {
		t.Fatalf("stat-cache entry for libapp.rlib invalid: %+v", entry)
	}

	// 2. Second scan hits stat-cache without re-hashing unchanged files and produces identical manifest.
	res2, err := PushMount(context.Background(), pushClients, wsDir, loc, mount, sliceRef, ScopeMain, PushOptions{BaseRootTreeID: res1.RootTreeID})
	if err != nil {
		t.Fatalf("PushMount #2: %v", err)
	}
	if !res2.Skipped || res2.RootTreeID != res1.RootTreeID {
		t.Fatalf("expected stat-cache hit to produce identical RootTreeID and skip; got %+v", res2)
	}

	// 3. Hydrate into a fresh workspace with a fresh ObjectCache:
	//    chunked file must stream directly from chunks into mountDir WITHOUT
	//    writing a second full reassembled blob into ObjectCache.
	hydrateWS := t.TempDir()
	hydrateCache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hydrateLoc := ConfigLocation{BaseDir: hydrateWS, ConfigPath: filepath.Join(hydrateWS, ".gitslice", "cache.yaml")}
	hydrateClients := Clients{
		Cache:       baseClients.Cache,
		Blob:        baseClients.Blob,
		ObjectCache: hydrateCache,
	}
	hRes, err := HydrateMount(context.Background(), hydrateClients, hydrateWS, hydrateLoc, mount, sliceRef, ScopeMain, MountOptions{})
	if err != nil {
		t.Fatalf("HydrateMount: %v", err)
	}
	if !hRes.Hit || hRes.FilesHydrated != 2 {
		t.Fatalf("unexpected HydrateMount result: %+v", hRes)
	}
	gotBig, err := os.ReadFile(filepath.Join(hydrateWS, "target", "libapp.rlib"))
	if err != nil {
		t.Fatalf("read hydrated libapp.rlib: %v", err)
	}
	if !bytes.Equal(gotBig, bigData) {
		t.Fatalf("hydrated libapp.rlib content mismatch (got hash %s want %s)", objectid.RawContentHash(gotBig), wholeHash)
	}
	if hydrateCache.Exists(wholeHash) {
		t.Fatalf("chunked hydration must NOT write a second full reassembled blob (%s) into ObjectCache", wholeHash)
	}
}

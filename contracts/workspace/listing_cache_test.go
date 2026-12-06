package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func makeTestListingEntries(n int) []*corev1.TreeEntry {
	entries := make([]*corev1.TreeEntry, n)
	for i := range n {
		kind := corev1.EntryKind_ENTRY_KIND_FILE
		mode := uint32(0o100644)
		target := ""
		if i%50 == 0 {
			kind = corev1.EntryKind_ENTRY_KIND_DIRECTORY
			mode = 0o040000
		} else if i%97 == 0 {
			kind = corev1.EntryKind_ENTRY_KIND_SYMLINK
			mode = 0o120000
			target = "../shared/link.txt"
		}
		entries[i] = &corev1.TreeEntry{
			Path:          fmt.Sprintf("/acme/app/pkg%02d/sub%02d/file_%05d.go", i/500, (i/50)%10, i),
			Kind:          kind,
			Mode:          mode,
			Size:          int64(128 + i),
			ContentHash:   fmt.Sprintf("sha256:%064x", i+1),
			SymlinkTarget: target,
		}
	}
	return entries
}

func TestListingCacheBinaryRoundTripAndLegacyJSONFallback(t *testing.T) {
	t.Setenv("GS_LISTING_CACHE", "")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	slice := &corev1.Slice{
		Id:             "slice-123",
		Ref:            ref,
		DefinitionHash: "defhash1",
		Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
	}
	commitID := "sha256:abcdef0123456789"
	want := makeTestListingEntries(120)

	// 1. Binary protobuf round-trip.
	RememberListingRef(cache, ref, slice)
	WriteCachedListing(cache, slice, commitID, want)

	pbPath, ok := listingCachePath(cache, slice, commitID)
	if !ok {
		t.Fatal("listingCachePath returned ok=false")
	}
	raw, err := os.ReadFile(pbPath)
	if err != nil {
		t.Fatalf("expected binary listing file at %s: %v", pbPath, err)
	}
	if len(raw) == 0 || raw[0] == '{' {
		t.Fatalf("expected binary protobuf encoding at %s, got prefix %q", pbPath, string(raw[:min(len(raw), 16)]))
	}

	got, ok := ReadCachedListing(cache, slice, commitID)
	if !ok {
		t.Fatal("ReadCachedListing missed binary cache entry")
	}
	if len(got) != len(want) {
		t.Fatalf("ReadCachedListing len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Fatalf("entry[%d] mismatch:\n got=%v\nwant=%v", i, got[i], want[i])
		}
	}

	// 2. Empty listing round-trip (binary protobuf marshals empty message to 0 bytes).
	emptyCommit := "sha256:0000000000000000"
	WriteCachedListing(cache, slice, emptyCommit, nil)
	gotEmpty, ok := ReadCachedListing(cache, slice, emptyCommit)
	if !ok || len(gotEmpty) != 0 {
		t.Fatalf("empty listing ReadCachedListing = (%v, %v), want (empty, true)", gotEmpty, ok)
	}

	// 3. Legacy protojson file on disk (.json) is transparently read by both
	// ReadCachedListing and NewestCachedListing / NewestCachedListingMeta.
	legacyCommit := "sha256:1111222233334444"
	legacyBase, ok := listingCacheKeyPath(cache, slice, legacyCommit)
	if !ok {
		t.Fatal("listingCacheKeyPath returned ok=false")
	}
	legacyPath := legacyBase + legacyListingCacheExt
	legacyJSON, err := protojson.Marshal(&corev1.CheckoutEntries{Entries: want[:10]})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, append([]byte("  \n"), legacyJSON...), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(legacyPath, future, future); err != nil {
		t.Fatal(err)
	}

	gotLegacy, ok := ReadCachedListing(cache, slice, legacyCommit)
	if !ok || len(gotLegacy) != 10 {
		t.Fatalf("ReadCachedListing legacy JSON = (len %d, %v), want (10, true)", len(gotLegacy), ok)
	}
	for i := range 10 {
		if !proto.Equal(gotLegacy[i], want[i]) {
			t.Fatalf("legacy entry[%d] mismatch:\n got=%v\nwant=%v", i, gotLegacy[i], want[i])
		}
	}

	// NewestCachedListingMeta finds the legacy JSON entry without decoding it;
	// LoadEntries decodes it once and caches the slice in memory.
	var decodes atomic.Int32
	restore := SetListingCacheUnmarshalHookForTest(func() { decodes.Add(1) })
	defer restore()

	meta, ok := NewestCachedListingMeta(cache, ref)
	if !ok {
		t.Fatal("NewestCachedListingMeta missed legacy JSON entry")
	}
	if decodes.Load() != 0 {
		t.Fatalf("NewestCachedListingMeta decoded %d times, want 0", decodes.Load())
	}
	if meta.CommitID != legacyCommit || meta.DefinitionHash != slice.GetDefinitionHash() || !meta.Matches(slice, legacyCommit) {
		t.Fatalf("NewestCachedListingMeta = %+v, want commit=%s def=%s", meta, legacyCommit, slice.GetDefinitionHash())
	}
	loaded1, ok := meta.LoadEntries()
	if !ok || len(loaded1) != 10 {
		t.Fatalf("LoadEntries #1 = (len %d, %v), want (10, true)", len(loaded1), ok)
	}
	loaded2, ok := meta.LoadEntries()
	if !ok || len(loaded2) != 10 {
		t.Fatalf("LoadEntries #2 = (len %d, %v), want (10, true)", len(loaded2), ok)
	}
	if decodes.Load() != 1 {
		t.Fatalf("LoadEntries decoded %d times across two calls, want 1", decodes.Load())
	}

	// Writing a new binary cache entry for the same key replaces/removes the legacy .json file.
	WriteCachedListing(cache, slice, legacyCommit, want[:10])
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("expected legacy file %s to be removed after binary write, stat err = %v", legacyPath, err)
	}
	if _, err := os.Stat(legacyBase + listingCacheExt); err != nil {
		t.Fatalf("expected binary file %s to exist: %v", legacyBase+listingCacheExt, err)
	}

	// 4. Pruning handles mixed .pb and legacy .json files.
	dir := filepath.Dir(pbPath)
	for i := range listingsKeptPerSlice + 5 {
		p := filepath.Join(dir, fmt.Sprintf("defhash1@prune%02d.json", i))
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneListingCache(dir)
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirEntries) > listingsKeptPerSlice {
		t.Fatalf("pruneListingCache left %d entries, want <= %d", len(dirEntries), listingsKeptPerSlice)
	}
}

func BenchmarkListingCacheWriteBinary(b *testing.B) {
	entries := makeTestListingEntries(10_000)
	msg := &corev1.CheckoutEntries{Entries: entries}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		data, err := proto.Marshal(msg)
		if err != nil {
			b.Fatal(err)
		}
		b.SetBytes(int64(len(data)))
	}
}

func BenchmarkListingCacheWriteLegacyJSON(b *testing.B) {
	entries := makeTestListingEntries(10_000)
	msg := &corev1.CheckoutEntries{Entries: entries}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		data, err := protojson.Marshal(msg)
		if err != nil {
			b.Fatal(err)
		}
		b.SetBytes(int64(len(data)))
	}
}

func BenchmarkListingCacheReadBinary(b *testing.B) {
	entries := makeTestListingEntries(10_000)
	data, err := proto.Marshal(&corev1.CheckoutEntries{Entries: entries})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got, ok := unmarshalCachedListing(data)
		if !ok || len(got) != len(entries) {
			b.Fatalf("unmarshalCachedListing failed: ok=%v len=%d", ok, len(got))
		}
	}
}

func BenchmarkListingCacheReadLegacyJSON(b *testing.B) {
	entries := makeTestListingEntries(10_000)
	data, err := protojson.Marshal(&corev1.CheckoutEntries{Entries: entries})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got, ok := unmarshalCachedListing(data)
		if !ok || len(got) != len(entries) {
			b.Fatalf("unmarshalCachedListing failed: ok=%v len=%d", ok, len(got))
		}
	}
}

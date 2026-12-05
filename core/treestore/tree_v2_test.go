package treestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

type countingBytesObjectStore struct {
	mu       sync.Mutex
	objects  map[string][]byte
	puts     int
	putBytes int64
	gets     int
	getKeys  []string
}

func newCountingBytesObjectStore() *countingBytesObjectStore {
	return &countingBytesObjectStore{objects: map[string][]byte{}}
}

func (m *countingBytesObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = data
	m.puts++
	m.putBytes += int64(len(data))
	m.mu.Unlock()
	return nil
}

func (m *countingBytesObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	m.mu.Lock()
	data, ok := m.objects[key]
	m.gets++
	m.getKeys = append(m.getKeys, key)
	m.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	start := offset
	if start < 0 {
		start = 0
	}
	if start > int64(len(data)) {
		start = int64(len(data))
	}
	end := int64(len(data))
	if length > 0 && start+length < end {
		end = start + length
	}
	return io.NopCloser(bytes.NewReader(data[int(start):int(end)])), nil
}

func (m *countingBytesObjectStore) rawPayload(treeID string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[Key(treeID)]
	return b, ok
}

func (m *countingBytesObjectStore) stats() (puts int, putBytes int64, gets int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.puts, m.putBytes, m.gets
}

func canonicalSHA256(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func makeCanonicalFileEdit(path, seed string, size int64) FileEdit {
	return FileEdit{
		Op:   "upsert",
		Path: path,
		File: &FileEntry{
			Path:        path,
			BlobID:      canonicalSHA256("blob:" + seed),
			ContentHash: canonicalSHA256("raw:" + seed),
			Mode:        0o100644,
			Size:        size,
		},
	}
}

func TestV2BinaryCodecRoundTripDigestDedupAndValidation(t *testing.T) {
	sameHash := canonicalSHA256("same-digest")
	entries := []Entry{
		{
			Name:        "dedup.bin",
			Kind:        "file",
			Mode:        0o100644,
			BlobID:      sameHash,
			ContentHash: sameHash,
			Size:        12345,
		},
		{
			Name:   "dir-entry",
			Kind:   "directory",
			TreeID: canonicalSHA256("subdir"),
		},
		{
			Name:        "distinct.go",
			Kind:        "file",
			Mode:        0o100755,
			BlobID:      canonicalSHA256("blob-distinct"),
			ContentHash: canonicalSHA256("raw-distinct"),
			Size:        9876543210,
		},
		{
			Name:        "legacy-synthetic.txt",
			Kind:        "file",
			Mode:        0o100644,
			BlobID:      "blob-legacy-non-sha",
			ContentHash: "sha256:UPPERCASE_OR_SHORT",
			Size:        0,
		},
	}
	sortEntries(entries)

	v1ID, v1Payload := encodeTreeNodeAndID(entries)
	v2ID, v2Payload := encodeV2LeafNodeAndID(entries)

	if v1ID == v2ID {
		t.Fatalf("expected domain-separated v2 TreeID to differ from v1 TreeID (%s)", v1ID)
	}
	if !bytes.HasPrefix(v2Payload, []byte("GST2")) {
		t.Fatalf("v2 payload missing GST2 magic: %x", v2Payload[:min(len(v2Payload), 8)])
	}
	if v1Payload[0] != '{' {
		t.Fatalf("v1 payload missing '{' prefix")
	}

	// Verify blob_id == content_hash deduplication saves 32 bytes compared to distinct hashes.
	dedupOnly := []Entry{{Name: "f", Kind: "file", Mode: 0o100644, BlobID: sameHash, ContentHash: sameHash, Size: 10}}
	distinctOnly := []Entry{{Name: "f", Kind: "file", Mode: 0o100644, BlobID: sameHash, ContentHash: canonicalSHA256("other"), Size: 10}}
	_, dedupPayload := encodeV2LeafNodeAndID(dedupOnly)
	_, distinctPayload := encodeV2LeafNodeAndID(distinctOnly)
	if len(distinctPayload)-len(dedupPayload) != 32 {
		t.Fatalf("dedup savings = %d bytes, want exactly 32 (dedup=%d distinct=%d)", len(distinctPayload)-len(dedupPayload), len(dedupPayload), len(distinctPayload))
	}

	// Dual-version decoder auto-detects both formats identically.
	decV1, err := decodeTreeBytes(v1Payload)
	if err != nil {
		t.Fatalf("decode v1: %v", err)
	}
	decV2, err := decodeTreeBytes(v2Payload)
	if err != nil {
		t.Fatalf("decode v2: %v", err)
	}
	if decV1.Version != treeVersionV1 || decV2.Version != treeVersionV2 {
		t.Fatalf("versions: v1=%q v2=%q", decV1.Version, decV2.Version)
	}
	if !reflect.DeepEqual(decV1.Entries, entries) {
		t.Fatalf("v1 entries mismatch:\ngot:  %#v\nwant: %#v", decV1.Entries, entries)
	}
	if !reflect.DeepEqual(decV2.Entries, entries) {
		t.Fatalf("v2 entries mismatch:\ngot:  %#v\nwant: %#v", decV2.Entries, entries)
	}

	// Internal node round-trip.
	chunks := []ChunkPtr{
		{MinName: "a", MaxName: "m", ChunkTreeID: canonicalSHA256("chunk1"), EntryCount: 300},
		{MinName: "n", MaxName: "z", ChunkTreeID: canonicalSHA256("chunk2"), EntryCount: 450},
	}
	intID, intPayload, total, err := encodeV2InternalNodeAndID(1, chunks)
	if err != nil {
		t.Fatalf("encodeV2InternalNodeAndID: %v", err)
	}
	if total != 750 || !strings.HasPrefix(intID, "sha256:") {
		t.Fatalf("unexpected internal metadata: id=%s total=%d", intID, total)
	}
	decInt, err := decodeTreeBytes(intPayload)
	if err != nil {
		t.Fatalf("decode internal: %v", err)
	}
	if !decInt.isInternal() || decInt.height != 1 || decInt.totalEntries != 750 || !reflect.DeepEqual(decInt.chunks, chunks) {
		t.Fatalf("internal decode mismatch: %+v", decInt)
	}

	// Reject malformed / truncated / trailing payloads cleanly.
	badPayloads := [][]byte{
		nil,
		[]byte("BAD!"),
		[]byte("GST2"),
		[]byte("GST2\x99"),
		append(append([]byte(nil), v2Payload...), 0x00),
		v2Payload[:len(v2Payload)-3],
		append(append([]byte(nil), intPayload...), 0x01),
		intPayload[:len(intPayload)-5],
	}
	for i, bad := range badPayloads {
		if _, err := decodeTreeBytes(bad); err == nil {
			t.Fatalf("case %d: expected decodeTreeBytes to reject malformed payload", i)
		}
	}
}

func TestMixedV1AndV2BackwardCompatibility(t *testing.T) {
	ctx := context.Background()
	objs := newCountingBytesObjectStore()

	// Step 1: Legacy v1 store writes a small tree (<= MaxFlatLeafEntries -> v1 JSON).
	v1Store := NewWithOptions(objs, Options{TreeFormat: TreeFormatV1})
	rootV1, err := v1Store.ApplyEdits(ctx, EmptyRootID(), []FileEdit{
		makeCanonicalFileEdit("/acme/small/a.go", "a", 10),
		makeCanonicalFileEdit("/acme/small/b.go", "b", 20),
	})
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := objs.rawPayload(rootV1); !ok || raw[0] != '{' {
		t.Fatalf("expected v1 JSON root, got ok=%v prefix=%q", ok, string(raw[:min(len(raw), 4)]))
	}

	// Step 2: Default auto store with small threshold=16 adds 60 files into /acme/wide
	// while keeping /acme/small untouched (v1 JSON) and /acme itself small (v1 JSON).
	autoStore := NewWithOptions(objs, Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 16,
		MinChunkEntries:    4,
		TargetChunkEntries: 8,
		MaxChunkEntries:    12,
	})
	edits := make([]FileEdit, 0, 60)
	for i := 0; i < 60; i++ {
		p := fmt.Sprintf("/acme/wide/f-%04d.go", i)
		edits = append(edits, makeCanonicalFileEdit(p, p, int64(100+i)))
	}
	mixedRoot, err := autoStore.ApplyEdits(ctx, rootV1, edits)
	if err != nil {
		t.Fatal(err)
	}

	// Root "/" and "/acme" and "/acme/small" must still be v1 JSON; "/acme/wide" must be v2 binary chunked!
	if raw, ok := objs.rawPayload(mixedRoot); !ok || raw[0] != '{' {
		t.Fatalf("expected mixedRoot to remain v1 JSON")
	}
	smallEntry, err := autoStore.GetEntry(ctx, mixedRoot, "/acme/small")
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := objs.rawPayload(smallEntry.TreeID); !ok || raw[0] != '{' {
		t.Fatalf("expected /acme/small to remain v1 JSON")
	}
	wideEntry, err := autoStore.GetEntry(ctx, mixedRoot, "/acme/wide")
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := objs.rawPayload(wideEntry.TreeID); !ok || !isV2BinaryPayload(raw) {
		t.Fatalf("expected /acme/wide to be v2 binary GST2")
	}

	// Also add a v1 small subdir INSIDE the v2 chunked /acme/wide directory!
	mixedRoot2, err := autoStore.ApplyEdits(ctx, mixedRoot, []FileEdit{
		makeCanonicalFileEdit("/acme/wide/nested/inside.go", "inside", 42),
	})
	if err != nil {
		t.Fatal(err)
	}
	nestedEntry, err := autoStore.GetEntry(ctx, mixedRoot2, "/acme/wide/nested")
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := objs.rawPayload(nestedEntry.TreeID); !ok || raw[0] != '{' {
		t.Fatalf("expected /acme/wide/nested (1 file) inside v2 wide dir to be v1 JSON")
	}

	// Verify ReadNode flattens the chunked /acme/wide directory transparently for legacy callers.
	wideEntry2, err := autoStore.GetEntry(ctx, mixedRoot2, "/acme/wide")
	if err != nil {
		t.Fatal(err)
	}
	flatWide, err := autoStore.ReadNode(ctx, wideEntry2.TreeID)
	if err != nil {
		t.Fatal(err)
	}
	if flatWide.isInternal() || len(flatWide.Entries) != 61 {
		t.Fatalf("ReadNode flattened len=%d internal=%v, want 61 flat entries", len(flatWide.Entries), flatWide.isInternal())
	}

	// A cold uncached reader (with default options) reads and verifies the entire mixed tree cleanly.
	coldReader := NewUncached(objs)
	report, err := coldReader.VerifyReachable(ctx, mixedRoot2)
	if err != nil {
		t.Fatalf("VerifyReachable(mixedRoot2): %v", err)
	}
	if report.FileCount != 63 {
		t.Fatalf("VerifyReachable FileCount = %d, want 63", report.FileCount)
	}
	files, err := coldReader.ListFiles(ctx, mixedRoot2, "/")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 63 {
		t.Fatalf("ListFiles count = %d, want 63", len(files))
	}
}

func TestProllyTreeHistoryIndependentDeterminism5000(t *testing.T) {
	ctx := context.Background()
	const n = 5000

	opts := Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 128,
		MinChunkEntries:    32,
		TargetChunkEntries: 64,
		MaxChunkEntries:    128,
	}

	baseEdits := make([]FileEdit, n)
	for i := 0; i < n; i++ {
		p := fmt.Sprintf("/acme/repo/item-%05d.go", i)
		baseEdits[i] = makeCanonicalFileEdit(p, p, int64(i+1))
	}

	// 1. Forward batch insert (single batch).
	s1 := NewWithOptions(newCountingBytesObjectStore(), opts)
	rootForwardBatch, err := s1.ApplyEdits(ctx, EmptyRootID(), baseEdits)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Forward multi-step incremental batches (100 edits per step).
	s2 := NewWithOptions(newCountingBytesObjectStore(), opts)
	rootForwardIncr := EmptyRootID()
	for i := 0; i < n; i += 100 {
		rootForwardIncr, err = s2.ApplyEdits(ctx, rootForwardIncr, baseEdits[i:i+100])
		if err != nil {
			t.Fatal(err)
		}
	}

	// 3. Reverse incremental batches (73 edits per step).
	rev := make([]FileEdit, n)
	for i := 0; i < n; i++ {
		rev[i] = baseEdits[n-1-i]
	}
	s3 := NewWithOptions(newCountingBytesObjectStore(), opts)
	rootReverseIncr := EmptyRootID()
	for i := 0; i < n; i += 73 {
		end := min(i+73, n)
		rootReverseIncr, err = s3.ApplyEdits(ctx, rootReverseIncr, rev[i:end])
		if err != nil {
			t.Fatal(err)
		}
	}

	// 4. Shuffled incremental batches + extra noise entries inserted and then deleted!
	rng := rand.New(rand.NewSource(42))
	shuf := append([]FileEdit(nil), baseEdits...)
	rng.Shuffle(len(shuf), func(i, j int) { shuf[i], shuf[j] = shuf[j], shuf[i] })

	s4 := NewWithOptions(newCountingBytesObjectStore(), opts)
	rootShuffled := EmptyRootID()
	// Insert 600 temporary files first, interleave real files, then delete all temporary files.
	tempDeletes := make([]FileEdit, 0, 600)
	tempInserts := make([]FileEdit, 0, 600)
	for i := 0; i < 600; i++ {
		p := fmt.Sprintf("/acme/repo/temp-%04d-noise.tmp", i)
		tempInserts = append(tempInserts, makeCanonicalFileEdit(p, p, 999))
		tempDeletes = append(tempDeletes, FileEdit{Op: "delete", Path: p})
	}
	rootShuffled, err = s4.ApplyEdits(ctx, rootShuffled, tempInserts[:300])
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i += 137 {
		end := min(i+137, n)
		rootShuffled, err = s4.ApplyEdits(ctx, rootShuffled, shuf[i:end])
		if err != nil {
			t.Fatal(err)
		}
		if i == 137*10 {
			rootShuffled, err = s4.ApplyEdits(ctx, rootShuffled, tempInserts[300:])
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	rootShuffled, err = s4.ApplyEdits(ctx, rootShuffled, tempDeletes)
	if err != nil {
		t.Fatal(err)
	}

	if rootForwardBatch != rootForwardIncr {
		t.Fatalf("forward batch (%s) != forward incremental (%s)", rootForwardBatch, rootForwardIncr)
	}
	if rootForwardBatch != rootReverseIncr {
		t.Fatalf("forward batch (%s) != reverse incremental (%s)", rootForwardBatch, rootReverseIncr)
	}
	if rootForwardBatch != rootShuffled {
		t.Fatalf("forward batch (%s) != shuffled+noise-deleted (%s)", rootForwardBatch, rootShuffled)
	}
}

// TestProllyMultiLevelRandomizedHistoryIndependence stresses multi-level
// Prolly trees (height 0 -> 1 -> 2 -> 3 -> 2 -> 1 -> 0) under random inserts,
// updates, renames, and mass deletes, asserting bit-for-bit TreeID parity with
// a fresh build from scratch at every single step.
func TestProllyMultiLevelRandomizedHistoryIndependence(t *testing.T) {
	ctx := context.Background()
	opts := Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 10,
		MinChunkEntries:    2,
		TargetChunkEntries: 4,
		MaxChunkEntries:    6,
	}
	objs := newCountingBytesObjectStore()
	store := NewWithOptions(objs, opts)
	root := EmptyRootID()

	// Ground truth map: name -> FileEdit
	truth := map[string]FileEdit{}
	rng := rand.New(rand.NewSource(1337))
	maxHeightSeen := uint8(0)

	verifyParity := func(step string) {
		t.Helper()
		// Build fresh from scratch in a clean store.
		freshEdits := make([]FileEdit, 0, len(truth))
		for _, e := range truth {
			freshEdits = append(freshEdits, e)
		}
		freshStore := NewWithOptions(newCountingBytesObjectStore(), opts)
		wantRoot, err := freshStore.ApplyEdits(ctx, EmptyRootID(), freshEdits)
		if err != nil {
			t.Fatalf("%s: fresh ApplyEdits: %v", step, err)
		}
		if root != wantRoot {
			t.Fatalf("%s: incremental root %s != fresh root %s (len=%d)", step, root, wantRoot, len(truth))
		}
		if _, err := NewUncached(objs).VerifyReachable(ctx, root); err != nil {
			t.Fatalf("%s: VerifyReachable: %v", step, err)
		}
		if len(truth) > 0 {
			dirEntry, err := store.GetEntry(ctx, root, "/acme/d")
			if err != nil {
				t.Fatalf("%s: GetEntry(/acme/d): %v", step, err)
			}
			node, err := store.readSharedNode(ctx, dirEntry.TreeID)
			if err != nil {
				t.Fatalf("%s: readSharedNode: %v", step, err)
			}
			if node.height > maxHeightSeen {
				maxHeightSeen = node.height
			}
		}
	}

	// Phase 1: Grow to ~220 entries (guaranteed height >= 3 with maxChunk=6, 6^2=36, 6^3=216!).
	for round := 0; round < 35; round++ {
		var batch []FileEdit
		k := 1 + rng.Intn(12)
		for j := 0; j < k; j++ {
			id := rng.Intn(300)
			name := fmt.Sprintf("k-%04d", id)
			p := "/acme/d/" + name
			e := makeCanonicalFileEdit(p, fmt.Sprintf("%s-v%d", name, round), int64(round*100+id))
			truth[name] = e
			batch = append(batch, e)
		}
		// Deduplicate batch by path (last write wins).
		dedup := map[string]FileEdit{}
		for _, e := range batch {
			dedup[e.Path] = e
		}
		batch = batch[:0]
		for _, e := range dedup {
			batch = append(batch, e)
		}
		var err error
		root, err = store.ApplyEdits(ctx, root, batch)
		if err != nil {
			t.Fatalf("grow round %d: %v", round, err)
		}
		verifyParity(fmt.Sprintf("grow-%d", round))
	}

	if maxHeightSeen < 2 {
		t.Fatalf("expected multi-level Prolly tree height >= 2, max seen was %d", maxHeightSeen)
	}

	// Phase 2: Mixed random updates + deletes + inserts + sequential rename.
	for round := 0; round < 40; round++ {
		var batch []FileEdit
		seenPaths := map[string]bool{}
		for j := 0; j < 8; j++ {
			id := rng.Intn(300)
			name := fmt.Sprintf("k-%04d", id)
			p := "/acme/d/" + name
			if seenPaths[p] {
				continue
			}
			seenPaths[p] = true
			if rng.Intn(10) < 6 {
				delete(truth, name)
				batch = append(batch, FileEdit{Op: "delete", Path: p})
			} else {
				e := makeCanonicalFileEdit(p, fmt.Sprintf("%s-m%d", name, round), int64(round*1000+id))
				truth[name] = e
				batch = append(batch, e)
			}
		}
		var err error
		root, err = store.ApplyEdits(ctx, root, batch)
		if err != nil {
			t.Fatalf("mix round %d: %v", round, err)
		}
		verifyParity(fmt.Sprintf("mix-%d", round))
	}

	// Phase 3: Mass delete down through height 2 -> height 1 -> flat v1 -> empty root!
	keys := make([]string, 0, len(truth))
	for k := range truth {
		keys = append(keys, k)
	}
	rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	for i := 0; i < len(keys); i += 5 {
		end := min(i+5, len(keys))
		var batch []FileEdit
		for _, k := range keys[i:end] {
			delete(truth, k)
			batch = append(batch, FileEdit{Op: "delete", Path: "/acme/d/" + k})
		}
		var err error
		root, err = store.ApplyEdits(ctx, root, batch)
		if err != nil {
			t.Fatalf("drain %d: %v", i, err)
		}
		verifyParity(fmt.Sprintf("drain-%d", i))
	}
	if root != EmptyRootID() {
		t.Fatalf("final drained root = %s, want EmptyRootID", root)
	}
}

func TestWideDir20KIncrementalEditDiffWalkSubtreeAndCollapse(t *testing.T) {
	ctx := context.Background()
	const numFiles = 20000

	objs := newCountingBytesObjectStore()
	// Default production thresholds: MaxFlatLeafEntries=1024, Min=256, Target=512, Max=1024.
	store := New(objs)

	edits := make([]FileEdit, numFiles)
	for i := 0; i < numFiles; i++ {
		p := fmt.Sprintf("/acme/wide/file-%05d.go", i)
		edits[i] = makeCanonicalFileEdit(p, p, int64(1024+i))
	}
	root1, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
	if err != nil {
		t.Fatalf("initial 20k ApplyEdits: %v", err)
	}

	// Verify /acme/wide is chunked v2 and every chunk is well below cache.Store's 4 MiB limit!
	wideEntry, err := store.GetEntry(ctx, root1, "/acme/wide")
	if err != nil {
		t.Fatal(err)
	}
	wideNode, err := store.readSharedNode(ctx, wideEntry.TreeID)
	if err != nil {
		t.Fatal(err)
	}
	if !wideNode.isInternal() || wideNode.totalEntries != numFiles {
		t.Fatalf("wideNode internal=%v total=%d, want internal=true total=%d", wideNode.isInternal(), wideNode.totalEntries, numFiles)
	}
	if len(wideNode.chunks) < 15 || len(wideNode.chunks) > 100 {
		t.Fatalf("unexpected chunk count %d for 20k entries", len(wideNode.chunks))
	}
	for i, ch := range wideNode.chunks {
		raw, ok := objs.rawPayload(ch.ChunkTreeID)
		if !ok {
			t.Fatalf("chunk %d (%s) missing from object store", i, ch.ChunkTreeID)
		}
		if len(raw) > 256<<10 {
			t.Fatalf("chunk %d payload = %d bytes, expected ~25-120 KB (well below 4 MiB)", i, len(raw))
		}
	}

	// 1. O(log N) single-file edit in 20,000-entry directory: must rewrite only 1-2 chunks + ancestors!
	putsBefore, bytesBefore, _ := objs.stats()
	root2, err := store.ApplyEdits(ctx, root1, []FileEdit{
		makeCanonicalFileEdit("/acme/wide/file-12345.go", "updated-12345", 9999),
	})
	if err != nil {
		t.Fatal(err)
	}
	putsAfter, bytesAfter, _ := objs.stats()
	editPuts := putsAfter - putsBefore
	editBytes := bytesAfter - bytesBefore
	// 1 leaf chunk + 1 internal /acme/wide root + /acme + / = 4 objects total!
	if editPuts > 6 {
		t.Fatalf("1-file edit in 20k dir wrote %d objects, want <= 6 (O(log N) chunk rewrite)", editPuts)
	}
	if editBytes > 256<<10 {
		t.Fatalf("1-file edit in 20k dir wrote %d bytes, want <= 256 KiB (not multi-MB full dir rewrite)", editBytes)
	}

	// Verify updated file & untouched neighbor.
	gotUpdated, err := store.GetFile(ctx, root2, "/acme/wide/file-12345.go")
	if err != nil || gotUpdated.Size != 9999 {
		t.Fatalf("GetFile updated = (%+v, %v)", gotUpdated, err)
	}
	gotOld, err := store.GetFile(ctx, root1, "/acme/wide/file-12345.go")
	if err != nil || gotOld.Size != 1024+12345 {
		t.Fatalf("old tree GetFile = (%+v, %v)", gotOld, err)
	}

	// 2. DiffTree skips unchanged chunks in 20k directory (verified via uncached Get counter!).
	uncached := NewUncached(objs)
	_, _, getsBefore := objs.stats()
	changed, removed, ok, err := uncached.DiffTree(ctx, root1, root2, "/acme/wide")
	if err != nil || !ok {
		t.Fatalf("DiffTree: ok=%v err=%v", ok, err)
	}
	_, _, getsAfter := objs.stats()
	diffGets := getsAfter - getsBefore
	if len(changed) != 1 || changed[0].Path != "/acme/wide/file-12345.go" || len(removed) != 0 {
		t.Fatalf("DiffTree mismatch: changed=%+v removed=%v", changed, removed)
	}
	// Resolve /acme/wide on both roots (4 reads) + old/new /acme/wide internal roots (2 reads) + 2 differing leaf chunks = ~8 reads, far below ~80 chunks!
	if diffGets > 14 {
		t.Fatalf("DiffTree on 20k dir performed %d ObjectStore Gets, want <= 14 (must skip unchanged chunks)", diffGets)
	}

	// 3. WalkTree keyset seek across chunk boundaries reads O(log N) objects!
	_, _, getsBefore = objs.stats()
	var walked []string
	err = uncached.WalkTree(ctx, root2, "/acme/wide", "/acme/wide/file-19500.go", func(e TreeEntry) (bool, error) {
		walked = append(walked, e.Path)
		return len(walked) < 5, nil
	})
	if err != nil {
		t.Fatalf("WalkTree seek: %v", err)
	}
	_, _, getsAfter = objs.stats()
	walkGets := getsAfter - getsBefore
	wantWalked := []string{
		"/acme/wide/file-19501.go",
		"/acme/wide/file-19502.go",
		"/acme/wide/file-19503.go",
		"/acme/wide/file-19504.go",
		"/acme/wide/file-19505.go",
	}
	if !reflect.DeepEqual(walked, wantWalked) {
		t.Fatalf("WalkTree got %v, want %v", walked, wantWalked)
	}
	// Resolve /acme/wide + internal root + 1-2 leaf chunks + prefix lookup = <= 8 Gets!
	if walkGets > 10 {
		t.Fatalf("WalkTree seek on 20k dir performed %d Gets, want <= 10 (O(log N) chunk seek)", walkGets)
	}

	// 4. ReadSubtree with MaxEntries=50 stops lazily without reading all 40 chunks!
	_, _, getsBefore = objs.stats()
	sub, err := uncached.ReadSubtree(ctx, root2, "/acme/wide", SubtreeOptions{MaxDepth: 0, MaxEntries: 50})
	if err != nil {
		t.Fatalf("ReadSubtree: %v", err)
	}
	_, _, getsAfter = objs.stats()
	subGets := getsAfter - getsBefore
	if !sub.Truncated || len(sub.Nodes) != 1 || len(sub.Nodes[0].Entries) != 50 || !sub.Nodes[0].Truncated {
		t.Fatalf("ReadSubtree unexpected result: truncated=%v nodes=%d entries=%d", sub.Truncated, len(sub.Nodes), len(sub.Nodes[0].Entries))
	}
	if subGets > 8 {
		t.Fatalf("ReadSubtree(MaxEntries=50) performed %d Gets, want <= 8 (must stream chunks lazily)", subGets)
	}
}

func TestV2CollapseToFlatOnMassDeletionAndModeV2(t *testing.T) {
	ctx := context.Background()

	for _, format := range []TreeFormat{TreeFormatAuto, TreeFormatV2} {
		t.Run(string(format), func(t *testing.T) {
			objs := newCountingBytesObjectStore()
			opts := Options{
				TreeFormat:         format,
				MaxFlatLeafEntries: 16,
				MinChunkEntries:    4,
				TargetChunkEntries: 8,
				MaxChunkEntries:    12,
			}
			store := NewWithOptions(objs, opts)

			// Grow above MaxFlatLeafEntries (40 > 16 -> chunked internal v2).
			edits := make([]FileEdit, 40)
			for i := 0; i < 40; i++ {
				p := fmt.Sprintf("/acme/dir/f-%03d.txt", i)
				edits[i] = makeCanonicalFileEdit(p, p, int64(i+1))
			}
			chunkedRoot, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
			if err != nil {
				t.Fatal(err)
			}
			dirEntry, err := store.GetEntry(ctx, chunkedRoot, "/acme/dir")
			if err != nil {
				t.Fatal(err)
			}
			dirNode, err := store.readSharedNode(ctx, dirEntry.TreeID)
			if err != nil {
				t.Fatal(err)
			}
			if !dirNode.isInternal() {
				t.Fatalf("expected /acme/dir with 40 entries to be chunked internal")
			}

			// Mass delete 30 entries -> 10 remaining (<= MaxFlatLeafEntries=16 -> collapse to flat!).
			deletes := make([]FileEdit, 30)
			for i := 10; i < 40; i++ {
				deletes[i-10] = FileEdit{Op: "delete", Path: fmt.Sprintf("/acme/dir/f-%03d.txt", i)}
			}
			collapsedRoot, err := store.ApplyEdits(ctx, chunkedRoot, deletes)
			if err != nil {
				t.Fatal(err)
			}

			collapsedDir, err := store.GetEntry(ctx, collapsedRoot, "/acme/dir")
			if err != nil {
				t.Fatal(err)
			}
			collapsedNode, err := store.readSharedNode(ctx, collapsedDir.TreeID)
			if err != nil {
				t.Fatal(err)
			}
			if collapsedNode.isInternal() {
				t.Fatalf("expected /acme/dir with 10 entries to collapse back to flat node")
			}
			raw, ok := objs.rawPayload(collapsedDir.TreeID)
			if !ok {
				t.Fatal("collapsed dir missing from object store")
			}
			if format == TreeFormatAuto && raw[0] != '{' {
				t.Fatalf("auto mode collapsed dir should be v1 JSON, got magic %q", string(raw[:4]))
			}
			if format == TreeFormatV2 && !isV2BinaryPayload(raw) {
				t.Fatalf("v2 mode collapsed dir should be v2 binary leaf, got magic %q", string(raw[:4]))
			}

			// Must produce the exact same TreeID as building those 10 files flat from scratch!
			freshStore := NewWithOptions(newCountingBytesObjectStore(), opts)
			freshRoot, err := freshStore.ApplyEdits(ctx, EmptyRootID(), edits[:10])
			if err != nil {
				t.Fatal(err)
			}
			if collapsedRoot != freshRoot {
				t.Fatalf("collapsed root %s != fresh flat root %s", collapsedRoot, freshRoot)
			}
		})
	}

	t.Run("v1_forced_rollback", func(t *testing.T) {
		objs := newCountingBytesObjectStore()
		v2Store := NewWithOptions(objs, Options{
			TreeFormat:         TreeFormatAuto,
			MaxFlatLeafEntries: 16,
			MinChunkEntries:    4,
			TargetChunkEntries: 8,
			MaxChunkEntries:    12,
		})
		edits := make([]FileEdit, 30)
		for i := 0; i < 30; i++ {
			p := fmt.Sprintf("/acme/dir/f-%03d.txt", i)
			edits[i] = makeCanonicalFileEdit(p, p, int64(i+1))
		}
		v2Root, err := v2Store.ApplyEdits(ctx, EmptyRootID(), edits)
		if err != nil {
			t.Fatal(err)
		}

		// A store explicitly forced to TreeFormatV1 rewrites the chunked v2 dir
		// back to legacy v1 JSON on mutation while preserving all entries.
		v1Store := NewWithOptions(objs, Options{
			TreeFormat:         TreeFormatV1,
			MaxFlatLeafEntries: 16,
		})
		v1Root, err := v1Store.ApplyEdits(ctx, v2Root, []FileEdit{
			makeCanonicalFileEdit("/acme/dir/f-000.txt", "v1-rollback", 999),
		})
		if err != nil {
			t.Fatal(err)
		}
		dirEntry, err := v1Store.GetEntry(ctx, v1Root, "/acme/dir")
		if err != nil {
			t.Fatal(err)
		}
		raw, ok := objs.rawPayload(dirEntry.TreeID)
		if !ok || len(raw) == 0 || raw[0] != '{' {
			t.Fatalf("expected v1 JSON after TreeFormatV1 mutation, got ok=%v", ok)
		}
		if report, err := NewUncached(objs).VerifyReachable(ctx, v1Root); err != nil || report.FileCount != 30 {
			t.Fatalf("VerifyReachable after v1 rollback = (%+v, %v)", report, err)
		}
	})
}

func TestBufferingStorePruneToRootsPreservesV2ChunksInEditChain(t *testing.T) {
	ctx := context.Background()
	objs := newCountingBytesObjectStore()
	opts := Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 16,
		MinChunkEntries:    4,
		TargetChunkEntries: 8,
		MaxChunkEntries:    12,
	}
	store := NewWithOptions(objs, opts)

	initEdits := make([]FileEdit, 50)
	for i := 0; i < 50; i++ {
		p := fmt.Sprintf("/acme/big/f-%03d.go", i)
		initEdits[i] = makeCanonicalFileEdit(p, p, int64(i+1))
	}
	baseRoot, err := store.ApplyEdits(ctx, EmptyRootID(), initEdits)
	if err != nil {
		t.Fatal(err)
	}

	// Run an ApplyEditChain with updates, sequential rename (which produces
	// unreachable intermediate chunked nodes that pruneToRoots MUST discard),
	// and a deletion, keeping all intermediate chain roots reachable!
	editSets := [][]FileEdit{
		{makeCanonicalFileEdit("/acme/big/f-010.go", "v2", 200)},
		{{Op: "rename", OldPath: "/acme/big/f-020.go", Path: "/acme/big/f-020-renamed.go"}},
		{{Op: "delete", Path: "/acme/big/f-030.go"}, makeCanonicalFileEdit("/acme/big/f-099.go", "new", 999)},
	}
	roots, err := store.ApplyEditChain(ctx, baseRoot, editSets)
	if err != nil {
		t.Fatalf("ApplyEditChain: %v", err)
	}

	// Every returned root in the chain must pass strict VerifyReachable on an
	// uncached reader (proving ZERO reachable v2 chunks were accidentally pruned!).
	uncached := NewUncached(objs)
	for i, r := range roots {
		report, err := uncached.VerifyReachable(ctx, r)
		if err != nil {
			t.Fatalf("VerifyReachable(roots[%d]=%s): %v", i, r, err)
		}
		if report.FileCount != 50 {
			t.Fatalf("roots[%d] FileCount = %d, want 50", i, report.FileCount)
		}
	}
	if _, err := uncached.GetFile(ctx, roots[2], "/acme/big/f-020-renamed.go"); err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}
	if _, err := uncached.GetFile(ctx, roots[2], "/acme/big/f-030.go"); err != ErrNotFound {
		t.Fatalf("deleted file err = %v, want ErrNotFound", err)
	}
}

func TestWalkTreeChunkedSpecialPunctuationAllCursors(t *testing.T) {
	ctx := context.Background()
	opts := Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 6,
		MinChunkEntries:    2,
		TargetChunkEntries: 3,
		MaxChunkEntries:    4,
	}
	store := NewWithOptions(newCountingBytesObjectStore(), opts)

	paths := []string{
		"/acme/a.txt",
		"/acme/b.txt",
		"/acme/c.txt",
		"/acme/foo/a.go",
		"/acme/foo/sub/z.go",
		"/acme/foo-bar/m.go",
		"/acme/foo-bar/z.go",
		"/acme/foo-bar-baz/deep.go",
		"/acme/foo-bar!",
		"/acme/foo.txt",
		"/acme/foo0",
		"/acme/foo_bar/x.go",
		"/acme/g.txt",
		"/acme/h.txt",
		"/acme/src/b.go",
		"/acme/z.txt",
	}
	edits := make([]FileEdit, len(paths))
	for i, p := range paths {
		edits[i] = makeCanonicalFileEdit(p, p, int64(i+1))
	}
	root, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
	if err != nil {
		t.Fatal(err)
	}

	wantAll, err := store.ListTree(ctx, root, "/acme")
	if err != nil {
		t.Fatal(err)
	}

	cursors := []string{"", "/", "/acme", "/acme/", "/acme/foo", "/acme/foo/", "/acme/foo-bar", "/acme/foo-bar/", "/acme/foo-bar!", "/acme/foo.txt", "/acme/zzz"}
	for _, e := range wantAll {
		cursors = append(cursors, e.Path)
		if e.Kind == "directory" {
			cursors = append(cursors, e.Path+"/")
		}
	}
	for _, cursor := range cursors {
		var want []TreeEntry
		for _, e := range wantAll {
			if cursor == "" || e.Path > cursor {
				want = append(want, e)
			}
		}
		var got []TreeEntry
		err := store.WalkTree(ctx, root, "/acme", cursor, func(e TreeEntry) (bool, error) {
			got = append(got, e)
			return true, nil
		})
		if err != nil {
			t.Fatalf("WalkTree(after=%q): %v", cursor, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("WalkTree(after=%q) mismatch:\n got: %v\nwant: %v", cursor, treeEntryPaths(got), treeEntryPaths(want))
		}
	}
}

func TestDiffTreeAcrossV1V2BoundaryAndMultiLevelSplits(t *testing.T) {
	ctx := context.Background()
	objs := newCountingBytesObjectStore()
	opts := Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 12,
		MinChunkEntries:    3,
		TargetChunkEntries: 5,
		MaxChunkEntries:    8,
	}
	store := NewWithOptions(objs, opts)

	// Start with 10 files (flat v1 JSON).
	var edits10 []FileEdit
	for i := 0; i < 10; i++ {
		p := fmt.Sprintf("/acme/d/f-%03d.go", i*10)
		edits10 = append(edits10, makeCanonicalFileEdit(p, p, int64(i+1)))
	}
	rFlat, err := store.ApplyEdits(ctx, EmptyRootID(), edits10)
	if err != nil {
		t.Fatal(err)
	}

	// Grow to 90 files (height-2 chunked v2) + change 1 existing file + delete 1 existing file.
	var editsGrow []FileEdit
	for i := 0; i < 80; i++ {
		p := fmt.Sprintf("/acme/d/g-%03d.go", i)
		editsGrow = append(editsGrow, makeCanonicalFileEdit(p, p, int64(100+i)))
	}
	editsGrow = append(editsGrow,
		makeCanonicalFileEdit("/acme/d/f-020.go", "modified-f-020", 777),
		FileEdit{Op: "delete", Path: "/acme/d/f-050.go"},
	)
	rChunked, err := store.ApplyEdits(ctx, rFlat, editsGrow)
	if err != nil {
		t.Fatal(err)
	}

	// Diff v1 flat -> v2 height-2 chunked AND reverse v2 height-2 chunked -> v1 flat!
	for _, tc := range []struct {
		name     string
		old, new string
	}{
		{"v1_to_v2_multilevel", rFlat, rChunked},
		{"v2_multilevel_to_v1", rChunked, rFlat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed, removed, ok, err := store.DiffTree(ctx, tc.old, tc.new, "/acme")
			if err != nil || !ok {
				t.Fatalf("DiffTree: ok=%v err=%v", ok, err)
			}
			wantChanged, wantRemoved := referenceDiff(t, store, tc.old, tc.new, "/acme")
			if !reflect.DeepEqual(changed, wantChanged) {
				t.Fatalf("changed mismatch:\ngot len=%d\nwant len=%d", len(changed), len(wantChanged))
			}
			if !reflect.DeepEqual(removed, wantRemoved) {
				t.Fatalf("removed mismatch:\ngot:  %v\nwant: %v", removed, wantRemoved)
			}
		})
	}
}

func referenceDiff(t *testing.T, store *Store, oldRoot, newRoot, p string) ([]TreeEntry, []string) {
	t.Helper()
	ctx := context.Background()
	oldList, err := store.ListTree(ctx, oldRoot, p)
	if err != nil {
		t.Fatal(err)
	}
	newList, err := store.ListTree(ctx, newRoot, p)
	if err != nil {
		t.Fatal(err)
	}
	oldMap := make(map[string]TreeEntry, len(oldList))
	for _, e := range oldList {
		oldMap[e.Path] = e
	}
	newMap := make(map[string]TreeEntry, len(newList))
	for _, e := range newList {
		newMap[e.Path] = e
	}
	var changed []TreeEntry
	var removed []string
	for _, ne := range newList {
		oe, had := oldMap[ne.Path]
		if had && oe.Kind == "directory" && ne.Kind == "directory" {
			continue
		}
		if had && oe.Kind == ne.Kind && oe.Mode == ne.Mode && oe.ContentHash == ne.ContentHash && oe.BlobID == ne.BlobID && oe.Size == ne.Size {
			continue
		}
		if had && oe.Kind != ne.Kind {
			removed = append(removed, ne.Path)
		}
		changed = append(changed, ne)
	}
	for _, oe := range oldList {
		if _, has := newMap[oe.Path]; !has {
			// Topmost removed only.
			parentRemoved := false
			parts := strings.Split(strings.TrimPrefix(oe.Path, "/"), "/")
			for i := 1; i < len(parts); i++ {
				anc := "/" + strings.Join(parts[:i], "/")
				if anc == p {
					continue
				}
				if _, ancInOld := oldMap[anc]; ancInOld {
					if _, ancInNew := newMap[anc]; !ancInNew {
						parentRemoved = true
						break
					}
				}
			}
			if !parentRemoved {
				removed = append(removed, oe.Path)
			}
		}
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].Path < changed[j].Path })
	sort.Strings(removed)
	return changed, removed
}

func TestNodeCacheCostAccountingForChunkedNodesAndConcurrency(t *testing.T) {
	ctx := context.Background()
	objs := newCountingBytesObjectStore()
	opts := Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 32,
		MinChunkEntries:    8,
		TargetChunkEntries: 16,
		MaxChunkEntries:    24,
	}
	store := NewWithOptions(objs, opts)

	edits := make([]FileEdit, 200)
	for i := 0; i < 200; i++ {
		p := fmt.Sprintf("/acme/c/f-%04d.go", i)
		edits[i] = makeCanonicalFileEdit(p, p, int64(i+1))
	}
	root, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
	if err != nil {
		t.Fatal(err)
	}

	dirEntry, err := store.GetEntry(ctx, root, "/acme/c")
	if err != nil {
		t.Fatal(err)
	}
	internalNode, ok := store.nodes.get(dirEntry.TreeID)
	if !ok || !internalNode.isInternal() {
		t.Fatalf("expected internal node to be cached in nodeCache")
	}
	if cost := internalNode.cacheCost(); cost != len(internalNode.chunks)+1 {
		t.Fatalf("internal cacheCost = %d, want %d", cost, len(internalNode.chunks)+1)
	}

	// Concurrent readers + writers under -race against the shared cached Store.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				idx := (g*13 + i) % 200
				p := fmt.Sprintf("/acme/c/f-%04d.go", idx)
				if _, err := store.GetFile(ctx, root, p); err != nil {
					t.Errorf("GetFile(%s): %v", p, err)
					return
				}
			}
			if _, err := store.ApplyDraftEdits(ctx, root, []FileEdit{
				makeCanonicalFileEdit(fmt.Sprintf("/acme/c/draft-%d.go", g), fmt.Sprintf("d-%d", g), 123),
			}); err != nil {
				t.Errorf("ApplyDraftEdits(%d): %v", g, err)
			}
		}()
	}
	wg.Wait()
}

func TestV2VerifyTamperDetectionPruneFallbackAndPrefetchHooks(t *testing.T) {
	ctx := context.Background()
	objs := newCountingBytesObjectStore()
	opts := Options{
		TreeFormat:         TreeFormatAuto,
		MaxFlatLeafEntries: 12,
		MinChunkEntries:    3,
		TargetChunkEntries: 5,
		MaxChunkEntries:    8,
	}
	store := NewWithOptions(objs, opts)

	edits := make([]FileEdit, 40)
	for i := 0; i < 40; i++ {
		p := fmt.Sprintf("/acme/d/f-%03d.go", i)
		edits[i] = makeCanonicalFileEdit(p, p, int64(i+1))
	}
	root, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Test pruneToRoots with staged=nil (exercises decodeTreeBytes fallback on v2 binary).
	buf := newBufferingObjectStore(newCountingBytesObjectStore())
	objs.mu.Lock()
	for k, v := range objs.objects {
		buf.putBytes(k, append([]byte(nil), v...))
	}
	objs.mu.Unlock()
	// Add an unreachable orphan chunk to buf.
	orphanID, orphanPayload := encodeV2LeafNodeAndID([]Entry{{Name: "orphan", Kind: "file", Mode: 0o100644, BlobID: canonicalSHA256("o"), ContentHash: canonicalSHA256("o"), Size: 1}})
	buf.putBytes(Key(orphanID), orphanPayload)
	buf.pruneToRoots([]string{root}, nil)
	if _, stillThere := buf.writes[Key(orphanID)]; stillThere {
		t.Fatal("orphan v2 chunk was not pruned when staged=nil")
	}
	if err := buf.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if report, err := NewUncached(buf.base).VerifyReachable(ctx, root); err != nil || report.FileCount != 40 {
		t.Fatalf("VerifyReachable after staged=nil prune = (%+v, %v)", report, err)
	}

	// 2. Test PrefetchLocations is called by ListDirectory / ListTree / ReadSubtree / DiffTree.
	pfStore := &prefetchRecordingObjectStore{ObjectStore: objs}
	pfTree := NewUncached(pfStore)
	if _, err := pfTree.ListDirectory(ctx, root, "/acme/d"); err != nil {
		t.Fatal(err)
	}
	if pfStore.batchCount() == 0 {
		t.Fatal("expected ListDirectory on chunked dir to invoke PrefetchLocations")
	}
	beforeSub := pfStore.batchCount()
	if _, err := pfTree.ReadSubtree(ctx, root, "/acme/d", SubtreeOptions{MaxDepth: 0, MaxEntries: 100}); err != nil {
		t.Fatal(err)
	}
	if pfStore.batchCount() <= beforeSub {
		t.Fatal("expected ReadSubtree on chunked dir to invoke PrefetchLocations")
	}

	// 3. VerifyReachable rejects tampered v2 payload.
	dirEntry, err := store.GetEntry(ctx, root, "/acme/d")
	if err != nil {
		t.Fatal(err)
	}
	tampered := newCountingBytesObjectStore()
	objs.mu.Lock()
	for k, v := range objs.objects {
		tampered.objects[k] = append([]byte(nil), v...)
	}
	objs.mu.Unlock()
	raw := tampered.objects[Key(dirEntry.TreeID)]
	raw[len(raw)-1] ^= 0xff // corrupt last byte
	if _, err := NewUncached(tampered).VerifyReachable(ctx, root); err == nil {
		t.Fatal("expected VerifyReachable to reject tampered v2 internal node")
	}
}

type prefetchRecordingObjectStore struct {
	ObjectStore
	mu      sync.Mutex
	batches [][]string
}

func (p *prefetchRecordingObjectStore) PrefetchLocations(_ context.Context, keys []string) error {
	p.mu.Lock()
	p.batches = append(p.batches, append([]string(nil), keys...))
	p.mu.Unlock()
	return nil
}

func (p *prefetchRecordingObjectStore) batchCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.batches)
}

func BenchmarkWideDirSingleEdit20K(b *testing.B) {
	ctx := context.Background()
	const numFiles = 20000
	edits := make([]FileEdit, numFiles)
	for i := 0; i < numFiles; i++ {
		p := fmt.Sprintf("/acme/wide/file-%05d.go", i)
		edits[i] = makeCanonicalFileEdit(p, p, int64(1024+i))
	}

	b.Run("v2_chunked", func(b *testing.B) {
		store := New(newCountingBytesObjectStore())
		root, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
		if err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			edit := makeCanonicalFileEdit("/acme/wide/file-10000.go", fmt.Sprintf("v-%d", i), int64(i+1))
			if _, err := store.ApplyEdits(ctx, root, []FileEdit{edit}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("v1_flat", func(b *testing.B) {
		store := NewWithOptions(newCountingBytesObjectStore(), Options{TreeFormat: TreeFormatV1})
		root, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
		if err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			edit := makeCanonicalFileEdit("/acme/wide/file-10000.go", fmt.Sprintf("v-%d", i), int64(i+1))
			if _, err := store.ApplyEdits(ctx, root, []FileEdit{edit}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

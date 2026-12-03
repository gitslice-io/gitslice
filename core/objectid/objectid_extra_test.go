package objectid

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestRawContentHashAndBlobIDDomainSeparation(t *testing.T) {
	payload := []byte("hello gitslice")
	raw := RawContentHash(payload)
	blob := BlobID(payload)

	if !strings.HasPrefix(raw, "sha256:") || len(raw) != len("sha256:")+64 {
		t.Fatalf("unexpected RawContentHash format: %q", raw)
	}
	if !strings.HasPrefix(blob, "sha256:") || len(blob) != len("sha256:")+64 {
		t.Fatalf("unexpected BlobID format: %q", blob)
	}
	if raw == blob {
		t.Fatal("BlobID must be domain-separated from RawContentHash")
	}

	// Known SHA-256 of empty bytes.
	const wantEmptySHA256 = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := RawContentHash(nil); got != wantEmptySHA256 {
		t.Fatalf("RawContentHash(nil) = %q, want %q", got, wantEmptySHA256)
	}
	if RawContentHash(nil) != RawContentHash([]byte{}) {
		t.Fatal("nil and empty slice should hash identically")
	}
}

func TestRawContentHashReader(t *testing.T) {
	data := bytes.Repeat([]byte("chunk-"), 1024)
	hash, n, err := RawContentHashReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("RawContentHashReader: %v", err)
	}
	if n != int64(len(data)) {
		t.Fatalf("bytes read = %d, want %d", n, len(data))
	}
	if want := RawContentHash(data); hash != want {
		t.Fatalf("hash = %q, want %q", hash, want)
	}

	// Propagates reader errors along with bytes read so far.
	boom := errors.New("disk read failed")
	failing := io.MultiReader(strings.NewReader("abc"), errReader{err: boom})
	_, n, err = RawContentHashReader(failing)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if n != 3 {
		t.Fatalf("partial bytes = %d, want 3", n)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestBlobHasherStreaming(t *testing.T) {
	h := NewBlobHasher()
	// Empty write should be a no-op.
	if n, err := h.Write(nil); err != nil || n != 0 {
		t.Fatalf("empty Write = (%d, %v), want (0, nil)", n, err)
	}
	chunks := [][]byte{[]byte("part1-"), []byte("part2-"), []byte("part3")}
	var full []byte
	for _, c := range chunks {
		n, err := h.Write(c)
		if err != nil || n != len(c) {
			t.Fatalf("Write(%q) = (%d, %v)", c, n, err)
		}
		full = append(full, c...)
	}
	if h.Size() != int64(len(full)) {
		t.Fatalf("Size = %d, want %d", h.Size(), len(full))
	}
	if h.RawContentHash() != RawContentHash(full) {
		t.Fatalf("RawContentHash mismatch: %q vs %q", h.RawContentHash(), RawContentHash(full))
	}
	if h.BlobID() != BlobID(full) {
		t.Fatalf("BlobID mismatch: %q vs %q", h.BlobID(), BlobID(full))
	}
}

func TestGitBlobHasherChunkedAndReaderError(t *testing.T) {
	data := []byte("streaming git blob content\n")
	h := NewGitBlobHasher(int64(len(data)))
	if h.Complete() {
		t.Fatal("should not be complete before writes")
	}
	_, _ = h.Write(data[:10])
	if h.Complete() {
		t.Fatal("should not be complete after partial write")
	}
	_, _ = h.Write(data[10:])
	if !h.Complete() {
		t.Fatal("expected Complete() == true after writing exact length")
	}
	if h.ID() != GitBlobID(data) {
		t.Fatalf("ID = %q, want %q", h.ID(), GitBlobID(data))
	}

	boom := errors.New("stream broken")
	if _, err := GitBlobIDReader(10, errReader{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("GitBlobIDReader err = %v, want %v", err, boom)
	}
}

func TestCommitIDTimezoneNormalization(t *testing.T) {
	loc := time.FixedZone("UTC+5", 5*3600)
	tUTC := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	tOffset := tUTC.In(loc)

	a := CommitID(CommitObject{
		ParentIDs:    []string{"p1"},
		RootTreeID:   EmptyTreeID(),
		Author:       "alice",
		Message:      "msg",
		CreatedAt:    tUTC,
		ChangedPaths: []string{"/a"},
	})
	b := CommitID(CommitObject{
		ParentIDs:    []string{"p1"},
		RootTreeID:   EmptyTreeID(),
		Author:       "alice",
		Message:      "msg",
		CreatedAt:    tOffset,
		ChangedPaths: []string{"/a"},
	})
	if a != b {
		t.Fatalf("same instant in different zones produced different commit IDs: %s vs %s", a, b)
	}
}

func TestRandomID(t *testing.T) {
	seen := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		id, err := RandomID("cs")
		if err != nil {
			t.Fatalf("RandomID: %v", err)
		}
		if !strings.HasPrefix(id, "cs_") {
			t.Fatalf("RandomID missing prefix: %q", id)
		}
		if len(id) != len("cs_")+32 {
			t.Fatalf("RandomID length = %d, want %d (%q)", len(id), len("cs_")+32, id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate RandomID: %q", id)
		}
		seen[id] = struct{}{}
	}
}

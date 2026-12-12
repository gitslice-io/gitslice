package cachecfg

import (
	"strings"
	"testing"
)

func TestSnapshotManifestRoundTripAndValidation(t *testing.T) {
	h1 := "sha256:" + strings.Repeat("a", 64)
	h2 := "sha256:" + strings.Repeat("b", 64)

	raw, err := EncodeSnapshotManifest(SnapshotManifest{
		Entries: []SnapshotManifestEntry{
			{Path: "bin/tool", Kind: SnapshotEntryFile, ContentHash: h2, Mode: 0o755, Size: 128},
			{Path: "a/lib.rlib", Kind: SnapshotEntryFile, ContentHash: h1, Mode: 0o644, Size: 64},
			{Path: "bin/tool-link", Kind: SnapshotEntrySymlink, LinkTarget: "tool"},
			{Path: "empty", Kind: SnapshotEntryDir},
		},
	})
	if err != nil {
		t.Fatalf("EncodeSnapshotManifest: %v", err)
	}
	if !LooksLikeSnapshotManifest(raw) {
		t.Fatalf("LooksLikeSnapshotManifest returned false for valid manifest")
	}

	decoded, err := DecodeSnapshotManifest(raw)
	if err != nil {
		t.Fatalf("DecodeSnapshotManifest: %v", err)
	}
	if decoded.Format != SnapshotManifestFormat {
		t.Fatalf("Format = %q, want %q", decoded.Format, SnapshotManifestFormat)
	}
	if len(decoded.Entries) != 4 {
		t.Fatalf("Entries len = %d, want 4", len(decoded.Entries))
	}
	// Verify deterministic sorting by path.
	if decoded.Entries[0].Path != "a/lib.rlib" || decoded.Entries[1].Path != "bin/tool" || decoded.Entries[2].Path != "bin/tool-link" || decoded.Entries[3].Path != "empty" {
		t.Fatalf("unexpected entry order: %+v", decoded.Entries)
	}
	if decoded.Entries[3].Mode != 0o755 {
		t.Fatalf("dir default mode = %o, want 0755", decoded.Entries[3].Mode)
	}
}

func TestSnapshotManifestRejectsUnsafePathsAndSymlinks(t *testing.T) {
	validHash := "sha256:" + strings.Repeat("c", 64)
	badEntries := []SnapshotManifestEntry{
		{Path: "../escape", Kind: SnapshotEntryFile, ContentHash: validHash},
		{Path: "/abs/file", Kind: SnapshotEntryFile, ContentHash: validHash},
		{Path: ".gs/state.json", Kind: SnapshotEntryFile, ContentHash: validHash},
		{Path: "sub/.git/config", Kind: SnapshotEntryFile, ContentHash: validHash},
		{Path: `a\b`, Kind: SnapshotEntryFile, ContentHash: validHash},
		{Path: "badhash", Kind: SnapshotEntryFile, ContentHash: "sha256:nothex"},
		{Path: "abs-link", Kind: SnapshotEntrySymlink, LinkTarget: "/etc/passwd"},
		{Path: "sub/escape-link", Kind: SnapshotEntrySymlink, LinkTarget: "../../outside"},
		{Path: "sub/gs-link", Kind: SnapshotEntrySymlink, LinkTarget: "../.gs/slice.json"},
		{Path: "root-link", Kind: SnapshotEntrySymlink, LinkTarget: "."},
	}
	for _, entry := range badEntries {
		if _, err := EncodeSnapshotManifest(SnapshotManifest{Entries: []SnapshotManifestEntry{entry}}); err == nil {
			t.Errorf("expected EncodeSnapshotManifest to reject %+v", entry)
		}
	}

	// Duplicate path rejection.
	if _, err := EncodeSnapshotManifest(SnapshotManifest{
		Entries: []SnapshotManifestEntry{
			{Path: "dup.o", Kind: SnapshotEntryFile, ContentHash: validHash},
			{Path: "dup.o", Kind: SnapshotEntryFile, ContentHash: validHash},
		},
	}); err == nil {
		t.Fatalf("expected duplicate path rejection")
	}

	// Valid relative symlink inside mount subtree succeeds.
	if _, err := EncodeSnapshotManifest(SnapshotManifest{
		Entries: []SnapshotManifestEntry{
			{Path: ".bin/tsc", Kind: SnapshotEntrySymlink, LinkTarget: "../typescript/bin/tsc"},
		},
	}); err != nil {
		t.Fatalf("expected safe relative symlink to pass: %v", err)
	}
}

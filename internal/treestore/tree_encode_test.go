package treestore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"gitslice.io/gitslice/internal/objectid"
)

func referenceTreeNodeAndID(entries []Entry) (string, []byte) {
	node := Node{Version: "gitslice.tree.v1", Entries: entries}
	var idEntries []objectid.TreeEntry
	if len(entries) > 0 {
		idEntries = make([]objectid.TreeEntry, 0, len(entries))
		for _, e := range entries {
			idEntries = append(idEntries, objectid.TreeEntry{
				Name:        e.Name,
				Kind:        e.Kind,
				Mode:        e.Mode,
				TreeID:      e.TreeID,
				BlobID:      e.BlobID,
				Size:        e.Size,
				ContentHash: e.ContentHash,
			})
		}
	}
	id := objectid.TreeID(idEntries)
	payload, err := json.Marshal(node)
	if err != nil {
		panic(err)
	}
	return id, payload
}

func TestEncodeTreeNodeAndIDMatchesReference(t *testing.T) {
	cases := []struct {
		name    string
		entries []Entry
	}{
		{name: "nil", entries: nil},
		{name: "empty", entries: []Entry{}},
		{
			name: "mixed_files_and_dirs",
			entries: []Entry{
				{Name: "a.go", Kind: "file", Mode: 0o100644, BlobID: "blob_1", ContentHash: "sha256:abc", Size: 42},
				{Name: "dir", Kind: "directory", TreeID: "sha256:def"},
				{Name: "empty.txt", Kind: "file", Mode: 0o100644, BlobID: "blob_0", ContentHash: "sha256:e3b0", Size: 0},
				{Name: "exec.sh", Kind: "file", Mode: 0o100755, BlobID: "blob_2", ContentHash: "sha256:123", Size: 1024},
			},
		},
		{
			name: "escaping_and_unicode",
			entries: []Entry{
				{Name: `quote"slash\html<>&`, Kind: "file", Mode: 0o100644, BlobID: "blob_q", ContentHash: "sha256:q", Size: 7},
				{Name: "ctrl\t\n\r\x00name", Kind: "file", Mode: 0o100644, BlobID: "blob_c", ContentHash: "sha256:c", Size: 9},
				{Name: "日本語_\u2028_\u2029_🚀.txt", Kind: "file", Mode: 0o100644, BlobID: "blob_u", ContentHash: "sha256:u", Size: 11},
			},
		},
	}

	large := make([]Entry, 4000)
	for i := range large {
		large[i] = Entry{
			Name:        fmt.Sprintf("file-%04d.go", i),
			Kind:        "file",
			Mode:        0o100644,
			BlobID:      fmt.Sprintf("blob_%016d", i),
			ContentHash: fmt.Sprintf("sha256:%064x", i),
			Size:        int64(4096 + i),
		}
	}
	cases = append(cases, struct {
		name    string
		entries []Entry
	}{name: "large_4000", entries: large})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sortEntries(tc.entries)
			wantID, wantPayload := referenceTreeNodeAndID(tc.entries)
			gotID, gotPayload := encodeTreeNodeAndID(tc.entries)
			if gotID != wantID {
				t.Fatalf("treeID = %s, want %s", gotID, wantID)
			}
			if !bytes.Equal(gotPayload, wantPayload) {
				t.Fatalf("payload mismatch:\ngot:  %s\nwant: %s", string(gotPayload), string(wantPayload))
			}
		})
	}
}

func BenchmarkEncodeTreeNode4000(b *testing.B) {
	entries := make([]Entry, 4000)
	for i := range entries {
		entries[i] = Entry{
			Name:        fmt.Sprintf("file-%04d.go", i),
			Kind:        "file",
			Mode:        0o100644,
			BlobID:      fmt.Sprintf("blob_%016d", i),
			ContentHash: fmt.Sprintf("sha256:%064x", i),
			Size:        int64(4096 + i),
		}
	}
	b.Run("fast", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = encodeTreeNodeAndID(entries)
		}
	})
	b.Run("reference", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = referenceTreeNodeAndID(entries)
		}
	})
}

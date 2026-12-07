package treestore

import (
	"context"
	"strings"
	"testing"
)

func TestRenameAndCopyPropagateDestinationErrors(t *testing.T) {
	ctx := context.Background()
	for _, method := range []string{"ApplyEdits", "ApplyDraftEdits", "ApplyEditChain"} {
		for _, op := range []string{"rename", "copy"} {
			t.Run(method+"/"+op, func(t *testing.T) {
				store := New(newMemoryObjectStore())
				root, err := store.ApplyEdits(ctx, EmptyRootID(), []FileEdit{
					{Op: "upsert", Path: "/source", File: &FileEntry{BlobID: "source", ContentHash: "source", Mode: 0o100644, Size: 1}},
					{Op: "upsert", Path: "/blocker", File: &FileEntry{BlobID: "blocker", ContentHash: "blocker", Mode: 0o100644, Size: 1}},
				})
				if err != nil {
					t.Fatal(err)
				}
				edits := []FileEdit{{Op: op, OldPath: "/source", Path: "/blocker/child"}}
				switch method {
				case "ApplyEdits":
					_, err = store.ApplyEdits(ctx, root, edits)
				case "ApplyDraftEdits":
					_, err = store.ApplyDraftEdits(ctx, root, edits)
				case "ApplyEditChain":
					_, err = store.ApplyEditChain(ctx, root, [][]FileEdit{edits})
				}
				if err == nil || !strings.Contains(err.Error(), "not a directory") {
					t.Fatalf("destination error = %v, want not a directory", err)
				}
				if _, err := store.GetFile(ctx, root, "/source"); err != nil {
					t.Fatalf("failed edit changed the original source: %v", err)
				}
			})
		}
	}
}

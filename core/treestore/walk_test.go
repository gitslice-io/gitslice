package treestore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// TestWalkTreeMatchesListTreeAcrossAllCursorsAndSpecialNames verifies that
// WalkTree yields the exact canonical sorted Path order as ListTree (including
// entries whose punctuation '-', '.', '!' sorts before '/' in ASCII) for every
// possible afterPath cursor and prefix.
func TestWalkTreeMatchesListTreeAcrossAllCursorsAndSpecialNames(t *testing.T) {
	ctx := context.Background()
	store := New(newMemoryObjectStore())

	paths := []string{
		"/acme/a.txt",
		"/acme/foo/a.go",
		"/acme/foo/sub/z.go",
		"/acme/foo-bar/m.go",
		"/acme/foo-bar/z.go",
		"/acme/foo-bar-baz/deep.go",
		"/acme/foo-bar!",
		"/acme/foo.txt",
		"/acme/foo0",
		"/acme/foo_bar/x.go",
		"/acme/src/b.go",
		"/acme/src/deep/c.go",
		"/acme-other/only.txt",
		"/other/d.txt",
	}
	var edits []FileEdit
	for _, p := range paths {
		edits = append(edits, treeFile(p))
	}
	root, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
	if err != nil {
		t.Fatal(err)
	}

	prefixes := []string{"/", "/acme", "/acme/foo", "/acme/foo-bar", "/acme/foo.txt", "/missing"}
	for _, prefix := range prefixes {
		wantAll, err := store.ListTree(ctx, root, prefix)
		if err != nil {
			t.Fatalf("ListTree(%q): %v", prefix, err)
		}

		// Build a comprehensive set of cursors: empty, every yielded path,
		// directory paths with trailing '/', sibling boundaries, and paths
		// strictly before/after the prefix.
		cursors := []string{
			"",
			"/",
			"/0",
			"/acme",
			"/acme/",
			"/acme-",
			"/acme-other",
			"/acme/foo",
			"/acme/foo/",
			"/acme/foo-bar",
			"/acme/foo-bar/",
			"/acme/foo-bar!",
			"/acme/foo-bar/m.go",
			"/acme/foo-bar/n.go",
			"/acme/foo.txt",
			"/acme/foo/a.go",
			"/acme/foo/sub",
			"/acme/foo/sub/z.go",
			"/acme/foo0",
			"/zzz",
		}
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
			err := store.WalkTree(ctx, root, prefix, cursor, func(e TreeEntry) (bool, error) {
				got = append(got, e)
				return true, nil
			})
			if err != nil {
				t.Fatalf("WalkTree(%q, after=%q): %v", prefix, cursor, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("WalkTree(%q, after=%q) mismatch:\n got: %v\nwant: %v", prefix, cursor, treeEntryPaths(got), treeEntryPaths(want))
			}
		}
	}
}

// TestWalkTreeSeeksInODepth verifies that paging near the end of a wide tree
// reads only O(depth) tree nodes rather than scanning earlier sibling subtrees.
func TestWalkTreeSeeksInODepth(t *testing.T) {
	ctx := context.Background()
	objects := newMemoryObjectStore()
	writer := New(objects)

	var edits []FileEdit
	for dirIdx := 0; dirIdx < 40; dirIdx++ {
		for fileIdx := 0; fileIdx < 3; fileIdx++ {
			p := fmt.Sprintf("/acme/dir_%03d/sub_%02d/file_%02d.go", dirIdx, fileIdx, fileIdx)
			edits = append(edits, treeFile(p))
		}
	}
	root, err := writer.ApplyEdits(ctx, EmptyRootID(), edits)
	if err != nil {
		t.Fatal(err)
	}

	// Use an uncached store so every node read hits objects.Get and is counted.
	uncached := NewUncached(objects)
	objects.mu.Lock()
	getsBefore := len(objects.getKeys)
	objects.mu.Unlock()

	cursor := "/acme/dir_038/sub_02/file_02.go"
	var got []string
	err = uncached.WalkTree(ctx, root, "/acme", cursor, func(e TreeEntry) (bool, error) {
		got = append(got, e.Path)
		return len(got) < 3, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	objects.mu.Lock()
	reads := len(objects.getKeys) - getsBefore
	objects.mu.Unlock()

	want := []string{
		"/acme/dir_039",
		"/acme/dir_039/sub_00",
		"/acme/dir_039/sub_00/file_00.go",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// Root + /acme + /acme/dir_038 + /acme/dir_038/sub_02 + /acme/dir_039 + /acme/dir_039/sub_00
	// = O(depth), far less than the 160+ directories in the full tree!
	if reads > 10 {
		t.Fatalf("WalkTree seek read %d nodes, want <= 10 (O(depth))", reads)
	}
}

func TestWalkTreeStopAndErrorHandling(t *testing.T) {
	ctx := context.Background()
	store := New(newMemoryObjectStore())
	root, err := store.ApplyEdits(ctx, EmptyRootID(), []FileEdit{
		treeFile("/acme/a.txt"),
		treeFile("/acme/b.txt"),
		treeFile("/acme/c.txt"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Returning cont=false stops cleanly with nil error.
	var visited []string
	err = store.WalkTree(ctx, root, "/acme", "", func(e TreeEntry) (bool, error) {
		visited = append(visited, e.Path)
		return false, nil
	})
	if err != nil {
		t.Fatalf("WalkTree early stop err = %v", err)
	}
	if !reflect.DeepEqual(visited, []string{"/acme/a.txt"}) {
		t.Fatalf("visited = %v, want [/acme/a.txt]", visited)
	}

	// Returning an error aborts immediately and returns it.
	sentinel := errors.New("stop-now")
	err = store.WalkTree(ctx, root, "/acme", "", func(e TreeEntry) (bool, error) {
		if e.Path == "/acme/b.txt" {
			return false, sentinel
		}
		return true, nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WalkTree err = %v, want sentinel", err)
	}

	// Cancelled context fails promptly.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.WalkTree(cancelCtx, root, "/acme", "", func(TreeEntry) (bool, error) { return true, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("WalkTree canceled ctx err = %v, want context.Canceled", err)
	}
}

func treeEntryPaths(entries []TreeEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Kind + ":" + e.Path
	}
	return out
}

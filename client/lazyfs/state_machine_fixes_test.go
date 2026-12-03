package lazyfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readLayerFile(f *FS, content *memContent, p string) ([]byte, error) {
	attr, err := f.Stat(p)
	if err != nil {
		return nil, err
	}
	if attr.Local {
		return os.ReadFile(attr.LocalPath)
	}
	rc, err := content.Open(context.Background(), attr.ContentHash)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func TestWriteSnapshotFailureBeforeRenameKeepsJournalUsable(t *testing.T) {
	content := newMemContent()
	base1 := newBase(t, content, "commit-1", map[string]baseFile{
		"/a.txt": {content: "v1"},
	})
	base2 := newBase(t, content, "commit-2", map[string]baseFile{
		"/a.txt": {content: "v2"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base1, content)

	// Inject a failure before os.Rename during Rebase.
	injected := errors.New("injected pre-rename failure")
	f.hook = func(point string) error {
		if point == "snapshot-before-rename" {
			return injected
		}
		return nil
	}
	_, err := f.Rebase(context.Background(), base2, func(ctx context.Context, c MergeCase) (MergeResult, error) {
		return MergeResult{Theirs: true}, nil
	})
	if !errors.Is(err, injected) {
		t.Fatalf("Rebase error = %v, want %v", err, injected)
	}
	f.hook = nil

	// Base and journal must remain intact; subsequent writes must not panic or fail.
	if got := f.Base().CommitID(); got != "commit-1" {
		t.Fatalf("Base after pre-rename failure = %q, want commit-1", got)
	}
	if f.journal == nil {
		t.Fatal("f.journal became nil after pre-rename failure")
	}
	if err := f.Mkdir("/after"); err != nil {
		t.Fatalf("Mkdir after failed snapshot: %v", err)
	}
	p, err := f.OpenWritable(context.Background(), "/a.txt", true)
	if err != nil {
		t.Fatalf("OpenWritable after failed snapshot: %v", err)
	}
	if err := os.WriteFile(p, []byte("local-edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openFS(t, dir, base1, content)
	data, err := readLayerFile(reopened, content, "/a.txt")
	if err != nil || string(data) != "local-edit" {
		t.Fatalf("reopened /a.txt = %q, %v; want local-edit", data, err)
	}
	if _, err := reopened.Stat("/after"); err != nil {
		t.Fatalf("reopened /after missing: %v", err)
	}
}

func TestWriteSnapshotFailureAfterRenameDoesNotRollBackMemory(t *testing.T) {
	content := newMemContent()
	base1 := newBase(t, content, "commit-1", map[string]baseFile{
		"/a.txt": {content: "v1"},
	})
	base2 := newBase(t, content, "commit-2", map[string]baseFile{
		"/a.txt": {content: "v2"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base1, content)

	// Create a local edit that merges into a new local file during Rebase.
	p, err := f.OpenWritable(context.Background(), "/a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("ours"), 0o600); err != nil {
		t.Fatal(err)
	}

	injected := errors.New("injected post-rename failure")
	f.hook = func(point string) error {
		if point == "snapshot-after-rename" {
			return injected
		}
		return nil
	}
	_, err = f.Rebase(context.Background(), base2, func(ctx context.Context, c MergeCase) (MergeResult, error) {
		return MergeResult{Content: []byte("merged"), Mode: ModeFile}, nil
	})
	if !errors.Is(err, injected) {
		t.Fatalf("Rebase error = %v, want %v", err, injected)
	}
	f.hook = nil

	// Disk already has commit-2; in-memory state must match disk (no split-brain)
	// and the newly written merged local file must NOT have been discarded.
	if got := f.Base().CommitID(); got != "commit-2" {
		t.Fatalf("Base after post-rename failure = %q, want commit-2", got)
	}
	data, err := readLayerFile(f, content, "/a.txt")
	if err != nil || string(data) != "merged" {
		t.Fatalf("in-memory /a.txt after post-rename failure = %q, %v; want merged", data, err)
	}
	// Further writes must succeed on the new journal.
	if err := f.Mkdir("/extra"); err != nil {
		t.Fatalf("Mkdir after post-rename failure: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if recorded, err := RecordedBase(dir); err != nil || recorded != "commit-2" {
		t.Fatalf("RecordedBase = %q, %v; want commit-2", recorded, err)
	}
	reopened := openFS(t, dir, base2, content)
	data, err = readLayerFile(reopened, content, "/a.txt")
	if err != nil || string(data) != "merged" {
		t.Fatalf("reopened /a.txt = %q, %v; want merged", data, err)
	}
	if _, err := reopened.Stat("/extra"); err != nil {
		t.Fatalf("reopened /extra missing: %v", err)
	}
}

func TestRebaseLocalDirCollidingWithRemoteFileInvokesMerge(t *testing.T) {
	t.Run("empty local dir vs remote file resolved to Theirs", func(t *testing.T) {
		content := newMemContent()
		base1 := newBase(t, content, "commit-1", map[string]baseFile{
			"/keep.txt": {content: "k"},
		})
		base2 := newBase(t, content, "commit-2", map[string]baseFile{
			"/keep.txt": {content: "k"},
			"/foo":      {content: "remote-file"},
		})
		f := openFS(t, t.TempDir(), base1, content)
		if err := f.Mkdir("/foo"); err != nil {
			t.Fatal(err)
		}

		var mergePaths []string
		res, err := f.Rebase(context.Background(), base2, func(ctx context.Context, c MergeCase) (MergeResult, error) {
			mergePaths = append(mergePaths, c.Path)
			if c.Theirs == nil || c.Theirs.Kind != KindFile {
				t.Fatalf("unexpected Theirs for %s: %+v", c.Path, c.Theirs)
			}
			return MergeResult{Theirs: true, Conflict: true}, nil
		})
		if err != nil {
			t.Fatalf("Rebase: %v", err)
		}
		if !reflect.DeepEqual(mergePaths, []string{"/foo"}) {
			t.Fatalf("mergePaths = %v, want [/foo]", mergePaths)
		}
		if !reflect.DeepEqual(res.Conflicts, []string{"/foo"}) {
			t.Fatalf("Conflicts = %v, want [/foo]", res.Conflicts)
		}
		attr, err := f.Stat("/foo")
		if err != nil || attr.Kind != KindFile {
			t.Fatalf("Stat(/foo) = %+v, %v; want remote KindFile", attr, err)
		}
		data, err := readLayerFile(f, content, "/foo")
		if err != nil || string(data) != "remote-file" {
			t.Fatalf("/foo = %q, %v; want remote-file", data, err)
		}
	})

	t.Run("local file under dir vs remote file at dir resolved to Theirs", func(t *testing.T) {
		content := newMemContent()
		base1 := newBase(t, content, "commit-1", map[string]baseFile{
			"/keep.txt": {content: "k"},
		})
		base2 := newBase(t, content, "commit-2", map[string]baseFile{
			"/keep.txt": {content: "k"},
			"/foo":      {content: "remote-file"},
		})
		f := openFS(t, t.TempDir(), base1, content)
		if err := f.Mkdir("/foo"); err != nil {
			t.Fatal(err)
		}
		created, err := f.CreateEmptyWritable(context.Background(), "/foo/bar.txt", ModeFile, false, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(created.LocalPath, []byte("child"), 0o600); err != nil {
			t.Fatal(err)
		}

		var mergePaths []string
		res, err := f.Rebase(context.Background(), base2, func(ctx context.Context, c MergeCase) (MergeResult, error) {
			mergePaths = append(mergePaths, c.Path)
			return MergeResult{Theirs: true, Conflict: true}, nil
		})
		if err != nil {
			t.Fatalf("Rebase: %v", err)
		}
		if !reflect.DeepEqual(mergePaths, []string{"/foo"}) {
			t.Fatalf("mergePaths = %v, want [/foo]", mergePaths)
		}
		if !reflect.DeepEqual(res.Conflicts, []string{"/foo"}) {
			t.Fatalf("Conflicts = %v, want [/foo]", res.Conflicts)
		}
		attr, err := f.Stat("/foo")
		if err != nil || attr.Kind != KindFile {
			t.Fatalf("Stat(/foo) = %+v, %v; want remote KindFile", attr, err)
		}
		if _, err := f.Stat("/foo/bar.txt"); err == nil {
			t.Fatal("expected /foo/bar.txt to be dropped when /foo resolved to remote file")
		}
	})

	t.Run("local file under dir vs remote symlink resolved to Keep", func(t *testing.T) {
		content := newMemContent()
		base1 := newBase(t, content, "commit-1", nil)
		base2 := newBase(t, content, "commit-2", map[string]baseFile{
			"/foo": {symlink: "target"},
		})
		f := openFS(t, t.TempDir(), base1, content)
		if err := f.Mkdir("/foo"); err != nil {
			t.Fatal(err)
		}
		created, err := f.CreateEmptyWritable(context.Background(), "/foo/bar.txt", ModeFile, false, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(created.LocalPath, []byte("child"), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := f.Rebase(context.Background(), base2, func(ctx context.Context, c MergeCase) (MergeResult, error) {
			if c.Path != "/foo" || c.Theirs == nil || c.Theirs.Kind != KindSymlink {
				t.Fatalf("unexpected merge case: %+v", c)
			}
			return MergeResult{Keep: true, Conflict: true}, nil
		})
		if err != nil {
			t.Fatalf("Rebase: %v", err)
		}
		if !reflect.DeepEqual(res.Conflicts, []string{"/foo"}) {
			t.Fatalf("Conflicts = %v, want [/foo]", res.Conflicts)
		}
		attr, err := f.Stat("/foo")
		if err != nil || attr.Kind != KindDir {
			t.Fatalf("Stat(/foo) = %+v, %v; want KindDir", attr, err)
		}
		data, err := readLayerFile(f, content, "/foo/bar.txt")
		if err != nil || string(data) != "child" {
			t.Fatalf("/foo/bar.txt = %q, %v; want child", data, err)
		}
	})
}

func TestReferencedHashesTracksActiveEntryRefs(t *testing.T) {
	content := newMemContent()
	hKeep := content.put([]byte("kept-ref"))
	hDrop := content.put([]byte("dropped-ref"))
	base := newBase(t, content, "commit-1", map[string]baseFile{
		"/a.txt": {content: "base-a"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)

	diff := map[string]*BaseEntry{
		"/keep.txt": {Path: "/keep.txt", Kind: KindFile, Mode: ModeFile, Size: 8, ContentHash: hKeep},
		"/drop.txt": {Path: "/drop.txt", Kind: KindFile, Mode: ModeFile, Size: 11, ContentHash: hDrop},
	}
	if _, err := f.Switch(base, diff, nil, nil); err != nil {
		t.Fatalf("Switch: %v", err)
	}
	hashes, err := ReferencedHashes(dir)
	if err != nil {
		t.Fatalf("ReferencedHashes: %v", err)
	}
	want := []string{hDrop, hKeep}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	if !reflect.DeepEqual(hashes, want) {
		t.Fatalf("ReferencedHashes = %v, want %v", hashes, want)
	}

	// Restoring /drop.txt removes its entryRef from the active journal state.
	if err := f.Restore("/drop.txt"); err != nil {
		t.Fatalf("Restore(/drop.txt): %v", err)
	}
	hashes, err = ReferencedHashes(dir)
	if err != nil {
		t.Fatalf("ReferencedHashes after restore: %v", err)
	}
	if !reflect.DeepEqual(hashes, []string{hKeep}) {
		t.Fatalf("ReferencedHashes after restore = %v, want [%s]", hashes, hKeep)
	}
	_ = f.Close()

	// Ensure ReferencedHashes ignores a symlink directory.
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := ReferencedHashes(linkDir); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("ReferencedHashes(symlink) = %v, want not a real directory", err)
	}
}

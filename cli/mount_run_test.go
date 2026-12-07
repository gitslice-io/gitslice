package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	mountcmd "gitslice.io/gitslice/cli/internal/cmd/mount"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestCreateMountRecordBuildsManifestInMemoryAndWritesCompactSnapshot(t *testing.T) {
	home := t.TempDir()
	mountDir := filepath.Join(t.TempDir(), "mnt")
	r := Runner{Home: home}

	// Stub writeManifest so that if createMountRecord tried to reload the
	// manifest back from disk via loadMountManifest, it would fail immediately.
	var writeCalled atomic.Int32
	prevWriteManifest := mountcmd.WriteManifest
	mountcmd.WriteManifest = func(path string, entries []lazyfs.BaseEntry) error {
		writeCalled.Add(1)
		return os.WriteFile(path, []byte("SENTINEL_NOT_JSONL_MUST_NOT_BE_RELOADED\n"), 0o600)
	}
	t.Cleanup(func() { mountcmd.WriteManifest = prevWriteManifest })

	checkout := &receivedCheckout{
		Slice: &corev1.Slice{
			Id:             "slice-lazy-1",
			Ref:            &corev1.SliceRef{Account: "acme", Slice: "app"},
			DefinitionHash: "def-1",
			Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
		},
		CommitID: "sha256:abcdef0123456789",
		Entries: []*corev1.TreeEntry{
			{Path: "/acme/app", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: 0o040000},
			{Path: "/acme/app/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 42, ContentHash: "sha256:111"},
			{Path: "/acme/app/run.sh", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100755, Size: 12, ContentHash: "sha256:222"},
		},
	}

	rec, created, err := r.createMountRecord("127.0.0.1:9999", mountDir, "conv-1", checkout)
	if err != nil {
		t.Fatalf("createMountRecord failed (may have reloaded manifest from disk): %v", err)
	}
	if !created {
		t.Fatal("expected created=true")
	}
	if writeCalled.Load() != 1 {
		t.Fatalf("writeManifest called %d times, want 1", writeCalled.Load())
	}
	if rec.Files != 2 {
		t.Fatalf("rec.Files = %d, want 2", rec.Files)
	}

	// Verify .gs/base_snapshot.json is compact (single-line) JSON, while
	// slice.json, state.json, and lazy.json remain pretty-printed.
	gsDir := r.mountGsDir(rec.ID)
	rawSnap, err := os.ReadFile(filepath.Join(gsDir, "base_snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(strings.TrimSpace(string(rawSnap)), "\n") != 0 {
		t.Fatalf("expected compact single-line base_snapshot.json, got:\n%s", string(rawSnap))
	}
	for _, prettyFile := range []string{"slice.json", "state.json", "lazy.json"} {
		raw, err := os.ReadFile(filepath.Join(gsDir, prettyFile))
		if err != nil {
			t.Fatalf("read %s: %v", prettyFile, err)
		}
		if strings.Count(strings.TrimSpace(string(raw)), "\n") == 0 {
			t.Fatalf("expected pretty-printed %s, got:\n%s", prettyFile, string(raw))
		}
	}

	// Verify base_snapshot.json unmarshals identically via readBaseSnapshot().
	wsRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"slice.json", "state.json", "base_snapshot.json"} {
		data, err := os.ReadFile(filepath.Join(gsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsRoot, ".gs", name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wsRunner := Runner{Home: home, Dir: wsRoot}
	snap, err := wsRunner.readBaseSnapshot()
	if err != nil {
		t.Fatalf("readBaseSnapshot: %v", err)
	}
	if snap.CommitID != checkout.CommitID {
		t.Fatalf("snap.CommitID = %q, want %q", snap.CommitID, checkout.CommitID)
	}
	if len(snap.Files) != 2 {
		t.Fatalf("len(snap.Files) = %d, want 2", len(snap.Files))
	}
	if f, ok := snap.Files["/acme/app/main.go"]; !ok || f.ContentHash != "sha256:111" || f.Size != 42 {
		t.Fatalf("unexpected main.go snapshot entry: %+v (ok=%v)", f, ok)
	}
	if f, ok := snap.Files["/acme/app/run.sh"]; !ok || f.ContentHash != "sha256:222" || f.Mode != 0o100755 {
		t.Fatalf("unexpected run.sh snapshot entry: %+v (ok=%v)", f, ok)
	}
}

func TestRunMountDoesNotCallIsMountedTwiceForSameDir(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(t.TempDir(), "mnt")
	r := Runner{Home: home}

	// Pre-register an existing mount record at dir so mountRecordFor returns
	// immediately without dialing a server.
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountRecord{
		ID:         id,
		Account:    "acme",
		Slice:      "app",
		MountPath:  dir,
		BaseCommit: "sha256:1234",
	}
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	prevIsMounted := mountcmd.IsMounted
	mountcmd.IsMounted = func(p string) bool {
		if p == dir {
			calls.Add(1)
		}
		return true
	}
	t.Cleanup(func() { mountcmd.IsMounted = prevIsMounted })

	// foreground=true with mounted=true returns already_mounted right after the
	// mounted check, exercising both the line-32 and line-51 checks in runMount.
	err = r.runMount(context.Background(), commandOptions{}, "acme:app", dir, "", true, false, nil, nil, "")
	if !isUserErrorCode(err, "already_mounted") {
		t.Fatalf("runMount err = %v, want already_mounted", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("isMounted(%q) called %d times, want 1", dir, got)
	}
}

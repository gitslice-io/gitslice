//go:build darwin

package nfsfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

func TestDarwinMountOptions(t *testing.T) {
	got := darwinMountOptions(12345, Options{ReadOnly: true, AttrCacheTimeout: 15 * time.Second})
	for _, want := range []string{
		"locallocks",
		"noquota",
		"noresvport",
		"vers=3",
		"tcp",
		"port=12345",
		"mountport=12345",
		"rsize=65536",
		"wsize=65536",
		"actimeo=15",
		"noowners",
		"nobrowse",
		"ro",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("darwinMountOptions missing %q in %q", want, got)
		}
	}

	noac := darwinMountOptions(23456, Options{AttrCacheTimeout: -1})
	if !strings.Contains(noac, "noac") || strings.Contains(noac, "actimeo=") {
		t.Errorf("expected noac without actimeo, got %q", noac)
	}
	if strings.Contains(noac, ",ro") {
		t.Errorf("unexpected ro in writable options: %q", noac)
	}
}

func TestDarwinLiveExternalInvalidateCoherence(t *testing.T) {
	content := newTestContent(t)
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldOutsideTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(outsideFile, oldOutsideTime, oldOutsideTime); err != nil {
		t.Fatal(err)
	}

	v1 := []byte("version-1")
	same1 := []byte("aaaaaaaaa")
	del1 := []byte("to-delete")
	base1 := []byte("clean-base")
	manifest, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/mod.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(v1)), ContentHash: content.put(v1)},
		{Path: "/same.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(same1)), ContentHash: content.put(same1)},
		{Path: "/clean.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(base1)), ContentHash: content.put(base1)},
		{Path: "/dir/del.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(del1)), ContentHash: content.put(del1)},
		{Path: "/extlink", Kind: lazyfs.KindSymlink, Mode: lazyfs.ModeSymlink, Size: int64(len(outsideFile)), Target: outsideFile},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, content, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	mntDir := t.TempDir()
	mounted, err := Mount(mntDir, layer, content, Options{
		FsName:           "gitslice:test/inval",
		UID:              uint32(os.Getuid()),
		GID:              uint32(os.Getgid()),
		AttrCacheTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Skipf("live macOS mount_nfs unavailable in this environment: %v", err)
	}
	t.Cleanup(func() { _ = mounted.Unmount() })

	// Populate kernel attribute, UBC page, symlink, negative dentry, and readdir caches.
	if got, err := os.ReadFile(filepath.Join(mntDir, "mod.txt")); err != nil || string(got) != "version-1" {
		t.Fatalf("warm mod.txt: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(mntDir, "same.txt")); err != nil || string(got) != "aaaaaaaaa" {
		t.Fatalf("warm same.txt: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(mntDir, "clean.txt")); err != nil || string(got) != "clean-base" {
		t.Fatalf("warm clean.txt: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(mntDir, "dir/del.txt")); err != nil || string(got) != "to-delete" {
		t.Fatalf("warm dir/del.txt: %q, %v", got, err)
	}
	if got, err := os.Readlink(filepath.Join(mntDir, "extlink")); err != nil || got != outsideFile {
		t.Fatalf("warm extlink: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(mntDir, "dir/added.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected ENOENT for dir/added.txt, got %v", err)
	}
	if _, err := os.ReadDir(filepath.Join(mntDir, "dir")); err != nil {
		t.Fatalf("warm readdir dir: %v", err)
	}

	// Mutate lazyfs externally behind the kernel NFS client's back.
	if err := layer.WriteFile("/mod.txt", []byte("version-2-longer"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	if err := layer.WriteFile("/same.txt", []byte("bbbbbbbbb"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	if err := layer.Unlink("/dir/del.txt"); err != nil {
		t.Fatal(err)
	}
	if err := layer.WriteFile("/dir/added.txt", []byte("brand-new"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	if err := layer.Unlink("/extlink"); err != nil {
		t.Fatal(err)
	}
	if err := layer.Symlink("mod.txt", "/extlink"); err != nil {
		t.Fatal(err)
	}

	// Invalidate with zero sleep afterwards (actimeo is still 30s).
	mounted.InvalidatePaths([]string{"/mod.txt", "/same.txt", "/dir/del.txt", "/dir/added.txt", "/extlink", "/clean.txt"})

	if got, err := os.ReadFile(filepath.Join(mntDir, "mod.txt")); err != nil || string(got) != "version-2-longer" {
		t.Fatalf("post-invalidate mod.txt = %q (%v), want %q", got, err, "version-2-longer")
	}
	if got, err := os.ReadFile(filepath.Join(mntDir, "same.txt")); err != nil || string(got) != "bbbbbbbbb" {
		t.Fatalf("post-invalidate same.txt = %q (%v), want %q", got, err, "bbbbbbbbb")
	}
	if _, err := os.Stat(filepath.Join(mntDir, "dir/del.txt")); !os.IsNotExist(err) {
		t.Fatalf("post-invalidate dir/del.txt: expected ENOENT, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(mntDir, "dir/added.txt")); err != nil || string(got) != "brand-new" {
		t.Fatalf("post-invalidate dir/added.txt = %q (%v), want %q", got, err, "brand-new")
	}
	if got, err := os.Readlink(filepath.Join(mntDir, "extlink")); err != nil || got != "mod.txt" {
		t.Fatalf("post-invalidate extlink = %q (%v), want %q", got, err, "mod.txt")
	}
	entries, err := os.ReadDir(filepath.Join(mntDir, "dir"))
	if err != nil {
		t.Fatalf("post-invalidate readdir dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "added.txt" {
		t.Fatalf("post-invalidate readdir dir = %v, want [added.txt]", entries)
	}

	// Verify AT_SYMLINK_NOFOLLOW did NOT touch outsideFile's mtime.
	info, err := os.Stat(outsideFile)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldOutsideTime) {
		t.Fatalf("outside symlink target mtime changed: got %v, want %v", info.ModTime(), oldOutsideTime)
	}

	// Verify invalidating clean.txt did NOT materialize it as a local edit.
	if err := layer.Restore("/mod.txt"); err != nil {
		t.Fatal(err)
	}
	mounted.Invalidate("/mod.txt")
	if got, err := os.ReadFile(filepath.Join(mntDir, "mod.txt")); err != nil || string(got) != "version-1" {
		t.Fatalf("post-restore mod.txt = %q (%v), want %q", got, err, "version-1")
	}
	edits, err := layer.Edits()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range edits {
		if e.Path == "/clean.txt" || e.Path == "/mod.txt" {
			t.Fatalf("unexpected local edit after invalidate/restore: %+v", e)
		}
	}
}

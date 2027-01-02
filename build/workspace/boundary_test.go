package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckPathInSliceAndEscapingSymlinks(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(parent, "outside.txt")
	if err := os.WriteFile(ext, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkg", "in.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("in.txt", filepath.Join(ws, "pkg", "safe_link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside.txt", filepath.Join(ws, "pkg", "escape_link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../missing_outside.txt", filepath.Join(ws, "pkg", "dangling_escape.txt")); err != nil {
		t.Fatal(err)
	}

	if err := CheckPathInSlice(ws, "pkg/in.txt"); err != nil {
		t.Fatalf("expected in-slice path to pass: %v", err)
	}
	if err := CheckPathInSlice(ws, "pkg/safe_link.txt"); err != nil {
		t.Fatalf("expected in-slice symlink to pass: %v", err)
	}
	if err := CheckPathInSlice(ws, "../outside.txt"); err == nil {
		t.Fatalf("expected traversal outside slice to fail")
	}
	if err := CheckPathInSlice(ws, "pkg/escape_link.txt"); err == nil {
		t.Fatalf("expected escaping symlink to fail")
	}

	escaped := FindEscapingSymlinks(ws, []string{"pkg/in.txt", "pkg/safe_link.txt", "pkg/escape_link.txt", "pkg/dangling_escape.txt"})
	if len(escaped) != 2 || escaped[0] != "pkg/dangling_escape.txt" || escaped[1] != "pkg/escape_link.txt" {
		t.Fatalf("expected both escaping symlinks detected, got %v", escaped)
	}
}

func TestComputeBaseTreeDigestDeterministic(t *testing.T) {
	f1 := map[string]BaseFile{
		"a.go": {RelPath: "a.go", ContentHash: "1111", Mode: 0o100644},
		"b.go": {RelPath: "b.go", ContentHash: "2222", Mode: 0o100755},
	}
	d1 := ComputeBaseTreeDigest(f1)
	d2 := ComputeBaseTreeDigest(f1)
	if d1 == "" || d1 != d2 {
		t.Fatalf("expected deterministic non-empty base tree digest, got %q vs %q", d1, d2)
	}
	f2 := map[string]BaseFile{
		"a.go": {RelPath: "a.go", ContentHash: "1111", Mode: 0o100644},
		"b.go": {RelPath: "b.go", ContentHash: "2222", Mode: 0o100644},
	}
	if ComputeBaseTreeDigest(f2) == d1 {
		t.Fatalf("expected mode change to alter BaseTreeDigest")
	}
}

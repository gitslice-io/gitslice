package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFindRootAndDamagedDetection(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := FindRoot(nested); !errors.Is(err, ErrNotInWorkspace) {
		t.Fatalf("FindRoot outside workspace = %v, want ErrNotInWorkspace", err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := FindRoot(nested); !errors.Is(err, ErrWorkspaceDamaged) {
		t.Fatalf("FindRoot damaged = %v, want ErrWorkspaceDamaged", err)
	}
	if err := WriteJSONFile(filepath.Join(root, ".gs", "slice.json"), Config{Account: "acme", Slice: "core"}, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := FindRoot(nested)
	if err != nil {
		t.Fatalf("FindRoot valid = %v", err)
	}
	if got != root {
		t.Fatalf("FindRoot = %q, want %q", got, root)
	}
}

func TestConfinementRejectsGsAndTraversal(t *testing.T) {
	root := t.TempDir()
	if _, _, err := WriteConfinedFile(root, ".gs/slice.json", 0o100644, strings.NewReader("{}")); !errors.Is(err, ErrReservedPath) {
		t.Fatalf("WriteConfinedFile(.gs/slice.json) = %v, want ErrReservedPath", err)
	}
	if _, _, err := WriteConfinedFile(root, "../escape.txt", 0o100644, strings.NewReader("nope")); err == nil {
		t.Fatal("WriteConfinedFile(../escape.txt) succeeded, want error")
	}
	if _, _, err := WriteConfinedFile(root, "acme/hello.txt", 0o100644, strings.NewReader("hi")); err != nil {
		t.Fatalf("WriteConfinedFile valid: %v", err)
	}
	data, err := ReadConfinedFile(root, "acme/hello.txt")
	if err != nil || string(data) != "hi" {
		t.Fatalf("ReadConfinedFile = (%q, %v), want (\"hi\", nil)", string(data), err)
	}
}

func TestStatCacheRoundTrip(t *testing.T) {
	root := t.TempDir()
	past := time.Now().Add(-time.Minute).Truncate(time.Second)
	WriteStatCache(root, map[string]StatCacheEntry{
		"acme/a.txt": {Size: 3, ModTimeNs: past.UnixNano(), Mode: 0o100644, ContentHash: "sha256:abc"},
	})
	cache := ReadStatCache(root)
	got, ok := cache.Hash("acme/a.txt", 3, past, 0o100644)
	if !ok || got != "sha256:abc" {
		t.Fatalf("Hash = (%q, %v), want (sha256:abc, true)", got, ok)
	}
	if _, ok := cache.Hash("acme/a.txt", 4, past, 0o100644); ok {
		t.Fatal("Hash matched wrong size")
	}
}

func TestDefaultLayoutAndFlatRelPath(t *testing.T) {
	layout, prefix := DefaultLayout([]string{"/acme/app"})
	if layout != LayoutFlat || prefix != "/acme/app" {
		t.Fatalf("DefaultLayout([/acme/app]) = (%q, %q), want (flat, /acme/app)", layout, prefix)
	}
	if l, p := DefaultLayout([]string{"/"}); l != LayoutNested || p != "" {
		t.Fatalf("DefaultLayout([/]) = (%q, %q), want (\"\", \"\")", l, p)
	}
	if l, p := DefaultLayout([]string{"/acme/a", "/acme/b"}); l != LayoutNested || p != "" {
		t.Fatalf("DefaultLayout(multi) = (%q, %q), want (\"\", \"\")", l, p)
	}

	legacy := Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	if IsFlat(legacy) {
		t.Fatal("legacy config without Layout should not be flat")
	}
	if rel, err := RelPath(legacy, "/acme/app/src/main.go"); err != nil || rel != "acme/app/src/main.go" {
		t.Fatalf("legacy RelPath = (%q, %v), want (acme/app/src/main.go, nil)", rel, err)
	}

	flat := Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}, Layout: LayoutFlat, RootPrefix: "/acme/app"}
	if !IsFlat(flat) {
		t.Fatal("flat config should be flat")
	}
	if rel, err := RelPath(flat, "/acme/app/src/main.go"); err != nil || rel != "src/main.go" {
		t.Fatalf("flat RelPath file = (%q, %v), want (src/main.go, nil)", rel, err)
	}
	if rel, err := RelPath(flat, "/acme/app/.gitslice/config.yaml"); err != nil || rel != ".gitslice/config.yaml" {
		t.Fatalf("flat RelPath .gitslice = (%q, %v), want (.gitslice/config.yaml, nil)", rel, err)
	}
	if rel, err := RelPath(flat, "/acme/app"); err != nil || rel != "" {
		t.Fatalf("flat RelPath root = (%q, %v), want (\"\", nil)", rel, err)
	}
	if _, err := RelPath(flat, "/acme/other/main.go"); !errors.Is(err, ErrOutsideSlice) {
		t.Fatalf("flat RelPath outside = %v, want ErrOutsideSlice", err)
	}
	if _, err := RelPath(flat, "/acme/app/.gs/slice.json"); !errors.Is(err, ErrReservedPath) {
		t.Fatalf("flat RelPath .gs = %v, want ErrReservedPath", err)
	}
}

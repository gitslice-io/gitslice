package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/build/graph"
)

type staticProvider struct {
	meta Metadata
}

func (s staticProvider) LoadMetadata(string) (Metadata, error) { return s.meta, nil }
func (s staticProvider) ReadBaseBlob(string, string, string) ([]byte, bool) {
	return nil, false
}

func TestCaptureSnapshotSymlinkIdentityModeAndDroppedBaseFile(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, ws, "p/a.txt", "same")
	writeFile(t, ws, "p/b.txt", "same")
	writeFile(t, ws, "p/p.go", "package p\n")
	writeFile(t, ws, "p/helper.go", "//go:build ignore\n\npackage p\n")
	linkPath := filepath.Join(ws, "p", "link")
	if err := os.Symlink("a.txt", linkPath); err != nil {
		t.Fatal(err)
	}

	origHelper := []byte("package p\nfunc Helper() int { return 1 }\n")
	origSum := sha256.Sum256(origHelper)
	pGoBytes := []byte("package p\n")
	pGoSum := sha256.Sum256(pGoBytes)

	g := graph.NewGraph("demo")
	_ = g.AddTarget(&graph.Target{
		Address: "//demo/p:test",
		Kind:    graph.KindTest,
		Dir:     "p",
		// p/helper.go dropped out of Inputs after adding //go:build ignore.
		Inputs: []string{"p/p.go", "p/link"},
	})

	prov := staticProvider{meta: Metadata{
		DiffVerified: true,
		BaseFiles: map[string]BaseFile{
			"p/p.go":      {RelPath: "p/p.go", ContentHash: hex.EncodeToString(pGoSum[:]), Mode: 0o100755},
			"p/helper.go": {RelPath: "p/helper.go", ContentHash: hex.EncodeToString(origSum[:]), Mode: 0o100644},
		},
	}}

	snap1, err := CaptureSnapshot(ws, g, nil, prov)
	if err != nil {
		t.Fatalf("CaptureSnapshot 1: %v", err)
	}
	if !snap1.DiffVerified {
		t.Fatal("expected DiffVerified=true")
	}

	hasChanged := func(list []string, target string) bool {
		for _, p := range list {
			if p == target {
				return true
			}
		}
		return false
	}
	// 1. Mode-only diff on p/p.go (base 0o100755 vs disk 0o644) MUST be detected.
	if !hasChanged(snap1.ChangedPaths, "p/p.go") {
		t.Fatalf("expected mode-changed p/p.go in ChangedPaths, got %v", snap1.ChangedPaths)
	}
	// 2. Modified BaseFile dropped out of neededSet (p/helper.go) MUST appear in ChangedPaths AND DeletedPaths.
	if !hasChanged(snap1.ChangedPaths, "p/helper.go") || !hasChanged(snap1.DeletedPaths, "p/helper.go") {
		t.Fatalf("expected dropped modified BaseFile p/helper.go in ChangedPaths & DeletedPaths, got changed=%v deleted=%v",
			snap1.ChangedPaths, snap1.DeletedPaths)
	}

	// 3. Retargeting symlink to identical-content b.txt MUST change FileDigest.
	_ = os.Remove(linkPath)
	if err := os.Symlink("b.txt", linkPath); err != nil {
		t.Fatal(err)
	}
	snap2, err := CaptureSnapshot(ws, g, nil, prov)
	if err != nil {
		t.Fatalf("CaptureSnapshot 2: %v", err)
	}
	if snap1.FileDigests["p/link"] == snap2.FileDigests["p/link"] {
		t.Fatalf("retargeting symlink between identical-byte files must change FileDigest: %+v", snap1.FileDigests["p/link"])
	}

	// 4. Replacing symlink with regular file having identical bytes MUST change FileDigest & Mode.
	_ = os.Remove(linkPath)
	writeFile(t, ws, "p/link", "same")
	snap3, err := CaptureSnapshot(ws, g, nil, prov)
	if err != nil {
		t.Fatalf("CaptureSnapshot 3: %v", err)
	}
	if snap2.FileDigests["p/link"] == snap3.FileDigests["p/link"] {
		t.Fatalf("replacing symlink with regular file must change FileDigest: %+v", snap3.FileDigests["p/link"])
	}

	// 5. Symlink pointing to a readable regular file stores resolved target bytes in ChangedCurrBytes (#25.9).
	if string(snap1.ChangedCurrBytes["p/link"]) != "same" {
		t.Fatalf("expected symlink ChangedCurrBytes to hold resolved target bytes %q, got %q", "same", string(snap1.ChangedCurrBytes["p/link"]))
	}

	// 6. Replacing a tracked BaseFile with a directory MUST fail closed as changed + deleted (#25.7).
	helperPath := filepath.Join(ws, "p", "helper.go")
	if err := os.Remove(helperPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(helperPath, 0o755); err != nil {
		t.Fatal(err)
	}
	snap4, err := CaptureSnapshot(ws, g, nil, prov)
	if err != nil {
		t.Fatalf("CaptureSnapshot 4: %v", err)
	}
	if !hasChanged(snap4.ChangedPaths, "p/helper.go") || !hasChanged(snap4.DeletedPaths, "p/helper.go") {
		t.Fatalf("replacing tracked BaseFile with directory must appear in ChangedPaths & DeletedPaths, got changed=%v deleted=%v",
			snap4.ChangedPaths, snap4.DeletedPaths)
	}
}

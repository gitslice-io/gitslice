package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/build/graph"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotObservedDepsSoundness(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, ws, "src/a.go", "package src\n")

	obs := VFSTraceObservation{
		ReadPaths:       []string{"src/a.go"},
		ReadDirs:        []string{"src"},
		NegativeLookups: []string{"src/override.go"},
	}

	snap1, ok := SnapshotObservedDeps(ws, obs)
	if !ok {
		t.Fatal("expected valid observed dep snapshot")
	}
	k1 := graph.ComputeActionKey(graph.ActionKeyInputs{
		Account:                 "acme",
		Target:                  "//acme/src:gen",
		ObservedReads:           snap1.Reads,
		ObservedReaddirs:        snap1.Readdirs,
		ObservedNegativeLookups: snap1.NegativeLookups,
	})

	// Adding a sibling file into watched directory `src` MUST invalidate readdir digest.
	writeFile(t, ws, "src/b.go", "package src\n")
	snap2, ok := SnapshotObservedDeps(ws, obs)
	if !ok {
		t.Fatal("expected valid observed dep snapshot after adding sibling")
	}
	k2 := graph.ComputeActionKey(graph.ActionKeyInputs{
		Account:                 "acme",
		Target:                  "//acme/src:gen",
		ObservedReads:           snap2.Reads,
		ObservedReaddirs:        snap2.Readdirs,
		ObservedNegativeLookups: snap2.NegativeLookups,
	})
	if k1 == k2 {
		t.Fatal("adding file to watched readdir must invalidate ActionKey")
	}

	// Creating a previously ENOENT negative-lookup file MUST invalidate ActionKey.
	writeFile(t, ws, "src/override.go", "package src\n")
	snap3, ok := SnapshotObservedDeps(ws, obs)
	if !ok {
		t.Fatal("expected valid snapshot after negative lookup appeared")
	}
	k3 := graph.ComputeActionKey(graph.ActionKeyInputs{
		Account:                 "acme",
		Target:                  "//acme/src:gen",
		ObservedReads:           snap3.Reads,
		ObservedReaddirs:        snap3.Readdirs,
		ObservedNegativeLookups: snap3.NegativeLookups,
	})
	if k2 == k3 {
		t.Fatal("creating previously ENOENT negative lookup file must invalidate ActionKey")
	}

	// Escaping workspace or truncated trace MUST fail closed.
	if _, ok := SnapshotObservedDeps(ws, VFSTraceObservation{ReadPaths: []string{"../etc/passwd"}}); ok {
		t.Fatal("expected traversal path to fail closed")
	}
	if _, ok := SnapshotObservedDeps(ws, VFSTraceObservation{Truncated: true}); ok {
		t.Fatal("expected truncated trace to fail closed")
	}
}

func TestSnapshotObservedDepsSymlinkConfinementAndIdentity(t *testing.T) {
	ws := t.TempDir()
	outsideDir := t.TempDir()
	writeFile(t, outsideDir, "secret.txt", "outside-secret")
	writeFile(t, ws, "a.txt", "identical-bytes")
	writeFile(t, ws, "b.txt", "identical-bytes")

	// 1. Symlink pointing outside workspace MUST fail closed.
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(ws, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if _, ok := SnapshotObservedDeps(ws, VFSTraceObservation{ReadPaths: []string{"escape.txt"}}); ok {
		t.Fatal("expected symlink escaping workspaceRoot to fail closed")
	}

	// 2. Dangling symlink pointing outside workspace MUST fail closed.
	if err := os.Symlink(filepath.Join(outsideDir, "missing.txt"), filepath.Join(ws, "dangling_escape.txt")); err != nil {
		t.Fatal(err)
	}
	if _, ok := SnapshotObservedDeps(ws, VFSTraceObservation{ReadPaths: []string{"dangling_escape.txt"}}); ok {
		t.Fatal("expected dangling symlink escaping workspaceRoot to fail closed")
	}

	// 3. In-workspace symlink retarget between identical-content targets MUST change digest.
	linkPath := filepath.Join(ws, "link.txt")
	if err := os.Symlink("a.txt", linkPath); err != nil {
		t.Fatal(err)
	}
	s1, ok := SnapshotObservedDeps(ws, VFSTraceObservation{ReadPaths: []string{"link.txt"}})
	if !ok || len(s1.Reads) != 1 {
		t.Fatalf("expected valid in-workspace symlink snapshot, got (%+v, %v)", s1, ok)
	}
	_ = os.Remove(linkPath)
	if err := os.Symlink("b.txt", linkPath); err != nil {
		t.Fatal(err)
	}
	s2, ok := SnapshotObservedDeps(ws, VFSTraceObservation{ReadPaths: []string{"link.txt"}})
	if !ok || len(s2.Reads) != 1 {
		t.Fatalf("expected valid retargeted symlink snapshot, got (%+v, %v)", s2, ok)
	}
	if s1.Reads[0].SHA256 == s2.Reads[0].SHA256 {
		t.Fatalf("retargeting symlink between identical-byte files must change digest: %+v", s1.Reads[0])
	}
	// Replacing symlink with regular file having same bytes MUST also change digest & mode.
	_ = os.Remove(linkPath)
	writeFile(t, ws, "link.txt", "identical-bytes")
	s3, ok := SnapshotObservedDeps(ws, VFSTraceObservation{ReadPaths: []string{"link.txt"}})
	if !ok || s3.Reads[0] == s2.Reads[0] {
		t.Fatalf("replacing symlink with regular file must change FileDigest: s2=%+v s3=%+v", s2.Reads[0], s3.Reads[0])
	}

	// 4. Symlink loop (ELOOP) MUST fail closed instead of masquerading as missing.
	if err := os.Symlink("loop_b", filepath.Join(ws, "loop_a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop_a", filepath.Join(ws, "loop_b")); err != nil {
		t.Fatal(err)
	}
	if _, ok := SnapshotObservedDeps(ws, VFSTraceObservation{ReadPaths: []string{"loop_a"}}); ok {
		t.Fatal("expected ELOOP symlink cycle to fail closed")
	}

	// 5. Negative lookup encoding cannot collide with literal "=PRESENT" filename.
	sNegA, ok := SnapshotObservedDeps(ws, VFSTraceObservation{NegativeLookups: []string{"foo=PRESENT"}})
	if !ok {
		t.Fatal("expected valid negative lookup snapshot")
	}
	writeFile(t, ws, "foo", "now-present")
	sNegB, ok := SnapshotObservedDeps(ws, VFSTraceObservation{NegativeLookups: []string{"foo"}})
	if !ok {
		t.Fatal("expected valid present negative lookup snapshot")
	}
	if sNegA.NegativeLookups[0] == sNegB.NegativeLookups[0] {
		t.Fatalf("negative lookup collision between absent 'foo=PRESENT' and present 'foo': %q", sNegA.NegativeLookups[0])
	}
}

func TestSnapshotObservedDeps_DirectoryExistence(t *testing.T) {
	ws := t.TempDir()
	reqDir := filepath.Join(ws, "runtime", "required")
	if err := os.MkdirAll(reqDir, 0o755); err != nil {
		t.Fatal(err)
	}
	obs := VFSTraceObservation{
		ReadPaths: []string{"runtime/required"},
	}

	s1, ok := SnapshotObservedDeps(ws, obs)
	if !ok || len(s1.Reads) != 1 || s1.Reads[0].SHA256 != "dir" {
		t.Fatalf("expected dir FileDigest for empty directory, got (%+v, %v)", s1, ok)
	}
	k1 := graph.ComputeActionKey(graph.ActionKeyInputs{
		Account:       "demo",
		Target:        "//demo/app:test",
		ObservedReads: s1.Reads,
	})

	// Removing the empty directory MUST invalidate ActionKey.
	if err := os.Remove(reqDir); err != nil {
		t.Fatal(err)
	}
	s2, ok := SnapshotObservedDeps(ws, obs)
	if !ok || len(s2.Reads) != 1 || s2.Reads[0].SHA256 != "missing" {
		t.Fatalf("expected missing FileDigest after removing empty directory, got (%+v, %v)", s2, ok)
	}
	k2 := graph.ComputeActionKey(graph.ActionKeyInputs{
		Account:       "demo",
		Target:        "//demo/app:test",
		ObservedReads: s2.Reads,
	})
	if k1 == k2 {
		t.Fatal("removing empty observed directory must invalidate ActionKey")
	}

	// Replacing it with a regular file MUST also differ from directory digest.
	writeFile(t, ws, "runtime/required", "")
	s3, ok := SnapshotObservedDeps(ws, obs)
	if !ok || len(s3.Reads) != 1 {
		t.Fatalf("expected file digest after replacing dir with file, got (%+v, %v)", s3, ok)
	}
	k3 := graph.ComputeActionKey(graph.ActionKeyInputs{
		Account:       "demo",
		Target:        "//demo/app:test",
		ObservedReads: s3.Reads,
	})
	if k1 == k3 {
		t.Fatal("replacing directory with regular file must invalidate ActionKey")
	}
}

func TestComputeWorkspaceSnapshotDigest_IncludesTargetAndEmptyDirs(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, ws, "target/flag.txt", "ok\n")
	emptyDir := filepath.Join(ws, "runtime", "required")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	d1 := ComputeWorkspaceSnapshotDigest(ws, nil, nil)
	if d1 == "" {
		t.Fatal("expected non-empty workspace snapshot digest")
	}

	// Editing target/flag.txt MUST change the whole-workspace snapshot digest.
	writeFile(t, ws, "target/flag.txt", "changed\n")
	d2 := ComputeWorkspaceSnapshotDigest(ws, nil, nil)
	if d2 == "" || d2 == d1 {
		t.Fatalf("expected editing target/flag.txt to change workspace snapshot digest: d1=%s d2=%s", d1, d2)
	}

	// Removing empty directory runtime/required MUST change the snapshot digest.
	if err := os.Remove(emptyDir); err != nil {
		t.Fatal(err)
	}
	d3 := ComputeWorkspaceSnapshotDigest(ws, nil, nil)
	if d3 == "" || d3 == d2 {
		t.Fatalf("expected removing empty directory to change workspace snapshot digest: d2=%s d3=%s", d2, d3)
	}
}

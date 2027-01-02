package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestGitProviderRenameRetainsSourceAndCopyKeepsSourceIntact(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "gone.go"), []byte("package a\nfunc Gone() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "orig.go"), []byte("package a\nfunc Orig() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-q", "-m", "init")

	// Rename a/gone.go -> a/gone.txt and copy a/orig.go -> a/copy.go.
	runGit(t, dir, "mv", "a/gone.go", "a/gone.txt")
	if err := os.WriteFile(filepath.Join(dir, "a", "copy.go"), []byte("package a\nfunc Orig() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "a/copy.go")

	meta, err := (GitProvider{}).LoadMetadata(dir)
	if err != nil {
		t.Fatalf("LoadMetadata: %v", err)
	}
	if !meta.ChangedHint["a/gone.go"] {
		t.Fatalf("expected rename source a/gone.go in ChangedHint, got %+v", meta.ChangedHint)
	}
	if !meta.ChangedHint["a/gone.txt"] {
		t.Fatalf("expected rename dest a/gone.txt in ChangedHint, got %+v", meta.ChangedHint)
	}
	if !meta.ChangedHint["a/copy.go"] {
		t.Fatalf("expected copy dest a/copy.go in ChangedHint, got %+v", meta.ChangedHint)
	}
	if meta.ChangedHint["a/orig.go"] {
		t.Fatalf("copy must keep untouched source a/orig.go out of ChangedHint, got %+v", meta.ChangedHint)
	}
	if !meta.DiffVerified || meta.BaseCommit == "" {
		t.Fatalf("expected DiffVerified=true and non-empty BaseCommit on healthy git repo, got %+v", meta)
	}
}

func TestGitProviderSubdirAndCorruptIndexFailClosed(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-q")
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "x.go"), []byte("package sub\nfunc X() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-q", "-m", "init")

	// Modify file under sub/ and query GitProvider using sub as workspaceRoot.
	if err := os.WriteFile(filepath.Join(sub, "x.go"), []byte("package sub\nfunc X() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, err := (GitProvider{}).LoadMetadata(sub)
	if err != nil {
		t.Fatalf("LoadMetadata(sub): %v", err)
	}
	if !meta.DiffVerified || !meta.ChangedHint["x.go"] {
		t.Fatalf("expected DiffVerified=true and x.go in ChangedHint from subdir, got %+v", meta)
	}
	base, ok := (GitProvider{}).ReadBaseBlob(sub, "x.go", "")
	if !ok || string(base) != "package sub\nfunc X() int { return 1 }\n" {
		t.Fatalf("ReadBaseBlob from subdir failed: ok=%v base=%q", ok, string(base))
	}

	// Corrupt .git/index -> GitProvider MUST fail closed with DiffVerified=false.
	if err := os.WriteFile(filepath.Join(root, ".git", "index"), []byte("corrupt-index-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	badMeta, badErr := (GitProvider{}).LoadMetadata(root)
	if badErr == nil || badMeta.DiffVerified {
		t.Fatalf("corrupt .git/index must fail closed (err!=nil, DiffVerified=false), got meta=%+v err=%v", badMeta, badErr)
	}
}

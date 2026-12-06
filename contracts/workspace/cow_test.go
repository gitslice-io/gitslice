package workspace

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestConfinedWriterCloneFromFileIsolationAndModes(t *testing.T) {
	base := t.TempDir()
	cacheDir := filepath.Join(base, "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("hello copy-on-write world\n"), 2048) // ~52 KiB
	srcPath := filepath.Join(cacheDir, "blob-1")
	if err := os.WriteFile(srcPath, payload, 0o400); err != nil {
		t.Fatal(err)
	}

	ws1 := filepath.Join(base, "ws1")
	ws2 := filepath.Join(base, "ws2")
	w1, err := NewConfinedWriter(ws1)
	if err != nil {
		t.Fatal(err)
	}
	defer w1.Close()
	w2, err := NewConfinedWriter(ws2)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()

	// Clone regular and executable files from the 0400 read-only cache blob.
	p1, info1, _, err := w1.CloneFromFile("pkg/app/main.go", 0o100644, srcPath)
	if err != nil {
		t.Fatalf("ws1 CloneFromFile regular: %v", err)
	}
	if info1 == nil || info1.Size() != int64(len(payload)) {
		t.Fatalf("ws1 regular info = %v, want size %d", info1, len(payload))
	}
	if got := info1.Mode().Perm(); got != 0o644 {
		t.Fatalf("ws1 regular perm = %o, want 0644", got)
	}

	pExec, infoExec, _, err := w1.CloneFromFile("bin/run.sh", 0o100755, srcPath)
	if err != nil {
		t.Fatalf("ws1 CloneFromFile exec: %v", err)
	}
	if got := infoExec.Mode().Perm(); got != 0o755 {
		t.Fatalf("ws1 exec perm = %o, want 0755", got)
	}
	if _, err := os.Stat(pExec); err != nil {
		t.Fatal(err)
	}

	p2, _, _, err := w2.CloneFromFile("pkg/app/main.go", 0o100644, srcPath)
	if err != nil {
		t.Fatalf("ws2 CloneFromFile regular: %v", err)
	}

	// Verify distinct inodes (never hardlinks) and copy-on-write isolation.
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	ws1Info, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(srcInfo, ws1Info) {
		t.Fatal("cloned workspace file shares inode with cache source (hardlink instead of CoW/copy)")
	}

	// Mutating ws1 must NOT alter the cache source or ws2.
	mutated := []byte("mutated in ws1\n")
	if err := os.WriteFile(p1, mutated, 0o644); err != nil {
		t.Fatal(err)
	}
	gotCache, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotCache, payload) {
		t.Fatal("cache source was mutated after writing to cloned workspace file")
	}
	gotWS2, err := os.ReadFile(p2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotWS2, payload) {
		t.Fatal("ws2 file was mutated after writing to ws1 file")
	}

	// Overwriting an existing file in ws1 must restore the original payload cleanly.
	if _, _, _, err := w1.CloneFromFile("pkg/app/main.go", 0o100644, srcPath); err != nil {
		t.Fatalf("overwrite CloneFromFile: %v", err)
	}
	gotWS1, err := os.ReadFile(p1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotWS1, payload) {
		t.Fatal("ws1 file did not match source after overwrite clone")
	}
}

func TestConfinedWriterCloneConfinementAndSymlinks(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o400); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "leaf-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, filepath.Join(ws, "dir-link")); err != nil {
		t.Fatal(err)
	}

	w, err := NewConfinedWriter(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Rejects .gs and traversal.
	if _, _, _, err := w.CloneFromFile(".gs/slice.json", 0o100644, src); err == nil {
		t.Fatal("expected error cloning into .gs")
	}
	if _, _, _, err := w.CloneFromFile("../escape.txt", 0o100644, src); err == nil {
		t.Fatal("expected error cloning outside workspace")
	}
	// Rejects overwriting a directory.
	if _, _, _, err := w.CloneFromFile("dir", 0o100644, src); err == nil {
		t.Fatal("expected error overwriting directory")
	}
	// Rejects ancestor symlink.
	if _, _, _, err := w.CloneFromFile("dir-link/pwned.txt", 0o100644, src); err == nil {
		t.Fatal("expected error traversing ancestor symlink")
	}
	// Replaces leaf symlink without mutating outside target.
	if _, _, _, err := w.CloneFromFile("leaf-link", 0o100644, src); err != nil {
		t.Fatalf("CloneFromFile over leaf symlink: %v", err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "secret" {
		t.Fatalf("outside file mutated through leaf symlink: %q", got)
	}

	// Symlink mode creates a validated relative symlink rather than cloning bytes.
	linkSrc := filepath.Join(base, "link-src")
	if err := os.WriteFile(linkSrc, []byte("leaf-link"), 0o400); err != nil {
		t.Fatal(err)
	}
	linkDst, _, cloned, err := w.CloneFromFile("rel-sym", 0o120000, linkSrc)
	if err != nil {
		t.Fatalf("CloneFromFile symlink mode: %v", err)
	}
	if cloned {
		t.Fatal("symlink should not report CoW clone")
	}
	if target, err := os.Readlink(linkDst); err != nil || target != "leaf-link" {
		t.Fatalf("Readlink = %q (err=%v), want leaf-link", target, err)
	}
}

func TestConfinedWriterDisableCowAndConcurrency(t *testing.T) {
	t.Setenv("GS_DISABLE_COW", "1")
	base := t.TempDir()
	src := filepath.Join(base, "src.txt")
	if err := os.WriteFile(src, []byte("concurrent payload"), 0o400); err != nil {
		t.Fatal(err)
	}

	ws := filepath.Join(base, "ws")
	w, err := NewConfinedWriter(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 64; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel := fmt.Sprintf("dir_%d/sub/file_%d.txt", i%8, i)
			_, _, cloned, err := w.CloneFromFile(rel, 0o100644, src)
			if err != nil {
				errs <- err
				return
			}
			if cloned {
				errs <- fmt.Errorf("expected cloned=false when GS_DISABLE_COW=1")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestConfinedWriterConcurrentCaseCollisionClone(t *testing.T) {
	base := t.TempDir()
	srcUpper := filepath.Join(base, "src-upper")
	srcLower := filepath.Join(base, "src-lower")
	if err := os.WriteFile(srcUpper, bytes.Repeat([]byte("UPPER\n"), 512), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcLower, bytes.Repeat([]byte("lower\n"), 512), 0o400); err != nil {
		t.Fatal(err)
	}

	ws := filepath.Join(base, "ws")
	w, err := NewConfinedWriter(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Simulate Linux-kernel style case-colliding paths (e.g. ipt_TTL.h vs ipt_ttl.h)
	// cloned concurrently from 0400 read-only cache objects. On case-insensitive APFS,
	// clonefile(2) returns EEXIST for the racing peer while the winner's clone may
	// still be 0400 before chmod; the retry must stay atomic and never fail EACCES.
	for round := 0; round < 32; round++ {
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		start := make(chan struct{})
		for _, tc := range []struct {
			rel string
			src string
		}{
			{fmt.Sprintf("netfilter/r%02d/ipt_TTL.h", round), srcUpper},
			{fmt.Sprintf("netfilter/r%02d/ipt_ttl.h", round), srcLower},
		} {
			tc := tc
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, _, _, err := w.CloneFromFile(tc.rel, 0o100644, tc.src); err != nil {
					errs <- err
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d concurrent case-collision clone failed: %v", round, err)
		}
	}
}

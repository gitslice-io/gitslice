//go:build linux || darwin

package mountd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/clientcache"
	"gitslice.io/gitslice/internal/lazyfs"
)

func TestAttachedWorkspaceRestoreRefusesReadOnly(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("base"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: obj.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	// Seed a local edit before treating the workspace as read-only.
	localFile, err := layer.OpenWritable(context.Background(), "/a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localFile, []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}

	w := &AttachedWorkspace{
		rec:              Record{ID: "0123456789abcdef", ReadOnly: true, BaseCommit: "commit-1"},
		layer:            layer,
		cachedBaseDigest: ManifestDigest(manifest),
	}
	reply := w.Handle(ControlRequest{Op: "restore", Paths: []string{"/"}})
	if !strings.Contains(reply.Error, "read-only") {
		t.Fatalf("restore on read-only workspace reply = %+v, want read-only error", reply)
	}
	edits, err := layer.Edits()
	if err != nil || len(edits) != 1 {
		t.Fatalf("edits after refused restore = %+v, err=%v; want 1 preserved edit", edits, err)
	}
}

func TestAttachedWorkspaceEditsAndSwitchConsistentUnderConcurrency(t *testing.T) {
	mountsRoot := t.TempDir()
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef"
	obj1, err := cache.PutBytes([]byte("v1"))
	if err != nil {
		t.Fatal(err)
	}
	obj2, err := cache.PutBytes([]byte("v2-longer"))
	if err != nil {
		t.Fatal(err)
	}
	entries1 := []lazyfs.BaseEntry{{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 2, ContentHash: obj1.ContentHash}}
	entries2 := []lazyfs.BaseEntry{{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 9, ContentHash: obj2.ContentHash}}
	m1, err := lazyfs.NewManifest("commit-1", entries1)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := lazyfs.NewManifest("commit-2", entries2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(StateDir(mountsRoot, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(ManifestPath(mountsRoot, id, "commit-1"), entries1); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(ManifestPath(mountsRoot, id, "commit-2"), entries2); err != nil {
		t.Fatal(err)
	}
	rec := Record{ID: id, Account: "acme", Slice: "app", BaseCommit: "commit-1", Files: 1}
	if err := WriteRecord(mountsRoot, rec); err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(filepath.Join(StateDir(mountsRoot, id), "local"), m1, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	digests := map[string]string{
		"commit-1": ManifestDigest(m1),
		"commit-2": ManifestDigest(m2),
	}
	w := &AttachedWorkspace{
		env:              Env{MountsRoot: mountsRoot},
		ctx:              context.Background(),
		rec:              rec,
		cache:            cache,
		layer:            layer,
		cachedBaseDigest: digests["commit-1"],
		logf:             func(string, ...any) {},
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					rep := w.Handle(ControlRequest{Op: "edits"})
					if rep.Error != "" {
						errCh <- fmt.Errorf("edits error: %s", rep.Error)
						return
					}
					if want := digests[rep.BaseCommit]; rep.BaseFilesDigest != want {
						errCh <- fmt.Errorf("mismatched base/digest: commit=%s digest=%s want=%s", rep.BaseCommit, rep.BaseFilesDigest, want)
						return
					}
				}
			}
		}()
	}

	for i := 0; i < 30; i++ {
		target := "commit-2"
		if i%2 == 1 {
			target = "commit-1"
		}
		// Keep manifest file present since RemoveStaleManifests keeps current + previous.
		rep := w.Handle(ControlRequest{Op: "switch", Commit: target})
		if rep.Error != "" {
			close(stop)
			wg.Wait()
			t.Fatalf("switch to %s failed: %s", target, rep.Error)
		}
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestWriteRecordAndManifestConcurrentUniqueTempFiles(t *testing.T) {
	mountsRoot := t.TempDir()
	id := "fedcba9876543210"
	manifestPath := ManifestPath(mountsRoot, id, "commit-1")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o700); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			err := WriteRecord(mountsRoot, Record{
				ID:         id,
				Account:    "acme",
				Slice:      "app",
				MountPath:  fmt.Sprintf("/tmp/m-%d", i),
				BaseCommit: fmt.Sprintf("commit-%d", i),
			})
			if err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			err := WriteManifest(manifestPath, []lazyfs.BaseEntry{
				{Path: fmt.Sprintf("/f-%d.txt", i), Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(i), ContentHash: "sha256:abc"},
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}
	if _, err := ReadRecord(mountsRoot, id); err != nil {
		t.Fatalf("ReadRecord after concurrent writes: %v", err)
	}
	if _, err := ReadManifest(manifestPath, "commit-1"); err != nil {
		t.Fatalf("ReadManifest after concurrent writes: %v", err)
	}
	entries, err := os.ReadDir(StateDir(mountsRoot, id))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file %q in state dir", e.Name())
		}
	}
}

func TestSupervisorShutdownAbortsAndWaitsForInflightAttach(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	id := "0123456789abcdef"
	if err := WriteRecord(mountsRoot, Record{ID: id, Account: "acme", Slice: "app", MountPath: filepath.Join(t.TempDir(), "mnt")}); err != nil {
		t.Fatal(err)
	}

	sup := NewSupervisor(context.Background(), Env{MountsRoot: mountsRoot, RuntimeDir: runDir}, io.Discard)
	inAttach := make(chan struct{})
	releaseAttach := make(chan struct{})
	var unmounted atomic.Bool
	var waited atomic.Bool

	sup.attachFunc = func(ctx context.Context, rec Record, debug bool, logf func(format string, args ...any)) (*AttachedWorkspace, error) {
		close(inAttach)
		<-releaseAttach
		return &AttachedWorkspace{
			rec: rec,
			onUnmount: func() {
				unmounted.Store(true)
			},
			onWait: func() {
				waited.Store(true)
			},
		}, nil
	}

	attachReplyCh := make(chan SupervisorReply, 1)
	go func() {
		attachReplyCh <- sup.Attach(id)
	}()

	<-inAttach
	unmountDone := make(chan struct{})
	go func() {
		sup.unmountAll()
		close(unmountDone)
	}()

	// unmountAll must wait while Attach is still in flight.
	select {
	case <-unmountDone:
		t.Fatal("unmountAll returned while Attach was still in flight")
	case <-time.After(30 * time.Millisecond):
	}

	// New Attach attempts during shutdown must be rejected immediately.
	otherID := "fedcba9876543210"
	if rep := sup.Attach(otherID); rep.ErrorCode != "supervisor_shutting_down" {
		t.Fatalf("Attach during shutdown = %+v, want supervisor_shutting_down", rep)
	}

	close(releaseAttach)
	select {
	case rep := <-attachReplyCh:
		if rep.ErrorCode != "supervisor_shutting_down" {
			t.Fatalf("in-flight Attach reply = %+v, want supervisor_shutting_down", rep)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Attach did not return")
	}
	select {
	case <-unmountDone:
	case <-time.After(2 * time.Second):
		t.Fatal("unmountAll did not finish after in-flight Attach completed")
	}
	if !unmounted.Load() || !waited.Load() {
		t.Fatalf("aborted in-flight mount must be unmounted and waited: unmounted=%v waited=%v", unmounted.Load(), waited.Load())
	}
	sup.mu.Lock()
	leftover := len(sup.workspaces) + len(sup.attaching)
	sup.mu.Unlock()
	if leftover != 0 {
		t.Fatalf("expected no workspaces or attaching entries left, got %d", leftover)
	}
}

//go:build linux || darwin

package mountd

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
)

func TestRedirectPathAndTargetValidationSecurity(t *testing.T) {
	mountPath := filepath.Join(t.TempDir(), "mnt")
	rec := Record{ID: "0123456789abcdef", MountPath: mountPath}

	badPaths := []string{
		"",
		"   ",
		"/",
		"///",
		".",
		"..",
		"../outside",
		"a/../b",
		"a/./b",
		"/acme/build",
		"/etc/passwd",
		".gs",
		".gs/state.json",
		"acme/.gs/foo",
		"a//b",
		`a\b`,
		"a\x00b",
	}
	for _, bad := range badPaths {
		if _, err := NormalizeRedirectPath(bad); err == nil {
			t.Fatalf("NormalizeRedirectPath(%q) succeeded, want error", bad)
		}
		if _, err := ValidateRedirect(rec, Redirect{Path: bad, Type: RedirectTypeAuto}); err == nil {
			t.Fatalf("ValidateRedirect(%q) succeeded, want error", bad)
		}
	}

	// Trailing slash on valid relative path normalizes cleanly.
	got, err := NormalizeRedirectPath("acme/app/build/")
	if err != nil || got != "acme/app/build" {
		t.Fatalf("NormalizeRedirectPath(acme/app/build/) = (%q, %v)", got, err)
	}

	// Invalid types rejected.
	if _, err := ValidateRedirect(rec, Redirect{Path: "build", Type: "fuse"}); !errors.Is(err, ErrInvalidRedirectType) {
		t.Fatalf("invalid type err = %v, want ErrInvalidRedirectType", err)
	}

	// Dangerous targets rejected: relative, root, inside mount, or enclosing mount.
	for _, badTarget := range []string{
		"relative/dir",
		"/",
		mountPath,
		filepath.Join(mountPath, "sub"),
		filepath.Dir(mountPath),
	} {
		if _, err := ValidateRedirect(rec, Redirect{Path: "build", Type: RedirectTypeSymlink, Target: badTarget}); !errors.Is(err, ErrInvalidRedirectTarget) {
			t.Fatalf("ValidateRedirect(target=%q) err = %v, want ErrInvalidRedirectTarget", badTarget, err)
		}
	}

	// Overlapping redirects rejected; exact path update allowed.
	existing := []Redirect{{Path: "acme/app/build", Type: RedirectTypeAuto}}
	if err := CheckRedirectOverlap(existing, "acme/app/build"); err != nil {
		t.Fatalf("updating exact redirect failed: %v", err)
	}
	for _, overlap := range []string{"acme/app/build/sub", "acme/app", "acme"} {
		if err := CheckRedirectOverlap(existing, overlap); !errors.Is(err, ErrInvalidRedirectPath) {
			t.Fatalf("CheckRedirectOverlap(%q) = %v, want ErrInvalidRedirectPath", overlap, err)
		}
	}

	// IsRedirectedPath matches exact and descendant paths only.
	if !IsRedirectedPath(existing, "/acme/app/build") || !IsRedirectedPath(existing, "/acme/app/build/out.o") {
		t.Fatal("IsRedirectedPath missed redirected path or descendant")
	}
	if IsRedirectedPath(existing, "/acme/app/builder") || IsRedirectedPath(existing, "/acme/app/main.go") {
		t.Fatal("IsRedirectedPath falsely matched sibling path")
	}
}

func TestRedirectSymlinkLifecycleAndConflicts(t *testing.T) {
	mountsRoot := t.TempDir()
	mountPath := filepath.Join(t.TempDir(), "mnt")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("package main\n"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{
		{Path: "/acme/app/main.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 13, ContentHash: obj.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef"
	rec := Record{ID: id, Account: "acme", Slice: "app", MountPath: mountPath, BaseCommit: "commit-1"}
	if err := WriteRecord(mountsRoot, rec); err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(filepath.Join(StateDir(mountsRoot, id), "local"), m, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	var invalidated []string
	w := &AttachedWorkspace{
		env:   Env{MountsRoot: mountsRoot},
		rec:   rec,
		layer: layer,
		onInvalidatePaths: func(paths []string) {
			invalidated = append(invalidated, paths...)
		},
	}

	// Add symlink redirect for acme/app/build.
	rep := w.Handle(ControlRequest{
		Op:       "redirect_apply",
		Redirect: &Redirect{Path: "acme/app/build", Type: RedirectTypeSymlink},
	})
	if rep.Error != "" {
		t.Fatalf("redirect_apply failed: %s", rep.Error)
	}
	if len(rep.Redirects) != 1 || rep.Redirects[0].State != RedirectStateOK || rep.Redirects[0].EffectiveType != RedirectTypeSymlink {
		t.Fatalf("unexpected redirect_apply reply: %+v", rep.Redirects)
	}
	wantTarget := DefaultRedirectTarget(mountsRoot, id, "acme/app/build")
	if rep.Redirects[0].Target != wantTarget {
		t.Fatalf("target = %q, want %q", rep.Redirects[0].Target, wantTarget)
	}
	info, err := os.Lstat(wantTarget)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("backing target dir info = (%v, %v), want real 0700 dir", info, err)
	}
	linkTarget, err := layer.Readlink("/acme/app/build")
	if err != nil || linkTarget != wantTarget {
		t.Fatalf("layer symlink = (%q, %v), want %q", linkTarget, err, wantTarget)
	}
	if len(invalidated) == 0 {
		t.Fatal("expected kernel invalidation on redirect apply")
	}

	// Record was persisted with the redirect.
	persisted, err := ReadRecord(mountsRoot, id)
	if err != nil || len(persisted.Redirects) != 1 || persisted.Redirects[0].Path != "acme/app/build" {
		t.Fatalf("persisted record redirects = %+v, err=%v", persisted.Redirects, err)
	}

	// Refuses to overwrite existing file without persisting broken redirect.
	conflictRep := w.Handle(ControlRequest{
		Op:       "redirect_apply",
		Redirect: &Redirect{Path: "acme/app/main.go", Type: RedirectTypeSymlink},
	})
	if conflictRep.Error == "" || !strings.Contains(conflictRep.Error, "already exists") {
		t.Fatalf("expected conflict error on existing file, got %+v", conflictRep)
	}
	persisted, _ = ReadRecord(mountsRoot, id)
	if len(persisted.Redirects) != 1 {
		t.Fatalf("failed redirect must not be persisted: %+v", persisted.Redirects)
	}

	// Delete symlink in layer, then run fixup (Redirect == nil) to repair it.
	if err := layer.Remove("/acme/app/build"); err != nil {
		t.Fatal(err)
	}
	listBefore := w.Handle(ControlRequest{Op: "redirect_list"})
	if len(listBefore.Redirects) != 1 || listBefore.Redirects[0].State != RedirectStateMissing {
		t.Fatalf("expected missing state before fixup, got %+v", listBefore.Redirects)
	}
	fixupRep := w.Handle(ControlRequest{Op: "redirect_apply"})
	if fixupRep.Error != "" || len(fixupRep.Redirects) != 1 || fixupRep.Redirects[0].State != RedirectStateOK {
		t.Fatalf("fixup reply = %+v", fixupRep)
	}
	if linkTarget, err := layer.Readlink("/acme/app/build"); err != nil || linkTarget != wantTarget {
		t.Fatalf("after fixup symlink = (%q, %v), want %q", linkTarget, err, wantTarget)
	}

	// Remove redirect removes symlink and record entry.
	rmRep := w.Handle(ControlRequest{
		Op:       "redirect_remove",
		Redirect: &Redirect{Path: "acme/app/build"},
	})
	if rmRep.Error != "" || len(rmRep.Redirects) != 0 {
		t.Fatalf("redirect_remove reply = %+v", rmRep)
	}
	if _, err := layer.Stat("/acme/app/build"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected /acme/app/build removed from layer, stat err=%v", err)
	}
	persisted, _ = ReadRecord(mountsRoot, id)
	if len(persisted.Redirects) != 0 {
		t.Fatalf("expected 0 persisted redirects after remove, got %+v", persisted.Redirects)
	}
}

func TestRedirectBindFallbackAndReverseDepthUnmountTeardown(t *testing.T) {
	mountsRoot := t.TempDir()
	mountPath := filepath.Join(t.TempDir(), "mnt")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := lazyfs.NewManifest("commit-bind", nil)
	if err != nil {
		t.Fatal(err)
	}
	id := "fedcba9876543210"
	rec := Record{ID: id, Account: "acme", Slice: "app", MountPath: mountPath, BaseCommit: "commit-bind"}
	layer, err := lazyfs.Open(filepath.Join(StateDir(mountsRoot, id), "local"), m, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	// 1. Auto fallback: simulated Linux where bind returns EPERM falls back to symlink.
	mgrFallback := NewRedirectManager(mountsRoot, rec, layer)
	mgrFallback.bindSupported = true
	mgrFallback.bindMountFn = func(source, target string) error { return os.ErrPermission }
	mgrFallback.isBindMountedFn = func(string) bool { return false }

	st := mgrFallback.Apply(Redirect{Path: "out", Type: RedirectTypeAuto}, nil)
	if st.State != RedirectStateOK || st.EffectiveType != RedirectTypeSymlink {
		t.Fatalf("auto fallback on EPERM = %+v, want ok/symlink", st)
	}
	// Strict bind mode fails cleanly on EPERM without leaving orphan dir behind.
	stStrict := mgrFallback.Apply(Redirect{Path: "strict-out", Type: RedirectTypeBind}, nil)
	if stStrict.State != RedirectStateError {
		t.Fatalf("strict bind on EPERM = %+v, want error", stStrict)
	}
	if _, err := layer.Stat("/strict-out"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed strict bind left orphan dir: stat err=%v", err)
	}

	// 2. Bind happy path + reverse-depth teardown before Unmount.
	var mu sync.Mutex
	mountedBinds := map[string]bool{}
	var order []string

	mgrBind := NewRedirectManager(mountsRoot, rec, layer)
	mgrBind.bindSupported = true
	mgrBind.bindMountFn = func(source, target string) error {
		mu.Lock()
		mountedBinds[target] = true
		mu.Unlock()
		return nil
	}
	mgrBind.bindUnmountFn = func(target string) error {
		mu.Lock()
		delete(mountedBinds, target)
		order = append(order, "bind_unmount:"+target)
		mu.Unlock()
		return nil
	}
	mgrBind.isBindMountedFn = func(target string) bool {
		mu.Lock()
		defer mu.Unlock()
		return mountedBinds[target]
	}

	for _, rel := range []string{"cache", "a/b/target"} {
		st := mgrBind.Apply(Redirect{Path: rel, Type: RedirectTypeBind}, nil)
		if st.State != RedirectStateOK || st.EffectiveType != RedirectTypeBind {
			t.Fatalf("bind apply %q = %+v, want ok/bind", rel, st)
		}
	}

	w := &AttachedWorkspace{
		env:       Env{MountsRoot: mountsRoot},
		rec:       rec,
		layer:     layer,
		redirects: mgrBind,
		onUnmount: func() {
			mu.Lock()
			order = append(order, "fuse_unmount")
			mu.Unlock()
		},
	}
	w.Unmount()

	wantOrder := []string{
		"bind_unmount:" + filepath.Join(mountPath, "a", "b", "target"),
		"bind_unmount:" + filepath.Join(mountPath, "cache"),
		"fuse_unmount",
	}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("unmount teardown order = %v, want %v", order, wantOrder)
	}
}

func TestAttachedWorkspaceRestoreReleasesMoveMuBeforeInvalidate(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("base"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := lazyfs.NewManifest("commit-restore", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: obj.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), m, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	localFile, err := layer.OpenWritable(context.Background(), "/a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localFile, []byte("modified"), 0o600); err != nil {
		t.Fatal(err)
	}

	var called bool
	var w *AttachedWorkspace
	w = &AttachedWorkspace{
		rec:   Record{ID: "0123456789abcdef", BaseCommit: "commit-restore"},
		layer: layer,
		onInvalidatePaths: func(paths []string) {
			called = true
			if !w.moveMu.TryLock() {
				t.Error("w.moveMu was still locked while calling InvalidatePaths during restore (deadlock risk)")
				return
			}
			w.moveMu.Unlock()
			if !reflect.DeepEqual(paths, []string{"/a.txt"}) {
				t.Errorf("invalidated paths = %v, want [/a.txt]", paths)
			}
		},
	}

	rep := w.Handle(ControlRequest{Op: "restore", Paths: []string{"/a.txt"}})
	if rep.Error != "" || rep.Changed != 1 {
		t.Fatalf("restore reply = %+v, want changed=1 no error", rep)
	}
	if !called {
		t.Fatal("expected onInvalidatePaths to be called after restore")
	}
}

func TestValidateRedirectRejectsAncestorSymlinkEscapeAndEnclosure(t *testing.T) {
	base := t.TempDir()
	mountPath := filepath.Join(base, "mnt")
	if err := os.MkdirAll(mountPath, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	linkToMount := filepath.Join(base, "link-to-mnt")
	if err := os.Symlink(mountPath, linkToMount); err != nil {
		t.Fatal(err)
	}
	linkToBase := filepath.Join(base, "link-to-base")
	if err := os.Symlink(base, linkToBase); err != nil {
		t.Fatal(err)
	}
	linkToRoot := filepath.Join(base, "link-to-root")
	if err := os.Symlink(string(filepath.Separator), linkToRoot); err != nil {
		t.Fatal(err)
	}
	linkToOutside := filepath.Join(base, "link-to-outside")
	if err := os.Symlink(outsideDir, linkToOutside); err != nil {
		t.Fatal(err)
	}

	rec := Record{ID: "0123456789abcdef", MountPath: mountPath}
	for _, badTarget := range []string{
		linkToMount,
		filepath.Join(linkToMount, "sub"),
		filepath.Join(linkToMount, "deep", "nested"),
		linkToBase,
		linkToRoot,
	} {
		if _, err := ValidateRedirect(rec, Redirect{Path: "build", Type: RedirectTypeSymlink, Target: badTarget}); !errors.Is(err, ErrInvalidRedirectTarget) {
			t.Fatalf("ValidateRedirect(target=%q) = %v, want ErrInvalidRedirectTarget", badTarget, err)
		}
	}

	// MountPath referenced through a symlink must still reject real-path targets inside it.
	recViaLink := Record{ID: "0123456789abcdef", MountPath: linkToMount}
	if _, err := ValidateRedirect(recViaLink, Redirect{Path: "build", Type: RedirectTypeSymlink, Target: filepath.Join(mountPath, "sub")}); !errors.Is(err, ErrInvalidRedirectTarget) {
		t.Fatalf("ValidateRedirect(mount via symlink, real-path target inside mount) = %v, want ErrInvalidRedirectTarget", err)
	}

	// Valid target through a symlink pointing outside the mount succeeds.
	if _, err := ValidateRedirect(rec, Redirect{Path: "build", Type: RedirectTypeSymlink, Target: filepath.Join(linkToOutside, "cache")}); err != nil {
		t.Fatalf("ValidateRedirect(valid symlinked outside target) failed: %v", err)
	}
}

func TestRedirectApplyAndListConcurrentRaceFree(t *testing.T) {
	mountsRoot := t.TempDir()
	mountPath := filepath.Join(t.TempDir(), "mnt")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := lazyfs.NewManifest("commit-race", nil)
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef"
	rec := Record{ID: id, Account: "acme", Slice: "app", MountPath: mountPath, BaseCommit: "commit-race"}
	if err := WriteRecord(mountsRoot, rec); err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(filepath.Join(StateDir(mountsRoot, id), "local"), m, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	w := &AttachedWorkspace{
		env:       Env{MountsRoot: mountsRoot},
		rec:       rec,
		layer:     layer,
		redirects: NewRedirectManager(mountsRoot, rec, layer),
	}
	// Seed a stale managed symlink so applySymlink executes the isManagedRedirectTarget branch.
	staleTarget := filepath.Join(RedirectsDir(mountsRoot, id), "0000000000000000")
	if err := layer.Symlink(staleTarget, "/build"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = w.Handle(ControlRequest{Op: "redirect_list"})
				}
			}
		}()
	}

	for i := 0; i < 20; i++ {
		path := "build"
		if i%2 == 1 {
			path = "target"
		}
		rep := w.Handle(ControlRequest{
			Op:       "redirect_apply",
			Redirect: &Redirect{Path: path, Type: RedirectTypeSymlink},
		})
		if rep.Error != "" {
			close(stop)
			wg.Wait()
			t.Fatalf("concurrent redirect_apply(%q) failed: %s", path, rep.Error)
		}
	}
	close(stop)
	wg.Wait()
}

func TestAttachedWorkspaceRestoreDoesNotCountRedirectSymlinks(t *testing.T) {
	mountsRoot := t.TempDir()
	mountPath := filepath.Join(t.TempDir(), "mnt")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("base"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := lazyfs.NewManifest("commit-restore-redir", []lazyfs.BaseEntry{
		{Path: "/acme/app/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: obj.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef"
	rec := Record{ID: id, Account: "acme", Slice: "app", MountPath: mountPath, BaseCommit: "commit-restore-redir"}
	if err := WriteRecord(mountsRoot, rec); err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(filepath.Join(StateDir(mountsRoot, id), "local"), m, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	w := &AttachedWorkspace{
		env:       Env{MountsRoot: mountsRoot},
		rec:       rec,
		layer:     layer,
		redirects: NewRedirectManager(mountsRoot, rec, layer),
	}
	applyRep := w.Handle(ControlRequest{
		Op:       "redirect_apply",
		Redirect: &Redirect{Path: "acme/app/build", Type: RedirectTypeSymlink},
	})
	if applyRep.Error != "" {
		t.Fatalf("redirect_apply failed: %s", applyRep.Error)
	}

	// Case 1: 0 user edits + 1 redirect symlink -> restore("/") reports Changed == 0 and preserves symlink.
	rep := w.Handle(ControlRequest{Op: "restore", Paths: []string{"/"}})
	if rep.Error != "" {
		t.Fatalf("restore(/) error: %s", rep.Error)
	}
	if rep.Changed != 0 {
		t.Fatalf("restore(/) with only redirect symlink reported Changed = %d, want 0", rep.Changed)
	}
	wantTarget := DefaultRedirectTarget(mountsRoot, id, "acme/app/build")
	if gotTarget, err := layer.Readlink("/acme/app/build"); err != nil || gotTarget != wantTarget {
		t.Fatalf("redirect symlink after restore(/) = (%q, %v), want %q", gotTarget, err, wantTarget)
	}

	// Case 2: 1 real user edit + 1 redirect symlink -> restore("/") reports Changed == 1 and preserves symlink.
	if err := layer.WriteFile("/acme/app/a.txt", []byte("edited"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	rep = w.Handle(ControlRequest{Op: "restore", Paths: []string{"/"}})
	if rep.Error != "" {
		t.Fatalf("restore(/) with user edit error: %s", rep.Error)
	}
	if rep.Changed != 1 {
		t.Fatalf("restore(/) with 1 user edit + 1 redirect symlink reported Changed = %d, want 1", rep.Changed)
	}
	if gotTarget, err := layer.Readlink("/acme/app/build"); err != nil || gotTarget != wantTarget {
		t.Fatalf("redirect symlink after second restore(/) = (%q, %v), want %q", gotTarget, err, wantTarget)
	}
}

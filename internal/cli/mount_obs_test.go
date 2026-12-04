package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/internal/mountd"
)

func setupMountCLIFixture(t *testing.T) (Runner, mountRecord, string) {
	t.Helper()
	home := t.TempDir()
	runDir, err := os.MkdirTemp("/tmp", "gscli-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })

	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	r := Runner{
		Home: home,
		Dir:  mountDir,
		Env:  map[string]string{"XDG_RUNTIME_DIR": runDir},
	}
	rec := mountRecord{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		MountPath:     mountDir,
		BaseCommit:    "commit-1",
		Files:         2,
		IncludedPaths: []string{"/acme/app"},
	}
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}
	return r, rec, runDir
}

func TestMountTopCLITextJSONSortIntervalAndErrors(t *testing.T) {
	r, rec, _ := setupMountCLIFixture(t)

	// Unmounted mount returns clear error.
	var out, errBuf bytes.Buffer
	r.Stdout, r.Stderr = &out, &errBuf
	err := r.Run(context.Background(), []string{"mount", "top", rec.MountPath})
	if !isUserErrorCode(err, "not_mounted") {
		t.Fatalf("unmounted mount top err = %v, want not_mounted", err)
	}
	if err := r.Run(context.Background(), []string{"mount", "top", "--sort", "bogus"}); !isUserErrorCode(err, "invalid_args") {
		t.Fatalf("invalid sort err = %v, want invalid_args", err)
	}
	if err := r.Run(context.Background(), []string{"mount", "top", "--interval", "-1s"}); !isUserErrorCode(err, "invalid_args") {
		t.Fatalf("negative interval err = %v, want invalid_args", err)
	}

	listener, cleanup := r.listenMountControl(rec.ID)
	if listener == nil {
		t.Fatal("listenMountControl returned nil")
	}
	defer cleanup()

	var topCalls atomic.Int32
	go serveMountControl(listener, func(req mountControlRequest) mountControlReply {
		if req.Op != "top" {
			return mountControlReply{Error: "unexpected op " + req.Op}
		}
		topCalls.Add(1)
		return mountControlReply{
			PID: 4242,
			Processes: []mountd.ProcessAccessStat{
				{PID: 10, Process: "rg", Opens: 100, Fetches: 5, CacheHits: 95, FetchedBytes: 2048, LastPath: "/acme/app/a.go"},
				{PID: 20, Process: "go", Opens: 20, Fetches: 12, CacheHits: 8, FetchedBytes: 1024, LastPath: "/acme/app/b.go"},
				{PID: 30, Process: "clang", Opens: 4, Fetches: 2, CacheHits: 2, FetchedBytes: 512000, Errors: 1, LastPath: "/acme/app/c.o"},
			},
			InFlight: []mountd.InFlightOp{
				{PID: 20, Process: "go", Op: "fetch", Path: "/acme/app/big.go", DurationMs: 42},
			},
		}
	})

	// Text mode (default sort: fetches -> PID 20 first).
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "top", rec.MountPath}); err != nil {
		t.Fatalf("mount top text failed: %v", err)
	}
	text := out.String()
	for _, want := range []string{"daemon pid 4242", "go", "rg", "clang", "In-flight (1):", "/acme/app/big.go"} {
		if !strings.Contains(text, want) {
			t.Fatalf("mount top text missing %q:\n%s", want, text)
		}
	}

	// JSON mode sorted by bytes -> PID 30 (512000 B) first.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "top", rec.MountPath, "--json", "--sort", "bytes"}); err != nil {
		t.Fatalf("mount top --json --sort bytes failed: %v", err)
	}
	var got mountTopOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if len(got.Processes) != 3 || got.Processes[0].PID != 30 || got.Processes[1].PID != 10 || got.Processes[2].PID != 20 {
		t.Fatalf("sorted by bytes order = %+v, want [30, 10, 20]", got.Processes)
	}

	// JSON mode sorted by opens -> PID 10 (100 opens) first.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "top", rec.MountPath, "--json", "--sort", "opens"}); err != nil {
		t.Fatalf("mount top --json --sort opens failed: %v", err)
	}
	got = mountTopOutput{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(got.Processes) != 3 || got.Processes[0].PID != 10 {
		t.Fatalf("sorted by opens first = %+v, want PID 10", got.Processes)
	}

	// --interval runs multiple ticks and exits cleanly on context cancellation.
	out.Reset()
	beforeCalls := topCalls.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := r.Run(ctx, []string{"mount", "top", rec.MountPath, "--json", "--interval", "20ms"}); err != nil {
		t.Fatalf("mount top --interval failed: %v", err)
	}
	if delta := topCalls.Load() - beforeCalls; delta < 2 {
		t.Fatalf("expected at least 2 interval polls, got %d", delta)
	}
}

func TestMountChangesCLITextJSONSinceAndErrors(t *testing.T) {
	r, rec, _ := setupMountCLIFixture(t)
	var out, errBuf bytes.Buffer
	r.Stdout, r.Stderr = &out, &errBuf

	// Unmounted returns not_mounted.
	if err := r.Run(context.Background(), []string{"mount", "changes", rec.MountPath}); !isUserErrorCode(err, "not_mounted") {
		t.Fatalf("unmounted mount changes err = %v, want not_mounted", err)
	}

	listener, cleanup := r.listenMountControl(rec.ID)
	if listener == nil {
		t.Fatal("listenMountControl returned nil")
	}
	defer cleanup()

	ts := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	var lastSince atomic.Uint64
	go serveMountControl(listener, func(req mountControlRequest) mountControlReply {
		if req.Op != "changes" {
			return mountControlReply{Error: "unexpected op " + req.Op}
		}
		lastSince.Store(req.Since)
		if req.Since == 99 {
			return mountControlReply{CurrentSeq: 99}
		}
		return mountControlReply{
			CurrentSeq: 15,
			Truncated:  req.Since == 1,
			Events: []mountd.ChangeEvent{
				{Seq: 14, Time: ts, Op: "write", Path: "/acme/app/main.go"},
				{Seq: 15, Time: ts.Add(time.Second), Op: "rename", Path: "/acme/app/new.go", OldPath: "/acme/app/old.go"},
			},
		}
	})

	// Text mode with truncation warning and rename formatting.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "changes", rec.MountPath, "--since", "1"}); err != nil {
		t.Fatalf("mount changes text failed: %v", err)
	}
	if lastSince.Load() != 1 {
		t.Fatalf("daemon saw since=%d, want 1", lastSince.Load())
	}
	text := out.String()
	for _, want := range []string{"wrapped since sequence 1", "/acme/app/main.go", "/acme/app/old.go -> /acme/app/new.go", "current sequence: 15"} {
		if !strings.Contains(text, want) {
			t.Fatalf("mount changes output missing %q:\n%s", want, text)
		}
	}

	// JSON mode.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "changes", rec.MountPath, "--since", "10", "--json"}); err != nil {
		t.Fatalf("mount changes --json failed: %v", err)
	}
	var got mountChangesOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if got.CurrentSeq != 15 || got.Truncated || len(got.Events) != 2 || got.Events[1].OldPath != "/acme/app/old.go" {
		t.Fatalf("unexpected changes JSON: %+v", got)
	}

	// Empty events since current seq.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "changes", rec.MountPath, "--since", "99", "--json"}); err != nil {
		t.Fatalf("mount changes empty --json failed: %v", err)
	}
	got = mountChangesOutput{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got.CurrentSeq != 99 || len(got.Events) != 0 {
		t.Fatalf("unexpected empty changes JSON: %+v", got)
	}
}

func TestMountRedirectCLISecurityAndLifecycle(t *testing.T) {
	r, rec, _ := setupMountCLIFixture(t)
	var out, errBuf bytes.Buffer
	r.Stdout, r.Stderr = &out, &errBuf

	// Security: reject traversal, root, .gs, and outside-mount paths via CLI.
	for _, bad := range []string{"..", "../escape", "/", "/etc/passwd", ".gs", ".gs/state.json", "acme/.gs/x", "."} {
		err := r.Run(context.Background(), []string{"mount", "redirect", "add", bad})
		if !isUserErrorCode(err, "invalid_redirect_path") {
			t.Fatalf("mount redirect add %q err = %v, want invalid_redirect_path", bad, err)
		}
	}

	// Offline add -> list -> remove.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "redirect", "add", "acme/app/build", "--type", "symlink", "--json"}); err != nil {
		t.Fatalf("offline redirect add failed: %v", err)
	}
	var added mountRedirectChangeOutput
	if err := json.Unmarshal(out.Bytes(), &added); err != nil {
		t.Fatalf("invalid add JSON: %v\n%s", err, out.String())
	}
	if added.Path != "acme/app/build" || added.Action != "added" || added.Mounted || len(added.Redirects) != 1 {
		t.Fatalf("unexpected offline add output: %+v", added)
	}
	// Backing dir was created with 0700.
	info, err := os.Lstat(added.Redirects[0].Target)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("backing dir = (%v, %v), want 0700 dir", info, err)
	}

	// Overlap rejected.
	if err := r.Run(context.Background(), []string{"mount", "redirect", "add", "acme/app/build/sub"}); !isUserErrorCode(err, "invalid_redirect_path") {
		t.Fatalf("overlapping redirect err = %v, want invalid_redirect_path", err)
	}

	// List offline.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "redirect", "list", rec.MountPath, "--json"}); err != nil {
		t.Fatalf("offline redirect list failed: %v", err)
	}
	var listed mountRedirectListOutput
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatalf("invalid list JSON: %v", err)
	}
	if len(listed.Redirects) != 1 || listed.Redirects[0].State != mountd.RedirectStateNotMounted {
		t.Fatalf("unexpected offline list: %+v", listed)
	}

	// Fixup when not mounted returns not_mounted.
	if err := r.Run(context.Background(), []string{"mount", "redirect", "fixup", rec.MountPath}); !isUserErrorCode(err, "not_mounted") {
		t.Fatalf("offline fixup err = %v, want not_mounted", err)
	}

	// Remove offline.
	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "redirect", "remove", "acme/app/build", "--json"}); err != nil {
		t.Fatalf("offline redirect remove failed: %v", err)
	}
	var removed mountRedirectChangeOutput
	if err := json.Unmarshal(out.Bytes(), &removed); err != nil {
		t.Fatalf("invalid remove JSON: %v", err)
	}
	if removed.Action != "removed" || len(removed.Redirects) != 0 {
		t.Fatalf("unexpected remove output: %+v", removed)
	}

	// Live daemon path: add, list, fixup, remove over Unix control socket.
	listener, cleanup := r.listenMountControl(rec.ID)
	if listener == nil {
		t.Fatal("listenMountControl returned nil")
	}
	defer cleanup()

	var current []mountd.RedirectStatus
	go serveMountControl(listener, func(req mountControlRequest) mountControlReply {
		switch req.Op {
		case "redirect_apply":
			if req.Redirect != nil {
				current = []mountd.RedirectStatus{{
					Path:          req.Redirect.Path,
					Type:          req.Redirect.Type,
					EffectiveType: mountd.RedirectTypeSymlink,
					Target:        mountd.ResolveRedirectTarget(r.mountsRoot(), rec.ID, *req.Redirect),
					State:         mountd.RedirectStateOK,
				}}
			}
			return mountControlReply{PID: os.Getpid(), Redirects: current}
		case "redirect_list":
			return mountControlReply{PID: os.Getpid(), Redirects: current}
		case "redirect_remove":
			current = nil
			return mountControlReply{PID: os.Getpid(), Redirects: current}
		default:
			return mountControlReply{Error: "unexpected op " + req.Op}
		}
	})

	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "redirect", "add", "acme/app/target", "--type", "auto", "--json"}); err != nil {
		t.Fatalf("live redirect add failed: %v", err)
	}
	added = mountRedirectChangeOutput{}
	if err := json.Unmarshal(out.Bytes(), &added); err != nil {
		t.Fatalf("invalid live add JSON: %v", err)
	}
	if !added.Mounted || added.Redirect == nil || added.Redirect.State != mountd.RedirectStateOK {
		t.Fatalf("unexpected live add output: %+v", added)
	}

	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "redirect", "fixup", rec.MountPath, "--json"}); err != nil {
		t.Fatalf("live redirect fixup failed: %v", err)
	}
	listed = mountRedirectListOutput{}
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatalf("invalid live fixup JSON: %v", err)
	}
	if !listed.Mounted || len(listed.Redirects) != 1 || listed.Redirects[0].Path != "acme/app/target" {
		t.Fatalf("unexpected live fixup output: %+v", listed)
	}

	out.Reset()
	if err := r.Run(context.Background(), []string{"mount", "redirect", "remove", "acme/app/target", "--json"}); err != nil {
		t.Fatalf("live redirect remove failed: %v", err)
	}
}

func TestOverlayEditSourceExcludesRedirectSymlinksFromStatusAndCreate(t *testing.T) {
	ctx := context.Background()
	r, rec, _ := setupMountCLIFixture(t)
	ws := WorkspaceConfig{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	cache, err := r.objectCache()
	if err != nil {
		t.Fatal(err)
	}
	mainContent := []byte("package main\n")
	obj, err := cache.PutBytes(mainContent)
	if err != nil {
		t.Fatal(err)
	}
	entries := []lazyfs.BaseEntry{
		{Path: "/acme/app/main.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(mainContent)), ContentHash: obj.ContentHash},
	}
	manifest, err := lazyfs.NewManifest(rec.BaseCommit, entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeManifest(r.mountManifestPath(rec.ID, rec.BaseCommit), entries); err != nil {
		t.Fatal(err)
	}
	localDir := filepath.Join(r.mountStateDir(rec.ID), "local")
	layer, err := lazyfs.Open(localDir, manifest, cacheContent{cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	// Configure two symlink redirects (one inside slice, one at mount root outside
	// IncludedPaths) with NO .gitignore entries covering them!
	redirects := []mountd.Redirect{
		{Path: "acme/app/build", Type: mountd.RedirectTypeSymlink},
		{Path: "root-cache", Type: mountd.RedirectTypeSymlink},
	}
	rec.Redirects = redirects
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}

	mgr := mountd.NewRedirectManager(r.mountsRoot(), rec, layer)
	for _, redir := range redirects {
		st := mgr.Apply(redir, nil)
		if st.State != mountd.RedirectStateOK {
			t.Fatalf("Apply(%q) = %+v, want ok", redir.Path, st)
		}
		// Write build artifacts into the redirected native-disk directory.
		if err := os.WriteFile(filepath.Join(st.Target, "app.bin"), []byte("ELF"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Make one genuine source edit alongside the redirects.
	if err := layer.WriteFile("/acme/app/main.go", []byte("package main // edited\n"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}

	// Raw lazyfs edits include both redirection symlinks + main.go.
	rawEdits, err := layer.Edits()
	if err != nil {
		t.Fatal(err)
	}
	if len(rawEdits) != 3 {
		t.Fatalf("raw layer edits = %+v, want 3 (2 redirect symlinks + main.go)", rawEdits)
	}

	// 1. overlayEditSource with explicit redirects excludes redirection symlinks.
	base := manifestSnapshot(manifest)
	found, err := overlayEditSource{fs: layer, ws: ws, redirects: redirects}.edits(ctx, base, 1)
	if err != nil {
		t.Fatalf("overlayEditSource.edits failed: %v", err)
	}
	if len(found.edits) != 1 || found.edits[0].Path != "/acme/app/main.go" {
		t.Fatalf("overlay edits = %+v, want only /acme/app/main.go (redirects must be excluded)", found.edits)
	}

	// 2. daemonLayerView (both live IPC and offline fallback) automatically
	// supplies Redirects() to overlayEditSource.
	layer.Close()
	view := r.newDaemonLayerView(rec, rec.MountPath, manifest)
	foundOffline, err := overlayEditSource{fs: view, ws: ws, mountRoot: rec.MountPath, useLayerBase: true}.edits(ctx, BaseSnapshot{CommitID: rec.BaseCommit}, 1)
	if err != nil {
		t.Fatalf("offline daemonLayerView overlay edits failed: %v", err)
	}
	if len(foundOffline.edits) != 1 || foundOffline.edits[0].Path != "/acme/app/main.go" {
		t.Fatalf("offline daemonLayerView edits = %+v, want only /acme/app/main.go", foundOffline.edits)
	}

	// 3. cachedLayerView (used by gs sync / gs switch / gs create) also excludes redirects.
	snap := &lazyEditsSnapshot{raw: rawEdits, baseCommit: rec.BaseCommit, liveMount: false}
	foundCached, err := overlayEditSource{fs: cachedLayerView{inner: view, snap: snap}, ws: ws, mountRoot: rec.MountPath, useLayerBase: true}.edits(ctx, BaseSnapshot{CommitID: rec.BaseCommit}, 1)
	if err != nil {
		t.Fatalf("cachedLayerView overlay edits failed: %v", err)
	}
	if len(foundCached.edits) != 1 || foundCached.edits[0].Path != "/acme/app/main.go" {
		t.Fatalf("cachedLayerView edits = %+v, want only /acme/app/main.go", foundCached.edits)
	}
}

func TestLazyWorkspaceEditsForDeleteExcludesRedirectSymlinks(t *testing.T) {
	ctx := context.Background()
	r, rec, _ := setupMountCLIFixture(t)
	cache, err := r.objectCache()
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("package main\n"))
	if err != nil {
		t.Fatal(err)
	}
	entries := []lazyfs.BaseEntry{
		{Path: "/acme/app/main.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 13, ContentHash: obj.ContentHash},
	}
	manifest, err := lazyfs.NewManifest(rec.BaseCommit, entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeManifest(r.mountManifestPath(rec.ID, rec.BaseCommit), entries); err != nil {
		t.Fatal(err)
	}
	if err := r.writeLazyWorkspaceState(rec, manifest); err != nil {
		t.Fatal(err)
	}

	redirects := []mountd.Redirect{
		{Path: "acme/app/build", Type: mountd.RedirectTypeSymlink},
		{Path: "root-cache", Type: mountd.RedirectTypeSymlink},
	}
	rec.Redirects = redirects
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}

	localDir := filepath.Join(r.mountStateDir(rec.ID), "local")
	layer, err := lazyfs.Open(localDir, manifest, cacheContent{cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	mgr := mountd.NewRedirectManager(r.mountsRoot(), rec, layer)
	for _, redir := range redirects {
		if st := mgr.Apply(redir, nil); st.State != mountd.RedirectStateOK {
			layer.Close()
			t.Fatalf("Apply(%q) = %+v, want ok", redir.Path, st)
		}
	}
	rawEdits, err := layer.Edits()
	if err != nil {
		layer.Close()
		t.Fatal(err)
	}
	if len(rawEdits) != 2 {
		layer.Close()
		t.Fatalf("rawEdits = %+v, want 2 redirect symlinks", rawEdits)
	}
	layer.Close()

	// 1. Offline lazyWorkspaceEdits (used by gs workspace delete on unmounted workspace) returns 0 edits.
	offlineEdits, err := r.lazyWorkspaceEdits(ctx, rec, false)
	if err != nil {
		t.Fatalf("offline lazyWorkspaceEdits failed: %v", err)
	}
	if len(offlineEdits) != 0 {
		t.Fatalf("offline lazyWorkspaceEdits = %+v, want 0 (redirects must be excluded)", offlineEdits)
	}

	// 2. Mounted lazyWorkspaceEdits (via daemon control socket) also returns 0 edits.
	listener, cleanup := r.listenMountControl(rec.ID)
	if listener == nil {
		t.Fatal("listenMountControl returned nil")
	}
	defer cleanup()
	go serveMountControl(listener, func(req mountControlRequest) mountControlReply {
		return mountControlReply{
			PID:             os.Getpid(),
			BaseCommit:      rec.BaseCommit,
			BaseFilesDigest: mountd.ManifestDigest(manifest),
			Edits:           rawEdits,
		}
	})
	mountedEdits, err := r.lazyWorkspaceEdits(ctx, rec, true)
	if err != nil {
		t.Fatalf("mounted lazyWorkspaceEdits failed: %v", err)
	}
	if len(mountedEdits) != 0 {
		t.Fatalf("mounted lazyWorkspaceEdits = %+v, want 0 (redirects must be excluded)", mountedEdits)
	}
}

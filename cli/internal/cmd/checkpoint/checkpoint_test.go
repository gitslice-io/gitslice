package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type fakeApp struct {
	stdout  *bytes.Buffer
	stderr  *bytes.Buffer
	cwd     string
	home    string
	userCfg workspace.UserConfig
	wsCfg   workspace.Config
}

func newFakeApp(home, cwd string, ws workspace.Config) fakeApp {
	return fakeApp{
		stdout:  &bytes.Buffer{},
		stderr:  &bytes.Buffer{},
		cwd:     cwd,
		home:    home,
		userCfg: workspace.UserConfig{ServerAddr: "127.0.0.1:1", Token: "tok"},
		wsCfg:   ws,
	}
}

func (a fakeApp) Stdin() io.Reader                                     { return strings.NewReader("") }
func (a fakeApp) Stdout() io.Writer                                    { return a.stdout }
func (a fakeApp) Stderr() io.Writer                                    { return a.stderr }
func (a fakeApp) Cwd() string                                          { return a.cwd }
func (a fakeApp) HomeDir() string                                      { return a.home }
func (a fakeApp) UserConfigPath() string                               { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a fakeApp) Version() string                                      { return "test" }
func (a fakeApp) Getenv(key string) string                             { return os.Getenv(key) }
func (a fakeApp) ColorEnabled(opts clibase.Options) bool               { return false }
func (a fakeApp) ReadUserConfig() (workspace.UserConfig, error)        { return a.userCfg, nil }
func (a fakeApp) ReadPartialUserConfig() (workspace.UserConfig, error) { return a.userCfg, nil }
func (a fakeApp) WriteUserConfig(cfg workspace.UserConfig) error       { return nil }
func (a fakeApp) ReadWorkspaceConfig() (workspace.Config, error)       { return a.wsCfg, nil }
func (a fakeApp) ResolveCommitLogPath(raw string) (string, error)      { return raw, nil }
func (a fakeApp) WithSession(context.Context, func(clibase.Session) error) error {
	return errors.New("not implemented")
}
func (a fakeApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, nil
}
func (a fakeApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(a.stdout, opts, v)
}

func TestWriteExclusiveCheckpointFileConcurrentAllocations(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "checkpoints")
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	numbers := make(chan int, n)
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			cp := Record{
				CreatedAt:  "2026-12-07T00:00:00Z",
				Message:    fmt.Sprintf("cp-%d", i),
				BaseCommit: "cmt_1",
			}
			if err := WriteExclusiveCheckpointFile(dir, 1, &cp); err != nil {
				errs <- err
				return
			}
			numbers <- cp.Number
		}()
	}
	wg.Wait()
	close(errs)
	close(numbers)
	for err := range errs {
		t.Fatalf("concurrent WriteExclusiveCheckpointFile failed: %v", err)
	}
	seen := map[int]bool{}
	for num := range numbers {
		if seen[num] {
			t.Fatalf("duplicate checkpoint number allocated: %d", num)
		}
		seen[num] = true
	}
	if len(seen) != n {
		t.Fatalf("allocated %d unique numbers, want %d", len(seen), n)
	}
}

func TestCheckpointSnapshotRejectsReservedGsPaths(t *testing.T) {
	manifest, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{
		{Path: "/acme/app/main.go", Kind: lazyfs.KindFile, Mode: 0o100644, ContentHash: "sha256:aaa"},
		{Path: "/acme/app/del.go", Kind: lazyfs.KindFile, Mode: 0o100644, ContentHash: "sha256:bbb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, badPath := range []string{"/.gs/config", "/acme/app/.gs/slice.json"} {
		if _, err := CheckpointSnapshot(manifest, Record{
			BaseCommit: "commit-1",
			Edits:      []Edit{{Op: "upsert", Path: badPath, Mode: 0o100644}},
		}); !clibase.IsUserErrorCode(err, "reserved_path") {
			t.Fatalf("CheckpointSnapshot(%q) err = %v, want reserved_path", badPath, err)
		}
	}

	snap, err := CheckpointSnapshot(manifest, Record{
		BaseCommit: "commit-1",
		Edits: []Edit{
			{Op: "upsert", Path: "/acme/app/main.go", ContentHash: "sha256:new", Mode: 0o100755},
			{Op: "delete", Path: "/acme/app/del.go"},
		},
	})
	if err != nil {
		t.Fatalf("CheckpointSnapshot: %v", err)
	}
	if _, exists := snap.Files["/acme/app/del.go"]; exists {
		t.Fatal("deleted file still present in snapshot")
	}
	if got := snap.Files["/acme/app/main.go"]; got.ContentHash != "sha256:new" || got.Mode != 0o100755 {
		t.Fatalf("unexpected updated entry: %+v", got)
	}
}

func TestFindCheckpointInErrorsAndSelectors(t *testing.T) {
	if _, err := FindCheckpointIn(nil, "1"); !clibase.IsUserErrorCode(err, "no_checkpoints") {
		t.Fatalf("expected no_checkpoints, got %v", err)
	}
	all := []Record{{Number: 1, Message: "one"}, {Number: 3, Message: "three"}}
	if _, err := FindCheckpointIn(all, "abc"); !clibase.IsUserErrorCode(err, "invalid_checkpoint") {
		t.Fatalf("expected invalid_checkpoint, got %v", err)
	}
	if _, err := FindCheckpointIn(all, "2"); !clibase.IsUserErrorCode(err, "checkpoint_not_found") {
		t.Fatalf("expected checkpoint_not_found, got %v", err)
	}
	cp, err := FindCheckpointIn(all, "#3")
	if err != nil || cp.Number != 3 {
		t.Fatalf("FindCheckpointIn(#3) = (%+v, %v), want 3", cp, err)
	}
}

func TestTakeCheckpointCachesFilesDedupesAndPrunesAuto(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mountsRoot := t.TempDir()
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}, BaseCommitID: "commit-1"}
	app := newFakeApp(t.TempDir(), root, ws)

	if err := os.MkdirAll(filepath.Join(root, "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	lw := &LazyHandle{ID: "ws1", Root: root, BaseCommit: "commit-1"}
	deps := Deps{
		MountsRoot:  func() string { return mountsRoot },
		ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil },
	}

	// Auto checkpoint with zero edits is skipped.
	_, created, _, err := TakeCheckpointWithState(app, deps, ctx, lw, ws, "empty auto", true, nil, false, &ReportedEdits{})
	if err != nil || created {
		t.Fatalf("empty auto checkpoint = (created=%v, err=%v), want (false, nil)", created, err)
	}

	// File edit not yet in cache gets read from disk into ObjectCache.
	objProbe, _ := clientcache.New(t.TempDir())
	wantObj, err := objProbe.PutBytes([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	reported := &ReportedEdits{
		Edits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/app/a.txt", ContentHash: wantObj.ContentHash, Mode: 0o100644},
		},
	}
	cp1, created, all, err := TakeCheckpointWithState(app, deps, ctx, lw, ws, "first auto", true, nil, false, reported)
	if err != nil || !created || cp1.Number != 1 {
		t.Fatalf("cp1 = (%+v, %v, %v)", cp1, created, err)
	}
	if !cache.Exists(wantObj.ContentHash) {
		t.Fatal("expected checkpoint file content to be persisted in ObjectCache")
	}

	// Identical consecutive auto checkpoint is deduplicated.
	cpDup, created, _, err := TakeCheckpointWithState(app, deps, ctx, lw, ws, "dup auto", true, all, true, reported)
	if err != nil || created || cpDup.Number != 1 {
		t.Fatalf("dup auto = (%+v, %v, %v), want reused #1", cpDup, created, err)
	}

	// Manual checkpoint is never pruned, while auto checkpoints cap at MaxAutoCheckpoints.
	manual, created, all, err := TakeCheckpointWithState(app, deps, ctx, lw, ws, "manual keep", false, all, true, reported)
	if err != nil || !created || manual.Number != 2 {
		t.Fatalf("manual = (%+v, %v, %v)", manual, created, err)
	}
	for i := 0; i < MaxAutoCheckpoints+5; i++ {
		obj, err := cache.PutBytes([]byte(fmt.Sprintf("v-%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		rep := &ReportedEdits{
			Edits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/app/a.txt", ContentHash: obj.ContentHash, Mode: 0o100644},
			},
		}
		_, _, all, err = TakeCheckpointWithState(app, deps, ctx, lw, ws, fmt.Sprintf("auto-%d", i), true, all, true, rep)
		if err != nil {
			t.Fatalf("auto %d: %v", i, err)
		}
	}
	autoCount := 0
	foundManual := false
	for _, cp := range all {
		if cp.Auto {
			autoCount++
		} else if cp.Number == manual.Number {
			foundManual = true
		}
	}
	if autoCount != MaxAutoCheckpoints || !foundManual {
		t.Fatalf("after pruning: autoCount=%d (want %d), foundManual=%v", autoCount, MaxAutoCheckpoints, foundManual)
	}
}

func TestRunCheckpointListAndRewind(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mountsRoot := t.TempDir()
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}, BaseCommitID: "commit-1"}
	app := newFakeApp(t.TempDir(), root, ws)

	v1, _ := cache.PutBytes([]byte("v1"))
	v2, _ := cache.PutBytes([]byte("v2"))
	currentEdits := []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/main.go", ContentHash: v1.ContentHash, Mode: 0o100644},
	}

	lw := &LazyHandle{
		ID:         "ws-rewind",
		Root:       root,
		BaseCommit: "commit-1",
		Rec:        mountd.Record{ID: "ws-rewind", Account: "acme", Slice: "app", BaseCommit: "commit-1"},
	}

	var switchCalls int
	var lastSwitchOpts SwitchOptions
	var lastDiffEdits []Edit

	deps := Deps{
		MountsRoot:  func() string { return mountsRoot },
		ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil },
		CurrentLazyWorkspace: func(dir string) (*LazyHandle, error) {
			return lw, nil
		},
		FetchEditsSnapshot: func(h *LazyHandle) (any, error) {
			return "snap-token", nil
		},
		ComputeReportedEdits: func(ctx context.Context, h *LazyHandle, ws workspace.Config, editsSnap any) (*ReportedEdits, error) {
			return &ReportedEdits{Edits: currentEdits}, nil
		},
		LazyRemote: func() (workspace.UserConfig, *grpc.ClientConn, error) {
			return app.userCfg, nil, nil
		},
		LazyCheckpointEditsDiff: func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, h *LazyHandle, targetManifest *lazyfs.Manifest, edits []Edit) (map[string]*lazyfs.BaseEntry, error) {
			lastDiffEdits = edits
			return map[string]*lazyfs.BaseEntry{}, nil
		},
		SwitchLazyWorkspaceWithDiff: func(ctx context.Context, h *LazyHandle, ws workspace.Config, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts SwitchOptions) error {
			switchCalls++
			lastSwitchOpts = opts
			return nil
		},
	}

	// Non-lazy workspace fails with checkpoints_unsupported.
	nonLazyDeps := deps
	nonLazyDeps.CurrentLazyWorkspace = func(dir string) (*LazyHandle, error) { return nil, nil }
	if err := RunCheckpoint(app, nonLazyDeps, ctx, clibase.Options{}, "msg"); !clibase.IsUserErrorCode(err, "checkpoints_unsupported") {
		t.Fatalf("expected checkpoints_unsupported, got %v", err)
	}

	// Create checkpoint 1 (v1).
	if err := RunCheckpoint(app, deps, ctx, clibase.Options{Format: "json"}, "cp1"); err != nil {
		t.Fatalf("RunCheckpoint: %v", err)
	}
	var cpOut SummaryOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &cpOut); err != nil {
		t.Fatalf("unmarshal RunCheckpoint json: %v", err)
	}
	if cpOut.Number != 1 || cpOut.Message != "cp1" || cpOut.Edits != 1 || cpOut.BaseCommit != "commit-1" {
		t.Fatalf("unexpected SummaryOutput: %+v", cpOut)
	}

	// List checkpoints (JSON).
	app.stdout.Reset()
	if err := RunCheckpointList(app, deps, clibase.Options{Format: "json"}); err != nil {
		t.Fatalf("RunCheckpointList: %v", err)
	}
	var listOut ListOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &listOut); err != nil {
		t.Fatalf("unmarshal RunCheckpointList json: %v", err)
	}
	if len(listOut.Checkpoints) != 1 || listOut.Checkpoints[0].Number != 1 {
		t.Fatalf("unexpected ListOutput: %+v", listOut)
	}

	// Mutate workspace edits to v2, then explicit rewind to 1 -> 1 dir scan, SkipAutoCheckpoint=false.
	currentEdits = []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/main.go", ContentHash: v2.ContentHash, Mode: 0o100644},
	}
	var dirScans atomic.Int32
	restoreScanHook := SetReadCheckpointsDirHookForTest(func() { dirScans.Add(1) })
	t.Cleanup(restoreScanHook)

	app.stdout.Reset()
	if err := RunRewind(app, deps, ctx, clibase.Options{Format: "json"}, "1"); err != nil {
		t.Fatalf("RunRewind 1: %v", err)
	}
	if dirScans.Load() != 1 || switchCalls != 1 || lastSwitchOpts.SkipAutoCheckpoint || !lastSwitchOpts.ExistingCheckpointsLoaded {
		t.Fatalf("explicit rewind state: dirScans=%d switchCalls=%d opts=%+v", dirScans.Load(), switchCalls, lastSwitchOpts)
	}
	if len(lastDiffEdits) != 1 || lastDiffEdits[0].ContentHash != v1.ContentHash {
		t.Fatalf("unexpected diff edits: %+v", lastDiffEdits)
	}

	// Implicit rewind with v2 edits auto-checkpoints v2, rewinds to #1, and sets SkipAutoCheckpoint=true.
	dirScans.Store(0)
	app.stdout.Reset()
	if err := RunRewind(app, deps, ctx, clibase.Options{Format: "json"}, ""); err != nil {
		t.Fatalf("RunRewind implicit: %v", err)
	}
	if dirScans.Load() != 1 || !lastSwitchOpts.SkipAutoCheckpoint || !lastSwitchOpts.ExistingCheckpointsLoaded {
		t.Fatalf("implicit rewind state: dirScans=%d opts=%+v", dirScans.Load(), lastSwitchOpts)
	}

	// Explicit rewind to a checkpoint on an older base fails with checkpoint_on_older_base.
	lw.BaseCommit = "commit-2"
	if err := RunRewind(app, deps, ctx, clibase.Options{}, "1"); !clibase.IsUserErrorCode(err, "checkpoint_on_older_base") {
		t.Fatalf("expected checkpoint_on_older_base, got %v", err)
	}
}

func TestRunForkReusesLocalManifestAndFallsBackToRemote(t *testing.T) {
	ctx := context.Background()
	mountsRoot := t.TempDir()
	srcRoot := t.TempDir()
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	baseObj, _ := cache.PutBytes([]byte("base-1"))
	cpObj, _ := cache.PutBytes([]byte("cp-1"))

	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}, BaseCommitID: "commit-2"}
	app := newFakeApp(t.TempDir(), srcRoot, ws)

	srcHandle := &LazyHandle{
		ID:         "src-id",
		Root:       srcRoot,
		BaseCommit: "commit-2",
		Rec: mountd.Record{
			ID:            "src-id",
			Account:       "acme",
			Slice:         "app",
			ServerAddr:    "127.0.0.1:1",
			BaseCommit:    "commit-2",
			IncludedPaths: []string{"/acme/app"},
		},
	}
	// Seed checkpoint 1 taken on commit-1.
	cpDir := filepath.Join(mountd.StateDir(mountsRoot, "src-id"), "checkpoints")
	cp := Record{
		Number:     1,
		CreatedAt:  "2026-12-07T00:00:00Z",
		Message:    "on commit-1",
		BaseCommit: "commit-1",
		Edits:      []Edit{{Op: "upsert", Path: "/acme/app/main.go", ContentHash: cpObj.ContentHash, Mode: 0o100644}},
	}
	if err := WriteExclusiveCheckpointFile(cpDir, 1, &cp); err != nil {
		t.Fatal(err)
	}

	// Write local manifest-commit-1 so the local fast path runs with zero Checkout calls.
	localManifestPath := mountd.ManifestPath(mountsRoot, "src-id", "commit-1")
	if err := os.MkdirAll(filepath.Dir(localManifestPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mountd.WriteManifest(localManifestPath, []lazyfs.BaseEntry{
		{Path: "/acme/app/main.go", Kind: lazyfs.KindFile, Mode: 0o100644, Size: baseObj.Size, ContentHash: baseObj.ContentHash},
	}); err != nil {
		t.Fatal(err)
	}

	var (
		checkoutCalls   int
		writtenRecords  = map[string]mountd.Record{}
		mountedForkIDs  []string
		switchedOptions []SwitchOptions
	)

	restoreFork := SetForkMountRunnerForTest(func(ctx context.Context, opts clibase.Options, sliceArg, dirArg, workspaceID string) error {
		mountedForkIDs = append(mountedForkIDs, workspaceID)
		return os.MkdirAll(dirArg, 0o755)
	})
	t.Cleanup(restoreFork)

	deps := Deps{
		MountsRoot:  func() string { return mountsRoot },
		ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil },
		IsMounted:   func(path string) bool { return false },
		LazyWorkspaceAt: func(dir string) (mountd.Record, bool) {
			return mountd.Record{}, false
		},
		CheckMountDir: func(dir string) error { return nil },
		WriteMountRecord: func(rec mountd.Record) error {
			writtenRecords[rec.MountPath] = rec
			return mountd.WriteRecord(mountsRoot, rec)
		},
		WriteLazyWorkspaceState: func(rec mountd.Record, manifest *lazyfs.Manifest) error {
			return nil
		},
		CurrentLazyWorkspace: func(dir string) (*LazyHandle, error) {
			if dir == srcRoot {
				return srcHandle, nil
			}
			if rec, ok := writtenRecords[dir]; ok {
				return &LazyHandle{ID: rec.ID, Root: dir, Rec: rec, BaseCommit: rec.BaseCommit}, nil
			}
			return nil, nil
		},
		ReadWorkspaceConfigAt: func(dir string) (workspace.Config, error) {
			return workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}, BaseCommitID: "commit-1"}, nil
		},
		LazyRemote: func() (workspace.UserConfig, *grpc.ClientConn, error) {
			return app.userCfg, nil, nil
		},
		LazyCheckpointEditsDiff: func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lw *LazyHandle, targetManifest *lazyfs.Manifest, edits []Edit) (map[string]*lazyfs.BaseEntry, error) {
			return map[string]*lazyfs.BaseEntry{}, nil
		},
		SwitchLazyWorkspaceWithDiff: func(ctx context.Context, lw *LazyHandle, ws workspace.Config, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts SwitchOptions) error {
			switchedOptions = append(switchedOptions, opts)
			return nil
		},
		ReceiveCheckoutListingAt: func(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*CheckoutListing, error) {
			checkoutCalls++
			return &CheckoutListing{
				Slice: &corev1.Slice{
					Id:         "sl-1",
					Ref:        &corev1.SliceRef{Account: "acme", Slice: "app"},
					Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
				},
				CommitID: commitID,
				Entries: []*corev1.TreeEntry{
					{Path: "/acme/app/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: baseObj.Size, ContentHash: baseObj.ContentHash},
				},
			}, nil
		},
	}

	// 1. Local manifest reuse path: zero ReceiveCheckoutListingAt calls.
	forkDir1 := filepath.Join(t.TempDir(), "fork-local")
	if err := RunFork(app, deps, ctx, clibase.Options{Format: "json"}, "1", forkDir1); err != nil {
		t.Fatalf("RunFork local: %v", err)
	}
	if checkoutCalls != 0 {
		t.Fatalf("checkoutCalls = %d, want 0", checkoutCalls)
	}
	if len(mountedForkIDs) != 1 || mountedForkIDs[0] == "" {
		t.Fatalf("mountedForkIDs = %v, want pre-created ID", mountedForkIDs)
	}
	if len(switchedOptions) != 1 || !switchedOptions[0].SkipAutoCheckpoint {
		t.Fatalf("switchedOptions = %+v, want SkipAutoCheckpoint=true", switchedOptions)
	}
	var forkOut ForkOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &forkOut); err != nil {
		t.Fatalf("unmarshal RunFork json: %v\n%s", err, app.stdout.String())
	}
	if forkOut.Number != 1 || forkOut.BaseCommit != "commit-1" || forkOut.MountPath != forkDir1 || forkOut.Edits != 1 {
		t.Fatalf("unexpected ForkOutput: %+v", forkOut)
	}

	// 2. Missing local manifest path: fetches ReceiveCheckoutListingAt directly at cp.BaseCommit.
	if err := os.Remove(localManifestPath); err != nil {
		t.Fatal(err)
	}
	app.stdout.Reset()
	forkDir2 := filepath.Join(t.TempDir(), "fork-remote")
	if err := RunFork(app, deps, ctx, clibase.Options{Format: "json"}, "1", forkDir2); err != nil {
		t.Fatalf("RunFork remote: %v", err)
	}
	if checkoutCalls != 1 {
		t.Fatalf("checkoutCalls = %d, want 1", checkoutCalls)
	}
}

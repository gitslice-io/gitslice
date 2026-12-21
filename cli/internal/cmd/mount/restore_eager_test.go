package mount

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type eagerRestoreFixture struct {
	root       string
	home       string
	cache      *clientcache.ObjectCache
	ws         workspace.Config
	base       workspace.BaseSnapshot
	dialCalls  *atomic.Int32
	dialServer func(ctx context.Context, addr string) (*grpc.ClientConn, error)
}

type dialableFakeApp struct {
	fakeApp
	dial func(ctx context.Context, addr string) (*grpc.ClientConn, error)
}

func (a dialableFakeApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if a.dial != nil {
		return a.dial(ctx, addr)
	}
	return a.fakeApp.DialServer(ctx, addr)
}

type fixtureFile struct {
	rel     string
	content []byte
	mode    uint32
	cache   bool // if true, store content in the shared object cache
}

func newEagerRestoreFixture(t *testing.T, files []fixtureFile) *eagerRestoreFixture {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "ws")
	cacheDir := filepath.Join(t.TempDir(), "cache")
	cache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		SliceID:       "slice-1",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "commit-base-1",
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/acme/app",
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "state.json"), workspace.State{BaseCommitID: ws.BaseCommitID}, 0o644); err != nil {
		t.Fatal(err)
	}

	snap := workspace.BaseSnapshot{
		CommitID: ws.BaseCommitID,
		Files:    map[string]workspace.BaseSnapshotFile{},
	}
	statEntries := map[string]workspace.StatCacheEntry{}

	for _, f := range files {
		mode := f.mode
		if mode == 0 {
			mode = 0o100644
		}
		hash := objectid.RawContentHash(f.content)
		if f.cache {
			if _, err := cache.PutBytes(f.content); err != nil {
				t.Fatal(err)
			}
		}
		globalPath := "/acme/app/" + f.rel
		snap.Files[globalPath] = workspace.BaseSnapshotFile{
			Path:        globalPath,
			RelPath:     f.rel,
			ContentHash: hash,
			Mode:        mode,
			Size:        int64(len(f.content)),
		}

		dst := filepath.Join(root, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if workspace.IsSymlinkMode(mode) {
			if err := os.Symlink(string(f.content), dst); err != nil {
				t.Fatal(err)
			}
			continue
		}
		perm := os.FileMode(0o644)
		if mode&0o111 != 0 {
			perm = 0o755
		}
		if err := os.WriteFile(dst, f.content, perm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dst, perm); err != nil {
			t.Fatal(err)
		}
		// Backdate slightly so stat cache trusts the initial entry.
		past := time.Now().Add(-2 * time.Second)
		_ = os.Chtimes(dst, past, past)
		info, err := os.Lstat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if entry, ok := workspace.StatCacheEntryFor(info, hash); ok {
			statEntries[f.rel] = entry
		}
	}

	if err := workspace.WriteBaseSnapshot(root, snap); err != nil {
		t.Fatal(err)
	}
	workspace.WriteStatCacheWithBase(root, statEntries, snap.Files)

	dialCalls := &atomic.Int32{}
	fx := &eagerRestoreFixture{
		root:      root,
		home:      home,
		cache:     cache,
		ws:        ws,
		base:      snap,
		dialCalls: dialCalls,
	}
	fx.dialServer = func(ctx context.Context, addr string) (*grpc.ClientConn, error) {
		dialCalls.Add(1)
		return nil, errors.New("unexpected DialServer in offline test")
	}
	return fx
}

func (fx *eagerRestoreFixture) run(t *testing.T, cwd string, args ...string) (string, error) {
	t.Helper()
	if cwd == "" {
		cwd = fx.root
	}
	baseApp := newFakeApp(t, fx.home, cwd, nil)
	baseApp.userCfg = workspace.UserConfig{ServerAddr: "127.0.0.1:0", Token: "tok"}
	app := dialableFakeApp{
		fakeApp: baseApp,
		dial:    fx.dialServer,
	}
	deps := Deps{
		Home:        fx.home,
		ObjectCache: func() (*clientcache.ObjectCache, error) { return fx.cache, nil },
	}
	err := runRestoreTestCommand(t, app, deps, context.Background(), append([]string{"restore"}, args...))
	return app.stdout.String(), err
}

func runRestoreTestCommand(t *testing.T, app clibase.App, deps Deps, ctx context.Context, args []string) error {
	t.Helper()
	opts := &clibase.Options{Format: "text"}
	jsonFlag := ""
	root := &cobra.Command{
		Use:           "gs",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Root().PersistentFlags().Changed("json") {
				opts.Format = "json"
				fields, err := clibase.ParseJSONFields(jsonFlag)
				if err != nil {
					return err
				}
				opts.JSONFields = fields
			}
			return nil
		},
	}
	root.PersistentFlags().StringVar(&opts.Format, "format", "text", "")
	root.PersistentFlags().StringVar(&jsonFlag, "json", "", "")
	root.PersistentFlags().Lookup("json").NoOptDefVal = "*"
	root.PersistentFlags().BoolVar(&opts.Quiet, "quiet", false, "")
	root.AddCommand(NewCommands(app, opts, deps)...)
	root.SetArgs(args)
	root.SetOut(app.Stdout())
	root.SetErr(app.Stderr())
	return root.ExecuteContext(ctx)
}

func TestRestoreEagerModifiedDeletedAddedAndSubdirScope(t *testing.T) {
	fx := newEagerRestoreFixture(t, []fixtureFile{
		{rel: "README.md", content: []byte("hello base\n"), cache: true},
		{rel: "sub/a.txt", content: []byte("alpha\n"), cache: true},
		{rel: "sub/b.txt", content: []byte("beta\n"), cache: true},
		{rel: ".gitignore", content: []byte("*.log\n"), cache: true},
	})

	// Modify README.md, delete sub/a.txt, modify sub/b.txt, add sub/extra/new.txt and sub/ignored.log.
	if err := os.WriteFile(filepath.Join(fx.root, "README.md"), []byte("dirty readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fx.root, "sub", "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "sub", "b.txt"), []byte("dirty beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fx.root, "sub", "extra", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "sub", "extra", "deep", "new.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "sub", "ignored.log"), []byte("keep ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Restore only sub/ in JSON mode.
	out, err := fx.run(t, fx.root, "sub", "--json")
	if err != nil {
		t.Fatalf("restore sub --json failed: %v", err)
	}
	var resp struct {
		Restored []string `json:"restored"`
		Dropped  int      `json:"dropped"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("invalid JSON %q: %v", out, err)
	}
	if len(resp.Restored) != 1 || resp.Restored[0] != "/sub" || resp.Dropped != 3 {
		t.Fatalf("unexpected restore sub response: %+v", resp)
	}
	if fx.dialCalls.Load() != 0 {
		t.Fatalf("offline restore dialed server %d times", fx.dialCalls.Load())
	}

	// sub/a.txt and sub/b.txt restored; sub/extra pruned; sub/ignored.log preserved; README.md untouched.
	gotA, err := os.ReadFile(filepath.Join(fx.root, "sub", "a.txt"))
	if err != nil || string(gotA) != "alpha\n" {
		t.Fatalf("sub/a.txt = (%q, %v), want alpha", gotA, err)
	}
	gotB, err := os.ReadFile(filepath.Join(fx.root, "sub", "b.txt"))
	if err != nil || string(gotB) != "beta\n" {
		t.Fatalf("sub/b.txt = (%q, %v), want beta", gotB, err)
	}
	if _, err := os.Lstat(filepath.Join(fx.root, "sub", "extra")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sub/extra to be pruned, lstat err = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.root, "sub", "ignored.log")); err != nil {
		t.Fatalf("expected ignored file sub/ignored.log to remain, err = %v", err)
	}
	gotReadme, err := os.ReadFile(filepath.Join(fx.root, "README.md"))
	if err != nil || string(gotReadme) != "dirty readme\n" {
		t.Fatalf("README.md should remain dirty after sub restore, got (%q, %v)", gotReadme, err)
	}

	// Restore --all drops README.md and reports 1 edit in text output.
	textOut, err := fx.run(t, fx.root, "--all")
	if err != nil {
		t.Fatalf("restore --all failed: %v", err)
	}
	if !strings.Contains(textOut, "undid 1 local edit; it matches the base again") {
		t.Fatalf("unexpected text output: %q", textOut)
	}
	gotReadme, err = os.ReadFile(filepath.Join(fx.root, "README.md"))
	if err != nil || string(gotReadme) != "hello base\n" {
		t.Fatalf("README.md = (%q, %v), want hello base", gotReadme, err)
	}

	// Running --all again is a no-op.
	noopOut, err := fx.run(t, fx.root, "--all")
	if err != nil {
		t.Fatalf("second restore --all failed: %v", err)
	}
	if !strings.Contains(noopOut, "nothing to restore: no local edits") {
		t.Fatalf("unexpected no-op output: %q", noopOut)
	}

	// Stat cache should still contain restored entries and not the removed added file.
	sc := workspace.ReadStatCacheWithBase(fx.root, fx.base.Files)
	if _, ok := sc.Files["README.md"]; !ok {
		t.Fatalf("expected README.md in stat cache")
	}
	if _, ok := sc.Files["sub/extra/deep/new.txt"]; ok {
		t.Fatalf("removed added file should not remain in stat cache")
	}
}

func TestRestoreEagerExecModeAndSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX exec bits and symlinks are tested on Unix")
	}
	fx := newEagerRestoreFixture(t, []fixtureFile{
		{rel: "run.sh", content: []byte("#!/bin/sh\necho ok\n"), mode: 0o100755, cache: false}, // intentionally uncached to verify offline mode-only restore
		{rel: "plain.txt", content: []byte("plain\n"), mode: 0o100644, cache: true},
		{rel: "link.txt", content: []byte("plain.txt"), mode: 0o120000, cache: true},
	})

	// Flip exec bits on both files and retarget the symlink.
	if err := os.Chmod(filepath.Join(fx.root, "run.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(fx.root, "plain.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fx.root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("run.sh", filepath.Join(fx.root, "link.txt")); err != nil {
		t.Fatal(err)
	}

	out, err := fx.run(t, fx.root, "--all", "--json")
	if err != nil {
		t.Fatalf("restore --all failed: %v", err)
	}
	var resp struct {
		Dropped int `json:"dropped"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Dropped != 3 {
		t.Fatalf("dropped = %d, want 3", resp.Dropped)
	}
	if fx.dialCalls.Load() != 0 {
		t.Fatalf("expected offline restore (0 dials), got %d", fx.dialCalls.Load())
	}

	infoExec, err := os.Lstat(filepath.Join(fx.root, "run.sh"))
	if err != nil || infoExec.Mode().Perm()&0o111 == 0 {
		t.Fatalf("run.sh mode = %v (err=%v), want executable", infoExec, err)
	}
	infoPlain, err := os.Lstat(filepath.Join(fx.root, "plain.txt"))
	if err != nil || infoPlain.Mode().Perm()&0o111 != 0 {
		t.Fatalf("plain.txt mode = %v (err=%v), want non-executable", infoPlain, err)
	}
	linkTarget, err := os.Readlink(filepath.Join(fx.root, "link.txt"))
	if err != nil || linkTarget != "plain.txt" {
		t.Fatalf("link.txt target = (%q, %v), want plain.txt", linkTarget, err)
	}
}

func TestRestoreEagerTypeFlips(t *testing.T) {
	fx := newEagerRestoreFixture(t, []fixtureFile{
		{rel: "was_file", content: []byte("original file\n"), cache: true},
		{rel: "was_dir/inside.txt", content: []byte("inside dir\n"), cache: true},
		{rel: "was_dir2/inside2.txt", content: []byte("inside dir 2\n"), cache: true},
	})

	// 1. Replace base file "was_file" with a local directory containing files.
	if err := os.Remove(filepath.Join(fx.root, "was_file")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fx.root, "was_file", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "was_file", "nested", "extra.txt"), []byte("extra"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Replace base dir "was_dir" with a local regular file.
	if err := os.RemoveAll(filepath.Join(fx.root, "was_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "was_dir"), []byte("now a file"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Replace base dir "was_dir2" with a symlink pointing outside the workspace.
	outsideDir := t.TempDir()
	outsideKeep := filepath.Join(outsideDir, "keep.txt")
	if err := os.WriteFile(outsideKeep, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.RemoveAll(filepath.Join(fx.root, "was_dir2")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(fx.root, "was_dir2")); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := fx.run(t, fx.root, "--all"); err != nil {
		t.Fatalf("restore --all across type flips failed: %v", err)
	}

	gotFile, err := os.ReadFile(filepath.Join(fx.root, "was_file"))
	if err != nil || string(gotFile) != "original file\n" {
		t.Fatalf("was_file = (%q, %v), want original file", gotFile, err)
	}
	gotInside, err := os.ReadFile(filepath.Join(fx.root, "was_dir", "inside.txt"))
	if err != nil || string(gotInside) != "inside dir\n" {
		t.Fatalf("was_dir/inside.txt = (%q, %v), want inside dir", gotInside, err)
	}
	gotInside2, err := os.ReadFile(filepath.Join(fx.root, "was_dir2", "inside2.txt"))
	if err != nil || string(gotInside2) != "inside dir 2\n" {
		t.Fatalf("was_dir2/inside2.txt = (%q, %v), want inside dir 2", gotInside2, err)
	}
	gotOutside, err := os.ReadFile(outsideKeep)
	if err != nil || string(gotOutside) != "precious" {
		t.Fatalf("outside target modified/deleted: (%q, %v)", gotOutside, err)
	}
}

func TestRestoreEagerSecurityAndDoubleDotFilename(t *testing.T) {
	fx := newEagerRestoreFixture(t, []fixtureFile{
		{rel: "..foo", content: []byte("dotdot file\n"), cache: true},
		{rel: "safe.txt", content: []byte("safe\n"), cache: true},
	})

	// Modify ..foo and ensure it is allowed and restored (regression test for strings.HasPrefix(rel, "..")).
	if err := os.WriteFile(filepath.Join(fx.root, "..foo"), []byte("modified dotdot\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.run(t, fx.root, "..foo"); err != nil {
		t.Fatalf("restore ..foo failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(fx.root, "..foo"))
	if err != nil || string(got) != "dotdot file\n" {
		t.Fatalf("..foo = (%q, %v), want dotdot file", got, err)
	}

	// Reject traversal outside workspace and reserved .gs paths.
	for _, bad := range []string{"..", "../outside", ".gs", ".gs/slice.json", "sub/.gs/state.json"} {
		_, err := fx.run(t, fx.root, bad)
		if !clibase.IsUserErrorCode(err, "outside_workspace") {
			t.Fatalf("restore %q err = %v, want outside_workspace", bad, err)
		}
	}

	// Reject ancestor symlink escape without touching target outside workspace.
	if runtime.GOOS != "windows" {
		outsideDir := t.TempDir()
		secretPath := filepath.Join(outsideDir, "secret.txt")
		if err := os.WriteFile(secretPath, []byte("top secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(fx.root, "escape")); err != nil {
			t.Fatal(err)
		}
		_, err := fx.run(t, fx.root, "escape/secret.txt")
		if !clibase.IsUserErrorCode(err, "outside_workspace") {
			t.Fatalf("restore escape/secret.txt err = %v, want outside_workspace", err)
		}
		stillThere, readErr := os.ReadFile(secretPath)
		if readErr != nil || string(stillThere) != "top secret" {
			t.Fatalf("outside secret was touched: (%q, %v)", stillThere, readErr)
		}
	}
}

func TestRestoreEagerConflictsCleanup(t *testing.T) {
	fx := newEagerRestoreFixture(t, []fixtureFile{
		{rel: "a.txt", content: []byte("base a\n"), cache: true},
		{rel: "b.txt", content: []byte("base b\n"), cache: true},
	})
	conflictsPath := filepath.Join(fx.root, ".gs", "conflicts.json")
	initial := workspace.ConflictState{
		OldBaseCommitID: "c1",
		NewBaseCommitID: "c2",
		Conflicts: []workspace.Conflict{
			{Path: "/acme/app/a.txt", ConflictClass: "content"},
			{Path: "/acme/app/b.txt", ConflictClass: "content"},
		},
	}
	if err := workspace.WriteJSONFile(conflictsPath, initial, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "a.txt"), []byte("conflict markers a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "b.txt"), []byte("conflict markers b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Partial restore of a.txt prunes only a.txt from conflicts.json.
	if _, err := fx.run(t, fx.root, "a.txt"); err != nil {
		t.Fatalf("restore a.txt failed: %v", err)
	}
	var afterA workspace.ConflictState
	if err := workspace.ReadJSONFile(conflictsPath, &afterA); err != nil {
		t.Fatalf("expected conflicts.json to remain with b.txt, err = %v", err)
	}
	if len(afterA.Conflicts) != 1 || afterA.Conflicts[0].Path != "/acme/app/b.txt" {
		t.Fatalf("unexpected remaining conflicts after restoring a.txt: %+v", afterA.Conflicts)
	}

	// Partial restore of b.txt removes conflicts.json because it is now empty.
	if _, err := fx.run(t, fx.root, "b.txt"); err != nil {
		t.Fatalf("restore b.txt failed: %v", err)
	}
	if _, err := os.Stat(conflictsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected conflicts.json to be removed after last conflict restored, stat err = %v", err)
	}

	// Re-create conflicts.json (even with empty Conflicts list) and verify --all removes it.
	if err := workspace.WriteJSONFile(conflictsPath, workspace.ConflictState{OldBaseCommitID: "c1", NewBaseCommitID: "c2"}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.run(t, fx.root, "--all"); err != nil {
		t.Fatalf("restore --all failed: %v", err)
	}
	if _, err := os.Stat(conflictsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected conflicts.json to be removed on --all, stat err = %v", err)
	}
}

type fakeRestoreRepoServer struct {
	corev1.UnimplementedRepositoryServiceServer
	files          map[string][]byte
	failReadFiles  bool
	readFilesCalls atomic.Int32
	readFileCalls  atomic.Int32
}

func (s *fakeRestoreRepoServer) ReadFiles(_ context.Context, req *corev1.ReadFilesRequest) (*corev1.ReadFilesResponse, error) {
	s.readFilesCalls.Add(1)
	if s.failReadFiles {
		return nil, grpcstatus.Error(codes.Unimplemented, "ReadFiles disabled")
	}
	out := make([]*corev1.ReadFilesEntry, 0, len(req.GetPaths()))
	for _, p := range req.GetPaths() {
		data, ok := s.files[p]
		if !ok {
			continue
		}
		out = append(out, &corev1.ReadFilesEntry{
			Path:        p,
			Data:        data,
			ContentHash: objectid.RawContentHash(data),
		})
	}
	return &corev1.ReadFilesResponse{Files: out}, nil
}

func (s *fakeRestoreRepoServer) ReadFile(_ context.Context, req *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	s.readFileCalls.Add(1)
	data, ok := s.files[req.GetPath()]
	if !ok {
		return nil, grpcstatus.Error(codes.NotFound, "missing")
	}
	return &corev1.ReadFileResponse{
		Data:        data,
		ContentHash: objectid.RawContentHash(data),
	}, nil
}

type fakeRestoreBlobServer struct {
	corev1.UnimplementedBlobServiceServer
	blobs          map[string][]byte
	failBlobStream bool
	streamCalls    atomic.Int32
}

func (s *fakeRestoreBlobServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.streamCalls.Add(1)
	if s.failBlobStream {
		return grpcstatus.Error(codes.Unimplemented, "ReadBlobStream disabled")
	}
	data, ok := s.blobs[req.GetContentHash()]
	if !ok {
		return grpcstatus.Error(codes.NotFound, "blob missing")
	}
	if len(data) > 0 {
		if err := stream.Send(&corev1.ReadBlobChunk{Data: data}); err != nil {
			return err
		}
	}
	return nil
}

func startFakeRestoreGRPCServer(t *testing.T, repo *fakeRestoreRepoServer, blob *fakeRestoreBlobServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(srv, repo)
	corev1.RegisterBlobServiceServer(srv, blob)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestRestoreEagerCacheMissFetchesFromServerAndFallbacks(t *testing.T) {
	baseA := []byte("remote content a\n")
	baseB := []byte("remote content b\n")
	baseEmpty := []byte{}

	t.Run("batch transfer.Manager fetch on cache miss", func(t *testing.T) {
		fx := newEagerRestoreFixture(t, []fixtureFile{
			{rel: "a.txt", content: baseA, cache: false},
			{rel: "empty.txt", content: baseEmpty, cache: false},
		})
		repo := &fakeRestoreRepoServer{
			files: map[string][]byte{
				"/acme/app/a.txt":     baseA,
				"/acme/app/empty.txt": baseEmpty,
			},
		}
		blob := &fakeRestoreBlobServer{blobs: map[string][]byte{}}
		addr := startFakeRestoreGRPCServer(t, repo, blob)
		fx.dialServer = func(ctx context.Context, _ string) (*grpc.ClientConn, error) {
			fx.dialCalls.Add(1)
			return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		}

		if err := os.WriteFile(filepath.Join(fx.root, "a.txt"), []byte("dirty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fx.root, "empty.txt"), []byte("not empty\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := fx.run(t, fx.root, "--all"); err != nil {
			t.Fatalf("restore --all with cache miss failed: %v", err)
		}
		if fx.dialCalls.Load() != 1 {
			t.Fatalf("dialCalls = %d, want 1", fx.dialCalls.Load())
		}
		if repo.readFilesCalls.Load() == 0 {
			t.Fatalf("expected ReadFiles batch call")
		}
		gotA, _ := os.ReadFile(filepath.Join(fx.root, "a.txt"))
		if string(gotA) != string(baseA) {
			t.Fatalf("a.txt = %q, want %q", gotA, baseA)
		}
		gotEmpty, _ := os.ReadFile(filepath.Join(fx.root, "empty.txt"))
		if len(gotEmpty) != 0 {
			t.Fatalf("empty.txt = %q, want empty", gotEmpty)
		}
	})

	t.Run("fallback to ReadBlobStream when ReadFiles fails", func(t *testing.T) {
		fx := newEagerRestoreFixture(t, []fixtureFile{
			{rel: "b.txt", content: baseB, cache: false},
		})
		repo := &fakeRestoreRepoServer{
			files:         map[string][]byte{},
			failReadFiles: true,
		}
		blob := &fakeRestoreBlobServer{
			blobs: map[string][]byte{objectid.RawContentHash(baseB): baseB},
		}
		addr := startFakeRestoreGRPCServer(t, repo, blob)
		fx.dialServer = func(ctx context.Context, _ string) (*grpc.ClientConn, error) {
			fx.dialCalls.Add(1)
			return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		}

		if err := os.Remove(filepath.Join(fx.root, "b.txt")); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.run(t, fx.root, "b.txt"); err != nil {
			t.Fatalf("restore b.txt via ReadBlobStream fallback failed: %v", err)
		}
		if blob.streamCalls.Load() == 0 {
			t.Fatalf("expected ReadBlobStream fallback call")
		}
		gotB, err := os.ReadFile(filepath.Join(fx.root, "b.txt"))
		if err != nil || string(gotB) != string(baseB) {
			t.Fatalf("b.txt = (%q, %v), want %q", gotB, err, baseB)
		}
	})

	t.Run("fallback to ReadFile with SHA-256 verification", func(t *testing.T) {
		fx := newEagerRestoreFixture(t, []fixtureFile{
			{rel: "b.txt", content: baseB, cache: false},
		})
		repo := &fakeRestoreRepoServer{
			files:         map[string][]byte{"/acme/app/b.txt": baseB},
			failReadFiles: true,
		}
		blob := &fakeRestoreBlobServer{
			blobs:          map[string][]byte{objectid.RawContentHash(baseB): baseB},
			failBlobStream: true,
		}
		addr := startFakeRestoreGRPCServer(t, repo, blob)
		fx.dialServer = func(ctx context.Context, _ string) (*grpc.ClientConn, error) {
			fx.dialCalls.Add(1)
			return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		}

		if err := os.Remove(filepath.Join(fx.root, "b.txt")); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.run(t, fx.root, "b.txt"); err != nil {
			t.Fatalf("restore b.txt via ReadFile fallback failed: %v", err)
		}
		if repo.readFileCalls.Load() == 0 {
			t.Fatalf("expected ReadFile fallback call")
		}
		gotB, err := os.ReadFile(filepath.Join(fx.root, "b.txt"))
		if err != nil || string(gotB) != string(baseB) {
			t.Fatalf("b.txt = (%q, %v), want %q", gotB, err, baseB)
		}
	})
}

func TestRestoreEagerFromSubdirectory(t *testing.T) {
	fx := newEagerRestoreFixture(t, []fixtureFile{
		{rel: "dir/nested.txt", content: []byte("nested base\n"), cache: true},
		{rel: "root.txt", content: []byte("root base\n"), cache: true},
	})
	if err := os.WriteFile(filepath.Join(fx.root, "dir", "nested.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "root.txt"), []byte("edited root\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := fx.run(t, filepath.Join(fx.root, "dir"), "nested.txt", "--json")
	if err != nil {
		t.Fatalf("restore from subdir failed: %v", err)
	}
	var resp struct {
		Restored []string `json:"restored"`
		Dropped  int      `json:"dropped"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Restored) != 1 || resp.Restored[0] != "/dir/nested.txt" || resp.Dropped != 1 {
		t.Fatalf("unexpected subdir restore response: %+v", resp)
	}
	gotNested, _ := os.ReadFile(filepath.Join(fx.root, "dir", "nested.txt"))
	if string(gotNested) != "nested base\n" {
		t.Fatalf("dir/nested.txt = %q, want nested base", gotNested)
	}
	gotRoot, _ := os.ReadFile(filepath.Join(fx.root, "root.txt"))
	if string(gotRoot) != "edited root\n" {
		t.Fatalf("root.txt should remain edited, got %q", gotRoot)
	}
}

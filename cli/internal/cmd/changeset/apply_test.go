package changeset

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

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

type fakeApplyServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedBlobServiceServer
	corev1.UnimplementedRepositoryServiceServer

	changesets map[string]*corev1.Changeset
	blobs      map[string][]byte
	repoFiles  map[string]map[string][]byte // commitID -> depotPath -> bytes
}

func newFakeApplyServer() *fakeApplyServer {
	return &fakeApplyServer{
		changesets: map[string]*corev1.Changeset{},
		blobs:      map[string][]byte{},
		repoFiles:  map[string]map[string][]byte{},
	}
}

func (f *fakeApplyServer) putBlob(data []byte) string {
	h := objectid.RawContentHash(data)
	f.blobs[h] = append([]byte(nil), data...)
	return h
}

func (f *fakeApplyServer) putRepoFile(commitID, depotPath string, data []byte) string {
	if f.repoFiles[commitID] == nil {
		f.repoFiles[commitID] = map[string][]byte{}
	}
	f.repoFiles[commitID][depotPath] = append([]byte(nil), data...)
	return f.putBlob(data)
}

func (f *fakeApplyServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	cs, ok := f.changesets[req.GetChangesetId()]
	if !ok {
		return nil, grpcstatus.Error(codes.NotFound, "changeset not found")
	}
	return cs, nil
}

func (f *fakeApplyServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	data, ok := f.blobs[req.GetContentHash()]
	if !ok {
		return grpcstatus.Error(codes.NotFound, "blob not found")
	}
	return stream.Send(&corev1.ReadBlobChunk{
		Data:        data,
		Offset:      0,
		ContentHash: req.GetContentHash(),
	})
}

func (f *fakeApplyServer) ReadFile(_ context.Context, req *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	files := f.repoFiles[req.GetCommitId()]
	if files == nil {
		return nil, grpcstatus.Error(codes.NotFound, "commit not found")
	}
	data, ok := files[req.GetPath()]
	if !ok {
		return nil, grpcstatus.Error(codes.NotFound, "file not found")
	}
	return &corev1.ReadFileResponse{
		Data:        data,
		ContentHash: objectid.RawContentHash(data),
	}, nil
}

type fakeApplySession struct {
	clibase.Session
	ctx  context.Context
	conn *grpc.ClientConn
	cfg  workspace.UserConfig
}

func (s *fakeApplySession) Ctx() context.Context         { return s.ctx }
func (s *fakeApplySession) Conn() *grpc.ClientConn       { return s.conn }
func (s *fakeApplySession) Config() workspace.UserConfig { return s.cfg }
func (s *fakeApplySession) Auth() corev1.AuthServiceClient {
	return corev1.NewAuthServiceClient(s.conn)
}
func (s *fakeApplySession) Slice() corev1.SliceServiceClient {
	return corev1.NewSliceServiceClient(s.conn)
}
func (s *fakeApplySession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *fakeApplySession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *fakeApplySession) Blob() corev1.BlobServiceClient {
	return corev1.NewBlobServiceClient(s.conn)
}
func (s *fakeApplySession) Check() corev1.CheckServiceClient {
	return corev1.NewCheckServiceClient(s.conn)
}
func (s *fakeApplySession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *fakeApplySession) ResolveSliceRef(raw string, _ bool) (*corev1.SliceRef, error) {
	parts := strings.SplitN(strings.TrimPrefix(raw, "/"), "/", 2)
	if len(parts) != 2 {
		return nil, clibase.UserError("invalid_slice", "invalid slice", "")
	}
	return &corev1.SliceRef{Account: parts[0], Slice: parts[1]}, nil
}
func (s *fakeApplySession) GetChangeset(id string) (*corev1.Changeset, error) {
	return s.Changeset().GetChangeset(s.ctx, &corev1.GetChangesetRequest{ChangesetId: id})
}

type applyWorkspaceApp struct {
	*stubApp
	ws workspace.Config
}

func (a *applyWorkspaceApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return a.ws, nil
}

func setupApplyHarness(t *testing.T, ws workspace.Config, srvImpl *fakeApplyServer) (*applyWorkspaceApp, Deps, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(srv, srvImpl)
	corev1.RegisterBlobServiceServer(srv, srvImpl)
	corev1.RegisterRepositoryServiceServer(srv, srvImpl)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	root := t.TempDir()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	cache, err := clientcache.New(filepath.Join(home, "cache"))
	if err != nil {
		t.Fatal(err)
	}

	app := &applyWorkspaceApp{
		stubApp: &stubApp{
			stdin:  strings.NewReader(""),
			stdout: &bytes.Buffer{},
			stderr: &bytes.Buffer{},
			cwd:    root,
			home:   home,
		},
		ws: ws,
	}
	deps := Deps{
		WorkspaceRoot: func() (string, error) { return root, nil },
		ObjectCache:   func() (*clientcache.ObjectCache, error) { return cache, nil },
		ReadBaseSnapshot: func() (workspace.BaseSnapshot, error) {
			return workspace.BaseSnapshot{CommitID: ws.BaseCommitID, Files: map[string]workspace.BaseSnapshotFile{}}, nil
		},
		WithChangesetSession: func(ctx context.Context, requestedID string, fn func(s clibase.Session, target Target) error) error {
			sess := &fakeApplySession{ctx: ctx, conn: conn}
			return fn(sess, Target{
				Workspace:    ws,
				HasWorkspace: true,
				ChangesetID:  requestedID,
			})
		},
	}
	return app, deps, root
}

func TestCSApplyFlatAndNestedSliceRootMappingAndModes(t *testing.T) {
	srv := newFakeApplyServer()
	baseOld := srv.putRepoFile("sha256:base1", "/gitslice/src/old.txt", []byte("old content\n"))
	newGoHash := srv.putBlob([]byte("package cli\n"))
	scriptHash := srv.putBlob([]byte("#!/bin/sh\necho ok\n"))
	linkHash := srv.putBlob([]byte("cli/foo.go"))
	renamedHash := srv.putBlob([]byte("renamed body\n"))
	renameSrcHash := srv.putRepoFile("sha256:base1", "/gitslice/src/src.txt", []byte("orig\n"))
	copySrcHash := srv.putRepoFile("sha256:base1", "/gitslice/src/copy_src.txt", []byte("copied\n"))

	srv.changesets["cs_apply_1"] = &corev1.Changeset{
		Id:                "cs_apply_1",
		AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
		BaseCommitId:      "sha256:base1",
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_1",
			Number:       1,
			BaseCommitId: "sha256:base1",
			PathBases: []*corev1.PathBase{
				{Path: "/gitslice/src/old.txt", Exists: true, ContentHash: baseOld, Mode: 0o100644},
				{Path: "/gitslice/src/src.txt", Exists: true, ContentHash: renameSrcHash, Mode: 0o100644},
				{Path: "/gitslice/src/copy_src.txt", Exists: true, ContentHash: copySrcHash, Mode: 0o100644},
			},
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/gitslice/src/cli/foo.go", ContentHash: newGoHash, Mode: 0o100644},
				{Op: "add", Path: "//gitslice/src/scripts/run.sh", ContentHash: scriptHash, Mode: 0o100755},
				{Op: "upsert", Path: "/gitslice/src/link_foo.go", ContentHash: linkHash, Mode: 0o120000},
				{Op: "delete", Path: "/gitslice/src/old.txt"},
				{Op: "mkdir", Path: "/gitslice/src/empty_dir"},
				{Op: "rename", OldPath: "/gitslice/src/src.txt", Path: "/gitslice/src/dst.txt", ContentHash: renamedHash, Mode: 0o100644},
				{Op: "copy", OldPath: "/gitslice/src/copy_src.txt", Path: "/gitslice/src/copy_dst.txt"},
			},
		}},
	}

	ws := workspace.Config{
		Account:       "gitslice",
		Slice:         "gitslice",
		IncludedPaths: []string{"/gitslice/src"},
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/gitslice/src",
		BaseCommitID:  "sha256:base1",
	}
	app, deps, root := setupApplyHarness(t, ws, srv)

	// Seed pre-existing files on disk matching base.
	if err := os.WriteFile(filepath.Join(root, "old.txt"), []byte("old content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src.txt"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "copy_src.txt"), []byte("copied\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RunChangesetApply(app, deps, context.Background(), clibase.Options{Format: "json"}, "cs_apply_1", "", nil, false); err != nil {
		t.Fatalf("RunChangesetApply failed: %v", err)
	}

	var out ApplyOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal ApplyOutput: %v\n%s", err, app.stdout.String())
	}
	if out.ChangesetID != "cs_apply_1" || out.PatchsetID != "ps_1" {
		t.Fatalf("unexpected ids: %+v", out)
	}

	// Verify flat mapping: /gitslice/src/cli/foo.go -> <root>/cli/foo.go
	gotGo, err := os.ReadFile(filepath.Join(root, "cli", "foo.go"))
	if err != nil || string(gotGo) != "package cli\n" {
		t.Fatalf("cli/foo.go = %q, %v", string(gotGo), err)
	}
	// Verify executable mode on scripts/run.sh.
	scriptInfo, err := os.Stat(filepath.Join(root, "scripts", "run.sh"))
	if err != nil {
		t.Fatalf("stat scripts/run.sh: %v", err)
	}
	if runtime.GOOS != "windows" && scriptInfo.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable bit on scripts/run.sh, got mode %o", scriptInfo.Mode().Perm())
	}
	// Verify safe relative symlink.
	if runtime.GOOS != "windows" {
		linkTarget, lerr := os.Readlink(filepath.Join(root, "link_foo.go"))
		if lerr != nil || linkTarget != "cli/foo.go" {
			t.Fatalf("link_foo.go symlink = %q, %v; want cli/foo.go", linkTarget, lerr)
		}
	}
	// Verify delete and rename source removal.
	if _, err := os.Stat(filepath.Join(root, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected old.txt to be deleted, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "src.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected src.txt to be deleted after rename, err=%v", err)
	}
	gotDst, err := os.ReadFile(filepath.Join(root, "dst.txt"))
	if err != nil || string(gotDst) != "renamed body\n" {
		t.Fatalf("dst.txt = %q, %v", string(gotDst), err)
	}
	// Verify copy preserved source and created destination.
	gotCopy, err := os.ReadFile(filepath.Join(root, "copy_dst.txt"))
	if err != nil || string(gotCopy) != "copied\n" {
		t.Fatalf("copy_dst.txt = %q, %v", string(gotCopy), err)
	}
	// Verify mkdir.
	dirInfo, err := os.Stat(filepath.Join(root, "empty_dir"))
	if err != nil || !dirInfo.IsDir() {
		t.Fatalf("expected empty_dir to exist as directory, err=%v", err)
	}

	// Verify nested / multi-path workspace mapping.
	nestedSrv := newFakeApplyServer()
	aHash := nestedSrv.putBlob([]byte("app\n"))
	bHash := nestedSrv.putBlob([]byte("lib\n"))
	nestedSrv.changesets["cs_nested"] = &corev1.Changeset{
		Id:                "cs_nested",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "multi"},
		CurrentPatchsetId: "ps_n1",
		Patchsets: []*corev1.Patchset{{
			Id:     "ps_n1",
			Number: 1,
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/app/a.go", ContentHash: aHash, Mode: 0o100644},
				{Op: "upsert", Path: "/acme/lib/b.go", ContentHash: bHash, Mode: 0o100644},
			},
		}},
	}
	nestedWS := workspace.Config{
		Account:       "acme",
		Slice:         "multi",
		IncludedPaths: []string{"/acme/app", "/acme/lib"},
		Layout:        workspace.LayoutNested,
	}
	nestedApp, nestedDeps, nestedRoot := setupApplyHarness(t, nestedWS, nestedSrv)
	if err := RunChangesetApply(nestedApp, nestedDeps, context.Background(), clibase.Options{}, "cs_nested", "", nil, false); err != nil {
		t.Fatalf("nested apply failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(nestedRoot, "acme", "app", "a.go")); err != nil || string(data) != "app\n" {
		t.Fatalf("acme/app/a.go = %q, %v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(nestedRoot, "acme", "lib", "b.go")); err != nil || string(data) != "lib\n" {
		t.Fatalf("acme/lib/b.go = %q, %v", string(data), err)
	}
}

func TestCSApplyExcludeFilters(t *testing.T) {
	srv := newFakeApplyServer()
	keepHash := srv.putBlob([]byte("keep\n"))
	skipHash := srv.putBlob([]byte("skip\n"))
	outSliceHash := srv.putBlob([]byte("web\n"))
	srv.changesets["cs_excl"] = &corev1.Changeset{
		Id:                "cs_excl",
		AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "home"},
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id:     "ps_1",
			Number: 1,
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/gitslice/src/keep.go", ContentHash: keepHash, Mode: 0o100644},
				{Op: "upsert", Path: "/gitslice/src/scratch/notes.tmp", ContentHash: skipHash, Mode: 0o100644},
				{Op: "upsert", Path: "/gitslice/web/app.ts", ContentHash: outSliceHash, Mode: 0o100644},
			},
		}},
	}
	ws := workspace.Config{
		Account:       "gitslice",
		Slice:         "gitslice",
		IncludedPaths: []string{"/gitslice/src"},
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/gitslice/src",
	}
	app, deps, root := setupApplyHarness(t, ws, srv)

	// Invalid glob returns invalid_exclude.
	if err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_excl", "", []string{"[unclosed"}, false); !clibase.IsUserErrorCode(err, "invalid_exclude") {
		t.Fatalf("expected invalid_exclude, got %v", err)
	}

	// Repeatable --exclude filters both relative workspace globs and out-of-slice depot paths.
	if err := RunChangesetApply(app, deps, context.Background(), clibase.Options{Format: "json"}, "cs_excl", "", []string{"scratch/**", "/gitslice/web/**"}, false); err != nil {
		t.Fatalf("RunChangesetApply with --exclude failed: %v", err)
	}
	var out ApplyOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.AppliedPaths, []string{"/gitslice/src/keep.go"}) {
		t.Fatalf("applied_paths = %v", out.AppliedPaths)
	}
	if !reflect.DeepEqual(out.ExcludedPaths, []string{"/gitslice/src/scratch/notes.tmp", "/gitslice/web/app.ts"}) {
		t.Fatalf("excluded_paths = %v", out.ExcludedPaths)
	}
	if _, err := os.Stat(filepath.Join(root, "keep.go")); err != nil {
		t.Fatalf("expected keep.go to be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "scratch", "notes.tmp")); !os.IsNotExist(err) {
		t.Fatalf("excluded file scratch/notes.tmp should not exist")
	}
}

func TestCSApplyRejectsPathTraversalOutOfSliceAndReservedPaths(t *testing.T) {
	cases := []struct {
		name     string
		badPath  string
		wantCode string
		exclude  []string
	}{
		{name: "parent traversal out of slice", badPath: "/gitslice/src/../../etc/passwd", wantCode: "invalid_path"},
		{name: "interior dotdot segment", badPath: "/gitslice/src/sub/../evil.go", wantCode: "invalid_path"},
		{name: "relative dotdot", badPath: "../escape.txt", wantCode: "invalid_path"},
		{name: "backslash separator", badPath: `/gitslice/src/a\..\b.go`, wantCode: "invalid_path"},
		{name: "nul byte", badPath: "/gitslice/src/a\x00b.go", wantCode: "invalid_path"},
		{name: "reserved .gs metadata", badPath: "/gitslice/src/.gs/slice.json", wantCode: "reserved_path"},
		{name: "nested reserved .gs", badPath: "/gitslice/src/sub/.gs/state.json", wantCode: "reserved_path"},
		{name: "slice root itself", badPath: "/gitslice/src", wantCode: "invalid_path"},
		{name: "out of slice path", badPath: "/other/repo/secret.txt", wantCode: "outside_slice"},
		{name: "traversal rejected even with wildcard exclude", badPath: "/gitslice/src/../../etc/passwd", wantCode: "invalid_path", exclude: []string{"**"}},
		{name: "reserved .gs rejected even with wildcard exclude", badPath: "/gitslice/src/.gs/slice.json", wantCode: "reserved_path", exclude: []string{"**"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeApplyServer()
			okHash := srv.putBlob([]byte("should not be written\n"))
			badHash := srv.putBlob([]byte("evil\n"))
			srv.changesets["cs_bad"] = &corev1.Changeset{
				Id:                "cs_bad",
				AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
				CurrentPatchsetId: "ps_bad",
				Patchsets: []*corev1.Patchset{{
					Id:     "ps_bad",
					Number: 1,
					FileEdits: []*corev1.FileEdit{
						// Valid edit listed BEFORE bad edit to assert atomic pre-flight check.
						{Op: "upsert", Path: "/gitslice/src/good.txt", ContentHash: okHash, Mode: 0o100644},
						{Op: "upsert", Path: tc.badPath, ContentHash: badHash, Mode: 0o100644},
					},
				}},
			}
			ws := workspace.Config{
				Account:       "gitslice",
				Slice:         "gitslice",
				IncludedPaths: []string{"/gitslice/src"},
				Layout:        workspace.LayoutFlat,
				RootPrefix:    "/gitslice/src",
			}
			app, deps, root := setupApplyHarness(t, ws, srv)

			err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_bad", "", tc.exclude, false)
			if !clibase.IsUserErrorCode(err, tc.wantCode) {
				t.Fatalf("expected error code %q for %q, got %v", tc.wantCode, tc.badPath, err)
			}
			// Atomic pre-flight: good.txt must NOT have been written.
			if _, statErr := os.Stat(filepath.Join(root, "good.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("good.txt was written despite rejected path %q", tc.badPath)
			}
		})
	}
}

func TestCSApplyStrictConflictAndThreeWayMerge(t *testing.T) {
	srv := newFakeApplyServer()
	baseContent := []byte("line1\nline2\nline3\n")
	theirContent := []byte("line1\nline2\nline3-theirs\n")
	baseHash := srv.putRepoFile("sha256:base1", "/gitslice/src/doc.txt", baseContent)
	theirHash := srv.putBlob(theirContent)
	cleanHash := srv.putBlob([]byte("brand new\n"))

	srv.changesets["cs_3way"] = &corev1.Changeset{
		Id:                "cs_3way",
		AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
		BaseCommitId:      "sha256:base1",
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_1",
			Number:       1,
			BaseCommitId: "sha256:base1",
			PathBases: []*corev1.PathBase{
				{Path: "/gitslice/src/doc.txt", Exists: true, ContentHash: baseHash, Mode: 0o100644},
			},
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/gitslice/src/new.txt", ContentHash: cleanHash, Mode: 0o100644},
				{Op: "upsert", Path: "/gitslice/src/doc.txt", ContentHash: theirHash, Mode: 0o100644},
			},
		}},
	}
	ws := workspace.Config{
		Account:       "gitslice",
		Slice:         "gitslice",
		IncludedPaths: []string{"/gitslice/src"},
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/gitslice/src",
		BaseCommitID:  "sha256:base1",
	}
	app, deps, root := setupApplyHarness(t, ws, srv)

	// Disjoint local edit on line1 while changeset edited line3.
	localDisjoint := []byte("line1-local\nline2\nline3\n")
	if err := os.WriteFile(filepath.Join(root, "doc.txt"), localDisjoint, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Without --3way, apply refuses and leaves workspace untouched.
	err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_3way", "", nil, false)
	if !clibase.IsUserErrorCode(err, "apply_conflict") {
		t.Fatalf("expected apply_conflict without --3way, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(statErr) {
		t.Fatal("new.txt should not have been written on strict conflict")
	}

	// 2. With --3way, disjoint edits merge cleanly.
	app.stdout.Reset()
	if err := RunChangesetApply(app, deps, context.Background(), clibase.Options{Format: "json"}, "cs_3way", "", nil, true); err != nil {
		t.Fatalf("--3way clean merge failed: %v", err)
	}
	var mergeOut ApplyOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &mergeOut); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mergeOut.MergedPaths, []string{"/gitslice/src/doc.txt"}) {
		t.Fatalf("merged_paths = %v", mergeOut.MergedPaths)
	}
	gotMerged, err := os.ReadFile(filepath.Join(root, "doc.txt"))
	if err != nil || string(gotMerged) != "line1-local\nline2\nline3-theirs\n" {
		t.Fatalf("merged doc.txt = %q, %v", string(gotMerged), err)
	}

	// 3. Overlapping edit with --3way writes conflict markers and returns apply_conflicts.
	if err := os.WriteFile(filepath.Join(root, "doc.txt"), []byte("line1\nline2\nline3-local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app.stdout.Reset()
	err = RunChangesetApply(app, deps, context.Background(), clibase.Options{Format: "json"}, "cs_3way", "", nil, true)
	if !clibase.IsUserErrorCode(err, "apply_conflicts") {
		t.Fatalf("expected apply_conflicts on overlapping --3way, got %v", err)
	}
	var conflictOut ApplyOutput
	if uerr := json.Unmarshal(app.stdout.Bytes(), &conflictOut); uerr != nil {
		t.Fatalf("unmarshal conflict json: %v\n%s", uerr, app.stdout.String())
	}
	if !reflect.DeepEqual(conflictOut.ConflictPaths, []string{"/gitslice/src/doc.txt"}) {
		t.Fatalf("conflict_paths = %v", conflictOut.ConflictPaths)
	}
	marked, err := os.ReadFile(filepath.Join(root, "doc.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(marked)
	for _, marker := range []string{"<<<<<<< local", "line3-local", "||||||| base", "=======", "line3-theirs", ">>>>>>> changeset"} {
		if !strings.Contains(text, marker) {
			t.Fatalf("conflict file missing %q:\n%s", marker, text)
		}
	}
}

func TestCSApplyRejectsSymlinkAncestorEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix")
	}
	srv := newFakeApplyServer()
	h := srv.putBlob([]byte("pwned\n"))
	srv.changesets["cs_sym"] = &corev1.Changeset{
		Id:                "cs_sym",
		AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id:     "ps_1",
			Number: 1,
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/gitslice/src/linkdir/out.txt", ContentHash: h, Mode: 0o100644},
			},
		}},
	}
	ws := workspace.Config{
		Account:       "gitslice",
		Slice:         "gitslice",
		IncludedPaths: []string{"/gitslice/src"},
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/gitslice/src",
	}
	app, deps, root := setupApplyHarness(t, ws, srv)

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_sym", "", nil, false)
	if err == nil {
		t.Fatal("expected symlink ancestor escape to be rejected")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "out.txt")); !os.IsNotExist(statErr) {
		t.Fatal("file was written outside workspace through symlink directory")
	}
}

func TestCSApplyModeOnlyModifyDeleteAndPatchsetSelection(t *testing.T) {
	srv := newFakeApplyServer()
	sameBytes := []byte("#!/bin/sh\necho hi\n")
	sameHash := srv.putRepoFile("sha256:base1", "/gitslice/src/tool.sh", sameBytes)
	delBaseHash := srv.putRepoFile("sha256:base1", "/gitslice/src/drop.txt", []byte("orig\n"))
	v1Hash := srv.putBlob([]byte("v1\n"))
	v2Hash := srv.putBlob([]byte("v2\n"))

	srv.changesets["cs_edge"] = &corev1.Changeset{
		Id:                "cs_edge",
		AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
		BaseCommitId:      "sha256:base1",
		CurrentPatchsetId: "ps_2",
		Patchsets: []*corev1.Patchset{
			{
				Id:           "ps_1",
				Number:       1,
				BaseCommitId: "sha256:base1",
				FileEdits: []*corev1.FileEdit{
					{Op: "upsert", Path: "/gitslice/src/ver.txt", ContentHash: v1Hash, Mode: 0o100644},
				},
			},
			{
				Id:           "ps_2",
				Number:       2,
				BaseCommitId: "sha256:base1",
				PathBases: []*corev1.PathBase{
					{Path: "/gitslice/src/tool.sh", Exists: true, ContentHash: sameHash, Mode: 0o100644},
					{Path: "/gitslice/src/drop.txt", Exists: true, ContentHash: delBaseHash, Mode: 0o100644},
				},
				FileEdits: []*corev1.FileEdit{
					{Op: "upsert", Path: "/gitslice/src/tool.sh", ContentHash: sameHash, Mode: 0o100755},
					{Op: "delete", Path: "/gitslice/src/drop.txt"},
					{Op: "upsert", Path: "/gitslice/src/ver.txt", ContentHash: v2Hash, Mode: 0o100644},
				},
			},
		},
	}

	ws := workspace.Config{
		Account:       "gitslice",
		Slice:         "gitslice",
		IncludedPaths: []string{"/gitslice/src"},
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/gitslice/src",
		BaseCommitID:  "sha256:base1",
	}
	app, deps, root := setupApplyHarness(t, ws, srv)

	// 1. Apply specific older patchset via --patchset v1.
	if err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_edge", "v1", nil, false); err != nil {
		t.Fatalf("apply --patchset v1 failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "ver.txt")); err != nil || string(data) != "v1\n" {
		t.Fatalf("ver.txt = %q, %v; want v1\\n", string(data), err)
	}
	if err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_edge", "99", nil, false); !clibase.IsUserErrorCode(err, "patchset_not_found") {
		t.Fatalf("expected patchset_not_found, got %v", err)
	}

	// Remove ver.txt so ps_2 can apply cleanly to ver.txt.
	_ = os.Remove(filepath.Join(root, "ver.txt"))

	// Seed tool.sh (0644) and locally modified drop.txt (diverged from base).
	if err := os.WriteFile(filepath.Join(root, "tool.sh"), sameBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "drop.txt"), []byte("locally edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Without --3way, modify/delete conflict fails before changing tool.sh mode.
	if err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_edge", "", nil, false); !clibase.IsUserErrorCode(err, "apply_conflict") {
		t.Fatalf("expected apply_conflict for modify/delete, got %v", err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Join(root, "tool.sh")); err != nil || info.Mode().Perm()&0o111 != 0 {
			t.Fatalf("tool.sh mode should not have changed on strict failure: %v %v", info, err)
		}
	}

	// 3. With --3way, mode-only change applies on tool.sh and modify/delete writes conflict markers on drop.txt.
	err := RunChangesetApply(app, deps, context.Background(), clibase.Options{}, "cs_edge", "", nil, true)
	if !clibase.IsUserErrorCode(err, "apply_conflicts") {
		t.Fatalf("expected apply_conflicts for --3way modify/delete, got %v", err)
	}
	if runtime.GOOS != "windows" {
		if info, serr := os.Stat(filepath.Join(root, "tool.sh")); serr != nil || info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected tool.sh to become executable, got %v %v", info, serr)
		}
	}
	dropData, err := os.ReadFile(filepath.Join(root, "drop.txt"))
	if err != nil || !strings.Contains(string(dropData), "<<<<<<< local") || !strings.Contains(string(dropData), "deleted in changeset") {
		t.Fatalf("drop.txt missing modify/delete conflict markers:\n%s", string(dropData))
	}
}

func TestCSApplyCommandFlagsAndCreateOverlapCompactVerbose(t *testing.T) {
	app := newStubApp()
	opts := &clibase.Options{Format: "text"}
	csCmd := NewCSCommand(app, opts, Deps{})
	applyCmd, _, err := csCmd.Find([]string{"apply"})
	if err != nil || applyCmd == nil || applyCmd.Name() != "apply" {
		t.Fatalf("expected cs apply subcommand, got %v err=%v", applyCmd, err)
	}
	for _, flag := range []string{"exclude", "3way", "patchset"} {
		if applyCmd.Flags().Lookup(flag) == nil {
			t.Fatalf("cs apply missing --%s flag", flag)
		}
	}

	warnings := []OverlapWarningOutput{
		{
			Kind:         "changeset",
			ID:           "cs_111111111111",
			Owner:        "bob",
			MatchedPaths: []string{"/acme/app/a.go"},
			Summary:      `warning: 1 path (/acme/app/a.go) overlap open changeset 1111111111 by bob: "One"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_111111111111",
			Owner:        "bob",
			MatchedPaths: []string{"/acme/app/a.go"},
			Summary:      `warning: 1 path (/acme/app/a.go) overlap open changeset 1111111111 by bob: "One"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_222222222222",
			Owner:        "carol",
			MatchedPaths: []string{"/acme/app/a.go", "/acme/app/b.go"},
			Summary:      `warning: 2 paths (/acme/app/a.go, /acme/app/b.go) overlap open changeset 2222222222 by carol: "Two"`,
		},
	}
	var compactBuf bytes.Buffer
	printOverlapWarningsVerbose(&compactBuf, warnings, false)
	compactLines := strings.Split(strings.TrimSpace(compactBuf.String()), "\n")
	if len(compactLines) != 1 || !strings.Contains(compactLines[0], "overlap 2 open changesets") || !strings.Contains(compactLines[0], "--verbose") {
		t.Fatalf("compact output = %q", compactBuf.String())
	}

	var verboseBuf bytes.Buffer
	printOverlapWarningsVerbose(&verboseBuf, warnings, true)
	verboseLines := strings.Split(strings.TrimSpace(verboseBuf.String()), "\n")
	if len(verboseLines) != 2 {
		t.Fatalf("verbose output lines = %d, want 2:\n%s", len(verboseLines), verboseBuf.String())
	}
}

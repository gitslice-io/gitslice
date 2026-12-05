package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/model"
	"gitslice.io/gitslice/internal/mountd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// lazyTreeNoCheckoutServer implements ResolveSlice, GetRef, ReadTrees,
// ListDirectory, and ReadFile while failing immediately if Checkout is called.
type lazyTreeNoCheckoutServer struct {
	corev1.UnimplementedSliceServiceServer
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedBlobServiceServer

	mu sync.Mutex

	headCommit        string
	slice             *corev1.Slice
	commits           map[string]map[string]string // commitID -> repoPath -> content
	checkoutCalls     atomic.Int64
	resolveSliceCalls atomic.Int64
	getRefCalls       atomic.Int64
	readTreesPaths    []string
	listDirPaths      []string
}

func (s *lazyTreeNoCheckoutServer) ResolveSlice(_ context.Context, _ *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	s.resolveSliceCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slice, nil
}

func (s *lazyTreeNoCheckoutServer) GetRef(_ context.Context, _ *corev1.GetRefRequest) (*corev1.Ref, error) {
	s.getRefCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return &corev1.Ref{Name: model.DefaultTargetRef, CommitId: s.headCommit}, nil
}

func (s *lazyTreeNoCheckoutServer) Checkout(_ *corev1.CheckoutRequest, _ corev1.RepositoryService_CheckoutServer) error {
	s.checkoutCalls.Add(1)
	return status.Error(codes.FailedPrecondition, "Checkout must never be called for --lazy-tree init or sync")
}

func (s *lazyTreeNoCheckoutServer) directTreeEntriesLocked(commitID, dir string) ([]*corev1.TreeEntry, bool) {
	files, ok := s.commits[commitID]
	if !ok {
		return nil, false
	}
	cleanDir := path.Clean("/" + strings.TrimPrefix(dir, "/"))
	prefix := cleanDir + "/"
	if cleanDir == "/" {
		prefix = "/"
	}
	dirs := map[string]struct{}{}
	var out []*corev1.TreeEntry
	for p, body := range files {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := strings.TrimPrefix(p, prefix)
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			childDir := prefix + rest[:idx]
			dirs[childDir] = struct{}{}
			continue
		}
		raw := []byte(body)
		out = append(out, &corev1.TreeEntry{
			Path:        p,
			Name:        path.Base(p),
			Kind:        corev1.EntryKind_ENTRY_KIND_FILE,
			Mode:        0o100644,
			Size:        int64(len(raw)),
			ContentHash: objectid.RawContentHash(raw),
		})
	}
	for d := range dirs {
		out = append(out, &corev1.TreeEntry{
			Path: d,
			Name: path.Base(d),
			Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY,
			Mode: lazyfs.ModeDir,
		})
	}
	return out, true
}

func (s *lazyTreeNoCheckoutServer) ReadTrees(_ context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	commitID := req.GetCommitId()
	if commitID == "" {
		commitID = s.headCommit
	}
	dir := path.Clean("/" + strings.TrimPrefix(req.GetPath(), "/"))
	s.readTreesPaths = append(s.readTreesPaths, commitID+":"+dir)
	entries, ok := s.directTreeEntriesLocked(commitID, dir)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "commit %s not found", commitID)
	}
	return &corev1.ReadTreesResponse{
		CommitId: commitID,
		Trees: []*corev1.TreeSnapshot{
			{Path: dir, Entries: entries},
		},
	}, nil
}

func (s *lazyTreeNoCheckoutServer) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	commitID := req.GetCommitId()
	if commitID == "" {
		commitID = s.headCommit
	}
	dir := path.Clean("/" + strings.TrimPrefix(req.GetPath(), "/"))
	s.listDirPaths = append(s.listDirPaths, commitID+":"+dir)
	entries, ok := s.directTreeEntriesLocked(commitID, dir)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "commit %s not found", commitID)
	}
	return &corev1.ListDirectoryResponse{Entries: entries}, nil
}

func (s *lazyTreeNoCheckoutServer) ReadFile(_ context.Context, req *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	commitID := req.GetCommitId()
	if commitID == "" {
		commitID = s.headCommit
	}
	files, ok := s.commits[commitID]
	if !ok {
		return nil, status.Error(codes.NotFound, "commit not found")
	}
	body, ok := files[req.GetPath()]
	if !ok {
		return nil, status.Error(codes.NotFound, "file not found")
	}
	return &corev1.ReadFileResponse{Data: []byte(body)}, nil
}

func startLazyTreeNoCheckoutServer(t *testing.T, srv *lazyTreeNoCheckoutServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	corev1.RegisterSliceServiceServer(g, srv)
	corev1.RegisterRepositoryServiceServer(g, srv)
	corev1.RegisterChangesetServiceServer(g, srv)
	corev1.RegisterChangesetStackServiceServer(g, srv)
	corev1.RegisterBlobServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(func() {
		g.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestReceiveCheckoutHeaderAtUsesResolveSliceAndGetRefNeverCheckout(t *testing.T) {
	srv := &lazyTreeNoCheckoutServer{
		headCommit: "commit-head-1",
		slice: &corev1.Slice{
			Id:             "slice_lazy_tree",
			Ref:            &corev1.SliceRef{Account: "acme", Slice: "app"},
			DefinitionHash: "def-hash-1",
			Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
		},
	}
	addr := startLazyTreeNoCheckoutServer(t, srv)

	r := Runner{Home: t.TempDir(), Insecure: true}
	conn, err := r.dialServer(context.Background(), addr)
	if err != nil {
		t.Fatalf("dialServer: %v", err)
	}
	defer conn.Close()

	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	hdrHead, err := receiveCheckoutHeader(context.Background(), conn, ref)
	if err != nil {
		t.Fatalf("receiveCheckoutHeader: %v", err)
	}
	if hdrHead.commitID != "commit-head-1" || hdrHead.slice.GetId() != "slice_lazy_tree" {
		t.Fatalf("unexpected head header: %+v", hdrHead)
	}

	hdrPinned, err := receiveCheckoutHeaderAt(context.Background(), conn, ref, "commit-pinned-2")
	if err != nil {
		t.Fatalf("receiveCheckoutHeaderAt: %v", err)
	}
	if hdrPinned.commitID != "commit-pinned-2" || hdrPinned.slice.GetDefinitionHash() != "def-hash-1" {
		t.Fatalf("unexpected pinned header: %+v", hdrPinned)
	}

	if got := srv.checkoutCalls.Load(); got != 0 {
		t.Fatalf("Checkout called %d times, want 0", got)
	}
	if got := srv.resolveSliceCalls.Load(); got != 2 {
		t.Fatalf("ResolveSlice called %d times, want 2", got)
	}
	if got := srv.getRefCalls.Load(); got != 1 {
		t.Fatalf("GetRef called %d times, want 1 (pinned commit must skip GetRef)", got)
	}
}

func TestLazyTreeSyncRebasesWithoutCallingCheckout(t *testing.T) {
	srv := &lazyTreeNoCheckoutServer{
		headCommit: "commit-2",
		slice: &corev1.Slice{
			Id:             "slice_lazy_tree",
			Ref:            &corev1.SliceRef{Account: "acme", Slice: "app"},
			DefinitionHash: "def-1",
			Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
		},
		commits: map[string]map[string]string{
			"commit-1": {
				"/acme/app/pkg/sub/local.go":   "package sub\nfunc Local() int { return 1 }\n",
				"/acme/app/other/untouched.go": "package other\nfunc Untouched() int { return 1 }\n",
			},
			"commit-2": {
				"/acme/app/pkg/sub/local.go":    "package sub\nfunc Local() int { return 1 }\n",
				"/acme/app/other/untouched.go":  "package other\nfunc Untouched() int { return 2 }\n",
				"/acme/app/other/added_deep.go": "package other\nfunc Added() {}\n",
			},
		},
	}
	addr := startLazyTreeNoCheckoutServer(t, srv)

	runDir := shortTempDir(t, "gsrun-")
	mountRoot := t.TempDir()
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	r := Runner{
		Home:     home,
		Dir:      mountRoot,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Insecure: true,
		Env:      map[string]string{"XDG_RUNTIME_DIR": runDir},
	}
	if err := r.writeUserConfig(UserConfig{ServerAddr: addr, Token: "test-token", SubjectID: "user_alice"}); err != nil {
		t.Fatal(err)
	}
	cache, err := r.objectCache()
	if err != nil {
		t.Fatal(err)
	}
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.mountStateDir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	// Seed LazyTree root-only manifest on disk for commit-1.
	rootEntries := []lazyfs.BaseEntry{
		{Path: "/acme", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir},
	}
	if err := writeManifest(r.mountManifestPath(id, "commit-1"), rootEntries); err != nil {
		t.Fatal(err)
	}
	rec := mountRecord{
		ID:             id,
		Account:        "acme",
		Slice:          "app",
		MountPath:      mountRoot,
		ServerAddr:     addr,
		BaseCommit:     "commit-1",
		DefinitionHash: "def-1",
		IncludedPaths:  []string{"/acme/app"},
		LazyTree:       true,
	}
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}

	// Open live lazyfs with a conn-backed RPCTreeLoader (as mountd does for LazyTree).
	conn, err := r.dialServer(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	loader := mountd.NewConnTreeLoader(conn, rec.Ref())
	manifest, err := lazyfs.NewLazyManifest("commit-1", rootEntries, loader)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.writeLazyWorkspaceState(rec, manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mountRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	gsEntries, err := os.ReadDir(r.mountGsDir(id))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range gsEntries {
		data, err := os.ReadFile(filepath.Join(r.mountGsDir(id), entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mountRoot, ".gs", entry.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	layer, err := lazyfs.Open(filepath.Join(r.mountStateDir(id), "local"), manifest, mountd.CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	// Create a deep local edit in /acme/app/pkg/sub/local.go.
	localContent := "package sub\nfunc Local() int { return 99 }\n"
	if err := os.MkdirAll(filepath.Join(mountRoot, "acme/app/pkg/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountRoot, "acme/app/pkg/sub/local.go"), []byte(localContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := layer.WriteFile("/acme/app/pkg/sub/local.go", []byte(localContent), 0o100644); err != nil {
		t.Fatal(err)
	}

	// Start a fake mountd control socket supporting "edits" and "rebase" for LazyTree.
	var rebaseCommit atomic.Value
	listener, stopControl := r.listenMountControl(id)
	if listener == nil {
		t.Fatal("failed to listen on mount control socket")
	}
	t.Cleanup(stopControl)
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			var req mountControlRequest
			if err := json.NewDecoder(c).Decode(&req); err != nil {
				_ = c.Close()
				continue
			}
			reply := mountControlReply{}
			switch req.Op {
			case "edits":
				edits, err := layer.Edits()
				if err != nil {
					reply.Error = err.Error()
				} else {
					reply.Edits = edits
					reply.BaseCommit = layer.Base().CommitID()
					reply.BaseFiles = map[string]mountd.BaseFile{}
					for _, ed := range edits {
						if baseEntry, ok := layer.Base().Lookup(ed.Path); ok && baseEntry.Kind != lazyfs.KindDir {
							reply.BaseFiles[ed.Path] = mountd.BaseFile{
								Path:        baseEntry.Path,
								RelPath:     strings.TrimPrefix(baseEntry.Path, "/"),
								ContentHash: baseEntry.ContentHash,
								Mode:        baseEntry.Mode,
								Size:        baseEntry.Size,
							}
						}
					}
				}
			case "rebase":
				rebaseCommit.Store(req.Commit)
				newRoot, err := loader.ListDir(context.Background(), req.Commit, "/")
				if err != nil {
					reply.Error = err.Error()
				} else {
					newBase, err := lazyfs.NewLazyManifest(req.Commit, newRoot, loader)
					if err != nil {
						reply.Error = err.Error()
					} else if _, err := layer.Rebase(context.Background(), newBase, func(_ context.Context, c lazyfs.MergeCase) (lazyfs.MergeResult, error) {
						res, ok := req.Resolutions[c.Path]
						if !ok {
							return lazyfs.MergeResult{}, lazyfs.ErrChanged
						}
						return res.Result(), nil
					}); err != nil {
						reply.Error = err.Error()
					}
				}
			}
			_ = json.NewEncoder(c).Encode(reply)
			_ = c.Close()
		}
	}()

	// Clear ReadTrees traces from fixture setup before running gs sync.
	srv.mu.Lock()
	srv.readTreesPaths = nil
	srv.listDirPaths = nil
	srv.mu.Unlock()

	if err := r.runWorkspaceSync(context.Background(), commandOptions{Format: "json"}, defaultWorkspaceSyncMergeStrategy); err != nil {
		t.Fatalf("runWorkspaceSync on LazyTree workspace: %v (stderr=%s)", err, stderr.String())
	}

	if got := srv.checkoutCalls.Load(); got != 0 {
		t.Fatalf("gs sync on LazyTree workspace called Checkout %d times, want 0", got)
	}
	if got, _ := rebaseCommit.Load().(string); got != "commit-2" {
		t.Fatalf("mount daemon rebase target = %q, want commit-2", got)
	}

	// Verify untouched deep directory /acme/app/other was NEVER fetched during sync!
	srv.mu.Lock()
	fetched := append([]string(nil), srv.readTreesPaths...)
	fetched = append(fetched, srv.listDirPaths...)
	srv.mu.Unlock()
	for _, p := range fetched {
		if strings.Contains(p, "/other") {
			t.Fatalf("gs sync eagerly loaded untouched directory %q (all fetched: %v)", p, fetched)
		}
	}

	// Verify workspace state advanced to commit-2 while keeping local edit intact.
	var syncOut workspaceSyncOutput
	if err := json.Unmarshal(stdout.Bytes(), &syncOut); err != nil {
		t.Fatalf("unmarshal sync output: %v\nraw: %s", err, stdout.String())
	}
	if syncOut.NewBaseCommitID != "commit-2" || syncOut.Status != "synced" {
		t.Fatalf("unexpected sync output: %+v", syncOut)
	}
	if len(syncOut.LocalPaths) != 1 || syncOut.LocalPaths[0] != "/acme/app/pkg/sub/local.go" {
		t.Fatalf("LocalPaths = %v, want [/acme/app/pkg/sub/local.go]", syncOut.LocalPaths)
	}
}

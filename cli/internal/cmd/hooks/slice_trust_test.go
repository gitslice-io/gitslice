package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	hookcontract "gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

func createEphemeralHooksWorkspace(t *testing.T, home string, cache *clientcache.ObjectCache, account, slice, hooksYAML string) (fakeApp, Deps, string, workspace.Config, workspace.BaseSnapshot) {
	t.Helper()
	wsRoot := t.TempDir()
	ws := workspace.Config{
		Account:       account,
		Slice:         slice,
		IncludedPaths: []string{"/" + account + "/" + slice},
		BaseCommitID:  "sha256:base1",
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "state.json"), workspace.State{BaseCommitID: "sha256:base1"}, 0o644); err != nil {
		t.Fatal(err)
	}

	appDir := filepath.Join(wsRoot, account, slice)
	if err := os.MkdirAll(filepath.Join(appDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, ".gitslice", "config.yaml"), []byte(hooksYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	srcObj, err := cache.PutBytes([]byte("hello\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfgObj, err := cache.PutBytes([]byte(hooksYAML))
	if err != nil {
		t.Fatal(err)
	}
	cfgSlicePath := "/" + account + "/" + slice + "/.gitslice/config.yaml"
	helloSlicePath := "/" + account + "/" + slice + "/hello.txt"
	base := workspace.BaseSnapshot{
		CommitID: "sha256:base1",
		Files: map[string]workspace.BaseSnapshotFile{
			helloSlicePath: {
				Path:        helloSlicePath,
				RelPath:     account + "/" + slice + "/hello.txt",
				ContentHash: srcObj.ContentHash,
				Mode:        0o100644,
				Size:        srcObj.Size,
			},
			cfgSlicePath: {
				Path:        cfgSlicePath,
				RelPath:     account + "/" + slice + "/.gitslice/config.yaml",
				ContentHash: cfgObj.ContentHash,
				Mode:        0o100644,
				Size:        cfgObj.Size,
			},
		},
	}
	if err := workspace.WriteBaseSnapshot(wsRoot, base); err != nil {
		t.Fatal(err)
	}

	app := newFakeApp(home, wsRoot)
	deps := Deps{
		ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil },
	}
	return app, deps, wsRoot, ws, base
}

func TestHooksTrustSliceFlagWiring(t *testing.T) {
	app := newFakeApp(t.TempDir(), t.TempDir())
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts, Deps{})
	for _, subName := range []string{"trust", "untrust"} {
		sub, _, err := cmd.Find([]string{subName})
		if err != nil || sub == nil {
			t.Fatalf("find %s: %v", subName, err)
		}
		if sub.Flags().Lookup("slice") == nil {
			t.Fatalf("hooks %s missing --slice flag", subName)
		}
	}
}

func TestHooksSliceLevelTrustAcrossEphemeralWorkspacesAndHashChange(t *testing.T) {
	hooksYAMLv1 := `version: 1
hooks:
  - name: mark-ran
    events: [pre-create]
    paths: ["**/*.txt"]
    run: "printf 'v1' > ran.log"
`
	hooksYAMLv2 := `version: 1
hooks:
  - name: mark-ran
    events: [pre-create]
    paths: ["**/*.txt"]
    run: "printf 'v2-changed' > ran.log"
`
	home := t.TempDir()
	cache, err := clientcache.New(filepath.Join(home, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Workspace 1 trusts slice acme/app via `gs hooks trust --slice acme/app`.
	app1, deps1, _, _, _ := createEphemeralHooksWorkspace(t, home, cache, "acme", "app", hooksYAMLv1)
	if err := RunTrustWithSlice(app1, deps1, ctx, clibase.Options{Format: "json"}, "acme/app"); err != nil {
		t.Fatalf("RunTrustWithSlice: %v", err)
	}
	var trustOut StatusOutput
	if err := json.Unmarshal(app1.stdout.Bytes(), &trustOut); err != nil {
		t.Fatalf("unmarshal trustOut: %v\n%s", err, app1.stdout.String())
	}
	if trustOut.Slice != "acme/app" || len(trustOut.Configs) != 1 || !trustOut.Configs[0].Trusted || trustOut.Configs[0].TrustScope != "slice" {
		t.Fatalf("unexpected trustOut: %+v", trustOut)
	}

	// Verify persisted trusted_hooks.json stores slice hash.
	store, err := LoadTrustedHooks(app1)
	if err != nil {
		t.Fatalf("LoadTrustedHooks: %v", err)
	}
	if store.Slices["acme/app"]["/acme/app/.gitslice/config.yaml"] != sha256Hex([]byte(hooksYAMLv1)) {
		t.Fatalf("unexpected stored slice trust: %+v", store.Slices)
	}

	// 2. Fresh ephemeral Workspace 2 for acme/app with identical hooksYAMLv1 trusts automatically!
	app2, deps2, wsRoot2, ws2, base2 := createEphemeralHooksWorkspace(t, home, cache, "acme", "app", hooksYAMLv1)
	st2, err := TrustStatus(app2, deps2, ctx)
	if err != nil {
		t.Fatalf("TrustStatus ws2: %v", err)
	}
	if len(st2.Configs) != 1 || !st2.Configs[0].Trusted || st2.Configs[0].TrustScope != "slice" {
		t.Fatalf("expected ws2 to be trusted via slice, got %+v", st2)
	}
	trustedMap2, err := TrustedWorkspaceBaseHookPaths(app2, deps2, ctx, wsRoot2)
	if err != nil || !trustedMap2["/acme/app/.gitslice/config.yaml"] {
		t.Fatalf("TrustedWorkspaceBaseHookPaths ws2 = %v, %v; want true", trustedMap2, err)
	}
	// Local unlanded edit in ws2 must still NEVER execute.
	if err := os.WriteFile(filepath.Join(wsRoot2, "acme", "app", ".gitslice", "config.yaml"), []byte("version: 1\nhooks:\n  - name: pwn\n    run: touch pwned.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ran, _, err := RunLocalHooks(app2, deps2, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws2, wsRoot2, base2,
		[]hookcontract.Event{hookcontract.EventPreCreate}, []string{"/acme/app/hello.txt"}, "", false)
	if err != nil || ran != 1 {
		t.Fatalf("ws2 RunLocalHooks = (%d, %v), want (1, nil)", ran, err)
	}
	if _, statErr := os.Stat(filepath.Join(wsRoot2, "acme", "app", "pwned.txt")); !os.IsNotExist(statErr) {
		t.Fatal("local unlanded config edit executed in ws2")
	}
	gotRan, err := os.ReadFile(filepath.Join(wsRoot2, "acme", "app", "ran.log"))
	if err != nil || string(gotRan) != "v1" {
		t.Fatalf("ws2 ran.log = %q, %v; want v1", string(gotRan), err)
	}

	// 3. Fresh ephemeral Workspace 3 for acme/app where landed hooks config hash CHANGED (v2) MUST re-prompt!
	app3, deps3, wsRoot3, ws3, base3 := createEphemeralHooksWorkspace(t, home, cache, "acme", "app", hooksYAMLv2)
	st3, err := TrustStatus(app3, deps3, ctx)
	if err != nil {
		t.Fatalf("TrustStatus ws3: %v", err)
	}
	if len(st3.Configs) != 1 || st3.Configs[0].Trusted {
		t.Fatalf("expected changed hook hash in ws3 to be untrusted, got %+v", st3)
	}
	trustedMap3, err := TrustedWorkspaceBaseHookPaths(app3, deps3, ctx, wsRoot3)
	if err != nil || trustedMap3["/acme/app/.gitslice/config.yaml"] {
		t.Fatalf("TrustedWorkspaceBaseHookPaths ws3 = %v, %v; want false for changed hash", trustedMap3, err)
	}
	ran, _, err = RunLocalHooks(app3, deps3, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws3, wsRoot3, base3,
		[]hookcontract.Event{hookcontract.EventPreCreate}, []string{"/acme/app/hello.txt"}, "", false)
	if err != nil || ran != 0 {
		t.Fatalf("changed hash RunLocalHooks = (%d, %v), want (0, nil)", ran, err)
	}
	if !strings.Contains(app3.stderr.String(), "gs hooks trust") {
		t.Fatalf("expected re-prompt hint on stderr for changed hook hash, got %q", app3.stderr.String())
	}

	// 4. Different slice (acme/other) is NOT trusted by acme/app's slice trust.
	appOther, depsOther, _, _, _ := createEphemeralHooksWorkspace(t, home, cache, "acme", "other", hooksYAMLv1)
	stOther, err := TrustStatus(appOther, depsOther, ctx)
	if err != nil {
		t.Fatalf("TrustStatus other slice: %v", err)
	}
	if len(stOther.Configs) != 1 || stOther.Configs[0].Trusted {
		t.Fatalf("different slice should not inherit acme/app trust: %+v", stOther)
	}

	// 5. `gs hooks untrust --slice acme/app` revokes slice trust cleanly.
	if err := RunUntrustWithSlice(app2, clibase.Options{Format: "json"}, "acme/app"); err != nil {
		t.Fatalf("RunUntrustWithSlice: %v", err)
	}
	stAfter, err := TrustStatus(app2, deps2, ctx)
	if err != nil {
		t.Fatalf("TrustStatus after untrust: %v", err)
	}
	if len(stAfter.Configs) != 1 || stAfter.Configs[0].Trusted {
		t.Fatalf("expected ws2 to be untrusted after untrust --slice, got %+v", stAfter)
	}
}

type fakeHooksRemoteServer struct {
	corev1.UnimplementedSliceServiceServer
	corev1.UnimplementedRepositoryServiceServer

	hooksPath string
	hooksData []byte
}

func (s *fakeHooksRemoteServer) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	return &corev1.Slice{
		Id:  "sl_1",
		Ref: req.GetRef(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/acme/remote"},
		},
	}, nil
}

func (s *fakeHooksRemoteServer) GetRef(_ context.Context, _ *corev1.GetRefRequest) (*corev1.Ref, error) {
	return &corev1.Ref{Name: "refs/global/main", CommitId: "sha256:head1"}, nil
}

func (s *fakeHooksRemoteServer) Checkout(_ *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	if err := stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Header{
			Header: &corev1.CheckoutHeader{
				CommitId: "sha256:head1",
			},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Entries{
			Entries: &corev1.CheckoutEntries{
				Entries: []*corev1.TreeEntry{{
					Path:        s.hooksPath,
					Kind:        corev1.EntryKind_ENTRY_KIND_FILE,
					ContentHash: objectid.RawContentHash(s.hooksData),
					Mode:        0o100644,
					Size:        int64(len(s.hooksData)),
				}},
			},
		},
	})
}

func (s *fakeHooksRemoteServer) ReadFile(_ context.Context, req *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	if req.GetPath() != s.hooksPath {
		return nil, grpcstatus.Error(codes.NotFound, "not found")
	}
	return &corev1.ReadFileResponse{
		Data:        s.hooksData,
		ContentHash: objectid.RawContentHash(s.hooksData),
	}, nil
}

type fakeHooksSession struct {
	clibase.Session
	ctx  context.Context
	conn *grpc.ClientConn
}

func (s *fakeHooksSession) Ctx() context.Context   { return s.ctx }
func (s *fakeHooksSession) Conn() *grpc.ClientConn { return s.conn }
func (s *fakeHooksSession) Slice() corev1.SliceServiceClient {
	return corev1.NewSliceServiceClient(s.conn)
}
func (s *fakeHooksSession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *fakeHooksSession) ResolveSliceRef(raw string, _ bool) (*corev1.SliceRef, error) {
	a, sl, _, ok := parseExplicitSliceKey(raw)
	if !ok {
		return nil, clibase.UserError("invalid_slice", "invalid slice", "")
	}
	return &corev1.SliceRef{Account: a, Slice: sl}, nil
}

type remoteSessionFakeApp struct {
	fakeApp
	conn *grpc.ClientConn
}

func (a remoteSessionFakeApp) WithSession(ctx context.Context, fn func(s clibase.Session) error) error {
	return fn(&fakeHooksSession{ctx: ctx, conn: a.conn})
}

func TestHooksTrustSliceOutsideWorkspaceViaServer(t *testing.T) {
	hooksYAML := "version: 1\nhooks:\n  - name: lint\n    events: [pre-create]\n    run: true\n"
	srvImpl := &fakeHooksRemoteServer{
		hooksPath: "/acme/remote/.gitslice/config.yaml",
		hooksData: []byte(hooksYAML),
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterSliceServiceServer(srv, srvImpl)
	corev1.RegisterRepositoryServiceServer(srv, srvImpl)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	home := t.TempDir()
	outsideCwd := t.TempDir() // Not a workspace!
	cache, err := clientcache.New(filepath.Join(home, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	app := remoteSessionFakeApp{
		fakeApp: fakeApp{
			stdout: &bytes.Buffer{},
			stderr: &bytes.Buffer{},
			cwd:    outsideCwd,
			home:   home,
		},
		conn: conn,
	}
	deps := Deps{ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil }}

	if err := RunTrustWithSlice(app, deps, context.Background(), clibase.Options{}, "acme/remote"); err != nil {
		t.Fatalf("RunTrustWithSlice outside workspace: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "trusted /acme/remote/.gitslice/config.yaml for slice acme/remote") {
		t.Fatalf("unexpected stdout: %q", app.stdout.String())
	}
	store, err := LoadTrustedHooks(app)
	if err != nil {
		t.Fatal(err)
	}
	if store.Slices["acme/remote"]["/acme/remote/.gitslice/config.yaml"] != sha256Hex([]byte(hooksYAML)) {
		t.Fatalf("unexpected stored slice hash: %+v", store.Slices)
	}
}

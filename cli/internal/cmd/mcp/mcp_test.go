package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/mcpserver"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type stubApp struct {
	stdin    io.Reader
	stdout   *bytes.Buffer
	stderr   *bytes.Buffer
	home     string
	version  string
	wsCfg    workspace.Config
	wsCfgErr error
	sess     clibase.Session
}

func (a *stubApp) Stdin() io.Reader                              { return a.stdin }
func (a *stubApp) Stdout() io.Writer                             { return a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return a.stderr }
func (a *stubApp) Cwd() string                                   { return "" }
func (a *stubApp) HomeDir() string                               { return a.home }
func (a *stubApp) UserConfigPath() string                        { return "" }
func (a *stubApp) Version() string                               { return a.version }
func (a *stubApp) Getenv(string) string                          { return "" }
func (a *stubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) { return workspace.UserConfig{}, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error      { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error)  { return a.wsCfg, a.wsCfgErr }
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(_ context.Context, fn func(clibase.Session) error) error {
	return fn(a.sess)
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, errors.New("not implemented")
}
func (a *stubApp) WriteJSONOutput(clibase.Options, any) error { return nil }

type stubSession struct {
	conn           *grpc.ClientConn
	ctx            context.Context
	resolveRefFunc func(value string, fallback bool) (*corev1.SliceRef, error)
}

func (s *stubSession) Config() workspace.UserConfig                { return workspace.UserConfig{} }
func (s *stubSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *stubSession) Ctx() context.Context                        { return s.ctx }
func (s *stubSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *stubSession) DefaultAccount() (string, error)             { return "acme", nil }
func (s *stubSession) ResolveAccount(raw string) (string, error)   { return raw, nil }
func (s *stubSession) ActiveAccount() (string, error)              { return "acme", nil }
func (s *stubSession) PersonalAccountSlug() (string, error)        { return "acme", nil }
func (s *stubSession) ResolveSliceRef(value string, fallback bool) (*corev1.SliceRef, error) {
	if s.resolveRefFunc != nil {
		return s.resolveRefFunc(value, fallback)
	}
	return clibase.ParseSliceRef(value)
}
func (s *stubSession) ResolveOptionalSliceRef(value string) (*corev1.SliceRef, error) {
	return s.ResolveSliceRef(value, true)
}
func (s *stubSession) GetChangeset(string) (*corev1.Changeset, error) { return nil, nil }
func (s *stubSession) Auth() corev1.AuthServiceClient                 { return corev1.NewAuthServiceClient(s.conn) }
func (s *stubSession) Slice() corev1.SliceServiceClient               { return corev1.NewSliceServiceClient(s.conn) }
func (s *stubSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *stubSession) ChangesetStack() corev1.ChangesetStackServiceClient {
	return corev1.NewChangesetStackServiceClient(s.conn)
}
func (s *stubSession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *stubSession) Blob() corev1.BlobServiceClient { return corev1.NewBlobServiceClient(s.conn) }
func (s *stubSession) Runner() corev1.RunnerServiceClient {
	return corev1.NewRunnerServiceClient(s.conn)
}
func (s *stubSession) Check() corev1.CheckServiceClient { return corev1.NewCheckServiceClient(s.conn) }
func (s *stubSession) Secret() corev1.SecretServiceClient {
	return corev1.NewSecretServiceClient(s.conn)
}
func (s *stubSession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *stubSession) Notification() corev1.NotificationServiceClient {
	return corev1.NewNotificationServiceClient(s.conn)
}
func (s *stubSession) Issue() corev1.IssueServiceClient {
	return corev1.NewIssueServiceClient(s.conn)
}
func (s *stubSession) Decision() corev1.DecisionServiceClient {
	return corev1.NewDecisionServiceClient(s.conn)
}

type fakeMCPServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedBlobServiceServer
	corev1.UnimplementedSliceServiceServer

	files           map[string][]byte
	uploadBlobsCall int
}

func (f *fakeMCPServer) ReadFiles(_ context.Context, req *corev1.ReadFilesRequest) (*corev1.ReadFilesResponse, error) {
	out := make([]*corev1.ReadFilesEntry, 0, len(req.GetPaths()))
	for _, p := range req.GetPaths() {
		out = append(out, &corev1.ReadFilesEntry{Path: p, Data: f.files[p]})
	}
	return &corev1.ReadFilesResponse{Files: out}, nil
}

func (f *fakeMCPServer) GetBlobStatus(_ context.Context, _ *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	return &corev1.GetBlobStatusResponse{}, nil
}

func (f *fakeMCPServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	f.uploadBlobsCall++
	out := make([]*corev1.UploadBlobResponse, 0, len(req.GetBlobs()))
	for i, b := range req.GetBlobs() {
		out = append(out, &corev1.UploadBlobResponse{
			BlobId: "blob_" + string(rune('a'+i)),
			Size:   int64(len(b.GetData())),
		})
	}
	return &corev1.UploadBlobsResponse{Blobs: out}, nil
}

func startFakeMCPServer(t *testing.T, srv *fakeMCPServer) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(grpcServer, srv)
	corev1.RegisterBlobServiceServer(grpcServer, srv)
	corev1.RegisterSliceServiceServer(grpcServer, srv)
	go func() { _ = grpcServer.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		grpcServer.Stop()
		_ = lis.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		grpcServer.Stop()
		_ = lis.Close()
	})
	return conn
}

func TestNewSessionBackendVerifiesHashesAndUploadsBlobs(t *testing.T) {
	goodData := []byte("hello mcp")
	goodHash := objectid.RawContentHash(goodData)
	srv := &fakeMCPServer{
		files: map[string][]byte{
			"/acme/app/ok.txt":  goodData,
			"/acme/app/bad.txt": []byte("tampered"),
		},
	}
	conn := startFakeMCPServer(t, srv)
	cache, err := clientcache.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	sess := &stubSession{conn: conn, ctx: context.Background()}
	backend := NewSessionBackend(sess, cache, "acme/app", Deps{})
	slice := mcpserver.Slice{
		Ref:      &corev1.SliceRef{Account: "acme", Slice: "app"},
		Included: []string{"/acme/app"},
	}

	// Valid content is prefetched and cached.
	contents, err := backend.Contents(context.Background(), slice, "c1", []*corev1.TreeEntry{
		{Path: "/acme/app/ok.txt", ContentHash: goodHash, Size: int64(len(goodData))},
	})
	if err != nil {
		t.Fatalf("Contents(valid) failed: %v", err)
	}
	if string(contents["/acme/app/ok.txt"]) != "hello mcp" {
		t.Fatalf("contents = %q", contents["/acme/app/ok.txt"])
	}

	// Tampered content is rejected via transfer hash verification.
	otherHash := objectid.RawContentHash([]byte("expected-different-content"))
	if _, err := backend.Contents(context.Background(), slice, "c1", []*corev1.TreeEntry{
		{Path: "/acme/app/bad.txt", ContentHash: otherHash, Size: 26},
	}); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("Contents(tampered) err = %v; want hash mismatch", err)
	}

	// FileEdits batches uploads through transfer.Manager.
	a, b := "alpha", "beta"
	edits, err := backend.FileEdits(context.Background(), slice, []mcpserver.EditSpec{
		{Op: "write", Path: "a.txt", Content: &a},
		{Op: "write", Path: "b.txt", Content: &b},
	})
	if err != nil {
		t.Fatalf("FileEdits failed: %v", err)
	}
	if len(edits) != 2 || srv.uploadBlobsCall != 1 {
		t.Fatalf("len(edits)=%d uploadBlobsCall=%d; want 2 and 1", len(edits), srv.uploadBlobsCall)
	}
}

func TestMCPCommandServesInitializeAndToolsList(t *testing.T) {
	conn := startFakeMCPServer(t, &fakeMCPServer{})
	sess := &stubSession{conn: conn, ctx: context.Background()}

	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
	}, "\n") + "\n"

	app := &stubApp{
		stdin:   strings.NewReader(requests),
		stdout:  &bytes.Buffer{},
		stderr:  &bytes.Buffer{},
		home:    t.TempDir(),
		version: "1.2.3-test",
		wsCfg:   workspace.Config{Account: "acme", Slice: "app"},
		sess:    sess,
	}
	opts := clibase.Options{}
	cmd := NewCommand(app, &opts, Deps{})
	if cmd.Use != "mcp" {
		t.Fatalf("Use = %q, want mcp", cmd.Use)
	}
	if cmd.Flags().Lookup("slice") == nil {
		t.Fatal("missing --slice flag")
	}
	cmd.SetArgs(nil)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("mcp ExecuteContext failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(app.stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d response lines, want 2: %q", len(lines), app.stdout.String())
	}
	var initResp struct {
		Result struct {
			ServerInfo struct {
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("unmarshal initialize response: %v", err)
	}
	if initResp.Result.ServerInfo.Version != "1.2.3-test" {
		t.Fatalf("serverInfo.version = %q, want 1.2.3-test", initResp.Result.ServerInfo.Version)
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list response: %v", err)
	}
	if len(listResp.Result.Tools) == 0 {
		t.Fatal("expected non-empty MCP tools list")
	}
}

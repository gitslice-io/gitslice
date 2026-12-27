package workspace

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fakePinnedCheckoutServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedSliceServiceServer

	mu         sync.Mutex
	gotReq     *corev1.CheckoutRequest
	wantCommit string
}

func (s *fakePinnedCheckoutServer) Checkout(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	s.mu.Lock()
	s.gotReq = req
	commit := req.GetCommitId()
	if commit == "" {
		commit = s.wantCommit
	}
	s.mu.Unlock()

	if err := stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Header{
			Header: &corev1.CheckoutHeader{
				Slice: &corev1.Slice{
					Id:             "sl_checkout",
					Ref:            req.GetSlice(),
					DefinitionHash: "defhash_v1",
					Definition: &corev1.SliceDefinition{
						Version:       2,
						IncludedPaths: []string{"/acme/checkout"},
					},
				},
				CommitId: commit,
			},
		},
	}); err != nil {
		return err
	}
	return nil
}

type dialStubApp struct {
	*stubApp
	serverAddr string
}

func (a *dialStubApp) ReadUserConfig() (wsmeta.UserConfig, error) {
	return wsmeta.UserConfig{ServerAddr: a.serverAddr, Token: "tok"}, nil
}

func (a *dialStubApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.DialContext(ctx, addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
}

func TestInitAtPinsCheckoutCommit(t *testing.T) {
	srv := &fakePinnedCheckoutServer{wantCommit: "sha256:head999"}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(gs, srv)
	corev1.RegisterSliceServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})

	wsDir := t.TempDir()
	cacheDir := t.TempDir()
	app := &dialStubApp{
		stubApp: &stubApp{
			cwd:   wsDir,
			home:  t.TempDir(),
			wsErr: wsmeta.ErrNotInWorkspace,
		},
		serverAddr: lis.Addr().String(),
	}
	deps := Deps{
		ObjectCache: func() (*clientcache.ObjectCache, error) {
			return clientcache.New(cacheDir)
		},
	}

	opts := clibase.Options{Quiet: true}
	cmds := NewCommands(app, &opts, deps)
	initCmd := cmds[0]
	initCmd.SetArgs([]string{"--at", "sha256:pinned_evt_1", "acme/checkout"})
	if err := initCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs init --at failed: %v", err)
	}

	srv.mu.Lock()
	req := srv.gotReq
	srv.mu.Unlock()
	if req == nil {
		t.Fatal("expected Checkout RPC to be called")
	}
	if req.GetCommitId() != "sha256:pinned_evt_1" {
		t.Fatalf("CheckoutRequest.CommitId = %q, want sha256:pinned_evt_1", req.GetCommitId())
	}

	var wsCfg wsmeta.Config
	if err := wsmeta.ReadJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), &wsCfg); err != nil {
		t.Fatalf("read slice.json: %v", err)
	}
	if wsCfg.BaseCommitID != "sha256:pinned_evt_1" {
		t.Fatalf("slice.json base_commit_id = %q, want sha256:pinned_evt_1", wsCfg.BaseCommitID)
	}
}

func TestInitAtFlagValidation(t *testing.T) {
	t.Run("rejects --at with --changeset", func(t *testing.T) {
		app := &stubApp{cwd: t.TempDir(), home: t.TempDir(), wsErr: wsmeta.ErrNotInWorkspace}
		opts := clibase.Options{}
		cmds := NewCommands(app, &opts, Deps{})
		initCmd := cmds[0]
		initCmd.SetArgs([]string{"--at", "sha256:abc", "--changeset", "cs_123", "acme/checkout"})
		err := initCmd.ExecuteContext(context.Background())
		if !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("expected invalid_args, got %v", err)
		}
	})

	t.Run("rejects --at with --lazy", func(t *testing.T) {
		app := &stubApp{cwd: t.TempDir(), home: t.TempDir(), wsErr: wsmeta.ErrNotInWorkspace}
		opts := clibase.Options{}
		cmds := NewCommands(app, &opts, Deps{})
		initCmd := cmds[0]
		initCmd.SetArgs([]string{"--at", "sha256:abc", "--lazy", "acme/checkout"})
		err := initCmd.ExecuteContext(context.Background())
		if !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("expected invalid_args, got %v", err)
		}
		if entries, _ := os.ReadDir(app.cwd); len(entries) != 0 {
			t.Fatalf("expected dir to stay empty, got %d entries", len(entries))
		}
	})
}

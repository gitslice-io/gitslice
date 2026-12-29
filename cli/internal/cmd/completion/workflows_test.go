package completion

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeCompletionServer struct {
	corev1.UnimplementedWorkflowServiceServer

	mu      sync.Mutex
	lastReq *corev1.ListWorkflowsRequest
	defs    []*corev1.WorkflowDefinition
	err     error
	delay   time.Duration
}

func (s *fakeCompletionServer) ListWorkflows(ctx context.Context, req *corev1.ListWorkflowsRequest) (*corev1.ListWorkflowsResponse, error) {
	s.mu.Lock()
	s.lastReq = req
	delay := s.delay
	err := s.err
	defs := s.defs
	s.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return &corev1.ListWorkflowsResponse{Workflows: defs}, nil
}

func startFakeCompletionClient(t *testing.T, srv *fakeCompletionServer) (corev1.WorkflowServiceClient, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterWorkflowServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		gs.Stop()
		_ = lis.Close()
		t.Fatal(err)
	}
	cleanup := func() {
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
	}
	t.Cleanup(cleanup)
	return corev1.NewWorkflowServiceClient(conn), func() {}
}

func TestCompleteWorkflowIDsPrefixAccountAndManualFilter(t *testing.T) {
	srv := &fakeCompletionServer{
		defs: []*corev1.WorkflowDefinition{
			{Id: "ops/deploy-vm", Description: "Deploy server VM\nsecond line"},
			{Id: "ops/restart-runner", DisplayName: "Restart Runner"},
			{Id: "web/build", Description: "Build frontend"},
		},
	}
	client, _ := startFakeCompletionClient(t, srv)

	var seenAccount string
	provider := WorkflowProvider{
		Timeout: time.Second,
		Open: func(ctx context.Context, explicitAccount string) (WorkflowSession, error) {
			seenAccount = explicitAccount
			acct := explicitAccount
			if acct == "" {
				acct = "gitslice"
			}
			return WorkflowSession{Client: client, CallCtx: ctx, Account: acct}, nil
		},
	}

	cmd := &cobra.Command{Use: "run <workflow-id>"}
	cmd.Flags().String("account", "", "")
	if err := cmd.Flags().Set("account", "acme"); err != nil {
		t.Fatal(err)
	}

	got, dir := provider.CompleteIDs(cmd, nil, "ops/", true)
	if dir != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("directive = %v, want NoFileComp", dir)
	}
	if seenAccount != "acme" {
		t.Fatalf("explicitAccount = %q, want acme", seenAccount)
	}
	srv.mu.Lock()
	req := srv.lastReq
	srv.mu.Unlock()
	if req == nil || req.GetScope() != "account_catalog" || req.GetAccount() != "acme" || !req.GetHasManual() {
		t.Fatalf("unexpected ListWorkflowsRequest: %+v", req)
	}
	want := []string{"ops/deploy-vm\tDeploy server VM", "ops/restart-runner\tRestart Runner"}
	if !slices.Equal(got, want) {
		t.Fatalf("completions = %v, want %v", got, want)
	}

	// Second positional arg returns no completions.
	got2, dir2 := provider.CompleteIDs(cmd, []string{"ops/deploy-vm"}, "", true)
	if len(got2) != 0 || dir2 != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("second arg completions = (%v, %v), want empty NoFileComp", got2, dir2)
	}

	// Flag completion queries without has_manual restriction.
	gotFlag, _ := provider.CompleteFlagValue(cmd, "web/", false)
	if !slices.Equal(gotFlag, []string{"web/build\tBuild frontend"}) {
		t.Fatalf("flag completions = %v", gotFlag)
	}
	srv.mu.Lock()
	flagReq := srv.lastReq
	srv.mu.Unlock()
	if flagReq.HasManual != nil {
		t.Fatalf("expected flag completion HasManual=nil, got %v", *flagReq.HasManual)
	}
}

func TestCompleteWorkflowIDsFailsSilentOnErrorsAndTimeout(t *testing.T) {
	// 1. Open error fails silently.
	pErr := WorkflowProvider{
		Open: func(context.Context, string) (WorkflowSession, error) {
			return WorkflowSession{}, errors.New("not logged in")
		},
	}
	if got, dir := pErr.CompleteIDs(&cobra.Command{}, nil, "", true); len(got) != 0 || dir != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("open error = (%v, %v), want empty NoFileComp", got, dir)
	}

	// 2. gRPC error fails silently.
	srvErr := &fakeCompletionServer{err: grpcstatus.Error(codes.Unavailable, "down")}
	clientErr, _ := startFakeCompletionClient(t, srvErr)
	pRPC := WorkflowProvider{
		Timeout: time.Second,
		Open: func(ctx context.Context, _ string) (WorkflowSession, error) {
			return WorkflowSession{Client: clientErr, CallCtx: ctx, Account: "gitslice"}, nil
		},
	}
	if got, dir := pRPC.CompleteIDs(&cobra.Command{}, nil, "", true); len(got) != 0 || dir != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("rpc error = (%v, %v), want empty NoFileComp", got, dir)
	}

	// 3. Slow server respects short timeout and fails silently.
	srvSlow := &fakeCompletionServer{
		delay: 500 * time.Millisecond,
		defs:  []*corev1.WorkflowDefinition{{Id: "ops/slow"}},
	}
	clientSlow, _ := startFakeCompletionClient(t, srvSlow)
	pSlow := WorkflowProvider{
		Timeout: 40 * time.Millisecond,
		Open: func(ctx context.Context, _ string) (WorkflowSession, error) {
			return WorkflowSession{Client: clientSlow, CallCtx: ctx, Account: "gitslice"}, nil
		},
	}
	start := time.Now()
	got, dir := pSlow.CompleteIDs(&cobra.Command{}, nil, "", true)
	if len(got) != 0 || dir != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("timeout = (%v, %v), want empty NoFileComp", got, dir)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("completion took %v, expected bounded short timeout", elapsed)
	}
}

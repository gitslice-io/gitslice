package cli

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestRPCRetrySafe(t *testing.T) {
	for method, want := range map[string]bool{
		"/gitslice.core.v1.ChangesetService/GetChangeset":          true,
		"/gitslice.core.v1.RepositoryService/ListDirectory":        true,
		"/gitslice.core.v1.RepositoryService/ReadTrees":            true,
		"/gitslice.core.v1.RepositoryService/ReadFiles":            true,
		"/gitslice.core.v1.SliceService/ResolveSlice":              true,
		"/gitslice.core.v1.WorkspaceService/ValidateWorkspaceDiff": true,
		"/gitslice.core.v1.BlobService/GetBlobStatus":              true,
		"/gitslice.core.v1.BlobService/UploadBlobs":                true,
		"/gitslice.core.v1.ChangesetService/CreateChangeset":       false,
		"/gitslice.core.v1.ChangesetStackService/AddStackEntry":    false,
		"/gitslice.core.v1.ChangesetService/SubmitChangeset":       false,
		"/gitslice.core.v1.ChangesetService/UpdateChangeset":       false,
		"/gitslice.core.v1.SliceService/RenameSlice":               false,
		"/gitslice.core.v1.IssueService/CreateIssue":               false,
		"/gitslice.core.v1.IssueService/ListIssues":                true,
		"/gitslice.core.v1.WorkflowService/ListWorkflows":           true,
		"/gitslice.core.v1.WorkflowService/RerunRun":                false,
		"/gitslice.core.v1.CheckService/AllowPatchsetSecrets":       false,
	} {
		if got := rpcRetrySafe(method); got != want {
			t.Errorf("rpcRetrySafe(%s) = %v, want %v", method, got, want)
		}
	}
	if got := rpcMethodName("/gitslice.core.v1.ChangesetService/CreateChangeset"); got != "ChangesetService/CreateChangeset" {
		t.Errorf("rpcMethodName = %q", got)
	}
}

func unavailable() error {
	return grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")
}

func TestRetryInterceptorRetriesSafeCallsOnly(t *testing.T) {
	run := func(method string, results ...error) (int, error) {
		calls := 0
		invoker := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
			calls++
			if calls > len(results) {
				t.Fatalf("%s: called %d times", method, calls)
			}
			return results[calls-1]
		}
		err := retryUnaryInterceptor(context.Background(), method, nil, nil, nil, invoker)
		return calls, err
	}

	// A read recovers after one dropped connection.
	if calls, err := run("/p.S/GetThing", unavailable(), nil); calls != 2 || err != nil {
		t.Fatalf("read: calls = %d, err = %v; want 2 calls and success", calls, err)
	}
	// A read that keeps failing gives up after three tries and says so.
	calls, err := run("/p.S/ListThings", unavailable(), unavailable(), unavailable())
	if calls != 3 || grpcstatus.Code(err) != codes.Unavailable {
		t.Fatalf("read: calls = %d, err = %v; want 3 calls and Unavailable", calls, err)
	}
	// A write is sent once.
	calls, err = run("/p.S/CreateThing", unavailable())
	if calls != 1 || grpcstatus.Code(err) != codes.Unavailable {
		t.Fatalf("write: calls = %d, err = %v; want 1 call and Unavailable", calls, err)
	}
	// Other errors are never retried.
	notFound := grpcstatus.Error(codes.NotFound, "not found")
	if calls, err := run("/p.S/GetThing", notFound); calls != 1 || grpcstatus.Code(err) != codes.NotFound {
		t.Fatalf("NotFound: calls = %d, err = %v", calls, err)
	}
}

func TestUnavailableErrorsSayWhetherTheChangeMayHaveHappened(t *testing.T) {
	r := Runner{}
	invoker := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
		return unavailable()
	}

	write := r.enhanceCommandError(retryUnaryInterceptor(context.Background(), "/gitslice.core.v1.ChangesetStackService/AddStackEntry", nil, nil, nil, invoker))
	var cmdErr commandError
	if !errors.As(write, &cmdErr) || cmdErr.Code != "connection_dropped" || cmdErr.Retriable {
		t.Fatalf("write error = %#v", write)
	}
	for _, want := range []string{"ChangesetStackService/AddStackEntry", "cannot tell whether the server applied it", "gs status"} {
		if !strings.Contains(write.Error(), want) {
			t.Errorf("write error %q does not mention %q", write.Error(), want)
		}
	}
	if body := classifyError(write).Error; body.Retriable || body.Code != "connection_dropped" {
		t.Errorf("JSON error = %+v; a dropped write must not be marked retriable", body)
	}

	read := r.enhanceCommandError(retryUnaryInterceptor(context.Background(), "/gitslice.core.v1.RepositoryService/GetRef", nil, nil, nil, invoker))
	if !errors.As(read, &cmdErr) || cmdErr.Code != "server_unavailable" || !cmdErr.Retriable {
		t.Fatalf("read error = %#v", read)
	}
	if !strings.Contains(read.Error(), "nothing was changed") || !strings.Contains(read.Error(), "3 times") {
		t.Errorf("read error %q", read.Error())
	}

	// The wrapped error still reads as the gRPC error it is.
	wrapped := retryUnaryInterceptor(context.Background(), "/p.S/CreateThing", nil, nil, nil, invoker)
	if grpcstatus.Code(wrapped) != codes.Unavailable || !strings.Contains(wrapped.Error(), "error reading from server: EOF") {
		t.Errorf("wrapped error = %v, code %v", wrapped, grpcstatus.Code(wrapped))
	}
}

type readOnlyMountdTestRepo struct {
	corev1.UnimplementedRepositoryServiceServer
}

func (readOnlyMountdTestRepo) ReadTrees(_ context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	return &corev1.ReadTreesResponse{
		CommitId: req.GetCommitId(),
		Trees:    []*corev1.TreeSnapshot{{Path: req.GetPath(), TreeId: "sha256:ok"}},
	}, nil
}

func TestDialLazyReadOnlyAllowsReadTreesAndBlocksWrites(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	srv := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(srv, readOnlyMountdTestRepo{})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	r := Runner{Home: t.TempDir()}
	env := r.mountEnv(context.Background())
	conn, err := env.DialLazy(lis.Addr().String(), true)
	if err != nil {
		t.Fatalf("DialLazy: %v", err)
	}
	defer conn.Close()

	// ReadTrees is allowed on the mountd read-only connection.
	resp, err := corev1.NewRepositoryServiceClient(conn).ReadTrees(context.Background(), &corev1.ReadTreesRequest{
		CommitId: "c1",
		Path:     "/",
	})
	if err != nil || len(resp.GetTrees()) != 1 {
		t.Fatalf("ReadTrees via mountEnv.DialLazy = (%+v, %v)", resp, err)
	}

	// Write RPCs are rejected locally with PermissionDenied.
	if _, err := corev1.NewBlobServiceClient(conn).UploadBlob(context.Background(), &corev1.UploadBlobRequest{Data: []byte("x")}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("UploadBlob via mountEnv.DialLazy err = %v, want PermissionDenied", err)
	}
	if _, err := corev1.NewChangesetServiceClient(conn).CreateChangeset(context.Background(), &corev1.CreateChangesetRequest{Title: "x"}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("CreateChangeset via mountEnv.DialLazy err = %v, want PermissionDenied", err)
	}
}

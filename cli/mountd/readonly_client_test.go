package mountd

import (
	"context"
	"net"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

func TestReadOnlyUnaryInterceptorAllowsReadsAndBlocksWrites(t *testing.T) {
	interceptor := ReadOnlyUnaryInterceptor()

	allowed := []string{
		"/gitslice.core.v1.RepositoryService/ListDirectory",
		"/gitslice.core.v1.RepositoryService/ReadTrees",
		"/gitslice.core.v1.RepositoryService/ReadFiles",
		"/gitslice.core.v1.RepositoryService/ReadFile",
		"/gitslice.core.v1.RepositoryService/ResolvePath",
	}
	for _, method := range allowed {
		called := false
		err := interceptor(context.Background(), method, nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
			called = true
			return nil
		})
		if err != nil || !called {
			t.Fatalf("allowed unary method %s: err=%v called=%v, want nil/true", method, err, called)
		}
		if !IsReadOnlyAllowedMethod(method) {
			t.Fatalf("IsReadOnlyAllowedMethod(%s) = false, want true", method)
		}
	}

	blocked := []string{
		"/gitslice.core.v1.BlobService/UploadBlob",
		"/gitslice.core.v1.BlobService/UploadBlobs",
		"/gitslice.core.v1.ChangesetService/CreateChangeset",
		"/gitslice.core.v1.ChangesetService/UpdateChangeset",
		"/gitslice.core.v1.ChangesetService/SubmitChangeset",
		"/gitslice.core.v1.SliceService/CreateSlice",
		"/gitslice.core.v1.SliceService/DeleteSlice",
		"/gitslice.core.v1.RepositoryService/ImportGitRepository",
		"/gitslice.core.v1.RepositoryService/BeginGitImport",
		"/gitslice.core.v1.RepositoryService/ImportGitCommitBatch",
		"/gitslice.core.v1.SecretService/CreateSecret",
	}
	for _, method := range blocked {
		called := false
		err := interceptor(context.Background(), method, nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
			called = true
			return nil
		})
		if grpcstatus.Code(err) != codes.PermissionDenied || called {
			t.Fatalf("blocked unary method %s: err=%v (code %v) called=%v, want PermissionDenied/false", method, err, grpcstatus.Code(err), called)
		}
		if IsReadOnlyAllowedMethod(method) {
			t.Fatalf("IsReadOnlyAllowedMethod(%s) = true, want false", method)
		}
	}
}

func TestReadOnlyStreamInterceptorAllowsReadStreamsAndBlocksWrites(t *testing.T) {
	interceptor := ReadOnlyStreamInterceptor()

	allowed := []string{
		"/gitslice.core.v1.RepositoryService/Checkout",
		"/gitslice.core.v1.BlobService/ReadBlobStream",
	}
	for _, method := range allowed {
		called := false
		_, err := interceptor(context.Background(), nil, nil, method, func(context.Context, *grpc.StreamDesc, *grpc.ClientConn, string, ...grpc.CallOption) (grpc.ClientStream, error) {
			called = true
			return nil, nil
		})
		if err != nil || !called {
			t.Fatalf("allowed stream method %s: err=%v called=%v, want nil/true", method, err, called)
		}
	}

	blocked := []string{
		"/gitslice.core.v1.BlobService/WriteBlobStream",
		"/gitslice.core.v1.RepositoryService/ImportGitRepositoryStream",
		"/gitslice.core.v1.RunnerService/Connect",
	}
	for _, method := range blocked {
		called := false
		_, err := interceptor(context.Background(), nil, nil, method, func(context.Context, *grpc.StreamDesc, *grpc.ClientConn, string, ...grpc.CallOption) (grpc.ClientStream, error) {
			called = true
			return nil, nil
		})
		if grpcstatus.Code(err) != codes.PermissionDenied || called {
			t.Fatalf("blocked stream method %s: err=%v (code %v) called=%v, want PermissionDenied/false", method, err, grpcstatus.Code(err), called)
		}
	}
}

type readOnlyTestRepoServer struct {
	corev1.UnimplementedRepositoryServiceServer
	readTreesCalled bool
}

func (s *readOnlyTestRepoServer) ReadTrees(_ context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	s.readTreesCalled = true
	return &corev1.ReadTreesResponse{
		CommitId: req.GetCommitId(),
		Trees: []*corev1.TreeSnapshot{
			{Path: req.GetPath(), TreeId: "sha256:root"},
		},
	}, nil
}

func TestReadOnlyInterceptorsOverRealGRPCConn(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()

	srv := grpc.NewServer()
	repoSrv := &readOnlyTestRepoServer{}
	corev1.RegisterRepositoryServiceServer(srv, repoSrv)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	conn, err := grpc.NewClient(
		lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(ReadOnlyUnaryInterceptor()),
		grpc.WithChainStreamInterceptor(ReadOnlyStreamInterceptor()),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// ReadTrees passes through the read-only interceptor and hits the server.
	repoClient := corev1.NewRepositoryServiceClient(conn)
	resp, err := repoClient.ReadTrees(context.Background(), &corev1.ReadTreesRequest{CommitId: "c1", Path: "/"})
	if err != nil {
		t.Fatalf("ReadTrees over read-only conn failed: %v", err)
	}
	if !repoSrv.readTreesCalled || len(resp.GetTrees()) != 1 {
		t.Fatalf("ReadTrees result = (%+v, called=%v)", resp, repoSrv.readTreesCalled)
	}

	// UploadBlob is blocked locally with PermissionDenied.
	blobClient := corev1.NewBlobServiceClient(conn)
	if _, err := blobClient.UploadBlob(context.Background(), &corev1.UploadBlobRequest{Data: []byte("nope")}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("UploadBlob over read-only conn err = %v, want PermissionDenied", err)
	}

	// CreateChangeset is blocked locally with PermissionDenied.
	csClient := corev1.NewChangesetServiceClient(conn)
	if _, err := csClient.CreateChangeset(context.Background(), &corev1.CreateChangesetRequest{Title: "nope"}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("CreateChangeset over read-only conn err = %v, want PermissionDenied", err)
	}
}

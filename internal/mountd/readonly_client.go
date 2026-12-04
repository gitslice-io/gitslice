package mountd

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// readOnlyAllowedUnaryMethods lists every unary gRPC method the mount daemon is
// permitted to invoke. Any other unary RPC is rejected before hitting the wire
// so there is no code path from a filesystem operation to a server write
// (design/30_lazy_workspaces.md).
var readOnlyAllowedUnaryMethods = map[string]bool{
	"/gitslice.core.v1.RepositoryService/ListDirectory": true,
	"/gitslice.core.v1.RepositoryService/ReadTrees":     true,
	"/gitslice.core.v1.RepositoryService/ReadFiles":     true,
	"/gitslice.core.v1.RepositoryService/ReadFile":      true,
	"/gitslice.core.v1.RepositoryService/ResolvePath":   true,
}

// readOnlyAllowedStreamMethods lists every streaming gRPC method the mount
// daemon is permitted to invoke.
var readOnlyAllowedStreamMethods = map[string]bool{
	"/gitslice.core.v1.RepositoryService/Checkout": true,
	"/gitslice.core.v1.BlobService/ReadBlobStream": true,
}

// IsReadOnlyAllowedMethod reports whether fullMethod (in "/pkg.Service/Method"
// form) is permitted on a mountd read-only gRPC connection.
func IsReadOnlyAllowedMethod(fullMethod string) bool {
	return readOnlyAllowedUnaryMethods[fullMethod] || readOnlyAllowedStreamMethods[fullMethod]
}

// ReadOnlyUnaryInterceptor returns a gRPC UnaryClientInterceptor that refuses
// every unary RPC outside mountd's read-only allowlist with PermissionDenied.
func ReadOnlyUnaryInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if !readOnlyAllowedUnaryMethods[method] {
			return grpcstatus.Errorf(codes.PermissionDenied, "mountd read-only client blocks RPC %s", method)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// ReadOnlyStreamInterceptor returns a gRPC StreamClientInterceptor that refuses
// every streaming RPC outside mountd's read-only allowlist with PermissionDenied.
func ReadOnlyStreamInterceptor() grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		if !readOnlyAllowedStreamMethods[method] {
			return nil, grpcstatus.Errorf(codes.PermissionDenied, "mountd read-only client blocks stream RPC %s", method)
		}
		return streamer(ctx, desc, cc, method, opts...)
	}
}

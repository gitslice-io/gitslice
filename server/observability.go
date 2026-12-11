package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"gitslice.io/gitslice/contracts/clientversion"
	"gitslice.io/gitslice/server/internal/metrics"
	"gitslice.io/gitslice/server/internal/requestid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var (
	grpcRequestsTotal = metrics.NewCounter(
		"gitslice_grpc_requests_total",
		"gRPC requests by method and final status code.",
		"method",
		"code",
	)
	grpcRequestLatencySeconds = metrics.NewHistogram(
		"gitslice_grpc_request_latency_seconds",
		"gRPC request latency by method and final status code.",
		[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		"method",
		"code",
	)
	clientRequestsTotal = metrics.NewCounter(
		"gitslice_client_requests_total",
		"RPC requests by normalized client kind and version bucket.",
		"client",
		"version",
	)
	deprecatedRPCRequestsTotal = metrics.NewCounter(
		"gitslice_deprecated_rpc_requests_total",
		"Requests to deprecated compatibility RPCs by method, client, and version.",
		"method",
		"client",
		"version",
	)
	clientVersionPolicyTotal = metrics.NewCounter(
		"gitslice_client_version_policy_total",
		"CLI version policy warnings and rejections by action, client, and version.",
		"action",
		"client",
		"version",
	)
)

func recordClientVersionPolicy(action string, info clientversion.Info) {
	clientVersionPolicyTotal.Inc(metrics.Labels{
		"action":  action,
		"client":  info.Client,
		"version": info.Version,
	})
}

func requestIDUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id := requestid.New()
		_ = grpc.SetHeader(ctx, metadata.Pairs("x-request-id", id))
		return handler(requestid.With(ctx, id), req)
	}
}

func requestIDStreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		id := requestid.New()
		_ = stream.SetHeader(metadata.Pairs("x-request-id", id))
		return handler(srv, &contextServerStream{
			ServerStream: stream,
			ctx:          requestid.With(stream.Context(), id),
		})
	}
}

func grpcMetricsUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		recordGRPCRequest(ctx, info.FullMethod, status.Code(err), time.Since(start), err)
		return resp, err
	}
}

func grpcMetricsStreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		start := time.Now()
		err := handler(srv, stream)
		recordGRPCRequest(stream.Context(), info.FullMethod, status.Code(err), time.Since(start), err)
		return err
	}
}

type connectObservabilityInterceptor struct{}

func connectMetricsInterceptor() connect.Interceptor {
	return connectObservabilityInterceptor{}
}

func (connectObservabilityInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ci := clientInfoFromHTTPHeader(req.Header())
		ctx = clientversion.WithContext(ctx, ci)
		start := time.Now()
		resp, err := next(ctx, req)
		recordGRPCRequest(ctx, req.Spec().Procedure, connectStatusCode(err), time.Since(start), err)
		return resp, err
	}
}

func (connectObservabilityInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (connectObservabilityInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ci := clientInfoFromHTTPHeader(conn.RequestHeader())
		ctx = clientversion.WithContext(ctx, ci)
		start := time.Now()
		err := next(ctx, conn)
		recordGRPCRequest(ctx, conn.Spec().Procedure, connectStatusCode(err), time.Since(start), err)
		return err
	}
}

func connectStatusCode(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return codes.Code(connectErr.Code())
	}
	return status.Code(err)
}

func recordGRPCRequest(ctx context.Context, method string, code codes.Code, duration time.Duration, err error) {
	codeLabel := code.String()
	labels := metrics.Labels{"method": method, "code": codeLabel}
	grpcRequestsTotal.Inc(labels)
	grpcRequestLatencySeconds.Observe(duration.Seconds(), labels)

	ci := clientInfoFromGRPCContext(ctx)
	clientRequestsTotal.Inc(metrics.Labels{
		"client":  ci.Client,
		"version": ci.Version,
	})
	if isDeprecatedRPCMethod(method) {
		deprecatedRPCRequestsTotal.Inc(metrics.Labels{
			"method":  method,
			"client":  ci.Client,
			"version": ci.Version,
		})
	}

	id, _ := requestid.From(ctx)
	args := []any{
		"request_id", id,
		"grpc_method", method,
		"grpc_code", codeLabel,
		"client", ci.Client,
		"client_version", ci.Version,
		"duration_ms", duration.Milliseconds(),
	}
	if err != nil {
		args = append(args, "error", err)
		slog.WarnContext(ctx, "grpc request failed", args...)
		return
	}
	slog.InfoContext(ctx, "grpc request completed", args...)
}

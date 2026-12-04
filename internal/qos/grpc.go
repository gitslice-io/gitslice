package qos

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"

	"gitslice.io/gitslice/internal/authctx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// UnaryServerInterceptor enforces priority-based load shedding and per-tenant
// QoS fairness on unary gRPC calls. It should run after authentication so
// authctx.SubjectID(ctx) identifies the tenant.
func (c *Controller) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if c == nil || c.cfg.Disabled || IsExemptMethod(info.FullMethod) {
			return handler(ctx, req)
		}
		priority := Classify(grpcIncomingHeader(ctx, PriorityHeader), info.FullMethod)
		tenant := c.grpcTenantFromContext(ctx)
		lease, err := c.Acquire(ctx, Request{
			Priority:  priority,
			Tenant:    tenant,
			Method:    info.FullMethod,
			Transport: "grpc",
		})
		if err != nil {
			return nil, grpcErrorFromAcquire(ctx, err, nil)
		}
		defer lease.Release()
		return handler(WithPriority(ctx, priority), req)
	}
}

// StreamServerInterceptor enforces priority-based load shedding and per-tenant
// QoS fairness on streaming gRPC calls. Health checks and long-lived passive
// streams (AgentService/Connect, CheckService/StreamCheckRun) are exempted.
func (c *Controller) StreamServerInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if c == nil || c.cfg.Disabled || IsExemptMethod(info.FullMethod) {
			return handler(srv, stream)
		}
		ctx := stream.Context()
		priority := Classify(grpcIncomingHeader(ctx, PriorityHeader), info.FullMethod)
		tenant := c.grpcTenantFromContext(ctx)
		lease, err := c.Acquire(ctx, Request{
			Priority:  priority,
			Tenant:    tenant,
			Method:    info.FullMethod,
			Transport: "grpc",
		})
		if err != nil {
			return grpcErrorFromAcquire(ctx, err, stream)
		}
		defer lease.Release()
		return handler(srv, &priorityServerStream{
			ServerStream: stream,
			ctx:          WithPriority(ctx, priority),
		})
	}
}

type priorityServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *priorityServerStream) Context() context.Context {
	return s.ctx
}

func grpcErrorFromAcquire(ctx context.Context, err error, stream grpc.ServerStream) error {
	var rej *RejectionError
	if errors.As(err, &rej) {
		md := metadata.Pairs(
			"retry-after", strconv.Itoa(rej.RetryAfterSeconds()),
			"x-gitslice-qos-reason", string(rej.Reason),
			PriorityHeader, rej.Priority.String(),
		)
		if stream != nil {
			stream.SetTrailer(md)
		} else {
			_ = grpc.SetTrailer(ctx, md)
		}
		return status.Errorf(
			codes.ResourceExhausted,
			"qos: request shed (%s, priority=%s, retry_after=%ds)",
			rej.Reason,
			rej.Priority,
			rej.RetryAfterSeconds(),
		)
	}
	return status.FromContextError(err).Err()
}

func grpcIncomingHeader(ctx context.Context, key string) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func (c *Controller) grpcTenantFromContext(ctx context.Context) string {
	if subjectID, ok := authctx.SubjectID(ctx); ok && subjectID != "" {
		return "subject:" + subjectID
	}
	if c != nil && c.cfg.GRPCClientIP != nil {
		if ipKey := strings.TrimSpace(c.cfg.GRPCClientIP(ctx)); ipKey != "" {
			return normalizeIPTenantKey(ipKey)
		}
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		host, _, err := net.SplitHostPort(p.Addr.String())
		if err == nil && strings.TrimSpace(host) != "" {
			return normalizeIPTenantKey(host)
		}
		if raw := strings.TrimSpace(p.Addr.String()); raw != "" {
			return normalizeIPTenantKey(raw)
		}
	}
	return "anonymous"
}

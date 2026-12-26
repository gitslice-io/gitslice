package server

import (
	"context"
	"net/http"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/rpclimits"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/qos"
	"gitslice.io/gitslice/server/service"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
)

// NewCombinedGRPCGatewayHandler multiplexes HTTP/2 gRPC requests and HTTP
// gateway traffic (ConnectRPC, health, and Git smart HTTP) over a single h2c
// listener.
func NewCombinedGRPCGatewayHandler(grpcServer *grpc.Server, gateway http.Handler) http.Handler {
	return newCombinedServerHandler(grpcServer, gateway, nil)
}

func newCombinedServerHandler(grpcServer *grpc.Server, gateway http.Handler, gate *activity.Gate) http.Handler {
	boundedGateway := withNonStreamingDeadlines(gateway, gatewayReadTimeout, gatewayWriteTimeout)
	inner := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
			return
		}
		boundedGateway.ServeHTTP(w, r)
	}))
	// Apply activity tracking inside h2c.NewHandler so each HTTP/2 stream has
	// its individual path/method inspected (rather than holding the connection's
	// PRI * HTTP/2.0 upgrade request in-flight for the lifetime of the socket).
	if gate != nil {
		inner = gate.Middleware(inner)
	}
	return h2c.NewHandler(inner, &http2.Server{
		// Receive windows for uploads (UploadBlobs, blob streams); the
		// defaults (1 MiB) cap a batch upload at a window per round trip.
		MaxUploadBufferPerStream:     4 << 20,
		MaxUploadBufferPerConnection: 16 << 20,
	})
}

func withNonStreamingDeadlines(next http.Handler, readTimeout, writeTimeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isStreamingHTTPRequest(r) {
			rc := http.NewResponseController(w)
			now := time.Now()
			_ = rc.SetReadDeadline(now.Add(readTimeout))
			_ = rc.SetWriteDeadline(now.Add(writeTimeout))
		}
		next.ServeHTTP(w, r)
	})
}

func withStreamingHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if streamingProcedures[r.URL.Path] || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
			w.Header().Set("X-Accel-Buffering", "no")
			w.Header().Set("Cache-Control", "no-cache, no-transform")
		}
		next.ServeHTTP(w, r)
	})
}

func isStreamingHTTPRequest(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/git/") {
		return true
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "application/grpc") || strings.HasPrefix(ct, "application/connect+") {
		return true
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		return true
	}
	return streamingProcedures[r.URL.Path]
}

func newServerQoSController(cfg Config, limiters *serverLimiters) *qos.Controller {
	qcfg := cfg.QoS
	if qcfg.IsZero() {
		qcfg = qos.DefaultConfig()
	}
	var proxies trustedProxies
	if limiters != nil {
		proxies = limiters.proxies
	}
	if qcfg.HTTPClientIP == nil {
		qcfg.HTTPClientIP = func(r *http.Request) string {
			return "ip:" + httpClientIPWithProxies(r, proxies)
		}
	}
	if qcfg.GRPCClientIP == nil {
		qcfg.GRPCClientIP = func(ctx context.Context) string {
			return grpcPeerIPKeyWithProxies(ctx, proxies)
		}
	}
	return qos.New(qcfg)
}

type grpcServerOpts struct {
	qosCtrl      *qos.Controller
	clientPolicy ClientPolicyConfig
	analytics    analytics.Client
}

// NewPrincipalGRPCServer builds a gRPC server hosting all Gitslice core
// services with bearer-token authentication via resolve and optional rate
// limiting and client version policy from cfgs.
func NewPrincipalGRPCServer(resolve PrincipalResolver, handlers *service.Handlers, cfgs ...Config) *grpc.Server {
	var cfg Config
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	limiters := newServerLimiters(cfg)
	srv, _ := newPrincipalGRPCServerWithOpts(resolve, handlers, limiters, grpcServerOpts{
		qosCtrl:      newServerQoSController(cfg, limiters),
		clientPolicy: cfg.ClientPolicy,
	})
	return srv
}

func newPrincipalGRPCServer(resolve PrincipalResolver, handlers *service.Handlers, limiters *serverLimiters, qosCtrl ...*qos.Controller) *grpc.Server {
	var ctrl *qos.Controller
	if len(qosCtrl) > 0 {
		ctrl = qosCtrl[0]
	}
	srv, _ := newPrincipalGRPCServerWithHealth(resolve, handlers, limiters, ctrl)
	return srv
}

func newPrincipalGRPCServerWithHealth(resolve PrincipalResolver, handlers *service.Handlers, limiters *serverLimiters, qosCtrl ...*qos.Controller) (*grpc.Server, *health.Server) {
	var ctrl *qos.Controller
	if len(qosCtrl) > 0 {
		ctrl = qosCtrl[0]
	}
	return newPrincipalGRPCServerWithOpts(resolve, handlers, limiters, grpcServerOpts{qosCtrl: ctrl})
}

func newPrincipalGRPCServerWithOpts(resolve PrincipalResolver, handlers *service.Handlers, limiters *serverLimiters, opts grpcServerOpts) (*grpc.Server, *health.Server) {
	guard := newRPCGuard(resolve, limiters)
	activityTracker := newClientActivityTracker(opts.analytics)
	unaryInterceptors := []grpc.UnaryServerInterceptor{
		requestIDUnaryInterceptor(),
		clientInfoUnaryInterceptor(),
		grpcMetricsUnaryInterceptor(),
		versionPolicyUnaryInterceptor(opts.clientPolicy),
		guard.grpcUnaryInterceptor(),
	}
	streamInterceptors := []grpc.StreamServerInterceptor{
		requestIDStreamInterceptor(),
		clientInfoStreamInterceptor(),
		grpcMetricsStreamInterceptor(),
		versionPolicyStreamInterceptor(opts.clientPolicy),
		guard.grpcStreamInterceptor(),
	}
	if activityTracker != nil {
		unaryInterceptors = append(unaryInterceptors, clientAnalyticsUnaryInterceptor(activityTracker))
		streamInterceptors = append(streamInterceptors, clientAnalyticsStreamInterceptor(activityTracker))
	}
	if opts.qosCtrl != nil {
		unaryInterceptors = append(unaryInterceptors, opts.qosCtrl.UnaryServerInterceptor())
		streamInterceptors = append(streamInterceptors, opts.qosCtrl.StreamServerInterceptor())
	}
	grpcServer := grpc.NewServer(
		grpc.MaxRecvMsgSize(rpclimits.MaxUnaryMessageBytes),
		grpc.MaxSendMsgSize(rpclimits.MaxUnaryMessageBytes),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.ChainUnaryInterceptor(unaryInterceptors...),
		grpc.ChainStreamInterceptor(streamInterceptors...),
	)
	corev1.RegisterAuthServiceServer(grpcServer, handlers.Auth)
	corev1.RegisterRepositoryServiceServer(grpcServer, handlers.Repository)
	corev1.RegisterBlobServiceServer(grpcServer, handlers.Blob)
	corev1.RegisterSliceServiceServer(grpcServer, handlers.Slice)
	corev1.RegisterWorkspaceServiceServer(grpcServer, handlers.Workspace)
	corev1.RegisterChangesetServiceServer(grpcServer, handlers.Changeset)
	corev1.RegisterChangesetStackServiceServer(grpcServer, handlers.Stack)
	corev1.RegisterRunnerServiceServer(grpcServer, handlers.Runner)
	corev1.RegisterAgentServiceServer(grpcServer, handlers.Agent)
	corev1.RegisterCheckServiceServer(grpcServer, handlers.Check)
	corev1.RegisterSecretServiceServer(grpcServer, handlers.Secret)
	corev1.RegisterIssueServiceServer(grpcServer, handlers.Issue)
	corev1.RegisterCacheServiceServer(grpcServer, handlers.Cache)
	corev1.RegisterReleaseServiceServer(grpcServer, handlers.Release)
	corev1.RegisterCodeIntelServiceServer(grpcServer, handlers.CodeIntel)
	corev1.RegisterNotificationServiceServer(grpcServer, handlers.Notification)
	corev1.RegisterAutomationServiceServer(grpcServer, handlers.Automation)
	corev1.RegisterAutomationRunServiceServer(grpcServer, handlers.AutomationRun)
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthv1.HealthCheckResponse_SERVING)
	healthv1.RegisterHealthServer(grpcServer, healthServer)
	return grpcServer, healthServer
}

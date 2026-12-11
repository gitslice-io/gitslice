package server

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/clientversion"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/metrics"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type recordingAnalytics struct {
	mu       sync.Mutex
	events   []analytics.Event
	identifs []struct {
		id    string
		props map[string]any
	}
}

func (r *recordingAnalytics) Capture(_ context.Context, e analytics.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recordingAnalytics) Identify(_ context.Context, distinctID string, props map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.identifs = append(r.identifs, struct {
		id    string
		props map[string]any
	}{id: distinctID, props: props})
}

func (r *recordingAnalytics) Close() error { return nil }

func TestClientPolicyConfigValidate(t *testing.T) {
	if err := (ClientPolicyConfig{}).Validate(); err != nil {
		t.Fatalf("empty config: %v", err)
	}
	if err := (ClientPolicyConfig{MinCLIVersion: "v0.4.0", WarnCLIVersion: "v0.5.0"}).Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if err := (ClientPolicyConfig{MinCLIVersion: "not-a-semver"}).Validate(); err == nil {
		t.Fatal("expected error for invalid MinCLIVersion")
	}
	if err := (ClientPolicyConfig{WarnCLIVersion: "v1.2"}).Validate(); err == nil {
		t.Fatal("expected error for invalid WarnCLIVersion")
	}
	if err := (ClientPolicyConfig{MinCLIVersion: "v0.6.0", WarnCLIVersion: "v0.5.0"}).Validate(); err == nil {
		t.Fatal("expected error when MinCLIVersion > WarnCLIVersion")
	}
}

func TestClientVersionPolicyAndPostHogTracking(t *testing.T) {
	mem := memory.New()
	tracker := &recordingAnalytics{}
	handlers := service.New(service.Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}, mem.Objects, tracker)
	resolve := func(_ context.Context, token string) (*authctx.Principal, error) {
		if token == "tok_alice" {
			return &authctx.Principal{SubjectID: "user_alice"}, nil
		}
		return nil, status.Error(codes.Unauthenticated, "invalid token")
	}
	limiters := newServerLimiters(Config{RateLimit: RateLimitConfig{Disabled: true}})
	grpcSrv, _ := newPrincipalGRPCServerWithOpts(resolve, handlers, limiters, grpcServerOpts{
		clientPolicy: ClientPolicyConfig{
			MinCLIVersion:      "v0.4.0",
			WarnCLIVersion:     "v0.5.0",
			DeprecationMessage: "See https://gitslice.io/releases.",
		},
		analytics: tracker,
	})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(grpcSrv.Stop)

	dialWithUA := func(ua string) *grpc.ClientConn {
		t.Helper()
		opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
		if ua != "" {
			opts = append(opts, grpc.WithUserAgent(ua))
		}
		conn, err := grpc.NewClient(lis.Addr().String(), opts...)
		if err != nil {
			t.Fatalf("dial(%q): %v", ua, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	authCtx := func() context.Context {
		return metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer tok_alice"))
	}

	// 1. CLI v0.3.9 is below MinCLIVersion (v0.4.0) -> rejected with FailedPrecondition.
	tooOld := dialWithUA(clientversion.FormatUserAgent(clientversion.KindCLI, "v0.3.9", "linux", "amd64"))
	_, err = corev1.NewSliceServiceClient(tooOld).ListSlices(authCtx(), &corev1.ListSlicesRequest{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "gs upgrade") || !strings.Contains(err.Error(), "v0.4.0") {
		t.Fatalf("too-old CLI err = %v, want FailedPrecondition mentioning gs upgrade and v0.4.0", err)
	}
	// Health and ReleaseService stay reachable so gs upgrade works.
	if _, err := healthv1.NewHealthClient(tooOld).Check(context.Background(), &healthv1.HealthCheckRequest{}); err != nil {
		t.Fatalf("health check must stay exempt for old CLI: %v", err)
	}
	if _, err := corev1.NewReleaseServiceClient(tooOld).ListReleases(context.Background(), &corev1.ListReleasesRequest{}); status.Code(err) == codes.FailedPrecondition {
		t.Fatalf("ReleaseService must stay exempt from MinCLIVersion, got %v", err)
	}

	// 2. Legacy pre-tracking CLI (bare grpc-go UA) is also rejected when MinCLIVersion is set.
	legacyConn := dialWithUA("")
	_, err = corev1.NewSliceServiceClient(legacyConn).ListSlices(authCtx(), &corev1.ListSlicesRequest{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "legacy gs client") {
		t.Fatalf("legacy CLI err = %v, want FailedPrecondition for legacy gs client", err)
	}

	// 3. CLI v0.4.5 is >= MinCLIVersion and < WarnCLIVersion -> succeeds with warning headers
	// and emits a debounced PostHog client_active + Identify event.
	warnConn := dialWithUA(clientversion.FormatUserAgent(clientversion.KindCLI, "v0.4.5", "darwin", "arm64"))
	var hdr metadata.MD
	if _, err := corev1.NewAuthServiceClient(warnConn).GetAuthStatus(authCtx(), &corev1.GetAuthStatusRequest{}, grpc.Header(&hdr)); err != nil {
		t.Fatalf("warn CLI GetAuthStatus: %v", err)
	}
	notices := hdr.Get(clientversion.HeaderDeprecationNotice)
	if len(notices) == 0 || !strings.Contains(notices[0], "v0.4.5") || !strings.Contains(notices[0], "v0.5.0") || !strings.Contains(notices[0], "https://gitslice.io/releases") {
		t.Fatalf("expected deprecation notice header, got %v", hdr)
	}
	if got := hdr.Get(clientversion.HeaderMinCLIVersion); len(got) != 1 || got[0] != "v0.4.0" {
		t.Fatalf("x-gs-min-cli-version = %v, want [v0.4.0]", got)
	}
	if got := hdr.Get(clientversion.HeaderWarnCLIVersion); len(got) != 1 || got[0] != "v0.5.0" {
		t.Fatalf("x-gs-warn-cli-version = %v, want [v0.5.0]", got)
	}
	// Second call from the same user+version within the window is debounced in PostHog.
	if _, err := corev1.NewAuthServiceClient(warnConn).GetAuthStatus(authCtx(), &corev1.GetAuthStatusRequest{}); err != nil {
		t.Fatalf("second GetAuthStatus: %v", err)
	}

	// 4. Current CLI v0.5.0 succeeds with NO deprecation header.
	okConn := dialWithUA(clientversion.FormatUserAgent(clientversion.KindCLI, "v0.5.0", "linux", "amd64"))
	var okHdr metadata.MD
	if _, err := corev1.NewAuthServiceClient(okConn).GetAuthStatus(authCtx(), &corev1.GetAuthStatusRequest{}, grpc.Header(&okHdr)); err != nil {
		t.Fatalf("ok CLI GetAuthStatus: %v", err)
	}
	if got := okHdr.Get(clientversion.HeaderDeprecationNotice); len(got) != 0 {
		t.Fatalf("unexpected deprecation header on current CLI: %v", got)
	}

	// 5. Dev build is exempt from both MinCLIVersion and WarnCLIVersion.
	devConn := dialWithUA(clientversion.FormatUserAgent(clientversion.KindCLI, "dev", "linux", "amd64"))
	var devHdr metadata.MD
	if _, err := corev1.NewAuthServiceClient(devConn).GetAuthStatus(authCtx(), &corev1.GetAuthStatusRequest{}, grpc.Header(&devHdr)); err != nil {
		t.Fatalf("dev CLI GetAuthStatus: %v", err)
	}
	if got := devHdr.Get(clientversion.HeaderDeprecationNotice); len(got) != 0 {
		t.Fatalf("unexpected deprecation header on dev CLI: %v", got)
	}

	// 6. Deprecated AgentService call is tracked in PostHog and Prometheus.
	_, _ = corev1.NewAgentServiceClient(warnConn).ListDaemons(authCtx(), &corev1.ListDaemonsRequest{})

	// Verify PostHog captures & debounce.
	tracker.mu.Lock()
	var activeFor045, deprecatedCalls int
	for _, ev := range tracker.events {
		if ev.Name == analytics.EventClientActive && ev.DistinctID == "user_alice" && ev.Props[analytics.PropClientVersion] == "v0.4.5" {
			activeFor045++
			if ev.Props[analytics.PropClientOS] != "darwin" || ev.Props[analytics.PropClientArch] != "arm64" {
				t.Errorf("unexpected platform props: %+v", ev.Props)
			}
		}
		if ev.Name == analytics.EventDeprecatedRPCCalled && ev.Props[analytics.PropMethod] == "/gitslice.core.v1.AgentService/ListDaemons" {
			deprecatedCalls++
		}
	}
	identifyCount := len(tracker.identifs)
	tracker.mu.Unlock()
	if activeFor045 != 1 {
		t.Fatalf("expected exactly 1 debounced client_active event for v0.4.5, got %d", activeFor045)
	}
	if deprecatedCalls != 1 {
		t.Fatalf("expected 1 deprecated_rpc_called event for AgentService/ListDaemons, got %d", deprecatedCalls)
	}
	if identifyCount == 0 {
		t.Fatal("expected Identify to update user CLI version properties")
	}

	// Verify Prometheus metrics include client version and deprecated RPC counters.
	var prom bytes.Buffer
	metrics.WritePrometheus(&prom)
	out := prom.String()
	for _, want := range []string{
		`gitslice_client_requests_total{client="cli",version="v0.4.5"}`,
		`gitslice_deprecated_rpc_requests_total{method="/gitslice.core.v1.AgentService/ListDaemons",client="cli",version="v0.4.5"}`,
		`gitslice_client_version_policy_total{action="warn",client="cli",version="v0.4.5"}`,
		`gitslice_client_version_policy_total{action="reject",client="cli",version="v0.3.9"}`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected Prometheus output to contain %s", want)
		}
	}
}

func TestClientActivityTrackerWindowExpiry(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tracker := newClientActivityTracker(&recordingAnalytics{})
	tracker.now = func() time.Time { return now }
	key := clientActivityKey{subjectID: "u1", client: "cli", version: "v0.5.0"}
	if !tracker.shouldEmit(key) {
		t.Fatal("first emit should succeed")
	}
	if tracker.shouldEmit(key) {
		t.Fatal("second emit inside window should be debounced")
	}
	now = now.Add(clientActivityWindow + time.Second)
	if !tracker.shouldEmit(key) {
		t.Fatal("emit after window expiry should succeed")
	}
}

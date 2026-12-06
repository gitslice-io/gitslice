package qos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/metrics"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestPriorityClassification(t *testing.T) {
	tests := []struct {
		header string
		method string
		want   Priority
	}{
		{"", "/gitslice.core.v1.RepositoryService/ReadFiles", PriorityInteractive},
		{"", "/gitslice.core.v1.ChangesetService/SubmitChangeset", PriorityInteractive},
		{"background", "/gitslice.core.v1.RepositoryService/ReadFiles", PriorityBackground},
		{"BACKGROUND", "/gitslice.core.v1.RepositoryService/ReadFiles", PriorityBackground},
		{"bulk", "/gitslice.core.v1.RepositoryService/ReadFiles", PriorityBulk},
		// Downgrade-only (M4): header cannot upgrade bulk-default methods to interactive/background!
		{"interactive", "/gitslice.core.v1.RepositoryService/ImportGitCommitBatch", PriorityBulk},
		{"background", "/gitslice.core.v1.RepositoryService/ImportGitRepositoryStream", PriorityBulk},
		{"", "/gitslice.core.v1.RepositoryService/ImportGitCommitBatch", PriorityBulk},
		{"", "/gitslice.core.v1.RepositoryService/ImportGitRepository", PriorityBulk},
		{"", "/gitslice.core.v1.RepositoryService/ImportGitRepositoryStream", PriorityBulk},
		{"bogus", "/gitslice.core.v1.RepositoryService/ListDirectory", PriorityInteractive},
	}
	for _, tc := range tests {
		if got := Classify(tc.header, tc.method); got != tc.want {
			t.Errorf("Classify(%q, %q) = %s, want %s", tc.header, tc.method, got, tc.want)
		}
	}

	// Outgoing priority metadata helper replaces prior value without duplicates.
	ctx := WithOutgoingPriority(context.Background(), PriorityBulk)
	ctx = WithOutgoingPriority(ctx, PriorityBackground)
	if p, ok := PriorityFromContext(ctx); !ok || p != PriorityBackground {
		t.Fatalf("PriorityFromContext = (%s, %v), want (background, true)", p, ok)
	}
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		t.Fatal("missing outgoing metadata")
	}
	if vals := md.Get(PriorityHeader); len(vals) != 1 || vals[0] != "background" {
		t.Fatalf("outgoing %s = %v, want [background]", PriorityHeader, vals)
	}
}

func TestConcurrencyWatermarksAndInteractiveReservation(t *testing.T) {
	ctrl := New(Config{
		MaxInflight:             10,
		BulkShedThreshold:       0.70, // shed bulk at >= 7/10
		BackgroundShedThreshold: 0.85, // shed background at >= 9/10 (8/10=0.80 < 0.85, 9/10=0.90 >= 0.85)
		RetryAfter:              2 * time.Second,
	})
	ctx := context.Background()

	// Fill 7 slots (70% utilization).
	var leases []*Lease
	for i := 0; i < 7; i++ {
		l, err := ctrl.Acquire(ctx, Request{Priority: PriorityBulk, Tenant: "t1"})
		if err != nil {
			t.Fatalf("slot %d bulk acquire failed unexpectedly: %v", i, err)
		}
		leases = append(leases, l)
	}

	// At 70%: bulk must be shed, background and interactive still admitted.
	if _, err := ctrl.Acquire(ctx, Request{Priority: PriorityBulk, Tenant: "t2"}); err == nil {
		t.Fatal("expected bulk request to be shed at 70% utilization")
	} else {
		var rej *RejectionError
		if !errors.As(err, &rej) || rej.Reason != ReasonBulkWatermark || rej.RetryAfterSeconds() != 2 {
			t.Fatalf("unexpected bulk rejection: %v", err)
		}
	}

	// 8th slot (7 -> 8) admitted for background (floor(10 * 0.85) = 8).
	l8, err := ctrl.Acquire(ctx, Request{Priority: PriorityBackground, Tenant: "t2"})
	if err != nil {
		t.Fatalf("slot 8 background acquire failed: %v", err)
	}
	leases = append(leases, l8)

	// At 8/10 (bgCap = floor(10 * 0.85) = 8): background must be shed, reserving
	// slots 9 and 10 exclusively for interactive!
	if _, err := ctrl.Acquire(ctx, Request{Priority: PriorityBackground, Tenant: "t3"}); err == nil {
		t.Fatal("expected background request to be shed at background watermark")
	} else {
		var rej *RejectionError
		if !errors.As(err, &rej) || rej.Reason != ReasonBackgroundWatermark {
			t.Fatalf("unexpected background rejection: %v", err)
		}
	}

	// Slots 9 and 10 reserved exclusively for interactive succeed!
	l9, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "human1"})
	if err != nil {
		t.Fatalf("interactive slot 9 failed: %v", err)
	}
	leases = append(leases, l9)
	l10, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "human2"})
	if err != nil {
		t.Fatalf("interactive slot 10 failed: %v", err)
	}
	leases = append(leases, l10)

	// At 100%: even interactive hits global capacity.
	if _, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "human3"}); err == nil {
		t.Fatal("expected global capacity rejection at 100%")
	} else {
		var rej *RejectionError
		if !errors.As(err, &rej) || rej.Reason != ReasonGlobalCapacity {
			t.Fatalf("unexpected global rejection: %v", err)
		}
	}

	st := ctrl.Stats()
	if st.TotalInflight != 10 || st.Bulk != 7 || st.Background != 1 || st.Interactive != 2 {
		t.Fatalf("unexpected stats at full load: %+v", st)
	}

	// Release all slots (including double-release idempotency test).
	for _, l := range leases {
		l.Release()
		l.Release()
	}
	st = ctrl.Stats()
	if st.TotalInflight != 0 || st.ActiveTenants != 0 || st.Bulk != 0 || st.Background != 0 || st.Interactive != 0 {
		t.Fatalf("expected all slots released cleanly, got %+v", st)
	}
}

func TestPerTenantConcurrencyAndTokenBucketFairness(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctrl := New(Config{
		MaxInflight:          20,
		MaxPerTenantInflight: 3,
		TenantRPS:            2,
		TenantBurst:          4,
		RetryAfter:           time.Second,
		Now:                  func() time.Time { return now },
	})
	ctx := context.Background()

	// Runaway tenant A fills its per-tenant concurrency cap (3).
	var aLeases []*Lease
	for i := 0; i < 3; i++ {
		l, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "subject:runaway"})
		if err != nil {
			t.Fatalf("runaway slot %d failed: %v", i, err)
		}
		aLeases = append(aLeases, l)
	}
	// 4th concurrent request from runaway tenant is rejected by tenant concurrency cap.
	if _, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "subject:runaway"}); err == nil {
		t.Fatal("expected runaway tenant to hit per-tenant concurrency cap")
	} else {
		var rej *RejectionError
		if !errors.As(err, &rej) || rej.Reason != ReasonTenantConcurrency {
			t.Fatalf("unexpected rejection reason: %v", err)
		}
	}

	// Meanwhile, another tenant B is completely unstarved!
	bLease, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "subject:normal"})
	if err != nil {
		t.Fatalf("normal tenant starved by runaway tenant: %v", err)
	}
	bLease.Release()

	// Release runaway leases; runaway has 1 token left out of burst 4.
	for _, l := range aLeases {
		l.Release()
	}
	l4, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "subject:runaway"})
	if err != nil {
		t.Fatalf("4th burst token failed: %v", err)
	}
	l4.Release()

	// 5th rapid request hits per-tenant token-bucket limit.
	if _, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "subject:runaway"}); err == nil {
		t.Fatal("expected tenant token-bucket rejection")
	} else {
		var rej *RejectionError
		if !errors.As(err, &rej) || rej.Reason != ReasonTenantRateLimit {
			t.Fatalf("unexpected rate-limit rejection: %v", err)
		}
	}

	// Advance clock by 1s (refills 2 tokens at 2 RPS) -> runaway admitted again.
	now = now.Add(time.Second)
	l5, err := ctrl.Acquire(ctx, Request{Priority: PriorityInteractive, Tenant: "subject:runaway"})
	if err != nil {
		t.Fatalf("expected token refill after 1s, got %v", err)
	}
	l5.Release()
}

func TestZeroLeaksOnCanceledContextAndPanics(t *testing.T) {
	ctrl := New(Config{MaxInflight: 4})

	// 1. Pre-canceled context never acquires a slot.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if l, err := ctrl.Acquire(canceledCtx, Request{Priority: PriorityInteractive, Tenant: "t"}); err == nil || l != nil {
		t.Fatalf("expected canceled Acquire to fail, got (%v, %v)", l, err)
	}
	if ctrl.Stats().TotalInflight != 0 {
		t.Fatalf("leaked slot on canceled Acquire: %+v", ctrl.Stats())
	}

	// 2. Panic inside gRPC unary handler releases slot.
	unary := ctrl.UnaryServerInterceptor()
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected panic to propagate")
			}
		}()
		_, _ = unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/gitslice.core.v1.RepositoryService/ReadFiles"}, func(ctx context.Context, req any) (any, error) {
			if ctrl.Stats().TotalInflight != 1 {
				t.Errorf("expected inflight=1 inside handler, got %+v", ctrl.Stats())
			}
			panic("boom")
		})
	}()
	if ctrl.Stats().TotalInflight != 0 || ctrl.Stats().ActiveTenants != 0 {
		t.Fatalf("leaked slot after unary panic: %+v", ctrl.Stats())
	}

	// 3. Panic inside gRPC stream handler releases slot.
	streamInt := ctrl.StreamServerInterceptor()
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected stream panic to propagate")
			}
		}()
		_ = streamInt(nil, &fakeServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/gitslice.core.v1.BlobService/UploadBlobsStream"}, func(srv any, stream grpc.ServerStream) error {
			panic("stream boom")
		})
	}()
	if ctrl.Stats().TotalInflight != 0 {
		t.Fatalf("leaked slot after stream panic: %+v", ctrl.Stats())
	}

	// 4. Panic inside HTTP middleware releases slot.
	h := ctrl.HTTPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("http boom")
	}))
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected HTTP panic to propagate")
			}
		}()
		req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	if ctrl.Stats().TotalInflight != 0 {
		t.Fatalf("leaked slot after HTTP panic: %+v", ctrl.Stats())
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx     context.Context
	trailer metadata.MD
}

func (f *fakeServerStream) Context() context.Context  { return f.ctx }
func (f *fakeServerStream) SetTrailer(md metadata.MD) { f.trailer = md }

func TestGRPCAndHTTPMiddlewareResponsesAndExemptions(t *testing.T) {
	ctrl := New(Config{
		MaxInflight:             2,
		BulkShedThreshold:       0.50,
		BackgroundShedThreshold: 0.75,
		RetryAfter:              3 * time.Second,
	})

	// Hold 1 of 2 slots (50% utilization -> bulk shed, interactive allowed).
	held, err := ctrl.Acquire(context.Background(), Request{Priority: PriorityInteractive, Tenant: "subject:holder"})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	// gRPC unary bulk call is shed with ResourceExhausted.
	unary := ctrl.UnaryServerInterceptor()
	bulkCtx := metadata.NewIncomingContext(
		authctx.WithSubjectID(context.Background(), "ci-bot"),
		metadata.Pairs(PriorityHeader, "bulk"),
	)
	_, err = unary(bulkCtx, nil, &grpc.UnaryServerInfo{FullMethod: "/gitslice.core.v1.RepositoryService/ReadFiles"}, func(ctx context.Context, req any) (any, error) {
		t.Fatal("handler should not be called when shed")
		return nil, nil
	})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("gRPC shed status = %v, want ResourceExhausted", status.Code(err))
	}

	// gRPC stream bulk call sets retry-after trailer and returns ResourceExhausted.
	streamInt := ctrl.StreamServerInterceptor()
	fs := &fakeServerStream{ctx: bulkCtx}
	err = streamInt(nil, fs, &grpc.StreamServerInfo{FullMethod: "/gitslice.core.v1.BlobService/UploadBlobsStream"}, func(srv any, stream grpc.ServerStream) error {
		t.Fatal("stream handler should not be called when shed")
		return nil
	})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("gRPC stream shed status = %v, want ResourceExhausted", status.Code(err))
	}
	if vals := fs.trailer.Get("retry-after"); len(vals) != 1 || vals[0] != "3" {
		t.Fatalf("stream retry-after trailer = %v, want [3]", vals)
	}

	// Fill 2nd slot -> 100% full, verify health checks & daemon Connect stream are STILL exempt!
	held2, err := ctrl.Acquire(context.Background(), Request{Priority: PriorityInteractive, Tenant: "subject:holder2"})
	if err != nil {
		t.Fatal(err)
	}
	defer held2.Release()

	healthCalled := false
	_, err = unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/grpc.health.v1.Health/Check"}, func(ctx context.Context, req any) (any, error) {
		healthCalled = true
		return "ok", nil
	})
	if err != nil || !healthCalled {
		t.Fatalf("health check should bypass QoS at 100%% saturation: called=%v err=%v", healthCalled, err)
	}
	connectCalled := false
	err = streamInt(nil, &fakeServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: activity.DaemonConnectPath}, func(srv any, stream grpc.ServerStream) error {
		connectCalled = true
		return nil
	})
	if err != nil || !connectCalled {
		t.Fatalf("daemon Connect stream should bypass QoS at 100%% saturation: called=%v err=%v", connectCalled, err)
	}

	// Plain HTTP request returns 429 + Retry-After.
	mw := ctrl.HTTPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/git/acme/repo", nil)
	req.Header.Set(PriorityHeader, "bulk")
	mw.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("HTTP shed status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get(RetryAfterHeader); got != "3" {
		t.Fatalf("HTTP Retry-After = %q, want 3", got)
	}

	// ConnectRPC request returns HTTP 429 + Retry-After + Connect resource_exhausted JSON.
	cRec := httptest.NewRecorder()
	cReq := httptest.NewRequest(http.MethodPost, "/gitslice.core.v1.RepositoryService/ReadFiles", strings.NewReader("{}"))
	cReq.Header.Set("Content-Type", "application/json")
	cReq.Header.Set("Connect-Protocol-Version", "1")
	cReq.Header.Set(PriorityHeader, "background")
	mw.ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusTooManyRequests {
		t.Fatalf("Connect shed status = %d, want 429", cRec.Code)
	}
	if got := cRec.Header().Get(RetryAfterHeader); got != "3" {
		t.Fatalf("Connect Retry-After = %q, want 3", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(cRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("Connect error body not JSON: %v (%q)", err, cRec.Body.String())
	}
	if payload["code"] != "resource_exhausted" {
		t.Fatalf("Connect error code = %v, want resource_exhausted", payload["code"])
	}

	// /healthz bypasses QoS even at 100% saturation.
	hzRec := httptest.NewRecorder()
	mw.ServeHTTP(hzRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hzRec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", hzRec.Code)
	}
}

func TestPrometheusMetricsExported(t *testing.T) {
	ctrl := New(Config{
		MaxInflight:             2,
		BulkShedThreshold:       0.50,
		BackgroundShedThreshold: 0.90,
		MaxPerTenantInflight:    1,
	})
	l, err := ctrl.Acquire(context.Background(), Request{Priority: PriorityInteractive, Tenant: "metric-tenant"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ctrl.Acquire(context.Background(), Request{Priority: PriorityBulk, Tenant: "other"})
	_, _ = ctrl.Acquire(context.Background(), Request{Priority: PriorityInteractive, Tenant: "metric-tenant"})
	l.Release()

	var buf bytes.Buffer
	metrics.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		"gitslice_qos_inflight",
		"gitslice_qos_shed_total",
		"gitslice_qos_rejected_total",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Prometheus output missing metric %q:\n%s", want, out)
		}
	}
}

func TestConcurrentAcquireReleaseRaceSafety(t *testing.T) {
	ctrl := New(Config{
		MaxInflight:             16,
		BulkShedThreshold:       0.70,
		BackgroundShedThreshold: 0.85,
		MaxPerTenantInflight:    6,
		TenantRPS:               500,
		TenantBurst:             50,
	})
	var wg sync.WaitGroup
	priorities := []Priority{PriorityInteractive, PriorityBackground, PriorityBulk}
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tenant := "subject:u" + strconv.Itoa(id%5)
			p := priorities[id%len(priorities)]
			for i := 0; i < 100; i++ {
				lease, err := ctrl.Acquire(context.Background(), Request{
					Priority: p,
					Tenant:   tenant,
					Method:   "/gitslice.core.v1.RepositoryService/ReadFiles",
				})
				if err != nil {
					continue
				}
				lease.Release()
			}
		}(g)
	}
	wg.Wait()
	st := ctrl.Stats()
	if st.TotalInflight != 0 || st.ActiveTenants != 0 {
		t.Fatalf("leaked state after concurrent test: %+v", st)
	}
}

func TestQoSAuditFixesM2M3L1L4L5(t *testing.T) {
	// L5: MaxInflight=1 reserves the sole slot strictly for PriorityInteractive.
	one := New(Config{MaxInflight: 1, BulkShedThreshold: 0.70, BackgroundShedThreshold: 0.85})
	if _, err := one.Acquire(context.Background(), Request{Priority: PriorityBulk, Tenant: "t"}); err == nil {
		t.Fatal("MaxInflight=1 must shed bulk")
	}
	if _, err := one.Acquire(context.Background(), Request{Priority: PriorityBackground, Tenant: "t"}); err == nil {
		t.Fatal("MaxInflight=1 must shed background")
	}
	l, err := one.Acquire(context.Background(), Request{Priority: PriorityInteractive, Tenant: "t"})
	if err != nil {
		t.Fatalf("MaxInflight=1 must admit interactive: %v", err)
	}
	l.Release()

	// L5: explicit 0 threshold from env is preserved (sheds all bulk immediately).
	t.Setenv("GITSLICE_QOS_BULK_SHED_THRESHOLD", "0")
	envCfg := ConfigFromEnv()
	zeroBulk := New(envCfg)
	if _, err := zeroBulk.Acquire(context.Background(), Request{Priority: PriorityBulk, Tenant: "t"}); err == nil {
		t.Fatal("explicit GITSLICE_QOS_BULK_SHED_THRESHOLD=0 must shed bulk even at 0 inflight")
	}

	// M3: StreamCheckRun is exempted even at 100% saturation.
	if !IsExemptMethod("/gitslice.core.v1.CheckService/StreamCheckRun") {
		t.Fatal("CheckService/StreamCheckRun must be exempt from active RPC slot holding")
	}

	// L4: per-tenant priority headroom ensures a user's own background fetches cannot starve their interactive reads.
	pt := New(Config{
		MaxInflight:             100,
		MaxPerTenantInflight:    4,
		BulkShedThreshold:       0.50,
		BackgroundShedThreshold: 0.75, // tenant bg cap = floor(4*0.75) = 3, reserving slot 4 for interactive!
	})
	var bgLeases []*Lease
	for i := 0; i < 3; i++ {
		bl, err := pt.Acquire(context.Background(), Request{Priority: PriorityBackground, Tenant: "subject:alice"})
		if err != nil {
			t.Fatalf("tenant bg %d failed: %v", i, err)
		}
		bgLeases = append(bgLeases, bl)
	}
	if _, err := pt.Acquire(context.Background(), Request{Priority: PriorityBackground, Tenant: "subject:alice"}); err == nil {
		t.Fatal("4th tenant background request should shed to preserve interactive headroom")
	}
	il, err := pt.Acquire(context.Background(), Request{Priority: PriorityInteractive, Tenant: "subject:alice"})
	if err != nil {
		t.Fatalf("interactive request starved by own tenant background prefetch: %v", err)
	}
	il.Release()
	for _, bl := range bgLeases {
		bl.Release()
	}

	// M2 + L1: proxy-aware HTTPClientIP distinguishes clients behind LB & IPv6 /64 normalization + bounded buckets.
	proxied := New(Config{
		MaxInflight:          20,
		MaxPerTenantInflight: 1,
		TenantRPS:            100,
		TenantBurst:          10,
		MaxTenantBuckets:     32,
		HTTPClientIP: func(r *http.Request) string {
			return r.Header.Get("X-Real-IP")
		},
	})
	// Flood 100 distinct IPv6 /64 prefixes -> tenantBuckets stays bounded at MaxTenantBuckets!
	for i := 0; i < 100; i++ {
		req := httptest.NewRequest(http.MethodGet, "/git/acme/repo", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Real-IP", "2001:db8:"+strconv.Itoa(i)+"::1")
		tenant := proxied.httpTenantFromRequest(req)
		if !strings.HasSuffix(tenant, "::/64") {
			t.Fatalf("expected IPv6 /64 normalized tenant key, got %q", tenant)
		}
		lease, err := proxied.Acquire(context.Background(), Request{Priority: PriorityInteractive, Tenant: tenant})
		if err != nil {
			t.Fatalf("acquire %d failed: %v", i, err)
		}
		lease.Release()
	}
	proxied.mu.Lock()
	bucketCount := len(proxied.tenantBuckets)
	proxied.mu.Unlock()
	if bucketCount > 32 {
		t.Fatalf("tenantBuckets grew to %d, want <= 32", bucketCount)
	}
}

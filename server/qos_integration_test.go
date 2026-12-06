package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/qos"
	"gitslice.io/gitslice/server/service"
)

func TestServerQoSWiringConnectAndGRPC(t *testing.T) {
	ctrl := qos.New(qos.Config{
		MaxInflight:             2,
		BulkShedThreshold:       0.50,
		BackgroundShedThreshold: 0.75,
		RetryAfter:              2 * time.Second,
	})
	resolve := func(_ context.Context, _ string) (*authctx.Principal, error) {
		return &authctx.Principal{SubjectID: "subj-alice"}, nil
	}
	h := &service.Handlers{}

	// Occupy 1 of 2 global slots (50% >= BulkShedThreshold).
	held, err := ctrl.Acquire(context.Background(), qos.Request{
		Priority: qos.PriorityInteractive,
		Tenant:   "subject:other",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	// Connect handler sheds bulk request with 429 + Retry-After.
	api := newPrincipalConnectHandler(resolve, h, nil, "", ctrl)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/gitslice.core.v1.RepositoryService/ListDirectory", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set(qos.PriorityHeader, "bulk")
	api.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("Connect bulk shed status = %d, want 429 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(qos.RetryAfterHeader); got != "2" {
		t.Fatalf("Connect bulk shed Retry-After = %q, want 2", got)
	}

	// Verify NewPrincipalGRPCServer wires QoS cleanly without panicking.
	grpcSrv, healthSrv := newPrincipalGRPCServerWithHealth(resolve, &service.Handlers{
		Auth:          &service.AuthService{},
		Repository:    &service.RepositoryService{},
		Blob:          &service.BlobService{},
		Slice:         &service.SliceService{},
		Workspace:     &service.WorkspaceService{},
		Changeset:     &service.ChangesetService{},
		Stack:         &service.ChangesetStackService{},
		Runner:        &service.RunnerService{},
		Agent:         &service.AgentService{RunnerService: &service.RunnerService{}},
		Check:         &service.CheckService{},
		Secret:        &service.SecretService{},
		Feedback:      &service.FeedbackService{},
		Automation:    &service.AutomationService{},
		AutomationRun: &service.AutomationRunService{},
	}, nil, ctrl)
	if grpcSrv == nil || healthSrv == nil {
		t.Fatal("expected non-nil grpcServer and healthServer")
	}
	_ = corev1.GetRefRequest{}
}

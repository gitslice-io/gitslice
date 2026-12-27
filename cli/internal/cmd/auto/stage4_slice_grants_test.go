package auto

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeStage4SliceGrantServer struct {
	corev1.UnimplementedAutomationServiceServer

	mu         sync.Mutex
	approveReq *corev1.ApproveAutomationSliceBindingRequest
	revokeReq  *corev1.RevokeAutomationSliceBindingRequest
	listReq    *corev1.ListAutomationSliceBindingsRequest
	getRunReq  *corev1.GetAutomationRunRequest

	approveResp *corev1.AutomationSliceBindingGrant
	revokeResp  *corev1.RevokeAutomationSliceBindingResponse
	listResp    *corev1.ListAutomationSliceBindingsResponse
	getRunResp  *corev1.AutomationRun
}

func (s *fakeStage4SliceGrantServer) ApproveAutomationSliceBinding(_ context.Context, req *corev1.ApproveAutomationSliceBindingRequest) (*corev1.AutomationSliceBindingGrant, error) {
	s.mu.Lock()
	s.approveReq = req
	resp := s.approveResp
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &corev1.AutomationSliceBindingGrant{}, nil
}

func (s *fakeStage4SliceGrantServer) RevokeAutomationSliceBinding(_ context.Context, req *corev1.RevokeAutomationSliceBindingRequest) (*corev1.RevokeAutomationSliceBindingResponse, error) {
	s.mu.Lock()
	s.revokeReq = req
	resp := s.revokeResp
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &corev1.RevokeAutomationSliceBindingResponse{}, nil
}

func (s *fakeStage4SliceGrantServer) ListAutomationSliceBindings(_ context.Context, req *corev1.ListAutomationSliceBindingsRequest) (*corev1.ListAutomationSliceBindingsResponse, error) {
	s.mu.Lock()
	s.listReq = req
	resp := s.listResp
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &corev1.ListAutomationSliceBindingsResponse{}, nil
}

func (s *fakeStage4SliceGrantServer) GetAutomationRun(_ context.Context, req *corev1.GetAutomationRunRequest) (*corev1.AutomationRun, error) {
	s.mu.Lock()
	s.getRunReq = req
	resp := s.getRunResp
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &corev1.AutomationRun{}, nil
}

func startFakeStage4App(t *testing.T, srv *fakeStage4SliceGrantServer, outsideWS bool) *rerunDialApp {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterAutomationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	base := newStubApp(t.TempDir())
	if outsideWS {
		base.wsErr = workspace.ErrNotInWorkspace
	}
	base.userCfg = workspace.UserConfig{ServerAddr: lis.Addr().String(), Token: "tok"}
	return &rerunDialApp{stubApp: base, addr: lis.Addr().String()}
}

func TestAutoGrantSliceTextAndJSON(t *testing.T) {
	srv := &fakeStage4SliceGrantServer{
		approveResp: &corev1.AutomationSliceBindingGrant{
			Account:            "acme",
			AutomationId:       "ops/deploy-checkout",
			DefiningFolder:     "/acme/ops",
			TargetSliceId:      "sl_checkout",
			TargetSliceHandle:  "acme/checkout",
			TargetSliceVersion: 3,
			CheckoutScopeHash:  "sha256:abcdef1234567890",
			CheckoutPrefixes:   []string{"/acme/services/checkout", "/acme/lib/payments"},
			ApprovedBy:         "alice",
			ApprovedAt:         "2026-12-27T14:00:00Z",
			Active:             true,
		},
	}

	t.Run("text output and account inferred from --slice", func(t *testing.T) {
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"grant-slice", "ops/deploy-checkout", "--slice", "acme/checkout", "--ref", "refs/accounts/acme/main"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("grant-slice text: %v", err)
		}
		if srv.approveReq.GetAccount() != "acme" || srv.approveReq.GetAutomationId() != "ops/deploy-checkout" || srv.approveReq.GetTargetSlice() != "acme/checkout" || srv.approveReq.GetRef() != "refs/accounts/acme/main" {
			t.Fatalf("unexpected approveReq: %+v", srv.approveReq)
		}
		out := app.stdout.String()
		for _, want := range []string{
			"granted slice binding for ops/deploy-checkout -> acme/checkout (v3)",
			"account:  acme",
			"folder:   //acme/ops",
			"scope:    sha256:abcdef1234567890",
			"prefixes: /acme/services/checkout, /acme/lib/payments",
			"approved: alice at 2026-12-27T14:00:00Z",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("json output", func(t *testing.T) {
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{Format: "json"}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"grant-slice", "ops/deploy-checkout", "--slice", "acme/checkout"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("grant-slice json: %v", err)
		}
		var got AutomationSliceBindingGrantOutput
		if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal json: %v\n%s", err, app.stdout.String())
		}
		if got.Account != "acme" || got.AutomationID != "ops/deploy-checkout" || got.TargetSliceHandle != "acme/checkout" || got.TargetSliceVersion != 3 || !got.Active {
			t.Fatalf("unexpected JSON output: %+v", got)
		}
	})
}

func TestAutoRevokeSliceTextAndJSON(t *testing.T) {
	srv := &fakeStage4SliceGrantServer{
		revokeResp: &corev1.RevokeAutomationSliceBindingResponse{RevokedCount: 2},
	}

	t.Run("text output", func(t *testing.T) {
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"revoke-slice", "ops/deploy-checkout", "--slice", "acme/checkout", "--version", "3", "--scope-hash", "sha256:abc"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("revoke-slice text: %v", err)
		}
		if srv.revokeReq.GetAccount() != "acme" || srv.revokeReq.GetAutomationId() != "ops/deploy-checkout" || srv.revokeReq.GetTargetSlice() != "acme/checkout" || srv.revokeReq.GetTargetSliceVersion() != 3 || srv.revokeReq.GetCheckoutScopeHash() != "sha256:abc" {
			t.Fatalf("unexpected revokeReq: %+v", srv.revokeReq)
		}
		if got := strings.TrimSpace(app.stdout.String()); got != "revoked 2 slice binding grant(s) for ops/deploy-checkout -> acme/checkout" {
			t.Fatalf("unexpected text output: %q", got)
		}
	})

	t.Run("json output and zero count text", func(t *testing.T) {
		srv.revokeResp = &corev1.RevokeAutomationSliceBindingResponse{RevokedCount: 0}
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{Format: "json"}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"revoke-slice", "ops/deploy-checkout", "--slice", "acme/checkout"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("revoke-slice json: %v", err)
		}
		var got RevokeAutomationSliceBindingOutput
		if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if got.RevokedCount != 0 || got.Account != "acme" || got.TargetSlice != "acme/checkout" {
			t.Fatalf("unexpected json output: %+v", got)
		}

		appText := startFakeStage4App(t, srv, true)
		optsText := clibase.Options{}
		cmdText := NewCommand(appText, &optsText, Deps{})
		cmdText.SetArgs([]string{"revoke-slice", "ops/deploy-checkout", "--slice", "acme/checkout"})
		if err := cmdText.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("revoke-slice zero text: %v", err)
		}
		if !strings.Contains(appText.stdout.String(), "no active slice binding grants matched") {
			t.Fatalf("unexpected zero-count text: %q", appText.stdout.String())
		}
	})
}

func TestAutoSliceGrantsListTextAndJSON(t *testing.T) {
	srv := &fakeStage4SliceGrantServer{
		listResp: &corev1.ListAutomationSliceBindingsResponse{
			Grants: []*corev1.AutomationSliceBindingGrant{
				{
					Account:            "acme",
					AutomationId:       "ops/deploy-checkout",
					DefiningFolder:     "/acme/ops",
					TargetSliceId:      "sl_checkout",
					TargetSliceHandle:  "acme/checkout",
					TargetSliceVersion: 3,
					CheckoutScopeHash:  "sha256:abcdef1234567890",
					CheckoutPrefixes:   []string{"/acme/services/checkout"},
					ApprovedBy:         "alice",
					ApprovedAt:         "2026-12-27T14:00:00Z",
					Active:             true,
				},
				{
					Account:            "acme",
					AutomationId:       "ops/deploy-checkout",
					DefiningFolder:     "/acme/ops",
					TargetSliceId:      "sl_checkout",
					TargetSliceHandle:  "acme/checkout",
					TargetSliceVersion: 2,
					CheckoutScopeHash:  "sha256:oldhash987654321",
					ApprovedBy:         "alice",
					ApprovedAt:         "2026-12-20T14:00:00Z",
					RevokedAt:          "2026-12-27T13:59:00Z",
					Active:             false,
				},
			},
		},
	}

	t.Run("text table output", func(t *testing.T) {
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"slice-grants", "--account", "acme", "--automation", "ops/deploy-checkout", "--include-revoked"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("slice-grants text: %v", err)
		}
		if srv.listReq.GetAccount() != "acme" || srv.listReq.GetAutomationId() != "ops/deploy-checkout" || !srv.listReq.GetIncludeRevoked() {
			t.Fatalf("unexpected listReq: %+v", srv.listReq)
		}
		out := app.stdout.String()
		for _, want := range []string{"AUTOMATION", "ops/deploy-checkout", "acme/checkout", "v3", "active", "v2", "revoked", "abcdef123456"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("json output", func(t *testing.T) {
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{Format: "json"}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"slice-grants", "--account", "acme"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("slice-grants json: %v", err)
		}
		var got AutomationSliceBindingGrantsOutput
		if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if got.Account != "acme" || len(got.Grants) != 2 || got.Grants[0].CheckoutScopeHash != "sha256:abcdef1234567890" {
			t.Fatalf("unexpected json output: %+v", got)
		}
	})
}

func TestAutoSliceGrantCommandsPreserveRawSliceID(t *testing.T) {
	const rawSliceID = "slice_01abcdef98765432"
	srv := &fakeStage4SliceGrantServer{
		approveResp: &corev1.AutomationSliceBindingGrant{
			Account:            "acme",
			AutomationId:       "ops/deploy-checkout",
			TargetSliceId:      rawSliceID,
			TargetSliceVersion: 5,
			Active:             true,
		},
		revokeResp: &corev1.RevokeAutomationSliceBindingResponse{RevokedCount: 1},
		listResp: &corev1.ListAutomationSliceBindingsResponse{
			Grants: []*corev1.AutomationSliceBindingGrant{
				{
					Account:            "acme",
					AutomationId:       "ops/deploy-checkout",
					TargetSliceId:      rawSliceID,
					TargetSliceVersion: 5,
					Active:             true,
				},
			},
		},
	}

	app := startFakeStage4App(t, srv, true)
	opts := clibase.Options{Quiet: true}

	grantCmd := NewCommand(app, &opts, Deps{})
	grantCmd.SetArgs([]string{"grant-slice", "ops/deploy-checkout", "--account", "acme", "--slice", rawSliceID})
	if err := grantCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("grant-slice with slice_ ID: %v", err)
	}
	if srv.approveReq.GetTargetSlice() != rawSliceID {
		t.Fatalf("approveReq.TargetSlice = %q, want %q", srv.approveReq.GetTargetSlice(), rawSliceID)
	}

	revokeCmd := NewCommand(app, &opts, Deps{})
	revokeCmd.SetArgs([]string{"revoke-slice", "ops/deploy-checkout", "--account", "acme", "--slice", rawSliceID})
	if err := revokeCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("revoke-slice with slice_ ID: %v", err)
	}
	if srv.revokeReq.GetTargetSlice() != rawSliceID {
		t.Fatalf("revokeReq.TargetSlice = %q, want %q", srv.revokeReq.GetTargetSlice(), rawSliceID)
	}

	listCmd := NewCommand(app, &opts, Deps{})
	listCmd.SetArgs([]string{"slice-grants", "--account", "acme", "--slice", rawSliceID})
	if err := listCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("slice-grants with slice_ ID: %v", err)
	}
	if srv.listReq.GetTargetSlice() != rawSliceID {
		t.Fatalf("listReq.TargetSlice = %q, want %q", srv.listReq.GetTargetSlice(), rawSliceID)
	}
}

func TestAutoShowSurfacesTargetSliceAndPinnedCommit(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")
	srv := &fakeStage4SliceGrantServer{
		getRunResp: &corev1.AutomationRun{
			Id:                 "arun_bound_show_1",
			Account:            "acme",
			AutomationId:       "ops/deploy-checkout",
			Action:             "bash",
			Status:             "succeeded",
			EventKind:          "push",
			EventId:            "evt_1",
			Attempt:            1,
			MaxAttempts:        1,
			CreatedAt:          "2026-12-27T14:00:00Z",
			TargetSliceId:      "sl_checkout",
			TargetSliceHandle:  "acme/checkout",
			TargetSliceVersion: 4,
			CheckoutPrefixes:   []string{"/acme/services/checkout"},
			CheckoutScopeHash:  "sha256:scope444",
			PinnedCommitId:     "sha256:pin777",
		},
	}

	t.Run("text output includes target_slice and pinned_commit", func(t *testing.T) {
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"show", "arun_bound_show_1"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("show text: %v", err)
		}
		out := app.stdout.String()
		for _, want := range []string{
			"target_slice: acme/checkout (v4)",
			"pinned_commit: sha256:pin777",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in gs auto show output:\n%s", want, out)
			}
		}
	})

	t.Run("json output includes provenance fields", func(t *testing.T) {
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{Format: "json"}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"show", "arun_bound_show_1"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("show json: %v", err)
		}
		var got AutomationRunOutput
		if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if got.TargetSliceHandle != "acme/checkout" || got.TargetSliceID != "sl_checkout" || got.TargetSliceVersion != 4 || got.PinnedCommitID != "sha256:pin777" || got.CheckoutScopeHash != "sha256:scope444" {
			t.Fatalf("unexpected json output: %+v", got)
		}
	})

	t.Run("unbound run omits target_slice and pinned_commit", func(t *testing.T) {
		srv.getRunResp = &corev1.AutomationRun{
			Id:           "arun_unbound_show_1",
			Account:      "acme",
			AutomationId: "ops/ping",
			Action:       "bash",
			Status:       "succeeded",
			EventKind:    "manual",
			EventId:      "evt_2",
			Attempt:      1,
			MaxAttempts:  1,
			CreatedAt:    "2026-12-27T14:00:00Z",
		}
		app := startFakeStage4App(t, srv, true)
		opts := clibase.Options{}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs([]string{"show", "arun_unbound_show_1"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("show unbound: %v", err)
		}
		out := app.stdout.String()
		if strings.Contains(out, "target_slice:") || strings.Contains(out, "pinned_commit:") {
			t.Fatalf("unexpected slice/pinned fields on unbound run:\n%s", out)
		}
	})
}

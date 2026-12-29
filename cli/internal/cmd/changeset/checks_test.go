package changeset

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fakeCheckCommandsServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer

	cs           *corev1.Changeset
	listResp     *corev1.ListChecksResponse
	reportReqs   []*corev1.ReportExternalCheckRequest
	allowReqs    []*corev1.AllowPatchsetSecretsRequest
	approveCIReq []*corev1.ApprovePatchsetCIRequest
}

func (f *fakeCheckCommandsServer) GetChangeset(_ context.Context, _ *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return f.cs, nil
}

func (f *fakeCheckCommandsServer) ListChecks(_ context.Context, _ *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	return f.listResp, nil
}

func (f *fakeCheckCommandsServer) ReportCheck(_ context.Context, req *corev1.ReportExternalCheckRequest) (*corev1.CheckVerdict, error) {
	f.reportReqs = append(f.reportReqs, req)
	status := req.GetStatus()
	evidenceKind := "external_attestation"
	if req.GetAdminOverride() {
		status = "overridden"
		evidenceKind = "administrative_override"
	}
	return &corev1.CheckVerdict{
		CheckKey:    req.GetCheckKey(),
		ChangesetId: req.GetChangesetId(),
		PatchsetId:  req.GetPatchsetId(),
		Status:      status,
		Required:    true,
		ActiveEvidence: &corev1.CheckEvidence{
			Id:             "ev_1",
			CheckKey:       req.GetCheckKey(),
			EvidenceKind:   evidenceKind,
			ReportedStatus: req.GetStatus(),
			Summary:        req.GetSummary(),
			DetailsUrl:     req.GetDetailsUrl(),
			OverrideReason: req.GetOverrideReason(),
		},
	}, nil
}

func (f *fakeCheckCommandsServer) AllowPatchsetSecrets(_ context.Context, req *corev1.AllowPatchsetSecretsRequest) (*corev1.AllowPatchsetSecretsResponse, error) {
	f.allowReqs = append(f.allowReqs, req)
	psID := clibase.FirstNonEmpty(req.GetPatchsetId(), f.cs.GetCurrentPatchsetId())
	return &corev1.AllowPatchsetSecretsResponse{
		ChangesetId:       req.GetChangesetId(),
		PatchsetId:        psID,
		RetriggeredRunIds: []string{"wrun_re1", "wrun_re2"},
	}, nil
}

func (f *fakeCheckCommandsServer) ApprovePatchsetCI(_ context.Context, req *corev1.ApprovePatchsetCIRequest) (*corev1.ApprovePatchsetCIResponse, error) {
	f.approveCIReq = append(f.approveCIReq, req)
	psID := clibase.FirstNonEmpty(req.GetPatchsetId(), f.cs.GetCurrentPatchsetId())
	return &corev1.ApprovePatchsetCIResponse{
		ChangesetId:  req.GetChangesetId(),
		PatchsetId:   psID,
		QueuedRunIds: []string{"wrun_ci1"},
		Created:      true,
	}, nil
}

func TestCSChecksReportAllowSecretsAndApproveCI(t *testing.T) {
	srv := &fakeCheckCommandsServer{
		cs: &corev1.Changeset{
			Id:                    "cs_abcdef1234567890",
			Status:                "draft",
			CurrentPatchsetId:     "ps_2",
			CurrentPatchsetNumber: 2,
			Patchsets:             []*corev1.Patchset{{Id: "ps_2", Number: 2}},
		},
		listResp: &corev1.ListChecksResponse{
			SubjectId:        "subj_1",
			SubjectKind:      "patchset",
			EvaluationStatus: "ok",
			Checks: []*corev1.CheckVerdict{
				{
					CheckKey:           "src/test",
					Status:             "passed",
					Required:           true,
					Applicability:      "applicable",
					ProducerWorkflowId: "src/test",
					ActiveEvidence: &corev1.CheckEvidence{
						Id:           "ev_pass",
						EvidenceKind: "runner_execution",
						RunId:        "wrun_pass",
						Summary:      "all 42 tests passed",
					},
				},
				{
					CheckKey:           "src/docs",
					Status:             "not_applicable",
					Required:           false,
					Applicability:      "not_applicable",
					ProducerWorkflowId: "src/docs",
				},
			},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	deps := Deps{
		WithChangesetSession: func(ctx context.Context, requestedID string, fn func(s clibase.Session, target Target) error) error {
			return fn(&fakeSession{ctx: ctx, conn: conn}, Target{ChangesetID: clibase.FirstNonEmpty(requestedID, "cs_abcdef1234567890")})
		},
	}

	// 1. gs cs checks (text + json)
	app := newStubApp()
	csCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
	csCmd.SetArgs([]string{"checks", "cs_abcdef1234567890"})
	if err := csCmd.Execute(); err != nil {
		t.Fatalf("gs cs checks text failed: %v", err)
	}
	for _, want := range []string{"src/test", "passed", "required", "runner_execution", "wrun_pass", "src/docs", "not_applicable"} {
		if !strings.Contains(app.stdout.String(), want) {
			t.Errorf("gs cs checks output missing %q:\n%s", want, app.stdout.String())
		}
	}

	app.stdout.Reset()
	csCmdJSON := NewCSCommand(app, &clibase.Options{Format: "json"}, deps)
	csCmdJSON.SetArgs([]string{"checks", "cs_abcdef1234567890"})
	if err := csCmdJSON.Execute(); err != nil {
		t.Fatalf("gs cs checks json failed: %v", err)
	}
	var checksOut ChecksListOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &checksOut); err != nil {
		t.Fatalf("decode checks json: %v", err)
	}
	if len(checksOut.Checks) != 2 || checksOut.Checks[0].CheckKey != "src/test" || checksOut.Checks[0].RunID != "wrun_pass" {
		t.Fatalf("unexpected checksOut: %+v", checksOut)
	}

	// 2. gs cs check (external + admin override)
	app.stdout.Reset()
	csCheckCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
	csCheckCmd.SetArgs([]string{"check", "cs_abcdef1234567890", "ci/ext", "--status", "passed", "--summary", "green", "--details-url", "https://ci.example/1"})
	if err := csCheckCmd.Execute(); err != nil {
		t.Fatalf("gs cs check failed: %v", err)
	}
	if len(srv.reportReqs) != 1 || srv.reportReqs[0].GetCheckKey() != "ci/ext" || srv.reportReqs[0].GetStatus() != "passed" || srv.reportReqs[0].GetAdminOverride() {
		t.Fatalf("unexpected reportReqs: %+v", srv.reportReqs)
	}

	app.stdout.Reset()
	csOverrideCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
	csOverrideCmd.SetArgs([]string{"check", "ci/flaky", "--changeset", "cs_abcdef1234567890", "--override", "--reason", "known flake"})
	if err := csOverrideCmd.Execute(); err != nil {
		t.Fatalf("gs cs check --override failed: %v", err)
	}
	if len(srv.reportReqs) != 2 || !srv.reportReqs[1].GetAdminOverride() || srv.reportReqs[1].GetOverrideReason() != "known flake" {
		t.Fatalf("unexpected override reportReqs: %+v", srv.reportReqs)
	}

	// 3. gs cs allow-secrets
	app.stdout.Reset()
	allowCmd := NewCSCommand(app, &clibase.Options{Format: "json"}, deps)
	allowCmd.SetArgs([]string{"allow-secrets", "cs_abcdef1234567890"})
	if err := allowCmd.Execute(); err != nil {
		t.Fatalf("gs cs allow-secrets failed: %v", err)
	}
	var allowOut AllowPatchsetSecretsOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &allowOut); err != nil {
		t.Fatalf("decode allow-secrets json: %v", err)
	}
	if len(allowOut.RetriggeredRunIDs) != 2 || allowOut.PatchsetID != "ps_2" {
		t.Fatalf("unexpected allowOut: %+v", allowOut)
	}

	// 4. gs cs approve-ci
	app.stdout.Reset()
	approveCICmd := NewCSCommand(app, &clibase.Options{Format: "json"}, deps)
	approveCICmd.SetArgs([]string{"approve-ci", "cs_abcdef1234567890"})
	if err := approveCICmd.Execute(); err != nil {
		t.Fatalf("gs cs approve-ci failed: %v", err)
	}
	var approveOut ApprovePatchsetCIOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &approveOut); err != nil {
		t.Fatalf("decode approve-ci json: %v", err)
	}
	if !approveOut.Created || len(approveOut.QueuedRunIDs) != 1 || approveOut.QueuedRunIDs[0] != "wrun_ci1" {
		t.Fatalf("unexpected approveOut: %+v", approveOut)
	}
}

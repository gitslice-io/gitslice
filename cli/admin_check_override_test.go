package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeAdminOverrideServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedCheckServiceServer

	lastSubmitReq *corev1.SubmitChangesetRequest
	lastStackReq  *corev1.SubmitStackRequest
	lastCheckReq  *corev1.ReportExternalCheckRequest
}

func (f *fakeAdminOverrideServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return &corev1.Changeset{
		Id:                req.GetChangesetId(),
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		StackId:           "stk_1",
		AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
	}, nil
}

func (f *fakeAdminOverrideServer) SubmitChangeset(_ context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	f.lastSubmitReq = req
	return &corev1.SubmitChangesetResponse{
		Status:         "submitted",
		CommitId:       "sha256:landed1234",
		NewRefCommitId: "sha256:landed1234",
		TargetRef:      "refs/global/main",
	}, nil
}

func (f *fakeAdminOverrideServer) SubmitStack(_ context.Context, req *corev1.SubmitStackRequest) (*corev1.SubmitStackResponse, error) {
	f.lastStackReq = req
	return &corev1.SubmitStackResponse{
		StackId: req.GetStackId(),
		Status:  "submitted",
		Results: []*corev1.SubmitStackEntryResult{{
			ChangesetId: "cs_override123",
			Status:      "submitted",
			CommitId:    "sha256:landed1234",
		}},
	}, nil
}

func (f *fakeAdminOverrideServer) ReportCheck(_ context.Context, req *corev1.ReportExternalCheckRequest) (*corev1.CheckVerdict, error) {
	f.lastCheckReq = req
	status := req.GetStatus()
	if req.GetAdminOverride() {
		status = "overridden"
	}
	return &corev1.CheckVerdict{
		ChangesetId: req.GetChangesetId(),
		PatchsetId:  "ps_1",
		CheckKey:    req.GetCheckKey(),
		Status:      status,
	}, nil
}

func TestCLIAdminCheckOverrideFlagsForwardToRPC(t *testing.T) {
	fake := &fakeAdminOverrideServer{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(srv, fake)
	corev1.RegisterChangesetStackServiceServer(srv, fake)
	corev1.RegisterCheckServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	home := t.TempDir()
	work := t.TempDir()
	cfgDir := filepath.Join(home, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, _ := json.Marshal(UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_admin"})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		r := &Runner{
			Dir:    work,
			Home:   home,
			Stdout: &out,
			Stderr: &errBuf,
		}
		if err := r.Run(context.Background(), args); err != nil {
			t.Fatalf("gs %v failed: %v\nstdout: %s\nstderr: %s", args, err, out.String(), errBuf.String())
		}
	}

	// 1. gs submit <cs> --override-check ... --override-reason ...
	run("submit", "cs_override123", "--no-watch", "--override-check", "src/github-ci", "--override-check", "src/e2e", "--override-reason", "GH outage")
	if fake.lastSubmitReq == nil ||
		!slices.Equal(fake.lastSubmitReq.GetOverrideChecks(), []string{"src/github-ci", "src/e2e"}) ||
		fake.lastSubmitReq.GetOverrideReason() != "GH outage" {
		t.Fatalf("gs submit request = %+v", fake.lastSubmitReq)
	}

	// 2. gs cs submit <cs> --override-check ... --override-reason ...
	fake.lastSubmitReq = nil
	run("cs", "submit", "cs_override123", "--no-watch", "--override-check", "src/github-ci", "--override-reason", "outage 2")
	if fake.lastSubmitReq == nil ||
		!slices.Equal(fake.lastSubmitReq.GetOverrideChecks(), []string{"src/github-ci"}) ||
		fake.lastSubmitReq.GetOverrideReason() != "outage 2" {
		t.Fatalf("gs cs submit request = %+v", fake.lastSubmitReq)
	}

	// 3. gs submit <cs> --stack --override-check ... --override-reason ...
	run("submit", "cs_override123", "--stack", "--no-watch", "--override-check", "src/github-ci", "--override-reason", "stack outage")
	if fake.lastStackReq == nil ||
		!slices.Equal(fake.lastStackReq.GetOverrideChecks(), []string{"src/github-ci"}) ||
		fake.lastStackReq.GetOverrideReason() != "stack outage" {
		t.Fatalf("gs submit --stack request = %+v", fake.lastStackReq)
	}

	// 4. gs cs check <cs> <check> --status passed --override --reason ...
	run("cs", "check", "cs_override123", "src/github-ci", "--status", "passed", "--override", "--reason", "GH outage")
	if fake.lastCheckReq == nil ||
		!fake.lastCheckReq.GetAdminOverride() ||
		fake.lastCheckReq.GetOverrideReason() != "GH outage" ||
		fake.lastCheckReq.GetCheckKey() != "src/github-ci" ||
		fake.lastCheckReq.GetStatus() != "passed" {
		t.Fatalf("gs cs check request = %+v", fake.lastCheckReq)
	}
}

package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"gitslice.io/gitslice/cli"
	"net"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc"
)

func startWatchTestServer(t *testing.T) (string, *memory.Stores, *service.Handlers, string, *corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	handlers := service.New(service.Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Automations:   mem.Automations,
		Notifications: mem.Notifications,
	}, mem.Objects, nil)

	const tok = "tok_watch_alice"
	resolve := func(ctx context.Context, token string) (*authctx.Principal, error) {
		if token == tok {
			return &authctx.Principal{SubjectID: "user_alice", SubjectKind: "user", ControllerSubjectID: "user_alice"}, nil
		}
		return mem.Auth.AuthenticateToken(ctx, token)
	}
	grpcServer := server.NewPrincipalGRPCServer(resolve, handlers, server.Config{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- grpcServer.Serve(lis) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		if err := <-errCh; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("server failed: %v", err)
		}
	})

	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	head, err := mem.Repository.GetRef(aliceCtx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, err := handlers.Changeset.Changesets.Create(aliceCtx, "user_alice", &corev1.CreateChangesetRequest{
		Title:          "watch cli test",
		AuthoringSlice: sliceRef,
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	ps, err := handlers.Changeset.Changesets.AddPatchset(aliceCtx, cs.GetId(), "", &corev1.Patchset{
		Author:       "user_alice",
		BaseCommitId: head.GetCommitId(),
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	return lis.Addr().String(), mem, handlers, tok, cs, ps
}

func newWatchTestRunner(t *testing.T, addr, token string) (cli.Runner, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	r := cli.Runner{
		Home:     home,
		Insecure: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
	}
	if err := r.WriteUserConfig(cli.UserConfig{
		ServerAddr: addr,
		Token:      token,
	}); err != nil {
		t.Fatalf("writeUserConfig: %v", err)
	}
	return r, &stdout, &stderr
}

func TestAutoWatchChangesetChecksPassAndFailFast(t *testing.T) {
	addr, _, handlers, tok, cs, ps := startWatchTestServer(t)
	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")

	// 1. Create a queued check, launch `gs auto watch --changeset <id> --direct --json`, then pass it.
	run, err := handlers.Check.Checks.CreateCheckRun(aliceCtx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "app/unit",
		Status:      "queued",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}

	r, stdout, stderr := newWatchTestRunner(t, addr, tok)
	done := make(chan error, 1)
	go func() {
		done <- r.Run(context.Background(), []string{"auto", "watch", "--changeset", cs.GetId(), "--direct", "--json", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	if _, err := handlers.Check.Checks.UpdateCheckRunStatus(aliceCtx, run.GetId(), "passed", 0, "ok"); err != nil {
		t.Fatalf("UpdateCheckRunStatus: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("gs auto watch expected pass, got err=%v stderr=%s", err, stderr.String())
	}
	var summary cli.TestWatchChangesetSummary
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("unmarshal json summary: %v (raw=%s)", err, stdout.String())
	}
	if summary.Status != "passed" || len(summary.Checks) != 1 || summary.Checks[0].Status != "passed" {
		t.Fatalf("unexpected watch summary: %+v", summary)
	}

	// 2. Fail-fast exits immediately when a second check fails while another stays running.
	runSlow, err := handlers.Check.Checks.CreateCheckRun(aliceCtx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "app/e2e",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun slow: %v", err)
	}
	_ = runSlow
	runFail, err := handlers.Check.Checks.CreateCheckRun(aliceCtx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "app/lint",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun fail: %v", err)
	}

	r2, _, stderr2 := newWatchTestRunner(t, addr, tok)
	done2 := make(chan error, 1)
	go func() {
		done2 <- r2.Run(context.Background(), []string{"auto", "watch", "--changeset", cs.GetId(), "--fail-fast", "--direct", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	if _, err := handlers.Check.Checks.UpdateCheckRunStatus(aliceCtx, runFail.GetId(), "failed", 1, "lint error"); err != nil {
		t.Fatalf("UpdateCheckRunStatus fail: %v", err)
	}

	err = <-done2
	if err == nil || !strings.Contains(err.Error(), "app/lint") {
		t.Fatalf("expected watch fail-fast error mentioning app/lint, got err=%v stderr=%s", err, stderr2.String())
	}
}

func TestAutoWatchInboxOnceAndPushEventGrace(t *testing.T) {
	t.Cleanup(cli.SetWatchAppearGraceForTest(2 * time.Second))

	addr, _, handlers, tok, cs, _ := startWatchTestServer(t)
	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")

	// 1. `gs auto watch --inbox --once --json` blocks until a notification arrives and exits 0.
	r, stdout, stderr := newWatchTestRunner(t, addr, tok)
	done := make(chan error, 1)
	go func() {
		done <- r.Run(context.Background(), []string{"auto", "watch", "--inbox", "--once", "--direct", "--json", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	if _, _, err := handlers.Notification.Notifications.CreateNotification(aliceCtx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		ActorSubjectID:     "user_bob",
		Title:              "bob approved #1",
		ChangesetID:        cs.GetId(),
		DedupeKey:          "inbox-once-1",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("gs auto watch --inbox --once failed: %v stderr=%s", err, stderr.String())
	}
	var notif cli.TestWatchNotificationOutput
	if err := json.Unmarshal(stdout.Bytes(), &notif); err != nil {
		t.Fatalf("unmarshal inbox notification: %v (raw=%s)", err, stdout.String())
	}
	if notif.Kind != storage.NotificationKindChangesetApproved || notif.Title != "bob approved #1" {
		t.Fatalf("unexpected inbox notification output: %+v", notif)
	}

	// 2. `gs auto watch --changeset <id> --event push` waits for delayed push automation run to appear and succeed.
	r2, stdout2, stderr2 := newWatchTestRunner(t, addr, tok)
	done2 := make(chan error, 1)
	go func() {
		done2 <- r2.Run(context.Background(), []string{"auto", "watch", "--changeset", cs.GetId(), "--event", "push", "--direct", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	created, err := handlers.Automation.Automations.CreateAutomationRuns(aliceCtx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "app/deploy",
		Folder:       "/acme/app",
		Action:       "bash",
		EventID:      "ev_push_1",
		EventKind:    "push",
		ChangesetID:  cs.GetId(),
		Status:       storage.AutomationRunRunning,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := handlers.Automation.Automations.UpdateAutomationRun(aliceCtx, created[0].ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
		Status: storage.AutomationRunSucceeded,
	}); err != nil {
		t.Fatalf("UpdateAutomationRun: %v", err)
	}

	if err := <-done2; err != nil {
		t.Fatalf("gs auto watch --event push failed: %v stderr=%s", err, stderr2.String())
	}
	if !strings.Contains(stdout2.String(), "automation app/deploy: succeeded") {
		t.Fatalf("expected automation succeeded line in stdout, got: %s", stdout2.String())
	}
}

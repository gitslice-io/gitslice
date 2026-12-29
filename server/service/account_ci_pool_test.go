package service

import (
	"context"
	"io"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func putV2CheckConfig(t *testing.T, mem *memory.Stores, commitID, path, content string) {
	t.Helper()
	seedPathInMemoryRepo(t, mem, commitID, path, content)
}

func projectV2WorkflowsAtHead(t *testing.T, ctx context.Context, mem *memory.Stores, engine *WorkflowEngine, account, headCommitID string) {
	t.Helper()
	commit, err := mem.Repository.GetCommit(ctx, headCommitID)
	if err != nil {
		t.Fatalf("GetCommit(%s): %v", headCommitID, err)
	}
	if err := engine.NewWorkflowProjector().Project(ctx, projector.ProjectRequest{
		Ref:        storage.DefaultTargetRef,
		Account:    account,
		CommitID:   headCommitID,
		RootTreeID: commit.GetRootTreeId(),
	}); err != nil {
		t.Fatalf("WorkflowProjector.Project: %v", err)
	}
}

func createDispatchTestPatchsetV2(t *testing.T, ctx context.Context, handlers *Handlers, sliceRef *corev1.SliceRef, baseCommitID, path, content, title string) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	return createStandaloneChangesetWithPatchsetForSlice(t, ctx, handlers, sliceRef, baseCommitID, title, path, content)
}

func waitForPoolAssignRuns(t *testing.T, conn *runnerhub.DaemonConn) *corev1.AssignRuns {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg := <-conn.Send:
			if ar := msg.GetAssignRuns(); ar != nil {
				return ar
			}
		case <-deadline:
			t.Fatal("timed out waiting for AssignRuns message")
		}
	}
}

func waitForPoolCancelRun(t *testing.T, conn *runnerhub.DaemonConn) *corev1.CancelAssignedRun {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg := <-conn.Send:
			if cancel := msg.GetCancelRun(); cancel != nil {
				return cancel
			}
		case <-deadline:
			t.Fatal("timed out waiting for CancelAssignedRun message")
		}
	}
}

type testRunnerConnectStream struct {
	grpc.ServerStream
	ctx context.Context
	in  chan *corev1.RunnerMessage
	out chan *corev1.ServerMessage
}

func (s *testRunnerConnectStream) Context() context.Context { return s.ctx }

func (s *testRunnerConnectStream) Send(msg *corev1.ServerMessage) error {
	select {
	case s.out <- msg:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *testRunnerConnectStream) Recv() (*corev1.RunnerMessage, error) {
	select {
	case msg, ok := <-s.in:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func connectTestRunner(t *testing.T, ctx context.Context, handlers *Handlers, name, runtime string) (string, func()) {
	t.Helper()
	streamCtx, cancel := context.WithCancel(ctx)
	stream := &testRunnerConnectStream{
		ctx: streamCtx,
		in:  make(chan *corev1.RunnerMessage, 8),
		out: make(chan *corev1.ServerMessage, 8),
	}
	stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{
			Register: &corev1.RegisterRunner{
				Name:    name,
				Runtime: runtime,
				Version: "test-1.0",
			},
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- handlers.Runner.Connect(stream)
	}()
	select {
	case msg := <-stream.out:
		reg := msg.GetRegistered()
		if reg == nil || reg.GetRunnerId() == "" {
			cancel()
			t.Fatalf("expected RunnerRegistered first message, got %+v", msg)
		}
		return reg.GetRunnerId(), func() {
			cancel()
			close(stream.in)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	case err := <-done:
		cancel()
		t.Fatalf("Connect(%s) exited before RunnerRegistered: %v", name, err)
		return "", func() {}
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for RunnerRegistered for %s", name)
		return "", func() {}
	}
}

func TestAccountCIDaemonPoolDispatchesChecksAcrossSlicesAndAllowsOverride(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := asUser(t, handlers, "user_alice", "alice")
	bob := asUser(t, handlers, "user_bob", "bobby")

	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "team"}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account: "team", Username: "bobby", Role: "writer",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{
		Account: "team", Accept: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Register two workflow runners under team, one for the account pool and one for a slice override.
	acctRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice", Account: "team", Name: "team-ci", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	overrideRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice", Account: "team", Name: "special-ci", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-admin bob cannot modify the account runner pool.
	if _, err := handlers.Runner.SetAccountRunnerPool(bob, &corev1.SetAccountRunnerPoolRequest{
		Account: "team", RunnerId: acctRunner.Id,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("bob SetAccountRunnerPool err = %v; want PermissionDenied", err)
	}

	// Admin alice configures the account runner pool.
	resp, err := handlers.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account: "team", RunnerId: acctRunner.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.RunnerIds) != 1 || resp.RunnerIds[0] != acctRunner.Id || resp.RunnerNames[0] != "team-ci" {
		t.Fatalf("unexpected account runner pool: %+v", resp)
	}

	// Non-admin member bob can read the account runner pool.
	gotPool, err := handlers.Runner.GetAccountRunnerPool(bob, &corev1.GetAccountRunnerPoolRequest{Account: "team"})
	if err != nil || len(gotPool.RunnerIds) != 1 || gotPool.RunnerIds[0] != acctRunner.Id {
		t.Fatalf("bob GetAccountRunnerPool = %+v, %v", gotPool, err)
	}

	// ListRunners surfaces pool_accounts on the runner.
	runnersResp, err := handlers.Runner.ListRunners(alice, &corev1.ListRunnersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var sawPoolAccount bool
	for _, r := range runnersResp.Runners {
		if r.Id == acctRunner.Id && len(r.PoolAccounts) == 1 && r.PoolAccounts[0] == "team" {
			sawPoolAccount = true
		}
	}
	if !sawPoolAccount {
		t.Fatalf("expected runner %s to list pool_accounts=[team], got %+v", acctRunner.Id, runnersResp.Runners)
	}

	// Seed a v2 /team/.gitslice/config.yaml and create a brand-new slice
	// with NO per-slice runner pool configured.
	homeRef := &corev1.SliceRef{Account: "team", Slice: "home"}
	_ = commitSliceFile(t, alice, handlers, mem, homeRef, "/team/web/README.md", "# web\n")
	commitID := commitSliceFile(t, alice, handlers, mem, homeRef, "/team/.gitslice/config.yaml",
		"version: 2\nchecks:\n  unit:\n    required: true\n    runs_on: pool\n    container:\n      image: alpine\n    run: \"echo ok\"\n")

	webRef := &corev1.SliceRef{Account: "team", Slice: "web"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref: webRef, IncludedPaths: []string{"/team/web"}, Visibility: "private",
	}); err != nil {
		t.Fatal(err)
	}

	acctConn := handlers.Runner.hub.RegisterDaemon(acctRunner.Id, storage.InstanceKey(acctRunner.Id, ""), 4)
	defer handlers.Runner.hub.UnregisterDaemon(acctConn)

	// Bob opens a changeset on team:web (no slice runner pool set) -> automatically dispatched to team's account runner!
	cs, ps := createDispatchTestPatchsetV2(t, bob, handlers, webRef, commitID, "/team/web/app.ts", "export const x = 1;\n", "web change")
	msg := waitForPoolAssignRuns(t, acctConn)
	if len(msg.Runs) != 1 || msg.Runs[0].WorkflowId != "unit" {
		t.Fatalf("expected unit workflow run on account runner, got %+v", msg.Runs)
	}
	runs, err := handlers.Workflow.ListRuns(bob, &corev1.ListRunsRequest{Account: "team", ChangesetId: cs.Id, PatchsetId: ps.Id})
	if err != nil || len(runs.Runs) != 1 || runs.Runs[0].AssignedRunnerId != acctRunner.Id {
		t.Fatalf("runs = %+v, %v; want runner %s", runs, err, acctRunner.Id)
	}

	// Slice override takes precedence over account runner pool when explicitly configured.
	overrideConn := handlers.Runner.hub.RegisterDaemon(overrideRunner.Id, storage.InstanceKey(overrideRunner.Id, ""), 4)
	defer handlers.Runner.hub.UnregisterDaemon(overrideConn)
	if _, err := handlers.Runner.SetSliceRunnerPool(alice, &corev1.SetSliceRunnerPoolRequest{
		Slice: webRef, RunnerId: overrideRunner.Id,
	}); err != nil {
		t.Fatal(err)
	}
	cs2, ps2 := createDispatchTestPatchsetV2(t, bob, handlers, webRef, commitID, "/team/web/other.ts", "export const y = 2;\n", "override change")
	msg2 := waitForPoolAssignRuns(t, overrideConn)
	if len(msg2.Runs) != 1 || msg2.Runs[0].WorkflowId != "unit" {
		t.Fatalf("expected unit workflow run on override runner, got %+v", msg2.Runs)
	}
	runs2, err := handlers.Workflow.ListRuns(bob, &corev1.ListRunsRequest{Account: "team", ChangesetId: cs2.Id, PatchsetId: ps2.Id})
	if err != nil || len(runs2.Runs) != 1 || runs2.Runs[0].AssignedRunnerId != overrideRunner.Id {
		t.Fatalf("runs2 = %+v, %v; want override runner %s", runs2, err, overrideRunner.Id)
	}

	// Clearing the slice override and removing the explicit account runner pool entry
	// still allows same-account runners belonging to team without ExposeRunner,
	// while an unexposed runner from another account is refused.
	if _, err := handlers.Runner.SetSliceRunnerPool(alice, &corev1.SetSliceRunnerPoolRequest{Slice: webRef}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account: "team", RunnerId: acctRunner.Id, Remove: true,
	}); err != nil {
		t.Fatal(err)
	}
	if enrolled, exposed := runnerAuthorizedForAccount(context.Background(), acctRunner, "team", mem.Runners, mem.Slices); !enrolled && !exposed {
		t.Fatalf("expected same-account runner to stay eligible without ExposeRunner, got enrolled=%v exposed=%v", enrolled, exposed)
	}
	foreignRunner, err := mem.Runners.RegisterRunner(bob, storage.RunnerInput{
		SubjectID: "user_bob", Account: "bobby", Name: "bob-personal-ci", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if enrolled, exposed := runnerAuthorizedForAccount(context.Background(), foreignRunner, "team", mem.Runners, mem.Slices); enrolled || exposed {
		t.Fatalf("expected unexposed cross-account runner to be refused, got enrolled=%v exposed=%v", enrolled, exposed)
	}
}

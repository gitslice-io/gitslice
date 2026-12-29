package rpc_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/servicetoken"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// TestDaemonsShowToTheAgentsOwnersAndCanBeRenamed follows a runner an agent
// started: invisible to a stranger, listed for the human who claims the agent,
// renamed by that human without losing the name it registers with, and shown by
// its new name wherever a slice points at it.
func TestDaemonsShowToTheAgentsOwnersAndCanBeRenamed(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	auth := corev1.NewAuthServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)
	slices := corev1.NewSliceServiceClient(conn)

	agent, err := auth.RegisterAgent(context.Background(), &corev1.RegisterAgentRequest{Username: "ci-bot", OwnerEmail: "ci-owner@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	agentCtx := grpcAuthContext(agent.ApiKey)
	mint := func(subject, email string, verified bool) context.Context {
		t.Helper()
		mintToken := servicetoken.Mint
		if verified {
			mintToken = servicetoken.MintVerifiedEmail
		}
		token, err := mintToken(ts.servicePriv, subject, email, servicetoken.DefaultIssuer, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return grpcAuthContext(token)
	}

	// The agent starts two runners, as gs runner start does.
	register := func(name string) string {
		t.Helper()
		ctx, cancel := context.WithCancel(agentCtx)
		t.Cleanup(cancel)
		stream, err := runners.Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{Name: name, Runtime: "workflow", Version: "0.1"}}}); err != nil {
			t.Fatal(err)
		}
		reg, err := stream.Recv()
		if err != nil || reg.GetRegistered().GetRunnerId() == "" {
			t.Fatalf("register %s: %v, %v", name, reg, err)
		}
		return reg.GetRegistered().GetRunnerId()
	}
	ciID := register("ci-bot-ci")
	otherID := register("scratch")

	list := func(ctx context.Context) []*corev1.Runner {
		t.Helper()
		res, err := runners.ListRunners(ctx, &corev1.ListRunnersRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return res.Runners
	}
	find := func(items []*corev1.Runner, id string) *corev1.Runner {
		for _, d := range items {
			if d.Id == id {
				return d
			}
		}
		return nil
	}

	// The agent sees its own runners, marked as its own.
	if d := find(list(agentCtx), ciID); d == nil || !d.Mine || d.Name != "ci-bot-ci" || d.DisplayName != "" || d.Status != "online" {
		t.Fatalf("the agent's view of its runner = %+v", d)
	}

	// A stranger sees nothing, and cannot rename what they cannot see.
	stranger := mint("svc_daemon_stranger", "stranger@example.com", true)
	if got := list(stranger); len(got) != 0 {
		t.Fatalf("a stranger lists %d runners", len(got))
	}
	if _, err := runners.RenameRunner(stranger, &corev1.RenameRunnerRequest{RunnerId: ciID, DisplayName: "mine now"}); grpcstatus.Code(err) != codes.NotFound {
		t.Fatalf("a stranger's rename code = %v; want NotFound", grpcstatus.Code(err))
	}

	// The agent's owner sees the runners once they claim the agent.
	owner := mint("svc_daemon_owner", "ci-owner@example.com", true)
	if got := list(owner); len(got) != 0 {
		t.Fatalf("an owner who has not claimed the agent lists %d runners", len(got))
	}
	if _, err := auth.AcceptClaim(owner, &corev1.AcceptClaimRequest{AgentSubjectId: agent.SubjectId}); err != nil {
		t.Fatal(err)
	}
	seen := list(owner)
	if d := find(seen, ciID); d == nil || d.Mine || d.Name != "ci-bot-ci" || d.Account != "ci-bot" {
		t.Fatalf("the owner's view of the agent's runner = %+v", d)
	}
	if len(seen) != 2 {
		t.Fatalf("the owner lists %d runners, want the agent's two", len(seen))
	}

	// Renaming.
	renamed, err := runners.RenameRunner(owner, &corev1.RenameRunnerRequest{RunnerId: ciID, DisplayName: "  Main CI  "})
	if err != nil || renamed.DisplayName != "Main CI" || renamed.Name != "ci-bot-ci" || renamed.Mine {
		t.Fatalf("RenameRunner = %+v, %v", renamed, err)
	}
	// Another runner of the account cannot take the same name, in any case.
	if _, err := runners.RenameRunner(agentCtx, &corev1.RenameRunnerRequest{RunnerId: otherID, DisplayName: "main ci"}); grpcstatus.Code(err) != codes.AlreadyExists {
		t.Fatalf("a taken name code = %v; want AlreadyExists", grpcstatus.Code(err))
	}
	// Nor the name another runner registered with.
	if _, err := runners.RenameRunner(owner, &corev1.RenameRunnerRequest{RunnerId: ciID, DisplayName: "Scratch"}); grpcstatus.Code(err) != codes.AlreadyExists {
		t.Fatalf("a registered name code = %v; want AlreadyExists", grpcstatus.Code(err))
	}
	for name, want := range map[string]string{strings.Repeat("x", 65): "at most 64", "two\nlines": "control character"} {
		if _, err := runners.RenameRunner(owner, &corev1.RenameRunnerRequest{RunnerId: ciID, DisplayName: name}); grpcstatus.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), want) {
			t.Fatalf("rename to %q: %v; want InvalidArgument (%s)", name, err, want)
		}
	}
	// The agent that registered the runner can rename it too.
	if d, err := runners.RenameRunner(agentCtx, &corev1.RenameRunnerRequest{RunnerId: otherID, DisplayName: "Scratch box"}); err != nil || d.DisplayName != "Scratch box" || !d.Mine {
		t.Fatalf("the agent's own rename = %+v, %v", d, err)
	}

	// A restart registers under the same name and finds the same runner, with
	// the name it was given.
	if again := register("ci-bot-ci"); again != ciID {
		t.Fatalf("a restarted runner got a new id %s, want %s", again, ciID)
	}
	if d := find(list(owner), ciID); d == nil || d.DisplayName != "Main CI" {
		t.Fatalf("after a restart the runner is shown as %+v", d)
	}

	// A slice that uses the runner shows its name, and the runner lists the slice.
	if _, err := runners.SetSliceRunnerPool(owner, &corev1.SetSliceRunnerPoolRequest{Slice: &corev1.SliceRef{Account: "ci-bot", Slice: "home"}, RunnerId: ciID}); err != nil {
		t.Fatal(err)
	}
	slice, err := slices.ResolveSlice(owner, &corev1.ResolveSliceRequest{Ref: &corev1.SliceRef{Account: "ci-bot", Slice: "home"}})
	if err != nil || len(slice.RunnerIds) != 1 || slice.RunnerIds[0] != ciID || len(slice.RunnerNames) != 1 || slice.RunnerNames[0] != "Main CI" {
		t.Fatalf("ResolveSlice = %+v, %v; want the CI runner shown as Main CI", slice, err)
	}
	if d := find(list(owner), ciID); d == nil || len(d.PoolSlices) != 1 || d.PoolSlices[0].Account != "ci-bot" || d.PoolSlices[0].Slice != "home" {
		t.Fatalf("the runner's slices = %+v", d)
	}

	// Someone with a slice of their own cannot send its checks, and its
	// secrets, to a runner that is not theirs, whatever its name or id.
	mallory := grpcAuthContext(ts.loginViaGRPC(t, "mallory"))
	malloryHome := &corev1.SliceRef{Account: "mallory", Slice: "home"}
	if _, err := runners.SetSliceRunnerPool(mallory, &corev1.SetSliceRunnerPoolRequest{Slice: malloryHome, RunnerId: ciID}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("naming another person's runner code = %v; want PermissionDenied", grpcstatus.Code(err))
	}
	if got, err := slices.ResolveSlice(mallory, &corev1.ResolveSliceRequest{Ref: malloryHome}); err != nil || len(got.RunnerIds) != 0 {
		t.Fatalf("after the refused request, mallory/home = %+v, %v", got, err)
	}
	// The agent itself, which registered the runner, may name it for its own slice.
	if _, err := runners.SetSliceRunnerPool(agentCtx, &corev1.SetSliceRunnerPoolRequest{Slice: &corev1.SliceRef{Account: "ci-bot", Slice: "home"}, RunnerId: otherID}); err != nil {
		t.Fatalf("the agent naming its own runner: %v", err)
	}

	// Clearing the name shows the registered one again.
	if _, err := runners.SetSliceRunnerPool(owner, &corev1.SetSliceRunnerPoolRequest{Slice: &corev1.SliceRef{Account: "ci-bot", Slice: "home"}, RunnerId: ciID}); err != nil {
		t.Fatal(err)
	}
	cleared, err := runners.RenameRunner(owner, &corev1.RenameRunnerRequest{RunnerId: ciID})
	if err != nil || cleared.DisplayName != "" {
		t.Fatalf("clearing the name = %+v, %v", cleared, err)
	}
	if slice, err := slices.ResolveSlice(owner, &corev1.ResolveSliceRequest{Ref: &corev1.SliceRef{Account: "ci-bot", Slice: "home"}}); err != nil || len(slice.RunnerNames) != 1 || slice.RunnerNames[0] != "ci-bot-ci" {
		t.Fatalf("after clearing, the CI runner is shown as %+v, %v", slice, err)
	}
}

// TestADaemonsOwnerExposesItToASlicesOwner: the owner of a runner exposes it to
// one slice, whose owner can then choose it, and withdraws it again.
func TestADaemonsOwnerExposesItToASlicesOwner(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	auth := corev1.NewAuthServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)
	slices := corev1.NewSliceServiceClient(conn)

	agent, err := auth.RegisterAgent(context.Background(), &corev1.RegisterAgentRequest{Username: "runner-bot", OwnerEmail: "runner-owner@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	agentCtx := grpcAuthContext(agent.ApiKey)
	stream, err := runners.Connect(agentCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{Name: "runner-ci", Runtime: "workflow", Version: "0.1"}}}); err != nil {
		t.Fatal(err)
	}
	reg, err := stream.Recv()
	if err != nil || reg.GetRegistered().GetRunnerId() == "" {
		t.Fatalf("register: %v, %v", reg, err)
	}
	runnerID := reg.GetRegistered().GetRunnerId()

	// A slice of someone else's, public so the agent can name it.
	owner := grpcAuthContext(ts.loginViaGRPC(t, "mallory"))
	ref := &corev1.SliceRef{Account: "mallory", Slice: "home"}
	home, err := slices.ResolveSlice(owner, &corev1.ResolveSliceRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slices.UpdateSliceDefinition(owner, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                home.Id,
		ExpectedDefinitionHash: home.DefinitionHash,
		Definition:             &corev1.SliceDefinition{IncludedPaths: home.Definition.IncludedPaths, Visibility: "public"},
	}); err != nil {
		t.Fatal(err)
	}
	choose := func() error {
		_, err := runners.SetSliceRunnerPool(owner, &corev1.SetSliceRunnerPoolRequest{Slice: ref, RunnerId: runnerID})
		return err
	}
	offered := func() bool {
		res, err := runners.ListRunners(owner, &corev1.ListRunnersRequest{ForSlice: ref})
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range res.Runners {
			if d.Id == runnerID {
				return !d.Manageable
			}
		}
		return false
	}

	if err := choose(); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("choosing a runner nobody exposed: %v; want PermissionDenied", err)
	}
	if offered() {
		t.Fatal("the slice's owner is offered a runner nobody exposed to it")
	}
	// Only the runner's owner exposes it.
	if _, err := runners.ExposeRunner(owner, &corev1.ExposeRunnerRequest{RunnerId: runnerID, Slice: ref}); grpcstatus.Code(err) != codes.NotFound {
		t.Fatalf("the slice's owner exposing someone else's runner: %v; want NotFound", err)
	}
	exposed, err := runners.ExposeRunner(agentCtx, &corev1.ExposeRunnerRequest{RunnerId: runnerID, Slice: ref})
	if err != nil || len(exposed.ExposedTo) != 1 || exposed.ExposedTo[0].Account != "mallory" {
		t.Fatalf("ExposeRunner = %+v, %v", exposed, err)
	}
	if !offered() {
		t.Fatal("the slice's owner is not offered the runner that was exposed to the slice")
	}
	if err := choose(); err != nil {
		t.Fatalf("choosing the exposed runner: %v", err)
	}
	if got, err := slices.ResolveSlice(owner, &corev1.ResolveSliceRequest{Ref: ref}); err != nil || len(got.RunnerIds) != 1 || got.RunnerIds[0] != runnerID || len(got.RunnerNames) != 1 || got.RunnerNames[0] != "runner-ci" {
		t.Fatalf("slice after choosing = %+v, %v", got, err)
	}

	// The runner's owner sees where it is exposed, and withdraws it.
	mine, err := runners.ListRunners(agentCtx, &corev1.ListRunnersRequest{})
	if err != nil || len(mine.Runners) != 1 || len(mine.Runners[0].ExposedTo) != 1 || len(mine.Runners[0].PoolSlices) != 1 {
		t.Fatalf("the owner's view = %+v, %v", mine, err)
	}
	if _, err := runners.UnexposeRunner(agentCtx, &corev1.UnexposeRunnerRequest{RunnerId: runnerID, Slice: ref}); err != nil {
		t.Fatal(err)
	}
	if offered() {
		t.Fatal("the slice's owner is still offered a withdrawn runner")
	}
	other := &corev1.SliceRef{Account: "mallory", Slice: "other"}
	if _, err := slices.CreateSlice(owner, &corev1.CreateSliceRequest{Ref: other, IncludedPaths: home.Definition.IncludedPaths}); err == nil {
		if _, err := runners.SetSliceRunnerPool(owner, &corev1.SetSliceRunnerPoolRequest{Slice: other, RunnerId: runnerID}); grpcstatus.Code(err) != codes.PermissionDenied {
			t.Fatalf("choosing the withdrawn runner for another slice: %v; want PermissionDenied", err)
		}
	}
}

// TestDaemonStatsEndToEnd verifies runner uptime metadata, batched 24h rollups
// on ListRunners, manager-scoped GetRunnerStats, and stranger access denial
// against real PostgreSQL storage.
func TestDaemonStatsEndToEnd(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	auth := corev1.NewAuthServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)
	clients := newTestCoreClients(conn)

	agent, err := auth.RegisterAgent(context.Background(), &corev1.RegisterAgentRequest{
		Username:   "stats-bot",
		OwnerEmail: "stats-owner@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	agentCtx := grpcAuthContext(agent.ApiKey)
	mint := func(subject, email string) context.Context {
		t.Helper()
		token, err := servicetoken.MintVerifiedEmail(ts.servicePriv, subject, email, servicetoken.DefaultIssuer, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return grpcAuthContext(token)
	}
	ownerCtx := mint("svc_stats_owner", "stats-owner@example.com")
	if _, err := auth.AcceptClaim(ownerCtx, &corev1.AcceptClaimRequest{AgentSubjectId: agent.SubjectId}); err != nil {
		t.Fatal(err)
	}
	strangerCtx := mint("svc_stats_stranger", "stats-stranger@example.com")

	streamCtx, cancel := context.WithCancel(agentCtx)
	defer cancel()
	stream, err := runners.Connect(streamCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{
			Register: &corev1.RegisterRunner{
				Name:    "stats-runner",
				Runtime: "workflow",
				Version: "1.0.0",
				Metadata: &corev1.RunnerMetadata{
					Os:            "linux",
					Arch:          "amd64",
					Concurrency:   2,
					UptimeSeconds: 4321,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := stream.Recv()
	if err != nil || reg.GetRegistered().GetRunnerId() == "" {
		t.Fatalf("register stats-runner: %v, %v", reg, err)
	}
	runnerID := reg.GetRegistered().GetRunnerId()

	// Seed a real changeset + patchset and record workflow runs executed by the runner.
	aliceCtx := grpcAuthContext(ts.loginViaGRPC(t, "alice"))
	changesetID, patchsetID := createDirectPatchsetForSlice(
		t, aliceCtx, clients,
		&corev1.SliceRef{Account: "acme", Slice: "payment"},
		"/acme/payment/daemon-stats-e2e.go",
		"package payment\nconst Stats = 1\n",
		"daemon stats e2e",
	)
	wfStore := openRPCWorkflowStore(t, ts)
	seedCompletedRunnerRun := func(runID, wfID, conclusion string) {
		t.Helper()
		bg := context.Background()
		revDigest := "sha256:rev_" + runID
		_ = wfStore.PutRevision(bg, storage.WorkflowRevisionRecord{
			RevisionDigest:   revDigest,
			AccountID:        "acme",
			WorkflowID:       wfID,
			CompiledSpecJSON: `{}`,
			AuthorityDigest:  "sha256:auth_" + runID,
		})
		evID, _, err := wfStore.IngestDeduplicatedEvent(bg, storage.WorkflowEventRecord{
			ID:          "ev_" + runID,
			AccountID:   "acme",
			Kind:        storage.EventChangesetCreated,
			RootEventID: "ev_" + runID,
			TrustLevel:  "trusted",
			ChangesetID: changesetID,
			PatchsetID:  patchsetID,
		}, "", "", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		invID := "inv_" + runID
		if _, _, err := wfStore.CreateOrGetInvocation(bg, storage.WorkflowInvocationRecord{
			ID:             invID,
			AccountID:      "acme",
			WorkflowID:     wfID,
			EventID:        evID,
			InvocationKey:  runID,
			RevisionDigest: revDigest,
			TrustLevel:     "trusted",
			MaxAttempts:    1,
		}); err != nil {
			t.Fatal(err)
		}
		if err := wfStore.CreateRootRun(bg, storage.WorkflowRunRecord{
			ID:              runID,
			AccountID:       "acme",
			WorkflowID:      wfID,
			InvocationID:    invID,
			Folder:          "/acme/payment",
			Action:          "bash",
			EventID:         evID,
			EventKind:       storage.EventChangesetCreated,
			ChangesetID:     changesetID,
			PatchsetID:      patchsetID,
			ExecutionTarget: "runner",
			TrustClass:      "pool",
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := wfStore.ClaimRunnerRun(bg, runID, runnerID, "sess_"+runID, "lease_"+runID, 0, time.Minute, time.Minute); err != nil {
			t.Fatal(err)
		}
		exitCode := 0
		if conclusion != "success" {
			exitCode = 1
		}
		if _, err := wfStore.FinishRunAndPromoteStaged(bg, runID, 1, conclusion, "", &exitCode); err != nil {
			t.Fatal(err)
		}
	}
	seedCompletedRunnerRun("wrun_stats_unit", "payment/unit", "success")
	seedCompletedRunnerRun("wrun_stats_lint", "payment/lint", "failure")

	// ListRunners surfaces uptime metadata and batched 24h summary.
	listed, err := runners.ListRunners(ownerCtx, &corev1.ListRunnersRequest{})
	if err != nil {
		t.Fatalf("ListRunners: %v", err)
	}
	var found *corev1.Runner
	for _, d := range listed.Runners {
		if d.Id == runnerID {
			found = d
			break
		}
	}
	if found == nil {
		t.Fatalf("ListRunners missing runner %s", runnerID)
	}
	if found.GetMetadata().GetUptimeSeconds() != 4321 {
		t.Fatalf("ListRunners uptime_seconds = %d, want 4321", found.GetMetadata().GetUptimeSeconds())
	}
	if s := found.GetStats_24H(); s.GetTotalRuns() != 2 || s.GetPassedRuns() != 1 || s.GetFailedRuns() != 1 {
		t.Fatalf("ListRunners stats_24h = %+v, want total=2 passed=1 failed=1", s)
	}

	// GetRunnerStats succeeds for the claiming owner over Postgres and returns workflows + recent runs.
	stats, err := runners.GetRunnerStats(ownerCtx, &corev1.GetRunnerStatsRequest{
		RunnerId: runnerID,
		Window:   "24h",
	})
	if err != nil {
		t.Fatalf("GetRunnerStats(owner): %v", err)
	}
	if stats.GetWindow() != "24h" || stats.GetSummary().GetTotalRuns() != 2 {
		t.Fatalf("GetRunnerStats summary = %+v", stats.GetSummary())
	}
	if len(stats.GetWorkflows()) != 2 || len(stats.GetRecentRuns()) != 2 || len(stats.GetBuckets()) != 24 {
		t.Fatalf("GetRunnerStats workflows=%d recent=%d buckets=%d, want 2, 2, 24", len(stats.GetWorkflows()), len(stats.GetRecentRuns()), len(stats.GetBuckets()))
	}

	// Stranger cannot inspect another account's runner stats.
	if _, err := runners.GetRunnerStats(strangerCtx, &corev1.GetRunnerStatsRequest{
		RunnerId: runnerID,
		Window:   "24h",
	}); grpcstatus.Code(err) != codes.NotFound {
		t.Fatalf("GetRunnerStats(stranger) code = %v, want NotFound", grpcstatus.Code(err))
	}
}

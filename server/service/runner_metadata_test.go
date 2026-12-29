package service

import (
	"context"
	"reflect"
	"testing"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestStandbyPollPersistsAndPreservesRunnerMetadata(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")

	// Register via StandbyPoll with full metadata.
	resp, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:              "mac-studio",
		Runtime:           workflowRunnerRuntime,
		Version:           "0.2.0",
		ContainerRuntimes: []string{"docker"},
		AllowHostExec:     true,
		Metadata: &corev1.RunnerMetadata{
			Os:            "darwin",
			Arch:          "arm64",
			OsVersion:     "macOS 15.3",
			CpuCores:      14,
			CpuModel:      "Apple M3 Max",
			MemoryBytes:   64 * 1024 * 1024 * 1024,
			DiskFreeBytes: 400 * 1024 * 1024 * 1024,
			Concurrency:   4,
			Labels:        []string{"prod", "darwin", "arm64"},
			Hostname:      "studio.local",
		},
	})
	if err != nil {
		t.Fatalf("StandbyPoll with metadata: %v", err)
	}
	runner, err := mem.Runners.GetRunner(ctx, resp.GetRunnerId())
	if err != nil {
		t.Fatalf("GetRunner: %v", err)
	}
	meta := runner.GetMetadata()
	if meta == nil {
		t.Fatal("expected metadata to be persisted")
	}
	if meta.GetOsVersion() != "macOS 15.3" || meta.GetCpuCores() != 14 || !meta.GetAllowHostExec() || meta.GetConcurrency() != 4 {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if !reflect.DeepEqual(meta.GetContainerRuntimes(), []string{"docker"}) {
		t.Fatalf("container_runtimes = %v", meta.GetContainerRuntimes())
	}
	if !reflect.DeepEqual(meta.GetLabels(), []string{"prod", "darwin", "arm64"}) {
		t.Fatalf("labels = %v", meta.GetLabels())
	}

	// A follow-up poll from an older runner (no metadata) must preserve stored metadata.
	if _, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "mac-studio",
		Runtime: workflowRunnerRuntime,
		Version: "0.1.0",
	}); err != nil {
		t.Fatalf("follow-up StandbyPoll: %v", err)
	}
	after, err := mem.Runners.GetRunner(ctx, resp.GetRunnerId())
	if err != nil {
		t.Fatalf("GetRunner after follow-up poll: %v", err)
	}
	if after.GetMetadata().GetOsVersion() != "macOS 15.3" {
		t.Fatalf("follow-up poll clobbered metadata: %+v", after.GetMetadata())
	}
}

func TestSetRunnerLabelsSurvivesReconnectAndAttachesGroups(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")

	// Register a runner and put its owner in an account group.
	poll, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "deploy-vm",
		Runtime: workflowRunnerRuntime,
		Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("StandbyPoll: %v", err)
	}
	if _, err := mem.Auth.CreateGroup(ctx, "acme", "prod-vm-runners", "Deploy fleet", "user_alice"); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := mem.Auth.AddGroupMember(ctx, "acme", "prod-vm-runners", "user_alice", "user_alice"); err != nil {
		t.Fatalf("AddGroupMember: %v", err)
	}

	// Set server-managed labels.
	labeled, err := handlers.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: poll.GetRunnerId(),
		Labels:   []string{"Deploy", "prod-vm", "deploy"},
	})
	if err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	if !reflect.DeepEqual(labeled.GetLabels(), []string{"deploy", "prod-vm"}) {
		t.Fatalf("labels = %v, want [deploy prod-vm]", labeled.GetLabels())
	}
	if !reflect.DeepEqual(labeled.GetGroups(), []string{"@acme/prod-vm-runners"}) {
		t.Fatalf("groups = %v, want [@acme/prod-vm-runners]", labeled.GetGroups())
	}

	// Invalid label is rejected.
	if _, err := handlers.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: poll.GetRunnerId(),
		Labels:   []string{"bad label!"},
	}); err == nil {
		t.Fatal("expected error for invalid label")
	}

	// Reconnecting must NOT wipe server-managed labels.
	if _, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "deploy-vm",
		Runtime: workflowRunnerRuntime,
		Version: "0.3.0",
		Metadata: &corev1.RunnerMetadata{
			Os:   "linux",
			Arch: "amd64",
		},
	}); err != nil {
		t.Fatalf("reconnect StandbyPoll: %v", err)
	}
	listed, err := handlers.Runner.ListRunners(alice, &corev1.ListRunnersRequest{})
	if err != nil {
		t.Fatalf("ListRunners: %v", err)
	}
	if len(listed.GetRunners()) != 1 || !reflect.DeepEqual(listed.GetRunners()[0].GetLabels(), []string{"deploy", "prod-vm"}) {
		t.Fatalf("server labels did not survive reconnect: %+v", listed.GetRunners())
	}
}

func TestRunnerPoolLabelRoutingMatchesEligibleRunners(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")

	macPoll, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "mac-primary",
		Runtime: workflowRunnerRuntime,
		Version: "0.2.0",
		Metadata: &corev1.RunnerMetadata{
			Os:   "darwin",
			Arch: "arm64",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gpuPoll, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "linux-gpu",
		Runtime: workflowRunnerRuntime,
		Version: "0.2.0",
		Metadata: &corev1.RunnerMetadata{
			Os:   "linux",
			Arch: "amd64",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: gpuPoll.GetRunnerId(),
		Labels:   []string{"gpu", "ci"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Runners.SetAccountRunnerPool(ctx, "acme", []string{macPoll.GetRunnerId(), gpuPoll.GetRunnerId()}); err != nil {
		t.Fatal(err)
	}

	mac, err := mem.Runners.GetRunner(ctx, macPoll.GetRunnerId())
	if err != nil {
		t.Fatal(err)
	}
	gpu, err := mem.Runners.GetRunner(ctx, gpuPoll.GetRunnerId())
	if err != nil {
		t.Fatal(err)
	}

	poolRun := storage.WorkflowRunRecord{
		ExecutionTarget: "runner",
		TrustClass:      string(workflowspec.TrustClassPool),
	}

	// Default pool workflow matches both online runners.
	defaultWF := workflowspec.CompiledWorkflow{RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool}}
	if !runnerMatchesWorkflowRun(mac, "user_alice", poolRun, defaultWF) || !runnerMatchesWorkflowRun(gpu, "user_alice", poolRun, defaultWF) {
		t.Fatalf("default pool workflow should match both mac and gpu runners")
	}

	// Label target "gpu" skips mac-primary and matches linux-gpu.
	gpuWF := workflowspec.CompiledWorkflow{RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool, Labels: []string{"gpu"}}}
	if runnerMatchesWorkflowRun(mac, "user_alice", poolRun, gpuWF) || !runnerMatchesWorkflowRun(gpu, "user_alice", poolRun, gpuWF) {
		t.Fatalf("gpu pool workflow should match only linux-gpu")
	}

	// OS target "darwin" matches mac-primary even without an explicit "darwin" server label.
	darwinWF := workflowspec.CompiledWorkflow{RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool, OS: "darwin"}}
	if !runnerMatchesWorkflowRun(mac, "user_alice", poolRun, darwinWF) || runnerMatchesWorkflowRun(gpu, "user_alice", poolRun, darwinWF) {
		t.Fatalf("darwin pool workflow should match only mac-primary")
	}

	// Unmatched label matches neither runner.
	noneWF := workflowspec.CompiledWorkflow{RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool, Labels: []string{"nonexistent-fleet"}}}
	if runnerMatchesWorkflowRun(mac, "user_alice", poolRun, noneWF) || runnerMatchesWorkflowRun(gpu, "user_alice", poolRun, noneWF) {
		t.Fatalf("unmatched label should match no runners")
	}

	// Strict trust-class isolation: hosted runs NEVER match any self-hosted runner.
	hostedRun := storage.WorkflowRunRecord{
		ExecutionTarget: "hosted",
		TrustClass:      string(workflowspec.TrustClassHosted),
	}
	hostedWF := workflowspec.CompiledWorkflow{RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassHosted}}
	if runnerMatchesWorkflowRun(mac, "user_alice", hostedRun, hostedWF) || runnerMatchesWorkflowRun(gpu, "user_alice", hostedRun, hostedWF) {
		t.Fatalf("hosted run must never match self-hosted runners")
	}
}

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
)

func TestStandbyPollPersistsAndPreservesRunnerMetadata(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")

	// Register via StandbyPoll with full metadata.
	resp, err := handlers.Agent.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:              "mac-studio",
		Runtime:           "automation",
		Version:           "0.2.0",
		ContainerRuntimes: []string{"docker"},
		AllowHostExec:     true,
		Metadata: &corev1.RunnerMetadata{
			Os:               "darwin",
			Arch:             "arm64",
			OsVersion:        "macOS 15.3",
			CpuCores:         14,
			CpuModel:         "Apple M3 Max",
			MemoryBytes:      64 * 1024 * 1024 * 1024,
			DiskFreeBytes:    400 * 1024 * 1024 * 1024,
			CheckConcurrency: 4,
			Labels:           []string{"prod", "darwin", "arm64"},
			Hostname:         "studio.local",
		},
	})
	if err != nil {
		t.Fatalf("StandbyPoll with metadata: %v", err)
	}
	daemon, err := mem.Agents.GetDaemon(ctx, resp.GetDaemonId())
	if err != nil {
		t.Fatalf("GetDaemon: %v", err)
	}
	meta := daemon.GetMetadata()
	if meta == nil {
		t.Fatal("expected metadata to be persisted")
	}
	if meta.GetOsVersion() != "macOS 15.3" || meta.GetCpuCores() != 14 || !meta.GetAllowHostExec() {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if !reflect.DeepEqual(meta.GetContainerRuntimes(), []string{"docker"}) {
		t.Fatalf("container_runtimes = %v", meta.GetContainerRuntimes())
	}
	if !reflect.DeepEqual(meta.GetLabels(), []string{"prod", "darwin", "arm64"}) {
		t.Fatalf("labels = %v", meta.GetLabels())
	}

	// A follow-up poll from an older daemon (no metadata) must preserve stored metadata.
	if _, err := handlers.Agent.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "mac-studio",
		Runtime: "automation",
		Version: "0.1.0",
	}); err != nil {
		t.Fatalf("legacy StandbyPoll: %v", err)
	}
	after, err := mem.Agents.GetDaemon(ctx, resp.GetDaemonId())
	if err != nil {
		t.Fatalf("GetDaemon after legacy poll: %v", err)
	}
	if after.GetMetadata().GetOsVersion() != "macOS 15.3" {
		t.Fatalf("legacy poll clobbered metadata: %+v", after.GetMetadata())
	}
}

func TestStandaloneRunnerClaimRegistersMetadataWithoutDuplicatingUnifiedDaemon(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	runnerSvc := &AutomationRunService{
		Auth:        mem.Auth,
		Agents:      mem.Agents,
		Automations: mem.Automations,
		Engine:      &automations.Engine{},
	}
	alice := subjectCtx("user_alice")

	// 1) Standalone `gs runner poll` (no daemon_id) registers itself in agent_daemons.
	body, _ := json.Marshal(runnerClaimRequest{
		Account: "acme",
		Name:    "prod-vm-deployer",
		Version: "0.2.0",
		Labels:  []string{"prod-vm"},
		Metadata: &runnerClaimMetadata{
			OS:                "linux",
			Arch:              "amd64",
			OSVersion:         "Ubuntu 24.04.2 LTS",
			CPUCores:          2,
			MemoryBytes:       4 * 1024 * 1024 * 1024,
			DiskFreeBytes:     30 * 1024 * 1024 * 1024,
			ContainerRuntimes: []string{"docker"},
			AllowHostExec:     true,
			Labels:            []string{"prod-vm", "linux", "amd64"},
			Hostname:          "gitslice-prod-vm",
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", bytes.NewReader(body)).WithContext(alice)
	rec := httptest.NewRecorder()
	runnerSvc.ServeRunnerHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("standalone claim status = %d body=%s", rec.Code, rec.Body.String())
	}

	listed, err := handlers.Agent.ListDaemons(alice, &corev1.ListDaemonsRequest{})
	if err != nil {
		t.Fatalf("ListDaemons: %v", err)
	}
	if len(listed.GetDaemons()) != 1 {
		t.Fatalf("expected 1 daemon, got %d", len(listed.GetDaemons()))
	}
	d := listed.GetDaemons()[0]
	if d.GetName() != "prod-vm-deployer" || d.GetRuntime() != "runner" || d.GetVersion() != "0.2.0" {
		t.Fatalf("unexpected daemon: %+v", d)
	}
	if d.GetMetadata().GetOsVersion() != "Ubuntu 24.04.2 LTS" || d.GetMetadata().GetCpuCores() != 2 {
		t.Fatalf("unexpected metadata: %+v", d.GetMetadata())
	}
	if !reflect.DeepEqual(d.GetMetadata().GetLabels(), []string{"prod-vm", "linux", "amd64"}) {
		t.Fatalf("unexpected labels: %v", d.GetMetadata().GetLabels())
	}

	// 2) Unified `gs runner start --account` passes daemon_id and must NOT create a second daemon row.
	existing, err := handlers.Agent.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "unified-box",
		Runtime: "automation",
		Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("StandbyPoll unified-box: %v", err)
	}
	unifiedBody, _ := json.Marshal(runnerClaimRequest{
		Account:  "acme",
		DaemonID: existing.GetDaemonId(),
		Name:     "should-not-duplicate",
		Version:  "0.2.0",
	})
	req2 := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", bytes.NewReader(unifiedBody)).WithContext(alice)
	rec2 := httptest.NewRecorder()
	runnerSvc.ServeRunnerHTTP(rec2, req2)
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("unified claim status = %d body=%s", rec2.Code, rec2.Body.String())
	}

	all, err := mem.Agents.ListDaemons(ctx, "user_alice")
	if err != nil {
		t.Fatalf("ListDaemons: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected exactly 2 daemons (standalone + unified), got %d", len(all))
	}
}

func TestSetDaemonLabelsSurvivesReconnectAndAttachesGroups(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")

	// Register a daemon and put its owner in an account group.
	poll, err := handlers.Agent.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "deploy-vm",
		Runtime: "automation",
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
	labeled, err := handlers.Agent.SetDaemonLabels(alice, &corev1.SetDaemonLabelsRequest{
		DaemonId: poll.GetDaemonId(),
		Labels:   []string{"Deploy", "prod-vm", "deploy"},
	})
	if err != nil {
		t.Fatalf("SetDaemonLabels: %v", err)
	}
	if !reflect.DeepEqual(labeled.GetLabels(), []string{"deploy", "prod-vm"}) {
		t.Fatalf("labels = %v, want [deploy prod-vm]", labeled.GetLabels())
	}
	if !reflect.DeepEqual(labeled.GetGroups(), []string{"@acme/prod-vm-runners"}) {
		t.Fatalf("groups = %v, want [@acme/prod-vm-runners]", labeled.GetGroups())
	}

	// Invalid label is rejected.
	if _, err := handlers.Agent.SetDaemonLabels(alice, &corev1.SetDaemonLabelsRequest{
		DaemonId: poll.GetDaemonId(),
		Labels:   []string{"bad label!"},
	}); err == nil {
		t.Fatal("expected error for invalid label")
	}

	// Reconnecting must NOT wipe server-managed labels.
	if _, err := handlers.Agent.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "deploy-vm",
		Runtime: "automation",
		Version: "0.3.0",
		Metadata: &corev1.RunnerMetadata{
			Os:   "linux",
			Arch: "amd64",
		},
	}); err != nil {
		t.Fatalf("reconnect StandbyPoll: %v", err)
	}
	listed, err := handlers.Agent.ListDaemons(alice, &corev1.ListDaemonsRequest{})
	if err != nil {
		t.Fatalf("ListDaemons: %v", err)
	}
	if len(listed.GetDaemons()) != 1 || !reflect.DeepEqual(listed.GetDaemons()[0].GetLabels(), []string{"deploy", "prod-vm"}) {
		t.Fatalf("server labels did not survive reconnect: %+v", listed.GetDaemons())
	}
}

func TestCheckPoolLabelRoutingPicksMatchingOnlineDaemon(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")

	slice, err := mem.Slices.Resolve(ctx, &corev1.SliceRef{Account: "acme", Slice: "payment"})
	if err != nil {
		t.Fatalf("Resolve slice: %v", err)
	}

	mac, err := handlers.Agent.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "mac-primary",
		Runtime: "automation",
		Version: "0.2.0",
		Metadata: &corev1.RunnerMetadata{
			Os:   "darwin",
			Arch: "arm64",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gpu, err := handlers.Agent.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "linux-gpu",
		Runtime: "automation",
		Version: "0.2.0",
		Metadata: &corev1.RunnerMetadata{
			Os:   "linux",
			Arch: "amd64",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Agent.SetDaemonLabels(alice, &corev1.SetDaemonLabelsRequest{
		DaemonId: gpu.GetDaemonId(),
		Labels:   []string{"gpu", "ci"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Slices.SetAccountCIDaemons(ctx, "acme", []string{mac.GetDaemonId(), gpu.GetDaemonId()}); err != nil {
		t.Fatal(err)
	}

	// Default (no target) picks primary (#1 mac-primary).
	gotDefault, refusal := handlers.Agent.dispatcher.pickDaemonForTargets(ctx, slice, nil)
	if refusal != "" || gotDefault != mac.GetDaemonId() {
		t.Fatalf("default pick = (%q, %q), want %q", gotDefault, refusal, mac.GetDaemonId())
	}
	// Label target "gpu" skips mac-primary and picks linux-gpu.
	gotGPU, refusal := handlers.Agent.dispatcher.pickDaemonForTargets(ctx, slice, []string{"gpu"})
	if refusal != "" || gotGPU != gpu.GetDaemonId() {
		t.Fatalf("gpu pick = (%q, %q), want %q", gotGPU, refusal, gpu.GetDaemonId())
	}
	// OS target "darwin" picks mac-primary even without an explicit "darwin" label.
	gotDarwin, refusal := handlers.Agent.dispatcher.pickDaemonForTargets(ctx, slice, []string{"darwin"})
	if refusal != "" || gotDarwin != mac.GetDaemonId() {
		t.Fatalf("darwin pick = (%q, %q), want %q", gotDarwin, refusal, mac.GetDaemonId())
	}
	// Unmatched target returns empty so non-pool runs_on runners can claim instead.
	gotNone, _ := handlers.Agent.dispatcher.pickDaemonForTargets(ctx, slice, []string{"nonexistent-fleet"})
	if gotNone != "" {
		t.Fatalf("unmatched target pick = %q, want empty", gotNone)
	}
}

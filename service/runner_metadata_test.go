package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"gitslice.io/gitslice/internal/automations"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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

	// 1) Standalone `gs agent runner` (no daemon_id) registers itself in agent_daemons.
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

	// 2) Unified `gs agent start --account` passes daemon_id and must NOT create a second daemon row.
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

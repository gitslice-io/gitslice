package automations

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestParseCollapseQueuedCacheRunsOnAndHTTPCallback(t *testing.T) {
	file, err := Parse([]byte(`
version: 1
automations:
  deploy:
    on: [push, manual]
    concurrency_group: prod-server
    concurrency: collapse-queued
    action:
      steps:
        - id: build
          bash:
            runtime: go
            checkout: folder
            cache:
              - key: "go-${{ hashFiles('go.sum', 'go.mod') }}"
                restore_keys: ["go-"]
                paths: [/go/pkg/mod, /root/.cache/go-build]
            run: "go build ./cmd/gitslice-server"
        - id: rollout
          timeout: 30m
          bash:
            runs_on:
              - prod-vm
              - agent_6fc36549c05b21b07d151dc7a0b98414
            checkout: none
            run: "/opt/gitslice/bin/activate.sh"
  single_agent:
    on: [manual]
    action:
      bash:
        runs_on: agent_6fc36549c05b21b07d151dc7a0b98414
        run: "echo single"
  single_label:
    on: [manual]
    action:
      bash:
        runs_on: deploy-fleet
        run: "echo label"
  hook:
    on: [push]
    concurrency_group: hooks
    concurrency: collapse-queued
    secrets: [HOOK_SECRET]
    action:
      http:
        url: https://deploy.example.com/hook
        sign: HOOK_SECRET
        wait_for_callback: true
`))
	if err != nil {
		t.Fatalf("Parse valid enhanced automations: %v", err)
	}
	deploy := file.Automations["deploy"]
	if deploy.Concurrency != ConcurrencyCollapseQueued || deploy.ConcurrencyGroup != "prod-server" {
		t.Fatalf("deploy concurrency = %q group = %q", deploy.Concurrency, deploy.ConcurrencyGroup)
	}
	if len(deploy.Action.Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(deploy.Action.Steps))
	}
	buildBash := deploy.Action.Steps[0].Action.Bash
	if len(buildBash.Cache) != 1 || buildBash.Cache[0].Key != "go-${{ hashFiles('go.sum', 'go.mod') }}" {
		t.Fatalf("unexpected build cache: %+v", buildBash.Cache)
	}
	rolloutStep := deploy.Action.Steps[1]
	wantRunsOn := []string{"prod-vm", "agent_6fc36549c05b21b07d151dc7a0b98414"}
	if len(rolloutStep.Action.Bash.RunsOn) != len(wantRunsOn) || rolloutStep.Action.Bash.RunsOn[0] != wantRunsOn[0] || rolloutStep.Action.Bash.RunsOn[1] != wantRunsOn[1] || rolloutStep.Timeout != 30*time.Minute {
		t.Fatalf("unexpected rollout step: %+v", rolloutStep)
	}
	if single := file.Automations["single_agent"].Action.Bash.RunsOn; len(single) != 1 || single[0] != "agent_6fc36549c05b21b07d151dc7a0b98414" {
		t.Fatalf("unexpected single_agent runs_on: %+v", single)
	}
	if lbl := file.Automations["single_label"].Action.Bash.RunsOn; len(lbl) != 1 || lbl[0] != "deploy-fleet" {
		t.Fatalf("unexpected single_label runs_on: %+v", lbl)
	}
	if _, _, err := ParseRunsOnTarget("@Acme/Prod-Runners"); err == nil || !strings.Contains(err.Error(), "use runner labels (e.g. prod-vm) instead of @account/group") {
		t.Fatalf("ParseRunsOnTarget group err = %v, want actionable rejection", err)
	}
	if kind, canon, err := ParseRunsOnTarget("Prod-VM"); err != nil || kind != RunsOnKindLabel || canon != "prod-vm" {
		t.Fatalf("ParseRunsOnTarget label = (%q, %q, %v)", kind, canon, err)
	}
	if kind, canon, err := ParseRunsOnTarget("agent_6fc36549c05b21b07d151dc7a0b98414"); err != nil || kind != RunsOnKindAgent || canon != "agent_6fc36549c05b21b07d151dc7a0b98414" {
		t.Fatalf("ParseRunsOnTarget agent = (%q, %q, %v)", kind, canon, err)
	}
	hook := file.Automations["hook"]
	if !hook.Action.HTTP.WaitForCallback || hook.ConcurrencyGroup != "hooks" {
		t.Fatalf("unexpected hook: %+v", hook)
	}

	// Negative validation cases.
	invalidCases := map[string]string{
		"runs_on with runtime": `
version: 1
automations:
  bad:
    on: [manual]
    action:
      bash:
        runs_on: prod-vm
        runtime: go
        run: "echo hi"
`,
		"runs_on bad label": `
version: 1
automations:
  bad:
    on: [manual]
    action:
      bash:
        runs_on: "bad label!"
        run: "echo hi"
`,
		"cache blocked secret path": `
version: 1
automations:
  bad:
    on: [manual]
    action:
      bash:
        cache:
          - key: "k"
            paths: [/run/secrets]
        run: "echo hi"
`,
		"cache invalid hashFiles": `
version: 1
automations:
  bad:
    on: [manual]
    action:
      bash:
        cache:
          - key: "go-${{ hashFiles(unquoted) }}"
            paths: [/go/pkg/mod]
        run: "echo hi"
`,
		"http concurrency_group without wait_for_callback": `
version: 1
automations:
  bad:
    on: [push]
    concurrency_group: g
    action:
      http:
        url: https://example.com/hook
`,
	}
	for name, src := range invalidCases {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("%s: expected parse error, got nil", name)
		}
	}
}

func TestCollapseQueuedCancelsOnlyQueuedRuns(t *testing.T) {
	ctx := context.Background()
	store := memory.NewAutomationStore()
	engine := NewEngine(Stores{Automations: store}, Options{})

	created, err := store.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{Account: "acme", AutomationID: "deploy", Folder: "/acme", Action: ActionBash, EventID: "e1", EventKind: EventPush, ConcurrencyGroup: "prod", Status: storage.AutomationRunQueued},
		{Account: "acme", AutomationID: "deploy", Folder: "/acme", Action: ActionBash, EventID: "e2", EventKind: EventPush, ConcurrencyGroup: "prod", Status: storage.AutomationRunQueued},
	})
	if err != nil || len(created) != 2 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(created))
	}
	// Mark e1 as running; e2 stays queued.
	if _, err := store.ClaimAutomationRun(ctx, created[0].ID, time.Minute); err != nil {
		t.Fatalf("ClaimAutomationRun: %v", err)
	}

	// Collapsing queued runs in group "prod" must keep e1 running, cancel e2 with the superseding id, and preserve e3.
	e3, err := store.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{Account: "acme", AutomationID: "deploy", Folder: "/acme", Action: ActionBash, EventID: "e3", EventKind: EventPush, ConcurrencyGroup: "prod", Status: storage.AutomationRunQueued},
	})
	if err != nil || len(e3) != 1 {
		t.Fatalf("CreateAutomationRuns(e3): %v (%d)", err, len(e3))
	}
	engine.collapseQueued(ctx, "acme", "deploy", "prod", e3[0].ID)

	r1, _ := store.GetAutomationRun(ctx, created[0].ID)
	r2, _ := store.GetAutomationRun(ctx, created[1].ID)
	r3, _ := store.GetAutomationRun(ctx, e3[0].ID)
	if r1.Status != storage.AutomationRunRunning {
		t.Fatalf("running deploy was modified: status = %s, want running", r1.Status)
	}
	if r2.Status != storage.AutomationRunCanceled {
		t.Fatalf("queued deploy status = %s, want canceled", r2.Status)
	}
	if r2.Error != "superseded by newer queued run "+e3[0].ID {
		t.Fatalf("canceled deploy error = %q, want superseding run id %q", r2.Error, e3[0].ID)
	}
	if r3.Status != storage.AutomationRunQueued {
		t.Fatalf("superseding deploy status = %s, want queued", r3.Status)
	}
}

func TestCollapseQueuedDoesNotCancelDifferentAutomationInSameGroup(t *testing.T) {
	ctx := context.Background()
	store := memory.NewAutomationStore()
	engine := NewEngine(Stores{Automations: store}, Options{})

	created, err := store.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{Account: "acme", AutomationID: "workers/deploy-dispatcher", Folder: "/acme/workers", Action: ActionBash, EventID: "e1", EventKind: EventPush, ConcurrencyGroup: "prod-dispatcher", Status: storage.AutomationRunQueued},
		{Account: "acme", AutomationID: "workers/deploy-dispatcher-images", Folder: "/acme/workers", Action: ActionWorker, EventID: "e1", EventKind: EventPush, ConcurrencyGroup: "prod-dispatcher", Status: storage.AutomationRunQueued},
	})
	if err != nil || len(created) != 2 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(created))
	}

	// Collapsing queued runs for both automations from the same push must keep
	// both queued so concurrency_group serializes them rather than mutually
	// canceling each other.
	engine.collapseQueued(ctx, "acme", created[0].AutomationID, "prod-dispatcher", created[0].ID)
	engine.collapseQueued(ctx, "acme", created[1].AutomationID, "prod-dispatcher", created[1].ID)

	r0, _ := store.GetAutomationRun(ctx, created[0].ID)
	r1, _ := store.GetAutomationRun(ctx, created[1].ID)
	if r0.Status != storage.AutomationRunQueued {
		t.Fatalf("deploy-dispatcher status = %s (%q), want queued", r0.Status, r0.Error)
	}
	if r1.Status != storage.AutomationRunQueued {
		t.Fatalf("deploy-dispatcher-images status = %s (%q), want queued", r1.Status, r1.Error)
	}
}

func TestHTTPWaitForCallbackInjectsURLAndWaits(t *testing.T) {
	ctx := context.Background()
	store := memory.NewAutomationStore()

	var gotHeader string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Gitslice-Callback-URL")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	engine := NewEngine(Stores{Automations: store}, Options{
		CallbackBaseURL:     "https://api.gitslice.io",
		DispatchSecret:      "test-dispatch-secret",
		AllowPrivateTargets: true,
		Client:              srv.Client(),
	})

	specBytes, _ := json.Marshal(RunSpec{
		Name: "deploy-hook",
		Automation: Automation{
			On:          []string{EventPush},
			Concurrency: ConcurrencyCollapseQueued,
			Timeout:     10 * time.Minute,
			Action: Action{
				Kind: ActionHTTP,
				HTTP: &HTTPAction{
					URL:             srv.URL + "/deploy",
					WaitForCallback: true,
				},
			},
		},
	})
	created, err := store.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:          "acme",
		AutomationID:     "deploy-hook",
		Folder:           "/acme",
		Action:           ActionHTTP,
		EventID:          "evt_1",
		EventKind:        EventPush,
		ConcurrencyGroup: "prod",
		Spec:             specBytes,
		Payload:          []byte(`{"event":"push"}`),
		Status:           storage.AutomationRunQueued,
		MaxAttempts:      1,
	}})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}

	engine.Drain(ctx)

	got, err := store.GetAutomationRun(ctx, created[0].ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status != storage.AutomationRunWaiting {
		t.Fatalf("status = %s (err=%q), want waiting", got.Status, got.Error)
	}
	wantPrefix := "https://api.gitslice.io/automation-callback/" + created[0].ID + "/"
	if !strings.HasPrefix(gotHeader, wantPrefix) {
		t.Fatalf("X-Gitslice-Callback-URL = %q, want prefix %q", gotHeader, wantPrefix)
	}
	if bodyURL, _ := gotBody["callback_url"].(string); bodyURL != gotHeader {
		t.Fatalf("body callback_url = %q, want %q", bodyURL, gotHeader)
	}
}

func TestTokenKeySurvivesEngineRestart(t *testing.T) {
	key := []byte("restart-stable-automation-token-key")
	before := NewEngine(Stores{}, Options{TokenKey: key, CallbackBaseURL: "https://api.gitslice.io"})
	after := NewEngine(Stores{}, Options{TokenKey: key, CallbackBaseURL: "https://api.gitslice.io"})

	tok := before.RunToken("trun_restart_1", time.Now().Add(time.Hour))
	gotID, err := after.ParseRunToken(tok)
	if err != nil || gotID != "trun_restart_1" {
		t.Fatalf("after restart ParseRunToken = (%q, %v), want (trun_restart_1, nil)", gotID, err)
	}
	if before.CallbackSignature("trun_restart_1") != after.CallbackSignature("trun_restart_1") {
		t.Fatalf("callback signature changed across restart")
	}
}

func TestCheckActionAutomationReopensAndRecoversAfterCheckRerun(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sl := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	mem.PutCommitWithFiles("sha256:base", []storage.FileEntry{
		{Path: "/acme/app/main.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 10},
	}, []string{"/acme/app/main.go"})
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sl.Ref,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "sha256:base",
		Title:          "title",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base",
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(Stores{Automations: mem.Automations, Checks: mem.Checks}, Options{})
	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			Account:      "acme",
			AutomationID: "ci",
			Folder:       "/acme",
			Action:       ActionBash,
			EventID:      "evt_1",
			EventKind:    storage.EventChangesetCreated,
			ChangesetID:  cs.Id,
			PatchsetID:   ps.Id,
			Status:       storage.AutomationRunWaiting,
			Spec:         []byte(`{"automation":{"timeout":600000000000,"action":{"kind":"bash","bash":{"image":"golang:1.25","run":"go test ./..."}}}}`),
		},
		{
			Account:      "acme",
			AutomationID: "deploy",
			Folder:       "/acme",
			Action:       ActionBash,
			EventID:      "evt_2",
			EventKind:    EventPush,
			Status:       storage.AutomationRunFailed,
			Error:        "exit 1",
		},
	})
	if err != nil || len(created) != 2 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(created))
	}
	ciRunID := created[0].ID
	bashRunID := created[1].ID

	// Attempt 1: build passes, test fails -> parent ci transitions waiting -> failed.
	buildRun, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "build", Provenance: "ci", Status: "passed", AutomationRunID: ciRunID,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = buildRun
	testAttempt1, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "test", Provenance: "ci", Status: "failed", AutomationRunID: ciRunID,
	})
	if err != nil {
		t.Fatal(err)
	}
	engine.FinishIfDone(ctx, ciRunID)
	got, _ := mem.Automations.GetAutomationRun(ctx, ciRunID)
	if got.Status != storage.AutomationRunFailed {
		t.Fatalf("after attempt 1 failure status = %s, want failed", got.Status)
	}

	// Non-check automation must NOT be reopened by ReopenForCheckRerun.
	engine.ReopenForCheckRerun(ctx, bashRunID)
	gotBash, _ := mem.Automations.GetAutomationRun(ctx, bashRunID)
	if gotBash.Status != storage.AutomationRunFailed {
		t.Fatalf("bash automation status changed to %s, want failed", gotBash.Status)
	}

	// Attempt 2: test is rerun (superseding attempt 1) -> ci reopens to waiting while running.
	testAttempt2, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "test", Provenance: "ci", Status: "queued", AutomationRunID: ciRunID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if testAttempt2.GetAttempt() <= testAttempt1.GetAttempt() {
		t.Fatalf("expected attempt 2 > attempt 1, got %d <= %d", testAttempt2.GetAttempt(), testAttempt1.GetAttempt())
	}
	engine.ReopenForCheckRerun(ctx, ciRunID)
	got, _ = mem.Automations.GetAutomationRun(ctx, ciRunID)
	if got.Status != storage.AutomationRunWaiting {
		t.Fatalf("after check rerun status = %s, want waiting", got.Status)
	}
	// While attempt 2 is open, FinishIfDone must keep it waiting.
	engine.FinishIfDone(ctx, ciRunID)
	got, _ = mem.Automations.GetAutomationRun(ctx, ciRunID)
	if got.Status != storage.AutomationRunWaiting {
		t.Fatalf("while attempt 2 queued status = %s, want waiting", got.Status)
	}

	// Attempt 2 passes -> ci transitions waiting -> succeeded!
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, testAttempt2.GetId(), "passed", 0, "ok"); err != nil {
		t.Fatal(err)
	}
	engine.FinishIfDone(ctx, ciRunID)
	got, _ = mem.Automations.GetAutomationRun(ctx, ciRunID)
	if got.Status != storage.AutomationRunSucceeded {
		t.Fatalf("after attempt 2 passed status = %s, want succeeded", got.Status)
	}

	// Direct recovery safety net: even if ci was still marked failed when attempt 2 passed,
	// FinishIfDone re-settles it to succeeded.
	if _, err := mem.Automations.UpdateAutomationRun(ctx, ciRunID, []string{storage.AutomationRunSucceeded}, storage.AutomationRunUpdate{
		Status: storage.AutomationRunFailed,
		Error:  "stale failure",
	}); err != nil {
		t.Fatal(err)
	}
	engine.FinishIfDone(ctx, ciRunID)
	got, _ = mem.Automations.GetAutomationRun(ctx, ciRunID)
	if got.Status != storage.AutomationRunSucceeded || got.Error != "" {
		t.Fatalf("direct FinishIfDone recovery = (%s, %q), want (succeeded, \"\")", got.Status, got.Error)
	}
}

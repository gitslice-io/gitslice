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

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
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
              - "@acme/prod-runners"
              - agent_6fc36549c05b21b07d151dc7a0b98414
            checkout: none
            run: "/opt/gitslice/bin/activate.sh"
  single_agent:
    on: [manual]
    action:
      bash:
        runs_on: agent_6fc36549c05b21b07d151dc7a0b98414
        run: "echo single"
  single_group:
    on: [manual]
    action:
      bash:
        runs_on: "@acme/deploy-fleet"
        run: "echo group"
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
	wantRunsOn := []string{"@acme/prod-runners", "agent_6fc36549c05b21b07d151dc7a0b98414"}
	if len(rolloutStep.Action.Bash.RunsOn) != len(wantRunsOn) || rolloutStep.Action.Bash.RunsOn[0] != wantRunsOn[0] || rolloutStep.Action.Bash.RunsOn[1] != wantRunsOn[1] || rolloutStep.Timeout != 30*time.Minute {
		t.Fatalf("unexpected rollout step: %+v", rolloutStep)
	}
	if single := file.Automations["single_agent"].Action.Bash.RunsOn; len(single) != 1 || single[0] != "agent_6fc36549c05b21b07d151dc7a0b98414" {
		t.Fatalf("unexpected single_agent runs_on: %+v", single)
	}
	if grp := file.Automations["single_group"].Action.Bash.RunsOn; len(grp) != 1 || grp[0] != "@acme/deploy-fleet" {
		t.Fatalf("unexpected single_group runs_on: %+v", grp)
	}
	if kind, canon, err := ParseRunsOnTarget("@Acme/Prod-Runners"); err != nil || kind != RunsOnKindGroup || canon != "@acme/prod-runners" {
		t.Fatalf("ParseRunsOnTarget group = (%q, %q, %v)", kind, canon, err)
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

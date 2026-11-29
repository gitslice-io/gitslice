package automations

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
)

func TestDrainRecoversWaitingPipelineAfterStepFinish(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	engine := NewEngine(Stores{
		Automations: mem.Automations,
		Checks:      mem.Checks,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
	}, Options{})

	spec := RunSpec{
		Name: "deploy-pipe",
		Automation: Automation{
			Timeout: time.Hour,
			Action: Action{
				Kind: ActionSteps,
				Steps: []StepSpec{
					{ID: "build", Action: Action{Kind: ActionHTTP, HTTP: &HTTPAction{URL: "https://example.com/1"}}},
					{ID: "ship", Action: Action{Kind: ActionHTTP, HTTP: &HTTPAction{URL: "https://example.com/2"}}},
				},
			},
		},
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "deploy-pipe",
		EventID:      "evt_pipe_recover",
		EventKind:    "push",
		Action:       ActionSteps,
		Status:       storage.AutomationRunWaiting,
		Deadline:     time.Now().Add(time.Hour),
		Spec:         rawSpec,
		MaxAttempts:  1,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("create parent pipeline: %v (%d)", err, len(created))
	}
	parent := created[0]

	// Simulate step 1 having already succeeded before a process crash prevented OnRunFinished.
	if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "deploy-pipe",
		EventID:      parent.ID + ":step:1",
		EventKind:    "push",
		Action:       ActionHTTP,
		Status:       storage.AutomationRunSucceeded,
		ParentRunID:  parent.ID,
		StepIndex:    1,
		StepID:       "build",
		MaxAttempts:  1,
	}}); err != nil {
		t.Fatalf("create finished step 1: %v", err)
	}

	// recoverWaitingPipelines (called by Drain) must launch step 2 automatically.
	engine.recoverWaitingPipelines(ctx)

	children, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		ParentRunID: parent.ID,
		Limit:       10,
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns: %v", err)
	}
	if len(children) != 2 {
		t.Fatalf("pipeline children = %d, want 2 (step 1 + recovered step 2)", len(children))
	}
	if children[1].StepID != "ship" || children[1].StepIndex != 2 {
		t.Fatalf("recovered child = %+v, want step 2 (ship)", children[1])
	}
}

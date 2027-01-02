package service

import (
	"encoding/json"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestWorkflowEngineFanOutResolvesAccountForTagAndIssueEvents(t *testing.T) {
	mem := memory.New()
	dispatcher := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Issues:     mem.Issues,
		Workflows:  mem.Workflows,
		Auth:       mem.Auth,
	}, events.Options{})
	wrappedSlices := events.WrapSlices(mem.Slices, dispatcher)
	wrappedIssues := events.WrapIssues(mem.Issues, dispatcher)
	wfStore := events.WrapWorkflows(mem.Workflows, dispatcher)

	engine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:          mem.Auth,
		Workflows:     wfStore,
		Changesets:    mem.Changesets,
		Slices:        wrappedSlices,
		Repository:    mem.Repository,
		Issues:        wrappedIssues,
		Runners:       mem.Runners,
		Projectors:    mem.Projectors,
		Notifications: mem.Notifications,
		Objects:       mem.Objects,
	}, WorkflowEngineOptions{})
	dispatcher.SetConsumers(engine, nil)

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    events.WrapChangesets(mem.Changesets, dispatcher),
		Repository:    mem.Repository,
		Slices:        wrappedSlices,
		Runners:       mem.Runners,
		Workflows:     wfStore,
		Issues:        wrappedIssues,
		Caches:        mem.Caches,
		Releases:      mem.Releases,
		CodeIntel:     mem.CodeIntel,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Blames:        mem.Blames,
		Projectors:    mem.Projectors,
	}, mem.Objects, nil, Options{
		WorkflowEngine: engine,
	})

	alice := asUser(t, h, "user_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "relorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "relorg", Slice: "home"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "relorg", Slice: "cli"},
		IncludedPaths: []string{"/relorg/src/cli"},
	}); err != nil {
		t.Fatalf("CreateSlice(cli): %v", err)
	}

	commitSliceFile(t, alice, h, mem, homeRef, "/relorg/.gitslice/workflows/release.yaml", `version: 2
on:
  tag.created: {}
runs_on:
  self_hosted: [prod-vm]
bash:
  checkout: none
  run: "echo release"
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/relorg/.gitslice/workflows/triage-issue.yaml", `version: 2
on:
  issue.opened: {}
runs_on:
  self_hosted: [prod-vm]
bash:
  checkout: none
  run: "echo triage"
`)
	headCommit := commitSliceFile(t, alice, h, mem, homeRef, "/relorg/.gitslice/workflows/label-issue.yaml", `version: 2
on:
  issue.labeled: {}
runs_on:
  self_hosted: [prod-vm]
bash:
  checkout: none
  run: "echo labeled"
`)
	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(alice); err != nil {
		t.Fatalf("project workflows: %v", err)
	}

	cliSlice, err := mem.Slices.Resolve(alice, &corev1.SliceRef{Account: "relorg", Slice: "cli"})
	if err != nil {
		t.Fatalf("Resolve(relorg/cli): %v", err)
	}

	// 1. WrapSlices.CreateTag emits tag.created with AccountID="" and SliceID=cliSlice.Id.
	if _, isNew, err := wrappedSlices.CreateTag(alice, storage.SliceTag{
		SliceID:   cliSlice.GetId(),
		Name:      "v0.5.7",
		CommitID:  headCommit,
		Message:   "Release v0.5.7",
		CreatedBy: "user_alice",
	}); err != nil || !isNew {
		t.Fatalf("CreateTag = (isNew=%v, err=%v), want (true, nil)", isNew, err)
	}

	// 2. WrapIssues.CreateIssue emits issue.created and issue.labeled with AccountID="" and SliceID=cliSlice.Id.
	if _, err := wrappedIssues.CreateIssue(alice, storage.CreateIssueInput{
		SliceID:         cliSlice.GetId(),
		Slice:           cliSlice.GetRef(),
		Title:           "Trigger triage workflow",
		Labels:          []string{"auto-fix"},
		AuthorSubjectID: "user_alice",
	}); err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	if err := dispatcher.DrainOnce(alice); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}

	tagRuns, _, err := mem.Workflows.ListRuns(alice, storage.WorkflowRunFilter{
		AccountID:  "relorg",
		WorkflowID: "release",
		Limit:      10,
	})
	if err != nil || len(tagRuns) != 1 {
		t.Fatalf("ListRuns(release) = (%d, %v), want 1 run launched from tag.created", len(tagRuns), err)
	}
	tagEv, err := mem.Workflows.GetWorkflowEvent(alice, tagRuns[0].EventID)
	if err != nil {
		t.Fatalf("GetWorkflowEvent(tag.created): %v", err)
	}
	if tagEv.AccountID != "relorg" || tagEv.Kind != storage.EventTagCreated || tagEv.TagName != "v0.5.7" || tagEv.CommitID != headCommit {
		t.Fatalf("unexpected tag workflow event: %+v", tagEv)
	}
	var payload struct {
		Slice struct {
			Account string `json:"account"`
			Name    string `json:"name"`
		} `json:"slice"`
		Tag struct {
			Name     string `json:"name"`
			CommitID string `json:"commit_id"`
			Message  string `json:"message"`
		} `json:"tag"`
	}
	if err := json.Unmarshal([]byte(tagEv.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal tag payload: %v", err)
	}
	if payload.Slice.Account != "relorg" || payload.Slice.Name != "cli" ||
		payload.Tag.Name != "v0.5.7" || payload.Tag.CommitID != headCommit || payload.Tag.Message != "Release v0.5.7" {
		t.Fatalf("unexpected tag event payload: %+v", payload)
	}

	issueRuns, _, err := mem.Workflows.ListRuns(alice, storage.WorkflowRunFilter{
		AccountID:  "relorg",
		WorkflowID: "triage-issue",
		Limit:      10,
	})
	if err != nil || len(issueRuns) != 1 {
		t.Fatalf("ListRuns(triage-issue) = (%d, %v), want 1 run launched from issue.created -> issue.opened", len(issueRuns), err)
	}

	labelRuns, _, err := mem.Workflows.ListRuns(alice, storage.WorkflowRunFilter{
		AccountID:  "relorg",
		WorkflowID: "label-issue",
		Limit:      10,
	})
	if err != nil || len(labelRuns) != 1 {
		t.Fatalf("ListRuns(label-issue) = (%d, %v), want 1 run launched from issue.labeled", len(labelRuns), err)
	}
}

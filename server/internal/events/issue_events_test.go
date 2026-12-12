package events

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type recordingEmitter struct {
	events []storage.Event
}

func (r *recordingEmitter) Emit(_ context.Context, ev storage.Event) {
	r.events = append(r.events, ev)
}
func (r *recordingEmitter) Flush(context.Context) {}

func TestWrapIssuesEmitsLifecycleEventsAndDispatcherBuildsPayload(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	slice := mem.PutSlice(ref, []string{"/acme/app"}, "private")

	rec := &recordingEmitter{}
	wrapped := WrapIssues(mem.Issues, rec)

	// 1. Create issue with initial label -> emits issue.created + issue.labeled
	issue, err := wrapped.CreateIssue(ctx, storage.CreateIssueInput{
		SliceID:         slice.Id,
		Slice:           ref,
		AuthorSubjectID: "user_alice",
		Title:           "Fix flaky build",
		Body:            "Steps to reproduce",
		Labels:          []string{"bug"},
	})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if len(rec.events) != 2 || rec.events[0].Kind != storage.EventIssueCreated || rec.events[1].Kind != storage.EventIssueLabeled {
		t.Fatalf("CreateIssue events = %+v, want [issue.created, issue.labeled]", rec.events)
	}

	// 2. Update labels (add auto-fix) -> emits issue.labeled with added_labels=["auto-fix"]
	rec.events = nil
	_, err = wrapped.UpdateIssue(ctx, storage.UpdateIssueInput{
		ID:             issue.Id,
		UpdateLabels:   true,
		Labels:         []string{"bug", "auto-fix"},
		ActorSubjectID: "user_alice",
	})
	if err != nil {
		t.Fatalf("UpdateIssue(labels): %v", err)
	}
	if len(rec.events) != 1 || rec.events[0].Kind != storage.EventIssueLabeled {
		t.Fatalf("UpdateIssue(labels) events = %+v, want [issue.labeled]", rec.events)
	}
	var labelData struct {
		Label       string   `json:"label"`
		AddedLabels []string `json:"added_labels"`
	}
	if err := json.Unmarshal([]byte(rec.events[0].Data), &labelData); err != nil {
		t.Fatalf("unmarshal label event data: %v", err)
	}
	if labelData.Label != "auto-fix" || len(labelData.AddedLabels) != 1 || labelData.AddedLabels[0] != "auto-fix" {
		t.Fatalf("labelData = %+v, want added_labels=[auto-fix]", labelData)
	}

	// 3. Add comment -> emits issue.commented with comment_id, hydrated by Dispatcher.payload
	rec.events = nil
	comment, err := wrapped.CreateIssueComment(ctx, issue.Id, "user_bob", "Looking into this")
	if err != nil {
		t.Fatalf("CreateIssueComment: %v", err)
	}
	if len(rec.events) != 1 || rec.events[0].Kind != storage.EventIssueCommented {
		t.Fatalf("CreateIssueComment events = %+v, want [issue.commented]", rec.events)
	}

	d := NewDispatcher(Stores{
		Events: mem.Events,
		Slices: mem.Slices,
		Issues: mem.Issues,
		Auth:   mem.Auth,
	}, Options{WebBaseURL: "https://gitslice.io"})

	ec, err := d.loadContext(ctx, rec.events[0])
	if err != nil {
		t.Fatalf("loadContext: %v", err)
	}
	payload := d.payload(rec.events[0], ec)
	if payload.Issue == nil || payload.Issue.Number != issue.Number || payload.Issue.Title != "Fix flaky build" {
		t.Fatalf("payload.Issue = %+v", payload.Issue)
	}
	if payload.Issue.URL != "https://gitslice.io/slices/acme/app/issues/1" {
		t.Fatalf("payload.Issue.URL = %q", payload.Issue.URL)
	}
	if payload.Comment == nil || payload.Comment.ID != comment.Id || payload.Comment.Body != "Looking into this" {
		t.Fatalf("payload.Comment = %+v", payload.Comment)
	}
	if payload.Slice == nil || payload.Slice.FullName != "acme/app" {
		t.Fatalf("payload.Slice = %+v", payload.Slice)
	}

	// 4. Close and reopen issue
	rec.events = nil
	closed := "closed"
	if _, err := wrapped.UpdateIssue(ctx, storage.UpdateIssueInput{
		ID:             issue.Id,
		Status:         &closed,
		ActorSubjectID: "user_alice",
	}); err != nil {
		t.Fatalf("UpdateIssue(closed): %v", err)
	}
	if len(rec.events) != 1 || rec.events[0].Kind != storage.EventIssueClosed {
		t.Fatalf("close events = %+v, want [issue.closed]", rec.events)
	}
	rec.events = nil
	open := "open"
	if _, err := wrapped.UpdateIssue(ctx, storage.UpdateIssueInput{
		ID:             issue.Id,
		Status:         &open,
		ActorSubjectID: "user_alice",
	}); err != nil {
		t.Fatalf("UpdateIssue(open): %v", err)
	}
	if len(rec.events) != 1 || rec.events[0].Kind != storage.EventIssueReopened {
		t.Fatalf("reopen events = %+v, want [issue.reopened]", rec.events)
	}
}

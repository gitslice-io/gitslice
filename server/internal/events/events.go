// Package events records Gitslice events and fans them out to automation.
//
// Events come from thin wrappers around the stores (this file), so every path
// that creates a changeset, a patchset, a tag or a check result emits one,
// including Git pushes. A published commit's event is written by the store in
// the publishing transaction. Dispatcher fans the recorded events out to
// triggers and Git mirrors.
package events

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
)

var eventMentionRe = regexp.MustCompile(`(^|[^a-zA-Z0-9_./-])@([a-zA-Z0-9][a-zA-Z0-9_-]{0,63})\b`)

func extractMentionHandles(text string) []string {
	matches := eventMentionRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	var out []string
	for _, m := range matches {
		if len(m) < 6 {
			continue
		}
		if m[5] < len(text) && text[m[5]] == '/' {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(text[m[4]:m[5]]))
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}

// Emitter records an event for delivery. Flush delivers events that were
// recorded elsewhere, such as in a store's transaction.
type Emitter interface {
	Emit(ctx context.Context, event storage.Event)
	Flush(ctx context.Context)
}

func actor(ctx context.Context, fallback string) string {
	if fallback != "" {
		return fallback
	}
	subject, _ := authctx.SubjectID(ctx)
	return subject
}

func data(fields map[string]string) string {
	raw, err := json.Marshal(fields)
	if err != nil {
		return ""
	}
	return string(raw)
}

// WrapChangesets emits changeset events around a changeset store while
// preserving optional storage.DerivedIndexStore, storage.PerRefOutboxStore,
// and storage.DiffChangesetLoader interfaces implemented by inner.
func WrapChangesets(inner storage.ChangesetStore, emitter Emitter) storage.ChangesetStore {
	wrapped := &changesetStore{ChangesetStore: inner, emitter: emitter}
	indexes, hasIndexes := inner.(storage.DerivedIndexStore)
	perRef, hasPerRef := inner.(storage.PerRefOutboxStore)
	diffLoader, hasDiff := inner.(storage.DiffChangesetLoader)
	switch {
	case hasIndexes && hasPerRef && hasDiff:
		return &changesetStoreWithPerRefIndexesAndDiff{
			changesetStoreWithPerRefIndexes: &changesetStoreWithPerRefIndexes{
				changesetStoreWithIndexes: &changesetStoreWithIndexes{changesetStore: wrapped, DerivedIndexStore: indexes},
				PerRefOutboxStore:         perRef,
			},
			DiffChangesetLoader: diffLoader,
		}
	case hasIndexes && hasPerRef:
		return &changesetStoreWithPerRefIndexes{
			changesetStoreWithIndexes: &changesetStoreWithIndexes{changesetStore: wrapped, DerivedIndexStore: indexes},
			PerRefOutboxStore:         perRef,
		}
	case hasIndexes && hasDiff:
		return &changesetStoreWithIndexesAndDiff{
			changesetStoreWithIndexes: &changesetStoreWithIndexes{changesetStore: wrapped, DerivedIndexStore: indexes},
			DiffChangesetLoader:       diffLoader,
		}
	case hasIndexes:
		return &changesetStoreWithIndexes{changesetStore: wrapped, DerivedIndexStore: indexes}
	case hasDiff:
		return &changesetStoreWithDiff{changesetStore: wrapped, DiffChangesetLoader: diffLoader}
	default:
		return wrapped
	}
}

type changesetStore struct {
	storage.ChangesetStore
	emitter Emitter
}

type changesetStoreWithIndexes struct {
	*changesetStore
	storage.DerivedIndexStore
}

type changesetStoreWithPerRefIndexes struct {
	*changesetStoreWithIndexes
	storage.PerRefOutboxStore
}

type changesetStoreWithDiff struct {
	*changesetStore
	storage.DiffChangesetLoader
}

type changesetStoreWithIndexesAndDiff struct {
	*changesetStoreWithIndexes
	storage.DiffChangesetLoader
}

type changesetStoreWithPerRefIndexesAndDiff struct {
	*changesetStoreWithPerRefIndexes
	storage.DiffChangesetLoader
}

func (s *changesetStore) Create(ctx context.Context, subjectID string, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	cs, err := s.ChangesetStore.Create(ctx, subjectID, req)
	if err == nil && cs != nil {
		s.emitter.Emit(ctx, storage.Event{Kind: storage.EventChangesetCreated, ChangesetID: cs.Id, ActorSubjectID: actor(ctx, subjectID)})
	}
	return cs, err
}

type deferredEmitKey struct{}

type deferredEmitState struct {
	emitter Emitter
	events  []storage.Event
}

// WithDeferredEmit returns a child context that buffers events emitted by
// wrapped stores until the returned flush function is called. This lets
// UpdateChangeset record bundled/carried-over checks before automations react
// to changeset.updated.
func WithDeferredEmit(ctx context.Context) (context.Context, func(context.Context)) {
	st := &deferredEmitState{}
	return context.WithValue(ctx, deferredEmitKey{}, st), func(flushCtx context.Context) {
		if st.emitter == nil || len(st.events) == 0 {
			return
		}
		for _, ev := range st.events {
			st.emitter.Emit(flushCtx, ev)
		}
		st.events = nil
	}
}

func emitOrDefer(ctx context.Context, emitter Emitter, ev storage.Event) {
	if st, ok := ctx.Value(deferredEmitKey{}).(*deferredEmitState); ok && st != nil {
		st.emitter = emitter
		st.events = append(st.events, ev)
		return
	}
	emitter.Emit(ctx, ev)
}

func (s *changesetStore) AddPatchset(ctx context.Context, changesetID, expectedCurrentPatchsetID string, patchset *corev1.Patchset) (*corev1.Patchset, error) {
	added, err := s.ChangesetStore.AddPatchset(ctx, changesetID, expectedCurrentPatchsetID, patchset)
	if err == nil && added != nil {
		emitOrDefer(ctx, s.emitter, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: changesetID, PatchsetID: added.Id, ActorSubjectID: actor(ctx, "")})
	}
	return added, err
}

func (s *changesetStore) Approve(ctx context.Context, changesetID, subjectID string) (*corev1.ApproveChangesetResponse, error) {
	res, err := s.ChangesetStore.Approve(ctx, changesetID, subjectID)
	if err == nil {
		s.emitter.Emit(ctx, storage.Event{Kind: storage.EventChangesetApproved, ChangesetID: changesetID, ActorSubjectID: actor(ctx, subjectID)})
	}
	return res, err
}

func workflowRunIDFromCtx(ctx context.Context) string {
	if p, ok := authctx.PrincipalFrom(ctx); ok {
		const prefix = "workflow:"
		if strings.HasPrefix(p.Purpose, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(p.Purpose, prefix))
		}
	}
	return ""
}

func (s *changesetStore) CreateReviewThread(ctx context.Context, in storage.CreateReviewThreadInput) (*corev1.ReviewThread, error) {
	th, err := s.ChangesetStore.CreateReviewThread(ctx, in)
	if err == nil && th != nil {
		commentID := ""
		if len(th.GetComments()) > 0 {
			commentID = th.GetComments()[0].GetId()
		}
		payload, _ := json.Marshal(map[string]any{
			"thread_id":           th.GetId(),
			"comment_id":          commentID,
			"path":                th.GetPath(),
			"severity":            th.GetSeverity(),
			"mentioned_usernames": extractMentionHandles(in.Body),
			"workflow_run_id":     workflowRunIDFromCtx(ctx),
		})
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventChangesetCommented,
			ChangesetID:    in.ChangesetID,
			PatchsetID:     th.GetPatchsetId(),
			ActorSubjectID: actor(ctx, in.AuthorSubjectID),
			Data:           string(payload),
		})
	}
	return th, err
}

func (s *changesetStore) ReplyReviewThread(ctx context.Context, in storage.ReplyReviewThreadInput) (*corev1.ReviewComment, error) {
	c, err := s.ChangesetStore.ReplyReviewThread(ctx, in)
	if err == nil && c != nil {
		payload, _ := json.Marshal(map[string]any{
			"thread_id":           in.ThreadID,
			"comment_id":          c.GetId(),
			"mentioned_usernames": extractMentionHandles(in.Body),
			"workflow_run_id":     workflowRunIDFromCtx(ctx),
		})
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventChangesetCommented,
			ChangesetID:    in.ChangesetID,
			ActorSubjectID: actor(ctx, in.AuthorSubjectID),
			Data:           string(payload),
		})
	}
	return c, err
}

func (s *changesetStore) SubmitChangesetReview(ctx context.Context, in storage.SubmitReviewInput) (*corev1.ChangesetReview, error) {
	rev, err := s.ChangesetStore.SubmitChangesetReview(ctx, in)
	if err == nil && rev != nil {
		verdict := strings.ToLower(strings.TrimSpace(in.Verdict))
		if verdict == "approved" {
			s.emitter.Emit(ctx, storage.Event{
				Kind:           storage.EventChangesetApproved,
				ChangesetID:    in.ChangesetID,
				PatchsetID:     rev.GetPatchsetId(),
				ActorSubjectID: actor(ctx, in.SubjectID),
			})
		}
		payload, _ := json.Marshal(map[string]any{
			"review_id":           rev.GetId(),
			"verdict":             verdict,
			"model":               rev.GetAttribution().GetModel(),
			"model_family":        rev.GetAttribution().GetModelFamily(),
			"mentioned_usernames": extractMentionHandles(in.Body),
			"workflow_run_id":     workflowRunIDFromCtx(ctx),
		})
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventChangesetReviewed,
			ChangesetID:    in.ChangesetID,
			PatchsetID:     rev.GetPatchsetId(),
			ActorSubjectID: actor(ctx, in.SubjectID),
			Data:           string(payload),
		})
	}
	return rev, err
}

func (s *changesetStore) MarkSubmittedFromExternal(ctx context.Context, changesetID, commitID string) (bool, error) {
	transitioned, err := s.ChangesetStore.MarkSubmittedFromExternal(ctx, changesetID, commitID)
	if err == nil && transitioned {
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventChangesetSubmitted,
			ChangesetID:    changesetID,
			CommitID:       commitID,
			ActorSubjectID: actor(ctx, ""),
		})
	}
	return transitioned, err
}

// PublishPending lands submitted changesets. The store records their
// changeset.submitted events in the publishing transaction; fan them out.
func (s *changesetStore) PublishPending(ctx context.Context, limit int) (int, error) {
	published, err := s.ChangesetStore.PublishPending(ctx, limit)
	if published > 0 {
		s.emitter.Flush(ctx)
	}
	return published, err
}

// PublishPendingForRef lands submitted changesets for targetRef and flushes events.
func (s *changesetStore) PublishPendingForRef(ctx context.Context, targetRef string, limit int) (int, error) {
	published, err := s.ChangesetStore.PublishPendingForRef(ctx, targetRef, limit)
	if published > 0 {
		s.emitter.Flush(ctx)
	}
	return published, err
}

func (s *changesetStore) Abandon(ctx context.Context, changesetID string) error {
	err := s.ChangesetStore.Abandon(ctx, changesetID)
	if err == nil {
		s.emitter.Emit(ctx, storage.Event{Kind: storage.EventChangesetAbandoned, ChangesetID: changesetID, ActorSubjectID: actor(ctx, "")})
	}
	return err
}

// WrapWorkflows emits changeset.updated when a patchset CI allowance is granted.
func WrapWorkflows(inner storage.WorkflowV2Store, emitter Emitter) storage.WorkflowV2Store {
	if inner == nil {
		return nil
	}
	return &workflowStore{WorkflowV2Store: inner, emitter: emitter}
}

type workflowStore struct {
	storage.WorkflowV2Store
	emitter Emitter
}

func (s *workflowStore) ApprovePatchsetCI(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetCIAllowance, bool, error) {
	allowance, created, err := s.WorkflowV2Store.ApprovePatchsetCI(ctx, changesetID, patchsetID, allowedBySubjectID)
	if err == nil && created {
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventChangesetUpdated,
			ChangesetID:    changesetID,
			PatchsetID:     patchsetID,
			ActorSubjectID: actor(ctx, allowedBySubjectID),
		})
	}
	return allowance, created, err
}

func (s *workflowStore) AllowPatchsetSecrets(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetSecretAllowance, bool, error) {
	allowance, created, err := s.WorkflowV2Store.AllowPatchsetSecrets(ctx, changesetID, patchsetID, allowedBySubjectID)
	if err == nil && created {
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventChangesetUpdated,
			ChangesetID:    changesetID,
			PatchsetID:     patchsetID,
			ActorSubjectID: actor(ctx, allowedBySubjectID),
		})
	}
	return allowance, created, err
}

// WrapSlices emits tag.created around a slice store.
func WrapSlices(inner storage.SliceStore, emitter Emitter) storage.SliceStore {
	return &sliceStore{SliceStore: inner, emitter: emitter}
}

type sliceStore struct {
	storage.SliceStore
	emitter Emitter
}

func (s *sliceStore) CreateTag(ctx context.Context, tag storage.SliceTag) (*storage.SliceTag, bool, error) {
	created, isNew, err := s.SliceStore.CreateTag(ctx, tag)
	// Creating an existing tag again (same commit) is not a new event.
	if err == nil && isNew && created != nil {
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventTagCreated,
			SliceID:        created.SliceID,
			TagName:        created.Name,
			CommitID:       created.CommitID,
			ActorSubjectID: actor(ctx, created.CreatedBy),
			Data:           data(map[string]string{"message": created.Message}),
		})
	}
	return created, isNew, err
}

// WrapIssues emits issue.* events around an issue store.
func WrapIssues(inner storage.IssueStore, emitter Emitter) storage.IssueStore {
	if inner == nil {
		return nil
	}
	return &issueStore{IssueStore: inner, emitter: emitter}
}

type issueStore struct {
	storage.IssueStore
	emitter Emitter
}

func jsonString(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

func addedStrings(before, after []string) []string {
	if len(after) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(before))
	for _, b := range before {
		seen[b] = true
	}
	var added []string
	for _, a := range after {
		if a != "" && !seen[a] {
			added = append(added, a)
			seen[a] = true
		}
	}
	return added
}

func (s *issueStore) CreateIssue(ctx context.Context, in storage.CreateIssueInput) (*corev1.Issue, error) {
	issue, err := s.IssueStore.CreateIssue(ctx, in)
	if err == nil && issue != nil {
		act := actor(ctx, in.AuthorSubjectID)
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventIssueCreated,
			SliceID:        in.SliceID,
			IssueID:        issue.Id,
			ActorSubjectID: act,
		})
		if len(issue.Labels) > 0 {
			s.emitter.Emit(ctx, storage.Event{
				Kind:           storage.EventIssueLabeled,
				SliceID:        in.SliceID,
				IssueID:        issue.Id,
				ActorSubjectID: act,
				Data: jsonString(map[string]any{
					"label":        issue.Labels[0],
					"added_labels": issue.Labels,
				}),
			})
		}
		if len(issue.Assignees) > 0 {
			s.emitter.Emit(ctx, storage.Event{
				Kind:           storage.EventIssueAssigned,
				SliceID:        in.SliceID,
				IssueID:        issue.Id,
				ActorSubjectID: act,
				Data: jsonString(map[string]any{
					"added_assignees": issue.Assignees,
				}),
			})
		}
	}
	return issue, err
}

func (s *issueStore) UpdateIssue(ctx context.Context, in storage.UpdateIssueInput) (*corev1.Issue, error) {
	prev, _ := s.IssueStore.GetIssue(ctx, in.ID)
	updated, err := s.IssueStore.UpdateIssue(ctx, in)
	if err != nil || updated == nil {
		return updated, err
	}
	act := actor(ctx, in.ActorSubjectID)
	emittedSpecialized := false

	if in.UpdateLabels {
		var prevLabels []string
		if prev != nil {
			prevLabels = prev.Labels
		}
		if added := addedStrings(prevLabels, updated.Labels); len(added) > 0 {
			emittedSpecialized = true
			s.emitter.Emit(ctx, storage.Event{
				Kind:           storage.EventIssueLabeled,
				IssueID:        updated.Id,
				ActorSubjectID: act,
				Data: jsonString(map[string]any{
					"label":        added[0],
					"added_labels": added,
				}),
			})
		}
	}
	if in.UpdateAssignees {
		var prevAssignees []string
		if prev != nil {
			prevAssignees = prev.Assignees
		}
		if added := addedStrings(prevAssignees, updated.Assignees); len(added) > 0 {
			emittedSpecialized = true
			s.emitter.Emit(ctx, storage.Event{
				Kind:           storage.EventIssueAssigned,
				IssueID:        updated.Id,
				ActorSubjectID: act,
				Data: jsonString(map[string]any{
					"added_assignees": added,
				}),
			})
		}
	}
	prevStatus := ""
	if prev != nil {
		prevStatus = prev.Status
	}
	if in.Status != nil && updated.Status != prevStatus {
		switch updated.Status {
		case "closed":
			emittedSpecialized = true
			s.emitter.Emit(ctx, storage.Event{
				Kind:           storage.EventIssueClosed,
				IssueID:        updated.Id,
				ChangesetID:    in.ClosedByChangeset,
				ActorSubjectID: act,
			})
		case "open":
			if prevStatus == "closed" {
				emittedSpecialized = true
				s.emitter.Emit(ctx, storage.Event{
					Kind:           storage.EventIssueReopened,
					IssueID:        updated.Id,
					ActorSubjectID: act,
				})
			}
		}
	}
	titleOrBodyChanged := prev == nil || (in.Title != nil && prev.Title != updated.Title) || (in.Body != nil && prev.Body != updated.Body)
	if titleOrBodyChanged || !emittedSpecialized {
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventIssueUpdated,
			IssueID:        updated.Id,
			ActorSubjectID: act,
		})
	}
	return updated, nil
}

func (s *issueStore) CreateIssueComment(ctx context.Context, issueID, authorSubjectID, body string) (*corev1.IssueComment, error) {
	comment, err := s.IssueStore.CreateIssueComment(ctx, issueID, authorSubjectID, body)
	if err == nil && comment != nil {
		s.emitter.Emit(ctx, storage.Event{
			Kind:           storage.EventIssueCommented,
			IssueID:        issueID,
			ActorSubjectID: actor(ctx, authorSubjectID),
			Data: jsonString(map[string]any{
				"comment_id": comment.Id,
			}),
		})
	}
	return comment, err
}

func (s *issueStore) CloseFixedIssuesForChangeset(ctx context.Context, changesetID, actorSubjectID string) ([]*corev1.Issue, error) {
	closed, err := s.IssueStore.CloseFixedIssuesForChangeset(ctx, changesetID, actorSubjectID)
	if err == nil {
		act := actor(ctx, actorSubjectID)
		for _, issue := range closed {
			if issue == nil {
				continue
			}
			s.emitter.Emit(ctx, storage.Event{
				Kind:           storage.EventIssueClosed,
				IssueID:        issue.Id,
				ChangesetID:    changesetID,
				ActorSubjectID: act,
			})
		}
	}
	return closed, err
}

// discard is an Emitter that drops events.
type discard struct{}

func (discard) Emit(context.Context, storage.Event) {}
func (discard) Flush(context.Context)               {}

// Discard drops every event.
var Discard Emitter = discard{}

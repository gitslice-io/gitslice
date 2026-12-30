package events

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// eventContext is what an event refers to, read once per fan-out.
type eventContext struct {
	slice        *corev1.Slice
	changeset    *corev1.Changeset
	workflowRun  *corev1.WorkflowRun
	issue        *corev1.Issue
	issueComment *corev1.IssueComment
	names        map[string]string
}

func (ec *eventContext) entities() storage.EventEntities {
	if ec == nil {
		return storage.EventEntities{}
	}
	return storage.EventEntities{
		Slice:        ec.slice,
		Changeset:    ec.changeset,
		WorkflowRun:  ec.workflowRun,
		Issue:        ec.issue,
		IssueComment: ec.issueComment,
	}
}

func (d *Dispatcher) loadContext(ctx context.Context, event storage.Event) (*eventContext, error) {
	ec := &eventContext{}
	if event.ChangesetID != "" && d.stores.Changesets != nil {
		cs, err := d.stores.Changesets.Get(ctx, event.ChangesetID)
		if err != nil {
			return nil, fmt.Errorf("changeset %s: %w", event.ChangesetID, err)
		}
		ec.changeset = cs
	}
	if event.IssueID != "" && d.stores.Issues != nil {
		issue, err := d.stores.Issues.GetIssue(ctx, event.IssueID)
		if err != nil {
			return nil, fmt.Errorf("issue %s: %w", event.IssueID, err)
		}
		ec.issue = issue
		if event.Kind == storage.EventIssueCommented && event.Data != "" {
			var meta struct {
				CommentID string `json:"comment_id"`
			}
			if json.Unmarshal([]byte(event.Data), &meta) == nil && meta.CommentID != "" {
				if comments, cerr := d.stores.Issues.ListIssueComments(ctx, event.IssueID); cerr == nil {
					for _, c := range comments {
						if c != nil && c.Id == meta.CommentID {
							ec.issueComment = c
							break
						}
					}
				}
			}
		}
	}
	switch {
	case event.SliceID != "" && d.stores.Slices != nil:
		slice, err := d.stores.Slices.Get(ctx, event.SliceID)
		if err != nil {
			return nil, fmt.Errorf("slice %s: %w", event.SliceID, err)
		}
		ec.slice = slice
	case ec.changeset != nil && ec.changeset.AuthoringSlice != nil && d.stores.Slices != nil:
		slice, err := d.stores.Slices.Resolve(ctx, ec.changeset.AuthoringSlice)
		if err != nil {
			return nil, fmt.Errorf("slice of changeset %s: %w", event.ChangesetID, err)
		}
		ec.slice = slice
	case ec.issue != nil && ec.issue.Slice != nil && d.stores.Slices != nil:
		slice, err := d.stores.Slices.Resolve(ctx, ec.issue.Slice)
		if err != nil {
			return nil, fmt.Errorf("slice of issue %s: %w", event.IssueID, err)
		}
		ec.slice = slice
	}
	if event.RunID != "" && d.stores.Workflows != nil {
		if run, err := d.stores.Workflows.GetRun(ctx, event.RunID); err == nil {
			ec.workflowRun = &corev1.WorkflowRun{
				Id:           run.ID,
				Account:      run.AccountID,
				WorkflowId:   run.WorkflowID,
				InvocationId: run.InvocationID,
				Phase:        run.Phase,
				Conclusion:   run.Conclusion,
				Reason:       run.Reason,
				ChangesetId:  run.ChangesetID,
				PatchsetId:   run.PatchsetID,
			}
		}
	}
	var subjects []string
	if event.ActorSubjectID != "" {
		subjects = append(subjects, event.ActorSubjectID)
	}
	if ec.changeset != nil && ec.changeset.Author != "" {
		subjects = append(subjects, ec.changeset.Author)
	}
	if ec.issue != nil && ec.issue.AuthorSubjectId != "" {
		subjects = append(subjects, ec.issue.AuthorSubjectId)
	}
	if ec.issueComment != nil && ec.issueComment.AuthorSubjectId != "" {
		subjects = append(subjects, ec.issueComment.AuthorSubjectId)
	}
	if len(subjects) > 0 && d.stores.Auth != nil {
		ec.names, _ = d.stores.Auth.UsernamesForSubjects(ctx, subjects)
	}
	return ec, nil
}

// Payload is the JSON body delivered to a trigger.
type Payload struct {
	ID          string               `json:"id"`
	Event       string               `json:"event"`
	CreatedAt   string               `json:"created_at"`
	Slice       *PayloadSlice        `json:"slice,omitempty"`
	Sender      *PayloadUser         `json:"sender,omitempty"`
	Tag         *PayloadTag          `json:"tag,omitempty"`
	Changeset   *PayloadChangeset    `json:"changeset,omitempty"`
	Commit      *PayloadCommit       `json:"commit,omitempty"`
	WorkflowRun *PayloadWorkflowRun  `json:"workflow_run,omitempty"`
	Check       *PayloadCheck        `json:"check,omitempty"`
	Mirror      *PayloadMirror       `json:"mirror,omitempty"`
	Issue       *PayloadIssue        `json:"issue,omitempty"`
	Comment     *PayloadIssueComment `json:"comment,omitempty"`
	Schedule    *PayloadSchedule     `json:"schedule,omitempty"`
	Webhook     *PayloadWebhook      `json:"webhook,omitempty"`
}

type PayloadIssue struct {
	ID             string   `json:"id"`
	Number         int64    `json:"number"`
	Title          string   `json:"title"`
	Body           string   `json:"body,omitempty"`
	Status         string   `json:"status"`
	Author         string   `json:"author,omitempty"`
	Labels         []string `json:"labels,omitempty"`
	AddedLabels    []string `json:"added_labels,omitempty"`
	Assignees      []string `json:"assignees,omitempty"`
	AddedAssignees []string `json:"added_assignees,omitempty"`
	URL            string   `json:"url,omitempty"`
}

type PayloadIssueComment struct {
	ID     string `json:"id"`
	Author string `json:"author,omitempty"`
	Body   string `json:"body"`
}

type PayloadSchedule struct {
	Cron        string `json:"cron"`
	Timezone    string `json:"timezone"`
	ScheduledAt string `json:"scheduled_at"`
}

type PayloadWebhook struct {
	DeliveryID string            `json:"delivery_id,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	JSON       any               `json:"json,omitempty"`
}

type PayloadMirror struct {
	GitSHA    string `json:"git_sha"`
	Ref       string `json:"ref"`
	RemoteURL string `json:"remote_url"`
	Branch    string `json:"branch"`
	Owner     string `json:"owner"`
	Repo      string `json:"repo"`
}

type PayloadSlice struct {
	ID       string `json:"id"`
	Account  string `json:"account"`
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	URL      string `json:"url,omitempty"`
}

type PayloadUser struct {
	Username string `json:"username"`
}

type PayloadTag struct {
	Name     string `json:"name"`
	CommitID string `json:"commit_id"`
	Message  string `json:"message,omitempty"`
}

type PayloadChangeset struct {
	ID             string `json:"id"`
	Handle         string `json:"handle"`
	Number         int64  `json:"number,omitempty"`
	Title          string `json:"title"`
	Status         string `json:"status"`
	Author         string `json:"author,omitempty"`
	TargetRef      string `json:"target_ref"`
	PatchsetID     string `json:"patchset_id,omitempty"`
	PatchsetNumber int64  `json:"patchset_number,omitempty"`
	CommitID       string `json:"commit_id,omitempty"`
	URL            string `json:"url,omitempty"`
}

type PayloadCommit struct {
	ID           string   `json:"id"`
	TargetRef    string   `json:"target_ref,omitempty"`
	ChangedPaths []string `json:"changed_paths,omitempty"`
}

type PayloadWorkflowRun struct {
	ID         string `json:"id,omitempty"`
	WorkflowID string `json:"workflow_id,omitempty"`
	Phase      string `json:"phase,omitempty"`
	Conclusion string `json:"conclusion,omitempty"`
	Reason     string `json:"reason,omitempty"`
	PatchsetID string `json:"patchset_id,omitempty"`
}

type PayloadCheck struct {
	Key        string `json:"key"`
	Status     string `json:"status"`
	Summary    string `json:"summary,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	PatchsetID string `json:"patchset_id,omitempty"`
}

func (d *Dispatcher) payload(event storage.Event, ec *eventContext) Payload {
	created := event.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	p := Payload{ID: event.ID, Event: event.Kind, CreatedAt: created.UTC().Format(time.RFC3339)}
	if ec.slice != nil {
		p.Slice = d.payloadSlice(ec.slice)
	}
	if name := ec.names[event.ActorSubjectID]; name != "" {
		p.Sender = &PayloadUser{Username: name}
	}
	var extra map[string]string
	if event.Data != "" {
		_ = json.Unmarshal([]byte(event.Data), &extra)
	}
	if event.TagName != "" {
		p.Tag = &PayloadTag{Name: event.TagName, CommitID: event.CommitID, Message: extra["message"]}
	}
	if cs := ec.changeset; cs != nil {
		handle := storage.ShortChangesetID(cs.Id)
		pc := &PayloadChangeset{
			ID:             cs.Id,
			Handle:         handle,
			Number:         cs.Number,
			Title:          cs.Title,
			Status:         cs.Status,
			Author:         firstNonEmpty(ec.names[cs.Author], cs.Author),
			TargetRef:      cs.TargetRef,
			PatchsetID:     firstNonEmpty(event.PatchsetID, cs.CurrentPatchsetId),
			PatchsetNumber: cs.CurrentPatchsetNumber,
			CommitID:       cs.CommitId,
		}
		for _, ps := range cs.Patchsets {
			if ps.Id == pc.PatchsetID {
				pc.PatchsetNumber = ps.Number
			}
		}
		if d.opts.WebBaseURL != "" {
			pc.URL = d.opts.WebBaseURL + "/cs/" + handle
		}
		p.Changeset = pc
	}
	if issue := ec.issue; issue != nil {
		var issueExtra struct {
			AddedLabels    []string `json:"added_labels"`
			AddedAssignees []string `json:"added_assignees"`
		}
		if event.Data != "" {
			_ = json.Unmarshal([]byte(event.Data), &issueExtra)
		}
		pi := &PayloadIssue{
			ID:             issue.Id,
			Number:         issue.Number,
			Title:          issue.Title,
			Body:           issue.Body,
			Status:         issue.Status,
			Author:         firstNonEmpty(issue.AuthorUsername, ec.names[issue.AuthorSubjectId], issue.AuthorSubjectId),
			Labels:         nonNilStrings(issue.Labels),
			AddedLabels:    issueExtra.AddedLabels,
			Assignees:      nonNilStrings(issue.Assignees),
			AddedAssignees: issueExtra.AddedAssignees,
		}
		if d.opts.WebBaseURL != "" && ec.slice != nil && ec.slice.Ref != nil {
			pi.URL = fmt.Sprintf("%s/slices/%s/%s/issues/%d",
				d.opts.WebBaseURL, url.PathEscape(ec.slice.Ref.Account), url.PathEscape(ec.slice.Ref.Slice), issue.Number)
		}
		p.Issue = pi
	}
	if c := ec.issueComment; c != nil {
		p.Comment = &PayloadIssueComment{
			ID:     c.Id,
			Author: firstNonEmpty(c.AuthorUsername, ec.names[c.AuthorSubjectId], c.AuthorSubjectId),
			Body:   c.Body,
		}
	}
	if event.Kind == storage.EventSchedule && event.Data != "" {
		var sc PayloadSchedule
		if err := json.Unmarshal([]byte(event.Data), &sc); err == nil && sc.Cron != "" {
			p.Schedule = &sc
		}
	}
	if event.Kind == storage.EventInboundWebhook && event.Data != "" {
		var wh PayloadWebhook
		if err := json.Unmarshal([]byte(event.Data), &wh); err == nil {
			p.Webhook = &wh
		}
	}
	if event.Kind == storage.EventChangesetSubmitted || event.Kind == storage.EventPush {
		p.Commit = &PayloadCommit{ID: event.CommitID, TargetRef: event.TargetRef, ChangedPaths: nonNilStrings(event.ChangedPaths)}
	}
	if event.Kind == storage.EventWorkflowCompleted {
		if run := ec.workflowRun; run != nil {
			p.WorkflowRun = &PayloadWorkflowRun{
				ID:         run.GetId(),
				WorkflowID: run.GetWorkflowId(),
				Phase:      run.GetPhase(),
				Conclusion: run.GetConclusion(),
				Reason:     run.GetReason(),
				PatchsetID: run.GetPatchsetId(),
			}
		} else {
			p.WorkflowRun = &PayloadWorkflowRun{
				ID:         event.RunID,
				WorkflowID: extra["workflow_id"],
				Conclusion: extra["conclusion"],
				PatchsetID: event.PatchsetID,
			}
		}
	}
	if event.Kind == storage.EventCheckCompleted {
		p.Check = &PayloadCheck{
			Key:        firstNonEmpty(event.CheckKey, extra["check_key"], extra["name"]),
			Status:     extra["status"],
			Summary:    extra["summary"],
			RunID:      event.RunID,
			PatchsetID: event.PatchsetID,
		}
	}
	if event.Kind == storage.EventChangesetMirrored && event.Data != "" {
		var m PayloadMirror
		if err := json.Unmarshal([]byte(event.Data), &m); err == nil && (m.GitSHA != "" || m.Ref != "" || m.RemoteURL != "") {
			p.Mirror = &m
		}
	}
	return p
}

func (d *Dispatcher) payloadSlice(slice *corev1.Slice) *PayloadSlice {
	ps := &PayloadSlice{ID: slice.Id}
	if slice.Ref != nil {
		ps.Account = slice.Ref.Account
		ps.Name = slice.Ref.Slice
		ps.FullName = slice.Ref.Account + "/" + slice.Ref.Slice
		if d.opts.WebBaseURL != "" {
			ps.URL = d.opts.WebBaseURL + "/slices/" + url.PathEscape(slice.Ref.Account) + "/" + url.PathEscape(slice.Ref.Slice)
		}
	}
	return ps
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

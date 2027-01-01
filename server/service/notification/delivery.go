package notification

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
)

const maxCIApprovalNeedRecipients = 25

// ToProto converts a persisted storage.Notification to its protobuf wire representation.
func ToProto(ctx context.Context, dir svckit.SubjectDirectory, n storage.Notification) *corev1.Notification {
	actorUsername := ""
	if n.ActorSubjectID != "" {
		actorUsername = dir.BestEffortUsername(ctx, n.ActorSubjectID)
	}
	p := &corev1.Notification{
		Id:             n.ID,
		Kind:           n.Kind,
		ActorSubjectId: n.ActorSubjectID,
		ActorUsername:  actorUsername,
		Title:          n.Title,
		Body:           n.Body,
		Href:           n.Href,
		ChangesetId:    n.ChangesetID,
		PatchsetId:     n.PatchsetID,
		Account:        n.Account,
		SliceId:        n.SliceID,
		Read:           n.ReadAt != nil,
		CreatedAt:      n.CreatedAt.UTC().Format(time.RFC3339),
	}
	if n.ReadAt != nil {
		p.ReadAt = n.ReadAt.UTC().Format(time.RFC3339)
	}
	return p
}

// ExpandRecipients returns deduplicated subject IDs for primaries plus any
// human controller owning a claimed agent in primaries, excluding non-empty
// actorSubjectID when self-notifications should be suppressed.
func ExpandRecipients(ctx context.Context, auth svckit.RoleAndSubjectStore, primaries []string, actorSubjectID string) []string {
	actorSubjectID = strings.TrimSpace(actorSubjectID)
	seen := map[string]struct{}{}
	out := make([]string, 0, len(primaries)*2)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == actorSubjectID {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	var clean []string
	for _, id := range primaries {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		clean = append(clean, id)
		add(id)
	}
	if auth != nil && len(clean) > 0 {
		if subjects, err := auth.SubjectsByIDs(ctx, clean); err == nil {
			for _, id := range clean {
				if subj, ok := subjects[id]; ok && strings.TrimSpace(subj.ControllerSubjectID) != "" {
					add(subj.ControllerSubjectID)
				}
			}
		}
	}
	return out
}

// ChangesetShortLabel formats a human-friendly short reference for a changeset.
func ChangesetShortLabel(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	if cs.GetNumber() > 0 {
		return fmt.Sprintf("#%d", cs.GetNumber())
	}
	return model.ShortChangesetID(cs.GetId())
}

// ChangesetHref returns the canonical web path for a changeset notification link.
func ChangesetHref(cs *corev1.Changeset) string {
	if cs == nil || strings.TrimSpace(cs.GetId()) == "" {
		return ""
	}
	return "/cs/" + model.ShortChangesetID(cs.GetId())
}

// ChangesetCommentHref returns a deep link to a changeset review thread or the
// discussion tab. Inline comments link to `?file=<path>&thread=<threadID>`;
// general comments link to `?tab=discussion` (plus `&thread=<threadID>` when
// attached to a review thread).
func ChangesetCommentHref(cs *corev1.Changeset, commentPath, threadID string) string {
	base := ChangesetHref(cs)
	if base == "" {
		return ""
	}
	q := url.Values{}
	if path := strings.TrimSpace(commentPath); path != "" {
		q.Set("file", path)
	} else {
		q.Set("tab", "discussion")
	}
	if tid := strings.TrimSpace(threadID); tid != "" {
		q.Set("thread", tid)
	}
	return base + "?" + q.Encode()
}

// ActorDisplayName resolves the actor's username with a fallback to the subject's
// display name and finally the trimmed subject ID.
func ActorDisplayName(ctx context.Context, auth svckit.RoleAndSubjectStore, subjectID string) string {
	id := strings.TrimSpace(subjectID)
	if id == "" {
		return ""
	}
	if name := svckit.NewSubjectDirectory(auth).BestEffortUsername(ctx, id); name != "" {
		return name
	}
	if auth != nil {
		if subjects, err := auth.SubjectsByIDs(ctx, []string{id}); err == nil {
			if dn := strings.TrimSpace(subjects[id].DisplayName); dn != "" {
				return dn
			}
		}
	}
	return id
}

// Deliver persists a notification template for each recipient, logging best-effort warnings on failure.
func Deliver(ctx context.Context, store storage.NotificationStore, recipients []string, tmpl storage.Notification) {
	if store == nil || len(recipients) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, recipient := range recipients {
		n := tmpl
		n.RecipientSubjectID = recipient
		if _, _, err := store.CreateNotification(dctx, n); err != nil {
			slog.WarnContext(dctx, "failed to create notification", "recipient", recipient, "kind", n.Kind, "error", err)
		}
	}
}

// NotifyChangesetApproved notifies the changeset author (and controller) when approved.
func NotifyChangesetApproved(ctx context.Context, auth svckit.RoleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, approverSubjectID string) {
	if store == nil || cs == nil {
		return
	}
	recipients := ExpandRecipients(ctx, auth, []string{cs.GetAuthor()}, approverSubjectID)
	if len(recipients) == 0 {
		return
	}
	approver := ActorDisplayName(ctx, auth, approverSubjectID)
	label := ChangesetShortLabel(cs)
	title := fmt.Sprintf("%s approved %s", approver, label)
	body := strings.TrimSpace(cs.GetTitle())
	Deliver(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetApproved,
		ActorSubjectID: approverSubjectID,
		Title:          title,
		Body:           body,
		Href:           ChangesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("approved:%s:%s:%s", cs.GetId(), cs.GetCurrentPatchsetId(), approverSubjectID),
	})
}

// NotifyChangesetChangesRequested notifies the changeset author (and controller) when changes are requested.
func NotifyChangesetChangesRequested(ctx context.Context, auth svckit.RoleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, reviewerSubjectID, reviewBody string) {
	if store == nil || cs == nil {
		return
	}
	recipients := ExpandRecipients(ctx, auth, []string{cs.GetAuthor()}, reviewerSubjectID)
	if len(recipients) == 0 {
		return
	}
	reviewer := ActorDisplayName(ctx, auth, reviewerSubjectID)
	label := ChangesetShortLabel(cs)
	title := fmt.Sprintf("%s requested changes on %s", reviewer, label)
	body := strings.TrimSpace(reviewBody)
	if body == "" {
		body = strings.TrimSpace(cs.GetTitle())
	}
	if len(body) > 240 {
		body = body[:240] + "…"
	}
	Deliver(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetChangesRequested,
		ActorSubjectID: reviewerSubjectID,
		Title:          title,
		Body:           body,
		Href:           ChangesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("changes_requested:%s:%s:%s", cs.GetId(), cs.GetCurrentPatchsetId(), reviewerSubjectID),
	})
}

// NotifyChangesetCommented notifies the changeset author (and controller) when a review comment is added.
func NotifyChangesetCommented(ctx context.Context, auth svckit.RoleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, commenterSubjectID, commentPath, threadID, commentBody, commentID string) {
	NotifyChangesetCommentedRecipients(ctx, auth, store, cs, commenterSubjectID, nil, commentPath, threadID, commentBody, commentID)
}

// NotifyChangesetCommentedRecipients notifies the changeset author, any extra
// thread participants (creator and prior commenters), and their controllers
// when a review comment or thread reply is added, excluding commenterSubjectID.
func NotifyChangesetCommentedRecipients(ctx context.Context, auth svckit.RoleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, commenterSubjectID string, extraRecipients []string, commentPath, threadID, commentBody, commentID string) {
	if store == nil || cs == nil {
		return
	}
	primaries := make([]string, 0, 1+len(extraRecipients))
	primaries = append(primaries, cs.GetAuthor())
	primaries = append(primaries, extraRecipients...)
	recipients := ExpandRecipients(ctx, auth, primaries, commenterSubjectID)
	if len(recipients) == 0 {
		return
	}
	commenter := ActorDisplayName(ctx, auth, commenterSubjectID)
	label := ChangesetShortLabel(cs)
	title := fmt.Sprintf("%s commented on %s", commenter, label)
	if strings.TrimSpace(commentPath) != "" {
		title = fmt.Sprintf("%s commented on %s (%s)", commenter, label, strings.TrimSpace(commentPath))
	}
	body := strings.TrimSpace(commentBody)
	if len(body) > 240 {
		body = body[:240] + "…"
	}
	Deliver(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetCommented,
		ActorSubjectID: commenterSubjectID,
		Title:          title,
		Body:           body,
		Href:           ChangesetCommentHref(cs, commentPath, threadID),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("comment:%s:%s", cs.GetId(), commentID),
	})
}

// NotifyPatchsetCIApproved notifies the changeset and patchset authors when CI is approved on a patchset.
func NotifyPatchsetCIApproved(ctx context.Context, auth svckit.RoleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, patchset *corev1.Patchset, approverSubjectID string) {
	if store == nil || cs == nil || patchset == nil {
		return
	}
	recipients := ExpandRecipients(ctx, auth, []string{cs.GetAuthor(), patchset.GetAuthor()}, approverSubjectID)
	if len(recipients) == 0 {
		return
	}
	approver := ActorDisplayName(ctx, auth, approverSubjectID)
	label := ChangesetShortLabel(cs)
	title := fmt.Sprintf("%s approved CI on %s", approver, label)
	body := strings.TrimSpace(cs.GetTitle())
	if patchset.GetNumber() > 0 && body != "" {
		body = fmt.Sprintf("Patchset %d — %s", patchset.GetNumber(), body)
	}
	Deliver(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetCIApproved,
		ActorSubjectID: approverSubjectID,
		Title:          title,
		Body:           body,
		Href:           ChangesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     patchset.GetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("ci_approved:%s:%s", cs.GetId(), patchset.GetId()),
	})
}

// NotifyChangesetSubmitted notifies the changeset author, submitter, and their
// controllers when a changeset lands (including self-landed changesets).
func NotifyChangesetSubmitted(ctx context.Context, auth svckit.RoleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, submitterSubjectID string) {
	if store == nil || cs == nil {
		return
	}
	submitterSubjectID = strings.TrimSpace(submitterSubjectID)
	recipients := ExpandRecipients(ctx, auth, []string{cs.GetAuthor(), submitterSubjectID}, "")
	if len(recipients) == 0 {
		return
	}
	submitter := ActorDisplayName(ctx, auth, submitterSubjectID)
	label := ChangesetShortLabel(cs)
	title := fmt.Sprintf("%s landed %s", submitter, label)
	if submitter == "" {
		title = fmt.Sprintf("%s landed", label)
	}
	body := strings.TrimSpace(cs.GetTitle())
	Deliver(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetSubmitted,
		ActorSubjectID: submitterSubjectID,
		Title:          title,
		Body:           body,
		Href:           ChangesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("submitted:%s", cs.GetId()),
	})
}

// NotifyExternalCIApprovalNeeded alerts slice/account reviewers when an
// external contributor uploads a patchset on a public slice whose CI is paused.
func NotifyExternalCIApprovalNeeded(ctx context.Context, auth storage.AuthStore, slices storage.SliceStore, store storage.NotificationStore, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, proposerSubjectID string) {
	if store == nil || auth == nil || cs == nil || slice == nil || patchset == nil {
		return
	}
	allowed, err := authz.New(auth).AllowsPublicSliceAutoCompute(ctx, proposerSubjectID, cs.GetAuthor(), slice)
	if err != nil || allowed {
		return
	}
	var reviewers []string
	if account := strings.TrimSpace(slice.GetRef().GetAccount()); account != "" {
		if members, merr := auth.ListAccountMembers(ctx, account); merr == nil {
			for _, m := range members {
				switch strings.ToLower(strings.TrimSpace(m.Role)) {
				case "owner", "admin", "writer":
					reviewers = append(reviewers, m.SubjectID)
				}
			}
		}
	}
	if slices != nil {
		if sm, merr := slices.ListMembers(ctx, slice.GetId()); merr == nil {
			for _, m := range sm {
				switch strings.ToLower(strings.TrimSpace(m.Role)) {
				case "admin", "writer":
					reviewers = append(reviewers, m.SubjectID)
				}
			}
		}
	}
	recipients := ExpandRecipients(ctx, auth, reviewers, proposerSubjectID)
	if len(recipients) == 0 {
		return
	}
	if len(recipients) > maxCIApprovalNeedRecipients {
		recipients = recipients[:maxCIApprovalNeedRecipients]
	}
	proposer := ActorDisplayName(ctx, auth, proposerSubjectID)
	label := ChangesetShortLabel(cs)
	sliceLabel := fmt.Sprintf("%s/%s", slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	title := fmt.Sprintf("CI approval needed on %s (%s)", label, sliceLabel)
	body := fmt.Sprintf("%s proposed %s", proposer, strings.TrimSpace(cs.GetTitle()))
	Deliver(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetCIApprovalNeeded,
		ActorSubjectID: proposerSubjectID,
		Title:          title,
		Body:           body,
		Href:           ChangesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     patchset.GetId(),
		Account:        slice.GetRef().GetAccount(),
		SliceID:        slice.GetId(),
		DedupeKey:      fmt.Sprintf("ci_needed:%s:%s", cs.GetId(), patchset.GetId()),
	})
}

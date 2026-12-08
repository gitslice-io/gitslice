package service

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
)

// captureActorAttribution builds a server-verified storage.ActorAttribution from
// ctx (and authStore fallback when ctx carries only SubjectID) for subjectID.
func captureActorAttribution(ctx context.Context, auth subjectLookupStore, subjectID string) storage.ActorAttribution {
	return svckit.CaptureActorAttribution(ctx, auth, subjectID)
}

// withCapturedAttribution attaches captureActorAttribution(ctx, auth, subjectID)
// onto ctx so downstream store writes persist accurate audit metadata.
func withCapturedAttribution(ctx context.Context, auth subjectLookupStore, subjectID string) (context.Context, storage.ActorAttribution) {
	return svckit.WithCapturedAttribution(ctx, auth, subjectID)
}

// enrichActorAttributions resolves acting_username, controller_username, and
// daemon_name across one or more proto ActorAttribution messages in batches.
func enrichActorAttributions(ctx context.Context, auth subjectLookupStore, agents storage.AgentStore, attrs ...*corev1.ActorAttribution) error {
	return svckit.EnrichActorAttributions(ctx, auth, agents, attrs...)
}

func collectChangesetAttributions(changesets ...*corev1.Changeset) []*corev1.ActorAttribution {
	var attrs []*corev1.ActorAttribution
	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		if cs.Attribution != nil {
			attrs = append(attrs, cs.Attribution)
		}
		if cs.SubmittedAttribution != nil {
			attrs = append(attrs, cs.SubmittedAttribution)
		}
		for _, ps := range cs.Patchsets {
			if ps != nil && ps.Attribution != nil {
				attrs = append(attrs, ps.Attribution)
			}
		}
		for _, app := range cs.Approvals {
			if app != nil && app.Attribution != nil {
				attrs = append(attrs, app.Attribution)
			}
		}
	}
	return attrs
}

package cli

import (
	"context"
	"fmt"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func changesetRevisionCount(cs *corev1.Changeset) int {
	if cs == nil {
		return 0
	}
	count := len(cs.GetPatchsets())
	for _, ps := range cs.GetPatchsets() {
		if n := int(ps.GetNumber()); n > count {
			count = n
		}
	}
	return count
}

func reflectionHintForChangeset(cs *corev1.Changeset) (bool, string) {
	revisions := changesetRevisionCount(cs)
	if revisions < 2 {
		return false, ""
	}
	return true, fmt.Sprintf(
		"changeset landed after %d patchsets; reflect on what changed during review/CI and offer to propose any reusable guardrail in AGENTS.md or .gitslice/hooks.yaml as a separate draft changeset.",
		revisions,
	)
}

func (r Runner) stackReflectionHint(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, res *corev1.SubmitStackResponse) (bool, string) {
	if res == nil || res.Status == "partial" {
		return false, ""
	}
	client := corev1.NewChangesetServiceClient(conn)
	maxRevisions := 0
	for _, item := range res.Results {
		if item == nil || item.Status != "submitted" || item.ChangesetId == "" {
			continue
		}
		cs, err := client.GetChangeset(authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: item.ChangesetId})
		if err != nil {
			continue
		}
		if n := changesetRevisionCount(cs); n > maxRevisions {
			maxRevisions = n
		}
	}
	if maxRevisions < 2 {
		return false, ""
	}
	return true, fmt.Sprintf(
		"changeset landed after %d patchsets; reflect on what changed during review/CI and offer to propose any reusable guardrail in AGENTS.md or .gitslice/hooks.yaml as a separate draft changeset.",
		maxRevisions,
	)
}

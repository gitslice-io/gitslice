package changeset

import (
	"context"
	"fmt"

	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// ChangesetRevisionCount returns the number of patchset revisions on cs.
func ChangesetRevisionCount(cs *corev1.Changeset) int {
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

// ReflectionHintForChangeset returns a post-submit reflection suggestion when a
// changeset took 2 or more patchsets to land.
func ReflectionHintForChangeset(cs *corev1.Changeset) (bool, string) {
	revisions := ChangesetRevisionCount(cs)
	if revisions < 2 {
		return false, ""
	}
	return true, fmt.Sprintf(
		"changeset landed after %d patchsets; reflect on what changed during review/CI and offer to propose any reusable guardrail in AGENTS.md or .gitslice/hooks.yaml as a separate draft changeset.",
		revisions,
	)
}

// StackReflectionHint checks submitted entries of a SubmitStackResponse and
// returns a reflection suggestion if any landed after 2 or more patchsets.
func StackReflectionHint(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, res *corev1.SubmitStackResponse) (bool, string) {
	if res == nil || res.Status == "partial" {
		return false, ""
	}
	client := corev1.NewChangesetServiceClient(conn)
	maxRevisions := 0
	for _, item := range res.Results {
		if item == nil || item.Status != "submitted" || item.ChangesetId == "" {
			continue
		}
		cs, err := client.GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: item.ChangesetId})
		if err != nil {
			continue
		}
		if n := ChangesetRevisionCount(cs); n > maxRevisions {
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

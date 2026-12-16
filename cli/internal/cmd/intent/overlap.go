package intent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/intents"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const advisoryOverlapTimeout = 2 * time.Second

// OverlapWarningOutput is the structured representation of an advisory peer
// draft overlap warning emitted by gs status, gs sync, gs diff, and gs create.
type OverlapWarningOutput struct {
	Kind         string   `json:"kind"`
	ID           string   `json:"id"`
	Owner        string   `json:"owner,omitempty"`
	Pattern      string   `json:"pattern,omitempty"`
	Message      string   `json:"message,omitempty"`
	ExpiresAt    string   `json:"expires_at,omitempty"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
	Summary      string   `json:"summary"`
}

// ExcludeChangesetIDsFromStack collects deduplicated changeset IDs from
// currentChangesetID and every entry in stack.
func ExcludeChangesetIDsFromStack(currentChangesetID string, stack *corev1.ChangesetStack) []string {
	seen := make(map[string]struct{})
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	add(currentChangesetID)
	if stack != nil {
		for _, entry := range stack.GetEntries() {
			add(entry.GetChangesetId())
			if entry.GetChangeset() != nil {
				add(entry.GetChangeset().GetId())
			}
		}
	}
	return ids
}

func defaultAuthContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

func fetchOpenDraftChangesets(
	ctx context.Context,
	authCtx func(context.Context, workspace.UserConfig) context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	sliceRef *corev1.SliceRef,
) []intents.OpenChangeset {
	if conn == nil || sliceRef == nil || strings.TrimSpace(sliceRef.GetAccount()) == "" || strings.TrimSpace(sliceRef.GetSlice()) == "" {
		return nil
	}
	if authCtx == nil {
		authCtx = defaultAuthContext
	}
	callCtx, cancel := context.WithTimeout(authCtx(ctx, cfg), advisoryOverlapTimeout)
	defer cancel()

	csClient := corev1.NewChangesetServiceClient(conn)
	csResp, err := csClient.ListChangesets(callCtx, &corev1.ListChangesetsRequest{
		AuthoringSlice: sliceRef,
		Statuses:       []string{"draft"},
		Summary:        true,
		Limit:          200,
	})
	if err != nil {
		return nil
	}

	openCS := make([]intents.OpenChangeset, 0, len(csResp.GetChangesets()))
	for _, cs := range csResp.GetChangesets() {
		idLabel := clibase.FirstNonEmpty(displayChangesetID(cs), model.ShortChangesetID(cs.GetId()), cs.GetId())
		openCS = append(openCS, intents.OpenChangeset{
			ID:            cs.GetId(),
			Title:         cs.GetTitle(),
			Author:        clibase.FirstNonEmpty(cs.GetAuthor(), idLabel),
			AffectedPaths: cs.GetAffectedPaths(),
		})
	}
	return openCS
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

// CollectPathOverlapWarnings queries open draft changesets on sliceRef via
// ChangesetService.ListChangesets and returns advisory overlap warnings for
// targetPaths.
func CollectPathOverlapWarnings(
	ctx context.Context,
	authCtx func(context.Context, workspace.UserConfig) context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	sliceRef *corev1.SliceRef,
	targetPaths, excludeChangesetIDs []string,
) []OverlapWarningOutput {
	if len(targetPaths) == 0 || conn == nil || sliceRef == nil {
		return nil
	}
	openCS := fetchOpenDraftChangesets(ctx, authCtx, conn, cfg, sliceRef)
	if len(openCS) == 0 {
		return nil
	}
	rawWarnings := intents.FindPathOverlaps(targetPaths, openCS, intents.OverlapOptions{
		ExcludeChangesetIDs: excludeChangesetIDs,
	})
	return toOverlapWarningOutputs(rawWarnings)
}

func toOverlapWarningOutputs(warnings []intents.OverlapWarning) []OverlapWarningOutput {
	if len(warnings) == 0 {
		return nil
	}
	out := make([]OverlapWarningOutput, 0, len(warnings))
	for _, w := range warnings {
		displayID := w.ID
		if w.Kind == "changeset" {
			displayID = clibase.FirstNonEmpty(model.ShortChangesetID(w.ID), w.ID)
		}
		formatted := w
		formatted.ID = displayID
		out = append(out, OverlapWarningOutput{
			Kind:         w.Kind,
			ID:           w.ID,
			Owner:        w.Owner,
			Message:      w.Message,
			MatchedPaths: w.MatchedPaths,
			Summary:      intents.FormatWarningLine(formatted),
		})
	}
	return out
}

// PrintOverlapWarnings writes non-empty warning summaries to w.
func PrintOverlapWarnings(w io.Writer, warnings []OverlapWarningOutput) {
	for _, item := range warnings {
		if strings.TrimSpace(item.Summary) != "" {
			fmt.Fprintln(w, item.Summary)
		}
	}
}

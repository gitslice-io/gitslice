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

// OverlapWarningOutput is the structured representation of an advisory overlap
// warning emitted by gs intent, gs status, gs sync, and gs create.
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

// BestEffortSubjectID returns cfg.SubjectID or probes AuthService.GetAuthStatus
// when a token and connection are available.
func BestEffortSubjectID(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig) string {
	if s := strings.TrimSpace(cfg.SubjectID); s != "" {
		return s
	}
	if strings.TrimSpace(cfg.Token) == "" || conn == nil {
		return ""
	}
	res, err := corev1.NewAuthServiceClient(conn).GetAuthStatus(ctx, &corev1.GetAuthStatusRequest{})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(res.GetSubjectId())
}

func defaultAuthContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

func fetchAdvisorySliceState(
	ctx context.Context,
	authCtx func(context.Context, workspace.UserConfig) context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	sliceRef *corev1.SliceRef,
) ([]intents.ActiveIntent, []intents.OpenChangeset, string, time.Time) {
	now := time.Now().UTC()
	if conn == nil || sliceRef == nil || strings.TrimSpace(sliceRef.GetAccount()) == "" || strings.TrimSpace(sliceRef.GetSlice()) == "" {
		return nil, nil, "", now
	}
	if authCtx == nil {
		authCtx = defaultAuthContext
	}
	callCtx, cancel := context.WithTimeout(authCtx(ctx, cfg), advisoryOverlapTimeout)
	defer cancel()

	subjectID := BestEffortSubjectID(callCtx, conn, cfg)
	csClient := corev1.NewChangesetServiceClient(conn)

	var active []intents.ActiveIntent
	if intentResp, err := csClient.ListPathIntents(callCtx, &corev1.ListPathIntentsRequest{Slice: sliceRef}); err == nil {
		for _, item := range intentResp.GetIntents() {
			exp, _ := time.Parse(time.RFC3339, item.GetExpiresAt())
			active = append(active, intents.ActiveIntent{
				ID:               item.GetId(),
				SliceID:          item.GetSliceId(),
				Pattern:          item.GetPattern(),
				Message:          item.GetMessage(),
				CreatorSubjectID: item.GetSubjectId(),
				CreatorName:      FormatActorLabel(item.GetUsername(), item.GetControllerUsername(), item.GetSubjectId()),
				ChangesetID:      item.GetChangesetId(),
				ExpiresAt:        exp,
			})
		}
	}

	var openCS []intents.OpenChangeset
	if csResp, err := csClient.ListChangesets(callCtx, &corev1.ListChangesetsRequest{
		AuthoringSlice: sliceRef,
		Statuses:       []string{"draft"},
		Summary:        true,
		Limit:          200,
	}); err == nil {
		for _, cs := range csResp.GetChangesets() {
			idLabel := clibase.FirstNonEmpty(displayChangesetID(cs), model.ShortChangesetID(cs.GetId()), cs.GetId())
			openCS = append(openCS, intents.OpenChangeset{
				ID:            cs.GetId(),
				Title:         cs.GetTitle(),
				Author:        clibase.FirstNonEmpty(cs.GetAuthor(), idLabel),
				AffectedPaths: cs.GetAffectedPaths(),
			})
		}
	}

	return active, openCS, subjectID, now
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

// CollectPathOverlapWarnings queries active intents and draft changesets on
// sliceRef and returns overlap warnings for targetPaths.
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
	active, openCS, subjectID, now := fetchAdvisorySliceState(ctx, authCtx, conn, cfg, sliceRef)
	if len(active) == 0 && len(openCS) == 0 {
		return nil
	}
	rawWarnings := intents.FindPathOverlaps(targetPaths, active, openCS, intents.OverlapOptions{
		ExcludeSubjectID:    subjectID,
		ExcludeChangesetIDs: excludeChangesetIDs,
		Now:                 now,
	})
	return toOverlapWarningOutputs(rawWarnings, now)
}

// CollectPatternOverlapWarnings queries active intents and draft changesets on
// sliceRef and returns overlap warnings for candidatePattern.
func CollectPatternOverlapWarnings(
	ctx context.Context,
	authCtx func(context.Context, workspace.UserConfig) context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	sliceRef *corev1.SliceRef,
	candidatePattern string,
	excludeChangesetIDs []string,
) []OverlapWarningOutput {
	if strings.TrimSpace(candidatePattern) == "" || conn == nil || sliceRef == nil {
		return nil
	}
	active, openCS, subjectID, now := fetchAdvisorySliceState(ctx, authCtx, conn, cfg, sliceRef)
	if len(active) == 0 && len(openCS) == 0 {
		return nil
	}
	rawWarnings, err := intents.FindPatternOverlaps(candidatePattern, active, openCS, intents.OverlapOptions{
		ExcludeSubjectID:    subjectID,
		ExcludeChangesetIDs: excludeChangesetIDs,
		Now:                 now,
	})
	if err != nil {
		return nil
	}
	return toOverlapWarningOutputs(rawWarnings, now)
}

func collectPatternOverlapWarningsFromSession(ctx context.Context, s clibase.Session, sliceRef *corev1.SliceRef, candidatePattern string, excludeChangesetIDs []string) []OverlapWarningOutput {
	if s == nil {
		return nil
	}
	return CollectPatternOverlapWarnings(
		ctx,
		func(c context.Context, _ workspace.UserConfig) context.Context { return s.AuthCtx(c) },
		s.Conn(),
		s.Config(),
		sliceRef,
		candidatePattern,
		excludeChangesetIDs,
	)
}

func toOverlapWarningOutputs(warnings []intents.OverlapWarning, now time.Time) []OverlapWarningOutput {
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
		var expStr string
		if !w.ExpiresAt.IsZero() {
			expStr = w.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, OverlapWarningOutput{
			Kind:         w.Kind,
			ID:           w.ID,
			Owner:        w.Owner,
			Pattern:      w.Pattern,
			Message:      w.Message,
			ExpiresAt:    expStr,
			MatchedPaths: w.MatchedPaths,
			Summary:      intents.FormatWarningLine(formatted, now),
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

// FormatActorLabel formats an intent owner's username, optional controller, or
// fallback subject ID for human-readable output.
func FormatActorLabel(username, controllerUsername, fallbackSubjectID string) string {
	actor := strings.TrimSpace(username)
	if actor == "" {
		actor = strings.TrimSpace(fallbackSubjectID)
	}
	ctrl := strings.TrimSpace(controllerUsername)
	if ctrl != "" && ctrl != actor {
		return fmt.Sprintf("%s (for %s)", actor, ctrl)
	}
	return actor
}

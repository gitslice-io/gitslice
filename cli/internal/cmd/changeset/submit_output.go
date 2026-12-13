package changeset

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	grpcstatus "google.golang.org/grpc/status"
)

// SubmitDependenciesOutput is the JSON output for stacked/dependency submits.
type SubmitDependenciesOutput struct {
	DependencyID string                         `json:"dependency_id"`
	Status       string                         `json:"status"`
	Results      []SubmitDependencyResultOutput `json:"results"`
}

// SubmitDependencyResultOutput is one per-changeset entry inside SubmitDependenciesOutput.
type SubmitDependencyResultOutput struct {
	ChangesetID      string `json:"changeset_id"`
	Status           string `json:"status"`
	CommitID         string `json:"commit_id,omitempty"`
	PendingPublishID string `json:"pending_publish_id,omitempty"`
	BlockedReason    string `json:"blocked_reason,omitempty"`
}

// PostSubmitAutomationOutput describes an automation run triggered on a changeset.
type PostSubmitAutomationOutput struct {
	RunID      string `json:"run_id"`
	Automation string `json:"automation"`
	Event      string `json:"event"`
	Status     string `json:"status"`
}

// FetchChangesetAutomations fetches recent automation runs for changesetID matching eventKinds.
func FetchChangesetAutomations(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string, eventKinds ...string) []PostSubmitAutomationOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	want := make(map[string]bool, len(eventKinds))
	for _, k := range eventKinds {
		want[k] = true
	}
	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), 2*time.Second)
	defer cancel()
	resp, err := corev1.NewAutomationServiceClient(conn).ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
		ChangesetId: changesetID,
		Limit:       20,
	})
	if err != nil {
		return nil
	}
	var out []PostSubmitAutomationOutput
	for _, run := range resp.GetRuns() {
		if run == nil {
			continue
		}
		ev := strings.TrimSpace(run.GetEventKind())
		if len(want) > 0 && !want[ev] {
			continue
		}
		out = append(out, PostSubmitAutomationOutput{
			RunID:      run.GetId(),
			Automation: run.GetAutomationId(),
			Event:      ev,
			Status:     run.GetStatus(),
		})
	}
	return out
}

// FetchPostSubmitAutomations fetches post-submit ("push" / "changeset.submitted")
// automation runs for changesetID, pausing briefly once if async outbox runs
// have not appeared yet.
func FetchPostSubmitAutomations(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string) []PostSubmitAutomationOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	client := corev1.NewAutomationServiceClient(conn)
	filterPost := func(runs []*corev1.AutomationRun) []PostSubmitAutomationOutput {
		var out []PostSubmitAutomationOutput
		for _, run := range runs {
			if run == nil {
				continue
			}
			ev := strings.TrimSpace(run.GetEventKind())
			if ev != "push" && ev != "changeset.submitted" {
				continue
			}
			out = append(out, PostSubmitAutomationOutput{
				RunID:      run.GetId(),
				Automation: run.GetAutomationId(),
				Event:      ev,
				Status:     run.GetStatus(),
			})
		}
		return out
	}

	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), 2*time.Second)
	defer cancel()
	resp, err := client.ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
		ChangesetId: changesetID,
		Limit:       20,
	})
	if err != nil {
		return nil
	}
	post := filterPost(resp.GetRuns())
	// Push automations are enqueued asynchronously via the outbox right after
	// publish. If this repo already ran automations on the changeset (e.g. CI),
	// pause briefly once so freshly queued push deploys show up in the summary.
	if len(post) == 0 && len(resp.GetRuns()) > 0 {
		if SleepWithContext(callCtx, 300*time.Millisecond) == nil {
			if retryResp, rerr := client.ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
				ChangesetId: changesetID,
				Limit:       20,
			}); rerr == nil {
				post = filterPost(retryResp.GetRuns())
			}
		}
	}
	return post
}

// WritePostSubmitAutomationsHint writes post-submit automation run summaries and hints.
func WritePostSubmitAutomationsHint(app clibase.App, handle string, runs []PostSubmitAutomationOutput) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	if len(runs) == 0 {
		fmt.Fprintf(app.Stdout(), "hint: Run gs auto runs --changeset %s to check post-submit automations.\n", handle)
		return
	}
	fmt.Fprintln(app.Stdout(), "triggered automations:")
	for _, run := range runs {
		fmt.Fprintf(app.Stdout(), "  %-24s %s (%s)\n", run.Automation, run.RunID, run.Status)
	}
	if len(runs) == 1 {
		fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s %s --follow (or gs auto runs --changeset %s) to watch.\n", handle, runs[0].Automation, handle)
		return
	}
	fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s <automation> --follow (or gs auto runs --changeset %s) to watch.\n", handle, handle)
}

// WriteCreateAutomationsHint writes triggered CI/automation hints after changeset creation.
func WriteCreateAutomationsHint(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, handle string) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	runs := FetchChangesetAutomations(deps, ctx, conn, cfg, changesetID, "changeset.created", "changeset.updated", "changeset.mirrored")
	if len(runs) > 0 {
		fmt.Fprintln(app.Stdout(), "triggered automations:")
		for _, run := range runs {
			fmt.Fprintf(app.Stdout(), "  %-24s %s (%s)\n", run.Automation, run.RunID, run.Status)
		}
		if len(runs) == 1 {
			fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s %s --follow (or gs auto runs --changeset %s) to watch.\n", handle, runs[0].Automation, handle)
			return
		}
		fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s <automation> --follow (or gs auto runs --changeset %s) to watch.\n", handle, handle)
		return
	}
	fmt.Fprintf(app.Stdout(), "hint: Run gs auto runs --changeset %s to watch automations and checks.\n", handle)
}

// WriteSubmitDependencies normalizes blocked reasons and renders res as JSON or text.
func WriteSubmitDependencies(app clibase.App, opts clibase.Options, res *corev1.SubmitStackResponse) error {
	DisplaySubmitStackResponse(res)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, SubmitDependenciesOutputFromProto(res))
	}
	if opts.Quiet {
		return nil
	}
	WriteSubmitResultsText(app, res)
	return nil
}

// WriteSubmitResultsText writes per-changeset submit statuses to app.Stdout().
func WriteSubmitResultsText(app clibase.App, res *corev1.SubmitStackResponse) {
	for _, result := range res.Results {
		if result.BlockedReason != "" {
			fmt.Fprintf(app.Stdout(), "blocked %s: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(result.ChangesetId), result.ChangesetId), result.BlockedReason)
			continue
		}
		fmt.Fprintf(app.Stdout(), "%s %s\n", result.Status, clibase.FirstNonEmpty(model.ShortChangesetID(result.ChangesetId), result.ChangesetId))
	}
	if res.Status == "partial" {
		fmt.Fprintln(app.Stdout(), "dependencies partially submitted")
	}
}

// CLISubmitBlockReason extracts a user-facing submit block reason from err.
func CLISubmitBlockReason(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := grpcstatus.FromError(err); ok {
		if st.Message() != "" {
			return st.Message()
		}
		return st.Code().String()
	}
	return err.Error()
}

// DisplaySubmitStackResponse normalizes blocked reasons on res in place.
func DisplaySubmitStackResponse(res *corev1.SubmitStackResponse) {
	if res == nil {
		return
	}
	for _, result := range res.Results {
		if result != nil {
			result.BlockedReason = DisplaySubmitBlockedReason(result.BlockedReason)
		}
	}
}

// SubmitDependenciesOutputFromProto converts a SubmitStackResponse to SubmitDependenciesOutput.
func SubmitDependenciesOutputFromProto(res *corev1.SubmitStackResponse) SubmitDependenciesOutput {
	out := SubmitDependenciesOutput{}
	if res == nil {
		return out
	}
	out.DependencyID = res.StackId
	out.Status = res.Status
	out.Results = make([]SubmitDependencyResultOutput, 0, len(res.Results))
	for _, result := range res.Results {
		if result == nil {
			continue
		}
		out.Results = append(out.Results, SubmitDependencyResultOutput{
			ChangesetID:      result.ChangesetId,
			Status:           result.Status,
			CommitID:         result.CommitId,
			PendingPublishID: result.PendingPublishId,
			BlockedReason:    DisplaySubmitBlockedReason(result.BlockedReason),
		})
	}
	return out
}

// DisplaySubmitBlockedReason maps internal server blocked-reason enums to human phrases.
func DisplaySubmitBlockedReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "NeedsRestack", "NeedsBaseUpdate":
		return "needs base update"
	case "BlockedOnStackParent", "BlockedOnBaseChangeset":
		return "base changeset has not landed"
	default:
		return reason
	}
}

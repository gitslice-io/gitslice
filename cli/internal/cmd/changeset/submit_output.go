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

// PostSubmitWorkflowOutput describes a workflow run triggered on a changeset.
type PostSubmitWorkflowOutput struct {
	RunID      string `json:"run_id"`
	Workflow   string `json:"workflow"`
	Event      string `json:"event"`
	Phase      string `json:"phase,omitempty"`
	Conclusion string `json:"conclusion,omitempty"`
	Status     string `json:"status"`
}

func workflowRunDisplayStatus(run *corev1.WorkflowRun) string {
	if run == nil {
		return ""
	}
	phase := strings.ToLower(strings.TrimSpace(run.GetPhase()))
	conc := strings.ToLower(strings.TrimSpace(run.GetConclusion()))
	if phase == "completed" && conc != "" && conc != "none" {
		return conc
	}
	if phase != "" {
		return phase
	}
	return conc
}

// FetchChangesetWorkflows fetches recent workflow runs for changesetID matching eventKinds.
func FetchChangesetWorkflows(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string, eventKinds ...string) []PostSubmitWorkflowOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	want := make(map[string]bool, len(eventKinds))
	for _, k := range eventKinds {
		want[k] = true
	}
	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), 2*time.Second)
	defer cancel()
	resp, err := corev1.NewWorkflowServiceClient(conn).ListRuns(callCtx, &corev1.ListRunsRequest{
		ChangesetId: changesetID,
		Limit:       20,
	})
	if err != nil {
		return nil
	}
	var out []PostSubmitWorkflowOutput
	for _, run := range resp.GetRuns() {
		if run == nil {
			continue
		}
		ev := strings.TrimSpace(run.GetEventKind())
		if len(want) > 0 && !want[ev] {
			continue
		}
		out = append(out, PostSubmitWorkflowOutput{
			RunID:      run.GetId(),
			Workflow:   run.GetWorkflowId(),
			Event:      ev,
			Phase:      run.GetPhase(),
			Conclusion: run.GetConclusion(),
			Status:     workflowRunDisplayStatus(run),
		})
	}
	return out
}

// FetchPostSubmitWorkflows fetches post-submit ("push" / "changeset.submitted")
// workflow runs for changesetID, pausing briefly once if async outbox runs
// have not appeared yet.
func FetchPostSubmitWorkflows(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string) []PostSubmitWorkflowOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	client := corev1.NewWorkflowServiceClient(conn)
	filterPost := func(runs []*corev1.WorkflowRun) []PostSubmitWorkflowOutput {
		var out []PostSubmitWorkflowOutput
		for _, run := range runs {
			if run == nil {
				continue
			}
			ev := strings.TrimSpace(run.GetEventKind())
			if ev != "push" && ev != "changeset.submitted" {
				continue
			}
			out = append(out, PostSubmitWorkflowOutput{
				RunID:      run.GetId(),
				Workflow:   run.GetWorkflowId(),
				Event:      ev,
				Phase:      run.GetPhase(),
				Conclusion: run.GetConclusion(),
				Status:     workflowRunDisplayStatus(run),
			})
		}
		return out
	}

	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), 2*time.Second)
	defer cancel()
	resp, err := client.ListRuns(callCtx, &corev1.ListRunsRequest{
		ChangesetId: changesetID,
		Limit:       20,
	})
	if err != nil {
		return nil
	}
	post := filterPost(resp.GetRuns())
	if len(post) == 0 && len(resp.GetRuns()) > 0 {
		if SleepWithContext(callCtx, 300*time.Millisecond) == nil {
			if retryResp, rerr := client.ListRuns(callCtx, &corev1.ListRunsRequest{
				ChangesetId: changesetID,
				Limit:       20,
			}); rerr == nil {
				post = filterPost(retryResp.GetRuns())
			}
		}
	}
	return post
}

// WritePostSubmitWorkflowsHint writes post-submit workflow run summaries and hints.
func WritePostSubmitWorkflowsHint(app clibase.App, handle string, runs []PostSubmitWorkflowOutput) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	if len(runs) == 0 {
		fmt.Fprintf(app.Stdout(), "hint: Run gs workflow runs --changeset %s to check post-submit workflows.\n", handle)
		return
	}
	fmt.Fprintln(app.Stdout(), "triggered workflows:")
	for _, run := range runs {
		fmt.Fprintf(app.Stdout(), "  %-24s %s (%s)\n", run.Workflow, run.RunID, run.Status)
	}
	if len(runs) == 1 {
		fmt.Fprintf(app.Stdout(), "hint: Run gs workflow logs --changeset %s %s --follow (or gs workflow runs --changeset %s) to watch.\n", handle, runs[0].Workflow, handle)
		return
	}
	fmt.Fprintf(app.Stdout(), "hint: Run gs workflow logs --changeset %s <workflow> --follow (or gs workflow runs --changeset %s) to watch.\n", handle, handle)
}

// WriteCreateWorkflowsHint writes triggered CI/workflow hints after changeset creation.
func WriteCreateWorkflowsHint(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, handle string) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	runs := FetchChangesetWorkflows(deps, ctx, conn, cfg, changesetID, "changeset.created", "changeset.updated", "changeset.mirrored")
	if len(runs) > 0 {
		fmt.Fprintln(app.Stdout(), "triggered workflows:")
		for _, run := range runs {
			fmt.Fprintf(app.Stdout(), "  %-24s %s (%s)\n", run.Workflow, run.RunID, run.Status)
		}
		if len(runs) == 1 {
			fmt.Fprintf(app.Stdout(), "hint: Run gs workflow logs --changeset %s %s --follow (or gs workflow runs --changeset %s) to watch.\n", handle, runs[0].Workflow, handle)
			return
		}
		fmt.Fprintf(app.Stdout(), "hint: Run gs workflow logs --changeset %s <workflow> --follow (or gs workflow runs --changeset %s) to watch.\n", handle, handle)
		return
	}
	fmt.Fprintf(app.Stdout(), "hint: Run gs workflow runs --changeset %s to watch workflows and checks.\n", handle)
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

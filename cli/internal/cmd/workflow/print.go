package workflow

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// WorkflowCheckOutput summarizes one check declared by a workflow.
type WorkflowCheckOutput struct {
	CheckKey     string `json:"check_key"`
	Name         string `json:"name,omitempty"`
	ProducerMode string `json:"producer_mode,omitempty"`
	Required     bool   `json:"required"`
	LocalCI      string `json:"local_ci,omitempty"`
}

// WorkflowInputOutput describes one typed manual/template input.
type WorkflowInputOutput struct {
	Name        string   `json:"name"`
	Type        string   `json:"type,omitempty"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
}

// WorkflowManualOutput describes manual trigger policy.
type WorkflowManualOutput struct {
	Roles        []string `json:"roles,omitempty"`
	RequireHuman bool     `json:"require_human,omitempty"`
	Confirm      string   `json:"confirm,omitempty"`
}

// WorkflowScheduleOutput describes a scheduled workflow's cadence and fire times.
type WorkflowScheduleOutput struct {
	Cron         string `json:"cron"`
	Timezone     string `json:"timezone,omitempty"`
	MissedPolicy string `json:"missed_policy,omitempty"`
	NextFireAt   string `json:"next_fire_at,omitempty"`
	LastFiredAt  string `json:"last_fired_at,omitempty"`
}

// WorkflowLastRunOutput summarizes a workflow's latest run.
type WorkflowLastRunOutput struct {
	ID          string `json:"id"`
	Phase       string `json:"phase,omitempty"`
	Conclusion  string `json:"conclusion,omitempty"`
	Status      string `json:"status,omitempty"`
	Event       string `json:"event,omitempty"`
	TriggeredBy string `json:"triggered_by,omitempty"`
	Error       string `json:"error,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
}

// WorkflowOutput is the JSON/schema view of a v2 WorkflowDefinition.
type WorkflowOutput struct {
	ID               string                  `json:"id"`
	Name             string                  `json:"name"`
	Folder           string                  `json:"folder"`
	ConfigFile       string                  `json:"config_file,omitempty"`
	SourceOrigin     string                  `json:"source_origin,omitempty"`
	DisplayName      string                  `json:"display_name,omitempty"`
	Description      string                  `json:"description,omitempty"`
	On               []string                `json:"on,omitempty"`
	Paths            []string                `json:"paths,omitempty"`
	Changes          []string                `json:"changes,omitempty"`
	Refs             []string                `json:"refs,omitempty"`
	Action           string                  `json:"action,omitempty"`
	ExecutionTarget  string                  `json:"execution_target,omitempty"`
	RunsOn           []string                `json:"runs_on,omitempty"`
	Egress           string                  `json:"egress,omitempty"`
	Secrets          []string                `json:"secrets,omitempty"`
	Network          []string                `json:"network,omitempty"`
	TargetSlice      string                  `json:"target_slice,omitempty"`
	TargetSliceID    string                  `json:"target_slice_id,omitempty"`
	BindingStatus    string                  `json:"binding_status,omitempty"`
	InheritedFrom    string                  `json:"inherited_from,omitempty"`
	Enabled          bool                    `json:"enabled"`
	Required         bool                    `json:"required,omitempty"`
	Checks           []WorkflowCheckOutput   `json:"checks,omitempty"`
	Inputs           []WorkflowInputOutput   `json:"inputs,omitempty"`
	Manual           *WorkflowManualOutput   `json:"manual,omitempty"`
	Schedule         *WorkflowScheduleOutput `json:"schedule,omitempty"`
	LastRun          *WorkflowLastRunOutput  `json:"last_run,omitempty"`
	DefinitionCommit string                  `json:"definition_commit,omitempty"`
	RevisionDigest   string                  `json:"revision_digest,omitempty"`
	AuthorityDigest  string                  `json:"authority_digest,omitempty"`
	AuthzTier        string                  `json:"authz_tier,omitempty"`
}

// WorkflowProblemOutput describes a workflow definition problem.
type WorkflowProblemOutput struct {
	Folder  string `json:"folder,omitempty"`
	File    string `json:"file,omitempty"`
	Name    string `json:"name,omitempty"`
	Message string `json:"message"`
}

// WorkflowListOutput is the structured JSON output of `gs workflow ls`.
type WorkflowListOutput struct {
	Scope               string                  `json:"scope,omitempty"`
	Account             string                  `json:"account,omitempty"`
	Slice               string                  `json:"slice,omitempty"`
	Folder              string                  `json:"folder,omitempty"`
	Commit              string                  `json:"commit,omitempty"`
	SourceRef           string                  `json:"source_ref,omitempty"`
	ProjectionCommitID  string                  `json:"projection_commit_id,omitempty"`
	ProjectionStatus    string                  `json:"projection_status,omitempty"`
	ProjectionUpdatedAt string                  `json:"projection_updated_at,omitempty"`
	NextCursor          string                  `json:"next_cursor,omitempty"`
	Workflows           []WorkflowOutput        `json:"workflows"`
	Problems            []WorkflowProblemOutput `json:"problems,omitempty"`
}

// WorkflowPipelineStepOutput describes one pipeline step inside a WorkflowRun.
type WorkflowPipelineStepOutput struct {
	Index      int32  `json:"index"`
	ID         string `json:"id"`
	Name       string `json:"name,omitempty"`
	Condition  string `json:"condition,omitempty"`
	Action     string `json:"action,omitempty"`
	Phase      string `json:"phase"`
	Conclusion string `json:"conclusion,omitempty"`
	ChildRunID string `json:"child_run_id,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
}

// WorkflowRunOutput is the structured JSON view of a v2 WorkflowRun.
type WorkflowRunOutput struct {
	ID                 string                       `json:"id"`
	InvocationID       string                       `json:"invocation_id,omitempty"`
	Account            string                       `json:"account,omitempty"`
	Workflow           string                       `json:"workflow"`
	Folder             string                       `json:"folder,omitempty"`
	Action             string                       `json:"action,omitempty"`
	Event              string                       `json:"event,omitempty"`
	Phase              string                       `json:"phase"`
	WaitingReason      string                       `json:"waiting_reason,omitempty"`
	Conclusion         string                       `json:"conclusion,omitempty"`
	Status             string                       `json:"status"`
	Reason             string                       `json:"reason,omitempty"`
	ExecutionTarget    string                       `json:"execution_target,omitempty"`
	TrustClass         string                       `json:"trust_class,omitempty"`
	AssignedRunner     string                       `json:"assigned_runner,omitempty"`
	Attempt            int32                        `json:"attempt,omitempty"`
	MaxAttempts        int32                        `json:"max_attempts,omitempty"`
	ExecutionEpoch     int32                        `json:"execution_epoch,omitempty"`
	ChangesetID        string                       `json:"changeset_id,omitempty"`
	PatchsetID         string                       `json:"patchset_id,omitempty"`
	CommitID           string                       `json:"commit_id,omitempty"`
	TargetRef          string                       `json:"target_ref,omitempty"`
	ParentRunID        string                       `json:"parent_run_id,omitempty"`
	RootRunID          string                       `json:"root_run_id,omitempty"`
	StepKey            string                       `json:"step_key,omitempty"`
	RerunOf            string                       `json:"rerun_of,omitempty"`
	SupersededByRunID  string                       `json:"superseded_by_run_id,omitempty"`
	TriggeredBy        string                       `json:"triggered_by,omitempty"`
	TriggeredByKind    string                       `json:"triggered_by_kind,omitempty"`
	Error              string                       `json:"error,omitempty"`
	ExitCode           int32                        `json:"exit_code,omitempty"`
	DetailsURL         string                       `json:"details_url,omitempty"`
	QueueReason        string                       `json:"queue_reason,omitempty"`
	Inputs             map[string]string            `json:"inputs,omitempty"`
	Outputs            map[string]string            `json:"outputs,omitempty"`
	DurationMs         int64                        `json:"duration_ms,omitempty"`
	Duration           string                       `json:"duration,omitempty"`
	CreatedAt          string                       `json:"created_at,omitempty"`
	StartedAt          string                       `json:"started_at,omitempty"`
	FinishedAt         string                       `json:"finished_at,omitempty"`
	WebURL             string                       `json:"web_url,omitempty"`
	TargetSliceHandle  string                       `json:"target_slice_handle,omitempty"`
	TargetSliceVersion int64                        `json:"target_slice_version,omitempty"`
	RevisionDigest     string                       `json:"revision_digest,omitempty"`
	AuthorityDigest    string                       `json:"authority_digest,omitempty"`
	PipelineSteps      []WorkflowPipelineStepOutput `json:"pipeline_steps,omitempty"`
	Steps              []WorkflowRunOutput          `json:"steps,omitempty"`
}

func workflowDefToOutput(d *corev1.WorkflowDefinition) WorkflowOutput {
	if d == nil {
		return WorkflowOutput{}
	}
	out := WorkflowOutput{
		ID:               d.GetId(),
		Name:             d.GetName(),
		Folder:           d.GetFolder(),
		ConfigFile:       d.GetConfigFile(),
		SourceOrigin:     d.GetSourceOrigin(),
		DisplayName:      d.GetDisplayName(),
		Description:      d.GetDescription(),
		On:               append([]string(nil), d.GetOn()...),
		Paths:            append([]string(nil), d.GetPaths()...),
		Changes:          append([]string(nil), d.GetChanges()...),
		Refs:             append([]string(nil), d.GetRefs()...),
		Action:           d.GetAction(),
		ExecutionTarget:  d.GetExecutionTarget(),
		RunsOn:           append([]string(nil), d.GetRunsOn()...),
		Egress:           d.GetEgress(),
		Secrets:          append([]string(nil), d.GetSecrets()...),
		Network:          append([]string(nil), d.GetNetwork()...),
		TargetSlice:      d.GetTargetSlice(),
		TargetSliceID:    d.GetTargetSliceId(),
		BindingStatus:    d.GetBindingStatus(),
		InheritedFrom:    d.GetInheritedFrom(),
		Enabled:          d.GetEnabled(),
		Required:         d.GetRequired(),
		DefinitionCommit: d.GetDefinitionCommit(),
		RevisionDigest:   d.GetRevisionDigest(),
		AuthorityDigest:  d.GetAuthorityDigest(),
		AuthzTier:        d.GetAuthzTier(),
	}
	for _, chk := range d.GetChecks() {
		if chk == nil {
			continue
		}
		out.Checks = append(out.Checks, WorkflowCheckOutput{
			CheckKey:     chk.GetCheckKey(),
			Name:         chk.GetName(),
			ProducerMode: chk.GetProducerMode(),
			Required:     chk.GetRequired(),
			LocalCI:      chk.GetLocalCi(),
		})
	}
	for _, inp := range d.GetInputs() {
		if inp == nil {
			continue
		}
		out.Inputs = append(out.Inputs, WorkflowInputOutput{
			Name:        inp.GetName(),
			Type:        inp.GetType(),
			Description: inp.GetDescription(),
			Required:    inp.GetRequired(),
			Default:     inp.GetDefaultValue(),
			Options:     append([]string(nil), inp.GetOptions()...),
			Pattern:     inp.GetPattern(),
		})
	}
	if m := d.GetManual(); m != nil && (len(m.GetRoles()) > 0 || m.GetRequireHuman() || m.GetConfirm() != "") {
		out.Manual = &WorkflowManualOutput{
			Roles:        append([]string(nil), m.GetRoles()...),
			RequireHuman: m.GetRequireHuman(),
			Confirm:      m.GetConfirm(),
		}
	}
	if sc := d.GetSchedule(); sc != nil && sc.GetCron() != "" {
		out.Schedule = &WorkflowScheduleOutput{
			Cron:         sc.GetCron(),
			Timezone:     sc.GetTimezone(),
			MissedPolicy: sc.GetMissedPolicy(),
			NextFireAt:   sc.GetNextFireAt(),
			LastFiredAt:  sc.GetLastFiredAt(),
		}
	}
	if lr := d.GetLastRun(); lr != nil && lr.GetId() != "" {
		st := lr.GetPhase()
		if strings.EqualFold(st, "completed") && lr.GetConclusion() != "" {
			st = lr.GetConclusion()
		}
		out.LastRun = &WorkflowLastRunOutput{
			ID:          lr.GetId(),
			Phase:       lr.GetPhase(),
			Conclusion:  lr.GetConclusion(),
			Status:      st,
			Event:       lr.GetEventKind(),
			TriggeredBy: lr.GetTriggeredBy(),
			Error:       lr.GetError(),
			CreatedAt:   lr.GetCreatedAt(),
			FinishedAt:  lr.GetFinishedAt(),
		}
	}
	return out
}

func workflowRunToOutput(r *corev1.WorkflowRun) WorkflowRunOutput {
	if r == nil {
		return WorkflowRunOutput{}
	}
	durMs := workflowRunDurationMs(r)
	out := WorkflowRunOutput{
		ID:                 r.GetId(),
		InvocationID:       r.GetInvocationId(),
		Account:            r.GetAccount(),
		Workflow:           r.GetWorkflowId(),
		Folder:             r.GetFolder(),
		Action:             r.GetAction(),
		Event:              r.GetEventKind(),
		Phase:              r.GetPhase(),
		WaitingReason:      r.GetWaitingReason(),
		Conclusion:         r.GetConclusion(),
		Status:             workflowRunDisplayStatus(r),
		Reason:             r.GetReason(),
		ExecutionTarget:    r.GetExecutionTarget(),
		TrustClass:         r.GetTrustClass(),
		AssignedRunner:     clibase.FirstNonEmpty(r.GetAssignedRunnerName(), r.GetAssignedRunnerId()),
		Attempt:            r.GetAttempt(),
		MaxAttempts:        r.GetMaxAttempts(),
		ExecutionEpoch:     r.GetExecutionEpoch(),
		ChangesetID:        r.GetChangesetId(),
		PatchsetID:         r.GetPatchsetId(),
		CommitID:           r.GetCommitId(),
		TargetRef:          r.GetTargetRef(),
		ParentRunID:        r.GetParentRunId(),
		RootRunID:          r.GetRootRunId(),
		StepKey:            r.GetStepKey(),
		RerunOf:            r.GetRerunOf(),
		SupersededByRunID:  r.GetSupersededByRunId(),
		TriggeredBy:        r.GetTriggeredBy(),
		TriggeredByKind:    r.GetTriggeredByKind(),
		Error:              r.GetError(),
		ExitCode:           r.GetExitCode(),
		DetailsURL:         r.GetDetailsUrl(),
		QueueReason:        r.GetQueueReason(),
		Inputs:             r.GetInputs(),
		Outputs:            r.GetOutputs(),
		DurationMs:         durMs,
		Duration:           formatCheckRunDuration(durMs),
		CreatedAt:          r.GetCreatedAt(),
		StartedAt:          r.GetStartedAt(),
		FinishedAt:         r.GetFinishedAt(),
		WebURL:             runWebURL(r.GetId()),
		TargetSliceHandle:  r.GetTargetSliceHandle(),
		TargetSliceVersion: r.GetTargetSliceVersion(),
		RevisionDigest:     r.GetRevisionDigest(),
		AuthorityDigest:    r.GetAuthorityDigest(),
	}
	for _, st := range r.GetPipelineSteps() {
		if st == nil {
			continue
		}
		out.PipelineSteps = append(out.PipelineSteps, WorkflowPipelineStepOutput{
			Index:      st.GetIndex(),
			ID:         st.GetId(),
			Name:       st.GetName(),
			Condition:  st.GetCondition(),
			Action:     st.GetAction(),
			Phase:      st.GetPhase(),
			Conclusion: st.GetConclusion(),
			ChildRunID: st.GetChildRunId(),
			SkipReason: st.GetSkipReason(),
		})
	}
	return out
}

func formatWorkflowRunLine(run WorkflowRunOutput) string {
	line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s", run.ID, run.Status, run.Workflow, run.Event, run.CreatedAt)
	if run.Duration != "" {
		line += "\t" + run.Duration
	}
	if run.AssignedRunner != "" {
		line += "\ton " + run.AssignedRunner
	}
	if run.TriggeredBy != "" {
		line += "\tby " + run.TriggeredBy
	}
	if run.Error != "" {
		line += "\t" + oneLineSummary(run.Error)
	} else if run.QueueReason != "" && strings.EqualFold(run.Phase, "queued") {
		line += "\t" + oneLineSummary(run.QueueReason)
	}
	return line
}

func printWorkflowListTable(app clibase.App, list []WorkflowOutput, now time.Time) {
	tw := tabwriter.NewWriter(app.Stdout(), 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKFLOW\tTRIGGERS\tACTION\tCHECKS\tLAST RUN")
	for _, wf := range list {
		triggers := strings.Join(wf.On, ",")
		if wf.Schedule != nil && wf.Schedule.Cron != "" {
			triggers = clibase.FirstNonEmpty(triggers, "schedule") + " (" + wf.Schedule.Cron + ")"
		}
		if !wf.Enabled {
			triggers = "[disabled] " + triggers
		}
		var checkNames []string
		for _, c := range wf.Checks {
			label := c.CheckKey
			if c.Required {
				label += "*"
			}
			checkNames = append(checkNames, label)
		}
		checksCol := "-"
		if len(checkNames) > 0 {
			checksCol = strings.Join(checkNames, ",")
		}
		lastCol := "-"
		if wf.LastRun != nil && wf.LastRun.ID != "" {
			lastCol = wf.LastRun.Status
			if age := formatRelativeAge(wf.LastRun.CreatedAt, now); age != "" {
				lastCol += " " + age
			}
		}
		actionCol := wf.Action
		if len(wf.RunsOn) > 0 {
			actionCol += " [" + strings.Join(wf.RunsOn, ",") + "]"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", wf.ID, clibase.FirstNonEmpty(triggers, "-"), clibase.FirstNonEmpty(actionCol, "-"), checksCol, lastCol)
	}
	_ = tw.Flush()
}

func printFolderWorkflowList(app clibase.App, list []WorkflowOutput) {
	tw := tabwriter.NewWriter(app.Stdout(), 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKFLOW\tTRIGGERS\tACTION\tCHECKS\tSOURCE")
	for _, wf := range list {
		triggers := strings.Join(wf.On, ",")
		if !wf.Enabled {
			triggers = "[disabled] " + triggers
		}
		var checkNames []string
		for _, c := range wf.Checks {
			label := c.CheckKey
			if c.Required {
				label += "*"
			}
			checkNames = append(checkNames, label)
		}
		checksCol := "-"
		if len(checkNames) > 0 {
			checksCol = strings.Join(checkNames, ",")
		}
		sourceCol := clibase.FirstNonEmpty(wf.ConfigFile, wf.Folder)
		if wf.InheritedFrom != "" {
			sourceCol += " (inherited from " + wf.InheritedFrom + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", wf.ID, clibase.FirstNonEmpty(triggers, "-"), clibase.FirstNonEmpty(wf.Action, "-"), checksCol, sourceCol)
	}
	_ = tw.Flush()
}

func printWorkflowDetails(app clibase.App, wf WorkflowOutput) {
	w := app.Stdout()
	fmt.Fprintf(w, "workflow:    %s\n", wf.ID)
	if wf.DisplayName != "" && wf.DisplayName != wf.Name {
		fmt.Fprintf(w, "title:       %s\n", wf.DisplayName)
	}
	if wf.Description != "" {
		fmt.Fprintf(w, "description: %s\n", wf.Description)
	}
	fmt.Fprintf(w, "enabled:     %t\n", wf.Enabled)
	if wf.Folder != "" {
		fmt.Fprintf(w, "folder:      %s\n", clibase.FormatDepotPath(wf.Folder))
	}
	if wf.ConfigFile != "" {
		fmt.Fprintf(w, "config:      %s\n", clibase.FormatDepotPath(wf.ConfigFile))
	}
	if len(wf.On) > 0 {
		fmt.Fprintf(w, "triggers:    %s\n", strings.Join(wf.On, ", "))
	}
	if wf.Action != "" {
		fmt.Fprintf(w, "executor:    %s\n", wf.Action)
	}
	if wf.ExecutionTarget != "" {
		fmt.Fprintf(w, "target:      %s\n", wf.ExecutionTarget)
	}
	if len(wf.RunsOn) > 0 {
		fmt.Fprintf(w, "runs_on:     %s\n", strings.Join(wf.RunsOn, ", "))
	}
	if wf.Egress != "" {
		fmt.Fprintf(w, "egress:      %s\n", wf.Egress)
	}
	if len(wf.Secrets) > 0 {
		fmt.Fprintf(w, "secrets:     %s\n", strings.Join(wf.Secrets, ", "))
	}
	if wf.TargetSlice != "" || wf.BindingStatus != "" {
		sliceInfo := clibase.FirstNonEmpty(wf.TargetSlice, wf.TargetSliceID)
		if wf.BindingStatus != "" {
			sliceInfo += " (" + wf.BindingStatus + ")"
		}
		fmt.Fprintf(w, "slice:       %s\n", strings.TrimSpace(sliceInfo))
	}
	if len(wf.Checks) > 0 {
		fmt.Fprintln(w, "checks:")
		for _, chk := range wf.Checks {
			reqLabel := "optional"
			if chk.Required {
				reqLabel = "required"
			}
			line := fmt.Sprintf("  - %s (%s", chk.CheckKey, reqLabel)
			if chk.ProducerMode != "" {
				line += ", producer=" + chk.ProducerMode
			}
			if chk.LocalCI != "" {
				line += ", local_ci=" + chk.LocalCI
			}
			line += ")"
			fmt.Fprintln(w, line)
		}
	}
	if len(wf.Inputs) > 0 {
		fmt.Fprintln(w, "inputs:")
		for _, inp := range wf.Inputs {
			req := ""
			if inp.Required {
				req = " (required)"
			}
			fmt.Fprintf(w, "  - %s [%s]%s", inp.Name, clibase.FirstNonEmpty(inp.Type, "string"), req)
			if inp.Default != "" {
				fmt.Fprintf(w, " default=%q", inp.Default)
			}
			if inp.Description != "" {
				fmt.Fprintf(w, " — %s", inp.Description)
			}
			fmt.Fprintln(w)
		}
	}
	if wf.Schedule != nil && wf.Schedule.Cron != "" {
		fmt.Fprintf(w, "schedule:    %s", wf.Schedule.Cron)
		if wf.Schedule.Timezone != "" {
			fmt.Fprintf(w, " (%s)", wf.Schedule.Timezone)
		}
		if wf.Schedule.NextFireAt != "" {
			fmt.Fprintf(w, " next=%s", wf.Schedule.NextFireAt)
		}
		fmt.Fprintln(w)
	}
	if wf.RevisionDigest != "" {
		fmt.Fprintf(w, "revision:    %s\n", wf.RevisionDigest)
	}
	if wf.AuthorityDigest != "" {
		fmt.Fprintf(w, "authority:   %s\n", wf.AuthorityDigest)
	}
	if wf.LastRun != nil && wf.LastRun.ID != "" {
		fmt.Fprintf(w, "last_run:    %s (%s, %s)\n", wf.LastRun.ID, wf.LastRun.Status, wf.LastRun.CreatedAt)
	}
}

func printWorkflowTemplateInspect(app clibase.App, resp *corev1.InspectTemplateResponse, tpl WorkflowOutput) {
	w := app.Stdout()
	fmt.Fprintf(w, "template:    %s\n", clibase.FirstNonEmpty(resp.GetResolvedRef(), tpl.ID))
	if resp.GetAccount() != "" {
		fmt.Fprintf(w, "account:     %s\n", resp.GetAccount())
	}
	if resp.GetFolder() != "" {
		fmt.Fprintf(w, "folder:      %s\n", clibase.FormatDepotPath(resp.GetFolder()))
	}
	if resp.GetCommitId() != "" {
		fmt.Fprintf(w, "commit:      %s\n", resp.GetCommitId())
	}
	if resp.GetRevisionDigest() != "" {
		fmt.Fprintf(w, "revision:    %s\n", resp.GetRevisionDigest())
	}
	if resp.GetAuthorityDigest() != "" {
		fmt.Fprintf(w, "authority:   %s\n", resp.GetAuthorityDigest())
	}
	if len(resp.GetAvailableTags()) > 0 {
		fmt.Fprintf(w, "tags:        %s\n", strings.Join(resp.GetAvailableTags(), ", "))
	}
	if tpl.Action != "" {
		fmt.Fprintf(w, "executor:    %s\n", tpl.Action)
	}
	if len(tpl.Secrets) > 0 {
		fmt.Fprintf(w, "secrets:     %s\n", strings.Join(tpl.Secrets, ", "))
	}
	if len(tpl.Network) > 0 {
		fmt.Fprintf(w, "network:     %s\n", strings.Join(tpl.Network, ", "))
	}
	if len(tpl.Inputs) > 0 {
		fmt.Fprintln(w, "inputs:")
		for _, inp := range tpl.Inputs {
			fmt.Fprintf(w, "  - %s (%s)\n", inp.Name, clibase.FirstNonEmpty(inp.Type, "string"))
		}
	}
	if len(resp.GetTransitivePins()) > 0 {
		fmt.Fprintln(w, "transitive_pins:")
		for _, pin := range resp.GetTransitivePins() {
			fmt.Fprintf(w, "  - depth=%d %s @ %s\n", pin.GetDepth(), pin.GetRef(), clibase.ShortID(pin.GetResolvedCommitId()))
		}
	}
}

func printWorkflowRunDetails(app clibase.App, out WorkflowRunOutput) {
	w := app.Stdout()
	fmt.Fprintf(w, "run:         %s\n", out.ID)
	fmt.Fprintf(w, "workflow:    %s\n", out.Workflow)
	fmt.Fprintf(w, "status:      %s", out.Status)
	if out.Phase != "" && out.Phase != out.Status {
		fmt.Fprintf(w, " (phase=%s", out.Phase)
		if out.WaitingReason != "" {
			fmt.Fprintf(w, ", waiting=%s", out.WaitingReason)
		}
		if out.Reason != "" {
			fmt.Fprintf(w, ", reason=%s", out.Reason)
		}
		fmt.Fprint(w, ")")
	}
	fmt.Fprintln(w)
	if out.Event != "" {
		fmt.Fprintf(w, "event:       %s\n", out.Event)
	}
	if out.Action != "" {
		fmt.Fprintf(w, "executor:    %s\n", out.Action)
	}
	if out.TrustClass != "" || out.ExecutionTarget != "" {
		fmt.Fprintf(w, "placement:   %s\n", clibase.FirstNonEmpty(out.ExecutionTarget, out.TrustClass))
	}
	if out.AssignedRunner != "" {
		fmt.Fprintf(w, "runner:      %s\n", out.AssignedRunner)
	}
	if out.Attempt > 0 {
		if out.MaxAttempts > 0 {
			fmt.Fprintf(w, "attempt:     %d/%d\n", out.Attempt, out.MaxAttempts)
		} else {
			fmt.Fprintf(w, "attempt:     %d\n", out.Attempt)
		}
	}
	if out.ChangesetID != "" {
		fmt.Fprintf(w, "changeset:   %s\n", out.ChangesetID)
	}
	if out.PatchsetID != "" {
		fmt.Fprintf(w, "patchset:    %s\n", out.PatchsetID)
	}
	if out.CommitID != "" {
		fmt.Fprintf(w, "commit:      %s\n", out.CommitID)
	}
	if out.TriggeredBy != "" {
		fmt.Fprintf(w, "triggered:   %s\n", out.TriggeredBy)
	}
	if out.Duration != "" {
		fmt.Fprintf(w, "duration:    %s\n", out.Duration)
	}
	if out.CreatedAt != "" {
		fmt.Fprintf(w, "created:     %s\n", out.CreatedAt)
	}
	if out.StartedAt != "" {
		fmt.Fprintf(w, "started:     %s\n", out.StartedAt)
	}
	if out.FinishedAt != "" {
		fmt.Fprintf(w, "finished:    %s\n", out.FinishedAt)
	}
	if out.QueueReason != "" && strings.EqualFold(out.Phase, "queued") {
		fmt.Fprintf(w, "queue_note:  %s\n", out.QueueReason)
	}
	if out.SupersededByRunID != "" {
		fmt.Fprintf(w, "superseded:  %s\n", out.SupersededByRunID)
	}
	if out.Error != "" {
		fmt.Fprintf(w, "error:       %s\n", out.Error)
	}
	if out.DetailsURL != "" {
		fmt.Fprintf(w, "details_url: %s\n", out.DetailsURL)
	}
	if out.WebURL != "" {
		fmt.Fprintf(w, "view:        %s\n", out.WebURL)
	}
	if len(out.Outputs) > 0 {
		fmt.Fprintln(w, "outputs:")
		keys := make([]string, 0, len(out.Outputs))
		for k := range out.Outputs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  %s = %s\n", k, out.Outputs[k])
		}
	}
	if len(out.PipelineSteps) > 0 {
		fmt.Fprintln(w, "steps:")
		for _, st := range out.PipelineSteps {
			status := st.Phase
			if st.Conclusion != "" {
				status = st.Conclusion
			}
			label := clibase.FirstNonEmpty(st.Name, st.ID)
			line := fmt.Sprintf("  %d. [%s] %s", st.Index+1, status, label)
			if st.ChildRunID != "" {
				line += " (" + st.ChildRunID + ")"
			}
			if st.SkipReason != "" {
				line += " — " + st.SkipReason
			}
			fmt.Fprintln(w, line)
		}
	}
}

func formatRelativeAge(ts string, now time.Time) string {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ts))
	if err != nil {
		return ""
	}
	d := now.Sub(t)
	if d < 0 {
		return "just now"
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func formatCompactDuration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	mins := int(d / time.Minute)
	secs := int((d % time.Minute) / time.Second)
	if mins < 60 {
		return fmt.Sprintf("%dm%ds", mins, secs)
	}
	hrs := mins / 60
	mins = mins % 60
	return fmt.Sprintf("%dh%dm", hrs, mins)
}

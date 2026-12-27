package auto

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func runWebURL(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	return clibase.WebResourceURL("/runs/" + url.PathEscape(id))
}

type AutomationInputOutput struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
}

type AutomationManualOutput struct {
	Roles        []string `json:"roles,omitempty"`
	RequireHuman bool     `json:"require_human,omitempty"`
	Confirm      string   `json:"confirm,omitempty"`
}

type AutomationBashOutput struct {
	Runtime    string   `json:"runtime,omitempty"`
	Size       string   `json:"size,omitempty"`
	Checkout   string   `json:"checkout,omitempty"`
	Script     string   `json:"script,omitempty"`
	WorkingDir string   `json:"working_dir,omitempty"`
	Include    []string `json:"include,omitempty"`
}

type AutomationUsesOutput struct {
	Ref  string            `json:"ref"`
	With map[string]string `json:"with,omitempty"`
}

type AutomationStepOutput struct {
	ID        string                `json:"id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Condition string                `json:"if,omitempty"`
	Action    string                `json:"action"`
	Uses      *AutomationUsesOutput `json:"uses,omitempty"`
	Bash      *AutomationBashOutput `json:"bash,omitempty"`
	Worker    string                `json:"worker,omitempty"`
	URL       string                `json:"url,omitempty"`
	Checks    []string              `json:"checks,omitempty"`
}

type AutomationFilterOutput struct {
	Labels     []string `json:"labels,omitempty"`
	Slices     []string `json:"slices,omitempty"`
	ActorRoles []string `json:"actor_roles,omitempty"`
}

type AutomationScheduleOutput struct {
	Cron        string `json:"cron,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
	NextFireAt  string `json:"next_fire_at,omitempty"`
	LastFiredAt string `json:"last_fired_at,omitempty"`
}

type AutomationRunSummaryOutput struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	EventKind       string `json:"event_kind,omitempty"`
	Action          string `json:"action,omitempty"`
	Changeset       string `json:"changeset,omitempty"`
	CommitID        string `json:"commit_id,omitempty"`
	TriggeredBy     string `json:"triggered_by,omitempty"`
	TriggeredByKind string `json:"triggered_by_kind,omitempty"`
	Error           string `json:"error,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
	StartedAt       string `json:"started_at,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
	IsPreview       bool   `json:"is_preview,omitempty"`
	WebURL          string `json:"web_url,omitempty"`
}

type AutomationProblemOutput struct {
	Folder  string `json:"folder,omitempty"`
	File    string `json:"file"`
	Name    string `json:"name,omitempty"`
	Message string `json:"message"`
}

type AutomationListOutput struct {
	Scope               string                    `json:"scope,omitempty"`
	Account             string                    `json:"account,omitempty"`
	Slice               string                    `json:"slice,omitempty"`
	Folder              string                    `json:"folder,omitempty"`
	Commit              string                    `json:"commit,omitempty"`
	SourceRef           string                    `json:"source_ref,omitempty"`
	ProjectionCommitID  string                    `json:"projection_commit_id,omitempty"`
	ProjectionStatus    string                    `json:"projection_status,omitempty"`
	ProjectionUpdatedAt string                    `json:"projection_updated_at,omitempty"`
	NextCursor          string                    `json:"next_cursor,omitempty"`
	Automations         []AutomationOutput        `json:"automations"`
	Problems            []AutomationProblemOutput `json:"problems"`
}

type AutomationOutput struct {
	ID               string                      `json:"id"`
	Folder           string                      `json:"folder"`
	SourceOrigin     string                      `json:"source_origin,omitempty"`
	ConfigFile       string                      `json:"config_file,omitempty"`
	DisplayName      string                      `json:"display_name,omitempty"`
	Description      string                      `json:"description,omitempty"`
	TargetSlice      string                      `json:"target_slice,omitempty"`
	TargetSliceID    string                      `json:"target_slice_id,omitempty"`
	BindingStatus    string                      `json:"binding_status,omitempty"`
	InheritedFrom    string                      `json:"inherited_from,omitempty"`
	Enabled          *bool                       `json:"enabled,omitempty"`
	Required         bool                        `json:"required,omitempty"`
	RunsOn           []string                    `json:"runs_on,omitempty"`
	Filter           *AutomationFilterOutput     `json:"filter,omitempty"`
	Schedule         *AutomationScheduleOutput   `json:"schedule,omitempty"`
	LastRun          *AutomationRunSummaryOutput `json:"last_run,omitempty"`
	HasInputs        bool                        `json:"has_inputs,omitempty"`
	DefinitionCommit string                      `json:"definition_commit,omitempty"`
	On               []string                    `json:"on"`
	Paths            []string                    `json:"paths,omitempty"`
	Changes          []string                    `json:"changes,omitempty"`
	Action           string                      `json:"action"`
	Worker           string                      `json:"worker,omitempty"`
	URL              string                      `json:"url,omitempty"`
	Bash             *AutomationBashOutput       `json:"bash,omitempty"`
	Uses             *AutomationUsesOutput       `json:"uses,omitempty"`
	Steps            []AutomationStepOutput      `json:"steps,omitempty"`
	Egress           string                      `json:"egress,omitempty"`
	Checks           []string                    `json:"checks,omitempty"`
	Secrets          []string                    `json:"secrets,omitempty"`
	SecretBindings   map[string]string           `json:"secret_bindings,omitempty"`
	Reveal           []string                    `json:"reveal,omitempty"`
	Network          []string                    `json:"network,omitempty"`
	Inputs           []AutomationInputOutput     `json:"inputs,omitempty"`
	Manual           *AutomationManualOutput     `json:"manual,omitempty"`
	Concurrency      string                      `json:"concurrency"`
}

func automationDefToOutput(t *corev1.AutomationDefinition) AutomationOutput {
	out := AutomationOutput{
		ID: t.GetId(), Folder: t.GetFolder(),
		SourceOrigin: t.GetSourceOrigin(), ConfigFile: t.GetConfigFile(),
		DisplayName: t.GetDisplayName(), Description: t.GetDescription(),
		TargetSlice: t.GetTargetSlice(), TargetSliceID: t.GetTargetSliceId(),
		BindingStatus: t.GetBindingStatus(), InheritedFrom: t.GetInheritedFrom(),
		Required: t.GetRequired(), RunsOn: append([]string(nil), t.GetRunsOn()...),
		HasInputs: t.GetHasInputs(), DefinitionCommit: t.GetDefinitionCommit(),
		On: append([]string(nil), t.GetOn()...), Paths: append([]string(nil), t.GetPaths()...),
		Changes: append([]string(nil), t.GetChanges()...), Action: t.GetAction(),
		Worker: t.GetWorker(), URL: t.GetHttpUrl(), Egress: t.GetEgress(),
		Checks: append([]string(nil), t.GetChecks()...), Secrets: append([]string(nil), t.GetSecrets()...),
		SecretBindings: t.GetSecretBindings(),
		Reveal:         append([]string(nil), t.GetReveal()...), Network: append([]string(nil), t.GetNetwork()...),
		Concurrency: t.GetConcurrency(),
	}
	if t != nil && t.Enabled != nil {
		v := *t.Enabled
		out.Enabled = &v
	}
	if f := t.GetFilter(); f != nil && (len(f.GetLabels()) > 0 || len(f.GetSlices()) > 0 || len(f.GetActorRoles()) > 0) {
		out.Filter = &AutomationFilterOutput{
			Labels:     append([]string(nil), f.GetLabels()...),
			Slices:     append([]string(nil), f.GetSlices()...),
			ActorRoles: append([]string(nil), f.GetActorRoles()...),
		}
	}
	if sc := t.GetSchedule(); sc != nil && (sc.GetCron() != "" || sc.GetTimezone() != "" || sc.GetNextFireAt() != "" || sc.GetLastFiredAt() != "") {
		out.Schedule = &AutomationScheduleOutput{
			Cron:        sc.GetCron(),
			Timezone:    sc.GetTimezone(),
			NextFireAt:  sc.GetNextFireAt(),
			LastFiredAt: sc.GetLastFiredAt(),
		}
	}
	if lr := t.GetLastRun(); lr != nil && (lr.GetId() != "" || lr.GetStatus() != "") {
		out.LastRun = &AutomationRunSummaryOutput{
			ID:              lr.GetId(),
			Status:          lr.GetStatus(),
			EventKind:       lr.GetEventKind(),
			Action:          lr.GetAction(),
			Changeset:       model.ShortChangesetID(lr.GetChangesetId()),
			CommitID:        lr.GetCommitId(),
			TriggeredBy:     lr.GetTriggeredBy(),
			TriggeredByKind: lr.GetTriggeredByKind(),
			Error:           lr.GetError(),
			CreatedAt:       lr.GetCreatedAt(),
			StartedAt:       lr.GetStartedAt(),
			FinishedAt:      lr.GetFinishedAt(),
			IsPreview:       lr.GetIsPreview(),
			WebURL:          runWebURL(lr.GetId()),
		}
	}
	if b := t.GetBash(); b != nil {
		out.Bash = &AutomationBashOutput{
			Runtime: b.GetRuntime(), Size: b.GetSize(), Checkout: b.GetCheckout(),
			Script: b.GetScript(), WorkingDir: b.GetWorkingDir(), Include: append([]string(nil), b.GetInclude()...),
		}
	}
	if u := t.GetUses(); u != nil {
		out.Uses = &AutomationUsesOutput{Ref: u.GetRef(), With: u.GetWith()}
	}
	for _, st := range t.GetSteps() {
		so := AutomationStepOutput{
			ID: st.GetId(), Name: st.GetName(), Condition: st.GetCondition(),
			Action: st.GetAction(), Worker: st.GetWorker(), URL: st.GetHttpUrl(),
			Checks: append([]string(nil), st.GetChecks()...),
		}
		if u := st.GetUses(); u != nil {
			so.Uses = &AutomationUsesOutput{Ref: u.GetRef(), With: u.GetWith()}
		}
		if b := st.GetBash(); b != nil {
			so.Bash = &AutomationBashOutput{
				Runtime: b.GetRuntime(), Size: b.GetSize(), Checkout: b.GetCheckout(),
				Script: b.GetScript(), WorkingDir: b.GetWorkingDir(), Include: append([]string(nil), b.GetInclude()...),
			}
		}
		out.Steps = append(out.Steps, so)
	}
	if m := t.GetManual(); m != nil {
		out.Manual = &AutomationManualOutput{
			Roles: append([]string(nil), m.GetRoles()...), RequireHuman: m.GetRequireHuman(), Confirm: m.GetConfirm(),
		}
	}
	for _, in := range t.GetInputs() {
		out.Inputs = append(out.Inputs, AutomationInputOutput{
			Name: in.GetName(), Type: in.GetType(), Description: in.GetDescription(),
			Required: in.GetRequired(), Default: in.GetDefaultValue(), Options: append([]string(nil), in.GetOptions()...),
			Pattern: in.GetPattern(),
		})
	}
	return out
}

func automationActionSummary(t AutomationOutput) string {
	switch t.Action {
	case "http":
		return t.URL
	case "uses":
		if t.Uses != nil {
			return t.Uses.Ref
		}
		return ""
	case "steps":
		if len(t.Steps) == 1 {
			return "1 step"
		}
		return fmt.Sprintf("%d steps", len(t.Steps))
	case "bash":
		parts := []string{}
		if t.Bash != nil && t.Bash.Runtime != "" {
			parts = append(parts, t.Bash.Runtime)
		}
		if t.Egress != "" {
			parts = append(parts, t.Egress)
		}
		if t.Bash != nil && t.Bash.Script != "" {
			parts = append(parts, t.Bash.Script)
		}
		return strings.Join(parts, " ")
	default:
		return t.Worker
	}
}

func formatRelativeAge(ts string, now time.Time) string {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ""
	}
	d := now.Sub(parsed)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int64(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int64(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int64(d/time.Hour))
	default:
		return fmt.Sprintf("%dd ago", int64(d/(24*time.Hour)))
	}
}

func formatAutomationTriggers(t AutomationOutput) string {
	schedExpr := ""
	if t.Schedule != nil && strings.TrimSpace(t.Schedule.Cron) != "" {
		schedExpr = strings.TrimSpace(t.Schedule.Cron)
		if tz := strings.TrimSpace(t.Schedule.Timezone); tz != "" && !strings.EqualFold(tz, "UTC") {
			schedExpr += " " + tz
		}
	}
	var parts []string
	sawSchedule := false
	for _, trig := range t.On {
		trig = strings.TrimSpace(trig)
		if trig == "" {
			continue
		}
		if strings.EqualFold(trig, "schedule") {
			sawSchedule = true
			if schedExpr != "" {
				parts = append(parts, "schedule ("+schedExpr+")")
			} else {
				parts = append(parts, "schedule")
			}
			continue
		}
		parts = append(parts, trig)
	}
	if !sawSchedule && schedExpr != "" {
		parts = append(parts, "schedule ("+schedExpr+")")
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

func formatAutomationLastRun(lr *AutomationRunSummaryOutput, now time.Time) string {
	if lr == nil || strings.TrimSpace(lr.Status) == "" {
		return "-"
	}
	status := strings.TrimSpace(lr.Status)
	ts := clibase.FirstNonEmpty(lr.FinishedAt, lr.StartedAt, lr.CreatedAt)
	if age := formatRelativeAge(ts, now); age != "" {
		return status + " " + age
	}
	return status
}

func formatAutomationLocation(t AutomationOutput) string {
	if inh := strings.TrimSpace(t.InheritedFrom); inh != "" {
		loc := "inherited from " + clibase.FormatDepotPath(inh)
		if sl := strings.TrimSpace(t.TargetSlice); sl != "" {
			loc += " (" + sl + ")"
		}
		return loc
	}
	folder := ""
	if f := strings.TrimSpace(t.Folder); f != "" {
		folder = clibase.FormatDepotPath(f)
	}
	sl := strings.TrimSpace(t.TargetSlice)
	switch {
	case folder != "" && sl != "":
		return folder + " (" + sl + ")"
	case sl != "":
		return sl
	case folder != "":
		return folder
	default:
		return "-"
	}
}

func formatAutomationDescription(t AutomationOutput) string {
	if desc := oneLineSummary(t.Description); desc != "" {
		return desc
	}
	if dn := oneLineSummary(t.DisplayName); dn != "" && dn != t.ID {
		return dn
	}
	summary := strings.TrimSpace(t.Action + " " + automationActionSummary(t))
	if summary != "" {
		return summary
	}
	return "-"
}

func printAutomationListTable(app clibase.App, out []AutomationOutput, now time.Time) {
	tw := tabwriter.NewWriter(app.Stdout(), 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTRIGGERS / SCHEDULE\tLAST RUN\tFOLDER / SLICE\tDESCRIPTION")
	for _, t := range out {
		id := t.ID
		if t.Enabled != nil && !*t.Enabled {
			id += " [disabled]"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			id,
			formatAutomationTriggers(t),
			formatAutomationLastRun(t.LastRun, now),
			formatAutomationLocation(t),
			formatAutomationDescription(t),
		)
	}
	_ = tw.Flush()
}

func printFolderAutomationList(app clibase.App, out []AutomationOutput) {
	for _, t := range out {
		id := t.ID
		if t.Enabled != nil && !*t.Enabled {
			id += " [disabled]"
		}
		line := fmt.Sprintf("%s\ton %s\t%s %s", id, strings.Join(t.On, ","), t.Action, automationActionSummary(t))
		if len(t.Paths) > 0 {
			line += "\tpaths " + strings.Join(t.Paths, ",")
		}
		if t.Action != "check" && len(t.Checks) > 0 {
			line += "\tchecks " + strings.Join(t.Checks, ",")
		}
		if t.Schedule != nil && strings.TrimSpace(t.Schedule.Cron) != "" {
			line += "\tschedule " + strings.TrimSpace(t.Schedule.Cron)
		}
		if inh := strings.TrimSpace(t.InheritedFrom); inh != "" {
			line += "\tinherited from " + clibase.FormatDepotPath(inh)
		}
		fmt.Fprintln(app.Stdout(), line)
	}
}

type RunMetricsOutput struct {
	SetupMs     int64  `json:"setup_ms,omitempty"`
	RunMs       int64  `json:"run_ms,omitempty"`
	ImageCached bool   `json:"image_cached,omitempty"`
	CacheHits   int32  `json:"cache_hits,omitempty"`
	CacheMisses int32  `json:"cache_misses,omitempty"`
	Runtime     string `json:"runtime,omitempty"`
}

type AutomationPipelineStepOutput struct {
	Index      int32  `json:"index"`
	ID         string `json:"id,omitempty"`
	Name       string `json:"name,omitempty"`
	Condition  string `json:"condition,omitempty"`
	Status     string `json:"status"`
	ChildRunID string `json:"child_run_id,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
	Action     string `json:"action,omitempty"`
}

type AutomationRunOutput struct {
	ID                 string                         `json:"id"`
	Automation         string                         `json:"automation"`
	Status             string                         `json:"status"`
	Event              string                         `json:"event"`
	EventID            string                         `json:"event_id"`
	Action             string                         `json:"action"`
	TriggeredBy        string                         `json:"triggered_by,omitempty"`
	TriggeredByKind    string                         `json:"triggered_by_kind,omitempty"`
	Inputs             map[string]string              `json:"inputs,omitempty"`
	Outputs            map[string]string              `json:"outputs,omitempty"`
	Changeset          string                         `json:"changeset,omitempty"`
	Attempt            int32                          `json:"attempt"`
	MaxAttempts        int32                          `json:"max_attempts"`
	Error              string                         `json:"error,omitempty"`
	QueueReason        string                         `json:"queue_reason,omitempty"`
	CreatedAt          string                         `json:"created_at"`
	StartedAt          string                         `json:"started_at,omitempty"`
	FinishedAt         string                         `json:"finished_at,omitempty"`
	Duration           string                         `json:"duration,omitempty"`
	DurationMs         int64                          `json:"duration_ms,omitempty"`
	QueueMs            int64                          `json:"queue_ms,omitempty"`
	Metrics            *RunMetricsOutput              `json:"metrics,omitempty"`
	Definition         string                         `json:"definition_commit,omitempty"`
	DetailsURL         string                         `json:"details_url,omitempty"`
	WebURL             string                         `json:"web_url,omitempty"`
	TemplateID         string                         `json:"template_id,omitempty"`
	TemplateCommitID   string                         `json:"template_commit_id,omitempty"`
	ParentRunID        string                         `json:"parent_run_id,omitempty"`
	StepIndex          int32                          `json:"step_index,omitempty"`
	StepID             string                         `json:"step_id,omitempty"`
	Steps              []AutomationRunOutput          `json:"steps,omitempty"`
	PipelineSteps      []AutomationPipelineStepOutput `json:"pipeline_steps,omitempty"`
	TargetSliceID      string                         `json:"target_slice_id,omitempty"`
	TargetSliceHandle  string                         `json:"target_slice_handle,omitempty"`
	TargetSliceVersion int64                          `json:"target_slice_version,omitempty"`
	CheckoutPrefixes   []string                       `json:"checkout_prefixes,omitempty"`
	CheckoutScopeHash  string                         `json:"checkout_scope_hash,omitempty"`
	PinnedCommitID     string                         `json:"pinned_commit_id,omitempty"`
}

func formatCompactDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	totalSec := int64(d.Round(time.Second) / time.Second)
	if totalSec < 60 {
		return fmt.Sprintf("%ds", totalSec)
	}
	hours := totalSec / 3600
	mins := (totalSec % 3600) / 60
	secs := totalSec % 60
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", hours, mins, secs)
	}
	return fmt.Sprintf("%dm%02ds", mins, secs)
}

func computeRunDuration(startedAt, createdAt, finishedAt, status string, now time.Time) (string, int64) {
	startStr := strings.TrimSpace(startedAt)
	if startStr == "" {
		startStr = strings.TrimSpace(createdAt)
	}
	if startStr == "" {
		return "", 0
	}
	start, err := time.Parse(time.RFC3339Nano, startStr)
	if err != nil {
		return "", 0
	}
	if finStr := strings.TrimSpace(finishedAt); finStr != "" {
		if end, err := time.Parse(time.RFC3339Nano, finStr); err == nil {
			d := end.Sub(start)
			if d < 0 {
				d = 0
			}
			return formatCompactDuration(d), d.Milliseconds()
		}
	}
	st := strings.ToLower(strings.TrimSpace(status))
	if st == "running" || st == "waiting" {
		d := now.Sub(start)
		if d < 0 {
			d = 0
		}
		return formatCompactDuration(d) + "...", d.Milliseconds()
	}
	return "", 0
}

func computeRunQueueMs(createdAt, startedAt string) int64 {
	cStr := strings.TrimSpace(createdAt)
	sStr := strings.TrimSpace(startedAt)
	if cStr == "" || sStr == "" {
		return 0
	}
	created, err := time.Parse(time.RFC3339Nano, cStr)
	if err != nil {
		return 0
	}
	started, err := time.Parse(time.RFC3339Nano, sStr)
	if err != nil {
		return 0
	}
	d := started.Sub(created)
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}

func runMetricsToOutput(m *corev1.RunMetrics) *RunMetricsOutput {
	if m == nil {
		return nil
	}
	if m.GetSetupMs() <= 0 && m.GetRunMs() <= 0 && !m.GetImageCached() && m.GetCacheHits() <= 0 && m.GetCacheMisses() <= 0 && strings.TrimSpace(m.GetRuntime()) == "" {
		return nil
	}
	return &RunMetricsOutput{
		SetupMs:     m.GetSetupMs(),
		RunMs:       m.GetRunMs(),
		ImageCached: m.GetImageCached(),
		CacheHits:   m.GetCacheHits(),
		CacheMisses: m.GetCacheMisses(),
		Runtime:     strings.TrimSpace(m.GetRuntime()),
	}
}

func formatRunMetricsSummary(m *RunMetricsOutput) string {
	if m == nil {
		return ""
	}
	var parts []string
	if m.SetupMs > 0 {
		parts = append(parts, "setup "+formatCompactDuration(time.Duration(m.SetupMs)*time.Millisecond))
	}
	if m.RunMs > 0 {
		parts = append(parts, "exec "+formatCompactDuration(time.Duration(m.RunMs)*time.Millisecond))
	}
	if total := m.CacheHits + m.CacheMisses; total > 0 {
		parts = append(parts, fmt.Sprintf("cache %d/%d warm", m.CacheHits, total))
	}
	if m.ImageCached {
		parts = append(parts, "image cached")
	}
	summary := strings.Join(parts, ", ")
	if m.Runtime != "" {
		if summary != "" {
			summary += " (" + m.Runtime + ")"
		} else {
			summary = m.Runtime
		}
	}
	return summary
}

func automationRunToOutput(run *corev1.AutomationRun) AutomationRunOutput {
	durStr, durMs := computeRunDuration(run.StartedAt, run.CreatedAt, run.FinishedAt, run.Status, time.Now().UTC())
	out := AutomationRunOutput{
		ID: run.Id, Automation: run.AutomationId, Status: run.Status, Event: run.EventKind, EventID: run.EventId, Action: run.Action,
		TriggeredBy: run.TriggeredBy, TriggeredByKind: run.TriggeredByKind, Inputs: run.Inputs, Outputs: run.Outputs,
		Changeset: model.ShortChangesetID(run.ChangesetId), Attempt: run.Attempt, MaxAttempts: run.MaxAttempts,
		Error: run.Error, QueueReason: run.GetQueueReason(), CreatedAt: run.CreatedAt, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
		Duration: durStr, DurationMs: durMs, QueueMs: computeRunQueueMs(run.CreatedAt, run.StartedAt),
		Metrics: runMetricsToOutput(run.GetMetrics()), Definition: run.DefinitionCommitId,
		DetailsURL: run.DetailsUrl, WebURL: runWebURL(run.GetId()), TemplateID: run.TemplateId, TemplateCommitID: run.TemplateCommitId,
		ParentRunID: run.ParentRunId, StepIndex: run.StepIndex, StepID: run.StepId,
		TargetSliceID: run.GetTargetSliceId(), TargetSliceHandle: run.GetTargetSliceHandle(),
		TargetSliceVersion: run.GetTargetSliceVersion(), CheckoutPrefixes: append([]string(nil), run.GetCheckoutPrefixes()...),
		CheckoutScopeHash: run.GetCheckoutScopeHash(), PinnedCommitID: run.GetPinnedCommitId(),
	}
	if len(run.GetPipelineSteps()) > 0 {
		out.PipelineSteps = make([]AutomationPipelineStepOutput, 0, len(run.GetPipelineSteps()))
		for _, ps := range run.GetPipelineSteps() {
			if ps == nil {
				continue
			}
			out.PipelineSteps = append(out.PipelineSteps, AutomationPipelineStepOutput{
				Index:      ps.GetIndex(),
				ID:         ps.GetId(),
				Name:       ps.GetName(),
				Condition:  ps.GetCondition(),
				Status:     ps.GetStatus(),
				ChildRunID: ps.GetChildRunId(),
				SkipReason: ps.GetSkipReason(),
				Action:     ps.GetAction(),
			})
		}
	}
	return out
}

type CheckRunDetailOutput struct {
	ID              string            `json:"id"`
	CheckName       string            `json:"check_name"`
	Status          string            `json:"status"`
	Changeset       string            `json:"changeset,omitempty"`
	ChangesetID     string            `json:"changeset_id,omitempty"`
	PatchsetID      string            `json:"patchset_id,omitempty"`
	Attempt         int32             `json:"attempt"`
	ExitCode        int32             `json:"exit_code,omitempty"`
	Summary         string            `json:"summary,omitempty"`
	Provenance      string            `json:"provenance,omitempty"`
	Daemon          string            `json:"daemon,omitempty"`
	DaemonID        string            `json:"daemon_id,omitempty"`
	AutomationRunID string            `json:"automation_run_id,omitempty"`
	CreatedAt       string            `json:"created_at,omitempty"`
	StartedAt       string            `json:"started_at,omitempty"`
	FinishedAt      string            `json:"finished_at,omitempty"`
	Duration        string            `json:"duration,omitempty"`
	DurationMs      int64             `json:"duration_ms,omitempty"`
	QueueMs         int64             `json:"queue_ms,omitempty"`
	Metrics         *RunMetricsOutput `json:"metrics,omitempty"`
	DetailsURL      string            `json:"details_url,omitempty"`
	WebURL          string            `json:"web_url,omitempty"`
}

func checkRunToDetailOutput(cr *corev1.CheckRun) CheckRunDetailOutput {
	durMs := cr.GetDurationMs()
	durStr := ""
	if durMs > 0 {
		durStr = formatCompactDuration(time.Duration(durMs) * time.Millisecond)
	} else {
		durStr, durMs = computeRunDuration(cr.GetStartedAt(), cr.GetCreatedAt(), cr.GetFinishedAt(), cr.GetStatus(), time.Now().UTC())
	}
	return CheckRunDetailOutput{
		ID:              cr.GetId(),
		CheckName:       cr.GetCheckName(),
		Status:          cr.GetStatus(),
		Changeset:       model.ShortChangesetID(cr.GetChangesetId()),
		ChangesetID:     cr.GetChangesetId(),
		PatchsetID:      cr.GetPatchsetId(),
		Attempt:         cr.GetAttempt(),
		ExitCode:        cr.GetExitCode(),
		Summary:         cr.GetSummary(),
		Provenance:      cr.GetProvenance(),
		Daemon:          cr.GetDaemonName(),
		DaemonID:        cr.GetDaemonId(),
		AutomationRunID: cr.GetAutomationRunId(),
		CreatedAt:       cr.GetCreatedAt(),
		StartedAt:       cr.GetStartedAt(),
		FinishedAt:      cr.GetFinishedAt(),
		Duration:        durStr,
		DurationMs:      durMs,
		QueueMs:         computeRunQueueMs(cr.GetCreatedAt(), cr.GetStartedAt()),
		Metrics:         runMetricsToOutput(cr.GetMetrics()),
		DetailsURL:      cr.GetDetailsUrl(),
		WebURL:          runWebURL(cr.GetId()),
	}
}

func formatKVMap(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, " ")
}

func printRunLogChunk(app clibase.App, l *corev1.AutomationRunLog) {
	if l.Stream == "stderr" {
		fmt.Fprint(app.Stderr(), l.Chunk)
	} else {
		fmt.Fprint(app.Stdout(), l.Chunk)
	}
}

func printAutomationRun(app clibase.App, opts clibase.Options, verb string, run *corev1.AutomationRun) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, automationRunToOutput(run))
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "%s run %s of %s\n", verb, run.Id, run.AutomationId)
		if webURL := runWebURL(run.Id); webURL != "" {
			fmt.Fprintf(app.Stdout(), "view:  %s\n", webURL)
		}
		if verb == "queued" {
			fmt.Fprintf(app.Stdout(), "watch: gs auto logs -f %s\n", run.Id)
		}
	}
	return nil
}

func printAutomationRunDetails(app clibase.App, out AutomationRunOutput) {
	fmt.Fprintf(app.Stdout(), "run: %s\nautomation: %s (%s)\nstatus: %s\n",
		out.ID, out.Automation, out.Action, out.Status)
	if out.QueueReason != "" {
		fmt.Fprintf(app.Stdout(), "queue_reason: %s\n", out.QueueReason)
	}
	fmt.Fprintf(app.Stdout(), "event: %s %s\nattempt: %d of %d\ncreated: %s\n",
		out.Event, out.EventID, out.Attempt, out.MaxAttempts, out.CreatedAt)
	if out.TemplateID != "" {
		tpl := out.TemplateID
		if out.TemplateCommitID != "" {
			tpl += " @" + out.TemplateCommitID
		}
		fmt.Fprintf(app.Stdout(), "template: %s\n", tpl)
	}
	if out.ParentRunID != "" {
		stepLabel := fmt.Sprintf("#%d", out.StepIndex)
		if out.StepID != "" {
			stepLabel += " " + out.StepID
		}
		fmt.Fprintf(app.Stdout(), "parent_run: %s (step %s)\n", out.ParentRunID, stepLabel)
	}
	if out.TriggeredBy != "" {
		actor := out.TriggeredBy
		if out.TriggeredByKind != "" {
			actor += " (" + out.TriggeredByKind + ")"
		}
		fmt.Fprintf(app.Stdout(), "triggered_by: %s\n", actor)
	}
	if len(out.Inputs) > 0 {
		fmt.Fprintf(app.Stdout(), "inputs: %s\n", formatKVMap(out.Inputs))
	}
	if len(out.Outputs) > 0 {
		fmt.Fprintf(app.Stdout(), "outputs: %s\n", formatKVMap(out.Outputs))
	}
	if out.Changeset != "" {
		fmt.Fprintf(app.Stdout(), "changeset: %s\n", out.Changeset)
	}
	if sliceLabel := clibase.FirstNonEmpty(out.TargetSliceHandle, out.TargetSliceID); sliceLabel != "" {
		if out.TargetSliceVersion > 0 {
			fmt.Fprintf(app.Stdout(), "target_slice: %s (v%d)\n", sliceLabel, out.TargetSliceVersion)
		} else {
			fmt.Fprintf(app.Stdout(), "target_slice: %s\n", sliceLabel)
		}
	}
	if out.PinnedCommitID != "" {
		fmt.Fprintf(app.Stdout(), "pinned_commit: %s\n", out.PinnedCommitID)
	}
	if out.StartedAt != "" {
		fmt.Fprintf(app.Stdout(), "started: %s\n", out.StartedAt)
	}
	if out.FinishedAt != "" {
		fmt.Fprintf(app.Stdout(), "finished: %s\n", out.FinishedAt)
	}
	if out.Duration != "" {
		fmt.Fprintf(app.Stdout(), "duration: %s\n", out.Duration)
	}
	if out.QueueMs > 0 {
		fmt.Fprintf(app.Stdout(), "queue: %s\n", formatCompactDuration(time.Duration(out.QueueMs)*time.Millisecond))
	}
	if summary := formatRunMetricsSummary(out.Metrics); summary != "" {
		fmt.Fprintf(app.Stdout(), "metrics: %s\n", summary)
	}
	if out.DetailsURL != "" {
		fmt.Fprintf(app.Stdout(), "details: %s\n", out.DetailsURL)
	}
	if out.Error != "" {
		fmt.Fprintf(app.Stdout(), "error: %s\n", out.Error)
	}
	if len(out.Steps) > 0 {
		fmt.Fprintln(app.Stdout(), "steps:")
		for i, st := range out.Steps {
			num := int(st.StepIndex)
			if num <= 0 {
				num = i + 1
			}
			name := st.StepID
			if name == "" {
				name = fmt.Sprintf("step_%d", num)
			}
			line := fmt.Sprintf("  %d. %s\t%s\t%s\t%s", num, name, st.Status, st.Action, st.ID)
			if st.Duration != "" {
				line += "\t" + st.Duration
			}
			if len(st.Outputs) > 0 {
				line += "\toutputs " + formatKVMap(st.Outputs)
			}
			if st.Error != "" {
				line += "\t" + oneLineSummary(st.Error)
			}
			fmt.Fprintln(app.Stdout(), line)
		}
	}
	if out.WebURL != "" {
		fmt.Fprintf(app.Stdout(), "view: %s\n", out.WebURL)
	}
	if out.ID != "" {
		fmt.Fprintf(app.Stdout(), "logs: gs auto logs %s\n", out.ID)
	}
}

func printCheckRunDetails(app clibase.App, out CheckRunDetailOutput) {
	fmt.Fprintf(app.Stdout(), "run: %s\ncheck: %s\nstatus: %s\n",
		out.ID, out.CheckName, out.Status)
	if out.Attempt > 0 {
		fmt.Fprintf(app.Stdout(), "attempt: %d\n", out.Attempt)
	}
	if out.Changeset != "" {
		fmt.Fprintf(app.Stdout(), "changeset: %s\n", out.Changeset)
	}
	if out.PatchsetID != "" {
		fmt.Fprintf(app.Stdout(), "patchset: %s\n", out.PatchsetID)
	}
	if out.AutomationRunID != "" {
		fmt.Fprintf(app.Stdout(), "automation_run: %s\n", out.AutomationRunID)
	}
	if out.Provenance != "" {
		fmt.Fprintf(app.Stdout(), "provenance: %s\n", out.Provenance)
	}
	if daemon := clibase.FirstNonEmpty(out.Daemon, out.DaemonID); daemon != "" {
		fmt.Fprintf(app.Stdout(), "daemon: %s\n", daemon)
	}
	if out.CreatedAt != "" {
		fmt.Fprintf(app.Stdout(), "created: %s\n", out.CreatedAt)
	}
	if out.StartedAt != "" {
		fmt.Fprintf(app.Stdout(), "started: %s\n", out.StartedAt)
	}
	if out.FinishedAt != "" {
		fmt.Fprintf(app.Stdout(), "finished: %s\n", out.FinishedAt)
	}
	if out.Duration != "" {
		fmt.Fprintf(app.Stdout(), "duration: %s\n", out.Duration)
	}
	if out.QueueMs > 0 {
		fmt.Fprintf(app.Stdout(), "queue: %s\n", formatCompactDuration(time.Duration(out.QueueMs)*time.Millisecond))
	}
	if out.ExitCode != 0 {
		fmt.Fprintf(app.Stdout(), "exit_code: %d\n", out.ExitCode)
	}
	if summary := formatRunMetricsSummary(out.Metrics); summary != "" {
		fmt.Fprintf(app.Stdout(), "metrics: %s\n", summary)
	}
	if out.Summary != "" {
		fmt.Fprintf(app.Stdout(), "summary: %s\n", out.Summary)
	}
	if out.DetailsURL != "" {
		fmt.Fprintf(app.Stdout(), "details: %s\n", out.DetailsURL)
	}
	if out.WebURL != "" {
		fmt.Fprintf(app.Stdout(), "view: %s\n", out.WebURL)
	}
	if out.ID != "" {
		fmt.Fprintf(app.Stdout(), "logs: gs auto logs %s\n", out.ID)
	}
}

func printAutomationTemplateInspect(app clibase.App, resp *corev1.InspectAutomationTemplateResponse, tpl AutomationOutput) {
	fmt.Fprintf(app.Stdout(), "template: %s\nresolved_ref: %s\ncommit: %s\nfolder: %s\naction: %s",
		tpl.ID, resp.GetResolvedRef(), resp.GetCommitId(), resp.GetFolder(), tpl.Action)
	if summary := automationActionSummary(tpl); summary != "" {
		fmt.Fprintf(app.Stdout(), " (%s)", summary)
	}
	fmt.Fprintln(app.Stdout())
	if tpl.Description != "" {
		fmt.Fprintf(app.Stdout(), "description: %s\n", tpl.Description)
	}
	if tpl.Egress != "" {
		fmt.Fprintf(app.Stdout(), "egress: %s\n", tpl.Egress)
	}
	if len(tpl.Secrets) > 0 {
		fmt.Fprintf(app.Stdout(), "secrets: %s\n", strings.Join(tpl.Secrets, ", "))
	}
	if len(tpl.Reveal) > 0 {
		fmt.Fprintf(app.Stdout(), "reveal: %s\n", strings.Join(tpl.Reveal, ", "))
	}
	if len(tpl.Network) > 0 {
		fmt.Fprintf(app.Stdout(), "network: %s\n", strings.Join(tpl.Network, ", "))
	}
	if len(tpl.Inputs) > 0 {
		fmt.Fprintln(app.Stdout(), "inputs:")
		for _, in := range tpl.Inputs {
			req := "optional"
			if in.Required {
				req = "required"
			}
			line := fmt.Sprintf("  %s (%s, %s", in.Name, in.Type, req)
			if in.Default != "" {
				line += ", default=" + in.Default
			}
			if len(in.Options) > 0 {
				line += ", options=" + strings.Join(in.Options, "|")
			}
			line += ")"
			if in.Description != "" {
				line += " — " + in.Description
			}
			fmt.Fprintln(app.Stdout(), line)
		}
	}
	if len(resp.GetAvailableTags()) > 0 {
		fmt.Fprintf(app.Stdout(), "tags: %s\n", strings.Join(resp.GetAvailableTags(), ", "))
	}
}

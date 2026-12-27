package automations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// scheduleEventData is stored in webhook_events.data for schedule events.
type scheduleEventData struct {
	Account      string `json:"account"`
	Folder       string `json:"folder"`
	AutomationID string `json:"automation_id"`
	Cron         string `json:"cron"`
	Timezone     string `json:"timezone"`
	ScheduledAt  string `json:"scheduled_at"`
	ScheduleGen  int64  `json:"schedule_gen,omitempty"`
}

// inboundWebhookEventData is stored in webhook_events.data for webhook events.
type inboundWebhookEventData struct {
	Account      string            `json:"account"`
	Folder       string            `json:"folder"`
	AutomationID string            `json:"automation_id"`
	DeliveryID   string            `json:"delivery_id,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Body         string            `json:"body,omitempty"`
	JSON         any               `json:"json,omitempty"`
}

// SyncFolderTriggersAtTree syncs the atomic folder catalog projection
// (automation_definitions, triggers, checks, problems, schedules, and inbound
// webhooks) for one folder against treeID/commitID.
func (e *Engine) SyncFolderTriggersAtTree(ctx context.Context, account, folder, treeID, commitID string) error {
	return e.syncFolderTriggers(ctx, account, folder, treeID, commitID, "")
}

// SyncFolderTriggersAtTreeRef is like SyncFolderTriggersAtTree and records
// sourceRef on projected automation_definitions rows.
func (e *Engine) SyncFolderTriggersAtTreeRef(ctx context.Context, account, folder, treeID, commitID, sourceRef string) error {
	return e.syncFolderTriggers(ctx, account, folder, treeID, commitID, sourceRef)
}

// HasChangesetTrigger reports whether on includes any open-changeset event
// capable of producing check results before submit.
func HasChangesetTrigger(on []string) bool {
	for _, ev := range on {
		switch ev {
		case EventChangesetCreated, EventChangesetUpdated, EventChangesetApproved, EventChangesetMirrored, EventCheckRunCompleted:
			return true
		}
	}
	return false
}

// IsCheckProducer reports whether a produces CI checks (either declaring
// checks:, originating from checks:, or running a changeset-triggered
// containerized bash check).
func IsCheckProducer(a Automation) bool {
	if len(a.Checks) > 0 || a.SourceOrigin == SourceOriginChecks {
		return true
	}
	return a.Action.Bash != nil && a.Action.Bash.UsesDaemonContainer() && HasChangesetTrigger(a.On)
}

// CollectRunsOn returns the deduplicated, sorted list of self-hosted runner
// targets declared across a's action and any pipeline steps.
func CollectRunsOn(a Automation) []string {
	seen := map[string]struct{}{}
	add := func(targets []string) {
		for _, t := range targets {
			t = strings.TrimSpace(t)
			if t != "" {
				seen[t] = struct{}{}
			}
		}
	}
	if a.Action.Bash != nil {
		add(a.Action.Bash.RunsOn)
	}
	if a.Action.Agent != nil {
		add(a.Action.Agent.RunsOn)
	}
	if a.Action.Uses != nil {
		add(a.Action.Uses.RunsOn)
	}
	for _, step := range a.Action.Steps {
		if step.Action.Bash != nil {
			add(step.Action.Bash.RunsOn)
		}
		if step.Action.Agent != nil {
			add(step.Action.Agent.RunsOn)
		}
		if step.Action.Uses != nil {
			add(step.Action.Uses.RunsOn)
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func automationConfigHash(a Automation, configFile string) string {
	raw, err := json.Marshal(struct {
		ConfigFile string     `json:"config_file"`
		Automation Automation `json:"automation"`
	}{
		ConfigFile: configFile,
		Automation: a,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// syncFolderTriggers atomically projects one folder's workflow catalog,
// triggers, checks, problems, schedules, and inbound webhooks whenever its
// .gitslice/config.yaml, .gitslice/automations/*.yaml, or
// .gitslice/workflows/*.yaml changes on a landed commit.
func (e *Engine) syncFolderTriggers(ctx context.Context, account, folder, treeID, commitID, sourceRef string) error {
	if e.opts.Tree == nil || e.stores.Automations == nil || account == "" || folder == "" {
		return nil
	}
	folder = strings.TrimRight(strings.TrimSpace(folder), "/")
	parsed, file, fileByName, problems, found, hasFolderDockerfile, err := readFolderFile(ctx, e.opts.Tree, treeID, folder)
	if err != nil {
		return fmt.Errorf("read %s for trigger sync: %w", folder, err)
	}
	if !found {
		if perr := e.stores.Automations.ReplaceFolderAutomationProjection(ctx, storage.FolderAutomationProjection{
			Account: account,
			Folder:  folder,
		}); perr != nil {
			return fmt.Errorf("clear folder automation projection for %s: %w", folder, perr)
		}
		return nil
	}

	proj := storage.FolderAutomationProjection{
		Account: account,
		Folder:  folder,
	}
	for _, prob := range problems {
		proj.Problems = append(proj.Problems, storage.AutomationDefinitionProblem{
			Account:          account,
			ProblemKey:       storage.AutomationProblemKey(folder, prob.File, prob.Name, prob.Message),
			Folder:           folder,
			ConfigFile:       prob.File,
			Name:             prob.Name,
			Message:          prob.Message,
			DefinitionCommit: commitID,
		})
	}
	if parsed == nil {
		// Deterministic parse error: fail closed (empty definitions/schedules/webhooks)
		// while persisting problems so stale schedules/webhooks never stay active.
		if len(problems) > 0 {
			slog.WarnContext(ctx, "failing closed on invalid automations config during trigger sync", "file", file, "error", problems[0].Message)
		}
		if perr := e.stores.Automations.ReplaceFolderAutomationProjection(ctx, proj); perr != nil {
			return fmt.Errorf("replace failed folder automation projection for %s: %w", folder, perr)
		}
		return nil
	}

	root := "/" + strings.Trim(account, "/")
	now := time.Now().UTC()
	for _, name := range sortedNames(parsed.Automations) {
		t := parsed.Automations[name]
		automationspec.ApplyFolderDockerfileDefault(&t, hasFolderDockerfile)
		id := ID(root, folder, name)
		cfgFile := fileByName[name]
		if cfgFile == "" {
			cfgFile = file
		}

		var checkRows []storage.AutomationDefinitionCheck
		switch {
		case len(t.Checks) > 0:
			for _, localCheck := range t.Checks {
				checkRows = append(checkRows, storage.AutomationDefinitionCheck{
					Account:      account,
					AutomationID: id,
					Folder:       folder,
					CheckName:    CheckID(id, localCheck),
					Required:     t.Required,
				})
			}
		case t.Action.Bash != nil && t.Action.Bash.UsesDaemonContainer() && HasChangesetTrigger(t.On):
			checkRows = append(checkRows, storage.AutomationDefinitionCheck{
				Account:      account,
				AutomationID: id,
				Folder:       folder,
				CheckName:    id,
				Required:     t.Required,
			})
		}

		isCheckProducer := IsCheckProducer(t)
		hasManual := contains(t.On, EventManual)
		hasSchedule := t.Schedule != nil && contains(t.On, EventSchedule)
		cronExpr := ""
		timezone := ""
		if t.Schedule != nil {
			cronExpr = t.Schedule.Cron
			timezone = t.Schedule.Timezone
		}
		filterJSON := "{}"
		if t.Filter != nil {
			if raw, merr := json.Marshal(t.Filter); merr == nil && len(raw) > 0 {
				filterJSON = string(raw)
			}
		}

		targetSliceID := ""
		targetSliceHandle := strings.TrimSpace(t.Slice)
		var targetSliceVersion int64
		bindingStatus := storage.BindingStatusNone
		if targetSliceHandle != "" {
			bindingStatus = storage.BindingStatusUnresolved
			if acct, slug, ok := model.SplitSliceHandle(targetSliceHandle); ok {
				if !strings.EqualFold(acct, account) {
					bindingStatus = storage.BindingStatusInvalid
				} else if e.stores.Slices != nil {
					sl, serr := e.stores.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slug})
					if serr == nil && sl != nil {
						targetSliceID = sl.GetId()
						targetSliceVersion = sl.GetDefinition().GetVersion()
						bindingStatus = storage.BindingStatusResolved
					} else if serr != nil && !errors.Is(serr, storage.ErrNotFound) {
						return fmt.Errorf("resolve target slice %s for %s: %w", targetSliceHandle, id, serr)
					}
				}
			} else {
				bindingStatus = storage.BindingStatusInvalid
			}
		}

		origin := t.SourceOrigin
		if origin == "" {
			origin = SourceOriginAutomations
		}
		triggers := append([]string(nil), t.On...)
		sort.Strings(triggers)

		proj.Definitions = append(proj.Definitions, storage.AutomationDefinitionRecord{
			Account:            account,
			AutomationID:       id,
			Name:               name,
			Folder:             folder,
			ConfigFile:         cfgFile,
			SourceOrigin:       origin,
			DisplayName:        t.DisplayName,
			Description:        t.Description,
			TargetSliceID:      targetSliceID,
			TargetSliceHandle:  targetSliceHandle,
			TargetSliceVersion: targetSliceVersion,
			BindingStatus:      bindingStatus,
			ActionKind:         t.Action.Kind,
			RunsOn:             CollectRunsOn(t),
			FilterJSON:         filterJSON,
			Paths:              append([]string(nil), t.Paths...),
			Refs:               append([]string(nil), t.Refs...),
			Concurrency:        t.Concurrency,
			TimeoutMs:          t.Timeout.Milliseconds(),
			Retry:              t.Retry,
			HasInputs:          len(t.Inputs) > 0,
			HasManual:          hasManual,
			HasSchedule:        hasSchedule,
			IsCheckProducer:    isCheckProducer,
			IsRequired:         t.Required,
			CronExpr:           cronExpr,
			Timezone:           timezone,
			Enabled:            t.IsEnabled(),
			SourceRef:          sourceRef,
			DefinitionCommit:   commitID,
			ConfigHash:         automationConfigHash(t, cfgFile),
			Triggers:           triggers,
			Checks:             checkRows,
		})

		if !t.IsEnabled() {
			continue
		}
		if hasSchedule {
			nextFire, ferr := NextScheduleFire(*t.Schedule, now)
			if ferr != nil {
				slog.WarnContext(ctx, "compute schedule next fire", "automation", id, "cron", t.Schedule.Cron, "error", ferr)
			} else {
				proj.Schedules = append(proj.Schedules, storage.AutomationSchedule{
					Account:            account,
					Folder:             folder,
					AutomationID:       id,
					CronExpr:           t.Schedule.Cron,
					Timezone:           t.Schedule.Timezone,
					NextFireAt:         nextFire,
					DefinitionCommitID: commitID,
				})
			}
		}
		if t.Webhook != nil && contains(t.On, EventInboundWebhook) {
			proj.Webhooks = append(proj.Webhooks, storage.InboundWebhook{
				Account:            account,
				Folder:             folder,
				AutomationID:       id,
				SecretName:         t.Webhook.Secret,
				SignatureHeader:    t.Webhook.SignatureHeader,
				SignatureScheme:    t.Webhook.SignatureScheme,
				DefinitionCommitID: commitID,
			})
		}
	}
	if err := e.stores.Automations.ReplaceFolderAutomationProjection(ctx, proj); err != nil {
		return fmt.Errorf("replace folder automation projection for %s: %w", folder, err)
	}
	return nil
}

// TickSchedules transactionally claims due cron schedules, atomically appends
// their durable EventSchedule records with deterministic fire identities on
// each account's authoritative target ref, and nudges the event dispatcher.
func (e *Engine) TickSchedules(ctx context.Context) int {
	if e == nil || e.stores.Automations == nil {
		return 0
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	nextFireFn := func(sc storage.AutomationSchedule) (time.Time, error) {
		return NextScheduleFire(ScheduleSpec{Cron: sc.CronExpr, Timezone: sc.Timezone}, now)
	}
	buildEventFn := func(bctx context.Context, sc storage.AutomationSchedule) (*storage.Event, error) {
		targetRef, err := storage.ResolveAccountTargetRef(bctx, e.stores.Auth, sc.Account)
		if err != nil {
			slog.WarnContext(bctx, "resolve account target ref for schedule", "account", sc.Account, "automation", sc.AutomationID, "error", err)
			return nil, err
		}
		if strings.TrimSpace(targetRef) == "" {
			return nil, fmt.Errorf("empty target ref for account %s", sc.Account)
		}
		gen := sc.ScheduleGen
		if gen <= 0 {
			gen = 1
		}
		scheduledAt := sc.NextFireAt.UTC().Truncate(time.Microsecond)
		raw, err := json.Marshal(scheduleEventData{
			Account:      sc.Account,
			Folder:       sc.Folder,
			AutomationID: sc.AutomationID,
			Cron:         sc.CronExpr,
			Timezone:     sc.Timezone,
			ScheduledAt:  scheduledAt.Format(time.RFC3339),
			ScheduleGen:  gen,
		})
		if err != nil {
			return nil, err
		}
		return &storage.Event{
			ID:             storage.ScheduleFireEventID(sc.Account, sc.AutomationID, gen, sc.CronExpr, sc.Timezone, scheduledAt),
			Kind:           storage.EventSchedule,
			TargetRef:      targetRef,
			ActorSubjectID: "system:schedule",
			Data:           string(raw),
		}, nil
	}
	emitted, err := e.stores.Automations.ClaimDueSchedulesWithEvents(ctx, now, dueBatch, nextFireFn, buildEventFn)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "claim due schedules", "error", err)
		}
		return 0
	}
	if len(emitted) == 0 {
		return 0
	}
	if e.nudgeDispatcher != nil {
		e.nudgeDispatcher()
	} else if e.emitEvent != nil {
		for _, ev := range emitted {
			if err := e.emitEvent(ctx, ev); err != nil {
				slog.WarnContext(ctx, "notify schedule event", "automation_event", ev.ID, "error", err)
			}
		}
	}
	return len(emitted)
}

// ErrEventEmitterNotConfigured is returned by RecordEvent when the automation
// engine has no event emitter wired.
var ErrEventEmitterNotConfigured = errors.New("event emitter is not configured")

// RecordEvent records an event via the engine's configured event emitter.
func (e *Engine) RecordEvent(ctx context.Context, ev storage.Event) error {
	if e == nil || e.emitEvent == nil {
		return ErrEventEmitterNotConfigured
	}
	return e.emitEvent(ctx, ev)
}

// renderConcurrencyGroup expands {{event.*}} placeholders in a concurrency
// group template against the event payload and sanitizes the result.
func renderConcurrencyGroup(tmpl string, payload map[string]any) string {
	tmpl = strings.TrimSpace(tmpl)
	if tmpl == "" || !strings.Contains(tmpl, "{{") {
		return tmpl
	}
	var out strings.Builder
	rest := tmpl
	for {
		start := strings.Index(rest, "{{")
		if start < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:start])
		end := strings.Index(rest[start+2:], "}}")
		if end < 0 {
			out.WriteString(rest[start:])
			break
		}
		expr := strings.TrimSpace(rest[start+2 : start+2+end])
		if val, ok := lookupEventExpr(expr, payload); ok && val != "" {
			out.WriteString(sanitizeGroupSegment(val))
		}
		rest = rest[start+2+end+2:]
	}
	rendered := strings.Trim(out.String(), "-_.")
	if len(rendered) > 96 {
		rendered = rendered[:96]
	}
	return rendered
}

func lookupEventExpr(expr string, payload map[string]any) (string, bool) {
	path, ok := strings.CutPrefix(expr, "event.")
	if !ok || path == "" || payload == nil {
		return "", false
	}
	var cur any = payload
	for _, part := range strings.Split(path, ".") {
		m, isMap := cur.(map[string]any)
		if !isMap {
			return "", false
		}
		val, exists := m[part]
		if !exists || val == nil {
			return "", false
		}
		cur = val
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v)), true
		}
		return fmt.Sprintf("%v", v), true
	case int64:
		return fmt.Sprintf("%d", v), true
	case int:
		return fmt.Sprintf("%d", v), true
	case bool:
		return fmt.Sprintf("%t", v), true
	default:
		return fmt.Sprintf("%v", v), true
	}
}

func sanitizeGroupSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

package automations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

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

// SyncFolderTriggersAtTree syncs automation_schedules and inbound_webhooks for
// one folder against treeID/commitID, returning any storage or tree read error
// so callers (such as the commit-watermark FileProjector runner) can retry
// without advancing their checkpoint.
func (e *Engine) SyncFolderTriggersAtTree(ctx context.Context, account, folder, treeID, commitID string) error {
	return e.syncFolderTriggers(ctx, account, folder, treeID, commitID)
}

// syncFolderTriggers syncs automation_schedules and inbound_webhooks for one
// folder whenever its .gitslice/config.yaml, .gitslice/automations/*.yaml, or
// legacy .gitslice/automations.yaml changes on a landed commit.
func (e *Engine) syncFolderTriggers(ctx context.Context, account, folder, treeID, commitID string) error {
	if e.opts.Tree == nil || e.stores.Automations == nil || account == "" || folder == "" {
		return nil
	}
	parsed, file, _, problems, found, err := readFolderFile(ctx, e.opts.Tree, treeID, folder)
	if err != nil {
		return fmt.Errorf("read %s for trigger sync: %w", folder, err)
	}
	if !found {
		if serr := e.stores.Automations.SyncFolderSchedules(ctx, account, folder, nil); serr != nil {
			return fmt.Errorf("clear folder schedules for %s: %w", folder, serr)
		}
		if werr := e.stores.Automations.SyncFolderInboundWebhooks(ctx, account, folder, nil); werr != nil {
			return fmt.Errorf("clear folder inbound webhooks for %s: %w", folder, werr)
		}
		return nil
	}
	if parsed == nil {
		// Invalid landed YAML is deterministic and cannot succeed on retry;
		// log and skip rather than blocking the projector checkpoint forever.
		if len(problems) > 0 {
			slog.WarnContext(ctx, "skipping invalid automations config during trigger sync", "file", file, "error", problems[0].Message)
		}
		return nil
	}
	root := "/" + strings.Trim(account, "/")
	now := time.Now().UTC()
	var schedules []storage.AutomationSchedule
	var webhooks []storage.InboundWebhook
	for _, name := range sortedNames(parsed.Automations) {
		t := parsed.Automations[name]
		if !t.IsEnabled() {
			continue
		}
		id := ID(root, folder, name)
		if t.Schedule != nil && contains(t.On, EventSchedule) {
			nextFire, ferr := NextScheduleFire(*t.Schedule, now)
			if ferr != nil {
				slog.WarnContext(ctx, "compute schedule next fire", "automation", id, "cron", t.Schedule.Cron, "error", ferr)
			} else {
				schedules = append(schedules, storage.AutomationSchedule{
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
			webhooks = append(webhooks, storage.InboundWebhook{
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
	if err := e.stores.Automations.SyncFolderSchedules(ctx, account, folder, schedules); err != nil {
		return fmt.Errorf("sync folder schedules for %s: %w", folder, err)
	}
	if err := e.stores.Automations.SyncFolderInboundWebhooks(ctx, account, folder, webhooks); err != nil {
		return fmt.Errorf("sync folder inbound webhooks for %s: %w", folder, err)
	}
	return nil
}

// TickSchedules claims any due cron schedules and emits EventSchedule events.
func (e *Engine) TickSchedules(ctx context.Context) int {
	if e.stores.Automations == nil {
		return 0
	}
	now := time.Now().UTC()
	due, err := e.stores.Automations.ClaimDueSchedules(ctx, now, dueBatch, func(sc storage.AutomationSchedule) (time.Time, error) {
		return NextScheduleFire(ScheduleSpec{Cron: sc.CronExpr, Timezone: sc.Timezone}, now)
	})
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "claim due schedules", "error", err)
		}
		return 0
	}
	if len(due) == 0 {
		return 0
	}
	fired := 0
	for _, sc := range due {
		raw, err := json.Marshal(scheduleEventData{
			Account:      sc.Account,
			Folder:       sc.Folder,
			AutomationID: sc.AutomationID,
			Cron:         sc.CronExpr,
			Timezone:     sc.Timezone,
			ScheduledAt:  sc.NextFireAt.UTC().Format(time.RFC3339),
		})
		if err != nil {
			continue
		}
		ev := storage.Event{
			Kind:           storage.EventSchedule,
			TargetRef:      DefaultRef,
			ActorSubjectID: "system:schedule",
			Data:           string(raw),
		}
		if e.emitEvent != nil {
			if err := e.emitEvent(ctx, ev); err != nil {
				slog.Warn("record schedule event", "automation", sc.AutomationID, "error", err)
			} else {
				fired++
			}
		}
	}
	return fired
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

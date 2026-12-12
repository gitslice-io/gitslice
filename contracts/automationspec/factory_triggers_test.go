package automationspec

import (
	"strings"
	"testing"
	"time"
)

func TestParseCronAndNextFire(t *testing.T) {
	c, err := ParseCron("0 9 * * 1-5")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	if err := c.ValidateMinInterval(15 * time.Minute); err != nil {
		t.Fatalf("ValidateMinInterval: %v", err)
	}
	// 2026-12-11 is Friday; after 09:00 UTC next weekday 09:00 is Monday 2026-12-14.
	fri := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	next, err := c.Next(fri, time.UTC)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	want := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("Next(%v) = %v, want %v", fri, next, want)
	}

	// Sub-15-minute cron must be rejected.
	fast, err := ParseCron("*/5 * * * *")
	if err != nil {
		t.Fatalf("ParseCron fast: %v", err)
	}
	if err := fast.ValidateMinInterval(15 * time.Minute); err == nil {
		t.Fatal("expected error for */5 cron faster than 15m")
	}

	ok15, err := ParseCron("*/15 * * * *")
	if err != nil {
		t.Fatalf("ParseCron 15m: %v", err)
	}
	if err := ok15.ValidateMinInterval(15 * time.Minute); err != nil {
		t.Fatalf("*/15 should pass 15m minimum: %v", err)
	}
}

func TestParseFactoryTriggersYAML(t *testing.T) {
	raw := []byte(`
version: 1
automations:
  triage-bugs:
    on: [issue.labeled, issue.created]
    filter:
      labels: [auto-fix, Bug]
      slices: ["gitslice:gitslice"]
      actor_roles: [admin, writer]
    concurrency_group: "issue-{{event.issue.number}}"
    action:
      worker: scripts/triage.js
  daily-report:
    on: [schedule]
    schedule:
      cron: "0 9 * * 1-5"
      timezone: "America/Los_Angeles"
    action:
      worker: scripts/report.js
  stripe-hook:
    on: [webhook]
    webhook:
      secret: STRIPE_WEBHOOK_SECRET
      signature_scheme: stripe-v1
    action:
      worker: scripts/stripe.js
`)
	file, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}
	triage := file.Automations["triage-bugs"]
	if triage.Filter == nil || len(triage.Filter.Labels) != 2 || triage.Filter.Labels[0] != "auto-fix" || triage.Filter.Labels[1] != "bug" {
		t.Fatalf("unexpected filter: %+v", triage.Filter)
	}
	if len(triage.Filter.Slices) != 1 || triage.Filter.Slices[0] != "gitslice/gitslice" {
		t.Fatalf("unexpected slices filter: %+v", triage.Filter.Slices)
	}
	if triage.ConcurrencyGroup != "issue-{{event.issue.number}}" {
		t.Fatalf("concurrency_group = %q", triage.ConcurrencyGroup)
	}
	daily := file.Automations["daily-report"]
	if daily.Schedule == nil || daily.Schedule.Cron != "0 9 * * 1-5" || daily.Schedule.Timezone != "America/Los_Angeles" {
		t.Fatalf("unexpected schedule: %+v", daily.Schedule)
	}
	hook := file.Automations["stripe-hook"]
	if hook.Webhook == nil || hook.Webhook.Secret != "STRIPE_WEBHOOK_SECRET" || hook.Webhook.SignatureHeader != "Stripe-Signature" {
		t.Fatalf("unexpected webhook: %+v", hook.Webhook)
	}

	// Reject fast schedule.
	_, err = Parse([]byte(`
version: 1
automations:
  too-fast:
    on: [schedule]
    schedule:
      cron: "* * * * *"
    action:
      worker: scripts/x.js
`))
	if err == nil || !strings.Contains(err.Error(), "minimum allowed interval") {
		t.Fatalf("expected min-interval error, got %v", err)
	}
}

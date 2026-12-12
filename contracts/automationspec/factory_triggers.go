package automationspec

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// EventFilter restricts which issue / slice / actor events fire an automation.
type EventFilter struct {
	// Labels matches when the event's added or current issue labels include at
	// least one listed label (case-insensitive).
	Labels []string `json:"labels,omitempty"`
	// Slices restricts execution to specific slices ("account/slice" or
	// "account:slice", case-insensitive).
	Slices []string `json:"slices,omitempty"`
	// ActorRoles restricts execution to events triggered by actors with one of
	// these roles ("admin", "writer", "contributor", "reader").
	ActorRoles []string `json:"actor_roles,omitempty"`
}

// ScheduleSpec configures a 5-field cron schedule (minute hour dom month dow)
// evaluated in Timezone (default UTC). Consecutive runs must be >= 15 minutes apart.
type ScheduleSpec struct {
	Cron     string `json:"cron"`
	Timezone string `json:"timezone,omitempty"`
}

// InboundWebhookSpec configures an authenticated inbound HTTP webhook route
// (/inbound-webhooks/<account>/<automation_id>) that records a webhook event.
type InboundWebhookSpec struct {
	// Secret names a folder secret used to verify incoming requests (required
	// unless SignatureScheme is "none").
	Secret string `json:"secret,omitempty"`
	// SignatureHeader is the HTTP request header carrying the signature or
	// bearer token (defaults by scheme: X-Hub-Signature-256, Stripe-Signature,
	// X-Gitslice-Signature-256, or Authorization).
	SignatureHeader string `json:"signature_header,omitempty"`
	// SignatureScheme is "hmac-sha256" (default), "github-sha256", "stripe-v1",
	// or "bearer".
	SignatureScheme string `json:"signature_scheme,omitempty"`
}

const (
	WebhookSchemeHMACSHA256   = "hmac-sha256"
	WebhookSchemeGitHubSHA256 = "github-sha256"
	WebhookSchemeStripeV1     = "stripe-v1"
	WebhookSchemeBearer       = "bearer"
)

type rawEventFilter struct {
	Labels     []string `yaml:"labels"`
	Slices     []string `yaml:"slices"`
	ActorRoles []string `yaml:"actor_roles"`
}

type rawScheduleSpec struct {
	Cron     string `yaml:"cron"`
	Timezone string `yaml:"timezone"`
}

type rawInboundWebhookSpec struct {
	Secret          string `yaml:"secret"`
	SignatureHeader string `yaml:"signature_header"`
	SignatureScheme string `yaml:"signature_scheme"`
}

// IsIssueEvent reports whether kind is an issue.* automation event.
func IsIssueEvent(kind string) bool {
	switch kind {
	case EventIssueCreated, EventIssueUpdated, EventIssueCommented,
		EventIssueLabeled, EventIssueAssigned, EventIssueClosed, EventIssueReopened:
		return true
	default:
		return false
	}
}

// IsNonFileEvent reports whether kind does not carry file changes and fires on
// matching folder spines directly.
func IsNonFileEvent(kind string) bool {
	return kind == EventTagCreated || kind == EventSchedule || kind == EventInboundWebhook || IsIssueEvent(kind)
}

var (
	groupTemplatePattern = regexp.MustCompile(`^[A-Za-z0-9._\-{}]+$`)
	validActorRoles      = map[string]bool{
		"admin": true, "writer": true, "contributor": true, "reader": true,
	}
)

func validConcurrencyGroupSpec(group string) bool {
	if len(group) == 0 || len(group) > 96 {
		return false
	}
	if !strings.Contains(group, "{{") {
		return groupNamePattern.MatchString(group)
	}
	// Validate placeholders like {{event.issue.number}} while keeping static
	// characters constrained to safe group-name characters.
	cleaned := strings.ReplaceAll(group, " ", "")
	if !groupTemplatePattern.MatchString(cleaned) {
		return false
	}
	// Ensure braces are balanced and non-empty.
	rest := cleaned
	for {
		start := strings.Index(rest, "{{")
		if start < 0 {
			return !strings.Contains(rest, "}}")
		}
		end := strings.Index(rest[start+2:], "}}")
		if end <= 0 {
			return false
		}
		expr := rest[start+2 : start+2+end]
		if !strings.HasPrefix(expr, "event.") {
			return false
		}
		rest = rest[start+2+end+2:]
	}
}

func parseEventFilter(raw *rawEventFilter) (*EventFilter, error) {
	if raw == nil {
		return nil, nil
	}
	out := &EventFilter{}
	for _, l := range raw.Labels {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		out.Labels = appendUnique(out.Labels, strings.ToLower(l))
	}
	for _, s := range raw.Slices {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		norm := strings.ToLower(strings.ReplaceAll(s, ":", "/"))
		parts := strings.Split(norm, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("filter.slices entry %q must be account/slice", s)
		}
		out.Slices = appendUnique(out.Slices, norm)
	}
	for _, role := range raw.ActorRoles {
		r := strings.ToLower(strings.TrimSpace(role))
		if !validActorRoles[r] {
			return nil, fmt.Errorf("filter.actor_roles entry %q must be admin, writer, contributor, or reader", role)
		}
		out.ActorRoles = appendUnique(out.ActorRoles, r)
	}
	if len(out.Labels) == 0 && len(out.Slices) == 0 && len(out.ActorRoles) == 0 {
		return nil, nil
	}
	return out, nil
}

func parseScheduleSpec(raw *rawScheduleSpec, on []string) (*ScheduleSpec, error) {
	if raw == nil {
		if contains(on, EventSchedule) {
			return nil, fmt.Errorf("on: [schedule] requires a schedule block with cron")
		}
		return nil, nil
	}
	if !contains(on, EventSchedule) {
		return nil, fmt.Errorf("schedule requires schedule in on")
	}
	expr := strings.TrimSpace(raw.Cron)
	if expr == "" {
		return nil, fmt.Errorf("schedule.cron is required")
	}
	tz := strings.TrimSpace(raw.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("schedule.timezone %q: %w", tz, err)
	}
	parsed, err := ParseCron(expr)
	if err != nil {
		return nil, fmt.Errorf("schedule.cron %q: %w", expr, err)
	}
	if err := parsed.ValidateMinInterval(15 * time.Minute); err != nil {
		return nil, fmt.Errorf("schedule.cron %q: %w", expr, err)
	}
	return &ScheduleSpec{Cron: expr, Timezone: tz}, nil
}

func parseInboundWebhookSpec(raw *rawInboundWebhookSpec, on []string, secrets []string) (*InboundWebhookSpec, error) {
	if raw == nil {
		if contains(on, EventInboundWebhook) {
			return nil, fmt.Errorf("on: [webhook] requires a webhook block with secret")
		}
		return nil, nil
	}
	if !contains(on, EventInboundWebhook) {
		return nil, fmt.Errorf("webhook requires webhook in on")
	}
	scheme := strings.ToLower(strings.TrimSpace(raw.SignatureScheme))
	if scheme == "" {
		scheme = WebhookSchemeHMACSHA256
	}
	switch scheme {
	case WebhookSchemeHMACSHA256, WebhookSchemeGitHubSHA256, WebhookSchemeStripeV1, WebhookSchemeBearer:
	default:
		return nil, fmt.Errorf("webhook.signature_scheme %q must be hmac-sha256, github-sha256, stripe-v1, or bearer", raw.SignatureScheme)
	}
	secret := strings.TrimSpace(raw.Secret)
	if secret == "" {
		return nil, fmt.Errorf("webhook.secret is required to authenticate inbound webhooks")
	}
	if !secretNamePattern.MatchString(secret) {
		return nil, fmt.Errorf("webhook.secret %q is not a valid secret name", secret)
	}
	header := strings.TrimSpace(raw.SignatureHeader)
	if header == "" {
		switch scheme {
		case WebhookSchemeGitHubSHA256:
			header = "X-Hub-Signature-256"
		case WebhookSchemeStripeV1:
			header = "Stripe-Signature"
		case WebhookSchemeBearer:
			header = "Authorization"
		default:
			header = "X-Gitslice-Signature-256"
		}
	}
	return &InboundWebhookSpec{
		Secret:          secret,
		SignatureHeader: header,
		SignatureScheme: scheme,
	}, nil
}

// CronSchedule represents a parsed 5-field standard crontab expression:
// minute (0-59), hour (0-23), day-of-month (1-31), month (1-12), day-of-week (0-6, Sun=0).
type CronSchedule struct {
	minutes [60]bool
	hours   [24]bool
	doms    [32]bool
	months  [13]bool
	dows    [7]bool
	domStar bool
	dowStar bool
}

// ParseCron parses a standard 5-field crontab expression.
func ParseCron(expr string) (*CronSchedule, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("expected 5 fields (minute hour day-of-month month day-of-week), got %d", len(fields))
	}
	var c CronSchedule
	if err := parseCronField(fields[0], 0, 59, c.minutes[:]); err != nil {
		return nil, fmt.Errorf("minute: %w", err)
	}
	if err := parseCronField(fields[1], 0, 23, c.hours[:]); err != nil {
		return nil, fmt.Errorf("hour: %w", err)
	}
	c.domStar = fields[2] == "*"
	if err := parseCronField(fields[2], 1, 31, c.doms[:]); err != nil {
		return nil, fmt.Errorf("day-of-month: %w", err)
	}
	if err := parseCronField(fields[3], 1, 12, c.months[:]); err != nil {
		return nil, fmt.Errorf("month: %w", err)
	}
	c.dowStar = fields[4] == "*"
	var dowRaw [8]bool
	if err := parseCronField(fields[4], 0, 7, dowRaw[:]); err != nil {
		return nil, fmt.Errorf("day-of-week: %w", err)
	}
	for i := 0; i < 7; i++ {
		c.dows[i] = dowRaw[i]
	}
	if dowRaw[7] {
		c.dows[0] = true // 7 is Sunday
	}
	return &c, nil
}

func parseCronField(field string, min, max int, dst []bool) error {
	if field == "" {
		return fmt.Errorf("empty field")
	}
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty list element")
		}
		step := 1
		rangePart := part
		if base, stepStr, hasStep := strings.Cut(part, "/"); hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid step %q", stepStr)
			}
			step = n
			rangePart = base
		}
		var lo, hi int
		if rangePart == "*" {
			lo, hi = min, max
		} else if a, b, isRange := strings.Cut(rangePart, "-"); isRange {
			var err1, err2 error
			lo, err1 = strconv.Atoi(a)
			hi, err2 = strconv.Atoi(b)
			if err1 != nil || err2 != nil || lo < min || hi > max || lo > hi {
				return fmt.Errorf("invalid range %q (allowed %d-%d)", rangePart, min, max)
			}
		} else {
			v, err := strconv.Atoi(rangePart)
			if err != nil || v < min || v > max {
				return fmt.Errorf("invalid value %q (allowed %d-%d)", rangePart, min, max)
			}
			lo = v
			hi = v
			if strings.Contains(part, "/") {
				hi = max
			}
		}
		for v := lo; v <= hi; v += step {
			dst[v] = true
		}
	}
	return nil
}

// Next returns the earliest time strictly after t (in loc, truncated to minutes)
// matching the cron expression, scanning up to 4 years ahead.
func (c *CronSchedule) Next(after time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	cur := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := cur.AddDate(4, 0, 0)
	for cur.Before(limit) {
		if !c.months[int(cur.Month())] {
			cur = time.Date(cur.Year(), cur.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		domMatch := c.doms[cur.Day()]
		dowMatch := c.dows[int(cur.Weekday())]
		var dayOK bool
		switch {
		case c.domStar && c.dowStar:
			dayOK = true
		case c.domStar:
			dayOK = dowMatch
		case c.dowStar:
			dayOK = domMatch
		default:
			dayOK = domMatch || dowMatch
		}
		if !dayOK {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.hours[cur.Hour()] {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day(), cur.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !c.minutes[cur.Minute()] {
			cur = cur.Add(time.Minute)
			continue
		}
		return cur.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("no matching fire time within 4 years")
}

// ValidateMinInterval verifies that consecutive occurrences are at least
// minInterval apart (sampling 24 fires from a fixed reference timestamp).
func (c *CronSchedule) ValidateMinInterval(minInterval time.Duration) error {
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	prev, err := c.Next(ref, time.UTC)
	if err != nil {
		return err
	}
	for i := 0; i < 24; i++ {
		next, err := c.Next(prev, time.UTC)
		if err != nil {
			return err
		}
		if diff := next.Sub(prev); diff < minInterval {
			return fmt.Errorf("fires every %s, which is faster than the minimum allowed interval of %s", diff, minInterval)
		}
		prev = next
	}
	return nil
}

// NextScheduleFire computes the next UTC fire time strictly after now for spec.
func NextScheduleFire(spec ScheduleSpec, after time.Time) (time.Time, error) {
	cron, err := ParseCron(spec.Cron)
	if err != nil {
		return time.Time{}, err
	}
	loc := time.UTC
	if strings.TrimSpace(spec.Timezone) != "" {
		var err error
		loc, err = time.LoadLocation(spec.Timezone)
		if err != nil {
			return time.Time{}, err
		}
	}
	return cron.Next(after, loc)
}

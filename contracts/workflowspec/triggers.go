package workflowspec

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ClassifyTrigger maps a canonical event name to its TriggerClass (H6).
func ClassifyTrigger(event string) (TriggerClass, bool) {
	switch event {
	case "changeset":
		return TriggerClassPreSubmitComplete, true
	case "changeset.created", "changeset.updated", "changeset.mirrored":
		return TriggerClassPreSubmitPartial, true
	case "push", "changeset.submitted", "tag.created":
		return TriggerClassPostSubmit, true
	case "changeset.approved", "changeset.abandoned",
		"changeset.reviewed", "changeset.commented", "changeset.escalated",
		"issue.opened", "issue.updated", "issue.labeled", "issue.closed", "issue.commented",
		"check.completed", "workflow.completed":
		return TriggerClassObservational, true
	case "manual":
		return TriggerClassManual, true
	case "schedule", "webhook":
		return TriggerClassExternal, true
	default:
		return "", false
	}
}

// ValidateMandatoryGateCoverage enforces H6: declaring required: true on any check
// is permitted ONLY when the workflow covers all applicable pre-submit subjects
// (on.changeset, or on.changeset.mirrored with mirror_required: true).
func ValidateMandatoryGateCoverage(triggers []TriggerSpec, checks map[string]CompiledCheck) error {
	hasRequired := false
	for _, c := range checks {
		if c.Required {
			hasRequired = true
			break
		}
	}
	if !hasRequired && len(checks) == 0 {
		return nil
	}
	hasPreSubmitComplete := false
	hasAnyPreSubmit := false
	hasMirroredGate := false
	for _, t := range triggers {
		switch t.Event {
		case "changeset":
			hasPreSubmitComplete = true
			hasAnyPreSubmit = true
		case "changeset.mirrored":
			hasAnyPreSubmit = true
			if t.MirrorRequired {
				hasMirroredGate = true
			}
		case "changeset.created", "changeset.updated":
			hasAnyPreSubmit = true
		}
	}
	if len(checks) > 0 && !hasAnyPreSubmit {
		return fmt.Errorf("checks: requires at least one pre-submit changeset trigger (e.g. on.changeset or on.changeset.mirrored)")
	}
	if hasRequired && !hasPreSubmitComplete && !hasMirroredGate {
		return fmt.Errorf("required checks must trigger on 'changeset' (covering both created and updated patchsets) or 'changeset.mirrored' with mirror_required: true; partial triggers like changeset.created-only cannot declare required checks")
	}
	return nil
}

// ValidateNoDirectCompletionCycle performs compile-time cycle detection for
// workflow.completed triggers (H7).
func ValidateNoDirectCompletionCycle(workflowID string, triggers []TriggerSpec) error {
	for _, t := range triggers {
		if t.Event != "workflow.completed" {
			continue
		}
		for _, target := range t.CompletionWFs {
			if target == workflowID {
				return fmt.Errorf("workflow.completed trigger on %q creates a direct self-cycle", workflowID)
			}
		}
	}
	return nil
}

// ValidateCronAndTimezone validates a 5-field cron expression (min 15m interval)
// and IANA timezone name (H6).
func ValidateCronAndTimezone(expr, tz, missedPolicy string) (string, string, error) {
	expr = strings.TrimSpace(expr)
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return "", "", fmt.Errorf("schedule.cron %q must have exactly 5 fields (minute hour dom month dow)", expr)
	}
	// Validate minute field enforces >= 15 minute minimum interval.
	minField := fields[0]
	if err := validateCronMinuteMinInterval(minField); err != nil {
		return "", "", fmt.Errorf("schedule.cron %q: %w", expr, err)
	}
	tz = strings.TrimSpace(tz)
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return "", "", fmt.Errorf("schedule.timezone %q: invalid IANA timezone: %w", tz, err)
	}
	missedPolicy = strings.TrimSpace(missedPolicy)
	if missedPolicy == "" {
		missedPolicy = "skip"
	}
	switch missedPolicy {
	case "skip", "once":
	default:
		return "", "", fmt.Errorf("schedule.missed_policy %q must be skip or once", missedPolicy)
	}
	return tz, missedPolicy, nil
}

func validateCronMinuteMinInterval(minField string) error {
	if minField == "*" {
		return fmt.Errorf("minimum schedule interval is 15 minutes (every-minute '*' is not allowed)")
	}
	if strings.HasPrefix(minField, "*/") {
		step, err := strconv.Atoi(strings.TrimPrefix(minField, "*/"))
		if err != nil || step < 15 || step > 59 {
			return fmt.Errorf("minimum schedule interval is 15 minutes (got %q)", minField)
		}
		return nil
	}
	parts := strings.Split(minField, ",")
	mins := make([]int, 0, len(parts))
	for _, p := range parts {
		if strings.Contains(p, "-") || strings.Contains(p, "/") {
			return fmt.Errorf("complex minute range %q must satisfy >= 15 minute interval; use explicit list or */15+", p)
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 59 {
			return fmt.Errorf("invalid minute value %q", p)
		}
		mins = append(mins, v)
	}
	sort.Ints(mins)
	for i := 1; i < len(mins); i++ {
		if mins[i]-mins[i-1] < 15 {
			return fmt.Errorf("minutes %d and %d are less than 15 minutes apart", mins[i-1], mins[i])
		}
	}
	if len(mins) > 1 && (60-mins[len(mins)-1]+mins[0]) < 15 {
		return fmt.Errorf("wrap-around minutes %d and %d are less than 15 minutes apart", mins[len(mins)-1], mins[0])
	}
	return nil
}

// IntersectStringLists intersects shared and trigger-specific filter lists (H6).
// When one list is empty (unconstrained), the other list applies; when both are
// non-empty, only elements present in both survive (never widens).
func IntersectStringLists(shared, specific []string) []string {
	if len(shared) == 0 {
		return cloneStrings(specific)
	}
	if len(specific) == 0 {
		return cloneStrings(shared)
	}
	set := make(map[string]bool, len(shared))
	for _, s := range shared {
		set[s] = true
	}
	var out []string
	for _, s := range specific {
		if set[s] {
			out = append(out, s)
		}
	}
	return out
}

// IntersectEventFilters intersects a shared EventFilter with a trigger-specific EventFilter (H6).
func IntersectEventFilters(shared, specific *EventFilter) *EventFilter {
	if shared == nil && specific == nil {
		return nil
	}
	cloneFilter := func(f *EventFilter) *EventFilter {
		cp := &EventFilter{
			Labels:     cloneStrings(f.Labels),
			Slices:     cloneStrings(f.Slices),
			ActorRoles: cloneStrings(f.ActorRoles),
			Verdicts:   cloneStrings(f.Verdicts),
			Severities: cloneStrings(f.Severities),
			Mentioned:  cloneStrings(f.Mentioned),
		}
		if f.ExcludeSelf != nil {
			v := *f.ExcludeSelf
			cp.ExcludeSelf = &v
		}
		return cp
	}
	if shared == nil {
		return cloneFilter(specific)
	}
	if specific == nil {
		return cloneFilter(shared)
	}
	out := &EventFilter{
		Labels:     IntersectStringLists(shared.Labels, specific.Labels),
		Slices:     IntersectStringLists(shared.Slices, specific.Slices),
		ActorRoles: IntersectStringLists(shared.ActorRoles, specific.ActorRoles),
		Verdicts:   IntersectStringLists(shared.Verdicts, specific.Verdicts),
		Severities: IntersectStringLists(shared.Severities, specific.Severities),
		Mentioned:  IntersectStringLists(shared.Mentioned, specific.Mentioned),
	}
	if specific.ExcludeSelf != nil {
		v := *specific.ExcludeSelf
		out.ExcludeSelf = &v
	} else if shared.ExcludeSelf != nil {
		v := *shared.ExcludeSelf
		out.ExcludeSelf = &v
	}
	return out
}

// ValidateEventFilter checks that verdicts and severities contain only canonical tokens.
func ValidateEventFilter(f *EventFilter) error {
	if f == nil {
		return nil
	}
	for _, v := range f.Verdicts {
		switch v {
		case "approved", "changes_requested", "commented":
		default:
			return fmt.Errorf("filter.verdicts: invalid verdict %q (must be approved, changes_requested, or commented)", v)
		}
	}
	for _, s := range f.Severities {
		switch s {
		case "p0", "p1", "p2", "p3", "nit":
		default:
			return fmt.Errorf("filter.severities: invalid severity %q (must be p0, p1, p2, p3, or nit)", s)
		}
	}
	return nil
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

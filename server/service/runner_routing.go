package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

// normalizeAccountSlugs merges an optional single account field and a slice of
// accounts (each optionally comma-separated) into a deduplicated lowercase list
// preserving first-seen order.
func normalizeAccountSlugs(single string, many []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(many)+1)
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			slug := strings.ToLower(strings.TrimSpace(part))
			if slug == "" {
				continue
			}
			if _, ok := seen[slug]; ok {
				continue
			}
			seen[slug] = struct{}{}
			out = append(out, slug)
		}
	}
	add(single)
	for _, item := range many {
		add(item)
	}
	return out
}

// daemonServedAccounts returns every account slug that daemon is associated
// with: its own registered account, accounts whose CI runner pool includes it,
// accounts owning slices whose CI runner pool includes it, and accounts owning
// slices the daemon has been exposed to.
func daemonServedAccounts(ctx context.Context, daemon *corev1.AgentDaemon, agents storage.AgentStore, slices storage.SliceStore) []string {
	if daemon == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		slug := strings.ToLower(strings.TrimSpace(raw))
		if slug == "" {
			return
		}
		if _, ok := seen[slug]; ok {
			return
		}
		seen[slug] = struct{}{}
		out = append(out, slug)
	}
	add(daemon.GetAccount())
	id := strings.TrimSpace(daemon.GetId())
	if id == "" {
		return out
	}
	if slices != nil {
		if byDaemon, err := slices.ListAccountsByCIDaemon(ctx, []string{id}); err == nil {
			for _, acct := range byDaemon[id] {
				add(acct)
			}
		}
		if ciSlices, err := slices.ListByCIDaemon(ctx, []string{id}); err == nil {
			for _, sl := range ciSlices {
				add(sl.GetRef().GetAccount())
			}
		}
	}
	if agents != nil && slices != nil {
		if exposures, err := agents.ListDaemonExposures(ctx, []string{id}); err == nil {
			for _, sliceID := range exposures[id] {
				if sl, serr := slices.Get(ctx, sliceID); serr == nil && sl != nil {
					add(sl.GetRef().GetAccount())
				}
			}
		}
	}
	return out
}

// daemonAuthorizedForAccount reports how daemon is connected to account:
//   - enrolled: daemon belongs to account, is in account's CI runner pool, or is
//     in the CI runner pool of a slice owned by account.
//   - exposed: daemon has been explicitly exposed to at least one slice of account.
func daemonAuthorizedForAccount(ctx context.Context, daemon *corev1.AgentDaemon, account string, agents storage.AgentStore, slices storage.SliceStore) (enrolled bool, exposed bool) {
	if daemon == nil {
		return false, false
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return false, false
	}
	if strings.EqualFold(strings.TrimSpace(daemon.GetAccount()), account) {
		return true, true
	}
	id := strings.TrimSpace(daemon.GetId())
	if id == "" {
		return false, false
	}
	if slices != nil {
		if pool, _, err := slices.AccountCIDaemons(ctx, account); err == nil {
			for _, pid := range pool {
				if pid == id {
					enrolled = true
					break
				}
			}
		}
		if !enrolled {
			if ciSlices, err := slices.ListByCIDaemon(ctx, []string{id}); err == nil {
				for _, sl := range ciSlices {
					if strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
						enrolled = true
						break
					}
				}
			}
		}
	}
	if agents != nil && slices != nil {
		if exposures, err := agents.ListDaemonExposures(ctx, []string{id}); err == nil {
			for _, sliceID := range exposures[id] {
				if sl, serr := slices.Get(ctx, sliceID); serr == nil && sl != nil && strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
					exposed = true
					break
				}
			}
		}
	}
	return enrolled, exposed
}

// accountHomeSliceID returns the slice ID of <account>/home when it exists.
func accountHomeSliceID(ctx context.Context, slices storage.SliceStore, account string) string {
	if slices == nil {
		return ""
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return ""
	}
	sl, err := slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: "home"})
	if err != nil || sl == nil {
		return ""
	}
	return sl.GetId()
}

// accountAssociatedDaemons gathers all daemons associated with account:
// daemons registered under account, daemons in account's CI pool, daemons in
// any slice CI pool of account, and daemons exposed to any slice of account.
func accountAssociatedDaemons(ctx context.Context, account string, agents storage.AgentStore, slices storage.SliceStore) []*corev1.AgentDaemon {
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" || agents == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []*corev1.AgentDaemon
	add := func(d *corev1.AgentDaemon) {
		if d == nil {
			return
		}
		id := strings.TrimSpace(d.GetId())
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, d)
	}
	if own, err := agents.ListDaemonsForAccounts(ctx, []string{account}); err == nil {
		for _, d := range own {
			add(d)
		}
	}
	if slices != nil {
		extraIDs := map[string]struct{}{}
		if pool, _, err := slices.AccountCIDaemons(ctx, account); err == nil {
			for _, id := range pool {
				if id = strings.TrimSpace(id); id != "" && !seen[id] {
					extraIDs[id] = struct{}{}
				}
			}
		}
		var sliceIDs []string
		after := ""
		for {
			batch, next, err := slices.ListSorted(ctx, account, "all", "", after, 200, false, storage.SliceSortName)
			if err != nil {
				break
			}
			for _, sl := range batch {
				if sl == nil {
					continue
				}
				if sid := strings.TrimSpace(sl.GetId()); sid != "" {
					sliceIDs = append(sliceIDs, sid)
				}
				for _, id := range storage.CIDaemonPool(sl) {
					if id = strings.TrimSpace(id); id != "" && !seen[id] {
						extraIDs[id] = struct{}{}
					}
				}
			}
			if next == "" || len(batch) == 0 {
				break
			}
			after = next
		}
		if len(extraIDs) > 0 {
			ids := make([]string, 0, len(extraIDs))
			for id := range extraIDs {
				ids = append(ids, id)
			}
			if byID, err := agents.GetDaemonsByIDs(ctx, ids); err == nil {
				for _, d := range byID {
					add(d)
				}
			}
		}
		if len(sliceIDs) > 0 {
			if exposed, err := agents.ListDaemonsExposedToSlices(ctx, sliceIDs); err == nil {
				for _, d := range exposed {
					add(d)
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].GetCreatedAt() < out[j].GetCreatedAt() })
	return out
}

func daemonDisplayLabel(d *corev1.AgentDaemon) string {
	if d == nil {
		return ""
	}
	if name := strings.TrimSpace(d.GetDisplayName()); name != "" {
		return name
	}
	if name := strings.TrimSpace(d.GetName()); name != "" {
		return name
	}
	return strings.TrimSpace(d.GetId())
}

func daemonMatchesRunTargets(d *corev1.AgentDaemon, ownerSubject string, targets []string, isAgent bool, requiredHarness string) bool {
	if d == nil || isEventsOnlyDaemonRuntime(d.GetRuntime()) {
		return false
	}
	if isAgent {
		var harnesses []string
		if meta := d.GetMetadata(); meta != nil {
			harnesses = meta.GetAgentHarnesses()
		}
		if !callerMatchesAgentHarness(requiredHarness, harnesses) {
			return false
		}
	}
	if len(targets) == 0 {
		return true
	}
	labelSet := map[string]bool{}
	add := func(vals ...string) {
		for _, v := range vals {
			if norm := strings.ToLower(strings.TrimSpace(v)); norm != "" {
				labelSet[norm] = true
			}
		}
	}
	add(d.GetLabels()...)
	add(d.GetName(), d.GetDisplayName())
	if meta := d.GetMetadata(); meta != nil {
		add(meta.GetOs(), meta.GetArch())
		add(meta.GetLabels()...)
	}
	daemonID := strings.ToLower(strings.TrimSpace(d.GetId()))
	owner := strings.ToLower(strings.TrimSpace(ownerSubject))
	for _, raw := range targets {
		kind, canonical, err := automations.ParseRunsOnTarget(raw)
		if err != nil {
			continue
		}
		switch kind {
		case automations.RunsOnKindAgent:
			if daemonID == canonical || (owner != "" && owner == canonical) {
				return true
			}
		case automations.RunsOnKindLabel:
			if labelSet[canonical] {
				return true
			}
		}
	}
	return false
}

// daemonMatchesAutomationRun reports whether daemon d could claim a queued
// runs_on automation run based on its known labels, metadata, and agent
// harnesses. Legacy daemons that have neither server labels nor runner
// metadata reported yet are treated conservatively as eligible for bash runs.
func daemonMatchesAutomationRun(d *corev1.AgentDaemon, ownerSubject string, run storage.AutomationRun) bool {
	if d == nil || isEventsOnlyDaemonRuntime(d.GetRuntime()) {
		return false
	}
	var spec automations.RunSpec
	if len(run.Spec) > 0 {
		_ = json.Unmarshal(run.Spec, &spec)
	}
	isAgent := run.Action == automations.ActionAgent || (spec.Automation.Action.Kind == automations.ActionAgent && spec.Automation.Action.Agent != nil)
	var targets []string
	requiredHarness := ""
	switch {
	case spec.Automation.Action.Kind == automations.ActionAgent && spec.Automation.Action.Agent != nil:
		targets = spec.Automation.Action.Agent.RunsOn
		requiredHarness = spec.Automation.Action.Agent.Harness
	case spec.Automation.Action.Kind == automations.ActionBash && spec.Automation.Action.Bash != nil:
		targets = spec.Automation.Action.Bash.RunsOn
	}
	if len(targets) == 0 && strings.TrimSpace(run.RunsOn) != "" {
		for _, part := range strings.Split(run.RunsOn, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				targets = append(targets, trimmed)
			}
		}
	}
	hasKnownLabels := len(d.GetLabels()) > 0 || (d.GetMetadata() != nil && (len(d.GetMetadata().GetLabels()) > 0 || strings.TrimSpace(d.GetMetadata().GetOs()) != "" || strings.TrimSpace(d.GetMetadata().GetArch()) != ""))
	if !hasKnownLabels && !isAgent {
		// Older daemons that do not report metadata/labels on StandbyPoll may
		// still pass --label at claim time; keep them eligible so they wake.
		return true
	}
	return daemonMatchesRunTargets(d, ownerSubject, targets, isAgent, requiredHarness)
}

func formatCompactDaemonList(daemons []*corev1.AgentDaemon, includeAccount bool) string {
	if len(daemons) == 0 {
		return ""
	}
	const maxShown = 3
	parts := make([]string, 0, min(len(daemons), maxShown))
	for i, d := range daemons {
		if i >= maxShown {
			break
		}
		label := daemonDisplayLabel(d)
		if includeAccount && strings.TrimSpace(d.GetAccount()) != "" {
			label += " (" + strings.TrimSpace(d.GetAccount()) + ")"
		}
		parts = append(parts, label)
	}
	if len(daemons) > maxShown {
		parts = append(parts, fmt.Sprintf("+%d more", len(daemons)-maxShown))
	}
	return strings.Join(parts, ", ")
}

type queuedDiagnosticCache struct {
	byAccount   map[string][]*corev1.AgentDaemon
	owners      map[string]string
	callerOwn   []*corev1.AgentDaemon
	callerReady bool
}

func newQueuedDiagnosticCache() *queuedDiagnosticCache {
	return &queuedDiagnosticCache{
		byAccount: map[string][]*corev1.AgentDaemon{},
		owners:    map[string]string{},
	}
}

// diagnoseQueuedAutomationRun returns a concise human-readable explanation of
// why a queued automation run has not started yet, or "" when no diagnostic is
// needed. It never reveals other users' unexposed runners.
func diagnoseQueuedAutomationRun(
	ctx context.Context,
	subjectID string,
	run storage.AutomationRun,
	agents storage.AgentStore,
	slices storage.SliceStore,
	automationsStore storage.AutomationStore,
	engine *automations.Engine,
	cache *queuedDiagnosticCache,
) string {
	if run.Status != storage.AutomationRunQueued {
		return ""
	}
	var spec automations.RunSpec
	if len(run.Spec) > 0 {
		_ = json.Unmarshal(run.Spec, &spec)
	}
	if engine != nil && (spec.Automation.Concurrency == automations.ConcurrencySerial || spec.Automation.Concurrency == automations.ConcurrencyCollapseQueued) {
		if !engine.CanStartSerialized(ctx, run) {
			return fmt.Sprintf("waiting for an earlier run of this automation to finish (concurrency: %s)", spec.Automation.Concurrency)
		}
	}
	if automationsStore != nil && run.Account != "" {
		if active, err := automationsStore.CountActiveAutomationRuns(ctx, run.Account); err == nil && active >= automations.MaxActivePerAccount {
			return fmt.Sprintf("waiting for an account concurrency slot (%d/%d active)", active, automations.MaxActivePerAccount)
		}
	}
	isBashRunsOn := spec.Automation.Action.Kind == automations.ActionBash && spec.Automation.Action.Bash != nil && len(spec.Automation.Action.Bash.RunsOn) > 0
	isAgentRunsOn := spec.Automation.Action.Kind == automations.ActionAgent && spec.Automation.Action.Agent != nil && spec.Automation.Action.Agent.HasRunsOn()
	if !isBashRunsOn && !isAgentRunsOn {
		return ""
	}
	var targets []string
	requiredHarness := ""
	if isBashRunsOn {
		targets = spec.Automation.Action.Bash.RunsOn
	} else {
		targets = spec.Automation.Action.Agent.RunsOn
		requiredHarness = spec.Automation.Action.Agent.Harness
	}
	if agents == nil {
		return fmt.Sprintf("waiting for a runner matching runs_on [%s] in account %s", strings.Join(targets, ", "), run.Account)
	}
	if cache == nil {
		cache = newQueuedDiagnosticCache()
	}
	acctKey := strings.ToLower(strings.TrimSpace(run.Account))
	daemons, ok := cache.byAccount[acctKey]
	if !ok {
		daemons = accountAssociatedDaemons(ctx, acctKey, agents, slices)
		cache.byAccount[acctKey] = daemons
		var missingIDs []string
		for _, d := range daemons {
			if _, hasOwner := cache.owners[d.GetId()]; !hasOwner {
				missingIDs = append(missingIDs, d.GetId())
			}
		}
		if len(missingIDs) > 0 {
			if owners, err := agents.DaemonSubjects(ctx, missingIDs); err == nil {
				for id, owner := range owners {
					cache.owners[id] = owner
				}
			}
		}
	}

	var onlineMatching, offlineMatching, onlineNonMatching []*corev1.AgentDaemon
	accountDaemonIDs := map[string]bool{}
	for _, d := range daemons {
		accountDaemonIDs[d.GetId()] = true
		if isEventsOnlyDaemonRuntime(d.GetRuntime()) {
			continue
		}
		matches := daemonMatchesRunTargets(d, cache.owners[d.GetId()], targets, isAgentRunsOn, requiredHarness)
		if d.GetStatus() == "online" {
			if matches {
				onlineMatching = append(onlineMatching, d)
			} else {
				onlineNonMatching = append(onlineNonMatching, d)
			}
		} else if matches {
			offlineMatching = append(offlineMatching, d)
		}
	}

	targetSummary := strings.Join(targets, ", ")
	if len(onlineMatching) > 0 {
		return fmt.Sprintf("waiting for an available matching runner (%s online)", formatCompactDaemonList(onlineMatching, false))
	}
	if len(offlineMatching) > 0 {
		return fmt.Sprintf("no online runner matching runs_on [%s] for account %s (matching runner(s) offline: %s)", targetSummary, run.Account, formatCompactDaemonList(offlineMatching, false))
	}
	if len(onlineNonMatching) > 0 {
		reason := "label"
		if isAgentRunsOn {
			reason = "label or agent harness"
		}
		return fmt.Sprintf("no online runner matching runs_on [%s] for account %s (online without matching %s: %s)", targetSummary, run.Account, reason, formatCompactDaemonList(onlineNonMatching, false))
	}

	// No runners are associated with this account yet; check only the caller's
	// own online runners on other accounts so we can give an actionable hint
	// without exposing anyone else's infrastructure.
	if subjectID != "" {
		if !cache.callerReady {
			cache.callerReady = true
			if own, err := agents.ListDaemons(ctx, subjectID); err == nil {
				cache.callerOwn = own
			}
		}
		var otherOnline []*corev1.AgentDaemon
		for _, d := range cache.callerOwn {
			if accountDaemonIDs[d.GetId()] || isEventsOnlyDaemonRuntime(d.GetRuntime()) || d.GetStatus() != "online" {
				continue
			}
			otherOnline = append(otherOnline, d)
		}
		if len(otherOnline) > 0 {
			return fmt.Sprintf(
				"no online runner listening for account %s with runs_on [%s] (your online runner(s) on other accounts: %s; run gs account set-runner %s <runner> --add or gs runner expose <runner> %s)",
				run.Account, targetSummary, formatCompactDaemonList(otherOnline, true), run.Account, run.Account,
			)
		}
	}
	return fmt.Sprintf("no online runner listening for account %s with runs_on [%s] (start one with gs runner start --account %s --label ...)", run.Account, targetSummary, run.Account)
}

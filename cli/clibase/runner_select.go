package clibase

import (
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ResolveRunnerSelector resolves a runner selector (ID, display name, or
// registered name) against runners into a canonical runner ID. When multiple
// runners share the same name across accounts, preferredAccount breaks ties.
// If selector does not match any listed runner, selector is returned unchanged
// so callers can pass raw IDs (for example when removing a deleted runner) or
// let the server emit its domain not-found error.
func ResolveRunnerSelector(runners []*corev1.Runner, selector, preferredAccount string) (string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return "", nil
	}
	for _, r := range runners {
		if r != nil && r.GetId() == selector {
			return r.GetId(), nil
		}
	}
	var matches []*corev1.Runner
	for _, r := range runners {
		if r == nil {
			continue
		}
		if strings.EqualFold(r.GetDisplayName(), selector) || strings.EqualFold(r.GetName(), selector) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return selector, nil
	}
	if len(matches) == 1 {
		return matches[0].GetId(), nil
	}
	if preferred := strings.TrimSpace(preferredAccount); preferred != "" {
		var acctMatches []*corev1.Runner
		for _, r := range matches {
			if strings.EqualFold(strings.TrimSpace(r.GetAccount()), preferred) {
				acctMatches = append(acctMatches, r)
			}
		}
		if len(acctMatches) == 1 {
			return acctMatches[0].GetId(), nil
		}
	}
	ids := make([]string, len(matches))
	for i, r := range matches {
		ids[i] = r.GetId() + " (" + r.GetAccount() + ")"
	}
	return "", UserError("ambiguous_daemon", selector+" names more than one runner: "+strings.Join(ids, ", "), "Use the runner's id.")
}

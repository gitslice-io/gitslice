package clibase

import (
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ResolveRunnerSelector resolves a runner selector (ID, display name, or
// registered name) against daemons into a canonical daemon ID. When multiple
// daemons share the same name across accounts, preferredAccount breaks ties.
// If selector does not match any listed daemon, selector is returned unchanged
// so callers can pass raw IDs (for example when removing a deleted runner) or
// let the server emit its domain not-found error.
func ResolveRunnerSelector(daemons []*corev1.AgentDaemon, selector, preferredAccount string) (string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return "", nil
	}
	for _, d := range daemons {
		if d != nil && d.GetId() == selector {
			return d.GetId(), nil
		}
	}
	var matches []*corev1.AgentDaemon
	for _, d := range daemons {
		if d == nil {
			continue
		}
		if strings.EqualFold(d.GetDisplayName(), selector) || strings.EqualFold(d.GetName(), selector) {
			matches = append(matches, d)
		}
	}
	if len(matches) == 0 {
		return selector, nil
	}
	if len(matches) == 1 {
		return matches[0].GetId(), nil
	}
	if preferred := strings.TrimSpace(preferredAccount); preferred != "" {
		var acctMatches []*corev1.AgentDaemon
		for _, d := range matches {
			if strings.EqualFold(strings.TrimSpace(d.GetAccount()), preferred) {
				acctMatches = append(acctMatches, d)
			}
		}
		if len(acctMatches) == 1 {
			return acctMatches[0].GetId(), nil
		}
	}
	ids := make([]string, len(matches))
	for i, d := range matches {
		ids[i] = d.GetId() + " (" + d.GetAccount() + ")"
	}
	return "", UserError("ambiguous_daemon", selector+" names more than one runner: "+strings.Join(ids, ", "), "Use the runner's id.")
}

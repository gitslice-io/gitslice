package clibase

import (
	"errors"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestResolveRunnerSelector(t *testing.T) {
	daemons := []*corev1.AgentDaemon{
		{Id: "agent_111", Name: "devbox", DisplayName: "Dev Box", Account: "alice"},
		{Id: "agent_222", Name: "shared-ci", Account: "acme"},
		{Id: "agent_333", Name: "shared-ci", Account: "beta"},
	}

	// Exact ID match.
	id, err := ResolveRunnerSelector(daemons, "agent_111", "")
	if err != nil || id != "agent_111" {
		t.Fatalf("exact ID = (%q, %v), want agent_111", id, err)
	}

	// Registered name match (case-insensitive).
	id, err = ResolveRunnerSelector(daemons, "DEVBOX", "")
	if err != nil || id != "agent_111" {
		t.Fatalf("name match = (%q, %v), want agent_111", id, err)
	}

	// Display name match.
	id, err = ResolveRunnerSelector(daemons, "dev box", "")
	if err != nil || id != "agent_111" {
		t.Fatalf("display name match = (%q, %v), want agent_111", id, err)
	}

	// Preferred account breaks tie across accounts.
	id, err = ResolveRunnerSelector(daemons, "shared-ci", "acme")
	if err != nil || id != "agent_222" {
		t.Fatalf("preferred account tie-break = (%q, %v), want agent_222", id, err)
	}

	// Ambiguous without matching preferred account errors clearly.
	_, err = ResolveRunnerSelector(daemons, "shared-ci", "gamma")
	if err == nil {
		t.Fatal("expected ambiguity error for shared-ci")
	}
	var ue Error
	if !errors.As(err, &ue) || ue.Code != "ambiguous_daemon" || !strings.Contains(ue.Message, "agent_222") || !strings.Contains(ue.Message, "agent_333") {
		t.Fatalf("ambiguity error = %#v, want ambiguous_daemon listing both IDs", err)
	}

	// Unmatched selector passes through unchanged.
	id, err = ResolveRunnerSelector(daemons, "agent_deleted", "")
	if err != nil || id != "agent_deleted" {
		t.Fatalf("passthrough = (%q, %v), want agent_deleted", id, err)
	}

	// Empty selector stays empty.
	id, err = ResolveRunnerSelector(daemons, "  ", "")
	if err != nil || id != "" {
		t.Fatalf("empty = (%q, %v), want empty", id, err)
	}
}

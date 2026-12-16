package intents

import (
	"slices"
	"strings"
	"testing"
)

func TestFindPathOverlapsAndFormatting(t *testing.T) {
	openCS := []OpenChangeset{
		{
			ID:     "cs_100",
			Title:  "Fix tax rounding",
			Author: "nic",
			AffectedPaths: []string{
				"/acme/app/src/billing/tax.go",
				"/acme/app/src/billing/tax.go",
				"/acme/app/README.md",
			},
		},
		{
			ID:     "cs_200",
			Title:  "",
			Author: "",
			AffectedPaths: []string{
				"/acme/app/src/billing/a.go",
				"/acme/app/src/billing/b.go",
				"/acme/app/src/billing/c.go",
			},
		},
		{
			ID:            "cs_self",
			Title:         "Current CS",
			Author:        "agent-me",
			AffectedPaths: []string{"/acme/app/src/billing/tax.go"},
		},
		{
			ID:            "cs_stack_parent",
			Title:         "Stack parent",
			Author:        "agent-me",
			AffectedPaths: []string{"/acme/app/src/billing/tax.go"},
		},
		{
			ID:            "cs_disjoint",
			Title:         "Unrelated",
			Author:        "bob",
			AffectedPaths: []string{"/acme/app/src/auth/login.go"},
		},
	}

	warnings := FindPathOverlaps(
		[]string{
			"/acme/app/src/billing/tax.go",
			"/acme/app/src/billing/a.go",
			"/acme/app/src/billing/b.go",
			"/acme/app/src/billing/c.go",
		},
		openCS,
		OverlapOptions{
			ExcludeChangesetID:  "cs_self",
			ExcludeChangesetIDs: []string{"cs_stack_parent"},
		},
	)
	if len(warnings) != 2 {
		t.Fatalf("got %d warnings, want 2: %+v", len(warnings), warnings)
	}

	if warnings[0].Kind != "changeset" || warnings[0].ID != "cs_100" || warnings[0].Owner != "nic" || !slices.Equal(warnings[0].MatchedPaths, []string{"/acme/app/src/billing/tax.go"}) {
		t.Fatalf("unexpected first warning: %+v", warnings[0])
	}
	line0 := FormatWarningLine(warnings[0])
	if !strings.Contains(line0, "1 path (/acme/app/src/billing/tax.go)") || !strings.Contains(line0, "cs_100") || !strings.Contains(line0, "nic") || !strings.Contains(line0, "Fix tax rounding") {
		t.Fatalf("unexpected first warning line: %q", line0)
	}

	if warnings[1].ID != "cs_200" || len(warnings[1].MatchedPaths) != 3 {
		t.Fatalf("unexpected second warning: %+v", warnings[1])
	}
	line1 := FormatWarningLine(warnings[1])
	if !strings.Contains(line1, "3 paths") || !strings.Contains(line1, "+1 more") || !strings.Contains(line1, "by unknown") {
		t.Fatalf("unexpected second warning line: %q", line1)
	}

	if got := FindPathOverlaps(nil, openCS, OverlapOptions{}); got != nil {
		t.Fatalf("expected nil warnings for empty targets, got %+v", got)
	}
	if got := FindPathOverlaps([]string{"/acme/app/foo.go"}, nil, OverlapOptions{}); got != nil {
		t.Fatalf("expected nil warnings for empty changesets, got %+v", got)
	}
}

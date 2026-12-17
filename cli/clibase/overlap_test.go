package clibase

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestDeduplicateOverlapWarnings(t *testing.T) {
	in := []OverlapWarningItem{
		{
			Kind:         "changeset",
			ID:           "cs_peer_11111111",
			Owner:        "bob",
			Message:      "First",
			MatchedPaths: []string{"/acme/app/b.go"},
			Summary:      `warning: 1 path (/acme/app/b.go) overlap open changeset peer_11111 by bob: "First"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_peer_11111111",
			Owner:        "bob",
			Message:      "First",
			MatchedPaths: []string{"/acme/app/a.go", "/acme/app/b.go"},
			Summary:      `warning: 1 path (/acme/app/a.go) overlap open changeset peer_11111 by bob: "First"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_peer_22222222",
			Owner:        "carol",
			Message:      "Second",
			MatchedPaths: []string{"/acme/app/a.go"},
			Summary:      `warning: 1 path (/acme/app/a.go) overlap open changeset peer_22222 by carol: "Second"`,
		},
	}

	got := DeduplicateOverlapWarnings(in)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
	}
	if !reflect.DeepEqual(got[0].MatchedPaths, []string{"/acme/app/a.go", "/acme/app/b.go"}) {
		t.Fatalf("merged paths = %v, want [/acme/app/a.go /acme/app/b.go]", got[0].MatchedPaths)
	}
	if got[1].ID != "cs_peer_22222222" {
		t.Fatalf("second id = %q", got[1].ID)
	}
}

func TestFormatOverlapWarningsCompactAndVerbose(t *testing.T) {
	single := []OverlapWarningItem{
		{
			Kind:         "changeset",
			ID:           "cs_111111111111",
			Owner:        "bob",
			MatchedPaths: []string{"/acme/app/main.go"},
			Summary:      `warning: 1 path (/acme/app/main.go) overlap open changeset 1111111111 by bob: "Refactor"`,
		},
		// Duplicate entry for same changeset collapses to 1 line even in default mode.
		{
			Kind:         "changeset",
			ID:           "cs_111111111111",
			Owner:        "bob",
			MatchedPaths: []string{"/acme/app/main.go"},
			Summary:      `warning: 1 path (/acme/app/main.go) overlap open changeset 1111111111 by bob: "Refactor"`,
		},
	}
	singleLines := FormatOverlapWarnings(single, false)
	if len(singleLines) != 1 || singleLines[0] != single[0].Summary {
		t.Fatalf("singleLines = %v, want [%q]", singleLines, single[0].Summary)
	}

	multi := []OverlapWarningItem{
		{
			Kind:         "changeset",
			ID:           "cs_aaaa11111111",
			Owner:        "bob",
			MatchedPaths: []string{"/acme/app/a.go", "/acme/app/b.go"},
			Summary:      `warning: 2 paths (/acme/app/a.go, /acme/app/b.go) overlap open changeset aaaa111111 by bob: "One"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_bbbb22222222",
			Owner:        "carol",
			MatchedPaths: []string{"/acme/app/b.go", "/acme/app/c.go"},
			Summary:      `warning: 2 paths (/acme/app/b.go, /acme/app/c.go) overlap open changeset bbbb222222 by carol: "Two"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_cccc33333333",
			Owner:        "dave",
			MatchedPaths: []string{"/acme/app/a.go"},
			Summary:      `warning: 1 path (/acme/app/a.go) overlap open changeset cccc333333 by dave: "Three"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_dddd44444444",
			Owner:        "eve",
			MatchedPaths: []string{"/acme/app/a.go"},
			Summary:      `warning: 1 path (/acme/app/a.go) overlap open changeset dddd444444 by eve: "Four"`,
		},
	}

	compact := FormatOverlapWarnings(multi, false)
	if len(compact) != 1 {
		t.Fatalf("compact lines = %d, want 1: %v", len(compact), compact)
	}
	wantSubstrings := []string{
		"warning: 3 paths (/acme/app/a.go, /acme/app/b.go, +1 more)",
		"overlap 4 open changesets",
		"+1 more",
		"--verbose",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(compact[0], want) {
			t.Fatalf("compact line %q missing %q", compact[0], want)
		}
	}

	var buf bytes.Buffer
	PrintOverlapWarnings(&buf, multi, true)
	verboseLines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(verboseLines) != 4 {
		t.Fatalf("verbose lines = %d, want 4:\n%s", len(verboseLines), buf.String())
	}
}

package main

import (
	"testing"
)

func TestCorpusSanityAndGitsliceInvariants(t *testing.T) {
	corpus := BuildCorpus()
	if len(corpus) < 60 {
		t.Fatalf("expected at least 60 scenarios, got %d", len(corpus))
	}

	seenIDs := make(map[string]bool, len(corpus))
	catA := 0
	catB := 0
	for _, sc := range corpus {
		if seenIDs[sc.ID] {
			t.Fatalf("duplicate scenario ID %q", sc.ID)
		}
		seenIDs[sc.ID] = true

		if sc.Category == CategoryCompatible {
			catA++
			if len(sc.MustContain) == 0 {
				t.Errorf("Category A scenario %q missing MustContain assertions", sc.ID)
			}
			// Verify Base, Ours, and Theirs are syntactically valid before merging.
			for label, src := range map[string]string{"base": sc.Base, "ours": sc.Ours, "theirs": sc.Theirs} {
				if err := validateSyntax(sc.Language, sc.FilePath, []byte(src)); err != nil {
					t.Errorf("Category A scenario %q %s failed syntax check: %v", sc.ID, label, err)
				}
			}
		} else {
			catB++
		}
	}
	if catA < 40 {
		t.Errorf("expected at least 40 Category A scenarios, got %d", catA)
	}
	if catB < 20 {
		t.Errorf("expected at least 20 Category B scenarios, got %d", catB)
	}

	runners := []Runner{
		&gitslicePipelineRunner{version: "test"},
		&gitsliceASTDirectRunner{version: "test"},
		&diffutilLineRunner{version: "test"},
	}
	results, summary, _, err := RunCorpusEval(corpus, runners)
	if err != nil {
		t.Fatalf("RunCorpusEval failed: %v", err)
	}

	// Every Category A scenario should conflict under pure line-level diff3 so the eval
	// genuinely measures false-conflict elimination beyond standard line merge.
	for _, r := range results {
		if r.Category == CategoryCompatible {
			if r.Outcomes["diffutil_line"].Status != "conflict" {
				t.Errorf("Category A scenario %q unexpectedly merged cleanly under line diff3", r.ID)
			}
		}
	}

	// Gitslice must never silently produce invalid/corrupted clean merges on Category A.
	gs := summary["gitslice"]
	if gs.CategoryACleanInvalid != 0 {
		t.Errorf("gitslice produced %d invalid clean merges on Category A", gs.CategoryACleanInvalid)
	}

	// Gitslice must catch 100% of Category B semantic hazards (both adjacent and non-adjacent).
	for _, tool := range []string{"gitslice", "gitslice_ast_direct"} {
		agg := summary[tool]
		if agg.CategoryBFalseNegatives != 0 {
			for _, r := range results {
				if r.Category == CategoryHazard && r.Outcomes[tool].FalseNegative {
					t.Errorf("%s false negative on hazard %q (%s)", tool, r.ID, r.HazardKind)
				}
			}
		}
	}
}

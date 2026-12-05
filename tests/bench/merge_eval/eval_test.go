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

	// Gitslice must resolve 42/42 Category A scenarios cleanly with 0 invalid outputs
	// and catch 24/24 Category B semantic hazards (0 false negatives) in both
	// production pipeline mode and direct AST mode.
	for _, tool := range []string{"gitslice", "gitslice_ast_direct"} {
		agg := summary[tool]
		if agg.CategoryACleanInvalid != 0 {
			t.Errorf("%s produced %d invalid clean merges on Category A", tool, agg.CategoryACleanInvalid)
		}
		if agg.CategoryATotal != 42 || agg.CategoryACleanValid != 42 {
			t.Errorf("%s Category A clean & valid = %d/%d, want 42/42", tool, agg.CategoryACleanValid, agg.CategoryATotal)
			for _, r := range results {
				if r.Category == CategoryCompatible {
					o := r.Outcomes[tool]
					if o.Status != "clean" || !o.Valid {
						t.Errorf("  %s failed Category A %q: status=%s valid=%v note=%q", tool, r.ID, o.Status, o.Valid, o.ValidationNote)
					}
				}
			}
		}
		if agg.CategoryBTotal != 24 || agg.CategoryBFalseNegatives != 0 {
			t.Errorf("%s Category B caught = %d/%d (%d FNs), want 24/24 (0 FNs)", tool, agg.CategoryBCaught, agg.CategoryBTotal, agg.CategoryBFalseNegatives)
			for _, r := range results {
				if r.Category == CategoryHazard && r.Outcomes[tool].FalseNegative {
					t.Errorf("  %s false negative on hazard %q (%s)", tool, r.ID, r.HazardKind)
				}
			}
		}
	}
}

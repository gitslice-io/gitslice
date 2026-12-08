package issue

import "testing"

func TestParseIssueRefs(t *testing.T) {
	refs := ParseIssueRefs("Fix crash (#2)", "This change fixes #1, also see #2 and resolves #3.")
	if len(refs) != 3 {
		t.Fatalf("expected 3 refs, got %+v", refs)
	}
	want := map[int64]string{1: "fixes", 2: "mentions", 3: "fixes"}
	for _, r := range refs {
		if want[r.Number] != r.Relation {
			t.Fatalf("ref #%d = %q, want %q", r.Number, r.Relation, want[r.Number])
		}
	}
}

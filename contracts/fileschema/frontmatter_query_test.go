package fileschema

import "testing"

func TestParseAndMatchFrontmatterQuery(t *testing.T) {
	preds, rest := ParseFrontmatterQuery(`fm:status=blocked fm:owner="growth-agent" payment retry`)
	if len(preds) != 2 {
		t.Fatalf("preds = %+v, want 2", preds)
	}
	if preds[0].Key != "status" || preds[0].Value != "blocked" {
		t.Fatalf("pred[0] = %+v", preds[0])
	}
	if preds[1].Key != "owner" || preds[1].Value != "growth-agent" {
		t.Fatalf("pred[1] = %+v", preds[1])
	}
	if rest != "payment retry" {
		t.Fatalf("rest = %q, want %q", rest, "payment retry")
	}

	md := []byte("---\nstatus: blocked\nowner: growth-agent\ntags:\n  - billing\n  - urgent\n---\n# Retry payment\n")
	if _, ok := MatchesFrontmatter(md, preds); !ok {
		t.Fatal("expected md to match status=blocked owner=growth-agent")
	}
	tagPreds, _ := ParseFrontmatterQuery("fm:tags=urgent")
	if _, ok := MatchesFrontmatter(md, tagPreds); !ok {
		t.Fatal("expected md list tag to match fm:tags=urgent")
	}
	wrongPreds, _ := ParseFrontmatterQuery("fm:status=approved")
	if _, ok := MatchesFrontmatter(md, wrongPreds); ok {
		t.Fatal("expected md not to match fm:status=approved")
	}
}

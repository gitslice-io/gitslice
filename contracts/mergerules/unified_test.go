package mergerules

import (
	"context"
	"testing"
)

func TestUnifiedConfigParseAndDualReadLookup(t *testing.T) {
	// Sequence shorthand
	fSeq, present, err := ParseConfig("/acme/app", []byte("version: 1\nmerge:\n  - paths: [\"go.sum\"]\n    merge: union\n"))
	if err != nil || !present || fSeq == nil || len(fSeq.Rules) != 1 || fSeq.Rules[0].Strategy != Union {
		t.Fatalf("ParseConfig(seq) = (%+v, %v, %v)", fSeq, present, err)
	}

	// Mapping form with merge_on_submit
	fMap, present, err := ParseConfig("/acme/app", []byte("version: 1\nmerge:\n  merge_on_submit: true\n  rules:\n    - paths: [\"**/*.lock\"]\n      merge: newest\n"))
	if err != nil || !present || fMap == nil || fMap.MergeOnSubmit == nil || !*fMap.MergeOnSubmit {
		t.Fatalf("ParseConfig(map) = (%+v, %v, %v)", fMap, present, err)
	}

	// Absent section
	if f, ok, err := ParseConfig("/acme/app", []byte("version: 1\nowners: []\n")); err != nil || ok || f != nil {
		t.Fatalf("ParseConfig(absent) = (%+v, %v, %v)", f, ok, err)
	}

	// Unified-only resolver for both rules and merge_on_submit
	files := map[string]string{
		"/acme/.gitslice/config.yaml":            "version: 1\nmerge:\n  merge_on_submit: true\n  rules:\n    - paths: [\"go.sum\"]\n      merge: newest\n",
		"/acme/app/.gitslice/config.yaml":        "version: 1\nmerge:\n  rules:\n    - paths: [\"go.sum\"]\n      merge: union\n",
		"/acme/app/strict/.gitslice/config.yaml": "version: 1\nmerge:\n  merge_on_submit: false\n",
	}
	resolver := NewResolver(func(_ context.Context, _, p string) ([]byte, bool, error) {
		v, ok := files[p]
		return []byte(v), ok, nil
	})

	if strat, ok, err := LookupWithResolver(context.Background(), resolver, "t1", "acme", "/acme/app/go.sum"); err != nil || !ok || strat != Union {
		t.Fatalf("LookupWithResolver(unified) = (%q, %v, %v), want union", strat, ok, err)
	}
	if enabled, ok, err := LookupMergeOnSubmitWithResolver(context.Background(), resolver, "t1", "acme", "/acme/app/go.sum"); err != nil || !ok || !enabled {
		t.Fatalf("LookupMergeOnSubmit(inherit parent config.yaml) = (%v, %v, %v), want (true, true, nil)", enabled, ok, err)
	}
	if enabled, ok, err := LookupMergeOnSubmitWithResolver(context.Background(), resolver, "t1", "acme", "/acme/app/strict/db.go"); err != nil || !ok || enabled {
		t.Fatalf("LookupMergeOnSubmit(unified false override) = (%v, %v, %v), want (false, true, nil)", enabled, ok, err)
	}
}

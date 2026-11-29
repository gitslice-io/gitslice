package checks

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestParsePartialIsolatesBrokenChecks(t *testing.T) {
	// Strict Parse rejects unknown fields at both check and nested build levels.
	strictCases := map[string]string{
		"check unknown field": `version: 1
checks:
  bad:
    run: echo hi
    future_field: true
`,
		"check.build unknown field": `version: 1
checks:
  bad:
    run: echo hi
    build:
      dockerfile: Dockerfile
      future_build_opt: true
`,
	}
	for name, src := range strictCases {
		if _, err := Parse([]byte(src)); err == nil {
			t.Fatalf("Parse(%s) = nil, want strict unknown-field error", name)
		}
	}

	// File-level structural errors still fail ParsePartial with a top-level error.
	fileLevelCases := map[string]string{
		"syntax error":        "version: 1\nchecks: [",
		"missing version":     "checks: {}",
		"unsupported version": "version: 2\nchecks: {}",
		"missing checks":      "version: 1\n",
		"unknown top key":     "version: 1\nfuture_top: 1\nchecks: {}",
		"unknown default key": "version: 1\ndefaults:\n  future_def: 1\nchecks: {}",
		"unknown service key": "version: 1\nservices:\n  db:\n    image: postgres:16\n    future_svc: 1\nchecks: {}",
	}
	for name, src := range fileLevelCases {
		if _, _, err := ParsePartial([]byte(src)); err == nil {
			t.Fatalf("ParsePartial(%s) = nil error, want top-level error", name)
		}
	}

	// Mixed file: valid checks survive while broken checks are isolated in problems.
	mixedYAML := []byte(`version: 1
defaults:
  timeout: 5m
checks:
  unit:
    run: go test ./...
    required: true
  lint:
    run: go vet ./...
  future-top:
    run: echo top
    future_field: true
  future-build:
    run: echo build
    build:
      dockerfile: Dockerfile
      future_build_opt: 123
  bad-timeout:
    run: echo t
    timeout: nope
  "bad/name":
    run: echo badname
`)

	if _, err := Parse(mixedYAML); err == nil {
		t.Fatal("Parse(mixedYAML) = nil, want strict error")
	}

	file, problems, err := ParsePartial(mixedYAML)
	if err != nil {
		t.Fatalf("ParsePartial(mixedYAML) unexpected top-level err: %v", err)
	}
	if got := sortedCheckNames(file.Checks); !reflect.DeepEqual(got, []string{"lint", "unit"}) {
		t.Fatalf("valid checks = %v, want [lint unit]", got)
	}
	if !reflect.DeepEqual(file.Problems, problems) {
		t.Fatalf("file.Problems = %+v != returned problems = %+v", file.Problems, problems)
	}
	wantProblemNames := []string{"bad-timeout", "bad/name", "future-build", "future-top"}
	var gotProblemNames []string
	probByName := map[string]string{}
	for _, p := range problems {
		gotProblemNames = append(gotProblemNames, p.Name)
		probByName[p.Name] = p.Message
	}
	if !reflect.DeepEqual(gotProblemNames, wantProblemNames) {
		t.Fatalf("problem names = %v, want %v (problems=%+v)", gotProblemNames, wantProblemNames, problems)
	}
	if !strings.Contains(probByName["future-top"], "future_field") {
		t.Fatalf("future-top problem = %q, want mention of future_field", probByName["future-top"])
	}
	if !strings.Contains(probByName["future-build"], "future_build_opt") {
		t.Fatalf("future-build problem = %q, want mention of future_build_opt", probByName["future-build"])
	}
}

func TestResolveListAndRequiredIsolateBrokenSiblingCheck(t *testing.T) {
	ctx := context.Background()
	files := fakeTreeReader{
		"/.gitslice/checks.yaml": []byte(`version: 1
checks:
  unit:
    run: go test ./...
    required: true
  lint:
    run: go vet ./...
  future:
    run: echo future
    future_field: true
`),
		"web/.gitslice/checks.yaml": []byte(`version: 1
checks:
  build:
    run: npm run build
  experimental:
    run: npm run exp
    future_web_field: true
`),
	}
	resolver := NewResolver(files)

	// 1. ResolvePlan runs valid sibling checks (lint, unit) and records future in Errored.
	plan, err := ResolveWithResolver(ctx, resolver, "tree_1", []string{"app.go"}, []string{"/"}, nil)
	if err != nil {
		t.Fatalf("ResolveWithResolver: %v", err)
	}
	if got := runnableNames(plan); !reflect.DeepEqual(got, []string{"lint", "unit"}) {
		t.Fatalf("runnable names = %v, want [lint unit]", got)
	}
	if got := erroredNames(plan); !reflect.DeepEqual(got, []string{"future"}) {
		t.Fatalf("errored names = %v, want [future]", got)
	}
	if !strings.Contains(plan.Errored[0].Reason, "future_field") {
		t.Fatalf("errored reason = %q, want mention of future_field", plan.Errored[0].Reason)
	}

	// 2. Undiscovered file with a broken sibling: valid required check skips cleanly,
	// broken required check errors with its message, and missing required check reports missing.
	planReq, err := ResolveWithResolver(
		ctx,
		resolver,
		"tree_1",
		[]string{"README.md"},
		[]string{"/"},
		[]string{"web/build", "web/experimental", "web/missing"},
	)
	if err != nil {
		t.Fatalf("ResolveWithResolver(required): %v", err)
	}
	if got := skippedNames(planReq); !reflect.DeepEqual(got, []string{"web/build"}) {
		t.Fatalf("skipped names = %v, want [web/build]", got)
	}
	erroredByName := map[string]string{}
	for _, e := range planReq.Errored {
		erroredByName[e.Name] = e.Reason
	}
	if !strings.Contains(erroredByName["web/experimental"], "future_web_field") {
		t.Fatalf("web/experimental error = %q, want mention of future_web_field", erroredByName["web/experimental"])
	}
	if erroredByName["web/missing"] != "required check has no definition in this revision" {
		t.Fatalf("web/missing error = %q, want missing definition message", erroredByName["web/missing"])
	}

	// 3. ListForFolder returns valid checks AND per-check problems.
	listed, problems, err := ListForFolder(ctx, resolver, "tree_1", "/")
	if err != nil {
		t.Fatalf("ListForFolder: %v", err)
	}
	var listedIDs []string
	for _, c := range listed {
		listedIDs = append(listedIDs, c.ID)
	}
	if !reflect.DeepEqual(listedIDs, []string{"lint", "unit"}) {
		t.Fatalf("ListForFolder ids = %v, want [lint unit]", listedIDs)
	}
	if len(problems) != 1 || !strings.Contains(problems[0].Message, "future_field") {
		t.Fatalf("ListForFolder problems = %+v, want 1 problem mentioning future_field", problems)
	}

	// 4. RequiredForPaths still enforces valid required sibling checks despite broken check.
	req, err := RequiredForPaths(ctx, resolver, "tree_1", []string{"app.go"})
	if err != nil {
		t.Fatalf("RequiredForPaths: %v", err)
	}
	if !reflect.DeepEqual(req, []string{"unit"}) {
		t.Fatalf("RequiredForPaths = %v, want [unit]", req)
	}
}

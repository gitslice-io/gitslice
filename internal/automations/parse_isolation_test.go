package automations

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
)

func TestParsePartialIsolatesUnknownFieldsAtAllNestingDepths(t *testing.T) {
	// Every nested unknown field case must fail strict Parse().
	strictCases := map[string]string{
		"top-level automation field": `version: 1
automations:
  bad:
    on: [push]
    future_flag: true
    action: {worker: a.js}
`,
		"action field": `version: 1
automations:
  bad:
    on: [push]
    action:
      future_kind: true
      worker: a.js
`,
		"action.bash field": `version: 1
automations:
  bad:
    on: [push]
    action:
      bash:
        run: echo hi
        future_field: true
`,
		"action.bash.cache item field": `version: 1
automations:
  bad:
    on: [push]
    action:
      bash:
        run: echo hi
        cache:
          - key: k1
            paths: [/tmp/cache]
            future_cache_opt: true
`,
		"action.steps item field": `version: 1
automations:
  bad:
    on: [push]
    action:
      steps:
        - id: s1
          future_step_opt: true
          bash:
            run: echo hi
`,
		"action.steps.bash field": `version: 1
automations:
  bad:
    on: [push]
    action:
      steps:
        - id: s1
          bash:
            run: echo hi
            future_field: true
`,
		"action.http field": `version: 1
automations:
  bad:
    on: [push]
    action:
      http:
        url: https://example.com/hook
        future_http_opt: true
`,
		"inputs spec field": `version: 1
automations:
  bad:
    on: [manual]
    inputs:
      env:
        type: string
        future_input_opt: true
    action:
      bash:
        run: echo hi
`,
		"manual policy field": `version: 1
automations:
  bad:
    on: [manual]
    manual:
      require_human: true
      future_manual_opt: true
    action:
      bash:
        run: echo hi
`,
	}
	for name, src := range strictCases {
		if _, err := Parse([]byte(src)); err == nil {
			t.Fatalf("Parse(%s) = nil, want strict unknown-field error", name)
		}
	}

	// File-level structural errors must still return a top-level *ParseError from ParsePartial.
	fileLevelCases := map[string]string{
		"syntax error":        "version: 1\nautomations: [",
		"missing version":     "automations: {}",
		"unsupported version": "version: 2\nautomations: {}",
		"missing automations": "version: 1\n",
		"unknown top key":     "version: 1\nfuture_top: 1\nautomations: {}",
	}
	for name, src := range fileLevelCases {
		if _, _, err := ParsePartial([]byte(src)); err == nil {
			t.Fatalf("ParsePartial(%s) = nil error, want top-level ParseError", name)
		} else {
			var pe *ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("ParsePartial(%s) err = %T, want *ParseError", name, err)
			}
		}
	}

	// Mixed file: valid siblings survive while every broken automation is reported individually.
	mixedYAML := []byte(`version: 1
automations:
  ci:
    on: [changeset.created, changeset.updated]
    action:
      check: [test]
  deploy-server:
    on: [push, manual]
    action:
      bash:
        run: echo deploy-server
  deploy-server-vm:
    on: [push, manual]
    action:
      steps:
        - id: rollout
          bash:
            run: echo vm
            future_runs_on_v2: true
  bad-bash-field:
    on: [push]
    action:
      bash:
        run: echo hi
        future_field: 42
  bad-validation:
    on: [nonexistent.event]
    action:
      worker: a.js
  "bad name":
    on: [push]
    action:
      worker: a.js
  empty-body:
`)

	// Strict Parse still fails on the mixed file.
	if _, err := Parse(mixedYAML); err == nil {
		t.Fatal("Parse(mixedYAML) = nil, want error")
	}

	file, problems, err := ParsePartial(mixedYAML)
	if err != nil {
		t.Fatalf("ParsePartial(mixedYAML) unexpected top-level err: %v", err)
	}
	if got := sortedNames(file.Automations); !reflect.DeepEqual(got, []string{"ci", "deploy-server"}) {
		t.Fatalf("valid automations = %v, want [ci deploy-server]", got)
	}
	wantProblemNames := []string{"bad name", "bad-bash-field", "bad-validation", "deploy-server-vm", "empty-body"}
	var gotProblemNames []string
	probByName := map[string]string{}
	for _, p := range problems {
		gotProblemNames = append(gotProblemNames, p.Name)
		probByName[p.Name] = p.Message
	}
	if !reflect.DeepEqual(gotProblemNames, wantProblemNames) {
		t.Fatalf("problem names = %v, want %v (problems=%+v)", gotProblemNames, wantProblemNames, problems)
	}
	if !strings.Contains(probByName["deploy-server-vm"], "future_runs_on_v2") {
		t.Fatalf("deploy-server-vm problem = %q, want mention of future_runs_on_v2", probByName["deploy-server-vm"])
	}
	if !strings.Contains(probByName["bad-bash-field"], "future_field") {
		t.Fatalf("bad-bash-field problem = %q, want mention of future_field", probByName["bad-bash-field"])
	}
	if !strings.Contains(probByName["empty-body"], "on is required") {
		t.Fatalf("empty-body problem = %q, want mention of on is required", probByName["empty-body"])
	}
}

func TestParsePartialSupportsYAMLAliases(t *testing.T) {
	yamlWithAlias := []byte(`version: 1
automations:
  base: &base
    on: [push]
    action:
      bash:
        run: echo base
  derived:
    <<: *base
    action:
      bash:
        run: echo derived
`)
	file, err := Parse(yamlWithAlias)
	if err != nil {
		t.Fatalf("Parse(yamlWithAlias): %v", err)
	}
	if file.Automations["derived"].Action.Bash == nil || file.Automations["derived"].Action.Bash.Run != "echo derived" {
		t.Fatalf("derived = %+v", file.Automations["derived"])
	}
}

func TestResolveListAndCheckSkippedIsolateBrokenSibling(t *testing.T) {
	ctx := context.Background()
	tree := mapTree{
		"/acme/.gitslice/automations.yaml": `version: 1
automations:
  ci:
    on: [changeset.created, changeset.updated]
    paths: ["**/*.go"]
    checks: [unit]
    action:
      worker: ci.js
  deploy-server:
    on: [push, manual]
    action:
      bash:
        run: echo deploy-server
  deploy-server-vm:
    on: [push, manual]
    action:
      steps:
        - id: rollout
          bash:
            run: echo vm
            future_field: true
`,
	}

	// 1. Push event still fires deploy-server while reporting deploy-server-vm as a problem.
	push := Event{
		Kind:    EventPush,
		Account: "acme",
		Ref:     "refs/global/main",
		Changes: []Change{{Path: "/acme/main.go", Kind: ChangeModified}},
	}
	matches, problems, err := Resolve(ctx, tree, "root", push)
	if err != nil {
		t.Fatalf("Resolve(push): %v", err)
	}
	if got := ids(matches); !reflect.DeepEqual(got, []string{"deploy-server"}) {
		t.Fatalf("push matches = %v, want [deploy-server]", got)
	}
	if len(problems) != 1 || problems[0].Name != "deploy-server-vm" || !strings.Contains(problems[0].Message, "future_field") {
		t.Fatalf("push problems = %+v, want 1 problem for deploy-server-vm", problems)
	}

	// 2. Manual resolve for valid sibling succeeds without unrelated problem noise.
	matches, problems, err = Resolve(ctx, tree, "root", Event{Kind: EventManual, Account: "acme", Only: "deploy-server"})
	if err != nil {
		t.Fatalf("Resolve(manual valid): %v", err)
	}
	if got := ids(matches); !reflect.DeepEqual(got, []string{"deploy-server"}) {
		t.Fatalf("manual valid matches = %v, want [deploy-server]", got)
	}
	if len(problems) != 0 {
		t.Fatalf("manual valid problems = %+v, want none", problems)
	}

	// 3. Manual resolve for broken automation reports its specific problem.
	matches, problems, err = Resolve(ctx, tree, "root", Event{Kind: EventManual, Account: "acme", Only: "deploy-server-vm"})
	if err != nil {
		t.Fatalf("Resolve(manual broken): %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("manual broken matches = %v, want none", ids(matches))
	}
	if len(problems) != 1 || problems[0].Name != "deploy-server-vm" || !strings.Contains(problems[0].Message, "future_field") {
		t.Fatalf("manual broken problems = %+v, want deploy-server-vm problem", problems)
	}

	// 4. Manual resolve for nonexistent automation reports neither matches nor sibling problems.
	matches, problems, err = Resolve(ctx, tree, "root", Event{Kind: EventManual, Account: "acme", Only: "does-not-exist"})
	if err != nil {
		t.Fatalf("Resolve(manual missing): %v", err)
	}
	if len(matches) != 0 || len(problems) != 0 {
		t.Fatalf("manual missing = (%v, %+v), want empty", ids(matches), problems)
	}

	// 5. List still returns valid automations alongside the broken sibling problem.
	listed, listProblems, err := List(ctx, tree, "root", "acme", "/acme")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := ids(listed); !reflect.DeepEqual(got, []string{"ci", "deploy-server"}) {
		t.Fatalf("List ids = %v, want [ci deploy-server]", got)
	}
	if len(listProblems) != 1 || listProblems[0].Name != "deploy-server-vm" {
		t.Fatalf("List problems = %+v, want 1 problem for deploy-server-vm", listProblems)
	}

	// 6. CheckSkipped still sees valid sibling ci declaring check "unit".
	skipped, declared, err := CheckSkipped(ctx, tree, "root", "acme", "refs/global/main", "unit", []Change{{Path: "/acme/README.md", Kind: ChangeModified}})
	if err != nil {
		t.Fatalf("CheckSkipped: %v", err)
	}
	if !declared || !skipped {
		t.Fatalf("CheckSkipped(README.md) = (skipped=%v, declared=%v), want (true, true)", skipped, declared)
	}
	skipped, declared, err = CheckSkipped(ctx, tree, "root", "acme", "refs/global/main", "unit", []Change{{Path: "/acme/main.go", Kind: ChangeModified}})
	if err != nil {
		t.Fatalf("CheckSkipped(main.go): %v", err)
	}
	if !declared || skipped {
		t.Fatalf("CheckSkipped(main.go) = (skipped=%v, declared=%v), want (false, true)", skipped, declared)
	}
}

func TestResolveTemplateIsolatesBrokenSibling(t *testing.T) {
	ctx := context.Background()
	tree := mapTree{
		"/acme/shared/.gitslice/automations.yaml": `version: 1
automations:
  deploy-worker:
    on: [call]
    action:
      bash:
        run: echo deploy-worker
  broken-template:
    on: [call]
    action:
      bash:
        run: echo broken
        future_template_opt: true
  broken-sibling:
    on: [push]
    action:
      steps:
        - id: s1
          bash:
            run: echo sibling
            future_step_opt: true
`,
	}

	// Valid template loads cleanly despite broken siblings in the same file.
	goodRef, err := ParseUsesRef("/acme/shared/deploy-worker")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	loaded, err := ResolveTemplate(ctx, tree, nil, "acme", "sha256:11111111", "root", goodRef)
	if err != nil {
		t.Fatalf("ResolveTemplate(deploy-worker) unexpected err: %v", err)
	}
	if loaded.Automation.Action.Bash == nil || loaded.Automation.Action.Bash.Run != "echo deploy-worker" {
		t.Fatalf("loaded = %+v", loaded.Automation)
	}

	// Requested broken template fails clearly with ErrInvalid and its specific field error.
	badRef, err := ParseUsesRef("/acme/shared/broken-template")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	if _, err := ResolveTemplate(ctx, tree, nil, "acme", "sha256:11111111", "root", badRef); !errors.Is(err, storage.ErrInvalid) || !strings.Contains(err.Error(), "future_template_opt") {
		t.Fatalf("ResolveTemplate(broken-template) err = %v, want ErrInvalid mentioning future_template_opt", err)
	}

	// Missing template still returns ErrNotFound even when siblings have problems.
	missingRef, err := ParseUsesRef("/acme/shared/missing")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	if _, err := ResolveTemplate(ctx, tree, nil, "acme", "sha256:11111111", "root", missingRef); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ResolveTemplate(missing) err = %v, want ErrNotFound", err)
	}
}

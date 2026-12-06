package hooks

import (
	"testing"
	"time"
)

func TestParseAndMatch(t *testing.T) {
	yamlData := []byte(`version: 1
hooks:
  - name: format-go
    events: [pre-create, pre-modify]
    paths: ["**/*.go"]
    run: "gofmt -w $GS_CHANGED_FILES"
    timeout: 30s
    autofix: true
  - name: lint-all
    run: "make lint"
  - name: msg-check
    events: [commit-msg]
    run: "grep -qE '^(feat|fix):' <<< \"$GS_MESSAGE\""
`)

	f, err := Parse("/acme/app", yamlData)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(f.Hooks) != 3 {
		t.Fatalf("len(Hooks) = %d, want 3", len(f.Hooks))
	}
	if f.Hooks[0].Timeout != 30*time.Second || !f.Hooks[0].Autofix {
		t.Fatalf("hook[0] = %+v", f.Hooks[0])
	}
	if len(f.Hooks[1].Events) != 2 || !f.Hooks[1].HasEvent(EventPreCreate) || !f.Hooks[1].HasEvent(EventPreModify) {
		t.Fatalf("hook[1] default events = %v", f.Hooks[1].Events)
	}

	changed := []string{"/acme/app/pkg/a.go", "/acme/app/README.md", "/acme/other/b.go"}
	matched := f.Match(EventPreCreate, changed)
	if len(matched) != 2 {
		t.Fatalf("Match(pre-create) = %+v, want 2 hooks", matched)
	}
	if matched[0].Hook.Name != "format-go" || len(matched[0].MatchedPaths) != 1 || matched[0].MatchedPaths[0] != "/acme/app/pkg/a.go" {
		t.Fatalf("matched[0] = %+v", matched[0])
	}
	if matched[1].Hook.Name != "lint-all" || len(matched[1].MatchedPaths) != 2 {
		t.Fatalf("matched[1] = %+v", matched[1])
	}

	msgMatched := f.Match(EventCommitMsg, changed)
	if len(msgMatched) != 1 || msgMatched[0].Hook.Name != "msg-check" {
		t.Fatalf("Match(commit-msg) = %+v", msgMatched)
	}
}

func TestParseValidationErrors(t *testing.T) {
	cases := map[string]string{
		"bad version":      "version: 2\nhooks: []\n",
		"unknown field":    "version: 1\nextra: true\nhooks: []\n",
		"missing run":      "version: 1\nhooks:\n  - name: a\n",
		"duplicate name":   "version: 1\nhooks:\n  - name: a\n    run: true\n  - name: a\n    run: true\n",
		"bad event":        "version: 1\nhooks:\n  - name: a\n    events: [pre-push]\n    run: true\n",
		"abs path glob":    "version: 1\nhooks:\n  - name: a\n    paths: [\"/etc/**\"]\n    run: true\n",
		"escaping workdir": "version: 1\nhooks:\n  - name: a\n    working_dir: \"../secret\"\n    run: true\n",
		"huge timeout":     "version: 1\nhooks:\n  - name: a\n    timeout: 2h\n    run: true\n",
	}
	for name, body := range cases {
		if _, err := Parse("/acme/app", []byte(body)); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

package automations

import (
	"context"
	"encoding/json"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const mirroredAutomationsYAML = `
version: 1
automations:
  github-ci:
    on: [changeset.mirrored]
    paths: ["**/*.go"]
    checks: [gh-ci]
    action:
      worker: ./ci.js
  mirrored-bash:
    on: [changeset.mirrored]
    action:
      bash:
        run: echo "$GITSLICE_EVENT"
`

func TestChangesetMirroredParseResolveAndCheckSkipped(t *testing.T) {
	file, err := Parse([]byte(mirroredAutomationsYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ci := file.Automations["github-ci"]
	if ci.Concurrency != ConcurrencyCancelSuperseded {
		t.Fatalf("github-ci concurrency = %q, want %q", ci.Concurrency, ConcurrencyCancelSuperseded)
	}
	if len(ci.Checks) != 1 || ci.Checks[0] != "gh-ci" {
		t.Fatalf("github-ci checks = %+v", ci.Checks)
	}
	bashAuto := file.Automations["mirrored-bash"]
	if bashAuto.Action.Bash == nil || bashAuto.Action.Bash.Checkout != BashCheckoutNone {
		t.Fatalf("mirrored-bash checkout = %+v, want none", bashAuto.Action.Bash)
	}

	tree := mapTree{
		"/acme/payment/.gitslice/automations.yaml": mirroredAutomationsYAML,
	}
	ctx := context.Background()

	// Matching Go file triggers both automations; CheckSkipped returns skipped=false, declared=true.
	goChanges := []Change{{Path: "/acme/payment/handler.go", Kind: ChangeModified}}
	matches, problems, err := Resolve(ctx, tree, "root", Event{
		Kind:    EventChangesetMirrored,
		Account: "acme",
		Ref:     DefaultRef,
		Changes: goChanges,
	})
	if err != nil || len(problems) != 0 || len(matches) != 2 {
		t.Fatalf("Resolve(go) = matches=%d problems=%+v err=%v", len(matches), problems, err)
	}
	skipped, declared, err := CheckSkipped(ctx, tree, "root", "acme", DefaultRef, "payment/gh-ci", goChanges)
	if err != nil || skipped || !declared {
		t.Fatalf("CheckSkipped(go) = (%v, %v, %v), want (false, true, nil)", skipped, declared, err)
	}

	// Non-matching docs file skips github-ci; CheckSkipped returns skipped=true, declared=true.
	docChanges := []Change{{Path: "/acme/payment/README.md", Kind: ChangeModified}}
	matches, problems, err = Resolve(ctx, tree, "root", Event{
		Kind:    EventChangesetMirrored,
		Account: "acme",
		Ref:     DefaultRef,
		Changes: docChanges,
	})
	if err != nil || len(problems) != 0 || len(matches) != 1 || matches[0].Name != "mirrored-bash" {
		t.Fatalf("Resolve(docs) = matches=%+v problems=%+v err=%v", matches, problems, err)
	}
	skipped, declared, err = CheckSkipped(ctx, tree, "root", "acme", DefaultRef, "payment/gh-ci", docChanges)
	if err != nil || !skipped || !declared {
		t.Fatalf("CheckSkipped(docs) = (%v, %v, %v), want (true, true, nil)", skipped, declared, err)
	}
}

func TestEngineFanOutChangesetMirroredPayloadAndSupersede(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/payment/handler.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 10},
	}, []string{"/acme/payment/handler.go"})

	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "sha256:base1",
		Title:          "Wire mirrored CI",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps1, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/handler.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/handler.go", BlobId: "b1", ContentHash: "sha256:h2", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	tree := mapTree{
		"/acme/payment/.gitslice/automations.yaml": mirroredAutomationsYAML,
	}
	engine := NewEngine(Stores{
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, Options{
		Tree: tree,
	})

	mirrorData := `{"git_sha":"abc123456789","ref":"refs/heads/gitslice/cs-1234567890","remote_url":"https://github.com/acme/payment.git","branch":"main","owner":"acme","repo":"payment"}`
	ev1 := storage.Event{
		ID:           "evt_mirrored_1",
		Kind:         storage.EventChangesetMirrored,
		SliceID:      slice.Id,
		ChangesetID:  cs.Id,
		PatchsetID:   ps1.Id,
		CommitID:     "sha256:base1",
		TargetRef:    storage.DefaultTargetRef,
		ChangedPaths: []string{"/acme/payment/handler.go"},
		Data:         mirrorData,
	}
	if err := engine.FanOut(ctx, ev1, storage.EventEntities{}, nil); err != nil {
		t.Fatalf("FanOut ev1: %v", err)
	}

	runs, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		Account:      "acme",
		AutomationID: "payment/github-ci",
		Limit:        10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListAutomationRuns = %+v, err=%v", runs, err)
	}
	run1 := runs[0]
	if run1.EventKind != EventChangesetMirrored || run1.ChangesetID != cs.Id || run1.PatchsetID != ps1.Id {
		t.Fatalf("run1 = %+v", run1)
	}
	var spec RunSpec
	if err := json.Unmarshal(run1.Spec, &spec); err != nil {
		t.Fatalf("unmarshal spec: %v", err)
	}
	if len(spec.Automation.Checks) != 1 || spec.Automation.Checks[0] != "gh-ci" {
		t.Fatalf("run1 spec checks = %+v", spec.Automation.Checks)
	}
	var payload map[string]any
	if err := json.Unmarshal(run1.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	mirrorObj, ok := payload["mirror"].(map[string]any)
	if !ok {
		t.Fatalf("payload missing mirror object: %s", string(run1.Payload))
	}
	if mirrorObj["git_sha"] != "abc123456789" ||
		mirrorObj["ref"] != "refs/heads/gitslice/cs-1234567890" ||
		mirrorObj["remote_url"] != "https://github.com/acme/payment.git" ||
		mirrorObj["branch"] != "main" ||
		mirrorObj["owner"] != "acme" ||
		mirrorObj["repo"] != "payment" {
		t.Fatalf("payload.mirror = %+v", mirrorObj)
	}

	// Patchset 2 mirrored cancels superseded run1 via default cancel-superseded.
	ps2, err := mem.Changesets.AddPatchset(ctx, cs.Id, ps1.Id, &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/handler.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/handler.go", BlobId: "b2", ContentHash: "sha256:h3", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ev2 := storage.Event{
		ID:           "evt_mirrored_2",
		Kind:         storage.EventChangesetMirrored,
		SliceID:      slice.Id,
		ChangesetID:  cs.Id,
		PatchsetID:   ps2.Id,
		CommitID:     "sha256:base1",
		TargetRef:    storage.DefaultTargetRef,
		ChangedPaths: []string{"/acme/payment/handler.go"},
		Data:         `{"git_sha":"def987654321","ref":"refs/heads/gitslice/cs-1234567890","remote_url":"https://github.com/acme/payment.git","branch":"main","owner":"acme","repo":"payment"}`,
	}
	if err := engine.FanOut(ctx, ev2, storage.EventEntities{}, nil); err != nil {
		t.Fatalf("FanOut ev2: %v", err)
	}
	got1, _ := mem.Automations.GetAutomationRun(ctx, run1.ID)
	if got1.Status != storage.AutomationRunCanceled {
		t.Fatalf("run1 status after ps2 = %q, want canceled", got1.Status)
	}
}

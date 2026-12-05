package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type crossWorkspaceTestEnv struct {
	t      *testing.T
	ctx    context.Context
	mem    *memory.Stores
	home   string
	addr   string
	token  string
	userID string
}

func newCrossWorkspaceTestEnv(t *testing.T) *crossWorkspaceTestEnv {
	t.Helper()
	ctx := context.Background()
	tokens := map[string]string{}
	addr, mem := startAgentSignupServerWithStores(t, true, tokens)
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-alice-xws", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.SetVerifiedEmails(ctx, aliceID, storage.ProviderService, []string{"alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.Create(ctx, aliceID, &corev1.SliceRef{Account: "alice", Slice: "app"}, []string{"/alice/app"}, "private", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.Create(ctx, aliceID, &corev1.SliceRef{Account: "alice", Slice: "other"}, []string{"/alice/other"}, "private", 0); err != nil {
		t.Fatal(err)
	}
	token := "tok_alice_xws"
	tokens[token] = aliceID
	home := t.TempDir()
	seed := Runner{Home: home, Dir: home, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if err := seed.writeUserConfig(UserConfig{ServerAddr: addr, Token: token, SubjectID: aliceID}); err != nil {
		t.Fatal(err)
	}
	return &crossWorkspaceTestEnv{t: t, ctx: ctx, mem: mem, home: home, addr: addr, token: token, userID: aliceID}
}

func (e *crossWorkspaceTestEnv) run(dir string, args ...string) (string, string, error) {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	r := Runner{Home: e.home, Dir: dir, Stdout: &stdout, Stderr: &stderr}
	err := r.Run(e.ctx, args)
	return stdout.String(), stderr.String(), err
}

func (e *crossWorkspaceTestEnv) mustRun(dir string, args ...string) string {
	e.t.Helper()
	out, errOut, err := e.run(dir, args...)
	if err != nil {
		e.t.Fatalf("gs %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}

func (e *crossWorkspaceTestEnv) writeAndPublish(path, content string) string {
	e.t.Helper()
	out := e.mustRun(e.home, "fs", "write", path, "--text", content, "--no-submit", "--json")
	var resp struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.ChangesetID == "" {
		e.t.Fatalf("unexpected fs write output %q: %v", out, err)
	}
	cs, err := e.mem.Changesets.Get(e.ctx, resp.ChangesetID)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.mem.Changesets.Submit(e.ctx, cs.Id, cs.CurrentPatchsetId); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.mem.Changesets.PublishPending(e.ctx, 10); err != nil {
		e.t.Fatal(err)
	}
	updated, err := e.mem.Changesets.Get(e.ctx, cs.Id)
	if err != nil {
		e.t.Fatal(err)
	}
	return updated.CommitId
}

func TestCrossWorkspaceCreateBaseAttachesToParentStackAndStandaloneDraft(t *testing.T) {
	env := newCrossWorkspaceTestEnv(t)
	env.writeAndPublish("/alice/app/shared.txt", "base\n")

	// Workspace 1 creates parent changeset modifying shared.txt and adding parent.txt.
	ws1 := filepath.Join(t.TempDir(), "ws1")
	env.mustRun(env.home, "init", "alice:app", ws1)
	if err := os.WriteFile(filepath.Join(ws1, "alice", "app", "shared.txt"), []byte("from-parent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws1, "alice", "app", "parent.txt"), []byte("parent-only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var parentOut changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws1, "create", "-m", "parent layer", "--json")), &parentOut); err != nil {
		t.Fatal(err)
	}
	parentCS, err := env.mem.Changesets.Get(env.ctx, parentOut.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}

	// Workspace 2 is a fresh workspace (ActiveStackID == "") without parent's edits on disk.
	ws2 := filepath.Join(t.TempDir(), "ws2")
	env.mustRun(env.home, "init", "alice:app", ws2)
	if err := os.WriteFile(filepath.Join(ws2, "alice", "app", "child.txt"), []byte("from-child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var childOut changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws2, "create", "--base", parentCS.Id, "-m", "child layer", "--json")), &childOut); err != nil {
		t.Fatal(err)
	}
	if childOut.StackID != parentOut.StackID {
		t.Fatalf("child stack = %q, want parent stack %q", childOut.StackID, parentOut.StackID)
	}
	childCS, err := env.mem.Changesets.Get(env.ctx, childOut.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}
	if childCS.ParentChangesetId != parentCS.Id {
		t.Fatalf("child parent = %q, want %q", childCS.ParentChangesetId, parentCS.Id)
	}
	// Child delta must only contain child.txt (must NOT revert shared.txt or delete parent.txt).
	childPS := currentPatchset(childCS)
	if got := changedPathsFromEdits(childPS.FileEdits); !reflect.DeepEqual(got, []string{"/alice/app/child.txt"}) {
		t.Fatalf("child edits = %v, want [/alice/app/child.txt]", got)
	}
	// Untouched parent files must now be materialized in ws2 so ws2 matches the effective tree.
	if data, err := os.ReadFile(filepath.Join(ws2, "alice", "app", "shared.txt")); err != nil || string(data) != "from-parent\n" {
		t.Fatalf("ws2 shared.txt = (%q, %v), want from-parent", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(ws2, "alice", "app", "parent.txt")); err != nil || string(data) != "parent-only\n" {
		t.Fatalf("ws2 parent.txt = (%q, %v), want parent-only", string(data), err)
	}
	// Local workspace state points to parent's stack and the new child changeset.
	ws2Runner := Runner{Home: env.home, Dir: ws2}
	st2, err := ws2Runner.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st2.ActiveStackID != parentOut.StackID || st2.CurrentChangesetID != childOut.ChangesetID || st2.CurrentPatchsetID != childOut.PatchsetID {
		t.Fatalf("ws2 state = %+v", st2)
	}

	// Workspace 3 starts on a standalone draft (gs cs create), and Workspace 4 stacks on it via --base.
	ws3 := filepath.Join(t.TempDir(), "ws3")
	env.mustRun(env.home, "init", "alice:app", ws3)
	if err := os.WriteFile(filepath.Join(ws3, "alice", "app", "standalone.txt"), []byte("solo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var soloOut changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws3, "cs", "create", "-m", "standalone root", "--json")), &soloOut); err != nil {
		t.Fatal(err)
	}
	if soloOut.StackID != "" {
		t.Fatalf("expected standalone changeset with empty stack id, got %q", soloOut.StackID)
	}
	ws4 := filepath.Join(t.TempDir(), "ws4")
	env.mustRun(env.home, "init", "alice:app", ws4)
	if err := os.WriteFile(filepath.Join(ws4, "alice", "app", "on_solo.txt"), []byte("stacked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var onSoloOut changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws4, "create", "--base", soloOut.ChangesetID, "-m", "stacked on standalone", "--json")), &onSoloOut); err != nil {
		t.Fatal(err)
	}
	if onSoloOut.StackID == "" {
		t.Fatal("expected new stack id after adopting standalone draft")
	}
	soloAfter, err := env.mem.Changesets.Get(env.ctx, soloOut.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}
	if soloAfter.StackId != onSoloOut.StackID {
		t.Fatalf("standalone draft stack_id = %q, want %q", soloAfter.StackId, onSoloOut.StackID)
	}
	onSoloCS, err := env.mem.Changesets.Get(env.ctx, onSoloOut.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}
	if onSoloCS.ParentChangesetId != soloOut.ChangesetID {
		t.Fatalf("child parent = %q, want %q", onSoloCS.ParentChangesetId, soloOut.ChangesetID)
	}
	if got := changedPathsFromEdits(currentPatchset(onSoloCS).FileEdits); !reflect.DeepEqual(got, []string{"/alice/app/on_solo.txt"}) {
		t.Fatalf("stacked-on-standalone edits = %v, want [/alice/app/on_solo.txt]", got)
	}
}

func TestCrossWorkspaceCreateBaseInLazyWorkspace(t *testing.T) {
	ctx := context.Background()
	addr, fake := startFakeFastPathServer(t)
	fx := setupLiveLazyFixture(t, addr, map[string]string{
		"/acme/app/main.go": "package main\nfunc main() {}\n",
	})

	// Seed a parent changeset in a stack on the fake server, while the lazy
	// workspace itself has NO ActiveStackID yet (fresh lazy workspace).
	parentCS := &corev1.Changeset{
		Id:                "cs_parent_lazy",
		Handle:            "parent-lazy",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-1",
		Status:            "draft",
		StackId:           "stk_remote",
		CurrentPatchsetId: "ps_parent_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_parent_1",
			Number:       1,
			BaseCommitId: "commit-1",
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        "/acme/app/parent_only.go",
				ContentHash: "sha256:parent_only",
				Mode:        0o100644,
			}},
		}},
	}
	fake.mu.Lock()
	fake.changesets[parentCS.Id] = parentCS
	fake.changesets[parentCS.Handle] = parentCS
	fake.stacks["stk_remote"] = &corev1.ChangesetStack{
		Id:             "stk_remote",
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:   "commit-1",
		Status:         "open",
		RootEntryId:    parentCS.Id,
		Entries: []*corev1.ChangesetStackEntry{{
			StackId:     "stk_remote",
			ChangesetId: parentCS.Id,
			Changeset:   parentCS,
		}},
	}
	fake.mu.Unlock()

	// Only edit a child file in the lazy workspace (parent_only.go is NOT in local layer).
	if err := fx.layer.WriteFile("/acme/app/child_lazy.go", []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Run gs create --base parent-lazy (using handle!).
	if err := fx.r.runStackCreate(ctx, commandOptions{}, "lazy child", "", "parent-lazy", false, false, false, createSubmitOptions{}, emptyChangesetOptions{}, reviewOptions{}); err != nil {
		t.Fatalf("lazy cross-workspace create --base failed: %v", err)
	}
	if got := changedPathsFromEdits(fake.lastEdits); !reflect.DeepEqual(got, []string{"/acme/app/child_lazy.go"}) {
		t.Fatalf("lazy cross-workspace edits = %v, want [/acme/app/child_lazy.go]", got)
	}
	st, err := fx.r.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveStackID != "stk_remote" || st.CurrentChangesetID == "" {
		t.Fatalf("lazy workspace state after cross-workspace create = %+v", st)
	}
}

func TestInitChangesetMaterializesOpenChangesetAndStackState(t *testing.T) {
	env := newCrossWorkspaceTestEnv(t)
	baseCommit := env.writeAndPublish("/alice/app/base.txt", "base-v1\n")

	// Author a 2-layer stack (layer1 -> layer2) in ws1.
	ws1 := filepath.Join(t.TempDir(), "ws1")
	env.mustRun(env.home, "init", "alice:app", ws1)
	if err := os.WriteFile(filepath.Join(ws1, "alice", "app", "base.txt"), []byte("layer1-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws1, "alice", "app", "layer1.txt"), []byte("l1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var l1Out changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws1, "create", "-m", "layer 1", "--json")), &l1Out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws1, "alice", "app", "layer2.txt"), []byte("l2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var l2Out changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws1, "create", "-m", "layer 2", "--json")), &l2Out); err != nil {
		t.Fatal(err)
	}
	l2CS, err := env.mem.Changesets.Get(env.ctx, l2Out.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}

	// Advance remote main AFTER the stack was created, to prove --changeset
	// hydrates at the stack's baseCommit (not head).
	env.writeAndPublish("/alice/app/later_on_main.txt", "later\n")

	// Materialize layer 2 into a fresh workspace inferring slice!
	ws2 := filepath.Join(t.TempDir(), "ws2-from-cs")
	initOut := env.mustRun(env.home, "init", "--changeset", l2CS.Id, ws2, "--json")
	var payload map[string]any
	if err := json.Unmarshal([]byte(initOut), &payload); err != nil {
		t.Fatalf("unmarshal init --changeset JSON: %v\n%s", err, initOut)
	}
	if payload["changeset_id"] != l2Out.ChangesetID || payload["stack_id"] != l2Out.StackID || payload["patchset_id"] != l2Out.PatchsetID {
		t.Fatalf("unexpected init JSON payload: %#v", payload)
	}
	if payload["base_commit_id"] != baseCommit {
		t.Fatalf("init base_commit_id = %v, want %q", payload["base_commit_id"], baseCommit)
	}

	// Verify base + layer1 + layer2 files are hydrated on disk, and later_on_main.txt is NOT.
	for rel, want := range map[string]string{
		"alice/app/base.txt":   "layer1-edit\n",
		"alice/app/layer1.txt": "l1\n",
		"alice/app/layer2.txt": "l2\n",
	} {
		data, err := os.ReadFile(filepath.Join(ws2, filepath.FromSlash(rel)))
		if err != nil || string(data) != want {
			t.Fatalf("%s = (%q, %v), want %q", rel, string(data), err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(ws2, "alice", "app", "later_on_main.txt")); !os.IsNotExist(err) {
		t.Fatalf("later_on_main.txt should not exist in workspace initialized at stack base commit")
	}

	// Verify workspace state.json has ActiveStackID, CurrentChangesetID, CurrentPatchsetID.
	ws2Runner := Runner{Home: env.home, Dir: ws2}
	st2, err := ws2Runner.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st2.ActiveStackID != l2Out.StackID || st2.CurrentChangesetID != l2Out.ChangesetID || st2.CurrentPatchsetID != l2Out.PatchsetID || st2.BaseCommitID != baseCommit {
		t.Fatalf("ws2 state = %+v", st2)
	}

	// Verify we can immediately stack layer 3 on top inside ws2!
	if err := os.WriteFile(filepath.Join(ws2, "alice", "app", "layer3.txt"), []byte("l3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var l3Out changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws2, "create", "-m", "layer 3", "--json")), &l3Out); err != nil {
		t.Fatal(err)
	}
	if l3Out.StackID != l2Out.StackID {
		t.Fatalf("layer 3 stack = %q, want %q", l3Out.StackID, l2Out.StackID)
	}
	l3CS, err := env.mem.Changesets.Get(env.ctx, l3Out.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}
	if l3CS.ParentChangesetId != l2Out.ChangesetID {
		t.Fatalf("layer 3 parent = %q, want %q", l3CS.ParentChangesetId, l2Out.ChangesetID)
	}
	if got := changedPathsFromEdits(currentPatchset(l3CS).FileEdits); !reflect.DeepEqual(got, []string{"/alice/app/layer3.txt"}) {
		t.Fatalf("layer 3 edits = %v, want [/alice/app/layer3.txt]", got)
	}

	// Slice mismatch must be rejected cleanly.
	wsBadSlice := filepath.Join(t.TempDir(), "ws-bad-slice")
	if _, _, err := env.run(env.home, "init", "alice:other", wsBadSlice, "--changeset", l2CS.Id); !isUserErrorCode(err, "slice_mismatch") {
		t.Fatalf("init with mismatched slice err = %v, want slice_mismatch", err)
	}

	// Abandoned/submitted changeset must be rejected cleanly.
	env.mustRun(ws1, "cs", "abandon", l3Out.ChangesetID)
	wsAbandoned := filepath.Join(t.TempDir(), "ws-abandoned")
	if _, _, err := env.run(env.home, "init", "--changeset", l3Out.ChangesetID, wsAbandoned); !isUserErrorCode(err, "invalid_changeset_status") {
		t.Fatalf("init with abandoned changeset err = %v, want invalid_changeset_status", err)
	}
}

func TestMoveOntoChangesetInAnotherStackUpdatesWorkspaceAndRestacks(t *testing.T) {
	env := newCrossWorkspaceTestEnv(t)
	env.writeAndPublish("/alice/app/base.txt", "v1\n")

	// Workspace 1 creates stack A: a1 -> a2 at commit 1.
	ws1 := filepath.Join(t.TempDir(), "ws1")
	env.mustRun(env.home, "init", "alice:app", ws1)
	if err := os.WriteFile(filepath.Join(ws1, "alice", "app", "a1.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var a1Out changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws1, "create", "-m", "a1", "--json")), &a1Out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws1, "alice", "app", "a2.txt"), []byte("a2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var a2Out changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws1, "create", "-m", "a2", "--json")), &a2Out); err != nil {
		t.Fatal(err)
	}

	// Advance main so stack B starts on a NEWER base commit!
	newerCommit := env.writeAndPublish("/alice/app/main2.txt", "main2\n")

	// Workspace 2 creates stack B: b1 at newerCommit.
	ws2 := filepath.Join(t.TempDir(), "ws2")
	env.mustRun(env.home, "init", "alice:app", ws2)
	if err := os.WriteFile(filepath.Join(ws2, "alice", "app", "b1.txt"), []byte("b1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var b1Out changesetOutput
	if err := json.Unmarshal([]byte(env.mustRun(ws2, "create", "-m", "b1", "--json")), &b1Out); err != nil {
		t.Fatal(err)
	}
	b1CS, err := env.mem.Changesets.Get(env.ctx, b1Out.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}
	// In ws1, move a1 (and its child a2) onto b1 (in stack B, at newerCommit).
	moveOut := env.mustRun(ws1, "move", a1Out.ChangesetID, "--onto", b1CS.Id, "--json")
	var moved stackOutput
	if err := json.Unmarshal([]byte(moveOut), &moved); err != nil {
		t.Fatalf("unmarshal move JSON: %v\n%s", err, moveOut)
	}
	if moved.StackID != b1Out.StackID {
		t.Fatalf("moved stack_id = %q, want %q", moved.StackID, b1Out.StackID)
	}
	if len(moved.Entries) != 3 {
		t.Fatalf("destination stack entries = %d, want 3", len(moved.Entries))
	}

	// Verify ws1 state switched to stack B, aligned BaseCommitID to newerCommit,
	// and materialized main2.txt, b1.txt, and a1.txt!
	ws1Runner := Runner{Home: env.home, Dir: ws1}
	st1, err := ws1Runner.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st1.ActiveStackID != b1Out.StackID || st1.CurrentChangesetID != a1Out.ChangesetID || st1.BaseCommitID != newerCommit {
		t.Fatalf("ws1 state after cross-stack move = %+v, want stack=%q cs=%q base=%q", st1, b1Out.StackID, a1Out.ChangesetID, newerCommit)
	}
	for rel, want := range map[string]string{
		"alice/app/main2.txt": "main2\n",
		"alice/app/b1.txt":    "b1\n",
		"alice/app/a1.txt":    "a1\n",
	} {
		data, err := os.ReadFile(filepath.Join(ws1, filepath.FromSlash(rel)))
		if err != nil || string(data) != want {
			t.Fatalf("%s = (%q, %v), want %q", rel, string(data), err, want)
		}
	}
	// Source stack A must be closed (empty).
	srcStack, err := env.mem.Changesets.GetStack(env.ctx, a1Out.StackID)
	if err != nil {
		t.Fatal(err)
	}
	if srcStack.Status != "closed" || len(srcStack.Entries) != 0 {
		t.Fatalf("source stack after move = (status=%q, entries=%d), want (closed, 0)", srcStack.Status, len(srcStack.Entries))
	}
}

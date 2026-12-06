package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestContextReportsPendingInvitations(t *testing.T) {
	ctx := context.Background()
	tokens := map[string]string{}
	serverAddr, mem := startAgentSignupServerWithStores(t, true, tokens)

	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-alice-inv", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.SetVerifiedEmails(ctx, aliceID, storage.ProviderService, []string{"alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatal(err)
	}
	bobID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-bob-inv", "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.SetVerifiedEmails(ctx, bobID, storage.ProviderService, []string{"bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, bobID, "bobby"); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.CreateOrganization(ctx, "acmeorg", []string{aliceID}, aliceID); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.UpsertAccountInvitation(ctx, "acmeorg", bobID, "admin", aliceID); err != nil {
		t.Fatal(err)
	}

	bobToken := "tok_bob_context_inv"
	tokens[bobToken] = bobID
	var stdout, stderr bytes.Buffer
	r := cli.Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := r.WriteUserConfig(cli.UserConfig{
		ServerAddr: serverAddr,
		Token:      bobToken,
		SubjectID:  bobID,
	}); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(ctx, []string{"context"}); err != nil {
		t.Fatalf("gs context failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "pending_invitations: acmeorg (admin) — run `gs account accept acmeorg`") {
		t.Fatalf("gs context text output missing invitation notice:\n%s", stdout.String())
	}

	stdout.Reset()
	if err := r.Run(ctx, []string{"context", "--json"}); err != nil {
		t.Fatalf("gs context --json failed: %v", err)
	}
	var got cli.TestContextOutput
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal context JSON: %v", err)
	}
	if len(got.PendingInvitations) != 1 || got.PendingInvitations[0].Account != "acmeorg" || got.PendingInvitations[0].Role != "admin" {
		t.Fatalf("context JSON pending_invitations = %#v, want acmeorg admin", got.PendingInvitations)
	}
}

func TestModifyWithSyncUploadsSinglePatchsetOnNewBase(t *testing.T) {
	ctx := context.Background()
	tokens := map[string]string{}
	serverAddr, mem := startAgentSignupServerWithStores(t, true, tokens)

	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-alice-modsync", "alice@example.com")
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
	aliceToken := "tok_alice_modsync"
	tokens[aliceToken] = aliceID

	home := t.TempDir()
	wsDir := filepath.Join(t.TempDir(), "ws")
	newRunner := func(dir string) (*cli.Runner, *bytes.Buffer, *bytes.Buffer) {
		var out, errBuf bytes.Buffer
		return &cli.Runner{Home: home, Dir: dir, Stdout: &out, Stderr: &errBuf}, &out, &errBuf
	}
	seedRunner, _, _ := newRunner(home)
	if err := seedRunner.WriteUserConfig(cli.UserConfig{
		ServerAddr: serverAddr,
		Token:      aliceToken,
		SubjectID:  aliceID,
	}); err != nil {
		t.Fatal(err)
	}

	// Land an initial file on main.
	writeAndPublish := func(path, content string) string {
		r, out, errBuf := newRunner(home)
		if err := r.Run(ctx, []string{"fs", "write", path, "--text", content, "--no-submit", "--json"}); err != nil {
			t.Fatalf("fs write %s: %v\n%s", path, err, errBuf.String())
		}
		var resp struct {
			ChangesetID string `json:"changeset_id"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.ChangesetID == "" {
			t.Fatalf("unexpected fs write output %q: %v", out.String(), err)
		}
		cs, err := mem.Changesets.Get(ctx, resp.ChangesetID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mem.Changesets.Submit(ctx, cs.Id, cs.CurrentPatchsetId); err != nil {
			t.Fatalf("submit %s: %v", path, err)
		}
		if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
			t.Fatalf("publish %s: %v", path, err)
		}
		updated, err := mem.Changesets.Get(ctx, cs.Id)
		if err != nil {
			t.Fatal(err)
		}
		return updated.CommitId
	}
	writeAndPublish("/alice/app/base.txt", "v1\n")

	// Init workspace and create a draft changeset with patchset 1.
	initR, _, errBuf := newRunner(home)
	if err := initR.Run(ctx, []string{"init", "alice:app", wsDir}); err != nil {
		t.Fatalf("gs init: %v\n%s", err, errBuf.String())
	}
	localFile := filepath.Join(wsDir, "alice", "app", "local.txt")
	if err := os.WriteFile(localFile, []byte("draft 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	createR, createOut, errBuf := newRunner(wsDir)
	if err := createR.Run(ctx, []string{"create", "--all", "--message", "local work", "--json"}); err != nil {
		t.Fatalf("gs create: %v\n%s", err, errBuf.String())
	}
	var created cli.TestChangesetOutput
	if err := json.Unmarshal(createOut.Bytes(), &created); err != nil || created.ChangesetID == "" {
		t.Fatalf("unexpected create output %q: %v", createOut.String(), err)
	}

	// Advance remote main with a non-conflicting commit while we make another local edit.
	newHead := writeAndPublish("/alice/app/remote.txt", "from main\n")
	if err := os.WriteFile(localFile, []byte("draft 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run gs modify --sync: must upload ONE patchset (patchset 2) directly on newHead.
	modR, modOut, errBuf := newRunner(wsDir)
	if err := modR.Run(ctx, []string{"modify", "--all", "--sync"}); err != nil {
		t.Fatalf("gs modify --sync: %v\nstdout:\n%s\nstderr:\n%s", err, modOut.String(), errBuf.String())
	}

	cs, err := mem.Changesets.Get(ctx, created.ChangesetID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Patchsets) != 2 {
		t.Fatalf("patchset count = %d, want 2 (no throwaway intermediate patchset): %#v", len(cs.Patchsets), cs.Patchsets)
	}
	curPS := cs.Patchsets[len(cs.Patchsets)-1]
	if curPS.BaseCommitId != newHead {
		t.Fatalf("patchset 2 base commit = %q, want %q", curPS.BaseCommitId, newHead)
	}

	// Verify both remote.txt and updated local.txt are present on disk.
	remoteBytes, err := os.ReadFile(filepath.Join(wsDir, "alice", "app", "remote.txt"))
	if err != nil || string(remoteBytes) != "from main\n" {
		t.Fatalf("remote.txt = (%q, %v), want %q", string(remoteBytes), err, "from main\n")
	}
	localBytes, err := os.ReadFile(localFile)
	if err != nil || string(localBytes) != "draft 2\n" {
		t.Fatalf("local.txt = (%q, %v), want %q", string(localBytes), err, "draft 2\n")
	}

	// Verify workspace state and stack base commit both advanced to newHead.
	state, err := modR.ReadWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if state.BaseCommitID != newHead || state.CurrentPatchsetID != curPS.Id {
		t.Fatalf("workspace state = %+v, want base=%q patchset=%q", state, newHead, curPS.Id)
	}
	if cs.StackId != "" {
		st, err := mem.Changesets.GetStack(ctx, cs.StackId)
		if err != nil {
			t.Fatal(err)
		}
		if st.BaseCommitId != newHead {
			t.Fatalf("stack BaseCommitId = %q, want %q", st.BaseCommitId, newHead)
		}
	}
}

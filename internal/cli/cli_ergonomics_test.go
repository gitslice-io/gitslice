package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestCheckLogsGrepAndContext(t *testing.T) {
	log := strings.Join([]string{
		"line 1 info",
		"line 2 setup",
		"--- FAIL: TestAlpha (0.5s)",
		"    alpha_test.go:12: boom",
		"line 5 ok",
		"line 6 ok",
		"line 7 ok",
		"--- FAIL: TestBeta (0.1s)",
		"    beta_test.go:99: bad",
	}, "\n") + "\n"

	re := regexp.MustCompile(`--- FAIL:`)
	got := grepLines(log, re, 0)
	want := "--- FAIL: TestAlpha (0.5s)\n--- FAIL: TestBeta (0.1s)\n"
	if got != want {
		t.Fatalf("grepLines(context=0) =\n%q\nwant\n%q", got, want)
	}

	gotCtx := grepLines(log, re, 1)
	if !strings.Contains(gotCtx, "line 2 setup\n--- FAIL: TestAlpha (0.5s)\n    alpha_test.go:12: boom\n--\nline 7 ok\n--- FAIL: TestBeta (0.1s)\n    beta_test.go:99: bad\n") {
		t.Fatalf("grepLines(context=1) unexpected:\n%s", gotCtx)
	}
}

func TestExtractFailureExcerpts(t *testing.T) {
	var lines []string
	lines = append(lines, "starting tests")
	lines = append(lines, "--- FAIL: TestEarlyFailure (1.02s)")
	lines = append(lines, "    foo_test.go:42: got 1, want 2")
	for i := 0; i < 40; i++ {
		lines = append(lines, "2026/12/01 12:00:00 INFO grpc request completed duration_ms=1")
	}
	lines = append(lines, "FAIL\tgitslice.io/gitslice/tests/rpc\t91.0s")
	log := strings.Join(lines, "\n") + "\n"

	excerpts := extractFailureExcerpts(log, 30, 30)
	if !strings.Contains(excerpts, "--- FAIL: TestEarlyFailure (1.02s)") || !strings.Contains(excerpts, "foo_test.go:42: got 1, want 2") {
		t.Fatalf("extractFailureExcerpts = %q, want early Go test failure", excerpts)
	}
	if strings.Contains(excerpts, "INFO grpc request completed") {
		t.Fatalf("extractFailureExcerpts included noisy INFO lines: %q", excerpts)
	}

	// When the failure marker is already in the last 30 lines, return empty so
	// the caller prints the normal 30-line tail without duplicating it.
	tailOnly := "ok\n--- FAIL: TestTailFailure\n    bar_test.go:7: nope\n"
	if got := extractFailureExcerpts(tailOnly, 30, 30); got != "" {
		t.Fatalf("extractFailureExcerpts when failure is in tail = %q, want empty", got)
	}
}

func TestAutoSubcommandAliases(t *testing.T) {
	for _, tc := range []struct {
		sub  string
		want string
	}{
		{"list", "gs auto ls"},
		{"runs", "gs auto runs"},
		{"logs", "gs auto logs"},
		{"rerun", "gs auto rerun"},
		{"allow", "gs auto allow"},
	} {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{"auto", tc.sub, "--help"}); err != nil {
			t.Fatalf("gs auto %s --help failed: %v\nstderr:\n%s", tc.sub, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), tc.want) {
			t.Fatalf("gs auto %s --help output = %q, want %s", tc.sub, stdout.String(), tc.want)
		}
	}
}

func TestFormatPendingInvitationsNotice(t *testing.T) {
	single := formatPendingInvitationsNotice([]authInvitationOutput{
		{Account: "gitslice", Role: "admin", Username: "alice"},
	}, []string{"alice"})
	if single != "gitslice (admin) — run `gs account accept gitslice`" {
		t.Fatalf("single notice = %q", single)
	}

	forAgent := formatPendingInvitationsNotice([]authInvitationOutput{
		{Account: "gitslice", Role: "admin", Username: "antigravity-nic"},
	}, []string{"nic"})
	if forAgent != "gitslice (admin for antigravity-nic) — run `gs account invitations`" {
		t.Fatalf("agent notice = %q", forAgent)
	}
}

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
	r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := r.writeUserConfig(UserConfig{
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
	var got contextOutput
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
	newRunner := func(dir string) (*Runner, *bytes.Buffer, *bytes.Buffer) {
		var out, errBuf bytes.Buffer
		return &Runner{Home: home, Dir: dir, Stdout: &out, Stderr: &errBuf}, &out, &errBuf
	}
	seedRunner, _, _ := newRunner(home)
	if err := seedRunner.writeUserConfig(UserConfig{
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
	var created changesetOutput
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
	state, err := modR.readWorkspaceState()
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

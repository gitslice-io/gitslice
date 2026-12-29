package cli

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/auth"
	"gitslice.io/gitslice/cli/internal/cmd/workflow"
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
	got := workflow.GrepLines(log, re, 0)
	want := "--- FAIL: TestAlpha (0.5s)\n--- FAIL: TestBeta (0.1s)\n"
	if got != want {
		t.Fatalf("workflow.GrepLines(context=0) =\n%q\nwant\n%q", got, want)
	}

	gotCtx := workflow.GrepLines(log, re, 1)
	if !strings.Contains(gotCtx, "line 2 setup\n--- FAIL: TestAlpha (0.5s)\n    alpha_test.go:12: boom\n--\nline 7 ok\n--- FAIL: TestBeta (0.1s)\n    beta_test.go:99: bad\n") {
		t.Fatalf("workflow.GrepLines(context=1) unexpected:\n%s", gotCtx)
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

	excerpts := workflow.ExtractFailureExcerpts(log, 30, 30)
	if !strings.Contains(excerpts, "--- FAIL: TestEarlyFailure (1.02s)") || !strings.Contains(excerpts, "foo_test.go:42: got 1, want 2") {
		t.Fatalf("workflow.ExtractFailureExcerpts = %q, want early Go test failure", excerpts)
	}
	if strings.Contains(excerpts, "INFO grpc request completed") {
		t.Fatalf("workflow.ExtractFailureExcerpts included noisy INFO lines: %q", excerpts)
	}

	// When the failure marker is already in the last 30 lines, return empty so
	// the caller prints the normal 30-line tail without duplicating it.
	tailOnly := "ok\n--- FAIL: TestTailFailure\n    bar_test.go:7: nope\n"
	if got := workflow.ExtractFailureExcerpts(tailOnly, 30, 30); got != "" {
		t.Fatalf("workflow.ExtractFailureExcerpts when failure is in tail = %q, want empty", got)
	}
}

func TestWorkflowSubcommandAliases(t *testing.T) {
	for _, tc := range []struct {
		sub  string
		want string
	}{
		{"list", "gs workflow ls"},
		{"runs", "gs workflow runs"},
		{"logs", "gs workflow logs"},
		{"rerun", "gs workflow rerun"},
		{"validate", "gs workflow validate"},
	} {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{"wf", tc.sub, "--help"}); err != nil {
			t.Fatalf("gs wf %s --help failed: %v\nstderr:\n%s", tc.sub, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), tc.want) {
			t.Fatalf("gs wf %s --help output = %q, want %s", tc.sub, stdout.String(), tc.want)
		}
	}

	for _, topic := range []string{"workflows", "secrets"} {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{"help", topic}); err != nil {
			t.Fatalf("gs help %s failed: %v\nstderr:\n%s", topic, err, stderr.String())
		}
		if strings.Contains(stdout.String(), "automations.yaml") {
			t.Fatalf("gs help %s still contains stale automations.yaml reference:\n%s", topic, stdout.String())
		}
		if !strings.Contains(stdout.String(), ".gitslice/config.yaml") {
			t.Fatalf("gs help %s missing .gitslice/config.yaml reference:\n%s", topic, stdout.String())
		}
	}
}

func TestFormatPendingInvitationsNotice(t *testing.T) {
	single := auth.FormatPendingInvitationsNotice([]auth.InvitationOutput{
		{Account: "gitslice", Role: "admin", Username: "alice"},
	}, []string{"alice"})
	if single != "gitslice (admin) — run `gs account accept gitslice`" {
		t.Fatalf("single notice = %q", single)
	}

	forAgent := auth.FormatPendingInvitationsNotice([]auth.InvitationOutput{
		{Account: "gitslice", Role: "admin", Username: "antigravity-nic"},
	}, []string{"nic"})
	if forAgent != "gitslice (admin for antigravity-nic) — run `gs account invitations`" {
		t.Fatalf("agent notice = %q", forAgent)
	}
}

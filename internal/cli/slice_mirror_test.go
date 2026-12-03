package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestSliceMirrorFlagsAndOutput(t *testing.T) {
	if defaultChangesetRefPrefix != storage.DefaultChangesetRefPrefix {
		t.Fatalf("defaultChangesetRefPrefix = %q, want %q", defaultChangesetRefPrefix, storage.DefaultChangesetRefPrefix)
	}
	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}

	// Verify set subcommand defines --mirror-changesets and --changeset-ref-prefix.
	opts := &commandOptions{}
	mirrorCmd := r.sliceMirrorCommand(opts)
	setCmd, _, err := mirrorCmd.Find([]string{"set"})
	if err != nil {
		t.Fatalf("find set subcommand: %v", err)
	}
	if setCmd.Flags().Lookup("mirror-changesets") == nil {
		t.Fatal("missing --mirror-changesets flag on slice mirror set")
	}
	if setCmd.Flags().Lookup("changeset-ref-prefix") == nil {
		t.Fatal("missing --changeset-ref-prefix flag on slice mirror set")
	}

	// Text output with mirror_changesets enabled and default prefix.
	stdout.Reset()
	m := &corev1.SliceGitMirror{
		Slice:            &corev1.SliceRef{Account: "acme", Slice: "app"},
		Url:              "https://github.com/acme/app.git",
		Branch:           "main",
		TokenSecret:      "GH_TOKEN",
		MirrorChangesets: true,
		Pending:          true,
	}
	if err := r.writeSliceMirror(commandOptions{}, m, ""); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.Contains(got, "drafts:  mirrored (prefix "+storage.DefaultChangesetRefPrefix+")") {
		t.Fatalf("text output with default prefix:\n%s", got)
	}

	// Text output with custom prefix.
	stdout.Reset()
	m.ChangesetRefPrefix = "ci/cs-"
	if err := r.writeSliceMirror(commandOptions{}, m, ""); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.Contains(got, "drafts:  mirrored (prefix ci/cs-)") {
		t.Fatalf("text output with custom prefix:\n%s", got)
	}

	// JSON output includes mirror_changesets and changeset_ref_prefix.
	stdout.Reset()
	if err := r.writeSliceMirror(commandOptions{Format: "json"}, m, ""); err != nil {
		t.Fatal(err)
	}
	var decoded sliceMirrorOutput
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal json output: %v\n%s", err, stdout.String())
	}
	if !decoded.MirrorChangesets || decoded.ChangesetRefPrefix != "ci/cs-" {
		t.Fatalf("json output = %+v", decoded)
	}

	// Verify follower mode flags and sync alias exist.
	for _, flag := range []string{"mode", "webhook-secret", "poll-interval"} {
		if setCmd.Flags().Lookup(flag) == nil {
			t.Fatalf("missing --%s flag on slice mirror set", flag)
		}
	}
	if syncCmd, _, err := mirrorCmd.Find([]string{"sync"}); err != nil || syncCmd.Name() != "push" {
		t.Fatalf("expected sync alias for push subcommand, got %v, %v", syncCmd, err)
	}

	// Follower mode text + JSON output.
	stdout.Reset()
	followMirror := &corev1.SliceGitMirror{
		Slice:               &corev1.SliceRef{Account: "acme", Slice: "app"},
		Url:                 "https://github.com/acme/app.git",
		Branch:              "main",
		Mode:                storage.GitMirrorModeFollow,
		TokenSecret:         "GH_TOKEN",
		WebhookSecret:       "GH_WEBHOOK",
		WebhookPath:         "/git/webhooks/github/acme/app",
		PollIntervalSeconds: 30,
		Root:                "/acme/app",
		LastPushedCommit:    "abcdef1234567890",
		LastPushedAt:        "2026-12-03T12:00:00Z",
	}
	if err := r.writeSliceMirror(commandOptions{}, followMirror, ""); err != nil {
		t.Fatal(err)
	}
	gotFollow := stdout.String()
	for _, want := range []string{
		"mode:    follow (Git -> Gitslice; direct submit to main disabled)",
		"poll:    every 30s",
		"webhook: /git/webhooks/github/acme/app (secret GH_WEBHOOK)",
		"synced:  abcdef123456",
	} {
		if !strings.Contains(gotFollow, want) {
			t.Fatalf("follow text output missing %q:\n%s", want, gotFollow)
		}
	}
	stdout.Reset()
	if err := r.writeSliceMirror(commandOptions{Format: "json"}, followMirror, ""); err != nil {
		t.Fatal(err)
	}
	var decodedFollow sliceMirrorOutput
	if err := json.Unmarshal(stdout.Bytes(), &decodedFollow); err != nil {
		t.Fatalf("unmarshal follow json: %v", err)
	}
	if decodedFollow.Mode != "follow" || decodedFollow.WebhookSecret != "GH_WEBHOOK" || decodedFollow.WebhookPath != "/git/webhooks/github/acme/app" || decodedFollow.PollIntervalSeconds != 30 {
		t.Fatalf("follow json = %+v", decodedFollow)
	}
}

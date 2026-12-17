package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"gitslice.io/gitslice/cli"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestCLIScopedAndChildAPIKeys(t *testing.T) {
	ctx := context.Background()
	const humanToken = "human-cli-session"
	humanID := storage.ExternalSubjectID("alice")
	serverAddr, mem := startAgentSignupServerWithStores(t, true, map[string]string{humanToken: humanID})
	if _, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "alice", "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, humanID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.Create(ctx, humanID, &corev1.SliceRef{Account: "alice", Slice: "project"}, []string{"/alice/project"}, "private", 0); err != nil {
		t.Fatal(err)
	}

	run := func(r cli.Runner, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		r.Stdout, r.Stderr = &stdout, &stderr
		err := r.Run(ctx, args)
		if err != nil {
			return stdout.String() + stderr.String(), err
		}
		return stdout.String(), nil
	}

	human := cli.Runner{Home: t.TempDir()}
	if err := human.WriteUserConfig(cli.UserConfig{ServerAddr: serverAddr, Token: humanToken, SubjectID: humanID}); err != nil {
		t.Fatal(err)
	}

	// Bad flags (including overflowing day durations) are rejected locally before network round-trip.
	for _, badArgs := range [][]string{
		{"auth", "keys", "create", "--expires", "0s"},
		{"auth", "keys", "create", "--expires", "-7d"},
		{"auth", "keys", "create", "--expires", "106752d"},
		{"auth", "keys", "create", "--expires", "999999999d"},
		{"auth", "keys", "create", "--expires", "notaduration"},
		{"auth", "keys", "create", "--role", "admin"},
	} {
		if _, err := run(human, badArgs...); err == nil {
			t.Fatalf("expected error for %v", badArgs)
		}
	}

	// Create a scoped, role-capped, expiring personal key.
	out, err := run(human, "auth", "keys", "create",
		"--name", "deploy-bot-key",
		"--slice", "alice/project",
		"--role", "contributor",
		"--expires", "7d",
		"--purpose", "ci checks",
		"--json",
	)
	if err != nil {
		t.Fatalf("keys create: %v\n%s", err, out)
	}
	var createdResp struct {
		Account string               `json:"account"`
		Key     cli.TestAPIKeyOutput `json:"key"`
		Secret  string               `json:"secret"`
	}
	if err := json.Unmarshal([]byte(out), &createdResp); err != nil {
		t.Fatalf("unmarshal keys create json: %v\n%s", err, out)
	}
	if createdResp.Account != "alice" ||
		createdResp.Key.MaxRole != "contributor" ||
		createdResp.Key.Purpose != "ci checks" ||
		createdResp.Key.ExpiresAt == "" ||
		len(createdResp.Key.Slices) != 1 || createdResp.Key.Slices[0] != "alice/project" ||
		!strings.HasPrefix(createdResp.Secret, storage.APIKeyPrefix) {
		t.Fatalf("unexpected create json = %+v", createdResp)
	}

	// Install the scoped key via use-key, then list & mint a child key.
	scopedRunner := cli.Runner{Home: t.TempDir(), Stdin: strings.NewReader(createdResp.Secret + "\n")}
	if out, err := run(scopedRunner, "auth", "use-key", "--server", serverAddr); err != nil {
		t.Fatalf("use-key: %v\n%s", err, out)
	}
	listText, err := run(human, "auth", "keys", "list")
	if err != nil {
		t.Fatalf("keys list: %v\n%s", err, listText)
	}
	for _, want := range []string{"alice/project", "contributor", "ci checks", "expires "} {
		if !strings.Contains(listText, want) {
			t.Fatalf("keys list output missing %q:\n%s", want, listText)
		}
	}
	if strings.Contains(listText, createdResp.Secret) {
		t.Fatalf("keys list leaked secret:\n%s", listText)
	}

	// Child key narrows to reader and inherits slice scope & parent_key_id.
	childOut, err := run(scopedRunner, "auth", "keys", "create", "--name", "child-read", "--role", "reader", "--json")
	if err != nil {
		t.Fatalf("child keys create: %v\n%s", err, childOut)
	}
	var childResp struct {
		Key    cli.TestAPIKeyOutput `json:"key"`
		Secret string               `json:"secret"`
	}
	if err := json.Unmarshal([]byte(childOut), &childResp); err != nil {
		t.Fatal(err)
	}
	if childResp.Key.ParentKeyID != createdResp.Key.ID || childResp.Key.MaxRole != "reader" ||
		len(childResp.Key.Slices) != 1 || childResp.Key.Slices[0] != "alice/project" {
		t.Fatalf("child key = %+v", childResp.Key)
	}
	// Attempting to widen beyond parent fails.
	if _, err := run(scopedRunner, "auth", "keys", "create", "--role", "writer"); err == nil {
		t.Fatal("expected child key widening role to fail")
	}
	// Revoking parent invalidates child too.
	if out, err := run(human, "auth", "keys", "revoke", createdResp.Key.ID); err != nil {
		t.Fatalf("keys revoke: %v\n%s", err, out)
	}
	childRunner := cli.Runner{Home: t.TempDir()}
	if err := childRunner.WriteUserConfig(cli.UserConfig{ServerAddr: serverAddr, Token: childResp.Secret, SubjectID: humanID}); err != nil {
		t.Fatal(err)
	}
	if statusOut, err := run(childRunner, "auth", "status", "--json"); err != nil || !strings.Contains(statusOut, `"signed_in": false`) {
		t.Fatalf("child key must stop signing in after parent revoke: err=%v out=%s", err, statusOut)
	}
}

func TestCLICapabilityLeaseFlags(t *testing.T) {
	ctx := context.Background()
	const humanToken = "human-lease-session"
	humanID := storage.ExternalSubjectID("alice")
	serverAddr, mem := startAgentSignupServerWithStores(t, true, map[string]string{humanToken: humanID})
	if _, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "alice", "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, humanID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.Create(ctx, humanID, &corev1.SliceRef{Account: "alice", Slice: "project"}, []string{"/alice/project"}, "private", 0); err != nil {
		t.Fatal(err)
	}

	run := func(r cli.Runner, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		r.Stdout, r.Stderr = &stdout, &stderr
		err := r.Run(ctx, args)
		if err != nil {
			return stdout.String() + stderr.String(), err
		}
		return stdout.String(), nil
	}

	human := cli.Runner{Home: t.TempDir()}
	if err := human.WriteUserConfig(cli.UserConfig{ServerAddr: serverAddr, Token: humanToken, SubjectID: humanID}); err != nil {
		t.Fatal(err)
	}

	// Negative --max-changesets is rejected locally.
	if _, err := run(human, "auth", "keys", "create", "--max-changesets", "-1"); err == nil {
		t.Fatal("expected negative --max-changesets to fail")
	}

	// Create a capability lease with repeatable --write-path and --max-changesets.
	out, err := run(human, "auth", "keys", "create",
		"--name", "lease-task",
		"--slice", "alice/project",
		"--write-path", "src/**",
		"--write-path", "/alice/project/docs/*.md",
		"--max-changesets", "3",
		"--role", "contributor",
		"--expires", "2h",
		"--purpose", "fix-bug",
		"--json",
	)
	if err != nil {
		t.Fatalf("keys create lease: %v\n%s", err, out)
	}
	var created struct {
		Key    cli.TestAPIKeyOutput `json:"key"`
		Secret string               `json:"secret"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("unmarshal lease json: %v\n%s", err, out)
	}
	if len(created.Key.WritePaths) != 2 ||
		created.Key.WritePaths[0] != "/alice/project/src/**" ||
		created.Key.WritePaths[1] != "/alice/project/docs/*.md" ||
		created.Key.MaxChangesets != 3 ||
		created.Key.ChangesetsUsed != 0 ||
		created.Key.DelegatorSubjectID != humanID {
		t.Fatalf("unexpected lease key output = %+v", created.Key)
	}

	// Text list output displays WRITE PATHS and QUOTA columns.
	listText, err := run(human, "auth", "keys", "list")
	if err != nil {
		t.Fatalf("keys list: %v\n%s", err, listText)
	}
	for _, want := range []string{"WRITE PATHS", "QUOTA", "//alice/project/src/**,//alice/project/docs/*.md", "0/3"} {
		if !strings.Contains(listText, want) {
			t.Fatalf("keys list missing %q:\n%s", want, listText)
		}
	}

	// Child key minted from lease key cannot widen write paths or quota, but can narrow.
	leaseRunner := cli.Runner{Home: t.TempDir()}
	if err := leaseRunner.WriteUserConfig(cli.UserConfig{ServerAddr: serverAddr, Token: created.Secret, SubjectID: humanID}); err != nil {
		t.Fatal(err)
	}
	if _, err := run(leaseRunner, "auth", "keys", "create", "--write-path", "/alice/project/**"); err == nil {
		t.Fatal("expected widening --write-path to fail")
	}
	if _, err := run(leaseRunner, "auth", "keys", "create", "--max-changesets", "4"); err == nil {
		t.Fatal("expected exceeding --max-changesets to fail")
	}
	childOut, err := run(leaseRunner, "auth", "keys", "create",
		"--name", "sub-lease",
		"--write-path", "/alice/project/src/*.go",
		"--max-changesets", "2",
		"--json",
	)
	if err != nil {
		t.Fatalf("narrowed child keys create: %v\n%s", err, childOut)
	}
	var child struct {
		Key cli.TestAPIKeyOutput `json:"key"`
	}
	if err := json.Unmarshal([]byte(childOut), &child); err != nil {
		t.Fatal(err)
	}
	if len(child.Key.WritePaths) != 1 || child.Key.WritePaths[0] != "/alice/project/src/*.go" || child.Key.MaxChangesets != 2 {
		t.Fatalf("unexpected child lease key = %+v", child.Key)
	}
}

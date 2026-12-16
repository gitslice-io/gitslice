package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/hooks"
)

func setupTestHooksWorkspace(t *testing.T, hooksYAML string) (Runner, string, WorkspaceConfig, BaseSnapshot) {
	t.Helper()
	wsRoot := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("HOME", cfgDir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(cfgDir, "xdg-cache"))

	var stdout, stderr bytes.Buffer
	r := Runner{
		Dir:    wsRoot,
		Home:   cfgDir,
		Stdout: &stdout,
		Stderr: &stderr,
	}
	ws := WorkspaceConfig{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "sha256:base1",
	}
	if err := r.writeWorkspaceConfig(ws); err != nil {
		t.Fatal(err)
	}
	if err := r.writeWorkspaceState(WorkspaceState{BaseCommitID: "sha256:base1"}); err != nil {
		t.Fatal(err)
	}
	if err := r.writeUserConfig(UserConfig{ServerAddr: "127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}

	cache, err := r.objectCache()
	if err != nil {
		t.Fatal(err)
	}
	cfgFile := putCachedSyncFile(t, cache, "/acme/app/.gitslice/config.yaml", "acme/app/.gitslice/config.yaml", []byte(hooksYAML))
	srcFile := putCachedSyncFile(t, cache, "/acme/app/hello.txt", "acme/app/hello.txt", []byte("hello\n"))

	appDir := filepath.Join(wsRoot, "acme", "app")
	if err := os.MkdirAll(filepath.Join(appDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, ".gitslice", "config.yaml"), []byte(hooksYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	base := BaseSnapshot{
		CommitID: "sha256:base1",
		Files: map[string]BaseSnapshotFile{
			"/acme/app/.gitslice/config.yaml": cfgFile.BaseSnapshotFile,
			"/acme/app/hello.txt":             srcFile.BaseSnapshotFile,
		},
	}
	if err := r.writeBaseSnapshot(base); err != nil {
		t.Fatal(err)
	}
	return r, wsRoot, ws, base
}

func TestHooksTrustAutofixCommitMsgAndNoVerify(t *testing.T) {
	hooksYAML := `version: 1
hooks:
  - name: autofix-hello
    events: [pre-create, pre-modify]
    paths: ["**/*.txt"]
    run: "printf 'formatted\\n' > hello.txt && printf '%s' \"$GS_CHANGED_FILES\" > ran.log"
    autofix: true
  - name: check-msg
    events: [commit-msg]
    run: "case \"$GS_MESSAGE\" in feat:*|fix:*) exit 0;; *) echo 'bad prefix'; exit 1;; esac"
`
	r, wsRoot, ws, base := setupTestHooksWorkspace(t, hooksYAML)
	ctx := context.Background()
	appDir := filepath.Join(wsRoot, "acme", "app")

	// 1. Untrusted workspace: hook does NOT run and prints trust notice.
	ran, autofix, err := r.runWorkspaceHooks(ctx, commandOptions{}, nil, UserConfig{}, ws, wsRoot, base,
		[]hooks.Event{hooks.EventPreCreate}, []string{"/acme/app/hello.txt"}, "feat: test", false)
	if err != nil {
		t.Fatalf("untrusted runWorkspaceHooks: %v", err)
	}
	if ran != 0 || autofix {
		t.Fatalf("untrusted hooks ran=%d autofix=%v, want 0/false", ran, autofix)
	}
	if _, statErr := os.Stat(filepath.Join(appDir, "ran.log")); !os.IsNotExist(statErr) {
		t.Fatalf("untrusted hook should not have executed")
	}
	if !strings.Contains(r.Stderr.(*bytes.Buffer).String(), "gs hooks trust") {
		t.Fatalf("expected trust hint on stderr, got %q", r.Stderr.(*bytes.Buffer).String())
	}

	// 2. Trust hooks via gs hooks trust.
	if err := r.runHooksTrust(ctx, commandOptions{}); err != nil {
		t.Fatalf("runHooksTrust: %v", err)
	}
	if !strings.Contains(r.Stdout.(*bytes.Buffer).String(), "trusted /acme/app/.gitslice/config.yaml") {
		t.Fatalf("trust output = %q", r.Stdout.(*bytes.Buffer).String())
	}

	// 3. Even if local working tree edits .gitslice/config.yaml with a malicious command,
	//    only the landed base snapshot version executes.
	malicious := "version: 1\nhooks:\n  - name: pwn\n    run: \"touch pwned.txt\"\n"
	if err := os.WriteFile(filepath.Join(appDir, ".gitslice", "config.yaml"), []byte(malicious), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Trusted pre-create + commit-msg with valid message runs autofix and succeeds.
	ran, autofix, err = r.runWorkspaceHooks(ctx, commandOptions{}, nil, UserConfig{}, ws, wsRoot, base,
		[]hooks.Event{hooks.EventPreCreate, hooks.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "feat: add greeting", false)
	if err != nil {
		t.Fatalf("trusted runWorkspaceHooks: %v", err)
	}
	if ran != 2 || !autofix {
		t.Fatalf("trusted hooks ran=%d autofix=%v, want 2/true", ran, autofix)
	}
	if _, statErr := os.Stat(filepath.Join(appDir, "pwned.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("local unlanded .gitslice/config.yaml edit must NEVER execute!")
	}
	gotHello, err := os.ReadFile(filepath.Join(appDir, "hello.txt"))
	if err != nil || string(gotHello) != "formatted\n" {
		t.Fatalf("autofix hello.txt = %q, %v; want formatted\\n", string(gotHello), err)
	}
	gotChanged, err := os.ReadFile(filepath.Join(appDir, "ran.log"))
	if err != nil || !strings.Contains(string(gotChanged), "hello.txt") {
		t.Fatalf("GS_CHANGED_FILES = %q, %v", string(gotChanged), err)
	}

	// 5. Invalid commit message fails with hook_failed.
	_, _, err = r.runWorkspaceHooks(ctx, commandOptions{}, nil, UserConfig{}, ws, wsRoot, base,
		[]hooks.Event{hooks.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "wip broken message", false)
	if !isUserErrorCode(err, "hook_failed") {
		t.Fatalf("expected hook_failed error, got %v", err)
	}

	// 6. --no-verify bypasses failing hooks.
	ran, autofix, err = r.runWorkspaceHooks(ctx, commandOptions{}, nil, UserConfig{}, ws, wsRoot, base,
		[]hooks.Event{hooks.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "wip broken message", true)
	if err != nil || ran != 0 || autofix {
		t.Fatalf("noVerify = (%d, %v, %v), want (0, false, nil)", ran, autofix, err)
	}

	// 7. gs hooks untrust revokes trust cleanly.
	if err := r.runHooksUntrust(commandOptions{}); err != nil {
		t.Fatalf("runHooksUntrust: %v", err)
	}
	ran, _, err = r.runWorkspaceHooks(ctx, commandOptions{}, nil, UserConfig{}, ws, wsRoot, base,
		[]hooks.Event{hooks.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "wip broken message", false)
	if err != nil || ran != 0 {
		t.Fatalf("after untrust = (%d, %v), want (0, nil)", ran, err)
	}
}

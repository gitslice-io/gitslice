package runnerd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestHostCheckCleansReadOnlyGoModHomeWithoutTempGrowth(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX read-only directory cleanup test requires unix")
	}

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	extDir := t.TempDir()
	extFile := filepath.Join(extDir, "sentinel.txt")
	if err := os.WriteFile(extFile, []byte("keep-me"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(extFile, 0o644) })

	repo := newFakeCheckRepo(map[string][]*corev1.TreeEntry{"/": nil}, nil)
	addr, stop := startFakeCheckRepoServer(t, repo)
	defer stop()

	var stderrBuf bytes.Buffer
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = addr
	d.Host.Stderr = &stderrBuf
	d.BaseCtx = context.Background()
	d.SendQueue = &SendQueue{
		Ch:   make(chan *corev1.RunnerMessage, 64),
		Done: make(chan struct{}),
	}
	d.checkRuns = map[string]activeRunEntry{}

	cmd := fmt.Sprintf(`
set -eu
moddir="$HOME/.cache/gitslice-deploy/go-mod/example.com/dep@v1.0.0/sub"
mkdir -p "$moddir"
printf 'module dep\n' > "$moddir/go.mod"
chmod 0444 "$moddir/go.mod"
ln -s %q "$moddir/ext-link"
chmod 0555 "$moddir" "$(dirname "$moddir")"
printf 'home=%%s\n' "$HOME"
`, extFile)

	for i := 1; i <= 4; i++ {
		runID := fmt.Sprintf("run-ro-home-%d", i)
		d.HandleAssignRuns(&corev1.AssignRuns{
			ServerAddr: addr,
			Runs: []*corev1.WorkflowRunAssignment{{
				RunId:            runID,
				ExecutionEpoch:   1,
				WorkflowId:       "deploy-server-vm",
				ResultTreeId:     "tree-1",
				Command:          cmd,
				MaterializePaths: []string{"/"},
			}},
		})

		updates := collectCheckRunUpdates(d.SendQueue.Ch, runID)
		var terminal *corev1.WorkflowRunUpdate
		for _, u := range updates {
			if u.GetFinal() {
				terminal = u
			}
		}
		if terminal == nil {
			t.Fatalf("run %s missing terminal update", runID)
		}
		if terminal.GetConclusion() != "success" {
			t.Fatalf("run %s conclusion = %q (summary=%q), want success", runID, terminal.GetConclusion(), terminal.GetSummary())
		}
	}

	if stderr := stderrBuf.String(); strings.Contains(stderr, "remove failed") {
		t.Fatalf("unexpected cleanup error on stderr: %s", stderr)
	}

	entries, err := os.ReadDir(isolatedTmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "gs-check-home-") || strings.HasPrefix(name, "gitslice-check-") {
			t.Fatalf("leaked temp directory after repeated host-exec runs: %s", name)
		}
	}

	info, err := os.Lstat(extFile)
	if err != nil {
		t.Fatalf("external sentinel file missing: %v", err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("external sentinel file mode = %o, want 0444", info.Mode().Perm())
	}
	if raw, err := os.ReadFile(extFile); err != nil || string(raw) != "keep-me" {
		t.Fatalf("external sentinel content = (%q, %v), want keep-me", string(raw), err)
	}
}

func TestDeployWorkflowCacheReuseAcrossConsecutiveRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell and flock test requires unix")
	}

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)
	persistentCache := filepath.Join(t.TempDir(), "gitslice-deploy")
	t.Setenv("GITSLICE_DEPLOY_CACHE_ROOT", persistentCache)

	repo := newFakeCheckRepo(map[string][]*corev1.TreeEntry{"/": nil}, nil)
	addr, stop := startFakeCheckRepoServer(t, repo)
	defer stop()

	var stderrBuf bytes.Buffer
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = addr
	d.Host.Stderr = &stderrBuf
	d.BaseCtx = context.Background()
	d.SendQueue = &SendQueue{
		Ch:   make(chan *corev1.RunnerMessage, 64),
		Done: make(chan struct{}),
	}
	d.checkRuns = map[string]activeRunEntry{}

	deployScript := `
set -eu
if [ -n "${GITSLICE_DEPLOY_CACHE_ROOT:-}" ]; then
  CACHE_ROOT="$GITSLICE_DEPLOY_CACHE_ROOT"
elif [ -d /var/lib/gitslice-deployer ] && { [ -w /var/lib/gitslice-deployer/.cache ] || [ -w /var/lib/gitslice-deployer ]; }; then
  CACHE_ROOT="/var/lib/gitslice-deployer/.cache/gitslice-deploy"
else
  CACHE_ROOT="${HOME:-/tmp}/.cache/gitslice-deploy"
fi
export GOMODCACHE="$CACHE_ROOT/go-mod"
export GOCACHE="$CACHE_ROOT/go-build"
mkdir -p "$GOMODCACHE" "$GOCACHE"
if command -v flock >/dev/null 2>&1; then
  exec 9>>"$CACHE_ROOT/.prune.lock"
  flock -s 9
fi
trap 'exec 9>&- 2>/dev/null || true' EXIT
modfile="$GOMODCACHE/example.com/dep@v1.0.0/go.mod"
if [ -f "$modfile" ]; then
  printf 'CACHE_HIT=1\n'
else
  printf 'CACHE_HIT=0\n'
  mkdir -p "$(dirname "$modfile")"
  printf 'module dep\n' > "$modfile"
  chmod 0444 "$modfile"
  chmod 0555 "$(dirname "$modfile")"
fi
printf 'build-artifact\n' > "$GOCACHE/artifact.a"
printf 'JOB_HOME=%s\n' "$HOME"
exec 9>&- 2>/dev/null || true
`

	runOnce := func(runID string) (string, string) {
		t.Helper()
		d.HandleAssignRuns(&corev1.AssignRuns{
			ServerAddr: addr,
			Runs: []*corev1.WorkflowRunAssignment{{
				RunId:            runID,
				ExecutionEpoch:   1,
				WorkflowId:       "deploy-server-vm",
				ResultTreeId:     "tree-1",
				Command:          deployScript,
				MaterializePaths: []string{"/"},
			}},
		})
		updates := collectCheckRunUpdates(d.SendQueue.Ch, runID)
		var logs strings.Builder
		var terminal *corev1.WorkflowRunUpdate
		for _, u := range updates {
			if u.GetLogChunk() != "" {
				logs.WriteString(u.GetLogChunk())
			}
			if u.GetFinal() {
				terminal = u
			}
		}
		if terminal == nil || terminal.GetConclusion() != "success" {
			t.Fatalf("run %s failed: terminal=%+v logs=%s", runID, terminal, logs.String())
		}
		var jobHome string
		for _, line := range strings.Split(logs.String(), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "JOB_HOME="); ok {
				jobHome = v
			}
		}
		return logs.String(), jobHome
	}

	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(persistentCache, "go-mod", "example.com", "dep@v1.0.0"), 0o700)
	})

	log1, home1 := runOnce("deploy-run-1")
	log2, home2 := runOnce("deploy-run-2")

	if !strings.Contains(log1, "CACHE_HIT=0") {
		t.Fatalf("run 1 expected initial cache miss, got logs:\n%s", log1)
	}
	if !strings.Contains(log2, "CACHE_HIT=1") {
		t.Fatalf("run 2 expected persistent cache hit, got logs:\n%s", log2)
	}
	if home1 == "" || home2 == "" || home1 == home2 {
		t.Fatalf("expected isolated per-job HOME directories, got home1=%q home2=%q", home1, home2)
	}
	if _, err := os.Stat(filepath.Join(persistentCache, "go-mod", "example.com", "dep@v1.0.0", "go.mod")); err != nil {
		t.Fatalf("expected persistent go-mod cache populated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(persistentCache, "go-build", "artifact.a")); err != nil {
		t.Fatalf("expected persistent go-build cache populated: %v", err)
	}

	entries, err := os.ReadDir(isolatedTmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "gs-check-home-") || strings.HasPrefix(name, "gitslice-check-") {
			t.Fatalf("leaked temp dir after consecutive deploy runs: %s", name)
		}
	}
}

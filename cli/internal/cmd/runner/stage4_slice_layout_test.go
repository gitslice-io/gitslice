package runner

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func collectRunnerUpdates(ch <-chan *corev1.RunnerMessage, runID string) []*corev1.WorkflowRunUpdate {
	var updates []*corev1.WorkflowRunUpdate
	for {
		select {
		case msg := <-ch:
			if u := msg.GetRunUpdate(); u != nil && u.GetRunId() == runID {
				updates = append(updates, u)
			}
		default:
			return updates
		}
	}
}

func TestResolveRunnerWorkDirAccountRelativeAndUnbound(t *testing.T) {
	workRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workRoot, "services", "checkout"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("account_relative default root ignores disjoint defining folder", func(t *testing.T) {
		got, err := runnerd.ResolveRunLogicalWorkDir(workRoot, &corev1.WorkflowRunAssignment{
			Account:        "acme",
			Folder:         "/acme/ops",
			CheckoutLayout: "account_relative",
			WorkingDir:     "",
		})
		if err != nil {
			t.Fatalf("ResolveRunLogicalWorkDir: %v", err)
		}
		if got != "/" {
			t.Fatalf("got %q, want /", got)
		}
		if _, err := os.Stat(filepath.Join(workRoot, "ops")); !os.IsNotExist(err) {
			t.Fatalf("disjoint defining folder ops/ must not exist, stat err=%v", err)
		}
	})

	t.Run("account_relative explicit working_dir relative or leading slash", func(t *testing.T) {
		for _, wd := range []string{"services/checkout", "/services/checkout", "./services/checkout"} {
			got, err := runnerd.ResolveRunLogicalWorkDir(workRoot, &corev1.WorkflowRunAssignment{
				Account:        "acme",
				Folder:         "/acme/ops",
				CheckoutLayout: "account_relative",
				WorkingDir:     wd,
			})
			if err != nil {
				t.Fatalf("ResolveRunLogicalWorkDir(%q): %v", wd, err)
			}
			if got != "/services/checkout" {
				t.Fatalf("wd=%q: got %q, want /services/checkout", wd, got)
			}
		}
	})

	t.Run("account_relative rejects traversal attempts", func(t *testing.T) {
		badDirs := []string{
			"..",
			"../outside",
			"/../outside",
			"///../outside",
			"services/../../outside",
			"services/../checkout",
			`services\..\outside`,
			"services\x00checkout",
		}
		for _, wd := range badDirs {
			if got, err := runnerd.ResolveRunLogicalWorkDir(workRoot, &corev1.WorkflowRunAssignment{
				Account:        "acme",
				Folder:         "/acme/ops",
				CheckoutLayout: "account_relative",
				WorkingDir:     wd,
			}); err == nil {
				t.Fatalf("expected error for traversal working_dir %q, got %q", wd, got)
			}
		}
	})

	t.Run("account_relative rejects symlink escaping workspace root", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires unix permissions")
		}
		outside := t.TempDir()
		linkPath := filepath.Join(workRoot, "escape-link")
		if err := os.Symlink(outside, linkPath); err != nil {
			t.Fatal(err)
		}
		if got, err := runnerd.ResolveRunLogicalWorkDir(workRoot, &corev1.WorkflowRunAssignment{
			Account:        "acme",
			Folder:         "/acme/ops",
			CheckoutLayout: "account_relative",
			WorkingDir:     "escape-link/sub",
		}); err == nil {
			t.Fatalf("expected symlink escape error, got %q", got)
		}
	})

	t.Run("unbound layout preserves defining folder behavior", func(t *testing.T) {
		got, err := runnerd.ResolveRunLogicalWorkDir(workRoot, &corev1.WorkflowRunAssignment{
			Account:        "acme",
			Folder:         "/acme/ops",
			CheckoutLayout: "",
			WorkingDir:     "scripts",
		})
		if err != nil {
			t.Fatalf("ResolveRunLogicalWorkDir unbound: %v", err)
		}
		if got != "/ops/scripts" {
			t.Fatalf("got %q, want /ops/scripts", got)
		}
	})
}

func TestHandleAssignRunsAccountRelativeHostAndContainerGuards(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script test")
	}

	newDaemon := func(t *testing.T) (*runnerd.Daemon, *runnerd.SendQueue) {
		t.Helper()
		sq := &runnerd.SendQueue{
			Ch:   make(chan *corev1.RunnerMessage, 32),
			Done: make(chan struct{}),
		}
		d := runnerd.NewDaemon(context.Background(), runnerd.HostCallbacks{
			ServerAddr: "127.0.0.1:50051",
			Home:       t.TempDir(),
		})
		d.SendQueue = sq
		return d, sq
	}

	t.Run("host execution uses account_relative root and exports commit/slice env", func(t *testing.T) {
		d, sq := newDaemon(t)
		d.HandleAssignRuns(&corev1.AssignRuns{
			Runs: []*corev1.WorkflowRunAssignment{{
				RunId:          "wrun_host_bound_1",
				ExecutionEpoch: 1,
				Account:        "acme",
				WorkflowId:     "ops/deploy-checkout",
				Folder:         "/acme/ops",
				CommitId:       "sha256:pin123",
				Slice:          &corev1.SliceRef{Account: "acme", Slice: "checkout"},
				Checkout:       "none",
				CheckoutLayout: "account_relative",
				Command:        `echo "OPS_EXISTS=$(test -e ops && echo yes || echo no)"; echo "COMMIT=$GITSLICE_COMMIT"; echo "PIN=$GITSLICE_PINNED_COMMIT"; echo "SLICE=$GITSLICE_TARGET_SLICE"`,
			}},
		})

		updates := collectRunnerUpdates(sq.Ch, "wrun_host_bound_1")
		if len(updates) < 2 {
			t.Fatalf("updates = %d, want >= 2", len(updates))
		}
		final := updates[len(updates)-1]
		var logs strings.Builder
		for _, u := range updates {
			logs.WriteString(u.GetLogChunk())
		}
		if final.GetConclusion() != "success" {
			t.Fatalf("conclusion = %q, want success (logs=%s)", final.GetConclusion(), logs.String())
		}
		for _, want := range []string{
			"OPS_EXISTS=no",
			"COMMIT=sha256:pin123",
			"PIN=sha256:pin123",
			"SLICE=acme/checkout",
		} {
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("expected %q in logs:\n%s", want, logs.String())
			}
		}
	})

	t.Run("container execution validates account_relative working_dir and build.context", func(t *testing.T) {
		d, sq := newDaemon(t)
		var captured workflowspec.ExecSpec
		d.RunExecHook = func(_ context.Context, _ string, spec workflowspec.ExecSpec) (checkexec.Result, error) {
			captured = spec
			return checkexec.Result{Status: "passed"}, nil
		}
		d.HandleAssignRuns(&corev1.AssignRuns{
			Runs: []*corev1.WorkflowRunAssignment{{
				RunId:          "wrun_ctr_bound_1",
				ExecutionEpoch: 1,
				Account:        "acme",
				WorkflowId:     "ops/deploy-checkout",
				Folder:         "/acme/ops",
				CommitId:       "sha256:pin456",
				Slice:          &corev1.SliceRef{Account: "acme", Slice: "checkout"},
				Checkout:       "none",
				CheckoutLayout: "account_relative",
				WorkingDir:     "services/checkout",
				Image:          "alpine:3.20",
				Build:          &corev1.RunImageBuild{ContextDir: "services/checkout", Dockerfile: "Dockerfile"},
				Command:        "echo ok",
			}},
		})
		updates := collectRunnerUpdates(sq.Ch, "wrun_ctr_bound_1")
		if updates[len(updates)-1].GetConclusion() != "success" {
			t.Fatalf("unexpected updates: %+v", updates)
		}
		if captured.WorkingDir != "/services/checkout" {
			t.Fatalf("spec.WorkingDir = %q, want /services/checkout", captured.WorkingDir)
		}
		if captured.Build == nil || captured.Build.ContextDir != "/services/checkout" {
			t.Fatalf("spec.Build = %+v, want ContextDir=/services/checkout", captured.Build)
		}
		if captured.Env["GITSLICE_COMMIT"] != "sha256:pin456" || captured.Env["GITSLICE_TARGET_SLICE"] != "acme/checkout" {
			t.Fatalf("unexpected container env: %v", captured.Env)
		}
	})

	t.Run("rejects traversal working_dir and build.context without executing", func(t *testing.T) {
		d, sq := newDaemon(t)
		d.RunExecHook = func(_ context.Context, _ string, _ workflowspec.ExecSpec) (checkexec.Result, error) {
			t.Fatal("RunExecHook must not be called on traversal")
			return checkexec.Result{}, nil
		}
		d.HandleAssignRuns(&corev1.AssignRuns{
			Runs: []*corev1.WorkflowRunAssignment{
				{
					RunId:          "wrun_escape_wd",
					ExecutionEpoch: 1,
					Account:        "acme",
					WorkflowId:     "ops/deploy-checkout",
					Checkout:       "none",
					CheckoutLayout: "account_relative",
					WorkingDir:     "../etc",
					Image:          "alpine:3.20",
					Command:        "echo nope",
				},
				{
					RunId:          "wrun_escape_ctx",
					ExecutionEpoch: 1,
					Account:        "acme",
					WorkflowId:     "ops/deploy-checkout",
					Checkout:       "none",
					CheckoutLayout: "account_relative",
					Build:          &corev1.RunImageBuild{ContextDir: "../outside", Dockerfile: "Dockerfile"},
					Command:        "echo nope",
				},
			},
		})
		byRun := map[string][]*corev1.WorkflowRunUpdate{}
		for {
			select {
			case msg := <-sq.Ch:
				if u := msg.GetRunUpdate(); u != nil {
					byRun[u.GetRunId()] = append(byRun[u.GetRunId()], u)
				}
			default:
				goto drained
			}
		}
	drained:
		for _, rid := range []string{"wrun_escape_wd", "wrun_escape_ctx"} {
			updates := byRun[rid]
			if len(updates) == 0 {
				t.Fatalf("missing updates for %s", rid)
			}
			final := updates[len(updates)-1]
			if final.GetConclusion() != "infra_error" || !strings.Contains(final.GetSummary(), "escapes workspace root") {
				t.Fatalf("%s final = %+v, want infra_error with escapes workspace root", rid, final)
			}
		}
	})
}

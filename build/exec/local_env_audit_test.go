package exec_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
)

const (
	localEnvAuditBegin = "LOCAL_ENV_AUDIT_BEGIN"
	localEnvAuditEnd   = "LOCAL_ENV_AUDIT_END"
)

// TestLocalEnvAuditHelperProcess is re-executed as a real child subprocess by
// LocalExecutor to dump its exact execve os.Environ() with zero shell wrapper
// pollution (no PWD/SHLVL/_ injection) and zero extra trigger env vars.
func TestLocalEnvAuditHelperProcess(t *testing.T) {
	dump := false
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) && os.Args[i+1] == "dump-env" {
			dump = true
			break
		}
	}
	if !dump {
		return
	}
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	raw, err := json.Marshal(envMap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal env: %v\n", err)
		os.Exit(2)
	}
	fmt.Printf("%s\n%s\n%s\n", localEnvAuditBegin, string(raw), localEnvAuditEnd)
	os.Exit(0)
}

func parseDumpedEnv(t *testing.T, output string) map[string]string {
	t.Helper()
	start := strings.Index(output, localEnvAuditBegin+"\n")
	if start < 0 {
		t.Fatalf("missing %s marker in child output:\n%s", localEnvAuditBegin, output)
	}
	rest := output[start+len(localEnvAuditBegin)+1:]
	end := strings.Index(rest, "\n"+localEnvAuditEnd)
	if end < 0 {
		t.Fatalf("missing %s marker in child output:\n%s", localEnvAuditEnd, output)
	}
	var env map[string]string
	if err := json.Unmarshal([]byte(rest[:end]), &env); err != nil {
		t.Fatalf("unmarshal child env JSON: %v\nraw=%s", err, rest[:end])
	}
	return env
}

func TestLocalEnvAudit_IsolateEnvAllowlistAndZeroLeakage(t *testing.T) {
	// Poison the host environment with untracked ambient/secret/toolchain vars,
	// tracked build-affecting vars, and allowlisted runtime locator vars.
	untrackedPoison := map[string]string{
		"UNTRACKED_AMBIENT_POISON": "must-not-leak",
		"AWS_SECRET_ACCESS_KEY":    "fake-secret-key",
		"TERM":                     "xterm-256color",
		"SSH_AUTH_SOCK":            "/tmp/fake-ssh.sock",
		"LD_PRELOAD":               "/tmp/fake-preload.so",
		"LD_LIBRARY_PATH":          "/tmp/fake-ld",
		"PYTHONPATH":               "/tmp/fake-py",
		"GOPROXY":                  "https://poison.invalid",
		"GOMAXPROCS":               "99",
		"CUSTOM_TERMINAL_NOISE":    "noise-123",
	}
	trackedHost := map[string]string{
		"NODE_ENV":         "development",
		"LC_ALL":           "C",
		"CPATH":            "/opt/audit-inc",
		"CGO_ENABLED":      "0",
		"CGO_CFLAGS":       "-DAUDIT=1",
		"GODEBUG":          "gctrace=0",
		"GOENV":            "off",
		"GOMODCACHE":       "/tmp/audit-gomodcache",
		"GRADLE_USER_HOME": "/tmp/audit-gradle-home",
		"SHELL":            "/bin/sh",
		"TZ":               "UTC",
		"RUSTFLAGS":        "-C opt-level=2",
		"PYTHONHASHSEED":   "42",
		"XDG_CONFIG_HOME":  "/tmp/audit-xdg-config",
		"XDG_DATA_HOME":    "/tmp/audit-xdg-data",
	}
	runtimeHost := map[string]string{
		"XDG_CACHE_HOME": "/tmp/audit-xdg-cache",
		"PIP_CACHE_DIR":  "/tmp/audit-pip-cache",
	}

	for k, v := range untrackedPoison {
		if graph.IsTrackedBuildEnvVar(k) || graph.IsRuntimeHostEnvVar(k) {
			t.Fatalf("test setup error: %s expected to be untracked", k)
		}
		t.Setenv(k, v)
	}
	for k, v := range trackedHost {
		if !graph.IsTrackedBuildEnvVar(k) {
			t.Fatalf("test setup error: %s expected to be tracked", k)
		}
		t.Setenv(k, v)
	}
	for k, v := range runtimeHost {
		if !graph.IsRuntimeHostEnvVar(k) {
			t.Fatalf("test setup error: %s expected to be runtime host var", k)
		}
		t.Setenv(k, v)
	}

	helperArgv := []string{os.Args[0], "-test.run=^TestLocalEnvAuditHelperProcess$", "--", "dump-env"}

	t.Run("isolated_with_planned_action_key_env", func(t *testing.T) {
		hostEnv := graph.ParseEnviron(os.Environ())
		targetEnv := map[string]string{
			"GOWORK":  "off",
			"GOFLAGS": "-mod=readonly -buildvcs=false",
		}
		effEnv := graph.ResolveEffectiveEnv(hostEnv, targetEnv, nil)
		keyIn := graph.ActionKeyInputs{
			Account:  "demo",
			Target:   "//demo/audit:test",
			Kind:     graph.KindTest,
			Platform: "linux/amd64",
			Command:  helperArgv,
			Env:      effEnv,
		}

		exec := &buildexec.LocalExecutor{}
		res := exec.Run(context.Background(), buildexec.CommandRequest{
			WorkDir:    t.TempDir(),
			Argv:       helperArgv,
			TargetEnv:  effEnv,
			IsolateEnv: true,
		})
		if res.ExitCode != 0 {
			t.Fatalf("helper subprocess failed (exit=%d):\n%s", res.ExitCode, res.Output)
		}
		childEnv := parseDumpedEnv(t, res.Output)

		// 1. ZERO untracked poisoned variables may leak.
		for k := range untrackedPoison {
			if got, leaked := childEnv[k]; leaked {
				t.Errorf("untracked ambient host env %s=%q leaked into isolated child", k, got)
			}
		}

		// 2. EVERY visible child env key must be EITHER:
		//    - in TrackedBuildEnvVars AND present in ActionKeyInputs.Env with exact value, OR
		//    - in RuntimeHostEnvVars AND disjoint from TrackedBuildEnvVars.
		for k, got := range childEnv {
			isTracked := graph.IsTrackedBuildEnvVar(k)
			isRuntime := graph.IsRuntimeHostEnvVar(k)
			if isTracked && isRuntime {
				t.Errorf("env key %s appears in both TrackedBuildEnvVars and RuntimeHostEnvVars", k)
			}
			if !isTracked && !isRuntime {
				t.Errorf("unallowlisted env key %s=%q leaked into isolated child process", k, got)
				continue
			}
			if isTracked {
				want, inKey := keyIn.Env[k]
				if !inKey {
					t.Errorf("tracked env key %s=%q visible to child but missing from ActionKeyInputs.Env", k, got)
				} else if want != got {
					t.Errorf("tracked env key %s mismatch: child=%q ActionKeyInputs.Env=%q", k, got, want)
				}
			}
		}

		// 3. Every planned tracked var in ActionKeyInputs.Env must actually reach the child.
		for k, want := range keyIn.Env {
			if got, ok := childEnv[k]; !ok || got != want {
				t.Errorf("planned ActionKeyInputs.Env[%s]=%q did not match child env (%q, present=%v)", k, want, got, ok)
			}
		}
		// 4. Allowlisted runtime locator vars must remain available to the child.
		for k, want := range runtimeHost {
			if got := childEnv[k]; got != want {
				t.Errorf("expected runtime locator %s=%q in child, got %q", k, want, got)
			}
		}
	})

	t.Run("isolated_without_target_env_blocks_raw_tracked_host_vars", func(t *testing.T) {
		exec := &buildexec.LocalExecutor{}
		res := exec.Run(context.Background(), buildexec.CommandRequest{
			WorkDir:    t.TempDir(),
			Argv:       helperArgv,
			TargetEnv:  nil,
			IsolateEnv: true,
		})
		if res.ExitCode != 0 {
			t.Fatalf("helper subprocess failed (exit=%d):\n%s", res.ExitCode, res.Output)
		}
		childEnv := parseDumpedEnv(t, res.Output)

		for k, got := range childEnv {
			if graph.IsTrackedBuildEnvVar(k) {
				t.Errorf("tracked host env %s=%q leaked directly from os.Environ() without TargetEnv", k, got)
			}
			if !graph.IsRuntimeHostEnvVar(k) {
				t.Errorf("non-runtime env %s=%q leaked into isolated child with empty TargetEnv", k, got)
			}
		}
		for k := range untrackedPoison {
			if got, leaked := childEnv[k]; leaked {
				t.Errorf("untracked poison %s=%q leaked", k, got)
			}
		}
	})

	t.Run("strip_env_and_empty_target_override_remove_runtime_vars", func(t *testing.T) {
		exec := &buildexec.LocalExecutor{
			StripEnv: []string{"XDG_CACHE_HOME"},
		}
		res := exec.Run(context.Background(), buildexec.CommandRequest{
			WorkDir:    t.TempDir(),
			Argv:       helperArgv,
			TargetEnv:  map[string]string{"PIP_CACHE_DIR": ""},
			IsolateEnv: true,
		})
		if res.ExitCode != 0 {
			t.Fatalf("helper subprocess failed (exit=%d):\n%s", res.ExitCode, res.Output)
		}
		childEnv := parseDumpedEnv(t, res.Output)
		if got, ok := childEnv["XDG_CACHE_HOME"]; ok {
			t.Errorf("StripEnv failed to strip XDG_CACHE_HOME=%q", got)
		}
		if got, ok := childEnv["PIP_CACHE_DIR"]; ok {
			t.Errorf("empty TargetEnv value failed to unset PIP_CACHE_DIR=%q", got)
		}
	})

	t.Run("non_isolated_extra_env_explicitly_unsets_host_var", func(t *testing.T) {
		exec := &buildexec.LocalExecutor{}
		res := exec.Run(context.Background(), buildexec.CommandRequest{
			WorkDir:    t.TempDir(),
			Argv:       helperArgv,
			ExtraEnv:   map[string]string{"UNTRACKED_AMBIENT_POISON": ""},
			IsolateEnv: false,
		})
		if res.ExitCode != 0 {
			t.Fatalf("helper subprocess failed (exit=%d):\n%s", res.ExitCode, res.Output)
		}
		childEnv := parseDumpedEnv(t, res.Output)
		if got, ok := childEnv["UNTRACKED_AMBIENT_POISON"]; ok {
			t.Errorf("empty ExtraEnv failed to unset UNTRACKED_AMBIENT_POISON=%q when IsolateEnv=false", got)
		}
	})
}

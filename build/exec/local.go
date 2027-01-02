package exec

import (
	"bytes"
	"context"
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/build/graph"
)

// LocalExecutor runs actions via local subprocesses with caller-configurable
// environment sanitization (no repository-specific variables are hardcoded).
type LocalExecutor struct {
	// StripEnv lists ambient environment variable names removed before running
	// child commands so host-specific settings do not leak into hermetic tests.
	StripEnv []string
	// WaitDelay bounds graceful I/O drain after subprocess exit (default 5s).
	WaitDelay time.Duration
}

var _ Executor = (*LocalExecutor)(nil)

// Run executes req via os/exec in req.WorkDir with a deterministically sorted
// environment map, including standard POSIX execvp ENOEXEC shell fallback for
// shebang-less wrapper scripts.
func (l *LocalExecutor) Run(ctx context.Context, req CommandRequest) CommandResult {
	if len(req.Argv) == 0 {
		return CommandResult{ExitCode: 1, Output: "empty command"}
	}
	waitDelay := l.WaitDelay
	if waitDelay <= 0 {
		waitDelay = 5 * time.Second
	}

	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if req.IsolateEnv {
				// Forward only allowlisted OS/toolchain locator variables from the
				// raw host environment; tracked build variables (e.g. NODE_ENV,
				// CGO_ENABLED, RUSTFLAGS) enter exclusively through req.TargetEnv
				// (EffectiveEnv) so planning and execution never diverge, and
				// untracked ambient host variables cannot silently affect cached runs.
				if !graph.IsRuntimeHostEnvVar(k) || graph.IsTrackedBuildEnvVar(k) {
					continue
				}
			}
			envMap[k] = v
		}
	}
	for _, strip := range l.StripEnv {
		delete(envMap, strip)
	}
	for k, v := range req.TargetEnv {
		if v == "" {
			delete(envMap, k)
		} else {
			envMap[k] = v
		}
	}
	for k, v := range req.ExtraEnv {
		if v == "" {
			delete(envMap, k)
		} else {
			envMap[k] = v
		}
	}
	envSlice := make([]string, 0, len(envMap))
	for k, v := range envMap {
		envSlice = append(envSlice, k+"="+v)
	}
	sort.Strings(envSlice)

	resolvedBin := req.Argv[0]
	if !strings.ContainsAny(resolvedBin, `/\`) {
		if found := LookPathInDir(req.WorkDir, resolvedBin, envMap["PATH"]); found != "" {
			resolvedBin = found
		} else if runtime.GOOS != "windows" {
			// CommandContext would otherwise fall back to the parent's PATH.
			return CommandResult{ExitCode: 1, Output: "executable file not found in $PATH: " + resolvedBin}
		}
	}

	runOnce := func(bin string, args []string) (int, string, error) {
		cmd := osexec.CommandContext(ctx, bin, args...)
		cmd.Dir = req.WorkDir
		cmd.WaitDelay = waitDelay
		cmd.Env = envSlice
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		if err == nil || errors.Is(err, osexec.ErrWaitDelay) {
			if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() != 0 {
				return cmd.ProcessState.ExitCode(), out.String(), nil
			}
			return 0, out.String(), nil
		}
		var exitErr *osexec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), out.String(), nil
		}
		return 1, out.String(), err
	}

	if req.TraceDeps {
		return runTracedCommand(ctx, req, resolvedBin, envSlice, waitDelay)
	}

	code, output, err := runOnce(resolvedBin, req.Argv[1:])
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "exec format error") {
		fallbackBin := resolvedBin
		if !strings.ContainsAny(fallbackBin, `/\`) {
			if resolved, lpErr := osexec.LookPath(req.Argv[0]); lpErr == nil {
				fallbackBin = resolved
			}
		}
		if fallbackBin != "" {
			shArgs := append([]string{fallbackBin}, req.Argv[1:]...)
			code, output, err = runOnce("/bin/sh", shArgs)
		}
	}
	if err != nil {
		return CommandResult{ExitCode: 1, Output: output + "\n" + err.Error()}
	}
	return CommandResult{ExitCode: code, Output: output}
}

// LookPathInDir finds a bare command on the action's PATH. Relative and
// empty entries refer to the action directory, even when the planner or
// executor process is running elsewhere.
func LookPathInDir(workDir, file, pathEnv string) string {
	if file == "" || strings.ContainsAny(file, `/\`) {
		return ""
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) {
			abs, err := filepath.Abs(filepath.Join(workDir, dir))
			if err != nil {
				continue
			}
			dir = abs
		}
		cand := filepath.Join(dir, file)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return cand
		}
	}
	return ""
}

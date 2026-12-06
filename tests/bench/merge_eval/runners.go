package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/merge"
	"gitslice.io/gitslice/core/diffutil"
)

// ToolConfig holds resolved binary paths and version metadata for the eval run.
type ToolConfig struct {
	MergirafBin string
	WeaveBin    string
	Versions    map[string]string
}

// MergeRunResult is the raw result of running one tool on one (base, ours, theirs).
type MergeRunResult struct {
	Status   string // "clean", "conflict", "error"
	Merged   []byte
	ExitCode int
	Warnings []string
	ErrMsg   string
	Duration time.Duration
}

// Runner executes a 3-way merge for a named tool.
type Runner interface {
	Name() string
	ExecutionMode() string // "in-process" or "subprocess"
	Version() string
	Merge(filePath string, base, ours, theirs []byte, workDir string) MergeRunResult
}

// ---------- 1. Gitslice production pipeline (diffutil.Merge3 -> TryAutoMerge) ----------

type gitslicePipelineRunner struct {
	version string
}

func (r *gitslicePipelineRunner) Name() string          { return "gitslice" }
func (r *gitslicePipelineRunner) ExecutionMode() string { return "in-process" }
func (r *gitslicePipelineRunner) Version() string       { return r.version }

func (r *gitslicePipelineRunner) Merge(filePath string, base, ours, theirs []byte, _ string) MergeRunResult {
	start := time.Now()
	merged, clean := diffutil.Merge3(base, ours, theirs, "ours", "theirs")
	if clean {
		if reason, valid := merge.ValidateMerged(filePath, base, ours, theirs, merged); !valid {
			return MergeRunResult{
				Status:   "conflict",
				Merged:   merge.BuildSemanticConflictContent(base, ours, theirs, "ours", "theirs", reason),
				ExitCode: 1,
				Duration: time.Since(start),
			}
		}
		return MergeRunResult{
			Status:   "clean",
			Merged:   merged,
			ExitCode: 0,
			Duration: time.Since(start),
		}
	}
	if autoMerged, ok := merge.TryAutoMerge(filePath, base, ours, theirs); ok {
		return MergeRunResult{
			Status:   "clean",
			Merged:   autoMerged,
			ExitCode: 0,
			Duration: time.Since(start),
		}
	}
	return MergeRunResult{
		Status:   "conflict",
		Merged:   merged,
		ExitCode: 1,
		Duration: time.Since(start),
	}
}

// ---------- 2. Gitslice TryAutoMerge direct (AST-only, skips line-merge fast path) ----------

type gitsliceASTDirectRunner struct {
	version string
}

func (r *gitsliceASTDirectRunner) Name() string          { return "gitslice_ast_direct" }
func (r *gitsliceASTDirectRunner) ExecutionMode() string { return "in-process" }
func (r *gitsliceASTDirectRunner) Version() string       { return r.version }

func (r *gitsliceASTDirectRunner) Merge(filePath string, base, ours, theirs []byte, _ string) MergeRunResult {
	start := time.Now()
	if autoMerged, ok := merge.TryAutoMerge(filePath, base, ours, theirs); ok {
		return MergeRunResult{
			Status:   "clean",
			Merged:   autoMerged,
			ExitCode: 0,
			Duration: time.Since(start),
		}
	}
	return MergeRunResult{
		Status:   "conflict",
		ExitCode: 1,
		Duration: time.Since(start),
	}
}

// ---------- 3. Gitslice diffutil.Merge3 (in-process line merge baseline) ----------

type diffutilLineRunner struct {
	version string
}

func (r *diffutilLineRunner) Name() string          { return "diffutil_line" }
func (r *diffutilLineRunner) ExecutionMode() string { return "in-process" }
func (r *diffutilLineRunner) Version() string       { return r.version }

func (r *diffutilLineRunner) Merge(_ string, base, ours, theirs []byte, _ string) MergeRunResult {
	start := time.Now()
	merged, clean := diffutil.Merge3(base, ours, theirs, "ours", "theirs")
	dur := time.Since(start)
	if clean {
		return MergeRunResult{Status: "clean", Merged: merged, ExitCode: 0, Duration: dur}
	}
	return MergeRunResult{Status: "conflict", Merged: merged, ExitCode: 1, Duration: dur}
}

// ---------- 4. git merge-file (subprocess) ----------

type gitMergeFileRunner struct {
	version string
}

func (r *gitMergeFileRunner) Name() string          { return "git_merge_file" }
func (r *gitMergeFileRunner) ExecutionMode() string { return "subprocess" }
func (r *gitMergeFileRunner) Version() string       { return r.version }

func (r *gitMergeFileRunner) Merge(filePath string, base, ours, theirs []byte, workDir string) MergeRunResult {
	baseFile, oursFile, theirsFile, err := writeFixtureFiles(workDir, filepath.Base(filePath), base, ours, theirs)
	if err != nil {
		return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: err.Error()}
	}
	// Note argument order for git merge-file: <current/ours> <orig/base> <other/theirs>.
	start := time.Now()
	cmd := exec.Command("git", "merge-file", "-p", "-q", oursFile, baseFile, theirsFile)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	dur := time.Since(start)

	if err == nil {
		return MergeRunResult{Status: "clean", Merged: stdout.Bytes(), ExitCode: 0, Duration: dur}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		// git merge-file exits 1..127 with the count of conflicts.
		if code >= 1 && code <= 127 {
			return MergeRunResult{Status: "conflict", Merged: stdout.Bytes(), ExitCode: code, Duration: dur}
		}
		return MergeRunResult{Status: "error", ExitCode: code, ErrMsg: strings.TrimSpace(stderr.String()), Duration: dur}
	}
	return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: err.Error(), Duration: dur}
}

// ---------- 5. mergiraf (subprocess) ----------

type mergirafRunner struct {
	bin     string
	version string
}

func (r *mergirafRunner) Name() string          { return "mergiraf" }
func (r *mergirafRunner) ExecutionMode() string { return "subprocess" }
func (r *mergirafRunner) Version() string       { return r.version }

func (r *mergirafRunner) Merge(filePath string, base, ours, theirs []byte, workDir string) MergeRunResult {
	baseFile, oursFile, theirsFile, err := writeFixtureFiles(workDir, filepath.Base(filePath), base, ours, theirs)
	if err != nil {
		return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: err.Error()}
	}
	outFile := filepath.Join(workDir, "out_"+filepath.Base(filePath))
	xdgDir := filepath.Join(workDir, "xdg")
	_ = os.MkdirAll(xdgDir, 0o700)

	start := time.Now()
	cmd := exec.Command(r.bin, "merge", baseFile, oursFile, theirsFile, "-o", outFile, "-p", filePath)
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+xdgDir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	dur := time.Since(start)

	merged, readErr := os.ReadFile(outFile)
	if err == nil {
		if readErr != nil {
			return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: readErr.Error(), Duration: dur}
		}
		return MergeRunResult{Status: "clean", Merged: merged, ExitCode: 0, Duration: dur}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code == 1 {
			return MergeRunResult{Status: "conflict", Merged: merged, ExitCode: code, Duration: dur}
		}
		return MergeRunResult{Status: "error", ExitCode: code, ErrMsg: strings.TrimSpace(stderr.String()), Duration: dur}
	}
	return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: err.Error(), Duration: dur}
}

// ---------- 6. weave-driver (subprocess) ----------

type weaveRunner struct {
	bin     string
	version string
}

func (r *weaveRunner) Name() string          { return "weave" }
func (r *weaveRunner) ExecutionMode() string { return "subprocess" }
func (r *weaveRunner) Version() string       { return r.version }

func (r *weaveRunner) Merge(filePath string, base, ours, theirs []byte, workDir string) MergeRunResult {
	baseFile, oursFile, theirsFile, err := writeFixtureFiles(workDir, filepath.Base(filePath), base, ours, theirs)
	if err != nil {
		return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: err.Error()}
	}
	outFile := filepath.Join(workDir, "out_"+filepath.Base(filePath))

	start := time.Now()
	cmd := exec.Command(r.bin, baseFile, oursFile, theirsFile, "-o", outFile, "-p", filePath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	dur := time.Since(start)

	var warnings []string
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(line, "weave-warning:") {
			warnings = append(warnings, strings.TrimSpace(line))
		}
	}

	merged, readErr := os.ReadFile(outFile)
	if err == nil {
		if readErr != nil {
			return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: readErr.Error(), Duration: dur}
		}
		return MergeRunResult{Status: "clean", Merged: merged, ExitCode: 0, Warnings: warnings, Duration: dur}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code == 1 {
			return MergeRunResult{Status: "conflict", Merged: merged, ExitCode: code, Warnings: warnings, Duration: dur}
		}
		return MergeRunResult{Status: "error", ExitCode: code, ErrMsg: strings.TrimSpace(stderr.String()), Warnings: warnings, Duration: dur}
	}
	return MergeRunResult{Status: "error", ExitCode: 2, ErrMsg: err.Error(), Duration: dur}
}

func writeFixtureFiles(dir, baseName string, base, ours, theirs []byte) (string, string, string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", "", err
	}
	baseFile := filepath.Join(dir, "base_"+baseName)
	oursFile := filepath.Join(dir, "ours_"+baseName)
	theirsFile := filepath.Join(dir, "theirs_"+baseName)
	if err := os.WriteFile(baseFile, base, 0o600); err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(oursFile, ours, 0o600); err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(theirsFile, theirs, 0o600); err != nil {
		return "", "", "", err
	}
	return baseFile, oursFile, theirsFile, nil
}

func detectVersion(bin string, args ...string) string {
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("unknown (%v)", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return "unknown"
	}
	return strings.TrimSpace(lines[0])
}

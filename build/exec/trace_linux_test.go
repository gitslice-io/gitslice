//go:build linux

package exec

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTempTraceLog(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "strace.log")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseStraceLog_ExternalReadsAndReadWriteOverlap(t *testing.T) {
	ws := t.TempDir()
	workDir := filepath.Join(ws, "app")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("uncontrolled external file read fails closed", func(t *testing.T) {
		log := "100 openat(AT_FDCWD, \"" + filepath.Join(ws, "app", "app.go") + "\", O_RDONLY|O_CLOEXEC) = 3\n" +
			"100 openat(AT_FDCWD, \"/tmp/external-secret-fixture.txt\", O_RDONLY|O_CLOEXEC) = 4\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || !tr.Incomplete || !strings.Contains(tr.Reason, "uncontrolled external") {
			t.Fatalf("expected incomplete trace for external file read, got saw=%v trace=%+v", saw, tr)
		}
	})

	t.Run("uncontrolled external ENOENT probe fails closed", func(t *testing.T) {
		log := "100 newfstatat(AT_FDCWD, \"/tmp/external-absent-override.txt\", 0x1234, 0) = -1 ENOENT (No such file or directory)\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || !tr.Incomplete || !strings.Contains(tr.Reason, "uncontrolled external") {
			t.Fatalf("expected incomplete trace for external ENOENT probe, got saw=%v trace=%+v", saw, tr)
		}
	})

	t.Run("mutable GOPATH file read fails closed while GOMODCACHE allowed", func(t *testing.T) {
		gp := t.TempDir()
		pol := collectExternalTracePolicy("/usr/local/go/bin/go", []string{"GOPATH=" + gp})
		logBad := "100 openat(AT_FDCWD, \"" + filepath.Join(gp, "state.txt") + "\", O_RDONLY|O_CLOEXEC) = 3\n"
		trBad, saw := parseStraceLog(writeTempTraceLog(t, logBad), ws, workDir, pol)
		if !saw || !trBad.Incomplete || !strings.Contains(trBad.Reason, "uncontrolled external") {
			t.Fatalf("expected mutable $GOPATH/state.txt read to fail closed, got saw=%v trace=%+v", saw, trBad)
		}
		logMod := "100 openat(AT_FDCWD, \"" + filepath.Join(gp, "pkg", "mod", "example.com@v1.0.0", "a.go") + "\", O_RDONLY|O_CLOEXEC) = 3\n"
		trMod, saw := parseStraceLog(writeTempTraceLog(t, logMod), ws, workDir, pol)
		if !saw || trMod.Incomplete {
			t.Fatalf("expected versioned $GOPATH/pkg/mod read to stay complete, got saw=%v trace=%+v", saw, trMod)
		}
	})

	t.Run("git metadata read inside workspace is recorded", func(t *testing.T) {
		gitHead := filepath.Join(ws, ".git", "HEAD")
		log := "100 openat(AT_FDCWD, \"" + gitHead + "\", O_RDONLY|O_CLOEXEC) = 3\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || tr.Incomplete || !slices.Contains(tr.ReadPaths, ".git/HEAD") {
			t.Fatalf("expected .git/HEAD to be recorded in ReadPaths, got saw=%v trace=%+v", saw, tr)
		}
	})

	t.Run("chdir and fchdir record target directory dependency", func(t *testing.T) {
		goneDir := filepath.Join(ws, "runtime", "gone")
		log := "100 chdir(\"" + goneDir + "\") = 0\n" +
			"100 fchdir(5<" + filepath.Join(ws, "runtime", "other") + ">) = 0\n" +
			"100 chdir(\"" + filepath.Join(ws, "runtime", "missing") + "\") = -1 ENOENT (No such file or directory)\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || tr.Incomplete {
			t.Fatalf("expected complete trace for in-workspace chdir/fchdir, got saw=%v trace=%+v", saw, tr)
		}
		if !slices.Contains(tr.ReadPaths, "runtime/gone") || !slices.Contains(tr.ReadPaths, "runtime/other") {
			t.Fatalf("expected chdir/fchdir dirs in ReadPaths, got %v", tr.ReadPaths)
		}
		if !slices.Contains(tr.NegativeLookups, "runtime/missing") {
			t.Fatalf("expected ENOENT chdir target in NegativeLookups, got %v", tr.NegativeLookups)
		}
	})

	t.Run("uncontrolled external readdir fails closed", func(t *testing.T) {
		log := "100 getdents64(4</tmp>, 0x1234, 32768) = 128\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || !tr.Incomplete || !strings.Contains(tr.Reason, "uncontrolled external") {
			t.Fatalf("expected incomplete trace for external getdents64 on /tmp, got saw=%v trace=%+v", saw, tr)
		}
	})

	t.Run("self-created external tempdir and toolchain roots are allowed", func(t *testing.T) {
		log := "100 mkdirat(AT_FDCWD, \"/tmp/go-build-12345\", 0700) = 0\n" +
			"100 openat(AT_FDCWD, \"/tmp/go-build-12345/pkg.a\", O_RDONLY|O_CLOEXEC) = 3\n" +
			"100 getdents64(4</tmp/go-build-12345>, 0x1234, 32768) = 64\n" +
			"100 openat(AT_FDCWD, \"/tmp/self-created.tmp\", O_RDWR|O_CREAT|O_EXCL, 0600) = 5\n" +
			"100 openat(AT_FDCWD, \"/tmp/self-created.tmp\", O_RDONLY|O_CLOEXEC) = 6\n" +
			"100 openat(AT_FDCWD, \"/usr/local/go/src/fmt/print.go\", O_RDONLY|O_CLOEXEC) = 7\n" +
			"100 openat(AT_FDCWD, \"" + filepath.Join(ws, "runtime", "data.txt") + "\", O_RDONLY|O_CLOEXEC) = 8\n"
		pol := externalTracePolicy{toolchainRoots: []string{"/usr/local/go"}}
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, pol)
		if !saw || tr.Incomplete {
			t.Fatalf("expected complete trace for self-created external temp & toolchain reads, got saw=%v trace=%+v", saw, tr)
		}
		if !slices.Contains(tr.ReadPaths, "runtime/data.txt") {
			t.Fatalf("expected runtime/data.txt in ReadPaths, got %v", tr.ReadPaths)
		}
	})

	t.Run("read before write on workspace path fails closed", func(t *testing.T) {
		flagPath := filepath.Join(ws, "runtime", "flag.txt")
		log := "100 openat(AT_FDCWD, \"" + flagPath + "\", O_RDONLY|O_CLOEXEC) = 3\n" +
			"100 openat(AT_FDCWD, \"" + flagPath + "\", O_WRONLY|O_CREAT|O_TRUNC|O_CLOEXEC, 0644) = 4\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || !tr.Incomplete || !strings.Contains(tr.Reason, "read/write overlap") {
			t.Fatalf("expected incomplete trace for read-before-write overlap, got saw=%v trace=%+v", saw, tr)
		}
		if !slices.Contains(tr.ReadPaths, "runtime/flag.txt") {
			t.Fatalf("expected overlapped read path to remain visible in ReadPaths for diagnostics: %v", tr.ReadPaths)
		}
	})

	t.Run("negative lookup before create on workspace path fails closed and preserves probe", func(t *testing.T) {
		flagPath := filepath.Join(ws, "runtime", "once.flag")
		log := "100 newfstatat(AT_FDCWD, \"" + flagPath + "\", 0x1234, 0) = -1 ENOENT (No such file or directory)\n" +
			"100 openat(AT_FDCWD, \"" + flagPath + "\", O_WRONLY|O_CREAT|O_TRUNC|O_CLOEXEC, 0644) = 3\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || !tr.Incomplete || !strings.Contains(tr.Reason, "read/write overlap") {
			t.Fatalf("expected incomplete trace for ENOENT-before-create overlap, got saw=%v trace=%+v", saw, tr)
		}
		if !slices.Contains(tr.NegativeLookups, "runtime/once.flag") {
			t.Fatalf("expected negative lookup preserved in NegativeLookups for diagnostics: %v", tr.NegativeLookups)
		}
	})

	t.Run("O_RDWR without O_TRUNC on workspace path fails closed", func(t *testing.T) {
		flagPath := filepath.Join(ws, "runtime", "flag.txt")
		log := "100 openat(AT_FDCWD, \"" + flagPath + "\", O_RDWR|O_CLOEXEC) = 3\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || !tr.Incomplete || !strings.Contains(tr.Reason, "read/write overlap") {
			t.Fatalf("expected incomplete trace for O_RDWR without O_TRUNC, got saw=%v trace=%+v", saw, tr)
		}
	})

	t.Run("pure write-then-read of newly created workspace scratch file stays complete", func(t *testing.T) {
		scratch := filepath.Join(ws, "app", "scratch.tmp")
		realIn := filepath.Join(ws, "runtime", "input.txt")
		log := "100 openat(AT_FDCWD, \"" + scratch + "\", O_WRONLY|O_CREAT|O_TRUNC|O_CLOEXEC, 0644) = 3\n" +
			"100 openat(AT_FDCWD, \"" + scratch + "\", O_RDONLY|O_CLOEXEC) = 4\n" +
			"100 openat(AT_FDCWD, \"" + realIn + "\", O_RDONLY|O_CLOEXEC) = 5\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || tr.Incomplete {
			t.Fatalf("expected write-then-read scratch file to stay complete, got saw=%v trace=%+v", saw, tr)
		}
		if slices.Contains(tr.ReadPaths, "app/scratch.tmp") {
			t.Fatalf("did not expect newly created scratch file in ReadPaths: %v", tr.ReadPaths)
		}
		if !slices.Contains(tr.ReadPaths, "runtime/input.txt") {
			t.Fatalf("expected runtime/input.txt in ReadPaths: %v", tr.ReadPaths)
		}
	})

	t.Run("external execve of helper binary fails closed while self-created test binary allowed", func(t *testing.T) {
		logBad := "100 execve(\"/tmp/custom-helper\", [\"/tmp/custom-helper\"], 0x1234) = 0\n"
		trBad, saw := parseStraceLog(writeTempTraceLog(t, logBad), ws, workDir, externalTracePolicy{})
		if !saw || !trBad.Incomplete || !strings.Contains(trBad.Reason, "uncontrolled external") {
			t.Fatalf("expected external execve to fail closed, got saw=%v trace=%+v", saw, trBad)
		}
		logSelf := "100 mkdirat(AT_FDCWD, \"/tmp/go-build-99\", 0700) = 0\n" +
			"100 execve(\"/tmp/go-build-99/app.test\", [\"/tmp/go-build-99/app.test\"], 0x1234) = 0\n"
		trSelf, saw := parseStraceLog(writeTempTraceLog(t, logSelf), ws, workDir, externalTracePolicy{})
		if !saw || trSelf.Incomplete {
			t.Fatalf("expected self-created go test binary execve to stay complete, got saw=%v trace=%+v", saw, trSelf)
		}
	})

	t.Run("arbitrary PATH ENOENT LookPath probe fails closed while gcc probe allowed", func(t *testing.T) {
		pol := externalTracePolicy{pathDirs: []string{"/opt/custom/bin"}}
		logCustom := "100 newfstatat(AT_FDCWD, \"/opt/custom/bin/my-optional-tool\", 0x1234, 0) = -1 ENOENT (No such file or directory)\n"
		trCustom, saw := parseStraceLog(writeTempTraceLog(t, logCustom), ws, workDir, pol)
		if !saw || !trCustom.Incomplete || !strings.Contains(trCustom.Reason, "uncontrolled external") {
			t.Fatalf("expected arbitrary PATH tool ENOENT probe to fail closed, got saw=%v trace=%+v", saw, trCustom)
		}
		logGCC := "100 newfstatat(AT_FDCWD, \"/opt/custom/bin/gcc\", 0x1234, 0) = -1 ENOENT (No such file or directory)\n"
		trGCC, saw := parseStraceLog(writeTempTraceLog(t, logGCC), ws, workDir, pol)
		if !saw || trGCC.Incomplete {
			t.Fatalf("expected known toolchain helper gcc PATH probe to stay complete, got saw=%v trace=%+v", saw, trGCC)
		}
	})

	t.Run("workspace O_CREAT|O_EXCL, workspace mkdir, and external O_APPEND fail closed", func(t *testing.T) {
		lockPath := filepath.Join(ws, "runtime", "state.lock")
		logExcl := "100 openat(AT_FDCWD, \"" + lockPath + "\", O_WRONLY|O_CREAT|O_EXCL|O_CLOEXEC, 0600) = 3\n"
		trExcl, saw := parseStraceLog(writeTempTraceLog(t, logExcl), ws, workDir, externalTracePolicy{})
		if !saw || !trExcl.Incomplete || !strings.Contains(trExcl.Reason, "read/write overlap") {
			t.Fatalf("expected workspace O_CREAT|O_EXCL to fail closed, got saw=%v trace=%+v", saw, trExcl)
		}

		dirPath := filepath.Join(ws, "runtime", "state")
		logMkdir := "100 mkdirat(AT_FDCWD, \"" + dirPath + "\", 0700) = 0\n"
		trMkdir, saw := parseStraceLog(writeTempTraceLog(t, logMkdir), ws, workDir, externalTracePolicy{})
		if !saw || !trMkdir.Incomplete || !strings.Contains(trMkdir.Reason, "read/write overlap") {
			t.Fatalf("expected workspace mkdirat to fail closed, got saw=%v trace=%+v", saw, trMkdir)
		}

		logExtAppend := "100 openat(AT_FDCWD, \"/tmp/existing-ext.txt\", O_WRONLY|O_CREAT|O_APPEND|O_CLOEXEC, 0644) = 3\n" +
			"100 openat(AT_FDCWD, \"/tmp/existing-ext.txt\", O_RDONLY|O_CLOEXEC) = 4\n"
		trExt, saw := parseStraceLog(writeTempTraceLog(t, logExtAppend), ws, workDir, externalTracePolicy{})
		if !saw || !trExt.Incomplete || !strings.Contains(trExt.Reason, "uncontrolled external") {
			t.Fatalf("expected external O_CREAT|O_WRONLY|O_APPEND then read to fail closed, got saw=%v trace=%+v", saw, trExt)
		}
	})

	t.Run("non-ENOENT ENOTDIR lookup error fails closed", func(t *testing.T) {
		p := filepath.Join(ws, "runtime", "state", "file")
		log := "100 newfstatat(AT_FDCWD, \"" + p + "\", 0x1234, 0) = -1 ENOTDIR (Not a directory)\n"
		tr, saw := parseStraceLog(writeTempTraceLog(t, log), ws, workDir, externalTracePolicy{})
		if !saw || !tr.Incomplete || !strings.Contains(tr.Reason, "ENOTDIR") {
			t.Fatalf("expected ENOTDIR lookup error to fail closed, got saw=%v trace=%+v", saw, tr)
		}
	})
}

func TestRunTracedCommand_UnsupportedHostFallbacks(t *testing.T) {
	ws := t.TempDir()
	exec := &LocalExecutor{}

	t.Run("missing strace binary executes uncached with incomplete trace", func(t *testing.T) {
		prev := lookPathStrace
		lookPathStrace = func() string { return "" }
		t.Cleanup(func() { lookPathStrace = prev })

		res := exec.Run(context.Background(), CommandRequest{
			WorkDir:       ws,
			WorkspaceRoot: ws,
			Argv:          []string{"/bin/sh", "-c", "echo fallback-ok"},
			TraceDeps:     true,
		})
		if res.ExitCode != 0 || !strings.Contains(res.Output, "fallback-ok") {
			t.Fatalf("expected underlying command to succeed on fallback, got exit=%d out=%q", res.ExitCode, res.Output)
		}
		if res.Trace == nil || !res.Trace.Incomplete {
			t.Fatalf("expected Incomplete=true when strace is unavailable, got %+v", res.Trace)
		}
	})

	t.Run("ptrace denied stub falls back to plain execution with incomplete trace", func(t *testing.T) {
		fakeStrace := filepath.Join(t.TempDir(), "fake-strace")
		script := "#!/bin/sh\necho 'strace: PTRACE_TRACEME: Operation not permitted' >&2\nexit 1\n"
		if err := os.WriteFile(fakeStrace, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		prev := lookPathStrace
		lookPathStrace = func() string { return fakeStrace }
		t.Cleanup(func() { lookPathStrace = prev })

		res := exec.Run(context.Background(), CommandRequest{
			WorkDir:       ws,
			WorkspaceRoot: ws,
			Argv:          []string{"/bin/sh", "-c", "echo ptrace-fallback-ok"},
			TraceDeps:     true,
		})
		if res.ExitCode != 0 || !strings.Contains(res.Output, "ptrace-fallback-ok") {
			t.Fatalf("expected underlying command to succeed after ptrace failure fallback, got exit=%d out=%q", res.ExitCode, res.Output)
		}
		if res.Trace == nil || !res.Trace.Incomplete || !strings.Contains(res.Trace.Reason, "ptrace") {
			t.Fatalf("expected Incomplete=true with ptrace reason, got %+v", res.Trace)
		}
	})
}

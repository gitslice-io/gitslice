package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestCLISignupShellDefaultsToPersonalHome(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	outsideWorkspace := t.TempDir()
	homeWorkspace := t.TempDir()

	runCLISignupThroughWeb(t, home, outsideWorkspace, ts, "other_user")
	runCLI(t, home, outsideWorkspace, "fs", "mkdir", "/other-user/docs")
	runCLISignupThroughWeb(t, home, outsideWorkspace, ts, "shell_user")
	initOutput := runCLI(t, home, homeWorkspace, "init", "home")
	if !strings.Contains(initOutput, "initialized workspace for shell-user/home") {
		t.Fatalf("unexpected home workspace init output:\n%s", initOutput)
	}
	paths := strings.TrimSpace(runCLI(t, home, outsideWorkspace, "slice", "paths", "home"))
	if paths != "//shell-user" {
		t.Fatalf("bare slice paths = %q, want //shell-user", paths)
	}
	stdout, stderr := runCLIStreamsWithInput(t, home, outsideWorkspace, strings.Join([]string{
		"pwd",
		"ls",
		"cd other-user",
		"cd shell-user",
		"pwd",
		"quit",
	}, "\n")+"\n", "shell")
	if !strings.Contains(stderr, "path is outside the attached slice: //other-user") {
		t.Fatalf("expected other-user to be hidden from shell-user home shell, got stderr:\n%s", stderr)
	}
	for _, want := range []string{
		"server shell: shell-user/home @",
		"shell-user/",
		"/shell-user",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("signup shell output missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "other-user/") {
		t.Fatalf("shell-user home shell leaked other-user folder:\n%s", stdout)
	}
	explicit, explicitStderr := runCLIStreamsWithInput(t, home, outsideWorkspace, "pwd\nquit\n", "shell", "--slice", "home")
	if explicitStderr != "" {
		t.Fatalf("expected empty explicit bare-slice shell stderr, got:\n%s", explicitStderr)
	}
	if !strings.Contains(explicit, "server shell: shell-user/home @") || !strings.Contains(explicit, "/") {
		t.Fatalf("explicit bare-slice shell output missing home scope:\n%s", explicit)
	}
}

func TestCLIFileAndShellMutationsStayInHome(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	dir := t.TempDir()

	runCLISignupThroughWeb(t, home, dir, ts, "file_user")
	runCLI(t, home, dir, "fs", "mkdir", "/file-user/docs")
	runCLI(t, home, dir, "fs", "write", "/file-user/docs/readme.md", "--text", "hello from file command\n")
	runCLI(t, home, dir, "fs", "mv", "/file-user/docs/readme.md", "/file-user/docs/today.md")
	runCLI(t, home, dir, "fs", "mkdir", "/file-user/empty")
	runCLI(t, home, dir, "fs", "mv", "/file-user/empty", "/file-user/archive")

	fsList, fsListStderr := runCLIStreams(t, home, dir, "fs", "ls", "/file-user")
	if fsListStderr != "" {
		t.Fatalf("explicit fs ls should not print a default-path diagnostic, got:\n%s", fsListStderr)
	}
	for _, want := range []string{"archive/", "docs/"} {
		if !strings.Contains(fsList, want) {
			t.Fatalf("fs ls output missing %q:\n%s", want, fsList)
		}
	}
	defaultFSList, defaultFSListStderr := runCLIStreams(t, home, dir, "fs", "ls")
	if !strings.Contains(defaultFSListStderr, "remote: listing file-user/home at //file-user") {
		t.Fatalf("default fs ls stderr should name the remote home root, got:\n%s", defaultFSListStderr)
	}
	for _, want := range []string{"archive/", "docs/"} {
		if !strings.Contains(defaultFSList, want) {
			t.Fatalf("default fs ls output missing %q:\n%s", want, defaultFSList)
		}
	}
	defaultFSListJSON, defaultFSListJSONStderr := runCLIStreams(t, home, dir, "--json", "fs", "ls")
	if defaultFSListJSONStderr != "" {
		t.Fatalf("json fs ls should keep stderr empty, got:\n%s", defaultFSListJSONStderr)
	}
	if !strings.Contains(defaultFSListJSON, `"path": "/file-user"`) {
		t.Fatalf("json fs ls should report the resolved remote path, got:\n%s", defaultFSListJSON)
	}
	fsCat := runCLI(t, home, dir, "fs", "cat", "/file-user/docs/today.md")
	if fsCat != "hello from file command\n" {
		t.Fatalf("unexpected fs cat output:\n%s", fsCat)
	}
	followHistory := runCLI(t, home, dir, "log", "--", "/file-user/docs/today.md")
	if !strings.Contains(followHistory, "file write /file-user/docs/readme.md") || !strings.Contains(followHistory, "file mv") {
		t.Fatalf("follow-moves commit history missing write or move:\n%s", followHistory)
	}
	literalHistory := runCLI(t, home, dir, "log", "--no-follow-moves", "--", "/file-user/docs/today.md")
	if strings.Contains(literalHistory, "file write /file-user/docs/readme.md") || !strings.Contains(literalHistory, "file mv") {
		t.Fatalf("literal commit history should include move but not pre-move write:\n%s", literalHistory)
	}

	stdout, stderr := runCLIStreamsWithInput(t, home, dir, strings.Join([]string{
		"ls /file-user",
		"ls /file-user/docs",
		"cat /file-user/docs/today.md",
		"cd /file-user/docs",
		"pwd",
		"cat today.md",
		"cd /file-user",
		"mkdir /file-user/shell",
		"cd shell",
		"write note.txt hello from shell",
		"mv note.txt final.txt",
		"cat final.txt",
		"rm final.txt",
		"ls /file-user",
		"quit",
	}, "\n")+"\n", "shell")
	if stderr != "" {
		t.Fatalf("expected empty shell stderr, got:\n%s", stderr)
	}
	// Removing the last file under a directory removes the directory.
	if _, afterRemove, ok := strings.Cut(stdout, "ok removed through changeset"); !ok || strings.Contains(afterRemove, "shell/") || !strings.Contains(afterRemove, "docs/") {
		t.Fatalf("the emptied shell/ directory should be gone from the listing that follows the rm:\n%s", stdout)
	}
	for _, want := range []string{
		"archive/",
		"docs/",
		"today.md",
		"hello from file command\n",
		"gs /file-user/docs> /file-user/docs",
		"ok created through changeset",
		"ok wrote through changeset",
		"ok moved through changeset",
		"ok removed through changeset",
		"hello from shell",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("mutation shell output missing %q:\n%s", want, stdout)
		}
	}

	_, stderr = runCLIFails(t, home, dir, "fs", "write", "relative.txt", "--text", "no")
	if !strings.Contains(stderr, "paths must be absolute") {
		t.Fatalf("expected absolute-path error, got:\n%s", stderr)
	}
	_, stderr = runCLIFails(t, home, dir, "fs", "write", "/alice/hack.txt", "--text", "no")
	if !strings.Contains(stderr, "outside the home slice") {
		t.Fatalf("expected outside-home error, got:\n%s", stderr)
	}
}

func TestCLIUploadLargeDirectory(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	dir := t.TempDir()

	runCLISignupThroughWeb(t, home, dir, ts, "upload_user")
	sourceRoot := filepath.Join(t.TempDir(), "source")
	targetFiles := uploadTestFileCount(t)
	filesPerDir := 8
	dirCount := (targetFiles + filesPerDir - 1) / filesPerDir
	totalFiles := 0
	for d := 0; d < dirCount; d++ {
		subdir := filepath.Join(sourceRoot, fmt.Sprintf("dir-%02d", d), fmt.Sprintf("sub-%02d", d%4))
		if err := os.MkdirAll(subdir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < filesPerDir && totalFiles < targetFiles; f++ {
			name := fmt.Sprintf("file-%02d.txt", f)
			content := fmt.Sprintf("dir=%02d sub=%02d file=%02d\n", d, d%4, f)
			if err := os.WriteFile(filepath.Join(subdir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			totalFiles++
		}
	}
	for i := 0; i < 10; i++ {
		if err := os.MkdirAll(filepath.Join(sourceRoot, "empty", fmt.Sprintf("leaf-%02d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	_, stderr := runCLIFails(t, home, dir, "fs", "upload", sourceRoot, "/upload-user/not-recursive")
	if !strings.Contains(stderr, "Pass --recursive") {
		t.Fatalf("directory upload without --recursive stderr missing hint:\n%s", stderr)
	}

	output := runCLI(t, home, dir, "fs", "upload", sourceRoot, "/upload-user/bulk", "--recursive", "--concurrency", "8")
	wantChangedPaths := totalFiles + 10
	wantSummary := fmt.Sprintf("uploaded %d paths in upload-user/home", wantChangedPaths)
	if !strings.Contains(output, wantSummary) {
		t.Fatalf("unexpected upload output:\n%s", output)
	}
	lastDir := (targetFiles - 1) / filesPerDir
	lastFile := (targetFiles - 1) % filesPerDir
	lastSubdir := lastDir % 4
	lastRemotePath := fmt.Sprintf("/upload-user/bulk/dir-%02d/sub-%02d/file-%02d.txt", lastDir, lastSubdir, lastFile)
	wantContent := fmt.Sprintf("dir=%02d sub=%02d file=%02d\n", lastDir, lastSubdir, lastFile)
	if got := runCLI(t, home, dir, "fs", "cat", lastRemotePath); got != wantContent {
		t.Fatalf("uploaded file content = %q", got)
	}

	token := readToken(t, home)
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	repo := corev1.NewRepositoryServiceClient(conn)
	ref, err := repo.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	files, dirs := countRemoteTree(t, ctx, repo, ref.CommitId, "/upload-user/bulk")
	if files != totalFiles {
		t.Fatalf("uploaded file count = %d, want %d", files, totalFiles)
	}
	wantMinDirs := dirCount*2 + 11
	if dirs < wantMinDirs {
		t.Fatalf("uploaded directory count = %d, want at least %d", dirs, wantMinDirs)
	}
	resolved, err := repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: ref.CommitId, Path: "/upload-user/bulk/empty/leaf-09"})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Entry == nil || resolved.Entry.Kind != corev1.EntryKind_ENTRY_KIND_DIRECTORY {
		t.Fatalf("empty directory was not preserved: %#v", resolved.Entry)
	}

	singleFile := filepath.Join(t.TempDir(), "single.txt")
	if err := os.WriteFile(singleFile, []byte("single upload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, home, dir, "fs", "upload", singleFile, "/upload-user/single.txt")
	if got := runCLI(t, home, dir, "fs", "cat", "/upload-user/single.txt"); got != "single upload\n" {
		t.Fatalf("single uploaded file content = %q", got)
	}

	refBeforeRepeat, err := repo.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	repeatDir := runCLI(t, home, dir, "fs", "upload", sourceRoot, "/upload-user/bulk", "--recursive", "--concurrency", "8")
	if !strings.Contains(repeatDir, "already up to date in upload-user/home") {
		t.Fatalf("repeat directory upload output = %q, want already up to date", repeatDir)
	}
	repeatSingle := runCLI(t, home, dir, "fs", "upload", singleFile, "/upload-user/single.txt")
	if !strings.Contains(repeatSingle, "already up to date in upload-user/home") {
		t.Fatalf("repeat single upload output = %q, want already up to date", repeatSingle)
	}
	refAfterRepeat, err := repo.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if refAfterRepeat.CommitId != refBeforeRepeat.CommitId {
		t.Fatalf("repeat uploads advanced ref from %s to %s", refBeforeRepeat.CommitId, refAfterRepeat.CommitId)
	}

	changedLocal := filepath.Join(sourceRoot, fmt.Sprintf("dir-%02d", lastDir), fmt.Sprintf("sub-%02d", lastSubdir), fmt.Sprintf("file-%02d.txt", lastFile))
	if err := os.WriteFile(changedLocal, []byte("updated once\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	partialOutput := runCLI(t, home, dir, "fs", "upload", sourceRoot, "/upload-user/bulk", "--recursive", "--concurrency", "8")
	if !strings.Contains(partialOutput, "uploaded /"+lastRemotePath+" in upload-user/home") {
		t.Fatalf("partial directory upload should upload only /%s, got:\n%s", lastRemotePath, partialOutput)
	}

	_, stderr = runCLIFails(t, home, dir, "fs", "upload", singleFile, "/alice/hack.txt")
	if !strings.Contains(stderr, "outside the home slice") {
		t.Fatalf("expected outside-home upload error, got:\n%s", stderr)
	}
}

func TestCLIFSUploadSyncDiffAndRecursiveList(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	dir := t.TempDir()

	runCLISignupThroughWeb(t, home, dir, ts, "sync_user")
	src := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "app.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".DS_Store"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "local.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Dry-run previews additions without creating any remote state.
	dryOut := runCLI(t, home, dir, "fs", "upload", src, "/sync-user/proj", "-r",
		"--exclude", ".DS_Store", "--exclude", "sub/local.sh", "--dry-run")
	if !strings.Contains(dryOut, "dry-run for sync-user/home: 2 to add, 0 to modify, 0 to delete, 0 unchanged") {
		t.Fatalf("unexpected dry-run output:\n%s", dryOut)
	}
	if _, stderr := runCLIFails(t, home, dir, "fs", "ls", "/sync-user/proj"); !strings.Contains(strings.ToLower(stderr), "not found") {
		t.Fatalf("dry-run should not have created remote path, got stderr:\n%s", stderr)
	}

	// Real upload with --exclude and custom -m message.
	upOut := runCLI(t, home, dir, "fs", "upload", src, "/sync-user/proj", "-r",
		"--exclude", ".DS_Store", "--exclude", "sub/local.sh", "-m", "initial proj upload")
	if !strings.Contains(upOut, "uploaded //sync-user/proj/README.md, //sync-user/proj/sub/app.js") {
		t.Fatalf("unexpected upload output:\n%s", upOut)
	}
	// Slice history is indexed asynchronously after fs upload publishes, so wait
	// briefly for the newly landed commit to appear at the head of gs log.
	var logOut string
	waitUntil(t, "custom upload title in gs log", 10*time.Second, func() bool {
		out, err := runCLIResult(home, dir, "log", "-n", "1")
		if err != nil {
			return false
		}
		logOut = out
		return strings.Contains(out, "initial proj upload")
	})
	if !strings.Contains(logOut, "initial proj upload") {
		t.Fatalf("expected custom upload title in gs log, got:\n%s", logOut)
	}

	// Recursive long listing shows nested files with mode, size, and short hash.
	lsOut := runCLI(t, home, dir, "fs", "ls", "-R", "-l", "/sync-user/proj")
	for _, want := range []string{"README.md", "sub/app.js", "0644"} {
		if !strings.Contains(lsOut, want) {
			t.Fatalf("fs ls -R -l missing %q:\n%s", want, lsOut)
		}
	}
	if strings.Contains(lsOut, ".DS_Store") || strings.Contains(lsOut, "local.sh") {
		t.Fatalf("excluded files should not appear remotely:\n%s", lsOut)
	}

	// Re-uploading unchanged tree skips all files and creates no changeset.
	noopOut := runCLI(t, home, dir, "fs", "upload", src, "/sync-user/proj", "-r",
		"--exclude", ".DS_Store", "--exclude", "sub/local.sh")
	if !strings.Contains(noopOut, "already up to date in sync-user/home (no changes to upload; 2 unchanged)") {
		t.Fatalf("expected up-to-date message on unchanged upload, got:\n%s", noopOut)
	}

	// fs diff reports in sync when nothing changed.
	inSyncOut := runCLI(t, home, dir, "fs", "diff", src, "/sync-user/proj",
		"--exclude", ".DS_Store", "--exclude", "sub/local.sh")
	if !strings.Contains(inSyncOut, "in sync (2 unchanged)") {
		t.Fatalf("expected in sync diff output, got:\n%s", inSyncOut)
	}

	// Mutate local tree: modify README.md, add new.txt, remove sub/app.js.
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "new.txt"), []byte("brand new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, "sub", "app.js")); err != nil {
		t.Fatal(err)
	}

	diffOut := runCLI(t, home, dir, "fs", "diff", src, "/sync-user/proj",
		"--exclude", ".DS_Store", "--exclude", "sub/local.sh")
	for _, want := range []string{
		"A  //sync-user/proj/new.txt",
		"M  //sync-user/proj/README.md",
		"D  //sync-user/proj/sub/app.js",
		"1 added, 1 modified, 1 deleted, 0 unchanged",
	} {
		if !strings.Contains(diffOut, want) {
			t.Fatalf("fs diff missing %q:\n%s", want, diffOut)
		}
	}

	// Upload with --delete mirrors the local changes cleanly.
	syncOut := runCLI(t, home, dir, "fs", "upload", src, "/sync-user/proj", "-r",
		"--exclude", ".DS_Store", "--exclude", "sub/local.sh", "--delete", "-m", "sync proj")
	if !strings.Contains(syncOut, "uploaded //sync-user/proj/README.md, //sync-user/proj/new.txt, //sync-user/proj/sub/app.js") {
		t.Fatalf("unexpected sync upload output:\n%s", syncOut)
	}
	if got := runCLI(t, home, dir, "fs", "cat", "/sync-user/proj/README.md"); got != "v2\n" {
		t.Fatalf("updated README.md = %q", got)
	}
	if _, stderr := runCLIFails(t, home, dir, "fs", "cat", "/sync-user/proj/sub/app.js"); !strings.Contains(strings.ToLower(stderr), "not found") {
		t.Fatalf("expected deleted file to be gone remotely, got stderr:\n%s", stderr)
	}
}

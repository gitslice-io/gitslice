package importcmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func initTestGitRepo(t *testing.T, commits int) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.name", "Test User")
	runGit("config", "user.email", "test@example.invalid")

	shas := make([]string, 0, commits)
	for i := 1; i <= commits; i++ {
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(strings.Repeat("line\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "-A")
		runGit("commit", "-q", "-m", "commit "+string(rune('0'+i)))
		shas = append(shas, runGit("rev-parse", "HEAD"))
	}
	return dir, shas
}

func appendTestGitCommit(t *testing.T, dir, filename, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", msg}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestNormalizeGitSourceURL(t *testing.T) {
	cases := [][2]string{
		{"https://GitHub.com/Org/Repo.git", "https://github.com/Org/Repo"},
		{"https://github.com/Org/Repo/", "https://github.com/Org/Repo"},
		{"HTTPS://GITHUB.COM/Org/Repo.git/", "https://github.com/Org/Repo"},
		{"git@GitHub.com:Org/Repo.git", "git@github.com:Org/Repo"},
		{"git@github.com:Org/Repo/", "git@github.com:Org/Repo"},
		{"/tmp/local/repo/", "/tmp/local/repo"},
	}
	for _, tc := range cases {
		if got := normalizeGitSourceURL(tc[0]); got != tc[1] {
			t.Errorf("normalizeGitSourceURL(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
	cacheDir := "/tmp/cache"
	p1 := importCacheRepoPath(cacheDir, "https://github.com/okou-ai/okou")
	p2 := importCacheRepoPath(cacheDir, "https://GitHub.com/okou-ai/okou.git/")
	if p1 != p2 {
		t.Fatalf("expected identical cache paths for equivalent URLs, got %q vs %q", p1, p2)
	}
	if !strings.HasSuffix(p1, ".git") {
		t.Fatalf("expected .git suffix on cache path, got %q", p1)
	}
}

func TestResolveGitRemoteHeadLocalAndFileURL(t *testing.T) {
	repo, shas := initTestGitRepo(t, 2)
	ctx := context.Background()

	sha, branch, err := resolveGitRemoteHead(ctx, repo)
	if err != nil {
		t.Fatalf("resolveGitRemoteHead(local): %v", err)
	}
	if sha != shas[1] || branch != "main" {
		t.Fatalf("local head = (%q, %q), want (%q, main)", sha, branch, shas[1])
	}

	fileURL := "file://" + repo
	sha2, branch2, err := resolveGitRemoteHead(ctx, fileURL)
	if err != nil {
		t.Fatalf("resolveGitRemoteHead(fileURL): %v", err)
	}
	if sha2 != shas[1] || branch2 != "main" {
		t.Fatalf("remote head = (%q, %q), want (%q, main)", sha2, branch2, shas[1])
	}
}

func TestBareRepoCacheCloneIncrementalFetchAndUpgrade(t *testing.T) {
	origin, shas := initTestGitRepo(t, 3)
	fileURL := "file://" + origin
	cacheDir := t.TempDir()
	ctx := context.Background()
	var logs []string
	logf := func(format string, args ...any) {
		logs = append(logs, format)
	}

	// 1. Local directory is read in place, not cached.
	localDir, importSrc, _, cleanupLocal, err := prepareLocalImportRepoCached(ctx, nil, origin, localGitRepoOptions{
		CacheDir: cacheDir,
		Mode:     "deep",
	}, logf)
	if err != nil {
		t.Fatalf("local dir prepare: %v", err)
	}
	cleanupLocal()
	if localDir != origin || importSrc != origin {
		t.Fatalf("local dir = (%q, %q), want (%q, %q)", localDir, importSrc, origin, origin)
	}
	entries, _ := os.ReadDir(cacheDir)
	if len(entries) != 0 {
		t.Fatalf("expected empty cache dir for local repo, got %d entries", len(entries))
	}

	// 2. Cold clone of remote URL populates cache.
	repoDir, _, branch, cleanup1, err := prepareLocalImportRepoCached(ctx, nil, fileURL, localGitRepoOptions{
		CacheDir: cacheDir,
		Mode:     "shallow",
	}, logf)
	if err != nil {
		t.Fatalf("cold shallow clone: %v", err)
	}
	cleanup1()
	expectedCachePath := importCacheRepoPath(cacheDir, fileURL)
	if repoDir != expectedCachePath {
		t.Fatalf("repoDir = %q, want %q", repoDir, expectedCachePath)
	}
	if branch != "main" {
		t.Fatalf("branch = %q, want main", branch)
	}
	if !isValidBareGitRepo(ctx, repoDir) {
		t.Fatalf("expected valid bare repo at %s", repoDir)
	}

	// 3. Push a 4th commit to origin and fetch into cache upgrading shallow -> deep.
	sha4 := appendTestGitCommit(t, origin, "extra.txt", "four\n", "commit 4")
	logs = nil
	repoDir2, _, branch2, cleanup2, err := prepareLocalImportRepoCached(ctx, nil, fileURL, localGitRepoOptions{
		CacheDir: cacheDir,
		Mode:     "deep",
	}, logf)
	if err != nil {
		t.Fatalf("warm cache fetch + unshallow: %v", err)
	}
	cleanup2()
	if repoDir2 != expectedCachePath || branch2 != "main" {
		t.Fatalf("warm fetch = (%q, %q), want (%q, main)", repoDir2, branch2, expectedCachePath)
	}
	commits, err := localGitSelectedCommits(ctx, repoDir2, "deep", 0)
	if err != nil {
		t.Fatalf("list commits from cache: %v", err)
	}
	if len(commits) != 4 || commits[0] != shas[0] || commits[3] != sha4 {
		t.Fatalf("commits = %v, want 4 commits from %s to %s", commits, shas[0], sha4)
	}
	// Verify blob reading via git cat-file --batch works on the fetched cached repo.
	snap, blobIDs, err := localGitSnapshotMetadata(ctx, repoDir2, sha4, "/acme/repo")
	if err != nil || len(blobIDs) == 0 || snap["/acme/repo/extra.txt"].GitBlobID == "" {
		t.Fatalf("snapshot metadata failed: snap=%+v blobIDs=%v err=%v", snap, blobIDs, err)
	}
	readCount := 0
	if err := streamLocalGitBlobs(ctx, repoDir2, blobIDs, nil, func(id string, data []byte) error {
		readCount++
		return nil
	}); err != nil || readCount != len(blobIDs) {
		t.Fatalf("streamLocalGitBlobs: read=%d want=%d err=%v", readCount, len(blobIDs), err)
	}

	// 4. --no-cache clones to temp dir and cleans up cleanly.
	tmpDir, _, _, cleanupNoCache, err := prepareLocalImportRepoCached(ctx, nil, fileURL, localGitRepoOptions{
		CacheDir: cacheDir,
		NoCache:  true,
		Mode:     "deep",
	}, logf)
	if err != nil {
		t.Fatalf("no-cache clone: %v", err)
	}
	if tmpDir == expectedCachePath {
		t.Fatalf("expected separate temp dir when --no-cache is set")
	}
	cleanupNoCache()
	if _, statErr := os.Stat(tmpDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp repo %s to be deleted after cleanup, statErr=%v", tmpDir, statErr)
	}
}

func TestCountLocalGitPendingCommits(t *testing.T) {
	repo, shas := initTestGitRepo(t, 4)
	ctx := context.Background()

	n, already, total, err := countLocalGitPendingCommits(ctx, repo, "deep", shas[1], 0)
	if err != nil {
		t.Fatalf("countLocalGitPendingCommits: %v", err)
	}
	if n != 2 || already != 2 || total != 4 {
		t.Fatalf("got (%d, %d, %d), want (2, 2, 4)", n, already, total)
	}

	n, already, total, err = countLocalGitPendingCommits(ctx, repo, "deep", shas[3], 0)
	if err != nil {
		t.Fatalf("countLocalGitPendingCommits up to date: %v", err)
	}
	if n != 0 || already != 4 || total != 4 {
		t.Fatalf("got (%d, %d, %d), want (0, 4, 4)", n, already, total)
	}

	n, already, total, err = countLocalGitPendingCommits(ctx, repo, "shallow", shas[0], 0)
	if err != nil {
		t.Fatalf("countLocalGitPendingCommits shallow: %v", err)
	}
	if n != 1 || already != 0 || total != 1 {
		t.Fatalf("shallow got (%d, %d, %d), want (1, 0, 1)", n, already, total)
	}
}

func TestPrintImportResultAndDryRunSummaries(t *testing.T) {
	var buf bytes.Buffer
	printImportResultSummary(&buf, ImportResultOutput{
		Source:          "https://github.com/okou-ai/okou",
		MountPath:       "/okou-ai/okou",
		Mode:            "deep",
		FinalCommitID:   "sha256:abcdef123456",
		NewlyImported:   4080,
		Skipped:         29289,
		TotalCommits:    33369,
		LastGitCommitID: "1234567890abcdef1234",
		FollowMirror: &FollowMirrorSummary{
			Slice:            "okou-ai/okou",
			URL:              "https://github.com/okou-ai/okou",
			Branch:           "main",
			Mode:             "follow",
			LastPushedCommit: "1234567890abcdef1234",
		},
	})
	out := buf.String()
	for _, want := range []string{
		"imported 4080 new commit(s) from https://github.com/okou-ai/okou (29289 already imported, 33369 total)",
		"mount: //okou-ai/okou",
		"follow mirror: okou-ai/okou -> https://github.com/okou-ai/okou (branch main, seeded at 1234567890ab)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}

	buf.Reset()
	printImportResultSummary(&buf, ImportResultOutput{
		Source:          "https://github.com/okou-ai/okou",
		MountPath:       "/okou-ai/okou",
		Mode:            "deep",
		FinalCommitID:   "sha256:abcdef123456",
		NewlyImported:   0,
		Skipped:         33369,
		TotalCommits:    33369,
		UpToDate:        true,
		LastGitCommitID: "1234567890abcdef1234",
	})
	if !strings.Contains(buf.String(), "already up to date at 1234567890ab (33369 commit(s))") {
		t.Errorf("up-to-date summary = %q", buf.String())
	}

	buf.Reset()
	printDryRunSummary(&buf, ImportDryRunOutput{
		DryRun:          true,
		Source:          "https://github.com/okou-ai/okou",
		MountPath:       "/okou-ai/okou",
		Mode:            "deep",
		LastGitCommitID: "aaaa1111bbbb2222",
		RemoteHead:      "cccc3333dddd4444",
		NewCommits:      12,
		AlreadyImported: 100,
		TotalCommits:    112,
		FollowSlice:     "okou-ai/okou",
	})
	dryOut := buf.String()
	for _, want := range []string{
		"would import 12 new commit(s) (aaaa1111bbbb..cccc3333dddd), 100 already imported",
		"follow: would configure follow mirror on okou-ai/okou",
	} {
		if !strings.Contains(dryOut, want) {
			t.Errorf("dry-run summary missing %q:\n%s", want, dryOut)
		}
	}

	// Verify resolveFollowTargetSlice never falls back to home slice.
	_, err := resolveFollowTargetSlice(context.Background(), nil, "/acme/sub/deep/repo", nil, &corev1.SliceRef{Account: "acme", Slice: "home"})
	if err == nil || !strings.Contains(err.Error(), "cannot attach follow mirror to acme/home") {
		t.Fatalf("expected home slice refusal, got %v", err)
	}
	gotSlice, err := resolveFollowTargetSlice(context.Background(), nil, "/okou-ai/okou", nil, &corev1.SliceRef{Account: "okou-ai", Slice: "home"})
	if err != nil || gotSlice.GetAccount() != "okou-ai" || gotSlice.GetSlice() != "okou" {
		t.Fatalf("expected okou-ai/okou, got %v, %v", gotSlice, err)
	}
}

package importcmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
)

type localGitRepoOptions struct {
	CacheDir   string
	NoCache    bool
	Mode       string
	MaxCommits int
}

// normalizeGitSourceURL canonicalizes a Git repository source for cache keys
// and URL comparison: scheme and host are lowercased, trailing slashes and a
// trailing ".git" suffix are stripped. Local filesystem paths are cleaned.
func normalizeGitSourceURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err == nil && u.Scheme != "" {
			u.Scheme = strings.ToLower(u.Scheme)
			u.Host = strings.ToLower(u.Host)
			p := strings.TrimRight(u.Path, "/")
			p = strings.TrimSuffix(p, ".git")
			p = strings.TrimRight(p, "/")
			u.Path = p
			u.RawPath = ""
			return u.String()
		}
	}
	// Handle SCP-style git URLs like git@GitHub.com:Org/Repo.git
	if at := strings.IndexByte(trimmed, '@'); at > 0 && !strings.HasPrefix(trimmed, "/") {
		if colon := strings.IndexByte(trimmed[at+1:], ':'); colon > 0 {
			hostEnd := at + 1 + colon
			userHost := trimmed[:at+1] + strings.ToLower(trimmed[at+1:hostEnd])
			repoPath := strings.TrimRight(trimmed[hostEnd+1:], "/")
			repoPath = strings.TrimSuffix(repoPath, ".git")
			repoPath = strings.TrimRight(repoPath, "/")
			return userHost + ":" + repoPath
		}
	}
	cleaned := strings.TrimRight(trimmed, "/")
	cleaned = strings.TrimSuffix(cleaned, ".git")
	cleaned = strings.TrimRight(cleaned, "/")
	if cleaned == "" {
		return trimmed
	}
	return cleaned
}

func defaultImportCacheDir(app clibase.App) string {
	home := ""
	if app != nil {
		home = strings.TrimSpace(app.HomeDir())
	}
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return filepath.Join(os.TempDir(), "gitslice-import-cache")
	}
	return filepath.Join(home, ".cache", "gitslice", "imports")
}

func resolveImportCacheDir(app clibase.App, override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	return defaultImportCacheDir(app)
}

func importCacheRepoPath(cacheDir, source string) string {
	norm := normalizeGitSourceURL(source)
	sum := sha256.Sum256([]byte(norm))
	return filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".git")
}

func isLocalGitDir(source string) (string, bool) {
	info, err := os.Stat(source)
	if err != nil || !info.IsDir() {
		return "", false
	}
	abs, err := filepath.Abs(source)
	if err != nil {
		return source, true
	}
	return abs, true
}

// resolveGitRemoteHead inspects the source repository's HEAD commit SHA and
// default branch name without cloning. For local directories it uses git
// rev-parse; for remote URLs it runs `git ls-remote --symref <source> HEAD`.
func resolveGitRemoteHead(ctx context.Context, source string) (commitSHA, defaultBranch string, err error) {
	if abs, ok := isLocalGitDir(source); ok {
		head, err := localGitOutput(ctx, abs, "rev-parse", "HEAD")
		if err != nil {
			return "", "", err
		}
		branchOut, branchErr := localGitOutput(ctx, abs, "symbolic-ref", "--short", "HEAD")
		if branchErr == nil {
			defaultBranch = strings.TrimSpace(branchOut)
		}
		return strings.TrimSpace(head), defaultBranch, nil
	}
	out, err := localGitOutput(ctx, "", "ls-remote", "--symref", "--", source, "HEAD")
	if err != nil {
		return "", "", err
	}
	return parseGitLSRemoteHead(out)
}

func parseGitLSRemoteHead(output string) (commitSHA, defaultBranch string, err error) {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "ref:") {
			fields := strings.Fields(strings.TrimPrefix(line, "ref:"))
			if len(fields) >= 2 && fields[1] == "HEAD" {
				defaultBranch = strings.TrimPrefix(fields[0], "refs/heads/")
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "HEAD" {
			commitSHA = fields[0]
		}
	}
	if commitSHA == "" {
		return "", defaultBranch, fmt.Errorf("git ls-remote returned no HEAD commit")
	}
	return commitSHA, defaultBranch, nil
}

func isValidBareGitRepo(ctx context.Context, dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	out, err := localGitOutput(ctx, dir, "rev-parse", "--is-bare-repository")
	return err == nil && strings.TrimSpace(out) == "true"
}

func isShallowGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "shallow"))
	return err == nil
}

func prepareLocalImportRepoCached(
	ctx context.Context,
	app clibase.App,
	source string,
	repoOpts localGitRepoOptions,
	logf func(string, ...any),
) (repoDir, importSource, defaultBranch string, cleanup func(), err error) {
	if abs, ok := isLocalGitDir(source); ok {
		if _, err := localGitOutput(ctx, abs, "rev-parse", "--git-dir"); err != nil {
			return "", "", "", nil, fmt.Errorf("%s is not a git repository: %w", source, err)
		}
		if b, bErr := localGitOutput(ctx, abs, "symbolic-ref", "--short", "HEAD"); bErr == nil {
			defaultBranch = strings.TrimSpace(b)
		}
		return abs, abs, defaultBranch, func() {}, nil
	}

	if repoOpts.NoCache {
		return cloneTempBareRepo(ctx, source, repoOpts.Mode, repoOpts.MaxCommits, false, logf)
	}

	cacheDir := resolveImportCacheDir(app, repoOpts.CacheDir)
	cacheRepoDir := importCacheRepoPath(cacheDir, source)

	if isValidBareGitRepo(ctx, cacheRepoDir) {
		logf("fetching updates into cached repository...")
		branch, fetchErr := fetchCachedBareRepo(ctx, cacheRepoDir, source, repoOpts.Mode, repoOpts.MaxCommits)
		if fetchErr == nil {
			return cacheRepoDir, source, branch, func() {}, nil
		}
		// Corrupt or incompatible cached repo: remove and re-clone cleanly.
		logf("cached repository refresh failed (%s); re-cloning...", oneLineSummary(fetchErr.Error()))
		_ = os.RemoveAll(cacheRepoDir)
	} else if _, statErr := os.Stat(cacheRepoDir); statErr == nil {
		_ = os.RemoveAll(cacheRepoDir)
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", "", "", nil, fmt.Errorf("create import cache directory %s: %w", cacheDir, err)
	}
	tmpParent, err := os.MkdirTemp(cacheDir, ".clone-*")
	if err != nil {
		return "", "", "", nil, err
	}
	tmpCleanup := func() { _ = os.RemoveAll(tmpParent) }
	tmpRepo := filepath.Join(tmpParent, "repo.git")
	if err := runBareClone(ctx, source, tmpRepo, repoOpts.Mode, repoOpts.MaxCommits, false, logf); err != nil {
		tmpCleanup()
		return "", "", "", nil, err
	}
	if err := os.Rename(tmpRepo, cacheRepoDir); err != nil {
		tmpCleanup()
		// Another concurrent run may have populated cacheRepoDir; try fetching it.
		if isValidBareGitRepo(ctx, cacheRepoDir) {
			branch, fetchErr := fetchCachedBareRepo(ctx, cacheRepoDir, source, repoOpts.Mode, repoOpts.MaxCommits)
			if fetchErr == nil {
				return cacheRepoDir, source, branch, func() {}, nil
			}
		}
		return "", "", "", nil, fmt.Errorf("store cached repository: %w", err)
	}
	tmpCleanup()
	if b, bErr := localGitOutput(ctx, cacheRepoDir, "symbolic-ref", "--short", "HEAD"); bErr == nil {
		defaultBranch = strings.TrimSpace(b)
	}
	return cacheRepoDir, source, defaultBranch, func() {}, nil
}

func cloneTempBareRepo(ctx context.Context, source, mode string, maxCommits int, blobless bool, logf func(string, ...any)) (repoDir, importSource, defaultBranch string, cleanup func(), err error) {
	parent, err := os.MkdirTemp("", "gs-local-import-*")
	if err != nil {
		return "", "", "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(parent) }
	repoDir = filepath.Join(parent, "repo.git")
	if err := runBareClone(ctx, source, repoDir, mode, maxCommits, blobless, logf); err != nil {
		cleanup()
		return "", "", "", nil, err
	}
	if b, bErr := localGitOutput(ctx, repoDir, "symbolic-ref", "--short", "HEAD"); bErr == nil {
		defaultBranch = strings.TrimSpace(b)
	}
	return repoDir, source, defaultBranch, cleanup, nil
}

func runBareClone(ctx context.Context, source, dest, mode string, maxCommits int, blobless bool, logf func(string, ...any)) error {
	args := []string{"clone", "--bare"}
	if blobless {
		args = append(args, "--filter=blob:none")
	}
	if mode == "shallow" {
		args = append(args, "--depth", "1")
	} else if maxCommits > 0 {
		args = append(args, "--depth", strconv.Itoa(maxCommits))
	}
	args = append(args, "--", source, dest)
	logf("cloning repository locally...")
	cmd := exec.CommandContext(ctx, "git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if blobless {
			// Fall back to a normal bare clone if the remote/git doesn't support partial clones.
			_ = os.RemoveAll(dest)
			return runBareClone(ctx, source, dest, mode, maxCommits, false, logf)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git clone %s: %s", source, msg)
	}
	return nil
}

func fetchCachedBareRepo(ctx context.Context, repoDir, source, mode string, maxCommits int) (string, error) {
	remoteHead, defaultBranch, headErr := resolveGitRemoteHead(ctx, source)
	shallow := isShallowGitRepo(repoDir)

	args := []string{"fetch", "--prune", "--no-tags"}
	if shallow {
		if mode == "deep" && maxCommits == 0 {
			args = append(args, "--unshallow")
		} else if mode == "deep" && maxCommits > 0 {
			args = append(args, "--depth", strconv.Itoa(maxCommits))
		} else if mode == "shallow" {
			args = append(args, "--depth", "1")
		}
	}
	args = append(args, "--", source, "+refs/heads/*:refs/heads/*")
	if _, err := localGitOutput(ctx, repoDir, args...); err != nil {
		return "", err
	}

	if headErr == nil && defaultBranch != "" {
		if _, err := localGitOutput(ctx, repoDir, "show-ref", "--verify", "--quiet", "refs/heads/"+defaultBranch); err == nil {
			if _, err := localGitOutput(ctx, repoDir, "symbolic-ref", "HEAD", "refs/heads/"+defaultBranch); err != nil {
				return "", err
			}
			return defaultBranch, nil
		}
	}
	if headErr == nil && remoteHead != "" {
		// Detached HEAD or non-standard default ref: fetch HEAD directly and point HEAD to it.
		if _, err := localGitOutput(ctx, repoDir, "fetch", "--no-tags", "--", source, "HEAD"); err == nil {
			_, _ = localGitOutput(ctx, repoDir, "update-ref", "--no-deref", "HEAD", remoteHead)
		}
	}
	if b, err := localGitOutput(ctx, repoDir, "symbolic-ref", "--short", "HEAD"); err == nil {
		return strings.TrimSpace(b), nil
	}
	return defaultBranch, nil
}

// prepareDryRunRepo opens a repository for commit counting during --dry-run.
// Local paths are read in place; warm cached repos are fetched incrementally;
// cold remotes use a temporary blobless bare clone so no blobs are downloaded
// and the persistent cache is never polluted with a partial clone.
func prepareDryRunRepo(
	ctx context.Context,
	app clibase.App,
	source, mode string,
	maxCommits int,
	cacheDir string,
	noCache bool,
	logf func(string, ...any),
) (repoDir string, cleanup func(), err error) {
	if abs, ok := isLocalGitDir(source); ok {
		return abs, func() {}, nil
	}
	if !noCache {
		resolvedCache := resolveImportCacheDir(app, cacheDir)
		cacheRepoDir := importCacheRepoPath(resolvedCache, source)
		if isValidBareGitRepo(ctx, cacheRepoDir) {
			if _, err := fetchCachedBareRepo(ctx, cacheRepoDir, source, mode, maxCommits); err == nil {
				return cacheRepoDir, func() {}, nil
			}
		}
	}
	dir, _, _, cleanup, err := cloneTempBareRepo(ctx, source, mode, maxCommits, true, logf)
	if err != nil {
		return "", nil, err
	}
	return dir, cleanup, nil
}

// countLocalGitPendingCommits computes how many commits would be imported vs
// skipped given a repository directory and an optional lastGitSHA.
func countLocalGitPendingCommits(ctx context.Context, repoDir, mode, lastGitSHA string, maxCommits int) (newCount, alreadyCount, totalCount int, err error) {
	if mode == "shallow" {
		head, err := localGitOutput(ctx, repoDir, "rev-parse", "HEAD")
		if err != nil {
			return 0, 0, 0, err
		}
		if lastGitSHA != "" && strings.TrimSpace(head) == lastGitSHA {
			return 0, 1, 1, nil
		}
		return 1, 0, 1, nil
	}
	commits, err := localGitSelectedCommits(ctx, repoDir, mode, maxCommits)
	if err != nil {
		return 0, 0, 0, err
	}
	totalCount = len(commits)
	if lastGitSHA == "" {
		return totalCount, 0, totalCount, nil
	}
	// Fast exact check when lastGitSHA is an ancestor of HEAD: count commits in lastGitSHA..HEAD.
	if _, ancErr := localGitOutput(ctx, repoDir, "merge-base", "--is-ancestor", lastGitSHA, "HEAD"); ancErr == nil {
		countOut, cntErr := localGitOutput(ctx, repoDir, "rev-list", "--count", lastGitSHA+"..HEAD")
		if cntErr == nil {
			if n, parseErr := strconv.Atoi(strings.TrimSpace(countOut)); parseErr == nil {
				if maxCommits > 0 && n > totalCount {
					n = totalCount
				}
				alreadyCount = totalCount - n
				if alreadyCount < 0 {
					alreadyCount = 0
				}
				return n, alreadyCount, totalCount, nil
			}
		}
	}
	// Fallback: scan the selected commit list.
	for i, sha := range commits {
		if sha == lastGitSHA {
			alreadyCount = i + 1
			return totalCount - alreadyCount, alreadyCount, totalCount, nil
		}
	}
	return totalCount, 0, totalCount, nil
}

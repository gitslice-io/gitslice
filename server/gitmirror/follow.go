package gitmirror

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

const (
	// FollowHeadRef is the local ref in a follower's bare work repository that
	// tracks the remote branch tip.
	FollowHeadRef = "refs/follow/head"

	// DefaultFollowMaxCommits bounds how many commits a single follower pull
	// ingests before yielding so large catch-ups stay bounded per run.
	DefaultFollowMaxCommits = 100

	// followFallbackDepth is the initial shallow depth used when catching up
	// after a fresh/restarted bare work directory while still having a LastGitSHA.
	followFallbackDepth = 50

	// followDeepenInitialStep is the first --deepen increment when LastGitSHA is
	// not yet reachable after the initial shallow fetch.
	followDeepenInitialStep = 100
)

// followMaxCatchupDepth bounds total commits fetched while deepening a cold
// bare work directory to find a seeded LastGitSHA before concluding history
// was rewritten (ForceReset).
var followMaxCatchupDepth = 4000

// ErrWebhookUnauthorized is returned when an incoming GitHub webhook fails
// HMAC-SHA256 signature verification.
var ErrWebhookUnauthorized = errors.New("invalid webhook signature")

// FollowState holds the previously synced state passed to a PullFunc.
type FollowState struct {
	LastGitSHA         string
	LastNativeCommitID string
	AuthorSubjectID    string
}

// ImportedCommit pairs a Git commit ingested by a follower pull with its
// corresponding native Gitslice commit ID and commit message.
type ImportedCommit struct {
	GitSHA         string
	NativeCommitID string
	FullMessage    string
}

// PullResult reports the outcome of one follower pull.
type PullResult struct {
	// Head is the remote Git commit SHA synced up to ("" when the remote branch
	// does not exist yet), and NativeCommitID is the native commit it maps to.
	Head            string
	NativeCommitID  string
	Imported        int
	ImportedCommits []ImportedCommit
	MoreRemaining   bool
	ForceReset      bool
	Subdir          string
}

// PullFunc pulls new commits from target into a follower slice.
type PullFunc func(ctx context.Context, account, slice string, target Target, state FollowState) (*PullResult, error)

// FollowConfig describes one Git-level follower fetch against a bare work repo.
type FollowConfig struct {
	WorkDir    string
	Remote     string
	Branch     string
	LastGitSHA string
	MaxCommits int
	RemoteEnv  []string
	Redact     func(string) string
}

// FollowRepoResult describes which commits or snapshot to ingest from WorkDir.
type FollowRepoResult struct {
	// RemoteHead is the commit SHA to record after ingestion (may be earlier
	// than the remote tip when MoreRemaining is true).
	RemoteHead string
	// UpToDate is true when the remote tip already matches LastGitSHA.
	UpToDate bool
	// Commits lists oldest-first first-parent commit SHAs to ingest as deltas
	// starting from LastGitSHA. Empty when SnapshotOnly or UpToDate is true.
	Commits []string
	// SnapshotOnly is true on the initial sync or when LastGitSHA is no longer
	// an ancestor of the remote tip (force-push / history rewrite).
	SnapshotOnly bool
	// ForceReset is true when LastGitSHA was non-empty and not an ancestor of
	// the remote tip.
	ForceReset bool
	// MoreRemaining is true when more commits remain on the remote after this batch.
	MoreRemaining bool
}

// RemoteEnv builds the hardened Git environment and token redactor for a Target.
// Credentials travel in GIT_CONFIG_* environment entries, never on argv.
func RemoteEnv(target Target) ([]string, func(string) string) {
	protocols := "https"
	if target.AllowLocal {
		protocols = "https:http:file"
	}
	config := [][2]string{{"http.followRedirects", "false"}, {"credential.helper", ""}}
	if target.Resolve != "" {
		config = append(config, [2]string{"http.curloptResolve", target.Resolve})
	}
	var secrets []string
	if target.Token != "" {
		user := target.Username
		if user == "" {
			user = "x-access-token"
		}
		basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + target.Token))
		config = append(config, [2]string{"http.extraHeader", "Authorization: Basic " + basic})
		secrets = append(secrets, target.Token, basic)
	}
	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ALLOW_PROTOCOL=" + protocols,
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)),
	}
	for i, kv := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	redact := func(s string) string {
		for _, secret := range secrets {
			s = strings.ReplaceAll(s, secret, "***")
		}
		return s
	}
	return env, redact
}

// FollowRepo checks the remote branch via ls-remote, fetches into cfg.WorkDir
// only when the remote tip has moved, and returns the exact commit range (or
// snapshot fallback) to ingest.
func FollowRepo(ctx context.Context, cfg FollowConfig) (*FollowRepoResult, error) {
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return nil, errors.New("follower work directory is required")
	}
	branch := strings.TrimSpace(cfg.Branch)
	if branch == "" {
		branch = "main"
	}
	maxCommits := cfg.MaxCommits
	if maxCommits <= 0 {
		maxCommits = DefaultFollowMaxCommits
	}

	// Cheap tip check first: ls-remote needs no work repo or pack download.
	lsRunner := runner{env: cfg.RemoteEnv, redact: cfg.Redact}
	remoteHead, err := lsRemoteHead(ctx, lsRunner, cfg.Remote, branch)
	if err != nil {
		return nil, err
	}
	if remoteHead == "" {
		return &FollowRepoResult{}, nil
	}
	if cfg.LastGitSHA != "" && remoteHead == cfg.LastGitSHA {
		return &FollowRepoResult{
			RemoteHead: remoteHead,
			UpToDate:   true,
		}, nil
	}

	if err := ensureBareRepo(ctx, cfg.WorkDir, cfg.Redact); err != nil {
		return nil, err
	}

	g := runner{dir: cfg.WorkDir, redact: cfg.Redact}
	remote := runner{dir: cfg.WorkDir, env: cfg.RemoteEnv, redact: cfg.Redact}

	hasLast := cfg.LastGitSHA != "" && g.commitExists(ctx, cfg.LastGitSHA)
	fetchArgs := []string{"fetch", "--quiet", "--no-tags"}
	if !hasLast {
		// Initial sync (or cold work dir after restart): keep fetch bounded so
		// large repositories onboard quickly without pulling full history.
		if cfg.LastGitSHA == "" {
			fetchArgs = append(fetchArgs, "--depth=1")
		} else {
			fetchArgs = append(fetchArgs, fmt.Sprintf("--depth=%d", followFallbackDepth))
		}
	}
	fetchArgs = append(fetchArgs, cfg.Remote, fmt.Sprintf("+refs/heads/%s:%s", branch, FollowHeadRef))
	if _, err := remote.run(ctx, nil, fetchArgs...); err != nil {
		return nil, fmt.Errorf("fetch followed branch %s: %w", branch, err)
	}

	fetchedHead, err := g.output(ctx, "rev-parse", FollowHeadRef)
	if err != nil {
		return nil, fmt.Errorf("resolve fetched branch %s: %w", branch, err)
	}
	fetchedHead = strings.TrimSpace(fetchedHead)
	if fetchedHead == "" {
		return &FollowRepoResult{}, nil
	}
	if cfg.LastGitSHA != "" && fetchedHead == cfg.LastGitSHA {
		return &FollowRepoResult{
			RemoteHead: fetchedHead,
			UpToDate:   true,
		}, nil
	}

	// If we have a LastGitSHA (for example, seeded from a prior `gs import` or
	// after a cold/restarted work directory) and it is not yet an ancestor of
	// fetchedHead, iteratively deepen any shallow boundary reachable from
	// fetchedHead before concluding history was rewritten (ForceReset).
	if cfg.LastGitSHA != "" && !g.isAncestor(ctx, cfg.LastGitSHA, fetchedHead) {
		fetchedDepth := followFallbackDepth
		if hasLast {
			fetchedDepth = 0
		}
		deepenStep := followDeepenInitialStep
		var prevBoundaries string
		for fetchedDepth < followMaxCatchupDepth {
			boundaries := g.deepenableShallowBoundaries(ctx, fetchedHead, cfg.LastGitSHA, hasLast)
			if len(boundaries) == 0 {
				break
			}
			sig := strings.Join(boundaries, ",")
			if sig == prevBoundaries {
				break
			}
			prevBoundaries = sig

			step := deepenStep
			if remaining := followMaxCatchupDepth - fetchedDepth; step > remaining {
				step = remaining
			}
			if _, err := remote.run(ctx, nil,
				"fetch", "--quiet", "--no-tags",
				fmt.Sprintf("--deepen=%d", step),
				cfg.Remote,
				fmt.Sprintf("+refs/heads/%s:%s", branch, FollowHeadRef),
			); err != nil {
				return nil, fmt.Errorf("deepen followed branch %s: %w", branch, err)
			}
			fetchedDepth += step
			deepenStep *= 2

			fetchedHead, err = g.output(ctx, "rev-parse", FollowHeadRef)
			if err != nil {
				return nil, fmt.Errorf("resolve deepened branch %s: %w", branch, err)
			}
			fetchedHead = strings.TrimSpace(fetchedHead)
			if fetchedHead == "" {
				return &FollowRepoResult{}, nil
			}
			if fetchedHead == cfg.LastGitSHA {
				return &FollowRepoResult{
					RemoteHead: fetchedHead,
					UpToDate:   true,
				}, nil
			}
			if g.isAncestor(ctx, cfg.LastGitSHA, fetchedHead) {
				break
			}
		}
	}

	// Incremental path when LastGitSHA is an ancestor of fetchedHead.
	if cfg.LastGitSHA != "" && g.isAncestor(ctx, cfg.LastGitSHA, fetchedHead) {
		out, err := g.output(ctx, "rev-list", "--first-parent", "--reverse", cfg.LastGitSHA+".."+fetchedHead)
		if err != nil {
			return nil, fmt.Errorf("list new commits on %s: %w", branch, err)
		}
		var commits []string
		for _, line := range strings.Split(out, "\n") {
			if sha := strings.TrimSpace(line); sha != "" {
				commits = append(commits, sha)
			}
		}
		if len(commits) == 0 {
			return &FollowRepoResult{
				RemoteHead: fetchedHead,
				UpToDate:   true,
			}, nil
		}
		moreRemaining := false
		targetHead := fetchedHead
		if len(commits) > maxCommits {
			commits = commits[:maxCommits]
			targetHead = commits[len(commits)-1]
			moreRemaining = true
		}
		return &FollowRepoResult{
			RemoteHead:    targetHead,
			Commits:       commits,
			MoreRemaining: moreRemaining,
		}, nil
	}

	// Initial sync or force-push / rewritten history: snapshot diff at fetchedHead.
	return &FollowRepoResult{
		RemoteHead:   fetchedHead,
		SnapshotOnly: true,
		ForceReset:   cfg.LastGitSHA != "",
	}, nil
}

func lsRemoteHead(ctx context.Context, g runner, remote, branch string) (string, error) {
	out, err := g.output(ctx, "ls-remote", "--heads", "--refs", remote, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("read followed remote: %w", err)
	}
	wantRef := "refs/heads/" + branch
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == wantRef {
			return fields[0], nil
		}
	}
	return "", nil
}

func ensureBareRepo(ctx context.Context, dir string, redact func(string) string) error {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	g := runner{redact: redact}
	_, err := g.run(ctx, nil, "init", "--quiet", "--bare", dir)
	return err
}

func (g runner) commitExists(ctx context.Context, sha string) bool {
	if strings.TrimSpace(sha) == "" {
		return false
	}
	_, err := g.run(ctx, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

func (g runner) deepenableShallowBoundaries(ctx context.Context, commitSHA, lastGitSHA string, hasLast bool) []string {
	if strings.TrimSpace(commitSHA) == "" || strings.TrimSpace(g.dir) == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(g.dir, "shallow"))
	if err != nil {
		return nil
	}
	shallowCommits := map[string]struct{}{}
	for _, line := range strings.Split(string(raw), "\n") {
		if sha := strings.TrimSpace(line); sha != "" {
			shallowCommits[sha] = struct{}{}
		}
	}
	if len(shallowCommits) == 0 {
		return nil
	}
	out, err := g.output(ctx, "rev-list", "--max-parents=0", commitSHA)
	if err != nil {
		return nil
	}
	var boundaries []string
	for _, line := range strings.Split(out, "\n") {
		sha := strings.TrimSpace(line)
		if sha == "" {
			continue
		}
		if _, ok := shallowCommits[sha]; !ok {
			continue
		}
		// If LastGitSHA already exists in the work repo and descends from this
		// shallow boundary, deepening older ancestors of this boundary cannot
		// make LastGitSHA an ancestor of commitSHA (commits form a DAG).
		if hasLast && lastGitSHA != "" && g.isAncestor(ctx, sha, lastGitSHA) {
			continue
		}
		boundaries = append(boundaries, sha)
	}
	sort.Strings(boundaries)
	return boundaries
}

// ValidateMode normalizes and validates a Git mirror mode ("push" or "follow").
func ValidateMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" || mode == storage.GitMirrorModePush {
		return storage.GitMirrorModePush, nil
	}
	if mode == storage.GitMirrorModeFollow {
		return storage.GitMirrorModeFollow, nil
	}
	return "", fmt.Errorf("mode %q must be %q or %q", raw, storage.GitMirrorModePush, storage.GitMirrorModeFollow)
}

// ValidatePRIdentity normalizes and validates a Git mirror PR identity policy
// ("author", "controller", or "mirror").
func ValidatePRIdentity(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case "", storage.GitMirrorPRIdentityAuthor:
		return storage.GitMirrorPRIdentityAuthor, nil
	case storage.GitMirrorPRIdentityController:
		return storage.GitMirrorPRIdentityController, nil
	case storage.GitMirrorPRIdentityMirror:
		return storage.GitMirrorPRIdentityMirror, nil
	default:
		return "", fmt.Errorf("pr_identity %q must be %q, %q, or %q",
			raw, storage.GitMirrorPRIdentityAuthor, storage.GitMirrorPRIdentityController, storage.GitMirrorPRIdentityMirror)
	}
}

// ValidatePollIntervalSeconds checks an optional follow polling interval in seconds.
func ValidatePollIntervalSeconds(seconds int32) (int32, error) {
	if seconds == 0 {
		return 0, nil
	}
	d := time.Duration(seconds) * time.Second
	if d < storage.MinFollowPollInterval || d > storage.MaxFollowPollInterval {
		return 0, fmt.Errorf("poll_interval_seconds must be between %d and %d (or 0 for default %ds)",
			int(storage.MinFollowPollInterval.Seconds()),
			int(storage.MaxFollowPollInterval.Seconds()),
			int(storage.DefaultFollowPollInterval.Seconds()))
	}
	return seconds, nil
}

// WebhookPath returns the server-relative GitHub push webhook endpoint for a slice.
func WebhookPath(account, slice string) string {
	return "/git/webhooks/github/" + account + "/" + slice
}

// VerifyGitHubWebhookSignature checks GitHub's X-Hub-Signature-256 header
// ("sha256=<hex>") against body using secret in constant time.
func VerifyGitHubWebhookSignature(secret, header string, body []byte) bool {
	if secret == "" {
		return false
	}
	sigHex, ok := strings.CutPrefix(strings.TrimSpace(header), "sha256=")
	if !ok || len(sigHex) != sha256.Size*2 {
		return false
	}
	got, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), got)
}

// WebhookOutcome reports how HandleGitHubWebhook processed a webhook delivery.
type WebhookOutcome struct {
	Action string `json:"action"` // "ping", "queued", "recorded", or "ignored"
	Branch string `json:"branch,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type githubPushPayload struct {
	Ref string `json:"ref"`
}

type githubPullRequestWebhookPayload struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Number         int    `json:"number"`
		HTMLURL        string `json:"html_url"`
		State          string `json:"state"`
		Merged         bool   `json:"merged"`
		MergeCommitSHA string `json:"merge_commit_sha"`
		Head           struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_request"`
}

func parseGitHubPushRef(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var p githubPushPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return ""
	}
	return strings.TrimSpace(p.Ref)
}

func parseGitHubPullRequestWebhook(body []byte) (githubPullRequestWebhookPayload, bool) {
	if len(body) == 0 {
		return githubPullRequestWebhookPayload{}, false
	}
	var p githubPullRequestWebhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return githubPullRequestWebhookPayload{}, false
	}
	if p.PullRequest.Number == 0 && p.Number > 0 {
		p.PullRequest.Number = p.Number
	}
	return p, p.PullRequest.Number > 0 || p.PullRequest.Head.Ref != ""
}

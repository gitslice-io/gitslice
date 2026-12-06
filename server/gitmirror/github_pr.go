package gitmirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
)

const (
	defaultGitHubAPIBaseURL = "https://api.github.com"
	defaultPublicBaseURL    = "https://gitslice.io"
	githubPRHTTPTimeout     = 30 * time.Second
	maxGitHubResponseBytes  = 1 << 20 // 1 MiB
)

// EnsurePRRequest describes the desired pull request for a mirrored changeset.
type EnsurePRRequest struct {
	ExistingNumber int
	HeadBranch     string
	BaseBranch     string
	Title          string
	Body           string
}

// PullRequestInfo reports the remote state of a GitHub pull request.
type PullRequestInfo struct {
	Number         int
	URL            string
	State          string // "open", "merged", or "closed"
	Merged         bool
	MergeCommitSHA string
}

// GitHubPRClient manages pull requests on GitHub (or GitHub Enterprise) for
// mirrored draft changesets ("Land through GitHub").
type GitHubPRClient interface {
	EnsurePullRequest(ctx context.Context, target Target, owner, repo string, req EnsurePRRequest) (*PullRequestInfo, error)
	ClosePullRequest(ctx context.Context, target Target, owner, repo string, number int) (*PullRequestInfo, error)
	GetPullRequest(ctx context.Context, target Target, owner, repo string, number int) (*PullRequestInfo, error)
}

// GitHubPRReviewerClient is an optional extension of GitHubPRClient for
// requesting reviewers on a pull request (for example, requesting a human
// controller to review their agent's PR).
type GitHubPRReviewerClient interface {
	RequestReviewers(ctx context.Context, target Target, owner, repo string, number int, reviewers []string) error
}

// GitHubUserInfo holds the verified GitHub profile resolved for a personal
// access token via the GitHub API.
type GitHubUserInfo struct {
	ID    int64
	Login string
	Email string
	Name  string
}

// GitHubAPIBaseForHost returns the REST API base URL for a normalized GitHub
// host (https://api.github.com for github.com, https://<host>/api/v3 for GHE).
func GitHubAPIBaseForHost(host string) (string, error) {
	norm, err := storage.NormalizeGitHubHost(host)
	if err != nil {
		return "", err
	}
	if norm == storage.DefaultGitHubHost {
		return defaultGitHubAPIBaseURL, nil
	}
	return fmt.Sprintf("https://%s/api/v3", norm), nil
}

// FetchGitHubUser verifies token against the GitHub REST API and returns the
// authenticated user's ID, login, and preferred verified/noreply email.
func FetchGitHubUser(ctx context.Context, policy outbound.Policy, apiBase, host, token string) (*GitHubUserInfo, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("GitHub token is required")
	}
	normHost, err := storage.NormalizeGitHubHost(host)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if base == "" {
		base, err = GitHubAPIBaseForHost(normHost)
		if err != nil {
			return nil, err
		}
	}
	client := &githubRESTClient{policy: policy, apiBaseURL: base}
	target := Target{URL: "https://" + normHost, Token: token, AllowLocal: policy.AllowPrivate}

	var userResp struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	code, raw, err := client.doJSON(ctx, target, http.MethodGet, base+"/user", nil, &userResp)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, formatGitHubAPIError("verify GitHub token", code, raw, token)
	}
	login := strings.TrimSpace(userResp.Login)
	if login == "" {
		return nil, errors.New("verify GitHub token: GitHub API returned an empty login")
	}
	email := strings.TrimSpace(userResp.Email)
	if email == "" {
		var emails []struct {
			Email    string `json:"email"`
			Primary  bool   `json:"primary"`
			Verified bool   `json:"verified"`
		}
		if eCode, _, eErr := client.doJSON(ctx, target, http.MethodGet, base+"/user/emails", nil, &emails); eErr == nil && eCode >= 200 && eCode < 300 {
			for _, e := range emails {
				if e.Primary && e.Verified && strings.TrimSpace(e.Email) != "" {
					email = strings.TrimSpace(e.Email)
					break
				}
			}
			if email == "" {
				for _, e := range emails {
					if e.Verified && strings.TrimSpace(e.Email) != "" {
						email = strings.TrimSpace(e.Email)
						break
					}
				}
			}
		}
	}
	if email == "" {
		if normHost == storage.DefaultGitHubHost && userResp.ID > 0 {
			email = fmt.Sprintf("%d+%s@users.noreply.github.com", userResp.ID, login)
		} else {
			email = fmt.Sprintf("%s@users.noreply.%s", login, normHost)
		}
	}
	return &GitHubUserInfo{
		ID:    userResp.ID,
		Login: login,
		Email: email,
		Name:  strings.TrimSpace(userResp.Name),
	}, nil
}

// ParseOwnerRepo extracts owner and repository name from an HTTPS/HTTP Git URL
// such as https://github.com/acme/app.git.
func ParseOwnerRepo(rawURL string) (owner, repo string) {
	return parseMirrorOwnerRepo(rawURL)
}

// FormatPullRequestTitle returns a clean single-line PR title for a changeset.
func FormatPullRequestTitle(cs *corev1.Changeset) string {
	if cs != nil {
		title := strings.TrimSpace(strings.ReplaceAll(cs.GetTitle(), "\r\n", "\n"))
		if idx := strings.IndexByte(title, '\n'); idx >= 0 {
			title = strings.TrimSpace(title[:idx])
		}
		if title != "" {
			return title
		}
		shortID := storage.ShortChangesetID(cs.GetId())
		if shortID == "" {
			shortID = cs.GetId()
		}
		return "Gitslice changeset " + shortID
	}
	return "Gitslice changeset"
}

// FormatPullRequestBody builds the GitHub pull request description from the
// changeset's description plus a link back to Gitslice.
func FormatPullRequestBody(publicBaseURL string, cs *corev1.Changeset, patchsetNumber int64) string {
	return FormatPullRequestBodyWithAttribution(publicBaseURL, cs, patchsetNumber, "", "")
}

// FormatPullRequestBodyWithAttribution builds the GitHub pull request
// description including optional author/controller provenance notes.
func FormatPullRequestBodyWithAttribution(publicBaseURL string, cs *corev1.Changeset, patchsetNumber int64, authorNote, controllerNote string) string {
	base := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
	if base == "" {
		base = defaultPublicBaseURL
	}
	csID := ""
	desc := ""
	if cs != nil {
		csID = cs.GetId()
		desc = strings.TrimSpace(strings.ReplaceAll(cs.GetDescription(), "\r\n", "\n"))
	}
	shortID := storage.ShortChangesetID(csID)
	if shortID == "" {
		shortID = csID
	}
	var b strings.Builder
	if desc != "" {
		b.WriteString(desc)
		b.WriteString("\n\n---\n\n")
	}
	if patchsetNumber > 0 {
		fmt.Fprintf(&b, "Mirrored from Gitslice changeset [`%s`](%s/cs/%s) (patchset #%d).\n", shortID, base, shortID, patchsetNumber)
	} else {
		fmt.Fprintf(&b, "Mirrored from Gitslice changeset [`%s`](%s/cs/%s).\n", shortID, base, shortID)
	}
	authorNote = strings.TrimSpace(authorNote)
	controllerNote = strings.TrimSpace(controllerNote)
	if authorNote != "" && controllerNote != "" {
		fmt.Fprintf(&b, "Authored by `%s` (controller: `%s`).\n", authorNote, controllerNote)
	} else if authorNote != "" {
		fmt.Fprintf(&b, "Authored by `%s`.\n", authorNote)
	}
	if csID != "" {
		fmt.Fprintf(&b, "<!-- gitslice-changeset: %s -->\n", csID)
	}
	return b.String()
}

var changesetTrailerPattern = regexp.MustCompile(`(?im)^\s*Gitslice-Changeset:\s*(\S+)\s*$`)

// ExtractChangesetIDsFromMessage extracts any Gitslice-Changeset trailer IDs
// from a Git commit message (including squash-merged PR commits).
func ExtractChangesetIDsFromMessage(msg string) []string {
	matches := changesetTrailerPattern.FindAllStringSubmatch(msg, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		id := strings.TrimSpace(m[1])
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

type githubRESTClient struct {
	policy     outbound.Policy
	apiBaseURL string
}

type githubPRAPIResponse struct {
	Number         int    `json:"number"`
	HTMLURL        string `json:"html_url"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
}

type githubAPIErrorResponse struct {
	Message string `json:"message"`
	Errors  []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func (r githubPRAPIResponse) toInfo() *PullRequestInfo {
	state := strings.ToLower(strings.TrimSpace(r.State))
	if r.Merged {
		state = storage.GitMirrorPRStateMerged
	} else if state == "" {
		state = storage.GitMirrorPRStateOpen
	}
	return &PullRequestInfo{
		Number:         r.Number,
		URL:            strings.TrimSpace(r.HTMLURL),
		State:          state,
		Merged:         r.Merged,
		MergeCommitSHA: strings.TrimSpace(r.MergeCommitSHA),
	}
}

func (c *githubRESTClient) apiBaseForTarget(target Target) (string, error) {
	if base := strings.TrimRight(strings.TrimSpace(c.apiBaseURL), "/"); base != "" {
		return base, nil
	}
	u, err := url.Parse(strings.TrimSpace(target.URL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid GitHub repository URL %q", target.URL)
	}
	host := strings.ToLower(u.Hostname())
	if host == "github.com" || host == "www.github.com" {
		return defaultGitHubAPIBaseURL, nil
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s/api/v3", scheme, u.Host), nil
}

func (c *githubRESTClient) doJSON(ctx context.Context, target Target, method, endpoint string, reqBody any, respOut any) (int, []byte, error) {
	if strings.TrimSpace(target.Token) == "" {
		return 0, nil, errors.New("opening GitHub pull requests requires token_secret")
	}
	policy := c.policy
	if target.AllowLocal {
		policy.AllowPrivate = true
	}
	if _, err := policy.ValidateURL(endpoint); err != nil {
		return 0, nil, fmt.Errorf("github api endpoint: %w", err)
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+target.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gitslice")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := policy.NewClient()
	client.Timeout = githubPRHTTPTimeout
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, errors.New(redactSecret(err.Error(), target.Token))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseBytes))
	if readErr != nil {
		return resp.StatusCode, nil, errors.New(redactSecret(readErr.Error(), target.Token))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && respOut != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return resp.StatusCode, raw, fmt.Errorf("decode GitHub API response: %w", err)
		}
	}
	return resp.StatusCode, raw, nil
}

func redactSecret(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}

func formatGitHubAPIError(action string, statusCode int, body []byte, token string) error {
	var apiErr githubAPIErrorResponse
	_ = json.Unmarshal(body, &apiErr)
	detail := strings.TrimSpace(apiErr.Message)
	for _, e := range apiErr.Errors {
		if msg := strings.TrimSpace(e.Message); msg != "" {
			if detail != "" {
				detail += ": " + msg
			} else {
				detail = msg
			}
			break
		}
	}
	if detail == "" {
		detail = strings.TrimSpace(string(body))
	}
	if len(detail) > 400 {
		detail = detail[:400] + "…"
	}
	detail = redactSecret(detail, token)
	if detail == "" {
		return fmt.Errorf("%s: GitHub API returned HTTP %d", action, statusCode)
	}
	return fmt.Errorf("%s: GitHub API HTTP %d (%s)", action, statusCode, detail)
}

func (c *githubRESTClient) findOpenPR(ctx context.Context, target Target, apiBase, owner, repo, headBranch, baseBranch string) (*PullRequestInfo, error) {
	q := url.Values{}
	q.Set("head", owner+":"+headBranch)
	q.Set("base", baseBranch)
	q.Set("state", "open")
	q.Set("per_page", "1")
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?%s", apiBase, url.PathEscape(owner), url.PathEscape(repo), q.Encode())
	var list []githubPRAPIResponse
	code, raw, err := c.doJSON(ctx, target, http.MethodGet, endpoint, nil, &list)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, formatGitHubAPIError("list GitHub pull requests", code, raw, target.Token)
	}
	if len(list) == 0 {
		return nil, nil
	}
	return list[0].toInfo(), nil
}

func (c *githubRESTClient) patchPR(ctx context.Context, target Target, apiBase, owner, repo string, number int, payload map[string]any) (int, *PullRequestInfo, []byte, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", apiBase, url.PathEscape(owner), url.PathEscape(repo), number)
	var pr githubPRAPIResponse
	code, raw, err := c.doJSON(ctx, target, http.MethodPatch, endpoint, payload, &pr)
	if err != nil {
		return code, nil, raw, err
	}
	if code >= 200 && code < 300 {
		return code, pr.toInfo(), raw, nil
	}
	return code, nil, raw, nil
}

func (c *githubRESTClient) EnsurePullRequest(ctx context.Context, target Target, owner, repo string, req EnsurePRRequest) (*PullRequestInfo, error) {
	apiBase, err := c.apiBaseForTarget(target)
	if err != nil {
		return nil, err
	}
	headBranch := strings.TrimPrefix(strings.TrimSpace(req.HeadBranch), "refs/heads/")
	baseBranch := strings.TrimPrefix(strings.TrimSpace(req.BaseBranch), "refs/heads/")
	if baseBranch == "" {
		baseBranch = "main"
	}
	if headBranch == "" {
		return nil, errors.New("head branch is required to open a pull request")
	}

	// Update existing tracked PR when known.
	if req.ExistingNumber > 0 {
		code, info, raw, err := c.patchPR(ctx, target, apiBase, owner, repo, req.ExistingNumber, map[string]any{
			"title": req.Title,
			"body":  req.Body,
		})
		if err != nil {
			return nil, err
		}
		if info != nil {
			return info, nil
		}
		if code != http.StatusNotFound {
			return nil, formatGitHubAPIError(fmt.Sprintf("update GitHub pull request #%d", req.ExistingNumber), code, raw, target.Token)
		}
	}

	// Check for an already-open PR for this head/base (idempotent across retries).
	existing, err := c.findOpenPR(ctx, target, apiBase, owner, repo, headBranch, baseBranch)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		code, info, raw, err := c.patchPR(ctx, target, apiBase, owner, repo, existing.Number, map[string]any{
			"title": req.Title,
			"body":  req.Body,
		})
		if err != nil {
			return nil, err
		}
		if info != nil {
			return info, nil
		}
		return nil, formatGitHubAPIError(fmt.Sprintf("update GitHub pull request #%d", existing.Number), code, raw, target.Token)
	}

	// Open a new pull request.
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls", apiBase, url.PathEscape(owner), url.PathEscape(repo))
	var created githubPRAPIResponse
	code, raw, err := c.doJSON(ctx, target, http.MethodPost, endpoint, map[string]any{
		"title": req.Title,
		"head":  headBranch,
		"base":  baseBranch,
		"body":  req.Body,
	}, &created)
	if err != nil {
		return nil, err
	}
	if code >= 200 && code < 300 {
		return created.toInfo(), nil
	}
	// Handle a concurrent PR creation race cleanly.
	if code == http.StatusUnprocessableEntity {
		if raced, findErr := c.findOpenPR(ctx, target, apiBase, owner, repo, headBranch, baseBranch); findErr == nil && raced != nil {
			return raced, nil
		}
	}
	return nil, formatGitHubAPIError("open GitHub pull request", code, raw, target.Token)
}

func (c *githubRESTClient) ClosePullRequest(ctx context.Context, target Target, owner, repo string, number int) (*PullRequestInfo, error) {
	if number <= 0 {
		return nil, nil
	}
	apiBase, err := c.apiBaseForTarget(target)
	if err != nil {
		return nil, err
	}
	code, info, raw, err := c.patchPR(ctx, target, apiBase, owner, repo, number, map[string]any{
		"state": "closed",
	})
	if err != nil {
		return nil, err
	}
	if info != nil {
		return info, nil
	}
	if code == http.StatusNotFound {
		return &PullRequestInfo{Number: number, State: storage.GitMirrorPRStateClosed}, nil
	}
	if code == http.StatusUnprocessableEntity {
		// PR may already be merged or closed; fetch its true state.
		if current, getErr := c.GetPullRequest(ctx, target, owner, repo, number); getErr == nil && current != nil {
			return current, nil
		}
		return &PullRequestInfo{Number: number, State: storage.GitMirrorPRStateClosed}, nil
	}
	return nil, formatGitHubAPIError(fmt.Sprintf("close GitHub pull request #%d", number), code, raw, target.Token)
}

func (c *githubRESTClient) GetPullRequest(ctx context.Context, target Target, owner, repo string, number int) (*PullRequestInfo, error) {
	if number <= 0 {
		return nil, errors.New("pull request number must be positive")
	}
	apiBase, err := c.apiBaseForTarget(target)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", apiBase, url.PathEscape(owner), url.PathEscape(repo), number)
	var pr githubPRAPIResponse
	code, raw, err := c.doJSON(ctx, target, http.MethodGet, endpoint, nil, &pr)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, formatGitHubAPIError(fmt.Sprintf("get GitHub pull request #%d", number), code, raw, target.Token)
	}
	return pr.toInfo(), nil
}

func (c *githubRESTClient) RequestReviewers(ctx context.Context, target Target, owner, repo string, number int, reviewers []string) error {
	if number <= 0 || len(reviewers) == 0 {
		return nil
	}
	cleaned := make([]string, 0, len(reviewers))
	seen := make(map[string]struct{}, len(reviewers))
	for _, r := range reviewers {
		r = strings.TrimPrefix(strings.TrimSpace(r), "@")
		if r == "" {
			continue
		}
		key := strings.ToLower(r)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, r)
	}
	if len(cleaned) == 0 {
		return nil
	}
	apiBase, err := c.apiBaseForTarget(target)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/requested_reviewers", apiBase, url.PathEscape(owner), url.PathEscape(repo), number)
	code, raw, err := c.doJSON(ctx, target, http.MethodPost, endpoint, map[string]any{
		"reviewers": cleaned,
	}, nil)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return formatGitHubAPIError(fmt.Sprintf("request reviewers on GitHub pull request #%d", number), code, raw, target.Token)
	}
	return nil
}

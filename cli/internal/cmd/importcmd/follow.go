package importcmd

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// FollowMirrorSummary captures the follow mirror configured via --follow.
type FollowMirrorSummary struct {
	Slice            string `json:"slice"`
	URL              string `json:"url"`
	Branch           string `json:"branch"`
	Mode             string `json:"mode"`
	LastPushedCommit string `json:"last_pushed_commit,omitempty"`
	Pending          bool   `json:"pending"`
}

// ImportResultOutput is the structured JSON output emitted by `gs import` and
// `gs import sync`. Its core fields match corev1.ImportGitRepositoryResponse
// for backwards compatibility.
type ImportResultOutput struct {
	Source            string                      `json:"source"`
	MountPath         string                      `json:"mount_path"`
	Mode              string                      `json:"mode"`
	TargetRef         string                      `json:"target_ref"`
	FinalCommitID     string                      `json:"final_commit_id"`
	Commits           []*corev1.ImportedGitCommit `json:"commits,omitempty"`
	NewlyImported     int                         `json:"newly_imported"`
	Skipped           int                         `json:"skipped"`
	TotalCommits      int                         `json:"total_commits"`
	UpToDate          bool                        `json:"up_to_date,omitempty"`
	LastGitCommitID   string                      `json:"last_git_commit_id,omitempty"`
	FollowMirror      *FollowMirrorSummary        `json:"follow_mirror,omitempty"`
	FollowMirrorError string                      `json:"follow_mirror_error,omitempty"`
}

// ImportDryRunOutput is the structured JSON output emitted by --dry-run on
// `gs import` and `gs import sync`.
type ImportDryRunOutput struct {
	DryRun          bool   `json:"dry_run"`
	UpToDate        bool   `json:"up_to_date"`
	Source          string `json:"source"`
	MountPath       string `json:"mount_path"`
	AuthoringSlice  string `json:"authoring_slice,omitempty"`
	Mode            string `json:"mode"`
	LastGitCommitID string `json:"last_git_commit_id,omitempty"`
	RemoteHead      string `json:"remote_head,omitempty"`
	DefaultBranch   string `json:"default_branch,omitempty"`
	NewCommits      int    `json:"new_commits"`
	AlreadyImported int    `json:"already_imported"`
	TotalCommits    int    `json:"total_commits"`
	FollowSlice     string `json:"follow_slice,omitempty"`
}

func isHTTPGitURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "https" || scheme == "http") && u.Host != ""
}

// resolveFollowTargetSlice determines the dedicated non-home slice to attach a
// follow mirror to. It NEVER defaults to <account>/home for a subdirectory
// mount because attaching a follow mirror to home would mirror to //<account>.
func resolveFollowTargetSlice(
	ctx context.Context,
	sliceClient corev1.SliceServiceClient,
	mountPath string,
	explicitSlice *corev1.SliceRef,
	authoringSlice *corev1.SliceRef,
) (*corev1.SliceRef, error) {
	if explicitSlice != nil && explicitSlice.GetAccount() != "" && explicitSlice.GetSlice() != "" && explicitSlice.GetSlice() != "home" {
		return explicitSlice, nil
	}
	canonical, err := paths.Canonical(mountPath)
	if err == nil {
		segs := strings.Split(strings.Trim(canonical, "/"), "/")
		if len(segs) == 2 && segs[1] != "home" {
			if account, aErr := clibase.NormalizeSlug(segs[0], "account"); aErr == nil {
				if slug, sErr := clibase.NormalizeSlug(segs[1], "slice"); sErr == nil {
					candidate := &corev1.SliceRef{Account: account, Slice: slug}
					if sliceClient != nil {
						if _, resErr := sliceClient.ResolveSlice(ctx, &corev1.ResolveSliceRequest{Ref: candidate}); resErr == nil {
							return candidate, nil
						}
					} else {
						return candidate, nil
					}
				}
			}
		}
	}
	if authoringSlice != nil && authoringSlice.GetAccount() != "" && authoringSlice.GetSlice() != "" && authoringSlice.GetSlice() != "home" {
		return authoringSlice, nil
	}
	suggestedSlug := "repo"
	suggestedAccount := "account"
	if canonical != "" {
		segs := strings.Split(strings.Trim(canonical, "/"), "/")
		if len(segs) >= 1 && segs[0] != "" {
			suggestedAccount = segs[0]
		}
		if len(segs) >= 2 && segs[len(segs)-1] != "" {
			suggestedSlug = segs[len(segs)-1]
		}
	}
	target := suggestedAccount + "/" + suggestedSlug
	return nil, fmt.Errorf("no dedicated slice found for %s (cannot attach follow mirror to %s/home; create one first with: gs slice create %s --include %s)",
		clibase.FormatDepotPath(mountPath), suggestedAccount, target, clibase.FormatDepotPath(mountPath))
}

func configureFollowMirror(
	ctx context.Context,
	sliceClient corev1.SliceServiceClient,
	mountPath string,
	sourceURL string,
	branch string,
	explicitSlice *corev1.SliceRef,
	authoringSlice *corev1.SliceRef,
) (*FollowMirrorSummary, error) {
	if !isHTTPGitURL(sourceURL) {
		return nil, fmt.Errorf("follow mirror requires an https:// repository URL, got %q", sourceURL)
	}
	targetSlice, err := resolveFollowTargetSlice(ctx, sliceClient, mountPath, explicitSlice, authoringSlice)
	if err != nil {
		return nil, err
	}
	mirror, err := sliceClient.SetSliceGitMirror(ctx, &corev1.SetSliceGitMirrorRequest{
		Slice:  targetSlice,
		Url:    sourceURL,
		Branch: strings.TrimSpace(branch),
		Mode:   "follow",
	})
	if err != nil {
		return nil, fmt.Errorf("configure follow mirror on %s: %w", clibase.SliceRefLabel(targetSlice), err)
	}
	return &FollowMirrorSummary{
		Slice:            clibase.SliceRefLabel(mirror.GetSlice()),
		URL:              mirror.GetUrl(),
		Branch:           mirror.GetBranch(),
		Mode:             mirror.GetMode(),
		LastPushedCommit: mirror.GetLastPushedCommit(),
		Pending:          mirror.GetPending(),
	}, nil
}

func printImportResultSummary(w io.Writer, res ImportResultOutput) {
	if res.UpToDate || (res.NewlyImported == 0 && res.TotalCommits > 0) {
		sha := res.LastGitCommitID
		if sha == "" && len(res.Commits) > 0 {
			sha = res.Commits[len(res.Commits)-1].GetGitCommitId()
		}
		if sha != "" {
			fmt.Fprintf(w, "already up to date at %s (%d commit(s))\n", clibase.ShortID(sha), res.TotalCommits)
		} else {
			fmt.Fprintf(w, "already up to date (%d commit(s))\n", res.TotalCommits)
		}
	} else if res.Skipped > 0 {
		fmt.Fprintf(w, "imported %d new commit(s) from %s (%d already imported, %d total)\n",
			res.NewlyImported, res.Source, res.Skipped, res.TotalCommits)
	} else {
		fmt.Fprintf(w, "imported %d new commit(s) from %s\n", res.NewlyImported, res.Source)
	}
	fmt.Fprintf(w, "mount: %s\n", clibase.FormatDepotPath(res.MountPath))
	if res.Mode != "" {
		fmt.Fprintf(w, "mode: %s\n", res.Mode)
	}
	if res.FinalCommitID != "" {
		fmt.Fprintf(w, "final commit: %s\n", res.FinalCommitID)
	}
	if !res.UpToDate && len(res.Commits) > 0 {
		if len(res.Commits) <= 20 {
			for _, commit := range res.Commits {
				fmt.Fprintf(w, "  %s -> %s %s\n", clibase.ShortID(commit.GitCommitId), commit.NativeCommitId, commit.Message)
			}
		} else {
			for _, commit := range res.Commits[:5] {
				fmt.Fprintf(w, "  %s -> %s %s\n", clibase.ShortID(commit.GitCommitId), commit.NativeCommitId, commit.Message)
			}
			fmt.Fprintf(w, "  ... (%d more commits)\n", len(res.Commits)-10)
			for _, commit := range res.Commits[len(res.Commits)-5:] {
				fmt.Fprintf(w, "  %s -> %s %s\n", clibase.ShortID(commit.GitCommitId), commit.NativeCommitId, commit.Message)
			}
		}
	}
	if res.FollowMirror != nil {
		state := "sync pending"
		if res.FollowMirror.LastPushedCommit != "" {
			state = "seeded at " + clibase.ShortID(res.FollowMirror.LastPushedCommit)
		}
		fmt.Fprintf(w, "follow mirror: %s -> %s (branch %s, %s)\n",
			res.FollowMirror.Slice, res.FollowMirror.URL, res.FollowMirror.Branch, state)
	}
}

func printDryRunSummary(w io.Writer, res ImportDryRunOutput) {
	if res.UpToDate {
		if res.RemoteHead != "" {
			fmt.Fprintf(w, "already up to date (%s)\n", clibase.ShortID(res.RemoteHead))
		} else {
			fmt.Fprintln(w, "already up to date")
		}
	} else if res.LastGitCommitID != "" && res.RemoteHead != "" {
		fmt.Fprintf(w, "would import %d new commit(s) (%s..%s), %d already imported\n",
			res.NewCommits, clibase.ShortID(res.LastGitCommitID), clibase.ShortID(res.RemoteHead), res.AlreadyImported)
	} else if res.RemoteHead != "" {
		fmt.Fprintf(w, "would import %d new commit(s) (up to %s), %d already imported\n",
			res.NewCommits, clibase.ShortID(res.RemoteHead), res.AlreadyImported)
	} else {
		fmt.Fprintf(w, "would import %d new commit(s), %d already imported\n",
			res.NewCommits, res.AlreadyImported)
	}
	fmt.Fprintf(w, "source: %s\n", res.Source)
	fmt.Fprintf(w, "mount: %s\n", clibase.FormatDepotPath(res.MountPath))
	if res.Mode != "" {
		fmt.Fprintf(w, "mode: %s\n", res.Mode)
	}
	if res.FollowSlice != "" {
		fmt.Fprintf(w, "follow: would configure follow mirror on %s -> %s\n", res.FollowSlice, res.Source)
	}
}

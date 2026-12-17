package issue

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// NewCommand builds `gs issue` for listing, viewing, claiming, and releasing
// slice-scoped issues.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "issue",
		Short: "Inspect and coordinate work on slice issues (list, view, claim, release)",
		RunE:  clibase.RequireSubcommand("issue"),
	}
	cmd.AddCommand(
		newListCommand(app, opts),
		newViewCommand(app, opts),
		newClaimCommand(app, opts),
		newReleaseCommand(app, opts),
	)
	return cmd
}

func resolveIssueSliceRef(app clibase.App, rawSlice string) (*corev1.SliceRef, error) {
	if s := strings.TrimSpace(rawSlice); s != "" {
		return clibase.ParseSliceRef(s)
	}
	cfg, err := app.ReadWorkspaceConfig()
	if err == nil && strings.TrimSpace(cfg.Account) != "" && strings.TrimSpace(cfg.Slice) != "" {
		return &corev1.SliceRef{Account: cfg.Account, Slice: cfg.Slice}, nil
	}
	return nil, clibase.UserError(
		"missing_slice",
		"slice is required outside a workspace",
		"Pass --slice <account>/<slice> or run inside a workspace.",
	)
}

func parseIssueNumber(raw string) (int64, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	n, err := strconv.ParseInt(cleaned, 10, 64)
	if err != nil || n <= 0 {
		return 0, clibase.UserError("invalid_issue_number", fmt.Sprintf("invalid issue number %q", raw), "Pass a positive issue number such as 42 or #42.")
	}
	return n, nil
}

func newListCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var sliceFlag, statusFlag, labelFlag string
	var limit int32
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List issues on a slice",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ref, err := resolveIssueSliceRef(app, sliceFlag)
			if err != nil {
				return err
			}
			var resp *corev1.ListIssuesResponse
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				resp, err = s.Issue().ListIssues(s.Ctx(), &corev1.ListIssuesRequest{
					Slice:  ref,
					Status: strings.TrimSpace(statusFlag),
					Label:  strings.TrimSpace(labelFlag),
					Limit:  limit,
				})
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, resp)
			}
			if len(resp.GetIssues()) == 0 {
				fmt.Fprintln(app.Stdout(), "no issues")
				return nil
			}
			for _, iss := range resp.GetIssues() {
				claim := ""
				if iss.GetClaimedBySubjectId() != "" {
					holder := iss.GetClaimedByUsername()
					if holder == "" {
						holder = iss.GetClaimedBySubjectId()
					}
					claim = fmt.Sprintf(" [claimed:%s until %s]", holder, iss.GetClaimExpiresAt())
				}
				fmt.Fprintf(app.Stdout(), "#%d\t%s\t%s%s\n", iss.GetNumber(), iss.GetStatus(), iss.GetTitle(), claim)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice; defaults to current workspace)")
	cmd.Flags().StringVar(&statusFlag, "status", "open", "status filter: open, closed, or all")
	cmd.Flags().StringVar(&labelFlag, "label", "", "filter by label")
	cmd.Flags().Int32Var(&limit, "limit", 50, "maximum number of issues to return")
	return cmd
}

func newViewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var sliceFlag string
	cmd := &cobra.Command{
		Use:   "view <number>",
		Short: "Show details and claim state of an issue",
		Args:  clibase.ExactArgs(1, "gs issue view <number> [--slice account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := resolveIssueSliceRef(app, sliceFlag)
			if err != nil {
				return err
			}
			num, err := parseIssueNumber(args[0])
			if err != nil {
				return err
			}
			var iss *corev1.Issue
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				iss, err = s.Issue().GetIssue(s.Ctx(), &corev1.GetIssueRequest{Slice: ref, Number: num})
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, iss)
			}
			fmt.Fprintf(app.Stdout(), "#%d %s (%s)\n", iss.GetNumber(), iss.GetTitle(), iss.GetStatus())
			if len(iss.GetLabels()) > 0 {
				fmt.Fprintf(app.Stdout(), "labels: %s\n", strings.Join(iss.GetLabels(), ", "))
			}
			if iss.GetClaimedBySubjectId() != "" {
				holder := iss.GetClaimedByUsername()
				if holder == "" {
					holder = iss.GetClaimedBySubjectId()
				}
				fmt.Fprintf(app.Stdout(), "claimed_by: %s (run=%s expires=%s)\n", holder, iss.GetClaimRunId(), iss.GetClaimExpiresAt())
			}
			if iss.GetBody() != "" {
				fmt.Fprintf(app.Stdout(), "\n%s\n", iss.GetBody())
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice; defaults to current workspace)")
	return cmd
}

func newClaimCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var sliceFlag, runID string
	var lease time.Duration
	var renew bool
	cmd := &cobra.Command{
		Use:   "claim <number>",
		Short: "Atomically acquire (or renew) an exclusive work lease on an issue",
		Args:  clibase.ExactArgs(1, "gs issue claim <number> [--lease 30m] [--slice account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := resolveIssueSliceRef(app, sliceFlag)
			if err != nil {
				return err
			}
			num, err := parseIssueNumber(args[0])
			if err != nil {
				return err
			}
			leaseSec := int64(lease / time.Second)
			var iss *corev1.Issue
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				if renew {
					iss, err = s.Issue().RenewIssueClaim(s.Ctx(), &corev1.RenewIssueClaimRequest{
						Slice:        ref,
						Number:       num,
						LeaseSeconds: leaseSec,
						RunId:        strings.TrimSpace(runID),
					})
				} else {
					iss, err = s.Issue().ClaimIssue(s.Ctx(), &corev1.ClaimIssueRequest{
						Slice:        ref,
						Number:       num,
						LeaseSeconds: leaseSec,
						RunId:        strings.TrimSpace(runID),
					})
				}
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, iss)
			}
			holder := iss.GetClaimedByUsername()
			if holder == "" {
				holder = iss.GetClaimedBySubjectId()
			}
			fmt.Fprintf(app.Stdout(), "claimed #%d by %s until %s\n", iss.GetNumber(), holder, iss.GetClaimExpiresAt())
			return nil
		},
	}
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice; defaults to current workspace)")
	cmd.Flags().DurationVar(&lease, "lease", 30*time.Minute, "claim lease duration (30s..24h)")
	cmd.Flags().StringVar(&runID, "run-id", "", "optional automation run ID")
	cmd.Flags().BoolVar(&renew, "renew", false, "renew an existing claim held by the caller")
	return cmd
}

func newReleaseCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var sliceFlag string
	var force bool
	cmd := &cobra.Command{
		Use:   "release <number>",
		Short: "Release an active work lease on an issue",
		Args:  clibase.ExactArgs(1, "gs issue release <number> [--force] [--slice account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := resolveIssueSliceRef(app, sliceFlag)
			if err != nil {
				return err
			}
			num, err := parseIssueNumber(args[0])
			if err != nil {
				return err
			}
			var iss *corev1.Issue
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				iss, err = s.Issue().ReleaseIssueClaim(s.Ctx(), &corev1.ReleaseIssueClaimRequest{
					Slice:  ref,
					Number: num,
					Force:  force,
				})
				return err
			}); err != nil {
				return err
			}
			if opts.Format == "json" {
				return app.WriteJSONOutput(*opts, iss)
			}
			fmt.Fprintf(app.Stdout(), "released claim on #%d\n", iss.GetNumber())
			return nil
		},
	}
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice; defaults to current workspace)")
	cmd.Flags().BoolVar(&force, "force", false, "force-release another subject's claim (maintainer/admin only)")
	return cmd
}

var _ context.Context

package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/internal/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

type searchCodeMatchOutput struct {
	Path   string `json:"path"`
	Line   int32  `json:"line"`
	Column int32  `json:"column"`
	Text   string `json:"text"`
	Slice  string `json:"slice,omitempty"`
}

type searchCodeOutput struct {
	Query             string                  `json:"query"`
	CommitID          string                  `json:"commit_id,omitempty"`
	Matches           []searchCodeMatchOutput `json:"matches"`
	Truncated         bool                    `json:"truncated,omitempty"`
	IndexSource       string                  `json:"index_source,omitempty"`
	ShardsTotal       int32                   `json:"shards_total,omitempty"`
	ShardsRouted      int32                   `json:"shards_routed,omitempty"`
	DeltaFilesScanned int64                   `json:"delta_files_scanned,omitempty"`
}

var searchErrorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not support RepositoryService.SearchCode",
		Hint:    "Upgrade the server.",
	},
}

func (r Runner) searchCommand(opts *commandOptions) *cobra.Command {
	var (
		sliceArg       string
		accountArg     string
		allAccounts    bool
		commitID       string
		pathPrefix     string
		globPattern    string
		regexMode      bool
		caseSensitive  bool
		includeIgnored bool
		limit          int
	)
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search source code across a slice, an account, or all accessible accounts",
		Long: "Search file contents on the server using stateless sharded trigram indexes.\n" +
			"Inside a workspace, defaults to the workspace's slice unless --account or --all is passed.",
		Args: exactArgs(1, "gs search <query> [--slice account:slice | --account slug | --all] [--path prefix] [--glob pattern] [--regex] [--case-sensitive] [--include-ignored] [--limit n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runSearchCode(cmd.Context(), *opts, searchCodeCLIOptions{
				Query:          args[0],
				Slice:          sliceArg,
				Account:        accountArg,
				All:            allAccounts,
				CommitID:       commitID,
				PathPrefix:     pathPrefix,
				Glob:           globPattern,
				Regex:          regexMode,
				CaseSensitive:  caseSensitive,
				IncludeIgnored: includeIgnored,
				Limit:          limit,
			})
		},
	}
	cmd.Flags().StringVar(&sliceArg, "slice", "", "scope search to this slice (account:slice or account/slice)")
	cmd.Flags().StringVar(&accountArg, "account", "", "scope search to this account slug")
	cmd.Flags().BoolVar(&allAccounts, "all", false, "search across all accounts and shared slices you can read")
	cmd.Flags().StringVar(&commitID, "commit", "", "search at this commit id (default: refs/global/main head)")
	cmd.Flags().StringVar(&pathPrefix, "path", "", "restrict search to paths under this prefix")
	cmd.Flags().StringVar(&globPattern, "glob", "", "restrict search to files matching this glob (e.g. '*.go', '**/*.tsx')")
	cmd.Flags().BoolVar(&regexMode, "regex", false, "interpret query as a Go RE2 regular expression")
	cmd.Flags().BoolVar(&caseSensitive, "case-sensitive", false, "match letter case strictly")
	cmd.Flags().BoolVar(&includeIgnored, "include-ignored", false, "include normally ignored paths (vendor/, node_modules/, lockfiles)")
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum number of line matches to return (server max 100)")
	withSchemaOutput[searchCodeOutput](cmd)
	return cmd
}

type searchCodeCLIOptions struct {
	Query          string
	Slice          string
	Account        string
	All            bool
	CommitID       string
	PathPrefix     string
	Glob           string
	Regex          bool
	CaseSensitive  bool
	IncludeIgnored bool
	Limit          int
}

func (r Runner) runSearchCode(ctx context.Context, opts commandOptions, cfg searchCodeCLIOptions) error {
	scopeFlags := 0
	if strings.TrimSpace(cfg.Slice) != "" {
		scopeFlags++
	}
	if strings.TrimSpace(cfg.Account) != "" {
		scopeFlags++
	}
	if cfg.All {
		scopeFlags++
	}
	if scopeFlags > 1 {
		return userError("invalid_args", "pass at most one of --slice, --account, or --all", "Choose one search scope or omit all three to default to the current workspace slice.")
	}

	req := &corev1.SearchCodeRequest{
		Query:          cfg.Query,
		CommitId:       strings.TrimSpace(cfg.CommitID),
		PathPrefix:     strings.TrimSpace(cfg.PathPrefix),
		Glob:           strings.TrimSpace(cfg.Glob),
		Regex:          cfg.Regex,
		CaseSensitive:  cfg.CaseSensitive,
		IncludeIgnored: cfg.IncludeIgnored,
		MaxResults:     int32(cfg.Limit),
	}

	switch {
	case strings.TrimSpace(cfg.Slice) != "":
		ref, err := parseSliceRef(cfg.Slice)
		if err != nil {
			return err
		}
		req.Slice = ref
	case strings.TrimSpace(cfg.Account) != "":
		acct, err := normalizeCLISlug(cfg.Account, "account")
		if err != nil {
			return err
		}
		req.Account = acct
	case !cfg.All:
		if ws, err := r.readWorkspaceConfig(); err == nil && strings.TrimSpace(ws.Account) != "" && strings.TrimSpace(ws.Slice) != "" {
			req.Slice = &corev1.SliceRef{
				Account: strings.TrimSpace(ws.Account),
				Slice:   strings.TrimSpace(ws.Slice),
			}
		}
	}

	var resp *corev1.SearchCodeResponse
	if err := r.withSession(ctx, func(s *Session) error {
		var err error
		resp, err = s.Repository().SearchCode(s.Ctx(), req)
		return clibase.WithDomainErrorHints(err, searchErrorHints)
	}); err != nil {
		return err
	}

	matches := make([]searchCodeMatchOutput, 0, len(resp.GetMatches()))
	for _, m := range resp.GetMatches() {
		sliceLabel := ""
		if sl := m.GetSlice(); sl != nil && sl.GetAccount() != "" && sl.GetSlice() != "" {
			sliceLabel = sl.GetAccount() + ":" + sl.GetSlice()
		}
		matches = append(matches, searchCodeMatchOutput{
			Path:   m.GetPath(),
			Line:   m.GetLine(),
			Column: m.GetColumn(),
			Text:   m.GetText(),
			Slice:  sliceLabel,
		})
	}
	out := searchCodeOutput{
		Query:             cfg.Query,
		CommitID:          resp.GetCommitId(),
		Matches:           matches,
		Truncated:         resp.GetTruncated(),
		IndexSource:       resp.GetIndexSource(),
		ShardsTotal:       resp.GetShardsTotal(),
		ShardsRouted:      resp.GetShardsRouted(),
		DeltaFilesScanned: resp.GetDeltaFilesScanned(),
	}
	return writeSchemaOutput[searchCodeOutput](r, opts, out, func() error {
		if len(matches) == 0 {
			fmt.Fprintln(r.stderr(), "no matches")
			return nil
		}
		for _, m := range matches {
			fmt.Fprintf(r.Stdout, "%s:%d:%d: %s\n", m.Path, m.Line, m.Column, m.Text)
		}
		summary := fmt.Sprintf("%d match(es)", len(matches))
		if out.Truncated {
			summary += " (truncated)"
		}
		if out.IndexSource != "" {
			if out.ShardsTotal > 0 {
				summary += fmt.Sprintf(" [%s %d/%d shards]", out.IndexSource, out.ShardsRouted, out.ShardsTotal)
			} else {
				summary += fmt.Sprintf(" [%s]", out.IndexSource)
			}
		}
		fmt.Fprintln(r.stderr(), summary)
		return nil
	})
}

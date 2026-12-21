package search

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

type MatchOutput struct {
	Path   string `json:"path"`
	Line   int32  `json:"line"`
	Column int32  `json:"column"`
	Text   string `json:"text"`
	Slice  string `json:"slice,omitempty"`
}

type Output struct {
	Query             string        `json:"query"`
	CommitID          string        `json:"commit_id,omitempty"`
	Matches           []MatchOutput `json:"matches"`
	Truncated         bool          `json:"truncated,omitempty"`
	IndexSource       string        `json:"index_source,omitempty"`
	ShardsTotal       int32         `json:"shards_total,omitempty"`
	ShardsRouted      int32         `json:"shards_routed,omitempty"`
	DeltaFilesScanned int64         `json:"delta_files_scanned,omitempty"`
}

var errorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not support RepositoryService.SearchCode",
		Hint:    "Upgrade the server.",
	},
}

type cliOptions struct {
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
	Symbols        bool
	Kind           string
	Limit          int
}

// NewCommand builds the `gs search` command.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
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
		symbolsMode    bool
		symbolKind     string
		limit          int
	)
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search source code or precise symbols across a slice, an account, or all accessible accounts",
		Long: "Search file contents on the server using stateless sharded trigram indexes, or search\n" +
			"compiler-precise SCIP symbols with --symbols (or `sym:<query> [kind:<kind>]`).\n" +
			"Inside a workspace, defaults to the workspace's slice unless --account or --all is passed.",
		Args: clibase.ExactArgs(1, "gs search <query> [--slice account/slice | --account slug | --all] [--symbols] [--kind kind] [--path prefix] [--glob pattern] [--regex] [--case-sensitive] [--include-ignored] [--limit n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSearch(app, cmd.Context(), *opts, cliOptions{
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
				Symbols:        symbolsMode,
				Kind:           symbolKind,
				Limit:          limit,
			})
		},
	}
	cmd.Flags().StringVar(&sliceArg, "slice", "", "scope search to this slice (account/slice)")
	cmd.Flags().StringVar(&accountArg, "account", "", "scope search to this account slug")
	cmd.Flags().BoolVar(&allAccounts, "all", false, "search across all accounts and shared slices you can read")
	cmd.Flags().StringVar(&commitID, "commit", "", "search at this commit id (default: refs/global/main head)")
	cmd.Flags().StringVar(&pathPrefix, "path", "", "restrict search to paths under this prefix")
	cmd.Flags().StringVar(&globPattern, "glob", "", "restrict search to files matching this glob (e.g. '*.go', '**/*.tsx')")
	cmd.Flags().BoolVar(&regexMode, "regex", false, "interpret query as a Go RE2 regular expression")
	cmd.Flags().BoolVar(&caseSensitive, "case-sensitive", false, "match letter case strictly")
	cmd.Flags().BoolVar(&includeIgnored, "include-ignored", false, "include normally ignored paths (vendor/, node_modules/, lockfiles)")
	cmd.Flags().BoolVarP(&symbolsMode, "symbols", "s", false, "search symbol definitions (uses precise SCIP indexes when available)")
	cmd.Flags().StringVar(&symbolKind, "kind", "", "filter --symbols results by kind (function, method, class, struct, interface, trait, type, const)")
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum number of line matches to return (server max 100)")
	clibase.WithSchemaOutput[Output](cmd)
	return cmd
}

func runSearch(app clibase.App, ctx context.Context, opts clibase.Options, cfg cliOptions) error {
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
		return clibase.UserError("invalid_args", "pass at most one of --slice, --account, or --all", "Choose one search scope or omit all three to default to the current workspace slice.")
	}
	if strings.TrimSpace(cfg.Kind) != "" && !cfg.Symbols {
		return clibase.UserError("invalid_args", "--kind requires --symbols", "Pass --symbols along with --kind (e.g. gs search --symbols --kind function DoWork).")
	}
	if cfg.Symbols && cfg.Regex {
		return clibase.UserError("invalid_args", "--symbols cannot be combined with --regex", "Omit --regex when searching symbol definitions.")
	}

	pathPrefix := strings.TrimSpace(cfg.PathPrefix)
	if strings.HasPrefix(pathPrefix, "//") {
		pathPrefix = path.Clean("/" + strings.TrimLeft(pathPrefix, "/"))
	}

	query := cfg.Query
	if cfg.Symbols {
		q := strings.TrimSpace(query)
		if q == "" {
			return clibase.UserError("invalid_args", "symbol query must not be empty", "Pass a symbol name or substring.")
		}
		if !strings.HasPrefix(strings.ToLower(q), "sym:") && !strings.HasPrefix(strings.ToLower(q), "symbol:") {
			q = "sym:" + q
		}
		if k := strings.TrimSpace(cfg.Kind); k != "" {
			q += " kind:" + k
		}
		query = q
	}

	req := &corev1.SearchCodeRequest{
		Query:          query,
		CommitId:       strings.TrimSpace(cfg.CommitID),
		PathPrefix:     pathPrefix,
		Glob:           strings.TrimSpace(cfg.Glob),
		Regex:          cfg.Regex,
		CaseSensitive:  cfg.CaseSensitive,
		IncludeIgnored: cfg.IncludeIgnored,
		MaxResults:     int32(cfg.Limit),
	}

	switch {
	case strings.TrimSpace(cfg.Slice) != "":
		ref, err := clibase.ParseSliceRef(cfg.Slice)
		if err != nil {
			return err
		}
		req.Slice = ref
	case strings.TrimSpace(cfg.Account) != "":
		acct, err := clibase.NormalizeSlug(cfg.Account, "account")
		if err != nil {
			return err
		}
		req.Account = acct
	case !cfg.All:
		if ws, err := app.ReadWorkspaceConfig(); err == nil && strings.TrimSpace(ws.Account) != "" && strings.TrimSpace(ws.Slice) != "" {
			req.Slice = &corev1.SliceRef{
				Account: strings.TrimSpace(ws.Account),
				Slice:   strings.TrimSpace(ws.Slice),
			}
		}
	}

	var resp *corev1.SearchCodeResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Repository().SearchCode(s.Ctx(), req)
		return clibase.WithDomainErrorHints(err, errorHints)
	}); err != nil {
		return err
	}

	matches := make([]MatchOutput, 0, len(resp.GetMatches()))
	for _, m := range resp.GetMatches() {
		sliceLabel := ""
		if sl := m.GetSlice(); sl != nil && sl.GetAccount() != "" && sl.GetSlice() != "" {
			sliceLabel = sl.GetAccount() + "/" + sl.GetSlice()
		}
		matches = append(matches, MatchOutput{
			Path:   m.GetPath(),
			Line:   m.GetLine(),
			Column: m.GetColumn(),
			Text:   m.GetText(),
			Slice:  sliceLabel,
		})
	}
	out := Output{
		Query:             cfg.Query,
		CommitID:          resp.GetCommitId(),
		Matches:           matches,
		Truncated:         resp.GetTruncated(),
		IndexSource:       resp.GetIndexSource(),
		ShardsTotal:       resp.GetShardsTotal(),
		ShardsRouted:      resp.GetShardsRouted(),
		DeltaFilesScanned: resp.GetDeltaFilesScanned(),
	}
	return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
		if len(matches) == 0 {
			fmt.Fprintln(app.Stderr(), "no matches")
			return nil
		}
		for _, m := range matches {
			fmt.Fprintf(app.Stdout(), "%s:%d:%d: %s\n", m.Path, m.Line, m.Column, m.Text)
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
		fmt.Fprintln(app.Stderr(), summary)
		return nil
	})
}

package blame

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type RangeOutput struct {
	StartLine int32  `json:"start_line"`
	LineCount int32  `json:"line_count"`
	CommitID  string `json:"commit_id"`
}

type CommitOutput struct {
	ID           string `json:"id"`
	Author       string `json:"author,omitempty"`
	CreatedAt    string `json:"created_at,omitempty"`
	Summary      string `json:"summary,omitempty"`
	ChangesetID  string `json:"changeset_id,omitempty"`
	ChangesetURL string `json:"changeset_url,omitempty"`
}

type Output struct {
	CommitID  string         `json:"commit_id"`
	Path      string         `json:"path"`
	LineCount int32          `json:"line_count"`
	Truncated bool           `json:"truncated,omitempty"`
	Ranges    []RangeOutput  `json:"ranges"`
	Commits   []CommitOutput `json:"commits"`
}

// NewCommand builds the `gs blame` command.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var slice, lines string
	cmd := &cobra.Command{
		Use:   "blame <path>",
		Short: "Show which commit and changeset last changed each line of a file",
		Long: "Show which commit, and the changeset that landed it, last changed each line of a file at the\n" +
			"latest commit, following the file across moves. Paths are workspace-relative inside a workspace,\n" +
			"or account-rooted (//account/...). --json gives line ranges and the commits they name.",
		Args: clibase.ExactArgs(1, "gs blame <path> [--lines start,end] [--slice account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBlame(app, cmd.Context(), *opts, args[0], slice, lines)
		},
	}
	cmd.Flags().StringVar(&slice, "slice", "", "read through this slice (default: the workspace's)")
	cmd.Flags().StringVarP(&lines, "lines", "L", "", "only these lines, such as 10,20 (text output)")
	clibase.WithSchemaOutput[Output](cmd)
	return cmd
}

func runBlame(app clibase.App, ctx context.Context, opts clibase.Options, rawPath, sliceValue, lineRange string) error {
	first, last, err := parseLines(lineRange)
	if err != nil {
		return err
	}
	p, err := app.ResolveCommitLogPath(rawPath)
	if err != nil {
		return err
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, err := s.ResolveOptionalSliceRef(sliceValue)
		if err != nil {
			return err
		}
		res, err := s.Repository().BlameFile(s.Ctx(), &corev1.BlameFileRequest{Path: p, Slice: sliceRef})
		if err != nil {
			return err
		}
		out := Output{CommitID: res.GetCommitId(), Path: res.GetPath(), LineCount: res.GetLineCount(), Truncated: res.GetTruncated(), Ranges: []RangeOutput{}, Commits: []CommitOutput{}}
		commits := map[string]CommitOutput{}
		for _, c := range res.GetCommits() {
			summary, _, _ := strings.Cut(c.GetMessage(), "\n")
			commit := CommitOutput{ID: c.GetId(), Author: c.GetAuthor(), CreatedAt: c.GetCreatedAt(), Summary: summary, ChangesetID: c.GetChangesetId()}
			if handle := model.ShortChangesetID(c.GetChangesetId()); handle != "" {
				commit.ChangesetURL = clibase.WebResourceURL("/cs/" + handle)
			}
			commits[commit.ID] = commit
			out.Commits = append(out.Commits, commit)
		}
		for _, rg := range res.GetRanges() {
			out.Ranges = append(out.Ranges, RangeOutput{StartLine: rg.GetStartLine(), LineCount: rg.GetLineCount(), CommitID: rg.GetCommitId()})
		}
		return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
			file, err := s.Repository().ReadFile(s.Ctx(), &corev1.ReadFileRequest{CommitId: out.CommitID, Path: out.Path, Slice: sliceRef})
			if err != nil {
				return err
			}
			text := strings.SplitAfter(string(file.GetData()), "\n")
			width := len(strconv.Itoa(int(out.LineCount)))
			authorWidth := 0
			for _, c := range commits {
				authorWidth = max(authorWidth, len(c.Author))
			}
			for _, rg := range out.Ranges {
				c := commits[rg.CommitID]
				handle := model.ShortChangesetID(c.ChangesetID)
				if handle == "" {
					handle = "-"
				}
				date := c.CreatedAt
				if len(date) >= 10 {
					date = date[:10]
				}
				for line := rg.StartLine; line < rg.StartLine+rg.LineCount; line++ {
					if (first > 0 && int(line) < first) || (last > 0 && int(line) > last) {
						continue
					}
					content := ""
					if int(line)-1 < len(text) {
						content = strings.TrimRight(text[line-1], "\n")
					}
					fmt.Fprintf(app.Stdout(), "%s %-10s (%-*s %s %*d) %s\n", clibase.ShortID(rg.CommitID), handle, authorWidth, c.Author, date, width, line, content)
				}
			}
			if out.Truncated && len(out.Ranges) > 0 {
				fmt.Fprintf(app.Stderr(), "note: history was read back to a limit; lines credited to the oldest commit shown may be older\n")
			}
			return nil
		})
	})
}

func parseLines(value string) (int, int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, nil
	}
	start, end, ok := strings.Cut(value, ",")
	first, err1 := strconv.Atoi(strings.TrimSpace(start))
	last := first
	var err2 error
	if ok {
		last, err2 = strconv.Atoi(strings.TrimSpace(end))
	}
	if err1 != nil || err2 != nil || first < 1 || last < first {
		return 0, 0, clibase.UserError("invalid_args", "--lines takes start,end such as 10,20", "")
	}
	return first, last, nil
}

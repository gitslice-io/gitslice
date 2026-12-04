package mcpserver

import (
	"context"
	"encoding/json"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"

	"gitslice.io/gitslice/internal/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	mcpSearchCodeDefaultResults = 50
	mcpSearchCodeMaxResults     = 500
	mcpSearchCodeDefaultFiles   = 500
	mcpSearchCodeMaxFiles       = 2000
	mcpSearchCodeMaxDirs        = 2048
	mcpSearchCodeBatchSize      = 64
)

func (b *Backend) searchCode(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Slice           string `json:"slice"`
		Commit          string `json:"commit"`
		Query           string `json:"query"`
		Regex           bool   `json:"regex"`
		PathPrefix      string `json:"path_prefix"`
		Glob            string `json:"glob"`
		CaseSensitive   bool   `json:"case_sensitive"`
		MaxResults      int    `json:"max_results"`
		MaxFilesScanned int    `json:"max_files_scanned"`
		IncludeIgnored  bool   `json:"include_ignored"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	if args.Query == "" {
		return nil, newUserError("query_required", "query must not be empty", "Pass a literal string or set regex: true with a regular expression.")
	}

	var re *regexp.Regexp
	var err error
	if args.Regex {
		pat := args.Query
		if !args.CaseSensitive {
			pat = "(?i)" + pat
		}
		re, err = regexp.Compile(pat)
		if err != nil {
			return nil, newUserError("invalid_pattern", "invalid regular expression: "+err.Error(), "Use RE2 syntax (as Go does) or omit regex for literal search.")
		}
	}

	if !args.Regex && !args.CaseSensitive {
		// Literal case-insensitive: let RE2 fold case so columns map to the original line.
		re, err = regexp.Compile("(?i)" + regexp.QuoteMeta(args.Query))
		if err != nil {
			return nil, newUserError("invalid_pattern", "query is too large or invalid: "+err.Error(), "Shorten the query.")
		}
	}

	glob := strings.TrimSpace(args.Glob)
	if glob != "" && !doublestar.ValidatePattern(glob) {
		return nil, newUserError("invalid_glob", "invalid glob "+glob, "Use a pattern such as *.go or **/*.ts.")
	}

	maxResults := args.MaxResults
	if maxResults <= 0 {
		maxResults = mcpSearchCodeDefaultResults
	}
	maxResults = min(maxResults, mcpSearchCodeMaxResults)

	maxFiles := args.MaxFilesScanned
	if maxFiles <= 0 {
		maxFiles = mcpSearchCodeDefaultFiles
	}
	maxFiles = min(maxFiles, mcpSearchCodeMaxFiles)

	s, err := b.slice(ctx, args.Slice)
	if err != nil {
		return nil, err
	}
	roots, err := resolveSliceRoots(s, args.PathPrefix)
	if err != nil {
		return nil, err
	}
	commit, err := b.resolveCommit(ctx, args.Commit)
	if err != nil {
		return nil, err
	}

	var (
		candidates     []*corev1.TreeEntry
		seenFiles      = make(map[string]struct{})
		treeTruncated  bool
		filesVisited   int
		skippedBinary  int
		skippedLarge   int
		skippedIgnored int
		skippedCap     int
	)

	skipDir := func(rel string) bool {
		if args.IncludeIgnored {
			return false
		}
		return codesearch.IsDefaultIgnoredPath(rel)
	}

	for _, root := range roots {
		walkRes, err := b.walkTrees(ctx, s, commit, root, treeWalkOptions{
			maxDepth:        -1,
			maxDirs:         mcpSearchCodeMaxDirs,
			skipDir:         skipDir,
			allowSingleFile: true,
		})
		if err != nil {
			return nil, err
		}
		if walkRes.commitID != "" {
			commit = walkRes.commitID
		}
		treeTruncated = treeTruncated || walkRes.truncated
		skippedIgnored += walkRes.dirsSkipped

		if walkRes.singleFile {
			if _, ok := seenFiles[root]; !ok {
				seenFiles[root] = struct{}{}
				filesVisited++
				if matchGlob(glob, path.Base(root), root) {
					candidates = append(candidates, &corev1.TreeEntry{
						Path: root,
						Name: path.Base(root),
						Kind: corev1.EntryKind_ENTRY_KIND_FILE,
					})
				}
			}
			continue
		}

		for _, snap := range walkRes.snapshots {
			for _, entry := range snap.GetEntries() {
				if entry.GetKind() != corev1.EntryKind_ENTRY_KIND_FILE {
					continue
				}
				ep := cleanRepoPath(entry.GetPath())
				if _, ok := seenFiles[ep]; ok {
					continue
				}
				seenFiles[ep] = struct{}{}
				filesVisited++

				rel := relativeToRoot(root, ep)
				if !args.IncludeIgnored && codesearch.IsDefaultIgnoredPath(rel) {
					skippedIgnored++
					continue
				}
				if glob != "" && !matchGlob(glob, rel, ep) {
					continue
				}
				if entry.GetSize() > mcpSearchFileBytes {
					skippedLarge++
					continue
				}
				if codesearch.IsLikelyBinaryPath(ep) {
					skippedBinary++
					continue
				}
				candidates = append(candidates, entry)
			}
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].GetPath() < candidates[j].GetPath()
	})

	fileCapHit := false
	if len(candidates) > maxFiles {
		skippedCap = len(candidates) - maxFiles
		candidates = candidates[:maxFiles]
		fileCapHit = true
	}

	needle := args.Query

	matches := make([]map[string]any, 0)
	filesScanned := 0
	filesMatched := 0
	var bytesScanned int64
	resultsCapped := false

	for start := 0; start < len(candidates) && !resultsCapped; start += mcpSearchCodeBatchSize {
		batch := candidates[start:min(start+mcpSearchCodeBatchSize, len(candidates))]
		contents, err := b.fetchFilesBounded(ctx, s, commit, batch)
		if err != nil {
			return nil, err
		}
		for _, entry := range batch {
			ep := cleanRepoPath(entry.GetPath())
			data, ok := contents[entry.GetPath()]
			if !ok {
				data, ok = contents[ep]
			}
			if !ok {
				continue
			}
			if len(data) > mcpSearchFileBytes {
				skippedLarge++
				continue
			}
			if isBinary(data) {
				skippedBinary++
				continue
			}
			filesScanned++
			bytesScanned += int64(len(data))
			fileHadMatch := false

			for lineIdx, rawLine := range strings.Split(string(data), "\n") {
				line := strings.TrimRight(rawLine, "\r")
				col := findMatchColumn(line, needle, re, args.CaseSensitive)
				if col == 0 {
					continue
				}
				if len(matches) >= maxResults {
					resultsCapped = true
					break
				}
				fileHadMatch = true
				display := line
				if len(display) > mcpSearchLineChars {
					display = trimUTF8Chars(display, mcpSearchLineChars) + "…"
				}
				matches = append(matches, map[string]any{
					"path":   ep,
					"line":   lineIdx + 1,
					"column": col,
					"text":   display,
				})
			}
			if fileHadMatch {
				filesMatched++
			}
			if resultsCapped {
				break
			}
		}
	}

	return map[string]any{
		"commit_id":      commit,
		"query":          args.Query,
		"regex":          args.Regex,
		"case_sensitive": args.CaseSensitive,
		"matches":        matches,
		"truncated":      resultsCapped || fileCapHit || treeTruncated,
		"stats": map[string]any{
			"files_visited":         filesVisited,
			"files_scanned":         filesScanned,
			"files_matched":         filesMatched,
			"files_skipped_binary":  skippedBinary,
			"files_skipped_large":   skippedLarge,
			"files_skipped_ignored": skippedIgnored,
			"files_skipped_cap":     skippedCap,
			"bytes_scanned":         bytesScanned,
			"max_files_scanned":     maxFiles,
			"max_results":           maxResults,
		},
	}, nil
}

func matchGlob(pattern, relPath, fullPath string) bool {
	if pattern == "" {
		return true
	}
	if ok, _ := doublestar.Match(pattern, relPath); ok {
		return true
	}
	if !strings.Contains(pattern, "/") {
		if ok, _ := doublestar.Match(pattern, path.Base(fullPath)); ok {
			return true
		}
	}
	return false
}

// findMatchColumn returns the 1-based rune column of the first match in line,
// or 0 if there is no match.
func findMatchColumn(line, needle string, re *regexp.Regexp, caseSensitive bool) int {
	if re != nil {
		loc := re.FindStringIndex(line)
		if loc == nil {
			return 0
		}
		return utf8.RuneCountInString(line[:loc[0]]) + 1
	}
	if caseSensitive {
		idx := strings.Index(line, needle)
		if idx < 0 {
			return 0
		}
		return utf8.RuneCountInString(line[:idx]) + 1
	}
	return 0
}

func trimUTF8Chars(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out
}

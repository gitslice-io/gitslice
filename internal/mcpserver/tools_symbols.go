package mcpserver

import (
	"context"
	"encoding/json"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/internal/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	mcpSymbolsDefaultResults = 50
	mcpSymbolsMaxResults     = 500
	mcpSymbolsDefaultFiles   = 500
	mcpSymbolsMaxFiles       = 2000
	mcpSymbolsMaxDirs        = 2048
	mcpSymbolsBatchSize      = 64
)

func (b *Backend) findSymbols(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Slice           string `json:"slice"`
		Commit          string `json:"commit"`
		Query           string `json:"query"`
		Kind            string `json:"kind"`
		PathPrefix      string `json:"path_prefix"`
		MaxResults      int    `json:"max_results"`
		MaxFilesScanned int    `json:"max_files_scanned"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}

	kindFilter, ok := codesearch.NormalizeKind(args.Kind)
	if !ok {
		return nil, newUserError(
			"invalid_kind",
			"unsupported symbol kind: "+args.Kind,
			"Use one of: "+strings.Join(codesearch.ValidKinds(), ", ")+".",
		)
	}

	maxResults := args.MaxResults
	if maxResults <= 0 {
		maxResults = mcpSymbolsDefaultResults
	}
	maxResults = min(maxResults, mcpSymbolsMaxResults)

	maxFiles := args.MaxFilesScanned
	if maxFiles <= 0 {
		maxFiles = mcpSymbolsDefaultFiles
	}
	maxFiles = min(maxFiles, mcpSymbolsMaxFiles)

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
		candidates    []*corev1.TreeEntry
		seenFiles     = make(map[string]struct{})
		treeTruncated bool
		skippedLarge  int
		skippedCap    int
	)

	skipDir := func(rel string) bool {
		return codesearch.IsDefaultIgnoredPath(rel)
	}

	for _, root := range roots {
		walkRes, err := b.walkTrees(ctx, s, commit, root, treeWalkOptions{
			maxDepth:        -1,
			maxDirs:         mcpSymbolsMaxDirs,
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

		if walkRes.singleFile {
			if _, ok := seenFiles[root]; !ok && codesearch.SupportsSymbols(root) {
				seenFiles[root] = struct{}{}
				candidates = append(candidates, &corev1.TreeEntry{
					Path: root,
					Name: path.Base(root),
					Kind: corev1.EntryKind_ENTRY_KIND_FILE,
				})
			}
			continue
		}

		for _, snap := range walkRes.snapshots {
			for _, entry := range snap.GetEntries() {
				if entry.GetKind() != corev1.EntryKind_ENTRY_KIND_FILE {
					continue
				}
				ep := cleanRepoPath(entry.GetPath())
				if _, seen := seenFiles[ep]; seen {
					continue
				}
				rel := relativeToRoot(root, ep)
				if codesearch.IsDefaultIgnoredPath(rel) || !codesearch.SupportsSymbols(ep) {
					continue
				}
				if entry.GetSize() > mcpSearchFileBytes {
					skippedLarge++
					continue
				}
				seenFiles[ep] = struct{}{}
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

	query := strings.TrimSpace(args.Query)
	lowerQuery := strings.ToLower(query)

	type scoredSymbol struct {
		sym  codesearch.Symbol
		rank int // 0 = exact, 1 = prefix, 2 = substring/all
	}
	var matched []scoredSymbol
	filesScanned := 0
	exactMatches := 0
	stoppedEarly := false

	for start := 0; start < len(candidates); start += mcpSymbolsBatchSize {
		if query == "" && len(matched) >= maxResults {
			stoppedEarly = true
			break
		}
		if query != "" && exactMatches >= maxResults {
			stoppedEarly = true
			break
		}
		batch := candidates[start:min(start+mcpSymbolsBatchSize, len(candidates))]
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
			if !ok || len(data) > mcpSearchFileBytes || isBinary(data) {
				continue
			}
			filesScanned++
			for _, sym := range codesearch.ExtractSymbols(ep, data) {
				if kindFilter != "" && sym.Kind != kindFilter {
					continue
				}
				rank := 2
				if lowerQuery != "" {
					lowerName := strings.ToLower(sym.Name)
					if lowerName == lowerQuery {
						rank = 0
						exactMatches++
					} else if strings.HasPrefix(lowerName, lowerQuery) {
						rank = 1
					} else if !strings.Contains(lowerName, lowerQuery) {
						continue
					}
				}
				matched = append(matched, scoredSymbol{sym: sym, rank: rank})
			}
		}
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].rank != matched[j].rank {
			return matched[i].rank < matched[j].rank
		}
		if matched[i].sym.Path != matched[j].sym.Path {
			return matched[i].sym.Path < matched[j].sym.Path
		}
		if matched[i].sym.Line != matched[j].sym.Line {
			return matched[i].sym.Line < matched[j].sym.Line
		}
		return matched[i].sym.Name < matched[j].sym.Name
	})

	resultsCapped := false
	if len(matched) > maxResults {
		matched = matched[:maxResults]
		resultsCapped = true
	}

	symbolsOut := make([]map[string]any, 0, len(matched))
	for _, item := range matched {
		row := map[string]any{
			"name":      item.sym.Name,
			"kind":      item.sym.Kind,
			"path":      item.sym.Path,
			"line":      item.sym.Line,
			"signature": item.sym.Signature,
			"commit_id": commit,
		}
		if item.sym.Receiver != "" {
			row["receiver"] = item.sym.Receiver
		}
		symbolsOut = append(symbolsOut, row)
	}

	out := map[string]any{
		"commit_id": commit,
		"query":     query,
		"symbols":   symbolsOut,
		"truncated": resultsCapped || stoppedEarly || fileCapHit || treeTruncated,
		"stats": map[string]any{
			"files_scanned":       filesScanned,
			"files_skipped_large": skippedLarge,
			"files_skipped_cap":   skippedCap,
			"symbols_returned":    len(symbolsOut),
			"max_files_scanned":   maxFiles,
			"max_results":         maxResults,
		},
	}
	if kindFilter != "" {
		out["kind"] = kindFilter
	}
	return out, nil
}

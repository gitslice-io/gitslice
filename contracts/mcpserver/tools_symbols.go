package mcpserver

import (
	"context"
	"encoding/json"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	mcpSymbolsDefaultResults = 50
	mcpSymbolsMaxResults     = 500
	mcpSymbolsDefaultFiles   = 500
	mcpSymbolsMaxFiles       = 2000
	mcpSymbolsMaxDirs        = 2048
	mcpSymbolsBatchSize      = 64

	mcpRefsDefaultResults = 100
	mcpRefsMaxResults     = 500
)

// SymbolIndexQueryOptions configures a commit-exact symbol declaration lookup
// against an injected SymbolIndex.
type SymbolIndexQueryOptions struct {
	CommitID       string
	PathPrefixes   []string
	Query          string
	Kind           string
	MaxResults     int
	IncludeIgnored bool
}

// SymbolIndexQueryResult carries ranked symbol declarations and index stats.
type SymbolIndexQueryResult struct {
	CommitID          string
	IndexSource       string
	Symbols           []codesearch.Symbol
	Truncated         bool
	TreesVisited      int
	TreesPruned       int
	FilesScanned      int
	FilesSkippedLarge int
}

// SymbolIndexRefOptions configures a commit-exact symbol reference lookup
// against an injected SymbolIndex.
type SymbolIndexRefOptions struct {
	CommitID       string
	PathPrefixes   []string
	Symbol         string
	Kind           string
	CaseSensitive  bool
	MaxResults     int
	IncludeIgnored bool
}

// SymbolIndexRefResult carries commit-exact symbol references and index stats.
type SymbolIndexRefResult struct {
	CommitID          string
	IndexSource       string
	References        []codesearch.Reference
	Truncated         bool
	TreesVisited      int
	TreesPruned       int
	FilesScanned      int
	FilesSkippedLarge int
}

// SymbolIndex provides an optional commit-exact symbol and reference query
// backend (adapted on the server from derived.Manager) without coupling
// internal/mcpserver or cmd/gs to server storage/treestore packages.
type SymbolIndex interface {
	SupportsCommit(commitID string) bool
	QuerySymbols(ctx context.Context, opts SymbolIndexQueryOptions) (*SymbolIndexQueryResult, error)
	FindReferences(ctx context.Context, opts SymbolIndexRefOptions) (*SymbolIndexRefResult, error)
}

func (b *Backend) canUseSymbolIndex(commit string) bool {
	return b.deps.SymbolIndex != nil && commit != "" && b.deps.SymbolIndex.SupportsCommit(commit)
}

// intersectSliceRoots ensures every path prefix passed to SymbolIndex is
// strictly contained within s.Included so slice boundaries are always enforced.
func intersectSliceRoots(included, roots []string) []string {
	if len(included) == 0 {
		return roots
	}
	seen := make(map[string]struct{}, len(roots))
	var out []string
	add := func(p string) {
		clean := cleanRepoPath(p)
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	for _, r := range roots {
		cleanRoot := cleanRepoPath(r)
		contained := false
		for _, inc := range included {
			if repoPathContains(inc, cleanRoot) {
				contained = true
				break
			}
		}
		if contained {
			add(cleanRoot)
			continue
		}
		for _, inc := range included {
			if repoPathContains(cleanRoot, inc) {
				add(inc)
			}
		}
	}
	sort.Strings(out)
	return out
}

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
	commit, err := b.resolveCommit(ctx, s.Ref, args.Commit)
	if err != nil {
		return nil, err
	}
	query := strings.TrimSpace(args.Query)

	// Fast path 1: compiler-precise SCIP symbol catalog via CodeIntelService.SearchSymbols.
	if ci := b.codeIntel(); ci != nil {
		ciResp, ciErr := ci.SearchSymbols(b.ctx(ctx), &corev1.SearchSymbolsRequest{
			Slice:      s.Ref,
			CommitId:   commit,
			Query:      query,
			Kind:       kindFilter,
			PathPrefix: strings.TrimSpace(args.PathPrefix),
			Limit:      int32(maxResults),
		})
		if ciErr == nil && ciResp != nil && len(ciResp.GetSymbols()) > 0 {
			symbolsOut := make([]map[string]any, 0, len(ciResp.GetSymbols()))
			for _, sym := range ciResp.GetSymbols() {
				row := map[string]any{
					"name":             sym.GetName(),
					"kind":             sym.GetKind(),
					"path":             sym.GetPath(),
					"line":             sym.GetStartLine(),
					"col":              sym.GetStartCol(),
					"end_line":         sym.GetEndLine(),
					"end_col":          sym.GetEndCol(),
					"signature":        sym.GetSignature(),
					"commit_id":        commit,
					"precision":        sym.GetPrecision(),
					"symbol":           sym.GetSymbol(),
					"total_references": sym.GetTotalReferences(),
				}
				if sym.GetEnclosingSymbol() != "" {
					row["receiver"] = sym.GetEnclosingSymbol()
					row["enclosing_symbol"] = sym.GetEnclosingSymbol()
				}
				if sym.GetIndexerName() != "" {
					row["indexer_name"] = sym.GetIndexerName()
				}
				if sym.GetIndexedCommitId() != "" {
					row["indexed_commit_id"] = sym.GetIndexedCommitId()
				}
				symbolsOut = append(symbolsOut, row)
			}
			out := map[string]any{
				"commit_id": commit,
				"precision": ciResp.GetPrecision(),
				"query":     query,
				"symbols":   symbolsOut,
				"truncated": ciResp.GetTruncated(),
				"stats": map[string]any{
					"index_source":     "codeintel",
					"indexes_searched": ciResp.GetIndexesSearched(),
					"symbols_returned": len(symbolsOut),
					"max_results":      maxResults,
				},
			}
			if kindFilter != "" {
				out["kind"] = kindFilter
			}
			return out, nil
		}
	}

	if b.canUseSymbolIndex(commit) {
		scopedRoots := intersectSliceRoots(s.Included, roots)
		qRes, err := b.deps.SymbolIndex.QuerySymbols(ctx, SymbolIndexQueryOptions{
			CommitID:     commit,
			PathPrefixes: scopedRoots,
			Query:        query,
			Kind:         kindFilter,
			MaxResults:   maxResults,
		})
		if err != nil {
			return nil, err
		}
		symbolsOut := make([]map[string]any, 0, len(qRes.Symbols))
		for _, sym := range qRes.Symbols {
			row := map[string]any{
				"name":      sym.Name,
				"kind":      sym.Kind,
				"path":      sym.Path,
				"line":      sym.Line,
				"signature": sym.Signature,
				"commit_id": commit,
			}
			if sym.Receiver != "" {
				row["receiver"] = sym.Receiver
			}
			symbolsOut = append(symbolsOut, row)
		}
		indexSource := qRes.IndexSource
		if indexSource == "" {
			indexSource = "derived"
		}
		out := map[string]any{
			"commit_id": commit,
			"query":     query,
			"symbols":   symbolsOut,
			"truncated": qRes.Truncated,
			"stats": map[string]any{
				"index_source":        indexSource,
				"files_scanned":       qRes.FilesScanned,
				"files_skipped_large": qRes.FilesSkippedLarge,
				"symbols_returned":    len(symbolsOut),
				"trees_visited":       qRes.TreesVisited,
				"trees_pruned":        qRes.TreesPruned,
				"max_results":         maxResults,
			},
		}
		if kindFilter != "" {
			out["kind"] = kindFilter
		}
		return out, nil
	}

	candidates, commit, treeTruncated, skippedLarge, skippedCap, fileCapHit, err := b.collectSymbolSourceFiles(ctx, s, commit, roots, maxFiles, false)
	if err != nil {
		return nil, err
	}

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
			"index_source":        "live_scan",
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

func (b *Backend) findReferences(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Slice           string `json:"slice"`
		Commit          string `json:"commit"`
		Symbol          string `json:"symbol"`
		Path            string `json:"path"`
		Line            int32  `json:"line"`
		Col             int32  `json:"col"`
		SymbolHint      string `json:"symbol_hint"`
		ChangesetID     string `json:"changeset_id"`
		PatchsetID      string `json:"patchset_id"`
		Kind            string `json:"kind"`
		PathPrefix      string `json:"path_prefix"`
		CaseSensitive   *bool  `json:"case_sensitive"`
		MaxResults      int    `json:"max_results"`
		MaxFilesScanned int    `json:"max_files_scanned"`
		IncludeIgnored  bool   `json:"include_ignored"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}

	if strings.TrimSpace(args.Path) != "" && args.Line > 0 && args.Col > 0 && b.codeIntel() != nil {
		hint := strings.TrimSpace(args.SymbolHint)
		if hint == "" {
			hint = strings.TrimSpace(args.Symbol)
		}
		return b.findSemanticReferences(ctx, codeIntelPosArgs{
			Slice:          args.Slice,
			Commit:         args.Commit,
			Path:           args.Path,
			Line:           args.Line,
			Col:            args.Col,
			SymbolHint:     hint,
			ChangesetID:    args.ChangesetID,
			PatchsetID:     args.PatchsetID,
			ReferenceLimit: int32(args.MaxResults),
		})
	}

	symbol := strings.TrimSpace(args.Symbol)
	if symbol == "" {
		return nil, newUserError("invalid_arguments", "symbol or (path, line, col) is required", "Pass symbol name, or pass path, 1-based line, and 1-based col for semantic reference resolution.")
	}

	kindFilter, ok := codesearch.NormalizeReferenceKind(args.Kind)
	if !ok {
		return nil, newUserError(
			"invalid_kind",
			"unsupported reference kind: "+args.Kind,
			"Use one of: "+strings.Join(codesearch.ValidReferenceKinds(), ", ")+".",
		)
	}

	caseSensitive := true
	if args.CaseSensitive != nil {
		caseSensitive = *args.CaseSensitive
	}

	maxResults := args.MaxResults
	if maxResults <= 0 {
		maxResults = mcpRefsDefaultResults
	}
	maxResults = min(maxResults, mcpRefsMaxResults)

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
	commit, err := b.resolveCommit(ctx, s.Ref, args.Commit)
	if err != nil {
		return nil, err
	}

	// Fast path 1: when a single unambiguous exact SCIP symbol matches `symbol`
	// (and no syntax-only ref kind filter is requested), resolve compiler-precise
	// references via CodeIntelService.ResolveSymbol.
	if kindFilter == "" && !args.IncludeIgnored {
		if ci := b.codeIntel(); ci != nil {
			ciSearch, serr := ci.SearchSymbols(b.ctx(ctx), &corev1.SearchSymbolsRequest{
				Slice:      s.Ref,
				CommitId:   commit,
				Query:      symbol,
				PathPrefix: strings.TrimSpace(args.PathPrefix),
				Limit:      10,
			})
			if serr == nil && ciSearch != nil && len(ciSearch.GetSymbols()) > 0 {
				var exactHit *corev1.CodeIntelSymbolHit
				ambiguous := false
				for _, h := range ciSearch.GetSymbols() {
					matched := false
					if caseSensitive {
						matched = h.GetName() == symbol
					} else {
						matched = strings.EqualFold(h.GetName(), symbol)
					}
					if !matched {
						continue
					}
					if exactHit == nil {
						exactHit = h
					} else if exactHit.GetSymbol() != h.GetSymbol() {
						ambiguous = true
						break
					}
				}
				if exactHit != nil && !ambiguous && exactHit.GetPath() != "" && exactHit.GetStartLine() > 0 && exactHit.GetStartCol() > 0 {
					resResp, rerr := ci.ResolveSymbol(b.ctx(ctx), &corev1.ResolveSymbolRequest{
						Slice:          s.Ref,
						CommitId:       commit,
						Path:           exactHit.GetPath(),
						Line:           exactHit.GetStartLine(),
						Col:            exactHit.GetStartCol(),
						SymbolHint:     symbol,
						ReferenceLimit: int32(maxResults),
					})
					if rerr == nil && resResp != nil && (resResp.GetPrecision() == "precise" || resResp.GetPrecision() == "precise_mapped") {
						out := map[string]any{
							"commit_id":        commit,
							"precision":        resResp.GetPrecision(),
							"symbol":           resResp.GetSymbol(),
							"display_name":     resResp.GetDisplayName(),
							"kind":             resResp.GetKind(),
							"case_sensitive":   caseSensitive,
							"definitions":      formatCodeIntelLocations(resResp.GetDefinitions()),
							"implementations":  formatCodeIntelLocations(resResp.GetImplementations()),
							"references":       formatCodeIntelLocations(resResp.GetReferences()),
							"total_references": resResp.GetTotalReferences(),
							"truncated":        int(resResp.GetTotalReferences()) > len(resResp.GetReferences()),
							"stats": map[string]any{
								"index_source":        "codeintel",
								"references_returned": len(resResp.GetReferences()),
								"max_results":         maxResults,
							},
						}
						if resResp.GetIndexedCommitId() != "" {
							out["indexed_commit_id"] = resResp.GetIndexedCommitId()
						}
						if resResp.GetIndexerName() != "" {
							out["indexer_name"] = resResp.GetIndexerName()
						}
						if resResp.GetIndexerVersion() != "" {
							out["indexer_version"] = resResp.GetIndexerVersion()
						}
						return out, nil
					}
				}
			}
		}
	}

	if b.canUseSymbolIndex(commit) {
		scopedRoots := intersectSliceRoots(s.Included, roots)
		rRes, err := b.deps.SymbolIndex.FindReferences(ctx, SymbolIndexRefOptions{
			CommitID:       commit,
			PathPrefixes:   scopedRoots,
			Symbol:         symbol,
			Kind:           kindFilter,
			CaseSensitive:  caseSensitive,
			MaxResults:     maxResults,
			IncludeIgnored: args.IncludeIgnored,
		})
		if err != nil {
			return nil, err
		}
		refsOut := formatReferencesOutput(rRes.References, commit)
		indexSource := rRes.IndexSource
		if indexSource == "" {
			indexSource = "derived"
		}
		out := map[string]any{
			"commit_id":      commit,
			"symbol":         symbol,
			"case_sensitive": caseSensitive,
			"references":     refsOut,
			"truncated":      rRes.Truncated,
			"stats": map[string]any{
				"index_source":        indexSource,
				"files_scanned":       rRes.FilesScanned,
				"files_skipped_large": rRes.FilesSkippedLarge,
				"references_returned": len(refsOut),
				"trees_visited":       rRes.TreesVisited,
				"trees_pruned":        rRes.TreesPruned,
				"max_results":         maxResults,
			},
		}
		if kindFilter != "" {
			out["kind"] = kindFilter
		}
		return out, nil
	}

	candidates, commit, treeTruncated, skippedLarge, skippedCap, fileCapHit, err := b.collectSymbolSourceFiles(ctx, s, commit, roots, maxFiles, args.IncludeIgnored)
	if err != nil {
		return nil, err
	}

	var matched []codesearch.Reference
	filesScanned := 0
	for start := 0; start < len(candidates); start += mcpSymbolsBatchSize {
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
			matched = append(matched, codesearch.FindSymbolReferencesInFile(ep, data, symbol, kindFilter, caseSensitive)...)
		}
	}

	sortMCPReferences(matched)
	resultsCapped := false
	if len(matched) > maxResults {
		matched = matched[:maxResults]
		resultsCapped = true
	}

	refsOut := formatReferencesOutput(matched, commit)
	out := map[string]any{
		"commit_id":      commit,
		"symbol":         symbol,
		"case_sensitive": caseSensitive,
		"references":     refsOut,
		"truncated":      resultsCapped || fileCapHit || treeTruncated,
		"stats": map[string]any{
			"index_source":        "live_scan",
			"files_scanned":       filesScanned,
			"files_skipped_large": skippedLarge,
			"files_skipped_cap":   skippedCap,
			"references_returned": len(refsOut),
			"max_files_scanned":   maxFiles,
			"max_results":         maxResults,
		},
	}
	if kindFilter != "" {
		out["kind"] = kindFilter
	}
	return out, nil
}

func (b *Backend) collectSymbolSourceFiles(
	ctx context.Context,
	s Slice,
	commit string,
	roots []string,
	maxFiles int,
	includeIgnored bool,
) (candidates []*corev1.TreeEntry, resolvedCommit string, treeTruncated bool, skippedLarge, skippedCap int, fileCapHit bool, err error) {
	seenFiles := make(map[string]struct{})
	var skipDir func(string) bool
	if !includeIgnored {
		skipDir = func(rel string) bool {
			return codesearch.IsDefaultIgnoredPath(rel)
		}
	}

	for _, root := range roots {
		walkRes, walkErr := b.walkTrees(ctx, s, commit, root, treeWalkOptions{
			maxDepth:        -1,
			maxDirs:         mcpSymbolsMaxDirs,
			skipDir:         skipDir,
			allowSingleFile: true,
		})
		if walkErr != nil {
			return nil, commit, false, 0, 0, false, walkErr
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
				if (!includeIgnored && codesearch.IsDefaultIgnoredPath(rel)) || !codesearch.SupportsSymbols(ep) {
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

	if len(candidates) > maxFiles {
		skippedCap = len(candidates) - maxFiles
		candidates = candidates[:maxFiles]
		fileCapHit = true
	}
	return candidates, commit, treeTruncated, skippedLarge, skippedCap, fileCapHit, nil
}

func formatReferencesOutput(refs []codesearch.Reference, commit string) []map[string]any {
	out := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		row := map[string]any{
			"name":      ref.Name,
			"kind":      ref.Kind,
			"path":      ref.Path,
			"line":      ref.Line,
			"commit_id": commit,
		}
		if ref.Column > 0 {
			row["column"] = ref.Column
		}
		if ref.Snippet != "" {
			row["snippet"] = ref.Snippet
		}
		if ref.Target != "" {
			row["target"] = ref.Target
		}
		out = append(out, row)
	}
	return out
}

func mcpReferenceKindOrder(kind string) int {
	switch kind {
	case codesearch.RefKindDeclaration:
		return 0
	case codesearch.RefKindImport:
		return 1
	default:
		return 2
	}
}

func sortMCPReferences(refs []codesearch.Reference) {
	sort.Slice(refs, func(i, j int) bool {
		ri, rj := mcpReferenceKindOrder(refs[i].Kind), mcpReferenceKindOrder(refs[j].Kind)
		if ri != rj {
			return ri < rj
		}
		if refs[i].Path != refs[j].Path {
			return refs[i].Path < refs[j].Path
		}
		if refs[i].Line != refs[j].Line {
			return refs[i].Line < refs[j].Line
		}
		if refs[i].Column != refs[j].Column {
			return refs[i].Column < refs[j].Column
		}
		return refs[i].Name < refs[j].Name
	})
}

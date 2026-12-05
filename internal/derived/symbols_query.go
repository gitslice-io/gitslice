package derived

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/codesearch"
	"gitslice.io/gitslice/internal/storage"
	"golang.org/x/sync/errgroup"
)

const (
	defaultSymbolQueryMaxResults = 50
	maxSymbolQueryMaxResults     = 500
	defaultRefQueryMaxResults    = 100
	maxRefQueryMaxResults        = 500
	queryPrefetchConcurrency     = 16
)

// SymbolQueryOptions configures a commit-exact symbol declaration query over
// derived per-tree symbol manifests.
type SymbolQueryOptions struct {
	CommitID       string
	PathPrefixes   []string
	Query          string
	Kind           string
	MaxResults     int
	IncludeIgnored bool
	// MaxColdDeriveDirs optionally bounds how many uncached/unpersisted
	// directories may be derived inline during this query (0 = unlimited).
	// Warm LRU and ObjectStore hits do not consume this budget.
	MaxColdDeriveDirs int
}

// SymbolQueryResult returns ranked commit-exact symbol declarations and index
// traversal/pruning telemetry.
type SymbolQueryResult struct {
	CommitID          string
	Symbols           []codesearch.Symbol
	Truncated         bool
	TreesVisited      int
	TreesPruned       int
	FilesScanned      int
	FilesSkippedLarge int
}

// ReferenceQueryOptions configures a commit-exact symbol reference/import/
// declaration query over derived per-tree symbol manifests.
type ReferenceQueryOptions struct {
	CommitID       string
	PathPrefixes   []string
	Symbol         string
	Kind           string
	CaseSensitive  bool
	MaxResults     int
	IncludeIgnored bool
	// MaxColdDeriveDirs optionally bounds how many uncached/unpersisted
	// directories may be derived inline during this query (0 = unlimited).
	// Warm LRU and ObjectStore hits do not consume this budget.
	MaxColdDeriveDirs int
}

// ReferenceQueryResult returns commit-exact symbol references and index
// traversal/pruning telemetry.
type ReferenceQueryResult struct {
	CommitID          string
	References        []codesearch.Reference
	Truncated         bool
	TreesVisited      int
	TreesPruned       int
	FilesScanned      int
	FilesSkippedLarge int
}

// GetSymbolManifest returns the SymbolTreeManifest for dirPath at commitID
// without deriving unrelated sibling accounts/subtrees.
func (m *Manager) GetSymbolManifest(ctx context.Context, commitID, dirPath string) (*SymbolTreeManifest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := normalizeDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	if _, err := ParseSHA256ID(commitID); err != nil {
		return nil, err
	}
	commit, err := m.commits.GetCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	if commit == nil {
		return nil, fmt.Errorf("%w: commit %s", storage.ErrNotFound, commitID)
	}
	return m.GetSymbolManifestAtTree(ctx, commit.GetRootTreeId(), p)
}

// GetSymbolManifestAtTree returns the SymbolTreeManifest for dirPath rooted at
// rootTreeID.
func (m *Manager) GetSymbolManifestAtTree(ctx context.Context, rootTreeID, dirPath string) (*SymbolTreeManifest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := normalizeDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	if rootTreeID == "" {
		rootTreeID = treestore.EmptyRootID()
	}
	if _, err := ParseSHA256ID(rootTreeID); err != nil {
		return nil, err
	}
	targetTreeID := rootTreeID
	if p != "/" {
		entry, err := m.trees.GetEntry(ctx, rootTreeID, p)
		if err != nil {
			if isNotFound(err) {
				return nil, fmt.Errorf("%w: %s", storage.ErrNotFound, p)
			}
			return nil, err
		}
		if entry.Kind != "directory" {
			return nil, fmt.Errorf("%w: %w: %s", storage.ErrInvalid, ErrNotDirectory, p)
		}
		targetTreeID = entry.TreeID
		if targetTreeID == "" {
			targetTreeID = treestore.EmptyRootID()
		}
	}
	val, err := m.DeriveOrGetTree(ctx, targetTreeID, SymbolsName)
	if err != nil {
		return nil, err
	}
	sm, ok := val.(*SymbolTreeManifest)
	if !ok || sm == nil {
		return nil, fmt.Errorf("derived: unexpected symbols tree artifact type %T", val)
	}
	return sm, nil
}

func (m *Manager) getSymbolManifestReadOnly(ctx context.Context, treeID string, budget *coldDeriveBudget) (*SymbolTreeManifest, error) {
	val, err := m.deriveOrGetTreeReadOnly(ctx, treeID, SymbolsName, budget)
	if err != nil {
		return nil, err
	}
	sm, ok := val.(*SymbolTreeManifest)
	if !ok || sm == nil {
		return nil, fmt.Errorf("derived: unexpected symbols tree artifact type %T", val)
	}
	return sm, nil
}

func (m *Manager) prefetchSymbolManifests(ctx context.Context, treeIDs []string, budget *coldDeriveBudget) ([]*SymbolTreeManifest, error) {
	if len(treeIDs) == 0 {
		return nil, nil
	}
	out := make([]*SymbolTreeManifest, len(treeIDs))
	if len(treeIDs) == 1 {
		sm, err := m.getSymbolManifestReadOnly(ctx, treeIDs[0], budget)
		if err != nil {
			return nil, err
		}
		out[0] = sm
		return out, nil
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(queryPrefetchConcurrency)
	for i, tid := range treeIDs {
		idx, id := i, tid
		g.Go(func() error {
			sm, err := m.getSymbolManifestReadOnly(gctx, id, budget)
			if err != nil {
				return err
			}
			out[idx] = sm
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

func fileNeedsBlobFallback(f *SymbolFileEntry, lowerSymbol string) bool {
	if !f.RefsTruncated {
		return false
	}
	if f.RefsCappedAtFileLimit {
		return true
	}
	// Legacy v1 manifests recorded only RefsTruncated without TruncatedSymbols.
	if len(f.TruncatedSymbols) == 0 {
		return true
	}
	idx := sort.SearchStrings(f.TruncatedSymbols, lowerSymbol)
	return idx < len(f.TruncatedSymbols) && f.TruncatedSymbols[idx] == lowerSymbol
}

// QuerySymbols searches commit-exact symbol declarations under opts.PathPrefixes
// using cached per-tree SymbolTreeManifests, pruning subtrees whose declaration
// Bloom filter, kind bitmask, or counts cannot match.
func (m *Manager) QuerySymbols(ctx context.Context, opts SymbolQueryOptions) (*SymbolQueryResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, ok := m.Deriver(SymbolsName); !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDeriver, SymbolsName)
	}
	if _, err := ParseSHA256ID(opts.CommitID); err != nil {
		return nil, err
	}
	kindFilter, ok := codesearch.NormalizeKind(opts.Kind)
	if !ok {
		return nil, fmt.Errorf("%w: invalid symbol kind %q", storage.ErrInvalid, opts.Kind)
	}
	kindBit := declKindBit(kindFilter)

	maxResults := opts.MaxResults
	if maxResults <= 0 {
		maxResults = defaultSymbolQueryMaxResults
	}
	if maxResults > maxSymbolQueryMaxResults {
		maxResults = maxSymbolQueryMaxResults
	}

	commit, err := m.commits.GetCommit(ctx, opts.CommitID)
	if err != nil {
		return nil, err
	}
	if commit == nil {
		return nil, fmt.Errorf("%w: commit %s", storage.ErrNotFound, opts.CommitID)
	}
	rootTreeID := commit.GetRootTreeId()
	if rootTreeID == "" {
		rootTreeID = treestore.EmptyRootID()
	}

	prefixes, err := normalizeQueryPrefixes(opts.PathPrefixes)
	if err != nil {
		return nil, err
	}

	query := strings.TrimSpace(opts.Query)
	lowerQuery := strings.ToLower(query)

	type scoredSymbol struct {
		sym  codesearch.Symbol
		rank int // 0 = exact, 1 = prefix, 2 = substring/all
	}
	var (
		matched      []scoredSymbol
		seenFiles    = make(map[string]struct{})
		res          = &SymbolQueryResult{CommitID: opts.CommitID}
		exactMatches int
		budget       *coldDeriveBudget
	)
	if opts.MaxColdDeriveDirs > 0 {
		budget = &coldDeriveBudget{}
		budget.remaining.Store(int64(opts.MaxColdDeriveDirs))
	}

	matchFileSymbols := func(filePath string, decls []SymbolDecl) {
		for _, sym := range decls {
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
			matched = append(matched, scoredSymbol{
				sym: codesearch.Symbol{
					Name:      sym.Name,
					Kind:      sym.Kind,
					Path:      filePath,
					Line:      sym.Line,
					Signature: sym.Signature,
					Receiver:  sym.Receiver,
				},
				rank: rank,
			})
		}
	}

	var walkTree func(manifest *SymbolTreeManifest, dirPath string, depth int) error
	walkTree = func(manifest *SymbolTreeManifest, dirPath string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > defaultMaxTreeDepth {
			return fmt.Errorf("%w: symbol query depth %d at %s", ErrMaxDepthExceeded, depth, dirPath)
		}
		if query == "" && len(matched) >= maxResults {
			res.Truncated = true
			return nil
		}
		if query != "" && exactMatches >= maxResults {
			res.Truncated = true
			return nil
		}

		res.TreesVisited++

		// Zero-false-negative subtree pruning when not traversing ignored subdirs.
		if !opts.IncludeIgnored {
			if manifest.TotalSymbols == 0 ||
				(kindBit != 0 && (manifest.DeclKinds&kindBit) == 0) ||
				(len(lowerQuery) >= 3 && !bloomMayContainTrigrams(manifest.DeclBloom, lowerQuery)) {
				res.TreesPruned++
				return nil
			}
		}

		// Inspect direct files in this directory.
		for i := range manifest.Files {
			f := &manifest.Files[i]
			fp := joinRepoPath(dirPath, f.Name)
			if _, seen := seenFiles[fp]; seen {
				continue
			}
			seenFiles[fp] = struct{}{}
			res.FilesScanned++
			matchFileSymbols(fp, f.Symbols)
		}

		// Collect unpruned child subdirectories and prefetch in bounded parallel.
		type childTarget struct {
			treeID string
			path   string
		}
		var children []childTarget
		for i := range manifest.Subdirs {
			sub := &manifest.Subdirs[i]
			if sub.Ignored && !opts.IncludeIgnored {
				res.TreesPruned++
				continue
			}
			if !sub.Ignored {
				if sub.TotalSymbols == 0 || (kindBit != 0 && (sub.DeclKinds&kindBit) == 0) {
					res.TreesPruned++
					continue
				}
			}
			children = append(children, childTarget{
				treeID: sub.TreeID,
				path:   joinRepoPath(dirPath, sub.Name),
			})
		}
		if len(children) == 0 {
			return nil
		}
		childIDs := make([]string, len(children))
		for i, c := range children {
			childIDs[i] = c.treeID
		}
		childManifests, err := m.prefetchSymbolManifests(ctx, childIDs, budget)
		if err != nil {
			if errors.Is(err, ErrColdDeriveBudgetExceeded) {
				res.Truncated = true
				return nil
			}
			return err
		}
		for i, cm := range childManifests {
			if err := walkTree(cm, children[i].path, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	for _, prefix := range prefixes {
		if prefix == "/" {
			sm, err := m.getSymbolManifestReadOnly(ctx, rootTreeID, budget)
			if err != nil {
				if errors.Is(err, ErrColdDeriveBudgetExceeded) {
					res.Truncated = true
					break
				}
				return nil, err
			}
			res.FilesSkippedLarge += sm.FilesSkippedLarge
			if err := walkTree(sm, "/", 0); err != nil {
				return nil, err
			}
			continue
		}

		entry, err := m.trees.GetEntry(ctx, rootTreeID, prefix)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, err
		}
		if entry.Kind == "directory" {
			targetTreeID := entry.TreeID
			if targetTreeID == "" {
				targetTreeID = treestore.EmptyRootID()
			}
			sm, err := m.getSymbolManifestReadOnly(ctx, targetTreeID, budget)
			if err != nil {
				if errors.Is(err, ErrColdDeriveBudgetExceeded) {
					res.Truncated = true
					break
				}
				return nil, err
			}
			res.FilesSkippedLarge += sm.FilesSkippedLarge
			if err := walkTree(sm, prefix, 0); err != nil {
				return nil, err
			}
			continue
		}

		// Single-file target: read and parse just this file without deriving parent dirs.
		if entry.Kind == "file" {
			if _, seen := seenFiles[prefix]; seen {
				continue
			}
			if !codesearch.SupportsSymbols(prefix) {
				continue
			}
			seenFiles[prefix] = struct{}{}
			if entry.Size > maxSymbolFileBytes {
				res.FilesSkippedLarge++
				continue
			}
			data, found, tooLarge, err := readBlobBounded(ctx, m.objects, entry.ContentHash, maxSymbolFileBytes)
			if err != nil {
				return nil, err
			}
			if tooLarge {
				res.FilesSkippedLarge++
				continue
			}
			if !found || isBinaryBytes(data) {
				continue
			}
			res.FilesScanned++
			syms := codesearch.ExtractSymbols(prefix, data)
			decls := make([]SymbolDecl, len(syms))
			for i, s := range syms {
				decls[i] = SymbolDecl{
					Name:      s.Name,
					Kind:      s.Kind,
					Line:      s.Line,
					Signature: s.Signature,
					Receiver:  s.Receiver,
				}
			}
			matchFileSymbols(prefix, decls)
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

	if len(matched) > maxResults {
		matched = matched[:maxResults]
		res.Truncated = true
	}

	res.Symbols = make([]codesearch.Symbol, len(matched))
	for i, item := range matched {
		res.Symbols[i] = item.sym
	}
	return res, nil
}

// FindReferences finds commit-exact declarations, imports, and references of
// opts.Symbol under opts.PathPrefixes using cached per-tree SymbolTreeManifests,
// pruning subtrees whose RefBloom cannot contain the symbol (unless a file in
// that subtree hit the per-file reference cap, in which case its blob is read
// on demand for 100% recall).
func (m *Manager) FindReferences(ctx context.Context, opts ReferenceQueryOptions) (*ReferenceQueryResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, ok := m.Deriver(SymbolsName); !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDeriver, SymbolsName)
	}
	if _, err := ParseSHA256ID(opts.CommitID); err != nil {
		return nil, err
	}
	symbol := strings.TrimSpace(opts.Symbol)
	if symbol == "" {
		return nil, fmt.Errorf("%w: symbol name is required", storage.ErrInvalid)
	}
	kindFilter, ok := codesearch.NormalizeReferenceKind(opts.Kind)
	if !ok {
		return nil, fmt.Errorf("%w: invalid reference kind %q", storage.ErrInvalid, opts.Kind)
	}

	maxResults := opts.MaxResults
	if maxResults <= 0 {
		maxResults = defaultRefQueryMaxResults
	}
	if maxResults > maxRefQueryMaxResults {
		maxResults = maxRefQueryMaxResults
	}

	commit, err := m.commits.GetCommit(ctx, opts.CommitID)
	if err != nil {
		return nil, err
	}
	if commit == nil {
		return nil, fmt.Errorf("%w: commit %s", storage.ErrNotFound, opts.CommitID)
	}
	rootTreeID := commit.GetRootTreeId()
	if rootTreeID == "" {
		rootTreeID = treestore.EmptyRootID()
	}

	prefixes, err := normalizeQueryPrefixes(opts.PathPrefixes)
	if err != nil {
		return nil, err
	}

	lowerSymbol := strings.ToLower(symbol)
	var (
		declRefs  []codesearch.Reference
		impRefs   []codesearch.Reference
		useRefs   []codesearch.Reference
		seenFiles = make(map[string]struct{})
		res       = &ReferenceQueryResult{CommitID: opts.CommitID}
		budget    *coldDeriveBudget
	)
	if opts.MaxColdDeriveDirs > 0 {
		budget = &coldDeriveBudget{}
		budget.remaining.Store(int64(opts.MaxColdDeriveDirs))
	}

	// Cap accumulated reference-kind occurrences to bound memory on high-frequency
	// identifiers while still collecting declarations and imports deterministically.
	refsSatisfied := func() bool {
		switch kindFilter {
		case codesearch.RefKindDeclaration:
			return len(declRefs) >= maxResults
		case codesearch.RefKindImport:
			return len(impRefs) >= maxResults
		case codesearch.RefKindReference:
			return len(useRefs) >= maxResults
		default:
			return len(declRefs) >= maxResults
		}
	}

	needMoreUses := func() bool {
		return (kindFilter == "" || kindFilter == codesearch.RefKindReference) && len(useRefs) < maxResults
	}

	matchFileEntry := func(fp string, f *SymbolFileEntry) error {
		// Only re-read the raw blob if we still need reference occurrences AND
		// this file either hit the per-file cap or capped this specific symbol.
		if needMoreUses() && fileNeedsBlobFallback(f, lowerSymbol) && f.ContentHash != "" {
			data, found, tooLarge, err := readBlobBounded(ctx, m.objects, f.ContentHash, maxSymbolFileBytes)
			if err != nil {
				return err
			}
			if found && !tooLarge && !isBinaryBytes(data) {
				for _, r := range codesearch.FindSymbolReferencesInFile(fp, data, symbol, kindFilter, opts.CaseSensitive) {
					switch r.Kind {
					case codesearch.RefKindDeclaration:
						declRefs = append(declRefs, r)
					case codesearch.RefKindImport:
						if len(impRefs) < maxResults {
							impRefs = append(impRefs, r)
						} else {
							res.Truncated = true
						}
					default:
						if len(useRefs) < maxResults {
							useRefs = append(useRefs, r)
						} else {
							res.Truncated = true
						}
					}
				}
				return nil
			}
		}

		if kindFilter == "" || kindFilter == codesearch.RefKindDeclaration {
			for _, sym := range f.Symbols {
				if codesearch.MatchesSymbolName(sym.Name, symbol, opts.CaseSensitive) {
					declRefs = append(declRefs, codesearch.Reference{
						Name:    sym.Name,
						Kind:    codesearch.RefKindDeclaration,
						Path:    fp,
						Line:    sym.Line,
						Snippet: sym.Signature,
					})
				}
			}
		}
		if kindFilter == "" || kindFilter == codesearch.RefKindImport {
			for _, imp := range f.Imports {
				if codesearch.MatchesImportName(imp.Name, imp.Target, symbol, opts.CaseSensitive) {
					if len(impRefs) < maxResults {
						impRefs = append(impRefs, codesearch.Reference{
							Name:    imp.Name,
							Kind:    codesearch.RefKindImport,
							Path:    fp,
							Line:    imp.Line,
							Column:  imp.Column,
							Snippet: imp.Snippet,
							Target:  imp.Target,
						})
					} else {
						res.Truncated = true
					}
				}
			}
		}
		if needMoreUses() {
			for _, ref := range f.References {
				if codesearch.MatchesSymbolName(ref.Name, symbol, opts.CaseSensitive) {
					if len(useRefs) < maxResults {
						useRefs = append(useRefs, codesearch.Reference{
							Name:    ref.Name,
							Kind:    codesearch.RefKindReference,
							Path:    fp,
							Line:    ref.Line,
							Column:  ref.Column,
							Snippet: ref.Snippet,
						})
					} else {
						res.Truncated = true
						break
					}
				}
			}
		}
		return nil
	}

	var walkTree func(manifest *SymbolTreeManifest, dirPath string, depth int) error
	walkTree = func(manifest *SymbolTreeManifest, dirPath string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > defaultMaxTreeDepth {
			return fmt.Errorf("%w: reference query depth %d at %s", ErrMaxDepthExceeded, depth, dirPath)
		}
		if refsSatisfied() {
			res.Truncated = true
			return nil
		}

		res.TreesVisited++

		if !opts.IncludeIgnored {
			if manifest.TotalFiles == 0 {
				res.TreesPruned++
				return nil
			}
			bloomDisabled := manifest.HasFileCappedRefs || (!manifest.BloomComplete && manifest.HasTruncatedRefs)
			if !bloomDisabled && !bloomMayContainToken(manifest.RefBloom, lowerSymbol) {
				res.TreesPruned++
				return nil
			}
		}

		for i := range manifest.Files {
			f := &manifest.Files[i]
			fp := joinRepoPath(dirPath, f.Name)
			if _, seen := seenFiles[fp]; seen {
				continue
			}
			seenFiles[fp] = struct{}{}
			res.FilesScanned++
			if err := matchFileEntry(fp, f); err != nil {
				return err
			}
		}

		type childTarget struct {
			treeID string
			path   string
		}
		var children []childTarget
		for i := range manifest.Subdirs {
			sub := &manifest.Subdirs[i]
			if sub.Ignored && !opts.IncludeIgnored {
				res.TreesPruned++
				continue
			}
			if !sub.Ignored && sub.TotalFiles == 0 {
				res.TreesPruned++
				continue
			}
			children = append(children, childTarget{
				treeID: sub.TreeID,
				path:   joinRepoPath(dirPath, sub.Name),
			})
		}
		if len(children) == 0 {
			return nil
		}
		childIDs := make([]string, len(children))
		for i, c := range children {
			childIDs[i] = c.treeID
		}
		childManifests, err := m.prefetchSymbolManifests(ctx, childIDs, budget)
		if err != nil {
			if errors.Is(err, ErrColdDeriveBudgetExceeded) {
				res.Truncated = true
				return nil
			}
			return err
		}
		for i, cm := range childManifests {
			if err := walkTree(cm, children[i].path, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	for _, prefix := range prefixes {
		if prefix == "/" {
			sm, err := m.getSymbolManifestReadOnly(ctx, rootTreeID, budget)
			if err != nil {
				if errors.Is(err, ErrColdDeriveBudgetExceeded) {
					res.Truncated = true
					break
				}
				return nil, err
			}
			res.FilesSkippedLarge += sm.FilesSkippedLarge
			if err := walkTree(sm, "/", 0); err != nil {
				return nil, err
			}
			continue
		}

		entry, err := m.trees.GetEntry(ctx, rootTreeID, prefix)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, err
		}
		if entry.Kind == "directory" {
			targetTreeID := entry.TreeID
			if targetTreeID == "" {
				targetTreeID = treestore.EmptyRootID()
			}
			sm, err := m.getSymbolManifestReadOnly(ctx, targetTreeID, budget)
			if err != nil {
				if errors.Is(err, ErrColdDeriveBudgetExceeded) {
					res.Truncated = true
					break
				}
				return nil, err
			}
			res.FilesSkippedLarge += sm.FilesSkippedLarge
			if err := walkTree(sm, prefix, 0); err != nil {
				return nil, err
			}
			continue
		}

		if entry.Kind == "file" {
			if _, seen := seenFiles[prefix]; seen {
				continue
			}
			if !codesearch.SupportsSymbols(prefix) {
				continue
			}
			seenFiles[prefix] = struct{}{}
			if entry.Size > maxSymbolFileBytes {
				res.FilesSkippedLarge++
				continue
			}
			data, found, tooLarge, err := readBlobBounded(ctx, m.objects, entry.ContentHash, maxSymbolFileBytes)
			if err != nil {
				return nil, err
			}
			if tooLarge {
				res.FilesSkippedLarge++
				continue
			}
			if !found || isBinaryBytes(data) {
				continue
			}
			res.FilesScanned++
			for _, r := range codesearch.FindSymbolReferencesInFile(prefix, data, symbol, kindFilter, opts.CaseSensitive) {
				switch r.Kind {
				case codesearch.RefKindDeclaration:
					declRefs = append(declRefs, r)
				case codesearch.RefKindImport:
					impRefs = append(impRefs, r)
				default:
					useRefs = append(useRefs, r)
				}
			}
		}
	}

	refs := make([]codesearch.Reference, 0, len(declRefs)+len(impRefs)+len(useRefs))
	refs = append(refs, declRefs...)
	refs = append(refs, impRefs...)
	refs = append(refs, useRefs...)
	sortQueryReferences(refs)
	if len(refs) > maxResults {
		refs = refs[:maxResults]
		res.Truncated = true
	}
	res.References = refs
	return res, nil
}

func normalizeQueryPrefixes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{"/"}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm, err := normalizeDirPath(p)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	sort.Strings(out)
	return out, nil
}

func joinRepoPath(dirPath, name string) string {
	if dirPath == "" || dirPath == "/" {
		return "/" + strings.TrimPrefix(name, "/")
	}
	return path.Join(dirPath, name)
}

func referenceKindOrder(kind string) int {
	switch kind {
	case codesearch.RefKindDeclaration:
		return 0
	case codesearch.RefKindImport:
		return 1
	default:
		return 2
	}
}

func sortQueryReferences(refs []codesearch.Reference) {
	sort.Slice(refs, func(i, j int) bool {
		ri, rj := referenceKindOrder(refs[i].Kind), referenceKindOrder(refs[j].Kind)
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

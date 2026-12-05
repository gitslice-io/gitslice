package derived

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/codesearch"
	"gitslice.io/gitslice/internal/storage"
)

const (
	defaultSymbolQueryMaxResults = 50
	maxSymbolQueryMaxResults     = 500
	defaultRefQueryMaxResults    = 100
	maxRefQueryMaxResults        = 500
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
	)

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

	var walkTree func(treeID, dirPath string, depth int) error
	walkTree = func(treeID, dirPath string, depth int) error {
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

		val, err := m.DeriveOrGetTree(ctx, treeID, SymbolsName)
		if err != nil {
			return err
		}
		manifest, ok := val.(*SymbolTreeManifest)
		if !ok || manifest == nil {
			return fmt.Errorf("derived: unexpected symbols tree artifact type %T", val)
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

		// Descend into child subdirectories, pruning before loading when possible.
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
			childPath := joinRepoPath(dirPath, sub.Name)
			if err := walkTree(sub.TreeID, childPath, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	for _, prefix := range prefixes {
		if prefix == "/" {
			manifestVal, err := m.DeriveOrGetTree(ctx, rootTreeID, SymbolsName)
			if err != nil {
				return nil, err
			}
			if sm, ok := manifestVal.(*SymbolTreeManifest); ok && sm != nil {
				res.FilesSkippedLarge += sm.FilesSkippedLarge
			}
			if err := walkTree(rootTreeID, "/", 0); err != nil {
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
			manifestVal, err := m.DeriveOrGetTree(ctx, targetTreeID, SymbolsName)
			if err != nil {
				return nil, err
			}
			if sm, ok := manifestVal.(*SymbolTreeManifest); ok && sm != nil {
				res.FilesSkippedLarge += sm.FilesSkippedLarge
			}
			if err := walkTree(targetTreeID, prefix, 0); err != nil {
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
		refs      []codesearch.Reference
		seenFiles = make(map[string]struct{})
		res       = &ReferenceQueryResult{CommitID: opts.CommitID}
	)

	matchFileEntry := func(fp string, f *SymbolFileEntry) error {
		// If this file hit the bounded per-file reference cap during indexing
		// and we're querying references, rescan the blob on demand for 100% recall.
		if f.RefsTruncated && (kindFilter == "" || kindFilter == codesearch.RefKindReference) && f.ContentHash != "" {
			data, found, tooLarge, err := readBlobBounded(ctx, m.objects, f.ContentHash, maxSymbolFileBytes)
			if err != nil {
				return err
			}
			if found && !tooLarge && !isBinaryBytes(data) {
				refs = append(refs, codesearch.FindSymbolReferencesInFile(fp, data, symbol, kindFilter, opts.CaseSensitive)...)
				return nil
			}
		}

		if kindFilter == "" || kindFilter == codesearch.RefKindDeclaration {
			for _, sym := range f.Symbols {
				if codesearch.MatchesSymbolName(sym.Name, symbol, opts.CaseSensitive) {
					refs = append(refs, codesearch.Reference{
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
					refs = append(refs, codesearch.Reference{
						Name:    imp.Name,
						Kind:    codesearch.RefKindImport,
						Path:    fp,
						Line:    imp.Line,
						Column:  imp.Column,
						Snippet: imp.Snippet,
						Target:  imp.Target,
					})
				}
			}
		}
		if kindFilter == "" || kindFilter == codesearch.RefKindReference {
			for _, ref := range f.References {
				if codesearch.MatchesSymbolName(ref.Name, symbol, opts.CaseSensitive) {
					refs = append(refs, codesearch.Reference{
						Name:    ref.Name,
						Kind:    codesearch.RefKindReference,
						Path:    fp,
						Line:    ref.Line,
						Column:  ref.Column,
						Snippet: ref.Snippet,
					})
				}
			}
		}
		return nil
	}

	var walkTree func(treeID, dirPath string, depth int) error
	walkTree = func(treeID, dirPath string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > defaultMaxTreeDepth {
			return fmt.Errorf("%w: reference query depth %d at %s", ErrMaxDepthExceeded, depth, dirPath)
		}

		val, err := m.DeriveOrGetTree(ctx, treeID, SymbolsName)
		if err != nil {
			return err
		}
		manifest, ok := val.(*SymbolTreeManifest)
		if !ok || manifest == nil {
			return fmt.Errorf("derived: unexpected symbols tree artifact type %T", val)
		}
		res.TreesVisited++

		if !opts.IncludeIgnored {
			if manifest.TotalFiles == 0 {
				res.TreesPruned++
				return nil
			}
			if !manifest.HasTruncatedRefs && !bloomMayContainToken(manifest.RefBloom, lowerSymbol) {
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
			childPath := joinRepoPath(dirPath, sub.Name)
			if err := walkTree(sub.TreeID, childPath, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	for _, prefix := range prefixes {
		if prefix == "/" {
			manifestVal, err := m.DeriveOrGetTree(ctx, rootTreeID, SymbolsName)
			if err != nil {
				return nil, err
			}
			if sm, ok := manifestVal.(*SymbolTreeManifest); ok && sm != nil {
				res.FilesSkippedLarge += sm.FilesSkippedLarge
			}
			if err := walkTree(rootTreeID, "/", 0); err != nil {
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
			manifestVal, err := m.DeriveOrGetTree(ctx, targetTreeID, SymbolsName)
			if err != nil {
				return nil, err
			}
			if sm, ok := manifestVal.(*SymbolTreeManifest); ok && sm != nil {
				res.FilesSkippedLarge += sm.FilesSkippedLarge
			}
			if err := walkTree(targetTreeID, prefix, 0); err != nil {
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
			refs = append(refs, codesearch.FindSymbolReferencesInFile(prefix, data, symbol, kindFilter, opts.CaseSensitive)...)
		}
	}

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

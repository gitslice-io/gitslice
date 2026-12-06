package derived

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
)

const (
	// SymbolsName is the registered deriver name for commit-exact per-tree
	// symbol declarations, imports, and identifier reference indexes.
	SymbolsName = "symbols"
	// SymbolsVersion is the current schema version for symbols artifacts.
	SymbolsVersion = 1

	// maxSymbolFileBytes skips huge generated/vendored blobs during indexing.
	maxSymbolFileBytes = 1 << 20 // 1 MiB

	// symbolBloomBytes is the fixed byte size (4096 bits) of per-directory
	// declaration and reference Bloom filters. Sparse filters compress to a
	// handful of bytes under zstd while enabling zero-false-negative pruning.
	symbolBloomBytes = 512
	symbolBloomBits  = symbolBloomBytes * 8
	symbolBloomK     = 3
)

// Declaration kind bitmask flags aggregated upward from child directories.
const (
	declKindFunction uint16 = 1 << iota
	declKindMethod
	declKindType
	declKindStruct
	declKindInterface
	declKindClass
	declKindConst
)

// SymbolDecl is a compact per-file symbol declaration stored inside a
// SymbolTreeManifest.
type SymbolDecl struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Line      int    `json:"line"`
	Signature string `json:"signature"`
	Receiver  string `json:"receiver,omitempty"`
}

// SymbolImport is a compact per-file import/include/use entry stored inside a
// SymbolTreeManifest.
type SymbolImport struct {
	Name    string `json:"name"`
	Target  string `json:"target"`
	Line    int    `json:"line"`
	Column  int    `json:"column,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

// SymbolRef is a compact per-file identifier reference occurrence stored inside
// a SymbolTreeManifest.
type SymbolRef struct {
	Name    string `json:"name"`
	Line    int    `json:"line"`
	Column  int    `json:"column,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

// SymbolFileEntry stores the extracted declarations, imports, and bounded
// references for a single direct child source file in a directory.
type SymbolFileEntry struct {
	Name                  string         `json:"name"`
	Language              string         `json:"language,omitempty"`
	ContentHash           string         `json:"content_hash,omitempty"`
	Symbols               []SymbolDecl   `json:"symbols,omitempty"`
	Imports               []SymbolImport `json:"imports,omitempty"`
	References            []SymbolRef    `json:"references,omitempty"`
	RefsTruncated         bool           `json:"refs_truncated,omitempty"`
	RefsCappedAtFileLimit bool           `json:"refs_capped_at_file_limit,omitempty"`
	TruncatedSymbols      []string       `json:"truncated_symbols,omitempty"`
}

// SymbolSubdir summarizes a direct child directory so queries can prune empty,
// ignored, or kind-mismatched subtrees before loading child manifests.
type SymbolSubdir struct {
	Name              string `json:"name"`
	TreeID            string `json:"tree_id"`
	Ignored           bool   `json:"ignored,omitempty"`
	TotalFiles        int    `json:"total_files,omitempty"`
	TotalSymbols      int    `json:"total_symbols,omitempty"`
	FilesSkippedLarge int    `json:"files_skipped_large,omitempty"`
	DeclKinds         uint16 `json:"decl_kinds,omitempty"`
	HasTruncatedRefs  bool   `json:"has_truncated_refs,omitempty"`
	HasFileCappedRefs bool   `json:"has_file_capped_refs,omitempty"`
}

// SymbolTreeManifest is the per-tree_id derived symbol & reference index.
// Because it is keyed purely by Merkle tree_id, unchanged subtrees across
// commits are reused in O(changed directories) with zero stale state.
type SymbolTreeManifest struct {
	TreeID            string            `json:"tree_id"`
	Files             []SymbolFileEntry `json:"files,omitempty"`
	Subdirs           []SymbolSubdir    `json:"subdirs,omitempty"`
	TotalFiles        int               `json:"total_files,omitempty"`
	TotalSymbols      int               `json:"total_symbols,omitempty"`
	FilesSkippedLarge int               `json:"files_skipped_large,omitempty"`
	DeclKinds         uint16            `json:"decl_kinds,omitempty"`
	HasTruncatedRefs  bool              `json:"has_truncated_refs,omitempty"`
	HasFileCappedRefs bool              `json:"has_file_capped_refs,omitempty"`
	BloomComplete     bool              `json:"bloom_complete,omitempty"`
	DeclBloom         []byte            `json:"decl_bloom,omitempty"`
	RefBloom          []byte            `json:"ref_bloom,omitempty"`
}

// SymbolCommitSummary holds compact root-level counts for a SymbolCommit.
type SymbolCommitSummary struct {
	TotalFiles        int    `json:"total_files,omitempty"`
	TotalSymbols      int    `json:"total_symbols,omitempty"`
	FilesSkippedLarge int    `json:"files_skipped_large,omitempty"`
	DeclKinds         uint16 `json:"decl_kinds,omitempty"`
}

// SymbolCommit is the commit-level derived artifact for "symbols" v1.
type SymbolCommit struct {
	CommitID   string              `json:"commit_id"`
	RootTreeID string              `json:"root_tree_id"`
	Root       SymbolCommitSummary `json:"root"`
}

// SymbolsDeriver derives per-tree_id symbol and reference manifests
// incrementally by reusing unchanged content-addressed subtrees.
type SymbolsDeriver struct{}

// NewSymbolsDeriver constructs a v1 symbols deriver.
func NewSymbolsDeriver() *SymbolsDeriver {
	return &SymbolsDeriver{}
}

func (d *SymbolsDeriver) Name() string { return SymbolsName }
func (d *SymbolsDeriver) Version() int { return SymbolsVersion }

// Derive computes the SymbolCommit for commit, reusing an already-derived
// parent commit if the root tree is identical, and otherwise deriving
// incrementally via content-addressed subtree reuse.
func (d *SymbolsDeriver) Derive(ctx context.Context, env *Env, commit *corev1.Commit) (any, error) {
	rootTreeID := commit.GetRootTreeId()
	if rootTreeID == "" {
		rootTreeID = treestore.EmptyRootID()
	}
	for _, parentID := range commit.GetParentIds() {
		if parentVal, ok, err := env.ParentArtifact(ctx, parentID); err == nil && ok {
			if parentSC, valid := parentVal.(*SymbolCommit); valid && parentSC.RootTreeID == rootTreeID {
				return &SymbolCommit{
					CommitID:   commit.GetId(),
					RootTreeID: rootTreeID,
					Root:       parentSC.Root,
				}, nil
			}
		}
	}

	rootVal, err := env.DeriveTree(ctx, d, rootTreeID)
	if err != nil {
		return nil, err
	}
	rootManifest, ok := rootVal.(*SymbolTreeManifest)
	if !ok {
		return nil, fmt.Errorf("derived: unexpected symbols tree artifact type %T", rootVal)
	}
	return &SymbolCommit{
		CommitID:   commit.GetId(),
		RootTreeID: rootTreeID,
		Root: SymbolCommitSummary{
			TotalFiles:        rootManifest.TotalFiles,
			TotalSymbols:      rootManifest.TotalSymbols,
			FilesSkippedLarge: rootManifest.FilesSkippedLarge,
			DeclKinds:         rootManifest.DeclKinds,
		},
	}, nil
}

// DeriveTree computes the SymbolTreeManifest for a single Merkle tree node,
// reusing unchanged child subtrees in O(changed directories) and skipping
// default-ignored directories (e.g. node_modules, vendor) unless queried
// explicitly.
func (d *SymbolsDeriver) DeriveTree(ctx context.Context, env *Env, treeID string) (any, error) {
	if treeID == "" {
		treeID = treestore.EmptyRootID()
	}
	entries, err := env.Trees().ListDirectory(ctx, treeID, "/")
	if err != nil {
		return nil, err
	}
	sortTreeEntriesByName(entries)

	var (
		activeDirIndices []int
		fileIndices      []int
	)
	for i := range entries {
		e := &entries[i]
		if e.Kind == "directory" {
			if !codesearch.IsDefaultIgnoredDir(e.Name) {
				activeDirIndices = append(activeDirIndices, i)
			}
			continue
		}
		if e.Kind == "file" && isIndexableSymbolFile(e.Name) {
			fileIndices = append(fileIndices, i)
		}
	}

	childManifests := make([]*SymbolTreeManifest, len(entries))
	if len(activeDirIndices) == 1 {
		idx := activeDirIndices[0]
		childTreeID := entries[idx].TreeID
		if childTreeID == "" {
			childTreeID = treestore.EmptyRootID()
		}
		val, err := env.DeriveTree(ctx, d, childTreeID)
		if err != nil {
			return nil, err
		}
		cm, ok := val.(*SymbolTreeManifest)
		if !ok {
			return nil, fmt.Errorf("derived: unexpected child symbol manifest type %T", val)
		}
		childManifests[idx] = cm
	} else if len(activeDirIndices) > 1 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(childDeriveConcurrency)
		for _, idx := range activeDirIndices {
			i := idx
			childTreeID := entries[i].TreeID
			if childTreeID == "" {
				childTreeID = treestore.EmptyRootID()
			}
			g.Go(func() error {
				val, err := env.DeriveTree(gctx, d, childTreeID)
				if err != nil {
					return err
				}
				cm, ok := val.(*SymbolTreeManifest)
				if !ok {
					return fmt.Errorf("derived: unexpected child symbol manifest type %T", val)
				}
				childManifests[i] = cm
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}

	fileResults := make([]symbolFileResult, len(entries))
	if len(fileIndices) == 1 {
		idx := fileIndices[0]
		res, err := deriveSymbolFile(ctx, env, &entries[idx])
		if err != nil {
			return nil, err
		}
		fileResults[idx] = res
	} else if len(fileIndices) > 1 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(childDeriveConcurrency)
		for _, idx := range fileIndices {
			i := idx
			e := entries[i]
			g.Go(func() error {
				res, err := deriveSymbolFile(gctx, env, &e)
				if err != nil {
					return err
				}
				fileResults[i] = res
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}

	manifest := &SymbolTreeManifest{
		TreeID:        treeID,
		BloomComplete: true,
	}
	var declBloom, refBloom []byte

	for i := range entries {
		e := &entries[i]
		if e.Kind == "directory" {
			childTreeID := e.TreeID
			if childTreeID == "" {
				childTreeID = treestore.EmptyRootID()
			}
			if codesearch.IsDefaultIgnoredDir(e.Name) {
				manifest.Subdirs = append(manifest.Subdirs, SymbolSubdir{
					Name:    e.Name,
					TreeID:  childTreeID,
					Ignored: true,
				})
				continue
			}
			cm := childManifests[i]
			manifest.Subdirs = append(manifest.Subdirs, SymbolSubdir{
				Name:              e.Name,
				TreeID:            childTreeID,
				TotalFiles:        cm.TotalFiles,
				TotalSymbols:      cm.TotalSymbols,
				FilesSkippedLarge: cm.FilesSkippedLarge,
				DeclKinds:         cm.DeclKinds,
				HasTruncatedRefs:  cm.HasTruncatedRefs,
				HasFileCappedRefs: cm.HasFileCappedRefs,
			})
			manifest.TotalFiles += cm.TotalFiles
			manifest.TotalSymbols += cm.TotalSymbols
			manifest.FilesSkippedLarge += cm.FilesSkippedLarge
			manifest.DeclKinds |= cm.DeclKinds
			if cm.HasTruncatedRefs {
				manifest.HasTruncatedRefs = true
			}
			if cm.HasFileCappedRefs {
				manifest.HasFileCappedRefs = true
			}
			if !cm.BloomComplete {
				manifest.BloomComplete = false
			}
			declBloom = bloomOr(declBloom, cm.DeclBloom)
			refBloom = bloomOr(refBloom, cm.RefBloom)
			continue
		}

		res := fileResults[i]
		if res.skippedHigh {
			manifest.FilesSkippedLarge++
			continue
		}
		if !res.indexed {
			continue
		}
		fe := res.entry
		manifest.Files = append(manifest.Files, fe)
		manifest.TotalFiles++
		manifest.TotalSymbols += len(fe.Symbols)
		if fe.RefsTruncated {
			manifest.HasTruncatedRefs = true
		}
		if fe.RefsCappedAtFileLimit {
			manifest.HasFileCappedRefs = true
		}
		for _, sym := range fe.Symbols {
			manifest.DeclKinds |= declKindBit(sym.Kind)
			declBloom = bloomAddTrigrams(declBloom, sym.Name)
			refBloom = bloomAddToken(refBloom, sym.Name)
		}
		for _, imp := range fe.Imports {
			if imp.Name != "" {
				refBloom = bloomAddToken(refBloom, imp.Name)
			}
			if imp.Target != "" {
				refBloom = bloomAddToken(refBloom, imp.Target)
				if base := codesearch.ImportTargetBaseName(imp.Target); base != "" {
					refBloom = bloomAddToken(refBloom, base)
				}
			}
		}
		for _, ref := range fe.References {
			refBloom = bloomAddToken(refBloom, ref.Name)
		}
	}

	manifest.DeclBloom = declBloom
	manifest.RefBloom = refBloom
	return manifest, nil
}

type symbolFileResult struct {
	entry       SymbolFileEntry
	indexed     bool
	skippedHigh bool
}

func isIndexableSymbolFile(name string) bool {
	return codesearch.SupportsSymbols(name) &&
		!codesearch.IsDefaultIgnoredFile(name) &&
		!codesearch.IsLikelyBinaryPath(name)
}

func symbolFileExt(name string) string {
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 {
		return ""
	}
	return strings.ToLower(name[dot:])
}

func deriveSymbolFile(ctx context.Context, env *Env, e *treestore.TreeEntry) (symbolFileResult, error) {
	var out symbolFileResult
	if e.Size > maxSymbolFileBytes {
		out.skippedHigh = true
		return out, nil
	}
	if e.ContentHash == "" {
		return out, nil
	}

	ext := symbolFileExt(e.Name)
	var analysis codesearch.FileAnalysis
	if env != nil && env.manager != nil {
		if cached, hit := env.manager.getCachedSymbolFile(e.ContentHash, ext); hit {
			analysis = *cached
			goto buildEntry
		}
	}

	{
		release, err := env.manager.acquireLeafSlot(ctx)
		if err != nil {
			return out, err
		}
		defer release()

		data, found, tooLarge, err := readBlobBounded(ctx, env.Objects(), e.ContentHash, maxSymbolFileBytes)
		if err != nil {
			return out, err
		}
		if tooLarge {
			out.skippedHigh = true
			return out, nil
		}
		if !found || len(data) == 0 || isBinaryBytes(data) {
			return out, nil
		}

		analysis = codesearch.AnalyzeFile(e.Name, data)
		if env != nil && env.manager != nil {
			cp := analysis
			env.manager.putCachedSymbolFile(e.ContentHash, ext, &cp)
		}
	}

buildEntry:
	fe := SymbolFileEntry{
		Name:                  e.Name,
		Language:              codesearch.DetectLanguage(e.Name),
		ContentHash:           e.ContentHash,
		RefsTruncated:         analysis.RefsTruncated,
		RefsCappedAtFileLimit: analysis.RefsCappedAtFileLimit,
	}
	if len(analysis.TruncatedSymbols) > 0 {
		fe.TruncatedSymbols = append([]string(nil), analysis.TruncatedSymbols...)
	}
	if len(analysis.Symbols) > 0 {
		fe.Symbols = make([]SymbolDecl, len(analysis.Symbols))
		for i, s := range analysis.Symbols {
			fe.Symbols[i] = SymbolDecl{
				Name:      s.Name,
				Kind:      s.Kind,
				Line:      s.Line,
				Signature: s.Signature,
				Receiver:  s.Receiver,
			}
		}
	}
	if len(analysis.Imports) > 0 {
		fe.Imports = make([]SymbolImport, len(analysis.Imports))
		for i, imp := range analysis.Imports {
			fe.Imports[i] = SymbolImport{
				Name:    imp.Name,
				Target:  imp.Target,
				Line:    imp.Line,
				Column:  imp.Column,
				Snippet: imp.Snippet,
			}
		}
	}
	if len(analysis.References) > 0 {
		fe.References = make([]SymbolRef, len(analysis.References))
		for i, ref := range analysis.References {
			fe.References[i] = SymbolRef{
				Name:    ref.Name,
				Line:    ref.Line,
				Column:  ref.Column,
				Snippet: ref.Snippet,
			}
		}
	}
	out.entry = fe
	out.indexed = true
	return out, nil
}

func readBlobBounded(ctx context.Context, objects objectstore.Store, contentHash string, limit int64) ([]byte, bool, bool, error) {
	rc, err := objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
	if err != nil {
		if isNotFound(err) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, false, false, err
	}
	if int64(len(data)) > limit {
		return nil, true, true, nil
	}
	return data, true, false, nil
}

func isBinaryBytes(data []byte) bool {
	sample := data[:min(len(data), 8000)]
	return bytes.IndexByte(sample, 0) >= 0 || !utf8.Valid(sample)
}

func (d *SymbolsDeriver) Encode(value any) ([]byte, error) {
	sc, ok := value.(*SymbolCommit)
	if !ok || sc == nil {
		return nil, fmt.Errorf("derived: expected *SymbolCommit, got %T", value)
	}
	return json.Marshal(sc)
}

func (d *SymbolsDeriver) Decode(data []byte) (any, error) {
	var sc SymbolCommit
	if err := json.Unmarshal(data, &sc); err != nil {
		return nil, err
	}
	return &sc, nil
}

func (d *SymbolsDeriver) EncodeTree(value any) ([]byte, error) {
	sm, ok := value.(*SymbolTreeManifest)
	if !ok || sm == nil {
		return nil, fmt.Errorf("derived: expected *SymbolTreeManifest, got %T", value)
	}
	return json.Marshal(sm)
}

func (d *SymbolsDeriver) DecodeTree(data []byte) (any, error) {
	var sm SymbolTreeManifest
	if err := json.Unmarshal(data, &sm); err != nil {
		return nil, err
	}
	sortSymbolManifest(&sm)
	return &sm, nil
}

func (d *SymbolsDeriver) Clone(value any) any {
	sc, ok := value.(*SymbolCommit)
	if !ok || sc == nil {
		return value
	}
	cp := *sc
	return &cp
}

func (d *SymbolsDeriver) CloneTree(value any) any {
	sm, ok := value.(*SymbolTreeManifest)
	if !ok || sm == nil {
		return value
	}
	return cloneSymbolTreeManifest(sm)
}

func cloneSymbolTreeManifest(sm *SymbolTreeManifest) *SymbolTreeManifest {
	if sm == nil {
		return nil
	}
	cp := &SymbolTreeManifest{
		TreeID:            sm.TreeID,
		TotalFiles:        sm.TotalFiles,
		TotalSymbols:      sm.TotalSymbols,
		FilesSkippedLarge: sm.FilesSkippedLarge,
		DeclKinds:         sm.DeclKinds,
		HasTruncatedRefs:  sm.HasTruncatedRefs,
		HasFileCappedRefs: sm.HasFileCappedRefs,
		BloomComplete:     sm.BloomComplete,
	}
	if len(sm.Files) > 0 {
		cp.Files = make([]SymbolFileEntry, len(sm.Files))
		for i := range sm.Files {
			f := &sm.Files[i]
			fc := SymbolFileEntry{
				Name:                  f.Name,
				Language:              f.Language,
				ContentHash:           f.ContentHash,
				RefsTruncated:         f.RefsTruncated,
				RefsCappedAtFileLimit: f.RefsCappedAtFileLimit,
			}
			if len(f.TruncatedSymbols) > 0 {
				fc.TruncatedSymbols = append([]string(nil), f.TruncatedSymbols...)
			}
			if len(f.Symbols) > 0 {
				fc.Symbols = make([]SymbolDecl, len(f.Symbols))
				copy(fc.Symbols, f.Symbols)
			}
			if len(f.Imports) > 0 {
				fc.Imports = make([]SymbolImport, len(f.Imports))
				copy(fc.Imports, f.Imports)
			}
			if len(f.References) > 0 {
				fc.References = make([]SymbolRef, len(f.References))
				copy(fc.References, f.References)
			}
			cp.Files[i] = fc
		}
	}
	if len(sm.Subdirs) > 0 {
		cp.Subdirs = make([]SymbolSubdir, len(sm.Subdirs))
		copy(cp.Subdirs, sm.Subdirs)
	}
	if len(sm.DeclBloom) > 0 {
		cp.DeclBloom = append([]byte(nil), sm.DeclBloom...)
	}
	if len(sm.RefBloom) > 0 {
		cp.RefBloom = append([]byte(nil), sm.RefBloom...)
	}
	return cp
}

func sortSymbolManifest(sm *SymbolTreeManifest) {
	if sm == nil {
		return
	}
	for i := 1; i < len(sm.Files); i++ {
		if sm.Files[i].Name < sm.Files[i-1].Name {
			sort.Slice(sm.Files, func(a, b int) bool { return sm.Files[a].Name < sm.Files[b].Name })
			break
		}
	}
	for i := 1; i < len(sm.Subdirs); i++ {
		if sm.Subdirs[i].Name < sm.Subdirs[i-1].Name {
			sort.Slice(sm.Subdirs, func(a, b int) bool { return sm.Subdirs[a].Name < sm.Subdirs[b].Name })
			break
		}
	}
}

func declKindBit(kind string) uint16 {
	switch kind {
	case codesearch.KindFunction:
		return declKindFunction
	case codesearch.KindMethod:
		return declKindMethod
	case codesearch.KindType:
		return declKindType
	case codesearch.KindStruct:
		return declKindStruct
	case codesearch.KindInterface:
		return declKindInterface
	case codesearch.KindClass:
		return declKindClass
	case codesearch.KindConst:
		return declKindConst
	default:
		return 0
	}
}

// Deterministic FNV-1a 64-bit double-hashing Bloom filter helpers.
func bloomHashes(s string) (uint64, uint64) {
	const (
		offset1 uint64 = 14695981039346656037
		prime1  uint64 = 1099511628211
		offset2 uint64 = 0xcbf29ce484222325 ^ 0x9e3779b97f4a7c15
		prime2  uint64 = 0x100000001b3
	)
	h1 := offset1
	h2 := offset2
	for i := 0; i < len(s); i++ {
		c := uint64(s[i])
		h1 ^= c
		h1 *= prime1
		h2 ^= c ^ uint64(i)
		h2 *= prime2
	}
	h2 |= 1 // ensure odd stride for double hashing
	return h1, h2
}

func bloomSet(b []byte, key string) []byte {
	if key == "" {
		return b
	}
	if len(b) == 0 {
		b = make([]byte, symbolBloomBytes)
	}
	h1, h2 := bloomHashes(key)
	for i := uint64(0); i < symbolBloomK; i++ {
		bit := (h1 + i*h2) % symbolBloomBits
		b[bit>>3] |= 1 << (bit & 7)
	}
	return b
}

func bloomTest(b []byte, key string) bool {
	if key == "" {
		return true
	}
	if len(b) == 0 {
		return false
	}
	if len(b) != symbolBloomBytes {
		return true
	}
	h1, h2 := bloomHashes(key)
	for i := uint64(0); i < symbolBloomK; i++ {
		bit := (h1 + i*h2) % symbolBloomBits
		if (b[bit>>3] & (1 << (bit & 7))) == 0 {
			return false
		}
	}
	return true
}

func bloomAddToken(b []byte, token string) []byte {
	lower := strings.ToLower(strings.TrimSpace(token))
	if lower == "" {
		return b
	}
	return bloomSet(b, lower)
}

func bloomAddTrigrams(b []byte, name string) []byte {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return b
	}
	b = bloomSet(b, lower)
	if len(lower) >= 3 {
		for i := 0; i <= len(lower)-3; i++ {
			b = bloomSet(b, lower[i:i+3])
		}
	}
	return b
}

func bloomMayContainToken(b []byte, lowerToken string) bool {
	if lowerToken == "" {
		return true
	}
	return bloomTest(b, lowerToken)
}

func bloomMayContainTrigrams(b []byte, lowerQuery string) bool {
	if lowerQuery == "" {
		return true
	}
	if len(b) == 0 {
		return false
	}
	if len(lowerQuery) < 3 {
		return true
	}
	for i := 0; i <= len(lowerQuery)-3; i++ {
		if !bloomTest(b, lowerQuery[i:i+3]) {
			return false
		}
	}
	return true
}

func bloomOr(dst, src []byte) []byte {
	if len(src) == 0 {
		return dst
	}
	if len(dst) == 0 {
		return append([]byte(nil), src...)
	}
	n := min(len(dst), len(src))
	for i := 0; i < n; i++ {
		dst[i] |= src[i]
	}
	return dst
}

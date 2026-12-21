package codeintel

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/paths"
)

// NormalizeDocumentPath resolves a SCIP document's relative_path against
// pathPrefix and sliceIncludedPaths into a canonical Gitslice path, rejecting
// traversal segments and paths outside the slice boundary.
func NormalizeDocumentPath(relPath string, opts CompileOptions) (string, bool) {
	rel := strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/")
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" {
		return "", false
	}
	// Reject path traversal segments explicitly before cleaning.
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", false
		}
	}

	allow := defaultAllowPath(opts)

	var candidates []string
	prefix := strings.TrimSpace(opts.PathPrefix)
	if prefix != "" {
		prefix = strings.ReplaceAll(prefix, "\\", "/")
		if strings.HasPrefix(prefix, "/") {
			if p, err := paths.Canonical(path.Join(prefix, rel)); err == nil {
				candidates = append(candidates, p)
			}
		} else {
			prefix = strings.Trim(prefix, "/")
			for _, inc := range opts.SliceIncludedPaths {
				base := strings.TrimSuffix(inc, "/")
				if p, err := paths.Canonical(path.Join(base, prefix, rel)); err == nil {
					candidates = append(candidates, p)
				}
			}
			if len(opts.SliceIncludedPaths) == 0 {
				if p, err := paths.Canonical("/" + path.Join(prefix, rel)); err == nil {
					candidates = append(candidates, p)
				}
			}
		}
	} else {
		// Try interpreting rel directly as root-relative first if it already
		// begins with one of the slice's included roots (e.g. "gitslice/src/foo.go").
		direct := "/" + strings.TrimPrefix(rel, "/")
		if p, err := paths.Canonical(direct); err == nil {
			candidates = append(candidates, p)
		}
		// Then try joining under each included path (e.g. "/gitslice/src" + "server/foo.go").
		for _, inc := range opts.SliceIncludedPaths {
			base := strings.TrimSuffix(inc, "/")
			if base == "" {
				continue
			}
			if p, err := paths.Canonical(path.Join(base, strings.TrimPrefix(rel, "/"))); err == nil {
				candidates = append(candidates, p)
			}
		}
	}

	for _, cand := range candidates {
		if cand != "" && cand != "/" && allow(cand) {
			return cand, true
		}
	}
	return "", false
}

// NormalizeManifestPathPrefix canonicalizes an optional path prefix stored in
// a compiled SCIP manifest so multi-prefix retention and lookup compare keys
// consistently regardless of leading/trailing slashes or backslashes.
func NormalizeManifestPathPrefix(raw string) string {
	p := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return ""
	}
	cleaned := strings.Trim(path.Clean("/"+p), "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func defaultAllowPath(opts CompileOptions) func(string) bool {
	if opts.AllowPath != nil {
		return opts.AllowPath
	}
	return func(canonical string) bool {
		return pathMatchesIncluded(canonical, opts.SliceIncludedPaths)
	}
}

func pathMatchesIncluded(canonical string, included []string) bool {
	if len(included) == 0 {
		return true
	}
	for _, inc := range included {
		inc = strings.TrimSpace(inc)
		if inc == "" {
			continue
		}
		if inc == "/" {
			return true
		}
		cleanInc := strings.TrimSuffix(inc, "/")
		if canonical == cleanInc || strings.HasPrefix(canonical, cleanInc+"/") {
			return true
		}
	}
	return false
}

// namespaceSymbol scopes SCIP local symbols ("local N") to their document path
// so local variables never collide across files.
func namespaceSymbol(canonicalPath, rawSymbol string) string {
	s := strings.TrimSpace(rawSymbol)
	if strings.HasPrefix(s, "local ") {
		return "local:" + canonicalPath + ":" + strings.TrimPrefix(s, "local ")
	}
	return s
}

// scipCompiler accumulates normalized per-file occurrences, symbol records,
// implementation links, and optional per-file CAS symbol contributions from
// streamed or in-memory SCIP indexes. Shared by store.go, delta.go, and overlay.go.
type scipCompiler struct {
	opts             CompileOptions
	trackContribs    bool
	indexerName      string
	indexerVersion   string
	symMeta          map[string]*SymbolRecord
	implLinks        map[string][]string
	fileShards       map[string]*FileShard
	fileContribs     map[string]map[string]*CASFileSymbolContribution
	totalOccurrences int64
}

func newSCIPCompiler(opts CompileOptions, trackContribs bool) *scipCompiler {
	c := &scipCompiler{
		opts:           opts,
		trackContribs:  trackContribs,
		indexerName:    strings.TrimSpace(opts.IndexerName),
		indexerVersion: strings.TrimSpace(opts.IndexerVersion),
		symMeta:        make(map[string]*SymbolRecord, 256),
		implLinks:      make(map[string][]string),
		fileShards:     make(map[string]*FileShard, 64),
	}
	if trackContribs {
		c.fileContribs = make(map[string]map[string]*CASFileSymbolContribution, 64)
	}
	return c
}

func streamSCIPIntoCompiler(ctx context.Context, scipData []byte, c *scipCompiler) error {
	if len(scipData) == 0 {
		return nil
	}
	return StreamSCIP(scipData, SCIPVisitor{
		OnMetadata: func(meta SCIPMetadata) error {
			c.applyMetadata(meta)
			return nil
		},
		OnDocument: func(doc SCIPDocument) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return c.addDocument(doc)
		},
		OnExternalSymbol: func(sym SCIPSymbolInfo) error {
			c.addExternalSymbol(sym)
			return nil
		},
	})
}

func (c *scipCompiler) applyMetadata(meta SCIPMetadata) {
	if c.indexerName == "" {
		c.indexerName = strings.TrimSpace(meta.ToolName)
	}
	if c.indexerVersion == "" {
		c.indexerVersion = strings.TrimSpace(meta.ToolVersion)
	}
}

func (c *scipCompiler) ensureSym(symID string) *SymbolRecord {
	rec, ok := c.symMeta[symID]
	if !ok {
		rec = &SymbolRecord{Symbol: symID}
		c.symMeta[symID] = rec
	}
	return rec
}

func (c *scipCompiler) ensureFileContrib(canonicalPath, symID string) *CASFileSymbolContribution {
	perFile := c.fileContribs[canonicalPath]
	if perFile == nil {
		perFile = make(map[string]*CASFileSymbolContribution, 16)
		c.fileContribs[canonicalPath] = perFile
	}
	fc, ok := perFile[symID]
	if !ok {
		fc = &CASFileSymbolContribution{Symbol: symID}
		perFile[symID] = fc
	}
	return fc
}

func (c *scipCompiler) applySymInfo(symID string, info SCIPSymbolInfo, docLang string) {
	rec := c.ensureSym(symID)
	if dn := strings.TrimSpace(info.DisplayName); dn != "" && rec.DisplayName == "" {
		rec.DisplayName = dn
	}
	if k := SCIPKindName(info.Kind, symID); k != "" && (rec.Kind == "" || rec.Kind == "symbol") {
		rec.Kind = k
	}
	if md := FormatSCIPHoverMarkdown(info, docLang); md != "" && rec.HoverMarkdown == "" {
		rec.HoverMarkdown = md
	}
	if enc := strings.TrimSpace(info.EnclosingSymbol); enc != "" && rec.EnclosingSymbol == "" {
		rec.EnclosingSymbol = enc
	}
	for _, rel := range info.Relationships {
		if rel.IsImplementation {
			if target := strings.TrimSpace(rel.Symbol); target != "" {
				c.implLinks[target] = append(c.implLinks[target], symID)
			}
		}
	}
}

func (c *scipCompiler) applyFileSymInfo(canonicalPath, symID string, info SCIPSymbolInfo, docLang string) {
	fc := c.ensureFileContrib(canonicalPath, symID)
	if dn := strings.TrimSpace(info.DisplayName); dn != "" && fc.DisplayName == "" {
		fc.DisplayName = dn
	}
	if k := SCIPKindName(info.Kind, symID); k != "" && (fc.Kind == "" || fc.Kind == "symbol") {
		fc.Kind = k
	}
	if md := FormatSCIPHoverMarkdown(info, docLang); md != "" && fc.HoverMarkdown == "" {
		fc.HoverMarkdown = md
	}
	if enc := strings.TrimSpace(info.EnclosingSymbol); enc != "" && fc.EnclosingSymbol == "" {
		fc.EnclosingSymbol = enc
	}
	for _, rel := range info.Relationships {
		if rel.IsImplementation {
			if target := strings.TrimSpace(rel.Symbol); target != "" {
				appendUniqueString(&fc.ImplTargets, target)
			}
		}
	}
}

func (c *scipCompiler) addExternalSymbol(extSym SCIPSymbolInfo) {
	if strings.TrimSpace(extSym.Symbol) == "" {
		return
	}
	c.applySymInfo(extSym.Symbol, extSym, "")
}

func (c *scipCompiler) addDocument(doc SCIPDocument) error {
	canonicalPath, ok := NormalizeDocumentPath(doc.RelativePath, c.opts)
	if !ok {
		// Strip documents outside the slice/folder boundary immediately without
		// retaining them in RAM or counting them against per-index caps.
		return nil
	}
	fsShard, exists := c.fileShards[canonicalPath]
	if !exists {
		if len(c.fileShards) >= MaxDocumentsPerIndex {
			return fmt.Errorf("%w: document count exceeds %d", ErrPayloadTooLarge, MaxDocumentsPerIndex)
		}
		fsShard = &FileShard{
			Path:     canonicalPath,
			Language: doc.Language,
		}
		c.fileShards[canonicalPath] = fsShard
	}

	if c.totalOccurrences+int64(len(doc.Occurrences)) > MaxOccurrencesPerIndex {
		return fmt.Errorf("%w: occurrence count exceeds %d", ErrPayloadTooLarge, MaxOccurrencesPerIndex)
	}

	for _, info := range doc.Symbols {
		if strings.TrimSpace(info.Symbol) == "" {
			continue
		}
		ns := namespaceSymbol(canonicalPath, info.Symbol)
		c.applySymInfo(ns, info, doc.Language)
		if c.trackContribs {
			c.applyFileSymInfo(canonicalPath, ns, info, doc.Language)
		}
	}

	for _, occ := range doc.Occurrences {
		ns := namespaceSymbol(canonicalPath, occ.Symbol)
		overrideDoc := ""
		if len(occ.OverrideDocumentation) > 0 {
			overrideDoc = strings.TrimSpace(strings.Join(occ.OverrideDocumentation, "\n\n"))
		}
		fo := FileOccurrence{
			StartLine:   occ.StartLine,
			StartCol:    occ.StartCol,
			EndLine:     occ.EndLine,
			EndCol:      occ.EndCol,
			Symbol:      ns,
			SymbolRoles: occ.SymbolRoles,
			OverrideDoc: overrideDoc,
		}
		fsShard.Occurrences = append(fsShard.Occurrences, fo)
		c.totalOccurrences++

		rec := c.ensureSym(ns)
		loc := SymbolLocation{
			Path:            canonicalPath,
			StartLine:       occ.StartLine,
			StartCol:        occ.StartCol,
			EndLine:         occ.EndLine,
			EndCol:          occ.EndCol,
			EnclosingSymbol: rec.EnclosingSymbol,
		}
		if fo.IsDefinition() {
			if len(rec.Definitions) < MaxStoredDefsPerSymbol {
				rec.Definitions = append(rec.Definitions, loc)
			}
		} else {
			rec.TotalReferences++
			if len(rec.References) < MaxStoredReferencesPerSymbol {
				rec.References = append(rec.References, loc)
			}
		}

		if c.trackContribs && ns != "" {
			fc := c.ensureFileContrib(canonicalPath, ns)
			if fo.IsDefinition() {
				if len(fc.Definitions) < MaxStoredDefsPerSymbol {
					fc.Definitions = append(fc.Definitions, loc)
				}
			} else {
				fc.TotalReferences++
				if len(fc.References) < MaxStoredReferencesPerSymbol {
					fc.References = append(fc.References, loc)
				}
			}
		}
	}
	return nil
}

// wireImplementations attaches concrete symbol definition locations to each
// interface symbol's Implementations slice.
func (c *scipCompiler) wireImplementations() {
	for ifaceSym, implSyms := range c.implLinks {
		ifaceRec := c.ensureSym(ifaceSym)
		seen := make(map[string]struct{}, len(ifaceRec.Implementations))
		for _, defLoc := range ifaceRec.Implementations {
			seen[fmt.Sprintf("%s:%d:%d", defLoc.Path, defLoc.StartLine, defLoc.StartCol)] = struct{}{}
		}
		for _, implSym := range implSyms {
			implRec := c.symMeta[implSym]
			if implRec == nil {
				continue
			}
			for _, defLoc := range implRec.Definitions {
				key := fmt.Sprintf("%s:%d:%d", defLoc.Path, defLoc.StartLine, defLoc.StartCol)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				if len(ifaceRec.Implementations) < MaxStoredDefsPerSymbol {
					ifaceRec.Implementations = append(ifaceRec.Implementations, defLoc)
				}
			}
		}
	}
}

// propagateImplTargetsToFiles ensures every implementation relationship wired
// during compilation (including relationships originating from ExternalSymbols
// or another document) is recorded on the defining file's contribution so that
// future O(changed) deltas always discover every affected interface symbol.
func (c *scipCompiler) propagateImplTargetsToFiles() {
	if !c.trackContribs {
		return
	}
	for ifaceSym, implSyms := range c.implLinks {
		ifaceSym = strings.TrimSpace(ifaceSym)
		if ifaceSym == "" {
			continue
		}
		for _, implSym := range implSyms {
			implRec := c.symMeta[implSym]
			if implRec == nil {
				continue
			}
			for _, defLoc := range implRec.Definitions {
				if defLoc.Path == "" {
					continue
				}
				fc := c.ensureFileContrib(defLoc.Path, implSym)
				appendUniqueString(&fc.ImplTargets, ifaceSym)
			}
		}
	}
}

func (c *scipCompiler) buildCASDocBlob(canonicalPath string) *CASDocBlob {
	fsShard := c.fileShards[canonicalPath]
	if fsShard == nil {
		return nil
	}
	sortFileOccurrences(fsShard.Occurrences)

	perFile := c.fileContribs[canonicalPath]
	contribs := make([]CASFileSymbolContribution, 0, len(perFile))
	for _, fc := range perFile {
		if fc == nil || fc.Symbol == "" {
			continue
		}
		if len(fc.Definitions) == 0 && len(fc.Implementations) == 0 && fc.TotalReferences == 0 && fc.HoverMarkdown == "" && len(fc.ImplTargets) == 0 {
			continue
		}
		sortSymbolLocations(fc.Definitions)
		sortSymbolLocations(fc.Implementations)
		sortSymbolLocations(fc.References)
		fc.ImplTargets = dedupeSortedStrings(fc.ImplTargets)
		contribs = append(contribs, *fc)
	}
	sort.Slice(contribs, func(i, j int) bool {
		return contribs[i].Symbol < contribs[j].Symbol
	})

	doc := &CASDocBlob{
		Path:          fsShard.Path,
		Language:      fsShard.Language,
		Occurrences:   fsShard.Occurrences,
		Contributions: contribs,
	}
	doc.ExportHash = ComputeDocExportHash(doc)
	return doc
}

// FindOccurrenceAt locates the narrowest occurrence in shard covering 1-based
// (line, col) in O(log N) time via binary search.
func FindOccurrenceAt(shard *FileShard, line, col int32) (FileOccurrence, bool) {
	if shard == nil || len(shard.Occurrences) == 0 || line < 1 || col < 1 {
		return FileOccurrence{}, false
	}
	occs := shard.Occurrences
	upper := sort.Search(len(occs), func(i int) bool {
		if occs[i].StartLine != line {
			return occs[i].StartLine > line
		}
		return occs[i].StartCol > col
	})

	var (
		best      FileOccurrence
		bestFound bool
		bestSpan  int64
	)
	for i := upper - 1; i >= 0; i-- {
		o := occs[i]
		if o.EndLine < line {
			if o.StartLine < line-20 {
				break
			}
			continue
		}
		if !occurrenceContains(o, line, col) {
			continue
		}
		span := occurrenceSpan(o)
		if !bestFound || span < bestSpan || (span == bestSpan && preferOccurrence(o, best)) {
			best = o
			bestFound = true
			bestSpan = span
		}
	}
	return best, bestFound
}

// preferOccurrence breaks ties between two occurrences covering the exact same
// source span (e.g. JVM/Kotlin enum/data classes emitting synthesized members
// on the primary declaration span).
func preferOccurrence(cand, cur FileOccurrence) bool {
	if cand.IsDefinition() != cur.IsDefinition() {
		return cand.IsDefinition()
	}
	candGen := cand.SymbolRoles&RoleGenerated != 0
	curGen := cur.SymbolRoles&RoleGenerated != 0
	if candGen != curGen {
		return !candGen
	}
	if len(cand.Symbol) != len(cur.Symbol) {
		return len(cand.Symbol) < len(cur.Symbol)
	}
	return cand.Symbol < cur.Symbol
}

func occurrenceContains(o FileOccurrence, line, col int32) bool {
	if line < o.StartLine || line > o.EndLine {
		return false
	}
	if line == o.StartLine && col < o.StartCol {
		return false
	}
	if line == o.EndLine {
		if o.EndCol > o.StartCol {
			if col >= o.EndCol {
				return false
			}
		} else if col > o.EndCol {
			return false
		}
	}
	return true
}

func occurrenceSpan(o FileOccurrence) int64 {
	return int64(o.EndLine-o.StartLine)*1_000_000 + int64(o.EndCol-o.StartCol)
}

func sortFileOccurrences(occs []FileOccurrence) {
	sort.Slice(occs, func(i, j int) bool {
		if occs[i].StartLine != occs[j].StartLine {
			return occs[i].StartLine < occs[j].StartLine
		}
		if occs[i].StartCol != occs[j].StartCol {
			return occs[i].StartCol < occs[j].StartCol
		}
		if occs[i].EndLine != occs[j].EndLine {
			return occs[i].EndLine < occs[j].EndLine
		}
		if occs[i].EndCol != occs[j].EndCol {
			return occs[i].EndCol < occs[j].EndCol
		}
		return occs[i].Symbol < occs[j].Symbol
	})
}

func sortSymbolLocations(locs []SymbolLocation) {
	sort.Slice(locs, func(i, j int) bool {
		if locs[i].Path != locs[j].Path {
			return locs[i].Path < locs[j].Path
		}
		if locs[i].StartLine != locs[j].StartLine {
			return locs[i].StartLine < locs[j].StartLine
		}
		return locs[i].StartCol < locs[j].StartCol
	})
}

func normalizeDeletedPath(
	raw string,
	opts CompileOptions,
	effectivePrefix string,
	allow func(string) bool,
	hasBaseFile func(string) bool,
) (string, bool, error) {
	rel := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if rel == "" {
		return "", false, nil
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", false, fmt.Errorf("%w: delete_path %q contains path traversal", ErrInvalidSCIP, raw)
		}
	}

	var candidates []string
	addCandidate := func(cand string) {
		if cand == "" || cand == "/" || !allow(cand) {
			return
		}
		for _, existing := range candidates {
			if existing == cand {
				return
			}
		}
		candidates = append(candidates, cand)
	}

	// 1. Canonical depot path ("/account/slice/...")
	if strings.HasPrefix(rel, "/") {
		if cand, err := paths.Canonical(rel); err == nil {
			addCandidate(cand)
		}
	} else {
		// 2. Prefix-relative path (same convention as SCIP relative_path).
		if cand, ok := NormalizeDocumentPath(rel, opts); ok {
			addCandidate(cand)
		}
		// 3. Slice-root-relative path (e.g. "turbo/packages/a/foo.ts" when path_prefix="turbo").
		if effectivePrefix != "" {
			trimmed := strings.TrimPrefix(rel, "./")
			if sub, ok := strings.CutPrefix(trimmed, effectivePrefix+"/"); ok && sub != "" {
				if cand, ok := NormalizeDocumentPath(sub, opts); ok {
					addCandidate(cand)
				}
			}
			noPrefixOpts := opts
			noPrefixOpts.PathPrefix = ""
			if cand, ok := NormalizeDocumentPath(trimmed, noPrefixOpts); ok {
				for _, inc := range opts.SliceIncludedPaths {
					base := strings.TrimSuffix(strings.TrimSpace(inc), "/")
					pref := path.Clean(path.Join(base, effectivePrefix))
					if cand == pref || strings.HasPrefix(cand, pref+"/") {
						addCandidate(cand)
					}
				}
				if len(opts.SliceIncludedPaths) == 0 {
					pref := "/" + effectivePrefix
					if cand == pref || strings.HasPrefix(cand, pref+"/") {
						addCandidate(cand)
					}
				}
			}
		}
	}

	if len(candidates) == 0 {
		return "", false, nil
	}
	if hasBaseFile != nil {
		for _, cand := range candidates {
			if hasBaseFile(cand) {
				return cand, true, nil
			}
		}
	}
	return candidates[0], true, nil
}

func localSymbolAffected(symID string, affected map[string]struct{}) bool {
	rest, ok := strings.CutPrefix(symID, "local:")
	if !ok {
		return false
	}
	idx := strings.LastIndexByte(rest, ':')
	if idx <= 0 {
		return false
	}
	_, hit := affected[rest[:idx]]
	return hit
}

func pruneLocations(locs []SymbolLocation, affected map[string]struct{}) ([]SymbolLocation, int) {
	if len(locs) == 0 {
		return nil, 0
	}
	var out []SymbolLocation
	removed := 0
	for i, loc := range locs {
		if _, hit := affected[loc.Path]; hit {
			if removed == 0 {
				out = make([]SymbolLocation, 0, len(locs)-1)
				out = append(out, locs[:i]...)
			}
			removed++
			continue
		}
		if removed > 0 {
			out = append(out, loc)
		}
	}
	if removed == 0 {
		return locs, 0
	}
	if len(out) == 0 {
		return nil, removed
	}
	return out, removed
}

// pruneSymbolRecord strips all definition, implementation, and reference
// locations residing in affectedPaths and decrements TotalReferences using the
// exact old-file reference count when available (avoiding drift on ubiquitous
// symbols that exceeded MaxStoredReferencesPerSymbol).
func pruneSymbolRecord(rec *SymbolRecord, affected map[string]struct{}, exactOldRefCount int32) bool {
	var (
		removedDefs  int
		removedImpls int
		removedRefs  int
	)
	rec.Definitions, removedDefs = pruneLocations(rec.Definitions, affected)
	rec.Implementations, removedImpls = pruneLocations(rec.Implementations, affected)
	rec.References, removedRefs = pruneLocations(rec.References, affected)

	refDelta := int32(removedRefs)
	if exactOldRefCount > refDelta {
		refDelta = exactOldRefCount
	}
	if refDelta > 0 {
		rec.TotalReferences -= refDelta
		if rec.TotalReferences < int32(len(rec.References)) {
			rec.TotalReferences = int32(len(rec.References))
		}
	}
	return removedDefs > 0 || removedImpls > 0 || removedRefs > 0 || refDelta > 0
}

func mergeLocations(baseLocs, deltaLocs []SymbolLocation, limit int) []SymbolLocation {
	if len(deltaLocs) == 0 {
		return baseLocs
	}
	seen := make(map[string]struct{}, len(baseLocs)+len(deltaLocs))
	out := make([]SymbolLocation, 0, min(len(baseLocs)+len(deltaLocs), limit))
	add := func(loc SymbolLocation) {
		if len(out) >= limit {
			return
		}
		key := fmt.Sprintf("%s:%d:%d", loc.Path, loc.StartLine, loc.StartCol)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, loc)
	}
	for _, loc := range baseLocs {
		add(loc)
	}
	for _, loc := range deltaLocs {
		add(loc)
	}
	sortSymbolLocations(out)
	return out
}

func cloneSymbolRecord(rec *SymbolRecord) *SymbolRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if len(rec.Definitions) > 0 {
		cp.Definitions = append([]SymbolLocation(nil), rec.Definitions...)
	}
	if len(rec.Implementations) > 0 {
		cp.Implementations = append([]SymbolLocation(nil), rec.Implementations...)
	}
	if len(rec.References) > 0 {
		cp.References = append([]SymbolLocation(nil), rec.References...)
	}
	return &cp
}

func isEmptySymbolRecord(rec *SymbolRecord) bool {
	return rec == nil || (len(rec.Definitions) == 0 && len(rec.Implementations) == 0 && rec.TotalReferences == 0 && rec.HoverMarkdown == "")
}

func finalizeSymbolRecord(rec *SymbolRecord) {
	if rec == nil {
		return
	}
	rec.DisplayName = SCIPDisplayName(rec.DisplayName, rec.Symbol)
	if rec.Kind == "" {
		rec.Kind = SCIPKindName(0, rec.Symbol)
	}
	sortSymbolLocations(rec.Definitions)
	sortSymbolLocations(rec.Implementations)
	sortSymbolLocations(rec.References)
}

func mergeSymbolRecord(baseRec, deltaRec *SymbolRecord) *SymbolRecord {
	if deltaRec == nil {
		return baseRec
	}
	if baseRec == nil {
		cp := cloneSymbolRecord(deltaRec)
		if cp.TotalReferences < int32(len(cp.References)) {
			cp.TotalReferences = int32(len(cp.References))
		}
		finalizeSymbolRecord(cp)
		if isEmptySymbolRecord(cp) {
			return nil
		}
		return cp
	}

	definedInDelta := len(deltaRec.Definitions) > 0
	if dn := strings.TrimSpace(deltaRec.DisplayName); dn != "" && (definedInDelta || baseRec.DisplayName == "") {
		baseRec.DisplayName = dn
	}
	if k := strings.TrimSpace(deltaRec.Kind); k != "" && (definedInDelta || baseRec.Kind == "" || baseRec.Kind == "symbol") {
		baseRec.Kind = k
	}
	if md := strings.TrimSpace(deltaRec.HoverMarkdown); md != "" && (definedInDelta || baseRec.HoverMarkdown == "") {
		baseRec.HoverMarkdown = md
	}
	if enc := strings.TrimSpace(deltaRec.EnclosingSymbol); enc != "" && (definedInDelta || baseRec.EnclosingSymbol == "") {
		baseRec.EnclosingSymbol = enc
	}
	if len(deltaRec.Definitions) > 0 {
		baseRec.Definitions = mergeLocations(baseRec.Definitions, deltaRec.Definitions, MaxStoredDefsPerSymbol)
	}
	if len(deltaRec.Implementations) > 0 {
		baseRec.Implementations = mergeLocations(baseRec.Implementations, deltaRec.Implementations, MaxStoredDefsPerSymbol)
	}
	deltaTotal := deltaRec.TotalReferences
	if deltaTotal < int32(len(deltaRec.References)) {
		deltaTotal = int32(len(deltaRec.References))
	}
	if deltaTotal > 0 || len(deltaRec.References) > 0 {
		baseRec.References = mergeLocations(baseRec.References, deltaRec.References, MaxStoredReferencesPerSymbol)
		baseRec.TotalReferences += deltaTotal
		if baseRec.TotalReferences < int32(len(baseRec.References)) {
			baseRec.TotalReferences = int32(len(baseRec.References))
		}
	}
	finalizeSymbolRecord(baseRec)
	if isEmptySymbolRecord(baseRec) {
		return nil
	}
	return baseRec
}

func appendUniqueString(dst *[]string, s string) {
	if s == "" {
		return
	}
	for _, cur := range *dst {
		if cur == s {
			return
		}
	}
	*dst = append(*dst, s)
}

func dedupeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" {
			cp = append(cp, s)
		}
	}
	if len(cp) == 0 {
		return nil
	}
	sort.Strings(cp)
	out := cp[:1]
	for _, s := range cp[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

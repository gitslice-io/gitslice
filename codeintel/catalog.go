package codeintel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
)

const (
	casCatalogMagic          = "GSCIC003"
	maxCASCatalogEntries     = 1_000_000
	defaultCatalogCacheBytes = 32 << 20 // 32 MiB
	maxCatalogSignatureRunes = 200
	catalogBuildConcurrency  = 32
)

// SymbolCatalogEntry stores a compact, searchable declaration entry extracted
// from a compiled SCIP index.
type SymbolCatalogEntry struct {
	Name            string
	Symbol          string
	Kind            string
	Path            string
	StartLine       int32
	StartCol        int32
	EndLine         int32
	EndCol          int32
	Signature       string
	EnclosingSymbol string
	TotalReferences int32
}

// SymbolCatalog holds all defined searchable symbols for one SCIP index, sorted
// deterministically by (lowercase Name, Path, StartLine, StartCol, Symbol).
type SymbolCatalog struct {
	Entries []SymbolCatalogEntry
}

// SymbolSearchOptions configures a search against a SymbolCatalog.
type SymbolSearchOptions struct {
	Query        string
	Kind         string
	PathPrefixes []string
	AllowPath    func(canonicalPath string) bool
	Limit        int
}

// SymbolSearchMatch is a ranked symbol search hit from a SymbolCatalog.
type SymbolSearchMatch struct {
	Entry SymbolCatalogEntry
	Rank  int
}

// SymbolSearchResult holds ranked matches from SearchCatalog.
type SymbolSearchResult struct {
	Matches   []SymbolSearchMatch
	Truncated bool
}

func casCatalogObjectKey(casPrefix string, compressed []byte) string {
	sum := sha256.Sum256(compressed)
	hexSum := hex.EncodeToString(sum[:])
	return casPrefix + "/cat/" + hexSum[:2] + "/" + hexSum[2:4] + "/" + hexSum + ".zst"
}

func catalogSidecarKey(rootKey string) string {
	return strings.TrimRight(strings.TrimSpace(rootKey), "/") + "/catalog.zst"
}

func estimateSymbolCatalogBytes(c *SymbolCatalog) int64 {
	if c == nil {
		return 64
	}
	total := int64(64)
	for i := range c.Entries {
		e := &c.Entries[i]
		total += int64(len(e.Name)+len(e.Symbol)+len(e.Kind)+len(e.Path)+len(e.Signature)+len(e.EnclosingSymbol)) + 96
	}
	return total
}

// NormalizeCatalogKind normalizes symbol kind filters and SCIP kind labels into
// canonical lowercase names compatible with codesearch.NormalizeKind.
func NormalizeCatalogKind(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case "":
		return ""
	case "fn", "func", "function":
		return "function"
	case "method", "static_method", "protocol_method", "getter", "setter", "subscript", "operator", "constructor", "ctor", "initializer":
		return "method"
	case "class", "object":
		return "class"
	case "struct":
		return "struct"
	case "interface", "protocol":
		return "interface"
	case "trait":
		return "trait"
	case "enum", "enum_member", "enummember":
		return "enum"
	case "type", "type_alias", "typealias", "type_parameter", "typeparameter", "associated_type", "union", "concept":
		return "type"
	case "const", "constant":
		return "const"
	case "var", "variable", "static_variable", "let":
		return "variable"
	case "field", "property", "static_property", "prop":
		return "field"
	case "module", "namespace", "package":
		return "module"
	case "macro":
		return "macro"
	default:
		return k
	}
}

func catalogEntryFromRecord(rec *SymbolRecord) (SymbolCatalogEntry, bool) {
	if rec == nil || rec.Symbol == "" || len(rec.Definitions) == 0 {
		return SymbolCatalogEntry{}, false
	}
	if strings.HasPrefix(rec.Symbol, "local:") || strings.HasPrefix(rec.Symbol, "local ") {
		return SymbolCatalogEntry{}, false
	}
	name := strings.TrimSpace(SCIPDisplayName(rec.DisplayName, rec.Symbol))
	if name == "" || strings.HasPrefix(name, "`") || strings.ContainsAny(name, "/\\") {
		return SymbolCatalogEntry{}, false
	}
	def := rec.Definitions[0]
	if def.Path == "" {
		return SymbolCatalogEntry{}, false
	}
	kind := rec.Kind
	if kind == "" {
		kind = SCIPKindName(0, rec.Symbol)
	}
	kind = NormalizeCatalogKind(kind)
	// Skip file-level module entries emitted by SCIP for every file.
	if kind == "module" && strings.Contains(name, ".") {
		return SymbolCatalogEntry{}, false
	}
	enc := strings.TrimSpace(rec.EnclosingSymbol)
	if enc == "" {
		enc = strings.TrimSpace(def.EnclosingSymbol)
	}
	if enc != "" {
		enc = compactEnclosingLabel(enc)
	}
	return SymbolCatalogEntry{
		Name:            name,
		Symbol:          rec.Symbol,
		Kind:            kind,
		Path:            def.Path,
		StartLine:       def.StartLine,
		StartCol:        def.StartCol,
		EndLine:         def.EndLine,
		EndCol:          def.EndCol,
		Signature:       extractCompactSignature(rec.HoverMarkdown),
		EnclosingSymbol: enc,
		TotalReferences: rec.TotalReferences,
	}, true
}

func compactEnclosingLabel(sym string) string {
	s := strings.TrimSpace(sym)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, " ") {
		return s
	}
	dn := strings.TrimSpace(SCIPDisplayName("", s))
	if dn != "" && !strings.HasPrefix(dn, "`") {
		return dn
	}
	return ""
}

func extractCompactSignature(hoverMarkdown string) string {
	s := strings.TrimSpace(hoverMarkdown)
	if s == "" {
		return ""
	}
	var inFence bool
	var firstCode string
	var firstPlain string
	for _, rawLine := range strings.Split(s, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if line == "" || line == "---" {
			continue
		}
		if inFence && firstCode == "" {
			firstCode = line
			break
		}
		if !inFence && firstPlain == "" {
			firstPlain = line
		}
	}
	chosen := firstCode
	if chosen == "" {
		chosen = firstPlain
	}
	chosen = strings.Join(strings.Fields(chosen), " ")
	if utf8.RuneCountInString(chosen) > maxCatalogSignatureRunes {
		runes := []rune(chosen)
		chosen = string(runes[:maxCatalogSignatureRunes-1]) + "…"
	}
	return chosen
}

func sortCatalogEntries(entries []SymbolCatalogEntry) {
	sort.Slice(entries, func(i, j int) bool {
		li := strings.ToLower(entries[i].Name)
		lj := strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		if entries[i].Name != entries[j].Name {
			return entries[i].Name < entries[j].Name
		}
		if entries[i].Path != entries[j].Path {
			return entries[i].Path < entries[j].Path
		}
		if entries[i].StartLine != entries[j].StartLine {
			return entries[i].StartLine < entries[j].StartLine
		}
		if entries[i].StartCol != entries[j].StartCol {
			return entries[i].StartCol < entries[j].StartCol
		}
		return entries[i].Symbol < entries[j].Symbol
	})
}

// BuildSymbolCatalog constructs a sorted SymbolCatalog from symbol buckets.
func BuildSymbolCatalog(buckets []*SymbolBucket) *SymbolCatalog {
	var total int
	for _, b := range buckets {
		if b != nil {
			total += len(b.Symbols)
		}
	}
	entries := make([]SymbolCatalogEntry, 0, total/2+16)
	for _, b := range buckets {
		if b == nil {
			continue
		}
		for _, rec := range b.Symbols {
			if e, ok := catalogEntryFromRecord(rec); ok {
				entries = append(entries, e)
			}
		}
	}
	sortCatalogEntries(entries)
	return &SymbolCatalog{Entries: entries}
}

// EncodeCASSymbolCatalog serializes a SymbolCatalog to a compact Zstd-compressed
// binary CAS payload (magic GSCIC003) with a shared string table.
func EncodeCASSymbolCatalog(cat *SymbolCatalog) ([]byte, error) {
	if cat == nil {
		return nil, fmt.Errorf("%w: nil symbol catalog", ErrInvalidSCIP)
	}
	if len(cat.Entries) > maxCASCatalogEntries {
		return nil, fmt.Errorf("%w: catalog entries %d exceed max %d", ErrPayloadTooLarge, len(cat.Entries), maxCASCatalogEntries)
	}

	st := newCASStringTable(len(cat.Entries) + 16)
	for i := range cat.Entries {
		e := &cat.Entries[i]
		st.intern(e.Name)
		st.intern(e.Symbol)
		st.intern(e.Kind)
		st.intern(e.Path)
		st.intern(e.Signature)
		st.intern(e.EnclosingSymbol)
	}

	w := binWriter{buf: make([]byte, 0, st.encodedSize()+len(cat.Entries)*20+32)}
	w.writeRawString(casCatalogMagic)
	st.encodeTo(&w)
	w.writeUvarint(uint64(len(cat.Entries)))
	for i := range cat.Entries {
		e := &cat.Entries[i]
		w.writeUvarint(uint64(st.intern(e.Name)))
		w.writeUvarint(uint64(st.intern(e.Symbol)))
		w.writeUvarint(uint64(st.intern(e.Kind)))
		w.writeUvarint(uint64(st.intern(e.Path)))
		w.writeSvarint(int64(e.StartLine))
		w.writeSvarint(int64(e.StartCol))
		w.writeSvarint(int64(e.EndLine - e.StartLine))
		w.writeSvarint(int64(e.EndCol))
		w.writeUvarint(uint64(st.intern(e.Signature)))
		w.writeUvarint(uint64(st.intern(e.EnclosingSymbol)))
		w.writeUvarint(uint64(max(int32(0), e.TotalReferences)))
	}
	return compressZstd(w.buf, maxCASShardBytes)
}

// DecodeCASSymbolCatalog decodes a Zstd-compressed binary CAS symbol catalog.
func DecodeCASSymbolCatalog(compressed []byte) (*SymbolCatalog, error) {
	raw, err := decompressZstd(compressed, maxCASShardBytes)
	if err != nil {
		return nil, err
	}
	r := binReader{data: raw}
	magic, err := r.readBytes(len(casCatalogMagic))
	if err != nil {
		return nil, fmt.Errorf("%w: truncated CAS catalog header", ErrInvalidSCIP)
	}
	if string(magic) != casCatalogMagic {
		return nil, fmt.Errorf("%w: unknown CAS catalog magic %q", ErrInvalidSCIP, string(magic))
	}
	table, err := readCASStringTable(&r)
	if err != nil {
		return nil, err
	}
	count, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if count > maxCASCatalogEntries {
		return nil, fmt.Errorf("%w: invalid CAS catalog entry count %d", ErrInvalidSCIP, count)
	}
	entries := make([]SymbolCatalogEntry, count)
	for i := uint64(0); i < count; i++ {
		name, err := readCASStringRef(&r, table)
		if err != nil {
			return nil, err
		}
		sym, err := readCASStringRef(&r, table)
		if err != nil {
			return nil, err
		}
		kind, err := readCASStringRef(&r, table)
		if err != nil {
			return nil, err
		}
		p, err := readCASStringRef(&r, table)
		if err != nil {
			return nil, err
		}
		sl, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		sc, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		del, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		ec, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		sig, err := readCASStringRef(&r, table)
		if err != nil {
			return nil, err
		}
		enc, err := readCASStringRef(&r, table)
		if err != nil {
			return nil, err
		}
		refs, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		entries[i] = SymbolCatalogEntry{
			Name:            name,
			Symbol:          sym,
			Kind:            kind,
			Path:            p,
			StartLine:       int32(sl),
			StartCol:        int32(sc),
			EndLine:         int32(sl + del),
			EndCol:          int32(ec),
			Signature:       sig,
			EnclosingSymbol: enc,
			TotalReferences: int32(refs),
		}
	}
	return &SymbolCatalog{Entries: entries}, nil
}

// GetSymbolCatalog loads and caches the SymbolCatalog for rootKey. For existing
// v3 manifests predating CatalogKey, it checks a deterministic sidecar object
// and lazily builds/persists it from the index's symbol buckets once so zero
// re-indexing is required.
func (s *ShardStore) GetSymbolCatalog(ctx context.Context, rootKey string) (*SymbolCatalog, error) {
	if s == nil || s.objects == nil {
		return nil, nil
	}
	rootKey = strings.TrimRight(strings.TrimSpace(rootKey), "/")
	if rootKey == "" {
		return nil, nil
	}
	manifest, err := s.GetManifest(ctx, rootKey)
	if err != nil {
		if s.isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !manifest.IsSupported() {
		return nil, nil
	}
	if manifest.CatalogKey != "" {
		if !isValidCASObjectKey(manifest.CASPrefix, manifest.CatalogKey) {
			return nil, fmt.Errorf("%w: invalid CAS catalog key %q", ErrInvalidSCIP, manifest.CatalogKey)
		}
		cat, err := s.catalogCache.GetOrLoad(ctx, manifest.CatalogKey, manifest.CatalogKey, func(loadCtx context.Context) (*SymbolCatalog, time.Time, bool, error) {
			raw, rerr := s.readCASObjectBytes(loadCtx, manifest.CatalogKey)
			if rerr != nil {
				return nil, time.Time{}, false, rerr
			}
			decoded, derr := DecodeCASSymbolCatalog(raw)
			if derr != nil {
				return nil, time.Time{}, false, derr
			}
			return decoded, time.Time{}, true, nil
		})
		if err != nil {
			if s.isNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		return cat, nil
	}

	// Read-through sidecar fallback for pre-catalog v3 manifests (zero re-index).
	sidecarKey := catalogSidecarKey(rootKey)
	return s.catalogCache.GetOrLoad(ctx, sidecarKey, sidecarKey, func(loadCtx context.Context) (*SymbolCatalog, time.Time, bool, error) {
		if raw, rerr := s.readCASObjectBytes(loadCtx, sidecarKey); rerr == nil {
			if decoded, derr := DecodeCASSymbolCatalog(raw); derr == nil {
				return decoded, time.Time{}, true, nil
			}
		}
		cat, berr := s.buildCatalogFromManifestBuckets(loadCtx, manifest)
		if berr != nil {
			return nil, time.Time{}, false, berr
		}
		if compressed, eerr := EncodeCASSymbolCatalog(cat); eerr == nil {
			_ = s.putCASObject(loadCtx, sidecarKey, compressed)
		}
		return cat, time.Time{}, true, nil
	})
}

func (s *ShardStore) buildCatalogFromManifestBuckets(ctx context.Context, manifest *Manifest) (*SymbolCatalog, error) {
	if manifest == nil || len(manifest.SymbolBucketKeys) == 0 {
		return &SymbolCatalog{}, nil
	}
	bucketIDs := make([]int, 0, len(manifest.SymbolBucketKeys))
	for bIdx, bKey := range manifest.SymbolBucketKeys {
		if bKey != "" && isValidCASObjectKey(manifest.CASPrefix, bKey) {
			bucketIDs = append(bucketIDs, bIdx)
		}
	}
	sort.Ints(bucketIDs)

	buckets := make([]*SymbolBucket, len(bucketIDs))
	var (
		mu sync.Mutex
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(catalogBuildConcurrency)
	for pos, bIdx := range bucketIDs {
		pos := pos
		bKey := manifest.SymbolBucketKeys[bIdx]
		g.Go(func() error {
			bkt, err := s.bucketCache.GetOrLoad(gctx, bKey, bKey, func(loadCtx context.Context) (*SymbolBucket, time.Time, bool, error) {
				decoded, _, derr := s.getCASSymbolBucketWithSize(loadCtx, bKey)
				if derr != nil {
					return nil, time.Time{}, false, derr
				}
				return decoded, time.Time{}, true, nil
			})
			if err != nil {
				if s.isNotFound(err) {
					return nil
				}
				return err
			}
			mu.Lock()
			buckets[pos] = bkt
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return BuildSymbolCatalog(buckets), nil
}

// SearchCatalog searches cat by case-insensitive exact, prefix, word/camelCase,
// or substring match on Name (or EnclosingSymbol.Name when the query is qualified),
// filtering by kind and path prefixes and ranking results deterministically.
func SearchCatalog(cat *SymbolCatalog, opts SymbolSearchOptions) SymbolSearchResult {
	if cat == nil || len(cat.Entries) == 0 {
		return SymbolSearchResult{}
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	query := strings.TrimSpace(opts.Query)
	lowerQuery := strings.ToLower(query)
	qualifiedQuery := strings.Contains(lowerQuery, ".") || strings.Contains(lowerQuery, "::")
	normalizedQualQuery := strings.ReplaceAll(lowerQuery, "::", ".")
	kindFilter := NormalizeCatalogKind(opts.Kind)

	normPrefixes := make([]string, 0, len(opts.PathPrefixes))
	for _, p := range opts.PathPrefixes {
		clean := strings.TrimRight(strings.TrimSpace(p), "/")
		if clean != "" {
			normPrefixes = append(normPrefixes, clean)
		}
	}

	var matched []SymbolSearchMatch
	for i := range cat.Entries {
		e := &cat.Entries[i]
		if kindFilter != "" && e.Kind != kindFilter {
			continue
		}
		if !catalogPathMatches(e.Path, normPrefixes) {
			continue
		}
		if opts.AllowPath != nil && !opts.AllowPath(e.Path) {
			continue
		}
		rank, ok := scoreCatalogMatch(e, query, lowerQuery, qualifiedQuery, normalizedQualQuery)
		if !ok {
			continue
		}
		matched = append(matched, SymbolSearchMatch{
			Entry: *e,
			Rank:  rank,
		})
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Rank != matched[j].Rank {
			return matched[i].Rank < matched[j].Rank
		}
		if matched[i].Entry.TotalReferences != matched[j].Entry.TotalReferences {
			return matched[i].Entry.TotalReferences > matched[j].Entry.TotalReferences
		}
		if len(matched[i].Entry.Name) != len(matched[j].Entry.Name) {
			return len(matched[i].Entry.Name) < len(matched[j].Entry.Name)
		}
		if matched[i].Entry.Name != matched[j].Entry.Name {
			return matched[i].Entry.Name < matched[j].Entry.Name
		}
		if matched[i].Entry.Path != matched[j].Entry.Path {
			return matched[i].Entry.Path < matched[j].Entry.Path
		}
		if matched[i].Entry.StartLine != matched[j].Entry.StartLine {
			return matched[i].Entry.StartLine < matched[j].Entry.StartLine
		}
		return matched[i].Entry.Symbol < matched[j].Entry.Symbol
	})

	truncated := false
	if len(matched) > limit {
		matched = matched[:limit]
		truncated = true
	}
	return SymbolSearchResult{
		Matches:   matched,
		Truncated: truncated,
	}
}

func catalogPathMatches(canonicalPath string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if p == "/" || canonicalPath == p || strings.HasPrefix(canonicalPath, p+"/") {
			return true
		}
	}
	return false
}

func scoreCatalogMatch(e *SymbolCatalogEntry, query, lowerQuery string, qualifiedQuery bool, normalizedQualQuery string) (int, bool) {
	if lowerQuery == "" {
		return 4, true
	}
	if e.Name == query {
		return 0, true
	}
	lowerName := strings.ToLower(e.Name)
	if lowerName == lowerQuery {
		return 1, true
	}
	if strings.HasPrefix(lowerName, lowerQuery) {
		return 2, true
	}
	if idx := strings.Index(lowerName, lowerQuery); idx > 0 {
		if isWordOrCamelBoundary(e.Name, idx) {
			return 3, true
		}
		return 4, true
	}
	if qualifiedQuery && e.EnclosingSymbol != "" {
		qual := strings.ToLower(e.EnclosingSymbol) + "." + lowerName
		if qual == normalizedQualQuery {
			return 1, true
		}
		if strings.HasPrefix(qual, normalizedQualQuery) {
			return 2, true
		}
		if strings.Contains(qual, normalizedQualQuery) {
			return 4, true
		}
	}
	return 0, false
}

func isWordOrCamelBoundary(name string, byteIdx int) bool {
	if byteIdx <= 0 || byteIdx >= len(name) {
		return false
	}
	prev, _ := utf8.DecodeLastRuneInString(name[:byteIdx])
	cur, _ := utf8.DecodeRuneInString(name[byteIdx:])
	if prev == '_' || prev == '-' || prev == '.' || prev == '$' {
		return true
	}
	return unicode.IsLower(prev) && unicode.IsUpper(cur)
}

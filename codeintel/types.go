package codeintel

import (
	"errors"
	"sort"
)

const (
	// ManifestFormatVersion is the canonical format version for CAS Zstd binary
	// CodeIntel manifests.
	ManifestFormatVersion = 3
	// SymbolBucketCount is the canonical number of FNV-1a hash buckets for
	// CAS inverted symbol indexes so deltas only rewrite touched buckets.
	SymbolBucketCount = 256
	// MaxStoredReferencesPerSymbol caps stored references per symbol bucket so
	// ubiquitous symbols (e.g. error, context.Context) stay compact while
	// TotalReferences records the exact count.
	MaxStoredReferencesPerSymbol = 500
	// MaxStoredDefsPerSymbol caps stored definitions/implementations per symbol.
	MaxStoredDefsPerSymbol = 128
	// MaxDeletedPathsPerDelta caps explicit deleted paths on a single delta upload.
	MaxDeletedPathsPerDelta = MaxDocumentsPerIndex
)

var (
	// ErrBaseIndexUnsupported is returned when a delta or fast-forward targets a
	// legacy index whose manifest version is not ManifestFormatVersion.
	ErrBaseIndexUnsupported = errors.New("codeintel: base index uses unsupported legacy format")
	// ErrBaseIndexMismatch is returned when the delta's path prefix or indexer
	// does not match the target base index.
	ErrBaseIndexMismatch = errors.New("codeintel: base index does not match delta scope")
	// ErrBaseIndexForbidden is returned when the base index contains files
	// outside the caller's allowed slice/folder boundary.
	ErrBaseIndexForbidden = errors.New("codeintel: base index contains files outside allowed path boundary")
)

// CASFileRef points to a content-addressed file doc blob in ObjectStore.
type CASFileRef struct {
	Key        string `json:"k"`
	ExportHash string `json:"eh,omitempty"`
	OccCount   int32  `json:"oc,omitempty"`
	SizeBytes  int64  `json:"sz,omitempty"`
}

// Manifest summarizes a compiled CAS SCIP index stored under a root ObjectStore key.
type Manifest struct {
	Version          int                   `json:"v"`
	IndexerName      string                `json:"indexer_name,omitempty"`
	IndexerVersion   string                `json:"indexer_version,omitempty"`
	PathPrefix       string                `json:"path_prefix,omitempty"`
	DocumentCount    int32                 `json:"document_count"`
	SymbolCount      int32                 `json:"symbol_count"`
	OccurrenceCount  int32                 `json:"occurrence_count"`
	BucketCount      int                   `json:"bucket_count"`
	TotalBytes       int64                 `json:"total_bytes"`
	CASPrefix        string                `json:"cas_prefix,omitempty"`
	FileBlobs        map[string]CASFileRef `json:"file_blobs,omitempty"`
	SymbolBucketKeys map[int]string        `json:"sym_buckets,omitempty"`
	CatalogKey       string                `json:"cat_key,omitempty"`
}

// IsSupported reports whether this manifest uses the current CAS format version.
func (m *Manifest) IsSupported() bool {
	return m != nil && m.Version == ManifestFormatVersion
}

// HasFilePath reports whether canonicalPath is indexed in this manifest.
func (m *Manifest) HasFilePath(canonicalPath string) bool {
	if !m.IsSupported() || canonicalPath == "" {
		return false
	}
	ref, ok := m.FileBlobs[canonicalPath]
	return ok && ref.Key != ""
}

// AllFilePaths returns the sorted canonical file paths indexed by this manifest.
func (m *Manifest) AllFilePaths() []string {
	if !m.IsSupported() || len(m.FileBlobs) == 0 {
		return nil
	}
	out := make([]string, 0, len(m.FileBlobs))
	for p, ref := range m.FileBlobs {
		if ref.Key != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// FileOccurrence is a single compact clickable symbol span inside a file shard.
type FileOccurrence struct {
	StartLine   int32  `json:"sl"`
	StartCol    int32  `json:"sc"`
	EndLine     int32  `json:"el"`
	EndCol      int32  `json:"ec"`
	Symbol      string `json:"sym"`
	SymbolRoles int32  `json:"roles,omitempty"`
	OverrideDoc string `json:"doc,omitempty"`
}

// IsDefinition reports whether this occurrence defines its symbol.
func (o FileOccurrence) IsDefinition() bool {
	return o.SymbolRoles&RoleDefinition != 0
}

// FileShard stores all sorted occurrences for a single canonical file path.
type FileShard struct {
	Path        string           `json:"path"`
	Language    string           `json:"lang,omitempty"`
	Occurrences []FileOccurrence `json:"occ"`
}

// SymbolLocation identifies a single definition, implementation, or reference
// site in a compiled symbol bucket.
type SymbolLocation struct {
	Path            string `json:"p"`
	StartLine       int32  `json:"sl"`
	StartCol        int32  `json:"sc"`
	EndLine         int32  `json:"el"`
	EndCol          int32  `json:"ec"`
	EnclosingSymbol string `json:"enc,omitempty"`
}

// SymbolRecord holds resolved metadata and locations for one canonical symbol.
type SymbolRecord struct {
	Symbol          string           `json:"sym"`
	DisplayName     string           `json:"dn,omitempty"`
	Kind            string           `json:"kind,omitempty"`
	HoverMarkdown   string           `json:"hover,omitempty"`
	EnclosingSymbol string           `json:"enc,omitempty"`
	Definitions     []SymbolLocation `json:"defs,omitempty"`
	Implementations []SymbolLocation `json:"impls,omitempty"`
	References      []SymbolLocation `json:"refs,omitempty"`
	TotalReferences int32            `json:"total_refs,omitempty"`
}

// SymbolBucket is one of 256 hash-partitioned inverted symbol index shards.
type SymbolBucket struct {
	Symbols map[string]*SymbolRecord `json:"symbols"`
}

// CASFileSymbolContribution captures the exact symbol metadata, definitions,
// implementations, references, and implementation-target edges contributed by a
// single file. Storing this alongside each file's occurrences enables O(changed)
// CAS delta updates without reading untouched files or untouched symbol buckets.
type CASFileSymbolContribution struct {
	Symbol          string           `json:"sym"`
	DisplayName     string           `json:"dn,omitempty"`
	Kind            string           `json:"kind,omitempty"`
	HoverMarkdown   string           `json:"hover,omitempty"`
	EnclosingSymbol string           `json:"enc,omitempty"`
	Definitions     []SymbolLocation `json:"defs,omitempty"`
	Implementations []SymbolLocation `json:"impls,omitempty"`
	References      []SymbolLocation `json:"refs,omitempty"`
	TotalReferences int32            `json:"total_refs,omitempty"`
	ImplTargets     []string         `json:"impl_targets,omitempty"`
}

// CASDocBlob is the content-addressed per-file shard stored in ObjectStore.
// It carries both the sorted occurrences needed to serve hover/navigation and
// the per-file symbol contributions needed for O(changed) incremental deltas.
type CASDocBlob struct {
	Path          string                      `json:"path"`
	Language      string                      `json:"lang,omitempty"`
	ExportHash    string                      `json:"eh,omitempty"`
	Occurrences   []FileOccurrence            `json:"occ,omitempty"`
	Contributions []CASFileSymbolContribution `json:"contrib,omitempty"`
}

// ToFileShard projects a CASDocBlob into the lightweight FileShard served by
// GetFileShard and cached in ShardStore.fileCache.
func (d *CASDocBlob) ToFileShard() *FileShard {
	if d == nil {
		return nil
	}
	return &FileShard{
		Path:        d.Path,
		Language:    d.Language,
		Occurrences: d.Occurrences,
	}
}

// CompileOptions configures path normalization and slice boundary filtering
// when compiling a SCIP index into ObjectStore shards.
type CompileOptions struct {
	SliceIncludedPaths []string
	PathPrefix         string
	IndexerName        string
	IndexerVersion     string
	// AllowPath optionally provides exact slice inclusion checks (taking into
	// account both included and excluded paths). When nil, SliceIncludedPaths
	// prefix matching is used.
	AllowPath func(canonicalPath string) bool
}

// DeltaCompileOptions configures incremental SCIP delta or overlay compilation.
type DeltaCompileOptions struct {
	CompileOptions
	// DeletedPaths lists repository-relative, prefix-relative, or canonical
	// paths removed since the base index commit. Any path with ".." segments is
	// rejected; valid paths outside the allowed boundary are ignored.
	DeletedPaths []string
}

// CompileResult returns summary statistics for a compiled and uploaded index.
type CompileResult struct {
	IndexerName     string
	IndexerVersion  string
	PathPrefix      string
	DocumentCount   int32
	SymbolCount     int32
	OccurrenceCount int32
	SizeBytes       int64
}

package codesearch

import (
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	RefKindDeclaration = "declaration"
	RefKindReference   = "reference"
	RefKindImport      = "import"

	DefaultMaxSymbolsPerFile = 512
	DefaultMaxImportsPerFile = 256
	DefaultMaxRefsPerFile    = 1024
	DefaultMaxRefsPerSymbol  = 16

	maxRefSnippetLen = 180
)

// Import describes a single import/include/use directive in a source file.
type Import struct {
	Name    string `json:"name"`
	Target  string `json:"target"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line"`
	Column  int    `json:"column,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

// Reference describes a commit-exact declaration, reference/call site, or
// import occurrence of a symbol at a specific file, 1-based line, and 1-based
// UTF-8 rune column.
type Reference struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"` // "declaration" | "reference" | "import"
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line"`
	Column  int    `json:"column,omitempty"`
	Snippet string `json:"snippet,omitempty"`
	Target  string `json:"target,omitempty"`
}

// AnalysisLimits bounds extracted entries per file so derived artifacts remain
// compact and deterministic even on very large generated files.
type AnalysisLimits struct {
	MaxSymbols       int
	MaxImports       int
	MaxRefsPerFile   int
	MaxRefsPerSymbol int
}

// DefaultAnalysisLimits returns the standard per-file extraction caps.
func DefaultAnalysisLimits() AnalysisLimits {
	return AnalysisLimits{
		MaxSymbols:       DefaultMaxSymbolsPerFile,
		MaxImports:       DefaultMaxImportsPerFile,
		MaxRefsPerFile:   DefaultMaxRefsPerFile,
		MaxRefsPerSymbol: DefaultMaxRefsPerSymbol,
	}
}

// FileAnalysis holds declarations, imports, and identifier references extracted
// from a single source file.
type FileAnalysis struct {
	Symbols               []Symbol
	Imports               []Import
	References            []Reference
	RefsTruncated         bool
	RefsCappedAtFileLimit bool
	TruncatedSymbols      []string
}

// ValidReferenceKinds lists the canonical reference kind filter values.
func ValidReferenceKinds() []string {
	return []string{
		RefKindDeclaration,
		RefKindReference,
		RefKindImport,
	}
}

// NormalizeReferenceKind validates and normalizes a user-supplied reference
// kind filter. An empty string returns ("", true) meaning all kinds.
func NormalizeReferenceKind(raw string) (string, bool) {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case "":
		return "", true
	case "decl", "def", "definition", RefKindDeclaration:
		return RefKindDeclaration, true
	case "ref", "usage", "call", RefKindReference:
		return RefKindReference, true
	case "imp", RefKindImport:
		return RefKindImport, true
	default:
		return "", false
	}
}

// AnalyzeFile extracts declarations, imports, and bounded identifier references
// from a single source file using DefaultAnalysisLimits.
func AnalyzeFile(filePath string, src []byte) FileAnalysis {
	return AnalyzeFileWithLimits(filePath, src, DefaultAnalysisLimits())
}

// AnalyzeFileWithLimits extracts declarations, imports, and identifier
// references from a single source file, enforcing limits.
func AnalyzeFileWithLimits(filePath string, src []byte, limits AnalysisLimits) FileAnalysis {
	if !SupportsSymbols(filePath) || len(src) == 0 {
		return FileAnalysis{}
	}
	if limits.MaxSymbols <= 0 {
		limits.MaxSymbols = DefaultMaxSymbolsPerFile
	}
	if limits.MaxImports <= 0 {
		limits.MaxImports = DefaultMaxImportsPerFile
	}
	if limits.MaxRefsPerFile <= 0 {
		limits.MaxRefsPerFile = DefaultMaxRefsPerFile
	}
	if limits.MaxRefsPerSymbol <= 0 {
		limits.MaxRefsPerSymbol = DefaultMaxRefsPerSymbol
	}

	ext := strings.ToLower(path.Ext(path.Base(filePath)))
	if ext == ".go" {
		return analyzeGoFile(filePath, src, limits)
	}
	return analyzeGenericFile(filePath, ext, src, limits)
}

// ExtractReferences returns all declarations, imports, and references extracted
// from a single file (using DefaultAnalysisLimits), sorted deterministically.
func ExtractReferences(filePath string, src []byte) []Reference {
	analysis := AnalyzeFile(filePath, src)
	out := make([]Reference, 0, len(analysis.Symbols)+len(analysis.Imports)+len(analysis.References))
	for _, sym := range analysis.Symbols {
		out = append(out, Reference{
			Name:    sym.Name,
			Kind:    RefKindDeclaration,
			Path:    filePath,
			Line:    sym.Line,
			Snippet: sym.Signature,
		})
	}
	for _, imp := range analysis.Imports {
		out = append(out, Reference{
			Name:    imp.Name,
			Kind:    RefKindImport,
			Path:    filePath,
			Line:    imp.Line,
			Column:  imp.Column,
			Snippet: imp.Snippet,
			Target:  imp.Target,
		})
	}
	out = append(out, analysis.References...)
	sortReferences(out)
	return out
}

// FindSymbolReferencesInFile extracts uncapped declarations, imports, and
// references for symbol from a single source file.
func FindSymbolReferencesInFile(filePath string, src []byte, symbol, kindFilter string, caseSensitive bool) []Reference {
	symbol = strings.TrimSpace(symbol)
	if symbol == "" || !SupportsSymbols(filePath) || len(src) == 0 {
		return nil
	}
	uncapped := AnalysisLimits{
		MaxSymbols:       1 << 20,
		MaxImports:       1 << 20,
		MaxRefsPerFile:   1 << 20,
		MaxRefsPerSymbol: 1 << 20,
	}
	analysis := AnalyzeFileWithLimits(filePath, src, uncapped)
	var out []Reference
	if kindFilter == "" || kindFilter == RefKindDeclaration {
		for _, sym := range analysis.Symbols {
			if MatchesSymbolName(sym.Name, symbol, caseSensitive) {
				out = append(out, Reference{
					Name:    sym.Name,
					Kind:    RefKindDeclaration,
					Path:    filePath,
					Line:    sym.Line,
					Snippet: sym.Signature,
				})
			}
		}
	}
	if kindFilter == "" || kindFilter == RefKindImport {
		for _, imp := range analysis.Imports {
			if MatchesImportName(imp.Name, imp.Target, symbol, caseSensitive) {
				out = append(out, Reference{
					Name:    imp.Name,
					Kind:    RefKindImport,
					Path:    filePath,
					Line:    imp.Line,
					Column:  imp.Column,
					Snippet: imp.Snippet,
					Target:  imp.Target,
				})
			}
		}
	}
	if kindFilter == "" || kindFilter == RefKindReference {
		for _, ref := range analysis.References {
			if MatchesSymbolName(ref.Name, symbol, caseSensitive) {
				out = append(out, ref)
			}
		}
	}
	sortReferences(out)
	return out
}

// MatchesSymbolName compares candidate against target according to caseSensitive.
func MatchesSymbolName(candidate, target string, caseSensitive bool) bool {
	if caseSensitive {
		return candidate == target
	}
	return strings.EqualFold(candidate, target)
}

// MatchesImportName reports whether an import entry matches target either by
// its bound local/imported name or by the terminal segment of its module path.
func MatchesImportName(name, target, query string, caseSensitive bool) bool {
	if name != "" && MatchesSymbolName(name, query, caseSensitive) {
		return true
	}
	if target != "" {
		if MatchesSymbolName(target, query, caseSensitive) {
			return true
		}
		if base := ImportTargetBaseName(target); base != "" && MatchesSymbolName(base, query, caseSensitive) {
			return true
		}
	}
	return false
}

// ImportTargetBaseName extracts the canonical symbol/package basename from an
// import path or module specifier (e.g. "gitslice.io/foo/bar/v2" -> "bar",
// "./utils/auth.ts" -> "auth", "core/v1/auth.proto" -> "auth").
func ImportTargetBaseName(target string) string {
	t := strings.TrimSpace(target)
	t = strings.Trim(t, `"'<>`)
	if t == "" {
		return ""
	}
	t = strings.ReplaceAll(t, "\\", "/")
	t = strings.TrimSuffix(t, "/")
	if idx := strings.LastIndex(t, "/"); idx >= 0 {
		last := t[idx+1:]
		if isMajorVersionSegment(last) {
			parent := t[:idx]
			if pidx := strings.LastIndex(parent, "/"); pidx >= 0 {
				last = parent[pidx+1:]
			} else {
				last = parent
			}
		}
		t = last
	}
	// Strip file extension if present (e.g. auth.proto, foo.h, ./bar.ts).
	if dot := strings.LastIndex(t, "."); dot > 0 {
		t = t[:dot]
	}
	// For dotted module paths (e.g. com.acme.AuthService), take the last segment.
	if dot := strings.LastIndex(t, "."); dot >= 0 && dot+1 < len(t) {
		t = t[dot+1:]
	}
	return strings.TrimSpace(t)
}

func isMajorVersionSegment(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func sortedStringKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func trimSnippet(line string) string {
	s := strings.TrimSpace(line)
	if len(s) <= maxRefSnippetLen {
		return s
	}
	// Truncate cleanly on a rune boundary.
	count := 0
	for i := range s {
		if count >= maxRefSnippetLen {
			return strings.TrimSpace(s[:i]) + "…"
		}
		count++
	}
	return s
}

func leadingRuneColumn(line string) int {
	trimmed := strings.TrimLeft(line, " \t")
	prefixLen := len(line) - len(trimmed)
	return utf8.RuneCountInString(line[:prefixLen]) + 1
}

func sortReferences(refs []Reference) {
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Path != refs[j].Path {
			return refs[i].Path < refs[j].Path
		}
		if refs[i].Line != refs[j].Line {
			return refs[i].Line < refs[j].Line
		}
		if refs[i].Column != refs[j].Column {
			return refs[i].Column < refs[j].Column
		}
		if refs[i].Kind != refs[j].Kind {
			return refs[i].Kind < refs[j].Kind
		}
		return refs[i].Name < refs[j].Name
	})
}

var noiseIdents = map[string]bool{
	// Shared keywords & literals
	"if": true, "else": true, "for": true, "while": true, "do": true,
	"switch": true, "case": true, "default": true, "break": true, "continue": true,
	"return": true, "goto": true, "fallthrough": true, "defer": true, "go": true,
	"select": true, "chan": true, "range": true, "map": true, "func": true,
	"function": true, "type": true, "struct": true, "interface": true, "class": true,
	"enum": true, "trait": true, "impl": true, "mod": true, "pub": true,
	"fn": true, "let": true, "mut": true, "const": true, "var": true,
	"static": true, "extern": true, "unsafe": true, "async": true, "await": true,
	"yield": true, "try": true, "catch": true, "finally": true, "throw": true,
	"throws": true, "raise": true, "except": true, "with": true, "def": true,
	"lambda": true, "pass": true, "del": true, "global": true, "nonlocal": true,
	"import": true, "export": true, "from": true, "as": true, "package": true,
	"use": true, "using": true, "namespace": true, "include": true, "define": true,
	"public": true, "private": true, "protected": true, "internal": true,
	"abstract": true, "final": true, "readonly": true, "override": true,
	"virtual": true, "sealed": true, "extends": true, "implements": true,
	"new": true, "delete": true, "typeof": true, "instanceof": true, "in": true,
	"of": true, "is": true, "not": true, "and": true, "or": true, "match": true,
	"where": true, "ref": true, "move": true, "crate": true, "self": true,
	"Self": true, "this": true, "super": true, "true": true, "false": true,
	"True": true, "False": true, "nil": true, "null": true, "None": true,
	"undefined": true, "void": true, "auto": true, "inline": true, "template": true,
	"typename": true, "typedef": true, "sizeof": true, "constexpr": true,
	// Common primitive / predeclared types & builtins
	"bool": true, "boolean": true, "byte": true, "rune": true, "char": true,
	"string": true, "str": true, "number": true, "object": true, "any": true,
	"unknown": true, "never": true, "int": true, "int8": true, "int16": true,
	"int32": true, "int64": true, "uint": true, "uint8": true, "uint16": true,
	"uint32": true, "uint64": true, "uintptr": true, "float": true, "float32": true,
	"float64": true, "double": true, "long": true, "short": true, "unsigned": true,
	"signed": true, "usize": true, "isize": true, "u8": true, "u16": true,
	"u32": true, "u64": true, "i8": true, "i16": true, "i32": true, "i64": true,
	"f32": true, "f64": true, "error": true, "len": true, "cap": true,
	"make": true, "append": true, "copy": true, "close": true, "panic": true,
	"recover": true, "min": true, "max": true, "clear": true, "iota": true,
	// Protobuf keywords
	"syntax": true, "message": true, "service": true, "rpc": true, "returns": true,
	"repeated": true, "optional": true, "oneof": true, "option": true, "stream": true,
	"bytes": true, "sint32": true, "sint64": true, "fixed32": true, "fixed64": true,
	// Kotlin & Swift keywords
	"val": true, "fun": true, "when": true, "data": true, "companion": true,
	"lateinit": true, "suspend": true, "typealias": true, "init": true, "constructor": true,
	"open": true, "reified": true, "vararg": true, "inner": true, "protocol": true,
	"actor": true, "extension": true, "guard": true, "fileprivate": true,
	"mutating": true, "associatedtype": true,
}

func isNoiseIdent(name string) bool {
	return noiseIdents[name]
}

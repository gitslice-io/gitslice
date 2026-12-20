package codesearch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"regexp"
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

func analyzeGoFile(filePath string, src []byte, limits AnalysisLimits) FileAnalysis {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, filePath, src, parser.SkipObjectResolution)
	if file == nil {
		return FileAnalysis{}
	}

	lines := strings.Split(string(src), "\n")
	skipIdents := make(map[*ast.Ident]struct{}, 64)
	if file.Name != nil {
		skipIdents[file.Name] = struct{}{}
	}

	var out FileAnalysis

	// 1. Imports
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		if imp.Name != nil {
			skipIdents[imp.Name] = struct{}{}
		}
		if len(out.Imports) >= limits.MaxImports {
			continue
		}
		target := strings.Trim(imp.Path.Value, "\"`")
		name := ""
		if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
			name = imp.Name.Name
		} else {
			name = ImportTargetBaseName(target)
		}
		pos := fset.Position(imp.Pos())
		line, col, snippet := goPosMeta(lines, pos)
		out.Imports = append(out.Imports, Import{
			Name:    name,
			Target:  target,
			Path:    filePath,
			Line:    line,
			Column:  col,
			Snippet: snippet,
		})
	}

	// 2. Declarations (same rules as extractGoSymbols, also recording defining idents).
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "_" {
				continue
			}
			skipIdents[d.Name] = struct{}{}
			if len(out.Symbols) >= limits.MaxSymbols {
				continue
			}
			kind := KindFunction
			receiver := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = KindMethod
				receiver = collapseSignature(formatGoNode(fset, d.Recv.List[0].Type))
			}
			header := &ast.FuncDecl{
				Recv: d.Recv,
				Name: d.Name,
				Type: d.Type,
			}
			out.Symbols = append(out.Symbols, Symbol{
				Name:      d.Name.Name,
				Kind:      kind,
				Path:      filePath,
				Line:      fset.Position(d.Pos()).Line,
				Signature: collapseSignature(formatGoNode(fset, header)),
				Receiver:  receiver,
			})

		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name == nil || ts.Name.Name == "_" {
						continue
					}
					skipIdents[ts.Name] = struct{}{}
					if len(out.Symbols) >= limits.MaxSymbols {
						continue
					}
					kind := KindType
					sig := ""
					switch ts.Type.(type) {
					case *ast.StructType:
						kind = KindStruct
						sig = "type " + formatGoNode(fset, &ast.TypeSpec{
							Name:       ts.Name,
							TypeParams: ts.TypeParams,
							Type:       &ast.Ident{Name: "struct"},
						})
					case *ast.InterfaceType:
						kind = KindInterface
						sig = "type " + formatGoNode(fset, &ast.TypeSpec{
							Name:       ts.Name,
							TypeParams: ts.TypeParams,
							Type:       &ast.Ident{Name: "interface"},
						})
					default:
						sig = "type " + formatGoNode(fset, ts)
					}
					out.Symbols = append(out.Symbols, Symbol{
						Name:      ts.Name.Name,
						Kind:      kind,
						Path:      filePath,
						Line:      fset.Position(ts.Pos()).Line,
						Signature: collapseSignature(sig),
					})
				}

			case token.CONST:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					typeStr := ""
					if vs.Type != nil {
						typeStr = " " + formatGoNode(fset, vs.Type)
					}
					for i, ident := range vs.Names {
						if ident == nil || ident.Name == "_" {
							continue
						}
						skipIdents[ident] = struct{}{}
						if len(out.Symbols) >= limits.MaxSymbols {
							continue
						}
						sig := "const " + ident.Name + typeStr
						if i < len(vs.Values) && vs.Values[i] != nil {
							sig += " = " + formatGoNode(fset, vs.Values[i])
						}
						out.Symbols = append(out.Symbols, Symbol{
							Name:      ident.Name,
							Kind:      KindConst,
							Path:      filePath,
							Line:      fset.Position(ident.Pos()).Line,
							Signature: collapseSignature(sig),
						})
					}
				}
			}
		}
	}

	// 3. References via AST walk (comments and string literals are excluded automatically).
	perSym := make(map[string]int, 64)
	var truncatedSymSet map[string]struct{}
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id == nil {
			return true
		}
		if _, skip := skipIdents[id]; skip {
			return true
		}
		name := id.Name
		if len(name) < 2 || isNoiseIdent(name) {
			return true
		}
		if perSym[name] >= limits.MaxRefsPerSymbol {
			out.RefsTruncated = true
			if truncatedSymSet == nil {
				truncatedSymSet = make(map[string]struct{}, 8)
			}
			truncatedSymSet[strings.ToLower(name)] = struct{}{}
			return true
		}
		if len(out.References) >= limits.MaxRefsPerFile {
			out.RefsTruncated = true
			out.RefsCappedAtFileLimit = true
			return false
		}
		perSym[name]++
		pos := fset.Position(id.Pos())
		line, col, snippet := goPosMeta(lines, pos)
		out.References = append(out.References, Reference{
			Name:    name,
			Kind:    RefKindReference,
			Path:    filePath,
			Line:    line,
			Column:  col,
			Snippet: snippet,
		})
		return true
	})

	if len(truncatedSymSet) > 0 {
		out.TruncatedSymbols = sortedStringKeys(truncatedSymSet)
	}
	return out
}

func sortedStringKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func goPosMeta(lines []string, pos token.Position) (lineNum, col int, snippet string) {
	lineNum = pos.Line
	col = pos.Column
	if lineNum < 1 || lineNum > len(lines) {
		return lineNum, col, ""
	}
	raw := strings.TrimRight(lines[lineNum-1], "\r")
	if pos.Column > 1 {
		byteIdx := pos.Column - 1
		if byteIdx > len(raw) {
			byteIdx = len(raw)
		}
		col = utf8.RuneCountInString(raw[:byteIdx]) + 1
	} else {
		col = 1
	}
	return lineNum, col, trimSnippet(raw)
}

var (
	tsImportFromRe = regexp.MustCompile(`^(?:import|export)\s+(?:type\s+)?(.+?)\s+from\s+["']([^"']+)["']`)
	tsSideImportRe = regexp.MustCompile(`^import\s+["']([^"']+)["']`)
	tsRequireRe    = regexp.MustCompile(`require\(\s*["']([^"']+)["']\s*\)`)

	pyFromImportRe = regexp.MustCompile(`^from\s+([A-Za-z0-9_.]+)\s+import\s+(.+)$`)
	pyImportRe     = regexp.MustCompile(`^import\s+(.+)$`)

	rsUseRe = regexp.MustCompile(`^(?:pub(?:\s*\([^)]*\))?\s+)?use\s+(.+?);`)

	javaImportRe  = regexp.MustCompile(`^import\s+(?:static\s+)?([A-Za-z0-9_.*]+)\s*;`)
	ktImportRe    = regexp.MustCompile(`^import\s+([A-Za-z0-9_.*]+)(?:\s+as\s+([A-Za-z_][A-Za-z0-9_]*))?\s*;?$`)
	swiftImportRe = regexp.MustCompile(`^(?:@[A-Za-z_][A-Za-z0-9_]*\s+)*import\s+(?:(?:typealias|struct|class|enum|protocol|let|var|func)\s+)?([A-Za-z0-9_.]+)`)
	csUsingRe     = regexp.MustCompile(`^using\s+(?:static\s+)?(?:([A-Za-z_][A-Za-z0-9_]*)\s*=\s*)?([A-Za-z0-9_.]+)\s*;`)

	cppIncludeRe   = regexp.MustCompile(`^#\s*include\s*[<"]([^>"]+)[>"]`)
	protoImportRe  = regexp.MustCompile(`^import\s+(?:(?:public|weak)\s+)?["']([^"']+)["']\s*;`)
	identSegmentRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

func analyzeGenericFile(filePath, ext string, src []byte, limits AnalysisLimits) FileAnalysis {
	syms := ExtractSymbols(filePath, src)
	var out FileAnalysis
	if len(syms) > limits.MaxSymbols {
		out.Symbols = syms[:limits.MaxSymbols]
	} else {
		out.Symbols = syms
	}

	type declKey struct {
		name string
		line int
	}
	declSites := make(map[declKey]int, len(syms))
	for _, s := range syms {
		declSites[declKey{name: s.Name, line: s.Line}]++
	}

	isPython := ext == ".py"
	allowDollar := isTSJSExt(ext)
	lines := strings.Split(string(src), "\n")
	inBlock := false
	tripleQuote := ""
	perSym := make(map[string]int, 64)
	var truncatedSymSet map[string]struct{}

	for i, raw := range lines {
		lineNum := i + 1
		rawLine := strings.TrimRight(raw, "\r")
		var code string

		if isPython {
			trimmed := strings.TrimSpace(rawLine)
			if tripleQuote != "" {
				if strings.Contains(trimmed, tripleQuote) {
					tripleQuote = ""
				}
				continue
			}
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.HasPrefix(trimmed, `"""`) || strings.HasPrefix(trimmed, `'''`) {
				q := trimmed[:3]
				if strings.Count(trimmed, q)%2 == 1 {
					tripleQuote = q
				}
				continue
			}
			code = stripPythonComment(rawLine)
		} else {
			var nextBlock bool
			code, nextBlock = stripCStyleCommentsPreserveCols(rawLine, inBlock)
			inBlock = nextBlock
		}

		trimmedCode := strings.TrimSpace(code)
		if trimmedCode == "" {
			continue
		}

		// Extract language-specific imports on this line.
		if imps := extractLineImports(ext, filePath, lineNum, rawLine, trimmedCode); len(imps) > 0 {
			for _, imp := range imps {
				if len(out.Imports) < limits.MaxImports {
					out.Imports = append(out.Imports, imp)
				}
			}
			// Do not emit duplicate bare references on pure import/include/use lines.
			if isPureImportLine(ext, trimmedCode) {
				continue
			}
		}

		masked := maskStringLiterals(code)
		snippet := trimSnippet(rawLine)
		scanIdentifiers(masked, allowDollar, func(name string, byteStart int) bool {
			if len(name) < 2 || isNoiseIdent(name) {
				return true
			}
			dk := declKey{name: name, line: lineNum}
			if declSites[dk] > 0 {
				declSites[dk]--
				return true
			}
			if perSym[name] >= limits.MaxRefsPerSymbol {
				out.RefsTruncated = true
				if truncatedSymSet == nil {
					truncatedSymSet = make(map[string]struct{}, 8)
				}
				truncatedSymSet[strings.ToLower(name)] = struct{}{}
				return true
			}
			if len(out.References) >= limits.MaxRefsPerFile {
				out.RefsTruncated = true
				out.RefsCappedAtFileLimit = true
				return false
			}
			perSym[name]++
			col := utf8.RuneCountInString(rawLine[:min(byteStart, len(rawLine))]) + 1
			out.References = append(out.References, Reference{
				Name:    name,
				Kind:    RefKindReference,
				Path:    filePath,
				Line:    lineNum,
				Column:  col,
				Snippet: snippet,
			})
			return true
		})
	}

	if len(truncatedSymSet) > 0 {
		out.TruncatedSymbols = sortedStringKeys(truncatedSymSet)
	}
	return out
}

func isTSJSExt(ext string) bool {
	switch ext {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

func isPureImportLine(ext, trimmed string) bool {
	switch {
	case isTSJSExt(ext):
		return strings.HasPrefix(trimmed, "import ") || (strings.HasPrefix(trimmed, "export ") && strings.Contains(trimmed, " from "))
	case ext == ".py":
		return strings.HasPrefix(trimmed, "import ") || strings.HasPrefix(trimmed, "from ")
	case ext == ".rs":
		return strings.HasPrefix(trimmed, "use ") || (strings.HasPrefix(trimmed, "pub ") && strings.Contains(trimmed, " use "))
	case ext == ".java", ext == ".cs", ext == ".kt", ext == ".kts":
		return strings.HasPrefix(trimmed, "import ") || strings.HasPrefix(trimmed, "using ") || strings.HasPrefix(trimmed, "package ")
	case ext == ".swift":
		return strings.HasPrefix(trimmed, "import ") || (strings.HasPrefix(trimmed, "@") && strings.Contains(trimmed, " import "))
	case ext == ".proto":
		return strings.HasPrefix(trimmed, "import ")
	default:
		return strings.HasPrefix(trimmed, "#include") || strings.HasPrefix(trimmed, "# include")
	}
}

func extractLineImports(ext, filePath string, lineNum int, rawLine, trimmed string) []Import {
	snippet := trimSnippet(rawLine)
	col := leadingRuneColumn(rawLine)

	switch {
	case isTSJSExt(ext):
		if m := tsImportFromRe.FindStringSubmatch(trimmed); len(m) == 3 {
			clause, target := strings.TrimSpace(m[1]), m[2]
			names := parseTSImportClause(clause)
			if len(names) == 0 {
				if base := ImportTargetBaseName(target); base != "" {
					names = []string{base}
				}
			}
			out := make([]Import, 0, len(names))
			for _, name := range names {
				out = append(out, Import{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			return out
		}
		if m := tsSideImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}
		if m := tsRequireRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".py":
		if m := pyFromImportRe.FindStringSubmatch(trimmed); len(m) == 3 {
			target := m[1]
			items := strings.Trim(strings.TrimSpace(m[2]), "()")
			var out []Import
			for _, part := range strings.Split(items, ",") {
				part = strings.TrimSpace(part)
				if part == "" || part == "*" {
					continue
				}
				fields := strings.Fields(part)
				if len(fields) >= 3 && fields[1] == "as" {
					out = append(out,
						Import{Name: fields[0], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
						Import{Name: fields[2], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
					)
				} else if len(fields) >= 1 {
					out = append(out, Import{Name: fields[0], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
				}
			}
			return out
		}
		if m := pyImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			var out []Import
			for _, part := range strings.Split(m[1], ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				fields := strings.Fields(part)
				if len(fields) == 0 {
					continue
				}
				target := fields[0]
				name := ImportTargetBaseName(target)
				if len(fields) >= 3 && fields[1] == "as" {
					name = fields[2]
				}
				out = append(out, Import{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			return out
		}

	case ext == ".rs":
		if m := rsUseRe.FindStringSubmatch(trimmed); len(m) == 2 {
			spec := strings.TrimSpace(m[1])
			return parseRustUse(spec, filePath, lineNum, col, snippet)
		}

	case ext == ".java":
		if m := javaImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			name := ImportTargetBaseName(strings.TrimSuffix(target, ".*"))
			return []Import{{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".kt", ext == ".kts":
		if m := ktImportRe.FindStringSubmatch(trimmed); len(m) >= 2 {
			target := m[1]
			clean := strings.TrimSuffix(target, ".*")
			base := clean
			if idx := strings.LastIndexByte(clean, '.'); idx >= 0 {
				base = clean[idx+1:]
			}
			alias := ""
			if len(m) >= 3 {
				alias = strings.TrimSpace(m[2])
			}
			var out []Import
			if base != "" {
				out = append(out, Import{Name: base, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			if alias != "" && alias != base {
				out = append(out, Import{Name: alias, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			return out
		}

	case ext == ".swift":
		if m := swiftImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".cs":
		if m := csUsingRe.FindStringSubmatch(trimmed); len(m) == 3 {
			target := m[2]
			name := m[1]
			if name == "" {
				name = ImportTargetBaseName(target)
			}
			return []Import{{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".proto":
		if m := protoImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	default:
		if m := cppIncludeRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}
	}
	return nil
}

func parseTSImportClause(clause string) []string {
	var names []string
	seen := make(map[string]struct{})
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" || n == "*" || n == "type" || n == "as" || n == "default" {
			return
		}
		if _, ok := seen[n]; ok {
			return
		}
		seen[n] = struct{}{}
		names = append(names, n)
	}

	// Extract braced bindings: { Foo, Bar as Baz, type Qux }
	if l := strings.Index(clause, "{"); l >= 0 {
		if r := strings.Index(clause[l+1:], "}"); r >= 0 {
			inner := clause[l+1 : l+1+r]
			for _, item := range strings.Split(inner, ",") {
				item = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(item), "type "))
				if item == "" {
					continue
				}
				fields := strings.Fields(item)
				if len(fields) >= 3 && fields[1] == "as" {
					add(fields[0])
					add(fields[2])
				} else if len(fields) >= 1 {
					add(fields[0])
				}
			}
			clause = strings.TrimSpace(clause[:l] + " " + clause[l+1+r+1:])
		}
	}

	// Handle remaining default or "* as Name" parts.
	for _, part := range strings.Split(clause, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Fields(part)
		if len(fields) >= 3 && fields[0] == "*" && fields[1] == "as" {
			add(fields[2])
		} else if len(fields) == 1 {
			add(fields[0])
		}
	}
	return names
}

func parseRustUse(spec, filePath string, lineNum, col int, snippet string) []Import {
	if l := strings.Index(spec, "{"); l >= 0 {
		if r := strings.LastIndex(spec, "}"); r > l {
			prefix := strings.TrimSuffix(strings.TrimSpace(spec[:l]), "::")
			inner := spec[l+1 : r]
			var out []Import
			for _, item := range strings.Split(inner, ",") {
				item = strings.TrimSpace(item)
				if item == "" || item == "*" {
					continue
				}
				if item == "self" {
					if idx := strings.LastIndex(prefix, "::"); idx >= 0 {
						out = append(out, Import{Name: prefix[idx+2:], Target: prefix, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
					} else if prefix != "" {
						out = append(out, Import{Name: prefix, Target: prefix, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
					}
					continue
				}
				fields := strings.Fields(item)
				if len(fields) >= 3 && fields[1] == "as" {
					orig := fields[0]
					if idx := strings.LastIndex(orig, "::"); idx >= 0 {
						orig = orig[idx+2:]
					}
					target := prefix + "::" + fields[0]
					out = append(out,
						Import{Name: orig, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
						Import{Name: fields[2], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
					)
				} else if len(fields) >= 1 {
					orig := fields[0]
					if idx := strings.LastIndex(orig, "::"); idx >= 0 {
						orig = orig[idx+2:]
					}
					out = append(out, Import{Name: orig, Target: prefix + "::" + fields[0], Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
				}
			}
			return out
		}
	}
	fields := strings.Fields(spec)
	if len(fields) >= 3 && fields[1] == "as" {
		target := fields[0]
		orig := target
		if idx := strings.LastIndex(orig, "::"); idx >= 0 {
			orig = orig[idx+2:]
		}
		return []Import{
			{Name: orig, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
			{Name: fields[2], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
		}
	}
	name := spec
	if idx := strings.LastIndex(name, "::"); idx >= 0 {
		name = name[idx+2:]
	}
	if name == "*" || !identSegmentRe.MatchString(name) {
		return nil
	}
	return []Import{{Name: name, Target: spec, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
}

// stripCStyleCommentsPreserveCols replaces // and /* ... */ comments with
// spaces so byte and rune column offsets of remaining code tokens remain exact.
func stripCStyleCommentsPreserveCols(line string, inBlock bool) (string, bool) {
	b := make([]byte, len(line))
	inSingle, inDouble, inTick := false, false, false
	for i := 0; i < len(line); i++ {
		if inBlock {
			b[i] = ' '
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				b[i+1] = ' '
				inBlock = false
				i++
			}
			continue
		}
		ch := line[i]
		if inSingle {
			b[i] = ch
			if ch == '\\' && i+1 < len(line) {
				i++
				b[i] = line[i]
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			b[i] = ch
			if ch == '\\' && i+1 < len(line) {
				i++
				b[i] = line[i]
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inTick {
			b[i] = ch
			if ch == '\\' && i+1 < len(line) {
				i++
				b[i] = line[i]
			} else if ch == '`' {
				inTick = false
			}
			continue
		}
		if ch == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				for j := i; j < len(line); j++ {
					b[j] = ' '
				}
				break
			}
			if line[i+1] == '*' {
				b[i] = ' '
				b[i+1] = ' '
				inBlock = true
				i++
				continue
			}
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inTick = true
		}
		b[i] = ch
	}
	return string(b), inBlock
}

// maskStringLiterals replaces quoted string contents with spaces while keeping
// exact byte lengths so identifier scanning ignores string literals without
// shifting column numbers.
func maskStringLiterals(code string) string {
	b := make([]byte, len(code))
	inQuote := byte(0)
	for i := 0; i < len(code); i++ {
		ch := code[i]
		if inQuote != 0 {
			b[i] = ' '
			if ch == '\\' && i+1 < len(code) {
				i++
				b[i] = ' '
			} else if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			inQuote = ch
			b[i] = ' '
			continue
		}
		b[i] = ch
	}
	return string(b)
}

func scanIdentifiers(code string, allowDollar bool, fn func(name string, byteStart int) bool) {
	n := len(code)
	for i := 0; i < n; {
		ch := code[i]
		if !isIdentStart(ch, allowDollar) {
			i++
			continue
		}
		start := i
		i++
		for i < n && isIdentPart(code[i], allowDollar) {
			i++
		}
		if !fn(code[start:i], start) {
			return
		}
	}
}

func isIdentStart(ch byte, allowDollar bool) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_' || (allowDollar && ch == '$')
}

func isIdentPart(ch byte, allowDollar bool) bool {
	return isIdentStart(ch, allowDollar) || (ch >= '0' && ch <= '9')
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

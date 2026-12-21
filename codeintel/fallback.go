package codeintel

import (
	"context"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/codesearch"
)

// FallbackEnv provides read-only repository and symbol-index access for Tier-1
// zero-config import- and scope-aware resolution.
type FallbackEnv struct {
	ReadFile          func(ctx context.Context, canonicalPath string) ([]byte, bool)
	ListDirFiles      func(ctx context.Context, dirPath string) ([]string, error)
	QueryDeclarations func(ctx context.Context, symbolName string, limit int) ([]codesearch.Symbol, error)
	QueryReferences   func(ctx context.Context, symbolName string, limit int) ([]codesearch.Reference, error)
}

// HeuristicResult holds Tier-1 resolved symbol metadata and locations.
type HeuristicResult struct {
	Symbol          string
	DisplayName     string
	Kind            string
	HoverMarkdown   string
	Definitions     []SymbolLocation
	Implementations []SymbolLocation
	References      []SymbolLocation
	TotalReferences int32
}

// ExtractHeuristicOccurrences extracts clickable symbol spans from a source
// file when no SCIP index covers it. Coordinates are 1-based (start_col
// inclusive, end_col exclusive).
func ExtractHeuristicOccurrences(filePath string, src []byte) []FileOccurrence {
	if !codesearch.SupportsSymbols(filePath) || len(src) == 0 {
		return nil
	}
	ext := strings.ToLower(path.Ext(path.Base(filePath)))
	if ext == ".go" {
		return extractGoHeuristicOccurrences(filePath, src)
	}
	return extractGenericHeuristicOccurrences(filePath, src)
}

// ResolveHeuristic performs Tier-1 zero-config import- and scope-aware symbol
// resolution at 1-based (line, col) in filePath.
func ResolveHeuristic(
	ctx context.Context,
	filePath string,
	src []byte,
	line, col int32,
	symbolHint string,
	refLimit int,
	env FallbackEnv,
) *HeuristicResult {
	if refLimit <= 0 {
		refLimit = 100
	}
	ext := strings.ToLower(path.Ext(path.Base(filePath)))
	if ext == ".go" {
		if res := resolveGoHeuristic(ctx, filePath, src, line, col, symbolHint, refLimit, env); res != nil {
			return res
		}
	}
	return resolveGenericHeuristic(ctx, filePath, ext, src, line, col, symbolHint, refLimit, env)
}

func collectHeuristicReferences(ctx context.Context, symbolName string, limit int, env FallbackEnv) ([]SymbolLocation, int32) {
	if env.QueryReferences == nil || symbolName == "" {
		return nil, 0
	}
	refs, err := env.QueryReferences(ctx, symbolName, limit+1)
	if err != nil || len(refs) == 0 {
		return nil, 0
	}
	total := int32(len(refs))
	if len(refs) > limit {
		refs = refs[:limit]
	}
	out := make([]SymbolLocation, 0, len(refs))
	for _, r := range refs {
		if r.Kind == codesearch.RefKindDeclaration {
			continue
		}
		sc := int32(r.Column)
		if sc < 1 {
			sc = 1
		}
		out = append(out, SymbolLocation{
			Path:      r.Path,
			StartLine: int32(r.Line),
			StartCol:  sc,
			EndLine:   int32(r.Line),
			EndCol:    sc + int32(utf8.RuneCountInString(r.Name)),
		})
	}
	return out, total
}

func symbolToLocation(sym codesearch.Symbol) SymbolLocation {
	return SymbolLocation{
		Path:      sym.Path,
		StartLine: int32(sym.Line),
		StartCol:  1,
		EndLine:   int32(sym.Line),
		EndCol:    1 + int32(utf8.RuneCountInString(sym.Name)),
	}
}

func formatHeuristicHover(ext, signature string) string {
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return ""
	}
	lang := strings.TrimPrefix(ext, ".")
	switch lang {
	case "tsx", "mts", "cts":
		lang = "ts"
	case "jsx", "mjs", "cjs":
		lang = "js"
	case "py":
		lang = "python"
	case "rs":
		lang = "rust"
	case "kt", "kts":
		lang = "kotlin"
	case "swift":
		lang = "swift"
	}
	return "```" + lang + "\n" + sig + "\n```"
}

func runeColForByteOffset(line string, byteOffset int) int32 {
	if byteOffset <= 0 {
		return 1
	}
	if byteOffset > len(line) {
		byteOffset = len(line)
	}
	return int32(utf8.RuneCountInString(line[:byteOffset]) + 1)
}

func findIdentSpanOnLine(line, ident string) (int32, int32) {
	if ident == "" {
		return 1, 1
	}
	start := 0
	for {
		idx := strings.Index(line[start:], ident)
		if idx < 0 {
			break
		}
		abs := start + idx
		end := abs + len(ident)
		leftOK := abs == 0 || !isIdentRune(rune(line[abs-1]))
		rightOK := end == len(line) || !isIdentRune(rune(line[end]))
		if leftOK && rightOK {
			sc := runeColForByteOffset(line, abs)
			return sc, sc + int32(utf8.RuneCountInString(ident))
		}
		start = abs + 1
	}
	return 1, 1 + int32(utf8.RuneCountInString(ident))
}

func extractIdentifierAt(line string, col int32) (ident, qualifier string) {
	runes := []rune(line)
	if len(runes) == 0 || col < 1 {
		return "", ""
	}
	idx := int(col - 1)
	if idx >= len(runes) {
		idx = len(runes) - 1
	}
	if !isIdentRune(runes[idx]) {
		if idx > 0 && isIdentRune(runes[idx-1]) {
			idx--
		} else {
			return "", ""
		}
	}
	start := idx
	for start > 0 && isIdentRune(runes[start-1]) {
		start--
	}
	end := idx + 1
	for end < len(runes) && isIdentRune(runes[end]) {
		end++
	}
	ident = string(runes[start:end])

	// Check for preceding `qual.` or `qual::`.
	if start >= 2 && runes[start-1] == '.' {
		qEnd := start - 1
		qStart := qEnd
		for qStart > 0 && isIdentRune(runes[qStart-1]) {
			qStart--
		}
		if qStart < qEnd {
			qualifier = string(runes[qStart:qEnd])
		}
	} else if start >= 3 && runes[start-1] == ':' && runes[start-2] == ':' {
		qEnd := start - 2
		qStart := qEnd
		for qStart > 0 && isIdentRune(runes[qStart-1]) {
			qStart--
		}
		if qStart < qEnd {
			qualifier = string(runes[qStart:qEnd])
		}
	}
	return ident, qualifier
}

func isIdentRune(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

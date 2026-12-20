package codesearch

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path"
	"strings"
)

const (
	KindFunction  = "function"
	KindMethod    = "method"
	KindType      = "type"
	KindStruct    = "struct"
	KindInterface = "interface"
	KindClass     = "class"
	KindConst     = "const"

	maxSignatureLen = 220
)

// Symbol describes a single extracted declaration at a specific file and line.
type Symbol struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Signature string `json:"signature"`
	Receiver  string `json:"receiver,omitempty"`
}

var controlKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"return": true, "new": true, "throw": true, "else": true, "do": true,
	"try": true, "finally": true, "case": true, "default": true, "delete": true,
	"typeof": true, "await": true, "super": true, "this": true, "yield": true,
	"sizeof": true, "alignof": true, "static_assert": true, "decltype": true,
}

// ValidKinds lists the canonical symbol kind filter values.
func ValidKinds() []string {
	return []string{
		KindFunction,
		KindType,
		KindStruct,
		KindInterface,
		KindClass,
		KindMethod,
		KindConst,
	}
}

// NormalizeKind validates and normalizes a user-supplied symbol kind filter.
// An empty string returns ("", true) meaning no kind filter.
func NormalizeKind(raw string) (string, bool) {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case "":
		return "", true
	case "func", "fn", KindFunction:
		return KindFunction, true
	case KindMethod:
		return KindMethod, true
	case KindType:
		return KindType, true
	case KindStruct:
		return KindStruct, true
	case KindInterface:
		return KindInterface, true
	case KindClass:
		return KindClass, true
	case "constant", KindConst:
		return KindConst, true
	default:
		return "", false
	}
}

// SupportsSymbols reports whether ExtractSymbols has a parser or language
// matcher for filePath.
func SupportsSymbols(filePath string) bool {
	switch strings.ToLower(path.Ext(path.Base(filePath))) {
	case ".go",
		".ts", ".tsx", ".mts", ".cts",
		".js", ".jsx", ".mjs", ".cjs",
		".py",
		".rs",
		".java", ".cs",
		".kt", ".kts",
		".swift",
		".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh",
		".proto":
		return true
	default:
		return false
	}
}

// ExtractSymbols extracts top-level and member declarations from a single file.
// Go files are parsed with go/parser and go/ast for exact AST fidelity; other
// supported languages use comment-aware, indentation/scope-aware matchers.
func ExtractSymbols(filePath string, src []byte) []Symbol {
	switch strings.ToLower(path.Ext(path.Base(filePath))) {
	case ".go":
		return extractGoSymbols(filePath, src)
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return extractTSJSSymbols(filePath, src)
	case ".py":
		return extractPythonSymbols(filePath, src)
	case ".rs":
		return extractRustSymbols(filePath, src)
	case ".java", ".cs":
		return extractJavaCSharpSymbols(filePath, src)
	case ".kt", ".kts":
		return extractKotlinSymbols(filePath, src)
	case ".swift":
		return extractSwiftSymbols(filePath, src)
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh":
		return extractCCppSymbols(filePath, src)
	case ".proto":
		return extractProtoSymbols(filePath, src)
	default:
		return nil
	}
}

func extractGoSymbols(filePath string, src []byte) []Symbol {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, filePath, src, parser.SkipObjectResolution)
	if file == nil {
		return nil
	}
	var out []Symbol
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "_" {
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
			out = append(out, Symbol{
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
					out = append(out, Symbol{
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
						sig := "const " + ident.Name + typeStr
						if i < len(vs.Values) && vs.Values[i] != nil {
							sig += " = " + formatGoNode(fset, vs.Values[i])
						}
						out = append(out, Symbol{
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
	return out
}

func formatGoNode(fset *token.FileSet, node any) string {
	var buf bytes.Buffer
	cfg := printer.Config{Mode: printer.UseSpaces, Tabwidth: 4}
	if err := cfg.Fprint(&buf, fset, node); err != nil {
		return ""
	}
	return buf.String()
}

func collapseSignature(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(s), maxSignatureLen))
	inSpace := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(r)
		if b.Len() >= maxSignatureLen {
			return strings.TrimSpace(b.String()) + "…"
		}
	}
	return strings.TrimSpace(b.String())
}

// stripCStyleComments removes // line comments and /* ... */ block comments
// from line, returning the code portion and updated inBlock state.
// String literals are respected on the same line so "/*" inside strings does
// not start a comment.
func stripCStyleComments(line string, inBlock bool) (string, bool) {
	var b strings.Builder
	b.Grow(len(line))
	inSingle := false
	inDouble := false
	inTick := false
	for i := 0; i < len(line); i++ {
		if inBlock {
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		ch := line[i]
		if inSingle {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(line) {
				i++
				b.WriteByte(line[i])
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(line) {
				i++
				b.WriteByte(line[i])
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inTick {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(line) {
				i++
				b.WriteByte(line[i])
			} else if ch == '`' {
				inTick = false
			}
			continue
		}
		if ch == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				break
			}
			if line[i+1] == '*' {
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
		b.WriteByte(ch)
	}
	return b.String(), inBlock
}

// countBraces returns the net { minus } delta in code, ignoring braces inside
// single/double/backtick quoted strings.
func countBraces(code string) (opens, closes int) {
	inSingle, inDouble, inTick := false, false, false
	for i := 0; i < len(code); i++ {
		ch := code[i]
		if inSingle {
			if ch == '\\' {
				i++
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '\\' {
				i++
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inTick {
			if ch == '\\' {
				i++
			} else if ch == '`' {
				inTick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inTick = true
		case '{':
			opens++
		case '}':
			closes++
		}
	}
	return opens, closes
}

func trimBraceTail(line string) string {
	s := strings.TrimSpace(line)
	if idx := strings.Index(s, "{"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return collapseSignature(strings.TrimSuffix(s, ";"))
}

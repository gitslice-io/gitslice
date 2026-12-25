package codesearch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"unicode/utf8"
)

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

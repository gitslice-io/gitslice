// Go AST-based declaration extractor for semantic changeset impact and code maps.
package codeintel

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"
	"unicode/utf8"
)

func extractGoDeclarations(canonicalPath string, src []byte) ([]FileDeclaration, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, canonicalPath, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil || file == nil || file.Name == nil {
		return nil, false
	}
	lines := strings.Split(string(src), "\n")
	var out []FileDeclaration

	identRange := func(id *ast.Ident) SourceRange {
		pos := fset.Position(id.Pos())
		line := int32(pos.Line)
		col := int32(1)
		if pos.Line >= 1 && pos.Line <= len(lines) {
			col = runeColForByteOffset(lines[pos.Line-1], pos.Column-1)
		}
		return SourceRange{
			StartLine: line,
			StartCol:  col,
			EndLine:   line,
			EndCol:    col + int32(utf8.RuneCountInString(id.Name)),
		}
	}

	declRange := func(n ast.Node) SourceRange {
		sp := fset.Position(n.Pos())
		ep := fset.Position(n.End())
		return SourceRange{
			StartLine: int32(sp.Line),
			StartCol:  1,
			EndLine:   int32(ep.Line),
			EndCol:    1,
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "_" {
				continue
			}
			kind := "function"
			receiver := ""
			var normRecv *ast.FieldList
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				receiver = collapseWhitespace(printGoNodeClean(fset, d.Recv.List[0].Type))
				// Normalize receiver without variable name so renaming `s *Svc` -> `svc *Svc`
				// is not misclassified as a signature change.
				normRecv = &ast.FieldList{
					List: []*ast.Field{{Type: d.Recv.List[0].Type}},
				}
			}
			header := &ast.FuncDecl{
				Recv: d.Recv,
				Name: d.Name,
				Type: d.Type,
			}
			normHeader := &ast.FuncDecl{
				Recv: normRecv,
				Name: d.Name,
				Type: d.Type,
			}
			displaySig := truncateRunes(collapseWhitespace(printGoNodeClean(fset, header)), maxDisplaySignatureRunes)
			fullSig := printGoNodeClean(fset, normHeader)
			bodyNorm := ""
			if d.Body != nil {
				bodyNorm = printGoNodeClean(fset, d.Body)
			}
			vis := VisibilityPrivate
			if ast.IsExported(d.Name.Name) {
				vis = VisibilityPublic
			}
			doc := ""
			if d.Doc != nil {
				doc = firstDocLine(d.Doc.Text())
			}
			out = append(out, FileDeclaration{
				Name:             d.Name.Name,
				Kind:             kind,
				Receiver:         receiver,
				Visibility:       vis,
				NameRange:        identRange(d.Name),
				DeclRange:        declRange(d),
				DisplaySignature: displaySig,
				SignatureHash:    hashSemanticString("go:sig", fullSig),
				BodyHash:         hashSemanticString("go:body", bodyNorm),
				DocSummary:       doc,
			})

		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, sp := range d.Specs {
					ts, ok := sp.(*ast.TypeSpec)
					if !ok || ts.Name == nil || ts.Name.Name == "_" {
						continue
					}
					kind := "type"
					var disp string
					switch ts.Type.(type) {
					case *ast.StructType:
						kind = "struct"
						disp = "type " + printGoNodeClean(fset, &ast.TypeSpec{
							Name:       ts.Name,
							TypeParams: ts.TypeParams,
							Type:       &ast.Ident{Name: "struct"},
						})
					case *ast.InterfaceType:
						kind = "interface"
						disp = "type " + printGoNodeClean(fset, &ast.TypeSpec{
							Name:       ts.Name,
							TypeParams: ts.TypeParams,
							Type:       &ast.Ident{Name: "interface"},
						})
					default:
						disp = "type " + printGoNodeClean(fset, ts)
					}
					// Fingerprint the COMPLETE normalized type spec (including unexported fields
					// that affect Go struct comparability/size, without comments).
					cleanTS := &ast.TypeSpec{
						Name:       ts.Name,
						TypeParams: ts.TypeParams,
						Assign:     ts.Assign,
						Type:       ts.Type,
					}
					fullSig := "type " + printGoNodeClean(fset, cleanTS)
					vis := VisibilityPrivate
					if ast.IsExported(ts.Name.Name) {
						vis = VisibilityPublic
					}
					doc := ""
					if ts.Doc != nil {
						doc = firstDocLine(ts.Doc.Text())
					} else if d.Doc != nil && len(d.Specs) == 1 {
						doc = firstDocLine(d.Doc.Text())
					}
					out = append(out, FileDeclaration{
						Name:             ts.Name.Name,
						Kind:             kind,
						Visibility:       vis,
						NameRange:        identRange(ts.Name),
						DeclRange:        declRange(ts),
						DisplaySignature: truncateRunes(collapseWhitespace(disp), maxDisplaySignatureRunes),
						SignatureHash:    hashSemanticString("go:type", fullSig),
						BodyHash:         "",
						DocSummary:       doc,
					})
				}

			case token.CONST, token.VAR:
				kind := "const"
				kw := "const"
				if d.Tok == token.VAR {
					kind = "variable"
					kw = "var"
				}
				// Track iota/implicit value context across a const block.
				hasIotaBlock := false
				if d.Tok == token.CONST {
					for _, sp := range d.Specs {
						if vs, ok := sp.(*ast.ValueSpec); ok {
							if len(vs.Values) == 0 || goExprUsesIota(vs.Values) {
								hasIotaBlock = true
								break
							}
						}
					}
				}
				blockContext := ""
				if hasIotaBlock {
					cleanGD := &ast.GenDecl{Tok: token.CONST, Lparen: d.Lparen, Rparen: d.Rparen, Specs: make([]ast.Spec, 0, len(d.Specs))}
					for _, sp := range d.Specs {
						if vs, ok := sp.(*ast.ValueSpec); ok {
							cleanGD.Specs = append(cleanGD.Specs, &ast.ValueSpec{Names: vs.Names, Type: vs.Type, Values: vs.Values})
						}
					}
					blockContext = printGoNodeClean(fset, cleanGD)
				}
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					typeStr := ""
					if vs.Type != nil {
						typeStr = printGoNodeClean(fset, vs.Type)
					}
					for idx, name := range vs.Names {
						if name == nil || name.Name == "_" {
							continue
						}
						valStr := ""
						if idx < len(vs.Values) {
							valStr = printGoNodeClean(fset, vs.Values[idx])
						}
						disp := kw + " " + name.Name
						if typeStr != "" {
							disp += " " + typeStr
						}
						// For constants, the value is part of the API contract.
						// For vars with an explicit type, only name+type is the signature and the
						// initializer is the body; for untyped vars, the initializer determines the type.
						var sigInput, bodyInput string
						if d.Tok == token.CONST {
							if hasIotaBlock {
								sigInput = name.Name + "|" + blockContext
							} else {
								sigInput = disp + " = " + valStr
							}
						} else if typeStr != "" {
							sigInput = disp
							bodyInput = valStr
						} else {
							sigInput = disp + " = " + valStr
						}
						vis := VisibilityPrivate
						if ast.IsExported(name.Name) {
							vis = VisibilityPublic
						}
						doc := ""
						if vs.Doc != nil {
							doc = firstDocLine(vs.Doc.Text())
						} else if d.Doc != nil && len(d.Specs) == 1 && len(vs.Names) == 1 {
							doc = firstDocLine(d.Doc.Text())
						}
						out = append(out, FileDeclaration{
							Name:             name.Name,
							Kind:             kind,
							Visibility:       vis,
							NameRange:        identRange(name),
							DeclRange:        declRange(vs),
							DisplaySignature: truncateRunes(collapseWhitespace(disp), maxDisplaySignatureRunes),
							SignatureHash:    hashSemanticString("go:"+kind, sigInput),
							BodyHash:         hashSemanticString("go:body", bodyInput),
							DocSummary:       doc,
						})
					}
				}
			}
		}
	}
	return out, true
}

// printGoNodeClean renders a Go AST node with normalized whitespace and zero
// comments (using a fresh FileSet so comment positions from the source FileSet
// are not attached).
func printGoNodeClean(fset *token.FileSet, node ast.Node) string {
	if node == nil {
		return ""
	}
	var buf bytes.Buffer
	cfg := printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 4}
	if err := cfg.Fprint(&buf, fset, node); err != nil {
		return ""
	}
	return collapseWhitespace(stripGoNodeComments(buf.String()))
}

func stripGoNodeComments(src string) string {
	// Re-lex with go/scanner without comments to guarantee comment-free canonical tokens.
	return stripCLikeCommentsPreserveStrings(src, false)
}

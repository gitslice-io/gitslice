// Go public export surface extractor for early-cutoff fingerprinting using go/ast.
package codeintel

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"path"
	"sort"
	"strings"
)

func extractGoExportSurface(canonicalPath string, src []byte) (string, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, canonicalPath, src, parser.SkipObjectResolution)
	if err != nil || file == nil || file.Name == nil {
		return "", false
	}

	// Collect type definitions by name so unexported structs embedded inside
	// exported structs have their promoted exported fields included.
	typeSpecsByName := make(map[string]*ast.TypeSpec, 16)
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, sp := range gd.Specs {
			if ts, ok := sp.(*ast.TypeSpec); ok && ts.Name != nil {
				typeSpecsByName[ts.Name.Name] = ts
			}
		}
	}
	embeddedUnexported := make(map[string]bool)
	var collectEmbedded func(expr ast.Expr)
	collectEmbedded = func(expr ast.Expr) {
		st, ok := expr.(*ast.StructType)
		if !ok || st.Fields == nil {
			return
		}
		for _, f := range st.Fields.List {
			if len(f.Names) != 0 {
				continue
			}
			name := unwrapGoEmbeddedIdent(f.Type)
			if name != "" && !ast.IsExported(name) && !embeddedUnexported[name] {
				if ts, exists := typeSpecsByName[name]; exists {
					embeddedUnexported[name] = true
					collectEmbedded(ts.Type)
				}
			}
		}
	}
	for name, ts := range typeSpecsByName {
		if ast.IsExported(name) {
			collectEmbedded(ts.Type)
		}
	}

	usedIdents := make(map[string]bool, 32)
	recordSelectors := func(n ast.Node) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			if se, ok := cur.(*ast.SelectorExpr); ok {
				if id, ok := se.X.(*ast.Ident); ok {
					usedIdents[id.Name] = true
				}
			}
			return true
		})
	}

	var declStrings []string
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || !ast.IsExported(d.Name.Name) {
				continue
			}
			stripped := &ast.FuncDecl{
				Recv: d.Recv,
				Name: d.Name,
				Type: d.Type,
				Body: nil,
			}
			recordSelectors(stripped)
			declStrings = append(declStrings, normalizeGoASTNode(fset, stripped))

		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, sp := range d.Specs {
					ts, ok := sp.(*ast.TypeSpec)
					if !ok || ts.Name == nil {
						continue
					}
					if !ast.IsExported(ts.Name.Name) && !embeddedUnexported[ts.Name.Name] {
						continue
					}
					sanitized := sanitizeGoTypeSpec(ts)
					recordSelectors(sanitized)
					gd := &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{sanitized}}
					declStrings = append(declStrings, normalizeGoASTNode(fset, gd))
				}

			case token.CONST:
				hasExported := false
				keepWholeBlock := false
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, n := range vs.Names {
						if n != nil && ast.IsExported(n.Name) {
							hasExported = true
						}
					}
					if len(vs.Values) == 0 || goExprUsesIota(vs.Values) {
						keepWholeBlock = true
					}
				}
				if !hasExported {
					continue
				}
				if keepWholeBlock {
					cleanGD := &ast.GenDecl{Tok: token.CONST, Lparen: d.Lparen, Rparen: d.Rparen, Specs: make([]ast.Spec, 0, len(d.Specs))}
					for _, sp := range d.Specs {
						if vs, ok := sp.(*ast.ValueSpec); ok {
							cleanGD.Specs = append(cleanGD.Specs, &ast.ValueSpec{
								Names:  vs.Names,
								Type:   vs.Type,
								Values: vs.Values,
							})
						}
					}
					recordSelectors(cleanGD)
					declStrings = append(declStrings, normalizeGoASTNode(fset, cleanGD))
					continue
				}
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, n := range vs.Names {
						if n == nil || !ast.IsExported(n.Name) {
							continue
						}
						var vals []ast.Expr
						if i < len(vs.Values) {
							vals = []ast.Expr{vs.Values[i]}
						}
						single := &ast.GenDecl{
							Tok: token.CONST,
							Specs: []ast.Spec{&ast.ValueSpec{
								Names:  []*ast.Ident{n},
								Type:   vs.Type,
								Values: vals,
							}},
						}
						recordSelectors(single)
						declStrings = append(declStrings, normalizeGoASTNode(fset, single))
					}
				}

			case token.VAR:
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, n := range vs.Names {
						if n == nil || !ast.IsExported(n.Name) {
							continue
						}
						var vals []ast.Expr
						// Keep initializer only when the variable type is inferred.
						if vs.Type == nil {
							if i < len(vs.Values) {
								vals = []ast.Expr{vs.Values[i]}
							} else if len(vs.Values) > 0 {
								vals = vs.Values
							}
						}
						single := &ast.GenDecl{
							Tok: token.VAR,
							Specs: []ast.Spec{&ast.ValueSpec{
								Names:  []*ast.Ident{n},
								Type:   vs.Type,
								Values: vals,
							}},
						}
						recordSelectors(single)
						declStrings = append(declStrings, normalizeGoASTNode(fset, single))
					}
				}
			}
		}
	}

	var usedImports []string
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		impPath := strings.Trim(imp.Path.Value, "\"`")
		alias := ""
		if imp.Name != nil {
			alias = imp.Name.Name
		} else {
			alias = goDefaultImportAlias(impPath)
		}
		if alias == "_" {
			continue
		}
		if alias == "." || usedIdents[alias] {
			usedImports = append(usedImports, alias+" "+impPath)
		}
	}
	sort.Strings(usedImports)
	sort.Strings(declStrings)

	var b strings.Builder
	b.WriteString("pkg ")
	b.WriteString(file.Name.Name)
	b.WriteByte('\n')
	for _, imp := range usedImports {
		b.WriteString("imp ")
		b.WriteString(imp)
		b.WriteByte('\n')
	}
	for _, d := range declStrings {
		b.WriteString(d)
		b.WriteByte('\n')
	}
	return b.String(), true
}

func unwrapGoEmbeddedIdent(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}

func goDefaultImportAlias(impPath string) string {
	base := path.Base(impPath)
	// Handle semantic import versioning like foo/bar/v2.
	if len(base) >= 2 && base[0] == 'v' {
		allDigits := true
		for i := 1; i < len(base); i++ {
			if base[i] < '0' || base[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			parent := path.Base(path.Dir(impPath))
			if parent != "." && parent != "/" && parent != "" {
				base = parent
			}
		}
	}
	return base
}

func goExprUsesIota(exprs []ast.Expr) bool {
	found := false
	for _, e := range exprs {
		ast.Inspect(e, func(n ast.Node) bool {
			if found {
				return false
			}
			if id, ok := n.(*ast.Ident); ok && id.Name == "iota" {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

func sanitizeGoTypeSpec(ts *ast.TypeSpec) *ast.TypeSpec {
	return &ast.TypeSpec{
		Name:       ts.Name,
		TypeParams: ts.TypeParams,
		Assign:     ts.Assign,
		Type:       sanitizeGoTypeExpr(ts.Type),
	}
}

func sanitizeGoTypeExpr(expr ast.Expr) ast.Expr {
	st, ok := expr.(*ast.StructType)
	if !ok || st.Fields == nil {
		return expr
	}
	fields := make([]*ast.Field, 0, len(st.Fields.List))
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 {
			// Keep embedded fields unconditionally (they may promote exported methods/fields).
			fields = append(fields, &ast.Field{
				Type: sanitizeGoTypeExpr(f.Type),
				Tag:  f.Tag,
			})
			continue
		}
		var expNames []*ast.Ident
		for _, id := range f.Names {
			if id != nil && ast.IsExported(id.Name) {
				expNames = append(expNames, id)
			}
		}
		if len(expNames) == 0 {
			continue
		}
		fields = append(fields, &ast.Field{
			Names: expNames,
			Type:  sanitizeGoTypeExpr(f.Type),
			Tag:   f.Tag,
		})
	}
	return &ast.StructType{
		Struct: st.Struct,
		Fields: &ast.FieldList{
			Opening: st.Fields.Opening,
			List:    fields,
			Closing: st.Fields.Closing,
		},
	}
}

func normalizeGoASTNode(fset *token.FileSet, node any) string {
	var raw bytes.Buffer
	_ = printer.Fprint(&raw, fset, node)

	// Re-scan printed Go source to strip all formatting/blank-line differences
	// and normalize trailing commas in multi-line lists.
	sFset := token.NewFileSet()
	sf := sFset.AddFile("", sFset.Base(), raw.Len())
	var sc scanner.Scanner
	sc.Init(sf, raw.Bytes(), nil, 0)

	type gtok struct {
		tok token.Token
		lit string
	}
	var toks []gtok
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.COMMENT {
			continue
		}
		if lit == "" {
			lit = tok.String()
		}
		toks = append(toks, gtok{tok: tok, lit: lit})
	}

	var out strings.Builder
	for i, t := range toks {
		// Drop trailing comma before closing delimiter so single-line and multi-line
		// signatures/parameter lists hash identically.
		if t.tok == token.COMMA && i+1 < len(toks) && (toks[i+1].tok == token.RPAREN || toks[i+1].tok == token.RBRACK || toks[i+1].tok == token.RBRACE) {
			continue
		}
		// Drop trailing semicolon right before closing brace or at end.
		if t.tok == token.SEMICOLON && (i+1 == len(toks) || toks[i+1].tok == token.RBRACE || toks[i+1].tok == token.RPAREN) {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(t.lit)
	}
	return out.String()
}

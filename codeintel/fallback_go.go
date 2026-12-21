package codeintel

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/codesearch"
)

func extractGoHeuristicOccurrences(filePath string, src []byte) []FileOccurrence {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, filePath, src, parser.SkipObjectResolution)
	if file == nil {
		return nil
	}
	lines := splitLines(src)
	defIdents := make(map[*ast.Ident]bool, 64)
	if file.Name != nil {
		defIdents[file.Name] = true
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil {
				defIdents[d.Name] = true
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil {
						defIdents[sp.Name] = true
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						if n != nil {
							defIdents[n] = true
						}
					}
				}
			}
		}
	}

	var occs []FileOccurrence
	ast.Inspect(file, func(n ast.Node) bool {
		if len(occs) >= 8192 {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok || id == nil || id.Name == "" || id.Name == "_" {
			return true
		}
		if id == file.Name {
			return true
		}
		pos := fset.Position(id.Pos())
		if pos.Line < 1 || pos.Line > len(lines) {
			return true
		}
		startCol := runeColForByteOffset(lines[pos.Line-1], pos.Column-1)
		endCol := startCol + int32(utf8.RuneCountInString(id.Name))
		roles := int32(0)
		if defIdents[id] {
			roles = RoleDefinition
		}
		occs = append(occs, FileOccurrence{
			StartLine:   int32(pos.Line),
			StartCol:    startCol,
			EndLine:     int32(pos.Line),
			EndCol:      endCol,
			Symbol:      "heuristic:" + id.Name,
			SymbolRoles: roles,
		})
		return true
	})
	sortFileOccurrences(occs)
	return occs
}

func resolveGoHeuristic(
	ctx context.Context,
	filePath string,
	src []byte,
	line, col int32,
	symbolHint string,
	refLimit int,
	env FallbackEnv,
) *HeuristicResult {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, filePath, src, parser.ParseComments)
	if file == nil {
		return nil
	}
	lines := splitLines(src)

	// Locate the exact *ast.Ident at (line, col) and its AST ancestor chain.
	var (
		targetIdent   *ast.Ident
		targetChain   []ast.Node
		enclosingFunc ast.Node
		selectorExpr  *ast.SelectorExpr
	)
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return false
		}
		stack = append(stack, n)
		id, ok := n.(*ast.Ident)
		if !ok || id == nil || id.Name == "" {
			return true
		}
		pos := fset.Position(id.Pos())
		if int32(pos.Line) != line {
			return true
		}
		sc := runeColForByteOffset(lines[pos.Line-1], pos.Column-1)
		ec := sc + int32(utf8.RuneCountInString(id.Name))
		if col >= sc && (col < ec || (col == ec && ec > sc)) {
			targetIdent = id
			targetChain = append([]ast.Node(nil), stack...)
			return false
		}
		return true
	})

	identName := strings.TrimSpace(symbolHint)
	if targetIdent != nil {
		identName = targetIdent.Name
		for i := len(targetChain) - 2; i >= 0; i-- {
			if se, ok := targetChain[i].(*ast.SelectorExpr); ok && se.Sel == targetIdent && selectorExpr == nil {
				selectorExpr = se
			}
			switch fn := targetChain[i].(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				if enclosingFunc == nil {
					enclosingFunc = fn
				}
			}
		}
	} else if identName == "" && line >= 1 && int(line) <= len(lines) {
		identName, _ = extractIdentifierAt(lines[line-1], col)
	}
	if identName == "" {
		return nil
	}

	// Build import alias -> import path map.
	importMap := make(map[string]string, len(file.Imports))
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		impPath := strings.Trim(imp.Path.Value, "\"`")
		alias := ""
		if imp.Name != nil {
			alias = imp.Name.Name
		} else {
			alias = codesearch.ImportTargetBaseName(impPath)
		}
		if alias != "" && alias != "_" && alias != "." {
			importMap[alias] = impPath
		}
	}

	// 1. Unqualified identifier: check enclosing function scope (locals/params/receiver).
	if selectorExpr == nil && enclosingFunc != nil && targetIdent != nil {
		if localDef, localKind, localSig := findGoLocalDecl(fset, lines, targetChain, enclosingFunc, identName); localDef != nil {
			localRefs := findGoLocalRefs(fset, filePath, lines, enclosingFunc, identName, localDef)
			if len(localRefs) > refLimit {
				localRefs = localRefs[:refLimit]
			}
			hover := ""
			if localSig != "" {
				hover = "```go\n" + localSig + "\n```"
			}
			return &HeuristicResult{
				Symbol:          "local:" + filePath + ":" + identName,
				DisplayName:     identName,
				Kind:            localKind,
				HoverMarkdown:   hover,
				Definitions:     []SymbolLocation{*localDef},
				References:      localRefs,
				TotalReferences: int32(len(localRefs)),
			}
		}
	}

	// 2. Qualified selector `pkgAlias.Ident`: resolve import path via go.mod!
	var importedDir string
	isMethodCall := false
	if selectorExpr != nil {
		if xIdent, ok := selectorExpr.X.(*ast.Ident); ok {
			if impPath, isPkg := importMap[xIdent.Name]; isPkg {
				importedDir = resolveGoImportDir(ctx, filePath, impPath, env)
				if importedDir != "" {
					if defs, kind, hover := findGoDeclsInDir(ctx, importedDir, identName, env); len(defs) > 0 {
						refs, totalRefs := collectHeuristicReferences(ctx, identName, refLimit, env)
						return &HeuristicResult{
							Symbol:          "heuristic:go:" + impPath + "." + identName,
							DisplayName:     identName,
							Kind:            kind,
							HoverMarkdown:   hover,
							Definitions:     defs,
							References:      refs,
							TotalReferences: totalRefs,
						}
					}
				}
			} else {
				isMethodCall = true
			}
		} else {
			isMethodCall = true
		}
	}

	// 3. Unqualified identifier: check same file, then same-package sibling files.
	if selectorExpr == nil {
		if defs, kind, hover := findGoDeclsInParsedFile(fset, file, filePath, lines, identName); len(defs) > 0 {
			refs, totalRefs := collectHeuristicReferences(ctx, identName, refLimit, env)
			return &HeuristicResult{
				Symbol:          "heuristic:go:" + path.Dir(filePath) + "." + identName,
				DisplayName:     identName,
				Kind:            kind,
				HoverMarkdown:   hover,
				Definitions:     defs,
				References:      refs,
				TotalReferences: totalRefs,
			}
		}
		sameDir := path.Dir(filePath)
		if defs, kind, hover := findGoDeclsInDir(ctx, sameDir, identName, env); len(defs) > 0 {
			refs, totalRefs := collectHeuristicReferences(ctx, identName, refLimit, env)
			return &HeuristicResult{
				Symbol:          "heuristic:go:" + sameDir + "." + identName,
				DisplayName:     identName,
				Kind:            kind,
				HoverMarkdown:   hover,
				Definitions:     defs,
				References:      refs,
				TotalReferences: totalRefs,
			}
		}
	}

	// 4. Repo-wide symbol index ranking with import-dir & method preference.
	if env.QueryDeclarations != nil {
		syms, err := env.QueryDeclarations(ctx, identName, 100)
		if err == nil && len(syms) > 0 {
			sameDir := path.Dir(filePath)
			importedDirs := make(map[string]bool, len(importMap))
			for _, impPath := range importMap {
				if d := resolveGoImportDir(ctx, filePath, impPath, env); d != "" {
					importedDirs[d] = true
				}
			}
			type ranked struct {
				sym  codesearch.Symbol
				rank int
			}
			var candidates []ranked
			for _, s := range syms {
				if s.Name != identName {
					continue
				}
				r := 40
				if s.Path == filePath {
					r = 0
				} else if importedDir != "" && path.Dir(s.Path) == importedDir {
					r = 5
				} else if importedDirs[path.Dir(s.Path)] {
					r = 10
				} else if path.Dir(s.Path) == sameDir {
					r = 15
				}
				if isMethodCall && s.Kind == codesearch.KindMethod {
					r -= 3
				}
				candidates = append(candidates, ranked{sym: s, rank: r})
			}
			sort.Slice(candidates, func(i, j int) bool {
				if candidates[i].rank != candidates[j].rank {
					return candidates[i].rank < candidates[j].rank
				}
				if candidates[i].sym.Path != candidates[j].sym.Path {
					return candidates[i].sym.Path < candidates[j].sym.Path
				}
				return candidates[i].sym.Line < candidates[j].sym.Line
			})
			if len(candidates) > 0 {
				topRank := candidates[0].rank
				var defs []SymbolLocation
				for _, c := range candidates {
					// If we found an exact file/import/same-dir match, keep the best tier; otherwise return top candidates.
					if topRank <= 15 && c.rank > topRank+5 {
						break
					}
					if len(defs) >= 16 {
						break
					}
					defs = append(defs, symbolToLocation(c.sym))
				}
				best := candidates[0].sym
				hover := ""
				if best.Signature != "" {
					hover = "```go\n" + best.Signature + "\n```"
				}
				refs, totalRefs := collectHeuristicReferences(ctx, identName, refLimit, env)
				return &HeuristicResult{
					Symbol:          "heuristic:go:" + best.Name,
					DisplayName:     best.Name,
					Kind:            best.Kind,
					HoverMarkdown:   hover,
					Definitions:     defs,
					References:      refs,
					TotalReferences: totalRefs,
				}
			}
		}
	}

	// Even without a definition in the slice (e.g. stdlib symbol), return references if any.
	refs, totalRefs := collectHeuristicReferences(ctx, identName, refLimit, env)
	return &HeuristicResult{
		Symbol:          "heuristic:" + identName,
		DisplayName:     identName,
		Kind:            "symbol",
		References:      refs,
		TotalReferences: totalRefs,
	}
}

func findGoLocalDecl(
	fset *token.FileSet,
	lines []string,
	chain []ast.Node,
	enclosingFunc ast.Node,
	name string,
) (*SymbolLocation, string, string) {
	// Walk blocks innermost-out before checking function params/receiver.
	var targetPos token.Pos
	if len(chain) > 0 {
		targetPos = chain[len(chain)-1].Pos()
	}

	makeLoc := func(id *ast.Ident) *SymbolLocation {
		pos := fset.Position(id.Pos())
		if pos.Line < 1 || pos.Line > len(lines) {
			return nil
		}
		sc := runeColForByteOffset(lines[pos.Line-1], pos.Column-1)
		return &SymbolLocation{
			Path:      fset.Position(id.Pos()).Filename,
			StartLine: int32(pos.Line),
			StartCol:  sc,
			EndLine:   int32(pos.Line),
			EndCol:    sc + int32(utf8.RuneCountInString(id.Name)),
		}
	}

	// Check enclosing blocks and loop/switch headers innermost-out.
	for i := len(chain) - 1; i >= 0; i-- {
		node := chain[i]
		switch st := node.(type) {
		case *ast.RangeStmt:
			if id, ok := st.Key.(*ast.Ident); ok && id.Name == name && st.Tok == token.DEFINE {
				return makeLoc(id), "variable", strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
			}
			if id, ok := st.Value.(*ast.Ident); ok && id.Name == name && st.Tok == token.DEFINE {
				return makeLoc(id), "variable", strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
			}
		case *ast.ForStmt:
			if as, ok := st.Init.(*ast.AssignStmt); ok && as.Tok == token.DEFINE {
				for _, lhs := range as.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name == name {
						return makeLoc(id), "variable", strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
					}
				}
			}
		case *ast.IfStmt:
			if as, ok := st.Init.(*ast.AssignStmt); ok && as.Tok == token.DEFINE {
				for _, lhs := range as.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name == name {
						return makeLoc(id), "variable", strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
					}
				}
			}
		case *ast.TypeSwitchStmt:
			if as, ok := st.Assign.(*ast.AssignStmt); ok && as.Tok == token.DEFINE {
				for _, lhs := range as.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name == name {
						return makeLoc(id), "variable", strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
					}
				}
			}
		case *ast.BlockStmt:
			// Scan statements in this block up to targetPos (reverse to prefer nearest shadowing decl).
			for j := len(st.List) - 1; j >= 0; j-- {
				stmt := st.List[j]
				if stmt.Pos() > targetPos {
					continue
				}
				switch s := stmt.(type) {
				case *ast.AssignStmt:
					if s.Tok == token.DEFINE {
						for _, lhs := range s.Lhs {
							if id, ok := lhs.(*ast.Ident); ok && id.Name == name {
								return makeLoc(id), "variable", strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
							}
						}
					}
				case *ast.DeclStmt:
					if gd, ok := s.Decl.(*ast.GenDecl); ok && (gd.Tok == token.VAR || gd.Tok == token.CONST) {
						for _, sp := range gd.Specs {
							if vs, ok := sp.(*ast.ValueSpec); ok {
								for _, id := range vs.Names {
									if id.Name == name {
										kind := "variable"
										if gd.Tok == token.CONST {
											kind = "const"
										}
										return makeLoc(id), kind, strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
									}
								}
							}
						}
					}
				}
			}
		}
		if node == enclosingFunc {
			break
		}
	}

	// Check function receiver, params, and named results.
	checkFieldList := func(fl *ast.FieldList, kind string) (*SymbolLocation, string, string) {
		if fl == nil {
			return nil, "", ""
		}
		for _, field := range fl.List {
			for _, id := range field.Names {
				if id != nil && id.Name == name {
					pos := fset.Position(id.Pos())
					sig := ""
					if pos.Line >= 1 && pos.Line <= len(lines) {
						sig = strings.TrimSpace(lines[pos.Line-1])
					}
					return makeLoc(id), kind, sig
				}
			}
		}
		return nil, "", ""
	}
	switch fn := enclosingFunc.(type) {
	case *ast.FuncDecl:
		if loc, k, sig := checkFieldList(fn.Recv, "parameter"); loc != nil {
			return loc, k, sig
		}
		if fn.Type != nil {
			if loc, k, sig := checkFieldList(fn.Type.Params, "parameter"); loc != nil {
				return loc, k, sig
			}
			if loc, k, sig := checkFieldList(fn.Type.Results, "variable"); loc != nil {
				return loc, k, sig
			}
		}
	case *ast.FuncLit:
		if fn.Type != nil {
			if loc, k, sig := checkFieldList(fn.Type.Params, "parameter"); loc != nil {
				return loc, k, sig
			}
			if loc, k, sig := checkFieldList(fn.Type.Results, "variable"); loc != nil {
				return loc, k, sig
			}
		}
	}
	return nil, "", ""
}

func findGoLocalRefs(
	fset *token.FileSet,
	filePath string,
	lines []string,
	enclosingFunc ast.Node,
	name string,
	defLoc *SymbolLocation,
) []SymbolLocation {
	skipSel := make(map[*ast.Ident]bool)
	var refs []SymbolLocation
	ast.Inspect(enclosingFunc, func(n ast.Node) bool {
		// Record selector `.Sel` field/method identifiers so `foo.x` does not
		// match a local variable named `x`.
		if se, ok := n.(*ast.SelectorExpr); ok && se != nil && se.Sel != nil {
			skipSel[se.Sel] = true
			return true
		}
		id, ok := n.(*ast.Ident)
		if !ok || id == nil || id.Name != name || skipSel[id] {
			return true
		}
		pos := fset.Position(id.Pos())
		if pos.Line < 1 || pos.Line > len(lines) {
			return true
		}
		sc := runeColForByteOffset(lines[pos.Line-1], pos.Column-1)
		if defLoc != nil && int32(pos.Line) == defLoc.StartLine && sc == defLoc.StartCol {
			return true
		}
		refs = append(refs, SymbolLocation{
			Path:      filePath,
			StartLine: int32(pos.Line),
			StartCol:  sc,
			EndLine:   int32(pos.Line),
			EndCol:    sc + int32(utf8.RuneCountInString(name)),
		})
		return true
	})
	return refs
}

func resolveGoImportDir(ctx context.Context, filePath, importPath string, env FallbackEnv) string {
	if env.ReadFile == nil || importPath == "" {
		return ""
	}
	// Walk upward from filePath looking for go.mod.
	dir := path.Dir(filePath)
	for depth := 0; depth < 16 && dir != "" && dir != "."; depth++ {
		modFile := path.Join(dir, "go.mod")
		if data, ok := env.ReadFile(ctx, modFile); ok {
			modPath := parseGoModModulePath(data)
			if modPath != "" {
				if importPath == modPath {
					return dir
				}
				if strings.HasPrefix(importPath, modPath+"/") {
					rel := strings.TrimPrefix(importPath, modPath+"/")
					return path.Join(dir, rel)
				}
			}
		}
		parent := path.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func parseGoModModulePath(data []byte) string {
	for _, line := range splitLines(data) {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "module ") {
			fields := strings.Fields(trimmed)
			if len(fields) >= 2 {
				return strings.Trim(fields[1], "\"")
			}
		}
	}
	return ""
}

func findGoDeclsInDir(ctx context.Context, dirPath, identName string, env FallbackEnv) ([]SymbolLocation, string, string) {
	if env.ListDirFiles == nil || env.ReadFile == nil {
		return nil, "", ""
	}
	files, err := env.ListDirFiles(ctx, dirPath)
	if err != nil || len(files) == 0 {
		return nil, "", ""
	}
	sort.Strings(files)
	var (
		allDefs []SymbolLocation
		kind    string
		hover   string
	)
	for _, fp := range files {
		if !strings.HasSuffix(fp, ".go") || strings.HasSuffix(fp, "_test.go") {
			continue
		}
		data, ok := env.ReadFile(ctx, fp)
		if !ok || len(data) == 0 {
			continue
		}
		fset := token.NewFileSet()
		file, _ := parser.ParseFile(fset, fp, data, parser.ParseComments)
		if file == nil {
			continue
		}
		lines := splitLines(data)
		defs, k, h := findGoDeclsInParsedFile(fset, file, fp, lines, identName)
		if len(defs) > 0 {
			allDefs = append(allDefs, defs...)
			if kind == "" {
				kind = k
			}
			if hover == "" {
				hover = h
			}
		}
	}
	return allDefs, kind, hover
}

func findGoDeclsInParsedFile(
	fset *token.FileSet,
	file *ast.File,
	filePath string,
	lines []string,
	identName string,
) ([]SymbolLocation, string, string) {
	var (
		defs  []SymbolLocation
		kind  string
		hover string
	)
	addDef := func(id *ast.Ident, k, sig string, doc *ast.CommentGroup) {
		pos := fset.Position(id.Pos())
		if pos.Line < 1 || pos.Line > len(lines) {
			return
		}
		sc := runeColForByteOffset(lines[pos.Line-1], pos.Column-1)
		defs = append(defs, SymbolLocation{
			Path:      filePath,
			StartLine: int32(pos.Line),
			StartCol:  sc,
			EndLine:   int32(pos.Line),
			EndCol:    sc + int32(utf8.RuneCountInString(id.Name)),
		})
		if kind == "" {
			kind = k
		}
		if hover == "" {
			var parts []string
			if sig != "" {
				parts = append(parts, "```go\n"+sig+"\n```")
			}
			if doc != nil {
				if txt := strings.TrimSpace(doc.Text()); txt != "" {
					parts = append(parts, txt)
				}
			}
			hover = strings.Join(parts, "\n\n")
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil && d.Name.Name == identName {
				k := "function"
				if d.Recv != nil && len(d.Recv.List) > 0 {
					k = "method"
				}
				sig := strings.TrimSpace(strings.TrimSuffix(lines[fset.Position(d.Pos()).Line-1], "{"))
				addDef(d.Name, k, sig, d.Doc)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil && sp.Name.Name == identName {
						k := "type"
						switch sp.Type.(type) {
						case *ast.StructType:
							k = "struct"
						case *ast.InterfaceType:
							k = "interface"
						}
						doc := sp.Doc
						if doc == nil {
							doc = d.Doc
						}
						sig := strings.TrimSpace(lines[fset.Position(sp.Pos()).Line-1])
						addDef(sp.Name, k, sig, doc)
					}
				case *ast.ValueSpec:
					for _, id := range sp.Names {
						if id != nil && id.Name == identName {
							k := "variable"
							if d.Tok == token.CONST {
								k = "const"
							}
							doc := sp.Doc
							if doc == nil {
								doc = d.Doc
							}
							sig := strings.TrimSpace(lines[fset.Position(id.Pos()).Line-1])
							addDef(id, k, sig, doc)
						}
					}
				}
			}
		}
	}
	return defs, kind, hover
}

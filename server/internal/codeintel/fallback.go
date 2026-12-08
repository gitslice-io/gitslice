package codeintel

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"sort"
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

func extractGenericHeuristicOccurrences(filePath string, src []byte) []FileOccurrence {
	analysis := codesearch.AnalyzeFileWithLimits(filePath, src, codesearch.AnalysisLimits{
		MaxSymbols:       1024,
		MaxImports:       256,
		MaxRefsPerFile:   4096,
		MaxRefsPerSymbol: 64,
	})
	lines := splitLines(src)
	occs := make([]FileOccurrence, 0, len(analysis.Symbols)+len(analysis.References))
	for _, sym := range analysis.Symbols {
		if sym.Line < 1 || sym.Line > len(lines) || sym.Name == "" {
			continue
		}
		sc, ec := findIdentSpanOnLine(lines[sym.Line-1], sym.Name)
		occs = append(occs, FileOccurrence{
			StartLine:   int32(sym.Line),
			StartCol:    sc,
			EndLine:     int32(sym.Line),
			EndCol:      ec,
			Symbol:      "heuristic:" + sym.Name,
			SymbolRoles: RoleDefinition,
		})
	}
	for _, ref := range analysis.References {
		if ref.Line < 1 || ref.Line > len(lines) || ref.Name == "" {
			continue
		}
		sc := int32(ref.Column)
		if sc < 1 {
			sc, _ = findIdentSpanOnLine(lines[ref.Line-1], ref.Name)
		}
		ec := sc + int32(utf8.RuneCountInString(ref.Name))
		occs = append(occs, FileOccurrence{
			StartLine: int32(ref.Line),
			StartCol:  sc,
			EndLine:   int32(ref.Line),
			EndCol:    ec,
			Symbol:    "heuristic:" + ref.Name,
		})
	}
	sortFileOccurrences(occs)
	return occs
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

type importedBinding struct {
	localName    string
	originalName string
	moduleTarget string
}

var (
	tsNamedImportRe   = regexp.MustCompile(`^\s*import\s+(?:type\s+)?\{([^}]+)\}\s+from\s+["']([^"']+)["']`)
	tsDefaultImportRe = regexp.MustCompile(`^\s*import\s+(?:type\s+)?([A-Za-z_$][A-Za-z0-9_$]*)\s+from\s+["']([^"']+)["']`)
	tsStarImportRe    = regexp.MustCompile(`^\s*import\s+\*\s+as\s+([A-Za-z_$][A-Za-z0-9_$]*)\s+from\s+["']([^"']+)["']`)
	pyFromAliasRe     = regexp.MustCompile(`^\s*from\s+(\.*[A-Za-z0-9_.]*)\s+import\s+(.+)$`)
	rsUseSimpleRe     = regexp.MustCompile(`^\s*(?:pub(?:\s*\([^)]*\))?\s+)?use\s+([A-Za-z0-9_:]+)(?:\s+as\s+([A-Za-z0-9_]+))?\s*;`)
)

func resolveGenericHeuristic(
	ctx context.Context,
	filePath, ext string,
	src []byte,
	line, col int32,
	symbolHint string,
	refLimit int,
	env FallbackEnv,
) *HeuristicResult {
	lines := splitLines(src)
	identName := strings.TrimSpace(symbolHint)
	qualifier := ""
	if line >= 1 && int(line) <= len(lines) {
		extracted, qual := extractIdentifierAt(lines[line-1], col)
		if extracted != "" {
			identName = extracted
			qualifier = qual
		}
	}
	if identName == "" {
		return nil
	}

	// Parse aliased imports from this file.
	bindings := parseGenericImportBindings(ext, lines)
	searchName := identName
	var preferredFiles []string
	for _, b := range bindings {
		if qualifier != "" && b.localName == qualifier && b.originalName == "*" {
			// Namespace import: `import * as ns from "./foo"` -> `ns.Bar`
			preferredFiles = append(preferredFiles, resolveGenericImportPaths(ctx, filePath, ext, b.moduleTarget, env)...)
		} else if b.localName == identName {
			if b.originalName != "" && b.originalName != "*" {
				searchName = b.originalName
			}
			preferredFiles = append(preferredFiles, resolveGenericImportPaths(ctx, filePath, ext, b.moduleTarget, env)...)
		}
	}

	// 1. Check definitions in directly imported target files first (if ident is an imported binding).
	if len(preferredFiles) > 0 && env.ReadFile != nil {
		for _, targetPath := range preferredFiles {
			data, ok := env.ReadFile(ctx, targetPath)
			if !ok || len(data) == 0 {
				continue
			}
			syms := codesearch.ExtractSymbols(targetPath, data)
			tLines := splitLines(data)
			var defs []SymbolLocation
			var kind, hover string
			for _, sym := range syms {
				if sym.Name == searchName {
					sc, ec := int32(1), int32(1+utf8.RuneCountInString(sym.Name))
					if sym.Line >= 1 && sym.Line <= len(tLines) {
						sc, ec = findIdentSpanOnLine(tLines[sym.Line-1], sym.Name)
					}
					defs = append(defs, SymbolLocation{
						Path:      targetPath,
						StartLine: int32(sym.Line),
						StartCol:  sc,
						EndLine:   int32(sym.Line),
						EndCol:    ec,
					})
					if kind == "" {
						kind = sym.Kind
					}
					if hover == "" && sym.Signature != "" {
						hover = formatHeuristicHover(ext, sym.Signature)
					}
				}
			}
			if len(defs) > 0 {
				refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
				return &HeuristicResult{
					Symbol:          "heuristic:" + targetPath + "#" + searchName,
					DisplayName:     searchName,
					Kind:            kind,
					HoverMarkdown:   hover,
					Definitions:     defs,
					References:      refs,
					TotalReferences: totalRefs,
				}
			}
		}
	}

	// 2. Check same-file declarations.
	sameFileSyms := codesearch.ExtractSymbols(filePath, src)
	var sameDefs []SymbolLocation
	var sameKind, sameHover string
	for _, sym := range sameFileSyms {
		if sym.Name == searchName {
			sc, ec := int32(1), int32(1+utf8.RuneCountInString(sym.Name))
			if sym.Line >= 1 && sym.Line <= len(lines) {
				sc, ec = findIdentSpanOnLine(lines[sym.Line-1], sym.Name)
			}
			sameDefs = append(sameDefs, SymbolLocation{
				Path:      filePath,
				StartLine: int32(sym.Line),
				StartCol:  sc,
				EndLine:   int32(sym.Line),
				EndCol:    ec,
			})
			if sameKind == "" {
				sameKind = sym.Kind
			}
			if sameHover == "" && sym.Signature != "" {
				sameHover = formatHeuristicHover(ext, sym.Signature)
			}
		}
	}
	if len(sameDefs) > 0 {
		refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
		return &HeuristicResult{
			Symbol:          "heuristic:" + filePath + "#" + searchName,
			DisplayName:     searchName,
			Kind:            sameKind,
			HoverMarkdown:   sameHover,
			Definitions:     sameDefs,
			References:      refs,
			TotalReferences: totalRefs,
		}
	}

	// 3. Repo-wide symbol query ranked by imported files / same directory.
	prefSet := make(map[string]bool, len(preferredFiles))
	for _, pf := range preferredFiles {
		prefSet[pf] = true
	}
	sameDir := path.Dir(filePath)
	if env.QueryDeclarations != nil {
		syms, err := env.QueryDeclarations(ctx, searchName, 100)
		if err == nil && len(syms) > 0 {
			type ranked struct {
				sym  codesearch.Symbol
				rank int
			}
			var candidates []ranked
			for _, s := range syms {
				if s.Name != searchName {
					continue
				}
				r := 30
				if prefSet[s.Path] {
					r = 0
				} else if path.Dir(s.Path) == sameDir {
					r = 10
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
					if topRank <= 10 && c.rank > topRank+5 {
						break
					}
					if len(defs) >= 16 {
						break
					}
					defs = append(defs, symbolToLocation(c.sym))
				}
				best := candidates[0].sym
				refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
				return &HeuristicResult{
					Symbol:          "heuristic:" + best.Name,
					DisplayName:     best.Name,
					Kind:            best.Kind,
					HoverMarkdown:   formatHeuristicHover(ext, best.Signature),
					Definitions:     defs,
					References:      refs,
					TotalReferences: totalRefs,
				}
			}
		}
	}

	refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
	return &HeuristicResult{
		Symbol:          "heuristic:" + searchName,
		DisplayName:     searchName,
		Kind:            "symbol",
		References:      refs,
		TotalReferences: totalRefs,
	}
}

func parseGenericImportBindings(ext string, lines []string) []importedBinding {
	var out []importedBinding
	switch ext {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		for _, line := range lines {
			if m := tsNamedImportRe.FindStringSubmatch(line); len(m) == 3 {
				target := m[2]
				for _, part := range strings.Split(m[1], ",") {
					part = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "type "))
					if part == "" {
						continue
					}
					fields := strings.Fields(part)
					if len(fields) >= 3 && fields[1] == "as" {
						out = append(out, importedBinding{localName: fields[2], originalName: fields[0], moduleTarget: target})
					} else if len(fields) >= 1 {
						out = append(out, importedBinding{localName: fields[0], originalName: fields[0], moduleTarget: target})
					}
				}
			} else if m := tsStarImportRe.FindStringSubmatch(line); len(m) == 3 {
				out = append(out, importedBinding{localName: m[1], originalName: "*", moduleTarget: m[2]})
			} else if m := tsDefaultImportRe.FindStringSubmatch(line); len(m) == 3 {
				out = append(out, importedBinding{localName: m[1], originalName: m[1], moduleTarget: m[2]})
			}
		}
	case ".py":
		for _, line := range lines {
			if m := pyFromAliasRe.FindStringSubmatch(line); len(m) == 3 {
				target := m[1]
				items := strings.Trim(strings.TrimSpace(m[2]), "()")
				for _, part := range strings.Split(items, ",") {
					part = strings.TrimSpace(part)
					if part == "" || part == "*" {
						continue
					}
					fields := strings.Fields(part)
					if len(fields) >= 3 && fields[1] == "as" {
						out = append(out, importedBinding{localName: fields[2], originalName: fields[0], moduleTarget: target})
					} else if len(fields) >= 1 {
						out = append(out, importedBinding{localName: fields[0], originalName: fields[0], moduleTarget: target})
					}
				}
			}
		}
	case ".rs":
		for _, line := range lines {
			if m := rsUseSimpleRe.FindStringSubmatch(line); len(m) == 3 {
				full := m[1]
				alias := m[2]
				parts := strings.Split(full, "::")
				if len(parts) < 2 {
					continue
				}
				orig := parts[len(parts)-1]
				local := orig
				if alias != "" {
					local = alias
				}
				mod := strings.Join(parts[:len(parts)-1], "::")
				out = append(out, importedBinding{localName: local, originalName: orig, moduleTarget: mod})
			}
		}
	}
	return out
}

func resolveGenericImportPaths(ctx context.Context, filePath, ext, target string, env FallbackEnv) []string {
	if env.ReadFile == nil || strings.TrimSpace(target) == "" {
		return nil
	}
	dir := path.Dir(filePath)
	var candidates []string

	switch ext {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
			base := path.Clean(path.Join(dir, target))
			baseNoExt := strings.TrimSuffix(strings.TrimSuffix(base, ".js"), ".mjs")
			for _, suffix := range []string{"", ".ts", ".tsx", ".mts", ".js", ".jsx", "/index.ts", "/index.tsx", "/index.js"} {
				p := baseNoExt + suffix
				if _, ok := env.ReadFile(ctx, p); ok {
					candidates = append(candidates, p)
				}
			}
		}
	case ".py":
		rel := target
		baseDir := dir
		if strings.HasPrefix(rel, ".") {
			dots := 0
			for dots < len(rel) && rel[dots] == '.' {
				dots++
			}
			for i := 1; i < dots; i++ {
				baseDir = path.Dir(baseDir)
			}
			rel = strings.ReplaceAll(rel[dots:], ".", "/")
			candBase := path.Clean(path.Join(baseDir, rel))
			for _, p := range []string{candBase + ".py", path.Join(candBase, "__init__.py")} {
				if _, ok := env.ReadFile(ctx, p); ok {
					candidates = append(candidates, p)
				}
			}
		} else {
			relPath := strings.ReplaceAll(rel, ".", "/")
			// Walk up to find python package root.
			cur := dir
			for depth := 0; depth < 8 && cur != "" && cur != "."; depth++ {
				candBase := path.Clean(path.Join(cur, relPath))
				for _, p := range []string{candBase + ".py", path.Join(candBase, "__init__.py")} {
					if _, ok := env.ReadFile(ctx, p); ok {
						candidates = append(candidates, p)
					}
				}
				if len(candidates) > 0 {
					break
				}
				parent := path.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
		}
	case ".rs":
		rel := target
		baseDir := dir
		if strings.HasPrefix(rel, "super::") {
			baseDir = path.Dir(dir)
			rel = strings.TrimPrefix(rel, "super::")
		} else if strings.HasPrefix(rel, "self::") {
			rel = strings.TrimPrefix(rel, "self::")
		} else if strings.HasPrefix(rel, "crate::") {
			rel = strings.TrimPrefix(rel, "crate::")
			// Walk up to locate src/ directory.
			cur := dir
			for depth := 0; depth < 8 && cur != "" && cur != "."; depth++ {
				if path.Base(cur) == "src" {
					baseDir = cur
					break
				}
				parent := path.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
		}
		relPath := strings.ReplaceAll(rel, "::", "/")
		candBase := path.Clean(path.Join(baseDir, relPath))
		for _, p := range []string{candBase + ".rs", path.Join(candBase, "mod.rs")} {
			if _, ok := env.ReadFile(ctx, p); ok {
				candidates = append(candidates, p)
			}
		}
	}
	return candidates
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

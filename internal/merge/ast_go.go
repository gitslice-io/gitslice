package merge

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

type parsedGoFile struct {
	src            []byte
	fset           *token.FileSet
	file           *ast.File
	pkgName        string
	header         []byte // 0 .. end of package line (incl. trailing comment)
	importStart    int    // byte offset of first import decl, or headerEnd if none
	importEnd      int    // byte offset after last import decl, or headerEnd if none
	importRaw      []byte // raw bytes of import section
	imports        []goImportSpec
	hasCgo         bool
	bodyOffset     int // byte offset where non-import content begins
	postImport     []byte
	decls          []goDecl
	hasUnattached  bool // floating comments between/after non-import decls
	hasDupDeclKeys bool
}

type goImportSpec struct {
	name    string // "", "_", ".", or alias
	path    string // unquoted import path
	doc     string // optional leading doc comment
	comment string // optional trailing line comment
}

type goImportKey struct {
	name string
	path string
}

type goDecl struct {
	key     string
	symbols []string
	src     string
	normSrc string
	start   int
	end     int
}

func mergeGoAST(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseGoFileForMerge(filePath, base)
	if !ok {
		return nil, false
	}
	o, ok := parseGoFileForMerge(filePath, ours)
	if !ok {
		return nil, false
	}
	t, ok := parseGoFileForMerge(filePath, theirs)
	if !ok {
		return nil, false
	}
	if b.hasCgo || o.hasCgo || t.hasCgo {
		return nil, false
	}
	if !compatiblePackageNames(b.pkgName, o.pkgName, t.pkgName) {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedImports, importsOK := mergeGoImports(b, o, t)
	if !importsOK {
		return nil, false
	}

	// Stage 1: If the non-import body merges cleanly at line level (e.g. the
	// conflict was confined to the import block), combine the AST-merged
	// imports with the line-merged body so all comments and formatting in the
	// body are preserved verbatim.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if formatted, ok := assembleAndVerifyGo(filePath, mergedHeader, mergedImports, nil, mergedBody); ok {
			if _, valid := validateGoMerged(filePath, base, formatted); valid {
				return formatted, true
			}
		}
	}

	// Stage 2: Full top-level declaration 3-way AST merge (handles concurrent
	// additions of distinct functions, methods, types, vars, and consts that
	// collided at EOF or adjacent lines).
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupDeclKeys || o.hasDupDeclKeys || t.hasDupDeclKeys {
		return nil, false
	}

	mergedPostImport, postImportClean := diffutil.Merge3(b.postImport, o.postImport, t.postImport, "ours", "theirs")
	if !postImportClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeGoDecls(b.decls, o.decls, t.decls)
	if !declsOK {
		return nil, false
	}

	var bodyBuf bytes.Buffer
	for i, d := range mergedDecls {
		if i > 0 {
			bodyBuf.WriteString("\n\n")
		}
		bodyBuf.WriteString(strings.TrimSpace(d.src))
	}
	if bodyBuf.Len() > 0 {
		bodyBuf.WriteByte('\n')
	}

	return assembleAndVerifyGo(filePath, mergedHeader, mergedImports, mergedPostImport, bodyBuf.Bytes())
}

func compatiblePackageNames(base, ours, theirs string) bool {
	if base == "" || ours == "" || theirs == "" {
		return false
	}
	if ours == theirs || base == ours || base == theirs {
		return true
	}
	return false
}

func parseGoFileForMerge(filePath string, src []byte) (*parsedGoFile, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, src, parser.ParseComments)
	if err != nil || file == nil || file.Name == nil {
		return nil, false
	}
	tf := fset.File(file.Pos())
	if tf == nil {
		return nil, false
	}
	offsetOf := func(p token.Pos) int {
		if !p.IsValid() {
			return 0
		}
		off := tf.Offset(p)
		if off < 0 {
			return 0
		}
		if off > len(src) {
			return len(src)
		}
		return off
	}
	extendToLineEnd := func(off int) int {
		for off < len(src) && src[off] != '\n' {
			off++
		}
		if off < len(src) && src[off] == '\n' {
			off++
		}
		return off
	}

	headerEnd := extendToLineEnd(offsetOf(file.Name.End()))
	res := &parsedGoFile{
		src:         src,
		fset:        fset,
		file:        file,
		pkgName:     file.Name.Name,
		header:      src[:headerEnd],
		importStart: headerEnd,
		importEnd:   headerEnd,
		bodyOffset:  headerEnd,
	}

	var importSpans [][2]int
	seenNonImport := false
	firstNonImportStart := len(src)
	seenKeys := map[string]struct{}{}

	for _, decl := range file.Decls {
		if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			// Interleaved import declarations after code are unusual; fail safe.
			if seenNonImport {
				return nil, false
			}
			dStart := offsetOf(gd.Pos())
			if gd.Doc != nil {
				dStart = offsetOf(gd.Doc.Pos())
			}
			dEnd := extendToLineEnd(offsetOf(gd.End()))
			if len(importSpans) == 0 {
				res.importStart = dStart
			}
			res.importEnd = dEnd
			importSpans = append(importSpans, [2]int{dStart, dEnd})

			for _, spec := range gd.Specs {
				is, ok := spec.(*ast.ImportSpec)
				if !ok || is.Path == nil {
					return nil, false
				}
				unquoted, err := strconv.Unquote(is.Path.Value)
				if err != nil {
					return nil, false
				}
				if unquoted == "C" {
					res.hasCgo = true
				}
				name := ""
				if is.Name != nil {
					name = is.Name.Name
				}
				var docStr, commentStr string
				if is.Doc != nil {
					docStr = strings.TrimSpace(string(src[offsetOf(is.Doc.Pos()):offsetOf(is.Doc.End())]))
				}
				if is.Comment != nil {
					commentStr = strings.TrimSpace(string(src[offsetOf(is.Comment.Pos()):offsetOf(is.Comment.End())]))
				}
				res.imports = append(res.imports, goImportSpec{
					name:    name,
					path:    unquoted,
					doc:     docStr,
					comment: commentStr,
				})
			}
			continue
		}

		seenNonImport = true
		dStart := offsetOf(decl.Pos())
		if doc := declDocComment(decl); doc != nil {
			dStart = offsetOf(doc.Pos())
		}
		dEnd := extendToLineEnd(offsetOf(decl.End()))
		if dStart < firstNonImportStart {
			firstNonImportStart = dStart
		}
		key, syms, ok := goDeclIdentity(fset, decl)
		if !ok {
			return nil, false
		}
		if _, dup := seenKeys[key]; dup {
			res.hasDupDeclKeys = true
		}
		seenKeys[key] = struct{}{}
		rawDecl := strings.TrimSpace(string(src[dStart:dEnd]))
		res.decls = append(res.decls, goDecl{
			key:     key,
			symbols: syms,
			src:     rawDecl,
			normSrc: normalizeGoDeclSource(rawDecl),
			start:   dStart,
			end:     dEnd,
		})
	}

	if len(importSpans) > 0 {
		// Include any comments between package line and first import in header.
		if res.importStart > headerEnd {
			res.header = src[:res.importStart]
		}
		res.importRaw = src[res.importStart:res.importEnd]
		res.bodyOffset = res.importEnd
	} else {
		res.bodyOffset = headerEnd
	}

	if len(res.decls) > 0 && firstNonImportStart > res.bodyOffset {
		res.postImport = src[res.bodyOffset:firstNonImportStart]
	} else if len(res.decls) == 0 && len(src) > res.bodyOffset {
		res.postImport = src[res.bodyOffset:]
	}

	// Check for any unattached floating comments between or after non-import decls.
	for _, cg := range file.Comments {
		cStart := offsetOf(cg.Pos())
		if cStart < res.bodyOffset {
			continue
		}
		if len(res.decls) > 0 && cStart < firstNonImportStart {
			continue // covered by postImport
		}
		if len(res.decls) == 0 {
			continue // covered by postImport
		}
		covered := false
		for _, d := range res.decls {
			if cStart >= d.start && cStart < d.end {
				covered = true
				break
			}
		}
		if !covered {
			res.hasUnattached = true
			break
		}
	}

	return res, true
}

func declDocComment(decl ast.Decl) *ast.CommentGroup {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		return d.Doc
	case *ast.GenDecl:
		return d.Doc
	default:
		return nil
	}
}

func goDeclIdentity(fset *token.FileSet, decl ast.Decl) (string, []string, bool) {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Name == nil {
			return "", nil, false
		}
		if d.Recv != nil && len(d.Recv.List) > 0 {
			recv := canonicalReceiverBaseType(fset, d.Recv.List[0].Type)
			if recv == "" {
				return "", nil, false
			}
			k := "method:" + recv + "." + d.Name.Name
			return k, []string{k}, true
		}
		k := "func:" + d.Name.Name
		return k, []string{k}, true

	case *ast.GenDecl:
		tok := strings.ToLower(d.Tok.String())
		var syms []string
		for _, spec := range d.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if s.Name == nil {
					return "", nil, false
				}
				syms = append(syms, "type:"+s.Name.Name)
			case *ast.ValueSpec:
				for _, ident := range s.Names {
					if ident == nil {
						return "", nil, false
					}
					syms = append(syms, tok+":"+ident.Name)
				}
			default:
				return "", nil, false
			}
		}
		if len(syms) == 0 {
			return "", nil, false
		}
		if len(syms) == 1 && !d.Lparen.IsValid() {
			return syms[0], syms, true
		}
		sorted := append([]string(nil), syms...)
		sort.Strings(sorted)
		return "group:" + tok + ":" + strings.Join(sorted, ","), syms, true

	default:
		return "", nil, false
	}
}

// canonicalReceiverBaseType extracts the receiver's type name without the
// pointer star or generic type arguments so (T).Foo, (*T).Foo, and (*T[K]).Foo
// map to the same declaration key.
func canonicalReceiverBaseType(fset *token.FileSet, expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
			continue
		case *ast.IndexExpr:
			expr = e.X
			continue
		case *ast.IndexListExpr:
			expr = e.X
			continue
		}
		break
	}
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, expr); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

func normalizeGoDeclSource(declSrc string) string {
	wrapped := "package p\n\n" + declSrc + "\n"
	formatted, err := format.Source([]byte(wrapped))
	if err != nil {
		return strings.TrimSpace(declSrc)
	}
	return strings.TrimSpace(strings.TrimPrefix(string(formatted), "package p"))
}

func importSpecsEqual(a, b []goImportSpec) bool {
	if len(a) != len(b) {
		return false
	}
	am := make(map[goImportKey]goImportSpec, len(a))
	for _, s := range a {
		am[goImportKey{name: s.name, path: s.path}] = s
	}
	for _, s := range b {
		other, ok := am[goImportKey{name: s.name, path: s.path}]
		if !ok || other.doc != s.doc || other.comment != s.comment {
			return false
		}
	}
	return true
}

func mergeGoImports(b, o, t *parsedGoFile) ([]byte, bool) {
	if importSpecsEqual(o.imports, t.imports) {
		return o.importRaw, true
	}
	if importSpecsEqual(b.imports, o.imports) {
		return t.importRaw, true
	}
	if importSpecsEqual(b.imports, t.imports) {
		return o.importRaw, true
	}

	toMap := func(specs []goImportSpec) (map[goImportKey]goImportSpec, bool) {
		m := make(map[goImportKey]goImportSpec, len(specs))
		for _, s := range specs {
			k := goImportKey{name: s.name, path: s.path}
			if _, dup := m[k]; dup {
				return nil, false
			}
			m[k] = s
		}
		return m, true
	}
	bMap, ok := toMap(b.imports)
	if !ok {
		return nil, false
	}
	oMap, ok := toMap(o.imports)
	if !ok {
		return nil, false
	}
	tMap, ok := toMap(t.imports)
	if !ok {
		return nil, false
	}

	mergedMap := make(map[goImportKey]goImportSpec)
	// Keep base imports that neither side removed.
	for k, spec := range bMap {
		oSpec, inO := oMap[k]
		tSpec, inT := tMap[k]
		if !inO || !inT {
			continue
		}
		// Keep comment updates when only one side edited comments.
		chosen := spec
		if oSpec != spec && tSpec == spec {
			chosen = oSpec
		} else if tSpec != spec && oSpec == spec {
			chosen = tSpec
		} else if oSpec != tSpec {
			return nil, false
		}
		mergedMap[k] = chosen
	}
	// Add imports added by theirs.
	for k, spec := range tMap {
		if _, inB := bMap[k]; !inB {
			mergedMap[k] = spec
		}
	}
	// Add imports added by ours (deduplicated if theirs added the exact same spec).
	for k, spec := range oMap {
		if _, inB := bMap[k]; !inB {
			if existing, exists := mergedMap[k]; exists {
				if existing.doc != spec.doc || existing.comment != spec.comment {
					if existing.doc == "" && existing.comment == "" {
						mergedMap[k] = spec
					} else if spec.doc != "" || spec.comment != "" {
						return nil, false
					}
				}
				continue
			}
			mergedMap[k] = spec
		}
	}

	// Verify no conflicting aliases for the same import path and no conflicting
	// paths sharing the same explicit alias.
	pathName := make(map[string]string, len(mergedMap))
	aliasPath := make(map[string]string, len(mergedMap))
	merged := make([]goImportSpec, 0, len(mergedMap))
	for _, spec := range mergedMap {
		if prevName, exists := pathName[spec.path]; exists && prevName != spec.name {
			return nil, false
		}
		pathName[spec.path] = spec.name
		if spec.name != "" && spec.name != "_" && spec.name != "." {
			if prevPath, exists := aliasPath[spec.name]; exists && prevPath != spec.path {
				return nil, false
			}
			aliasPath[spec.name] = spec.path
		}
		merged = append(merged, spec)
	}

	return renderGoImports(merged), true
}

func isStdlibImport(importPath string) bool {
	first := importPath
	if idx := strings.IndexByte(first, '/'); idx >= 0 {
		first = first[:idx]
	}
	return !strings.ContainsRune(first, '.')
}

func renderGoImports(specs []goImportSpec) []byte {
	if len(specs) == 0 {
		return nil
	}
	var stdlib, thirdParty []goImportSpec
	for _, s := range specs {
		if isStdlibImport(s.path) {
			stdlib = append(stdlib, s)
		} else {
			thirdParty = append(thirdParty, s)
		}
	}
	sortSpecs := func(list []goImportSpec) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].path != list[j].path {
				return list[i].path < list[j].path
			}
			return list[i].name < list[j].name
		})
	}
	sortSpecs(stdlib)
	sortSpecs(thirdParty)

	formatSpec := func(s goImportSpec) string {
		var line strings.Builder
		if s.doc != "" {
			for _, dl := range strings.Split(s.doc, "\n") {
				line.WriteString("\t")
				line.WriteString(strings.TrimSpace(dl))
				line.WriteByte('\n')
			}
		}
		line.WriteByte('\t')
		if s.name != "" {
			line.WriteString(s.name)
			line.WriteByte(' ')
		}
		line.WriteString(strconv.Quote(s.path))
		if s.comment != "" {
			line.WriteByte(' ')
			line.WriteString(s.comment)
		}
		line.WriteByte('\n')
		return line.String()
	}

	if len(specs) == 1 && specs[0].doc == "" {
		s := specs[0]
		var buf bytes.Buffer
		buf.WriteString("import ")
		if s.name != "" {
			buf.WriteString(s.name)
			buf.WriteByte(' ')
		}
		buf.WriteString(strconv.Quote(s.path))
		if s.comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(s.comment)
		}
		buf.WriteByte('\n')
		return buf.Bytes()
	}

	var buf bytes.Buffer
	buf.WriteString("import (\n")
	for _, s := range stdlib {
		buf.WriteString(formatSpec(s))
	}
	if len(stdlib) > 0 && len(thirdParty) > 0 {
		buf.WriteByte('\n')
	}
	for _, s := range thirdParty {
		buf.WriteString(formatSpec(s))
	}
	buf.WriteString(")\n")
	return buf.Bytes()
}

func mergeGoDecls(baseDecls, oursDecls, theirsDecls []goDecl) ([]goDecl, bool) {
	baseIndex := make(map[string]int, len(baseDecls))
	for i, d := range baseDecls {
		baseIndex[d.key] = i
	}

	indexSide := func(decls []goDecl) (map[string]goDecl, [][]goDecl, bool) {
		byKey := make(map[string]goDecl, len(decls))
		slots := make([][]goDecl, len(baseDecls)+1)
		lastBaseIdx := -1
		for _, d := range decls {
			byKey[d.key] = d
			if idx, inBase := baseIndex[d.key]; inBase {
				if idx < lastBaseIdx {
					// Surviving base declarations were reordered; fail safe.
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], d)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(oursDecls)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(theirsDecls)
	if !ok {
		return nil, false
	}

	// Detect additions with the same key on both sides across any slot.
	addedKeysTheirs := map[string]goDecl{}
	for _, slot := range theirsSlots {
		for _, d := range slot {
			addedKeysTheirs[d.key] = d
		}
	}
	for _, slot := range oursSlots {
		for _, d := range slot {
			if td, exists := addedKeysTheirs[d.key]; exists && td.normSrc != d.normSrc {
				return nil, false
			}
		}
	}

	var out []goDecl
	emittedKeys := map[string]struct{}{}
	emittedSymbols := map[string]struct{}{}

	emit := func(d goDecl) bool {
		if _, dup := emittedKeys[d.key]; dup {
			return false
		}
		for _, sym := range d.symbols {
			// Blank identifiers ("var:_") can appear more than once in a package,
			// but fail safe if merged concurrently to avoid subtle side-effect ordering.
			if _, dup := emittedSymbols[sym]; dup {
				return false
			}
			emittedSymbols[sym] = struct{}{}
		}
		emittedKeys[d.key] = struct{}{}
		out = append(out, d)
		return true
	}

	emitSlot := func(slotIdx int) bool {
		for _, td := range theirsSlots[slotIdx] {
			if !emit(td) {
				return false
			}
		}
		for _, od := range oursSlots[slotIdx] {
			if td, dup := addedKeysTheirs[od.key]; dup {
				if td.normSrc != od.normSrc {
					return false
				}
				continue // already emitted from theirs
			}
			if !emit(od) {
				return false
			}
		}
		return true
	}

	for i, bd := range baseDecls {
		if !emitSlot(i) {
			return nil, false
		}
		od, inOurs := oursByKey[bd.key]
		td, inTheirs := theirsByKey[bd.key]

		switch {
		case !inOurs && !inTheirs:
			// Both deleted.
		case !inOurs && inTheirs:
			if td.normSrc != bd.normSrc {
				return nil, false // ours deleted, theirs modified
			}
		case inOurs && !inTheirs:
			if od.normSrc != bd.normSrc {
				return nil, false // theirs deleted, ours modified
			}
		default:
			oursChanged := od.normSrc != bd.normSrc
			theirsChanged := td.normSrc != bd.normSrc
			switch {
			case !oursChanged && !theirsChanged:
				if !emit(bd) {
					return nil, false
				}
			case oursChanged && !theirsChanged:
				if !emit(od) {
					return nil, false
				}
			case !oursChanged && theirsChanged:
				if !emit(td) {
					return nil, false
				}
			case od.normSrc == td.normSrc:
				if !emit(od) {
					return nil, false
				}
			default:
				if merged, ok := tryMergeGoFuncBodyLiterals(bd, od, td); ok {
					if !emit(merged) {
						return nil, false
					}
					continue
				}
				// Both sides modified the same declaration differently; fail safe.
				return nil, false
			}
		}
	}

	if !emitSlot(len(baseDecls)) {
		return nil, false
	}
	return out, true
}

func assembleAndVerifyGo(filePath string, header, imports, postImport, body []byte) ([]byte, bool) {
	var buf bytes.Buffer
	buf.Write(header)
	if buf.Len() > 0 && buf.Bytes()[buf.Len()-1] != '\n' {
		buf.WriteByte('\n')
	}
	if len(bytes.TrimSpace(imports)) > 0 {
		buf.WriteByte('\n')
		buf.Write(imports)
	}
	if len(bytes.TrimSpace(postImport)) > 0 {
		buf.WriteByte('\n')
		buf.Write(postImport)
	}
	if len(bytes.TrimSpace(body)) > 0 {
		buf.WriteByte('\n')
		buf.Write(body)
	}

	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return nil, false
	}
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, filePath, formatted, parser.ParseComments); err != nil {
		return nil, false
	}
	return formatted, true
}

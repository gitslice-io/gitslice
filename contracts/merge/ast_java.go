package merge

import (
	"bytes"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// Java (.java) structural parser & 3-way auto-merger
// ---------------------------------------------------------------------------

type javaImportSpec struct {
	isStatic   bool
	path       string
	isWildcard bool
	doc        string
	comment    string
}

func (s javaImportSpec) key() string {
	if s.isStatic {
		return "static:" + s.path
	}
	return s.path
}

func (s javaImportSpec) packagePrefix() string {
	if idx := strings.LastIndexByte(s.path, '.'); idx >= 0 {
		return s.path[:idx]
	}
	return ""
}

func (s javaImportSpec) simpleName() string {
	if s.isWildcard {
		return ""
	}
	if idx := strings.LastIndexByte(s.path, '.'); idx >= 0 {
		return s.path[idx+1:]
	}
	return s.path
}

type javaTypeMeta struct {
	kind             string // class, interface, enum, record, @interface
	name             string
	headerRaw        string // from start of decl up to '{' (excluded)
	headerNorm       string
	openBraceOffset  int
	closeBraceOffset int
	src              []byte
	indent           string
}

type parsedJavaFile struct {
	src           []byte
	pkgName       string
	header        []byte
	importStart   int
	importEnd     int
	importRaw     []byte
	imports       []javaImportSpec
	hasImports    bool
	bodyOffset    int
	postImport    []byte
	decls         []systemsDecl
	hasUnattached bool
	hasDupKeys    bool
}

func mergeJavaAST(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseJavaFileForMerge(base)
	if !ok {
		return nil, false
	}
	o, ok := parseJavaFileForMerge(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseJavaFileForMerge(theirs)
	if !ok {
		return nil, false
	}
	if !compatibleOptionalName(b.pkgName, o.pkgName, t.pkgName) {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedImports, importsOK := mergeJavaImports(b, o, t)
	if !importsOK {
		return nil, false
	}

	// Stage 1: Clean line-level body merge + structurally merged imports.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if out, ok := assembleAndVerifyJava(mergedHeader, mergedImports, nil, mergedBody); ok {
			return out, true
		}
	}

	// Stage 2: Top-level types + member-level merge inside matching types.
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupKeys || o.hasDupKeys || t.hasDupKeys {
		return nil, false
	}

	mergedPostImport, postImportClean := diffutil.Merge3(b.postImport, o.postImport, t.postImport, "ours", "theirs")
	if !postImportClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeSystemsDecls(b.decls, o.decls, t.decls, mergeJavaMatchingType)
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

	return assembleAndVerifyJava(mergedHeader, mergedImports, mergedPostImport, bodyBuf.Bytes())
}

func compatibleOptionalName(base, ours, theirs string) bool {
	return ours == theirs || base == ours || base == theirs
}

func parseJavaFileForMerge(src []byte) (*parsedJavaFile, bool) {
	toks, ok := lexJavaCSharp(src, false)
	if !ok {
		return nil, false
	}
	res := &parsedJavaFile{src: src}
	n := len(toks)
	idx := 0

	// 1. Optional package declaration (with optional leading comments/annotations).
	headerEnd := 0
	for idx < n {
		if toks[idx].kind == jcTokComment {
			j := idx
			for j < n && toks[j].kind == jcTokComment {
				if j > idx && jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
					break
				}
				j++
			}
			// Check if comments precede `package` or are separated by a blank line.
			if j >= n {
				headerEnd = jcExtendToLineEnd(src, toks[j-1].end)
				idx = j
				break
			}
			if toks[j].kind == jcTokIdent && toks[j].text == "package" {
				idx = j
				break
			}
			if jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
				headerEnd = jcExtendToLineEnd(src, toks[j-1].end)
				idx = j
				continue
			}
			break
		}
		break
	}

	if idx < n && toks[idx].kind == jcTokIdent && toks[idx].text == "package" {
		pkgStart := idx + 1
		semi := -1
		for j := pkgStart; j < n; j++ {
			if toks[j].kind == jcTokPunct && toks[j].text == ";" {
				semi = j
				break
			}
		}
		if semi < 0 {
			return nil, false
		}
		var parts []string
		for j := pkgStart; j < semi; j++ {
			if toks[j].kind == jcTokComment {
				continue
			}
			parts = append(parts, toks[j].text)
		}
		res.pkgName = strings.Join(parts, "")
		headerEnd = jcExtendToLineEnd(src, toks[semi].end)
		idx = semi + 1
		if idx < n && toks[idx].kind == jcTokComment && toks[idx].start < headerEnd {
			idx++
		}
	}

	res.header = src[:headerEnd]
	res.importStart = headerEnd
	res.importEnd = headerEnd
	res.bodyOffset = headerEnd

	seenNonImport := false
	firstNonImportStart := len(src)
	seenKeys := map[string]struct{}{}

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if seenNonImport {
				res.hasUnattached = true
			}
			break
		}

		// Attach contiguous leading comments (no blank line).
		docStartIdx := idx
		itemStart := toks[idx].start
		if commentStartIdx < idx {
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if !jcHasBlankLine(src, toks[k].end, nextStart) {
					docStartIdx = k
					nextStart = toks[k].start
					k--
				} else {
					break
				}
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}

		// Import declaration.
		if toks[idx].kind == jcTokIdent && toks[idx].text == "import" {
			if seenNonImport {
				return nil, false
			}
			if res.hasImports && docStartIdx > commentStartIdx {
				return nil, false
			}
			impIdx := idx + 1
			for impIdx < n && toks[impIdx].kind == jcTokComment {
				impIdx++
			}
			isStatic := false
			if impIdx < n && toks[impIdx].kind == jcTokIdent && toks[impIdx].text == "static" {
				isStatic = true
				impIdx++
			}
			semi := -1
			for j := impIdx; j < n; j++ {
				if toks[j].kind == jcTokPunct && toks[j].text == ";" {
					semi = j
					break
				}
			}
			if semi < 0 {
				return nil, false
			}
			var pathParts []string
			for j := impIdx; j < semi; j++ {
				if toks[j].kind == jcTokComment {
					continue
				}
				pathParts = append(pathParts, toks[j].text)
			}
			impPath := strings.Join(pathParts, "")
			if impPath == "" {
				return nil, false
			}
			stmtEnd := jcExtendToLineEnd(src, toks[semi].end)
			nextTok := semi + 1
			var trailingComment string
			if nextTok < n && toks[nextTok].kind == jcTokComment && toks[nextTok].start < stmtEnd {
				trailingComment = strings.TrimSpace(toks[nextTok].text)
				nextTok++
			}
			var docStr string
			if docStartIdx < idx {
				docStr = strings.TrimSpace(string(src[toks[docStartIdx].start:toks[idx-1].end]))
			}
			if !res.hasImports {
				res.hasImports = true
				res.importStart = itemStart
				if itemStart > headerEnd {
					res.header = src[:itemStart]
				}
			}
			res.importEnd = stmtEnd
			res.imports = append(res.imports, javaImportSpec{
				isStatic:   isStatic,
				path:       impPath,
				isWildcard: strings.HasSuffix(impPath, ".*"),
				doc:        docStr,
				comment:    trailingComment,
			})
			idx = nextTok
			continue
		}

		// Top-level type declaration.
		if !seenNonImport {
			seenNonImport = true
			firstNonImportStart = itemStart
			if res.hasImports {
				res.importRaw = src[res.importStart:res.importEnd]
				res.bodyOffset = res.importEnd
			} else {
				res.bodyOffset = headerEnd
			}
		} else if docStartIdx > commentStartIdx {
			res.hasUnattached = true
		}

		decl, endTokIdx, ok := parseJavaTypeDecl(src, toks, idx, itemStart)
		if !ok {
			return nil, false
		}
		itemEnd := jcExtendToLineEnd(src, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[decl.key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[decl.key] = struct{}{}
		decl.end = itemEnd
		decl.src = strings.TrimSpace(string(src[itemStart:itemEnd]))
		decl.normSrc = normalizeSystemsSrc(decl.src)
		res.decls = append(res.decls, decl)
		idx = nextIdx
	}

	if res.hasImports && !seenNonImport {
		res.importRaw = src[res.importStart:res.importEnd]
		res.bodyOffset = res.importEnd
	}
	if len(res.decls) > 0 && firstNonImportStart > res.bodyOffset {
		res.postImport = src[res.bodyOffset:firstNonImportStart]
	} else if len(res.decls) == 0 && len(src) > res.bodyOffset {
		res.postImport = src[res.bodyOffset:]
	}
	return res, true
}

func skipJavaAnnotationsAndModifiers(toks []jcToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == jcTokComment {
			i++
			continue
		}
		// Annotation: @Name(.Name)* ( ... )? — but NOT @interface!
		if toks[i].kind == jcTokPunct && toks[i].text == "@" {
			if i+1 < n && toks[i+1].kind == jcTokIdent && toks[i+1].text == "interface" {
				return i, true
			}
			j := i + 1
			if j >= n || toks[j].kind != jcTokIdent {
				return 0, false
			}
			j++
			for j+1 < n && toks[j].kind == jcTokPunct && toks[j].text == "." && toks[j+1].kind == jcTokIdent {
				j += 2
			}
			if j < n && toks[j].kind == jcTokPunct && toks[j].text == "(" {
				after, ok := jcSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				j = after
			}
			i = j
			continue
		}
		if toks[i].kind == jcTokIdent {
			switch toks[i].text {
			case "public", "protected", "private", "abstract", "static", "final",
				"strictfp", "sealed", "synchronized", "native", "transient", "volatile", "default":
				i++
				continue
			case "non":
				// non-sealed
				if i+2 < n && toks[i+1].kind == jcTokPunct && toks[i+1].text == "-" &&
					toks[i+2].kind == jcTokIdent && toks[i+2].text == "sealed" {
					i += 3
					continue
				}
			}
		}
		break
	}
	return i, true
}

func parseJavaTypeDecl(src []byte, toks []jcToken, startTokIdx, itemStart int) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipJavaAnnotationsAndModifiers(toks, startTokIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}

	kind := ""
	if toks[cur].kind == jcTokPunct && toks[cur].text == "@" && cur+1 < n && toks[cur+1].kind == jcTokIdent && toks[cur+1].text == "interface" {
		kind = "@interface"
		cur += 2
	} else if toks[cur].kind == jcTokIdent {
		switch toks[cur].text {
		case "class", "interface", "enum", "record":
			kind = toks[cur].text
			cur++
		default:
			return systemsDecl{}, 0, false
		}
	} else {
		return systemsDecl{}, 0, false
	}

	for cur < n && toks[cur].kind == jcTokComment {
		cur++
	}
	if cur >= n || toks[cur].kind != jcTokIdent {
		return systemsDecl{}, 0, false
	}
	name := toks[cur].text

	// Scan to opening '{' at depth 0.
	depth := 0
	braceIdx := -1
	for j := cur + 1; j < n; j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "{":
				if depth == 0 {
					braceIdx = j
				}
			case ";":
				if depth == 0 {
					return systemsDecl{}, 0, false
				}
			}
		}
		if braceIdx >= 0 {
			break
		}
	}
	if braceIdx < 0 {
		return systemsDecl{}, 0, false
	}
	after, ok := jcSkipBalanced(toks, braceIdx)
	if !ok {
		return systemsDecl{}, 0, false
	}
	closeBraceIdx := after - 1

	headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
	meta := javaTypeMeta{
		kind:             kind,
		name:             name,
		headerRaw:        headerRaw,
		headerNorm:       normalizeSystemsSrc(headerRaw),
		openBraceOffset:  toks[braceIdx].start,
		closeBraceOffset: toks[closeBraceIdx].start,
		src:              src,
		indent:           jcLineIndent(src, toks[startTokIdx].start),
	}

	return systemsDecl{
		key:     "type:" + name,
		symbols: []string{"type:" + name},
		start:   itemStart,
		meta:    meta,
	}, closeBraceIdx, true
}

func mergeJavaImports(b, o, t *parsedJavaFile) ([]byte, bool) {
	eq := func(x, y []javaImportSpec) bool {
		if len(x) != len(y) {
			return false
		}
		xm := make(map[string]javaImportSpec, len(x))
		for _, s := range x {
			xm[s.key()] = s
		}
		for _, s := range y {
			other, ok := xm[s.key()]
			if !ok || other.doc != s.doc || other.comment != s.comment {
				return false
			}
		}
		return true
	}

	if eq(o.imports, t.imports) {
		return o.importRaw, true
	}
	if eq(b.imports, o.imports) {
		return t.importRaw, true
	}
	if eq(b.imports, t.imports) {
		return o.importRaw, true
	}

	toMap := func(list []javaImportSpec) (map[string]javaImportSpec, bool) {
		m := make(map[string]javaImportSpec, len(list))
		for _, s := range list {
			k := s.key()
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

	// Track additions/removals for wildcard conflict checks.
	var oChanges, tChanges []javaImportSpec
	for k, s := range oMap {
		if _, inB := bMap[k]; !inB {
			oChanges = append(oChanges, s)
		}
	}
	for k, s := range tMap {
		if _, inB := bMap[k]; !inB {
			tChanges = append(tChanges, s)
		}
	}
	for k, s := range bMap {
		if _, inO := oMap[k]; !inO {
			oChanges = append(oChanges, s)
		}
		if _, inT := tMap[k]; !inT {
			tChanges = append(tChanges, s)
		}
	}

	// Fail safe on wildcard import conflicts.
	for _, a := range oChanges {
		for _, c := range tChanges {
			if a.isStatic != c.isStatic {
				continue
			}
			if a.isWildcard && c.isWildcard {
				return nil, false
			}
			if a.isWildcard && c.packagePrefix() == a.packagePrefix() {
				return nil, false
			}
			if c.isWildcard && a.packagePrefix() == c.packagePrefix() {
				return nil, false
			}
		}
	}

	mergedMap := make(map[string]javaImportSpec)
	for k, bs := range bMap {
		os, inO := oMap[k]
		ts, inT := tMap[k]
		if !inO || !inT {
			if inO && (os.doc != bs.doc || os.comment != bs.comment) {
				return nil, false
			}
			if inT && (ts.doc != bs.doc || ts.comment != bs.comment) {
				return nil, false
			}
			continue
		}
		chosen := bs
		if (os.doc != bs.doc || os.comment != bs.comment) && (ts.doc == bs.doc && ts.comment == bs.comment) {
			chosen = os
		} else if (ts.doc != bs.doc || ts.comment != bs.comment) && (os.doc == bs.doc && os.comment == bs.comment) {
			chosen = ts
		} else if os.doc != ts.doc || os.comment != ts.comment {
			return nil, false
		}
		mergedMap[k] = chosen
	}
	for k, ts := range tMap {
		if _, inB := bMap[k]; !inB {
			mergedMap[k] = ts
		}
	}
	for k, os := range oMap {
		if _, inB := bMap[k]; !inB {
			if existing, exists := mergedMap[k]; exists {
				if existing.doc != os.doc || existing.comment != os.comment {
					if existing.doc == "" && existing.comment == "" {
						mergedMap[k] = os
					} else if os.doc != "" || os.comment != "" {
						return nil, false
					}
				}
				continue
			}
			mergedMap[k] = os
		}
	}

	// Check for simple-name collisions among non-wildcard imports.
	regularSimple := map[string]string{}
	staticSimple := map[string]string{}
	var regular, static []javaImportSpec
	for _, s := range mergedMap {
		if !s.isWildcard {
			sn := s.simpleName()
			if s.isStatic {
				if prev, dup := staticSimple[sn]; dup && prev != s.path {
					return nil, false
				}
				staticSimple[sn] = s.path
			} else {
				if prev, dup := regularSimple[sn]; dup && prev != s.path {
					return nil, false
				}
				regularSimple[sn] = s.path
			}
		}
		if s.isStatic {
			static = append(static, s)
		} else {
			regular = append(regular, s)
		}
	}

	sort.Slice(regular, func(i, j int) bool { return regular[i].path < regular[j].path })
	sort.Slice(static, func(i, j int) bool { return static[i].path < static[j].path })

	var buf bytes.Buffer
	writeSpec := func(s javaImportSpec) {
		if s.doc != "" {
			buf.WriteString(s.doc)
			buf.WriteByte('\n')
		}
		buf.WriteString("import ")
		if s.isStatic {
			buf.WriteString("static ")
		}
		buf.WriteString(s.path)
		buf.WriteByte(';')
		if s.comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(s.comment)
		}
		buf.WriteByte('\n')
	}
	for _, s := range regular {
		writeSpec(s)
	}
	if len(regular) > 0 && len(static) > 0 {
		buf.WriteByte('\n')
	}
	for _, s := range static {
		writeSpec(s)
	}
	return buf.Bytes(), true
}

func mergeJavaMatchingType(bd, od, td systemsDecl) (systemsDecl, bool) {
	bm, ok1 := bd.meta.(javaTypeMeta)
	om, ok2 := od.meta.(javaTypeMeta)
	tm, ok3 := td.meta.(javaTypeMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	if bm.kind != om.kind || bm.kind != tm.kind {
		return systemsDecl{}, false
	}

	// Merge type header (annotations, modifiers, generics, extends/implements/permits).
	mergedHeader := bm.headerRaw
	switch {
	case om.headerNorm == bm.headerNorm && tm.headerNorm == bm.headerNorm:
		mergedHeader = bm.headerRaw
	case om.headerNorm != bm.headerNorm && tm.headerNorm == bm.headerNorm:
		mergedHeader = om.headerRaw
	case tm.headerNorm != bm.headerNorm && om.headerNorm == bm.headerNorm:
		mergedHeader = tm.headerRaw
	case om.headerNorm == tm.headerNorm:
		mergedHeader = om.headerRaw
	default:
		return systemsDecl{}, false
	}

	bBody, ok := parseJavaTypeBody(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oBody, ok := parseJavaTypeBody(om)
	if !ok {
		return systemsDecl{}, false
	}
	tBody, ok := parseJavaTypeBody(tm)
	if !ok {
		return systemsDecl{}, false
	}
	if bBody.hasUnattached || oBody.hasUnattached || tBody.hasUnattached {
		return systemsDecl{}, false
	}
	if bBody.hasDupKeys || oBody.hasDupKeys || tBody.hasDupKeys {
		return systemsDecl{}, false
	}

	// For enums, merge the enum-constants prologue cleanly (fail safe if both sides edited it differently).
	mergedEnumConsts := ""
	if bm.kind == "enum" {
		bC := normalizeSystemsSrc(bBody.enumConsts)
		oC := normalizeSystemsSrc(oBody.enumConsts)
		tC := normalizeSystemsSrc(tBody.enumConsts)
		switch {
		case oC == bC && tC == bC:
			mergedEnumConsts = bBody.enumConsts
		case oC != bC && tC == bC:
			mergedEnumConsts = oBody.enumConsts
		case tC != bC && oC == bC:
			mergedEnumConsts = tBody.enumConsts
		case oC == tC:
			mergedEnumConsts = oBody.enumConsts
		default:
			return systemsDecl{}, false
		}
	}

	mergedMembers, ok := mergeSystemsDecls(bBody.members, oBody.members, tBody.members, mergeJavaMatchingType)
	if !ok {
		return systemsDecl{}, false
	}

	memberIndent := bBody.memberIndent
	if memberIndent == "" {
		memberIndent = oBody.memberIndent
	}
	if memberIndent == "" {
		memberIndent = tBody.memberIndent
	}
	if memberIndent == "" {
		memberIndent = bm.indent + "    "
	}

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteString(" {\n")
	wroteSection := false
	if strings.TrimSpace(mergedEnumConsts) != "" {
		buf.WriteString(reindentBlock(mergedEnumConsts, memberIndent))
		buf.WriteByte('\n')
		wroteSection = true
	}
	for i, m := range mergedMembers {
		if i > 0 || wroteSection {
			buf.WriteByte('\n')
		}
		buf.WriteString(reindentBlock(m.src, memberIndent))
		buf.WriteByte('\n')
	}
	buf.WriteString(bm.indent)
	buf.WriteByte('}')

	outSrc := buf.String()
	return systemsDecl{
		key:     bd.key,
		symbols: bd.symbols,
		src:     outSrc,
		normSrc: normalizeSystemsSrc(outSrc),
	}, true
}

type parsedJavaTypeBody struct {
	enumConsts    string
	members       []systemsDecl
	memberIndent  string
	hasUnattached bool
	hasDupKeys    bool
}

func parseJavaTypeBody(meta javaTypeMeta) (*parsedJavaTypeBody, bool) {
	inner := meta.src[meta.openBraceOffset+1 : meta.closeBraceOffset]
	toks, ok := lexJavaCSharp(inner, false)
	if !ok {
		return nil, false
	}
	res := &parsedJavaTypeBody{}
	n := len(toks)
	idx := 0

	// For enum bodies, locate the ';' separating enum constants from members.
	if meta.kind == "enum" {
		depth := 0
		semiIdx := -1
		for j := 0; j < n; j++ {
			if toks[j].kind == jcTokPunct {
				switch toks[j].text {
				case "{", "(", "[":
					depth++
				case "}", ")", "]":
					depth--
				case ";":
					if depth == 0 {
						semiIdx = j
					}
				}
			}
			if semiIdx >= 0 {
				break
			}
		}
		if semiIdx < 0 {
			// Enum has only constants (no member section); fail safe on concurrent edit.
			res.enumConsts = strings.TrimSpace(string(inner))
			return res, true
		}
		res.enumConsts = strings.TrimSpace(string(inner[:toks[semiIdx].end]))
		idx = semiIdx + 1
		// Skip same-line trailing comment after ';'.
		semiLineEnd := jcExtendToLineEnd(inner, toks[semiIdx].end)
		if idx < n && toks[idx].kind == jcTokComment && toks[idx].start < semiLineEnd {
			res.enumConsts = strings.TrimSpace(string(inner[:semiLineEnd]))
			idx++
		}
	}

	seenKeys := map[string]struct{}{}
	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if commentStartIdx < idx {
				res.hasUnattached = true
			}
			break
		}

		// Skip empty stray semicolons.
		if toks[idx].kind == jcTokPunct && toks[idx].text == ";" {
			idx++
			continue
		}

		docStartIdx := idx
		itemStart := toks[idx].start
		if commentStartIdx < idx {
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if !jcHasBlankLine(inner, toks[k].end, nextStart) {
					docStartIdx = k
					nextStart = toks[k].start
					k--
				} else {
					break
				}
			}
			if docStartIdx > commentStartIdx {
				res.hasUnattached = true
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}

		if res.memberIndent == "" {
			res.memberIndent = jcLineIndent(inner, itemStart)
		}

		member, endTokIdx, ok := parseJavaMember(inner, toks, idx, itemStart, meta.name, meta.kind)
		if !ok {
			return nil, false
		}
		itemEnd := jcExtendToLineEnd(inner, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[member.key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[member.key] = struct{}{}
		member.end = itemEnd
		member.src = strings.TrimSpace(string(inner[itemStart:itemEnd]))
		member.normSrc = normalizeSystemsSrc(member.src)
		res.members = append(res.members, member)
		idx = nextIdx
	}

	return res, true
}

func parseJavaMember(src []byte, toks []jcToken, startTokIdx, itemStart int, enclosingName, enclosingKind string) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipJavaAnnotationsAndModifiers(toks, startTokIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}

	// Check if static/instance initializer block: `[static] { ... }`
	if toks[cur].kind == jcTokPunct && toks[cur].text == "{" {
		after, ok := jcSkipBalanced(toks, cur)
		if !ok {
			return systemsDecl{}, 0, false
		}
		isStatic := false
		for j := startTokIdx; j < cur; j++ {
			if toks[j].kind == jcTokIdent && toks[j].text == "static" {
				isStatic = true
			}
		}
		key := "init:instance"
		if isStatic {
			key = "init:static"
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, after - 1, true
	}

	// Check nested type declaration.
	if (toks[cur].kind == jcTokPunct && toks[cur].text == "@" && cur+1 < n && toks[cur+1].kind == jcTokIdent && toks[cur+1].text == "interface") ||
		(toks[cur].kind == jcTokIdent && (toks[cur].text == "class" || toks[cur].text == "interface" || toks[cur].text == "enum" || toks[cur].text == "record")) {
		return parseJavaTypeDecl(src, toks, startTokIdx, itemStart)
	}

	// Skip optional method/constructor type parameters `<T extends Foo>`.
	scanPos := cur
	if scanPos < n && toks[scanPos].kind == jcTokPunct && toks[scanPos].text == "<" {
		if after, ok := jcSkipAngleBrackets(toks, scanPos); ok {
			scanPos = after
		}
	}

	// Check compact record constructor: `public RecordName { ... }`
	if enclosingKind == "record" && scanPos+1 < n && toks[scanPos].kind == jcTokIdent && toks[scanPos].text == enclosingName &&
		toks[scanPos+1].kind == jcTokPunct && toks[scanPos+1].text == "{" {
		after, ok := jcSkipBalanced(toks, scanPos+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: "ctor:compact", symbols: []string{"ctor:compact"}, start: itemStart}, after - 1, true
	}

	// Distinguish constructor / method vs field:
	// Scan tokens at depth 0 until we see '(', '=', ';', or '{'.
	parenIdx := -1
	eqIdx := -1
	semiIdx := -1
	angleDepth := 0
	for j := scanPos; j < n; j++ {
		if toks[j].kind == jcTokComment {
			continue
		}
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "<":
				angleDepth++
			case ">":
				if angleDepth > 0 {
					angleDepth--
				}
			case ">>":
				angleDepth -= 2
				if angleDepth < 0 {
					angleDepth = 0
				}
			case "(":
				if angleDepth == 0 {
					parenIdx = j
				}
			case "=":
				if angleDepth == 0 {
					eqIdx = j
				}
			case ";":
				if angleDepth == 0 {
					semiIdx = j
				}
			case "[":
				after, ok := jcSkipBalanced(toks, j)
				if !ok {
					return systemsDecl{}, 0, false
				}
				j = after - 1
			}
		}
		if parenIdx >= 0 || eqIdx >= 0 || semiIdx >= 0 {
			break
		}
	}

	// Constructor or Method: we hit '(' before '=' or ';'.
	if parenIdx >= 0 && parenIdx > scanPos {
		// Name is the identifier right before '('.
		nameIdx := parenIdx - 1
		for nameIdx >= scanPos && toks[nameIdx].kind == jcTokComment {
			nameIdx--
		}
		if nameIdx < scanPos || toks[nameIdx].kind != jcTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[nameIdx].text
		afterParen, ok := jcSkipBalanced(toks, parenIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		paramSig := canonicalJavaParamTypes(toks[parenIdx+1 : afterParen-1])

		// Scan from afterParen to body '{ ... }' or ';' (handling `default ... ;` in @interface).
		endIdx := -1
		depth := 0
		for j := afterParen; j < n; j++ {
			if toks[j].kind == jcTokPunct {
				switch toks[j].text {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				case "{":
					if depth == 0 {
						afterBody, ok := jcSkipBalanced(toks, j)
						if !ok {
							return systemsDecl{}, 0, false
						}
						// Inside @interface `default { ... };` has trailing ';'.
						nxt := afterBody
						for nxt < n && toks[nxt].kind == jcTokComment {
							nxt++
						}
						if enclosingKind == "@interface" && nxt < n && toks[nxt].kind == jcTokPunct && toks[nxt].text == ";" {
							endIdx = nxt
						} else {
							endIdx = afterBody - 1
						}
					}
				case ";":
					if depth == 0 {
						endIdx = j
					}
				}
			}
			if endIdx >= 0 {
				break
			}
		}
		if endIdx < 0 {
			return systemsDecl{}, 0, false
		}

		// Constructor if nameIdx == scanPos (no return type) and name == enclosingName.
		if nameIdx == scanPos && name == enclosingName {
			k := "ctor:" + paramSig
			return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
		}
		k := "method:" + name + "(" + paramSig + ")"
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Field declaration: scan to terminating ';' at depth 0.
	depth := 0
	endSemi := -1
	for j := scanPos; j < n; j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "{", "(", "[":
				depth++
			case "}", ")", "]":
				depth--
			case ";":
				if depth == 0 {
					endSemi = j
				}
			}
		}
		if endSemi >= 0 {
			break
		}
	}
	if endSemi < 0 {
		return systemsDecl{}, 0, false
	}

	fieldNames := extractFieldNames(toks[scanPos:endSemi], false)
	if len(fieldNames) == 0 {
		return systemsDecl{}, 0, false
	}
	syms := make([]string, 0, len(fieldNames))
	for _, fn := range fieldNames {
		syms = append(syms, "field:"+fn)
	}
	if len(fieldNames) == 1 {
		return systemsDecl{key: "field:" + fieldNames[0], symbols: syms, start: itemStart}, endSemi, true
	}
	sorted := append([]string(nil), fieldNames...)
	sort.Strings(sorted)
	return systemsDecl{key: "fields:" + strings.Join(sorted, ","), symbols: syms, start: itemStart}, endSemi, true
}

func canonicalJavaParamTypes(toks []jcToken) string {
	parts := splitTopLevelComma(toks)
	var out []string
	for _, p := range parts {
		// Strip annotations and `final`.
		i := 0
		for i < len(p) {
			if p[i].kind == jcTokComment {
				i++
				continue
			}
			if p[i].kind == jcTokPunct && p[i].text == "@" {
				j := i + 1
				for j < len(p) && p[j].kind == jcTokIdent {
					j++
					if j < len(p) && p[j].kind == jcTokPunct && p[j].text == "." {
						j++
						continue
					}
					break
				}
				if j < len(p) && p[j].kind == jcTokPunct && p[j].text == "(" {
					if after, ok := jcSkipBalanced(p, j); ok {
						j = after
					}
				}
				i = j
				continue
			}
			if p[i].kind == jcTokIdent && p[i].text == "final" {
				i++
				continue
			}
			break
		}
		var cleaned []jcToken
		for ; i < len(p); i++ {
			if p[i].kind != jcTokComment {
				cleaned = append(cleaned, p[i])
			}
		}
		if len(cleaned) == 0 {
			continue
		}
		// Count trailing C-style array brackets after param name (e.g. `int a[]`).
		trailingArrays := 0
		end := len(cleaned)
		for end >= 2 && cleaned[end-1].kind == jcTokPunct && cleaned[end-1].text == "]" &&
			cleaned[end-2].kind == jcTokPunct && cleaned[end-2].text == "[" {
			trailingArrays++
			end -= 2
		}
		// Strip trailing parameter variable name (must be ident and not the sole token).
		if end > 1 && cleaned[end-1].kind == jcTokIdent {
			end--
		}
		// Erase generic type arguments `<...>` and normalize `...` varargs to `[]`
		// so methods with identical JVM erased signatures collide safely.
		var erased []jcToken
		for idx := 0; idx < end; idx++ {
			if cleaned[idx].kind == jcTokPunct && cleaned[idx].text == "<" {
				if after, ok := jcSkipAngleBrackets(cleaned, idx); ok {
					idx = after - 1
					continue
				}
			}
			if cleaned[idx].kind == jcTokPunct && cleaned[idx].text == "..." {
				trailingArrays++
				continue
			}
			erased = append(erased, cleaned[idx])
		}
		typ := jcNormalizeTokens(erased)
		for k := 0; k < trailingArrays; k++ {
			typ += "[]"
		}
		out = append(out, typ)
	}
	return strings.Join(out, ",")
}

func splitTopLevelComma(toks []jcToken) [][]jcToken {
	var parts [][]jcToken
	depth := 0
	angleDepth := 0
	start := 0
	for i := 0; i < len(toks); i++ {
		if toks[i].kind == jcTokPunct {
			switch toks[i].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case "<":
				if depth == 0 {
					angleDepth++
				}
			case ">":
				if depth == 0 && angleDepth > 0 {
					angleDepth--
				}
			case ">>":
				if depth == 0 {
					angleDepth -= 2
					if angleDepth < 0 {
						angleDepth = 0
					}
				}
			case ",":
				if depth == 0 && angleDepth == 0 {
					parts = append(parts, toks[start:i])
					start = i + 1
				}
			}
		}
	}
	if start < len(toks) {
		parts = append(parts, toks[start:])
	}
	return parts
}

func extractFieldNames(toks []jcToken, isCSharp bool) []string {
	// Split declarators on top-level commas; each declarator's name is the last
	// identifier before '=' (or end of declarator, ignoring trailing '[]').
	parts := splitTopLevelComma(toks)
	var names []string
	for _, p := range parts {
		depth := 0
		limit := len(p)
		for i := 0; i < len(p); i++ {
			if p[i].kind == jcTokPunct {
				switch p[i].text {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
				case "=":
					if depth == 0 {
						limit = i
					}
				}
			}
			if limit < len(p) {
				break
			}
		}
		// Walk backwards from limit-1 skipping comments and trailing '[]'.
		j := limit - 1
		for j >= 0 {
			if p[j].kind == jcTokComment {
				j--
				continue
			}
			if j >= 1 && p[j].kind == jcTokPunct && p[j].text == "]" && p[j-1].kind == jcTokPunct && p[j-1].text == "[" {
				j -= 2
				continue
			}
			break
		}
		if j >= 0 && p[j].kind == jcTokIdent {
			name := p[j].text
			if isCSharp {
				name = strings.TrimPrefix(name, "@")
			}
			names = append(names, name)
		}
	}
	return names
}

func reindentBlock(block, targetIndent string) string {
	block = strings.ReplaceAll(block, "\r\n", "\n")
	lines := strings.Split(strings.Trim(block, "\n"), "\n")
	if len(lines) == 0 {
		return ""
	}
	// Find minimum common leading indent across non-empty lines after line 0
	// (since TrimSpace may have stripped line 0's leading indent).
	baseIndent := ""
	if len(lines) > 1 {
		minSpaces := -1
		for _, line := range lines[1:] {
			if strings.TrimSpace(line) == "" {
				continue
			}
			ws := 0
			for ws < len(line) && (line[ws] == ' ' || line[ws] == '\t') {
				ws++
			}
			if minSpaces < 0 || ws < minSpaces {
				minSpaces = ws
				baseIndent = line[:ws]
			}
		}
	}
	var out []string
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			out = append(out, "")
			continue
		}
		if i == 0 {
			out = append(out, targetIndent+strings.TrimLeft(line, " \t"))
			continue
		}
		if baseIndent != "" && strings.HasPrefix(line, baseIndent) {
			out = append(out, targetIndent+line[len(baseIndent):])
		} else {
			out = append(out, targetIndent+strings.TrimLeft(line, " \t"))
		}
	}
	return strings.Join(out, "\n")
}

func assembleAndVerifyJava(header, imports, postImport, body []byte) ([]byte, bool) {
	var buf bytes.Buffer
	writePart := func(p []byte) {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) == 0 {
			return
		}
		if buf.Len() > 0 {
			if buf.Bytes()[buf.Len()-1] != '\n' {
				buf.WriteByte('\n')
			}
			buf.WriteByte('\n')
		}
		buf.Write(trimmed)
		buf.WriteByte('\n')
	}

	if len(bytes.TrimSpace(header)) > 0 {
		buf.Write(bytes.TrimRight(header, " \t\r\n"))
		buf.WriteByte('\n')
	}
	writePart(imports)
	writePart(postImport)
	writePart(body)

	out := buf.Bytes()
	if len(out) == 0 {
		return out, true
	}
	parsed, ok := parseJavaFileForMerge(out)
	if !ok || parsed.hasDupKeys {
		return nil, false
	}
	return out, true
}

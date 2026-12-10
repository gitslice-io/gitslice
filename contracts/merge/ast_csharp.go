package merge

import (
	"bytes"
	"sort"
	"strconv"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// C# (.cs) structural parser & 3-way auto-merger
// ---------------------------------------------------------------------------

type csUsingSpec struct {
	isGlobal bool
	isStatic bool
	alias    string
	target   string
	doc      string
	comment  string
}

func (u csUsingSpec) key() string {
	var b strings.Builder
	if u.isGlobal {
		b.WriteString("global:")
	}
	if u.isStatic {
		b.WriteString("static:")
	}
	if u.alias != "" {
		b.WriteString(u.alias)
		b.WriteByte('=')
	}
	b.WriteString(u.target)
	return b.String()
}

type csContainerMeta struct {
	isNamespace      bool
	kind             string // namespace, class, struct, interface, enum, record, record class, record struct
	name             string
	headerRaw        string
	headerNorm       string
	openBraceOffset  int
	closeBraceOffset int
	src              []byte
	indent           string
}

type parsedCSharpFile struct {
	src                []byte
	header             []byte
	usingStart         int
	usingEnd           int
	usingRaw           []byte
	usings             []csUsingSpec
	hasUsings          bool
	hasPreprocInUsings bool
	bodyOffset         int
	fileScopedNS       string
	fileScopedNSRaw    []byte
	postUsing          []byte
	decls              []systemsDecl
	hasBodyPreproc     bool
	hasUnattached      bool
	hasDupKeys         bool
}

func isUnsafeCSharpPreproc(dir string) bool {
	switch dir {
	case "if", "elif", "else", "endif", "region", "endregion", "define", "undef":
		return true
	default:
		return false
	}
}

func mergeCSharpAST(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseCSharpFileForMerge(base)
	if !ok {
		return nil, false
	}
	o, ok := parseCSharpFileForMerge(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseCSharpFileForMerge(theirs)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedUsings, usingsOK := mergeCSharpUsings(b, o, t)
	if !usingsOK {
		return nil, false
	}

	// Stage 1: Clean line-level body merge + structurally merged usings.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if out, ok := assembleAndVerifyCSharp(mergedHeader, mergedUsings, nil, nil, mergedBody); ok {
			return out, true
		}
	}

	// Stage 2: Namespaces + Types + Members structural merge.
	// Strictly fail safe if conditional/region preprocessor directives exist in body.
	if b.hasBodyPreproc || o.hasBodyPreproc || t.hasBodyPreproc {
		return nil, false
	}
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupKeys || o.hasDupKeys || t.hasDupKeys {
		return nil, false
	}
	if !compatibleOptionalName(b.fileScopedNS, o.fileScopedNS, t.fileScopedNS) {
		return nil, false
	}

	mergedNS, nsClean := diffutil.Merge3(b.fileScopedNSRaw, o.fileScopedNSRaw, t.fileScopedNSRaw, "ours", "theirs")
	if !nsClean {
		return nil, false
	}

	mergedPostUsing, postClean := diffutil.Merge3(b.postUsing, o.postUsing, t.postUsing, "ours", "theirs")
	if !postClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeSystemsDecls(b.decls, o.decls, t.decls, mergeCSharpContainer)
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

	return assembleAndVerifyCSharp(mergedHeader, mergedUsings, mergedNS, mergedPostUsing, bodyBuf.Bytes())
}

func parseCSharpFileForMerge(src []byte) (*parsedCSharpFile, bool) {
	toks, ok := lexJavaCSharp(src, true)
	if !ok {
		return nil, false
	}
	res := &parsedCSharpFile{src: src}
	n := len(toks)
	idx := 0

	// 1. Header: leading comments and safe header directives (#nullable, #pragma).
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
			if j >= n || toks[j].kind == jcTokPreproc || jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
				headerEnd = jcExtendToLineEnd(src, toks[j-1].end)
				idx = j
				continue
			}
			break
		}
		if toks[idx].kind == jcTokPreproc && (toks[idx].directive == "nullable" || toks[idx].directive == "pragma") {
			headerEnd = jcExtendToLineEnd(src, toks[idx].end)
			idx++
			continue
		}
		break
	}

	res.header = src[:headerEnd]
	res.usingStart = headerEnd
	res.usingEnd = headerEnd
	res.bodyOffset = headerEnd

	// 2. Scan top-level `using` block (detecting any #if/#region inside or wrapping usings).
	// Look ahead to find the last top-level `using` before any namespace/type declaration.
	usingScanIdx := idx
	lastUsingEndTok := -1
	sawPreprocBeforeOrInUsings := false
	preprocStart := -1
	for j := usingScanIdx; j < n; j++ {
		if toks[j].kind == jcTokComment {
			continue
		}
		if toks[j].kind == jcTokPreproc {
			if isUnsafeCSharpPreproc(toks[j].directive) {
				if preprocStart < 0 {
					preprocStart = toks[j].start
				}
				sawPreprocBeforeOrInUsings = true
				continue
			}
			continue
		}
		if isCSharpUsingStart(toks, j) {
			semi := findCSharpUsingEnd(toks, j)
			if semi < 0 {
				return nil, false
			}
			lastUsingEndTok = semi
			j = semi
			continue
		}
		// Hit first non-using token (namespace, type, attribute, etc.).
		break
	}

	if lastUsingEndTok >= 0 {
		// Also include a trailing #endif/#endregion immediately closing a using block if any.
		endUsingTok := lastUsingEndTok
		if sawPreprocBeforeOrInUsings {
			k := lastUsingEndTok + 1
			for k < n && (toks[k].kind == jcTokComment || (toks[k].kind == jcTokPreproc && (toks[k].directive == "endif" || toks[k].directive == "endregion"))) {
				if toks[k].kind == jcTokPreproc {
					endUsingTok = k
				}
				k++
			}
			res.hasPreprocInUsings = true
			startOff := toks[usingScanIdx].start
			if preprocStart >= 0 && preprocStart < startOff {
				startOff = preprocStart
			}
			res.hasUsings = true
			res.usingStart = startOff
			res.usingEnd = jcExtendToLineEnd(src, toks[endUsingTok].end)
			res.usingRaw = src[res.usingStart:res.usingEnd]
			res.bodyOffset = res.usingEnd
			idx = endUsingTok + 1
		} else {
			// Clean using block with no unsafe preprocessor directives!
			for idx <= lastUsingEndTok {
				commentStartIdx := idx
				for idx <= lastUsingEndTok && toks[idx].kind == jcTokComment {
					idx++
				}
				if idx > lastUsingEndTok {
					break
				}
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
					if res.hasUsings && docStartIdx > commentStartIdx {
						return nil, false
					}
					if docStartIdx < idx {
						itemStart = toks[docStartIdx].start
					}
				}
				if !isCSharpUsingStart(toks, idx) {
					return nil, false
				}
				spec, semi, ok := parseCSharpUsingStmt(src, toks, idx, docStartIdx)
				if !ok {
					return nil, false
				}
				stmtEnd := jcExtendToLineEnd(src, toks[semi].end)
				nextTok := semi + 1
				if nextTok < n && toks[nextTok].kind == jcTokComment && toks[nextTok].start < stmtEnd {
					spec.comment = strings.TrimSpace(toks[nextTok].text)
					nextTok++
				}
				if !res.hasUsings {
					res.hasUsings = true
					res.usingStart = itemStart
					if itemStart > headerEnd {
						res.header = src[:itemStart]
					}
				}
				res.usingEnd = stmtEnd
				res.usings = append(res.usings, spec)
				idx = nextTok
			}
			res.usingRaw = src[res.usingStart:res.usingEnd]
			res.bodyOffset = res.usingEnd
		}
	}

	// 3. Parse body: optional file-scoped namespace + top-level namespaces/types.
	bodyStartIdx := idx
	for j := bodyStartIdx; j < n; j++ {
		if toks[j].kind == jcTokPreproc && isUnsafeCSharpPreproc(toks[j].directive) {
			res.hasBodyPreproc = true
			break
		}
	}

	// If body has unsafe preproc directives, Stage 2 will decline anyway, but we
	// still return ok=true so Stage 1 (merged usings + clean line body merge) can succeed!
	if res.hasBodyPreproc {
		return res, true
	}

	// Check for optional file-scoped namespace: `namespace Foo.Bar;`
	nsProbe := idx
	for nsProbe < n && toks[nsProbe].kind == jcTokComment {
		nsProbe++
	}
	if nsProbe < n && toks[nsProbe].kind == jcTokIdent && toks[nsProbe].text == "namespace" {
		name, endIdx, isFileScoped, ok := probeCSharpNamespaceHeader(toks, nsProbe)
		if ok && isFileScoped {
			nsStart := toks[idx].start
			nsEnd := jcExtendToLineEnd(src, toks[endIdx].end)
			res.fileScopedNS = name
			res.fileScopedNSRaw = src[nsStart:nsEnd]
			idx = endIdx + 1
			if idx < n && toks[idx].kind == jcTokComment && toks[idx].start < nsEnd {
				idx++
			}
		}
	}

	decls, postUsing, hasUnattached, hasDupKeys, ok := parseCSharpDecls(src, toks, idx, res.bodyOffset, len(res.fileScopedNSRaw) > 0)
	if !ok {
		// If Stage 2 decl parsing fails (e.g. top-level statements), still allow
		// Stage 1 if we haven't had a lex error — mark hasBodyPreproc so Stage 2 fails safe!
		res.hasBodyPreproc = true
		return res, true
	}
	res.decls = decls
	res.postUsing = postUsing
	res.hasUnattached = hasUnattached
	res.hasDupKeys = hasDupKeys
	return res, true
}

func isCSharpUsingStart(toks []jcToken, i int) bool {
	n := len(toks)
	if i >= n || toks[i].kind != jcTokIdent {
		return false
	}
	if toks[i].text == "global" && i+1 < n && toks[i+1].kind == jcTokIdent && toks[i+1].text == "using" {
		return true
	}
	if toks[i].text == "using" {
		// Make sure it's not a `using (...)` statement or `using var x = ...;`
		if i+1 < n && toks[i+1].kind == jcTokPunct && toks[i+1].text == "(" {
			return false
		}
		if i+1 < n && toks[i+1].kind == jcTokIdent && toks[i+1].text == "var" {
			return false
		}
		return true
	}
	return false
}

func findCSharpUsingEnd(toks []jcToken, i int) int {
	depth := 0
	for j := i; j < len(toks); j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ";":
				if depth == 0 {
					return j
				}
			}
		}
	}
	return -1
}

func parseCSharpUsingStmt(src []byte, toks []jcToken, idx, docStartIdx int) (csUsingSpec, int, bool) {
	semi := findCSharpUsingEnd(toks, idx)
	if semi < 0 {
		return csUsingSpec{}, 0, false
	}
	spec := csUsingSpec{}
	if docStartIdx < idx {
		spec.doc = strings.TrimSpace(string(src[toks[docStartIdx].start:toks[idx-1].end]))
	}
	cur := idx
	if toks[cur].kind == jcTokIdent && toks[cur].text == "global" {
		spec.isGlobal = true
		cur++
	}
	if cur >= semi || toks[cur].kind != jcTokIdent || toks[cur].text != "using" {
		return csUsingSpec{}, 0, false
	}
	cur++
	for cur < semi && toks[cur].kind == jcTokComment {
		cur++
	}
	if cur < semi && toks[cur].kind == jcTokIdent && toks[cur].text == "static" {
		spec.isStatic = true
		cur++
		for cur < semi && toks[cur].kind == jcTokComment {
			cur++
		}
	}
	// Check for alias: `Ident = Target`
	if cur+1 < semi && toks[cur].kind == jcTokIdent && toks[cur+1].kind == jcTokPunct && toks[cur+1].text == "=" {
		spec.alias = toks[cur].text
		cur += 2
	}
	spec.target = jcNormalizeTokens(toks[cur:semi])
	if spec.target == "" {
		return csUsingSpec{}, 0, false
	}
	return spec, semi, true
}

func mergeCSharpUsings(b, o, t *parsedCSharpFile) ([]byte, bool) {
	if b.hasPreprocInUsings || o.hasPreprocInUsings || t.hasPreprocInUsings {
		// Preprocessor directives (#if/#region) inside using block:
		// only succeed if at most one side changed the raw using block!
		bRaw := normalizeSystemsSrc(string(b.usingRaw))
		oRaw := normalizeSystemsSrc(string(o.usingRaw))
		tRaw := normalizeSystemsSrc(string(t.usingRaw))
		switch {
		case oRaw == tRaw:
			return o.usingRaw, true
		case oRaw == bRaw:
			return t.usingRaw, true
		case tRaw == bRaw:
			return o.usingRaw, true
		default:
			return nil, false
		}
	}

	eq := func(x, y []csUsingSpec) bool {
		if len(x) != len(y) {
			return false
		}
		xm := make(map[string]csUsingSpec, len(x))
		for _, u := range x {
			xm[u.key()] = u
		}
		for _, u := range y {
			other, ok := xm[u.key()]
			if !ok || other.doc != u.doc || other.comment != u.comment {
				return false
			}
		}
		return true
	}

	if eq(o.usings, t.usings) {
		return o.usingRaw, true
	}
	if eq(b.usings, o.usings) {
		return t.usingRaw, true
	}
	if eq(b.usings, t.usings) {
		return o.usingRaw, true
	}

	toMap := func(list []csUsingSpec) (map[string]csUsingSpec, bool) {
		m := make(map[string]csUsingSpec, len(list))
		for _, u := range list {
			k := u.key()
			if _, dup := m[k]; dup {
				return nil, false
			}
			m[k] = u
		}
		return m, true
	}

	bMap, ok := toMap(b.usings)
	if !ok {
		return nil, false
	}
	oMap, ok := toMap(o.usings)
	if !ok {
		return nil, false
	}
	tMap, ok := toMap(t.usings)
	if !ok {
		return nil, false
	}

	mergedMap := make(map[string]csUsingSpec)
	for k, bu := range bMap {
		ou, inO := oMap[k]
		tu, inT := tMap[k]
		if !inO || !inT {
			if inO && (ou.doc != bu.doc || ou.comment != bu.comment) {
				return nil, false
			}
			if inT && (tu.doc != bu.doc || tu.comment != bu.comment) {
				return nil, false
			}
			continue
		}
		chosen := bu
		if (ou.doc != bu.doc || ou.comment != bu.comment) && (tu.doc == bu.doc && tu.comment == bu.comment) {
			chosen = ou
		} else if (tu.doc != bu.doc || tu.comment != bu.comment) && (ou.doc == bu.doc && ou.comment == bu.comment) {
			chosen = tu
		} else if ou.doc != tu.doc || ou.comment != tu.comment {
			return nil, false
		}
		mergedMap[k] = chosen
	}
	for k, tu := range tMap {
		if _, inB := bMap[k]; !inB {
			mergedMap[k] = tu
		}
	}
	for k, ou := range oMap {
		if _, inB := bMap[k]; !inB {
			if existing, exists := mergedMap[k]; exists {
				if existing.doc != ou.doc || existing.comment != ou.comment {
					if existing.doc == "" && existing.comment == "" {
						mergedMap[k] = ou
					} else if ou.doc != "" || ou.comment != "" {
						return nil, false
					}
				}
				continue
			}
			mergedMap[k] = ou
		}
	}

	// Check alias collisions.
	aliasTarget := map[string]string{}
	targetAlias := map[string]string{}
	merged := make([]csUsingSpec, 0, len(mergedMap))
	for _, u := range mergedMap {
		if u.alias != "" {
			if prev, exists := aliasTarget[u.alias]; exists && prev != u.target {
				return nil, false
			}
			aliasTarget[u.alias] = u.target
			if prev, exists := targetAlias[u.target]; exists && prev != u.alias {
				return nil, false
			}
			targetAlias[u.target] = u.alias
		}
		merged = append(merged, u)
	}

	// Sort: global usings first, then regular (System* first), then static, then aliases.
	rank := func(u csUsingSpec) int {
		r := 0
		if !u.isGlobal {
			r += 10
		}
		if u.alias != "" {
			r += 3
		} else if u.isStatic {
			r += 2
		} else if u.target == "System" || strings.HasPrefix(u.target, "System.") {
			r += 0
		} else {
			r += 1
		}
		return r
	}
	sort.Slice(merged, func(i, j int) bool {
		ri, rj := rank(merged[i]), rank(merged[j])
		if ri != rj {
			return ri < rj
		}
		if merged[i].alias != merged[j].alias {
			return merged[i].alias < merged[j].alias
		}
		return merged[i].target < merged[j].target
	})

	var buf bytes.Buffer
	for _, u := range merged {
		if u.doc != "" {
			buf.WriteString(u.doc)
			buf.WriteByte('\n')
		}
		if u.isGlobal {
			buf.WriteString("global ")
		}
		buf.WriteString("using ")
		if u.isStatic {
			buf.WriteString("static ")
		}
		if u.alias != "" {
			buf.WriteString(u.alias)
			buf.WriteString(" = ")
		}
		buf.WriteString(u.target)
		buf.WriteByte(';')
		if u.comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(u.comment)
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes(), true
}

func probeCSharpNamespaceHeader(toks []jcToken, nsIdx int) (string, int, bool, bool) {
	n := len(toks)
	j := nsIdx + 1
	var parts []string
	for j < n {
		if toks[j].kind == jcTokComment {
			j++
			continue
		}
		if toks[j].kind == jcTokPunct && toks[j].text == ";" {
			return strings.Join(parts, ""), j, true, len(parts) > 0
		}
		if toks[j].kind == jcTokPunct && toks[j].text == "{" {
			return strings.Join(parts, ""), j, false, len(parts) > 0
		}
		parts = append(parts, toks[j].text)
		j++
	}
	return "", 0, false, false
}

func parseCSharpDecls(src []byte, toks []jcToken, startIdx, baseOffset int, hasFileScopedNS bool) ([]systemsDecl, []byte, bool, bool, bool) {
	n := len(toks)
	idx := startIdx
	var decls []systemsDecl
	seenKeys := map[string]struct{}{}
	hasUnattached := false
	hasDupKeys := false
	firstDeclStart := len(src)

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if len(decls) > 0 && commentStartIdx < idx {
				hasUnattached = true
			}
			break
		}
		if toks[idx].kind == jcTokPreproc {
			if isUnsafeCSharpPreproc(toks[idx].directive) {
				return nil, nil, false, false, false
			}
			idx++
			continue
		}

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
			if len(decls) > 0 && docStartIdx > commentStartIdx {
				hasUnattached = true
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}

		if len(decls) == 0 && itemStart < firstDeclStart {
			firstDeclStart = itemStart
		}

		// Block-scoped namespace.
		if toks[idx].kind == jcTokIdent && toks[idx].text == "namespace" {
			name, braceIdx, isFileScoped, ok := probeCSharpNamespaceHeader(toks, idx)
			if !ok || isFileScoped {
				return nil, nil, false, false, false
			}
			after, ok := jcSkipBalanced(toks, braceIdx)
			if !ok {
				return nil, nil, false, false, false
			}
			closeBraceIdx := after - 1
			itemEnd := jcExtendToLineEnd(src, toks[closeBraceIdx].end)
			nextIdx := closeBraceIdx + 1
			if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
				nextIdx++
			}
			headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
			meta := csContainerMeta{
				isNamespace:      true,
				kind:             "namespace",
				name:             name,
				headerRaw:        headerRaw,
				headerNorm:       normalizeSystemsSrc(headerRaw),
				openBraceOffset:  toks[braceIdx].start,
				closeBraceOffset: toks[closeBraceIdx].start,
				src:              src,
				indent:           jcLineIndent(src, toks[idx].start),
			}
			key := "namespace:" + name
			if _, dup := seenKeys[key]; dup {
				hasDupKeys = true
			}
			seenKeys[key] = struct{}{}
			raw := strings.TrimSpace(string(src[itemStart:itemEnd]))
			decls = append(decls, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   itemStart,
				end:     itemEnd,
				meta:    meta,
			})
			idx = nextIdx
			continue
		}

		decl, endTokIdx, ok := parseCSharpTypeDecl(src, toks, idx, itemStart)
		if !ok {
			return nil, nil, false, false, false
		}
		itemEnd := jcExtendToLineEnd(src, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[decl.key]; dup {
			hasDupKeys = true
		}
		seenKeys[decl.key] = struct{}{}
		decl.end = itemEnd
		decl.src = strings.TrimSpace(string(src[itemStart:itemEnd]))
		decl.normSrc = normalizeSystemsSrc(decl.src)
		decls = append(decls, decl)
		idx = nextIdx
	}

	var postUsing []byte
	if !hasFileScopedNS {
		if len(decls) > 0 && firstDeclStart > baseOffset {
			postUsing = src[baseOffset:firstDeclStart]
		} else if len(decls) == 0 && len(src) > baseOffset {
			postUsing = src[baseOffset:]
		}
	}
	return decls, postUsing, hasUnattached, hasDupKeys, true
}

func skipCSharpAttributesAndModifiers(toks []jcToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == jcTokComment {
			i++
			continue
		}
		// Attribute: [...]
		if toks[i].kind == jcTokPunct && toks[i].text == "[" {
			after, ok := jcSkipBalanced(toks, i)
			if !ok {
				return 0, false
			}
			i = after
			continue
		}
		if toks[i].kind == jcTokIdent {
			switch toks[i].text {
			case "public", "private", "protected", "internal", "static", "abstract",
				"sealed", "partial", "readonly", "ref", "file", "new", "unsafe",
				"virtual", "override", "extern", "volatile", "async", "const", "required":
				i++
				continue
			}
		}
		break
	}
	return i, true
}

func csharpGenericArity(toks []jcToken, angleIdx int) (string, int) {
	if angleIdx >= len(toks) || toks[angleIdx].kind != jcTokPunct || toks[angleIdx].text != "<" {
		return "", angleIdx
	}
	after, ok := jcSkipAngleBrackets(toks, angleIdx)
	if !ok {
		return "", angleIdx
	}
	parts := splitTopLevelComma(toks[angleIdx+1 : after-1])
	return "<" + strconv.Itoa(len(parts)) + ">", after
}

func parseCSharpTypeDecl(src []byte, toks []jcToken, startTokIdx, itemStart int) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipCSharpAttributesAndModifiers(toks, startTokIdx)
	if !ok || cur >= n || toks[cur].kind != jcTokIdent {
		return systemsDecl{}, 0, false
	}

	kind := toks[cur].text
	switch kind {
	case "class", "struct", "interface", "enum":
		cur++
	case "record":
		cur++
		for cur < n && toks[cur].kind == jcTokComment {
			cur++
		}
		if cur < n && toks[cur].kind == jcTokIdent && (toks[cur].text == "class" || toks[cur].text == "struct") {
			kind = "record " + toks[cur].text
			cur++
		}
	case "delegate":
		// delegate ReturnType Name[<T>](params);
		endSemi := -1
		depth := 0
		for j := cur + 1; j < n; j++ {
			if toks[j].kind == jcTokPunct {
				switch toks[j].text {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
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
		// Find '(' at depth 0 to get delegate name.
		parenIdx := -1
		for j := cur + 1; j < endSemi; j++ {
			if toks[j].kind == jcTokPunct && toks[j].text == "(" {
				parenIdx = j
				break
			}
		}
		if parenIdx <= cur+1 {
			return systemsDecl{}, 0, false
		}
		nameIdx := parenIdx - 1
		arity := ""
		if toks[nameIdx].kind == jcTokPunct && toks[nameIdx].text == ">" {
			// Walk back to matching '<'.
			d := 0
			for nameIdx > cur {
				if toks[nameIdx].kind == jcTokPunct {
					if toks[nameIdx].text == ">" {
						d++
					} else if toks[nameIdx].text == "<" {
						d--
						if d == 0 {
							arity, _ = csharpGenericArity(toks, nameIdx)
							nameIdx--
							break
						}
					}
				}
				nameIdx--
			}
		}
		if nameIdx <= cur || toks[nameIdx].kind != jcTokIdent {
			return systemsDecl{}, 0, false
		}
		k := "type:" + strings.TrimPrefix(toks[nameIdx].text, "@") + arity
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endSemi, true
	default:
		return systemsDecl{}, 0, false
	}

	for cur < n && toks[cur].kind == jcTokComment {
		cur++
	}
	if cur >= n || toks[cur].kind != jcTokIdent {
		return systemsDecl{}, 0, false
	}
	name := strings.TrimPrefix(toks[cur].text, "@")
	arity, afterName := csharpGenericArity(toks, cur+1)

	// Scan to '{' or ';' (bodyless record like `public record Point(int X, int Y);`).
	depth := 0
	braceIdx := -1
	semiIdx := -1
	for j := afterName; j < n; j++ {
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
					semiIdx = j
				}
			}
		}
		if braceIdx >= 0 || semiIdx >= 0 {
			break
		}
	}

	key := "type:" + name + arity
	if semiIdx >= 0 {
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semiIdx, true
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
	meta := csContainerMeta{
		isNamespace:      false,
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
		key:     key,
		symbols: []string{key},
		start:   itemStart,
		meta:    meta,
	}, closeBraceIdx, true
}

func mergeCSharpContainer(bd, od, td systemsDecl) (systemsDecl, bool) {
	bm, ok1 := bd.meta.(csContainerMeta)
	om, ok2 := od.meta.(csContainerMeta)
	tm, ok3 := td.meta.(csContainerMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	if bm.isNamespace != om.isNamespace || bm.isNamespace != tm.isNamespace {
		return systemsDecl{}, false
	}
	if bm.kind != om.kind || bm.kind != tm.kind {
		return systemsDecl{}, false
	}
	// Do not merge enum bodies (reordering/concurrent appends can change implicit ordinal values).
	if bm.kind == "enum" {
		return systemsDecl{}, false
	}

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

	if bm.isNamespace {
		return mergeCSharpNamespaceBody(bd, bm, om, tm, mergedHeader)
	}
	return mergeCSharpTypeBody(bd, bm, om, tm, mergedHeader)
}

func mergeCSharpNamespaceBody(bd systemsDecl, bm, om, tm csContainerMeta, mergedHeader string) (systemsDecl, bool) {
	parseNS := func(m csContainerMeta) ([]systemsDecl, []byte, string, bool) {
		inner := m.src[m.openBraceOffset+1 : m.closeBraceOffset]
		toks, ok := lexJavaCSharp(inner, true)
		if !ok {
			return nil, nil, "", false
		}
		for _, tok := range toks {
			if tok.kind == jcTokPreproc && isUnsafeCSharpPreproc(tok.directive) {
				return nil, nil, "", false
			}
		}
		// Skip any namespace-internal usings into prologue (fail safe if both sides modify).
		idx := 0
		prologueEnd := 0
		for idx < len(toks) {
			if toks[idx].kind == jcTokComment {
				idx++
				continue
			}
			if isCSharpUsingStart(toks, idx) {
				semi := findCSharpUsingEnd(toks, idx)
				if semi < 0 {
					return nil, nil, "", false
				}
				prologueEnd = jcExtendToLineEnd(inner, toks[semi].end)
				idx = semi + 1
				continue
			}
			break
		}
		decls, _, hasUnattached, hasDupKeys, ok := parseCSharpDecls(inner, toks, idx, prologueEnd, true)
		if !ok || hasUnattached || hasDupKeys {
			return nil, nil, "", false
		}
		indent := ""
		if len(decls) > 0 {
			indent = jcLineIndent(inner, decls[0].start)
		}
		return decls, inner[:prologueEnd], indent, true
	}

	bDecls, bPro, bInd, ok := parseNS(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oDecls, oPro, oInd, ok := parseNS(om)
	if !ok {
		return systemsDecl{}, false
	}
	tDecls, tPro, tInd, ok := parseNS(tm)
	if !ok {
		return systemsDecl{}, false
	}

	mergedPro, proClean := diffutil.Merge3(bPro, oPro, tPro, "ours", "theirs")
	if !proClean {
		return systemsDecl{}, false
	}

	mergedDecls, ok := mergeSystemsDecls(bDecls, oDecls, tDecls, mergeCSharpContainer)
	if !ok {
		return systemsDecl{}, false
	}

	childIndent := bInd
	if childIndent == "" {
		childIndent = oInd
	}
	if childIndent == "" {
		childIndent = tInd
	}
	if childIndent == "" {
		childIndent = bm.indent + "    "
	}

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteString("\n")
	buf.WriteString(bm.indent)
	buf.WriteString("{\n")
	wrote := false
	if len(bytes.TrimSpace(mergedPro)) > 0 {
		buf.WriteString(reindentBlock(string(bytes.TrimSpace(mergedPro)), childIndent))
		buf.WriteByte('\n')
		wrote = true
	}
	for i, d := range mergedDecls {
		if i > 0 || wrote {
			buf.WriteByte('\n')
		}
		buf.WriteString(reindentBlock(d.src, childIndent))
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

func mergeCSharpTypeBody(bd systemsDecl, bm, om, tm csContainerMeta, mergedHeader string) (systemsDecl, bool) {
	bMembers, bInd, ok := parseCSharpTypeMembers(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oMembers, oInd, ok := parseCSharpTypeMembers(om)
	if !ok {
		return systemsDecl{}, false
	}
	tMembers, tInd, ok := parseCSharpTypeMembers(tm)
	if !ok {
		return systemsDecl{}, false
	}

	mergedMembers, ok := mergeSystemsDecls(bMembers, oMembers, tMembers, mergeCSharpContainer)
	if !ok {
		return systemsDecl{}, false
	}

	memberIndent := bInd
	if memberIndent == "" {
		memberIndent = oInd
	}
	if memberIndent == "" {
		memberIndent = tInd
	}
	if memberIndent == "" {
		memberIndent = bm.indent + "    "
	}

	// Preserve Allman vs K&R brace placement from base header.
	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	bracePrefix := " "
	if bm.openBraceOffset > 0 && bytes.Contains(bm.src[max(0, bm.openBraceOffset-8):bm.openBraceOffset], []byte("\n")) {
		bracePrefix = "\n" + bm.indent
	}
	buf.WriteString(bracePrefix)
	buf.WriteString("{\n")
	for i, m := range mergedMembers {
		if i > 0 {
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

func parseCSharpTypeMembers(meta csContainerMeta) ([]systemsDecl, string, bool) {
	return parseCSharpTypeMembersInternal(meta, false)
}

func parseCSharpTypeMembersInternal(meta csContainerMeta, allowDups bool) ([]systemsDecl, string, bool) {
	inner := meta.src[meta.openBraceOffset+1 : meta.closeBraceOffset]
	toks, ok := lexJavaCSharp(inner, true)
	if !ok {
		return nil, "", false
	}
	for _, tok := range toks {
		if tok.kind == jcTokPreproc && isUnsafeCSharpPreproc(tok.directive) {
			return nil, "", false
		}
	}

	n := len(toks)
	idx := 0
	var members []systemsDecl
	seenKeys := map[string]struct{}{}
	memberIndent := ""

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if commentStartIdx < idx && !allowDups {
				return nil, "", false // trailing unattached comment
			}
			break
		}
		if toks[idx].kind == jcTokPreproc {
			idx++
			continue
		}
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
			if docStartIdx > commentStartIdx && !allowDups {
				return nil, "", false // floating comment between members
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}
		if memberIndent == "" {
			memberIndent = jcLineIndent(inner, itemStart)
		}

		member, endTokIdx, ok := parseCSharpMember(inner, toks, idx, itemStart, meta.name)
		if !ok {
			return nil, "", false
		}
		itemEnd := jcExtendToLineEnd(inner, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if !allowDups {
			if _, dup := seenKeys[member.key]; dup {
				return nil, "", false
			}
		}
		seenKeys[member.key] = struct{}{}
		member.end = itemEnd
		member.src = strings.TrimSpace(string(inner[itemStart:itemEnd]))
		member.normSrc = normalizeSystemsSrc(member.src)
		members = append(members, member)
		idx = nextIdx
	}

	return members, memberIndent, true
}

func parseCSharpMember(src []byte, toks []jcToken, startTokIdx, itemStart int, enclosingName string) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipCSharpAttributesAndModifiers(toks, startTokIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}

	// Nested type declaration.
	if toks[cur].kind == jcTokIdent {
		switch toks[cur].text {
		case "class", "struct", "interface", "enum", "record", "delegate":
			return parseCSharpTypeDecl(src, toks, startTokIdx, itemStart)
		}
	}

	// Finalizer: `~ClassName() { ... }` or `~ClassName() => ...;`
	if toks[cur].kind == jcTokPunct && toks[cur].text == "~" && cur+2 < n && toks[cur+1].kind == jcTokIdent && toks[cur+2].kind == jcTokPunct && toks[cur+2].text == "(" {
		afterParen, ok := jcSkipBalanced(toks, cur+2)
		if !ok {
			return systemsDecl{}, 0, false
		}
		endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
		if !ok {
			return systemsDecl{}, 0, false
		}
		k := "dtor:" + strings.TrimPrefix(toks[cur+1].text, "@")
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Event: `event Type Name;` or `event Type Name { add ... remove ... }`
	if toks[cur].kind == jcTokIdent && toks[cur].text == "event" {
		endIdx, braceOrSemi, ok := scanCSharpMemberHeaderStop(toks, cur+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		var bodyEnd int
		if toks[braceOrSemi].text == "{" {
			after, ok := jcSkipBalanced(toks, braceOrSemi)
			if !ok {
				return systemsDecl{}, 0, false
			}
			bodyEnd = after - 1
		} else {
			bodyEnd = endIdx
		}
		name := lastCSharpMemberName(toks[cur+1 : braceOrSemi])
		if name == "" {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: "event:" + name, symbols: []string{"member:" + name}, start: itemStart}, bodyEnd, true
	}

	// Conversion operator: `implicit operator T(params)` / `explicit operator T(params)`
	if toks[cur].kind == jcTokIdent && (toks[cur].text == "implicit" || toks[cur].text == "explicit") &&
		cur+1 < n && toks[cur+1].kind == jcTokIdent && toks[cur+1].text == "operator" {
		parenIdx := -1
		for j := cur + 2; j < n; j++ {
			if toks[j].kind == jcTokPunct && toks[j].text == "(" {
				parenIdx = j
				break
			}
		}
		if parenIdx < 0 {
			return systemsDecl{}, 0, false
		}
		afterParen, ok := jcSkipBalanced(toks, parenIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
		if !ok {
			return systemsDecl{}, 0, false
		}
		convType := jcNormalizeTokens(toks[cur+2 : parenIdx])
		params := canonicalCSharpParamTypes(toks[parenIdx+1 : afterParen-1])
		k := "op:" + toks[cur].text + ":" + convType + "(" + params + ")"
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Constructor: `ClassName(params) [: base(...)|this(...)] ({ ... } | => ... ;)`
	if toks[cur].kind == jcTokIdent && strings.TrimPrefix(toks[cur].text, "@") == enclosingName &&
		cur+1 < n && toks[cur+1].kind == jcTokPunct && toks[cur+1].text == "(" {
		afterParen, ok := jcSkipBalanced(toks, cur+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
		if !ok {
			return systemsDecl{}, 0, false
		}
		isStatic := false
		for j := startTokIdx; j < cur; j++ {
			if toks[j].kind == jcTokIdent && toks[j].text == "static" {
				isStatic = true
			}
		}
		if isStatic {
			k := "cctor:" + enclosingName
			return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
		}
		paramSig := canonicalCSharpParamTypes(toks[cur+2 : afterParen-1])
		k := "ctor:" + paramSig
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Scan forward at depth 0 to classify operator, indexer, method, property, or field.
	angleDepth := 0
	for j := cur; j < n; j++ {
		if toks[j].kind == jcTokComment {
			continue
		}
		// Operator overload: `ReturnType operator +(params)`
		if angleDepth == 0 && toks[j].kind == jcTokIdent && toks[j].text == "operator" {
			parenIdx := -1
			for k := j + 1; k < n; k++ {
				if toks[k].kind == jcTokPunct && toks[k].text == "(" {
					parenIdx = k
					break
				}
			}
			if parenIdx < 0 {
				return systemsDecl{}, 0, false
			}
			afterParen, ok := jcSkipBalanced(toks, parenIdx)
			if !ok {
				return systemsDecl{}, 0, false
			}
			endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
			if !ok {
				return systemsDecl{}, 0, false
			}
			opSym := jcNormalizeTokens(toks[j+1 : parenIdx])
			params := canonicalCSharpParamTypes(toks[parenIdx+1 : afterParen-1])
			key := "op:" + opSym + "(" + params + ")"
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endIdx, true
		}
		// Indexer: `Type this[params] { ... }` or `=> ...;`
		if angleDepth == 0 && toks[j].kind == jcTokIdent && toks[j].text == "this" &&
			j+1 < n && toks[j+1].kind == jcTokPunct && toks[j+1].text == "[" {
			afterBrack, ok := jcSkipBalanced(toks, j+1)
			if !ok {
				return systemsDecl{}, 0, false
			}
			endIdx, ok := scanCSharpMemberBodyEnd(toks, afterBrack, true)
			if !ok {
				return systemsDecl{}, 0, false
			}
			paramSig := canonicalCSharpParamTypes(toks[j+2 : afterBrack-1])
			key := "indexer:" + paramSig
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endIdx, true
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
			case "[":
				after, ok := jcSkipBalanced(toks, j)
				if !ok {
					return systemsDecl{}, 0, false
				}
				j = after - 1
			case "(":
				if angleDepth == 0 {
					// Tuple return type like `(int a, int b) Foo()` has `(` right at `cur`!
					if j == cur {
						afterTuple, ok := jcSkipBalanced(toks, j)
						if !ok {
							return systemsDecl{}, 0, false
						}
						j = afterTuple - 1
						continue
					}
					// Method!
					afterParen, ok := jcSkipBalanced(toks, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					name, arity, ok := extractCSharpMethodName(toks, cur, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
					if !ok {
						return systemsDecl{}, 0, false
					}
					paramSig := canonicalCSharpParamTypes(toks[j+1 : afterParen-1])
					key := "method:" + name + arity + "(" + paramSig + ")"
					return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endIdx, true
				}
			case "{":
				if angleDepth == 0 {
					// Property with `{ get; set; }` (plus optional `= init;`).
					name := lastCSharpMemberName(toks[cur:j])
					if name == "" {
						return systemsDecl{}, 0, false
					}
					after, ok := jcSkipBalanced(toks, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					endIdx := after - 1
					nxt := after
					for nxt < n && toks[nxt].kind == jcTokComment {
						nxt++
					}
					if nxt < n && toks[nxt].kind == jcTokPunct && toks[nxt].text == "=" {
						semi := findCSharpUsingEnd(toks, nxt)
						if semi < 0 {
							return systemsDecl{}, 0, false
						}
						endIdx = semi
					}
					return systemsDecl{key: "prop:" + name, symbols: []string{"member:" + name}, start: itemStart}, endIdx, true
				}
			case "=>":
				if angleDepth == 0 {
					// Expression-bodied property: `public int Count => _items.Count;`
					name := lastCSharpMemberName(toks[cur:j])
					if name == "" {
						return systemsDecl{}, 0, false
					}
					semi := findCSharpUsingEnd(toks, j+1)
					if semi < 0 {
						return systemsDecl{}, 0, false
					}
					return systemsDecl{key: "prop:" + name, symbols: []string{"member:" + name}, start: itemStart}, semi, true
				}
			case "=", ";":
				if angleDepth == 0 {
					// Field / constant declaration ending at ';'.
					semi := j
					if toks[j].text == "=" {
						semi = findCSharpUsingEnd(toks, j+1)
						if semi < 0 {
							return systemsDecl{}, 0, false
						}
					}
					fieldNames := extractFieldNames(toks[cur:semi], true)
					if len(fieldNames) == 0 {
						return systemsDecl{}, 0, false
					}
					syms := make([]string, 0, len(fieldNames))
					for _, fn := range fieldNames {
						syms = append(syms, "member:"+fn)
					}
					if len(fieldNames) == 1 {
						return systemsDecl{key: "field:" + fieldNames[0], symbols: syms, start: itemStart}, semi, true
					}
					sorted := append([]string(nil), fieldNames...)
					sort.Strings(sorted)
					return systemsDecl{key: "fields:" + strings.Join(sorted, ","), symbols: syms, start: itemStart}, semi, true
				}
			}
		}
	}
	return systemsDecl{}, 0, false
}

func scanCSharpMemberHeaderStop(toks []jcToken, start int) (int, int, bool) {
	depth := 0
	for j := start; j < len(toks); j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "{", ";":
				if depth == 0 {
					return j, j, true
				}
			}
		}
	}
	return 0, 0, false
}

func scanCSharpMemberBodyEnd(toks []jcToken, afterSig int, isPropertyOrIndexer bool) (int, bool) {
	n := len(toks)
	depth := 0
	for j := afterSig; j < n; j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "=>":
				if depth == 0 {
					semi := findCSharpUsingEnd(toks, j+1)
					if semi < 0 {
						return 0, false
					}
					return semi, true
				}
			case "{":
				if depth == 0 {
					after, ok := jcSkipBalanced(toks, j)
					if !ok {
						return 0, false
					}
					if isPropertyOrIndexer {
						nxt := after
						for nxt < n && toks[nxt].kind == jcTokComment {
							nxt++
						}
						if nxt < n && toks[nxt].kind == jcTokPunct && toks[nxt].text == "=" {
							semi := findCSharpUsingEnd(toks, nxt)
							if semi < 0 {
								return 0, false
							}
							return semi, true
						}
					}
					return after - 1, true
				}
			case ";":
				if depth == 0 {
					return j, true
				}
			}
		}
	}
	return 0, false
}

func extractCSharpMethodName(toks []jcToken, start, parenIdx int) (string, string, bool) {
	j := parenIdx - 1
	for j >= start && toks[j].kind == jcTokComment {
		j--
	}
	if j < start {
		return "", "", false
	}
	arity := ""
	if toks[j].kind == jcTokPunct && toks[j].text == ">" {
		d := 0
		for j >= start {
			if toks[j].kind == jcTokPunct {
				if toks[j].text == ">" {
					d++
				} else if toks[j].text == "<" {
					d--
					if d == 0 {
						arity, _ = csharpGenericArity(toks, j)
						j--
						break
					}
				}
			}
			j--
		}
	}
	for j >= start && toks[j].kind == jcTokComment {
		j--
	}
	if j < start || toks[j].kind != jcTokIdent {
		return "", "", false
	}
	// Support explicit interface implementation like `IDisposable.Dispose`.
	parts := []string{strings.TrimPrefix(toks[j].text, "@")}
	j--
	for j >= start+1 && toks[j].kind == jcTokPunct && toks[j].text == "." && toks[j-1].kind == jcTokIdent {
		parts = append([]string{strings.TrimPrefix(toks[j-1].text, "@")}, parts...)
		j -= 2
	}
	return strings.Join(parts, "."), arity, true
}

func lastCSharpMemberName(toks []jcToken) string {
	j := len(toks) - 1
	for j >= 0 && toks[j].kind == jcTokComment {
		j--
	}
	if j < 0 || toks[j].kind != jcTokIdent {
		return ""
	}
	parts := []string{strings.TrimPrefix(toks[j].text, "@")}
	j--
	for j >= 1 && toks[j].kind == jcTokPunct && toks[j].text == "." && toks[j-1].kind == jcTokIdent {
		parts = append([]string{strings.TrimPrefix(toks[j-1].text, "@")}, parts...)
		j -= 2
	}
	return strings.Join(parts, ".")
}

func canonicalCSharpParamTypes(toks []jcToken) string {
	parts := splitTopLevelComma(toks)
	var out []string
	for _, p := range parts {
		// Strip leading attributes `[...]` and `this`/`params`/`scoped`.
		i := 0
		var refMod string
		for i < len(p) {
			if p[i].kind == jcTokComment {
				i++
				continue
			}
			if p[i].kind == jcTokPunct && p[i].text == "[" {
				if after, ok := jcSkipBalanced(p, i); ok {
					i = after
					continue
				}
			}
			if p[i].kind == jcTokIdent {
				switch p[i].text {
				case "this", "params", "scoped":
					i++
					continue
				case "ref", "out", "in":
					// In C#, ref/out/in cannot overload one another (CS0663),
					// while value vs ref/out/in is a valid overload.
					refMod = "ref "
					i++
					continue
				}
			}
			break
		}
		// Strip default value `= ...` at depth 0.
		limit := len(p)
		depth := 0
		for j := i; j < len(p); j++ {
			if p[j].kind == jcTokPunct {
				switch p[j].text {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
				case "=":
					if depth == 0 {
						limit = j
					}
				}
			}
			if limit < len(p) {
				break
			}
		}
		var cleaned []jcToken
		for j := i; j < limit; j++ {
			if p[j].kind != jcTokComment {
				cleaned = append(cleaned, p[j])
			}
		}
		if len(cleaned) == 0 {
			continue
		}
		// Strip trailing parameter name identifier (unless sole token).
		end := len(cleaned)
		if end > 1 && cleaned[end-1].kind == jcTokIdent {
			end--
		}
		out = append(out, refMod+jcNormalizeTokens(cleaned[:end]))
	}
	return strings.Join(out, ",")
}

func assembleAndVerifyCSharp(header, usings, fileScopedNS, postUsing, body []byte) ([]byte, bool) {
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
	writePart(usings)
	writePart(fileScopedNS)
	writePart(postUsing)
	writePart(body)

	out := buf.Bytes()
	if len(out) == 0 {
		return out, true
	}
	parsed, ok := parseCSharpFileForMerge(out)
	if !ok || parsed.hasDupKeys {
		return nil, false
	}
	return out, true
}

package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 4. Scheme (.scm)
// ===========================================================================

type schemeNodeKind int

const (
	schemeNodeAtom schemeNodeKind = iota
	schemeNodeList
)

type schemeNode struct {
	kind      schemeNodeKind
	val       string       // for atom
	children  []schemeNode // for list
	start     int
	end       int
	startLine int
	endLine   int
}

func schemeParseAll(src string) ([]schemeNode, bool) {
	pos := 0
	line := 0

	skipWSAndComments := func() bool {
		for pos < len(src) {
			ch := src[pos]
			if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
				pos++
				continue
			}
			if ch == '\n' {
				pos++
				line++
				continue
			}
			if ch == ';' {
				for pos < len(src) && src[pos] != '\n' {
					pos++
				}
				continue
			}
			if ch == '#' && pos+1 < len(src) && src[pos+1] == '|' {
				pos += 2
				depth := 1
				for pos < len(src) && depth > 0 {
					if src[pos] == '\n' {
						pos++
						line++
						continue
					}
					if src[pos] == '#' && pos+1 < len(src) && src[pos+1] == '|' {
						depth++
						pos += 2
						continue
					}
					if src[pos] == '|' && pos+1 < len(src) && src[pos+1] == '#' {
						depth--
						pos += 2
						continue
					}
					pos++
				}
				if depth != 0 {
					return false
				}
				continue
			}
			break
		}
		return true
	}

	var parseExpr func() (schemeNode, bool)
	parseExpr = func() (schemeNode, bool) {
		if !skipWSAndComments() {
			return schemeNode{}, false
		}
		if pos >= len(src) {
			return schemeNode{}, false
		}
		start := pos
		startLine := line
		ch := src[pos]

		// Datum comment `#;` -> fail safe (ambiguous attached datum)
		if ch == '#' && pos+1 < len(src) && src[pos+1] == ';' {
			return schemeNode{}, false
		}

		// Character literal `#\...`
		if ch == '#' && pos+1 < len(src) && src[pos+1] == '\\' {
			pos += 2
			if pos >= len(src) {
				return schemeNode{}, false
			}
			if scriptIsIdentStart(src[pos]) {
				for pos < len(src) && scriptIsIdentPart(src[pos]) {
					pos++
				}
			} else {
				if src[pos] == '\n' {
					line++
				}
				pos++
			}
			return schemeNode{kind: schemeNodeAtom, val: src[start:pos], start: start, end: pos, startLine: startLine, endLine: line}, true
		}

		// Quote / quasiquote / unquote / syntax prefixes
		if ch == '\'' || ch == '`' || ch == ',' {
			pos++
			if ch == ',' && pos < len(src) && src[pos] == '@' {
				pos++
			}
			inner, ok := parseExpr()
			if !ok {
				return schemeNode{}, false
			}
			return schemeNode{kind: schemeNodeAtom, val: src[start:inner.end], start: start, end: inner.end, startLine: startLine, endLine: inner.endLine}, true
		}
		if ch == '#' && pos+1 < len(src) && (src[pos+1] == '\'' || src[pos+1] == '`' || src[pos+1] == ',') {
			pos += 2
			if src[pos-1] == ',' && pos < len(src) && src[pos] == '@' {
				pos++
			}
			inner, ok := parseExpr()
			if !ok {
				return schemeNode{}, false
			}
			return schemeNode{kind: schemeNodeAtom, val: src[start:inner.end], start: start, end: inner.end, startLine: startLine, endLine: inner.endLine}, true
		}

		// Vector `#(...)` or bytevector `#u8(...)`
		if ch == '#' && pos+1 < len(src) && src[pos+1] == '(' {
			pos++
			inner, ok := parseExpr()
			if !ok {
				return schemeNode{}, false
			}
			inner.start = start
			inner.startLine = startLine
			inner.kind = schemeNodeAtom
			inner.val = src[start:inner.end]
			return inner, true
		}

		// List `(...)` or `[...]`
		if ch == '(' || ch == '[' {
			closeCh := scriptMatchingCloseDelim(ch)
			pos++
			var children []schemeNode
			for {
				if !skipWSAndComments() {
					return schemeNode{}, false
				}
				if pos >= len(src) {
					return schemeNode{}, false
				}
				if src[pos] == closeCh {
					pos++
					return schemeNode{
						kind:      schemeNodeList,
						children:  children,
						start:     start,
						end:       pos,
						startLine: startLine,
						endLine:   line,
					}, true
				}
				if src[pos] == ')' || src[pos] == ']' {
					// Mismatched closer!
					return schemeNode{}, false
				}
				child, ok := parseExpr()
				if !ok {
					return schemeNode{}, false
				}
				children = append(children, child)
			}
		}

		if ch == ')' || ch == ']' {
			return schemeNode{}, false
		}

		// Double-quoted string
		if ch == '"' {
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\\' {
					pos++
					if pos >= len(src) {
						return schemeNode{}, false
					}
					if src[pos] == '\n' {
						line++
					}
					pos++
					continue
				}
				if src[pos] == '\n' {
					line++
				}
				if src[pos] == '"' {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return schemeNode{}, false
			}
			return schemeNode{kind: schemeNodeAtom, val: src[start:pos], start: start, end: pos, startLine: startLine, endLine: line}, true
		}

		// Vertical-bar escaped symbol `|...|`
		if ch == '|' {
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\\' && pos+1 < len(src) {
					pos += 2
					continue
				}
				if src[pos] == '\n' {
					line++
				}
				if src[pos] == '|' {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return schemeNode{}, false
			}
			return schemeNode{kind: schemeNodeAtom, val: src[start:pos], start: start, end: pos, startLine: startLine, endLine: line}, true
		}

		// Regular atom (symbol, number, boolean, etc.)
		for pos < len(src) {
			c := src[pos]
			if c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\v' ||
				c == '(' || c == ')' || c == '[' || c == ']' || c == '"' || c == ';' {
				break
			}
			pos++
		}
		if pos == start {
			return schemeNode{}, false
		}
		// Handle bytevector prefix `#u8(...)`
		if src[start:pos] == "#u8" && pos < len(src) && src[pos] == '(' {
			inner, ok := parseExpr()
			if !ok {
				return schemeNode{}, false
			}
			return schemeNode{kind: schemeNodeAtom, val: src[start:inner.end], start: start, end: inner.end, startLine: startLine, endLine: inner.endLine}, true
		}
		return schemeNode{kind: schemeNodeAtom, val: src[start:pos], start: start, end: pos, startLine: startLine, endLine: line}, true
	}

	var forms []schemeNode
	for {
		if !skipWSAndComments() {
			return nil, false
		}
		if pos >= len(src) {
			break
		}
		node, ok := parseExpr()
		if !ok {
			return nil, false
		}
		forms = append(forms, node)
	}
	return forms, true
}

type schemeImportMeta struct {
	leadCmt   string
	specs     []systemsDecl
	multiline bool
	indent    string
}

type schemeParsedFile struct {
	src        string
	header     string
	impRaw     string
	imports    []systemsDecl
	bodyOffset int
	decls      []systemsDecl
	imperative []string
	footer     string
	hasFloat   bool
	hasDupImp  bool
	hasDupDecl bool
}

func schemeIsCommentLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, ";") || strings.HasPrefix(tr, "#|")
}

func parseSchemeFile(src string) (*schemeParsedFile, bool) {
	// Skip optional shebang on line 1 for parsing, keep in header.
	parseSrc := src
	header := ""
	headerEndLine := 0
	lines := scriptSplitLines(src)
	if len(lines) > 0 && strings.HasPrefix(lines[0].text, "#!") {
		header = src[:lines[0].end]
		parseSrc = strings.Repeat(" ", len(lines[0].text)) + "\n" + src[lines[0].end:]
		headerEndLine = 1
	}

	forms, ok := schemeParseAll(parseSrc)
	if !ok {
		return nil, false
	}
	res := &schemeParsedFile{src: src, header: header}
	if len(forms) == 0 {
		return res, true
	}

	// Leading contiguous `(import ...)` forms.
	idx := 0
	impStartLine := -1
	impEndLine := headerEndLine
	seenImps := map[string]struct{}{}
	impCount := 0
	for idx < len(forms) {
		f := forms[idx]
		if f.kind == schemeNodeList && len(f.children) >= 2 && f.children[0].kind == schemeNodeAtom && f.children[0].val == "import" {
			minLine := headerEndLine
			if impStartLine >= 0 {
				minLine = impEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, f.startLine, minLine, schemeIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if impStartLine < 0 {
				impStartLine = attachStart
			}
			impCount++
			// If single multi-spec `(import (a) (b))`, key by `import#1` so concurrent additions to the same import form merge!
			// If separate single-spec `(import (a))`, key by spec!
			var key string
			var meta any
			if len(f.children) == 2 {
				specNorm := scriptNormSpaces(src[f.children[1].start:f.children[1].end])
				key = "import:" + specNorm
			} else {
				key = fmt.Sprintf("import_group#%d", impCount)
				var specs []systemsDecl
				seenSpec := map[string]struct{}{}
				for _, ch := range f.children[1:] {
					sRaw := src[ch.start:ch.end]
					sKey := scriptNormSpaces(sRaw)
					if _, dup := seenSpec[sKey]; dup {
						res.hasDupImp = true
					}
					seenSpec[sKey] = struct{}{}
					specs = append(specs, systemsDecl{key: sKey, src: sRaw, normSrc: sKey})
				}
				indent := "  "
				if f.endLine > f.startLine && f.startLine+1 <= f.endLine {
					lt := lines[f.startLine+1].text
					ws := len(lt) - len(strings.TrimLeft(lt, " \t"))
					if ws > 0 {
						indent = lt[:ws]
					}
				}
				meta = schemeImportMeta{
					leadCmt:   src[lines[attachStart].start:lines[f.startLine].start],
					specs:     specs,
					multiline: f.endLine > f.startLine,
					indent:    indent,
				}
			}
			if _, dup := seenImps[key]; dup {
				res.hasDupImp = true
			}
			seenImps[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[f.endLine].end]
			res.imports = append(res.imports, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[f.endLine].end,
				meta:    meta,
			})
			impEndLine = f.endLine + 1
			idx++
			continue
		}
		break
	}
	if impStartLine >= 0 {
		res.impRaw = src[lines[impStartLine].start:lines[impEndLine-1].end]
		if impStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[impStartLine].start]) != "" {
			res.header = src[:lines[impStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[impEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Top-level definitions: `(define ...)`, `(define-syntax ...)`, `(define-record-type ...)`, `(define-values ...)`.
	seenKeys := map[string]struct{}{}
	seenSyms := map[string]struct{}{}
	minLine := impEndLine
	impStmtIdx := 0

	for k := idx; k < len(forms); k++ {
		f := forms[k]
		attachStart, floating := scriptAttachLeadingComments(lines, f.startLine, minLine, schemeIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		declStart := lines[attachStart].start
		declEnd := lines[f.endLine].end
		declSrc := src[declStart:declEnd]

		key, syms, isDef := schemeClassifyForm(f)
		if isDef {
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			for _, s := range syms {
				if _, dup := seenSyms[s]; dup {
					res.hasDupDecl = true
				}
				seenSyms[s] = struct{}{}
			}
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				symbols: syms,
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
		} else {
			res.imperative = append(res.imperative, normalizeSystemsSrc(src[f.start:f.end]))
			impStmtIdx++
			res.decls = append(res.decls, systemsDecl{
				key:     fmt.Sprintf("imp:%d", impStmtIdx),
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
		}
		minLine = f.endLine + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func schemeClassifyForm(f schemeNode) (key string, syms []string, ok bool) {
	if f.kind != schemeNodeList || len(f.children) < 3 || f.children[0].kind != schemeNodeAtom {
		return "", nil, false
	}
	head := f.children[0].val
	switch head {
	case "define":
		target := f.children[1]
		if target.kind == schemeNodeAtom {
			return "define:" + target.val, []string{"sym:" + target.val}, true
		}
		// `(define (name args...) ...)` or curried `(define ((name a) b) ...)`
		for target.kind == schemeNodeList && len(target.children) > 0 {
			target = target.children[0]
		}
		if target.kind == schemeNodeAtom {
			return "define:" + target.val, []string{"sym:" + target.val}, true
		}
	case "define-syntax":
		if f.children[1].kind == schemeNodeAtom {
			n := f.children[1].val
			return "define-syntax:" + n, []string{"sym:" + n}, true
		}
		if f.children[1].kind == schemeNodeList && len(f.children[1].children) > 0 && f.children[1].children[0].kind == schemeNodeAtom {
			n := f.children[1].children[0].val
			return "define-syntax:" + n, []string{"sym:" + n}, true
		}
	case "define-record-type":
		if f.children[1].kind == schemeNodeAtom {
			n := f.children[1].val
			return "define-record:" + n, []string{"sym:" + n}, true
		}
	case "define-values":
		if f.children[1].kind == schemeNodeList && len(f.children[1].children) > 0 {
			var names []string
			for _, ch := range f.children[1].children {
				if ch.kind != schemeNodeAtom {
					return "", nil, false
				}
				names = append(names, ch.val)
				syms = append(syms, "sym:"+ch.val)
			}
			return "define-values:" + strings.Join(names, ","), syms, true
		}
	}
	return "", nil, false
}

func schemeMergeImportGroup(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(schemeImportMeta)
	om, ok2 := o.meta.(schemeImportMeta)
	tm, ok3 := t.meta.(schemeImportMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	mergedLead, leadClean := diffutil.Merge3([]byte(bm.leadCmt), []byte(om.leadCmt), []byte(tm.leadCmt), "ours", "theirs")
	if !leadClean {
		return systemsDecl{}, false
	}
	mergedSpecs, ok := mergeSystemsDecls(bm.specs, om.specs, tm.specs, nil)
	if !ok {
		return systemsDecl{}, false
	}
	var buf strings.Builder
	buf.Write(mergedLead)
	if bm.multiline || om.multiline || tm.multiline {
		buf.WriteString("(import\n")
		for _, s := range mergedSpecs {
			buf.WriteString(bm.indent)
			buf.WriteString(s.src)
			buf.WriteByte('\n')
		}
		buf.WriteString(")\n")
	} else {
		buf.WriteString("(import")
		for _, s := range mergedSpecs {
			buf.WriteByte(' ')
			buf.WriteString(s.src)
		}
		buf.WriteString(")\n")
	}
	outSrc := buf.String()
	return systemsDecl{key: b.key, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeSchemeAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseSchemeFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseSchemeFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseSchemeFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasDupImp || o.hasDupImp || t.hasDupImp {
		return nil, false
	}
	mergedHdr, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}

	// Merge imports (supporting both multiple `(import ...)` forms and a multi-spec `(import ...)` form).
	var mergedImps string
	switch {
	case o.impRaw == b.impRaw:
		mergedImps = t.impRaw
	case t.impRaw == b.impRaw:
		mergedImps = o.impRaw
	case o.impRaw == t.impRaw:
		mergedImps = o.impRaw
	default:
		mergedImpDecls, ok := mergeSystemsDecls(b.imports, o.imports, t.imports, schemeMergeImportGroup)
		if !ok {
			return nil, false
		}
		mergedImps = scriptJoinDecls(mergedImpDecls, "\n")
	}

	if stringSlicesEqual(b.imperative, o.imperative) && stringSlicesEqual(b.imperative, t.imperative) {
		if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
			assembled := scriptAssembleSections(string(mergedHdr), mergedImps, string(mergedBody))
			if _, ok := parseSchemeFile(string(assembled)); ok {
				if _, valid := validateSchemeMerged(base, ours, theirs, assembled); valid {
					return tsPyRestoreLineEndings(assembled, useCRLF), true
				}
			}
		}
	} else {
		return nil, false
	}

	if b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, nil)
	if !ok {
		return nil, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHdr), mergedImps, scriptJoinDecls(mergedDecls, sep), string(mergedFoot))
	reParsed, ok := parseSchemeFile(string(assembled))
	if !ok || reParsed.hasDupDecl {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateSchemeMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "scheme: merged output is not valid UTF-8 text", false
	}
	bParsed, bOK := parseSchemeFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseSchemeFile(mStr)
	if !mOK {
		return "scheme: merged output has syntax or unbalanced parenthesis error", false
	}
	countScm := func(f *schemeParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			for _, sym := range d.symbols {
				c[sym]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countScm(bParsed), countScm(mParsed)); found {
		return fmt.Sprintf("scheme: duplicate definition %q", dup), false
	}
	return "", true
}

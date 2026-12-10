package merge

import (
	"fmt"
	"path"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 7. Fortran (.f, .for, .f90)
// ===========================================================================

type fortranTokKind int

const (
	fortranTokIdent fortranTokKind = iota
	fortranTokNumber
	fortranTokString
	fortranTokPunct
	fortranTokNewline
)

type fortranToken struct {
	kind  fortranTokKind
	val   string // original case
	lower string // lowercase
	start int
	end   int
	line  int
	depth int
}

type fortranLogicalLine struct {
	startLine int
	endLine   int
	tokens    []fortranToken
}

func isFortranFixedForm(filePath string) bool {
	ext := strings.ToLower(path.Ext(filePath))
	return ext == ".f" || ext == ".for"
}

func fortranLexLines(src string, fixedForm bool) ([]fortranLogicalLine, int, bool) {
	lines := scriptSplitLines(src)
	var logical []fortranLogicalLine
	var delimStack []byte

	i := 0
	for i < len(lines) {
		startLine := i
		var toks []fortranToken
		continued := false

		for i < len(lines) {
			txt := lines[i].text
			// Fixed-form comment line: C, c, *, D, d in column 0.
			if fixedForm && len(txt) > 0 && (txt[0] == 'c' || txt[0] == 'C' || txt[0] == '*' || txt[0] == 'd' || txt[0] == 'D') {
				if !continued {
					break
				}
				i++
				continue
			}

			pos := 0
			lineContinued := false
			// Skip leading '&' on free-form continuation line.
			if continued && !fixedForm {
				for pos < len(txt) && (txt[pos] == ' ' || txt[pos] == '\t') {
					pos++
				}
				if pos < len(txt) && txt[pos] == '&' {
					pos++
				}
			}

			for pos < len(txt) {
				ch := txt[pos]
				if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
					pos++
					continue
				}
				if ch == '!' {
					break
				}
				if ch == '&' && !fixedForm {
					// Check only whitespace/comment follows '&'.
					rest := strings.TrimSpace(txt[pos+1:])
					if rest == "" || strings.HasPrefix(rest, "!") {
						lineContinued = true
						break
					}
				}
				if ch == '\'' || ch == '"' {
					start := pos
					pos++
					closed := false
					for pos < len(txt) {
						if txt[pos] == ch {
							if pos+1 < len(txt) && txt[pos+1] == ch {
								pos += 2
								continue
							}
							pos++
							closed = true
							break
						}
						pos++
					}
					if !closed {
						return nil, 0, false
					}
					v := txt[start:pos]
					toks = append(toks, fortranToken{kind: fortranTokString, val: v, lower: strings.ToLower(v), start: lines[i].start + start, end: lines[i].start + pos, line: i, depth: len(delimStack)})
					continue
				}
				if ch == '(' || ch == '[' {
					toks = append(toks, fortranToken{kind: fortranTokPunct, val: txt[pos : pos+1], lower: txt[pos : pos+1], start: lines[i].start + pos, end: lines[i].start + pos + 1, line: i, depth: len(delimStack)})
					delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
					pos++
					continue
				}
				if ch == ')' || ch == ']' {
					if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
						return nil, 0, false
					}
					delimStack = delimStack[:len(delimStack)-1]
					toks = append(toks, fortranToken{kind: fortranTokPunct, val: txt[pos : pos+1], lower: txt[pos : pos+1], start: lines[i].start + pos, end: lines[i].start + pos + 1, line: i, depth: len(delimStack)})
					pos++
					continue
				}
				if ch >= '0' && ch <= '9' {
					start := pos
					for pos < len(txt) && ((txt[pos] >= '0' && txt[pos] <= '9') || txt[pos] == '.' || txt[pos] == 'e' || txt[pos] == 'E' || txt[pos] == 'd' || txt[pos] == 'D' || txt[pos] == '_') {
						pos++
					}
					v := txt[start:pos]
					toks = append(toks, fortranToken{kind: fortranTokNumber, val: v, lower: strings.ToLower(v), start: lines[i].start + start, end: lines[i].start + pos, line: i, depth: len(delimStack)})
					continue
				}
				if scriptIsIdentStart(ch) {
					start := pos
					for pos < len(txt) && scriptIsIdentPart(txt[pos]) {
						pos++
					}
					v := txt[start:pos]
					toks = append(toks, fortranToken{kind: fortranTokIdent, val: v, lower: strings.ToLower(v), start: lines[i].start + start, end: lines[i].start + pos, line: i, depth: len(delimStack)})
					continue
				}
				// Punctuation (::, =>, ==, /=, <=, >=)
				pStart := pos
				if pos+1 < len(txt) {
					two := txt[pos : pos+2]
					if two == "::" || two == "=>" || two == "==" || two == "/=" || two == "<=" || two == ">=" || two == "**" {
						pos += 2
						toks = append(toks, fortranToken{kind: fortranTokPunct, val: two, lower: two, start: lines[i].start + pStart, end: lines[i].start + pos, line: i, depth: len(delimStack)})
						continue
					}
				}
				pos++
				toks = append(toks, fortranToken{kind: fortranTokPunct, val: txt[pStart:pos], lower: txt[pStart:pos], start: lines[i].start + pStart, end: lines[i].start + pos, line: i, depth: len(delimStack)})
			}

			if !lineContinued {
				break
			}
			continued = true
			i++
		}

		if len(toks) > 0 {
			logical = append(logical, fortranLogicalLine{startLine: startLine, endLine: i, tokens: toks})
		}
		i++
	}

	if len(delimStack) > 0 {
		return nil, 0, false
	}

	// Verify block depth balance across logical lines.
	depth := 0
	for _, ll := range logical {
		delta, ok := fortranLineBlockDelta(ll.tokens)
		if !ok {
			return nil, 0, false
		}
		depth += delta
		if depth < 0 {
			return nil, 0, false
		}
	}
	if depth != 0 {
		return nil, 0, false
	}
	return logical, len(lines), true
}

func fortranSkipLabel(toks []fortranToken) []fortranToken {
	if len(toks) > 0 && toks[0].kind == fortranTokNumber {
		return toks[1:]
	}
	// Named construct `label: do ...`
	if len(toks) >= 2 && toks[0].kind == fortranTokIdent && toks[1].val == ":" {
		return toks[2:]
	}
	return toks
}

func fortranIsEndStmt(toks []fortranToken) (kind string, isEnd bool) {
	t := fortranSkipLabel(toks)
	if len(t) == 0 || t[0].kind != fortranTokIdent {
		return "", false
	}
	w := t[0].lower
	if w == "end" {
		if len(t) >= 2 && t[1].kind == fortranTokIdent {
			switch t[1].lower {
			case "module", "program", "subroutine", "function", "interface", "do",
				"select", "block", "associate", "critical", "enum", "type", "if", "where", "forall":
				return t[1].lower, true
			}
		}
		return "end", true
	}
	for _, fused := range []string{
		"endmodule", "endprogram", "endsubroutine", "endfunction", "endinterface",
		"enddo", "endselect", "endblock", "endassociate", "endcritical", "endenum",
		"endtype", "endif", "endwhere", "endforall",
	} {
		if w == fused {
			return strings.TrimPrefix(fused, "end"), true
		}
	}
	return "", false
}

func fortranParseUnitHeader(toks []fortranToken) (kind, name string, ok bool) {
	t := fortranSkipLabel(toks)
	if len(t) < 2 {
		return "", "", false
	}
	if t[0].kind == fortranTokIdent {
		switch t[0].lower {
		case "module":
			if t[1].kind == fortranTokIdent && t[1].lower != "procedure" {
				return "module", t[1].lower, true
			}
			return "", "", false
		case "program":
			if t[1].kind == fortranTokIdent {
				return "program", t[1].lower, true
			}
			return "", "", false
		}
	}
	// Subroutine or function (may have prefixes: pure, elemental, recursive, impure, integer, real(8), type(foo), etc.)
	for k := 0; k+1 < len(t); k++ {
		if t[k].depth != 0 || t[k].kind != fortranTokIdent {
			continue
		}
		if t[k].lower == "subroutine" || t[k].lower == "function" {
			// Guard against `end subroutine` / `end function`
			if k > 0 && t[k-1].lower == "end" {
				return "", "", false
			}
			if t[k+1].kind == fortranTokIdent {
				return t[k].lower, t[k+1].lower, true
			}
		}
	}
	return "", "", false
}

func fortranLineBlockDelta(toks []fortranToken) (int, bool) {
	if _, isEnd := fortranIsEndStmt(toks); isEnd {
		return -1, true
	}
	if _, _, ok := fortranParseUnitHeader(toks); ok {
		return 1, true
	}
	t := fortranSkipLabel(toks)
	if len(t) == 0 || t[0].kind != fortranTokIdent {
		return 0, true
	}
	switch t[0].lower {
	case "else":
		// `else` or `else if (...) then` does not change block depth.
		return 0, true
	case "if":
		// Multi-line `if (...) then` opens a block; single-line `if (x) call foo()` does not.
		if t[len(t)-1].kind == fortranTokIdent && t[len(t)-1].lower == "then" {
			return 1, true
		}
		return 0, true
	case "do":
		// Labeled `do 10 i = 1, n` is legacy fixed-form without `end do`; only unlabeled `do` opens an end-do block.
		if len(t) >= 2 && t[1].kind == fortranTokNumber {
			return 0, true
		}
		return 1, true
	case "select":
		if len(t) >= 2 && (t[1].lower == "case" || t[1].lower == "type" || t[1].lower == "rank") {
			return 1, true
		}
	case "interface", "block", "associate", "critical", "enum":
		return 1, true
	case "type":
		// `type :: foo`, `type, extends(bar) :: foo`, `type foo` open a block; `type(foo) :: x` does not!
		if len(t) >= 2 && t[1].val != "(" {
			return 1, true
		}
	case "where", "forall":
		// Block form has nothing after the closing `)` of the header mask.
		closeIdx := -1
		for k := 1; k < len(t); k++ {
			if t[k].val == ")" && t[k].depth == 0 {
				closeIdx = k
				break
			}
		}
		if closeIdx > 0 && closeIdx == len(t)-1 {
			return 1, true
		}
	}
	return 0, true
}

func fortranIsCommentLine(line string, fixedForm bool) bool {
	tr := strings.TrimSpace(line)
	if strings.HasPrefix(tr, "!") {
		return true
	}
	if fixedForm && len(line) > 0 && (line[0] == 'c' || line[0] == 'C' || line[0] == '*' || line[0] == 'd' || line[0] == 'D') {
		return true
	}
	return false
}

type fortranModuleMeta struct {
	headerLine     string
	headerNorm     string
	endLineText    string
	src            string
	relHeaderStart int
	relBodyStart   int
	relEndStart    int
	fixedForm      bool
}

type fortranParsedFile struct {
	src           string
	fixedForm     bool
	useRaw        string
	uses          []systemsDecl
	bodyOffset    int
	decls         []systemsDecl
	footer        string
	hasImperative bool
	hasFloat      bool
	hasDupUse     bool
	hasDupDecl    bool
}

func parseFortranTopLevel(src string, fixedForm bool) (*fortranParsedFile, bool) {
	logical, _, ok := fortranLexLines(src, fixedForm)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &fortranParsedFile{src: src, fixedForm: fixedForm}
	if len(lines) == 0 {
		return res, true
	}

	isCmt := func(l string) bool { return fortranIsCommentLine(l, fixedForm) }

	// Optional leading top-level `use ...` statements.
	useStartLine := -1
	useEndLine := 0
	seenUses := map[string]struct{}{}
	li := 0
	for li < len(logical) {
		ll := logical[li]
		t := fortranSkipLabel(ll.tokens)
		if len(t) >= 2 && t[0].kind == fortranTokIdent && t[0].lower == "use" {
			minLine := 0
			if useStartLine >= 0 {
				minLine = useEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, ll.startLine, minLine, isCmt)
			if floating {
				res.hasFloat = true
			}
			if useStartLine < 0 {
				useStartLine = attachStart
			}
			key := "use:" + strings.ToLower(scriptNormSpaces(src[lines[ll.startLine].start:lines[ll.endLine].end]))
			if _, dup := seenUses[key]; dup {
				res.hasDupUse = true
			}
			seenUses[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[ll.endLine].end]
			res.uses = append(res.uses, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[ll.endLine].end,
			})
			useEndLine = ll.endLine + 1
			li++
			continue
		}
		break
	}
	if useStartLine >= 0 {
		res.useRaw = src[lines[useStartLine].start:lines[useEndLine-1].end]
		res.bodyOffset = lines[useEndLine-1].end
	}

	// Top-level program units: module, subroutine, function, program.
	seenKeys := map[string]struct{}{}
	minLine := useEndLine
	for li < len(logical) {
		ll := logical[li]
		kind, name, ok := fortranParseUnitHeader(ll.tokens)
		if !ok {
			res.hasImperative = true
			return res, true
		}
		// Find matching end statement at depth 0.
		depth := 1
		endLi := li + 1
		for endLi < len(logical) && depth > 0 {
			delta, ok := fortranLineBlockDelta(logical[endLi].tokens)
			if !ok {
				return nil, false
			}
			depth += delta
			if depth == 0 {
				break
			}
			endLi++
		}
		if depth != 0 || endLi >= len(logical) {
			return nil, false
		}
		endLineIdx := logical[endLi].endLine
		key := kind + ":" + name
		attachStart, floating := scriptAttachLeadingComments(lines, ll.startLine, minLine, isCmt)
		if floating {
			res.hasFloat = true
		}
		if _, dup := seenKeys[key]; dup {
			res.hasDupDecl = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[endLineIdx].end
		declSrc := src[declStart:declEnd]
		var meta any
		if kind == "module" {
			meta = fortranModuleMeta{
				headerLine:     strings.TrimRight(lines[ll.startLine].text, " \t"),
				headerNorm:     strings.ToLower(scriptNormSpaces(lines[ll.startLine].text)),
				endLineText:    strings.TrimRight(lines[endLineIdx].text, " \t"),
				src:            declSrc,
				relHeaderStart: lines[ll.startLine].start - declStart,
				relBodyStart:   lines[ll.endLine].end - declStart,
				relEndStart:    lines[logical[endLi].startLine].start - declStart,
				fixedForm:      fixedForm,
			}
		}
		res.decls = append(res.decls, systemsDecl{
			key:     key,
			symbols: []string{key},
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
			meta:    meta,
		})
		minLine = endLineIdx + 1
		li = endLi + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

type fortranModuleParts struct {
	useRaw      string
	uses        []systemsDecl
	hasDupUse   bool
	specRest    string
	hasContains bool
	containsLn  string
	subprogs    []systemsDecl
	footer      string
	hasFloat    bool
	hasDupSub   bool
}

func parseFortranModuleBody(body string, fixedForm bool) (*fortranModuleParts, bool) {
	logical, _, ok := fortranLexLines(body, fixedForm)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(body)
	isCmt := func(l string) bool { return fortranIsCommentLine(l, fixedForm) }
	parts := &fortranModuleParts{}
	if len(lines) == 0 {
		return parts, true
	}

	// Find top-level `contains` inside the module body.
	containsLi := -1
	depth := 0
	for idx, ll := range logical {
		if depth == 0 && len(ll.tokens) == 1 && ll.tokens[0].kind == fortranTokIdent && ll.tokens[0].lower == "contains" {
			containsLi = idx
			break
		}
		delta, ok := fortranLineBlockDelta(ll.tokens)
		if !ok {
			return nil, false
		}
		depth += delta
	}

	specEndLine := len(lines)
	if containsLi >= 0 {
		parts.hasContains = true
		parts.containsLn = strings.TrimRight(lines[logical[containsLi].startLine].text, " \t")
		specEndLine = logical[containsLi].startLine
	}

	// Leading `use` statements in specification part.
	useStartLine := -1
	useEndLine := 0
	seenUses := map[string]struct{}{}
	li := 0
	specLimitLi := len(logical)
	if containsLi >= 0 {
		specLimitLi = containsLi
	}
	for li < specLimitLi {
		ll := logical[li]
		t := fortranSkipLabel(ll.tokens)
		if len(t) >= 2 && t[0].kind == fortranTokIdent && t[0].lower == "use" {
			minLine := 0
			if useStartLine >= 0 {
				minLine = useEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, ll.startLine, minLine, isCmt)
			if floating {
				parts.hasFloat = true
			}
			if useStartLine < 0 {
				useStartLine = attachStart
			}
			key := "use:" + strings.ToLower(scriptNormSpaces(body[lines[ll.startLine].start:lines[ll.endLine].end]))
			if _, dup := seenUses[key]; dup {
				parts.hasDupUse = true
			}
			seenUses[key] = struct{}{}
			raw := body[lines[attachStart].start:lines[ll.endLine].end]
			parts.uses = append(parts.uses, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[ll.endLine].end,
			})
			useEndLine = ll.endLine + 1
			li++
			continue
		}
		break
	}
	specRestStart := 0
	if useStartLine >= 0 {
		parts.useRaw = body[lines[useStartLine].start:lines[useEndLine-1].end]
		specRestStart = lines[useEndLine-1].end
	}
	if specEndLine > 0 && specRestStart < lines[specEndLine-1].end {
		parts.specRest = body[specRestStart:lines[specEndLine-1].end]
	}

	// Subprograms after `contains`.
	if containsLi >= 0 {
		subBodyStart := lines[logical[containsLi].endLine].end
		subParsed, ok := parseFortranTopLevel(body[subBodyStart:], fixedForm)
		if !ok || subParsed.hasImperative || len(subParsed.uses) > 0 {
			return nil, false
		}
		parts.subprogs = subParsed.decls
		parts.footer = subParsed.footer
		if subParsed.hasFloat {
			parts.hasFloat = true
		}
		parts.hasDupSub = subParsed.hasDupDecl
	}
	return parts, true
}

func fortranMergeModule(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(fortranModuleMeta)
	om, ok2 := o.meta.(fortranModuleMeta)
	tm, ok3 := t.meta.(fortranModuleMeta)
	if !ok1 || !ok2 || !ok3 || bm.headerNorm != om.headerNorm || bm.headerNorm != tm.headerNorm {
		return systemsDecl{}, false
	}
	bLead := bm.src[:bm.relHeaderStart]
	oLead := om.src[:om.relHeaderStart]
	tLead := tm.src[:tm.relHeaderStart]
	mergedLead, leadClean := diffutil.Merge3([]byte(bLead), []byte(oLead), []byte(tLead), "ours", "theirs")
	if !leadClean {
		return systemsDecl{}, false
	}

	bBody := bm.src[bm.relBodyStart:bm.relEndStart]
	oBody := om.src[om.relBodyStart:om.relEndStart]
	tBody := tm.src[tm.relBodyStart:tm.relEndStart]
	bp, ok1 := parseFortranModuleBody(bBody, bm.fixedForm)
	op, ok2 := parseFortranModuleBody(oBody, om.fixedForm)
	tp, ok3 := parseFortranModuleBody(tBody, tm.fixedForm)
	if !ok1 || !ok2 || !ok3 || bp.hasFloat || op.hasFloat || tp.hasFloat ||
		bp.hasDupUse || op.hasDupUse || tp.hasDupUse ||
		bp.hasDupSub || op.hasDupSub || tp.hasDupSub {
		return systemsDecl{}, false
	}
	if bp.hasContains != op.hasContains || bp.hasContains != tp.hasContains {
		return systemsDecl{}, false
	}
	mergedUses, ok := scriptMergeDirectiveItems(bp.useRaw, op.useRaw, tp.useRaw, bp.uses, op.uses, tp.uses, "\n")
	if !ok {
		return systemsDecl{}, false
	}
	mergedSpec, specClean := diffutil.Merge3([]byte(bp.specRest), []byte(op.specRest), []byte(tp.specRest), "ours", "theirs")
	if !specClean {
		return systemsDecl{}, false
	}
	mergedSubs, ok := mergeSystemsDecls(bp.subprogs, op.subprogs, tp.subprogs, nil)
	if !ok {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bp.footer), []byte(op.footer), []byte(tp.footer), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}

	var buf strings.Builder
	buf.Write(mergedLead)
	buf.WriteString(bm.headerLine)
	buf.WriteByte('\n')
	if strings.TrimSpace(mergedUses) != "" {
		buf.WriteString(strings.TrimRight(mergedUses, "\n"))
		buf.WriteByte('\n')
	}
	if strings.TrimSpace(string(mergedSpec)) != "" {
		buf.WriteString(strings.Trim(string(mergedSpec), "\n"))
		buf.WriteByte('\n')
	}
	if bp.hasContains {
		buf.WriteString(bp.containsLn)
		buf.WriteByte('\n')
		if len(mergedSubs) > 0 {
			buf.WriteString(scriptJoinDecls(mergedSubs, "\n\n"))
		}
		if strings.TrimSpace(string(mergedFoot)) != "" {
			buf.WriteString(strings.TrimRight(string(mergedFoot), "\n"))
			buf.WriteByte('\n')
		}
	}
	buf.WriteString(bm.endLineText)
	buf.WriteByte('\n')
	outSrc := buf.String()
	if _, _, ok := fortranLexLines(outSrc, bm.fixedForm); !ok {
		return systemsDecl{}, false
	}
	return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeFortranAST(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	fixed := isFortranFixedForm(filePath)
	b, ok := parseFortranTopLevel(bStr, fixed)
	if !ok {
		return nil, false
	}
	o, ok := parseFortranTopLevel(oStr, fixed)
	if !ok {
		return nil, false
	}
	t, ok := parseFortranTopLevel(tStr, fixed)
	if !ok {
		return nil, false
	}
	if b.hasDupUse || o.hasDupUse || t.hasDupUse {
		return nil, false
	}
	mergedUses, ok := scriptMergeDirectiveItems(b.useRaw, o.useRaw, t.useRaw, b.uses, o.uses, t.uses, "\n")
	if !ok {
		return nil, false
	}
	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(mergedUses, string(mergedBody))
		if _, _, ok := fortranLexLines(string(assembled), fixed); ok {
			if _, valid := validateFortranMerged(filePath, base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, fortranMergeModule)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(mergedUses, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseFortranTopLevel(string(assembled), fixed); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateFortranMerged(filePath string, base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "fortran: merged output is not valid UTF-8 text", false
	}
	fixed := isFortranFixedForm(filePath)
	if _, _, ok := fortranLexLines(bStr, fixed); !ok {
		return "", true
	}
	if _, _, ok := fortranLexLines(mStr, fixed); !ok {
		return "fortran: merged output has syntax or unbalanced block/delimiter error", false
	}
	bParsed, bOK := parseFortranTopLevel(bStr, fixed)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseFortranTopLevel(mStr, fixed)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseFortranTopLevel(oStr, fixed)
			_, tOK := parseFortranTopLevel(tStr, fixed)
			if oOK && tOK {
				return "fortran: merged output failed structural parse", false
			}
		}
		return "", true
	}
	bCounts := collectFortranDeclCounts(bParsed)
	mCounts := collectFortranDeclCounts(mParsed)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("fortran: duplicate program unit %q", dup), false
	}
	return "", true
}

func collectFortranDeclCounts(f *fortranParsedFile) map[string]int {
	counts := map[string]int{}
	for _, d := range f.decls {
		counts[d.key]++
		if mm, ok := d.meta.(fortranModuleMeta); ok && mm.relEndStart > mm.relBodyStart && mm.relEndStart <= len(mm.src) {
			if mp, ok := parseFortranModuleBody(mm.src[mm.relBodyStart:mm.relEndStart], mm.fixedForm); ok {
				for _, sub := range mp.subprogs {
					counts[d.key+"::"+sub.key]++
				}
			}
		}
	}
	return counts
}

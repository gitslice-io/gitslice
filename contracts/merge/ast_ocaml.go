package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 2. OCaml (.ml, .mli)
// ===========================================================================

type ocamlTokKind int

const (
	ocamlTokIdent ocamlTokKind = iota
	ocamlTokNumber
	ocamlTokString
	ocamlTokChar
	ocamlTokPunct
)

type ocamlToken struct {
	kind  ocamlTokKind
	val   string
	start int
	end   int
	line  int
	depth int // combined () [] {} begin/struct/sig/object..end depth
}

func ocamlLex(src string) ([]ocamlToken, bool) {
	var toks []ocamlToken
	var delimStack []string // ")", "]", "}", "end"
	pos := 0
	line := 0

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

		// Nested block comment (* ... *), respecting strings inside comments!
		if ch == '(' && pos+1 < len(src) && src[pos+1] == '*' {
			pos += 2
			depth := 1
			for pos < len(src) && depth > 0 {
				if src[pos] == '\n' {
					pos++
					line++
					continue
				}
				if src[pos] == '"' {
					pos++
					for pos < len(src) && src[pos] != '"' {
						if src[pos] == '\\' && pos+1 < len(src) {
							if src[pos+1] == '\n' {
								line++
							}
							pos += 2
							continue
						}
						if src[pos] == '\n' {
							line++
						}
						pos++
					}
					if pos < len(src) {
						pos++
					}
					continue
				}
				if src[pos] == '(' && pos+1 < len(src) && src[pos+1] == '*' {
					depth++
					pos += 2
					continue
				}
				if src[pos] == '*' && pos+1 < len(src) && src[pos+1] == ')' {
					depth--
					pos += 2
					continue
				}
				pos++
			}
			if depth != 0 {
				return nil, false
			}
			continue
		}

		// Quoted string {id| ... |id}
		if ch == '{' {
			if np, nl, ok := ocamlTryScanQuotedString(src, pos, line); ok {
				toks = append(toks, ocamlToken{kind: ocamlTokString, val: src[pos:np], start: pos, end: np, line: line, depth: len(delimStack)})
				pos = np
				line = nl
				continue
			}
		}

		// Regular string "..."
		if ch == '"' {
			start := pos
			startLine := line
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\\' {
					pos++
					if pos >= len(src) {
						return nil, false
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
				return nil, false
			}
			toks = append(toks, ocamlToken{kind: ocamlTokString, val: src[start:pos], start: start, end: pos, line: startLine, depth: len(delimStack)})
			continue
		}

		// Char literal 'a' / '\n' vs type variable 'a
		if ch == '\'' {
			if np, ok := haskellTryScanCharLit(src, pos); ok {
				toks = append(toks, ocamlToken{kind: ocamlTokChar, val: src[pos:np], start: pos, end: np, line: line, depth: len(delimStack)})
				pos = np
				continue
			}
			toks = append(toks, ocamlToken{kind: ocamlTokPunct, val: "'", start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			continue
		}

		// Opening delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, ocamlToken{kind: ocamlTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			delimStack = append(delimStack, string(scriptMatchingCloseDelim(ch)))
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != string(ch) {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, ocamlToken{kind: ocamlTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			continue
		}

		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, ocamlToken{kind: ocamlTokNumber, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && (scriptIsIdentPart(src[pos]) || src[pos] == '\'') {
				pos++
			}
			val := src[start:pos]
			curDepth := len(delimStack)
			switch val {
			case "begin", "struct", "sig", "object":
				delimStack = append(delimStack, "end")
			case "end":
				if len(delimStack) == 0 || delimStack[len(delimStack)-1] != "end" {
					return nil, false
				}
				delimStack = delimStack[:len(delimStack)-1]
				curDepth = len(delimStack)
			}
			toks = append(toks, ocamlToken{kind: ocamlTokIdent, val: val, start: start, end: pos, line: line, depth: curDepth})
			continue
		}

		// Punctuation
		pStart := pos
		pVal := ocamlScanPunct(src, &pos)
		toks = append(toks, ocamlToken{kind: ocamlTokPunct, val: pVal, start: pStart, end: pos, line: line, depth: len(delimStack)})
	}

	if len(delimStack) > 0 {
		return nil, false
	}
	return toks, true
}

func ocamlTryScanQuotedString(src string, pos, line int) (int, int, bool) {
	p := pos + 1
	idStart := p
	for p < len(src) && ((src[p] >= 'a' && src[p] <= 'z') || src[p] == '_') {
		p++
	}
	if p >= len(src) || src[p] != '|' {
		return 0, 0, false
	}
	closeSeq := "|" + src[idStart:p] + "}"
	p++
	idx := strings.Index(src[p:], closeSeq)
	if idx < 0 {
		return 0, 0, false
	}
	endPos := p + idx + len(closeSeq)
	line += strings.Count(src[p:endPos], "\n")
	return endPos, line, true
}

func ocamlScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{";;", "->", "<-", ":=", "::", "<>", "<=", ">=", "&&", "||", "|>", "@@", "!=", ".."} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

func ocamlIsExprStartBeforeLet(prev *ocamlToken) bool {
	if prev == nil {
		return false
	}
	if prev.kind == ocamlTokPunct {
		switch prev.val {
		case "=", "->", "<-", ":=", ";", ",", "|", "(", "[", "{", ":", "+", "-", "*", "/", "^", "@", "::",
			"&&", "||", "<>", "<", ">", "<=", ">=", "|>", "@@", "!=", "~", "?":
			return true
		}
		return false
	}
	if prev.kind == ocamlTokIdent {
		switch prev.val {
		case "in", "then", "else", "do", "try", "with", "fun", "function", "when", "match",
			"if", "while", "for", "begin", "of", "assert", "lazy":
			return true
		}
	}
	return false
}

type ocamlParsedFile struct {
	src           string
	header        string
	openRaw       string
	opens         []systemsDecl
	bodyOffset    int
	decls         []systemsDecl
	footer        string
	hasImperative bool
	hasFloat      bool
	hasDupOpen    bool
	hasDupDecl    bool
}

func ocamlIsCommentLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, "(*") || strings.HasPrefix(tr, "*")
}

func parseOCamlFile(src string) (*ocamlParsedFile, bool) {
	toks, ok := ocamlLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &ocamlParsedFile{src: src}
	if len(toks) == 0 {
		return res, true
	}

	// Segment tokens into top-level structure/signature items.
	type ocamlItemSpan struct {
		startTok int
		endTok   int // exclusive
	}
	var items []ocamlItemSpan
	curStart := -1

	for i := 0; i < len(toks); i++ {
		tk := toks[i]
		if tk.depth != 0 {
			continue
		}
		// `;;` ends the current item if any.
		if tk.kind == ocamlTokPunct && tk.val == ";;" {
			if curStart >= 0 {
				items = append(items, ocamlItemSpan{startTok: curStart, endTok: i + 1})
				curStart = -1
			}
			continue
		}
		if curStart < 0 {
			curStart = i
			continue
		}
		// Check if tk starts a new top-level item.
		if tk.kind == ocamlTokIdent {
			switch tk.val {
			case "open", "type", "module", "val", "exception", "external", "include":
				// Note: `module type`, `open!`, `let open M in` (where prev is `=` / `in` / `->` / etc.)
				if tk.val == "type" && i > 0 && toks[i-1].kind == ocamlTokIdent && toks[i-1].val == "module" {
					continue
				}
				if tk.val == "open" && i > 0 && toks[i-1].kind == ocamlTokIdent && toks[i-1].val == "let" {
					continue
				}
				if tk.val == "module" && i > 0 && toks[i-1].kind == ocamlTokIdent && toks[i-1].val == "let" {
					continue
				}
				items = append(items, ocamlItemSpan{startTok: curStart, endTok: i})
				curStart = i
			case "let":
				prev := &toks[i-1]
				if !ocamlIsExprStartBeforeLet(prev) {
					items = append(items, ocamlItemSpan{startTok: curStart, endTok: i})
					curStart = i
				}
			}
		}
	}
	if curStart >= 0 {
		items = append(items, ocamlItemSpan{startTok: curStart, endTok: len(toks)})
	}

	// Leading contiguous `open` block.
	openIdx := 0
	openStartLine := -1
	openEndLine := 0
	seenOpens := map[string]struct{}{}
	for openIdx < len(items) {
		it := items[openIdx]
		first := toks[it.startTok]
		if first.kind == ocamlTokIdent && first.val == "open" {
			startLn := first.line
			endLn := toks[it.endTok-1].line
			minLine := 0
			if openStartLine >= 0 {
				minLine = openEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, ocamlIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if openStartLine < 0 {
				openStartLine = attachStart
			}
			key := "open:" + scriptNormSpaces(src[first.start:toks[it.endTok-1].end])
			if _, dup := seenOpens[key]; dup {
				res.hasDupOpen = true
			}
			seenOpens[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[endLn].end]
			res.opens = append(res.opens, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[endLn].end,
			})
			openEndLine = endLn + 1
			openIdx++
			continue
		}
		break
	}
	if openStartLine >= 0 {
		res.openRaw = src[lines[openStartLine].start:lines[openEndLine-1].end]
		if openStartLine > 0 && strings.TrimSpace(src[:lines[openStartLine].start]) != "" {
			res.header = src[:lines[openStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[openEndLine-1].end
	}

	// Top-level declarations.
	seenKeys := map[string]struct{}{}
	minLine := openEndLine
	for k := openIdx; k < len(items); k++ {
		it := items[k]
		itToks := toks[it.startTok:it.endTok]
		key, syms, ok := ocamlClassifyItem(itToks)
		if !ok {
			res.hasImperative = true
			return res, true
		}
		startLn := itToks[0].line
		endLn := itToks[len(itToks)-1].line
		attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, ocamlIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		if _, dup := seenKeys[key]; dup {
			res.hasDupDecl = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[endLn].end
		declSrc := src[declStart:declEnd]
		res.decls = append(res.decls, systemsDecl{
			key:     key,
			symbols: syms,
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endLn + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func ocamlClassifyItem(toks []ocamlToken) (key string, syms []string, ok bool) {
	if len(toks) < 2 || toks[0].kind != ocamlTokIdent {
		return "", nil, false
	}
	switch toks[0].val {
	case "let":
		// Verify this is a top-level binding, NOT a top-level `let x = ... in expr` expression!
		// Count `let` vs `in` at depth 0: top-level `let` must NOT be balanced by an unmatched `in` at depth 0!
		letBalance := 0
		for _, tk := range toks {
			if tk.depth != 0 || tk.kind != ocamlTokIdent {
				continue
			}
			if tk.val == "let" {
				letBalance++
			} else if tk.val == "in" {
				letBalance--
				if letBalance <= 0 {
					// Top-level `let ... in ...` expression -> imperative!
					return "", nil, false
				}
			}
		}
		idx := 1
		if idx < len(toks) && toks[idx].kind == ocamlTokIdent && toks[idx].val == "rec" {
			idx++
		}
		if idx >= len(toks) {
			return "", nil, false
		}
		// Reject `let () = ...` and `let _ = ...` (imperative side effects)
		if toks[idx].val == "(" && idx+1 < len(toks) && toks[idx+1].val == ")" {
			return "", nil, false
		}
		if toks[idx].kind == ocamlTokIdent && toks[idx].val == "_" {
			return "", nil, false
		}
		if toks[idx].kind != ocamlTokIdent {
			return "", nil, false
		}
		primary := toks[idx].val
		syms = []string{"let:" + primary}
		// Also gather `and name` mutually recursive bindings at depth 0.
		for j := idx + 1; j+1 < len(toks); j++ {
			if toks[j].depth == 0 && toks[j].kind == ocamlTokIdent && toks[j].val == "and" && toks[j+1].kind == ocamlTokIdent {
				syms = append(syms, "let:"+toks[j+1].val)
			}
		}
		return "let:" + primary, syms, true

	case "type":
		// `type name ...`, `type 'a name ...`, `type ('a, 'b) name ...`, `type nonrec name ...`
		idx := 1
		if idx < len(toks) && toks[idx].kind == ocamlTokIdent && toks[idx].val == "nonrec" {
			idx++
		}
		// Skip type params `'a` or `('a, 'b)`
		for idx < len(toks) {
			if toks[idx].val == "'" {
				idx += 2
				continue
			}
			if toks[idx].val == "(" {
				for idx < len(toks) && !(toks[idx].val == ")" && toks[idx].depth == 0) {
					idx++
				}
				idx++
				continue
			}
			break
		}
		if idx >= len(toks) || toks[idx].kind != ocamlTokIdent {
			return "", nil, false
		}
		name := toks[idx].val
		return "type:" + name, []string{"type:" + name}, true

	case "module":
		idx := 1
		prefix := "module:"
		if idx < len(toks) && toks[idx].kind == ocamlTokIdent && (toks[idx].val == "type" || toks[idx].val == "rec") {
			if toks[idx].val == "type" {
				prefix = "module_type:"
			}
			idx++
		}
		if idx >= len(toks) || toks[idx].kind != ocamlTokIdent {
			return "", nil, false
		}
		k := prefix + toks[idx].val
		return k, []string{k}, true

	case "val":
		if toks[1].kind == ocamlTokIdent {
			k := "val:" + toks[1].val
			return k, []string{k}, true
		}
		// Operator val `( + ) : ...`
		if toks[1].val == "(" && len(toks) >= 4 && toks[3].val == ")" {
			k := "val:(" + toks[2].val + ")"
			return k, []string{k}, true
		}
		return "", nil, false

	case "exception":
		if toks[1].kind != ocamlTokIdent {
			return "", nil, false
		}
		k := "exception:" + toks[1].val
		return k, []string{k}, true

	case "external":
		if toks[1].kind != ocamlTokIdent {
			return "", nil, false
		}
		k := "external:" + toks[1].val
		return k, []string{k}, true

	case "include":
		var parts []string
		for _, tk := range toks {
			parts = append(parts, tk.val)
		}
		return "include:" + strings.Join(parts, " "), nil, true
	}
	return "", nil, false
}

func mergeOCamlAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseOCamlFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseOCamlFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseOCamlFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasDupOpen || o.hasDupOpen || t.hasDupOpen {
		return nil, false
	}
	mergedHdr, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedOpens, ok := scriptMergeDirectiveItems(b.openRaw, o.openRaw, t.openRaw, b.opens, o.opens, t.opens, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHdr), mergedOpens, string(mergedBody))
		if _, ok := ocamlLex(string(assembled)); ok {
			if _, valid := validateOCamlMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloat || o.hasFloat || t.hasFloat ||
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
	assembled := scriptAssembleSections(string(mergedHdr), mergedOpens, scriptJoinDecls(mergedDecls, sep), string(mergedFoot))
	if _, ok := parseOCamlFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateOCamlMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "ocaml: merged output is not valid UTF-8 text", false
	}
	if _, ok := ocamlLex(bStr); !ok {
		return "", true
	}
	if _, ok := ocamlLex(mStr); !ok {
		return "ocaml: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseOCamlFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseOCamlFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseOCamlFile(oStr)
			_, tOK := parseOCamlFile(tStr)
			if oOK && tOK {
				return "ocaml: merged output failed structural parse", false
			}
		}
		return "", true
	}
	countML := func(f *ocamlParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			for _, sym := range d.symbols {
				c[sym]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countML(bParsed), countML(mParsed)); found {
		return fmt.Sprintf("ocaml: duplicate top-level binding %q", dup), false
	}
	return "", true
}

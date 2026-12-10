package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 5. R (.R, .r, .Rprofile)
// ===========================================================================

type rLangTokKind int

const (
	rLangTokIdent rLangTokKind = iota
	rLangTokNumber
	rLangTokString
	rLangTokPunct
	rLangTokNewline
)

type rLangToken struct {
	kind  rLangTokKind
	val   string
	start int
	end   int
	line  int
	depth int
}

func rLangLex(src string) ([]rLangToken, bool) {
	var toks []rLangToken
	var delimStack []byte
	pos := 0
	line := 0

	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '\n' {
			toks = append(toks, rLangToken{kind: rLangTokNewline, val: "\n", start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			line++
			continue
		}
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// R 4.0+ raw string r"(...)" / R"-(...)-"
		if (ch == 'r' || ch == 'R') && pos+2 < len(src) && (src[pos+1] == '"' || src[pos+1] == '\'') {
			if np, nl, ok := rLangScanRawString(src, pos, line); ok {
				toks = append(toks, rLangToken{kind: rLangTokString, val: src[pos:np], start: pos, end: np, line: line, depth: len(delimStack)})
				pos = np
				line = nl
				continue
			}
			return nil, false
		}

		// Regular strings and backtick identifiers
		if ch == '"' || ch == '\'' || ch == '`' {
			start := pos
			startLine := line
			pos++
			closed := false
			for pos < len(src) {
				c := src[pos]
				if c == '\\' {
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
				if c == '\n' {
					line++
				}
				if c == ch {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			kind := rLangTokString
			if ch == '`' {
				kind = rLangTokIdent
			}
			toks = append(toks, rLangToken{kind: kind, val: src[start:pos], start: start, end: pos, line: startLine, depth: len(delimStack)})
			continue
		}

		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, rLangToken{kind: rLangTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, rLangToken{kind: rLangTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			continue
		}

		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, rLangToken{kind: rLangTokNumber, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// R identifiers may contain dots (e.g. `my.func`, `.hidden`)
		if scriptIsIdentStart(ch) || (ch == '.' && pos+1 < len(src) && (scriptIsIdentStart(src[pos+1]) || src[pos+1] == '.')) {
			start := pos
			for pos < len(src) && (scriptIsIdentPart(src[pos]) || src[pos] == '.') {
				pos++
			}
			toks = append(toks, rLangToken{kind: rLangTokIdent, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		pStart := pos
		pVal := rLangScanPunct(src, &pos)
		toks = append(toks, rLangToken{kind: rLangTokPunct, val: pVal, start: pStart, end: pos, line: line, depth: len(delimStack)})
	}

	if len(delimStack) > 0 {
		return nil, false
	}
	return toks, true
}

func rLangScanRawString(src string, pos, line int) (int, int, bool) {
	quote := src[pos+1]
	p := pos + 2
	dashes := 0
	for p < len(src) && src[p] == '-' {
		dashes++
		p++
	}
	if p >= len(src) {
		return 0, 0, false
	}
	open := src[p]
	if open != '(' && open != '[' && open != '{' {
		return 0, 0, false
	}
	closeSeq := string(scriptMatchingCloseDelim(open)) + strings.Repeat("-", dashes) + string(quote)
	p++
	idx := strings.Index(src[p:], closeSeq)
	if idx < 0 {
		return 0, 0, false
	}
	endPos := p + idx + len(closeSeq)
	line += strings.Count(src[p:endPos], "\n")
	return endPos, line, true
}

func rLangScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	// Special infix operators `%...%`
	if rem[0] == '%' {
		if idx := strings.IndexByte(rem[1:], '%'); idx >= 0 && !strings.Contains(rem[1:idx+1], "\n") {
			*pos += idx + 2
			return rem[:idx+2]
		}
	}
	for _, op := range []string{"<<-", "->>", ":::", "<-", "->", "::", "==", "!=", "<=", ">=", "&&", "||", "|>"} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

type rLangParsedFile struct {
	src        string
	header     string
	libRaw     string
	libs       []systemsDecl
	bodyOffset int
	decls      []systemsDecl
	imperative []string
	footer     string
	hasFloat   bool
	hasDupLib  bool
	hasDupDecl bool
}

func rLangIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

func parseRLangFile(src string) (*rLangParsedFile, bool) {
	toks, ok := rLangLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &rLangParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]rLangToken, len(lines))
	for _, tk := range toks {
		if tk.kind == rLangTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	headerEndLine := 0
	if strings.HasPrefix(lines[0].text, "#!") {
		headerEndLine = 1
		res.header = src[:lines[0].end]
	}

	// Leading contiguous library(...) / require(...) block.
	libStartLine := -1
	libEndLine := headerEndLine
	seenLibs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		lt := lineToks[scanLine]
		if len(lt) == 0 {
			scanLine++
			continue
		}
		if len(lt) >= 4 && lt[0].kind == rLangTokIdent && (lt[0].val == "library" || lt[0].val == "require") &&
			lt[1].val == "(" && lt[len(lt)-1].val == ")" && lt[len(lt)-1].depth == 0 {
			minLine := headerEndLine
			if libStartLine >= 0 {
				minLine = libEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, rLangIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if libStartLine < 0 {
				libStartLine = attachStart
			}
			pkg := strings.Trim(lt[2].val, `"'`)
			key := lt[0].val + ":" + pkg
			if _, dup := seenLibs[key]; dup {
				res.hasDupLib = true
			}
			seenLibs[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[scanLine].end]
			res.libs = append(res.libs, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[scanLine].end,
			})
			libEndLine = scanLine + 1
			scanLine++
			continue
		}
		break
	}
	if libStartLine >= 0 {
		res.libRaw = src[lines[libStartLine].start:lines[libEndLine-1].end]
		if libStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[libStartLine].start]) != "" {
			res.header = src[:lines[libStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[libEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Top-level `name <- function(...) { ... }` / `name = function(...) { ... }`
	seenKeys := map[string]struct{}{}
	minLine := libEndLine
	impIdx := 0
	i := libEndLine
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		if lt[0].depth != 0 {
			return nil, false
		}
		if len(lt) >= 4 && lt[0].kind == rLangTokIdent && (lt[1].val == "<-" || lt[1].val == "=") &&
			lt[2].kind == rLangTokIdent && lt[2].val == "function" {
			endIdx := rLangFindExprEndLine(lineToks, i, len(lines))
			if endIdx < i {
				return nil, false
			}
			key := "fn:" + lt[0].val
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rLangIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = endIdx + 1
			i = endIdx + 1
			continue
		}

		// Non-function top-level statement.
		endIdx := rLangFindExprEndLine(lineToks, i, len(lines))
		if endIdx < i {
			return nil, false
		}
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rLangIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := src[declStart:declEnd]
		res.imperative = append(res.imperative, normalizeSystemsSrc(src[lines[i].start:declEnd]))
		impIdx++
		res.decls = append(res.decls, systemsDecl{
			key:     fmt.Sprintf("imp:%d", impIdx),
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endIdx + 1
		i = endIdx + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func rLangFindExprEndLine(lineToks [][]rLangToken, startLine, endLine int) int {
	for j := startLine; j < endLine; j++ {
		lt := lineToks[j]
		if len(lt) == 0 {
			continue
		}
		last := lt[len(lt)-1]
		br := last.depth
		if last.kind == rLangTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
			br++
		}
		if br == 0 {
			// Check if next non-empty line starts with `{` right after `function(...)` header.
			if j == startLine && last.val == ")" && j+1 < endLine && len(lineToks[j+1]) > 0 && lineToks[j+1][0].val == "{" {
				continue
			}
			return j
		}
	}
	return -1
}

func mergeRLangAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseRLangFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseRLangFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseRLangFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasDupLib || o.hasDupLib || t.hasDupLib {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedLibs, ok := scriptMergeDirectiveItems(b.libRaw, o.libRaw, t.libRaw, b.libs, o.libs, t.libs, "\n")
	if !ok {
		return nil, false
	}

	if stringSlicesEqual(b.imperative, o.imperative) && stringSlicesEqual(b.imperative, t.imperative) {
		if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
			assembled := scriptAssembleSections(string(mergedHeader), mergedLibs, string(mergedBody))
			if _, ok := rLangLex(string(assembled)); ok {
				if _, valid := validateRLangMerged(base, ours, theirs, assembled); valid {
					return tsPyRestoreLineEndings(assembled, useCRLF), true
				}
			}
		}
	} else {
		// Top-level imperative statements changed; only allow clean Stage 1 if ONLY libs conflicted and imperative was single-sided?
		// Fail safe on any imperative mutation conflict.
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
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedLibs, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseRLangFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateRLangMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "r: merged output is not valid UTF-8 text", false
	}
	if _, ok := rLangLex(bStr); !ok {
		return "", true
	}
	if _, ok := rLangLex(mStr); !ok {
		return "r: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseRLangFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseRLangFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseRLangFile(oStr)
			_, tOK := parseRLangFile(tStr)
			if oOK && tOK {
				return "r: merged output failed structural parse", false
			}
		}
		return "", true
	}
	countR := func(f *rLangParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			if strings.HasPrefix(d.key, "fn:") {
				c[d.key]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countR(bParsed), countR(mParsed)); found {
		return fmt.Sprintf("r: duplicate function %q", dup), false
	}
	return "", true
}

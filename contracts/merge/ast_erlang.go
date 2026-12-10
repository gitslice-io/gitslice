package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 3. Erlang (.erl, .hrl, .escript)
// ===========================================================================

type erlangTokKind int

const (
	erlangTokAtom erlangTokKind = iota
	erlangTokVar
	erlangTokNumber
	erlangTokString
	erlangTokChar
	erlangTokPunct
	erlangTokDot // form-ending full stop `.`
)

type erlangToken struct {
	kind  erlangTokKind
	val   string
	start int
	end   int
	line  int
	depth int
}

func erlangLex(src string) ([]erlangToken, bool) {
	var toks []erlangToken
	var delimStack []byte
	pos := 0
	line := 0

	// Optional escript shebang on line 1.
	if strings.HasPrefix(src, "#!") {
		nl := strings.IndexByte(src, '\n')
		if nl < 0 {
			return toks, true
		}
		pos = nl + 1
		line = 1
	}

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
		if ch == '%' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Character literal $a, $\n, $\", $., $%, $(
		if ch == '$' {
			start := pos
			pos++
			if pos >= len(src) {
				return nil, false
			}
			if src[pos] == '\\' {
				pos++
				if pos >= len(src) {
					return nil, false
				}
				if src[pos] == '^' && pos+1 < len(src) {
					pos += 2
				} else if src[pos] == 'x' && pos+1 < len(src) && src[pos+1] == '{' {
					closeIdx := strings.IndexByte(src[pos:], '}')
					if closeIdx < 0 {
						return nil, false
					}
					pos += closeIdx + 1
				} else {
					pos++
				}
			} else {
				if src[pos] == '\n' {
					line++
				}
				pos++
			}
			toks = append(toks, erlangToken{kind: erlangTokChar, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// Triple-quoted string (Erlang 27+)
		if ch == '"' && pos+2 < len(src) && src[pos+1] == '"' && src[pos+2] == '"' {
			start := pos
			startLine := line
			pos += 3
			idx := strings.Index(src[pos:], `"""`)
			if idx < 0 {
				return nil, false
			}
			endPos := pos + idx + 3
			line += strings.Count(src[pos:endPos], "\n")
			pos = endPos
			toks = append(toks, erlangToken{kind: erlangTokString, val: src[start:pos], start: start, end: pos, line: startLine, depth: len(delimStack)})
			continue
		}

		// Double-quoted string or single-quoted atom
		if ch == '"' || ch == '\'' {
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
				if src[pos] == ch {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			kind := erlangTokString
			if ch == '\'' {
				kind = erlangTokAtom
			}
			toks = append(toks, erlangToken{kind: kind, val: src[start:pos], start: start, end: pos, line: startLine, depth: len(delimStack)})
			continue
		}

		// Delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, erlangToken{kind: erlangTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, erlangToken{kind: erlangTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			continue
		}

		// Form terminator `.` vs range `..` / `...` vs record `.field`
		if ch == '.' {
			if pos+1 < len(src) && src[pos+1] == '.' {
				start := pos
				for pos < len(src) && src[pos] == '.' {
					pos++
				}
				toks = append(toks, erlangToken{kind: erlangTokPunct, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
				continue
			}
			isTerm := len(delimStack) == 0 && (pos+1 >= len(src) || src[pos+1] == ' ' || src[pos+1] == '\t' || src[pos+1] == '\n' || src[pos+1] == '%')
			kind := erlangTokPunct
			if isTerm {
				kind = erlangTokDot
			}
			toks = append(toks, erlangToken{kind: kind, val: ".", start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			continue
		}

		// Number (including base#digits like 16#FF and floats 1.5)
		if ch >= '0' && ch <= '9' {
			start := pos
			for pos < len(src) && ((src[pos] >= '0' && src[pos] <= '9') || src[pos] == '_') {
				pos++
			}
			if pos < len(src) && src[pos] == '#' {
				pos++
				for pos < len(src) && (scriptIsIdentPart(src[pos])) {
					pos++
				}
			} else if pos+1 < len(src) && src[pos] == '.' && src[pos+1] >= '0' && src[pos+1] <= '9' {
				pos++
				for pos < len(src) && ((src[pos] >= '0' && src[pos] <= '9') || src[pos] == '_') {
					pos++
				}
				if pos < len(src) && (src[pos] == 'e' || src[pos] == 'E') {
					pos++
					if pos < len(src) && (src[pos] == '+' || src[pos] == '-') {
						pos++
					}
					for pos < len(src) && (src[pos] >= '0' && src[pos] <= '9') {
						pos++
					}
				}
			}
			toks = append(toks, erlangToken{kind: erlangTokNumber, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// Atom (lowercase start) or Variable (uppercase/_ start)
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
			start := pos
			for pos < len(src) && (scriptIsIdentPart(src[pos]) || src[pos] == '@') {
				pos++
			}
			kind := erlangTokAtom
			if (ch >= 'A' && ch <= 'Z') || ch == '_' {
				kind = erlangTokVar
			}
			toks = append(toks, erlangToken{kind: kind, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// Punctuation
		pStart := pos
		pVal := erlangScanPunct(src, &pos)
		toks = append(toks, erlangToken{kind: erlangTokPunct, val: pVal, start: pStart, end: pos, line: line, depth: len(delimStack)})
	}

	if len(delimStack) > 0 {
		return nil, false
	}
	return toks, true
}

func erlangScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{"=:=", "=/=", "->", "<-", "<=", ">=", "==", "/=", "++", "--", "::", "||", "&&", ":=", "=>", "<<", ">>"} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

type erlangExportMeta struct {
	attrName  string   // "export" or "export_type"
	entries   []string // e.g. "foo/1", "bar/2"
	multiline bool
	indent    string
	leadCmt   string
}

type erlangParsedFile struct {
	src            string
	header         string
	incRaw         string
	includes       []systemsDecl // -include, -include_lib, -import
	bodyOffset     int
	decls          []systemsDecl // -export, -record, -define, -type, functions (+ attached -spec)
	allExports     []string      // all exported fun/arity across -export attributes
	footer         string
	hasCondMacro   bool
	hasFloat       bool
	hasDupInc      bool
	hasDupDecl     bool
	hasDupExport   bool
	hasUnsupported bool
}

func erlangIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "%")
}

func parseErlangFile(src string) (*erlangParsedFile, bool) {
	toks, ok := erlangLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &erlangParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	// Split tokens into dot-terminated forms.
	type erlForm struct {
		toks []erlangToken
	}
	var forms []erlForm
	start := 0
	for i, tk := range toks {
		if tk.kind == erlangTokDot {
			if i == start {
				return nil, false
			}
			forms = append(forms, erlForm{toks: toks[start : i+1]})
			start = i + 1
		}
	}
	// Any non-comment tokens left without a trailing `.` is a syntax error!
	if start < len(toks) {
		return nil, false
	}

	// Optional shebang + -module(name). header.
	headerEndLine := 0
	if strings.HasPrefix(lines[0].text, "#!") {
		headerEndLine = 1
	}
	formIdx := 0
	if formIdx < len(forms) {
		ft := forms[formIdx].toks
		if len(ft) >= 4 && ft[0].val == "-" && ft[1].kind == erlangTokAtom && ft[1].val == "module" {
			headerEndLine = ft[len(ft)-1].line + 1
			formIdx++
		}
	}
	if headerEndLine > 0 {
		res.header = src[:lines[headerEndLine-1].end]
	}

	// Contiguous leading -include / -include_lib / -import forms.
	incStartLine := -1
	incEndLine := headerEndLine
	seenIncs := map[string]struct{}{}
	for formIdx < len(forms) {
		ft := forms[formIdx].toks
		if len(ft) >= 4 && ft[0].val == "-" && ft[1].kind == erlangTokAtom &&
			(ft[1].val == "include" || ft[1].val == "include_lib" || ft[1].val == "import") {
			startLn := ft[0].line
			endLn := ft[len(ft)-1].line
			minLine := headerEndLine
			if incStartLine >= 0 {
				minLine = incEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if incStartLine < 0 {
				incStartLine = attachStart
			}
			key := "inc:" + scriptNormSpaces(src[ft[0].start:ft[len(ft)-1].end])
			if _, dup := seenIncs[key]; dup {
				res.hasDupInc = true
			}
			seenIncs[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[endLn].end]
			res.includes = append(res.includes, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[endLn].end,
			})
			incEndLine = endLn + 1
			formIdx++
			continue
		}
		break
	}
	if incStartLine >= 0 {
		res.incRaw = src[lines[incStartLine].start:lines[incEndLine-1].end]
		if incStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[incStartLine].start]) != "" {
			res.header = src[:lines[incStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[incEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Remaining forms: -export, -record, -define, -type, -spec+function, etc.
	seenKeys := map[string]struct{}{}
	seenExports := map[string]struct{}{}
	minLine := incEndLine
	exportCount := 0
	exportTypeCount := 0

	for k := formIdx; k < len(forms); k++ {
		ft := forms[k].toks
		startLn := ft[0].line
		endLn := ft[len(ft)-1].line

		// Attribute form `-attr(...) .`
		if ft[0].val == "-" && len(ft) >= 3 && ft[1].kind == erlangTokAtom {
			attr := ft[1].val
			switch attr {
			case "ifdef", "ifndef", "else", "endif", "if", "elif":
				res.hasCondMacro = true
				return res, true

			case "spec":
				// Attach -spec to immediately following function if present.
				if k+1 < len(forms) && forms[k+1].toks[0].kind == erlangTokAtom {
					nextFt := forms[k+1].toks
					fnName, arity, ok := erlangParseFuncForm(nextFt)
					if !ok {
						return nil, false
					}
					attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
					if floating {
						res.hasFloat = true
					}
					fnEndLn := nextFt[len(nextFt)-1].line
					key := fmt.Sprintf("fn:%s/%d", fnName, arity)
					if _, dup := seenKeys[key]; dup {
						res.hasDupDecl = true
					}
					seenKeys[key] = struct{}{}
					declStart := lines[attachStart].start
					declEnd := lines[fnEndLn].end
					declSrc := src[declStart:declEnd]
					res.decls = append(res.decls, systemsDecl{
						key:     key,
						symbols: []string{key},
						src:     declSrc,
						normSrc: normalizeSystemsSrc(declSrc),
						start:   declStart,
						end:     declEnd,
					})
					minLine = fnEndLn + 1
					k++ // consumed following function
					continue
				}
				// Standalone -spec (e.g. in .hrl)
				attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
				if floating {
					res.hasFloat = true
				}
				key := "spec:" + scriptNormSpaces(src[ft[0].start:ft[len(ft)-1].end])
				declStart := lines[attachStart].start
				declEnd := lines[endLn].end
				declSrc := src[declStart:declEnd]
				res.decls = append(res.decls, systemsDecl{key: key, src: declSrc, normSrc: normalizeSystemsSrc(declSrc), start: declStart, end: declEnd})
				minLine = endLn + 1
				continue

			case "export", "export_type":
				entries, ok := erlangParseExportEntries(ft)
				if !ok {
					return nil, false
				}
				if attr == "export" {
					for _, e := range entries {
						if _, dup := seenExports[e]; dup {
							res.hasDupExport = true
						}
						seenExports[e] = struct{}{}
						res.allExports = append(res.allExports, e)
					}
				}
				attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
				if floating {
					res.hasFloat = true
				}
				var key string
				if attr == "export" {
					exportCount++
					key = fmt.Sprintf("export#%d", exportCount)
				} else {
					exportTypeCount++
					key = fmt.Sprintf("export_type#%d", exportTypeCount)
				}
				declStart := lines[attachStart].start
				declEnd := lines[endLn].end
				declSrc := src[declStart:declEnd]
				leadCmt := src[declStart:lines[startLn].start]
				multiline := endLn > startLn
				indent := "  "
				if multiline && startLn+1 <= endLn {
					lnTxt := lines[startLn+1].text
					ws := len(lnTxt) - len(strings.TrimLeft(lnTxt, " \t"))
					if ws > 0 {
						indent = lnTxt[:ws]
					}
				}
				res.decls = append(res.decls, systemsDecl{
					key:     key,
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
					meta: erlangExportMeta{
						attrName:  attr,
						entries:   entries,
						multiline: multiline,
						indent:    indent,
						leadCmt:   leadCmt,
					},
				})
				minLine = endLn + 1
				continue

			case "record":
				if len(ft) < 5 || ft[2].val != "(" || ft[3].kind != erlangTokAtom {
					return nil, false
				}
				key := "record:" + ft[3].val
				attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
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
					symbols: []string{key},
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
				})
				minLine = endLn + 1
				continue

			case "define":
				if len(ft) < 5 || ft[2].val != "(" {
					return nil, false
				}
				macroName := ft[3].val
				arity := -1
				if len(ft) >= 6 && ft[4].val == "(" {
					a, ok := erlangCountParenArity(ft, 4)
					if ok {
						arity = a
					}
				}
				key := fmt.Sprintf("define:%s/%d", macroName, arity)
				attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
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
					symbols: []string{key},
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
				})
				minLine = endLn + 1
				continue

			default:
				// Other attributes: -behaviour, -compile, -type, -opaque, -callback, -include (later), etc.
				attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
				if floating {
					res.hasFloat = true
				}
				key := "attr:" + attr + ":" + scriptNormSpaces(src[ft[0].start:ft[len(ft)-1].end])
				if _, dup := seenKeys[key]; dup {
					res.hasDupDecl = true
				}
				seenKeys[key] = struct{}{}
				declStart := lines[attachStart].start
				declEnd := lines[endLn].end
				declSrc := src[declStart:declEnd]
				res.decls = append(res.decls, systemsDecl{
					key:     key,
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
				})
				minLine = endLn + 1
				continue
			}
		}

		// Function definition form (one or more `;`-separated clauses, same name/arity).
		if ft[0].kind == erlangTokAtom {
			fnName, arity, ok := erlangParseFuncForm(ft)
			if !ok {
				return nil, false
			}
			key := fmt.Sprintf("fn:%s/%d", fnName, arity)
			attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, erlangIsCommentLine)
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
				symbols: []string{key},
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = endLn + 1
			continue
		}

		res.hasUnsupported = true
		return res, true
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func erlangCountParenArity(toks []erlangToken, openIdx int) (int, bool) {
	if openIdx >= len(toks) || toks[openIdx].val != "(" {
		return 0, false
	}
	baseDepth := toks[openIdx].depth
	argCount := 0
	hasTokens := false
	for i := openIdx + 1; i < len(toks); i++ {
		tk := toks[i]
		if tk.depth == baseDepth && tk.val == ")" {
			if hasTokens {
				argCount++
			}
			return argCount, true
		}
		if tk.depth == baseDepth+1 && tk.val == "," {
			argCount++
			hasTokens = false
			continue
		}
		hasTokens = true
	}
	return 0, false
}

func erlangParseFuncForm(ft []erlangToken) (string, int, bool) {
	if len(ft) < 5 || ft[0].kind != erlangTokAtom || ft[1].val != "(" {
		return "", 0, false
	}
	name := ft[0].val
	arity, ok := erlangCountParenArity(ft, 1)
	if !ok {
		return "", 0, false
	}
	// Verify `->` exists at depth 0 and every `;`-separated clause at depth 0 has matching name/arity!
	hasArrow := false
	// Track block depth (`case`/`if`/`receive`/`try`/`begin`/`fun (...) ->` ... `end`) so inner `;` isn't mistaken for top-level clause separator!
	blkDepth := 0
	for i := 0; i < len(ft); i++ {
		tk := ft[i]
		if tk.depth != 0 {
			continue
		}
		if tk.kind == erlangTokAtom {
			switch tk.val {
			case "case", "if", "receive", "try", "begin":
				blkDepth++
			case "fun":
				// `fun (...) -> ... end` or `fun Name(...) -> ... end` opens a block;
				// `fun f/1` or `fun m:f/1` does NOT!
				if i+1 < len(ft) && (ft[i+1].val == "(" || (ft[i+1].kind == erlangTokVar && i+2 < len(ft) && ft[i+2].val == "(")) {
					blkDepth++
				}
			case "end":
				if blkDepth <= 0 {
					return "", 0, false
				}
				blkDepth--
			}
		}
		if blkDepth == 0 && tk.val == "->" {
			hasArrow = true
		}
		if blkDepth == 0 && tk.val == ";" {
			if i+2 >= len(ft) || ft[i+1].kind != erlangTokAtom || ft[i+2].val != "(" {
				return "", 0, false
			}
			cName := ft[i+1].val
			cArity, ok := erlangCountParenArity(ft, i+2)
			if !ok || cName != name || cArity != arity {
				return "", 0, false
			}
		}
	}
	if !hasArrow || blkDepth != 0 {
		return "", 0, false
	}
	return name, arity, true
}

func erlangParseExportEntries(ft []erlangToken) ([]string, bool) {
	// `-export([a/1, b/2]).`
	if len(ft) < 6 || ft[2].val != "(" || ft[3].val != "[" {
		return nil, false
	}
	var entries []string
	i := 4
	for i < len(ft) && ft[i].val != "]" {
		if ft[i].val == "," {
			i++
			continue
		}
		if i+2 >= len(ft) || ft[i].kind != erlangTokAtom || ft[i+1].val != "/" || ft[i+2].kind != erlangTokNumber {
			return nil, false
		}
		entries = append(entries, ft[i].val+"/"+ft[i+2].val)
		i += 3
	}
	if i >= len(ft) || ft[i].val != "]" {
		return nil, false
	}
	return entries, true
}

func erlangMergeExportDecl(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(erlangExportMeta)
	om, ok2 := o.meta.(erlangExportMeta)
	tm, ok3 := t.meta.(erlangExportMeta)
	if !ok1 || !ok2 || !ok3 || bm.attrName != om.attrName || bm.attrName != tm.attrName {
		return systemsDecl{}, false
	}
	mergedLead, leadClean := diffutil.Merge3([]byte(bm.leadCmt), []byte(om.leadCmt), []byte(tm.leadCmt), "ours", "theirs")
	if !leadClean {
		return systemsDecl{}, false
	}
	toDecls := func(entries []string) []systemsDecl {
		out := make([]systemsDecl, 0, len(entries))
		for _, e := range entries {
			out = append(out, systemsDecl{key: e, src: e, normSrc: e})
		}
		return out
	}
	mergedEntries, ok := mergeSystemsDecls(toDecls(bm.entries), toDecls(om.entries), toDecls(tm.entries), nil)
	if !ok {
		return systemsDecl{}, false
	}
	names := make([]string, 0, len(mergedEntries))
	for _, d := range mergedEntries {
		names = append(names, d.src)
	}
	var buf strings.Builder
	buf.Write(mergedLead)
	if bm.multiline || om.multiline || tm.multiline {
		buf.WriteString("-" + bm.attrName + "([\n")
		for idx, n := range names {
			buf.WriteString(bm.indent)
			buf.WriteString(n)
			if idx+1 < len(names) {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		buf.WriteString("]).\n")
	} else {
		buf.WriteString("-" + bm.attrName + "([")
		buf.WriteString(strings.Join(names, ", "))
		buf.WriteString("]).\n")
	}
	outSrc := buf.String()
	return systemsDecl{key: b.key, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeErlangAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseErlangFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseErlangFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseErlangFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasCondMacro || o.hasCondMacro || t.hasCondMacro ||
		b.hasDupInc || o.hasDupInc || t.hasDupInc {
		return nil, false
	}
	mergedHdr, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedIncs, ok := scriptMergeDirectiveItems(b.incRaw, o.incRaw, t.incRaw, b.includes, o.includes, t.includes, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHdr), mergedIncs, string(mergedBody))
		if _, ok := erlangLex(string(assembled)); ok {
			if _, valid := validateErlangMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasUnsupported || o.hasUnsupported || t.hasUnsupported ||
		b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl ||
		b.hasDupExport || o.hasDupExport || t.hasDupExport {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, erlangMergeExportDecl)
	if !ok {
		return nil, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHdr), mergedIncs, scriptJoinDecls(mergedDecls, sep), string(mergedFoot))
	reParsed, ok := parseErlangFile(string(assembled))
	if !ok || reParsed.hasDupExport || reParsed.hasDupDecl {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateErlangMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "erlang: merged output is not valid UTF-8 text", false
	}
	if _, ok := erlangLex(bStr); !ok {
		return "", true
	}
	if _, ok := erlangLex(mStr); !ok {
		return "erlang: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseErlangFile(bStr)
	if !bOK || bParsed.hasCondMacro {
		return "", true
	}
	mParsed, mOK := parseErlangFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseErlangFile(oStr)
			_, tOK := parseErlangFile(tStr)
			if oOK && tOK {
				return "erlang: merged output failed structural parse", false
			}
		}
		return "", true
	}
	if mParsed.hasCondMacro {
		return "", true
	}
	if mParsed.hasDupExport && !bParsed.hasDupExport {
		return "erlang: duplicate function export in -export([...])", false
	}
	countErl := func(f *erlangParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			for _, sym := range d.symbols {
				c[sym]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countErl(bParsed), countErl(mParsed)); found {
		return fmt.Sprintf("erlang: duplicate definition %q", dup), false
	}
	return "", true
}

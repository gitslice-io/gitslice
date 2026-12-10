package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 3. Lua (.lua)
// ===========================================================================

type luaTokKind int

const (
	luaTokIdent luaTokKind = iota
	luaTokNumber
	luaTokString
	luaTokPunct
	luaTokNewline
)

type luaToken struct {
	kind       luaTokKind
	val        string
	start      int
	end        int
	line       int
	depth      int
	blockDepth int
	opensBlock bool
	closesBlk  bool
}

func luaTryLongBracket(src string, pos int) (eqCount int, bodyStart int, ok bool) {
	if pos >= len(src) || src[pos] != '[' {
		return 0, 0, false
	}
	p := pos + 1
	for p < len(src) && src[p] == '=' {
		p++
	}
	if p < len(src) && src[p] == '[' {
		return p - pos - 1, p + 1, true
	}
	return 0, 0, false
}

func luaScanLongBracket(src string, bodyStart, line, eqCount int) (int, int, bool) {
	closeSeq := "]" + strings.Repeat("=", eqCount) + "]"
	idx := strings.Index(src[bodyStart:], closeSeq)
	if idx < 0 {
		return 0, 0, false
	}
	endPos := bodyStart + idx + len(closeSeq)
	line += strings.Count(src[bodyStart:endPos], "\n")
	return endPos, line, true
}

func luaLex(src string) ([]luaToken, bool) {
	var toks []luaToken
	var delimStack []byte
	var blkStack []string // "function", "if", "for_wait_do", "for", "while_wait_do", "while", "do", "repeat"
	pos := 0
	line := 0

	// Optional shebang on line 1.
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
			toks = append(toks, luaToken{
				kind:       luaTokNewline,
				val:        "\n",
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			pos++
			line++
			continue
		}

		// Comments: --[[ ... ]] or -- ...
		if ch == '-' && pos+1 < len(src) && src[pos+1] == '-' {
			pos += 2
			if eq, bodyStart, ok := luaTryLongBracket(src, pos); ok {
				np, nl, ok := luaScanLongBracket(src, bodyStart, line, eq)
				if !ok {
					return nil, false
				}
				pos = np
				line = nl
				continue
			}
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Long-bracket string [[...]] or [=[...]=]
		if ch == '[' {
			if eq, bodyStart, ok := luaTryLongBracket(src, pos); ok {
				start := pos
				startLine := line
				np, nl, ok := luaScanLongBracket(src, bodyStart, line, eq)
				if !ok {
					return nil, false
				}
				toks = append(toks, luaToken{
					kind:       luaTokString,
					val:        src[start:np],
					start:      start,
					end:        np,
					line:       startLine,
					depth:      len(delimStack),
					blockDepth: len(blkStack),
				})
				pos = np
				line = nl
				continue
			}
		}

		// Quoted strings
		if ch == '"' || ch == '\'' {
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
					return nil, false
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
			toks = append(toks, luaToken{
				kind:       luaTokString,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       startLine,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			continue
		}

		// Delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, luaToken{
				kind:       luaTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, luaToken{
				kind:       luaTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			pos++
			continue
		}

		// Number
		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, luaToken{
				kind:       luaTokNumber,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			continue
		}

		// Identifier / keyword
		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && scriptIsIdentPart(src[pos]) {
				pos++
			}
			val := src[start:pos]
			curBlk := len(blkStack)
			opens := false
			closes := false
			switch val {
			case "function", "if":
				blkStack = append(blkStack, val)
				opens = true
			case "for":
				blkStack = append(blkStack, "for_wait_do")
				opens = true
			case "while":
				blkStack = append(blkStack, "while_wait_do")
				opens = true
			case "do":
				if len(blkStack) > 0 && (blkStack[len(blkStack)-1] == "for_wait_do" || blkStack[len(blkStack)-1] == "while_wait_do") {
					blkStack[len(blkStack)-1] = strings.TrimSuffix(blkStack[len(blkStack)-1], "_wait_do")
				} else {
					blkStack = append(blkStack, "do")
					opens = true
				}
			case "repeat":
				blkStack = append(blkStack, "repeat")
				opens = true
			case "until":
				if len(blkStack) == 0 || blkStack[len(blkStack)-1] != "repeat" {
					return nil, false
				}
				blkStack = blkStack[:len(blkStack)-1]
				curBlk = len(blkStack)
				closes = true
			case "end":
				if len(blkStack) == 0 || blkStack[len(blkStack)-1] == "repeat" ||
					blkStack[len(blkStack)-1] == "for_wait_do" || blkStack[len(blkStack)-1] == "while_wait_do" {
					return nil, false
				}
				blkStack = blkStack[:len(blkStack)-1]
				curBlk = len(blkStack)
				closes = true
			}
			toks = append(toks, luaToken{
				kind:       luaTokIdent,
				val:        val,
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: curBlk,
				opensBlock: opens,
				closesBlk:  closes,
			})
			continue
		}

		// Punctuation
		pStart := pos
		pVal := luaScanPunct(src, &pos)
		toks = append(toks, luaToken{
			kind:       luaTokPunct,
			val:        pVal,
			start:      pStart,
			end:        pos,
			line:       line,
			depth:      len(delimStack),
			blockDepth: len(blkStack),
		})
	}

	if len(delimStack) > 0 || len(blkStack) > 0 {
		return nil, false
	}
	return toks, true
}

func luaScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{"...", "==", "~=", "<=", ">=", "//", "<<", ">>", "::", ".."} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

type luaParsedFile struct {
	src           string
	header        string
	reqRaw        string
	reqs          []systemsDecl
	bodyOffset    int
	decls         []systemsDecl
	footer        string
	hasImperative bool
	hasFloating   bool
	hasDupReq     bool
	hasDupDecl    bool
}

func luaIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "--")
}

func parseLuaFile(src string) (*luaParsedFile, bool) {
	toks, ok := luaLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &luaParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]luaToken, len(lines))
	for _, tk := range toks {
		if tk.kind == luaTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	headerEndLine := 0
	if strings.HasPrefix(lines[0].text, "#!") {
		headerEndLine = 1
		res.header = src[:lines[0].end]
	}

	// Contiguous leading `local X = require(...)` / `local X = require "..."` / `require(...)` block.
	reqStartLine := -1
	reqEndLine := headerEndLine
	seenReqs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		lt := lineToks[scanLine]
		if len(lt) == 0 {
			scanLine++
			continue
		}
		reqKey, reqSym, isReq := luaMatchRequireLine(lt)
		if isReq {
			minLine := headerEndLine
			if reqStartLine >= 0 {
				minLine = reqEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if reqStartLine < 0 {
				reqStartLine = attachStart
			}
			if _, dup := seenReqs[reqKey]; dup {
				res.hasDupReq = true
			}
			seenReqs[reqKey] = struct{}{}
			raw := src[lines[attachStart].start:lines[scanLine].end]
			var syms []string
			if reqSym != "" {
				syms = []string{reqSym}
			}
			res.reqs = append(res.reqs, systemsDecl{
				key:     reqKey,
				symbols: syms,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[scanLine].end,
			})
			reqEndLine = scanLine + 1
			scanLine++
			continue
		}
		break
	}
	if reqStartLine >= 0 {
		res.reqRaw = src[lines[reqStartLine].start:lines[reqEndLine-1].end]
		if reqStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[reqStartLine].start]) != "" {
			res.header = src[:lines[reqStartLine].start]
			res.hasFloating = false
		}
		res.bodyOffset = lines[reqEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Top-level declarations: `function ... end`, `local function ... end`,
	// optional module table `local M = {}` and trailing `return M`.
	seenKeys := map[string]struct{}{}
	minLine := reqEndLine
	i := reqEndLine
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		if lt[0].blockDepth != 0 || lt[0].depth != 0 {
			return nil, false
		}

		// `function name(...) ... end` or `local function name(...) ... end`
		isLocalFn := len(lt) >= 3 && lt[0].val == "local" && lt[1].val == "function"
		isGlobalFn := len(lt) >= 2 && lt[0].val == "function"
		if isLocalFn || isGlobalFn {
			nameIdx := 1
			if isLocalFn {
				nameIdx = 2
			}
			fnName, ok := luaParseFuncName(lt, nameIdx)
			if !ok {
				return nil, false
			}
			endIdx, ok := luaFindBlockEndLine(lineToks, i, len(lines), 0)
			if !ok {
				return nil, false
			}
			key := "fn:" + fnName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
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

		// Module table idiom: `local M = {}`
		if len(lt) == 5 && lt[0].val == "local" && lt[1].kind == luaTokIdent && lt[2].val == "=" && lt[3].val == "{" && lt[4].val == "}" {
			key := "local:" + lt[1].val
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[i].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = i + 1
			i++
			continue
		}

		// Trailing `return M`
		if len(lt) == 2 && lt[0].val == "return" && lt[1].kind == luaTokIdent {
			key := "return"
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[i].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = i + 1
			i++
			continue
		}

		res.hasImperative = true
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

func luaMatchRequireLine(lt []luaToken) (key, sym string, ok bool) {
	if len(lt) < 2 || lt[0].blockDepth != 0 || lt[0].depth != 0 {
		return "", "", false
	}
	// `local X = require("mod")` or `local X = require "mod"`
	if len(lt) >= 5 && lt[0].val == "local" && lt[1].kind == luaTokIdent && lt[2].val == "=" && lt[3].val == "require" {
		if len(lt) == 5 && lt[4].kind == luaTokString {
			return "req:" + lt[1].val + "=" + strings.Trim(lt[4].val, `"'`), "local:" + lt[1].val, true
		}
		if len(lt) == 7 && lt[4].val == "(" && lt[5].kind == luaTokString && lt[6].val == ")" {
			return "req:" + lt[1].val + "=" + strings.Trim(lt[5].val, `"'`), "local:" + lt[1].val, true
		}
	}
	// `require("mod")` or `require "mod"`
	if lt[0].val == "require" {
		if len(lt) == 2 && lt[1].kind == luaTokString {
			return "req:" + strings.Trim(lt[1].val, `"'`), "", true
		}
		if len(lt) == 4 && lt[1].val == "(" && lt[2].kind == luaTokString && lt[3].val == ")" {
			return "req:" + strings.Trim(lt[2].val, `"'`), "", true
		}
	}
	return "", "", false
}

func luaParseFuncName(lt []luaToken, startIdx int) (string, bool) {
	if startIdx >= len(lt) || lt[startIdx].kind != luaTokIdent {
		return "", false
	}
	var name strings.Builder
	name.WriteString(lt[startIdx].val)
	k := startIdx + 1
	for k+1 < len(lt) && (lt[k].val == "." || lt[k].val == ":") && lt[k+1].kind == luaTokIdent {
		name.WriteString(lt[k].val)
		name.WriteString(lt[k+1].val)
		k += 2
	}
	return name.String(), true
}

func luaFindBlockEndLine(lineToks [][]luaToken, startLine, endLine, baseBlk int) (int, bool) {
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.closesBlk && tk.blockDepth == baseBlk {
				return j, true
			}
		}
	}
	return -1, false
}

func mergeLuaAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseLuaFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseLuaFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseLuaFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasDupReq || o.hasDupReq || t.hasDupReq {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedReqs, ok := scriptMergeDirectiveItems(b.reqRaw, o.reqRaw, t.reqRaw, b.reqs, o.reqs, t.reqs, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHeader), mergedReqs, string(mergedBody))
		if _, ok := luaLex(string(assembled)); ok {
			if _, valid := validateLuaMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloating || o.hasFloating || t.hasFloating ||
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
	assembled := scriptAssembleSections(string(mergedHeader), mergedReqs, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseLuaFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateLuaMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "lua: merged output is not valid UTF-8 text", false
	}
	if _, ok := luaLex(bStr); !ok {
		return "", true
	}
	if _, ok := luaLex(mStr); !ok {
		return "lua: merged output has syntax or unbalanced end/delimiter error", false
	}
	bParsed, bOK := parseLuaFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseLuaFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseLuaFile(oStr)
			_, tOK := parseLuaFile(tStr)
			if oOK && tOK {
				return "lua: merged output failed structural parse", false
			}
		}
		return "", true
	}
	countLua := func(f *luaParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			if strings.HasPrefix(d.key, "fn:") {
				c[d.key]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countLua(bParsed), countLua(mParsed)); found {
		return fmt.Sprintf("lua: duplicate function %q", dup), false
	}
	return "", true
}

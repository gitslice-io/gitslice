package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 6. MATLAB (.m)
// ===========================================================================

type matlabTokKind int

const (
	matlabTokIdent matlabTokKind = iota
	matlabTokNumber
	matlabTokString
	matlabTokPunct
	matlabTokNewline
)

type matlabToken struct {
	kind       matlabTokKind
	val        string
	start      int
	end        int
	line       int
	afterDot   bool
	depth      int
	blockDepth int
	opensBlock bool
	closesBlk  bool
}

func matlabLex(src string) ([]matlabToken, bool) {
	var toks []matlabToken
	var delimStack []byte
	blockDepth := 0
	pos := 0
	line := 0
	atLineStart := true
	var prevTok *matlabToken

	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '\n' {
			toks = append(toks, matlabToken{
				kind:       matlabTokNewline,
				val:        "\n",
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos++
			line++
			atLineStart = true
			continue
		}

		// Block comment %{ ... %} alone on line
		if atLineStart && ch == '%' && pos+1 < len(src) && src[pos+1] == '{' {
			nl := strings.IndexByte(src[pos:], '\n')
			rest := ""
			if nl < 0 {
				rest = src[pos+2:]
			} else {
				rest = src[pos+2 : pos+nl]
			}
			if strings.TrimSpace(rest) == "" {
				if nl < 0 {
					return nil, false
				}
				pos += nl + 1
				line++
				blkCmtDepth := 1
				for pos < len(src) && blkCmtDepth > 0 {
					nl2 := strings.IndexByte(src[pos:], '\n')
					var seg string
					if nl2 < 0 {
						seg = src[pos:]
						pos = len(src)
					} else {
						seg = src[pos : pos+nl2]
						pos += nl2 + 1
						line++
					}
					tr := strings.TrimSpace(seg)
					if tr == "%{" {
						blkCmtDepth++
					} else if tr == "%}" {
						blkCmtDepth--
					}
				}
				if blkCmtDepth != 0 {
					return nil, false
				}
				atLineStart = true
				continue
			}
		}

		// Single-line comment %
		if ch == '%' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Line continuation `...`
		if ch == '.' && pos+2 < len(src) && src[pos+1] == '.' && src[pos+2] == '.' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			if pos < len(src) && src[pos] == '\n' {
				pos++
				line++
			}
			continue
		}

		atLineStart = false

		// Double-quoted string "..." (escaped as "")
		if ch == '"' {
			start := pos
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\n' {
					return nil, false
				}
				if src[pos] == '"' {
					if pos+1 < len(src) && src[pos+1] == '"' {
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
				return nil, false
			}
			toks = append(toks, matlabToken{kind: matlabTokString, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Single quote: transpose operator vs char vector '...'
		if ch == '\'' {
			isTranspose := prevTok != nil && (prevTok.kind == matlabTokIdent || prevTok.kind == matlabTokNumber ||
				(prevTok.kind == matlabTokPunct && (prevTok.val == ")" || prevTok.val == "]" || prevTok.val == "}" || prevTok.val == "." || prevTok.val == "'")))
			if isTranspose {
				toks = append(toks, matlabToken{kind: matlabTokPunct, val: "'", start: pos, end: pos + 1, line: line, depth: len(delimStack), blockDepth: blockDepth})
				prevTok = &toks[len(toks)-1]
				pos++
				continue
			}
			start := pos
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\n' {
					return nil, false
				}
				if src[pos] == '\'' {
					if pos+1 < len(src) && src[pos+1] == '\'' {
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
				return nil, false
			}
			toks = append(toks, matlabToken{kind: matlabTokString, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			continue
		}

		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, matlabToken{kind: matlabTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack), blockDepth: blockDepth})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			prevTok = &toks[len(toks)-1]
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, matlabToken{kind: matlabTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			pos++
			continue
		}

		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, matlabToken{kind: matlabTokNumber, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			continue
		}

		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && scriptIsIdentPart(src[pos]) {
				pos++
			}
			val := src[start:pos]
			afterDot := prevTok != nil && prevTok.kind == matlabTokPunct && prevTok.val == "."
			opens := false
			closes := false
			curBlk := blockDepth
			if !afterDot && len(delimStack) == 0 {
				switch val {
				case "function", "classdef", "properties", "methods", "events", "enumeration",
					"if", "for", "parfor", "while", "switch", "try", "spmd":
					// Only treat properties/methods/events/enumeration as block openers when at start of statement inside classdef (blockDepth >= 1).
					if (val == "properties" || val == "methods" || val == "events" || val == "enumeration") &&
						(blockDepth == 0 || (prevTok != nil && prevTok.kind != matlabTokNewline && prevTok.val != ";")) {
						// Variable or function call named properties/methods
					} else {
						opens = true
						blockDepth++
					}
				case "end":
					if blockDepth <= 0 {
						return nil, false
					}
					closes = true
					blockDepth--
					curBlk = blockDepth
				}
			}
			toks = append(toks, matlabToken{
				kind:       matlabTokIdent,
				val:        val,
				start:      start,
				end:        pos,
				line:       line,
				afterDot:   afterDot,
				depth:      len(delimStack),
				blockDepth: curBlk,
				opensBlock: opens,
				closesBlk:  closes,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Punctuation (reject Objective-C `@interface` / `#import` cleanly via lexer or parser)
		pStart := pos
		pos++
		toks = append(toks, matlabToken{kind: matlabTokPunct, val: src[pStart:pos], start: pStart, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
		prevTok = &toks[len(toks)-1]
	}

	if len(delimStack) > 0 || blockDepth != 0 {
		return nil, false
	}
	return toks, true
}

type matlabContainerMeta struct {
	kind           string // "classdef", "methods", "properties"
	headerLine     string
	headerNorm     string
	endLineText    string
	src            string
	relHeaderStart int
	relBodyStart   int
	relEndStart    int
}

type matlabParsedFile struct {
	src        string
	decls      []systemsDecl
	imperative []string
	footer     string
	hasFloat   bool
	hasDupDecl bool
}

func matlabIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "%")
}

func matlabFindBlockEndLine(lineToks [][]matlabToken, startLine, endLine, baseBlk int) (int, bool) {
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.closesBlk && tk.blockDepth == baseBlk {
				return j, true
			}
		}
	}
	return -1, false
}

func matlabParseFunctionName(lt []matlabToken) (string, bool) {
	// `function y = foo(x)`, `function [a, b] = foo(x)`, `function foo(x)`, `function foo`
	eqIdx := -1
	for k := 1; k < len(lt); k++ {
		if lt[k].depth == 0 && lt[k].kind == matlabTokPunct && lt[k].val == "=" {
			eqIdx = k
			break
		}
	}
	nameIdx := 1
	if eqIdx > 0 {
		nameIdx = eqIdx + 1
	}
	if nameIdx >= len(lt) || lt[nameIdx].kind != matlabTokIdent {
		return "", false
	}
	name := lt[nameIdx].val
	// Support `get.prop` / `set.prop`
	if nameIdx+2 < len(lt) && lt[nameIdx+1].val == "." && lt[nameIdx+2].kind == matlabTokIdent {
		name += "." + lt[nameIdx+2].val
	}
	return name, true
}

func matlabParseClassName(lt []matlabToken) (string, bool) {
	// `classdef Name` or `classdef (Sealed) Name < handle`
	k := 1
	if k < len(lt) && lt[k].val == "(" {
		for k < len(lt) && !(lt[k].val == ")" && lt[k].depth == 0) {
			k++
		}
		k++
	}
	if k >= len(lt) || lt[k].kind != matlabTokIdent {
		return "", false
	}
	return lt[k].val, true
}

func parseMatlabFile(src string) (*matlabParsedFile, bool) {
	toks, ok := matlabLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &matlabParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]matlabToken, len(lines))
	for _, tk := range toks {
		if tk.kind == matlabTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	seenKeys := map[string]struct{}{}
	minLine := 0
	impIdx := 0
	i := 0
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		first := lt[0]
		if first.blockDepth != 0 || first.depth != 0 {
			return nil, false
		}
		if first.kind == matlabTokIdent && first.val == "classdef" {
			endIdx, ok := matlabFindBlockEndLine(lineToks, i, len(lines), 0)
			if !ok {
				return nil, false
			}
			clsName, ok := matlabParseClassName(lt)
			if !ok {
				return nil, false
			}
			key := "classdef:" + clsName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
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
				meta: matlabContainerMeta{
					kind:           "classdef",
					headerLine:     strings.TrimRight(lines[i].text, " \t"),
					headerNorm:     scriptNormSpaces(lines[i].text),
					endLineText:    strings.TrimRight(lines[endIdx].text, " \t"),
					src:            declSrc,
					relHeaderStart: lines[i].start - declStart,
					relBodyStart:   lines[i].end - declStart,
					relEndStart:    lines[endIdx].start - declStart,
				},
			})
			minLine = endIdx + 1
			i = endIdx + 1
			continue
		}
		if first.kind == matlabTokIdent && first.val == "function" {
			endIdx, ok := matlabFindBlockEndLine(lineToks, i, len(lines), 0)
			if !ok {
				return nil, false
			}
			fnName, ok := matlabParseFunctionName(lt)
			if !ok {
				return nil, false
			}
			key := "fn:" + fnName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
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

		// Top-level imperative statement (script-style .m file).
		endIdx := i
		if first.opensBlock {
			var found bool
			endIdx, found = matlabFindBlockEndLine(lineToks, i, len(lines), 0)
			if !found {
				return nil, false
			}
		} else {
			for endIdx < len(lines) {
				le := lineToks[endIdx]
				if len(le) == 0 {
					endIdx++
					continue
				}
				last := le[len(le)-1]
				br := last.depth
				if last.kind == matlabTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
					br++
				}
				if br == 0 && last.blockDepth == 0 {
					break
				}
				endIdx++
			}
			if endIdx >= len(lines) {
				return nil, false
			}
		}
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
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

func parseMatlabClassdefBody(body string) (decls []systemsDecl, footer string, hasFloat, hasDup, ok bool) {
	// Wrap body in synthetic classdef so properties/methods/events/enumeration open blocks.
	wrapped := "classdef _\n" + body + "end\n"
	toks, ok := matlabLex(wrapped)
	if !ok {
		return nil, "", false, false, false
	}
	lines := scriptSplitLines(body)
	lineToks := make([][]matlabToken, len(lines))
	for _, tk := range toks {
		if tk.kind == matlabTokNewline {
			continue
		}
		ln := tk.line - 1
		if ln < 0 || ln >= len(lines) {
			continue
		}
		lineToks[ln] = append(lineToks[ln], tk)
	}
	seenKeys := map[string]struct{}{}
	minLine := 0
	i := 0
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		first := lt[0]
		if first.kind != matlabTokIdent || (first.val != "properties" && first.val != "methods" && first.val != "events" && first.val != "enumeration") {
			return nil, "", false, false, false
		}
		endIdx, ok := matlabFindBlockEndLine(lineToks, i, len(lines), 1)
		if !ok {
			return nil, "", false, false, false
		}
		hdrNorm := scriptNormSpaces(lines[i].text)
		key := "sec:" + hdrNorm
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
		if floating {
			hasFloat = true
		}
		if _, dup := seenKeys[key]; dup {
			hasDup = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := body[declStart:declEnd]
		var meta any
		if first.val == "methods" || first.val == "properties" {
			meta = matlabContainerMeta{
				kind:           first.val,
				headerLine:     strings.TrimRight(lines[i].text, " \t"),
				headerNorm:     hdrNorm,
				endLineText:    strings.TrimRight(lines[endIdx].text, " \t"),
				src:            declSrc,
				relHeaderStart: lines[i].start - declStart,
				relBodyStart:   lines[i].end - declStart,
				relEndStart:    lines[endIdx].start - declStart,
			}
		}
		decls = append(decls, systemsDecl{
			key:     key,
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
			meta:    meta,
		})
		minLine = endIdx + 1
		i = endIdx + 1
	}
	if minLine < len(lines) {
		tail := body[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			footer = tail
		}
	}
	return decls, footer, hasFloat, hasDup, true
}

func parseMatlabPropertiesBody(body string) (decls []systemsDecl, footer string, hasFloat, hasDup, ok bool) {
	toks, ok := matlabLex(body)
	if !ok {
		return nil, "", false, false, false
	}
	lines := scriptSplitLines(body)
	lineToks := make([][]matlabToken, len(lines))
	for _, tk := range toks {
		if tk.kind == matlabTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}
	seenKeys := map[string]struct{}{}
	minLine := 0
	for i := 0; i < len(lines); i++ {
		lt := lineToks[i]
		if len(lt) == 0 {
			continue
		}
		if lt[0].kind != matlabTokIdent || lt[0].depth != 0 {
			return nil, "", false, false, false
		}
		endIdx := i
		for endIdx < len(lines) {
			le := lineToks[endIdx]
			if len(le) > 0 && le[len(le)-1].depth == 0 {
				break
			}
			endIdx++
		}
		if endIdx >= len(lines) {
			return nil, "", false, false, false
		}
		key := "prop:" + lt[0].val
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
		if floating {
			hasFloat = true
		}
		if _, dup := seenKeys[key]; dup {
			hasDup = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := body[declStart:declEnd]
		decls = append(decls, systemsDecl{
			key:     key,
			symbols: []string{key},
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endIdx + 1
		i = endIdx
	}
	if minLine < len(lines) {
		tail := body[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			footer = tail
		}
	}
	return decls, footer, hasFloat, hasDup, true
}

func matlabMergeContainer(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(matlabContainerMeta)
	om, ok2 := o.meta.(matlabContainerMeta)
	tm, ok3 := t.meta.(matlabContainerMeta)
	if !ok1 || !ok2 || !ok3 || bm.kind != om.kind || bm.kind != tm.kind {
		return systemsDecl{}, false
	}
	if bm.headerNorm != om.headerNorm || bm.headerNorm != tm.headerNorm {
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

	var bInner, oInner, tInner []systemsDecl
	var bFoot, oFoot, tFoot string
	var cb func(b, o, t systemsDecl) (systemsDecl, bool)

	switch bm.kind {
	case "classdef":
		var f1, f2, f3, d1, d2, d3, ok1, ok2, ok3 bool
		bInner, bFoot, f1, d1, ok1 = parseMatlabClassdefBody(bBody)
		oInner, oFoot, f2, d2, ok2 = parseMatlabClassdefBody(oBody)
		tInner, tFoot, f3, d3, ok3 = parseMatlabClassdefBody(tBody)
		if !ok1 || !ok2 || !ok3 || f1 || f2 || f3 || d1 || d2 || d3 {
			return systemsDecl{}, false
		}
		cb = matlabMergeContainer
	case "methods":
		bf, ok1 := parseMatlabFile(bBody)
		of, ok2 := parseMatlabFile(oBody)
		tf, ok3 := parseMatlabFile(tBody)
		if !ok1 || !ok2 || !ok3 || bf.hasFloat || of.hasFloat || tf.hasFloat ||
			bf.hasDupDecl || of.hasDupDecl || tf.hasDupDecl ||
			len(bf.imperative) > 0 || len(of.imperative) > 0 || len(tf.imperative) > 0 {
			return systemsDecl{}, false
		}
		bInner, oInner, tInner = bf.decls, of.decls, tf.decls
		bFoot, oFoot, tFoot = bf.footer, of.footer, tf.footer
	case "properties":
		var f1, f2, f3, d1, d2, d3, ok1, ok2, ok3 bool
		bInner, bFoot, f1, d1, ok1 = parseMatlabPropertiesBody(bBody)
		oInner, oFoot, f2, d2, ok2 = parseMatlabPropertiesBody(oBody)
		tInner, tFoot, f3, d3, ok3 = parseMatlabPropertiesBody(tBody)
		if !ok1 || !ok2 || !ok3 || f1 || f2 || f3 || d1 || d2 || d3 {
			return systemsDecl{}, false
		}
	default:
		return systemsDecl{}, false
	}

	mergedInner, ok := mergeSystemsDecls(bInner, oInner, tInner, cb)
	if !ok {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bFoot), []byte(oFoot), []byte(tFoot), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}
	sep := scriptDetectDeclSep(bBody, bInner)
	var buf strings.Builder
	buf.Write(mergedLead)
	buf.WriteString(bm.headerLine)
	buf.WriteByte('\n')
	if len(mergedInner) > 0 {
		buf.WriteString(scriptJoinDecls(mergedInner, sep))
	}
	if strings.TrimSpace(string(mergedFoot)) != "" {
		buf.WriteString(strings.TrimRight(string(mergedFoot), "\n"))
		buf.WriteByte('\n')
	}
	buf.WriteString(bm.endLineText)
	buf.WriteByte('\n')
	outSrc := buf.String()
	return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeMatlabAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseMatlabFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseMatlabFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseMatlabFile(tStr)
	if !ok {
		return nil, false
	}
	// Fail safe on script-style .m files when top-level imperative statements changed.
	if !stringSlicesEqual(b.imperative, o.imperative) || !stringSlicesEqual(b.imperative, t.imperative) {
		return nil, false
	}
	if b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, matlabMergeContainer)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseMatlabFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateMatlabMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "matlab: merged output is not valid UTF-8 text", false
	}
	if _, ok := matlabLex(bStr); !ok {
		return "", true
	}
	if _, ok := matlabLex(mStr); !ok {
		return "matlab: merged output has syntax or unbalanced end/delimiter error", false
	}
	bParsed, bOK := parseMatlabFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseMatlabFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseMatlabFile(oStr)
			_, tOK := parseMatlabFile(tStr)
			if oOK && tOK {
				return "matlab: merged output failed structural parse", false
			}
		}
		return "", true
	}
	bCounts := collectMatlabDeclCounts(bParsed.decls)
	mCounts := collectMatlabDeclCounts(mParsed.decls)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("matlab: duplicate definition %q", dup), false
	}
	return "", true
}

func collectMatlabDeclCounts(decls []systemsDecl) map[string]int {
	counts := map[string]int{}
	for _, d := range decls {
		if strings.HasPrefix(d.key, "fn:") || strings.HasPrefix(d.key, "classdef:") {
			counts[d.key]++
		}
		if cm, ok := d.meta.(matlabContainerMeta); ok && cm.kind == "classdef" && cm.relEndStart > cm.relBodyStart {
			if secs, _, _, _, ok := parseMatlabClassdefBody(cm.src[cm.relBodyStart:cm.relEndStart]); ok {
				for _, sec := range secs {
					if sm, ok := sec.meta.(matlabContainerMeta); ok && sm.kind == "methods" && sm.relEndStart > sm.relBodyStart {
						if mf, ok := parseMatlabFile(sm.src[sm.relBodyStart:sm.relEndStart]); ok {
							for _, m := range mf.decls {
								if strings.HasPrefix(m.key, "fn:") {
									counts[d.key+"::"+m.key]++
								}
							}
						}
					}
					if sm, ok := sec.meta.(matlabContainerMeta); ok && sm.kind == "properties" && sm.relEndStart > sm.relBodyStart {
						if props, _, _, _, ok := parseMatlabPropertiesBody(sm.src[sm.relBodyStart:sm.relEndStart]); ok {
							for _, p := range props {
								counts[d.key+"::"+p.key]++
							}
						}
					}
				}
			}
		}
	}
	return counts
}

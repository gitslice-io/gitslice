package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 2. Elixir (.ex, .exs)
// ===========================================================================

type elixirTokKind int

const (
	elixirTokIdent elixirTokKind = iota
	elixirTokNumber
	elixirTokString
	elixirTokAtom
	elixirTokPunct
	elixirTokNewline
)

type elixirToken struct {
	kind       elixirTokKind
	val        string
	start      int
	end        int
	line       int
	isKwKey    bool // e.g. `do:`
	afterDot   bool
	depth      int
	blockDepth int
	opensBlock bool
	closesBlk  bool
}

func elixirLex(src string) ([]elixirToken, bool) {
	var toks []elixirToken
	var delimStack []byte
	blockDepth := 0
	pos := 0
	line := 0
	var prevTok *elixirToken

	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '\n' {
			toks = append(toks, elixirToken{
				kind:       elixirTokNewline,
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
			continue
		}
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Character codepoint ?x or ?\x
		if ch == '?' && pos+1 < len(src) && src[pos+1] != ' ' && src[pos+1] != '\t' && src[pos+1] != '\n' {
			start := pos
			pos++
			if src[pos] == '\\' && pos+1 < len(src) {
				pos += 2
			} else {
				pos++
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokNumber,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Sigils: ~r/foo/i, ~s(bar), ~S"""..."""
		if ch == '~' && pos+2 < len(src) && ((src[pos+1] >= 'a' && src[pos+1] <= 'z') || (src[pos+1] >= 'A' && src[pos+1] <= 'Z')) {
			if np, nl, ok := elixirScanSigil(src, pos, line); ok {
				toks = append(toks, elixirToken{
					kind:       elixirTokString,
					val:        src[pos:np],
					start:      pos,
					end:        np,
					line:       line,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				pos = np
				line = nl
				continue
			}
			return nil, false
		}

		// Triple-quoted strings / charlists
		if (ch == '"' || ch == '\'') && pos+2 < len(src) && src[pos+1] == ch && src[pos+2] == ch {
			start := pos
			startLine := line
			np, nl, ok := elixirScanTripleString(src, pos, line, ch)
			if !ok {
				return nil, false
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokString,
				val:        src[start:np],
				start:      start,
				end:        np,
				line:       startLine,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos = np
			line = nl
			continue
		}

		// Regular strings / charlists
		if ch == '"' || ch == '\'' {
			start := pos
			startLine := line
			np, nl, ok := rubyScanString(src, pos, line, ch)
			if !ok {
				return nil, false
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokString,
				val:        src[start:np],
				start:      start,
				end:        np,
				line:       startLine,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos = np
			line = nl
			continue
		}

		// Atoms :ident, :"..."
		if ch == ':' && pos+1 < len(src) && src[pos+1] != ':' && src[pos+1] != ' ' && src[pos+1] != '\t' && src[pos+1] != '\n' {
			start := pos
			startLine := line
			if src[pos+1] == '"' || src[pos+1] == '\'' {
				np, nl, ok := rubyScanString(src, pos+1, line, src[pos+1])
				if !ok {
					return nil, false
				}
				toks = append(toks, elixirToken{
					kind:       elixirTokAtom,
					val:        src[start:np],
					start:      start,
					end:        np,
					line:       startLine,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				pos = np
				line = nl
				continue
			}
			if scriptIsIdentStart(src[pos+1]) {
				pos++
				for pos < len(src) && (scriptIsIdentPart(src[pos]) || src[pos] == '@' || src[pos] == '.') {
					pos++
				}
				if pos < len(src) && (src[pos] == '?' || src[pos] == '!') {
					pos++
				}
				toks = append(toks, elixirToken{
					kind:       elixirTokAtom,
					val:        src[start:pos],
					start:      start,
					end:        pos,
					line:       line,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				continue
			}
		}

		// Delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, elixirToken{
				kind:       elixirTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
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
			toks = append(toks, elixirToken{
				kind:       elixirTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos++
			continue
		}

		// Number
		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, elixirToken{
				kind:       elixirTokNumber,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Identifier / keyword
		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && scriptIsIdentPart(src[pos]) {
				pos++
			}
			if pos < len(src) && (src[pos] == '?' || src[pos] == '!') {
				pos++
			}
			val := src[start:pos]
			isKwKey := pos < len(src) && src[pos] == ':' && (pos+1 >= len(src) || src[pos+1] != ':')
			afterDot := prevTok != nil && prevTok.kind == elixirTokPunct && prevTok.val == "."

			opens := false
			closes := false
			curBlk := blockDepth
			if !isKwKey && !afterDot {
				switch val {
				case "do", "fn":
					opens = true
					blockDepth++
				case "end":
					if blockDepth <= 0 {
						return nil, false
					}
					closes = true
					blockDepth--
					curBlk = blockDepth
				}
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokIdent,
				val:        val,
				start:      start,
				end:        pos,
				line:       line,
				isKwKey:    isKwKey,
				afterDot:   afterDot,
				depth:      len(delimStack),
				blockDepth: curBlk,
				opensBlock: opens,
				closesBlk:  closes,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Punctuation
		pStart := pos
		pVal := elixirScanPunct(src, &pos)
		toks = append(toks, elixirToken{
			kind:       elixirTokPunct,
			val:        pVal,
			start:      pStart,
			end:        pos,
			line:       line,
			depth:      len(delimStack),
			blockDepth: blockDepth,
		})
		prevTok = &toks[len(toks)-1]
	}

	if len(delimStack) > 0 || blockDepth != 0 {
		return nil, false
	}
	return toks, true
}

func elixirScanSigil(src string, pos, line int) (int, int, bool) {
	interp := src[pos+1] >= 'a' && src[pos+1] <= 'z'
	p := pos + 2
	// Elixir 1.15+ supports multi-letter uppercase sigils ~MY...
	if !interp {
		for p < len(src) && ((src[p] >= 'A' && src[p] <= 'Z') || (src[p] >= '0' && src[p] <= '9')) {
			p++
		}
	}
	if p >= len(src) {
		return 0, 0, false
	}
	// Triple-quoted sigil
	if (src[p] == '"' || src[p] == '\'') && p+2 < len(src) && src[p+1] == src[p] && src[p+2] == src[p] {
		np, nl, ok := elixirScanTripleString(src, p, line, src[p])
		if !ok {
			return 0, 0, false
		}
		for np < len(src) && ((src[np] >= 'a' && src[np] <= 'z') || (src[np] >= 'A' && src[np] <= 'Z')) {
			np++
		}
		return np, nl, true
	}
	open := src[p]
	closeCh := scriptMatchingCloseDelim(open)
	p++
	for p < len(src) {
		ch := src[p]
		if ch == '\\' {
			p++
			if p >= len(src) {
				return 0, 0, false
			}
			if src[p] == '\n' {
				line++
			}
			p++
			continue
		}
		if interp && ch == '#' && p+1 < len(src) && src[p+1] == '{' {
			np, nl, ok := rubyScanInterp(src, p+2, line)
			if !ok {
				return 0, 0, false
			}
			p = np
			line = nl
			continue
		}
		if ch == '\n' {
			line++
			p++
			continue
		}
		if ch == closeCh {
			p++
			for p < len(src) && ((src[p] >= 'a' && src[p] <= 'z') || (src[p] >= 'A' && src[p] <= 'Z')) {
				p++
			}
			return p, line, true
		}
		p++
	}
	return 0, 0, false
}

func elixirScanTripleString(src string, pos, line int, quote byte) (int, int, bool) {
	p := pos + 3
	for p < len(src) {
		ch := src[p]
		if ch == '\\' {
			p++
			if p >= len(src) {
				return 0, 0, false
			}
			if src[p] == '\n' {
				line++
			}
			p++
			continue
		}
		if ch == '#' && p+1 < len(src) && src[p+1] == '{' {
			np, nl, ok := rubyScanInterp(src, p+2, line)
			if !ok {
				return 0, 0, false
			}
			p = np
			line = nl
			continue
		}
		if ch == '\n' {
			line++
			p++
			continue
		}
		if ch == quote && p+2 < len(src) && src[p+1] == quote && src[p+2] == quote {
			return p + 3, line, true
		}
		p++
	}
	return 0, 0, false
}

func elixirScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{
		"===", "!==", "<<<", ">>>", "~~~", "...",
		"\\\\", "|>", "->", "<-", "::", "==", "!=", "<=", ">=", "&&", "||",
		"<>", "++", "--", "<<", ">>", "=>",
	} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

type elixirModuleMeta struct {
	headerLine     string
	headerNorm     string
	endLineText    string
	src            string
	relHeaderStart int
	relBodyStart   int
	relEndStart    int
}

type elixirParsedScope struct {
	header        string
	dirRaw        string
	dirs          []systemsDecl
	bodyOffset    int
	decls         []systemsDecl
	footer        string
	hasImperative bool
	hasFloating   bool
	hasDupDir     bool
	hasDupDecl    bool
}

func elixirIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

func parseElixirScope(src string, inModule bool) (*elixirParsedScope, bool) {
	toks, ok := elixirLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &elixirParsedScope{}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]elixirToken, len(lines))
	for _, tk := range toks {
		if tk.kind == elixirTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	curLine := 0
	headerEndLine := 0

	// Optional leading @moduledoc inside module, or shebang at top level.
	for curLine < len(lines) {
		tr := strings.TrimSpace(lines[curLine].text)
		if !inModule && curLine == 0 && strings.HasPrefix(tr, "#!") {
			curLine++
			headerEndLine = curLine
			continue
		}
		if tr == "" || strings.HasPrefix(tr, "#") {
			curLine++
			continue
		}
		if inModule && len(lineToks[curLine]) >= 2 &&
			lineToks[curLine][0].val == "@" && lineToks[curLine][1].val == "moduledoc" {
			endIdx := elixirFindBalancedEndLine(lineToks, curLine, len(lines), 0)
			if endIdx < curLine {
				return nil, false
			}
			curLine = endIdx + 1
			headerEndLine = curLine
			continue
		}
		break
	}
	if headerEndLine > 0 {
		res.header = src[:lines[headerEndLine-1].end]
	}

	// Leading contiguous alias / import / require / use block.
	dirStartLine := -1
	dirEndLine := headerEndLine
	seenDirs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		lt := lineToks[scanLine]
		if len(lt) == 0 {
			scanLine++
			continue
		}
		if lt[0].kind == elixirTokIdent && !lt[0].afterDot && !lt[0].isKwKey &&
			(lt[0].val == "alias" || lt[0].val == "import" || lt[0].val == "require" || lt[0].val == "use") &&
			lt[0].blockDepth == 0 && lt[0].depth == 0 {
			endIdx := elixirFindBalancedEndLine(lineToks, scanLine, len(lines), 0)
			if endIdx < scanLine {
				return nil, false
			}
			minLine := headerEndLine
			if dirStartLine >= 0 {
				minLine = dirEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, elixirIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if dirStartLine < 0 {
				dirStartLine = attachStart
			}
			raw := src[lines[attachStart].start:lines[endIdx].end]
			stmtNorm := scriptNormSpaces(src[lines[scanLine].start:lines[endIdx].end])
			key := "dir:" + stmtNorm
			if _, dup := seenDirs[key]; dup {
				res.hasDupDir = true
			}
			seenDirs[key] = struct{}{}
			res.dirs = append(res.dirs, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[endIdx].end,
			})
			dirEndLine = endIdx + 1
			scanLine = endIdx + 1
			continue
		}
		break
	}
	if dirStartLine >= 0 {
		res.dirRaw = src[lines[dirStartLine].start:lines[dirEndLine-1].end]
		if dirStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[dirStartLine].start]) != "" {
			res.header = src[:lines[dirStartLine].start]
			res.hasFloating = false
		}
		res.bodyOffset = lines[dirEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Parse declarations from dirEndLine.
	seenKeys := map[string]struct{}{}
	minLine := dirEndLine
	i := dirEndLine
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		if lt[0].blockDepth != 0 || lt[0].depth != 0 {
			return nil, false
		}

		// Attach leading @doc / @spec / @impl / @deprecated attributes to following def*.
		attrStart := -1
		if inModule && lt[0].val == "@" && len(lt) >= 2 &&
			(lt[1].val == "doc" || lt[1].val == "spec" || lt[1].val == "impl" || lt[1].val == "deprecated") {
			attrStart = i
			j := i
			for j < len(lines) {
				lj := lineToks[j]
				if len(lj) == 0 {
					j++
					continue
				}
				if lj[0].val == "@" && len(lj) >= 2 &&
					(lj[1].val == "doc" || lj[1].val == "spec" || lj[1].val == "impl" || lj[1].val == "deprecated") {
					endA := elixirFindBalancedEndLine(lineToks, j, len(lines), 0)
					if endA < j {
						return nil, false
					}
					j = endA + 1
					continue
				}
				break
			}
			if j >= len(lines) || !elixirIsDefStart(lineToks[j]) {
				res.hasImperative = true
				return res, true
			}
			i = j
			lt = lineToks[i]
		}

		first := lt[0]
		if first.kind == elixirTokIdent && !first.afterDot && !first.isKwKey {
			// defmodule / defprotocol / defimpl
			if first.val == "defmodule" || first.val == "defprotocol" || first.val == "defimpl" {
				endIdx, ok := elixirFindBlockEndLine(lineToks, i, len(lines), 0)
				if !ok {
					return nil, false
				}
				modName, ok := elixirParseModuleName(lt)
				if !ok {
					return nil, false
				}
				key := first.val + ":" + modName
				attachAnchor := i
				if attrStart >= 0 {
					attachAnchor = attrStart
				}
				attachStart, floating := scriptAttachLeadingComments(lines, attachAnchor, minLine, elixirIsCommentLine)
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
				var meta any
				if first.val == "defmodule" {
					meta = elixirModuleMeta{
						headerLine:     strings.TrimRight(lines[i].text, " \t"),
						headerNorm:     scriptNormSpaces(lines[i].text),
						endLineText:    strings.TrimRight(lines[endIdx].text, " \t"),
						src:            declSrc,
						relHeaderStart: lines[i].start - declStart,
						relBodyStart:   lines[i].end - declStart,
						relEndStart:    lines[endIdx].start - declStart,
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
				minLine = endIdx + 1
				i = endIdx + 1
				continue
			}

			// def / defp / defmacro / defmacrop / defguard / defguardp / defdelegate
			if elixirIsDefStart(lt) {
				kindGrp, fnName, minArity, maxArity, ok := elixirParseDefSig(lineToks, i, len(lines))
				if !ok {
					return nil, false
				}
				endIdx, ok := elixirFindDefEndLine(lineToks, i, len(lines), 0)
				if !ok {
					return nil, false
				}
				key := fmt.Sprintf("%s:%s/%d", kindGrp, fnName, maxArity)
				attachAnchor := i
				if attrStart >= 0 {
					attachAnchor = attrStart
				}
				attachStart, floating := scriptAttachLeadingComments(lines, attachAnchor, minLine, elixirIsCommentLine)
				if floating {
					res.hasFloating = true
				}

				// Group contiguous clauses with the same (kindGrp, fnName, maxArity).
				if len(res.decls) > 0 && res.decls[len(res.decls)-1].key == key && attrStart < 0 {
					last := &res.decls[len(res.decls)-1]
					last.end = lines[endIdx].end
					last.src = src[last.start:last.end]
					last.normSrc = normalizeSystemsSrc(last.src)
					// Expand symbols if this clause has defaults.
					for a := minArity; a <= maxArity; a++ {
						sym := fmt.Sprintf("fn:%s/%d", fnName, a)
						if !scriptContainsStr(last.symbols, sym) {
							last.symbols = append(last.symbols, sym)
						}
					}
					minLine = endIdx + 1
					i = endIdx + 1
					continue
				}

				if _, dup := seenKeys[key]; dup {
					res.hasDupDecl = true
				}
				seenKeys[key] = struct{}{}
				var syms []string
				for a := minArity; a <= maxArity; a++ {
					syms = append(syms, fmt.Sprintf("fn:%s/%d", fnName, a))
				}
				declStart := lines[attachStart].start
				declEnd := lines[endIdx].end
				declSrc := src[declStart:declEnd]
				res.decls = append(res.decls, systemsDecl{
					key:     key,
					symbols: syms,
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
				})
				minLine = endIdx + 1
				i = endIdx + 1
				continue
			}

			// defstruct inside module
			if inModule && first.val == "defstruct" {
				endIdx := elixirFindBalancedEndLine(lineToks, i, len(lines), 0)
				if endIdx < i {
					return nil, false
				}
				key := "defstruct"
				attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, elixirIsCommentLine)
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
		}

		// Simple module attribute `@name value` (or `@type`, `@behaviour`, `@derive`, `@enforce_keys`).
		if inModule && first.val == "@" && len(lt) >= 2 && lt[1].kind == elixirTokIdent {
			endIdx := elixirFindBalancedEndLine(lineToks, i, len(lines), 0)
			if endIdx < i {
				return nil, false
			}
			attrName := lt[1].val
			key := "attr:" + attrName
			if attrName == "type" || attrName == "typep" || attrName == "opaque" || attrName == "callback" || attrName == "behaviour" || attrName == "derive" {
				key = "attr:" + attrName + ":" + scriptNormSpaces(src[lines[i].start:lines[endIdx].end])
			}
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, elixirIsCommentLine)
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
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = endIdx + 1
			i = endIdx + 1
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

func scriptContainsStr(sl []string, s string) bool {
	for _, x := range sl {
		if x == s {
			return true
		}
	}
	return false
}

func elixirIsDefStart(lt []elixirToken) bool {
	if len(lt) < 2 || lt[0].kind != elixirTokIdent || lt[0].afterDot || lt[0].isKwKey {
		return false
	}
	switch lt[0].val {
	case "def", "defp", "defmacro", "defmacrop", "defguard", "defguardp", "defdelegate":
		return true
	}
	return false
}

func elixirFindBalancedEndLine(lineToks [][]elixirToken, startLine, endLine, baseBlk int) int {
	for j := startLine; j < endLine; j++ {
		lt := lineToks[j]
		if len(lt) == 0 {
			continue
		}
		last := lt[len(lt)-1]
		d := last.blockDepth
		if last.opensBlock {
			d++
		}
		br := last.depth
		if last.kind == elixirTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
			br++
		}
		if d == baseBlk && br == 0 {
			return j
		}
	}
	return -1
}

func elixirFindBlockEndLine(lineToks [][]elixirToken, startLine, endLine, baseBlk int) (int, bool) {
	opened := false
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.opensBlock && tk.blockDepth == baseBlk {
				opened = true
			}
			if opened && tk.closesBlk && tk.blockDepth == baseBlk {
				return j, true
			}
		}
	}
	return -1, false
}

func elixirFindDefEndLine(lineToks [][]elixirToken, startLine, endLine, baseBlk int) (int, bool) {
	// Check whether this def uses `do ... end` or `, do: ...` one-liner.
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.opensBlock && tk.blockDepth == baseBlk {
				return elixirFindBlockEndLine(lineToks, startLine, endLine, baseBlk)
			}
			if tk.isKwKey && tk.val == "do" && tk.blockDepth == baseBlk {
				endIdx := elixirFindBalancedEndLine(lineToks, j, endLine, baseBlk)
				if endIdx < j {
					return -1, false
				}
				return endIdx, true
			}
		}
	}
	return -1, false
}

func elixirParseModuleName(lt []elixirToken) (string, bool) {
	if len(lt) < 2 {
		return "", false
	}
	var name strings.Builder
	for k := 1; k < len(lt); k++ {
		if lt[k].kind == elixirTokIdent && lt[k].val == "do" && !lt[k].afterDot {
			break
		}
		if lt[k].val == "," {
			break
		}
		name.WriteString(lt[k].val)
	}
	if name.Len() == 0 {
		return "", false
	}
	return name.String(), true
}

func elixirParseDefSig(lineToks [][]elixirToken, startLine, endLine int) (kindGrp, name string, minArity, maxArity int, ok bool) {
	// Collect header tokens until `do` / `do:` / `when` at depth 0.
	var hdr []elixirToken
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.depth == 0 && (tk.opensBlock || (tk.isKwKey && tk.val == "do") || (tk.kind == elixirTokIdent && tk.val == "when")) {
				goto done
			}
			hdr = append(hdr, tk)
		}
		if len(hdr) > 0 && hdr[len(hdr)-1].depth == 0 {
			// Check if we already saw the closing paren of params or 0-arg def.
			if len(hdr) >= 2 && hdr[len(hdr)-1].val != "(" && hdr[len(hdr)-1].val != "," {
				// Might have `do` on next line; keep going only if open paren.
			}
		}
	}
done:
	if len(hdr) < 2 {
		return "", "", 0, 0, false
	}
	switch hdr[0].val {
	case "def", "defp", "defdelegate":
		kindGrp = "fn"
	case "defmacro", "defmacrop":
		kindGrp = "macro"
	case "defguard", "defguardp":
		kindGrp = "guard"
	default:
		return "", "", 0, 0, false
	}
	name = hdr[1].val
	if hdr[1].kind != elixirTokIdent {
		return "", "", 0, 0, false
	}
	// Arity: check if hdr[2] is `(`.
	if len(hdr) == 2 || hdr[2].val != "(" {
		return kindGrp, name, 0, 0, true
	}
	// Find matching `)` for hdr[2].
	depth := 0
	argCount := 0
	defaults := 0
	hasArgTokens := false
	closed := false
	for k := 2; k < len(hdr); k++ {
		tk := hdr[k]
		if tk.val == "(" || tk.val == "[" || tk.val == "{" {
			if depth > 0 {
				hasArgTokens = true
			}
			depth++
			continue
		}
		if tk.val == ")" || tk.val == "]" || tk.val == "}" {
			depth--
			if depth == 0 {
				if hasArgTokens {
					argCount++
				}
				closed = true
				break
			}
			continue
		}
		if depth == 1 && tk.val == "," {
			argCount++
			hasArgTokens = false
			continue
		}
		if depth == 1 && tk.val == "\\\\" {
			defaults++
		}
		if depth >= 1 {
			hasArgTokens = true
		}
	}
	if !closed {
		return "", "", 0, 0, false
	}
	minArity = argCount - defaults
	if minArity < 0 {
		minArity = 0
	}
	return kindGrp, name, minArity, argCount, true
}

func elixirMergeModule(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(elixirModuleMeta)
	om, ok2 := o.meta.(elixirModuleMeta)
	tm, ok3 := t.meta.(elixirModuleMeta)
	if !ok1 || !ok2 || !ok3 {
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

	bs, ok := parseElixirScope(bBody, true)
	if !ok {
		return systemsDecl{}, false
	}
	os, ok := parseElixirScope(oBody, true)
	if !ok {
		return systemsDecl{}, false
	}
	ts, ok := parseElixirScope(tBody, true)
	if !ok {
		return systemsDecl{}, false
	}
	if bs.hasDupDir || os.hasDupDir || ts.hasDupDir {
		return systemsDecl{}, false
	}
	mergedHdr, hdrClean := diffutil.Merge3([]byte(bs.header), []byte(os.header), []byte(ts.header), "ours", "theirs")
	if !hdrClean {
		return systemsDecl{}, false
	}
	mergedDirs, ok := scriptMergeDirectiveItems(bs.dirRaw, os.dirRaw, ts.dirRaw, bs.dirs, os.dirs, ts.dirs, "\n")
	if !ok {
		return systemsDecl{}, false
	}

	// Stage 1 inside module: line-merge non-directive body if clean.
	if mergedRest, clean := diffutil.Merge3([]byte(bBody[bs.bodyOffset:]), []byte(oBody[os.bodyOffset:]), []byte(tBody[ts.bodyOffset:]), "ours", "theirs"); clean {
		inner := scriptAssembleSections(string(mergedHdr), mergedDirs, string(mergedRest))
		outSrc := string(mergedLead) + bm.headerLine + "\n" + string(inner) + bm.endLineText + "\n"
		if _, ok := elixirLex(outSrc); ok {
			return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
		}
	}

	// Stage 2 inside module: structural merge of sibling def/defp/defmacro/defmacrop/etc.
	if bs.hasImperative || os.hasImperative || ts.hasImperative ||
		bs.hasFloating || os.hasFloating || ts.hasFloating ||
		bs.hasDupDecl || os.hasDupDecl || ts.hasDupDecl {
		return systemsDecl{}, false
	}
	mergedDecls, ok := mergeSystemsDecls(bs.decls, os.decls, ts.decls, elixirMergeModule)
	if !ok {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bs.footer), []byte(os.footer), []byte(ts.footer), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}
	sep := scriptDetectDeclSep(bBody, bs.decls)
	inner := scriptAssembleSections(string(mergedHdr), mergedDirs, scriptJoinDecls(mergedDecls, sep), string(mergedFoot))
	outSrc := string(mergedLead) + bm.headerLine + "\n" + string(inner) + bm.endLineText + "\n"
	if _, ok := elixirLex(outSrc); !ok {
		return systemsDecl{}, false
	}
	return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeElixirAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseElixirScope(bStr, false)
	if !ok {
		return nil, false
	}
	o, ok := parseElixirScope(oStr, false)
	if !ok {
		return nil, false
	}
	t, ok := parseElixirScope(tStr, false)
	if !ok {
		return nil, false
	}
	if b.hasDupDir || o.hasDupDir || t.hasDupDir {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedDirs, ok := scriptMergeDirectiveItems(b.dirRaw, o.dirRaw, t.dirRaw, b.dirs, o.dirs, t.dirs, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHeader), mergedDirs, string(mergedBody))
		if _, ok := elixirLex(string(assembled)); ok {
			if _, valid := validateElixirMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloating || o.hasFloating || t.hasFloating ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, elixirMergeModule)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedDirs, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseElixirScope(string(assembled), false); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateElixirMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "elixir: merged output is not valid UTF-8 text", false
	}
	if _, ok := elixirLex(bStr); !ok {
		return "", true
	}
	if _, ok := elixirLex(mStr); !ok {
		return "elixir: merged output has syntax or unbalanced do/end error", false
	}
	bParsed, bOK := parseElixirScope(bStr, false)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseElixirScope(mStr, false)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseElixirScope(oStr, false)
			_, tOK := parseElixirScope(tStr, false)
			if oOK && tOK {
				return "elixir: merged output failed structural parse", false
			}
		}
		return "", true
	}
	bCounts := collectElixirDeclCounts(bParsed, "")
	mCounts := collectElixirDeclCounts(mParsed, "")
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("elixir: duplicate definition %q", dup), false
	}
	return "", true
}

func collectElixirDeclCounts(scope *elixirParsedScope, prefix string) map[string]int {
	counts := map[string]int{}
	var walk func(s *elixirParsedScope, sc string)
	walk = func(s *elixirParsedScope, sc string) {
		for _, d := range s.decls {
			for _, sym := range d.symbols {
				k := sym
				if sc != "" {
					k = sc + "::" + k
				}
				counts[k]++
			}
			if mm, ok := d.meta.(elixirModuleMeta); ok && mm.relEndStart > mm.relBodyStart && mm.relEndStart <= len(mm.src) {
				if sub, ok := parseElixirScope(mm.src[mm.relBodyStart:mm.relEndStart], true); ok {
					nextSc := d.key
					if sc != "" {
						nextSc = sc + "::" + d.key
					}
					walk(sub, nextSc)
				}
			}
		}
	}
	walk(scope, prefix)
	return counts
}

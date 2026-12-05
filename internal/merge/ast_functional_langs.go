package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// Functional & expression language families structural auto-merge:
//   - Haskell (.hs)
//   - OCaml (.ml, .mli)
//   - Erlang (.erl, .hrl, .escript)
//   - Scheme (.scm)
//   - Nix (.nix)
// ---------------------------------------------------------------------------

// ===========================================================================
// 1. Haskell (.hs)
// ===========================================================================

type haskellTokKind int

const (
	haskellTokIdent haskellTokKind = iota
	haskellTokOp
	haskellTokNumber
	haskellTokString
	haskellTokChar
	haskellTokPunct
	haskellTokPragma
)

type haskellToken struct {
	kind  haskellTokKind
	val   string
	start int
	end   int
	line  int
	col   int
	depth int
}

func haskellIsSymbolChar(ch byte) bool {
	switch ch {
	case '!', '#', '$', '%', '&', '*', '+', '.', '/', '<', '=', '>', '?', '@', '\\', '^', '|', '-', '~', ':':
		return true
	}
	return false
}

func haskellIsIdentPart(ch byte) bool {
	return scriptIsIdentPart(ch) || ch == '\''
}

func haskellLex(src string) ([]haskellToken, bool) {
	var toks []haskellToken
	var delimStack []byte
	pos := 0
	line := 0
	lineStart := 0
	var prevTok *haskellToken

	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '\n' {
			pos++
			line++
			lineStart = pos
			continue
		}

		// Nested block comment {- ... -} or pragma {-# ... #-}
		if ch == '{' && pos+1 < len(src) && src[pos+1] == '-' {
			isPragma := pos+2 < len(src) && src[pos+2] == '#'
			start := pos
			startLine := line
			startCol := pos - lineStart
			pos += 2
			depth := 1
			for pos < len(src) && depth > 0 {
				if src[pos] == '\n' {
					pos++
					line++
					lineStart = pos
					continue
				}
				if src[pos] == '{' && pos+1 < len(src) && src[pos+1] == '-' {
					depth++
					pos += 2
					continue
				}
				if src[pos] == '-' && pos+1 < len(src) && src[pos+1] == '}' {
					depth--
					pos += 2
					continue
				}
				pos++
			}
			if depth != 0 {
				return nil, false
			}
			if isPragma {
				toks = append(toks, haskellToken{
					kind:  haskellTokPragma,
					val:   src[start:pos],
					start: start,
					end:   pos,
					line:  startLine,
					col:   startCol,
					depth: len(delimStack),
				})
				prevTok = &toks[len(toks)-1]
			}
			continue
		}

		// Line comment: two or more '-' NOT followed by another Haskell symbol char.
		if ch == '-' && pos+1 < len(src) && src[pos+1] == '-' {
			p := pos + 2
			for p < len(src) && src[p] == '-' {
				p++
			}
			if p >= len(src) || !haskellIsSymbolChar(src[p]) {
				for pos < len(src) && src[pos] != '\n' {
					pos++
				}
				continue
			}
		}

		// Double-quoted string (supports Haskell multiline \ ... \ gaps)
		if ch == '"' {
			start := pos
			startLine := line
			startCol := pos - lineStart
			pos++
			closed := false
			for pos < len(src) {
				c := src[pos]
				if c == '\\' {
					pos++
					if pos >= len(src) {
						return nil, false
					}
					if src[pos] == '\n' || src[pos] == ' ' || src[pos] == '\t' {
						// String gap: \ <whitespace including newline> \
						for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t' || src[pos] == '\n') {
							if src[pos] == '\n' {
								line++
								lineStart = pos + 1
							}
							pos++
						}
						if pos >= len(src) || src[pos] != '\\' {
							return nil, false
						}
						pos++
						continue
					}
					pos++
					continue
				}
				if c == '\n' {
					return nil, false
				}
				if c == '"' {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, haskellToken{kind: haskellTokString, val: src[start:pos], start: start, end: pos, line: startLine, col: startCol, depth: len(delimStack)})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Char literal 'a', '\n', '\'' (NOT prime in ident; also Template Haskell 'name)
		if ch == '\'' {
			start := pos
			startCol := pos - lineStart
			if nextPos, ok := haskellTryScanCharLit(src, pos); ok {
				toks = append(toks, haskellToken{kind: haskellTokChar, val: src[start:nextPos], start: start, end: nextPos, line: line, col: startCol, depth: len(delimStack)})
				prevTok = &toks[len(toks)-1]
				pos = nextPos
				continue
			}
			// Could be TH promoted constructor/quote `'Foo`; emit punct
			pos++
			toks = append(toks, haskellToken{kind: haskellTokPunct, val: "'", start: start, end: pos, line: line, col: startCol, depth: len(delimStack)})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			startCol := pos - lineStart
			toks = append(toks, haskellToken{kind: haskellTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, col: startCol, depth: len(delimStack)})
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
			startCol := pos - lineStart
			toks = append(toks, haskellToken{kind: haskellTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, col: startCol, depth: len(delimStack)})
			prevTok = &toks[len(toks)-1]
			pos++
			continue
		}

		if ch == ',' || ch == ';' || ch == '`' {
			startCol := pos - lineStart
			toks = append(toks, haskellToken{kind: haskellTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, col: startCol, depth: len(delimStack)})
			prevTok = &toks[len(toks)-1]
			pos++
			continue
		}

		// Number
		if ch >= '0' && ch <= '9' {
			start := pos
			startCol := pos - lineStart
			pos = scanPyNumber(src, pos)
			toks = append(toks, haskellToken{kind: haskellTokNumber, val: src[start:pos], start: start, end: pos, line: line, col: startCol, depth: len(delimStack)})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Identifier / keyword / qualified identifier
		if scriptIsIdentStart(ch) {
			start := pos
			startCol := pos - lineStart
			for pos < len(src) && haskellIsIdentPart(src[pos]) {
				pos++
			}
			toks = append(toks, haskellToken{kind: haskellTokIdent, val: src[start:pos], start: start, end: pos, line: line, col: startCol, depth: len(delimStack)})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Operator symbol
		if haskellIsSymbolChar(ch) {
			start := pos
			startCol := pos - lineStart
			for pos < len(src) && haskellIsSymbolChar(src[pos]) {
				pos++
			}
			toks = append(toks, haskellToken{kind: haskellTokOp, val: src[start:pos], start: start, end: pos, line: line, col: startCol, depth: len(delimStack)})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Unrecognized char
		_ = prevTok
		return nil, false
	}

	if len(delimStack) > 0 {
		return nil, false
	}
	return toks, true
}

func haskellTryScanCharLit(src string, pos int) (int, bool) {
	if pos+2 >= len(src) || src[pos] != '\'' {
		return 0, false
	}
	p := pos + 1
	if src[p] == '\n' || src[p] == '\'' {
		return 0, false
	}
	if src[p] == '\\' {
		p++
		if p >= len(src) || src[p] == '\n' {
			return 0, false
		}
		for p < len(src) && src[p] != '\'' && src[p] != '\n' && p-pos <= 10 {
			p++
		}
		if p < len(src) && src[p] == '\'' {
			return p + 1, true
		}
		return 0, false
	}
	// Single UTF-8 char
	p++
	for p < len(src) && (src[p]&0xc0) == 0x80 {
		p++
	}
	if p < len(src) && src[p] == '\'' {
		return p + 1, true
	}
	return 0, false
}

type haskellRawItem struct {
	startLine int
	endLine   int
	tokens    []haskellToken
}

type haskellParsedFile struct {
	src            string
	pragmaRaw      string
	pragmas        []systemsDecl
	moduleHeader   string
	impRaw         string
	imports        []systemsDecl
	bodyOffset     int
	decls          []systemsDecl
	footer         string
	hasUnsupported bool
	hasFloat       bool
	hasDupPragma   bool
	hasDupImp      bool
	hasDupDecl     bool
	hasDupTypeSig  bool
}

func haskellIsCommentLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, "--") || strings.HasPrefix(tr, "{-")
}

func parseHaskellFile(src string) (*haskellParsedFile, bool) {
	toks, ok := haskellLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &haskellParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	// Group tokens by line.
	lineToks := make([][]haskellToken, len(lines))
	for _, tk := range toks {
		if tk.line >= 0 && tk.line < len(lines) {
			lineToks[tk.line] = append(lineToks[tk.line], tk)
		}
	}

	// 1. Leading pragmas ({-# LANGUAGE ... #-}, {-# OPTIONS_GHC ... #-}).
	curLine := 0
	pragmaStartLine := -1
	pragmaEndLine := 0
	seenPragmas := map[string]struct{}{}
	for curLine < len(lines) {
		lt := lineToks[curLine]
		if len(lt) == 0 {
			curLine++
			continue
		}
		if len(lt) == 1 && lt[0].kind == haskellTokPragma && lt[0].col == 0 {
			if pragmaStartLine < 0 {
				pragmaStartLine = curLine
			}
			endLn := lt[0].line + strings.Count(lt[0].val, "\n")
			key := "pragma:" + scriptNormSpaces(lt[0].val)
			if _, dup := seenPragmas[key]; dup {
				res.hasDupPragma = true
			}
			seenPragmas[key] = struct{}{}
			raw := src[lines[curLine].start:lines[endLn].end]
			res.pragmas = append(res.pragmas, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[curLine].start,
				end:     lines[endLn].end,
			})
			pragmaEndLine = endLn + 1
			curLine = endLn + 1
			continue
		}
		break
	}
	if pragmaStartLine >= 0 {
		res.pragmaRaw = src[lines[pragmaStartLine].start:lines[pragmaEndLine-1].end]
	}

	// 2. Optional `module ... where` header.
	modEndLine := pragmaEndLine
	if curLine < len(lines) && len(lineToks[curLine]) > 0 &&
		lineToks[curLine][0].kind == haskellTokIdent && lineToks[curLine][0].val == "module" && lineToks[curLine][0].col == 0 {
		foundWhere := false
		j := curLine
		for j < len(lines) {
			for _, tk := range lineToks[j] {
				if tk.depth == 0 && tk.kind == haskellTokIdent && tk.val == "where" {
					foundWhere = true
					break
				}
			}
			if foundWhere {
				break
			}
			j++
		}
		if !foundWhere {
			return nil, false
		}
		hdrStart := pragmaEndLine
		res.moduleHeader = src[lines[hdrStart].start:lines[j].end]
		modEndLine = j + 1
		curLine = modEndLine
	} else if pragmaEndLine > 0 {
		// Preserve any comments between pragmas and module/imports in moduleHeader if non-empty.
	}

	// Determine top-level column for offside-rule grouping (normally 0).
	topCol := 0
	for j := curLine; j < len(lines); j++ {
		if len(lineToks[j]) > 0 {
			topCol = lineToks[j][0].col
			break
		}
	}

	// Group remaining lines into offside-rule top-level items!
	var items []haskellRawItem
	i := curLine
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		if lt[0].col != topCol {
			return nil, false
		}
		item := haskellRawItem{startLine: i, endLine: i, tokens: append([]haskellToken(nil), lt...)}
		// Extend across lines while delimiter depth > 0 OR next non-empty line is indented > topCol.
		j := i + 1
		for j < len(lines) {
			// Check open delimiters at end of item.tokens.
			openDelim := false
			if len(item.tokens) > 0 {
				last := item.tokens[len(item.tokens)-1]
				br := last.depth
				if last.kind == haskellTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
					br++
				}
				openDelim = br > 0
			}
			if len(lineToks[j]) == 0 {
				j++
				continue
			}
			if openDelim || lineToks[j][0].col > topCol {
				item.tokens = append(item.tokens, lineToks[j]...)
				item.endLine = j
				j++
				continue
			}
			break
		}
		items = append(items, item)
		i = item.endLine + 1
	}

	// 3. Contiguous leading `import` items.
	impIdx := 0
	impStartLine := -1
	impEndLine := modEndLine
	seenImps := map[string]struct{}{}
	for impIdx < len(items) {
		it := items[impIdx]
		if len(it.tokens) >= 2 && it.tokens[0].kind == haskellTokIdent && it.tokens[0].val == "import" {
			minLine := modEndLine
			if impStartLine >= 0 {
				minLine = impEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, it.startLine, minLine, haskellIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if impStartLine < 0 {
				impStartLine = attachStart
			}
			impKey := haskellImportKey(it.tokens)
			if _, dup := seenImps[impKey]; dup {
				res.hasDupImp = true
			}
			seenImps[impKey] = struct{}{}
			raw := src[lines[attachStart].start:lines[it.endLine].end]
			res.imports = append(res.imports, systemsDecl{
				key:     impKey,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[it.endLine].end,
			})
			impEndLine = it.endLine + 1
			impIdx++
			continue
		}
		break
	}
	if impStartLine >= 0 {
		res.impRaw = src[lines[impStartLine].start:lines[impEndLine-1].end]
		if impStartLine > modEndLine && strings.TrimSpace(src[lines[modEndLine].start:lines[impStartLine].start]) != "" {
			res.moduleHeader += src[lines[modEndLine].start:lines[impStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[impEndLine-1].end
	} else if modEndLine > 0 {
		res.bodyOffset = lines[modEndLine-1].end
	} else if pragmaEndLine > 0 {
		res.bodyOffset = lines[pragmaEndLine-1].end
	}

	// 4. Top-level definitions (grouping contiguous type-signature + pattern equations for the same binding).
	seenKeys := map[string]struct{}{}
	seenTypeSigs := map[string]struct{}{}
	minLine := impEndLine

	for k := impIdx; k < len(items); k++ {
		it := items[k]
		kind, key, bindName, isTypeSig, ok := haskellClassifyItem(it.tokens)
		if !ok {
			res.hasUnsupported = true
			return res, true
		}
		if kind == "import" {
			// Interleaved import after definitions -> fail safe.
			res.hasUnsupported = true
			return res, true
		}

		attachStart, floating := scriptAttachLeadingComments(lines, it.startLine, minLine, haskellIsCommentLine)
		if floating {
			res.hasFloat = true
		}

		if isTypeSig {
			if _, dup := seenTypeSigs[bindName]; dup {
				res.hasDupTypeSig = true
			}
			seenTypeSigs[bindName] = struct{}{}
		}

		// Merge contiguous items belonging to the same value/function binding `val:<bindName>`.
		if kind == "val" && len(res.decls) > 0 && res.decls[len(res.decls)-1].key == key {
			last := &res.decls[len(res.decls)-1]
			last.end = lines[it.endLine].end
			last.src = src[last.start:last.end]
			last.normSrc = normalizeSystemsSrc(last.src)
			minLine = it.endLine + 1
			continue
		}

		if _, dup := seenKeys[key]; dup {
			res.hasDupDecl = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[it.endLine].end
		declSrc := src[declStart:declEnd]
		res.decls = append(res.decls, systemsDecl{
			key:     key,
			symbols: []string{key},
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = it.endLine + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func haskellImportKey(toks []haskellToken) string {
	// `import [qualified] Mod.Name [as Alias] [hiding] [(...)]`
	qualified := false
	i := 1
	if i < len(toks) && toks[i].kind == haskellTokIdent && toks[i].val == "qualified" {
		qualified = true
		i++
	}
	var mod strings.Builder
	for i < len(toks) {
		if toks[i].kind == haskellTokIdent {
			if toks[i].val == "as" || toks[i].val == "hiding" || toks[i].val == "qualified" {
				break
			}
			mod.WriteString(toks[i].val)
			i++
			continue
		}
		if toks[i].kind == haskellTokOp && toks[i].val == "." {
			mod.WriteByte('.')
			i++
			continue
		}
		break
	}
	if i < len(toks) && toks[i].kind == haskellTokIdent && toks[i].val == "qualified" {
		// GHC ImportQualifiedPost: `import Data.Map qualified as Map`
		qualified = true
		i++
	}
	alias := ""
	if i+1 < len(toks) && toks[i].kind == haskellTokIdent && toks[i].val == "as" && toks[i+1].kind == haskellTokIdent {
		alias = toks[i+1].val
	}
	var key strings.Builder
	key.WriteString("import:")
	if qualified {
		key.WriteString("qualified:")
	}
	key.WriteString(mod.String())
	if alias != "" {
		key.WriteString(":as:")
		key.WriteString(alias)
	}
	return key.String()
}

func haskellClassifyItem(toks []haskellToken) (kind, key, bindName string, isTypeSig, ok bool) {
	if len(toks) == 0 {
		return "", "", "", false, false
	}
	first := toks[0]
	if first.kind == haskellTokIdent {
		switch first.val {
		case "import":
			return "import", "", "", false, true
		case "data", "newtype", "type":
			// Extract type name (skip optional `family`/`instance` or context `(...) =>`).
			idx := 1
			if idx < len(toks) && (toks[idx].val == "family" || toks[idx].val == "instance") {
				var hdr []string
				for _, tk := range toks {
					if tk.depth == 0 && (tk.val == "=" || tk.val == "where") {
						break
					}
					hdr = append(hdr, tk.val)
				}
				return "type", "type:" + strings.Join(hdr, " "), "", false, true
			}
			// Skip context `(...) =>` if present
			for k := 1; k < len(toks); k++ {
				if toks[k].depth == 0 && toks[k].val == "=>" {
					idx = k + 1
					break
				}
			}
			if idx < len(toks) && toks[idx].kind == haskellTokIdent {
				return "type", "type:" + toks[idx].val, toks[idx].val, false, true
			}
			return "", "", "", false, false

		case "class":
			// `class (Eq a) => Ord a where ...` -> extract class name after `=>` (or after `class`).
			idx := 1
			for k := 1; k < len(toks); k++ {
				if toks[k].depth == 0 && toks[k].val == "=>" {
					idx = k + 1
					break
				}
			}
			if idx < len(toks) && toks[idx].kind == haskellTokIdent {
				return "class", "class:" + toks[idx].val, toks[idx].val, false, true
			}
			return "", "", "", false, false

		case "instance":
			var hdr []string
			for _, tk := range toks {
				if tk.depth == 0 && tk.val == "where" {
					break
				}
				hdr = append(hdr, tk.val)
			}
			return "instance", "instance:" + strings.Join(hdr, " "), "", false, true

		case "infix", "infixl", "infixr":
			var parts []string
			for _, tk := range toks {
				parts = append(parts, tk.val)
			}
			return "fixity", "fixity:" + strings.Join(parts, " "), "", false, true

		case "foreign", "default", "deriving":
			var parts []string
			for _, tk := range toks {
				parts = append(parts, tk.val)
			}
			return "decl", "decl:" + strings.Join(parts, " "), "", false, true
		}

		// Check type signature `foo :: ...` (single name before `::` at depth 0)
		if len(toks) >= 3 && toks[1].depth == 0 && toks[1].kind == haskellTokOp && toks[1].val == "::" {
			return "val", "val:" + first.val, first.val, true, true
		}

		// Value / function equation: must have `=` at depth 0 (after patterns/guards).
		hasEq := false
		for k := 1; k < len(toks); k++ {
			if toks[k].depth == 0 && toks[k].kind == haskellTokOp && toks[k].val == "=" {
				hasEq = true
				break
			}
		}
		if hasEq {
			return "val", "val:" + first.val, first.val, false, true
		}
		return "", "", "", false, false
	}

	// Operator definition `(+) :: ...` or `(+) a b = ...`
	if first.kind == haskellTokPunct && first.val == "(" && len(toks) >= 4 &&
		toks[1].kind == haskellTokOp && toks[2].kind == haskellTokPunct && toks[2].val == ")" {
		opName := "(" + toks[1].val + ")"
		if toks[3].depth == 0 && toks[3].val == "::" {
			return "val", "val:" + opName, opName, true, true
		}
		for k := 3; k < len(toks); k++ {
			if toks[k].depth == 0 && toks[k].kind == haskellTokOp && toks[k].val == "=" {
				return "val", "val:" + opName, opName, false, true
			}
		}
	}

	return "", "", "", false, false
}

func mergeHaskellAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseHaskellFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseHaskellFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseHaskellFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasDupPragma || o.hasDupPragma || t.hasDupPragma ||
		b.hasDupImp || o.hasDupImp || t.hasDupImp {
		return nil, false
	}
	mergedPragmas, ok := scriptMergeDirectiveItems(b.pragmaRaw, o.pragmaRaw, t.pragmaRaw, b.pragmas, o.pragmas, t.pragmas, "\n")
	if !ok {
		return nil, false
	}
	mergedModHdr, modClean := diffutil.Merge3([]byte(b.moduleHeader), []byte(o.moduleHeader), []byte(t.moduleHeader), "ours", "theirs")
	if !modClean {
		return nil, false
	}
	mergedImps, ok := scriptMergeDirectiveItems(b.impRaw, o.impRaw, t.impRaw, b.imports, o.imports, t.imports, "\n")
	if !ok {
		return nil, false
	}

	// Stage 1: line-merge body after imports if clean.
	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(mergedPragmas, string(mergedModHdr), mergedImps, string(mergedBody))
		if _, ok := haskellLex(string(assembled)); ok {
			if _, valid := validateHaskellMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	// Stage 2: structural merge of distinct top-level definitions.
	if b.hasUnsupported || o.hasUnsupported || t.hasUnsupported ||
		b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl ||
		b.hasDupTypeSig || o.hasDupTypeSig || t.hasDupTypeSig {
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
	assembled := scriptAssembleSections(mergedPragmas, string(mergedModHdr), mergedImps, scriptJoinDecls(mergedDecls, sep), string(mergedFoot))
	if _, ok := parseHaskellFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateHaskellMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "haskell: merged output is not valid UTF-8 text", false
	}
	if _, ok := haskellLex(bStr); !ok {
		return "", true
	}
	if _, ok := haskellLex(mStr); !ok {
		return "haskell: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseHaskellFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseHaskellFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseHaskellFile(oStr)
			_, tOK := parseHaskellFile(tStr)
			if oOK && tOK {
				return "haskell: merged output failed structural parse", false
			}
		}
		return "", true
	}
	if mParsed.hasDupTypeSig && !bParsed.hasDupTypeSig {
		return "haskell: duplicate type signature in merged output", false
	}
	countHs := func(f *haskellParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			c[d.key]++
		}
		return c
	}
	if dup, found := findNewDuplicate(countHs(bParsed), countHs(mParsed)); found {
		return fmt.Sprintf("haskell: duplicate top-level definition %q", dup), false
	}
	return "", true
}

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

// ===========================================================================
// 5. Nix (.nix)
// ===========================================================================

type nixTokKind int

const (
	nixTokIdent nixTokKind = iota
	nixTokNumber
	nixTokString
	nixTokPath
	nixTokPunct
)

type nixToken struct {
	kind  nixTokKind
	val   string
	start int
	end   int
	line  int
	depth int // () [] {} depth before token
}

func nixIsIdentPart(ch byte) bool {
	return scriptIsIdentPart(ch) || ch == '-' || ch == '\''
}

func nixLex(src string) ([]nixToken, bool) {
	var toks []nixToken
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
			pos++
			line++
			continue
		}

		// Line comment #...
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Block comment /* ... */
		if ch == '/' && pos+1 < len(src) && src[pos+1] == '*' {
			pos += 2
			closed := false
			for pos+1 < len(src) {
				if src[pos] == '\n' {
					line++
				}
				if src[pos] == '*' && src[pos+1] == '/' {
					pos += 2
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			continue
		}

		// Indented multiline string '' ... ''
		if ch == '\'' && pos+1 < len(src) && src[pos+1] == '\'' {
			start := pos
			startLine := line
			np, nl, ok := nixScanIndentedString(src, pos, line)
			if !ok {
				return nil, false
			}
			toks = append(toks, nixToken{kind: nixTokString, val: src[start:np], start: start, end: np, line: startLine, depth: len(delimStack)})
			pos = np
			line = nl
			continue
		}

		// Double-quoted string "..." with ${...} antiquotation
		if ch == '"' {
			start := pos
			startLine := line
			np, nl, ok := nixScanDoubleString(src, pos, line)
			if !ok {
				return nil, false
			}
			toks = append(toks, nixToken{kind: nixTokString, val: src[start:np], start: start, end: np, line: startLine, depth: len(delimStack)})
			pos = np
			line = nl
			continue
		}

		// Search path `<nixpkgs>` or `<nixpkgs/lib>`
		if ch == '<' && pos+1 < len(src) && (scriptIsIdentStart(src[pos+1]) || src[pos+1] == '.') {
			p := pos + 1
			for p < len(src) && (nixIsIdentPart(src[p]) || src[p] == '/' || src[p] == '.' || src[p] == '+') {
				p++
			}
			if p < len(src) && src[p] == '>' {
				toks = append(toks, nixToken{kind: nixTokPath, val: src[pos : p+1], start: pos, end: p + 1, line: line, depth: len(delimStack)})
				pos = p + 1
				continue
			}
		}

		// Relative/absolute path: ./foo, ../foo, ~/foo, /foo/bar
		if (ch == '.' && pos+1 < len(src) && (src[pos+1] == '/' || (src[pos+1] == '.' && pos+2 < len(src) && src[pos+2] == '/'))) ||
			(ch == '~' && pos+1 < len(src) && src[pos+1] == '/') ||
			(ch == '/' && pos+1 < len(src) && (nixIsIdentPart(src[pos+1]) || src[pos+1] == '.')) {
			start := pos
			for pos < len(src) && (nixIsIdentPart(src[pos]) || src[pos] == '/' || src[pos] == '.' || src[pos] == '+' || src[pos] == '~') {
				pos++
			}
			toks = append(toks, nixToken{kind: nixTokPath, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// Delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, nixToken{kind: nixTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, nixToken{kind: nixTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			continue
		}

		// Number
		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, nixToken{kind: nixTokNumber, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// Identifier / keyword / path starting with ident (like `foo/bar`) or URI (`https://...`)
		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && nixIsIdentPart(src[pos]) {
				pos++
			}
			// URI `scheme:path`
			if pos+2 < len(src) && src[pos] == ':' && src[pos+1] == '/' && src[pos+2] == '/' {
				for pos < len(src) && src[pos] != ' ' && src[pos] != '\t' && src[pos] != '\n' && src[pos] != ';' && src[pos] != ')' && src[pos] != ']' && src[pos] != '}' {
					pos++
				}
				toks = append(toks, nixToken{kind: nixTokPath, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
				continue
			}
			toks = append(toks, nixToken{kind: nixTokIdent, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// Punctuation
		pStart := pos
		pVal := nixScanPunct(src, &pos)
		toks = append(toks, nixToken{kind: nixTokPunct, val: pVal, start: pStart, end: pos, line: line, depth: len(delimStack)})
	}

	if len(delimStack) > 0 {
		return nil, false
	}
	return toks, true
}

func nixScanDoubleString(src string, pos, line int) (int, int, bool) {
	pos++ // opening "
	for pos < len(src) {
		ch := src[pos]
		if ch == '\\' {
			pos++
			if pos >= len(src) {
				return 0, 0, false
			}
			if src[pos] == '\n' {
				line++
			}
			pos++
			continue
		}
		if ch == '$' && pos+1 < len(src) && src[pos+1] == '{' {
			np, nl, ok := nixScanAntiquote(src, pos+2, line)
			if !ok {
				return 0, 0, false
			}
			pos = np
			line = nl
			continue
		}
		if ch == '\n' {
			line++
			pos++
			continue
		}
		if ch == '"' {
			return pos + 1, line, true
		}
		pos++
	}
	return 0, 0, false
}

func nixScanIndentedString(src string, pos, line int) (int, int, bool) {
	pos += 2 // opening ''
	for pos < len(src) {
		ch := src[pos]
		if ch == '\'' && pos+1 < len(src) && src[pos+1] == '\'' {
			// Escapes inside ''...'': ''', ''$, ''\<char>
			if pos+2 < len(src) {
				nxt := src[pos+2]
				if nxt == '\'' || nxt == '$' {
					pos += 3
					continue
				}
				if nxt == '\\' && pos+3 < len(src) {
					if src[pos+3] == '\n' {
						line++
					}
					pos += 4
					continue
				}
			}
			return pos + 2, line, true
		}
		if ch == '$' && pos+1 < len(src) && src[pos+1] == '{' {
			np, nl, ok := nixScanAntiquote(src, pos+2, line)
			if !ok {
				return 0, 0, false
			}
			pos = np
			line = nl
			continue
		}
		if ch == '\n' {
			line++
		}
		pos++
	}
	return 0, 0, false
}

func nixScanAntiquote(src string, pos, line int) (int, int, bool) {
	depth := 1
	for pos < len(src) {
		ch := src[pos]
		if ch == '\n' {
			line++
			pos++
			continue
		}
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}
		if ch == '/' && pos+1 < len(src) && src[pos+1] == '*' {
			pos += 2
			closed := false
			for pos+1 < len(src) {
				if src[pos] == '\n' {
					line++
				}
				if src[pos] == '*' && src[pos+1] == '/' {
					pos += 2
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return 0, 0, false
			}
			continue
		}
		if ch == '"' {
			np, nl, ok := nixScanDoubleString(src, pos, line)
			if !ok {
				return 0, 0, false
			}
			pos = np
			line = nl
			continue
		}
		if ch == '\'' && pos+1 < len(src) && src[pos+1] == '\'' {
			np, nl, ok := nixScanIndentedString(src, pos, line)
			if !ok {
				return 0, 0, false
			}
			pos = np
			line = nl
			continue
		}
		if ch == '{' {
			depth++
			pos++
			continue
		}
		if ch == '}' {
			depth--
			pos++
			if depth == 0 {
				return pos, line, true
			}
			continue
		}
		pos++
	}
	return 0, 0, false
}

func nixScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{"...", "->", "//", "++", "==", "!=", "<=", ">=", "&&", "||"} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

func nixIsCommentLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, "#") || strings.HasPrefix(tr, "/*") || strings.HasPrefix(tr, "*")
}

type nixAttrSetMeta struct {
	prefix    string // e.g. `foo = ` or `foo = rec ` (including attached leading comment)
	openBrace string // `{`
	closeLine string // `};` (or `}` for root)
	innerSrc  string
	isRec     bool
}

type nixInheritMeta struct {
	leadCmt string
	indent  string
	source  string // e.g. "(pkgs)" or ""
	names   []string
}

type nixParsedBlock struct {
	bindings []systemsDecl
	footer   string
	hasFloat bool
	hasDup   bool
}

type nixParsedRoot struct {
	src           string
	leadComments  string
	lambdaPrefix  string // e.g. `{ pkgs, lib, ... }:` or `pkgs:`
	lambdaParams  []systemsDecl
	lambdaHasDots bool
	lambdaAtLeft  string // e.g. `inputs@`
	lambdaAtRight string // e.g. `@inputs`
	lambdaIsSet   bool
	lambdaMulti   bool
	hasLet        bool
	letRaw        string
	letBindings   *nixParsedBlock
	bodyIsRec     bool
	bodyOpenLine  string
	bodyCloseLine string
	bodyInner     string
	bodyBlock     *nixParsedBlock
	trailComments string
}

func nixFindMatching(toks []nixToken, openIdx int, closeVal string) int {
	baseDepth := toks[openIdx].depth
	for i := openIdx + 1; i < len(toks); i++ {
		if toks[i].depth == baseDepth && toks[i].val == closeVal {
			return i
		}
	}
	return -1
}

// nixParseBindings parses bindings inside `{ ... }` or `let ... in`.
func nixParseBindings(src string, toks []nixToken, baseDepth int) (*nixParsedBlock, bool) {
	lines := scriptSplitLines(src)
	res := &nixParsedBlock{}
	if len(toks) == 0 {
		return res, true
	}

	seenKeys := map[string]struct{}{}
	seenAttrs := map[string]struct{}{}
	seenPrefixes := map[string]struct{}{}
	minLine := 0

	i := 0
	for i < len(toks) {
		tk := toks[i]
		if tk.depth != baseDepth {
			return nil, false
		}

		// Find terminating `;` at baseDepth (respecting nested `let ... in` which has its own `;`!).
		endSemi := -1
		letDepth := 0
		for j := i; j < len(toks); j++ {
			t := toks[j]
			if t.depth != baseDepth {
				continue
			}
			if t.kind == nixTokIdent && t.val == "let" {
				letDepth++
				continue
			}
			if t.kind == nixTokIdent && t.val == "in" {
				if letDepth <= 0 {
					return nil, false
				}
				letDepth--
				continue
			}
			if letDepth == 0 && t.kind == nixTokPunct && t.val == ";" {
				endSemi = j
				break
			}
		}
		if endSemi < 0 || letDepth != 0 {
			return nil, false
		}

		stmt := toks[i : endSemi+1]
		startLn := stmt[0].line
		endLn := stmt[len(stmt)-1].line
		attachStart, floating := scriptAttachLeadingComments(lines, startLn, minLine, nixIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		declStart := lines[attachStart].start
		declEnd := lines[endLn].end
		declSrc := src[declStart:declEnd]

		// `inherit [ (expr) ] a b c;`
		if stmt[0].kind == nixTokIdent && stmt[0].val == "inherit" {
			k := 1
			srcExpr := ""
			if k < len(stmt)-1 && stmt[k].val == "(" {
				closeP := nixFindMatching(stmt, k, ")")
				if closeP < 0 {
					return nil, false
				}
				srcExpr = src[stmt[k].start:stmt[closeP].end]
				k = closeP + 1
			}
			var names []string
			var syms []string
			for k < len(stmt)-1 {
				if stmt[k].kind != nixTokIdent && stmt[k].kind != nixTokString {
					return nil, false
				}
				nm := strings.Trim(stmt[k].val, `"`)
				names = append(names, nm)
				syms = append(syms, "attr:"+nm)
				if _, dup := seenAttrs[nm]; dup {
					res.hasDup = true
				}
				if _, pref := seenPrefixes[nm]; pref {
					res.hasDup = true
				}
				seenAttrs[nm] = struct{}{}
				k++
			}
			if len(names) == 0 {
				return nil, false
			}
			key := "inherit:" + srcExpr
			if _, dup := seenKeys[key]; dup {
				// Multiple `inherit;` statements with same source: disambiguate key by names
				key = "inherit:" + srcExpr + ":" + strings.Join(names, ",")
				if _, dup2 := seenKeys[key]; dup2 {
					res.hasDup = true
				}
			}
			seenKeys[key] = struct{}{}
			lnTxt := lines[startLn].text
			indent := lnTxt[:len(lnTxt)-len(strings.TrimLeft(lnTxt, " \t"))]
			res.bindings = append(res.bindings, systemsDecl{
				key:     key,
				symbols: syms,
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
				meta: nixInheritMeta{
					leadCmt: src[declStart:lines[startLn].start],
					indent:  indent,
					source:  srcExpr,
					names:   names,
				},
			})
			minLine = endLn + 1
			i = endSemi + 1
			continue
		}

		// `attrPath = expr;`
		eqIdx := -1
		for k := 0; k < len(stmt)-1; k++ {
			if stmt[k].depth == baseDepth && stmt[k].kind == nixTokPunct && stmt[k].val == "=" {
				eqIdx = k
				break
			}
		}
		if eqIdx <= 0 || eqIdx >= len(stmt)-2 {
			return nil, false
		}
		// Parse attrPath segments (ident / string separated by `.`)
		var segs []string
		for k := 0; k < eqIdx; k++ {
			if k%2 == 1 {
				if stmt[k].val != "." {
					return nil, false
				}
				continue
			}
			if stmt[k].kind != nixTokIdent && stmt[k].kind != nixTokString {
				return nil, false
			}
			segs = append(segs, strings.Trim(stmt[k].val, `"`))
		}
		if len(segs) == 0 || eqIdx%2 == 0 {
			return nil, false
		}
		fullPath := strings.Join(segs, ".")
		key := "attr:" + fullPath
		if _, dup := seenKeys[key]; dup {
			res.hasDup = true
		}
		seenKeys[key] = struct{}{}
		if _, dup := seenAttrs[fullPath]; dup {
			res.hasDup = true
		}
		// Check prefix conflicts (`a = ...` vs `a.b = ...`)
		if _, pref := seenPrefixes[fullPath]; pref {
			res.hasDup = true
		}
		for p := 1; p < len(segs); p++ {
			anc := strings.Join(segs[:p], ".")
			if _, ancExists := seenAttrs[anc]; ancExists {
				res.hasDup = true
			}
			seenPrefixes[anc] = struct{}{}
		}
		seenAttrs[fullPath] = struct{}{}

		// Check if RHS is a nested `[rec] { ... }` attrset for recursive merging!
		var meta any
		rhs := stmt[eqIdx+1 : len(stmt)-1]
		isRec := false
		braceIdx := 0
		if len(rhs) >= 3 && rhs[0].kind == nixTokIdent && rhs[0].val == "rec" {
			isRec = true
			braceIdx = 1
		}
		if braceIdx < len(rhs) && rhs[braceIdx].val == "{" {
			closeB := nixFindMatching(rhs, braceIdx, "}")
			if closeB == len(rhs)-1 {
				openTok := rhs[braceIdx]
				closeTok := rhs[closeB]
				if openTok.line < closeTok.line {
					innerStart := lines[openTok.line].end
					innerEnd := lines[closeTok.line].start
					if innerStart <= innerEnd {
						meta = nixAttrSetMeta{
							prefix:    src[declStart:openTok.start],
							openBrace: src[openTok.start:lines[openTok.line].end],
							closeLine: src[lines[closeTok.line].start:declEnd],
							innerSrc:  src[innerStart:innerEnd],
							isRec:     isRec,
						}
					}
				}
			}
		}

		// Record symbols: fullPath plus parent markers so `a = ...` vs `a.b = ...` never both emit in mergeSystemsDecls.
		syms := []string{"attr:" + fullPath}
		res.bindings = append(res.bindings, systemsDecl{
			key:     key,
			symbols: syms,
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
			meta:    meta,
		})
		minLine = endLn + 1
		i = endSemi + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func nixParseLambdaParams(src string, paramToks []nixToken) (params []systemsDecl, hasDots bool, ok bool) {
	seen := map[string]struct{}{}
	i := 0
	for i < len(paramToks) {
		if paramToks[i].val == "," {
			i++
			continue
		}
		if paramToks[i].val == "..." {
			hasDots = true
			i++
			continue
		}
		if paramToks[i].kind != nixTokIdent {
			return nil, false, false
		}
		start := paramToks[i].start
		name := paramToks[i].val
		// Consume optional `? defaultExpr` up to next `,` at same depth.
		j := i + 1
		baseDepth := paramToks[i].depth
		for j < len(paramToks) && !(paramToks[j].depth == baseDepth && paramToks[j].val == ",") {
			j++
		}
		end := paramToks[j-1].end
		if _, dup := seen[name]; dup {
			return nil, false, false
		}
		seen[name] = struct{}{}
		raw := strings.TrimSpace(src[start:end])
		params = append(params, systemsDecl{
			key:     "param:" + name,
			symbols: []string{"param:" + name},
			src:     raw,
			normSrc: scriptNormSpaces(raw),
		})
		i = j
	}
	return params, hasDots, true
}

func parseNixRoot(src string) (*nixParsedRoot, bool) {
	toks, ok := nixLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	if len(toks) == 0 {
		return nil, false
	}

	res := &nixParsedRoot{src: src}
	idx := 0
	if toks[0].line > 0 {
		res.leadComments = src[:lines[toks[0].line].start]
	}

	// 1. Optional lambda wrapper(s): `{ a, b, ... }:`, `inputs@{ a, ... }:`, `pkgs:`
	lambdaStartOff := toks[0].start
	// Handle single attrset lambda `{ ... }:` (possibly with `name@` or `@name`) OR simple curried `x: y:`
	if toks[idx].kind == nixTokIdent && idx+2 < len(toks) && toks[idx+1].val == "@" && toks[idx+2].val == "{" {
		closeB := nixFindMatching(toks, idx+2, "}")
		if closeB > 0 && closeB+1 < len(toks) && toks[closeB+1].val == ":" {
			params, dots, ok := nixParseLambdaParams(src, toks[idx+3:closeB])
			if !ok {
				return nil, false
			}
			res.lambdaIsSet = true
			res.lambdaAtLeft = toks[idx].val + "@"
			res.lambdaParams = params
			res.lambdaHasDots = dots
			res.lambdaMulti = toks[closeB].line > toks[idx+2].line
			res.lambdaPrefix = src[lambdaStartOff:toks[closeB+1].end]
			idx = closeB + 2
		}
	} else if toks[idx].val == "{" {
		closeB := nixFindMatching(toks, idx, "}")
		if closeB > 0 {
			after := closeB + 1
			atRight := ""
			if after+1 < len(toks) && toks[after].val == "@" && toks[after+1].kind == nixTokIdent {
				atRight = "@" + toks[after+1].val
				after += 2
			}
			if after < len(toks) && toks[after].val == ":" {
				params, dots, ok := nixParseLambdaParams(src, toks[idx+1:closeB])
				if !ok {
					return nil, false
				}
				res.lambdaIsSet = true
				res.lambdaAtRight = atRight
				res.lambdaParams = params
				res.lambdaHasDots = dots
				res.lambdaMulti = toks[closeB].line > toks[idx].line
				res.lambdaPrefix = src[lambdaStartOff:toks[after].end]
				idx = after + 1
			}
		}
	} else {
		// Curried simple args: `pkgs: lib:`
		for idx+1 < len(toks) && toks[idx].kind == nixTokIdent && toks[idx+1].val == ":" {
			idx += 2
		}
		if idx > 0 {
			res.lambdaPrefix = src[lambdaStartOff:toks[idx-1].end]
		}
	}

	if idx >= len(toks) {
		return nil, false
	}

	// 2. Optional `let <bindings> in`
	if toks[idx].kind == nixTokIdent && toks[idx].val == "let" {
		// Find matching `in` at depth 0
		inIdx := -1
		letDepth := 0
		for j := idx; j < len(toks); j++ {
			if toks[j].depth != 0 || toks[j].kind != nixTokIdent {
				continue
			}
			if toks[j].val == "let" {
				letDepth++
			} else if toks[j].val == "in" {
				letDepth--
				if letDepth == 0 {
					inIdx = j
					break
				}
			}
		}
		if inIdx < 0 || inIdx+1 >= len(toks) {
			return nil, false
		}
		letStart := lines[toks[idx].line].end
		letEnd := lines[toks[inIdx].line].start
		if letStart > letEnd {
			return nil, false
		}
		letInner := src[letStart:letEnd]
		letToks, ok := nixLex(letInner)
		if !ok {
			return nil, false
		}
		letBlock, ok := nixParseBindings(letInner, letToks, 0)
		if !ok {
			return nil, false
		}
		res.hasLet = true
		res.letRaw = letInner
		res.letBindings = letBlock
		idx = inIdx + 1
	}

	if idx >= len(toks) {
		return nil, false
	}

	// 3. Body `[rec] { <bindings> }`
	if toks[idx].kind == nixTokIdent && toks[idx].val == "rec" {
		res.bodyIsRec = true
		idx++
	}
	if idx >= len(toks) || toks[idx].val != "{" {
		return nil, false
	}
	closeB := nixFindMatching(toks, idx, "}")
	if closeB != len(toks)-1 {
		return nil, false
	}
	openTok := toks[idx]
	closeTok := toks[closeB]
	if openTok.line >= closeTok.line {
		// Single-line root attrset: parse inner substring directly.
		inner := src[openTok.end:closeTok.start]
		inToks, ok := nixLex(inner)
		if !ok {
			return nil, false
		}
		blk, ok := nixParseBindings(inner, inToks, 0)
		if !ok {
			return nil, false
		}
		res.bodyOpenLine = src[openTok.start:openTok.end]
		if res.bodyIsRec {
			res.bodyOpenLine = "rec " + res.bodyOpenLine
		}
		res.bodyCloseLine = "}"
		res.bodyInner = inner
		res.bodyBlock = blk
		return res, true
	}

	innerStart := lines[openTok.line].end
	innerEnd := lines[closeTok.line].start
	inner := src[innerStart:innerEnd]
	inToks, ok := nixLex(inner)
	if !ok {
		return nil, false
	}
	blk, ok := nixParseBindings(inner, inToks, 0)
	if !ok {
		return nil, false
	}
	openPrefixStart := lines[openTok.line].start
	if idx > 0 && toks[idx-1].line == openTok.line {
		openPrefixStart = openTok.start
		if res.bodyIsRec {
			openPrefixStart = toks[idx-1].start
		}
	}
	res.bodyOpenLine = strings.TrimRight(src[openPrefixStart:lines[openTok.line].end], "\n")
	res.bodyCloseLine = strings.TrimRight(lines[closeTok.line].text, " \t")
	res.bodyInner = inner
	res.bodyBlock = blk
	if closeTok.line+1 < len(lines) {
		tail := src[lines[closeTok.line+1].start:]
		if strings.TrimSpace(tail) != "" {
			res.trailComments = tail
		}
	}
	return res, true
}

func nixCheckBindingCollisions(decls []systemsDecl) bool {
	seenAttrs := map[string]struct{}{}
	seenPrefixes := map[string]struct{}{}
	for _, d := range decls {
		for _, sym := range d.symbols {
			if !strings.HasPrefix(sym, "attr:") {
				continue
			}
			p := strings.TrimPrefix(sym, "attr:")
			if _, dup := seenAttrs[p]; dup {
				return false
			}
			if _, pref := seenPrefixes[p]; pref {
				return false
			}
			segs := strings.Split(p, ".")
			for k := 1; k < len(segs); k++ {
				anc := strings.Join(segs[:k], ".")
				if _, exists := seenAttrs[anc]; exists {
					return false
				}
				seenPrefixes[anc] = struct{}{}
			}
			seenAttrs[p] = struct{}{}
		}
	}
	return true
}

func nixMergeSameBinding(b, o, t systemsDecl) (systemsDecl, bool) {
	// Case 1: Matching `inherit` statement -> merge distinct inherited names.
	if bi, ok1 := b.meta.(nixInheritMeta); ok1 {
		oi, ok2 := o.meta.(nixInheritMeta)
		ti, ok3 := t.meta.(nixInheritMeta)
		if !ok2 || !ok3 || bi.source != oi.source || bi.source != ti.source {
			return systemsDecl{}, false
		}
		mergedLead, leadClean := diffutil.Merge3([]byte(bi.leadCmt), []byte(oi.leadCmt), []byte(ti.leadCmt), "ours", "theirs")
		if !leadClean {
			return systemsDecl{}, false
		}
		toDecls := func(names []string) []systemsDecl {
			out := make([]systemsDecl, 0, len(names))
			for _, n := range names {
				out = append(out, systemsDecl{key: n, src: n, normSrc: n})
			}
			return out
		}
		mergedNames, ok := mergeSystemsDecls(toDecls(bi.names), toDecls(oi.names), toDecls(ti.names), nil)
		if !ok {
			return systemsDecl{}, false
		}
		var names []string
		var syms []string
		for _, n := range mergedNames {
			names = append(names, n.src)
			syms = append(syms, "attr:"+n.src)
		}
		var buf strings.Builder
		buf.Write(mergedLead)
		buf.WriteString(bi.indent)
		buf.WriteString("inherit")
		if bi.source != "" {
			buf.WriteByte(' ')
			buf.WriteString(bi.source)
		}
		for _, n := range names {
			buf.WriteByte(' ')
			buf.WriteString(n)
		}
		buf.WriteString(";\n")
		outSrc := buf.String()
		return systemsDecl{key: b.key, symbols: syms, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
	}

	// Case 2: Matching nested attribute set `attr = [rec] { ... };` -> recursively merge sibling attrs!
	bm, ok1 := b.meta.(nixAttrSetMeta)
	om, ok2 := o.meta.(nixAttrSetMeta)
	tm, ok3 := t.meta.(nixAttrSetMeta)
	if !ok1 || !ok2 || !ok3 || bm.isRec != om.isRec || bm.isRec != tm.isRec {
		return systemsDecl{}, false
	}
	mergedPrefix, preClean := diffutil.Merge3([]byte(bm.prefix), []byte(om.prefix), []byte(tm.prefix), "ours", "theirs")
	if !preClean {
		return systemsDecl{}, false
	}
	bToks, ok1 := nixLex(bm.innerSrc)
	oToks, ok2 := nixLex(om.innerSrc)
	tToks, ok3 := nixLex(tm.innerSrc)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	bb, ok1 := nixParseBindings(bm.innerSrc, bToks, 0)
	ob, ok2 := nixParseBindings(om.innerSrc, oToks, 0)
	tb, ok3 := nixParseBindings(tm.innerSrc, tToks, 0)
	if !ok1 || !ok2 || !ok3 || bb.hasFloat || ob.hasFloat || tb.hasFloat ||
		bb.hasDup || ob.hasDup || tb.hasDup {
		return systemsDecl{}, false
	}
	mergedBindings, ok := mergeSystemsDecls(bb.bindings, ob.bindings, tb.bindings, nixMergeSameBinding)
	if !ok || !nixCheckBindingCollisions(mergedBindings) {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bb.footer), []byte(ob.footer), []byte(tb.footer), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}
	sep := scriptDetectDeclSep(bm.innerSrc, bb.bindings)
	var buf strings.Builder
	buf.Write(mergedPrefix)
	buf.WriteString(bm.openBrace)
	if len(mergedBindings) > 0 {
		buf.WriteString(scriptJoinDecls(mergedBindings, sep))
	}
	if strings.TrimSpace(string(mergedFoot)) != "" {
		buf.WriteString(strings.TrimRight(string(mergedFoot), "\n"))
		buf.WriteByte('\n')
	}
	buf.WriteString(bm.closeLine)
	outSrc := buf.String()
	return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeNixAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseNixRoot(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseNixRoot(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseNixRoot(tStr)
	if !ok {
		return nil, false
	}

	if b.hasLet != o.hasLet || b.hasLet != t.hasLet || b.bodyIsRec != o.bodyIsRec || b.bodyIsRec != t.bodyIsRec {
		return nil, false
	}

	mergedLead, leadClean := diffutil.Merge3([]byte(b.leadComments), []byte(o.leadComments), []byte(t.leadComments), "ours", "theirs")
	if !leadClean {
		return nil, false
	}

	// Merge lambda header (including concurrent parameter additions in `{ pkgs, lib, ... }:`).
	mergedLambda := b.lambdaPrefix
	if o.lambdaPrefix != b.lambdaPrefix || t.lambdaPrefix != b.lambdaPrefix {
		switch {
		case o.lambdaPrefix == b.lambdaPrefix:
			mergedLambda = t.lambdaPrefix
		case t.lambdaPrefix == b.lambdaPrefix:
			mergedLambda = o.lambdaPrefix
		case o.lambdaPrefix == t.lambdaPrefix:
			mergedLambda = o.lambdaPrefix
		case b.lambdaIsSet && o.lambdaIsSet && t.lambdaIsSet &&
			b.lambdaAtLeft == o.lambdaAtLeft && b.lambdaAtLeft == t.lambdaAtLeft &&
			b.lambdaAtRight == o.lambdaAtRight && b.lambdaAtRight == t.lambdaAtRight:
			mergedParams, ok := mergeSystemsDecls(b.lambdaParams, o.lambdaParams, t.lambdaParams, nil)
			if !ok {
				return nil, false
			}
			hasDots := b.lambdaHasDots || o.lambdaHasDots || t.lambdaHasDots
			if !o.lambdaHasDots && b.lambdaHasDots && t.lambdaHasDots {
				hasDots = false
			} else if !t.lambdaHasDots && b.lambdaHasDots && o.lambdaHasDots {
				hasDots = false
			}
			var lb strings.Builder
			lb.WriteString(b.lambdaAtLeft)
			if b.lambdaMulti || o.lambdaMulti || t.lambdaMulti {
				lb.WriteString("{\n")
				for idx, p := range mergedParams {
					lb.WriteString("  " + p.src)
					if idx+1 < len(mergedParams) || hasDots {
						lb.WriteByte(',')
					}
					lb.WriteByte('\n')
				}
				if hasDots {
					lb.WriteString("  ...\n")
				}
				lb.WriteString("}")
			} else {
				lb.WriteString("{ ")
				parts := make([]string, 0, len(mergedParams)+1)
				for _, p := range mergedParams {
					parts = append(parts, p.src)
				}
				if hasDots {
					parts = append(parts, "...")
				}
				lb.WriteString(strings.Join(parts, ", "))
				lb.WriteString(" }")
			}
			lb.WriteString(b.lambdaAtRight)
			lb.WriteByte(':')
			mergedLambda = lb.String()
		default:
			return nil, false
		}
	}

	// Merge optional `let ... in` bindings.
	mergedLetSection := ""
	if b.hasLet {
		if b.letBindings.hasFloat || o.letBindings.hasFloat || t.letBindings.hasFloat ||
			b.letBindings.hasDup || o.letBindings.hasDup || t.letBindings.hasDup {
			return nil, false
		}
		mLet, ok := mergeSystemsDecls(b.letBindings.bindings, o.letBindings.bindings, t.letBindings.bindings, nixMergeSameBinding)
		if !ok || !nixCheckBindingCollisions(mLet) {
			return nil, false
		}
		mLetFoot, footClean := diffutil.Merge3([]byte(b.letBindings.footer), []byte(o.letBindings.footer), []byte(t.letBindings.footer), "ours", "theirs")
		if !footClean {
			return nil, false
		}
		sep := scriptDetectDeclSep(b.letRaw, b.letBindings.bindings)
		var lb strings.Builder
		lb.WriteString("let\n")
		if len(mLet) > 0 {
			lb.WriteString(scriptJoinDecls(mLet, sep))
		}
		if strings.TrimSpace(string(mLetFoot)) != "" {
			lb.WriteString(strings.TrimRight(string(mLetFoot), "\n"))
			lb.WriteByte('\n')
		}
		lb.WriteString("in\n")
		mergedLetSection = lb.String()
	}

	// Merge root attrset bindings.
	if b.bodyBlock.hasFloat || o.bodyBlock.hasFloat || t.bodyBlock.hasFloat ||
		b.bodyBlock.hasDup || o.bodyBlock.hasDup || t.bodyBlock.hasDup {
		return nil, false
	}
	mergedBody, ok := mergeSystemsDecls(b.bodyBlock.bindings, o.bodyBlock.bindings, t.bodyBlock.bindings, nixMergeSameBinding)
	if !ok || !nixCheckBindingCollisions(mergedBody) {
		return nil, false
	}
	mergedBodyFoot, footClean := diffutil.Merge3([]byte(b.bodyBlock.footer), []byte(o.bodyBlock.footer), []byte(t.bodyBlock.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	mergedTrail, trailClean := diffutil.Merge3([]byte(b.trailComments), []byte(o.trailComments), []byte(t.trailComments), "ours", "theirs")
	if !trailClean {
		return nil, false
	}

	sep := scriptDetectDeclSep(b.bodyInner, b.bodyBlock.bindings)
	var out strings.Builder
	out.Write(mergedLead)
	if mergedLambda != "" {
		out.WriteString(mergedLambda)
		out.WriteByte('\n')
	}
	if mergedLetSection != "" {
		out.WriteString(mergedLetSection)
	}
	out.WriteString(b.bodyOpenLine)
	out.WriteByte('\n')
	if len(mergedBody) > 0 {
		out.WriteString(scriptJoinDecls(mergedBody, sep))
	}
	if strings.TrimSpace(string(mergedBodyFoot)) != "" {
		out.WriteString(strings.TrimRight(string(mergedBodyFoot), "\n"))
		out.WriteByte('\n')
	}
	out.WriteString(b.bodyCloseLine)
	out.WriteByte('\n')
	if strings.TrimSpace(string(mergedTrail)) != "" {
		out.Write(mergedTrail)
	}

	assembled := []byte(out.String())
	reParsed, ok := parseNixRoot(string(assembled))
	if !ok || reParsed.bodyBlock.hasDup || (reParsed.hasLet && reParsed.letBindings.hasDup) {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateNixMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "nix: merged output is not valid UTF-8 text", false
	}
	if _, ok := nixLex(bStr); !ok {
		return "", true
	}
	if _, ok := nixLex(mStr); !ok {
		return "nix: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseNixRoot(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseNixRoot(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseNixRoot(oStr)
			_, tOK := parseNixRoot(tStr)
			if oOK && tOK {
				return "nix: merged output failed attrset syntax parse", false
			}
		}
		return "", true
	}
	if mParsed.bodyBlock.hasDup && !bParsed.bodyBlock.hasDup {
		return "nix: duplicate attribute in merged attrset", false
	}
	if mParsed.hasLet && mParsed.letBindings.hasDup && (!bParsed.hasLet || !bParsed.letBindings.hasDup) {
		return "nix: duplicate binding in let...in block", false
	}
	// Recursively check nested attrset duplicates too.
	if reason, ok := validateNixNestedDuplicates(bParsed.bodyBlock.bindings, mParsed.bodyBlock.bindings, "$"); !ok {
		return reason, false
	}
	return "", true
}

func validateNixNestedDuplicates(baseDecls, mergedDecls []systemsDecl, scope string) (string, bool) {
	baseMap := map[string]systemsDecl{}
	for _, d := range baseDecls {
		baseMap[d.key] = d
	}
	for _, md := range mergedDecls {
		mm, isNested := md.meta.(nixAttrSetMeta)
		if !isNested {
			continue
		}
		mToks, ok := nixLex(mm.innerSrc)
		if !ok {
			return fmt.Sprintf("nix: syntax error inside nested attrset %s.%s", scope, md.key), false
		}
		mb, ok := nixParseBindings(mm.innerSrc, mToks, 0)
		if !ok {
			// Conservative structural parser may reject valid Nix constructs
			// outside the merge subset (e.g. dynamic `${dynKey} = 1;` keys);
			// nixLex(mStr) already verified syntax and balanced delimiters.
			continue
		}
		var bInner []systemsDecl
		baseHadDup := false
		if bd, exists := baseMap[md.key]; exists {
			if bm, ok := bd.meta.(nixAttrSetMeta); ok {
				if bt, ok := nixLex(bm.innerSrc); ok {
					if bb, ok := nixParseBindings(bm.innerSrc, bt, 0); ok {
						bInner = bb.bindings
						baseHadDup = bb.hasDup
					}
				}
			}
		}
		if mb.hasDup && !baseHadDup {
			return fmt.Sprintf("nix: duplicate attribute inside %s.%s", scope, md.key), false
		}
		if reason, ok := validateNixNestedDuplicates(bInner, mb.bindings, scope+"."+md.key); !ok {
			return reason, false
		}
	}
	return "", true
}

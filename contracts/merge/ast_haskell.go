package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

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

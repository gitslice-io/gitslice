package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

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

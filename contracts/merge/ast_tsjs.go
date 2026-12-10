package merge

import (
	"bytes"
	"strings"
)

// ---------------------------------------------------------------------------
// TS/JS Stage 2: Top-Level Declarations & Barrel Exports Merging
// ---------------------------------------------------------------------------

func mergeTSDecls(baseDecls, oursDecls, theirsDecls []tsDecl, isJSX bool) ([]tsDecl, bool) {
	baseIndex := make(map[string]int, len(baseDecls))
	for i, d := range baseDecls {
		baseIndex[d.key] = i
	}

	indexSide := func(decls []tsDecl) (map[string]tsDecl, [][]tsDecl, bool) {
		byKey := make(map[string]tsDecl, len(decls))
		slots := make([][]tsDecl, len(baseDecls)+1)
		lastBaseIdx := -1
		for _, d := range decls {
			byKey[d.key] = d
			if idx, inBase := baseIndex[d.key]; inBase {
				if idx < lastBaseIdx {
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], d)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(oursDecls)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(theirsDecls)
	if !ok {
		return nil, false
	}

	addedTheirs := map[string]tsDecl{}
	for _, slot := range theirsSlots {
		for _, d := range slot {
			addedTheirs[d.key] = d
		}
	}
	addedOurs := map[string]tsDecl{}
	for _, slot := range oursSlots {
		for _, d := range slot {
			addedOurs[d.key] = d
		}
	}

	// Pre-check conflicting concurrent additions with same key.
	for k, od := range addedOurs {
		if td, exists := addedTheirs[k]; exists && td.normSrc != od.normSrc {
			if od.kind != tsDeclNamedExport || td.kind != tsDeclNamedExport {
				return nil, false
			}
		}
	}

	var out []tsDecl
	emittedKeys := map[string]struct{}{}
	emittedSymbols := map[string]struct{}{}

	emit := func(d tsDecl) bool {
		if _, dup := emittedKeys[d.key]; dup {
			return false
		}
		for _, sym := range d.symbols {
			if _, dup := emittedSymbols[sym]; dup {
				return false
			}
			emittedSymbols[sym] = struct{}{}
		}
		emittedKeys[d.key] = struct{}{}
		out = append(out, d)
		return true
	}

	emitSlot := func(slotIdx int) bool {
		for _, td := range theirsSlots[slotIdx] {
			if od, bothAdded := addedOurs[td.key]; bothAdded && td.normSrc != od.normSrc {
				comb, ok := mergeTwoAddedTSNamedExports(od, td)
				if !ok || !emit(comb) {
					return false
				}
				continue
			}
			if !emit(td) {
				return false
			}
		}
		for _, od := range oursSlots[slotIdx] {
			if _, dup := addedTheirs[od.key]; dup {
				continue // already emitted (or merged) from theirs
			}
			if !emit(od) {
				return false
			}
		}
		return true
	}

	for i, bd := range baseDecls {
		if !emitSlot(i) {
			return nil, false
		}
		od, inOurs := oursByKey[bd.key]
		td, inTheirs := theirsByKey[bd.key]

		switch {
		case !inOurs && !inTheirs:
			// Both deleted.
		case !inOurs && inTheirs:
			if td.normSrc != bd.normSrc {
				return nil, false
			}
		case inOurs && !inTheirs:
			if od.normSrc != bd.normSrc {
				return nil, false
			}
		default:
			oursChanged := od.normSrc != bd.normSrc
			theirsChanged := td.normSrc != bd.normSrc
			switch {
			case !oursChanged && !theirsChanged:
				if !emit(bd) {
					return nil, false
				}
			case oursChanged && !theirsChanged:
				if !emit(od) {
					return nil, false
				}
			case !oursChanged && theirsChanged:
				if !emit(td) {
					return nil, false
				}
			case od.normSrc == td.normSrc:
				if !emit(od) {
					return nil, false
				}
			default:
				if bd.kind == tsDeclNamedExport && od.kind == tsDeclNamedExport && td.kind == tsDeclNamedExport {
					comb, keep, ok := mergeThreeWayTSNamedExport(bd, od, td)
					if !ok {
						return nil, false
					}
					if keep && !emit(comb) {
						return nil, false
					}
					continue
				}
				if (bd.kind == tsDeclClass && od.kind == tsDeclClass && td.kind == tsDeclClass) ||
					(bd.kind == tsDeclInterface && od.kind == tsDeclInterface && td.kind == tsDeclInterface) {
					if merged, ok := mergeTSMatchingContainer(bd, od, td); ok {
						if !emit(merged) {
							return nil, false
						}
						continue
					}
				}
				if merged, ok := tryMergeTSFuncDeclLiterals(bd, od, td, isJSX); ok {
					if !emit(merged) {
						return nil, false
					}
					continue
				}
				return nil, false
			}
		}
	}

	if !emitSlot(len(baseDecls)) {
		return nil, false
	}
	return out, true
}

// ---------------------------------------------------------------------------
// TS/JS Class & Interface Member Parsing and Recursive 3-Way Merging
// ---------------------------------------------------------------------------

type tsMemberMeta struct {
	isMethod   bool
	hasBody    bool
	isOverload bool
	isField    bool
}

type parsedTSContainerBody struct {
	members        []systemsDecl
	hasUnattached  bool
	hasDupKeys     bool
	memberIndent   string
	singleLineJoin bool // true if consecutive single-line fields/props had no blank line
}

func isTSMemberModifierKeyword(val string) bool {
	switch val {
	case "public", "private", "protected", "readonly", "static", "abstract", "override", "declare", "async", "accessor":
		return true
	}
	return false
}

func isTSMemberNameContinuation(tok tsToken) bool {
	if tok.kind == tsTokPunct {
		switch tok.val {
		case "(", "<", ":", "=", "?", "!", ";", ",", "}", "{":
			return false
		}
	}
	return true
}

func isTSMemberModifierAt(tokens []tsToken, idx int) bool {
	if idx+1 >= len(tokens) || tokens[idx].kind != tsTokIdent {
		return false
	}
	if !isTSMemberModifierKeyword(tokens[idx].val) {
		return false
	}
	next := tokens[idx+1]
	// Modifiers must be followed by another modifier, `*`, `#`, `[`, ident, string, or number.
	if next.kind == tsTokPunct {
		return next.val == "*" || next.val == "#" || next.val == "["
	}
	return next.kind == tsTokIdent || next.kind == tsTokString || next.kind == tsTokNumber
}

func isTSAccessorKeywordAt(tokens []tsToken, idx int) bool {
	if idx+1 >= len(tokens) || tokens[idx].kind != tsTokIdent {
		return false
	}
	if tokens[idx].val != "get" && tokens[idx].val != "set" {
		return false
	}
	next := tokens[idx+1]
	if next.precededByNewline {
		return false
	}
	if !isTSMemberNameContinuation(next) {
		return false
	}
	if next.kind == tsTokPunct {
		return next.val == "#" || next.val == "["
	}
	return next.kind == tsTokIdent || next.kind == tsTokString || next.kind == tsTokNumber
}

func isTSClassMemberStartToken(tokens []tsToken, idx int, isInterface bool) bool {
	if idx >= len(tokens) {
		return false
	}
	tok := tokens[idx]
	if tok.kind == tsTokPunct {
		switch tok.val {
		case "@", "#", "*", "[":
			return true
		case "(", "<":
			return isInterface
		}
		return false
	}
	return tok.kind == tsTokIdent || tok.kind == tsTokString || tok.kind == tsTokNumber
}

func scanTSClassMethodEnd(tokens []tsToken, startIdx int, isInterface bool) (endIdx int, hasBody bool, ok bool) {
	i := startIdx
	// Optional generic type parameters `<T extends ...>`.
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "<" {
		if closeAngle, ok := skipTSTypeAngleGroup(tokens, i); ok {
			i = closeAngle + 1
		}
	}
	// Parameter list `(...)`.
	if i >= len(tokens) || tokens[i].kind != tsTokPunct || tokens[i].val != "(" {
		return 0, false, false
	}
	closeParen, ok := tsFindMatchingDelim(tokens, i, "(", ")")
	if !ok {
		return 0, false, false
	}
	i = closeParen + 1

	inReturnType := false
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ":" {
		inReturnType = true
		i++
	}

	for ; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 {
			if t.kind == tsTokPunct && t.val == "<" && inReturnType {
				if closeAngle, ok := skipTSTypeAngleGroup(tokens, i); ok {
					i = closeAngle
					continue
				}
			}
			if t.kind == tsTokPunct && t.val == "{" {
				if inReturnType && i > startIdx && isTSTypeBracePrefix(tokens[i-1]) {
					closeTypeBrace, ok := tsFindMatchingBrace(tokens, i)
					if !ok {
						return 0, false, false
					}
					i = closeTypeBrace
					continue
				}
				if isInterface {
					return 0, false, false
				}
				closeIdx, ok := tsFindMatchingBrace(tokens, i)
				if !ok {
					return 0, false, false
				}
				if closeIdx+1 < len(tokens) && tokens[closeIdx+1].kind == tsTokPunct && tokens[closeIdx+1].val == ";" && !tokens[closeIdx+1].precededByNewline {
					return closeIdx + 1, true, true
				}
				return closeIdx, true, true
			}
			if t.kind == tsTokPunct && (t.val == ";" || (isInterface && t.val == ",")) {
				return i, false, true
			}
			if i > startIdx && t.precededByNewline && !isTSTrailContinuation(tokens[i-1]) && !isTSLeadContinuation(t) && isTSClassMemberStartToken(tokens, i, isInterface) {
				return i - 1, false, true
			}
		}
	}
	return len(tokens) - 1, false, true
}

func scanTSClassFieldEnd(tokens []tsToken, startIdx int, isInterface bool) int {
	for i := startIdx; i < len(tokens); i++ {
		tok := tokens[i]
		atZero := tok.braceDepth == 0 && tok.parenDepth == 0 && tok.bracketDepth == 0
		if tok.kind == tsTokTemplateHead || tok.kind == tsTokTemplateMiddle {
			atZero = false
		}
		if tok.kind == tsTokPunct && (tok.val == "{" || tok.val == "(" || tok.val == "[") {
			atZero = false
		}
		if !atZero {
			continue
		}
		if tok.kind == tsTokPunct && (tok.val == ";" || (isInterface && tok.val == ",")) {
			return i
		}
		if i+1 >= len(tokens) {
			return i
		}
		next := tokens[i+1]
		if !next.precededByNewline {
			continue
		}
		if !isTSTrailContinuation(tok) && !isTSLeadContinuation(next) {
			return i
		}
	}
	return len(tokens) - 1
}

func normalizeTSTokensCompact(tokens []tsToken) string {
	var b strings.Builder
	for i, t := range tokens {
		if i > 0 {
			prev := tokens[i-1]
			if prev.kind == tsTokIdent && t.kind == tsTokIdent {
				b.WriteByte(' ')
			}
		}
		b.WriteString(t.val)
	}
	return b.String()
}

func parseTSContainerBody(bodySrc []byte, isJSX bool, isInterface bool) (*parsedTSContainerBody, bool) {
	tokens, comments, ok := lexTSJS(string(bodySrc), isJSX)
	if !ok {
		return nil, false
	}

	res := &parsedTSContainerBody{}
	seenKeys := map[string]struct{}{}
	n := len(tokens)
	idx := 0

	for idx < n {
		// Skip empty stray semicolons inside class/interface body.
		if tokens[idx].kind == tsTokPunct && tokens[idx].val == ";" {
			idx++
			continue
		}

		memberStartIdx := idx
		i := idx

		// Consume attached decorators on class members (`@Foo`, `@Bar(...)`).
		hasDecorators := false
		for !isInterface && i < n && tokens[i].kind == tsTokPunct && tokens[i].val == "@" {
			hasDecorators = true
			i++
			if i >= n || tokens[i].kind != tsTokIdent {
				return nil, false
			}
			i++
			for i+1 < n && tokens[i].kind == tsTokPunct && tokens[i].val == "." && tokens[i+1].kind == tsTokIdent {
				i += 2
			}
			if i < n && tokens[i].kind == tsTokPunct && tokens[i].val == "(" {
				closeIdx, ok := tsFindMatchingDelim(tokens, i, "(", ")")
				if !ok {
					return nil, false
				}
				i = closeIdx + 1
			}
		}
		if i >= n {
			return nil, false
		}

		// Static initialization block: `static { ... }`
		if !isInterface && !hasDecorators && tokens[i].kind == tsTokIdent && tokens[i].val == "static" &&
			i+1 < n && tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "{" {
			closeIdx, ok := tsFindMatchingBrace(tokens, i+1)
			if !ok {
				return nil, false
			}
			leadStart, _ := tsFindAttachedLeadingComments(bodySrc, comments, tokens, memberStartIdx)
			trailEnd, _ := tsFindTrailingLineComment(bodySrc, comments, tokens[closeIdx].end)
			endOff := tsExtendToLineEndBytes(bodySrc, trailEnd)
			raw := strings.TrimRight(string(bodySrc[leadStart:endOff]), "\n")
			if res.memberIndent == "" {
				res.memberIndent = tsPyLeadingIndentAtOffset(bodySrc, tokens[memberStartIdx].start)
			}
			key := "static_block"
			if _, dup := seenKeys[key]; dup {
				res.hasDupKeys = true
			}
			seenKeys[key] = struct{}{}
			res.members = append(res.members, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     raw,
				normSrc: strings.TrimSpace(raw),
				start:   leadStart,
				end:     endOff,
				meta:    tsMemberMeta{hasBody: true},
			})
			idx = closeIdx + 1
			continue
		}

		// Parse member modifiers.
		isStatic := false
		isAbstract := false
		isDeclare := false
		for i < n && isTSMemberModifierAt(tokens, i) {
			switch tokens[i].val {
			case "static":
				isStatic = true
			case "abstract":
				isAbstract = true
			case "declare":
				isDeclare = true
			}
			i++
		}

		// Parse optional `get` / `set` accessor keyword.
		isGetter := false
		isSetter := false
		if !isInterface && i < n && isTSAccessorKeywordAt(tokens, i) {
			if tokens[i].val == "get" {
				isGetter = true
			} else {
				isSetter = true
			}
			i++
		}

		// Optional generator `*`.
		if !isInterface && i < n && tokens[i].kind == tsTokPunct && tokens[i].val == "*" {
			i++
		}
		if i >= n {
			return nil, false
		}

		var key string
		var syms []string
		var endIdx int
		var meta tsMemberMeta

		// Interface call signature: `(x: T): R;` or `<T>(x: T): R;`
		if isInterface && tokens[i].kind == tsTokPunct && (tokens[i].val == "(" || tokens[i].val == "<") {
			eIdx, _, ok := scanTSClassMethodEnd(tokens, i, true)
			if !ok {
				return nil, false
			}
			endIdx = eIdx
			key = "call_sig"
			syms = []string{key}
			meta = tsMemberMeta{isMethod: true}
		} else if isInterface && tokens[i].kind == tsTokIdent && tokens[i].val == "new" &&
			i+1 < n && tokens[i+1].kind == tsTokPunct && (tokens[i+1].val == "(" || tokens[i+1].val == "<") {
			// Interface construct signature: `new (x: T): Foo;`
			eIdx, _, ok := scanTSClassMethodEnd(tokens, i+1, true)
			if !ok {
				return nil, false
			}
			endIdx = eIdx
			key = "new_sig"
			syms = []string{key}
			meta = tsMemberMeta{isMethod: true}
		} else {
			// Regular, private (`#foo`), computed (`[expr]`), index signature (`[k: string]: T`), string, or numeric member name.
			var name string
			isIndexSig := false
			if tokens[i].kind == tsTokPunct && tokens[i].val == "[" {
				closeBracket, ok := tsFindMatchingDelim(tokens, i, "[", "]")
				if !ok {
					return nil, false
				}
				inner := tokens[i+1 : closeBracket]
				for _, tk := range inner {
					if tk.braceDepth == 0 && tk.parenDepth == 0 && tk.bracketDepth == 1 && tk.kind == tsTokPunct && tk.val == ":" {
						isIndexSig = true
						break
					}
				}
				name = "[" + normalizeTSTokensCompact(inner) + "]"
				i = closeBracket + 1
			} else if tokens[i].kind == tsTokPunct && tokens[i].val == "#" && i+1 < n && tokens[i+1].kind == tsTokIdent {
				name = "#" + tokens[i+1].val
				i += 2
			} else if tokens[i].kind == tsTokIdent || tokens[i].kind == tsTokString || tokens[i].kind == tsTokNumber {
				name = tokens[i].val
				i++
			} else {
				return nil, false
			}

			// Optional `?` or `!` modifier after member name.
			if i < n && tokens[i].kind == tsTokPunct && (tokens[i].val == "?" || tokens[i].val == "!") && !tokens[i].precededByNewline {
				i++
			}

			prefix := ""
			if isStatic {
				prefix = "static:"
			}

			if isIndexSig {
				endIdx = scanTSClassFieldEnd(tokens, i, isInterface)
				key = prefix + "index:" + name
				syms = []string{key}
				meta = tsMemberMeta{isField: true, hasBody: true}
			} else if i < n && tokens[i].kind == tsTokPunct && (tokens[i].val == "(" || tokens[i].val == "<") && !tokens[i].precededByNewline {
				eIdx, hasBody, ok := scanTSClassMethodEnd(tokens, i, isInterface)
				if !ok {
					return nil, false
				}
				endIdx = eIdx
				if name == "constructor" && !isStatic && !isGetter && !isSetter && !isInterface {
					key = "constructor"
					syms = []string{key}
				} else if isGetter {
					key = prefix + "get:" + name
					syms = []string{key}
				} else if isSetter {
					key = prefix + "set:" + name
					syms = []string{key}
				} else {
					key = prefix + "member:" + name
					syms = []string{prefix + "member:" + name, prefix + "get:" + name, prefix + "set:" + name}
				}
				meta = tsMemberMeta{
					isMethod:   true,
					hasBody:    hasBody,
					isOverload: !hasBody && !isAbstract && !isDeclare && !isInterface,
				}
			} else {
				// Class field or interface property (including arrow-function fields `foo = () => { ... }`).
				if isGetter || isSetter {
					return nil, false
				}
				if i >= n || tokens[i].precededByNewline {
					endIdx = i - 1
				} else {
					endIdx = scanTSClassFieldEnd(tokens, i, isInterface)
				}
				key = prefix + "member:" + name
				syms = []string{prefix + "member:" + name, prefix + "get:" + name, prefix + "set:" + name}
				meta = tsMemberMeta{isField: true, hasBody: true}
			}
		}

		// Reject multiple members jammed on the same line (ambiguous formatting/ASI).
		if endIdx+1 < n && !tokens[endIdx+1].precededByNewline {
			if !(tokens[endIdx+1].kind == tsTokPunct && tokens[endIdx+1].val == ";") {
				return nil, false
			}
		}

		leadStart, _ := tsFindAttachedLeadingComments(bodySrc, comments, tokens, memberStartIdx)
		trailEnd, _ := tsFindTrailingLineComment(bodySrc, comments, tokens[endIdx].end)
		endOff := tsExtendToLineEndBytes(bodySrc, trailEnd)
		raw := strings.TrimRight(string(bodySrc[leadStart:endOff]), "\n")

		if res.memberIndent == "" {
			res.memberIndent = tsPyLeadingIndentAtOffset(bodySrc, tokens[memberStartIdx].start)
		}

		if _, dup := seenKeys[key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[key] = struct{}{}

		res.members = append(res.members, systemsDecl{
			key:     key,
			symbols: syms,
			src:     raw,
			normSrc: strings.TrimSpace(raw),
			start:   leadStart,
			end:     endOff,
			meta:    meta,
		})
		idx = endIdx + 1
	}

	// Check for any unattached floating comments between or after members inside the container.
	for _, c := range comments {
		covered := false
		for _, m := range res.members {
			if c.start >= m.start && c.start < m.end {
				covered = true
				break
			}
		}
		if !covered {
			res.hasUnattached = true
			break
		}
	}

	// Detect whether consecutive single-line fields/interface props are packed without blank lines.
	for k := 1; k < len(res.members); k++ {
		prevMeta, _ := res.members[k-1].meta.(tsMemberMeta)
		curMeta, _ := res.members[k].meta.(tsMemberMeta)
		if (prevMeta.isField || isInterface) && (curMeta.isField || isInterface) &&
			!strings.Contains(res.members[k-1].src, "\n") && !strings.Contains(res.members[k].src, "\n") {
			gap := bodySrc[res.members[k-1].end:res.members[k].start]
			if bytes.Count(gap, []byte("\n")) == 0 {
				res.singleLineJoin = true
				break
			}
		}
	}

	return res, true
}

func reindentPreservingRelative(raw, targetIndent string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(strings.Trim(raw, "\n"), "\n")
	if len(lines) == 0 {
		return ""
	}
	// Detect the leading whitespace of the first non-empty line (preserved from line start).
	ownIndent := ""
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		ws := 0
		for ws < len(line) && (line[ws] == ' ' || line[ws] == '\t') {
			ws++
		}
		ownIndent = line[:ws]
		break
	}
	var out []string
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			out = append(out, "")
			continue
		}
		if ownIndent != "" && strings.HasPrefix(line, ownIndent) {
			out = append(out, targetIndent+line[len(ownIndent):])
		} else {
			out = append(out, targetIndent+strings.TrimLeft(line, " \t"))
		}
	}
	return strings.Join(out, "\n")
}

func mergeTSMatchingContainer(bd, od, td tsDecl) (tsDecl, bool) {
	if bd.kind != od.kind || bd.kind != td.kind {
		return tsDecl{}, false
	}
	isInterface := bd.kind == tsDeclInterface

	// Merge container header (comments, decorators, export, abstract, class/interface Name extends/implements).
	mergedHeader := bd.containerHeaderRaw
	switch {
	case od.containerHeaderNorm == bd.containerHeaderNorm && td.containerHeaderNorm == bd.containerHeaderNorm:
		mergedHeader = bd.containerHeaderRaw
	case od.containerHeaderNorm != bd.containerHeaderNorm && td.containerHeaderNorm == bd.containerHeaderNorm:
		mergedHeader = od.containerHeaderRaw
	case td.containerHeaderNorm != bd.containerHeaderNorm && od.containerHeaderNorm == bd.containerHeaderNorm:
		mergedHeader = td.containerHeaderRaw
	case od.containerHeaderNorm == td.containerHeaderNorm:
		mergedHeader = od.containerHeaderRaw
	default:
		return tsDecl{}, false
	}

	mergedSuffix, ok := mergeString3(bd.closeSuffix, od.closeSuffix, td.closeSuffix)
	if !ok {
		return tsDecl{}, false
	}

	bBody, ok := parseTSContainerBody(bd.srcBytes[bd.openBraceOffset+1:bd.closeBraceOffset], bd.isJSX, isInterface)
	if !ok {
		return tsDecl{}, false
	}
	oBody, ok := parseTSContainerBody(od.srcBytes[od.openBraceOffset+1:od.closeBraceOffset], od.isJSX, isInterface)
	if !ok {
		return tsDecl{}, false
	}
	tBody, ok := parseTSContainerBody(td.srcBytes[td.openBraceOffset+1:td.closeBraceOffset], td.isJSX, isInterface)
	if !ok {
		return tsDecl{}, false
	}

	if bBody.hasUnattached || oBody.hasUnattached || tBody.hasUnattached {
		return tsDecl{}, false
	}
	if bBody.hasDupKeys || oBody.hasDupKeys || tBody.hasDupKeys {
		return tsDecl{}, false
	}

	var mergeMember func(b, o, t systemsDecl) (systemsDecl, bool)
	if !isInterface {
		mergeMember = func(b, o, t systemsDecl) (systemsDecl, bool) {
			return tryMergeTSMethodLiterals(b, o, t, bd.isJSX)
		}
	}
	mergedMembers, ok := mergeSystemsDecls(bBody.members, oBody.members, tBody.members, mergeMember)
	if !ok {
		return tsDecl{}, false
	}

	memberIndent := bBody.memberIndent
	if memberIndent == "" {
		memberIndent = oBody.memberIndent
	}
	if memberIndent == "" {
		memberIndent = tBody.memberIndent
	}
	if memberIndent == "" {
		memberIndent = bd.indent + "  "
	}

	var bodyBuf bytes.Buffer
	for i, m := range mergedMembers {
		if i > 0 {
			prevMeta, _ := mergedMembers[i-1].meta.(tsMemberMeta)
			curMeta, _ := m.meta.(tsMemberMeta)
			if bBody.singleLineJoin && (prevMeta.isField || isInterface) && (curMeta.isField || isInterface) &&
				!strings.Contains(mergedMembers[i-1].src, "\n") && !strings.Contains(m.src, "\n") {
				// Keep packed single-line fields/interface properties without blank lines.
			} else {
				bodyBuf.WriteByte('\n')
			}
		}
		bodyBuf.WriteString(reindentPreservingRelative(m.src, memberIndent))
		bodyBuf.WriteByte('\n')
	}

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteString(" {\n")
	buf.Write(bodyBuf.Bytes())
	buf.WriteString(bd.indent)
	buf.WriteByte('}')
	if mergedSuffix != "" {
		if !strings.HasPrefix(mergedSuffix, ";") {
			buf.WriteByte(' ')
		}
		buf.WriteString(strings.TrimSpace(mergedSuffix))
	}

	mergedSrc := strings.TrimRight(buf.String(), "\n")
	// Self-verify merged container lexes cleanly and its body parses with zero duplicate members.
	if _, _, ok := lexTSJS(mergedSrc, bd.isJSX); !ok {
		return tsDecl{}, false
	}
	recheck, ok := parseTSContainerBody(bodyBuf.Bytes(), bd.isJSX, isInterface)
	if !ok || recheck.hasDupKeys {
		return tsDecl{}, false
	}

	res := bd
	res.src = mergedSrc
	res.normSrc = strings.TrimSpace(mergedSrc)
	return res, true
}

func mergeThreeWayTSNamedExport(b, o, t tsDecl) (tsDecl, bool, bool) {
	if b.hasInnerComment || o.hasInnerComment || t.hasInnerComment {
		return tsDecl{}, false, false
	}
	leadDoc, ok := tsPyMergeOptionalString3(b.leadingDoc, o.leadingDoc, t.leadingDoc)
	if !ok {
		return tsDecl{}, false, false
	}
	trailCmt, ok := tsPyMergeOptionalString3(b.trailingComment, o.trailingComment, t.trailingComment)
	if !ok {
		return tsDecl{}, false, false
	}
	specs, ok := mergeTSNamedSpecs3(b.namedSpecs, o.namedSpecs, t.namedSpecs)
	if !ok {
		return tsDecl{}, false, false
	}
	if len(specs) == 0 {
		return tsDecl{}, false, true
	}
	res := b
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.namedSpecs = specs
	res.multiline = b.multiline || o.multiline || t.multiline
	res.symbols = make([]string, 0, len(specs))
	for _, sp := range specs {
		if res.isTypeOnly || sp.isType {
			res.symbols = append(res.symbols, "export-type:"+sp.local)
		} else {
			res.symbols = append(res.symbols, "export:"+sp.local)
		}
	}
	res.src = renderTSNamedExportDecl(res)
	res.normSrc = strings.TrimSpace(res.src)
	return res, true, true
}

func mergeTwoAddedTSNamedExports(o, t tsDecl) (tsDecl, bool) {
	if o.kind != tsDeclNamedExport || t.kind != tsDeclNamedExport {
		return tsDecl{}, false
	}
	if o.hasInnerComment || t.hasInnerComment {
		return tsDecl{}, false
	}
	leadDoc, ok := tsPyMergeOptionalString2(o.leadingDoc, t.leadingDoc)
	if !ok {
		return tsDecl{}, false
	}
	trailCmt, ok := tsPyMergeOptionalString2(o.trailingComment, t.trailingComment)
	if !ok {
		return tsDecl{}, false
	}
	specs, ok := mergeTSNamedSpecs3(nil, o.namedSpecs, t.namedSpecs)
	if !ok || len(specs) == 0 {
		return tsDecl{}, false
	}
	res := t
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.namedSpecs = specs
	res.multiline = o.multiline || t.multiline
	res.symbols = make([]string, 0, len(specs))
	for _, sp := range specs {
		if res.isTypeOnly || sp.isType {
			res.symbols = append(res.symbols, "export-type:"+sp.local)
		} else {
			res.symbols = append(res.symbols, "export:"+sp.local)
		}
	}
	res.src = renderTSNamedExportDecl(res)
	res.normSrc = strings.TrimSpace(res.src)
	return res, true
}

func detectTSDeclSeparator(b *parsedTSFile) string {
	return "\n\n"
}

func detectTSBarrelSeparator(b *parsedTSFile) string {
	for i := 1; i < len(b.decls); i++ {
		if b.decls[i].kind == tsDeclNamedExport && b.decls[i-1].kind == tsDeclNamedExport {
			gap := b.src[b.decls[i-1].end:b.decls[i].start]
			if bytes.Count(gap, []byte("\n")) == 0 {
				return "\n"
			}
			return "\n\n"
		}
	}
	return "\n"
}

func assembleAndVerifyTS(filePath string, header, imports, postImport, body []byte, verifyDecls bool) ([]byte, bool) {
	var buf bytes.Buffer
	writeSection := func(sec []byte, needsBlankBefore bool) {
		if len(sec) == 0 {
			return
		}
		if buf.Len() > 0 {
			if buf.Bytes()[buf.Len()-1] != '\n' {
				buf.WriteByte('\n')
			}
			if needsBlankBefore {
				// Ensure a blank line between sections unless already present.
				b := buf.Bytes()
				hasTrailingBlank := len(b) >= 2 && b[len(b)-2] == '\n'
				hasLeadingBlank := sec[0] == '\n'
				if !hasTrailingBlank && !hasLeadingBlank {
					buf.WriteByte('\n')
				}
			}
		}
		buf.Write(sec)
	}

	if len(header) > 0 {
		buf.Write(header)
	}
	if len(bytes.TrimSpace(imports)) > 0 {
		writeSection(bytes.TrimLeft(imports, "\n"), len(bytes.TrimSpace(header)) > 0)
	}
	if len(bytes.TrimSpace(postImport)) > 0 {
		writeSection(bytes.TrimLeft(postImport, "\n"), buf.Len() > 0)
	}
	if len(bytes.TrimSpace(body)) > 0 {
		writeSection(bytes.TrimLeft(body, "\n"), buf.Len() > 0)
	} else if len(body) > 0 && buf.Len() == 0 {
		buf.Write(body)
	}

	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}

	parsed, ok := parseTSFileForMerge(filePath, out)
	if !ok {
		return nil, false
	}
	if !validateMergedTSImports(parsed.imports) {
		return nil, false
	}
	if verifyDecls && parsed.hasDupDeclKeys {
		return nil, false
	}
	return out, true
}

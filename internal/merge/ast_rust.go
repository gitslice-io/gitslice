package merge

import (
	"bytes"
	"sort"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// Shared ordered declaration/item 3-way structural merge helper
// ---------------------------------------------------------------------------

type systemsDecl struct {
	key     string
	symbols []string
	src     string
	normSrc string
	start   int
	end     int
	meta    any
}

func normalizeSystemsSrc(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(s)
}

func hasNulByte(b []byte) bool {
	return bytes.IndexByte(b, 0) >= 0
}

// mergeSystemsDecls performs a deterministic, fail-safe 3-way merge of ordered
// structural declarations/members. It mirrors mergeGoDecls and supports an
// optional mergeSameKey callback for recursive member merging inside a
// matching container (e.g. Java/C# class or C++ namespace).
func mergeSystemsDecls(
	baseDecls, oursDecls, theirsDecls []systemsDecl,
	mergeSameKey func(b, o, t systemsDecl) (systemsDecl, bool),
) ([]systemsDecl, bool) {
	baseIndex := make(map[string]int, len(baseDecls))
	for i, d := range baseDecls {
		if d.key == "" {
			return nil, false
		}
		if _, dup := baseIndex[d.key]; dup {
			return nil, false
		}
		baseIndex[d.key] = i
	}

	indexSide := func(decls []systemsDecl) (map[string]systemsDecl, [][]systemsDecl, bool) {
		byKey := make(map[string]systemsDecl, len(decls))
		slots := make([][]systemsDecl, len(baseDecls)+1)
		lastBaseIdx := -1
		for _, d := range decls {
			if d.key == "" {
				return nil, nil, false
			}
			if _, dup := byKey[d.key]; dup {
				return nil, nil, false
			}
			byKey[d.key] = d
			if idx, inBase := baseIndex[d.key]; inBase {
				if idx < lastBaseIdx {
					// Surviving base declarations were reordered; fail safe.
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

	// Detect additions with the same key on both sides across any slot.
	addedKeysTheirs := map[string]systemsDecl{}
	for _, slot := range theirsSlots {
		for _, d := range slot {
			addedKeysTheirs[d.key] = d
		}
	}
	for _, slot := range oursSlots {
		for _, d := range slot {
			if td, exists := addedKeysTheirs[d.key]; exists && td.normSrc != d.normSrc {
				return nil, false
			}
		}
	}

	var out []systemsDecl
	emittedKeys := map[string]struct{}{}
	emittedSymbols := map[string]struct{}{}

	emit := func(d systemsDecl) bool {
		if _, dup := emittedKeys[d.key]; dup {
			return false
		}
		for _, sym := range d.symbols {
			if sym == "" {
				continue
			}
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
			if !emit(td) {
				return false
			}
		}
		for _, od := range oursSlots[slotIdx] {
			if td, dup := addedKeysTheirs[od.key]; dup {
				if td.normSrc != od.normSrc {
					return false
				}
				continue // already emitted from theirs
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
				return nil, false // ours deleted, theirs modified
			}
		case inOurs && !inTheirs:
			if od.normSrc != bd.normSrc {
				return nil, false // theirs deleted, ours modified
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
				if mergeSameKey != nil {
					if merged, ok := mergeSameKey(bd, od, td); ok {
						if !emit(merged) {
							return nil, false
						}
						continue
					}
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
// Rust (.rs) pure-Go lexer, structural parser, and 3-way auto-merger
// ---------------------------------------------------------------------------

type rsTokKind int

const (
	rsTokIdent rsTokKind = iota
	rsTokLifetime
	rsTokString
	rsTokChar
	rsTokNumber
	rsTokPunct
	rsTokComment // //, ///, //!, /* */, /** */, /*! */
)

type rsToken struct {
	kind  rsTokKind
	text  string
	start int
	end   int
	// comment subtypes
	isInnerDoc bool
	isOuterDoc bool
}

func lexRust(src []byte) ([]rsToken, bool) {
	if hasNulByte(src) {
		return nil, false
	}
	n := len(src)
	var toks []rsToken
	var delimStack []byte

	i := 0
	for i < n {
		c := src[i]
		// Skip whitespace.
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}

		// Line comment: //, ///, //!
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			txt := string(src[start:i])
			isOuter := strings.HasPrefix(txt, "///") && !strings.HasPrefix(txt, "////")
			isInner := strings.HasPrefix(txt, "//!")
			toks = append(toks, rsToken{
				kind:       rsTokComment,
				text:       txt,
				start:      start,
				end:        i,
				isOuterDoc: isOuter,
				isInnerDoc: isInner,
			})
			continue
		}

		// Nested block comment: /* ... /* ... */ ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			i += 2
			depth := 1
			for i < n && depth > 0 {
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth != 0 {
				return nil, false
			}
			txt := string(src[start:i])
			isOuter := strings.HasPrefix(txt, "/**") && !strings.HasPrefix(txt, "/***") && txt != "/**/"
			isInner := strings.HasPrefix(txt, "/*!")
			toks = append(toks, rsToken{
				kind:       rsTokComment,
				text:       txt,
				start:      start,
				end:        i,
				isOuterDoc: isOuter,
				isInnerDoc: isInner,
			})
			continue
		}

		// Raw strings: r"...", r#"..."#, br"...", br#"..."#, cr"...", cr#"..."#
		if (c == 'r' || ((c == 'b' || c == 'c') && i+1 < n && src[i+1] == 'r')) && isRustRawStringStart(src, i) {
			start := i
			if c == 'b' || c == 'c' {
				i += 2
			} else {
				i++
			}
			hashes := 0
			for i < n && src[i] == '#' {
				hashes++
				i++
			}
			if i >= n || src[i] != '"' {
				return nil, false
			}
			i++ // skip opening '"'
			closed := false
			for i < n {
				if src[i] == '"' {
					j := i + 1
					matched := 0
					for matched < hashes && j < n && src[j] == '#' {
						matched++
						j++
					}
					if matched == hashes {
						i = j
						closed = true
						break
					}
				}
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, rsToken{kind: rsTokString, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Byte / C string: b"...", c"..."
		if (c == 'b' || c == 'c') && i+1 < n && src[i+1] == '"' {
			start := i
			end, ok := scanRustQuotedString(src, i+1)
			if !ok {
				return nil, false
			}
			i = end
			toks = append(toks, rsToken{kind: rsTokString, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Byte char literal: b'...'
		if c == 'b' && i+1 < n && src[i+1] == '\'' {
			start := i
			end, ok := scanRustCharLiteral(src, i+1)
			if !ok {
				return nil, false
			}
			i = end
			toks = append(toks, rsToken{kind: rsTokChar, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Normal string: "..."
		if c == '"' {
			start := i
			end, ok := scanRustQuotedString(src, i)
			if !ok {
				return nil, false
			}
			i = end
			toks = append(toks, rsToken{kind: rsTokString, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Char literal vs lifetime: 'a' vs 'a / 'static / '_ / 'r#ident
		if c == '\'' {
			start := i
			if end, ok := scanRustCharLiteral(src, i); ok {
				i = end
				toks = append(toks, rsToken{kind: rsTokChar, text: string(src[start:i]), start: start, end: i})
				continue
			}
			// Must be a lifetime: 'ident or '_ or 'r#ident
			j := i + 1
			if j+1 < n && src[j] == 'r' && src[j+1] == '#' {
				j += 2
			}
			if j >= n || !isIdentStart(src[j]) {
				return nil, false
			}
			j++
			for j < n && isIdentCont(src[j]) {
				j++
			}
			i = j
			toks = append(toks, rsToken{kind: rsTokLifetime, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Raw identifier: r#ident
		if c == 'r' && i+2 < n && src[i+1] == '#' && isIdentStart(src[i+2]) {
			start := i
			i += 3
			for i < n && isIdentCont(src[i]) {
				i++
			}
			toks = append(toks, rsToken{kind: rsTokIdent, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Regular identifier
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentCont(src[i]) {
				i++
			}
			toks = append(toks, rsToken{kind: rsTokIdent, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Number literal
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isIdentCont(src[i]) || (src[i] == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9')) {
				if (src[i] == 'e' || src[i] == 'E') && i+1 < n && (src[i+1] == '+' || src[i+1] == '-') {
					i += 2
					continue
				}
				i++
			}
			toks = append(toks, rsToken{kind: rsTokNumber, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Delimiters with balance verification
		switch c {
		case '{', '(', '[':
			delimStack = append(delimStack, c)
			toks = append(toks, rsToken{kind: rsTokPunct, text: string(c), start: i, end: i + 1})
			i++
			continue
		case '}', ')', ']':
			if len(delimStack) == 0 {
				return nil, false
			}
			top := delimStack[len(delimStack)-1]
			if (c == '}' && top != '{') || (c == ')' && top != '(') || (c == ']' && top != '[') {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, rsToken{kind: rsTokPunct, text: string(c), start: i, end: i + 1})
			i++
			continue
		}

		// Multi-char punctuation
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "::", "->", "=>", "..", "==", "!=", "<=", ">=", "&&", "||", "<<", ">>", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=":
				toks = append(toks, rsToken{kind: rsTokPunct, text: two, start: i, end: i + 2})
				i += 2
				continue
			}
		}

		// Single-char punctuation (reject non-ASCII garbage outside strings/comments)
		if c >= 0x80 {
			return nil, false
		}
		toks = append(toks, rsToken{kind: rsTokPunct, text: string(c), start: i, end: i + 1})
		i++
	}

	if len(delimStack) != 0 {
		return nil, false
	}
	return toks, true
}

func isRustRawStringStart(src []byte, i int) bool {
	n := len(src)
	if i >= n {
		return false
	}
	if (src[i] == 'b' || src[i] == 'c') && i+1 < n && src[i+1] == 'r' {
		i += 2
	} else if src[i] == 'r' {
		i++
	} else {
		return false
	}
	for i < n && src[i] == '#' {
		i++
	}
	return i < n && src[i] == '"'
}

func scanRustQuotedString(src []byte, start int) (int, bool) {
	n := len(src)
	if start >= n || src[start] != '"' {
		return 0, false
	}
	i := start + 1
	for i < n {
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == '"' {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func scanRustCharLiteral(src []byte, start int) (int, bool) {
	n := len(src)
	if start >= n || src[start] != '\'' {
		return 0, false
	}
	i := start + 1
	if i >= n || src[i] == '\'' || src[i] == '\n' || src[i] == '\r' {
		return 0, false
	}
	if src[i] == '\\' {
		i++
		if i >= n {
			return 0, false
		}
		switch src[i] {
		case 'n', 'r', 't', '\\', '0', '\'', '"':
			i++
		case 'x':
			if i+2 >= n {
				return 0, false
			}
			i += 3
		case 'u':
			if i+1 >= n || src[i+1] != '{' {
				return 0, false
			}
			i += 2
			for i < n && src[i] != '}' {
				i++
			}
			if i >= n {
				return 0, false
			}
			i++
		default:
			return 0, false
		}
		if i < n && src[i] == '\'' {
			return i + 1, true
		}
		return 0, false
	}
	_, size := utf8.DecodeRune(src[i:])
	if size <= 0 || i+size >= n {
		return 0, false
	}
	if src[i+size] == '\'' {
		return i + size + 1, true
	}
	return 0, false
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// ---------------------------------------------------------------------------
// Rust structural parser
// ---------------------------------------------------------------------------

type rsUseLeaf struct {
	vis          string // "", "pub", "pub(crate)", ...
	attrs        string // normalized outer attributes, empty if unattributed
	doc          string // leading doc/comments
	leadingColon bool
	segments     []string // e.g. ["std", "collections", "HashMap"] or ["std", "io", "self"] or ["std", "io", "*"]
	alias        string   // "", "Alias", or "_"
	isGlob       bool
	isSelf       bool
	rawStmt      string // original statement if attributed/doc'd
}

func (l rsUseLeaf) canonicalKey() string {
	var b strings.Builder
	b.WriteString(l.vis)
	b.WriteByte('|')
	b.WriteString(l.attrs)
	b.WriteByte('|')
	if l.leadingColon {
		b.WriteString("::")
	}
	b.WriteString(strings.Join(l.segments, "::"))
	if l.alias != "" {
		b.WriteString(" as ")
		b.WriteString(l.alias)
	}
	return b.String()
}

func (l rsUseLeaf) fullPath() string {
	p := strings.Join(l.segments, "::")
	if l.leadingColon {
		return "::" + p
	}
	return p
}

func (l rsUseLeaf) parentPath() string {
	if len(l.segments) <= 1 {
		if l.leadingColon {
			return "::"
		}
		return ""
	}
	p := strings.Join(l.segments[:len(l.segments)-1], "::")
	if l.leadingColon {
		return "::" + p
	}
	return p
}

func (l rsUseLeaf) localName() string {
	if l.isGlob {
		return ""
	}
	if l.alias != "" {
		if l.alias == "_" {
			return ""
		}
		return l.alias
	}
	if len(l.segments) == 0 {
		return ""
	}
	if l.isSelf {
		if len(l.segments) >= 2 {
			return l.segments[len(l.segments)-2]
		}
		return "self"
	}
	return l.segments[len(l.segments)-1]
}

type parsedRustFile struct {
	src           []byte
	header        []byte
	useStart      int
	useEnd        int
	useRaw        []byte
	uses          []rsUseLeaf
	hasUseBlock   bool
	bodyOffset    int
	postUse       []byte
	decls         []systemsDecl
	hasUnattached bool
	hasDupKeys    bool
}

func mergeRustAST(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseRustFileForMerge(base)
	if !ok {
		return nil, false
	}
	o, ok := parseRustFileForMerge(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseRustFileForMerge(theirs)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedUses, usesOK := mergeRustUses(b, o, t)
	if !usesOK {
		return nil, false
	}

	// Stage 1: If the non-use body merges cleanly at line level, combine the
	// structurally merged use block with the line-merged body so all comments
	// and formatting in the body are preserved verbatim.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if out, ok := assembleAndVerifyRust(mergedHeader, mergedUses, nil, mergedBody); ok {
			return out, true
		}
	}

	// Stage 2: Full top-level item 3-way structural merge.
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupKeys || o.hasDupKeys || t.hasDupKeys {
		return nil, false
	}

	mergedPostUse, postUseClean := diffutil.Merge3(b.postUse, o.postUse, t.postUse, "ours", "theirs")
	if !postUseClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeSystemsDecls(b.decls, o.decls, t.decls, mergeRustMatchingBlock)
	if !declsOK {
		return nil, false
	}

	var bodyBuf bytes.Buffer
	for i, d := range mergedDecls {
		if i > 0 {
			bodyBuf.WriteString("\n\n")
		}
		bodyBuf.WriteString(strings.TrimSpace(d.src))
	}
	if bodyBuf.Len() > 0 {
		bodyBuf.WriteByte('\n')
	}

	return assembleAndVerifyRust(mergedHeader, mergedUses, mergedPostUse, bodyBuf.Bytes())
}

func parseRustFileForMerge(src []byte) (*parsedRustFile, bool) {
	toks, ok := lexRust(src)
	if !ok {
		return nil, false
	}

	res := &parsedRustFile{
		src: src,
	}

	n := len(toks)
	idx := 0

	// Helper: check if there is a blank line between byte offsets a and b.
	hasBlankLineBetween := func(a, b int) bool {
		if a < 0 {
			a = 0
		}
		if b > len(src) {
			b = len(src)
		}
		if a >= b {
			return false
		}
		newlines := 0
		for k := a; k < b; k++ {
			if src[k] == '\n' {
				newlines++
				if newlines >= 2 {
					return true
				}
			}
		}
		return false
	}

	extendToLineEnd := func(off int) int {
		for off < len(src) && src[off] != '\n' {
			off++
		}
		if off < len(src) && src[off] == '\n' {
			off++
		}
		return off
	}

	skipBalanced := func(i int) (int, bool) {
		if i >= n {
			return 0, false
		}
		open := toks[i].text
		var closeDelim string
		switch open {
		case "{":
			closeDelim = "}"
		case "(":
			closeDelim = ")"
		case "[":
			closeDelim = "]"
		default:
			return 0, false
		}
		depth := 0
		for i < n {
			if toks[i].kind == rsTokPunct {
				if toks[i].text == open {
					depth++
				} else if toks[i].text == closeDelim {
					depth--
					if depth == 0 {
						return i + 1, true
					}
				}
			}
			i++
		}
		return 0, false
	}

	// 1. Parse file header: inner docs (//! / /*!), inner attributes (#![...]),
	// and leading comments separated by a blank line from the first item.
	headerEnd := 0
	for idx < n {
		if toks[idx].kind == rsTokComment {
			if toks[idx].isInnerDoc {
				headerEnd = extendToLineEnd(toks[idx].end)
				idx++
				continue
			}
			// Look ahead past consecutive comments to see if they precede an inner attribute or blank line.
			j := idx
			for j < n && toks[j].kind == rsTokComment && !toks[j].isInnerDoc {
				if j > idx && hasBlankLineBetween(toks[j-1].end, toks[j].start) {
					break
				}
				j++
			}
			// If followed by #![...] or blank line before next token, or EOF, these comments belong to header.
			if j >= n ||
				(toks[j].kind == rsTokComment && toks[j].isInnerDoc) ||
				(j+2 < n && toks[j].text == "#" && toks[j+1].text == "!" && toks[j+2].text == "[") ||
				hasBlankLineBetween(toks[j-1].end, toks[j].start) {
				headerEnd = extendToLineEnd(toks[j-1].end)
				idx = j
				continue
			}
			break
		}
		// Inner attribute: #![...]
		if idx+2 < n && toks[idx].kind == rsTokPunct && toks[idx].text == "#" &&
			toks[idx+1].kind == rsTokPunct && toks[idx+1].text == "!" &&
			toks[idx+2].kind == rsTokPunct && toks[idx+2].text == "[" {
			nextIdx, ok := skipBalanced(idx + 2)
			if !ok {
				return nil, false
			}
			headerEnd = extendToLineEnd(toks[nextIdx-1].end)
			idx = nextIdx
			continue
		}
		break
	}

	res.header = src[:headerEnd]
	res.useStart = headerEnd
	res.useEnd = headerEnd
	res.bodyOffset = headerEnd

	seenNonUse := false
	firstNonUseStart := len(src)
	seenKeys := map[string]struct{}{}
	lastNonUseEnd := -1

	// Parse top-level items (use statements first, then other items).
	for idx < n {
		// Collect leading comments before an item.
		commentStartIdx := idx
		for idx < n && toks[idx].kind == rsTokComment {
			idx++
		}
		if idx >= n {
			// Trailing comments at EOF.
			if seenNonUse {
				res.hasUnattached = true
			}
			break
		}

		// Determine which leading comments attach to this item vs are floating.
		itemStart := toks[idx].start
		docStartIdx := idx
		if commentStartIdx < idx {
			// Walk backwards from idx-1 while contiguous (no blank line) or outer doc.
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if toks[k].isOuterDoc || !hasBlankLineBetween(toks[k].end, nextStart) {
					docStartIdx = k
					nextStart = toks[k].start
					k--
				} else {
					break
				}
			}
			if docStartIdx > commentStartIdx {
				// There are floating comments before docStartIdx.
				if seenNonUse {
					res.hasUnattached = true
				} else if res.hasUseBlock {
					// Floating comment between use statements or after use block:
					// if this next item is NOT a use, it belongs in postUse!
					// We check below after classifying the item.
				}
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}

		// Collect outer attributes #[...]
		attrStartIdx := idx
		var attrTexts []string
		for idx+1 < n && toks[idx].kind == rsTokPunct && toks[idx].text == "#" &&
			toks[idx+1].kind == rsTokPunct && toks[idx+1].text == "[" {
			nextIdx, ok := skipBalanced(idx + 1)
			if !ok {
				return nil, false
			}
			attrTexts = append(attrTexts, normalizeRustAttr(toks[idx:nextIdx]))
			idx = nextIdx
			// Skip comments between attributes and item.
			for idx < n && toks[idx].kind == rsTokComment {
				idx++
			}
		}
		if idx >= n {
			// Dangling attribute with no item.
			return nil, false
		}
		_ = attrStartIdx

		// Optional visibility: pub | pub(...)
		visStart := idx
		vis := ""
		if toks[idx].kind == rsTokIdent && toks[idx].text == "pub" {
			idx++
			if idx < n && toks[idx].kind == rsTokPunct && toks[idx].text == "(" {
				nextIdx, ok := skipBalanced(idx)
				if !ok {
					return nil, false
				}
				vis = normalizeRustTokens(toks[visStart:nextIdx])
				idx = nextIdx
			} else {
				vis = "pub"
			}
			for idx < n && toks[idx].kind == rsTokComment {
				idx++
			}
		}
		if idx >= n {
			return nil, false
		}

		// Check if this is a `use` statement.
		if toks[idx].kind == rsTokIdent && toks[idx].text == "use" {
			if seenNonUse {
				// Interleaved `use` after non-use items; fail safe.
				return nil, false
			}
			// Floating comments between two use statements? Fail safe if inside use block.
			if res.hasUseBlock && docStartIdx > commentStartIdx {
				return nil, false
			}
			useKwIdx := idx
			semiIdx := -1
			depth := 0
			for j := useKwIdx + 1; j < n; j++ {
				if toks[j].kind == rsTokPunct {
					switch toks[j].text {
					case "{", "(", "[":
						depth++
					case "}", ")", "]":
						depth--
					case ";":
						if depth == 0 {
							semiIdx = j
						}
					}
				}
				if semiIdx >= 0 {
					break
				}
			}
			if semiIdx < 0 {
				return nil, false
			}

			stmtEnd := extendToLineEnd(toks[semiIdx].end)
			// Check for trailing inline comment on same line as `;`.
			nextTok := semiIdx + 1
			if nextTok < n && toks[nextTok].kind == rsTokComment && toks[nextTok].start < stmtEnd {
				nextTok++
			}

			var docStr string
			if docStartIdx < attrStartIdx {
				docStr = strings.TrimSpace(string(src[toks[docStartIdx].start:toks[attrStartIdx-1].end]))
			}
			attrsStr := strings.Join(attrTexts, "\n")
			rawStmt := strings.TrimSpace(string(src[itemStart:stmtEnd]))

			leaves, ok := parseRustUseTree(toks[useKwIdx+1:semiIdx], vis, attrsStr, docStr, rawStmt)
			if !ok || len(leaves) == 0 {
				return nil, false
			}
			if !res.hasUseBlock {
				res.hasUseBlock = true
				res.useStart = itemStart
				if itemStart > headerEnd {
					// Include any floating comments before first use in header.
					res.header = src[:itemStart]
				}
			}
			res.useEnd = stmtEnd
			res.uses = append(res.uses, leaves...)
			idx = nextTok
			continue
		}

		// Non-use top-level item.
		if !seenNonUse {
			seenNonUse = true
			firstNonUseStart = itemStart
			if res.hasUseBlock {
				res.useRaw = src[res.useStart:res.useEnd]
				res.bodyOffset = res.useEnd
			} else {
				res.bodyOffset = headerEnd
			}
		} else if docStartIdx > commentStartIdx {
			// Floating comment between two non-use items.
			res.hasUnattached = true
		}

		key, endTokIdx, openBraceIdx, blockKind, ok := parseRustTopLevelItem(toks, idx, vis != "", skipBalanced)
		if !ok {
			return nil, false
		}
		itemEnd := extendToLineEnd(toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		// Absorb trailing same-line comment into item span.
		if nextIdx < n && toks[nextIdx].kind == rsTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}

		hasCfg := rustHasCfgAttr(attrTexts)
		if _, dup := seenKeys[key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[key] = struct{}{}

		rawDecl := strings.TrimSpace(string(src[itemStart:itemEnd]))
		var meta any
		if openBraceIdx >= 0 && (blockKind == "impl" || blockKind == "trait") {
			headerRaw := strings.TrimRight(string(src[itemStart:toks[openBraceIdx].start]), " \t\r\n")
			trailingSuffix := strings.TrimRight(string(src[toks[endTokIdx].end:itemEnd]), " \t\r\n")
			meta = rustBlockMeta{
				kind:             blockKind,
				headerRaw:        headerRaw,
				headerNorm:       normalizeSystemsSrc(headerRaw),
				openBraceOffset:  toks[openBraceIdx].start,
				closeBraceOffset: toks[endTokIdx].start,
				trailingSuffix:   trailingSuffix,
				src:              src,
				indent:           rustLineIndent(src, itemStart),
				hasCfg:           hasCfg,
			}
		} else if hasCfg {
			meta = rustItemMeta{hasCfg: true}
		}
		res.decls = append(res.decls, systemsDecl{
			key:     key,
			symbols: []string{key},
			src:     rawDecl,
			normSrc: normalizeSystemsSrc(rawDecl),
			start:   itemStart,
			end:     itemEnd,
			meta:    meta,
		})
		lastNonUseEnd = itemEnd
		idx = nextIdx
	}

	_ = lastNonUseEnd
	if res.hasUseBlock && !seenNonUse {
		res.useRaw = src[res.useStart:res.useEnd]
		res.bodyOffset = res.useEnd
	}
	if len(res.decls) > 0 && firstNonUseStart > res.bodyOffset {
		res.postUse = src[res.bodyOffset:firstNonUseStart]
	} else if len(res.decls) == 0 && len(src) > res.bodyOffset {
		res.postUse = src[res.bodyOffset:]
	}

	return res, true
}

func normalizeRustTokens(toks []rsToken) string {
	var b strings.Builder
	for _, tok := range toks {
		if tok.kind == rsTokComment {
			continue
		}
		if b.Len() > 0 {
			prev := b.String()[b.Len()-1]
			cur := tok.text[0]
			if needSpaceRust(prev, cur) {
				b.WriteByte(' ')
			}
		}
		b.WriteString(tok.text)
	}
	return b.String()
}

func normalizeRustAttr(toks []rsToken) string {
	return normalizeRustTokens(toks)
}

func needSpaceRust(prev, cur byte) bool {
	if (isIdentCont(prev) || prev == '>') && (isIdentStart(cur) || cur == '\'') {
		return true
	}
	if prev == ',' {
		return true
	}
	return false
}

func parseRustUseTree(toks []rsToken, vis, attrs, doc, rawStmt string) ([]rsUseLeaf, bool) {
	// Filter out comments inside use tree.
	var filtered []rsToken
	for _, tok := range toks {
		if tok.kind != rsTokComment {
			filtered = append(filtered, tok)
		}
	}
	if len(filtered) == 0 {
		return nil, false
	}

	leadingColon := false
	pos := 0
	if filtered[0].kind == rsTokPunct && filtered[0].text == "::" {
		leadingColon = true
		pos = 1
	}

	var leaves []rsUseLeaf
	var parseNode func(prefix []string, start, end int) bool
	parseNode = func(prefix []string, start, end int) bool {
		if start >= end {
			return false
		}
		cur := append([]string(nil), prefix...)
		i := start
		for i < end {
			tok := filtered[i]
			if tok.kind == rsTokPunct && tok.text == "*" {
				if i+1 != end {
					return false
				}
				segs := append(cur, "*")
				leaves = append(leaves, rsUseLeaf{
					vis:          vis,
					attrs:        attrs,
					doc:          doc,
					leadingColon: leadingColon,
					segments:     segs,
					isGlob:       true,
					rawStmt:      rawStmt,
				})
				return true
			}
			if tok.kind == rsTokPunct && tok.text == "{" {
				// Find matching '}'
				if filtered[end-1].kind != rsTokPunct || filtered[end-1].text != "}" {
					return false
				}
				innerStart := i + 1
				innerEnd := end - 1
				if innerStart >= innerEnd {
					// Empty braces `use foo::{};` — reject as degenerate/ambiguous.
					return false
				}
				// Split top-level comma-separated items inside `{ ... }`.
				depth := 0
				partStart := innerStart
				for j := innerStart; j < innerEnd; j++ {
					if filtered[j].kind == rsTokPunct {
						switch filtered[j].text {
						case "{", "(", "[":
							depth++
						case "}", ")", "]":
							depth--
						case ",":
							if depth == 0 {
								if !parseNode(cur, partStart, j) {
									return false
								}
								partStart = j + 1
							}
						}
					}
				}
				if partStart < innerEnd {
					if !parseNode(cur, partStart, innerEnd) {
						return false
					}
				}
				return true
			}
			if tok.kind != rsTokIdent {
				return false
			}
			cur = append(cur, tok.text)
			i++
			if i >= end {
				isSelf := tok.text == "self"
				leaves = append(leaves, rsUseLeaf{
					vis:          vis,
					attrs:        attrs,
					doc:          doc,
					leadingColon: leadingColon,
					segments:     cur,
					isSelf:       isSelf,
					rawStmt:      rawStmt,
				})
				return true
			}
			if filtered[i].kind == rsTokPunct && filtered[i].text == "::" {
				i++
				if i >= end {
					return false
				}
				continue
			}
			if filtered[i].kind == rsTokIdent && filtered[i].text == "as" {
				if i+2 != end || filtered[i+1].kind != rsTokIdent {
					return false
				}
				isSelf := tok.text == "self"
				leaves = append(leaves, rsUseLeaf{
					vis:          vis,
					attrs:        attrs,
					doc:          doc,
					leadingColon: leadingColon,
					segments:     cur,
					alias:        filtered[i+1].text,
					isSelf:       isSelf,
					rawStmt:      rawStmt,
				})
				return true
			}
			return false
		}
		return false
	}

	if !parseNode(nil, pos, len(filtered)) {
		return nil, false
	}
	return leaves, true
}

func parseRustTopLevelItem(toks []rsToken, idx int, hasVis bool, skipBalanced func(int) (int, bool)) (string, int, int, string, bool) {
	n := len(toks)
	nextNonComment := func(i int) int {
		for i < n && toks[i].kind == rsTokComment {
			i++
		}
		return i
	}

	scanToSemiOrBlock := func(i int, allowSemi, allowBlock bool) (endIdx int, openBrace int, ok bool) {
		depth := 0
		for i < n {
			if toks[i].kind == rsTokPunct {
				switch toks[i].text {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				case "{":
					if depth == 0 && allowBlock {
						after, ok := skipBalanced(i)
						if !ok {
							return 0, -1, false
						}
						return after - 1, i, true
					}
					depth++
				case "}":
					depth--
				case ";":
					if depth == 0 && allowSemi {
						return i, -1, true
					}
				}
			}
			i++
		}
		return 0, -1, false
	}

	cur := nextNonComment(idx)
	if cur >= n || toks[cur].kind != rsTokIdent {
		return "", 0, -1, "", false
	}

	// Check macro_rules! name { ... } / (...); / [...];
	if !hasVis && toks[cur].text == "macro_rules" && cur+1 < n && toks[cur+1].kind == rsTokPunct && toks[cur+1].text == "!" {
		nameIdx := nextNonComment(cur + 2)
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		bodyIdx := nextNonComment(nameIdx + 1)
		if bodyIdx >= n || toks[bodyIdx].kind != rsTokPunct {
			return "", 0, -1, "", false
		}
		delim := toks[bodyIdx].text
		after, ok := skipBalanced(bodyIdx)
		if !ok {
			return "", 0, -1, "", false
		}
		endIdx := after - 1
		if delim == "(" || delim == "[" {
			semi := nextNonComment(after)
			if semi >= n || toks[semi].text != ";" {
				return "", 0, -1, "", false
			}
			endIdx = semi
		}
		return "macro_rules:" + name, endIdx, -1, "macro_rules", true
	}

	// Consume qualifiers: default, const, async, unsafe, auto, extern ["ABI"]
	qualStart := cur
	var isConst, isUnsafe, isAsync, isExtern bool
	var externABI string
	for cur < n && toks[cur].kind == rsTokIdent {
		switch toks[cur].text {
		case "default", "auto":
			cur = nextNonComment(cur + 1)
		case "const":
			// Could be `const fn` or `const NAME: T = ...;`
			nxt := nextNonComment(cur + 1)
			if nxt < n && toks[nxt].kind == rsTokIdent && (toks[nxt].text == "fn" || toks[nxt].text == "unsafe" || toks[nxt].text == "extern" || toks[nxt].text == "async") {
				isConst = true
				cur = nxt
				continue
			}
			// Otherwise `const ITEM`
			goto dispatch
		case "async":
			isAsync = true
			cur = nextNonComment(cur + 1)
		case "unsafe":
			isUnsafe = true
			cur = nextNonComment(cur + 1)
		case "extern":
			isExtern = true
			nxt := nextNonComment(cur + 1)
			if nxt < n && toks[nxt].kind == rsTokString {
				externABI = toks[nxt].text
				nxt = nextNonComment(nxt + 1)
			}
			// `extern crate foo;` or `extern "C" { ... }` or `extern "C" fn ...`
			if nxt < n && toks[nxt].kind == rsTokIdent && toks[nxt].text == "crate" {
				cur = nxt
				goto dispatch
			}
			if nxt < n && toks[nxt].kind == rsTokPunct && toks[nxt].text == "{" {
				after, ok := skipBalanced(nxt)
				if !ok {
					return "", 0, -1, "", false
				}
				return "extern:" + externABI, after - 1, -1, "extern", true
			}
			cur = nxt
		default:
			goto dispatch
		}
	}

dispatch:
	_, _, _, _ = isConst, isUnsafe, isAsync, isExtern
	if cur >= n || toks[cur].kind != rsTokIdent {
		return "", 0, -1, "", false
	}

	kw := toks[cur].text
	switch kw {
	case "fn":
		nameIdx := nextNonComment(cur + 1)
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		endIdx, _, ok := scanToSemiOrBlock(nameIdx+1, true, true)
		if !ok {
			return "", 0, -1, "", false
		}
		return "fn:" + name, endIdx, -1, "fn", true

	case "struct", "enum", "union", "trait":
		nameIdx := nextNonComment(cur + 1)
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		allowSemi := kw == "struct" || kw == "trait"
		endIdx, openBrace, ok := scanToSemiOrBlock(nameIdx+1, allowSemi, true)
		if !ok {
			return "", 0, -1, "", false
		}
		if kw != "trait" {
			openBrace = -1
		}
		return kw + ":" + name, endIdx, openBrace, kw, true

	case "type":
		nameIdx := nextNonComment(cur + 1)
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		endIdx, _, ok := scanToSemiOrBlock(nameIdx+1, true, false)
		if !ok {
			return "", 0, -1, "", false
		}
		return "type:" + name, endIdx, -1, "type", true

	case "const":
		nameIdx := nextNonComment(cur + 1)
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		endIdx, _, ok := scanToSemiOrBlock(nameIdx+1, true, false)
		if !ok {
			return "", 0, -1, "", false
		}
		return "const:" + name, endIdx, -1, "const", true

	case "static":
		nameIdx := nextNonComment(cur + 1)
		if nameIdx < n && toks[nameIdx].kind == rsTokIdent && toks[nameIdx].text == "mut" {
			nameIdx = nextNonComment(nameIdx + 1)
		}
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		endIdx, _, ok := scanToSemiOrBlock(nameIdx+1, true, false)
		if !ok {
			return "", 0, -1, "", false
		}
		return "static:" + name, endIdx, -1, "static", true

	case "mod":
		nameIdx := nextNonComment(cur + 1)
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		endIdx, _, ok := scanToSemiOrBlock(nameIdx+1, true, true)
		if !ok {
			return "", 0, -1, "", false
		}
		return "mod:" + name, endIdx, -1, "mod", true

	case "crate":
		if !isExtern {
			return "", 0, -1, "", false
		}
		nameIdx := nextNonComment(cur + 1)
		if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
			return "", 0, -1, "", false
		}
		name := toks[nameIdx].text
		after := nextNonComment(nameIdx + 1)
		if after < n && toks[after].kind == rsTokIdent && toks[after].text == "as" {
			aliasIdx := nextNonComment(after + 1)
			if aliasIdx < n && toks[aliasIdx].kind == rsTokIdent {
				name = toks[aliasIdx].text
			}
		}
		endIdx, _, ok := scanToSemiOrBlock(nameIdx+1, true, false)
		if !ok {
			return "", 0, -1, "", false
		}
		return "extern_crate:" + name, endIdx, -1, "extern_crate", true

	case "impl":
		// Find opening `{` of impl block at delimiter depth 0.
		depth := 0
		braceIdx := -1
		for j := cur + 1; j < n; j++ {
			if toks[j].kind == rsTokPunct {
				switch toks[j].text {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				case "{":
					if depth == 0 {
						braceIdx = j
					}
				}
			}
			if braceIdx >= 0 {
				break
			}
		}
		if braceIdx < 0 {
			return "", 0, -1, "", false
		}
		after, ok := skipBalanced(braceIdx)
		if !ok {
			return "", 0, -1, "", false
		}
		headerKey := canonicalRustImplHeader(toks[cur+1 : braceIdx])
		if headerKey == "" {
			return "", 0, -1, "", false
		}
		return "impl:" + headerKey, after - 1, braceIdx, "impl", true
	}

	// Check for top-level macro invocation: path!(...), path![...], path!{...}
	if cur == qualStart && !hasVis {
		p := cur
		var pathParts []string
		if toks[p].kind == rsTokPunct && toks[p].text == "::" {
			p = nextNonComment(p + 1)
		}
		for p < n && toks[p].kind == rsTokIdent {
			pathParts = append(pathParts, toks[p].text)
			p = nextNonComment(p + 1)
			if p < n && toks[p].kind == rsTokPunct && toks[p].text == "::" {
				p = nextNonComment(p + 1)
				continue
			}
			break
		}
		if len(pathParts) > 0 && p < n && toks[p].kind == rsTokPunct && toks[p].text == "!" {
			delimIdx := nextNonComment(p + 1)
			if delimIdx < n && toks[delimIdx].kind == rsTokPunct &&
				(toks[delimIdx].text == "(" || toks[delimIdx].text == "[" || toks[delimIdx].text == "{") {
				delim := toks[delimIdx].text
				after, ok := skipBalanced(delimIdx)
				if !ok {
					return "", 0, -1, "", false
				}
				endIdx := after - 1
				if delim == "(" || delim == "[" {
					semi := nextNonComment(after)
					if semi >= n || toks[semi].text != ";" {
						return "", 0, -1, "", false
					}
					endIdx = semi
				}
				return "macro:" + strings.Join(pathParts, "::"), endIdx, -1, "macro", true
			}
		}
	}

	return "", 0, -1, "", false
}

// canonicalRustImplHeader builds a canonical key for `impl [Trait for] Type`.
// It strips optional leading generic parameter lists `<...>` and trailing
// `where ...` clauses so formatting differences normalize consistently while
// preserving the trait and target type identity.
func canonicalRustImplHeader(toks []rsToken) string {
	var filtered []rsToken
	for _, tok := range toks {
		if tok.kind != rsTokComment {
			filtered = append(filtered, tok)
		}
	}
	if len(filtered) == 0 {
		return ""
	}
	i := 0
	// Skip optional leading generic params `<...>` immediately after `impl`.
	if filtered[i].kind == rsTokPunct && filtered[i].text == "<" {
		angleDepth := 0
		for i < len(filtered) {
			if filtered[i].kind == rsTokPunct {
				if filtered[i].text == "<" {
					angleDepth++
				} else if filtered[i].text == ">" {
					angleDepth--
					if angleDepth == 0 {
						i++
						break
					}
				} else if filtered[i].text == ">>" {
					angleDepth -= 2
					if angleDepth <= 0 {
						i++
						break
					}
				}
			}
			i++
		}
	}
	// Truncate before top-level `where` clause.
	end := len(filtered)
	for j := i; j < len(filtered); j++ {
		if filtered[j].kind == rsTokIdent && filtered[j].text == "where" {
			end = j
			break
		}
	}
	if i >= end {
		return ""
	}
	return normalizeRustTokens(filtered[i:end])
}

// ---------------------------------------------------------------------------
// Rust `impl` and `trait` block associated-item parsing and 3-way merging
// ---------------------------------------------------------------------------

type rustItemMeta struct {
	hasCfg  bool
	isMacro bool
	kind    string // "fn", "const", "type", "macro"
}

type rustBlockMeta struct {
	kind             string // "impl" or "trait"
	headerRaw        string // from itemStart up to '{' (excluded)
	headerNorm       string
	openBraceOffset  int
	closeBraceOffset int
	trailingSuffix   string
	src              []byte
	indent           string
	hasCfg           bool
}

type parsedRustBlockBody struct {
	prologue       string // leading inner docs (`//!`/`/*!`) and inner attrs (`#![...]`)
	items          []systemsDecl
	hasUnattached  bool
	hasDupKeys     bool
	memberIndent   string
	singleLineJoin bool // true if consecutive single-line const/type items had no blank line in base
}

func rustHasCfgAttr(attrs []string) bool {
	for _, a := range attrs {
		if strings.HasPrefix(a, "#[cfg(") || strings.HasPrefix(a, "#[cfg_attr(") {
			return true
		}
	}
	return false
}

func rustCfgAttrsKey(attrs []string) string {
	var cfgs []string
	for _, a := range attrs {
		if strings.HasPrefix(a, "#[cfg(") {
			cfgs = append(cfgs, a)
		}
	}
	if len(cfgs) == 0 {
		return ""
	}
	return "@cfg:" + strings.Join(cfgs, ",")
}

func rustLineIndent(src []byte, off int) string {
	if off < 0 {
		off = 0
	}
	if off > len(src) {
		off = len(src)
	}
	ls := off
	for ls > 0 && src[ls-1] != '\n' {
		ls--
	}
	end := ls
	for end < len(src) && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return string(src[ls:end])
}

func parseRustBlockBody(bodySrc []byte) (*parsedRustBlockBody, bool) {
	toks, ok := lexRust(bodySrc)
	if !ok {
		return nil, false
	}

	res := &parsedRustBlockBody{}
	n := len(toks)
	idx := 0

	hasBlankLineBetween := func(a, b int) bool {
		if a < 0 {
			a = 0
		}
		if b > len(bodySrc) {
			b = len(bodySrc)
		}
		if a >= b {
			return false
		}
		newlines := 0
		for k := a; k < b; k++ {
			if bodySrc[k] == '\n' {
				newlines++
				if newlines >= 2 {
					return true
				}
			}
		}
		return false
	}

	extendToLineEnd := func(off int) int {
		for off < len(bodySrc) && bodySrc[off] != '\n' {
			off++
		}
		if off < len(bodySrc) && bodySrc[off] == '\n' {
			off++
		}
		return off
	}

	skipBalanced := func(i int) (int, bool) {
		if i >= n {
			return 0, false
		}
		open := toks[i].text
		var closeDelim string
		switch open {
		case "{":
			closeDelim = "}"
		case "(":
			closeDelim = ")"
		case "[":
			closeDelim = "]"
		default:
			return 0, false
		}
		depth := 0
		for i < n {
			if toks[i].kind == rsTokPunct {
				if toks[i].text == open {
					depth++
				} else if toks[i].text == closeDelim {
					depth--
					if depth == 0 {
						return i + 1, true
					}
				}
			}
			i++
		}
		return 0, false
	}

	nextNonComment := func(i int) int {
		for i < n && toks[i].kind == rsTokComment {
			i++
		}
		return i
	}

	scanToSemiOrBlock := func(i int, allowSemi, allowBlock bool) (int, bool) {
		depth := 0
		for i < n {
			if toks[i].kind == rsTokPunct {
				switch toks[i].text {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				case "{":
					if depth == 0 && allowBlock {
						after, ok := skipBalanced(i)
						if !ok {
							return 0, false
						}
						return after - 1, true
					}
					depth++
				case "}":
					depth--
				case ";":
					if depth == 0 && allowSemi {
						return i, true
					}
				}
			}
			i++
		}
		return 0, false
	}

	// Consume leading inner doc comments (`//!` / `/*!`) and inner attributes (`#![...]`).
	prologueEnd := 0
	for idx < n {
		if toks[idx].kind == rsTokComment && toks[idx].isInnerDoc {
			prologueEnd = extendToLineEnd(toks[idx].end)
			idx++
			continue
		}
		if idx+2 < n && toks[idx].kind == rsTokPunct && toks[idx].text == "#" &&
			toks[idx+1].kind == rsTokPunct && toks[idx+1].text == "!" &&
			toks[idx+2].kind == rsTokPunct && toks[idx+2].text == "[" {
			nextIdx, ok := skipBalanced(idx + 2)
			if !ok {
				return nil, false
			}
			prologueEnd = extendToLineEnd(toks[nextIdx-1].end)
			idx = nextIdx
			continue
		}
		break
	}
	res.prologue = strings.TrimSpace(string(bodySrc[:prologueEnd]))

	seenKeys := map[string]struct{}{}
	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == rsTokComment {
			idx++
		}
		if idx >= n {
			// Trailing unattached comment before `}`.
			res.hasUnattached = true
			break
		}

		// Attach contiguous leading comments or outer doc comments (`///` / `/**`).
		itemStart := toks[idx].start
		docStartIdx := idx
		if commentStartIdx < idx {
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if toks[k].isOuterDoc || !hasBlankLineBetween(toks[k].end, nextStart) {
					docStartIdx = k
					nextStart = toks[k].start
					k--
				} else {
					break
				}
			}
			if docStartIdx > commentStartIdx {
				res.hasUnattached = true
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}

		// Reject unexpected inner attribute after associated items started.
		if idx+2 < n && toks[idx].kind == rsTokPunct && toks[idx].text == "#" &&
			toks[idx+1].kind == rsTokPunct && toks[idx+1].text == "!" &&
			toks[idx+2].kind == rsTokPunct && toks[idx+2].text == "[" {
			return nil, false
		}

		// Collect outer attributes `#[...]`.
		var attrTexts []string
		for idx+1 < n && toks[idx].kind == rsTokPunct && toks[idx].text == "#" &&
			toks[idx+1].kind == rsTokPunct && toks[idx+1].text == "[" {
			nextIdx, ok := skipBalanced(idx + 1)
			if !ok {
				return nil, false
			}
			attrTexts = append(attrTexts, normalizeRustAttr(toks[idx:nextIdx]))
			idx = nextIdx
			for idx < n && toks[idx].kind == rsTokComment {
				idx++
			}
		}
		if idx >= n {
			return nil, false
		}

		// Optional visibility: `pub` | `pub(...)`
		hasVis := false
		if toks[idx].kind == rsTokIdent && toks[idx].text == "pub" {
			hasVis = true
			idx++
			if idx < n && toks[idx].kind == rsTokPunct && toks[idx].text == "(" {
				nextIdx, ok := skipBalanced(idx)
				if !ok {
					return nil, false
				}
				idx = nextIdx
			}
			idx = nextNonComment(idx)
		}
		if idx >= n || toks[idx].kind != rsTokIdent {
			return nil, false
		}

		// Consume qualifiers: default, const (for const fn), async, unsafe, extern ["ABI"]
		qualStart := idx
		cur := idx
		for cur < n && toks[cur].kind == rsTokIdent {
			switch toks[cur].text {
			case "default":
				cur = nextNonComment(cur + 1)
			case "const":
				nxt := nextNonComment(cur + 1)
				if nxt < n && toks[nxt].kind == rsTokIdent && (toks[nxt].text == "fn" || toks[nxt].text == "unsafe" || toks[nxt].text == "extern" || toks[nxt].text == "async") {
					cur = nxt
					continue
				}
				goto assocDispatch
			case "async", "unsafe":
				cur = nextNonComment(cur + 1)
			case "extern":
				nxt := nextNonComment(cur + 1)
				if nxt < n && toks[nxt].kind == rsTokString {
					nxt = nextNonComment(nxt + 1)
				}
				cur = nxt
			default:
				goto assocDispatch
			}
		}

	assocDispatch:
		if cur >= n || toks[cur].kind != rsTokIdent {
			return nil, false
		}

		var key string
		var itemKind string
		var endTokIdx int
		isMacro := false

		switch toks[cur].text {
		case "fn":
			nameIdx := nextNonComment(cur + 1)
			if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
				return nil, false
			}
			endIdx, ok := scanToSemiOrBlock(nameIdx+1, true, true)
			if !ok {
				return nil, false
			}
			key = "fn:" + toks[nameIdx].text
			itemKind = "fn"
			endTokIdx = endIdx

		case "const":
			nameIdx := nextNonComment(cur + 1)
			if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
				return nil, false
			}
			endIdx, ok := scanToSemiOrBlock(nameIdx+1, true, false)
			if !ok {
				return nil, false
			}
			key = "const:" + toks[nameIdx].text
			itemKind = "const"
			endTokIdx = endIdx

		case "type":
			nameIdx := nextNonComment(cur + 1)
			if nameIdx >= n || toks[nameIdx].kind != rsTokIdent {
				return nil, false
			}
			endIdx, ok := scanToSemiOrBlock(nameIdx+1, true, false)
			if !ok {
				return nil, false
			}
			key = "type:" + toks[nameIdx].text
			itemKind = "type"
			endTokIdx = endIdx

		default:
			// Macro invocation inside impl/trait block: `path!(...);` / `path![...];` / `path!{...}`
			if cur != qualStart || hasVis {
				return nil, false
			}
			p := cur
			var pathParts []string
			if toks[p].kind == rsTokPunct && toks[p].text == "::" {
				p = nextNonComment(p + 1)
			}
			for p < n && toks[p].kind == rsTokIdent {
				pathParts = append(pathParts, toks[p].text)
				p = nextNonComment(p + 1)
				if p < n && toks[p].kind == rsTokPunct && toks[p].text == "::" {
					p = nextNonComment(p + 1)
					continue
				}
				break
			}
			if len(pathParts) == 0 || p >= n || toks[p].kind != rsTokPunct || toks[p].text != "!" {
				return nil, false
			}
			delimIdx := nextNonComment(p + 1)
			if delimIdx >= n || toks[delimIdx].kind != rsTokPunct ||
				(toks[delimIdx].text != "(" && toks[delimIdx].text != "[" && toks[delimIdx].text != "{") {
				return nil, false
			}
			delim := toks[delimIdx].text
			after, ok := skipBalanced(delimIdx)
			if !ok {
				return nil, false
			}
			endIdx := after - 1
			if delim == "(" || delim == "[" {
				semi := nextNonComment(after)
				if semi >= n || toks[semi].text != ";" {
					return nil, false
				}
				endIdx = semi
			}
			key = "macro:" + strings.Join(pathParts, "::")
			itemKind = "macro"
			isMacro = true
			endTokIdx = endIdx
		}

		hasCfg := rustHasCfgAttr(attrTexts)
		if cfgKey := rustCfgAttrsKey(attrTexts); cfgKey != "" {
			key += cfgKey
		}

		itemEnd := extendToLineEnd(toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == rsTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}

		if res.memberIndent == "" {
			res.memberIndent = rustLineIndent(bodySrc, itemStart)
		}

		if _, dup := seenKeys[key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[key] = struct{}{}

		rawItem := strings.TrimSpace(string(bodySrc[itemStart:itemEnd]))
		res.items = append(res.items, systemsDecl{
			key:     key,
			symbols: []string{key},
			src:     rawItem,
			normSrc: normalizeSystemsSrc(rawItem),
			start:   itemStart,
			end:     itemEnd,
			meta:    rustItemMeta{hasCfg: hasCfg, isMacro: isMacro, kind: itemKind},
		})
		idx = nextIdx
	}

	// Detect whether consecutive single-line const/type items in base are packed without blank lines.
	for i := 1; i < len(res.items); i++ {
		prev := res.items[i-1]
		cur := res.items[i]
		if !strings.Contains(prev.src, "\n") && !strings.Contains(cur.src, "\n") &&
			!hasBlankLineBetween(prev.end, cur.start) {
			res.singleLineJoin = true
			break
		}
	}

	return res, true
}

func rustBlockMacrosChanged(baseItems, sideItems []systemsDecl) bool {
	baseMacros := map[string]string{}
	for _, it := range baseItems {
		if m, ok := it.meta.(rustItemMeta); ok && m.isMacro {
			baseMacros[it.key] = it.normSrc
		}
	}
	sideMacros := map[string]string{}
	for _, it := range sideItems {
		if m, ok := it.meta.(rustItemMeta); ok && m.isMacro {
			sideMacros[it.key] = it.normSrc
		}
	}
	if len(baseMacros) != len(sideMacros) {
		return true
	}
	for k, v := range baseMacros {
		if sv, ok := sideMacros[k]; !ok || sv != v {
			return true
		}
	}
	return false
}

func mergeRustMatchingBlock(bd, od, td systemsDecl) (systemsDecl, bool) {
	bm, ok1 := bd.meta.(rustBlockMeta)
	om, ok2 := od.meta.(rustBlockMeta)
	tm, ok3 := td.meta.(rustBlockMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	if bm.kind != om.kind || bm.kind != tm.kind {
		return systemsDecl{}, false
	}

	// Merge block header (docs, attributes, impl/trait signature, generics, where clause).
	mergedHeader := bm.headerRaw
	switch {
	case om.headerNorm == bm.headerNorm && tm.headerNorm == bm.headerNorm:
		mergedHeader = bm.headerRaw
	case om.headerNorm != bm.headerNorm && tm.headerNorm == bm.headerNorm:
		mergedHeader = om.headerRaw
	case tm.headerNorm != bm.headerNorm && om.headerNorm == bm.headerNorm:
		mergedHeader = tm.headerRaw
	case om.headerNorm == tm.headerNorm:
		mergedHeader = om.headerRaw
	default:
		return systemsDecl{}, false
	}

	mergedSuffix, ok := mergeString3(bm.trailingSuffix, om.trailingSuffix, tm.trailingSuffix)
	if !ok {
		return systemsDecl{}, false
	}

	bBody, ok := parseRustBlockBody(bm.src[bm.openBraceOffset+1 : bm.closeBraceOffset])
	if !ok {
		return systemsDecl{}, false
	}
	oBody, ok := parseRustBlockBody(om.src[om.openBraceOffset+1 : om.closeBraceOffset])
	if !ok {
		return systemsDecl{}, false
	}
	tBody, ok := parseRustBlockBody(tm.src[tm.openBraceOffset+1 : tm.closeBraceOffset])
	if !ok {
		return systemsDecl{}, false
	}

	if bBody.hasUnattached || oBody.hasUnattached || tBody.hasUnattached {
		return systemsDecl{}, false
	}
	if bBody.hasDupKeys || oBody.hasDupKeys || tBody.hasDupKeys {
		return systemsDecl{}, false
	}

	// Fail safe if macro invocations inside the block were modified/added/removed on both sides.
	if rustBlockMacrosChanged(bBody.items, oBody.items) && rustBlockMacrosChanged(bBody.items, tBody.items) {
		return systemsDecl{}, false
	}

	mergedPrologue, ok := mergeString3(bBody.prologue, oBody.prologue, tBody.prologue)
	if !ok {
		return systemsDecl{}, false
	}

	mergedItems, ok := mergeSystemsDecls(bBody.items, oBody.items, tBody.items, nil)
	if !ok {
		return systemsDecl{}, false
	}

	memberIndent := bBody.memberIndent
	if memberIndent == "" {
		memberIndent = oBody.memberIndent
	}
	if memberIndent == "" {
		memberIndent = tBody.memberIndent
	}
	if memberIndent == "" {
		memberIndent = bm.indent + "    "
	}

	var bodyBuf bytes.Buffer
	wroteSection := false
	if strings.TrimSpace(mergedPrologue) != "" {
		bodyBuf.WriteString(reindentBlock(mergedPrologue, memberIndent))
		bodyBuf.WriteByte('\n')
		wroteSection = true
	}
	for i, item := range mergedItems {
		if i > 0 || wroteSection {
			if i > 0 && bBody.singleLineJoin && !strings.Contains(item.src, "\n") && !strings.Contains(mergedItems[i-1].src, "\n") {
				// No extra blank line between packed single-line associated items.
			} else {
				bodyBuf.WriteByte('\n')
			}
		}
		bodyBuf.WriteString(reindentBlock(item.src, memberIndent))
		bodyBuf.WriteByte('\n')
	}

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteString(" {\n")
	buf.Write(bodyBuf.Bytes())
	buf.WriteString(bm.indent)
	buf.WriteByte('}')
	if mergedSuffix != "" {
		buf.WriteByte(' ')
		buf.WriteString(strings.TrimSpace(mergedSuffix))
	}

	mergedSrc := strings.TrimSpace(buf.String())
	// Self-verify merged block lexes cleanly and its body has zero duplicate associated items.
	if _, ok := lexRust([]byte(mergedSrc)); !ok {
		return systemsDecl{}, false
	}
	recheck, ok := parseRustBlockBody(bodyBuf.Bytes())
	if !ok || recheck.hasDupKeys {
		return systemsDecl{}, false
	}

	return systemsDecl{
		key:     bd.key,
		symbols: bd.symbols,
		src:     mergedSrc,
		normSrc: normalizeSystemsSrc(mergedSrc),
	}, true
}

// ---------------------------------------------------------------------------
// Rust Stage 1: `use` block 3-way merge
// ---------------------------------------------------------------------------

func rustUseLeavesEqual(a, b []rsUseLeaf) bool {
	if len(a) != len(b) {
		return false
	}
	am := make(map[string]rsUseLeaf, len(a))
	for _, l := range a {
		am[l.canonicalKey()] = l
	}
	for _, l := range b {
		other, ok := am[l.canonicalKey()]
		if !ok || other.doc != l.doc {
			return false
		}
	}
	return true
}

func mergeRustUses(b, o, t *parsedRustFile) ([]byte, bool) {
	if rustUseLeavesEqual(o.uses, t.uses) {
		return o.useRaw, true
	}
	if rustUseLeavesEqual(b.uses, o.uses) {
		return t.useRaw, true
	}
	if rustUseLeavesEqual(b.uses, t.uses) {
		return o.useRaw, true
	}

	toMap := func(leaves []rsUseLeaf) (map[string]rsUseLeaf, bool) {
		m := make(map[string]rsUseLeaf, len(leaves))
		for _, l := range leaves {
			k := l.canonicalKey()
			if _, dup := m[k]; dup {
				return nil, false
			}
			m[k] = l
		}
		return m, true
	}

	bMap, ok := toMap(b.uses)
	if !ok {
		return nil, false
	}
	oMap, ok := toMap(o.uses)
	if !ok {
		return nil, false
	}
	tMap, ok := toMap(t.uses)
	if !ok {
		return nil, false
	}

	var oursAdded, theirsAdded, oursRemoved, theirsRemoved []rsUseLeaf
	for k, l := range oMap {
		if _, inB := bMap[k]; !inB {
			oursAdded = append(oursAdded, l)
		}
	}
	for k, l := range tMap {
		if _, inB := bMap[k]; !inB {
			theirsAdded = append(theirsAdded, l)
		}
	}
	for k, l := range bMap {
		if _, inO := oMap[k]; !inO {
			oursRemoved = append(oursRemoved, l)
		}
		if _, inT := tMap[k]; !inT {
			theirsRemoved = append(theirsRemoved, l)
		}
	}

	// Fail safe on #[cfg(...)] / attributed `use` overlaps.
	hasAttrChange := func(list []rsUseLeaf) bool {
		for _, l := range list {
			if l.attrs != "" {
				return true
			}
		}
		return false
	}
	oursChangedAttr := hasAttrChange(oursAdded) || hasAttrChange(oursRemoved)
	theirsChangedAttr := hasAttrChange(theirsAdded) || hasAttrChange(theirsRemoved)
	if oursChangedAttr && theirsChangedAttr {
		return nil, false
	}
	// Fail safe if an attributed use overlaps by path or local name with any change on the other side.
	checkAttrOverlap := func(attrSide, otherSide []rsUseLeaf) bool {
		for _, a := range attrSide {
			if a.attrs == "" {
				continue
			}
			for _, x := range otherSide {
				if a.fullPath() == x.fullPath() || (a.localName() != "" && a.localName() == x.localName()) {
					return true
				}
			}
		}
		return false
	}
	if checkAttrOverlap(append(append([]rsUseLeaf(nil), oursAdded...), oursRemoved...), append(append([]rsUseLeaf(nil), theirsAdded...), theirsRemoved...)) {
		return nil, false
	}
	if checkAttrOverlap(append(append([]rsUseLeaf(nil), theirsAdded...), theirsRemoved...), append(append([]rsUseLeaf(nil), oursAdded...), oursRemoved...)) {
		return nil, false
	}
	// Also fail safe if an added use collides with an existing attributed use in base.
	var baseAttributed []rsUseLeaf
	for _, l := range b.uses {
		if l.attrs != "" {
			baseAttributed = append(baseAttributed, l)
		}
	}
	if len(baseAttributed) > 0 {
		if checkAttrOverlap(baseAttributed, oursAdded) || checkAttrOverlap(baseAttributed, theirsAdded) {
			return nil, false
		}
	}

	// Fail safe on `*` glob conflicts:
	// - both sides add/remove/modify glob imports, OR
	// - one side adds/removes a glob `use foo::*;` and the other side touches `foo::...`.
	oursGlobs := collectRustGlobs(oursAdded, oursRemoved)
	theirsGlobs := collectRustGlobs(theirsAdded, theirsRemoved)
	if len(oursGlobs) > 0 && len(theirsGlobs) > 0 {
		return nil, false
	}
	if rustGlobConflictsWithChanges(oursGlobs, theirsAdded, theirsRemoved) ||
		rustGlobConflictsWithChanges(theirsGlobs, oursAdded, oursRemoved) {
		return nil, false
	}

	// Perform 3-way leaf merge.
	mergedMap := make(map[string]rsUseLeaf)
	for k, bLeaf := range bMap {
		oLeaf, inO := oMap[k]
		tLeaf, inT := tMap[k]
		if !inO || !inT {
			// If one side removed and the other side modified doc comment, fail safe.
			if inO && oLeaf.doc != bLeaf.doc {
				return nil, false
			}
			if inT && tLeaf.doc != bLeaf.doc {
				return nil, false
			}
			continue
		}
		chosen := bLeaf
		if oLeaf.doc != bLeaf.doc && tLeaf.doc == bLeaf.doc {
			chosen = oLeaf
		} else if tLeaf.doc != bLeaf.doc && oLeaf.doc == bLeaf.doc {
			chosen = tLeaf
		} else if oLeaf.doc != tLeaf.doc {
			return nil, false
		}
		mergedMap[k] = chosen
	}
	for k, l := range tMap {
		if _, inB := bMap[k]; !inB {
			mergedMap[k] = l
		}
	}
	for k, l := range oMap {
		if _, inB := bMap[k]; !inB {
			if existing, exists := mergedMap[k]; exists {
				if existing.doc != l.doc {
					if existing.doc == "" {
						mergedMap[k] = l
					} else if l.doc != "" {
						return nil, false
					}
				}
				continue
			}
			mergedMap[k] = l
		}
	}

	// Validate no alias collisions, no local-name collisions, and no visibility
	// collisions for the same full path (within the same attribute scope).
	pathAlias := map[string]string{}
	pathVis := map[string]string{}
	localNamePath := map[string]string{}
	merged := make([]rsUseLeaf, 0, len(mergedMap))
	for _, l := range mergedMap {
		scopeKey := l.attrs + "|" + l.fullPath()
		if prevAlias, exists := pathAlias[scopeKey]; exists && prevAlias != l.alias {
			return nil, false
		}
		pathAlias[scopeKey] = l.alias

		if prevVis, exists := pathVis[scopeKey]; exists && prevVis != l.vis {
			return nil, false
		}
		pathVis[scopeKey] = l.vis

		if ln := l.localName(); ln != "" {
			lnKey := l.attrs + "|" + ln
			if prevPath, exists := localNamePath[lnKey]; exists && prevPath != l.fullPath() {
				return nil, false
			}
			localNamePath[lnKey] = l.fullPath()
		}
		merged = append(merged, l)
	}

	return renderRustUses(merged), true
}

func collectRustGlobs(added, removed []rsUseLeaf) []rsUseLeaf {
	var globs []rsUseLeaf
	for _, l := range added {
		if l.isGlob {
			globs = append(globs, l)
		}
	}
	for _, l := range removed {
		if l.isGlob {
			globs = append(globs, l)
		}
	}
	return globs
}

func rustGlobConflictsWithChanges(globs, otherAdded, otherRemoved []rsUseLeaf) bool {
	if len(globs) == 0 {
		return false
	}
	check := func(list []rsUseLeaf) bool {
		for _, g := range globs {
			gp := g.parentPath()
			for _, x := range list {
				if x.isGlob || x.parentPath() == gp || strings.HasPrefix(x.fullPath(), gp+"::") {
					return true
				}
			}
		}
		return false
	}
	return check(otherAdded) || check(otherRemoved)
}

func renderRustUses(leaves []rsUseLeaf) []byte {
	if len(leaves) == 0 {
		return nil
	}

	type groupKey struct {
		vis    string
		parent string
	}
	groups := map[groupKey][]rsUseLeaf{}
	var standalone []rsUseLeaf

	for _, l := range leaves {
		if l.attrs != "" || l.doc != "" || l.isGlob {
			standalone = append(standalone, l)
			continue
		}
		gk := groupKey{vis: l.vis, parent: l.parentPath()}
		groups[gk] = append(groups[gk], l)
	}

	var lines []string
	for gk, list := range groups {
		sort.Slice(list, func(i, j int) bool {
			// Put `self` first inside grouped imports, like rustfmt.
			if list[i].isSelf != list[j].isSelf {
				return list[i].isSelf
			}
			li := list[i].segments[len(list[i].segments)-1]
			lj := list[j].segments[len(list[j].segments)-1]
			if li != lj {
				return li < lj
			}
			return list[i].alias < list[j].alias
		})

		prefix := "use "
		if gk.vis != "" {
			prefix = gk.vis + " use "
		}

		if len(list) == 1 || gk.parent == "" {
			for _, l := range list {
				var sb strings.Builder
				sb.WriteString(prefix)
				if l.isSelf && len(l.segments) >= 2 {
					// `use std::io::self;` is invalid in Rust; emit `use std::io;`.
					if l.leadingColon {
						sb.WriteString("::")
					}
					sb.WriteString(strings.Join(l.segments[:len(l.segments)-1], "::"))
				} else {
					sb.WriteString(l.fullPath())
				}
				if l.alias != "" {
					sb.WriteString(" as ")
					sb.WriteString(l.alias)
				}
				sb.WriteByte(';')
				lines = append(lines, sb.String())
			}
			continue
		}

		var items []string
		for _, l := range list {
			item := l.segments[len(l.segments)-1]
			if l.alias != "" {
				item += " as " + l.alias
			}
			items = append(items, item)
		}
		lines = append(lines, prefix+gk.parent+"::{"+strings.Join(items, ", ")+"};")
	}

	sort.Strings(lines)

	sort.Slice(standalone, func(i, j int) bool {
		return standalone[i].canonicalKey() < standalone[j].canonicalKey()
	})
	for _, l := range standalone {
		var sb strings.Builder
		if l.doc != "" {
			sb.WriteString(l.doc)
			sb.WriteByte('\n')
		}
		if l.attrs != "" {
			sb.WriteString(l.attrs)
			sb.WriteByte('\n')
		}
		if l.vis != "" {
			sb.WriteString(l.vis)
			sb.WriteByte(' ')
		}
		sb.WriteString("use ")
		if l.isSelf && len(l.segments) >= 2 {
			if l.leadingColon {
				sb.WriteString("::")
			}
			sb.WriteString(strings.Join(l.segments[:len(l.segments)-1], "::"))
		} else {
			sb.WriteString(l.fullPath())
		}
		if l.alias != "" {
			sb.WriteString(" as ")
			sb.WriteString(l.alias)
		}
		sb.WriteByte(';')
		lines = append(lines, sb.String())
	}

	var buf bytes.Buffer
	for _, line := range lines {
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func assembleAndVerifyRust(header, uses, postUse, body []byte) ([]byte, bool) {
	var buf bytes.Buffer
	writePart := func(p []byte) {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) == 0 {
			return
		}
		if buf.Len() > 0 {
			if buf.Bytes()[buf.Len()-1] != '\n' {
				buf.WriteByte('\n')
			}
			buf.WriteByte('\n')
		}
		buf.Write(trimmed)
		buf.WriteByte('\n')
	}

	// Preserve exact header if non-empty.
	if len(bytes.TrimSpace(header)) > 0 {
		buf.Write(bytes.TrimRight(header, " \t\r\n"))
		buf.WriteByte('\n')
	}
	writePart(uses)
	writePart(postUse)
	writePart(body)

	out := buf.Bytes()
	if len(out) == 0 {
		return out, true
	}
	parsed, ok := parseRustFileForMerge(out)
	if !ok || parsed.hasDupKeys {
		return nil, false
	}
	return out, true
}

package merge

import (
	"bytes"
	"sort"
	"strconv"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// Shared Java (.java) & C# (.cs) pure-Go lexer
// ---------------------------------------------------------------------------

type jcTokKind int

const (
	jcTokIdent jcTokKind = iota
	jcTokString
	jcTokChar
	jcTokNumber
	jcTokPunct
	jcTokComment
	jcTokPreproc // C# preprocessor directive line (#if, #region, #nullable, ...)
)

type jcToken struct {
	kind      jcTokKind
	text      string
	directive string // lowercase directive name for jcTokPreproc
	start     int
	end       int
}

func lexJavaCSharp(src []byte, isCSharp bool) ([]jcToken, bool) {
	if hasNulByte(src) {
		return nil, false
	}
	n := len(src)
	var toks []jcToken
	var delimStack []byte

	i := 0
	lineStart := true

	for i < n {
		c := src[i]
		if c == '\n' {
			lineStart = true
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}

		// C# preprocessor directive at start of line.
		if isCSharp && lineStart && c == '#' {
			start := i
			i++
			for i < n && (src[i] == ' ' || src[i] == '\t') {
				i++
			}
			kwStart := i
			for i < n && isIdentCont(src[i]) {
				i++
			}
			dir := strings.ToLower(string(src[kwStart:i]))
			for i < n && src[i] != '\n' {
				i++
			}
			toks = append(toks, jcToken{
				kind:      jcTokPreproc,
				text:      string(src[start:i]),
				directive: dir,
				start:     start,
				end:       i,
			})
			lineStart = false
			continue
		}
		if !isCSharp && c == '#' {
			// '#' is not valid outside strings/comments in Java.
			return nil, false
		}
		lineStart = false

		// Line comment: //...
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			toks = append(toks, jcToken{kind: jcTokComment, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Block comment: /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			i += 2
			closed := false
			for i+1 < n {
				if src[i] == '*' && src[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, jcToken{kind: jcTokComment, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// C# strings: raw ($*"""..."""), interpolated verbatim ($@"..." / @$"..."),
		// interpolated ($"..."), verbatim (@"...").
		if isCSharp {
			if end, ok, matched := scanCSharpSpecialString(src, i); matched {
				if !ok {
					return nil, false
				}
				toks = append(toks, jcToken{kind: jcTokString, text: string(src[i:end]), start: i, end: end})
				i = end
				continue
			}
			// C# verbatim identifier: @ident
			if c == '@' && i+1 < n && isIdentStart(src[i+1]) {
				start := i
				i += 2
				for i < n && isIdentCont(src[i]) {
					i++
				}
				toks = append(toks, jcToken{kind: jcTokIdent, text: string(src[start:i]), start: start, end: i})
				continue
			}
		}

		// Java text block: """\n ... """
		if !isCSharp && c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			start := i
			end, ok := scanJavaTextBlock(src, i)
			if !ok {
				return nil, false
			}
			toks = append(toks, jcToken{kind: jcTokString, text: string(src[start:end]), start: start, end: end})
			i = end
			continue
		}

		// Normal string literal: "..."
		if c == '"' {
			start := i
			end, ok := scanSingleLineQuoted(src, i, '"')
			if !ok {
				return nil, false
			}
			toks = append(toks, jcToken{kind: jcTokString, text: string(src[start:end]), start: start, end: end})
			i = end
			continue
		}

		// Char literal: '...'
		if c == '\'' {
			start := i
			end, ok := scanSingleLineQuoted(src, i, '\'')
			if !ok {
				return nil, false
			}
			toks = append(toks, jcToken{kind: jcTokChar, text: string(src[start:end]), start: start, end: end})
			i = end
			continue
		}

		// Identifier (Java allows '$' in identifiers).
		if isIdentStart(c) || (!isCSharp && c == '$') {
			start := i
			i++
			for i < n && (isIdentCont(src[i]) || (!isCSharp && src[i] == '$')) {
				i++
			}
			toks = append(toks, jcToken{kind: jcTokIdent, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Number literal.
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isIdentCont(src[i]) || (src[i] == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9')) {
				if (src[i] == 'e' || src[i] == 'E' || src[i] == 'p' || src[i] == 'P') && i+1 < n && (src[i+1] == '+' || src[i+1] == '-') {
					i += 2
					continue
				}
				i++
			}
			toks = append(toks, jcToken{kind: jcTokNumber, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Delimiters with balance check.
		switch c {
		case '{', '(', '[':
			delimStack = append(delimStack, c)
			toks = append(toks, jcToken{kind: jcTokPunct, text: string(c), start: i, end: i + 1})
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
			toks = append(toks, jcToken{kind: jcTokPunct, text: string(c), start: i, end: i + 1})
			i++
			continue
		}

		// Multi-char punctuation.
		if i+2 < n && src[i] == '.' && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, jcToken{kind: jcTokPunct, text: "...", start: i, end: i + 3})
			i += 3
			continue
		}
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "::", "->", "=>", "??", "==", "!=", "<=", ">=", "&&", "||", "<<", ">>", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "++", "--":
				toks = append(toks, jcToken{kind: jcTokPunct, text: two, start: i, end: i + 2})
				i += 2
				continue
			}
		}

		if c >= 0x80 {
			return nil, false
		}
		toks = append(toks, jcToken{kind: jcTokPunct, text: string(c), start: i, end: i + 1})
		i++
	}

	if len(delimStack) != 0 {
		return nil, false
	}
	return toks, true
}

func scanSingleLineQuoted(src []byte, start int, quote byte) (int, bool) {
	n := len(src)
	i := start + 1
	for i < n {
		if src[i] == '\n' || src[i] == '\r' {
			return 0, false
		}
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == quote {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func scanJavaTextBlock(src []byte, start int) (int, bool) {
	n := len(src)
	i := start + 3
	for i < n && (src[i] == ' ' || src[i] == '\t') {
		i++
	}
	if i < n && src[i] == '\r' {
		i++
	}
	if i >= n || src[i] != '\n' {
		return 0, false
	}
	i++
	for i < n {
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			return i + 3, true
		}
		i++
	}
	return 0, false
}

// scanCSharpSpecialString handles C# raw strings ("""...""", $"""..."""),
// verbatim strings (@"..."), and interpolated strings ($"...", $@"...", @$"...").
func scanCSharpSpecialString(src []byte, start int) (int, bool, bool) {
	n := len(src)
	i := start

	// Count leading '$' for raw/interpolated strings.
	dollars := 0
	for i < n && src[i] == '$' {
		dollars++
		i++
	}

	// Raw string literal: $* """...""" (at least 3 quotes)
	if i+2 < n && src[i] == '"' && src[i+1] == '"' && src[i+2] == '"' {
		quotes := 0
		for i < n && src[i] == '"' {
			quotes++
			i++
		}
		// Scan until `quotes` consecutive '"' (skipping interpolation braces if dollars > 0).
		for i < n {
			if dollars > 0 && src[i] == '{' {
				run := 0
				for i+run < n && src[i+run] == '{' {
					run++
				}
				if run >= dollars && run < 2*dollars {
					end, ok := scanCSharpInterpExpr(src, i+dollars, dollars)
					if !ok {
						return 0, false, true
					}
					i = end
					continue
				}
				i += run
				continue
			}
			if src[i] == '"' {
				run := 0
				for i+run < n && src[i+run] == '"' {
					run++
				}
				if run >= quotes {
					return i + quotes, true, true
				}
				i += run
				continue
			}
			i++
		}
		return 0, false, true
	}

	// Verbatim / interpolated combinations: @", $", $@", @$"
	isVerbatim := false
	isInterp := false
	switch {
	case dollars == 1 && i+1 < n && src[i] == '@' && src[i+1] == '"':
		isInterp = true
		isVerbatim = true
		i += 2
	case dollars == 1 && i < n && src[i] == '"':
		isInterp = true
		i++
	case dollars == 0 && i+2 < n && src[i] == '@' && src[i+1] == '$' && src[i+2] == '"':
		isVerbatim = true
		isInterp = true
		i += 3
	case dollars == 0 && i+1 < n && src[i] == '@' && src[i+1] == '"':
		isVerbatim = true
		i += 2
	default:
		return 0, false, false
	}

	for i < n {
		c := src[i]
		if !isVerbatim && (c == '\n' || c == '\r') {
			return 0, false, true
		}
		if isInterp && c == '{' {
			if i+1 < n && src[i+1] == '{' {
				i += 2
				continue
			}
			end, ok := scanCSharpInterpExpr(src, i+1, 1)
			if !ok {
				return 0, false, true
			}
			i = end
			continue
		}
		if isInterp && c == '}' && i+1 < n && src[i+1] == '}' {
			i += 2
			continue
		}
		if isVerbatim {
			if c == '"' {
				if i+1 < n && src[i+1] == '"' {
					i += 2
					continue
				}
				return i + 1, true, true
			}
			i++
		} else {
			if c == '\\' {
				i += 2
				continue
			}
			if c == '"' {
				return i + 1, true, true
			}
			i++
		}
	}
	return 0, false, true
}

func scanCSharpInterpExpr(src []byte, start int, closeBraces int) (int, bool) {
	n := len(src)
	i := start
	braceDepth := 0
	for i < n {
		c := src[i]
		if c == '/' && i+1 < n && src[i+1] == '/' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if src[i] == '*' && src[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return 0, false
			}
			continue
		}
		if end, ok, matched := scanCSharpSpecialString(src, i); matched {
			if !ok {
				return 0, false
			}
			i = end
			continue
		}
		if c == '"' {
			end, ok := scanSingleLineQuoted(src, i, '"')
			if !ok {
				return 0, false
			}
			i = end
			continue
		}
		if c == '\'' {
			end, ok := scanSingleLineQuoted(src, i, '\'')
			if !ok {
				return 0, false
			}
			i = end
			continue
		}
		if c == '{' {
			braceDepth++
			i++
			continue
		}
		if c == '}' {
			if braceDepth == 0 {
				run := 0
				for i+run < n && src[i+run] == '}' {
					run++
				}
				if run >= closeBraces {
					return i + closeBraces, true
				}
				return 0, false
			}
			braceDepth--
			i++
			continue
		}
		i++
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Shared token helpers for Java & C#
// ---------------------------------------------------------------------------

func jcHasBlankLine(src []byte, a, b int) bool {
	if a < 0 {
		a = 0
	}
	if b > len(src) {
		b = len(src)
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

func jcExtendToLineEnd(src []byte, off int) int {
	for off < len(src) && src[off] != '\n' {
		off++
	}
	if off < len(src) && src[off] == '\n' {
		off++
	}
	return off
}

func jcLineIndent(src []byte, off int) string {
	start := off
	for start > 0 && src[start-1] != '\n' {
		start--
	}
	end := start
	for end < off && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return string(src[start:end])
}

func jcSkipBalanced(toks []jcToken, i int) (int, bool) {
	if i >= len(toks) {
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
	for i < len(toks) {
		if toks[i].kind == jcTokPunct {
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

func jcSkipAngleBrackets(toks []jcToken, i int) (int, bool) {
	if i >= len(toks) || toks[i].kind != jcTokPunct || toks[i].text != "<" {
		return i, false
	}
	depth := 0
	for i < len(toks) {
		if toks[i].kind == jcTokPunct {
			switch toks[i].text {
			case "<":
				depth++
			case ">":
				depth--
				if depth == 0 {
					return i + 1, true
				}
			case ">>":
				depth -= 2
				if depth <= 0 {
					return i + 1, true
				}
			case ";", "{", "}":
				return 0, false
			}
		}
		i++
	}
	return 0, false
}

func jcNormalizeTokens(toks []jcToken) string {
	var b strings.Builder
	for _, tok := range toks {
		if tok.kind == jcTokComment {
			continue
		}
		if b.Len() > 0 {
			prev := b.String()[b.Len()-1]
			cur := tok.text[0]
			if (isIdentCont(prev) || prev == '>') && (isIdentStart(cur) || cur == '@') {
				b.WriteByte(' ')
			}
		}
		b.WriteString(tok.text)
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Java (.java) structural parser & 3-way auto-merger
// ---------------------------------------------------------------------------

type javaImportSpec struct {
	isStatic   bool
	path       string
	isWildcard bool
	doc        string
	comment    string
}

func (s javaImportSpec) key() string {
	if s.isStatic {
		return "static:" + s.path
	}
	return s.path
}

func (s javaImportSpec) packagePrefix() string {
	if idx := strings.LastIndexByte(s.path, '.'); idx >= 0 {
		return s.path[:idx]
	}
	return ""
}

func (s javaImportSpec) simpleName() string {
	if s.isWildcard {
		return ""
	}
	if idx := strings.LastIndexByte(s.path, '.'); idx >= 0 {
		return s.path[idx+1:]
	}
	return s.path
}

type javaTypeMeta struct {
	kind             string // class, interface, enum, record, @interface
	name             string
	headerRaw        string // from start of decl up to '{' (excluded)
	headerNorm       string
	openBraceOffset  int
	closeBraceOffset int
	src              []byte
	indent           string
}

type parsedJavaFile struct {
	src           []byte
	pkgName       string
	header        []byte
	importStart   int
	importEnd     int
	importRaw     []byte
	imports       []javaImportSpec
	hasImports    bool
	bodyOffset    int
	postImport    []byte
	decls         []systemsDecl
	hasUnattached bool
	hasDupKeys    bool
}

func mergeJavaAST(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseJavaFileForMerge(base)
	if !ok {
		return nil, false
	}
	o, ok := parseJavaFileForMerge(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseJavaFileForMerge(theirs)
	if !ok {
		return nil, false
	}
	if !compatibleOptionalName(b.pkgName, o.pkgName, t.pkgName) {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedImports, importsOK := mergeJavaImports(b, o, t)
	if !importsOK {
		return nil, false
	}

	// Stage 1: Clean line-level body merge + structurally merged imports.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if out, ok := assembleAndVerifyJava(mergedHeader, mergedImports, nil, mergedBody); ok {
			return out, true
		}
	}

	// Stage 2: Top-level types + member-level merge inside matching types.
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupKeys || o.hasDupKeys || t.hasDupKeys {
		return nil, false
	}

	mergedPostImport, postImportClean := diffutil.Merge3(b.postImport, o.postImport, t.postImport, "ours", "theirs")
	if !postImportClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeSystemsDecls(b.decls, o.decls, t.decls, mergeJavaMatchingType)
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

	return assembleAndVerifyJava(mergedHeader, mergedImports, mergedPostImport, bodyBuf.Bytes())
}

func compatibleOptionalName(base, ours, theirs string) bool {
	return ours == theirs || base == ours || base == theirs
}

func parseJavaFileForMerge(src []byte) (*parsedJavaFile, bool) {
	toks, ok := lexJavaCSharp(src, false)
	if !ok {
		return nil, false
	}
	res := &parsedJavaFile{src: src}
	n := len(toks)
	idx := 0

	// 1. Optional package declaration (with optional leading comments/annotations).
	headerEnd := 0
	for idx < n {
		if toks[idx].kind == jcTokComment {
			j := idx
			for j < n && toks[j].kind == jcTokComment {
				if j > idx && jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
					break
				}
				j++
			}
			// Check if comments precede `package` or are separated by a blank line.
			if j >= n {
				headerEnd = jcExtendToLineEnd(src, toks[j-1].end)
				idx = j
				break
			}
			if toks[j].kind == jcTokIdent && toks[j].text == "package" {
				idx = j
				break
			}
			if jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
				headerEnd = jcExtendToLineEnd(src, toks[j-1].end)
				idx = j
				continue
			}
			break
		}
		break
	}

	if idx < n && toks[idx].kind == jcTokIdent && toks[idx].text == "package" {
		pkgStart := idx + 1
		semi := -1
		for j := pkgStart; j < n; j++ {
			if toks[j].kind == jcTokPunct && toks[j].text == ";" {
				semi = j
				break
			}
		}
		if semi < 0 {
			return nil, false
		}
		var parts []string
		for j := pkgStart; j < semi; j++ {
			if toks[j].kind == jcTokComment {
				continue
			}
			parts = append(parts, toks[j].text)
		}
		res.pkgName = strings.Join(parts, "")
		headerEnd = jcExtendToLineEnd(src, toks[semi].end)
		idx = semi + 1
		if idx < n && toks[idx].kind == jcTokComment && toks[idx].start < headerEnd {
			idx++
		}
	}

	res.header = src[:headerEnd]
	res.importStart = headerEnd
	res.importEnd = headerEnd
	res.bodyOffset = headerEnd

	seenNonImport := false
	firstNonImportStart := len(src)
	seenKeys := map[string]struct{}{}

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if seenNonImport {
				res.hasUnattached = true
			}
			break
		}

		// Attach contiguous leading comments (no blank line).
		docStartIdx := idx
		itemStart := toks[idx].start
		if commentStartIdx < idx {
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if !jcHasBlankLine(src, toks[k].end, nextStart) {
					docStartIdx = k
					nextStart = toks[k].start
					k--
				} else {
					break
				}
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}

		// Import declaration.
		if toks[idx].kind == jcTokIdent && toks[idx].text == "import" {
			if seenNonImport {
				return nil, false
			}
			if res.hasImports && docStartIdx > commentStartIdx {
				return nil, false
			}
			impIdx := idx + 1
			for impIdx < n && toks[impIdx].kind == jcTokComment {
				impIdx++
			}
			isStatic := false
			if impIdx < n && toks[impIdx].kind == jcTokIdent && toks[impIdx].text == "static" {
				isStatic = true
				impIdx++
			}
			semi := -1
			for j := impIdx; j < n; j++ {
				if toks[j].kind == jcTokPunct && toks[j].text == ";" {
					semi = j
					break
				}
			}
			if semi < 0 {
				return nil, false
			}
			var pathParts []string
			for j := impIdx; j < semi; j++ {
				if toks[j].kind == jcTokComment {
					continue
				}
				pathParts = append(pathParts, toks[j].text)
			}
			impPath := strings.Join(pathParts, "")
			if impPath == "" {
				return nil, false
			}
			stmtEnd := jcExtendToLineEnd(src, toks[semi].end)
			nextTok := semi + 1
			var trailingComment string
			if nextTok < n && toks[nextTok].kind == jcTokComment && toks[nextTok].start < stmtEnd {
				trailingComment = strings.TrimSpace(toks[nextTok].text)
				nextTok++
			}
			var docStr string
			if docStartIdx < idx {
				docStr = strings.TrimSpace(string(src[toks[docStartIdx].start:toks[idx-1].end]))
			}
			if !res.hasImports {
				res.hasImports = true
				res.importStart = itemStart
				if itemStart > headerEnd {
					res.header = src[:itemStart]
				}
			}
			res.importEnd = stmtEnd
			res.imports = append(res.imports, javaImportSpec{
				isStatic:   isStatic,
				path:       impPath,
				isWildcard: strings.HasSuffix(impPath, ".*"),
				doc:        docStr,
				comment:    trailingComment,
			})
			idx = nextTok
			continue
		}

		// Top-level type declaration.
		if !seenNonImport {
			seenNonImport = true
			firstNonImportStart = itemStart
			if res.hasImports {
				res.importRaw = src[res.importStart:res.importEnd]
				res.bodyOffset = res.importEnd
			} else {
				res.bodyOffset = headerEnd
			}
		} else if docStartIdx > commentStartIdx {
			res.hasUnattached = true
		}

		decl, endTokIdx, ok := parseJavaTypeDecl(src, toks, idx, itemStart)
		if !ok {
			return nil, false
		}
		itemEnd := jcExtendToLineEnd(src, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[decl.key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[decl.key] = struct{}{}
		decl.end = itemEnd
		decl.src = strings.TrimSpace(string(src[itemStart:itemEnd]))
		decl.normSrc = normalizeSystemsSrc(decl.src)
		res.decls = append(res.decls, decl)
		idx = nextIdx
	}

	if res.hasImports && !seenNonImport {
		res.importRaw = src[res.importStart:res.importEnd]
		res.bodyOffset = res.importEnd
	}
	if len(res.decls) > 0 && firstNonImportStart > res.bodyOffset {
		res.postImport = src[res.bodyOffset:firstNonImportStart]
	} else if len(res.decls) == 0 && len(src) > res.bodyOffset {
		res.postImport = src[res.bodyOffset:]
	}
	return res, true
}

func skipJavaAnnotationsAndModifiers(toks []jcToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == jcTokComment {
			i++
			continue
		}
		// Annotation: @Name(.Name)* ( ... )? — but NOT @interface!
		if toks[i].kind == jcTokPunct && toks[i].text == "@" {
			if i+1 < n && toks[i+1].kind == jcTokIdent && toks[i+1].text == "interface" {
				return i, true
			}
			j := i + 1
			if j >= n || toks[j].kind != jcTokIdent {
				return 0, false
			}
			j++
			for j+1 < n && toks[j].kind == jcTokPunct && toks[j].text == "." && toks[j+1].kind == jcTokIdent {
				j += 2
			}
			if j < n && toks[j].kind == jcTokPunct && toks[j].text == "(" {
				after, ok := jcSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				j = after
			}
			i = j
			continue
		}
		if toks[i].kind == jcTokIdent {
			switch toks[i].text {
			case "public", "protected", "private", "abstract", "static", "final",
				"strictfp", "sealed", "synchronized", "native", "transient", "volatile", "default":
				i++
				continue
			case "non":
				// non-sealed
				if i+2 < n && toks[i+1].kind == jcTokPunct && toks[i+1].text == "-" &&
					toks[i+2].kind == jcTokIdent && toks[i+2].text == "sealed" {
					i += 3
					continue
				}
			}
		}
		break
	}
	return i, true
}

func parseJavaTypeDecl(src []byte, toks []jcToken, startTokIdx, itemStart int) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipJavaAnnotationsAndModifiers(toks, startTokIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}

	kind := ""
	if toks[cur].kind == jcTokPunct && toks[cur].text == "@" && cur+1 < n && toks[cur+1].kind == jcTokIdent && toks[cur+1].text == "interface" {
		kind = "@interface"
		cur += 2
	} else if toks[cur].kind == jcTokIdent {
		switch toks[cur].text {
		case "class", "interface", "enum", "record":
			kind = toks[cur].text
			cur++
		default:
			return systemsDecl{}, 0, false
		}
	} else {
		return systemsDecl{}, 0, false
	}

	for cur < n && toks[cur].kind == jcTokComment {
		cur++
	}
	if cur >= n || toks[cur].kind != jcTokIdent {
		return systemsDecl{}, 0, false
	}
	name := toks[cur].text

	// Scan to opening '{' at depth 0.
	depth := 0
	braceIdx := -1
	for j := cur + 1; j < n; j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "{":
				if depth == 0 {
					braceIdx = j
				}
			case ";":
				if depth == 0 {
					return systemsDecl{}, 0, false
				}
			}
		}
		if braceIdx >= 0 {
			break
		}
	}
	if braceIdx < 0 {
		return systemsDecl{}, 0, false
	}
	after, ok := jcSkipBalanced(toks, braceIdx)
	if !ok {
		return systemsDecl{}, 0, false
	}
	closeBraceIdx := after - 1

	headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
	meta := javaTypeMeta{
		kind:             kind,
		name:             name,
		headerRaw:        headerRaw,
		headerNorm:       normalizeSystemsSrc(headerRaw),
		openBraceOffset:  toks[braceIdx].start,
		closeBraceOffset: toks[closeBraceIdx].start,
		src:              src,
		indent:           jcLineIndent(src, toks[startTokIdx].start),
	}

	return systemsDecl{
		key:     "type:" + name,
		symbols: []string{"type:" + name},
		start:   itemStart,
		meta:    meta,
	}, closeBraceIdx, true
}

func mergeJavaImports(b, o, t *parsedJavaFile) ([]byte, bool) {
	eq := func(x, y []javaImportSpec) bool {
		if len(x) != len(y) {
			return false
		}
		xm := make(map[string]javaImportSpec, len(x))
		for _, s := range x {
			xm[s.key()] = s
		}
		for _, s := range y {
			other, ok := xm[s.key()]
			if !ok || other.doc != s.doc || other.comment != s.comment {
				return false
			}
		}
		return true
	}

	if eq(o.imports, t.imports) {
		return o.importRaw, true
	}
	if eq(b.imports, o.imports) {
		return t.importRaw, true
	}
	if eq(b.imports, t.imports) {
		return o.importRaw, true
	}

	toMap := func(list []javaImportSpec) (map[string]javaImportSpec, bool) {
		m := make(map[string]javaImportSpec, len(list))
		for _, s := range list {
			k := s.key()
			if _, dup := m[k]; dup {
				return nil, false
			}
			m[k] = s
		}
		return m, true
	}

	bMap, ok := toMap(b.imports)
	if !ok {
		return nil, false
	}
	oMap, ok := toMap(o.imports)
	if !ok {
		return nil, false
	}
	tMap, ok := toMap(t.imports)
	if !ok {
		return nil, false
	}

	// Track additions/removals for wildcard conflict checks.
	var oChanges, tChanges []javaImportSpec
	for k, s := range oMap {
		if _, inB := bMap[k]; !inB {
			oChanges = append(oChanges, s)
		}
	}
	for k, s := range tMap {
		if _, inB := bMap[k]; !inB {
			tChanges = append(tChanges, s)
		}
	}
	for k, s := range bMap {
		if _, inO := oMap[k]; !inO {
			oChanges = append(oChanges, s)
		}
		if _, inT := tMap[k]; !inT {
			tChanges = append(tChanges, s)
		}
	}

	// Fail safe on wildcard import conflicts.
	for _, a := range oChanges {
		for _, c := range tChanges {
			if a.isStatic != c.isStatic {
				continue
			}
			if a.isWildcard && c.isWildcard {
				return nil, false
			}
			if a.isWildcard && c.packagePrefix() == a.packagePrefix() {
				return nil, false
			}
			if c.isWildcard && a.packagePrefix() == c.packagePrefix() {
				return nil, false
			}
		}
	}

	mergedMap := make(map[string]javaImportSpec)
	for k, bs := range bMap {
		os, inO := oMap[k]
		ts, inT := tMap[k]
		if !inO || !inT {
			if inO && (os.doc != bs.doc || os.comment != bs.comment) {
				return nil, false
			}
			if inT && (ts.doc != bs.doc || ts.comment != bs.comment) {
				return nil, false
			}
			continue
		}
		chosen := bs
		if (os.doc != bs.doc || os.comment != bs.comment) && (ts.doc == bs.doc && ts.comment == bs.comment) {
			chosen = os
		} else if (ts.doc != bs.doc || ts.comment != bs.comment) && (os.doc == bs.doc && os.comment == bs.comment) {
			chosen = ts
		} else if os.doc != ts.doc || os.comment != ts.comment {
			return nil, false
		}
		mergedMap[k] = chosen
	}
	for k, ts := range tMap {
		if _, inB := bMap[k]; !inB {
			mergedMap[k] = ts
		}
	}
	for k, os := range oMap {
		if _, inB := bMap[k]; !inB {
			if existing, exists := mergedMap[k]; exists {
				if existing.doc != os.doc || existing.comment != os.comment {
					if existing.doc == "" && existing.comment == "" {
						mergedMap[k] = os
					} else if os.doc != "" || os.comment != "" {
						return nil, false
					}
				}
				continue
			}
			mergedMap[k] = os
		}
	}

	// Check for simple-name collisions among non-wildcard imports.
	regularSimple := map[string]string{}
	staticSimple := map[string]string{}
	var regular, static []javaImportSpec
	for _, s := range mergedMap {
		if !s.isWildcard {
			sn := s.simpleName()
			if s.isStatic {
				if prev, dup := staticSimple[sn]; dup && prev != s.path {
					return nil, false
				}
				staticSimple[sn] = s.path
			} else {
				if prev, dup := regularSimple[sn]; dup && prev != s.path {
					return nil, false
				}
				regularSimple[sn] = s.path
			}
		}
		if s.isStatic {
			static = append(static, s)
		} else {
			regular = append(regular, s)
		}
	}

	sort.Slice(regular, func(i, j int) bool { return regular[i].path < regular[j].path })
	sort.Slice(static, func(i, j int) bool { return static[i].path < static[j].path })

	var buf bytes.Buffer
	writeSpec := func(s javaImportSpec) {
		if s.doc != "" {
			buf.WriteString(s.doc)
			buf.WriteByte('\n')
		}
		buf.WriteString("import ")
		if s.isStatic {
			buf.WriteString("static ")
		}
		buf.WriteString(s.path)
		buf.WriteByte(';')
		if s.comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(s.comment)
		}
		buf.WriteByte('\n')
	}
	for _, s := range regular {
		writeSpec(s)
	}
	if len(regular) > 0 && len(static) > 0 {
		buf.WriteByte('\n')
	}
	for _, s := range static {
		writeSpec(s)
	}
	return buf.Bytes(), true
}

func mergeJavaMatchingType(bd, od, td systemsDecl) (systemsDecl, bool) {
	bm, ok1 := bd.meta.(javaTypeMeta)
	om, ok2 := od.meta.(javaTypeMeta)
	tm, ok3 := td.meta.(javaTypeMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	if bm.kind != om.kind || bm.kind != tm.kind {
		return systemsDecl{}, false
	}

	// Merge type header (annotations, modifiers, generics, extends/implements/permits).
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

	bBody, ok := parseJavaTypeBody(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oBody, ok := parseJavaTypeBody(om)
	if !ok {
		return systemsDecl{}, false
	}
	tBody, ok := parseJavaTypeBody(tm)
	if !ok {
		return systemsDecl{}, false
	}
	if bBody.hasUnattached || oBody.hasUnattached || tBody.hasUnattached {
		return systemsDecl{}, false
	}
	if bBody.hasDupKeys || oBody.hasDupKeys || tBody.hasDupKeys {
		return systemsDecl{}, false
	}

	// For enums, merge the enum-constants prologue cleanly (fail safe if both sides edited it differently).
	mergedEnumConsts := ""
	if bm.kind == "enum" {
		bC := normalizeSystemsSrc(bBody.enumConsts)
		oC := normalizeSystemsSrc(oBody.enumConsts)
		tC := normalizeSystemsSrc(tBody.enumConsts)
		switch {
		case oC == bC && tC == bC:
			mergedEnumConsts = bBody.enumConsts
		case oC != bC && tC == bC:
			mergedEnumConsts = oBody.enumConsts
		case tC != bC && oC == bC:
			mergedEnumConsts = tBody.enumConsts
		case oC == tC:
			mergedEnumConsts = oBody.enumConsts
		default:
			return systemsDecl{}, false
		}
	}

	mergedMembers, ok := mergeSystemsDecls(bBody.members, oBody.members, tBody.members, mergeJavaMatchingType)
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

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteString(" {\n")
	wroteSection := false
	if strings.TrimSpace(mergedEnumConsts) != "" {
		buf.WriteString(reindentBlock(mergedEnumConsts, memberIndent))
		buf.WriteByte('\n')
		wroteSection = true
	}
	for i, m := range mergedMembers {
		if i > 0 || wroteSection {
			buf.WriteByte('\n')
		}
		buf.WriteString(reindentBlock(m.src, memberIndent))
		buf.WriteByte('\n')
	}
	buf.WriteString(bm.indent)
	buf.WriteByte('}')

	outSrc := buf.String()
	return systemsDecl{
		key:     bd.key,
		symbols: bd.symbols,
		src:     outSrc,
		normSrc: normalizeSystemsSrc(outSrc),
	}, true
}

type parsedJavaTypeBody struct {
	enumConsts    string
	members       []systemsDecl
	memberIndent  string
	hasUnattached bool
	hasDupKeys    bool
}

func parseJavaTypeBody(meta javaTypeMeta) (*parsedJavaTypeBody, bool) {
	inner := meta.src[meta.openBraceOffset+1 : meta.closeBraceOffset]
	toks, ok := lexJavaCSharp(inner, false)
	if !ok {
		return nil, false
	}
	res := &parsedJavaTypeBody{}
	n := len(toks)
	idx := 0

	// For enum bodies, locate the ';' separating enum constants from members.
	if meta.kind == "enum" {
		depth := 0
		semiIdx := -1
		for j := 0; j < n; j++ {
			if toks[j].kind == jcTokPunct {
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
			// Enum has only constants (no member section); fail safe on concurrent edit.
			res.enumConsts = strings.TrimSpace(string(inner))
			return res, true
		}
		res.enumConsts = strings.TrimSpace(string(inner[:toks[semiIdx].end]))
		idx = semiIdx + 1
		// Skip same-line trailing comment after ';'.
		semiLineEnd := jcExtendToLineEnd(inner, toks[semiIdx].end)
		if idx < n && toks[idx].kind == jcTokComment && toks[idx].start < semiLineEnd {
			res.enumConsts = strings.TrimSpace(string(inner[:semiLineEnd]))
			idx++
		}
	}

	seenKeys := map[string]struct{}{}
	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if commentStartIdx < idx {
				res.hasUnattached = true
			}
			break
		}

		// Skip empty stray semicolons.
		if toks[idx].kind == jcTokPunct && toks[idx].text == ";" {
			idx++
			continue
		}

		docStartIdx := idx
		itemStart := toks[idx].start
		if commentStartIdx < idx {
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if !jcHasBlankLine(inner, toks[k].end, nextStart) {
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

		if res.memberIndent == "" {
			res.memberIndent = jcLineIndent(inner, itemStart)
		}

		member, endTokIdx, ok := parseJavaMember(inner, toks, idx, itemStart, meta.name, meta.kind)
		if !ok {
			return nil, false
		}
		itemEnd := jcExtendToLineEnd(inner, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[member.key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[member.key] = struct{}{}
		member.end = itemEnd
		member.src = strings.TrimSpace(string(inner[itemStart:itemEnd]))
		member.normSrc = normalizeSystemsSrc(member.src)
		res.members = append(res.members, member)
		idx = nextIdx
	}

	return res, true
}

func parseJavaMember(src []byte, toks []jcToken, startTokIdx, itemStart int, enclosingName, enclosingKind string) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipJavaAnnotationsAndModifiers(toks, startTokIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}

	// Check if static/instance initializer block: `[static] { ... }`
	if toks[cur].kind == jcTokPunct && toks[cur].text == "{" {
		after, ok := jcSkipBalanced(toks, cur)
		if !ok {
			return systemsDecl{}, 0, false
		}
		isStatic := false
		for j := startTokIdx; j < cur; j++ {
			if toks[j].kind == jcTokIdent && toks[j].text == "static" {
				isStatic = true
			}
		}
		key := "init:instance"
		if isStatic {
			key = "init:static"
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, after - 1, true
	}

	// Check nested type declaration.
	if (toks[cur].kind == jcTokPunct && toks[cur].text == "@" && cur+1 < n && toks[cur+1].kind == jcTokIdent && toks[cur+1].text == "interface") ||
		(toks[cur].kind == jcTokIdent && (toks[cur].text == "class" || toks[cur].text == "interface" || toks[cur].text == "enum" || toks[cur].text == "record")) {
		return parseJavaTypeDecl(src, toks, startTokIdx, itemStart)
	}

	// Skip optional method/constructor type parameters `<T extends Foo>`.
	scanPos := cur
	if scanPos < n && toks[scanPos].kind == jcTokPunct && toks[scanPos].text == "<" {
		if after, ok := jcSkipAngleBrackets(toks, scanPos); ok {
			scanPos = after
		}
	}

	// Check compact record constructor: `public RecordName { ... }`
	if enclosingKind == "record" && scanPos+1 < n && toks[scanPos].kind == jcTokIdent && toks[scanPos].text == enclosingName &&
		toks[scanPos+1].kind == jcTokPunct && toks[scanPos+1].text == "{" {
		after, ok := jcSkipBalanced(toks, scanPos+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: "ctor:compact", symbols: []string{"ctor:compact"}, start: itemStart}, after - 1, true
	}

	// Distinguish constructor / method vs field:
	// Scan tokens at depth 0 until we see '(', '=', ';', or '{'.
	parenIdx := -1
	eqIdx := -1
	semiIdx := -1
	angleDepth := 0
	for j := scanPos; j < n; j++ {
		if toks[j].kind == jcTokComment {
			continue
		}
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "<":
				angleDepth++
			case ">":
				if angleDepth > 0 {
					angleDepth--
				}
			case ">>":
				angleDepth -= 2
				if angleDepth < 0 {
					angleDepth = 0
				}
			case "(":
				if angleDepth == 0 {
					parenIdx = j
				}
			case "=":
				if angleDepth == 0 {
					eqIdx = j
				}
			case ";":
				if angleDepth == 0 {
					semiIdx = j
				}
			case "[":
				after, ok := jcSkipBalanced(toks, j)
				if !ok {
					return systemsDecl{}, 0, false
				}
				j = after - 1
			}
		}
		if parenIdx >= 0 || eqIdx >= 0 || semiIdx >= 0 {
			break
		}
	}

	// Constructor or Method: we hit '(' before '=' or ';'.
	if parenIdx >= 0 && parenIdx > scanPos {
		// Name is the identifier right before '('.
		nameIdx := parenIdx - 1
		for nameIdx >= scanPos && toks[nameIdx].kind == jcTokComment {
			nameIdx--
		}
		if nameIdx < scanPos || toks[nameIdx].kind != jcTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[nameIdx].text
		afterParen, ok := jcSkipBalanced(toks, parenIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		paramSig := canonicalJavaParamTypes(toks[parenIdx+1 : afterParen-1])

		// Scan from afterParen to body '{ ... }' or ';' (handling `default ... ;` in @interface).
		endIdx := -1
		depth := 0
		for j := afterParen; j < n; j++ {
			if toks[j].kind == jcTokPunct {
				switch toks[j].text {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				case "{":
					if depth == 0 {
						afterBody, ok := jcSkipBalanced(toks, j)
						if !ok {
							return systemsDecl{}, 0, false
						}
						// Inside @interface `default { ... };` has trailing ';'.
						nxt := afterBody
						for nxt < n && toks[nxt].kind == jcTokComment {
							nxt++
						}
						if enclosingKind == "@interface" && nxt < n && toks[nxt].kind == jcTokPunct && toks[nxt].text == ";" {
							endIdx = nxt
						} else {
							endIdx = afterBody - 1
						}
					}
				case ";":
					if depth == 0 {
						endIdx = j
					}
				}
			}
			if endIdx >= 0 {
				break
			}
		}
		if endIdx < 0 {
			return systemsDecl{}, 0, false
		}

		// Constructor if nameIdx == scanPos (no return type) and name == enclosingName.
		if nameIdx == scanPos && name == enclosingName {
			k := "ctor:" + paramSig
			return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
		}
		k := "method:" + name + "(" + paramSig + ")"
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Field declaration: scan to terminating ';' at depth 0.
	depth := 0
	endSemi := -1
	for j := scanPos; j < n; j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "{", "(", "[":
				depth++
			case "}", ")", "]":
				depth--
			case ";":
				if depth == 0 {
					endSemi = j
				}
			}
		}
		if endSemi >= 0 {
			break
		}
	}
	if endSemi < 0 {
		return systemsDecl{}, 0, false
	}

	fieldNames := extractFieldNames(toks[scanPos:endSemi], false)
	if len(fieldNames) == 0 {
		return systemsDecl{}, 0, false
	}
	syms := make([]string, 0, len(fieldNames))
	for _, fn := range fieldNames {
		syms = append(syms, "field:"+fn)
	}
	if len(fieldNames) == 1 {
		return systemsDecl{key: "field:" + fieldNames[0], symbols: syms, start: itemStart}, endSemi, true
	}
	sorted := append([]string(nil), fieldNames...)
	sort.Strings(sorted)
	return systemsDecl{key: "fields:" + strings.Join(sorted, ","), symbols: syms, start: itemStart}, endSemi, true
}

func canonicalJavaParamTypes(toks []jcToken) string {
	parts := splitTopLevelComma(toks)
	var out []string
	for _, p := range parts {
		// Strip annotations and `final`.
		i := 0
		for i < len(p) {
			if p[i].kind == jcTokComment {
				i++
				continue
			}
			if p[i].kind == jcTokPunct && p[i].text == "@" {
				j := i + 1
				for j < len(p) && p[j].kind == jcTokIdent {
					j++
					if j < len(p) && p[j].kind == jcTokPunct && p[j].text == "." {
						j++
						continue
					}
					break
				}
				if j < len(p) && p[j].kind == jcTokPunct && p[j].text == "(" {
					if after, ok := jcSkipBalanced(p, j); ok {
						j = after
					}
				}
				i = j
				continue
			}
			if p[i].kind == jcTokIdent && p[i].text == "final" {
				i++
				continue
			}
			break
		}
		var cleaned []jcToken
		for ; i < len(p); i++ {
			if p[i].kind != jcTokComment {
				cleaned = append(cleaned, p[i])
			}
		}
		if len(cleaned) == 0 {
			continue
		}
		// Count trailing C-style array brackets after param name (e.g. `int a[]`).
		trailingArrays := 0
		end := len(cleaned)
		for end >= 2 && cleaned[end-1].kind == jcTokPunct && cleaned[end-1].text == "]" &&
			cleaned[end-2].kind == jcTokPunct && cleaned[end-2].text == "[" {
			trailingArrays++
			end -= 2
		}
		// Strip trailing parameter variable name (must be ident and not the sole token).
		if end > 1 && cleaned[end-1].kind == jcTokIdent {
			end--
		}
		// Erase generic type arguments `<...>` and normalize `...` varargs to `[]`
		// so methods with identical JVM erased signatures collide safely.
		var erased []jcToken
		for idx := 0; idx < end; idx++ {
			if cleaned[idx].kind == jcTokPunct && cleaned[idx].text == "<" {
				if after, ok := jcSkipAngleBrackets(cleaned, idx); ok {
					idx = after - 1
					continue
				}
			}
			if cleaned[idx].kind == jcTokPunct && cleaned[idx].text == "..." {
				trailingArrays++
				continue
			}
			erased = append(erased, cleaned[idx])
		}
		typ := jcNormalizeTokens(erased)
		for k := 0; k < trailingArrays; k++ {
			typ += "[]"
		}
		out = append(out, typ)
	}
	return strings.Join(out, ",")
}

func splitTopLevelComma(toks []jcToken) [][]jcToken {
	var parts [][]jcToken
	depth := 0
	angleDepth := 0
	start := 0
	for i := 0; i < len(toks); i++ {
		if toks[i].kind == jcTokPunct {
			switch toks[i].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case "<":
				if depth == 0 {
					angleDepth++
				}
			case ">":
				if depth == 0 && angleDepth > 0 {
					angleDepth--
				}
			case ">>":
				if depth == 0 {
					angleDepth -= 2
					if angleDepth < 0 {
						angleDepth = 0
					}
				}
			case ",":
				if depth == 0 && angleDepth == 0 {
					parts = append(parts, toks[start:i])
					start = i + 1
				}
			}
		}
	}
	if start < len(toks) {
		parts = append(parts, toks[start:])
	}
	return parts
}

func extractFieldNames(toks []jcToken, isCSharp bool) []string {
	// Split declarators on top-level commas; each declarator's name is the last
	// identifier before '=' (or end of declarator, ignoring trailing '[]').
	parts := splitTopLevelComma(toks)
	var names []string
	for _, p := range parts {
		depth := 0
		limit := len(p)
		for i := 0; i < len(p); i++ {
			if p[i].kind == jcTokPunct {
				switch p[i].text {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
				case "=":
					if depth == 0 {
						limit = i
					}
				}
			}
			if limit < len(p) {
				break
			}
		}
		// Walk backwards from limit-1 skipping comments and trailing '[]'.
		j := limit - 1
		for j >= 0 {
			if p[j].kind == jcTokComment {
				j--
				continue
			}
			if j >= 1 && p[j].kind == jcTokPunct && p[j].text == "]" && p[j-1].kind == jcTokPunct && p[j-1].text == "[" {
				j -= 2
				continue
			}
			break
		}
		if j >= 0 && p[j].kind == jcTokIdent {
			name := p[j].text
			if isCSharp {
				name = strings.TrimPrefix(name, "@")
			}
			names = append(names, name)
		}
	}
	return names
}

func reindentBlock(block, targetIndent string) string {
	block = strings.ReplaceAll(block, "\r\n", "\n")
	lines := strings.Split(strings.Trim(block, "\n"), "\n")
	if len(lines) == 0 {
		return ""
	}
	// Find minimum common leading indent across non-empty lines after line 0
	// (since TrimSpace may have stripped line 0's leading indent).
	baseIndent := ""
	if len(lines) > 1 {
		minSpaces := -1
		for _, line := range lines[1:] {
			if strings.TrimSpace(line) == "" {
				continue
			}
			ws := 0
			for ws < len(line) && (line[ws] == ' ' || line[ws] == '\t') {
				ws++
			}
			if minSpaces < 0 || ws < minSpaces {
				minSpaces = ws
				baseIndent = line[:ws]
			}
		}
	}
	var out []string
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			out = append(out, "")
			continue
		}
		if i == 0 {
			out = append(out, targetIndent+strings.TrimLeft(line, " \t"))
			continue
		}
		if baseIndent != "" && strings.HasPrefix(line, baseIndent) {
			out = append(out, targetIndent+line[len(baseIndent):])
		} else {
			out = append(out, targetIndent+strings.TrimLeft(line, " \t"))
		}
	}
	return strings.Join(out, "\n")
}

func assembleAndVerifyJava(header, imports, postImport, body []byte) ([]byte, bool) {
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

	if len(bytes.TrimSpace(header)) > 0 {
		buf.Write(bytes.TrimRight(header, " \t\r\n"))
		buf.WriteByte('\n')
	}
	writePart(imports)
	writePart(postImport)
	writePart(body)

	out := buf.Bytes()
	if len(out) == 0 {
		return out, true
	}
	parsed, ok := parseJavaFileForMerge(out)
	if !ok || parsed.hasDupKeys {
		return nil, false
	}
	return out, true
}

// ---------------------------------------------------------------------------
// C# (.cs) structural parser & 3-way auto-merger
// ---------------------------------------------------------------------------

type csUsingSpec struct {
	isGlobal bool
	isStatic bool
	alias    string
	target   string
	doc      string
	comment  string
}

func (u csUsingSpec) key() string {
	var b strings.Builder
	if u.isGlobal {
		b.WriteString("global:")
	}
	if u.isStatic {
		b.WriteString("static:")
	}
	if u.alias != "" {
		b.WriteString(u.alias)
		b.WriteByte('=')
	}
	b.WriteString(u.target)
	return b.String()
}

type csContainerMeta struct {
	isNamespace      bool
	kind             string // namespace, class, struct, interface, enum, record, record class, record struct
	name             string
	headerRaw        string
	headerNorm       string
	openBraceOffset  int
	closeBraceOffset int
	src              []byte
	indent           string
}

type parsedCSharpFile struct {
	src                []byte
	header             []byte
	usingStart         int
	usingEnd           int
	usingRaw           []byte
	usings             []csUsingSpec
	hasUsings          bool
	hasPreprocInUsings bool
	bodyOffset         int
	fileScopedNS       string
	fileScopedNSRaw    []byte
	postUsing          []byte
	decls              []systemsDecl
	hasBodyPreproc     bool
	hasUnattached      bool
	hasDupKeys         bool
}

func isUnsafeCSharpPreproc(dir string) bool {
	switch dir {
	case "if", "elif", "else", "endif", "region", "endregion", "define", "undef":
		return true
	default:
		return false
	}
}

func mergeCSharpAST(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseCSharpFileForMerge(base)
	if !ok {
		return nil, false
	}
	o, ok := parseCSharpFileForMerge(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseCSharpFileForMerge(theirs)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedUsings, usingsOK := mergeCSharpUsings(b, o, t)
	if !usingsOK {
		return nil, false
	}

	// Stage 1: Clean line-level body merge + structurally merged usings.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if out, ok := assembleAndVerifyCSharp(mergedHeader, mergedUsings, nil, nil, mergedBody); ok {
			return out, true
		}
	}

	// Stage 2: Namespaces + Types + Members structural merge.
	// Strictly fail safe if conditional/region preprocessor directives exist in body.
	if b.hasBodyPreproc || o.hasBodyPreproc || t.hasBodyPreproc {
		return nil, false
	}
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupKeys || o.hasDupKeys || t.hasDupKeys {
		return nil, false
	}
	if !compatibleOptionalName(b.fileScopedNS, o.fileScopedNS, t.fileScopedNS) {
		return nil, false
	}

	mergedNS, nsClean := diffutil.Merge3(b.fileScopedNSRaw, o.fileScopedNSRaw, t.fileScopedNSRaw, "ours", "theirs")
	if !nsClean {
		return nil, false
	}

	mergedPostUsing, postClean := diffutil.Merge3(b.postUsing, o.postUsing, t.postUsing, "ours", "theirs")
	if !postClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeSystemsDecls(b.decls, o.decls, t.decls, mergeCSharpContainer)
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

	return assembleAndVerifyCSharp(mergedHeader, mergedUsings, mergedNS, mergedPostUsing, bodyBuf.Bytes())
}

func parseCSharpFileForMerge(src []byte) (*parsedCSharpFile, bool) {
	toks, ok := lexJavaCSharp(src, true)
	if !ok {
		return nil, false
	}
	res := &parsedCSharpFile{src: src}
	n := len(toks)
	idx := 0

	// 1. Header: leading comments and safe header directives (#nullable, #pragma).
	headerEnd := 0
	for idx < n {
		if toks[idx].kind == jcTokComment {
			j := idx
			for j < n && toks[j].kind == jcTokComment {
				if j > idx && jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
					break
				}
				j++
			}
			if j >= n || toks[j].kind == jcTokPreproc || jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
				headerEnd = jcExtendToLineEnd(src, toks[j-1].end)
				idx = j
				continue
			}
			break
		}
		if toks[idx].kind == jcTokPreproc && (toks[idx].directive == "nullable" || toks[idx].directive == "pragma") {
			headerEnd = jcExtendToLineEnd(src, toks[idx].end)
			idx++
			continue
		}
		break
	}

	res.header = src[:headerEnd]
	res.usingStart = headerEnd
	res.usingEnd = headerEnd
	res.bodyOffset = headerEnd

	// 2. Scan top-level `using` block (detecting any #if/#region inside or wrapping usings).
	// Look ahead to find the last top-level `using` before any namespace/type declaration.
	usingScanIdx := idx
	lastUsingEndTok := -1
	sawPreprocBeforeOrInUsings := false
	preprocStart := -1
	for j := usingScanIdx; j < n; j++ {
		if toks[j].kind == jcTokComment {
			continue
		}
		if toks[j].kind == jcTokPreproc {
			if isUnsafeCSharpPreproc(toks[j].directive) {
				if preprocStart < 0 {
					preprocStart = toks[j].start
				}
				sawPreprocBeforeOrInUsings = true
				continue
			}
			continue
		}
		if isCSharpUsingStart(toks, j) {
			semi := findCSharpUsingEnd(toks, j)
			if semi < 0 {
				return nil, false
			}
			lastUsingEndTok = semi
			j = semi
			continue
		}
		// Hit first non-using token (namespace, type, attribute, etc.).
		break
	}

	if lastUsingEndTok >= 0 {
		// Also include a trailing #endif/#endregion immediately closing a using block if any.
		endUsingTok := lastUsingEndTok
		if sawPreprocBeforeOrInUsings {
			k := lastUsingEndTok + 1
			for k < n && (toks[k].kind == jcTokComment || (toks[k].kind == jcTokPreproc && (toks[k].directive == "endif" || toks[k].directive == "endregion"))) {
				if toks[k].kind == jcTokPreproc {
					endUsingTok = k
				}
				k++
			}
			res.hasPreprocInUsings = true
			startOff := toks[usingScanIdx].start
			if preprocStart >= 0 && preprocStart < startOff {
				startOff = preprocStart
			}
			res.hasUsings = true
			res.usingStart = startOff
			res.usingEnd = jcExtendToLineEnd(src, toks[endUsingTok].end)
			res.usingRaw = src[res.usingStart:res.usingEnd]
			res.bodyOffset = res.usingEnd
			idx = endUsingTok + 1
		} else {
			// Clean using block with no unsafe preprocessor directives!
			for idx <= lastUsingEndTok {
				commentStartIdx := idx
				for idx <= lastUsingEndTok && toks[idx].kind == jcTokComment {
					idx++
				}
				if idx > lastUsingEndTok {
					break
				}
				docStartIdx := idx
				itemStart := toks[idx].start
				if commentStartIdx < idx {
					k := idx - 1
					nextStart := toks[idx].start
					for k >= commentStartIdx {
						if !jcHasBlankLine(src, toks[k].end, nextStart) {
							docStartIdx = k
							nextStart = toks[k].start
							k--
						} else {
							break
						}
					}
					if res.hasUsings && docStartIdx > commentStartIdx {
						return nil, false
					}
					if docStartIdx < idx {
						itemStart = toks[docStartIdx].start
					}
				}
				if !isCSharpUsingStart(toks, idx) {
					return nil, false
				}
				spec, semi, ok := parseCSharpUsingStmt(src, toks, idx, docStartIdx)
				if !ok {
					return nil, false
				}
				stmtEnd := jcExtendToLineEnd(src, toks[semi].end)
				nextTok := semi + 1
				if nextTok < n && toks[nextTok].kind == jcTokComment && toks[nextTok].start < stmtEnd {
					spec.comment = strings.TrimSpace(toks[nextTok].text)
					nextTok++
				}
				if !res.hasUsings {
					res.hasUsings = true
					res.usingStart = itemStart
					if itemStart > headerEnd {
						res.header = src[:itemStart]
					}
				}
				res.usingEnd = stmtEnd
				res.usings = append(res.usings, spec)
				idx = nextTok
			}
			res.usingRaw = src[res.usingStart:res.usingEnd]
			res.bodyOffset = res.usingEnd
		}
	}

	// 3. Parse body: optional file-scoped namespace + top-level namespaces/types.
	bodyStartIdx := idx
	for j := bodyStartIdx; j < n; j++ {
		if toks[j].kind == jcTokPreproc && isUnsafeCSharpPreproc(toks[j].directive) {
			res.hasBodyPreproc = true
			break
		}
	}

	// If body has unsafe preproc directives, Stage 2 will decline anyway, but we
	// still return ok=true so Stage 1 (merged usings + clean line body merge) can succeed!
	if res.hasBodyPreproc {
		return res, true
	}

	// Check for optional file-scoped namespace: `namespace Foo.Bar;`
	nsProbe := idx
	for nsProbe < n && toks[nsProbe].kind == jcTokComment {
		nsProbe++
	}
	if nsProbe < n && toks[nsProbe].kind == jcTokIdent && toks[nsProbe].text == "namespace" {
		name, endIdx, isFileScoped, ok := probeCSharpNamespaceHeader(toks, nsProbe)
		if ok && isFileScoped {
			nsStart := toks[idx].start
			nsEnd := jcExtendToLineEnd(src, toks[endIdx].end)
			res.fileScopedNS = name
			res.fileScopedNSRaw = src[nsStart:nsEnd]
			idx = endIdx + 1
			if idx < n && toks[idx].kind == jcTokComment && toks[idx].start < nsEnd {
				idx++
			}
		}
	}

	decls, postUsing, hasUnattached, hasDupKeys, ok := parseCSharpDecls(src, toks, idx, res.bodyOffset, len(res.fileScopedNSRaw) > 0)
	if !ok {
		// If Stage 2 decl parsing fails (e.g. top-level statements), still allow
		// Stage 1 if we haven't had a lex error — mark hasBodyPreproc so Stage 2 fails safe!
		res.hasBodyPreproc = true
		return res, true
	}
	res.decls = decls
	res.postUsing = postUsing
	res.hasUnattached = hasUnattached
	res.hasDupKeys = hasDupKeys
	return res, true
}

func isCSharpUsingStart(toks []jcToken, i int) bool {
	n := len(toks)
	if i >= n || toks[i].kind != jcTokIdent {
		return false
	}
	if toks[i].text == "global" && i+1 < n && toks[i+1].kind == jcTokIdent && toks[i+1].text == "using" {
		return true
	}
	if toks[i].text == "using" {
		// Make sure it's not a `using (...)` statement or `using var x = ...;`
		if i+1 < n && toks[i+1].kind == jcTokPunct && toks[i+1].text == "(" {
			return false
		}
		if i+1 < n && toks[i+1].kind == jcTokIdent && toks[i+1].text == "var" {
			return false
		}
		return true
	}
	return false
}

func findCSharpUsingEnd(toks []jcToken, i int) int {
	depth := 0
	for j := i; j < len(toks); j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ";":
				if depth == 0 {
					return j
				}
			}
		}
	}
	return -1
}

func parseCSharpUsingStmt(src []byte, toks []jcToken, idx, docStartIdx int) (csUsingSpec, int, bool) {
	semi := findCSharpUsingEnd(toks, idx)
	if semi < 0 {
		return csUsingSpec{}, 0, false
	}
	spec := csUsingSpec{}
	if docStartIdx < idx {
		spec.doc = strings.TrimSpace(string(src[toks[docStartIdx].start:toks[idx-1].end]))
	}
	cur := idx
	if toks[cur].kind == jcTokIdent && toks[cur].text == "global" {
		spec.isGlobal = true
		cur++
	}
	if cur >= semi || toks[cur].kind != jcTokIdent || toks[cur].text != "using" {
		return csUsingSpec{}, 0, false
	}
	cur++
	for cur < semi && toks[cur].kind == jcTokComment {
		cur++
	}
	if cur < semi && toks[cur].kind == jcTokIdent && toks[cur].text == "static" {
		spec.isStatic = true
		cur++
		for cur < semi && toks[cur].kind == jcTokComment {
			cur++
		}
	}
	// Check for alias: `Ident = Target`
	if cur+1 < semi && toks[cur].kind == jcTokIdent && toks[cur+1].kind == jcTokPunct && toks[cur+1].text == "=" {
		spec.alias = toks[cur].text
		cur += 2
	}
	spec.target = jcNormalizeTokens(toks[cur:semi])
	if spec.target == "" {
		return csUsingSpec{}, 0, false
	}
	return spec, semi, true
}

func mergeCSharpUsings(b, o, t *parsedCSharpFile) ([]byte, bool) {
	if b.hasPreprocInUsings || o.hasPreprocInUsings || t.hasPreprocInUsings {
		// Preprocessor directives (#if/#region) inside using block:
		// only succeed if at most one side changed the raw using block!
		bRaw := normalizeSystemsSrc(string(b.usingRaw))
		oRaw := normalizeSystemsSrc(string(o.usingRaw))
		tRaw := normalizeSystemsSrc(string(t.usingRaw))
		switch {
		case oRaw == tRaw:
			return o.usingRaw, true
		case oRaw == bRaw:
			return t.usingRaw, true
		case tRaw == bRaw:
			return o.usingRaw, true
		default:
			return nil, false
		}
	}

	eq := func(x, y []csUsingSpec) bool {
		if len(x) != len(y) {
			return false
		}
		xm := make(map[string]csUsingSpec, len(x))
		for _, u := range x {
			xm[u.key()] = u
		}
		for _, u := range y {
			other, ok := xm[u.key()]
			if !ok || other.doc != u.doc || other.comment != u.comment {
				return false
			}
		}
		return true
	}

	if eq(o.usings, t.usings) {
		return o.usingRaw, true
	}
	if eq(b.usings, o.usings) {
		return t.usingRaw, true
	}
	if eq(b.usings, t.usings) {
		return o.usingRaw, true
	}

	toMap := func(list []csUsingSpec) (map[string]csUsingSpec, bool) {
		m := make(map[string]csUsingSpec, len(list))
		for _, u := range list {
			k := u.key()
			if _, dup := m[k]; dup {
				return nil, false
			}
			m[k] = u
		}
		return m, true
	}

	bMap, ok := toMap(b.usings)
	if !ok {
		return nil, false
	}
	oMap, ok := toMap(o.usings)
	if !ok {
		return nil, false
	}
	tMap, ok := toMap(t.usings)
	if !ok {
		return nil, false
	}

	mergedMap := make(map[string]csUsingSpec)
	for k, bu := range bMap {
		ou, inO := oMap[k]
		tu, inT := tMap[k]
		if !inO || !inT {
			if inO && (ou.doc != bu.doc || ou.comment != bu.comment) {
				return nil, false
			}
			if inT && (tu.doc != bu.doc || tu.comment != bu.comment) {
				return nil, false
			}
			continue
		}
		chosen := bu
		if (ou.doc != bu.doc || ou.comment != bu.comment) && (tu.doc == bu.doc && tu.comment == bu.comment) {
			chosen = ou
		} else if (tu.doc != bu.doc || tu.comment != bu.comment) && (ou.doc == bu.doc && ou.comment == bu.comment) {
			chosen = tu
		} else if ou.doc != tu.doc || ou.comment != tu.comment {
			return nil, false
		}
		mergedMap[k] = chosen
	}
	for k, tu := range tMap {
		if _, inB := bMap[k]; !inB {
			mergedMap[k] = tu
		}
	}
	for k, ou := range oMap {
		if _, inB := bMap[k]; !inB {
			if existing, exists := mergedMap[k]; exists {
				if existing.doc != ou.doc || existing.comment != ou.comment {
					if existing.doc == "" && existing.comment == "" {
						mergedMap[k] = ou
					} else if ou.doc != "" || ou.comment != "" {
						return nil, false
					}
				}
				continue
			}
			mergedMap[k] = ou
		}
	}

	// Check alias collisions.
	aliasTarget := map[string]string{}
	targetAlias := map[string]string{}
	merged := make([]csUsingSpec, 0, len(mergedMap))
	for _, u := range mergedMap {
		if u.alias != "" {
			if prev, exists := aliasTarget[u.alias]; exists && prev != u.target {
				return nil, false
			}
			aliasTarget[u.alias] = u.target
			if prev, exists := targetAlias[u.target]; exists && prev != u.alias {
				return nil, false
			}
			targetAlias[u.target] = u.alias
		}
		merged = append(merged, u)
	}

	// Sort: global usings first, then regular (System* first), then static, then aliases.
	rank := func(u csUsingSpec) int {
		r := 0
		if !u.isGlobal {
			r += 10
		}
		if u.alias != "" {
			r += 3
		} else if u.isStatic {
			r += 2
		} else if u.target == "System" || strings.HasPrefix(u.target, "System.") {
			r += 0
		} else {
			r += 1
		}
		return r
	}
	sort.Slice(merged, func(i, j int) bool {
		ri, rj := rank(merged[i]), rank(merged[j])
		if ri != rj {
			return ri < rj
		}
		if merged[i].alias != merged[j].alias {
			return merged[i].alias < merged[j].alias
		}
		return merged[i].target < merged[j].target
	})

	var buf bytes.Buffer
	for _, u := range merged {
		if u.doc != "" {
			buf.WriteString(u.doc)
			buf.WriteByte('\n')
		}
		if u.isGlobal {
			buf.WriteString("global ")
		}
		buf.WriteString("using ")
		if u.isStatic {
			buf.WriteString("static ")
		}
		if u.alias != "" {
			buf.WriteString(u.alias)
			buf.WriteString(" = ")
		}
		buf.WriteString(u.target)
		buf.WriteByte(';')
		if u.comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(u.comment)
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes(), true
}

func probeCSharpNamespaceHeader(toks []jcToken, nsIdx int) (string, int, bool, bool) {
	n := len(toks)
	j := nsIdx + 1
	var parts []string
	for j < n {
		if toks[j].kind == jcTokComment {
			j++
			continue
		}
		if toks[j].kind == jcTokPunct && toks[j].text == ";" {
			return strings.Join(parts, ""), j, true, len(parts) > 0
		}
		if toks[j].kind == jcTokPunct && toks[j].text == "{" {
			return strings.Join(parts, ""), j, false, len(parts) > 0
		}
		parts = append(parts, toks[j].text)
		j++
	}
	return "", 0, false, false
}

func parseCSharpDecls(src []byte, toks []jcToken, startIdx, baseOffset int, hasFileScopedNS bool) ([]systemsDecl, []byte, bool, bool, bool) {
	n := len(toks)
	idx := startIdx
	var decls []systemsDecl
	seenKeys := map[string]struct{}{}
	hasUnattached := false
	hasDupKeys := false
	firstDeclStart := len(src)

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if len(decls) > 0 && commentStartIdx < idx {
				hasUnattached = true
			}
			break
		}
		if toks[idx].kind == jcTokPreproc {
			if isUnsafeCSharpPreproc(toks[idx].directive) {
				return nil, nil, false, false, false
			}
			idx++
			continue
		}

		docStartIdx := idx
		itemStart := toks[idx].start
		if commentStartIdx < idx {
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if !jcHasBlankLine(src, toks[k].end, nextStart) {
					docStartIdx = k
					nextStart = toks[k].start
					k--
				} else {
					break
				}
			}
			if len(decls) > 0 && docStartIdx > commentStartIdx {
				hasUnattached = true
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}

		if len(decls) == 0 && itemStart < firstDeclStart {
			firstDeclStart = itemStart
		}

		// Block-scoped namespace.
		if toks[idx].kind == jcTokIdent && toks[idx].text == "namespace" {
			name, braceIdx, isFileScoped, ok := probeCSharpNamespaceHeader(toks, idx)
			if !ok || isFileScoped {
				return nil, nil, false, false, false
			}
			after, ok := jcSkipBalanced(toks, braceIdx)
			if !ok {
				return nil, nil, false, false, false
			}
			closeBraceIdx := after - 1
			itemEnd := jcExtendToLineEnd(src, toks[closeBraceIdx].end)
			nextIdx := closeBraceIdx + 1
			if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
				nextIdx++
			}
			headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
			meta := csContainerMeta{
				isNamespace:      true,
				kind:             "namespace",
				name:             name,
				headerRaw:        headerRaw,
				headerNorm:       normalizeSystemsSrc(headerRaw),
				openBraceOffset:  toks[braceIdx].start,
				closeBraceOffset: toks[closeBraceIdx].start,
				src:              src,
				indent:           jcLineIndent(src, toks[idx].start),
			}
			key := "namespace:" + name
			if _, dup := seenKeys[key]; dup {
				hasDupKeys = true
			}
			seenKeys[key] = struct{}{}
			raw := strings.TrimSpace(string(src[itemStart:itemEnd]))
			decls = append(decls, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   itemStart,
				end:     itemEnd,
				meta:    meta,
			})
			idx = nextIdx
			continue
		}

		decl, endTokIdx, ok := parseCSharpTypeDecl(src, toks, idx, itemStart)
		if !ok {
			return nil, nil, false, false, false
		}
		itemEnd := jcExtendToLineEnd(src, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[decl.key]; dup {
			hasDupKeys = true
		}
		seenKeys[decl.key] = struct{}{}
		decl.end = itemEnd
		decl.src = strings.TrimSpace(string(src[itemStart:itemEnd]))
		decl.normSrc = normalizeSystemsSrc(decl.src)
		decls = append(decls, decl)
		idx = nextIdx
	}

	var postUsing []byte
	if !hasFileScopedNS {
		if len(decls) > 0 && firstDeclStart > baseOffset {
			postUsing = src[baseOffset:firstDeclStart]
		} else if len(decls) == 0 && len(src) > baseOffset {
			postUsing = src[baseOffset:]
		}
	}
	return decls, postUsing, hasUnattached, hasDupKeys, true
}

func skipCSharpAttributesAndModifiers(toks []jcToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == jcTokComment {
			i++
			continue
		}
		// Attribute: [...]
		if toks[i].kind == jcTokPunct && toks[i].text == "[" {
			after, ok := jcSkipBalanced(toks, i)
			if !ok {
				return 0, false
			}
			i = after
			continue
		}
		if toks[i].kind == jcTokIdent {
			switch toks[i].text {
			case "public", "private", "protected", "internal", "static", "abstract",
				"sealed", "partial", "readonly", "ref", "file", "new", "unsafe",
				"virtual", "override", "extern", "volatile", "async", "const", "required":
				i++
				continue
			}
		}
		break
	}
	return i, true
}

func csharpGenericArity(toks []jcToken, angleIdx int) (string, int) {
	if angleIdx >= len(toks) || toks[angleIdx].kind != jcTokPunct || toks[angleIdx].text != "<" {
		return "", angleIdx
	}
	after, ok := jcSkipAngleBrackets(toks, angleIdx)
	if !ok {
		return "", angleIdx
	}
	parts := splitTopLevelComma(toks[angleIdx+1 : after-1])
	return "<" + strconv.Itoa(len(parts)) + ">", after
}

func parseCSharpTypeDecl(src []byte, toks []jcToken, startTokIdx, itemStart int) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipCSharpAttributesAndModifiers(toks, startTokIdx)
	if !ok || cur >= n || toks[cur].kind != jcTokIdent {
		return systemsDecl{}, 0, false
	}

	kind := toks[cur].text
	switch kind {
	case "class", "struct", "interface", "enum":
		cur++
	case "record":
		cur++
		for cur < n && toks[cur].kind == jcTokComment {
			cur++
		}
		if cur < n && toks[cur].kind == jcTokIdent && (toks[cur].text == "class" || toks[cur].text == "struct") {
			kind = "record " + toks[cur].text
			cur++
		}
	case "delegate":
		// delegate ReturnType Name[<T>](params);
		endSemi := -1
		depth := 0
		for j := cur + 1; j < n; j++ {
			if toks[j].kind == jcTokPunct {
				switch toks[j].text {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
				case ";":
					if depth == 0 {
						endSemi = j
					}
				}
			}
			if endSemi >= 0 {
				break
			}
		}
		if endSemi < 0 {
			return systemsDecl{}, 0, false
		}
		// Find '(' at depth 0 to get delegate name.
		parenIdx := -1
		for j := cur + 1; j < endSemi; j++ {
			if toks[j].kind == jcTokPunct && toks[j].text == "(" {
				parenIdx = j
				break
			}
		}
		if parenIdx <= cur+1 {
			return systemsDecl{}, 0, false
		}
		nameIdx := parenIdx - 1
		arity := ""
		if toks[nameIdx].kind == jcTokPunct && toks[nameIdx].text == ">" {
			// Walk back to matching '<'.
			d := 0
			for nameIdx > cur {
				if toks[nameIdx].kind == jcTokPunct {
					if toks[nameIdx].text == ">" {
						d++
					} else if toks[nameIdx].text == "<" {
						d--
						if d == 0 {
							arity, _ = csharpGenericArity(toks, nameIdx)
							nameIdx--
							break
						}
					}
				}
				nameIdx--
			}
		}
		if nameIdx <= cur || toks[nameIdx].kind != jcTokIdent {
			return systemsDecl{}, 0, false
		}
		k := "type:" + strings.TrimPrefix(toks[nameIdx].text, "@") + arity
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endSemi, true
	default:
		return systemsDecl{}, 0, false
	}

	for cur < n && toks[cur].kind == jcTokComment {
		cur++
	}
	if cur >= n || toks[cur].kind != jcTokIdent {
		return systemsDecl{}, 0, false
	}
	name := strings.TrimPrefix(toks[cur].text, "@")
	arity, afterName := csharpGenericArity(toks, cur+1)

	// Scan to '{' or ';' (bodyless record like `public record Point(int X, int Y);`).
	depth := 0
	braceIdx := -1
	semiIdx := -1
	for j := afterName; j < n; j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "{":
				if depth == 0 {
					braceIdx = j
				}
			case ";":
				if depth == 0 {
					semiIdx = j
				}
			}
		}
		if braceIdx >= 0 || semiIdx >= 0 {
			break
		}
	}

	key := "type:" + name + arity
	if semiIdx >= 0 {
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semiIdx, true
	}
	if braceIdx < 0 {
		return systemsDecl{}, 0, false
	}
	after, ok := jcSkipBalanced(toks, braceIdx)
	if !ok {
		return systemsDecl{}, 0, false
	}
	closeBraceIdx := after - 1

	headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
	meta := csContainerMeta{
		isNamespace:      false,
		kind:             kind,
		name:             name,
		headerRaw:        headerRaw,
		headerNorm:       normalizeSystemsSrc(headerRaw),
		openBraceOffset:  toks[braceIdx].start,
		closeBraceOffset: toks[closeBraceIdx].start,
		src:              src,
		indent:           jcLineIndent(src, toks[startTokIdx].start),
	}
	return systemsDecl{
		key:     key,
		symbols: []string{key},
		start:   itemStart,
		meta:    meta,
	}, closeBraceIdx, true
}

func mergeCSharpContainer(bd, od, td systemsDecl) (systemsDecl, bool) {
	bm, ok1 := bd.meta.(csContainerMeta)
	om, ok2 := od.meta.(csContainerMeta)
	tm, ok3 := td.meta.(csContainerMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	if bm.isNamespace != om.isNamespace || bm.isNamespace != tm.isNamespace {
		return systemsDecl{}, false
	}
	if bm.kind != om.kind || bm.kind != tm.kind {
		return systemsDecl{}, false
	}
	// Do not merge enum bodies (reordering/concurrent appends can change implicit ordinal values).
	if bm.kind == "enum" {
		return systemsDecl{}, false
	}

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

	if bm.isNamespace {
		return mergeCSharpNamespaceBody(bd, bm, om, tm, mergedHeader)
	}
	return mergeCSharpTypeBody(bd, bm, om, tm, mergedHeader)
}

func mergeCSharpNamespaceBody(bd systemsDecl, bm, om, tm csContainerMeta, mergedHeader string) (systemsDecl, bool) {
	parseNS := func(m csContainerMeta) ([]systemsDecl, []byte, string, bool) {
		inner := m.src[m.openBraceOffset+1 : m.closeBraceOffset]
		toks, ok := lexJavaCSharp(inner, true)
		if !ok {
			return nil, nil, "", false
		}
		for _, tok := range toks {
			if tok.kind == jcTokPreproc && isUnsafeCSharpPreproc(tok.directive) {
				return nil, nil, "", false
			}
		}
		// Skip any namespace-internal usings into prologue (fail safe if both sides modify).
		idx := 0
		prologueEnd := 0
		for idx < len(toks) {
			if toks[idx].kind == jcTokComment {
				idx++
				continue
			}
			if isCSharpUsingStart(toks, idx) {
				semi := findCSharpUsingEnd(toks, idx)
				if semi < 0 {
					return nil, nil, "", false
				}
				prologueEnd = jcExtendToLineEnd(inner, toks[semi].end)
				idx = semi + 1
				continue
			}
			break
		}
		decls, _, hasUnattached, hasDupKeys, ok := parseCSharpDecls(inner, toks, idx, prologueEnd, true)
		if !ok || hasUnattached || hasDupKeys {
			return nil, nil, "", false
		}
		indent := ""
		if len(decls) > 0 {
			indent = jcLineIndent(inner, decls[0].start)
		}
		return decls, inner[:prologueEnd], indent, true
	}

	bDecls, bPro, bInd, ok := parseNS(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oDecls, oPro, oInd, ok := parseNS(om)
	if !ok {
		return systemsDecl{}, false
	}
	tDecls, tPro, tInd, ok := parseNS(tm)
	if !ok {
		return systemsDecl{}, false
	}

	mergedPro, proClean := diffutil.Merge3(bPro, oPro, tPro, "ours", "theirs")
	if !proClean {
		return systemsDecl{}, false
	}

	mergedDecls, ok := mergeSystemsDecls(bDecls, oDecls, tDecls, mergeCSharpContainer)
	if !ok {
		return systemsDecl{}, false
	}

	childIndent := bInd
	if childIndent == "" {
		childIndent = oInd
	}
	if childIndent == "" {
		childIndent = tInd
	}
	if childIndent == "" {
		childIndent = bm.indent + "    "
	}

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteString("\n")
	buf.WriteString(bm.indent)
	buf.WriteString("{\n")
	wrote := false
	if len(bytes.TrimSpace(mergedPro)) > 0 {
		buf.WriteString(reindentBlock(string(bytes.TrimSpace(mergedPro)), childIndent))
		buf.WriteByte('\n')
		wrote = true
	}
	for i, d := range mergedDecls {
		if i > 0 || wrote {
			buf.WriteByte('\n')
		}
		buf.WriteString(reindentBlock(d.src, childIndent))
		buf.WriteByte('\n')
	}
	buf.WriteString(bm.indent)
	buf.WriteByte('}')

	outSrc := buf.String()
	return systemsDecl{
		key:     bd.key,
		symbols: bd.symbols,
		src:     outSrc,
		normSrc: normalizeSystemsSrc(outSrc),
	}, true
}

func mergeCSharpTypeBody(bd systemsDecl, bm, om, tm csContainerMeta, mergedHeader string) (systemsDecl, bool) {
	bMembers, bInd, ok := parseCSharpTypeMembers(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oMembers, oInd, ok := parseCSharpTypeMembers(om)
	if !ok {
		return systemsDecl{}, false
	}
	tMembers, tInd, ok := parseCSharpTypeMembers(tm)
	if !ok {
		return systemsDecl{}, false
	}

	mergedMembers, ok := mergeSystemsDecls(bMembers, oMembers, tMembers, mergeCSharpContainer)
	if !ok {
		return systemsDecl{}, false
	}

	memberIndent := bInd
	if memberIndent == "" {
		memberIndent = oInd
	}
	if memberIndent == "" {
		memberIndent = tInd
	}
	if memberIndent == "" {
		memberIndent = bm.indent + "    "
	}

	// Preserve Allman vs K&R brace placement from base header.
	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	bracePrefix := " "
	if bm.openBraceOffset > 0 && bytes.Contains(bm.src[max(0, bm.openBraceOffset-8):bm.openBraceOffset], []byte("\n")) {
		bracePrefix = "\n" + bm.indent
	}
	buf.WriteString(bracePrefix)
	buf.WriteString("{\n")
	for i, m := range mergedMembers {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(reindentBlock(m.src, memberIndent))
		buf.WriteByte('\n')
	}
	buf.WriteString(bm.indent)
	buf.WriteByte('}')

	outSrc := buf.String()
	return systemsDecl{
		key:     bd.key,
		symbols: bd.symbols,
		src:     outSrc,
		normSrc: normalizeSystemsSrc(outSrc),
	}, true
}

func parseCSharpTypeMembers(meta csContainerMeta) ([]systemsDecl, string, bool) {
	return parseCSharpTypeMembersInternal(meta, false)
}

func parseCSharpTypeMembersInternal(meta csContainerMeta, allowDups bool) ([]systemsDecl, string, bool) {
	inner := meta.src[meta.openBraceOffset+1 : meta.closeBraceOffset]
	toks, ok := lexJavaCSharp(inner, true)
	if !ok {
		return nil, "", false
	}
	for _, tok := range toks {
		if tok.kind == jcTokPreproc && isUnsafeCSharpPreproc(tok.directive) {
			return nil, "", false
		}
	}

	n := len(toks)
	idx := 0
	var members []systemsDecl
	seenKeys := map[string]struct{}{}
	memberIndent := ""

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == jcTokComment {
			idx++
		}
		if idx >= n {
			if commentStartIdx < idx && !allowDups {
				return nil, "", false // trailing unattached comment
			}
			break
		}
		if toks[idx].kind == jcTokPreproc {
			idx++
			continue
		}
		if toks[idx].kind == jcTokPunct && toks[idx].text == ";" {
			idx++
			continue
		}

		docStartIdx := idx
		itemStart := toks[idx].start
		if commentStartIdx < idx {
			k := idx - 1
			nextStart := toks[idx].start
			for k >= commentStartIdx {
				if !jcHasBlankLine(inner, toks[k].end, nextStart) {
					docStartIdx = k
					nextStart = toks[k].start
					k--
				} else {
					break
				}
			}
			if docStartIdx > commentStartIdx && !allowDups {
				return nil, "", false // floating comment between members
			}
			if docStartIdx < idx {
				itemStart = toks[docStartIdx].start
			}
		}
		if memberIndent == "" {
			memberIndent = jcLineIndent(inner, itemStart)
		}

		member, endTokIdx, ok := parseCSharpMember(inner, toks, idx, itemStart, meta.name)
		if !ok {
			return nil, "", false
		}
		itemEnd := jcExtendToLineEnd(inner, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == jcTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if !allowDups {
			if _, dup := seenKeys[member.key]; dup {
				return nil, "", false
			}
		}
		seenKeys[member.key] = struct{}{}
		member.end = itemEnd
		member.src = strings.TrimSpace(string(inner[itemStart:itemEnd]))
		member.normSrc = normalizeSystemsSrc(member.src)
		members = append(members, member)
		idx = nextIdx
	}

	return members, memberIndent, true
}

func parseCSharpMember(src []byte, toks []jcToken, startTokIdx, itemStart int, enclosingName string) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := skipCSharpAttributesAndModifiers(toks, startTokIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}

	// Nested type declaration.
	if toks[cur].kind == jcTokIdent {
		switch toks[cur].text {
		case "class", "struct", "interface", "enum", "record", "delegate":
			return parseCSharpTypeDecl(src, toks, startTokIdx, itemStart)
		}
	}

	// Finalizer: `~ClassName() { ... }` or `~ClassName() => ...;`
	if toks[cur].kind == jcTokPunct && toks[cur].text == "~" && cur+2 < n && toks[cur+1].kind == jcTokIdent && toks[cur+2].kind == jcTokPunct && toks[cur+2].text == "(" {
		afterParen, ok := jcSkipBalanced(toks, cur+2)
		if !ok {
			return systemsDecl{}, 0, false
		}
		endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
		if !ok {
			return systemsDecl{}, 0, false
		}
		k := "dtor:" + strings.TrimPrefix(toks[cur+1].text, "@")
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Event: `event Type Name;` or `event Type Name { add ... remove ... }`
	if toks[cur].kind == jcTokIdent && toks[cur].text == "event" {
		endIdx, braceOrSemi, ok := scanCSharpMemberHeaderStop(toks, cur+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		var bodyEnd int
		if toks[braceOrSemi].text == "{" {
			after, ok := jcSkipBalanced(toks, braceOrSemi)
			if !ok {
				return systemsDecl{}, 0, false
			}
			bodyEnd = after - 1
		} else {
			bodyEnd = endIdx
		}
		name := lastCSharpMemberName(toks[cur+1 : braceOrSemi])
		if name == "" {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: "event:" + name, symbols: []string{"member:" + name}, start: itemStart}, bodyEnd, true
	}

	// Conversion operator: `implicit operator T(params)` / `explicit operator T(params)`
	if toks[cur].kind == jcTokIdent && (toks[cur].text == "implicit" || toks[cur].text == "explicit") &&
		cur+1 < n && toks[cur+1].kind == jcTokIdent && toks[cur+1].text == "operator" {
		parenIdx := -1
		for j := cur + 2; j < n; j++ {
			if toks[j].kind == jcTokPunct && toks[j].text == "(" {
				parenIdx = j
				break
			}
		}
		if parenIdx < 0 {
			return systemsDecl{}, 0, false
		}
		afterParen, ok := jcSkipBalanced(toks, parenIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
		if !ok {
			return systemsDecl{}, 0, false
		}
		convType := jcNormalizeTokens(toks[cur+2 : parenIdx])
		params := canonicalCSharpParamTypes(toks[parenIdx+1 : afterParen-1])
		k := "op:" + toks[cur].text + ":" + convType + "(" + params + ")"
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Constructor: `ClassName(params) [: base(...)|this(...)] ({ ... } | => ... ;)`
	if toks[cur].kind == jcTokIdent && strings.TrimPrefix(toks[cur].text, "@") == enclosingName &&
		cur+1 < n && toks[cur+1].kind == jcTokPunct && toks[cur+1].text == "(" {
		afterParen, ok := jcSkipBalanced(toks, cur+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
		if !ok {
			return systemsDecl{}, 0, false
		}
		isStatic := false
		for j := startTokIdx; j < cur; j++ {
			if toks[j].kind == jcTokIdent && toks[j].text == "static" {
				isStatic = true
			}
		}
		if isStatic {
			k := "cctor:" + enclosingName
			return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
		}
		paramSig := canonicalCSharpParamTypes(toks[cur+2 : afterParen-1])
		k := "ctor:" + paramSig
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
	}

	// Scan forward at depth 0 to classify operator, indexer, method, property, or field.
	angleDepth := 0
	for j := cur; j < n; j++ {
		if toks[j].kind == jcTokComment {
			continue
		}
		// Operator overload: `ReturnType operator +(params)`
		if angleDepth == 0 && toks[j].kind == jcTokIdent && toks[j].text == "operator" {
			parenIdx := -1
			for k := j + 1; k < n; k++ {
				if toks[k].kind == jcTokPunct && toks[k].text == "(" {
					parenIdx = k
					break
				}
			}
			if parenIdx < 0 {
				return systemsDecl{}, 0, false
			}
			afterParen, ok := jcSkipBalanced(toks, parenIdx)
			if !ok {
				return systemsDecl{}, 0, false
			}
			endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
			if !ok {
				return systemsDecl{}, 0, false
			}
			opSym := jcNormalizeTokens(toks[j+1 : parenIdx])
			params := canonicalCSharpParamTypes(toks[parenIdx+1 : afterParen-1])
			key := "op:" + opSym + "(" + params + ")"
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endIdx, true
		}
		// Indexer: `Type this[params] { ... }` or `=> ...;`
		if angleDepth == 0 && toks[j].kind == jcTokIdent && toks[j].text == "this" &&
			j+1 < n && toks[j+1].kind == jcTokPunct && toks[j+1].text == "[" {
			afterBrack, ok := jcSkipBalanced(toks, j+1)
			if !ok {
				return systemsDecl{}, 0, false
			}
			endIdx, ok := scanCSharpMemberBodyEnd(toks, afterBrack, true)
			if !ok {
				return systemsDecl{}, 0, false
			}
			paramSig := canonicalCSharpParamTypes(toks[j+2 : afterBrack-1])
			key := "indexer:" + paramSig
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endIdx, true
		}
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "<":
				angleDepth++
			case ">":
				if angleDepth > 0 {
					angleDepth--
				}
			case ">>":
				angleDepth -= 2
				if angleDepth < 0 {
					angleDepth = 0
				}
			case "[":
				after, ok := jcSkipBalanced(toks, j)
				if !ok {
					return systemsDecl{}, 0, false
				}
				j = after - 1
			case "(":
				if angleDepth == 0 {
					// Tuple return type like `(int a, int b) Foo()` has `(` right at `cur`!
					if j == cur {
						afterTuple, ok := jcSkipBalanced(toks, j)
						if !ok {
							return systemsDecl{}, 0, false
						}
						j = afterTuple - 1
						continue
					}
					// Method!
					afterParen, ok := jcSkipBalanced(toks, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					name, arity, ok := extractCSharpMethodName(toks, cur, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					endIdx, ok := scanCSharpMemberBodyEnd(toks, afterParen, false)
					if !ok {
						return systemsDecl{}, 0, false
					}
					paramSig := canonicalCSharpParamTypes(toks[j+1 : afterParen-1])
					key := "method:" + name + arity + "(" + paramSig + ")"
					return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endIdx, true
				}
			case "{":
				if angleDepth == 0 {
					// Property with `{ get; set; }` (plus optional `= init;`).
					name := lastCSharpMemberName(toks[cur:j])
					if name == "" {
						return systemsDecl{}, 0, false
					}
					after, ok := jcSkipBalanced(toks, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					endIdx := after - 1
					nxt := after
					for nxt < n && toks[nxt].kind == jcTokComment {
						nxt++
					}
					if nxt < n && toks[nxt].kind == jcTokPunct && toks[nxt].text == "=" {
						semi := findCSharpUsingEnd(toks, nxt)
						if semi < 0 {
							return systemsDecl{}, 0, false
						}
						endIdx = semi
					}
					return systemsDecl{key: "prop:" + name, symbols: []string{"member:" + name}, start: itemStart}, endIdx, true
				}
			case "=>":
				if angleDepth == 0 {
					// Expression-bodied property: `public int Count => _items.Count;`
					name := lastCSharpMemberName(toks[cur:j])
					if name == "" {
						return systemsDecl{}, 0, false
					}
					semi := findCSharpUsingEnd(toks, j+1)
					if semi < 0 {
						return systemsDecl{}, 0, false
					}
					return systemsDecl{key: "prop:" + name, symbols: []string{"member:" + name}, start: itemStart}, semi, true
				}
			case "=", ";":
				if angleDepth == 0 {
					// Field / constant declaration ending at ';'.
					semi := j
					if toks[j].text == "=" {
						semi = findCSharpUsingEnd(toks, j+1)
						if semi < 0 {
							return systemsDecl{}, 0, false
						}
					}
					fieldNames := extractFieldNames(toks[cur:semi], true)
					if len(fieldNames) == 0 {
						return systemsDecl{}, 0, false
					}
					syms := make([]string, 0, len(fieldNames))
					for _, fn := range fieldNames {
						syms = append(syms, "member:"+fn)
					}
					if len(fieldNames) == 1 {
						return systemsDecl{key: "field:" + fieldNames[0], symbols: syms, start: itemStart}, semi, true
					}
					sorted := append([]string(nil), fieldNames...)
					sort.Strings(sorted)
					return systemsDecl{key: "fields:" + strings.Join(sorted, ","), symbols: syms, start: itemStart}, semi, true
				}
			}
		}
	}
	return systemsDecl{}, 0, false
}

func scanCSharpMemberHeaderStop(toks []jcToken, start int) (int, int, bool) {
	depth := 0
	for j := start; j < len(toks); j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "{", ";":
				if depth == 0 {
					return j, j, true
				}
			}
		}
	}
	return 0, 0, false
}

func scanCSharpMemberBodyEnd(toks []jcToken, afterSig int, isPropertyOrIndexer bool) (int, bool) {
	n := len(toks)
	depth := 0
	for j := afterSig; j < n; j++ {
		if toks[j].kind == jcTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "=>":
				if depth == 0 {
					semi := findCSharpUsingEnd(toks, j+1)
					if semi < 0 {
						return 0, false
					}
					return semi, true
				}
			case "{":
				if depth == 0 {
					after, ok := jcSkipBalanced(toks, j)
					if !ok {
						return 0, false
					}
					if isPropertyOrIndexer {
						nxt := after
						for nxt < n && toks[nxt].kind == jcTokComment {
							nxt++
						}
						if nxt < n && toks[nxt].kind == jcTokPunct && toks[nxt].text == "=" {
							semi := findCSharpUsingEnd(toks, nxt)
							if semi < 0 {
								return 0, false
							}
							return semi, true
						}
					}
					return after - 1, true
				}
			case ";":
				if depth == 0 {
					return j, true
				}
			}
		}
	}
	return 0, false
}

func extractCSharpMethodName(toks []jcToken, start, parenIdx int) (string, string, bool) {
	j := parenIdx - 1
	for j >= start && toks[j].kind == jcTokComment {
		j--
	}
	if j < start {
		return "", "", false
	}
	arity := ""
	if toks[j].kind == jcTokPunct && toks[j].text == ">" {
		d := 0
		for j >= start {
			if toks[j].kind == jcTokPunct {
				if toks[j].text == ">" {
					d++
				} else if toks[j].text == "<" {
					d--
					if d == 0 {
						arity, _ = csharpGenericArity(toks, j)
						j--
						break
					}
				}
			}
			j--
		}
	}
	for j >= start && toks[j].kind == jcTokComment {
		j--
	}
	if j < start || toks[j].kind != jcTokIdent {
		return "", "", false
	}
	// Support explicit interface implementation like `IDisposable.Dispose`.
	parts := []string{strings.TrimPrefix(toks[j].text, "@")}
	j--
	for j >= start+1 && toks[j].kind == jcTokPunct && toks[j].text == "." && toks[j-1].kind == jcTokIdent {
		parts = append([]string{strings.TrimPrefix(toks[j-1].text, "@")}, parts...)
		j -= 2
	}
	return strings.Join(parts, "."), arity, true
}

func lastCSharpMemberName(toks []jcToken) string {
	j := len(toks) - 1
	for j >= 0 && toks[j].kind == jcTokComment {
		j--
	}
	if j < 0 || toks[j].kind != jcTokIdent {
		return ""
	}
	parts := []string{strings.TrimPrefix(toks[j].text, "@")}
	j--
	for j >= 1 && toks[j].kind == jcTokPunct && toks[j].text == "." && toks[j-1].kind == jcTokIdent {
		parts = append([]string{strings.TrimPrefix(toks[j-1].text, "@")}, parts...)
		j -= 2
	}
	return strings.Join(parts, ".")
}

func canonicalCSharpParamTypes(toks []jcToken) string {
	parts := splitTopLevelComma(toks)
	var out []string
	for _, p := range parts {
		// Strip leading attributes `[...]` and `this`/`params`/`scoped`.
		i := 0
		var refMod string
		for i < len(p) {
			if p[i].kind == jcTokComment {
				i++
				continue
			}
			if p[i].kind == jcTokPunct && p[i].text == "[" {
				if after, ok := jcSkipBalanced(p, i); ok {
					i = after
					continue
				}
			}
			if p[i].kind == jcTokIdent {
				switch p[i].text {
				case "this", "params", "scoped":
					i++
					continue
				case "ref", "out", "in":
					// In C#, ref/out/in cannot overload one another (CS0663),
					// while value vs ref/out/in is a valid overload.
					refMod = "ref "
					i++
					continue
				}
			}
			break
		}
		// Strip default value `= ...` at depth 0.
		limit := len(p)
		depth := 0
		for j := i; j < len(p); j++ {
			if p[j].kind == jcTokPunct {
				switch p[j].text {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
				case "=":
					if depth == 0 {
						limit = j
					}
				}
			}
			if limit < len(p) {
				break
			}
		}
		var cleaned []jcToken
		for j := i; j < limit; j++ {
			if p[j].kind != jcTokComment {
				cleaned = append(cleaned, p[j])
			}
		}
		if len(cleaned) == 0 {
			continue
		}
		// Strip trailing parameter name identifier (unless sole token).
		end := len(cleaned)
		if end > 1 && cleaned[end-1].kind == jcTokIdent {
			end--
		}
		out = append(out, refMod+jcNormalizeTokens(cleaned[:end]))
	}
	return strings.Join(out, ",")
}

func assembleAndVerifyCSharp(header, usings, fileScopedNS, postUsing, body []byte) ([]byte, bool) {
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

	if len(bytes.TrimSpace(header)) > 0 {
		buf.Write(bytes.TrimRight(header, " \t\r\n"))
		buf.WriteByte('\n')
	}
	writePart(usings)
	writePart(fileScopedNS)
	writePart(postUsing)
	writePart(body)

	out := buf.Bytes()
	if len(out) == 0 {
		return out, true
	}
	parsed, ok := parseCSharpFileForMerge(out)
	if !ok || parsed.hasDupKeys {
		return nil, false
	}
	return out, true
}

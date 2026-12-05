package merge

import (
	"bytes"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// C / C++ (.c, .h, .cc, .cpp, .cxx, .hpp, .hh, .hxx) pure-Go lexer
// ---------------------------------------------------------------------------

type cppTokKind int

const (
	cppTokIdent cppTokKind = iota
	cppTokString
	cppTokChar
	cppTokNumber
	cppTokPunct
	cppTokComment
	cppTokPreproc
)

type cppToken struct {
	kind      cppTokKind
	text      string
	directive string // lowercase preprocessor directive name (e.g. "include", "ifdef", "define", "pragma")
	start     int
	end       int
}

func lexCpp(src []byte) ([]cppToken, bool) {
	if hasNulByte(src) {
		return nil, false
	}
	n := len(src)
	var toks []cppToken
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

		// Preprocessor directive at start of line (supporting `\` line continuations
		// and multi-line `/* ... */` comments inside the directive).
		if lineStart && c == '#' {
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
			for i < n {
				if src[i] == '\\' {
					if i+1 < n && src[i+1] == '\n' {
						i += 2
						continue
					}
					if i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
						i += 3
						continue
					}
				}
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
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
					continue
				}
				if src[i] == '/' && i+1 < n && src[i+1] == '/' {
					// Line comment inside preprocessor line (ends at unescaped newline).
					i += 2
					for i < n && src[i] != '\n' {
						if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
							i += 2
							continue
						}
						if src[i] == '\\' && i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
							i += 3
							continue
						}
						i++
					}
					break
				}
				if src[i] == '\n' {
					break
				}
				i++
			}
			toks = append(toks, cppToken{
				kind:      cppTokPreproc,
				text:      string(src[start:i]),
				directive: dir,
				start:     start,
				end:       i,
			})
			lineStart = false
			continue
		}
		lineStart = false

		// Line comment: //... (respecting `\` line continuation).
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			i += 2
			for i < n && src[i] != '\n' {
				if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
					i += 2
					continue
				}
				if src[i] == '\\' && i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
					i += 3
					continue
				}
				i++
			}
			toks = append(toks, cppToken{kind: cppTokComment, text: string(src[start:i]), start: start, end: i})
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
			toks = append(toks, cppToken{kind: cppTokComment, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// C++ raw string literal: [u8|u|U|L]R"delim(...)delim"
		if end, ok, matched := scanCppRawString(src, i); matched {
			if !ok {
				return nil, false
			}
			toks = append(toks, cppToken{kind: cppTokString, text: string(src[i:end]), start: i, end: end})
			i = end
			continue
		}

		// Prefixed string or char literal: [u8|u|U|L]"..." or [u8|u|U|L]'...'
		if pfxLen := cppLiteralPrefixLen(src, i); pfxLen > 0 && i+pfxLen < n && (src[i+pfxLen] == '"' || src[i+pfxLen] == '\'') {
			quote := src[i+pfxLen]
			end, ok := scanCppQuoted(src, i+pfxLen, quote)
			if !ok {
				return nil, false
			}
			kind := cppTokString
			if quote == '\'' {
				kind = cppTokChar
			}
			toks = append(toks, cppToken{kind: kind, text: string(src[i:end]), start: i, end: end})
			i = end
			continue
		}

		// Normal string literal: "..."
		if c == '"' {
			end, ok := scanCppQuoted(src, i, '"')
			if !ok {
				return nil, false
			}
			toks = append(toks, cppToken{kind: cppTokString, text: string(src[i:end]), start: i, end: end})
			i = end
			continue
		}

		// Char literal: '...'
		if c == '\'' {
			end, ok := scanCppQuoted(src, i, '\'')
			if !ok {
				return nil, false
			}
			toks = append(toks, cppToken{kind: cppTokChar, text: string(src[i:end]), start: i, end: end})
			i = end
			continue
		}

		// Identifier
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentCont(src[i]) {
				i++
			}
			toks = append(toks, cppToken{kind: cppTokIdent, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Number literal (including C++14 digit separators like 1'000'000).
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n {
				ch := src[i]
				if ch == '\'' && i+1 < n && isHexOrDigit(src[i+1]) {
					i += 2
					continue
				}
				if (ch == 'e' || ch == 'E' || ch == 'p' || ch == 'P') && i+1 < n && (src[i+1] == '+' || src[i+1] == '-') {
					i += 2
					continue
				}
				if isIdentCont(ch) || (ch == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9') {
					i++
					continue
				}
				break
			}
			toks = append(toks, cppToken{kind: cppTokNumber, text: string(src[start:i]), start: start, end: i})
			continue
		}

		// Delimiters with balance check.
		switch c {
		case '{', '(', '[':
			delimStack = append(delimStack, c)
			toks = append(toks, cppToken{kind: cppTokPunct, text: string(c), start: i, end: i + 1})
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
			toks = append(toks, cppToken{kind: cppTokPunct, text: string(c), start: i, end: i + 1})
			i++
			continue
		}

		// Multi-char punctuation.
		if i+2 < n {
			three := string(src[i : i+3])
			switch three {
			case "...", "<=>", "->*", "<<=", ">>=":
				toks = append(toks, cppToken{kind: cppTokPunct, text: three, start: i, end: i + 3})
				i += 3
				continue
			}
		}
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "::", "->", ".*", "==", "!=", "<=", ">=", "&&", "||", "<<", ">>", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "++", "--":
				toks = append(toks, cppToken{kind: cppTokPunct, text: two, start: i, end: i + 2})
				i += 2
				continue
			}
		}

		if c >= 0x80 {
			return nil, false
		}
		toks = append(toks, cppToken{kind: cppTokPunct, text: string(c), start: i, end: i + 1})
		i++
	}

	if len(delimStack) != 0 {
		return nil, false
	}
	return toks, true
}

func isHexOrDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func cppLiteralPrefixLen(src []byte, i int) int {
	n := len(src)
	if i+2 < n && src[i] == 'u' && src[i+1] == '8' {
		return 2
	}
	if i < n && (src[i] == 'u' || src[i] == 'U' || src[i] == 'L') {
		return 1
	}
	return 0
}

func scanCppRawString(src []byte, start int) (int, bool, bool) {
	n := len(src)
	i := start
	if p := cppLiteralPrefixLen(src, i); p > 0 && i+p+1 < n && src[i+p] == 'R' && src[i+p+1] == '"' {
		i += p
	}
	if i+1 >= n || src[i] != 'R' || src[i+1] != '"' {
		return 0, false, false
	}
	i += 2 // past R"
	delimStart := i
	for i < n && src[i] != '(' {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == ')' || ch == '\\' || i-delimStart > 16 {
			return 0, false, true
		}
		i++
	}
	if i >= n || src[i] != '(' {
		return 0, false, true
	}
	delim := src[delimStart:i]
	i++ // past '('
	closeSeq := append(append([]byte{')'}, delim...), '"')
	idx := bytes.Index(src[i:], closeSeq)
	if idx < 0 {
		return 0, false, true
	}
	return i + idx + len(closeSeq), true, true
}

func scanCppQuoted(src []byte, start int, quote byte) (int, bool) {
	n := len(src)
	i := start + 1
	for i < n {
		if src[i] == '\\' {
			if i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
				i += 3
				continue
			}
			i += 2
			continue
		}
		if src[i] == '\n' || src[i] == '\r' {
			return 0, false
		}
		if src[i] == quote {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Outer header include guard detection & unwrapping
// ---------------------------------------------------------------------------

type cppGuardWrap struct {
	hasGuard  bool
	guardName string
	prologue  []byte
	inner     []byte
	epilogue  []byte
}

func unwrapCppIncludeGuard(src []byte) (cppGuardWrap, bool) {
	toks, ok := lexCpp(src)
	if !ok {
		return cppGuardWrap{}, false
	}
	n := len(toks)

	// Find first non-comment token.
	first := 0
	for first < n && toks[first].kind == cppTokComment {
		first++
	}
	if first >= n || toks[first].kind != cppTokPreproc {
		return cppGuardWrap{inner: src}, true
	}

	guardName := extractIfndefGuardName(toks[first])
	if guardName == "" {
		return cppGuardWrap{inner: src}, true
	}

	// Next non-comment token must be `#define <guardName>` (empty or `1`).
	second := first + 1
	for second < n && toks[second].kind == cppTokComment {
		second++
	}
	if second >= n || toks[second].kind != cppTokPreproc || !matchesDefineGuard(toks[second], guardName) {
		return cppGuardWrap{inner: src}, true
	}

	// Find last non-comment token.
	last := n - 1
	for last >= 0 && toks[last].kind == cppTokComment {
		last--
	}
	if last <= second || toks[last].kind != cppTokPreproc || toks[last].directive != "endif" {
		return cppGuardWrap{inner: src}, true
	}

	// Verify conditional nesting: depth starts at 1 at `first` and must reach 0
	// ONLY at `last`, with NO `#else` or `#elif` at depth 1.
	depth := 1
	for j := first + 1; j <= last; j++ {
		if toks[j].kind != cppTokPreproc {
			continue
		}
		switch toks[j].directive {
		case "if", "ifdef", "ifndef":
			depth++
		case "else", "elif":
			if depth == 1 {
				return cppGuardWrap{inner: src}, true
			}
		case "endif":
			depth--
			if depth == 0 && j != last {
				return cppGuardWrap{inner: src}, true
			}
			if depth < 0 {
				return cppGuardWrap{}, false
			}
		}
	}
	if depth != 0 {
		return cppGuardWrap{}, false
	}

	proEnd := jcExtendToLineEnd(src, toks[second].end)
	// Start epilogue at the beginning of the `#endif` line.
	epiStart := toks[last].start
	for epiStart > proEnd && src[epiStart-1] != '\n' {
		epiStart--
	}
	if epiStart < proEnd {
		return cppGuardWrap{inner: src}, true
	}

	return cppGuardWrap{
		hasGuard:  true,
		guardName: guardName,
		prologue:  src[:proEnd],
		inner:     src[proEnd:epiStart],
		epilogue:  src[epiStart:],
	}, true
}

func extractIfndefGuardName(tok cppToken) string {
	// Strip trailing comment from directive text.
	line := stripCppLineComment(tok.text)
	line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "#"))
	if tok.directive == "ifndef" {
		rest := strings.TrimSpace(strings.TrimPrefix(line, "ifndef"))
		if isSimpleIdent(rest) {
			return rest
		}
		return ""
	}
	if tok.directive == "if" {
		rest := strings.TrimSpace(strings.TrimPrefix(line, "if"))
		if strings.HasPrefix(rest, "!defined") {
			r := strings.TrimSpace(strings.TrimPrefix(rest, "!defined"))
			if strings.HasPrefix(r, "(") && strings.HasSuffix(r, ")") {
				r = strings.TrimSpace(r[1 : len(r)-1])
			}
			if isSimpleIdent(r) {
				return r
			}
		}
	}
	return ""
}

func matchesDefineGuard(tok cppToken, guardName string) bool {
	if tok.directive != "define" {
		return false
	}
	line := stripCppLineComment(tok.text)
	line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "#"))
	rest := strings.TrimSpace(strings.TrimPrefix(line, "define"))
	fields := strings.Fields(rest)
	if len(fields) == 0 || fields[0] != guardName {
		return false
	}
	if len(fields) == 1 {
		return true
	}
	return len(fields) == 2 && fields[1] == "1"
}

func stripCppLineComment(s string) string {
	if idx := strings.Index(s, "//"); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.Index(s, "/*"); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func isSimpleIdent(s string) bool {
	if len(s) == 0 || !isIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isIdentCont(s[i]) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// C / C++ structural parser & 3-way auto-merger
// ---------------------------------------------------------------------------

type cppIncludeSpec struct {
	isSystem bool   // true for <...>, false for "..."
	target   string // path inside <> or ""
	doc      string
	comment  string
}

func (s cppIncludeSpec) key() string {
	if s.isSystem {
		return "<" + s.target + ">"
	}
	return `"` + s.target + `"`
}

type cppContainerMeta struct {
	kind             string // "namespace" or "extern"
	name             string
	headerRaw        string
	headerNorm       string
	openBraceOffset  int
	closeBraceOffset int
	src              []byte
	indent           string
}

type parsedCppFile struct {
	src                 []byte
	header              []byte // leading comments + optional #pragma once
	includeStart        int
	includeEnd          int
	includeRaw          []byte
	includes            []cppIncludeSpec
	hasIncludes         bool
	systemFirst         bool
	hasUnsafeIncPreproc bool
	bodyOffset          int
	postInclude         []byte
	decls               []systemsDecl
	hasBodyPreproc      bool
	hasUnattached       bool
	hasDupKeys          bool
	stage2ParseFailed   bool
}

func mergeCppAST(base, ours, theirs []byte) ([]byte, bool) {
	bw, ok := unwrapCppIncludeGuard(base)
	if !ok {
		return nil, false
	}
	ow, ok := unwrapCppIncludeGuard(ours)
	if !ok {
		return nil, false
	}
	tw, ok := unwrapCppIncludeGuard(theirs)
	if !ok {
		return nil, false
	}

	if bw.hasGuard != ow.hasGuard || bw.hasGuard != tw.hasGuard {
		return nil, false
	}
	if bw.hasGuard {
		if !compatibleOptionalName(bw.guardName, ow.guardName, tw.guardName) {
			return nil, false
		}
		mergedPro, proClean := diffutil.Merge3(bw.prologue, ow.prologue, tw.prologue, "ours", "theirs")
		if !proClean {
			return nil, false
		}
		mergedEpi, epiClean := diffutil.Merge3(bw.epilogue, ow.epilogue, tw.epilogue, "ours", "theirs")
		if !epiClean {
			return nil, false
		}
		mergedInner, ok := mergeCppInner(bw.inner, ow.inner, tw.inner)
		if !ok {
			return nil, false
		}
		var buf bytes.Buffer
		buf.Write(bytes.TrimRight(mergedPro, " \t\r\n"))
		buf.WriteString("\n\n")
		buf.Write(bytes.Trim(mergedInner, "\n"))
		buf.WriteString("\n\n")
		buf.Write(bytes.TrimLeft(mergedEpi, "\n"))
		if buf.Len() > 0 && buf.Bytes()[buf.Len()-1] != '\n' {
			buf.WriteByte('\n')
		}
		out := buf.Bytes()
		// Re-verify the wrapped header end-to-end.
		vw, ok := unwrapCppIncludeGuard(out)
		if !ok || !vw.hasGuard {
			return nil, false
		}
		if _, ok := parseCppFileForMerge(vw.inner); !ok {
			return nil, false
		}
		return out, true
	}

	return mergeCppInner(base, ours, theirs)
}

func mergeCppInner(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseCppFileForMerge(base)
	if !ok {
		return nil, false
	}
	o, ok := parseCppFileForMerge(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseCppFileForMerge(theirs)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedIncludes, incOK := mergeCppIncludes(b, o, t)
	if !incOK {
		return nil, false
	}

	// Stage 1: Clean line-level body merge + structurally merged #includes.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if out, ok := assembleAndVerifyCpp(mergedHeader, mergedIncludes, nil, mergedBody); ok {
			return out, true
		}
	}

	// Stage 2: Top-level definitions merge (fail safe on any preprocessor
	// directive inside the declaration region, unattached comments, or duplicates).
	if b.hasBodyPreproc || o.hasBodyPreproc || t.hasBodyPreproc {
		return nil, false
	}
	if b.stage2ParseFailed || o.stage2ParseFailed || t.stage2ParseFailed {
		return nil, false
	}
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupKeys || o.hasDupKeys || t.hasDupKeys {
		return nil, false
	}

	mergedPostInc, postClean := diffutil.Merge3(b.postInclude, o.postInclude, t.postInclude, "ours", "theirs")
	if !postClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeSystemsDecls(b.decls, o.decls, t.decls, mergeCppContainer)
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

	return assembleAndVerifyCpp(mergedHeader, mergedIncludes, mergedPostInc, bodyBuf.Bytes())
}

func isCppIncludeHazardPreproc(dir string) bool {
	switch dir {
	case "if", "ifdef", "ifndef", "else", "elif", "endif", "define", "undef", "pragma", "error", "line":
		return true
	default:
		return false
	}
}

func isPragmaOnce(tok cppToken) bool {
	if tok.kind != cppTokPreproc || tok.directive != "pragma" {
		return false
	}
	line := stripCppLineComment(tok.text)
	line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "#"))
	rest := strings.TrimSpace(strings.TrimPrefix(line, "pragma"))
	return rest == "once"
}

func parseCppFileForMerge(src []byte) (*parsedCppFile, bool) {
	toks, ok := lexCpp(src)
	if !ok {
		return nil, false
	}
	res := &parsedCppFile{src: src}
	n := len(toks)
	idx := 0

	// 1. Header: leading comments and optional top `#pragma once`.
	headerEnd := 0
	for idx < n {
		if toks[idx].kind == cppTokComment {
			j := idx
			for j < n && toks[j].kind == cppTokComment {
				if j > idx && jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
					break
				}
				j++
			}
			if j >= n || isPragmaOnce(toks[j]) || jcHasBlankLine(src, toks[j-1].end, toks[j].start) {
				headerEnd = jcExtendToLineEnd(src, toks[j-1].end)
				idx = j
				continue
			}
			break
		}
		if isPragmaOnce(toks[idx]) {
			headerEnd = jcExtendToLineEnd(src, toks[idx].end)
			idx++
			continue
		}
		break
	}

	res.header = src[:headerEnd]
	res.includeStart = headerEnd
	res.includeEnd = headerEnd
	res.bodyOffset = headerEnd

	// 2. Scan preamble before first C/C++ code token to locate all top-level `#include`s
	// and detect any preprocessor guards/macros inside or preceding the `#include` block.
	firstIncTok := -1
	lastIncTok := -1
	firstHazardBeforeLastInc := -1
	codeStartTok := n
	for j := idx; j < n; j++ {
		if toks[j].kind == cppTokComment {
			continue
		}
		if toks[j].kind == cppTokPreproc {
			if toks[j].directive == "include" {
				if firstIncTok < 0 {
					firstIncTok = j
				}
				lastIncTok = j
				continue
			}
			if isCppIncludeHazardPreproc(toks[j].directive) {
				if firstHazardBeforeLastInc < 0 {
					firstHazardBeforeLastInc = j
				}
				continue
			}
			continue
		}
		codeStartTok = j
		break
	}

	// Reject interleaved `#include` after C/C++ code.
	for j := codeStartTok; j < n; j++ {
		if toks[j].kind == cppTokPreproc && toks[j].directive == "include" {
			return nil, false
		}
	}

	if lastIncTok >= 0 {
		// Check whether any hazard preprocessor directive appeared before or inside [idx .. lastIncTok].
		hasHazard := firstHazardBeforeLastInc >= 0 && firstHazardBeforeLastInc < lastIncTok
		if hasHazard {
			endTok := lastIncTok
			// Absorb any trailing #endif immediately closing an #ifdef around includes.
			k := lastIncTok + 1
			for k < codeStartTok && (toks[k].kind == cppTokComment || (toks[k].kind == cppTokPreproc && toks[k].directive == "endif")) {
				if toks[k].kind == cppTokPreproc {
					endTok = k
				}
				k++
			}
			startOff := toks[firstIncTok].start
			if toks[firstHazardBeforeLastInc].start < startOff {
				startOff = toks[firstHazardBeforeLastInc].start
			}
			res.hasUnsafeIncPreproc = true
			res.hasIncludes = true
			res.includeStart = startOff
			res.includeEnd = jcExtendToLineEnd(src, toks[endTok].end)
			res.includeRaw = src[res.includeStart:res.includeEnd]
			res.bodyOffset = res.includeEnd
			idx = endTok + 1
		} else {
			// Clean contiguous `#include` block!
			for idx <= lastIncTok {
				commentStartIdx := idx
				for idx <= lastIncTok && toks[idx].kind == cppTokComment {
					idx++
				}
				if idx > lastIncTok {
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
					if res.hasIncludes && docStartIdx > commentStartIdx {
						// Floating comment between include lines — fail safe if block is rewritten.
						res.hasUnsafeIncPreproc = true
					}
					if docStartIdx < idx {
						itemStart = toks[docStartIdx].start
					}
				}
				if toks[idx].kind != cppTokPreproc || toks[idx].directive != "include" {
					return nil, false
				}
				spec, ok := parseCppIncludeLine(toks[idx])
				if !ok {
					// Computed `#include MACRO` etc. -> treat as unsafe include block.
					res.hasUnsafeIncPreproc = true
					idx++
					continue
				}
				if docStartIdx < idx {
					spec.doc = strings.TrimSpace(string(src[toks[docStartIdx].start:toks[idx-1].end]))
				}
				stmtEnd := jcExtendToLineEnd(src, toks[idx].end)
				if !res.hasIncludes {
					res.hasIncludes = true
					res.includeStart = itemStart
					res.systemFirst = spec.isSystem
					if itemStart > headerEnd {
						res.header = src[:itemStart]
					}
				}
				res.includeEnd = stmtEnd
				res.includes = append(res.includes, spec)
				idx++
			}
			res.includeRaw = src[res.includeStart:res.includeEnd]
			res.bodyOffset = res.includeEnd
		}
	}

	// 3. Check for any preprocessor directives remaining in body.
	for j := idx; j < n; j++ {
		if toks[j].kind == cppTokPreproc {
			res.hasBodyPreproc = true
			break
		}
	}
	if res.hasBodyPreproc {
		// Still return ok=true so Stage 1 (merged includes + clean line body merge) can succeed!
		return res, true
	}

	// 4. Parse top-level C/C++ declarations for Stage 2.
	decls, postInc, hasUnattached, hasDupKeys, ok := parseCppDecls(src, toks, idx, res.bodyOffset)
	if !ok {
		res.stage2ParseFailed = true
		return res, true
	}
	res.decls = decls
	res.postInclude = postInc
	res.hasUnattached = hasUnattached
	res.hasDupKeys = hasDupKeys
	return res, true
}

func parseCppIncludeLine(tok cppToken) (cppIncludeSpec, bool) {
	line := strings.TrimSpace(tok.text)
	line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
	if !strings.HasPrefix(line, "include") {
		return cppIncludeSpec{}, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(line, "include"))
	if len(rest) < 3 {
		return cppIncludeSpec{}, false
	}
	var isSys bool
	var closeCh byte
	if rest[0] == '<' {
		isSys = true
		closeCh = '>'
	} else if rest[0] == '"' {
		isSys = false
		closeCh = '"'
	} else {
		return cppIncludeSpec{}, false
	}
	endIdx := strings.IndexByte(rest[1:], closeCh)
	if endIdx < 0 {
		return cppIncludeSpec{}, false
	}
	target := rest[1 : 1+endIdx]
	if target == "" {
		return cppIncludeSpec{}, false
	}
	trailing := strings.TrimSpace(rest[2+endIdx:])
	if trailing != "" && !strings.HasPrefix(trailing, "//") && !strings.HasPrefix(trailing, "/*") {
		return cppIncludeSpec{}, false
	}
	return cppIncludeSpec{
		isSystem: isSys,
		target:   target,
		comment:  trailing,
	}, true
}

func mergeCppIncludes(b, o, t *parsedCppFile) ([]byte, bool) {
	if b.hasUnsafeIncPreproc || o.hasUnsafeIncPreproc || t.hasUnsafeIncPreproc {
		bRaw := normalizeSystemsSrc(string(b.includeRaw))
		oRaw := normalizeSystemsSrc(string(o.includeRaw))
		tRaw := normalizeSystemsSrc(string(t.includeRaw))
		switch {
		case oRaw == tRaw:
			return o.includeRaw, true
		case oRaw == bRaw:
			return t.includeRaw, true
		case tRaw == bRaw:
			return o.includeRaw, true
		default:
			return nil, false
		}
	}

	eq := func(x, y []cppIncludeSpec) bool {
		if len(x) != len(y) {
			return false
		}
		xm := make(map[string]cppIncludeSpec, len(x))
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

	if eq(o.includes, t.includes) {
		return o.includeRaw, true
	}
	if eq(b.includes, o.includes) {
		return t.includeRaw, true
	}
	if eq(b.includes, t.includes) {
		return o.includeRaw, true
	}

	toMap := func(list []cppIncludeSpec) (map[string]cppIncludeSpec, bool) {
		m := make(map[string]cppIncludeSpec, len(list))
		for _, s := range list {
			k := s.key()
			if _, dup := m[k]; dup {
				return nil, false
			}
			m[k] = s
		}
		return m, true
	}

	bMap, ok := toMap(b.includes)
	if !ok {
		return nil, false
	}
	oMap, ok := toMap(o.includes)
	if !ok {
		return nil, false
	}
	tMap, ok := toMap(t.includes)
	if !ok {
		return nil, false
	}

	mergedMap := make(map[string]cppIncludeSpec)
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

	var localIncs, sysIncs []cppIncludeSpec
	for _, s := range mergedMap {
		if s.isSystem {
			sysIncs = append(sysIncs, s)
		} else {
			localIncs = append(localIncs, s)
		}
	}
	sort.Slice(localIncs, func(i, j int) bool { return localIncs[i].target < localIncs[j].target })
	sort.Slice(sysIncs, func(i, j int) bool { return sysIncs[i].target < sysIncs[j].target })

	systemFirst := b.systemFirst
	if !b.hasIncludes {
		systemFirst = o.systemFirst
	}
	firstGroup, secondGroup := localIncs, sysIncs
	if systemFirst {
		firstGroup, secondGroup = sysIncs, localIncs
	}

	var buf bytes.Buffer
	writeInc := func(s cppIncludeSpec) {
		if s.doc != "" {
			buf.WriteString(s.doc)
			buf.WriteByte('\n')
		}
		buf.WriteString("#include ")
		buf.WriteString(s.key())
		if s.comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(s.comment)
		}
		buf.WriteByte('\n')
	}
	for _, s := range firstGroup {
		writeInc(s)
	}
	if len(firstGroup) > 0 && len(secondGroup) > 0 {
		buf.WriteByte('\n')
	}
	for _, s := range secondGroup {
		writeInc(s)
	}
	return buf.Bytes(), true
}

// ---------------------------------------------------------------------------
// C / C++ Stage 2: Top-level declarations & namespace recursive merge
// ---------------------------------------------------------------------------

func cppSkipBalanced(toks []cppToken, i int) (int, bool) {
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
		if toks[i].kind == cppTokPunct {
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

func cppSkipAngleBrackets(toks []cppToken, i int) (int, bool) {
	if i >= len(toks) || toks[i].kind != cppTokPunct || toks[i].text != "<" {
		return 0, false
	}
	depth := 0
	parenDepth := 0
	for i < len(toks) {
		if toks[i].kind == cppTokPunct {
			switch toks[i].text {
			case "(", "[":
				parenDepth++
			case ")", "]":
				parenDepth--
			case "<":
				if parenDepth == 0 {
					depth++
				}
			case ">":
				if parenDepth == 0 {
					depth--
					if depth == 0 {
						return i + 1, true
					}
				}
			case ">>":
				if parenDepth == 0 {
					depth -= 2
					if depth <= 0 {
						return i + 1, true
					}
				}
			case ";", "{", "}":
				return 0, false
			}
		}
		i++
	}
	return 0, false
}

func cppNormalizeTokens(toks []cppToken) string {
	var b strings.Builder
	for _, tok := range toks {
		if tok.kind == cppTokComment {
			continue
		}
		if b.Len() > 0 {
			prev := b.String()[b.Len()-1]
			cur := tok.text[0]
			if (isIdentCont(prev) || prev == '>') && isIdentStart(cur) {
				b.WriteByte(' ')
			}
		}
		b.WriteString(tok.text)
	}
	return b.String()
}

func parseCppDecls(src []byte, toks []cppToken, startIdx, baseOffset int) ([]systemsDecl, []byte, bool, bool, bool) {
	n := len(toks)
	idx := startIdx
	var decls []systemsDecl
	seenKeys := map[string]struct{}{}
	hasUnattached := false
	hasDupKeys := false
	firstDeclStart := len(src)

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == cppTokComment {
			idx++
		}
		if idx >= n {
			if len(decls) > 0 && commentStartIdx < idx {
				hasUnattached = true
			}
			break
		}
		if toks[idx].kind == cppTokPreproc {
			return nil, nil, false, false, false
		}
		// Skip empty top-level semicolons.
		if toks[idx].kind == cppTokPunct && toks[idx].text == ";" {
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

		decl, endTokIdx, ok := parseCppTopLevelDecl(src, toks, idx, itemStart)
		if !ok {
			return nil, nil, false, false, false
		}
		itemEnd := jcExtendToLineEnd(src, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == cppTokComment && toks[nextIdx].start < itemEnd {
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

	var postInc []byte
	if len(decls) > 0 && firstDeclStart > baseOffset {
		postInc = src[baseOffset:firstDeclStart]
	} else if len(decls) == 0 && len(src) > baseOffset {
		postInc = src[baseOffset:]
	}
	return decls, postInc, hasUnattached, hasDupKeys, true
}

func parseCppTopLevelDecl(src []byte, toks []cppToken, startIdx, itemStart int) (systemsDecl, int, bool) {
	n := len(toks)
	nextNC := func(i int) int {
		for i < n && toks[i].kind == cppTokComment {
			i++
		}
		return i
	}

	cur := nextNC(startIdx)
	if cur >= n {
		return systemsDecl{}, 0, false
	}

	// Skip leading C++ attributes `[[...]]` and `template <...>` prefixes.
	for cur < n {
		if toks[cur].kind == cppTokPunct && toks[cur].text == "[" && cur+1 < n && toks[cur+1].kind == cppTokPunct && toks[cur+1].text == "[" {
			after, ok := cppSkipBalanced(toks, cur)
			if !ok {
				return systemsDecl{}, 0, false
			}
			cur = nextNC(after)
			continue
		}
		if toks[cur].kind == cppTokIdent && toks[cur].text == "template" {
			nxt := nextNC(cur + 1)
			if nxt < n && toks[nxt].kind == cppTokPunct && toks[nxt].text == "<" {
				after, ok := cppSkipAngleBrackets(toks, nxt)
				if !ok {
					return systemsDecl{}, 0, false
				}
				cur = nextNC(after)
				continue
			}
		}
		break
	}
	if cur >= n {
		return systemsDecl{}, 0, false
	}

	// `extern "C" { ... }` or `extern "C" <decl>`
	if toks[cur].kind == cppTokIdent && toks[cur].text == "extern" {
		nxt := nextNC(cur + 1)
		if nxt < n && toks[nxt].kind == cppTokString {
			abi := toks[nxt].text
			afterABI := nextNC(nxt + 1)
			if afterABI < n && toks[afterABI].kind == cppTokPunct && toks[afterABI].text == "{" {
				after, ok := cppSkipBalanced(toks, afterABI)
				if !ok {
					return systemsDecl{}, 0, false
				}
				closeIdx := after - 1
				headerRaw := strings.TrimRight(string(src[itemStart:toks[afterABI].start]), " \t\r\n")
				meta := cppContainerMeta{
					kind:             "extern",
					name:             abi,
					headerRaw:        headerRaw,
					headerNorm:       normalizeSystemsSrc(headerRaw),
					openBraceOffset:  toks[afterABI].start,
					closeBraceOffset: toks[closeIdx].start,
					src:              src,
					indent:           jcLineIndent(src, toks[startIdx].start),
				}
				k := "extern:" + abi
				return systemsDecl{key: k, symbols: []string{k}, start: itemStart, meta: meta}, closeIdx, true
			}
			// Single `extern "C" <decl>` — advance past linkage specifier.
			cur = afterABI
		}
	}

	// `[inline] namespace ...`
	if toks[cur].kind == cppTokIdent && (toks[cur].text == "namespace" ||
		(toks[cur].text == "inline" && nextNC(cur+1) < n && toks[nextNC(cur+1)].kind == cppTokIdent && toks[nextNC(cur+1)].text == "namespace")) {
		nsIdx := cur
		if toks[nsIdx].text == "inline" {
			nsIdx = nextNC(nsIdx + 1)
		}
		j := nextNC(nsIdx + 1)
		var nameParts []string
		for j < n {
			if toks[j].kind == cppTokComment {
				j++
				continue
			}
			if toks[j].kind == cppTokPunct && toks[j].text == "{" {
				after, ok := cppSkipBalanced(toks, j)
				if !ok {
					return systemsDecl{}, 0, false
				}
				closeIdx := after - 1
				nsName := strings.Join(nameParts, "")
				if nsName == "" {
					nsName = "<anon>"
				}
				headerRaw := strings.TrimRight(string(src[itemStart:toks[j].start]), " \t\r\n")
				meta := cppContainerMeta{
					kind:             "namespace",
					name:             nsName,
					headerRaw:        headerRaw,
					headerNorm:       normalizeSystemsSrc(headerRaw),
					openBraceOffset:  toks[j].start,
					closeBraceOffset: toks[closeIdx].start,
					src:              src,
					indent:           jcLineIndent(src, toks[startIdx].start),
				}
				k := "namespace:" + nsName
				return systemsDecl{key: k, symbols: []string{k}, start: itemStart, meta: meta}, closeIdx, true
			}
			if toks[j].kind == cppTokPunct && toks[j].text == "=" {
				// Namespace alias: `namespace f = foo::bar;`
				semi := cppFindSemi(toks, j+1)
				if semi < 0 || len(nameParts) != 1 {
					return systemsDecl{}, 0, false
				}
				k := "ns_alias:" + nameParts[0]
				return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, semi, true
			}
			nameParts = append(nameParts, toks[j].text)
			j++
		}
		return systemsDecl{}, 0, false
	}

	// `using ...;`
	if toks[cur].kind == cppTokIdent && toks[cur].text == "using" {
		semi := cppFindSemi(toks, cur+1)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		nxt := nextNC(cur + 1)
		if nxt < semi && toks[nxt].kind == cppTokIdent && toks[nxt].text == "namespace" {
			target := cppNormalizeTokens(toks[nxt+1 : semi])
			if target == "" {
				return systemsDecl{}, 0, false
			}
			k := "using_ns:" + target
			return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, semi, true
		}
		// Check for `using Alias = Type;`
		for j := nxt; j < semi; j++ {
			if toks[j].kind == cppTokPunct && toks[j].text == "=" {
				alias := cppNormalizeTokens(toks[nxt:j])
				if alias == "" {
					return systemsDecl{}, 0, false
				}
				k := "using_alias:" + alias
				return systemsDecl{key: k, symbols: []string{"type:" + alias}, start: itemStart}, semi, true
			}
		}
		target := cppNormalizeTokens(toks[nxt:semi])
		if target == "" {
			return systemsDecl{}, 0, false
		}
		k := "using_decl:" + target
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, semi, true
	}

	// `typedef ...;`
	if toks[cur].kind == cppTokIdent && toks[cur].text == "typedef" {
		semi := cppFindSemi(toks, cur+1)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		alias := extractCppTypedefName(toks[cur+1 : semi])
		if alias == "" {
			return systemsDecl{}, 0, false
		}
		k := "typedef:" + alias
		return systemsDecl{key: k, symbols: []string{"type:" + alias}, start: itemStart}, semi, true
	}

	// `struct` / `class` / `union` / `enum [class|struct]` type declaration/definition.
	if toks[cur].kind == cppTokIdent {
		switch toks[cur].text {
		case "struct", "class", "union", "enum":
			if decl, endIdx, matched, ok := tryParseCppTagType(toks, cur, itemStart); matched {
				return decl, endIdx, ok
			}
		}
	}

	// Function definition/prototype or global variable declaration.
	return parseCppFuncOrVar(toks, cur, itemStart)
}

func cppFindSemi(toks []cppToken, start int) int {
	depth := 0
	for j := start; j < len(toks); j++ {
		if toks[j].kind == cppTokPunct {
			switch toks[j].text {
			case "{", "(", "[":
				depth++
			case "}", ")", "]":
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

func extractCppTypedefName(toks []cppToken) string {
	// Function-pointer typedef: `typedef int (*Callback)(int);`
	for i := 0; i < len(toks); i++ {
		if toks[i].kind == cppTokPunct && toks[i].text == "(" {
			j := i + 1
			for j < len(toks) && toks[j].kind == cppTokComment {
				j++
			}
			if j < len(toks) && toks[j].kind == cppTokPunct && toks[j].text == "*" {
				// Find identifier inside `(*Name)` or `(* const Name)`
				after, ok := cppSkipBalanced(toks, i)
				if ok {
					for k := after - 2; k > j; k-- {
						if toks[k].kind == cppTokIdent {
							return toks[k].text
						}
					}
				}
			}
		}
	}
	// Standard typedef: walk backwards skipping trailing `[...]` array bounds.
	i := len(toks) - 1
	for i >= 0 {
		if toks[i].kind == cppTokComment {
			i--
			continue
		}
		if toks[i].kind == cppTokPunct && toks[i].text == "]" {
			d := 0
			for i >= 0 {
				if toks[i].kind == cppTokPunct {
					if toks[i].text == "]" {
						d++
					} else if toks[i].text == "[" {
						d--
						if d == 0 {
							i--
							break
						}
					}
				}
				i--
			}
			continue
		}
		break
	}
	if i >= 0 && toks[i].kind == cppTokIdent {
		return toks[i].text
	}
	return ""
}

func tryParseCppTagType(toks []cppToken, kwIdx, itemStart int) (systemsDecl, int, bool, bool) {
	n := len(toks)
	nextNC := func(i int) int {
		for i < n && toks[i].kind == cppTokComment {
			i++
		}
		return i
	}

	kind := toks[kwIdx].text
	j := nextNC(kwIdx + 1)
	if kind == "enum" && j < n && toks[j].kind == cppTokIdent && (toks[j].text == "class" || toks[j].text == "struct") {
		j = nextNC(j + 1)
	}
	// Skip optional C++11 attributes `[[...]]`.
	for j+1 < n && toks[j].kind == cppTokPunct && toks[j].text == "[" && toks[j+1].kind == cppTokPunct && toks[j+1].text == "[" {
		after, ok := cppSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, true, false
		}
		j = nextNC(after)
	}

	if j >= n || toks[j].kind != cppTokIdent {
		// Anonymous struct/enum definition `enum { A, B };` -> fail safe!
		return systemsDecl{}, 0, false, false
	}
	name := toks[j].text
	afterName := nextNC(j + 1)
	// Handle qualified class definition or template specialization `struct Foo<int> { ... };`
	if afterName < n && toks[afterName].kind == cppTokPunct && toks[afterName].text == "<" {
		if afterAngle, ok := cppSkipAngleBrackets(toks, afterName); ok {
			name += cppNormalizeTokens(toks[afterName:afterAngle])
			afterName = nextNC(afterAngle)
		}
	}

	// Forward declaration: `struct Foo;`
	if afterName < n && toks[afterName].kind == cppTokPunct && toks[afterName].text == ";" {
		k := "fwd:" + kind + ":" + name
		return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, afterName, true, true
	}

	// Check if this is a type definition (`[final] [: bases...] { ... };`) vs
	// a function/variable returning `struct Foo` (e.g. `struct Foo make_foo()`).
	k := afterName
	if k < n && toks[k].kind == cppTokIdent && toks[k].text == "final" {
		k = nextNC(k + 1)
	}
	if k < n && toks[k].kind == cppTokPunct && toks[k].text == ":" {
		// Base-clause or enum underlying type: scan until '{' at depth 0.
		depth := 0
		for k < n {
			if toks[k].kind == cppTokPunct {
				switch toks[k].text {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				case "{":
					if depth == 0 {
						goto foundBrace
					}
				case ";":
					if depth == 0 {
						// `enum class Color : uint8_t;` (opaque enum decl)
						key := "fwd:" + kind + ":" + name
						return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, k, true, true
					}
				}
			}
			k++
		}
		return systemsDecl{}, 0, false, false
	}

foundBrace:
	if k >= n || toks[k].kind != cppTokPunct || toks[k].text != "{" {
		// Not a type definition (e.g. `struct Point make_point()`).
		return systemsDecl{}, 0, false, false
	}
	afterBrace, ok := cppSkipBalanced(toks, k)
	if !ok {
		return systemsDecl{}, 0, true, false
	}
	semi := nextNC(afterBrace)
	if semi >= n {
		return systemsDecl{}, 0, true, false
	}
	if toks[semi].kind == cppTokPunct && toks[semi].text == ";" {
		key := kind + ":" + name
		return systemsDecl{key: key, symbols: []string{"type:" + name}, start: itemStart}, semi, true, true
	}
	// `struct Point { int x; } origin;` — defines both type and variable(s).
	endSemi := cppFindSemi(toks, semi)
	if endSemi < 0 {
		return systemsDecl{}, 0, true, false
	}
	key := kind + ":" + name
	syms := []string{"type:" + name}
	for _, vn := range extractCppVarNames(toks[semi:endSemi]) {
		syms = append(syms, "var:"+vn)
	}
	return systemsDecl{key: key, symbols: syms, start: itemStart}, endSemi, true, true
}

func parseCppFuncOrVar(toks []cppToken, cur, itemStart int) (systemsDecl, int, bool) {
	n := len(toks)
	nextNC := func(i int) int {
		for i < n && toks[i].kind == cppTokComment {
			i++
		}
		return i
	}

	// Scan tokens at depth 0 looking for a function parameter list `(` before `=`, `{`, or `;`.
	angleDepth := 0
	parenIdx := -1
	eqIdx := -1
	semiIdx := -1
	for j := cur; j < n; j++ {
		if toks[j].kind == cppTokComment {
			continue
		}
		if toks[j].kind == cppTokPunct {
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
				after, ok := cppSkipBalanced(toks, j)
				if !ok {
					return systemsDecl{}, 0, false
				}
				j = after - 1
			case "(":
				if angleDepth == 0 {
					// Skip `decltype(...)`, `alignas(...)`, `__attribute__((...))`
					if j > cur && toks[j-1].kind == cppTokIdent &&
						(toks[j-1].text == "decltype" || toks[j-1].text == "alignas" || toks[j-1].text == "__attribute__") {
						after, ok := cppSkipBalanced(toks, j)
						if !ok {
							return systemsDecl{}, 0, false
						}
						j = after - 1
						continue
					}
					// Function pointer variable `int (*fp)(int)` has `*` right inside `(`!
					inParen := nextNC(j + 1)
					if inParen < n && toks[inParen].kind == cppTokPunct && toks[inParen].text == "*" {
						after, ok := cppSkipBalanced(toks, j)
						if !ok {
							return systemsDecl{}, 0, false
						}
						j = after - 1
						continue
					}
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
			case "{":
				if angleDepth == 0 {
					// Brace-initialized variable `int x{5};`
					semi := cppFindSemi(toks, j)
					if semi < 0 {
						return systemsDecl{}, 0, false
					}
					semiIdx = semi
				}
			}
		}
		if parenIdx >= 0 || eqIdx >= 0 || semiIdx >= 0 {
			break
		}
	}

	if parenIdx > cur {
		qualName, ok := extractCppFuncName(toks, cur, parenIdx)
		if ok && qualName != "" {
			afterParen, ok := cppSkipBalanced(toks, parenIdx)
			if !ok {
				return systemsDecl{}, 0, false
			}
			// Scan qualifiers/trailing return/member-init until `{`, `;`, or `= default|delete|0;`.
			cvRef, endIdx, isDef, ok := scanCppFuncSuffix(toks, afterParen)
			if ok {
				paramToks := toks[parenIdx+1 : afterParen-1]
				if isDef || looksLikeCppParamList(paramToks) {
					paramSig := canonicalCppParamTypes(paramToks)
					prefix := "fn_decl:"
					if isDef {
						prefix = "fn:"
					}
					k := prefix + qualName + "(" + paramSig + ")" + cvRef
					return systemsDecl{key: k, symbols: []string{k}, start: itemStart}, endIdx, true
				}
			}
		}
	}

	// Fall back to top-level variable / constant declaration ending in `;`.
	endSemi := semiIdx
	if endSemi < 0 {
		endSemi = cppFindSemi(toks, cur)
	}
	if endSemi < 0 {
		// Unrecognized construct without `;` (e.g. macro invocation `TEST_CASE(...)`) -> fail safe!
		return systemsDecl{}, 0, false
	}
	varNames := extractCppVarNames(toks[cur:endSemi])
	if len(varNames) == 0 {
		return systemsDecl{}, 0, false
	}
	syms := make([]string, 0, len(varNames))
	for _, vn := range varNames {
		syms = append(syms, "var:"+vn)
	}
	if len(varNames) == 1 {
		return systemsDecl{key: "var:" + varNames[0], symbols: syms, start: itemStart}, endSemi, true
	}
	sorted := append([]string(nil), varNames...)
	sort.Strings(sorted)
	return systemsDecl{key: "vars:" + strings.Join(sorted, ","), symbols: syms, start: itemStart}, endSemi, true
}

func extractCppFuncName(toks []cppToken, start, parenIdx int) (string, bool) {
	j := parenIdx - 1
	for j >= start && toks[j].kind == cppTokComment {
		j--
	}
	if j < start {
		return "", false
	}
	// Check for operator overload: `... operator ==` / `... operator ()` / `... operator []`
	for k := j; k >= start; k-- {
		if toks[k].kind == cppTokIdent && toks[k].text == "operator" {
			// Include optional leading `Class::` qualifiers before `operator`.
			prefixStart := k
			for prefixStart >= start+2 && toks[prefixStart-1].kind == cppTokPunct && toks[prefixStart-1].text == "::" {
				p := prefixStart - 2
				if toks[p].kind == cppTokPunct && toks[p].text == ">" {
					d := 0
					for p >= start {
						if toks[p].kind == cppTokPunct {
							if toks[p].text == ">" {
								d++
							} else if toks[p].text == "<" {
								d--
								if d == 0 {
									p--
									break
								}
							}
						}
						p--
					}
				}
				if p >= start && toks[p].kind == cppTokIdent {
					prefixStart = p
					continue
				}
				break
			}
			return cppNormalizeTokens(toks[prefixStart : j+1]), true
		}
		if toks[k].kind == cppTokPunct && (toks[k].text == ";" || toks[k].text == "{") {
			break
		}
	}

	// Optional template specialization args `<...>` right before `(`.
	end := j + 1
	if toks[j].kind == cppTokPunct && toks[j].text == ">" {
		d := 0
		for j >= start {
			if toks[j].kind == cppTokPunct {
				if toks[j].text == ">" {
					d++
				} else if toks[j].text == "<" {
					d--
					if d == 0 {
						j--
						break
					}
				}
			}
			j--
		}
	}
	if j < start || toks[j].kind != cppTokIdent {
		return "", false
	}
	// Walk backwards across optional `~` (destructor) and `Class::` qualifiers.
	nameStart := j
	if nameStart > start && toks[nameStart-1].kind == cppTokPunct && toks[nameStart-1].text == "~" {
		nameStart--
	}
	for nameStart >= start+2 && toks[nameStart-1].kind == cppTokPunct && toks[nameStart-1].text == "::" {
		p := nameStart - 2
		if toks[p].kind == cppTokPunct && toks[p].text == ">" {
			d := 0
			for p >= start {
				if toks[p].kind == cppTokPunct {
					if toks[p].text == ">" {
						d++
					} else if toks[p].text == "<" {
						d--
						if d == 0 {
							p--
							break
						}
					}
				}
				p--
			}
		}
		if p >= start && toks[p].kind == cppTokIdent {
			nameStart = p
			continue
		}
		break
	}
	return cppNormalizeTokens(toks[nameStart:end]), true
}

func scanCppFuncSuffix(toks []cppToken, afterParen int) (string, int, bool, bool) {
	n := len(toks)
	var quals []string
	depth := 0
	for j := afterParen; j < n; j++ {
		if toks[j].kind == cppTokComment {
			continue
		}
		if depth == 0 {
			if toks[j].kind == cppTokIdent {
				switch toks[j].text {
				case "const", "volatile":
					quals = append(quals, toks[j].text)
				}
			}
			if toks[j].kind == cppTokPunct {
				switch toks[j].text {
				case "&", "&&":
					quals = append(quals, toks[j].text)
				case "{":
					after, ok := cppSkipBalanced(toks, j)
					if !ok {
						return "", 0, false, false
					}
					return formatCppQuals(quals), after - 1, true, true
				case ";":
					return formatCppQuals(quals), j, false, true
				case "=":
					// Check `= default;`, `= delete;`, `= 0;`
					k := j + 1
					for k < n && toks[k].kind == cppTokComment {
						k++
					}
					if k+1 < n && toks[k+1].kind == cppTokPunct && toks[k+1].text == ";" &&
						((toks[k].kind == cppTokIdent && (toks[k].text == "default" || toks[k].text == "delete")) ||
							(toks[k].kind == cppTokNumber && toks[k].text == "0")) {
						return formatCppQuals(quals), k + 1, true, true
					}
					return "", 0, false, false
				case "(", "[":
					depth++
				}
			}
		} else if toks[j].kind == cppTokPunct {
			switch toks[j].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			}
		}
	}
	return "", 0, false, false
}

func formatCppQuals(quals []string) string {
	if len(quals) == 0 {
		return ""
	}
	return " " + strings.Join(quals, " ")
}

func looksLikeCppParamList(toks []cppToken) bool {
	var filtered []cppToken
	for _, t := range toks {
		if t.kind != cppTokComment {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 {
		return true
	}
	// Reject obvious call/constructor arguments like `(1, 2)` or `("hello")`.
	parts := splitCppComma(filtered)
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		if p[0].kind == cppTokNumber || p[0].kind == cppTokString || p[0].kind == cppTokChar {
			return false
		}
	}
	return true
}

func splitCppComma(toks []cppToken) [][]cppToken {
	var parts [][]cppToken
	depth := 0
	angleDepth := 0
	start := 0
	for i := 0; i < len(toks); i++ {
		if toks[i].kind == cppTokPunct {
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

func canonicalCppParamTypes(toks []cppToken) string {
	var filtered []cppToken
	for _, t := range toks {
		if t.kind != cppTokComment {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 {
		return ""
	}
	if len(filtered) == 1 && filtered[0].kind == cppTokIdent && filtered[0].text == "void" {
		return ""
	}
	parts := splitCppComma(filtered)
	var out []string
	for _, p := range parts {
		// Strip default value `= ...` at depth 0.
		limit := len(p)
		depth := 0
		for i := 0; i < len(p); i++ {
			if p[i].kind == cppTokPunct {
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
		p = p[:limit]
		if len(p) == 0 {
			continue
		}
		// Keep varargs `...` as-is.
		if len(p) == 1 && p[0].kind == cppTokPunct && p[0].text == "..." {
			out = append(out, "...")
			continue
		}
		// Count trailing array brackets `[N]` / `[]` after parameter name.
		end := len(p)
		var arraySuffix string
		for end > 0 && p[end-1].kind == cppTokPunct && p[end-1].text == "]" {
			d := 0
			startB := end - 1
			for startB >= 0 {
				if p[startB].kind == cppTokPunct {
					if p[startB].text == "]" {
						d++
					} else if p[startB].text == "[" {
						d--
						if d == 0 {
							break
						}
					}
				}
				startB--
			}
			if startB >= 0 {
				arraySuffix = "[]" + arraySuffix
				end = startB
			} else {
				break
			}
		}
		// Strip trailing parameter name identifier if it's NOT a C/C++ type keyword
		// and NOT preceded by a type-prefix specifier (e.g. `const MyType`, `struct Foo`, `std::string`).
		if end > 1 && p[end-1].kind == cppTokIdent && !isCppTypeKeyword(p[end-1].text) {
			prev := p[end-2]
			isTypePrefix := (prev.kind == cppTokPunct && prev.text == "::") ||
				(prev.kind == cppTokIdent && isCppTypePrefixKeyword(prev.text))
			if !isTypePrefix {
				end--
			}
		}
		out = append(out, cppNormalizeTokens(p[:end])+arraySuffix)
	}
	return strings.Join(out, ",")
}

func isCppTypePrefixKeyword(w string) bool {
	switch w {
	case "const", "volatile", "struct", "class", "union", "enum", "typename", "signed", "unsigned", "short", "long":
		return true
	default:
		return false
	}
}

func isCppTypeKeyword(w string) bool {
	switch w {
	case "void", "bool", "char", "wchar_t", "char8_t", "char16_t", "char32_t",
		"short", "int", "long", "signed", "unsigned", "float", "double",
		"const", "volatile", "auto", "struct", "class", "union", "enum", "typename":
		return true
	default:
		return false
	}
}

func extractCppVarNames(toks []cppToken) []string {
	parts := splitCppComma(toks)
	var names []string
	for _, p := range parts {
		// Stop before `=`, `{`, or `(` (initializer) at depth 0.
		limit := len(p)
		depth := 0
		for i := 0; i < len(p); i++ {
			if p[i].kind == cppTokPunct {
				switch p[i].text {
				case "[":
					depth++
				case "]":
					depth--
				case "=", "{":
					if depth == 0 {
						limit = i
					}
				case "(":
					if depth == 0 {
						// Check for function pointer `(*fp)(...)`
						if i+1 < len(p) && p[i+1].kind == cppTokPunct && p[i+1].text == "*" {
							after, ok := cppSkipBalanced(p, i)
							if ok {
								for k := after - 2; k > i; k-- {
									if p[k].kind == cppTokIdent {
										names = append(names, p[k].text)
										limit = 0
										break
									}
								}
							}
						} else {
							limit = i
						}
					}
				}
			}
			if limit < len(p) {
				break
			}
		}
		if limit == 0 {
			continue
		}
		// Walk backwards skipping trailing `[...]`.
		j := limit - 1
		for j >= 0 {
			if p[j].kind == cppTokComment {
				j--
				continue
			}
			if p[j].kind == cppTokPunct && p[j].text == "]" {
				d := 0
				for j >= 0 {
					if p[j].kind == cppTokPunct {
						if p[j].text == "]" {
							d++
						} else if p[j].text == "[" {
							d--
							if d == 0 {
								j--
								break
							}
						}
					}
					j--
				}
				continue
			}
			break
		}
		if j >= 0 && p[j].kind == cppTokIdent && !isCppTypeKeyword(p[j].text) {
			names = append(names, p[j].text)
		}
	}
	return names
}

func mergeCppContainer(bd, od, td systemsDecl) (systemsDecl, bool) {
	bm, ok1 := bd.meta.(cppContainerMeta)
	om, ok2 := od.meta.(cppContainerMeta)
	tm, ok3 := td.meta.(cppContainerMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	if bm.kind != om.kind || bm.kind != tm.kind {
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

	parseInner := func(m cppContainerMeta) ([]systemsDecl, string, bool) {
		inner := m.src[m.openBraceOffset+1 : m.closeBraceOffset]
		toks, ok := lexCpp(inner)
		if !ok {
			return nil, "", false
		}
		for _, tok := range toks {
			if tok.kind == cppTokPreproc {
				return nil, "", false
			}
		}
		decls, _, hasUnattached, hasDupKeys, ok := parseCppDecls(inner, toks, 0, 0)
		if !ok || hasUnattached || hasDupKeys {
			return nil, "", false
		}
		indent := ""
		if len(decls) > 0 {
			indent = jcLineIndent(inner, decls[0].start)
		}
		return decls, indent, true
	}

	bDecls, bInd, ok := parseInner(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oDecls, oInd, ok := parseInner(om)
	if !ok {
		return systemsDecl{}, false
	}
	tDecls, tInd, ok := parseInner(tm)
	if !ok {
		return systemsDecl{}, false
	}

	mergedDecls, ok := mergeSystemsDecls(bDecls, oDecls, tDecls, mergeCppContainer)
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

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteString(" {\n")
	for i, d := range mergedDecls {
		if i > 0 {
			buf.WriteByte('\n')
		}
		if childIndent != "" {
			buf.WriteString(reindentBlock(d.src, childIndent))
		} else {
			buf.WriteString(strings.TrimSpace(d.src))
		}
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

func assembleAndVerifyCpp(header, includes, postInclude, body []byte) ([]byte, bool) {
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
	writePart(includes)
	writePart(postInclude)
	writePart(body)

	out := buf.Bytes()
	if len(out) == 0 {
		return out, true
	}
	parsed, ok := parseCppFileForMerge(out)
	if !ok || parsed.hasDupKeys {
		return nil, false
	}
	return out, true
}

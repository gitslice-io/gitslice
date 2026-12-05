package merge

import (
	"bytes"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// Python (.py / .pyi) structural auto-merge
// ---------------------------------------------------------------------------

type pyTokKind int

const (
	pyTokIdent pyTokKind = iota
	pyTokNumber
	pyTokString
	pyTokPunct
)

type pyToken struct {
	kind  pyTokKind
	val   string
	start int
	end   int
	line  int
	depth int // bracket nesting depth BEFORE this token
}

type pyLogicalLine struct {
	startOff        int
	endOff          int
	startLine       int
	endLine         int
	indent          int
	isBlank         bool
	isComment       bool
	tokens          []pyToken
	hasInnerComment bool
	trailingComment string
}

var pyKeywords = map[string]bool{
	"False": true, "None": true, "True": true, "and": true, "as": true,
	"assert": true, "async": true, "await": true, "break": true, "class": true,
	"continue": true, "def": true, "del": true, "elif": true, "else": true,
	"except": true, "finally": true, "for": true, "from": true, "global": true,
	"if": true, "import": true, "in": true, "is": true, "lambda": true,
	"nonlocal": true, "not": true, "or": true, "pass": true, "raise": true,
	"return": true, "try": true, "while": true, "with": true, "yield": true,
}

func lexPythonLogicalLines(src string) ([]pyLogicalLine, bool) {
	pos := 0
	lineNum := 1
	fileIndentChar := byte(0) // ' ' or '\t' once observed on a code line

	var lines []pyLogicalLine

	for pos < len(src) {
		llStart := pos
		llStartLine := lineNum

		// Measure leading indentation on the first physical line of this logical line.
		indentCount := 0
		lineIndentChar := byte(0)
		for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t') {
			ch := src[pos]
			if lineIndentChar == 0 {
				lineIndentChar = ch
			} else if lineIndentChar != ch {
				// Mixed tabs and spaces on the same line; fail safe.
				return nil, false
			}
			indentCount++
			pos++
		}

		// Pure blank line
		if pos >= len(src) || src[pos] == '\n' {
			if pos < len(src) && src[pos] == '\n' {
				pos++
				lineNum++
			}
			lines = append(lines, pyLogicalLine{
				startOff:  llStart,
				endOff:    pos,
				startLine: llStartLine,
				endLine:   llStartLine,
				indent:    indentCount,
				isBlank:   true,
			})
			continue
		}

		// Pure comment line
		if src[pos] == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			endLine := lineNum
			if pos < len(src) && src[pos] == '\n' {
				pos++
				lineNum++
			}
			lines = append(lines, pyLogicalLine{
				startOff:  llStart,
				endOff:    pos,
				startLine: llStartLine,
				endLine:   endLine,
				indent:    indentCount,
				isComment: true,
			})
			continue
		}

		// Code line: enforce consistent file-wide indentation character.
		if indentCount > 0 {
			if fileIndentChar == 0 {
				fileIndentChar = lineIndentChar
			} else if fileIndentChar != lineIndentChar {
				// File mixes tab-indented and space-indented lines; fail safe.
				return nil, false
			}
		}

		var toks []pyToken
		var delimStack []byte
		hasInnerComment := false
		trailingComment := ""
		continued := false
		endLine := lineNum

		for pos < len(src) {
			ch := src[pos]

			if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
				pos++
				continue
			}

			if ch == '\n' {
				endLine = lineNum
				pos++
				lineNum++
				if len(delimStack) > 0 || continued {
					continued = false
					continue
				}
				break
			}

			if ch == '\\' {
				// Explicit line continuation: must be immediately followed by '\n'.
				if pos+1 >= len(src) || src[pos+1] != '\n' {
					return nil, false
				}
				pos += 2
				lineNum++
				continued = true
				continue
			}

			if ch == '#' {
				cmtStart := pos
				for pos < len(src) && src[pos] != '\n' {
					pos++
				}
				cmt := strings.TrimSpace(src[cmtStart:pos])
				if len(delimStack) > 0 {
					hasInnerComment = true
				} else {
					trailingComment = cmt
				}
				continue
			}

			continued = false

			// String literal (including raw/bytes/unicode/f-string prefixes and triple quotes)
			if prefixLen, quote, isTriple, isFString, ok := matchPyStringStart(src, pos); ok {
				strStart := pos
				strLine := lineNum
				nextPos, nextLine, ok := scanPyString(src, pos+prefixLen, lineNum, quote, isTriple, isFString)
				if !ok {
					return nil, false
				}
				toks = append(toks, pyToken{
					kind:  pyTokString,
					val:   src[strStart:nextPos],
					start: strStart,
					end:   nextPos,
					line:  strLine,
					depth: len(delimStack),
				})
				pos = nextPos
				lineNum = nextLine
				endLine = lineNum
				continue
			}

			// Opening delimiters
			if ch == '(' || ch == '[' || ch == '{' {
				toks = append(toks, pyToken{
					kind:  pyTokPunct,
					val:   src[pos : pos+1],
					start: pos,
					end:   pos + 1,
					line:  lineNum,
					depth: len(delimStack),
				})
				var want byte
				switch ch {
				case '(':
					want = ')'
				case '[':
					want = ']'
				case '{':
					want = '}'
				}
				delimStack = append(delimStack, want)
				pos++
				continue
			}

			// Closing delimiters
			if ch == ')' || ch == ']' || ch == '}' {
				if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
					return nil, false
				}
				delimStack = delimStack[:len(delimStack)-1]
				toks = append(toks, pyToken{
					kind:  pyTokPunct,
					val:   src[pos : pos+1],
					start: pos,
					end:   pos + 1,
					line:  lineNum,
					depth: len(delimStack),
				})
				pos++
				continue
			}

			// Number literal
			if (ch >= '0' && ch <= '9') || (ch == '.' && pos+1 < len(src) && src[pos+1] >= '0' && src[pos+1] <= '9') {
				numStart := pos
				pos = scanPyNumber(src, pos)
				toks = append(toks, pyToken{
					kind:  pyTokNumber,
					val:   src[numStart:pos],
					start: numStart,
					end:   pos,
					line:  lineNum,
					depth: len(delimStack),
				})
				continue
			}

			// Identifier or keyword
			if isPyIdentStartByte(ch) || (ch >= 0x80 && isPyIdentStartRune(src[pos:])) {
				idStart := pos
				pos = scanPyIdent(src, pos)
				toks = append(toks, pyToken{
					kind:  pyTokIdent,
					val:   src[idStart:pos],
					start: idStart,
					end:   pos,
					line:  lineNum,
					depth: len(delimStack),
				})
				continue
			}

			// Punctuator / operator
			pStart := pos
			pVal := scanPyPunct(src, &pos)
			toks = append(toks, pyToken{
				kind:  pyTokPunct,
				val:   pVal,
				start: pStart,
				end:   pos,
				line:  lineNum,
				depth: len(delimStack),
			})
		}

		if len(delimStack) > 0 || continued {
			return nil, false
		}

		lines = append(lines, pyLogicalLine{
			startOff:        llStart,
			endOff:          pos,
			startLine:       llStartLine,
			endLine:         endLine,
			indent:          indentCount,
			tokens:          toks,
			hasInnerComment: hasInnerComment,
			trailingComment: trailingComment,
		})
	}

	return lines, true
}

func matchPyStringStart(src string, pos int) (prefixLen int, quote byte, isTriple bool, isFString bool, ok bool) {
	if pos >= len(src) {
		return 0, 0, false, false, false
	}
	p := pos
	hasR, hasU, hasB, hasF := false, false, false, false
	for p < len(src) && p-pos < 2 {
		ch := src[p]
		if ch == '\'' || ch == '"' {
			break
		}
		lower := ch
		if lower >= 'A' && lower <= 'Z' {
			lower += 'a' - 'A'
		}
		switch lower {
		case 'r':
			if hasR {
				return 0, 0, false, false, false
			}
			hasR = true
		case 'u':
			if hasU || hasB || hasF || hasR {
				return 0, 0, false, false, false
			}
			hasU = true
		case 'b':
			if hasB || hasU || hasF {
				return 0, 0, false, false, false
			}
			hasB = true
		case 'f':
			if hasF || hasU || hasB {
				return 0, 0, false, false, false
			}
			hasF = true
		default:
			return 0, 0, false, false, false
		}
		p++
	}
	if p >= len(src) || (src[p] != '\'' && src[p] != '"') {
		return 0, 0, false, false, false
	}
	q := src[p]
	triple := p+2 < len(src) && src[p+1] == q && src[p+2] == q
	return p - pos, q, triple, hasF, true
}

func scanPyString(src string, quotePos, lineNum int, quote byte, isTriple, isFString bool) (int, int, bool) {
	pos := quotePos
	if isTriple {
		pos += 3
	} else {
		pos++
	}

	for pos < len(src) {
		ch := src[pos]
		if ch == '\\' {
			pos++
			if pos >= len(src) {
				return 0, 0, false
			}
			if src[pos] == '\n' {
				lineNum++
			}
			pos++
			continue
		}
		if isFString && ch == '{' {
			if pos+1 < len(src) && src[pos+1] == '{' {
				pos += 2
				continue
			}
			nextPos, nextLine, ok := scanPyFStringExpr(src, pos+1, lineNum, isTriple)
			if !ok {
				return 0, 0, false
			}
			pos = nextPos
			lineNum = nextLine
			continue
		}
		if ch == '\n' {
			if !isTriple {
				return 0, 0, false
			}
			lineNum++
			pos++
			continue
		}
		if ch == quote {
			if isTriple {
				if pos+2 < len(src) && src[pos+1] == quote && src[pos+2] == quote {
					return pos + 3, lineNum, true
				}
				pos++
				continue
			}
			return pos + 1, lineNum, true
		}
		pos++
	}
	return 0, 0, false
}

// scanPyFStringExpr scans inside `{ ... }` of a Python f-string, supporting
// nested braces, nested strings (PEP 701), and format specs until the matching `}`.
func scanPyFStringExpr(src string, pos, lineNum int, allowNewline bool) (int, int, bool) {
	depth := 1
	for pos < len(src) {
		ch := src[pos]
		if ch == '\n' {
			if !allowNewline && depth <= 1 {
				// PEP 701 allows newlines inside f-string expressions in 3.12+,
				// so only track line numbers.
			}
			lineNum++
			pos++
			continue
		}
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}
		if prefixLen, q, triple, isF, ok := matchPyStringStart(src, pos); ok {
			nextPos, nextLine, ok := scanPyString(src, pos+prefixLen, lineNum, q, triple, isF)
			if !ok {
				return 0, 0, false
			}
			pos = nextPos
			lineNum = nextLine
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
				return pos, lineNum, true
			}
			continue
		}
		pos++
	}
	return 0, 0, false
}

func scanPyNumber(src string, pos int) int {
	if src[pos] == '0' && pos+1 < len(src) && (src[pos+1] == 'x' || src[pos+1] == 'X' || src[pos+1] == 'b' || src[pos+1] == 'B' || src[pos+1] == 'o' || src[pos+1] == 'O') {
		pos += 2
		for pos < len(src) && (tsPyIsHexDigit(src[pos]) || src[pos] == '_') {
			pos++
		}
		return pos
	}
	for pos < len(src) && ((src[pos] >= '0' && src[pos] <= '9') || src[pos] == '_') {
		pos++
	}
	if pos < len(src) && src[pos] == '.' {
		pos++
		for pos < len(src) && ((src[pos] >= '0' && src[pos] <= '9') || src[pos] == '_') {
			pos++
		}
	}
	if pos < len(src) && (src[pos] == 'e' || src[pos] == 'E') {
		pos++
		if pos < len(src) && (src[pos] == '+' || src[pos] == '-') {
			pos++
		}
		for pos < len(src) && ((src[pos] >= '0' && src[pos] <= '9') || src[pos] == '_') {
			pos++
		}
	}
	if pos < len(src) && (src[pos] == 'j' || src[pos] == 'J') {
		pos++
	}
	return pos
}

func scanPyIdent(src string, pos int) int {
	for pos < len(src) {
		ch := src[pos]
		if isPyIdentPartByte(ch) {
			pos++
			continue
		}
		if ch >= 0x80 {
			r, sz := utf8.DecodeRuneInString(src[pos:])
			if r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
				pos += sz
				continue
			}
		}
		break
	}
	return pos
}

func scanPyPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{
		"...", "//=", "**=", ">>=", "<<=",
		"==", "!=", "<=", ">=", ":=", "->", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "@=",
		"**", "//", "<<", ">>",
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

func isPyIdentStartByte(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isPyIdentPartByte(ch byte) bool {
	return isPyIdentStartByte(ch) || (ch >= '0' && ch <= '9')
}

func isPyIdentStartRune(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r != utf8.RuneError && (unicode.IsLetter(r) || r == '_')
}

// ---------------------------------------------------------------------------
// Python File Structure Parsing
// ---------------------------------------------------------------------------

type pyImportName struct {
	name  string
	alias string // empty if no `as`
}

func (n pyImportName) local() string {
	if n.alias != "" {
		return n.alias
	}
	return n.name
}

type pyImportKey struct {
	isFrom bool
	module string // for `import a.b` -> "a.b"; for `from ..pkg import x` -> "..pkg"
}

type pyImportStmt struct {
	key             pyImportKey
	raw             string
	leadingDoc      string
	trailingComment string
	hasInnerComment bool

	isFrom        bool
	module        string
	alias         string // only for `import mod as alias`
	names         []pyImportName
	hasParens     bool
	multiline     bool
	trailingComma bool
	indent        string
	start         int
	end           int
}

type pyDeclKind int

const (
	pyDeclBlock     pyDeclKind = iota // def, async def, class
	pyDeclAssign                      // NAME = ... or NAME: T = ...
	pyDeclMainGuard                   // if __name__ == "__main__":
)

type pyDecl struct {
	kind       pyDeclKind
	isClass    bool
	isOverload bool
	key        string
	symbols    []string
	src        string
	normSrc    string
	start      int
	end        int
}

type parsedPyFile struct {
	src            []byte
	header         []byte
	importStart    int
	importEnd      int
	importRaw      []byte
	imports        []pyImportStmt
	hasStarImport  bool
	hasDupImpKeys  bool
	hasFloatImpCmt bool
	bodyOffset     int
	postImport     []byte
	decls          []pyDecl
	hasUnattached  bool
	hasDupDeclKeys bool
}

func mergePython(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	if !tsPyIsValidTextSource(base) || !tsPyIsValidTextSource(ours) || !tsPyIsValidTextSource(theirs) {
		return nil, false
	}
	useCRLF := bytes.Contains(base, []byte("\r\n"))
	bSrc, ok := tsPyNormalizeLineEndings(base)
	if !ok {
		return nil, false
	}
	oSrc, ok := tsPyNormalizeLineEndings(ours)
	if !ok {
		return nil, false
	}
	tSrc, ok := tsPyNormalizeLineEndings(theirs)
	if !ok {
		return nil, false
	}

	b, ok := parsePyFileForMerge(filePath, bSrc)
	if !ok {
		return nil, false
	}
	o, ok := parsePyFileForMerge(filePath, oSrc)
	if !ok {
		return nil, false
	}
	t, ok := parsePyFileForMerge(filePath, tSrc)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedImports, importsOK := mergePyImports(b, o, t)
	if !importsOK {
		return nil, false
	}

	// Stage 1: If non-import body merges cleanly at line level, combine merged
	// imports with line-merged body to preserve everything in the body verbatim.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if assembled, ok := assembleAndVerifyPython(filePath, mergedHeader, mergedImports, nil, mergedBody, false); ok {
			return tsPyRestoreLineEndings(assembled, useCRLF), true
		}
	}

	// Stage 2: Top-level definitions (def / async def / class / simple assignment).
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupDeclKeys || o.hasDupDeclKeys || t.hasDupDeclKeys {
		return nil, false
	}

	mergedPostImport, postImportClean := diffutil.Merge3(b.postImport, o.postImport, t.postImport, "ours", "theirs")
	if !postImportClean {
		return nil, false
	}

	mergedDecls, declsOK := mergePyDecls(b.decls, o.decls, t.decls)
	if !declsOK {
		return nil, false
	}

	blockSep := detectPyBlockSeparator(b)
	assignSep := detectPyAssignSeparator(b)
	var bodyBuf bytes.Buffer
	for i, d := range mergedDecls {
		if i > 0 {
			if d.kind == pyDeclAssign && mergedDecls[i-1].kind == pyDeclAssign &&
				!strings.Contains(d.src, "\n") && !strings.Contains(mergedDecls[i-1].src, "\n") {
				bodyBuf.WriteString(assignSep)
			} else {
				bodyBuf.WriteString(blockSep)
			}
		}
		bodyBuf.WriteString(strings.TrimRight(d.src, " \t\n"))
	}
	if bodyBuf.Len() > 0 {
		bodyBuf.WriteByte('\n')
	}

	assembled, ok := assembleAndVerifyPython(filePath, mergedHeader, mergedImports, mergedPostImport, bodyBuf.Bytes(), true)
	if !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func parsePyFileForMerge(_ string, src []byte) (*parsedPyFile, bool) {
	lines, ok := lexPythonLogicalLines(string(src))
	if !ok {
		return nil, false
	}

	res := &parsedPyFile{
		src: src,
	}

	// Track which logical line indices are covered by header, imports, or decls.
	n := len(lines)
	idx := 0
	headerEnd := 0

	// Skip leading blank lines / comments, and check for a module docstring at top.
	firstCode := 0
	for firstCode < n && (lines[firstCode].isBlank || lines[firstCode].isComment) {
		firstCode++
	}
	if firstCode < n {
		fl := lines[firstCode]
		if fl.indent != 0 {
			// Top-level code cannot start indented.
			return nil, false
		}
		if len(fl.tokens) == 1 && fl.tokens[0].kind == pyTokString {
			// Module docstring belongs to header.
			headerEnd = fl.endOff
			idx = firstCode + 1
		}
	}

	firstImportStart := -1
	lastImportEnd := headerEnd
	firstNonImportStart := len(src)
	seenNonImport := false
	seenImpKeys := map[pyImportKey]struct{}{}
	seenDeclKeys := map[string]struct{}{}

	for idx < n {
		ll := lines[idx]
		if ll.isBlank || ll.isComment {
			idx++
			continue
		}
		if ll.indent != 0 {
			// Unexpected indented line at top level.
			return nil, false
		}

		// Check top-level `import ...` or `from ... import ...`
		if isPyImportLine(ll) {
			if seenNonImport {
				// Interleaved import after executable/def statements; fail safe.
				return nil, false
			}
			leadStart, leadDoc := findPyAttachedLeadingComments(src, lines, idx, headerEnd)
			imps, isStar, ok := parsePyImportLine(src, ll, leadStart, leadDoc)
			if !ok {
				return nil, false
			}
			if isStar {
				res.hasStarImport = true
			}
			if firstImportStart < 0 {
				firstImportStart = leadStart
			}
			lastImportEnd = ll.endOff
			for _, imp := range imps {
				if _, dup := seenImpKeys[imp.key]; dup {
					res.hasDupImpKeys = true
				}
				seenImpKeys[imp.key] = struct{}{}
				res.imports = append(res.imports, imp)
			}
			idx++
			continue
		}

		seenNonImport = true
		decl, nextIdx, recognized, ok := parsePyTopLevelItem(src, lines, idx, max(headerEnd, lastImportEnd))
		if !ok {
			return nil, false
		}
		if !recognized {
			res.hasUnattached = true
			if ll.startOff < firstNonImportStart {
				firstNonImportStart = ll.startOff
			}
			idx = nextIdx
			continue
		}
		if decl.start < firstNonImportStart {
			firstNonImportStart = decl.start
		}
		if _, dup := seenDeclKeys[decl.key]; dup {
			res.hasDupDeclKeys = true
		}
		seenDeclKeys[decl.key] = struct{}{}
		res.decls = append(res.decls, decl)
		idx = nextIdx
	}

	if firstImportStart >= 0 {
		res.header = src[:firstImportStart]
		res.importStart = firstImportStart
		res.importEnd = lastImportEnd
		res.importRaw = src[firstImportStart:lastImportEnd]
		res.bodyOffset = lastImportEnd

		// Detect unattached floating comments between import statements.
		for _, ll := range lines {
			if !ll.isComment {
				continue
			}
			if ll.startOff < res.importStart || ll.startOff >= res.importEnd {
				continue
			}
			covered := false
			for _, imp := range res.imports {
				if ll.startOff >= imp.start && ll.startOff < imp.end {
					covered = true
					break
				}
			}
			if !covered {
				res.hasFloatImpCmt = true
				break
			}
		}
	} else {
		if len(res.decls) > 0 {
			split := firstNonImportStart
			if split < headerEnd {
				split = headerEnd
			}
			res.header = src[:split]
			res.importStart = split
			res.importEnd = split
			res.bodyOffset = split
		} else {
			res.header = src[:headerEnd]
			res.importStart = headerEnd
			res.importEnd = headerEnd
			res.bodyOffset = headerEnd
		}
	}

	if len(res.decls) > 0 && firstNonImportStart > res.bodyOffset {
		res.postImport = src[res.bodyOffset:firstNonImportStart]
	} else if len(res.decls) == 0 && len(src) > res.bodyOffset {
		res.postImport = src[res.bodyOffset:]
	}

	// Check for unattached floating comments between or after non-import definitions.
	if !res.hasUnattached && len(res.decls) > 0 {
		for _, ll := range lines {
			if !ll.isComment || ll.startOff < firstNonImportStart {
				continue
			}
			covered := false
			for _, d := range res.decls {
				if ll.startOff >= d.start && ll.startOff < d.end {
					covered = true
					break
				}
			}
			if !covered {
				res.hasUnattached = true
				break
			}
		}
	}

	return res, true
}

func isPyImportLine(ll pyLogicalLine) bool {
	if len(ll.tokens) == 0 || ll.tokens[0].kind != pyTokIdent {
		return false
	}
	return ll.tokens[0].val == "import" || ll.tokens[0].val == "from"
}

func findPyAttachedLeadingComments(src []byte, lines []pyLogicalLine, idx int, minOff int) (int, string) {
	firstCmt := -1
	for j := idx - 1; j >= 0; j-- {
		if lines[j].startOff < minOff {
			break
		}
		if lines[j].isComment {
			firstCmt = j
			continue
		}
		break
	}
	if firstCmt < 0 {
		return lines[idx].startOff, ""
	}
	start := lines[firstCmt].startOff
	end := lines[idx-1].endOff
	return start, strings.TrimSpace(string(src[start:end]))
}

func parsePyImportLine(src []byte, ll pyLogicalLine, leadStart int, leadDoc string) ([]pyImportStmt, bool, bool) {
	toks := ll.tokens
	// Reject multiple semicolon-separated statements on an import line.
	for _, tk := range toks {
		if tk.depth == 0 && tk.kind == pyTokPunct && tk.val == ";" {
			return nil, false, false
		}
	}

	if toks[0].val == "import" {
		i := 1
		var items []pyImportStmt
		for i < len(toks) {
			mod, nextIdx, ok := parsePyDottedName(toks, i)
			if !ok {
				return nil, false, false
			}
			i = nextIdx
			alias := ""
			if i < len(toks) && toks[i].kind == pyTokIdent && toks[i].val == "as" {
				i++
				if i >= len(toks) || toks[i].kind != pyTokIdent {
					return nil, false, false
				}
				alias = toks[i].val
				i++
			}
			items = append(items, pyImportStmt{
				key:             pyImportKey{isFrom: false, module: mod},
				isFrom:          false,
				module:          mod,
				alias:           alias,
				trailingComment: ll.trailingComment,
				hasInnerComment: ll.hasInnerComment,
				start:           leadStart,
				end:             ll.endOff,
			})
			if i < len(toks) {
				if toks[i].kind == pyTokPunct && toks[i].val == "," {
					i++
					continue
				}
				return nil, false, false
			}
		}
		if len(items) == 0 {
			return nil, false, false
		}
		if len(items) == 1 {
			items[0].leadingDoc = leadDoc
			items[0].raw = strings.TrimRight(string(src[leadStart:ll.endOff]), "\n")
		} else {
			// Split comma-separated `import a, b` cleanly; attach doc to first item.
			items[0].leadingDoc = leadDoc
			for k := range items {
				if k > 0 {
					items[k].trailingComment = ""
				}
				items[k].raw = renderPyImportStmt(items[k])
			}
		}
		return items, false, true
	}

	// `from <dots><module> import <names | (names) | *>`
	i := 1
	var modBuf strings.Builder
	for i < len(toks) && toks[i].kind == pyTokPunct && (toks[i].val == "." || toks[i].val == "...") {
		modBuf.WriteString(toks[i].val)
		i++
	}
	if i < len(toks) && toks[i].kind == pyTokIdent && toks[i].val != "import" {
		name, nextIdx, ok := parsePyDottedName(toks, i)
		if !ok {
			return nil, false, false
		}
		modBuf.WriteString(name)
		i = nextIdx
	}
	module := modBuf.String()
	if module == "" {
		return nil, false, false
	}
	if i >= len(toks) || toks[i].kind != pyTokIdent || toks[i].val != "import" {
		return nil, false, false
	}
	i++
	if i >= len(toks) {
		return nil, false, false
	}

	// Wildcard import: `from mod import *`
	if toks[i].kind == pyTokPunct && toks[i].val == "*" {
		if i+1 != len(toks) {
			return nil, false, false
		}
		stmt := pyImportStmt{
			key:             pyImportKey{isFrom: true, module: module},
			raw:             strings.TrimRight(string(src[leadStart:ll.endOff]), "\n"),
			leadingDoc:      leadDoc,
			trailingComment: ll.trailingComment,
			hasInnerComment: ll.hasInnerComment,
			isFrom:          true,
			module:          module,
			start:           leadStart,
			end:             ll.endOff,
		}
		return []pyImportStmt{stmt}, true, true
	}

	hasParens := false
	openLine := toks[0].line
	indent := ""
	if toks[i].kind == pyTokPunct && toks[i].val == "(" {
		hasParens = true
		openLine = toks[i].line
		i++
	}

	var names []pyImportName
	trailingComma := false
	for i < len(toks) {
		if hasParens && toks[i].kind == pyTokPunct && toks[i].val == ")" {
			i++
			break
		}
		if hasParens && indent == "" && toks[i].line > openLine {
			indent = tsPyLeadingIndentAtOffset(src, toks[i].start)
		}
		if toks[i].kind != pyTokIdent {
			return nil, false, false
		}
		name := toks[i].val
		alias := ""
		i++
		if i < len(toks) && toks[i].kind == pyTokIdent && toks[i].val == "as" {
			i++
			if i >= len(toks) || toks[i].kind != pyTokIdent {
				return nil, false, false
			}
			alias = toks[i].val
			i++
		}
		names = append(names, pyImportName{name: name, alias: alias})
		trailingComma = false
		if i < len(toks) && toks[i].kind == pyTokPunct && toks[i].val == "," {
			trailingComma = true
			i++
			continue
		}
		if hasParens && i < len(toks) && toks[i].kind == pyTokPunct && toks[i].val == ")" {
			i++
			break
		}
		if i < len(toks) {
			return nil, false, false
		}
	}
	if i != len(toks) || len(names) == 0 {
		return nil, false, false
	}
	if !hasParens && trailingComma {
		// Unparenthesized trailing comma is a Python syntax error.
		return nil, false, false
	}
	if indent == "" {
		indent = "    "
	}

	stmt := pyImportStmt{
		key:             pyImportKey{isFrom: true, module: module},
		raw:             strings.TrimRight(string(src[leadStart:ll.endOff]), "\n"),
		leadingDoc:      leadDoc,
		trailingComment: ll.trailingComment,
		hasInnerComment: ll.hasInnerComment,
		isFrom:          true,
		module:          module,
		names:           names,
		hasParens:       hasParens,
		multiline:       hasParens && ll.endLine > ll.startLine,
		trailingComma:   trailingComma,
		indent:          indent,
		start:           leadStart,
		end:             ll.endOff,
	}
	return []pyImportStmt{stmt}, false, true
}

func parsePyDottedName(toks []pyToken, idx int) (string, int, bool) {
	if idx >= len(toks) || toks[idx].kind != pyTokIdent {
		return "", 0, false
	}
	var b strings.Builder
	b.WriteString(toks[idx].val)
	idx++
	for idx+1 < len(toks) && toks[idx].kind == pyTokPunct && toks[idx].val == "." && toks[idx+1].kind == pyTokIdent {
		b.WriteByte('.')
		b.WriteString(toks[idx+1].val)
		idx += 2
	}
	return b.String(), idx, true
}

func parsePyTopLevelItem(src []byte, lines []pyLogicalLine, startIdx int, minOff int) (pyDecl, int, bool, bool) {
	leadStart, _ := findPyAttachedLeadingComments(src, lines, startIdx, minOff)
	i := startIdx

	// Consume attached `@decorator` lines at indent 0.
	hasDecorators := false
	isOverload := false
	for i < len(lines) {
		ll := lines[i]
		if ll.isBlank || ll.isComment {
			// Comments/blanks between decorators and def/class: comments are allowed,
			// blank lines break decorator attachment.
			if ll.isComment && hasDecorators {
				i++
				continue
			}
			break
		}
		if ll.indent == 0 && len(ll.tokens) > 0 && ll.tokens[0].kind == pyTokPunct && ll.tokens[0].val == "@" {
			hasDecorators = true
			if isPyOverloadDecorator(ll.tokens) {
				isOverload = true
			}
			i++
			continue
		}
		break
	}

	if i >= len(lines) || lines[i].isBlank || lines[i].isComment || lines[i].indent != 0 {
		if hasDecorators {
			// Dangling decorator without def/class -> syntax error.
			return pyDecl{}, 0, false, false
		}
		return pyDecl{}, startIdx + 1, false, true
	}

	ll := lines[i]
	toks := ll.tokens

	// `def name(...):` / `async def name(...):` / `class Name...:`
	isDef := len(toks) >= 2 && toks[0].kind == pyTokIdent && toks[0].val == "def" && toks[1].kind == pyTokIdent
	isAsyncDef := len(toks) >= 3 && toks[0].kind == pyTokIdent && toks[0].val == "async" &&
		toks[1].kind == pyTokIdent && toks[1].val == "def" && toks[2].kind == pyTokIdent
	isClass := len(toks) >= 2 && toks[0].kind == pyTokIdent && toks[0].val == "class" && toks[1].kind == pyTokIdent

	if isDef || isAsyncDef || isClass {
		var name string
		if isAsyncDef {
			name = toks[2].val
		} else {
			name = toks[1].val
		}
		endLineIdx, nextIdx, ok := scanPyCompoundBlock(lines, i)
		if !ok {
			return pyDecl{}, 0, false, false
		}
		endOff := lines[endLineIdx].endOff
		raw := strings.TrimRight(string(src[leadStart:endOff]), "\n")
		key := "sym:" + name
		return pyDecl{
			kind:       pyDeclBlock,
			isClass:    isClass,
			isOverload: isOverload && !isClass,
			key:        key,
			symbols:    []string{key},
			src:        raw,
			normSrc:    strings.TrimSpace(raw),
			start:      leadStart,
			end:        endOff,
		}, nextIdx, true, true
	}

	if hasDecorators {
		// Decorator not followed by def/async def/class -> syntax error.
		return pyDecl{}, 0, false, false
	}

	// `if __name__ == "__main__":` guard
	if isPyMainGuard(toks) {
		endLineIdx, nextIdx, ok := scanPyCompoundBlock(lines, i)
		if !ok {
			return pyDecl{}, 0, false, false
		}
		endOff := lines[endLineIdx].endOff
		raw := strings.TrimRight(string(src[leadStart:endOff]), "\n")
		return pyDecl{
			kind:    pyDeclMainGuard,
			key:     "main_guard",
			symbols: []string{"main_guard"},
			src:     raw,
			normSrc: strings.TrimSpace(raw),
			start:   leadStart,
			end:     endOff,
		}, nextIdx, true, true
	}

	// Top-level simple assignment: `NAME = <expr>` or `NAME: <type> [= <expr>]`
	if name, ok := matchPySimpleAssignment(toks); ok {
		endOff := ll.endOff
		raw := strings.TrimRight(string(src[leadStart:endOff]), "\n")
		key := "sym:" + name
		return pyDecl{
			kind:    pyDeclAssign,
			key:     key,
			symbols: []string{key},
			src:     raw,
			normSrc: strings.TrimSpace(raw),
			start:   leadStart,
			end:     endOff,
		}, i + 1, true, true
	}

	// Unrecognized top-level statement (e.g. `if`/`for`/`try`/`with`/calls).
	// Still advance past any indented suite so we can continue checking for interleaved imports.
	if pyEndsWithDepthZeroColon(toks) {
		_, nextIdx, ok := scanPyCompoundBlock(lines, i)
		if !ok {
			return pyDecl{}, 0, false, false
		}
		return pyDecl{}, nextIdx, false, true
	}
	return pyDecl{}, i + 1, false, true
}

func isPyMainGuard(toks []pyToken) bool {
	// if __name__ == "__main__": (or '__main__')
	if len(toks) != 5 {
		return false
	}
	return toks[0].kind == pyTokIdent && toks[0].val == "if" &&
		toks[1].kind == pyTokIdent && toks[1].val == "__name__" &&
		toks[2].kind == pyTokPunct && toks[2].val == "==" &&
		toks[3].kind == pyTokString && (toks[3].val == `"__main__"` || toks[3].val == `'__main__'`) &&
		toks[4].kind == pyTokPunct && toks[4].val == ":"
}

func matchPySimpleAssignment(toks []pyToken) (string, bool) {
	if len(toks) < 3 {
		return "", false
	}
	if toks[0].kind != pyTokIdent || pyKeywords[toks[0].val] {
		return "", false
	}
	// Reject multiple semicolon-separated statements on the same line.
	for _, tk := range toks {
		if tk.depth == 0 && tk.kind == pyTokPunct && tk.val == ";" {
			return "", false
		}
	}
	// `NAME = <expr>` (single top-level `=`, no chained `a = b = 1`)
	if toks[1].kind == pyTokPunct && toks[1].val == "=" {
		for k := 2; k < len(toks); k++ {
			if toks[k].depth == 0 && toks[k].kind == pyTokPunct && toks[k].val == "=" {
				return "", false
			}
		}
		return toks[0].val, true
	}
	// `NAME: <type>` or `NAME: <type> = <expr>`
	if toks[1].kind == pyTokPunct && toks[1].val == ":" {
		// Reject trailing colon (would be a block header, not annotation)
		if toks[len(toks)-1].kind == pyTokPunct && toks[len(toks)-1].val == ":" {
			return "", false
		}
		eqCount := 0
		for k := 2; k < len(toks); k++ {
			if toks[k].depth == 0 && toks[k].kind == pyTokPunct && toks[k].val == "=" {
				eqCount++
				if eqCount > 1 || k == 2 || k == len(toks)-1 {
					return "", false
				}
			}
		}
		return toks[0].val, true
	}
	return "", false
}

func pyEndsWithDepthZeroColon(toks []pyToken) bool {
	if len(toks) == 0 {
		return false
	}
	last := toks[len(toks)-1]
	return last.depth == 0 && last.kind == pyTokPunct && last.val == ":"
}

// scanPyCompoundBlock parses a compound block header (`def`/`class`/`if`/etc.)
// and its suite (single-line suite after `:` OR indented block).
// Returns (lastBlockLineIdx, nextLineIdx, ok).
func scanPyCompoundBlock(lines []pyLogicalLine, headerIdx int) (int, int, bool) {
	toks := lines[headerIdx].tokens
	// Find the header-terminating `:` at depth 0.
	// Note: `def foo(x: int) -> str:` has `:` inside parens (depth > 0) and a final `:` at depth 0.
	// Wait: `def foo() -> int: return 1` has `:` at depth 0 followed by `return 1`!
	// For `def`/`class`, the suite colon is the FIRST depth-0 `:` AFTER parameters (or after class name/bases).
	colonIdx := findPyHeaderColon(toks)
	if colonIdx < 0 {
		return 0, 0, false
	}
	// Single-line suite: tokens follow the header `:` on the same logical line.
	if colonIdx < len(toks)-1 {
		return headerIdx, headerIdx + 1, true
	}

	// Multi-line indented suite: require at least one indented code line.
	baseIndent := lines[headerIdx].indent
	lastBodyIdx := -1
	j := headerIdx + 1
	for j < len(lines) {
		ll := lines[j]
		if ll.isBlank {
			j++
			continue
		}
		if ll.isComment {
			if ll.indent > baseIndent {
				j++
				continue
			}
			// A comment at indent == 0 could be between indented body chunks or
			// attached to the next top-level definition. Peek ahead to see if
			// more indented body lines follow.
			if pyHasMoreIndentedBody(lines, j+1, baseIndent) {
				j++
				continue
			}
			break
		}
		if ll.indent > baseIndent {
			lastBodyIdx = j
			j++
			continue
		}
		break
	}
	if lastBodyIdx < 0 {
		// Compound block with empty/unindented body -> syntax error!
		return 0, 0, false
	}
	return lastBodyIdx, lastBodyIdx + 1, true
}

func findPyHeaderColon(toks []pyToken) int {
	// Skip past the keyword (`def`/`async def`/`class`/`if`/...) and find the
	// first depth-0 `:` that ends the header.
	for i := 1; i < len(toks); i++ {
		if toks[i].depth == 0 && toks[i].kind == pyTokPunct && toks[i].val == ":" {
			return i
		}
	}
	return -1
}

func pyHasMoreIndentedBody(lines []pyLogicalLine, startIdx int, baseIndent int) bool {
	for k := startIdx; k < len(lines); k++ {
		if lines[k].isBlank || lines[k].isComment {
			continue
		}
		return lines[k].indent > baseIndent
	}
	return false
}

// ---------------------------------------------------------------------------
// Python Stage 1: Import Merging
// ---------------------------------------------------------------------------

func mergePyImports(b, o, t *parsedPyFile) ([]byte, bool) {
	if bytes.Equal(o.importRaw, t.importRaw) {
		return o.importRaw, true
	}
	if bytes.Equal(b.importRaw, o.importRaw) {
		return t.importRaw, true
	}
	if bytes.Equal(b.importRaw, t.importRaw) {
		return o.importRaw, true
	}

	if b.hasStarImport || o.hasStarImport || t.hasStarImport {
		return nil, false
	}
	if b.hasDupImpKeys || o.hasDupImpKeys || t.hasDupImpKeys {
		return nil, false
	}
	if b.hasFloatImpCmt || o.hasFloatImpCmt || t.hasFloatImpCmt {
		return nil, false
	}

	baseIndex := make(map[pyImportKey]int, len(b.imports))
	for i, imp := range b.imports {
		baseIndex[imp.key] = i
	}

	indexSide := func(imps []pyImportStmt) (map[pyImportKey]pyImportStmt, [][]pyImportStmt, bool) {
		byKey := make(map[pyImportKey]pyImportStmt, len(imps))
		slots := make([][]pyImportStmt, len(b.imports)+1)
		lastBaseIdx := -1
		for _, imp := range imps {
			byKey[imp.key] = imp
			if idx, inBase := baseIndex[imp.key]; inBase {
				if idx < lastBaseIdx {
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], imp)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(o.imports)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(t.imports)
	if !ok {
		return nil, false
	}

	addedTheirs := make(map[pyImportKey]pyImportStmt)
	for _, slot := range theirsSlots {
		for _, imp := range slot {
			addedTheirs[imp.key] = imp
		}
	}
	addedOurs := make(map[pyImportKey]pyImportStmt)
	for _, slot := range oursSlots {
		for _, imp := range slot {
			addedOurs[imp.key] = imp
		}
	}

	var merged []pyImportStmt
	emittedKeys := make(map[pyImportKey]struct{})

	emit := func(imp pyImportStmt) bool {
		if _, dup := emittedKeys[imp.key]; dup {
			return false
		}
		emittedKeys[imp.key] = struct{}{}
		merged = append(merged, imp)
		return true
	}

	emitSlot := func(slotIdx int) bool {
		for _, timp := range theirsSlots[slotIdx] {
			if oimp, bothAdded := addedOurs[timp.key]; bothAdded {
				comb, ok := mergeTwoAddedPyImports(oimp, timp)
				if !ok || !emit(comb) {
					return false
				}
				continue
			}
			if !emit(timp) {
				return false
			}
		}
		for _, oimp := range oursSlots[slotIdx] {
			if _, bothAdded := addedTheirs[oimp.key]; bothAdded {
				continue
			}
			if !emit(oimp) {
				return false
			}
		}
		return true
	}

	for i, bimp := range b.imports {
		if !emitSlot(i) {
			return nil, false
		}
		oimp, inO := oursByKey[bimp.key]
		timp, inT := theirsByKey[bimp.key]

		switch {
		case !inO && !inT:
			// Both deleted.
		case !inO && inT:
			if !pyImportStmtsEqual(bimp, timp) {
				return nil, false
			}
		case inO && !inT:
			if !pyImportStmtsEqual(bimp, oimp) {
				return nil, false
			}
		default:
			comb, keep, ok := mergeThreeWayPyImport(bimp, oimp, timp)
			if !ok {
				return nil, false
			}
			if keep && !emit(comb) {
				return nil, false
			}
		}
	}
	if !emitSlot(len(b.imports)) {
		return nil, false
	}

	if !validateMergedPyImports(merged) {
		return nil, false
	}

	if len(merged) == 0 {
		return nil, true
	}

	// Keep `from __future__ import ...` strictly first!
	var futureImps, regularImps []pyImportStmt
	for _, imp := range merged {
		if imp.isFrom && imp.module == "__future__" {
			futureImps = append(futureImps, imp)
		} else {
			regularImps = append(regularImps, imp)
		}
	}

	var buf bytes.Buffer
	for i, imp := range futureImps {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(imp.raw)
	}
	if len(futureImps) > 0 && len(regularImps) > 0 {
		buf.WriteString("\n\n")
	}
	for i, imp := range regularImps {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(imp.raw)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), true
}

func pyImportStmtsEqual(a, b pyImportStmt) bool {
	if a.isFrom != b.isFrom || a.module != b.module || a.alias != b.alias ||
		a.leadingDoc != b.leadingDoc || a.trailingComment != b.trailingComment ||
		len(a.names) != len(b.names) {
		return false
	}
	for i := range a.names {
		if a.names[i] != b.names[i] {
			return false
		}
	}
	return true
}

func mergeThreeWayPyImport(b, o, t pyImportStmt) (pyImportStmt, bool, bool) {
	if pyImportStmtsEqual(o, t) {
		return o, true, true
	}
	if pyImportStmtsEqual(b, o) {
		return t, true, true
	}
	if pyImportStmtsEqual(b, t) {
		return o, true, true
	}

	if b.hasInnerComment || o.hasInnerComment || t.hasInnerComment {
		return pyImportStmt{}, false, false
	}

	leadDoc, ok := tsPyMergeOptionalString3(b.leadingDoc, o.leadingDoc, t.leadingDoc)
	if !ok {
		return pyImportStmt{}, false, false
	}
	trailCmt, ok := tsPyMergeOptionalString3(b.trailingComment, o.trailingComment, t.trailingComment)
	if !ok {
		return pyImportStmt{}, false, false
	}

	if !b.isFrom {
		alias, ok := tsPyMergeOptionalString3(b.alias, o.alias, t.alias)
		if !ok {
			return pyImportStmt{}, false, false
		}
		res := b
		res.leadingDoc = leadDoc
		res.trailingComment = trailCmt
		res.alias = alias
		res.raw = renderPyImportStmt(res)
		return res, true, true
	}

	names, ok := mergePyImportNames3(b.names, o.names, t.names)
	if !ok {
		return pyImportStmt{}, false, false
	}
	if len(names) == 0 {
		return pyImportStmt{}, false, true
	}

	res := b
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.names = names
	res.hasParens = b.hasParens || o.hasParens || t.hasParens
	res.multiline = b.multiline || o.multiline || t.multiline
	res.trailingComma = b.trailingComma || o.trailingComma || t.trailingComma
	if o.indent != "" {
		res.indent = o.indent
	} else if t.indent != "" {
		res.indent = t.indent
	}
	res.raw = renderPyImportStmt(res)
	return res, true, true
}

func mergeTwoAddedPyImports(o, t pyImportStmt) (pyImportStmt, bool) {
	if pyImportStmtsEqual(o, t) {
		return o, true
	}
	if o.hasInnerComment || t.hasInnerComment {
		return pyImportStmt{}, false
	}

	leadDoc, ok := tsPyMergeOptionalString2(o.leadingDoc, t.leadingDoc)
	if !ok {
		return pyImportStmt{}, false
	}
	trailCmt, ok := tsPyMergeOptionalString2(o.trailingComment, t.trailingComment)
	if !ok {
		return pyImportStmt{}, false
	}

	if !o.isFrom {
		if o.alias != t.alias {
			// Conflicting aliases for the same module (e.g. `import numpy as np` vs `import numpy as num` or `import numpy`).
			return pyImportStmt{}, false
		}
		res := t
		res.leadingDoc = leadDoc
		res.trailingComment = trailCmt
		res.raw = renderPyImportStmt(res)
		return res, true
	}

	names, ok := mergePyImportNames3(nil, o.names, t.names)
	if !ok || len(names) == 0 {
		return pyImportStmt{}, false
	}
	res := t
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.names = names
	res.hasParens = o.hasParens || t.hasParens
	res.multiline = o.multiline || t.multiline
	res.trailingComma = o.trailingComma || t.trailingComma
	res.raw = renderPyImportStmt(res)
	return res, true
}

func mergePyImportNames3(baseNames, oursNames, theirsNames []pyImportName) ([]pyImportName, bool) {
	indexNames := func(names []pyImportName) (map[string]pyImportName, bool) {
		m := make(map[string]pyImportName, len(names))
		locals := make(map[string]struct{}, len(names))
		for _, n := range names {
			if _, dup := m[n.name]; dup {
				return nil, false
			}
			if _, dup := locals[n.local()]; dup {
				return nil, false
			}
			m[n.name] = n
			locals[n.local()] = struct{}{}
		}
		return m, true
	}

	bMap, ok := indexNames(baseNames)
	if !ok {
		return nil, false
	}
	oMap, ok := indexNames(oursNames)
	if !ok {
		return nil, false
	}
	tMap, ok := indexNames(theirsNames)
	if !ok {
		return nil, false
	}

	var out []pyImportName
	usedLocals := make(map[string]struct{})
	addOut := func(n pyImportName) bool {
		if _, dup := usedLocals[n.local()]; dup {
			return false
		}
		usedLocals[n.local()] = struct{}{}
		out = append(out, n)
		return true
	}

	for _, bn := range baseNames {
		on, inO := oMap[bn.name]
		tn, inT := tMap[bn.name]
		switch {
		case !inO && !inT:
		case !inO && inT:
			if tn != bn {
				return nil, false
			}
		case inO && !inT:
			if on != bn {
				return nil, false
			}
		default:
			chosen := bn
			if on == tn {
				chosen = on
			} else if on == bn {
				chosen = tn
			} else if tn == bn {
				chosen = on
			} else {
				return nil, false
			}
			if !addOut(chosen) {
				return nil, false
			}
		}
	}

	var added []pyImportName
	addedSet := make(map[string]pyImportName)
	for _, tn := range theirsNames {
		if _, inB := bMap[tn.name]; inB {
			continue
		}
		if on, inO := oMap[tn.name]; inO && on != tn {
			return nil, false
		}
		added = append(added, tn)
		addedSet[tn.name] = tn
	}
	for _, on := range oursNames {
		if _, inB := bMap[on.name]; inB {
			continue
		}
		if _, already := addedSet[on.name]; already {
			continue
		}
		added = append(added, on)
	}

	if isPyImportNamesSorted(baseNames) {
		for _, n := range added {
			if !addOut(n) {
				return nil, false
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].name != out[j].name {
				return out[i].name < out[j].name
			}
			return out[i].alias < out[j].alias
		})
	} else {
		sort.Slice(added, func(i, j int) bool {
			return added[i].name < added[j].name
		})
		for _, n := range added {
			if !addOut(n) {
				return nil, false
			}
		}
	}

	return out, true
}

func isPyImportNamesSorted(names []pyImportName) bool {
	for i := 1; i < len(names); i++ {
		if names[i].name < names[i-1].name {
			return false
		}
	}
	return true
}

func validateMergedPyImports(imps []pyImportStmt) bool {
	// Track bound local names and what kind of binding created them.
	// Plain dotted `import pkg.a` and `import pkg.b` both bind root `pkg` without
	// conflicting in Python, whereas any other local collision is a conflict.
	type bindingInfo struct {
		isPlainPkg bool
		rootPkg    string
	}
	locals := make(map[string]bindingInfo)

	for _, imp := range imps {
		if !imp.isFrom {
			if imp.alias != "" {
				if _, dup := locals[imp.alias]; dup {
					return false
				}
				locals[imp.alias] = bindingInfo{isPlainPkg: false}
			} else {
				root := imp.module
				if dot := strings.IndexByte(root, '.'); dot >= 0 {
					root = root[:dot]
				}
				if prev, dup := locals[root]; dup {
					if !prev.isPlainPkg || prev.rootPkg != root {
						return false
					}
				} else {
					locals[root] = bindingInfo{isPlainPkg: true, rootPkg: root}
				}
			}
			continue
		}
		if imp.module == "__future__" {
			continue
		}
		for _, n := range imp.names {
			loc := n.local()
			if _, dup := locals[loc]; dup {
				return false
			}
			locals[loc] = bindingInfo{isPlainPkg: false}
		}
	}
	return true
}

func formatPyImportName(n pyImportName) string {
	if n.alias != "" {
		return n.name + " as " + n.alias
	}
	return n.name
}

func renderPyImportStmt(imp pyImportStmt) string {
	var b strings.Builder
	if imp.leadingDoc != "" {
		b.WriteString(imp.leadingDoc)
		b.WriteByte('\n')
	}
	if !imp.isFrom {
		b.WriteString("import ")
		b.WriteString(imp.module)
		if imp.alias != "" {
			b.WriteString(" as ")
			b.WriteString(imp.alias)
		}
	} else {
		b.WriteString("from ")
		b.WriteString(imp.module)
		b.WriteString(" import ")
		singleLine := func() string {
			var sb strings.Builder
			if imp.hasParens {
				sb.WriteByte('(')
			}
			for i, n := range imp.names {
				if i > 0 {
					sb.WriteString(", ")
				}
				sb.WriteString(formatPyImportName(n))
			}
			if imp.hasParens {
				sb.WriteByte(')')
			}
			return sb.String()
		}()
		useMultiline := imp.multiline || (b.Len()+len(singleLine) > 88 && len(imp.names) > 1)
		if useMultiline {
			indent := imp.indent
			if indent == "" {
				indent = "    "
			}
			b.WriteString("(\n")
			for i, n := range imp.names {
				b.WriteString(indent)
				b.WriteString(formatPyImportName(n))
				if imp.trailingComma || i < len(imp.names)-1 {
					b.WriteByte(',')
				}
				b.WriteByte('\n')
			}
			b.WriteByte(')')
		} else {
			b.WriteString(singleLine)
		}
	}
	if imp.trailingComment != "" {
		b.WriteString("  ")
		b.WriteString(imp.trailingComment)
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Python Stage 2: Top-Level Definitions Merging
// ---------------------------------------------------------------------------

func mergePyDecls(baseDecls, oursDecls, theirsDecls []pyDecl) ([]pyDecl, bool) {
	baseIndex := make(map[string]int, len(baseDecls))
	for i, d := range baseDecls {
		baseIndex[d.key] = i
	}

	indexSide := func(decls []pyDecl) (map[string]pyDecl, [][]pyDecl, bool) {
		byKey := make(map[string]pyDecl, len(decls))
		slots := make([][]pyDecl, len(baseDecls)+1)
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

	addedTheirs := map[string]pyDecl{}
	for _, slot := range theirsSlots {
		for _, d := range slot {
			addedTheirs[d.key] = d
		}
	}
	for _, slot := range oursSlots {
		for _, d := range slot {
			if td, exists := addedTheirs[d.key]; exists && td.normSrc != d.normSrc {
				return nil, false
			}
		}
	}

	var out []pyDecl
	emittedKeys := map[string]struct{}{}
	emittedSymbols := map[string]struct{}{}

	emit := func(d pyDecl) bool {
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
			if !emit(td) {
				return false
			}
		}
		for _, od := range oursSlots[slotIdx] {
			if td, dup := addedTheirs[od.key]; dup {
				if td.normSrc != od.normSrc {
					return false
				}
				continue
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
				if bd.isClass && od.isClass && td.isClass {
					if merged, ok := mergePyMatchingClass(bd, od, td); ok {
						if !emit(merged) {
							return nil, false
						}
						continue
					}
				}
				if merged, ok := tryMergePyFuncDeclLiterals(bd, od, td); ok {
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
// Python Class Body Parsing and Recursive Member Merging
// ---------------------------------------------------------------------------

type pyClassMemberMeta struct {
	isMethod      bool
	isAssign      bool
	isControlFlow bool
	isOverload    bool
}

type parsedPyClass struct {
	headerRaw      string
	headerNorm     string
	docstringRaw   string
	docstringNorm  string
	bodyIndent     int
	members        []systemsDecl
	hasUnattached  bool
	hasDupKeys     bool
	assignJoinLine bool // true if consecutive single-line assignments had no blank line
}

func pyDecoratorDottedName(toks []pyToken) string {
	if len(toks) < 2 || toks[0].kind != pyTokPunct || toks[0].val != "@" {
		return ""
	}
	name, _, ok := parsePyDottedName(toks, 1)
	if !ok {
		return ""
	}
	return name
}

func isPyOverloadDecorator(toks []pyToken) bool {
	name := pyDecoratorDottedName(toks)
	return name == "overload" || strings.HasSuffix(name, ".overload")
}

func classifyPyDecorator(toks []pyToken) (isProperty, isSetter, isDeleter, isOverload bool) {
	name := pyDecoratorDottedName(toks)
	if name == "" {
		return false, false, false, false
	}
	switch {
	case name == "property" || name == "functools.cached_property" || name == "cached_property":
		return true, false, false, false
	case name == "overload" || strings.HasSuffix(name, ".overload"):
		return false, false, false, true
	case strings.HasSuffix(name, ".setter"):
		return false, true, false, false
	case strings.HasSuffix(name, ".deleter"):
		return false, false, true, false
	}
	return false, false, false, false
}

func isPyControlFlowStart(toks []pyToken) bool {
	if len(toks) == 0 || toks[0].kind != pyTokIdent {
		return false
	}
	switch toks[0].val {
	case "if", "for", "try", "with", "while", "match":
		return true
	case "async":
		return len(toks) >= 2 && toks[1].kind == pyTokIdent && (toks[1].val == "for" || toks[1].val == "with")
	}
	return false
}

func isPyControlFlowContinuation(toks []pyToken) bool {
	if len(toks) == 0 || toks[0].kind != pyTokIdent {
		return false
	}
	switch toks[0].val {
	case "elif", "else", "except", "finally":
		return true
	}
	return false
}

func parsePyClassBody(classSrc string) (*parsedPyClass, bool) {
	srcWithNL := classSrc
	if !strings.HasSuffix(srcWithNL, "\n") {
		srcWithNL += "\n"
	}
	srcBytes := []byte(srcWithNL)
	lines, ok := lexPythonLogicalLines(srcWithNL)
	if !ok || len(lines) == 0 {
		return nil, false
	}

	n := len(lines)
	i := 0
	// Skip leading comments/blanks and decorators at indent 0 to reach `class Name...:`.
	for i < n && (lines[i].isBlank || lines[i].isComment) {
		i++
	}
	classIndent := 0
	if i < n {
		classIndent = lines[i].indent
	}
	for i < n {
		ll := lines[i]
		if ll.isBlank || ll.isComment {
			i++
			continue
		}
		if ll.indent == classIndent && len(ll.tokens) > 0 && ll.tokens[0].kind == pyTokPunct && ll.tokens[0].val == "@" {
			i++
			continue
		}
		break
	}
	if i >= n {
		return nil, false
	}
	hdr := lines[i]
	if hdr.indent != classIndent || len(hdr.tokens) < 2 || hdr.tokens[0].kind != pyTokIdent || hdr.tokens[0].val != "class" {
		return nil, false
	}
	colonIdx := findPyHeaderColon(hdr.tokens)
	if colonIdx < 0 || colonIdx < len(hdr.tokens)-1 {
		// Single-line class body (`class Foo: pass`) or missing colon: fail safe.
		return nil, false
	}

	res := &parsedPyClass{
		headerRaw:  strings.TrimRight(srcWithNL[:hdr.endOff], "\n"),
		headerNorm: strings.TrimSpace(srcWithNL[:hdr.endOff]),
	}

	idx := i + 1
	minMemberOff := hdr.endOff

	// Find first code line in body to determine bodyIndent and check optional docstring.
	firstCode := idx
	for firstCode < n && (lines[firstCode].isBlank || lines[firstCode].isComment) {
		firstCode++
	}
	if firstCode >= n {
		return nil, false
	}
	if lines[firstCode].indent <= classIndent {
		return nil, false
	}
	res.bodyIndent = lines[firstCode].indent

	if len(lines[firstCode].tokens) == 1 && lines[firstCode].tokens[0].kind == pyTokString {
		// Class docstring (plus any comments directly above it inside the class body).
		docStart, _ := findPyAttachedLeadingComments(srcBytes, lines, firstCode, minMemberOff)
		// Check if there are detached comments before the docstring inside the class body.
		for k := idx; k < firstCode; k++ {
			if lines[k].isComment && lines[k].startOff < docStart {
				res.hasUnattached = true
				break
			}
		}
		res.docstringRaw = strings.TrimRight(srcWithNL[docStart:lines[firstCode].endOff], "\n")
		res.docstringNorm = strings.TrimSpace(res.docstringRaw)
		minMemberOff = lines[firstCode].endOff
		idx = firstCode + 1
	}

	seenKeys := map[string]struct{}{}
	for idx < n {
		ll := lines[idx]
		if ll.isBlank || ll.isComment {
			idx++
			continue
		}
		if ll.indent != res.bodyIndent {
			return nil, false
		}

		leadStart, _ := findPyAttachedLeadingComments(srcBytes, lines, idx, minMemberOff)
		j := idx
		hasDecorators := false
		isProperty := false
		isSetter := false
		isDeleter := false
		isOverload := false
		for j < n {
			cur := lines[j]
			if cur.isBlank || cur.isComment {
				if cur.isComment && hasDecorators {
					j++
					continue
				}
				break
			}
			if cur.indent == res.bodyIndent && len(cur.tokens) > 0 && cur.tokens[0].kind == pyTokPunct && cur.tokens[0].val == "@" {
				hasDecorators = true
				p, s, d, ov := classifyPyDecorator(cur.tokens)
				if p {
					isProperty = true
				}
				if s {
					isSetter = true
				}
				if d {
					isDeleter = true
				}
				if ov {
					isOverload = true
				}
				j++
				continue
			}
			break
		}
		if j >= n || lines[j].isBlank || lines[j].isComment || lines[j].indent != res.bodyIndent {
			return nil, false
		}

		mLine := lines[j]
		toks := mLine.tokens
		isDef := len(toks) >= 2 && toks[0].kind == pyTokIdent && toks[0].val == "def" && toks[1].kind == pyTokIdent
		isAsyncDef := len(toks) >= 3 && toks[0].kind == pyTokIdent && toks[0].val == "async" &&
			toks[1].kind == pyTokIdent && toks[1].val == "def" && toks[2].kind == pyTokIdent
		isNestedClass := len(toks) >= 2 && toks[0].kind == pyTokIdent && toks[0].val == "class" && toks[1].kind == pyTokIdent

		var key string
		var syms []string
		var endLineIdx int
		var nextIdx int
		var meta pyClassMemberMeta

		switch {
		case isDef || isAsyncDef:
			name := toks[1].val
			if isAsyncDef {
				name = toks[2].val
			}
			var ok bool
			endLineIdx, nextIdx, ok = scanPyCompoundBlock(lines, j)
			if !ok {
				return nil, false
			}
			switch {
			case isSetter:
				key = "setter:" + name
				syms = []string{key}
			case isDeleter:
				key = "deleter:" + name
				syms = []string{key}
			case isProperty:
				key = "prop:" + name
				syms = []string{key}
			default:
				key = "def:" + name
				syms = []string{"def:" + name, "prop:" + name, "setter:" + name, "deleter:" + name}
			}
			meta = pyClassMemberMeta{isMethod: true, isOverload: isOverload}

		case isNestedClass:
			name := toks[1].val
			var ok bool
			endLineIdx, nextIdx, ok = scanPyCompoundBlock(lines, j)
			if !ok {
				return nil, false
			}
			key = "class:" + name
			syms = []string{"class:" + name, "def:" + name, "prop:" + name, "setter:" + name, "deleter:" + name}

		default:
			if hasDecorators {
				return nil, false
			}
			if name, ok := matchPySimpleAssignment(toks); ok {
				endLineIdx = j
				nextIdx = j + 1
				key = "assign:" + name
				syms = []string{"assign:" + name, "def:" + name, "prop:" + name}
				meta = pyClassMemberMeta{isAssign: true}
			} else if len(toks) == 1 && ((toks[0].kind == pyTokIdent && toks[0].val == "pass") || (toks[0].kind == pyTokPunct && toks[0].val == "...")) {
				endLineIdx = j
				nextIdx = j + 1
				key = "placeholder:" + toks[0].val
				syms = []string{key}
			} else if isPyControlFlowStart(toks) && pyEndsWithDepthZeroColon(toks) {
				var ok bool
				endLineIdx, nextIdx, ok = scanPyCompoundBlock(lines, j)
				if !ok {
					return nil, false
				}
				// Absorb attached elif/else/except/finally clauses at bodyIndent.
				for {
					probe := nextIdx
					for probe < n && (lines[probe].isBlank || lines[probe].isComment) {
						probe++
					}
					if probe < n && lines[probe].indent == res.bodyIndent && isPyControlFlowContinuation(lines[probe].tokens) {
						endLineIdx, nextIdx, ok = scanPyCompoundBlock(lines, probe)
						if !ok {
							return nil, false
						}
						continue
					}
					break
				}
				key = "ctrl:" + strings.TrimSpace(srcWithNL[mLine.startOff:mLine.endOff])
				syms = []string{key}
				meta = pyClassMemberMeta{isControlFlow: true}
			} else {
				return nil, false
			}
		}

		endOff := lines[endLineIdx].endOff
		raw := strings.TrimRight(srcWithNL[leadStart:endOff], "\n")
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
		minMemberOff = endOff
		idx = nextIdx
	}

	// Check for unattached floating comments inside the class body.
	if !res.hasUnattached {
		for k := i + 1; k < n; k++ {
			if !lines[k].isComment {
				continue
			}
			if res.docstringRaw != "" && lines[k].startOff < minMemberOff && k <= firstCode {
				continue
			}
			covered := false
			for _, m := range res.members {
				if lines[k].startOff >= m.start && lines[k].startOff < m.end {
					covered = true
					break
				}
			}
			if !covered {
				res.hasUnattached = true
				break
			}
		}
	}

	// Detect whether consecutive single-line assignments in base are packed without blank lines.
	for k := 1; k < len(res.members); k++ {
		prevMeta, _ := res.members[k-1].meta.(pyClassMemberMeta)
		curMeta, _ := res.members[k].meta.(pyClassMemberMeta)
		if prevMeta.isAssign && curMeta.isAssign &&
			!strings.Contains(res.members[k-1].src, "\n") && !strings.Contains(res.members[k].src, "\n") {
			gap := srcBytes[res.members[k-1].end:res.members[k].start]
			if bytes.Count(gap, []byte("\n")) == 0 {
				res.assignJoinLine = true
				break
			}
		}
	}

	return res, true
}

func pyClassControlFlowChanged(baseMembers, sideMembers []systemsDecl) bool {
	baseCtrl := map[string]string{}
	for _, m := range baseMembers {
		if meta, ok := m.meta.(pyClassMemberMeta); ok && meta.isControlFlow {
			baseCtrl[m.key] = m.normSrc
		}
	}
	sideCtrl := map[string]string{}
	for _, m := range sideMembers {
		if meta, ok := m.meta.(pyClassMemberMeta); ok && meta.isControlFlow {
			sideCtrl[m.key] = m.normSrc
		}
	}
	if len(baseCtrl) != len(sideCtrl) {
		return true
	}
	for k, v := range baseCtrl {
		if sv, ok := sideCtrl[k]; !ok || sv != v {
			return true
		}
	}
	return false
}

func mergePyMatchingClass(bd, od, td pyDecl) (pyDecl, bool) {
	bCls, ok := parsePyClassBody(bd.src)
	if !ok {
		return pyDecl{}, false
	}
	oCls, ok := parsePyClassBody(od.src)
	if !ok {
		return pyDecl{}, false
	}
	tCls, ok := parsePyClassBody(td.src)
	if !ok {
		return pyDecl{}, false
	}

	if bCls.hasUnattached || oCls.hasUnattached || tCls.hasUnattached {
		return pyDecl{}, false
	}
	if bCls.hasDupKeys || oCls.hasDupKeys || tCls.hasDupKeys {
		return pyDecl{}, false
	}
	// Require matching body indentation across all three sides so indentation is never silently altered.
	if bCls.bodyIndent != oCls.bodyIndent || bCls.bodyIndent != tCls.bodyIndent {
		return pyDecl{}, false
	}

	// Merge class header (comments, decorators, class Name(Bases):).
	mergedHeader := bCls.headerRaw
	switch {
	case oCls.headerNorm == bCls.headerNorm && tCls.headerNorm == bCls.headerNorm:
		mergedHeader = bCls.headerRaw
	case oCls.headerNorm != bCls.headerNorm && tCls.headerNorm == bCls.headerNorm:
		mergedHeader = oCls.headerRaw
	case tCls.headerNorm != bCls.headerNorm && oCls.headerNorm == bCls.headerNorm:
		mergedHeader = tCls.headerRaw
	case oCls.headerNorm == tCls.headerNorm:
		mergedHeader = oCls.headerRaw
	default:
		return pyDecl{}, false
	}

	// Merge optional class docstring.
	mergedDoc := bCls.docstringRaw
	switch {
	case oCls.docstringNorm == bCls.docstringNorm && tCls.docstringNorm == bCls.docstringNorm:
		mergedDoc = bCls.docstringRaw
	case oCls.docstringNorm != bCls.docstringNorm && tCls.docstringNorm == bCls.docstringNorm:
		mergedDoc = oCls.docstringRaw
	case tCls.docstringNorm != bCls.docstringNorm && oCls.docstringNorm == bCls.docstringNorm:
		mergedDoc = tCls.docstringRaw
	case oCls.docstringNorm == tCls.docstringNorm:
		mergedDoc = oCls.docstringRaw
	default:
		return pyDecl{}, false
	}

	// Fail safe if control-flow statements inside the class body were edited/added/removed on both sides.
	if pyClassControlFlowChanged(bCls.members, oCls.members) && pyClassControlFlowChanged(bCls.members, tCls.members) {
		return pyDecl{}, false
	}

	mergedMembers, ok := mergeSystemsDecls(bCls.members, oCls.members, tCls.members, tryMergePyMethodLiterals)
	if !ok {
		return pyDecl{}, false
	}
	if mergedDoc == "" && len(mergedMembers) == 0 {
		return pyDecl{}, false
	}

	var buf bytes.Buffer
	buf.WriteString(mergedHeader)
	buf.WriteByte('\n')
	wroteBody := false
	if mergedDoc != "" {
		buf.WriteString(mergedDoc)
		buf.WriteByte('\n')
		wroteBody = true
	}
	for i, m := range mergedMembers {
		if i > 0 || wroteBody {
			if i > 0 {
				prevMeta, _ := mergedMembers[i-1].meta.(pyClassMemberMeta)
				curMeta, _ := m.meta.(pyClassMemberMeta)
				if bCls.assignJoinLine && prevMeta.isAssign && curMeta.isAssign &&
					!strings.Contains(mergedMembers[i-1].src, "\n") && !strings.Contains(m.src, "\n") {
					// Keep packed single-line class attributes on adjacent lines.
				} else {
					buf.WriteByte('\n')
				}
			} else {
				// Blank line after class docstring before first member.
				buf.WriteByte('\n')
			}
		}
		buf.WriteString(strings.TrimRight(m.src, "\n"))
		buf.WriteByte('\n')
	}

	mergedSrc := strings.TrimRight(buf.String(), "\n")
	// Self-verify merged class re-parses cleanly with zero duplicate members.
	recheck, ok := parsePyClassBody(mergedSrc)
	if !ok || recheck.hasDupKeys {
		return pyDecl{}, false
	}

	return pyDecl{
		kind:    bd.kind,
		isClass: true,
		key:     bd.key,
		symbols: bd.symbols,
		src:     mergedSrc,
		normSrc: strings.TrimSpace(mergedSrc),
	}, true
}

func detectPyBlockSeparator(b *parsedPyFile) string {
	for i := 1; i < len(b.decls); i++ {
		if b.decls[i].kind == pyDeclBlock || b.decls[i-1].kind == pyDeclBlock {
			gap := b.src[b.decls[i-1].end:b.decls[i].start]
			if bytes.Count(gap, []byte("\n")) >= 2 {
				return "\n\n\n"
			}
			return "\n\n"
		}
	}
	return "\n\n\n"
}

func detectPyAssignSeparator(b *parsedPyFile) string {
	for i := 1; i < len(b.decls); i++ {
		if b.decls[i].kind == pyDeclAssign && b.decls[i-1].kind == pyDeclAssign {
			gap := b.src[b.decls[i-1].end:b.decls[i].start]
			if bytes.Count(gap, []byte("\n")) == 0 {
				return "\n"
			}
			return "\n\n"
		}
	}
	return "\n"
}

func assembleAndVerifyPython(filePath string, header, imports, postImport, body []byte, verifyDecls bool) ([]byte, bool) {
	var buf bytes.Buffer
	writeSection := func(sec []byte, blankLines int) {
		if len(sec) == 0 {
			return
		}
		if buf.Len() > 0 {
			if buf.Bytes()[buf.Len()-1] != '\n' {
				buf.WriteByte('\n')
			}
			// Count existing trailing blank lines on buf plus leading blank lines on sec.
			existing := 0
			b := buf.Bytes()
			for k := len(b) - 2; k >= 0 && b[k] == '\n'; k-- {
				existing++
			}
			trimmed := bytes.TrimLeft(sec, "\n")
			leading := len(sec) - len(trimmed)
			if existing+leading < blankLines {
				for k := existing + leading; k < blankLines; k++ {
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
		blank := 0
		if len(bytes.TrimSpace(header)) > 0 {
			blank = 1
		}
		writeSection(bytes.TrimLeft(imports, "\n"), blank)
	}
	if len(bytes.TrimSpace(postImport)) > 0 {
		writeSection(bytes.TrimLeft(postImport, "\n"), 1)
	}
	if len(bytes.TrimSpace(body)) > 0 {
		blank := 1
		if verifyDecls && len(bytes.TrimSpace(imports)) > 0 && len(bytes.TrimSpace(postImport)) == 0 {
			blank = 2
		}
		if buf.Len() == 0 {
			blank = 0
		}
		writeSection(bytes.TrimLeft(body, "\n"), blank)
	} else if len(body) > 0 && buf.Len() == 0 {
		buf.Write(body)
	}

	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}

	parsed, ok := parsePyFileForMerge(filePath, out)
	if !ok {
		return nil, false
	}
	if !validateMergedPyImports(parsed.imports) {
		return nil, false
	}
	if verifyDecls && parsed.hasDupDeclKeys {
		return nil, false
	}
	return out, true
}

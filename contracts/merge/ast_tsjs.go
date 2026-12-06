package merge

import (
	"bytes"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// TypeScript / JavaScript / TSX / JSX structural auto-merge
// ---------------------------------------------------------------------------

type tsTokKind int

const (
	tsTokIdent tsTokKind = iota
	tsTokNumber
	tsTokString
	tsTokTemplate       // `...` without interpolation
	tsTokTemplateHead   // `...${
	tsTokTemplateMiddle // }...${
	tsTokTemplateTail   // }...`
	tsTokRegex
	tsTokJSXClose // closing boundary of a JSX element (value-like)
	tsTokPunct
)

type tsToken struct {
	kind              tsTokKind
	val               string
	start             int
	end               int
	line              int
	endLine           int
	precededByNewline bool
	braceDepth        int // depth BEFORE this token (or at token level)
	parenDepth        int
	bracketDepth      int
	quote             byte // for tsTokString
}

type tsComment struct {
	start   int
	end     int
	line    int
	endLine int
	isLine  bool
}

type tsModeKind int

const (
	tsModeTemplateExpr tsModeKind = iota
	tsModeJSXElement
	tsModeJSXExpr
)

type tsLexMode struct {
	kind       tsModeKind
	braceDepth int
	tagName    string
}

type tsLexer struct {
	src          string
	isJSX        bool
	pos          int
	line         int
	braceDepth   int
	parenDepth   int
	bracketDepth int
	parenIsCond  []bool // tracks whether open '(' belonged to if/while/for/with
	braceIsExpr  []bool // tracks whether open '{' started an expression (object literal)
	modeStack    []tsLexMode
	tokens       []tsToken
	comments     []tsComment
	sawNewline   bool
	failed       bool
}

func isTSJSXExt(filePath string) bool {
	ext := strings.ToLower(path.Ext(path.Base(filePath)))
	return ext == ".tsx" || ext == ".jsx"
}

func lexTSJS(src string, isJSX bool) ([]tsToken, []tsComment, bool) {
	l := &tsLexer{
		src:        src,
		isJSX:      isJSX,
		line:       1,
		sawNewline: true,
	}
	// Optional shebang at byte 0.
	if strings.HasPrefix(src, "#!") {
		nl := strings.IndexByte(src, '\n')
		if nl < 0 {
			l.comments = append(l.comments, tsComment{start: 0, end: len(src), line: 1, endLine: 1, isLine: true})
			return nil, l.comments, true
		}
		l.comments = append(l.comments, tsComment{start: 0, end: nl, line: 1, endLine: 1, isLine: true})
		l.pos = nl + 1
		l.line = 2
	}

	for l.pos < len(l.src) {
		if l.failed {
			return nil, nil, false
		}
		if len(l.modeStack) > 0 && l.modeStack[len(l.modeStack)-1].kind == tsModeJSXElement {
			if !l.scanJSXChild() {
				return nil, nil, false
			}
			continue
		}
		if !l.scanNextToken() {
			return nil, nil, false
		}
	}

	if l.failed || l.braceDepth != 0 || l.parenDepth != 0 || l.bracketDepth != 0 || len(l.modeStack) != 0 {
		return nil, nil, false
	}
	return l.tokens, l.comments, true
}

func (l *tsLexer) peek(offset int) byte {
	if l.pos+offset >= len(l.src) {
		return 0
	}
	return l.src[l.pos+offset]
}

func (l *tsLexer) skipWhitespaceAndComments() bool {
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\v' || ch == '\f' {
			l.pos++
			continue
		}
		if ch == '\n' {
			l.pos++
			l.line++
			l.sawNewline = true
			continue
		}
		if ch == '/' && l.pos+1 < len(l.src) {
			next := l.src[l.pos+1]
			if next == '/' {
				start := l.pos
				startLine := l.line
				l.pos += 2
				for l.pos < len(l.src) && l.src[l.pos] != '\n' {
					l.pos++
				}
				l.comments = append(l.comments, tsComment{
					start:   start,
					end:     l.pos,
					line:    startLine,
					endLine: l.line,
					isLine:  true,
				})
				continue
			}
			if next == '*' {
				start := l.pos
				startLine := l.line
				l.pos += 2
				closed := false
				for l.pos+1 < len(l.src) {
					if l.src[l.pos] == '*' && l.src[l.pos+1] == '/' {
						l.pos += 2
						closed = true
						break
					}
					if l.src[l.pos] == '\n' {
						l.line++
						l.sawNewline = true
					}
					l.pos++
				}
				if !closed {
					l.failed = true
					return false
				}
				l.comments = append(l.comments, tsComment{
					start:   start,
					end:     l.pos,
					line:    startLine,
					endLine: l.line,
					isLine:  false,
				})
				continue
			}
		}
		break
	}
	return true
}

func (l *tsLexer) emit(kind tsTokKind, val string, start, end, startLine, endLine int, quote byte) {
	l.tokens = append(l.tokens, tsToken{
		kind:              kind,
		val:               val,
		start:             start,
		end:               end,
		line:              startLine,
		endLine:           endLine,
		precededByNewline: l.sawNewline,
		braceDepth:        l.braceDepth,
		parenDepth:        l.parenDepth,
		bracketDepth:      l.bracketDepth,
		quote:             quote,
	})
	l.sawNewline = false
}

func (l *tsLexer) canStartExprOrRegex() bool {
	if len(l.tokens) == 0 {
		return true
	}
	prev := l.tokens[len(l.tokens)-1]
	switch prev.kind {
	case tsTokTemplateHead, tsTokTemplateMiddle:
		return true
	case tsTokNumber, tsTokString, tsTokTemplate, tsTokTemplateTail, tsTokRegex, tsTokJSXClose:
		return false
	case tsTokIdent:
		switch prev.val {
		case "return", "throw", "case", "delete", "void", "typeof", "yield",
			"await", "in", "instanceof", "of", "new", "else", "do", "export", "default":
			return true
		default:
			return false
		}
	case tsTokPunct:
		switch prev.val {
		case "]", "++", "--":
			return false
		case ")":
			// Allow regex/JSX after if/while/for/with condition parens.
			return prev.quote == 1
		case "}":
			// After an expression brace (object literal), '/' is division; after a block brace on a new line, regex is allowed.
			if prev.quote == 1 {
				return false
			}
			return l.sawNewline
		default:
			return true
		}
	}
	return false
}

func (l *tsLexer) scanNextToken() bool {
	if !l.skipWhitespaceAndComments() {
		return false
	}
	if l.pos >= len(l.src) {
		return true
	}

	start := l.pos
	startLine := l.line
	ch := l.src[l.pos]

	// String literal
	if ch == '\'' || ch == '"' {
		return l.scanString(ch)
	}

	// Template literal
	if ch == '`' {
		return l.scanTemplate(false)
	}

	// JSX opening tag in .tsx/.jsx when in expression position
	if ch == '<' && l.isJSX && l.canStartExprOrRegex() {
		if ok, consumed := l.tryScanJSXOpeningTag(); !ok {
			l.failed = true
			return false
		} else if consumed {
			return true
		}
	}

	// Regex literal vs division
	if ch == '/' && l.canStartExprOrRegex() {
		if l.scanRegex() {
			return true
		}
		l.failed = true
		return false
	}

	// Number literal
	if (ch >= '0' && ch <= '9') || (ch == '.' && l.pos+1 < len(l.src) && l.src[l.pos+1] >= '0' && l.src[l.pos+1] <= '9') {
		return l.scanNumber()
	}

	// Identifier or keyword (ASCII fast path + UTF-8 fallback)
	if isTSIdentStartByte(ch) || (ch >= 0x80 && isTSIdentStartRune(l.src[l.pos:])) {
		return l.scanIdent()
	}

	// Closing brace: check template interpolation or JSX expression
	if ch == '}' {
		if len(l.modeStack) > 0 {
			top := l.modeStack[len(l.modeStack)-1]
			if top.kind == tsModeTemplateExpr && l.braceDepth-1 == top.braceDepth {
				l.modeStack = l.modeStack[:len(l.modeStack)-1]
				l.braceDepth--
				return l.scanTemplate(true)
			}
			if top.kind == tsModeJSXExpr && l.braceDepth-1 == top.braceDepth {
				l.modeStack = l.modeStack[:len(l.modeStack)-1]
				l.braceDepth--
				l.pos++
				l.emit(tsTokPunct, "}", start, l.pos, startLine, l.line, 0)
				return true
			}
		}
		if l.braceDepth == 0 {
			l.failed = true
			return false
		}
		isExpr := byte(0)
		if len(l.braceIsExpr) > 0 {
			if l.braceIsExpr[len(l.braceIsExpr)-1] {
				isExpr = 1
			}
			l.braceIsExpr = l.braceIsExpr[:len(l.braceIsExpr)-1]
		}
		l.braceDepth--
		l.pos++
		l.emit(tsTokPunct, "}", start, l.pos, startLine, l.line, isExpr)
		return true
	}

	if ch == '{' {
		isExpr := l.canStartExprOrRegex()
		l.emit(tsTokPunct, "{", start, start+1, startLine, startLine, 0)
		l.braceIsExpr = append(l.braceIsExpr, isExpr)
		l.braceDepth++
		l.pos++
		return true
	}

	if ch == '(' {
		isCond := false
		if len(l.tokens) > 0 {
			prev := l.tokens[len(l.tokens)-1]
			if prev.kind == tsTokIdent && (prev.val == "if" || prev.val == "while" || prev.val == "for" || prev.val == "with") {
				isCond = true
			}
		}
		l.emit(tsTokPunct, "(", start, start+1, startLine, startLine, 0)
		l.parenIsCond = append(l.parenIsCond, isCond)
		l.parenDepth++
		l.pos++
		return true
	}

	if ch == ')' {
		if l.parenDepth == 0 {
			l.failed = true
			return false
		}
		isCond := byte(0)
		if len(l.parenIsCond) > 0 {
			if l.parenIsCond[len(l.parenIsCond)-1] {
				isCond = 1
			}
			l.parenIsCond = l.parenIsCond[:len(l.parenIsCond)-1]
		}
		l.parenDepth--
		l.pos++
		l.emit(tsTokPunct, ")", start, l.pos, startLine, l.line, isCond)
		return true
	}

	if ch == '[' {
		l.emit(tsTokPunct, "[", start, start+1, startLine, startLine, 0)
		l.bracketDepth++
		l.pos++
		return true
	}

	if ch == ']' {
		if l.bracketDepth == 0 {
			l.failed = true
			return false
		}
		l.bracketDepth--
		l.pos++
		l.emit(tsTokPunct, "]", start, l.pos, startLine, l.line, 0)
		return true
	}

	// Multi-character punctuators
	punct := l.scanPunct()
	l.emit(tsTokPunct, punct, start, l.pos, startLine, l.line, 0)
	return true
}

func (l *tsLexer) scanString(quote byte) bool {
	start := l.pos
	startLine := l.line
	l.pos++ // skip opening quote
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == '\\' {
			l.pos++
			if l.pos >= len(l.src) {
				l.failed = true
				return false
			}
			if l.src[l.pos] == '\n' {
				l.line++
			} else if l.src[l.pos] == '\r' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '\n' {
				l.pos++
				l.line++
			}
			l.pos++
			continue
		}
		if ch == '\n' {
			// Unterminated single/double-quoted string.
			l.failed = true
			return false
		}
		if ch == quote {
			l.pos++
			l.emit(tsTokString, l.src[start:l.pos], start, l.pos, startLine, l.line, quote)
			return true
		}
		l.pos++
	}
	l.failed = true
	return false
}

func (l *tsLexer) scanTemplate(isContinuation bool) bool {
	start := l.pos
	startLine := l.line
	l.pos++ // skip '`' or '}'
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == '\\' {
			l.pos++
			if l.pos >= len(l.src) {
				l.failed = true
				return false
			}
			if l.src[l.pos] == '\n' {
				l.line++
			}
			l.pos++
			continue
		}
		if ch == '\n' {
			l.line++
			l.pos++
			continue
		}
		if ch == '`' {
			l.pos++
			kind := tsTokTemplate
			if isContinuation {
				kind = tsTokTemplateTail
			}
			l.emit(kind, l.src[start:l.pos], start, l.pos, startLine, l.line, '`')
			return true
		}
		if ch == '$' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '{' {
			l.pos += 2
			kind := tsTokTemplateHead
			if isContinuation {
				kind = tsTokTemplateMiddle
			}
			l.emit(kind, l.src[start:l.pos], start, l.pos, startLine, l.line, '`')
			l.modeStack = append(l.modeStack, tsLexMode{
				kind:       tsModeTemplateExpr,
				braceDepth: l.braceDepth,
			})
			l.braceDepth++
			return true
		}
		l.pos++
	}
	l.failed = true
	return false
}

func (l *tsLexer) scanRegex() bool {
	start := l.pos
	startLine := l.line
	l.pos++ // skip opening '/'
	inClass := false
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == '\n' || ch == '\r' {
			return false
		}
		if ch == '\\' {
			l.pos++
			if l.pos >= len(l.src) || l.src[l.pos] == '\n' || l.src[l.pos] == '\r' {
				return false
			}
			l.pos++
			continue
		}
		if ch == '[' {
			inClass = true
			l.pos++
			continue
		}
		if ch == ']' {
			inClass = false
			l.pos++
			continue
		}
		if ch == '/' && !inClass {
			l.pos++
			for l.pos < len(l.src) && ((l.src[l.pos] >= 'a' && l.src[l.pos] <= 'z') || (l.src[l.pos] >= 'A' && l.src[l.pos] <= 'Z')) {
				l.pos++
			}
			l.emit(tsTokRegex, l.src[start:l.pos], start, l.pos, startLine, l.line, 0)
			return true
		}
		l.pos++
	}
	return false
}

func (l *tsLexer) scanNumber() bool {
	start := l.pos
	startLine := l.line
	if l.src[l.pos] == '0' && l.pos+1 < len(l.src) && (l.src[l.pos+1] == 'x' || l.src[l.pos+1] == 'X' || l.src[l.pos+1] == 'b' || l.src[l.pos+1] == 'B' || l.src[l.pos+1] == 'o' || l.src[l.pos+1] == 'O') {
		l.pos += 2
		for l.pos < len(l.src) && (tsPyIsHexDigit(l.src[l.pos]) || l.src[l.pos] == '_') {
			l.pos++
		}
	} else {
		for l.pos < len(l.src) && ((l.src[l.pos] >= '0' && l.src[l.pos] <= '9') || l.src[l.pos] == '_') {
			l.pos++
		}
		if l.pos < len(l.src) && l.src[l.pos] == '.' {
			l.pos++
			for l.pos < len(l.src) && ((l.src[l.pos] >= '0' && l.src[l.pos] <= '9') || l.src[l.pos] == '_') {
				l.pos++
			}
		}
		if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
			l.pos++
			if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
				l.pos++
			}
			for l.pos < len(l.src) && ((l.src[l.pos] >= '0' && l.src[l.pos] <= '9') || l.src[l.pos] == '_') {
				l.pos++
			}
		}
	}
	if l.pos < len(l.src) && l.src[l.pos] == 'n' {
		l.pos++
	}
	l.emit(tsTokNumber, l.src[start:l.pos], start, l.pos, startLine, l.line, 0)
	return true
}

func (l *tsLexer) scanIdent() bool {
	start := l.pos
	startLine := l.line
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if isTSIdentPartByte(ch) {
			l.pos++
			continue
		}
		if ch >= 0x80 {
			r, sz := utf8.DecodeRuneInString(l.src[l.pos:])
			if r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$') {
				l.pos += sz
				continue
			}
		}
		break
	}
	l.emit(tsTokIdent, l.src[start:l.pos], start, l.pos, startLine, l.line, 0)
	return true
}

func (l *tsLexer) scanPunct() string {
	rem := l.src[l.pos:]
	for _, op := range []string{
		">>>=",
		"===", "!==", ">>>", "<<=", ">>=", "**=", "&&=", "||=", "??=", "...",
		"=>", "?.", "??", "&&", "||", "==", "!=", "<=", ">=", "++", "--",
		"<<", ">>", "**", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=",
	} {
		if strings.HasPrefix(rem, op) {
			l.pos += len(op)
			return op
		}
	}
	ch := l.src[l.pos : l.pos+1]
	l.pos++
	return ch
}

// tryScanJSXOpeningTag attempts to scan a JSX opening tag (<Tag ...> or <Tag .../> or <>).
// Returns (ok, consumed). If not a JSX tag (e.g. TS generic arrow <T,> or <T extends X>),
// it restores lexer state and returns (true, false).
func (l *tsLexer) tryScanJSXOpeningTag() (bool, bool) {
	savedPos := l.pos
	savedLine := l.line
	savedSawNL := l.sawNewline
	savedTokLen := len(l.tokens)
	savedCmtLen := len(l.comments)
	savedBrace := l.braceDepth
	savedParen := l.parenDepth
	savedBracket := l.bracketDepth
	savedModeLen := len(l.modeStack)
	savedCondLen := len(l.parenIsCond)
	savedExprLen := len(l.braceIsExpr)

	restore := func() {
		l.pos = savedPos
		l.line = savedLine
		l.sawNewline = savedSawNL
		l.tokens = l.tokens[:savedTokLen]
		l.comments = l.comments[:savedCmtLen]
		l.braceDepth = savedBrace
		l.parenDepth = savedParen
		l.bracketDepth = savedBracket
		l.modeStack = l.modeStack[:savedModeLen]
		l.parenIsCond = l.parenIsCond[:savedCondLen]
		l.braceIsExpr = l.braceIsExpr[:savedExprLen]
	}

	start := l.pos
	startLine := l.line
	l.pos++ // skip '<'

	// Fragment: <>
	if l.pos < len(l.src) && l.src[l.pos] == '>' {
		l.pos++
		l.modeStack = append(l.modeStack, tsLexMode{
			kind:    tsModeJSXElement,
			tagName: "",
		})
		return true, true
	}

	// Must start with identifier
	if l.pos >= len(l.src) || !isTSIdentStartByte(l.src[l.pos]) {
		restore()
		return true, false
	}
	nameStart := l.pos
	for l.pos < len(l.src) && (isTSIdentPartByte(l.src[l.pos]) || l.src[l.pos] == '-' || l.src[l.pos] == '.' || l.src[l.pos] == ':') {
		l.pos++
	}
	tagName := l.src[nameStart:l.pos]

	// Optional TS generic type argument on JSX tag: <List<Item> ...>
	if l.pos < len(l.src) && l.src[l.pos] == '<' {
		if !l.skipBalancedAngles() {
			restore()
			return true, false
		}
	}

	// Check for TS generic arrow function `<T,>` or `<T extends Foo>`
	if !l.skipWhitespaceAndComments() {
		restore()
		return true, false
	}
	if l.pos < len(l.src) && l.src[l.pos] == ',' {
		restore()
		return true, false
	}
	if strings.HasPrefix(l.src[l.pos:], "extends") {
		after := l.pos + len("extends")
		if after < len(l.src) && !isTSIdentPartByte(l.src[after]) {
			// Check if followed by '=' (an unusual JSX prop named extends="...") vs TS constraint.
			p := after
			for p < len(l.src) && (l.src[p] == ' ' || l.src[p] == '\t') {
				p++
			}
			if p >= len(l.src) || l.src[p] != '=' {
				restore()
				return true, false
			}
		}
	}

	// Scan attributes until '>' or '/>'
	for l.pos < len(l.src) {
		if !l.skipWhitespaceAndComments() {
			restore()
			return true, false
		}
		if l.pos >= len(l.src) {
			restore()
			return true, false
		}
		if l.src[l.pos] == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '>' {
			l.pos += 2
			l.emit(tsTokJSXClose, l.src[start:l.pos], start, l.pos, startLine, l.line, 0)
			return true, true
		}
		if l.src[l.pos] == '>' {
			l.pos++
			l.modeStack = append(l.modeStack, tsLexMode{
				kind:    tsModeJSXElement,
				tagName: tagName,
			})
			return true, true
		}
		// Spread attribute: {...props}
		if l.src[l.pos] == '{' {
			if !l.scanJSXBraceExpr() {
				restore()
				return true, false
			}
			continue
		}
		// Attribute name
		if !isTSIdentStartByte(l.src[l.pos]) {
			restore()
			return true, false
		}
		for l.pos < len(l.src) && (isTSIdentPartByte(l.src[l.pos]) || l.src[l.pos] == '-' || l.src[l.pos] == ':') {
			l.pos++
		}
		if !l.skipWhitespaceAndComments() {
			restore()
			return true, false
		}
		if l.pos < len(l.src) && l.src[l.pos] == '=' {
			l.pos++
			if !l.skipWhitespaceAndComments() {
				restore()
				return true, false
			}
			if l.pos >= len(l.src) {
				restore()
				return true, false
			}
			switch l.src[l.pos] {
			case '"', '\'':
				q := l.src[l.pos]
				l.pos++
				closed := false
				for l.pos < len(l.src) {
					if l.src[l.pos] == '\n' {
						l.line++
					}
					if l.src[l.pos] == q {
						l.pos++
						closed = true
						break
					}
					l.pos++
				}
				if !closed {
					restore()
					return true, false
				}
			case '{':
				if !l.scanJSXBraceExpr() {
					restore()
					return true, false
				}
			default:
				restore()
				return true, false
			}
		}
	}

	restore()
	return true, false
}

func (l *tsLexer) skipBalancedAngles() bool {
	if l.pos >= len(l.src) || l.src[l.pos] != '<' {
		return false
	}
	depth := 0
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == '\n' {
			l.line++
		} else if ch == '\'' || ch == '"' {
			q := ch
			l.pos++
			for l.pos < len(l.src) && l.src[l.pos] != q {
				if l.src[l.pos] == '\\' {
					l.pos++
				} else if l.src[l.pos] == '\n' {
					return false
				}
				l.pos++
			}
			if l.pos >= len(l.src) {
				return false
			}
		} else if ch == '<' {
			depth++
		} else if ch == '>' {
			// Ignore '=>' inside type params like <() => void>
			if l.pos > 0 && l.src[l.pos-1] == '=' {
				l.pos++
				continue
			}
			depth--
			if depth == 0 {
				l.pos++
				return true
			}
		}
		l.pos++
	}
	return false
}

// scanJSXBraceExpr lexes a balanced `{ ... }` JS expression inside a JSX attribute.
func (l *tsLexer) scanJSXBraceExpr() bool {
	if l.pos >= len(l.src) || l.src[l.pos] != '{' {
		return false
	}
	start := l.pos
	startLine := l.line
	l.emit(tsTokPunct, "{", start, start+1, startLine, startLine, 0)
	targetDepth := l.braceDepth
	l.braceDepth++
	l.pos++
	l.modeStack = append(l.modeStack, tsLexMode{
		kind:       tsModeJSXExpr,
		braceDepth: targetDepth,
	})
	targetModeLen := len(l.modeStack) - 1
	for l.pos < len(l.src) && len(l.modeStack) > targetModeLen {
		if len(l.modeStack) > 0 && l.modeStack[len(l.modeStack)-1].kind == tsModeJSXElement {
			if !l.scanJSXChild() {
				return false
			}
			continue
		}
		if !l.scanNextToken() {
			return false
		}
	}
	return len(l.modeStack) == targetModeLen && !l.failed
}

func (l *tsLexer) scanJSXChild() bool {
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == '{' {
			start := l.pos
			startLine := l.line
			l.emit(tsTokPunct, "{", start, start+1, startLine, startLine, 0)
			l.modeStack = append(l.modeStack, tsLexMode{
				kind:       tsModeJSXExpr,
				braceDepth: l.braceDepth,
			})
			l.braceDepth++
			l.pos++
			return true
		}
		if ch == '<' {
			// Closing tag: </Tag> or </>
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == '/' {
				start := l.pos
				startLine := l.line
				l.pos += 2
				for l.pos < len(l.src) && (l.src[l.pos] == ' ' || l.src[l.pos] == '\t' || l.src[l.pos] == '\n' || l.src[l.pos] == '\r') {
					if l.src[l.pos] == '\n' {
						l.line++
					}
					l.pos++
				}
				nameStart := l.pos
				for l.pos < len(l.src) && (isTSIdentPartByte(l.src[l.pos]) || l.src[l.pos] == '-' || l.src[l.pos] == '.' || l.src[l.pos] == ':') {
					l.pos++
				}
				closeName := l.src[nameStart:l.pos]
				for l.pos < len(l.src) && (l.src[l.pos] == ' ' || l.src[l.pos] == '\t' || l.src[l.pos] == '\n' || l.src[l.pos] == '\r') {
					if l.src[l.pos] == '\n' {
						l.line++
					}
					l.pos++
				}
				if l.pos >= len(l.src) || l.src[l.pos] != '>' {
					l.failed = true
					return false
				}
				l.pos++
				top := l.modeStack[len(l.modeStack)-1]
				if top.tagName != closeName {
					l.failed = true
					return false
				}
				l.modeStack = l.modeStack[:len(l.modeStack)-1]
				// Only emit JSXClose when returning to JS mode (not parent JSX children).
				if len(l.modeStack) == 0 || l.modeStack[len(l.modeStack)-1].kind != tsModeJSXElement {
					l.emit(tsTokJSXClose, l.src[start:l.pos], start, l.pos, startLine, l.line, 0)
				}
				return true
			}
			// Nested opening JSX tag
			ok, consumed := l.tryScanJSXOpeningTag()
			if !ok || !consumed {
				l.failed = true
				return false
			}
			return true
		}
		if ch == '\n' {
			l.line++
		}
		l.pos++
	}
	l.failed = true
	return false
}

func isTSIdentStartByte(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || ch == '$'
}

func isTSIdentPartByte(ch byte) bool {
	return isTSIdentStartByte(ch) || (ch >= '0' && ch <= '9')
}

func isTSIdentStartRune(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r != utf8.RuneError && (unicode.IsLetter(r) || r == '_' || r == '$')
}

func tsPyIsHexDigit(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
}

// ---------------------------------------------------------------------------
// TS/JS File Parsing
// ---------------------------------------------------------------------------

type tsNamedSpec struct {
	isType   bool
	imported string
	local    string
}

type tsImportKey struct {
	modulePath   string
	isSideEffect bool
	isTypeOnly   bool
	hasNamespace bool
	attributes   string
}

type tsImportStmt struct {
	key             tsImportKey
	raw             string
	leadingDoc      string
	trailingComment string
	hasInnerComment bool

	isSideEffect bool
	isTypeOnly   bool
	defaultName  string
	namespace    string
	named        []tsNamedSpec
	modulePath   string
	quoteChar    byte
	attributes   string
	hasSemi      bool
	multiline    bool
	indent       string
	start        int
	end          int
}

type tsDeclKind int

const (
	tsDeclGeneric tsDeclKind = iota
	tsDeclNamedExport
	tsDeclClass
	tsDeclInterface
)

type tsDecl struct {
	kind        tsDeclKind
	key         string
	symbols     []string
	src         string
	normSrc     string
	start       int
	end         int
	declKeyword string // "function", "class", "interface", "enum", "type", "const", "let", "var", "default"
	isOverload  bool   // true for ambient/overload function signatures without body
	// For barrel exports `export [type] { ... } [from '...']` that support specifier merging:
	isTypeOnly      bool
	namedSpecs      []tsNamedSpec
	fromModule      string
	quoteChar       byte
	attributes      string
	hasSemi         bool
	multiline       bool
	indent          string
	leadingDoc      string
	trailingComment string
	hasInnerComment bool
	// For class / interface container member merging:
	containerHeaderRaw  string
	containerHeaderNorm string
	openBraceOffset     int
	closeBraceOffset    int
	closeSuffix         string
	srcBytes            []byte
	isJSX               bool
}

type parsedTSFile struct {
	src            []byte
	header         []byte
	importStart    int
	importEnd      int
	importRaw      []byte
	imports        []tsImportStmt
	hasDupImpKeys  bool
	hasFloatImpCmt bool
	bodyOffset     int
	postImport     []byte
	decls          []tsDecl
	hasUnattached  bool
	hasDupDeclKeys bool
	defaultQuote   byte
	defaultSemi    bool
}

func mergeTSJS(filePath string, base, ours, theirs []byte) ([]byte, bool) {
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

	b, ok := parseTSFileForMerge(filePath, bSrc)
	if !ok {
		return nil, false
	}
	o, ok := parseTSFileForMerge(filePath, oSrc)
	if !ok {
		return nil, false
	}
	t, ok := parseTSFileForMerge(filePath, tSrc)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedImports, importsOK := mergeTSImports(b, o, t)
	if !importsOK {
		return nil, false
	}

	// Stage 1: If the non-import body merges cleanly at line level, combine the
	// structurally merged imports with the line-merged body.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if assembled, ok := assembleAndVerifyTS(filePath, mergedHeader, mergedImports, nil, mergedBody, false); ok {
			return tsPyRestoreLineEndings(assembled, useCRLF), true
		}
	}

	// Stage 2: Top-level declarations & barrel exports 3-way structural merge.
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

	mergedDecls, declsOK := mergeTSDecls(b.decls, o.decls, t.decls, isTSJSXExt(filePath))
	if !declsOK {
		return nil, false
	}

	sep := detectTSDeclSeparator(b)
	var bodyBuf bytes.Buffer
	for i, d := range mergedDecls {
		if i > 0 {
			if d.kind == tsDeclNamedExport && mergedDecls[i-1].kind == tsDeclNamedExport && !d.multiline && !mergedDecls[i-1].multiline && d.leadingDoc == "" {
				bodyBuf.WriteString(detectTSBarrelSeparator(b))
			} else {
				bodyBuf.WriteString(sep)
			}
		}
		bodyBuf.WriteString(strings.TrimRight(d.src, " \t\n"))
	}
	if bodyBuf.Len() > 0 {
		bodyBuf.WriteByte('\n')
	}

	assembled, ok := assembleAndVerifyTS(filePath, mergedHeader, mergedImports, mergedPostImport, bodyBuf.Bytes(), true)
	if !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func tsPyIsValidTextSource(b []byte) bool {
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	return utf8.Valid(b)
}

func tsPyNormalizeLineEndings(b []byte) ([]byte, bool) {
	if bytes.IndexByte(b, '\r') < 0 {
		return b, true
	}
	// Reject bare CR not followed by LF.
	for i := 0; i < len(b); i++ {
		if b[i] == '\r' && (i+1 >= len(b) || b[i+1] != '\n') {
			return nil, false
		}
	}
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), true
}

func tsPyRestoreLineEndings(b []byte, useCRLF bool) []byte {
	if !useCRLF {
		return b
	}
	return bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n"))
}

func parseTSFileForMerge(filePath string, src []byte) (*parsedTSFile, bool) {
	srcStr := string(src)
	isJSX := isTSJSXExt(filePath)
	tokens, comments, ok := lexTSJS(srcStr, isJSX)
	if !ok {
		return nil, false
	}

	res := &parsedTSFile{
		src:          src,
		defaultQuote: '\'',
		defaultSemi:  true,
	}

	// Detect quote and semicolon preferences from imports/exports.
	singleQuotes, doubleQuotes := 0, 0
	semis, noSemis := 0, 0

	// Step 1: Skip leading directive prologues ('use strict', "use client", "use server").
	idx := 0
	headerEnd := 0
	for idx < len(tokens) && tokens[idx].kind == tsTokString && tokens[idx].braceDepth == 0 {
		// Directive prologue only if standalone string literal followed by ';' or newline/EOF.
		nextIdx := idx + 1
		endOff := tokens[idx].end
		if nextIdx < len(tokens) && tokens[nextIdx].kind == tsTokPunct && tokens[nextIdx].val == ";" {
			endOff = tokens[nextIdx].end
			nextIdx++
		} else if nextIdx < len(tokens) && !tokens[nextIdx].precededByNewline {
			break
		}
		headerEnd = tsExtendToLineEndBytes(src, endOff)
		idx = nextIdx
	}

	// Step 2: Parse contiguous top-level import declarations.
	seenNonImport := false
	firstImportStart := -1
	lastImportEnd := headerEnd
	seenImpKeys := map[tsImportKey]struct{}{}
	seenDeclKeys := map[string]struct{}{}
	firstNonImportStart := len(src)

	for idx < len(tokens) {
		tok := tokens[idx]
		if tok.kind == tsTokPunct && tok.val == ";" {
			// Empty statement at top level
			idx++
			continue
		}

		// Detect top-level `import` declaration (not `import(...)` or `import.meta`).
		if tok.kind == tsTokIdent && tok.val == "import" && !tsIsDynamicOrMetaImport(tokens, idx) {
			if seenNonImport {
				// Interleaved import after code; fail safe.
				return nil, false
			}
			imp, nextIdx, ok := parseTSImportDecl(src, tokens, comments, idx)
			if !ok {
				return nil, false
			}
			if imp.quoteChar == '\'' {
				singleQuotes++
			} else if imp.quoteChar == '"' {
				doubleQuotes++
			}
			if imp.hasSemi {
				semis++
			} else {
				noSemis++
			}
			if firstImportStart < 0 {
				firstImportStart = imp.start
			}
			lastImportEnd = imp.end
			if _, dup := seenImpKeys[imp.key]; dup {
				res.hasDupImpKeys = true
			}
			seenImpKeys[imp.key] = struct{}{}
			res.imports = append(res.imports, imp)
			idx = nextIdx
			continue
		}

		seenNonImport = true
		decl, nextIdx, recognized, ok := parseTSTopLevelItem(src, tokens, comments, idx, isJSX)
		if !ok {
			return nil, false
		}
		if !recognized || (nextIdx < len(tokens) && !tokens[nextIdx].precededByNewline) {
			res.hasUnattached = true
			if nextIdx > idx && tokens[idx].start < firstNonImportStart {
				firstNonImportStart = tokens[idx].start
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

	if doubleQuotes > singleQuotes {
		res.defaultQuote = '"'
	}
	if noSemis > semis {
		res.defaultSemi = false
	}

	if firstImportStart >= 0 {
		res.header = src[:firstImportStart]
		res.importStart = firstImportStart
		res.importEnd = lastImportEnd
		res.importRaw = src[firstImportStart:lastImportEnd]
		res.bodyOffset = lastImportEnd

		// Check for floating comments between imports (not covered by any import span).
		for _, c := range comments {
			if c.start < res.importStart || c.start >= res.importEnd {
				continue
			}
			covered := false
			for _, imp := range res.imports {
				if c.start >= imp.start && c.start < imp.end {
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
		// No imports: everything before the first declaration (excluding attached leading doc) is header.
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

	// Check for unattached floating comments between or after non-import declarations.
	if !res.hasUnattached && len(res.decls) > 0 {
		for _, c := range comments {
			if c.start < firstNonImportStart {
				continue
			}
			covered := false
			for _, d := range res.decls {
				if c.start >= d.start && c.start < d.end {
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

func tsIsDynamicOrMetaImport(tokens []tsToken, idx int) bool {
	if idx+1 >= len(tokens) {
		return false
	}
	next := tokens[idx+1]
	return next.kind == tsTokPunct && (next.val == "(" || next.val == ".")
}

func parseTSImportDecl(src []byte, tokens []tsToken, comments []tsComment, startIdx int) (tsImportStmt, int, bool) {
	i := startIdx + 1 // skip 'import'
	if i >= len(tokens) {
		return tsImportStmt{}, 0, false
	}

	var imp tsImportStmt
	imp.indent = "  "

	// Side-effect import: `import 'mod';`
	if tokens[i].kind == tsTokString {
		modPath, ok := unquoteTSString(tokens[i].val)
		if !ok {
			return tsImportStmt{}, 0, false
		}
		imp.isSideEffect = true
		imp.modulePath = modPath
		imp.quoteChar = tokens[i].quote
		i++
	} else {
		// Check `import type ...` (where `type` is NOT followed by `from` or `,` or `=`).
		if tokens[i].kind == tsTokIdent && tokens[i].val == "type" && i+1 < len(tokens) {
			next := tokens[i+1]
			if !(next.kind == tsTokIdent && next.val == "from") && !(next.kind == tsTokPunct && (next.val == "," || next.val == "=")) {
				imp.isTypeOnly = true
				i++
			}
		}

		// Reject CommonJS `import x = require(...)` or `import x = Ns.Y` so we fail safe.
		if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "=" {
			return tsImportStmt{}, 0, false
		}

		// Optional default import
		if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val != "from" {
			imp.defaultName = tokens[i].val
			i++
			if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
				i++
			}
		}

		// Optional namespace `* as ns` or named `{ ... }`
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "*" {
			i++
			if i+1 >= len(tokens) || tokens[i].kind != tsTokIdent || tokens[i].val != "as" || tokens[i+1].kind != tsTokIdent {
				return tsImportStmt{}, 0, false
			}
			imp.namespace = tokens[i+1].val
			i += 2
		} else if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "{" {
			openLine := tokens[i].line
			specs, nextIdx, indent, ok := parseTSNamedSpecifierList(src, tokens, i)
			if !ok {
				return tsImportStmt{}, 0, false
			}
			closeLine := tokens[nextIdx-1].endLine
			imp.named = specs
			imp.multiline = closeLine > openLine
			if indent != "" {
				imp.indent = indent
			}
			i = nextIdx
		}

		if imp.defaultName == "" && imp.namespace == "" && imp.named == nil {
			return tsImportStmt{}, 0, false
		}

		// Expect `from 'module'`
		if i+1 >= len(tokens) || tokens[i].kind != tsTokIdent || tokens[i].val != "from" || tokens[i+1].kind != tsTokString {
			return tsImportStmt{}, 0, false
		}
		modPath, ok := unquoteTSString(tokens[i+1].val)
		if !ok {
			return tsImportStmt{}, 0, false
		}
		imp.modulePath = modPath
		imp.quoteChar = tokens[i+1].quote
		i += 2
	}

	// Optional import attributes: `with { ... }` or `assert { ... }`
	if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && (tokens[i].val == "with" || tokens[i].val == "assert") &&
		tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "{" {
		attrStart := tokens[i].start
		closeIdx, ok := tsFindMatchingBrace(tokens, i+1)
		if !ok {
			return tsImportStmt{}, 0, false
		}
		imp.attributes = strings.TrimSpace(string(src[attrStart:tokens[closeIdx].end]))
		i = closeIdx + 1
	}

	// Optional semicolon
	lastTokIdx := i - 1
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ";" {
		imp.hasSemi = true
		lastTokIdx = i
		i++
	}
	if i < len(tokens) && !tokens[i].precededByNewline {
		// Multiple statements or unexpected tokens on the same line; fail safe.
		return tsImportStmt{}, 0, false
	}

	tokStart := tokens[startIdx].start
	tokEnd := tokens[lastTokIdx].end
	leadStart, leadDoc := tsFindAttachedLeadingComments(src, comments, tokens, startIdx)
	trailEnd, trailCmt := tsFindTrailingLineComment(src, comments, tokEnd)

	// Detect any comments INSIDE the import statement (between tokStart and tokEnd).
	for _, c := range comments {
		if c.start > tokStart && c.start < tokEnd {
			imp.hasInnerComment = true
			break
		}
	}

	imp.leadingDoc = leadDoc
	imp.trailingComment = trailCmt
	imp.start = leadStart
	imp.end = tsExtendToLineEndBytes(src, trailEnd)
	imp.raw = strings.TrimRight(string(src[imp.start:imp.end]), "\n")
	imp.key = tsImportKey{
		modulePath:   imp.modulePath,
		isSideEffect: imp.isSideEffect,
		isTypeOnly:   imp.isTypeOnly,
		hasNamespace: imp.namespace != "" && imp.defaultName == "",
		attributes:   imp.attributes,
	}

	return imp, i, true
}

func parseTSNamedSpecifierList(src []byte, tokens []tsToken, openBraceIdx int) ([]tsNamedSpec, int, string, bool) {
	if openBraceIdx >= len(tokens) || tokens[openBraceIdx].kind != tsTokPunct || tokens[openBraceIdx].val != "{" {
		return nil, 0, "", false
	}
	i := openBraceIdx + 1
	specs := make([]tsNamedSpec, 0)
	indent := ""

	for i < len(tokens) {
		if tokens[i].kind == tsTokPunct && tokens[i].val == "}" {
			return specs, i + 1, indent, true
		}
		if indent == "" && tokens[i].line > tokens[openBraceIdx].line {
			indent = tsPyLeadingIndentAtOffset(src, tokens[i].start)
		}

		isType := false
		if tokens[i].kind == tsTokIdent && tokens[i].val == "type" && i+1 < len(tokens) {
			next := tokens[i+1]
			if next.kind == tsTokIdent || next.kind == tsTokString {
				if next.val != "as" || (i+2 < len(tokens) && tokens[i+2].kind == tsTokIdent && tokens[i+2].val == "as") {
					isType = true
					i++
				}
			}
		}

		if i >= len(tokens) || (tokens[i].kind != tsTokIdent && tokens[i].kind != tsTokString) {
			return nil, 0, "", false
		}
		imported := tokens[i].val
		local := imported
		i++

		if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "as" {
			i++
			if i >= len(tokens) || (tokens[i].kind != tsTokIdent && tokens[i].kind != tsTokString) {
				return nil, 0, "", false
			}
			local = tokens[i].val
			i++
		}

		specs = append(specs, tsNamedSpec{
			isType:   isType,
			imported: imported,
			local:    local,
		})

		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
			i++
			continue
		}
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "}" {
			return specs, i + 1, indent, true
		}
		return nil, 0, "", false
	}
	return nil, 0, "", false
}

func parseTSTopLevelItem(src []byte, tokens []tsToken, comments []tsComment, startIdx int, isJSX bool) (tsDecl, int, bool, bool) {
	i := startIdx

	// Consume leading decorators (`@Foo`, `@Bar(...)`) attached to a class declaration.
	hasDecorators := false
	for i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "@" {
		hasDecorators = true
		i++
		if i >= len(tokens) || tokens[i].kind != tsTokIdent {
			return tsDecl{}, 0, false, false
		}
		i++
		for i+1 < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "." && tokens[i+1].kind == tsTokIdent {
			i += 2
		}
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "(" {
			closeIdx, ok := tsFindMatchingDelim(tokens, i, "(", ")")
			if !ok {
				return tsDecl{}, 0, false, false
			}
			i = closeIdx + 1
		}
	}

	isExport := false
	isDefault := false
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "export" {
		isExport = true
		i++
		if i >= len(tokens) {
			return tsDecl{}, 0, false, false
		}
		if tokens[i].kind == tsTokIdent && tokens[i].val == "default" {
			isDefault = true
			i++
		}
	}

	if isExport && !isDefault && !hasDecorators && i < len(tokens) {
		// Check barrel exports: `export [type] { ... } [from '...']` and `export [type] * [as ns] from '...'`
		j := i
		isTypeOnly := false
		if tokens[j].kind == tsTokIdent && tokens[j].val == "type" && j+1 < len(tokens) &&
			tokens[j+1].kind == tsTokPunct && (tokens[j+1].val == "{" || tokens[j+1].val == "*") {
			isTypeOnly = true
			j++
		}
		if tokens[j].kind == tsTokPunct && tokens[j].val == "{" {
			return parseTSBarrelNamedExport(src, tokens, comments, startIdx, j, isTypeOnly)
		}
		if tokens[j].kind == tsTokPunct && tokens[j].val == "*" {
			return parseTSBarrelStarExport(src, tokens, comments, startIdx, j, isTypeOnly)
		}
	}

	isDeclare := false
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "declare" {
		isDeclare = true
		i++
	}

	if i >= len(tokens) {
		return tsDecl{}, 0, false, false
	}

	// `export default <expr>` when not function/class
	if isDefault {
		tok := tokens[i]
		isFunc := (tok.kind == tsTokIdent && tok.val == "function") ||
			(tok.kind == tsTokIdent && tok.val == "async" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "function" && !tokens[i+1].precededByNewline)
		isClass := (tok.kind == tsTokIdent && tok.val == "class") ||
			(tok.kind == tsTokIdent && tok.val == "abstract" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "class")
		if !isFunc && !isClass {
			endIdx := scanTSStatementEnd(tokens, i)
			decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "export:default", []string{"export:default"})
			decl.declKeyword = "default"
			return decl, endIdx + 1, true, true
		}
	}

	// `[async] function [*] [Name](...) { ... }`
	if (tokens[i].kind == tsTokIdent && tokens[i].val == "function") ||
		(tokens[i].kind == tsTokIdent && tokens[i].val == "async" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "function" && !tokens[i+1].precededByNewline) {
		if hasDecorators {
			return tsDecl{}, 0, false, false
		}
		if tokens[i].val == "async" {
			i++
		}
		i++ // skip 'function'
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "*" {
			i++
		}
		name := ""
		if i < len(tokens) && tokens[i].kind == tsTokIdent {
			name = tokens[i].val
			i++
		}
		if name == "" && !isDefault {
			return tsDecl{}, 0, false, false
		}
		endIdx, ok := scanTSBlockOrAmbientDeclEnd(tokens, i)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		hasBody := tokens[endIdx].kind == tsTokPunct && tokens[endIdx].val == "}"
		if !hasBody && tokens[endIdx].kind == tsTokPunct && tokens[endIdx].val == ";" && endIdx > i &&
			tokens[endIdx-1].kind == tsTokPunct && tokens[endIdx-1].val == "}" {
			hasBody = true
		}
		key := "func:" + name
		var syms []string
		if name != "" {
			syms = append(syms, "value:"+name)
		}
		if isDefault {
			if name == "" {
				key = "export:default"
			}
			syms = append(syms, "export:default")
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
		decl.declKeyword = "function"
		decl.isOverload = !hasBody || isDeclare
		return decl, endIdx + 1, true, true
	}

	// `[abstract] class [Name] ... { ... }`
	if (tokens[i].kind == tsTokIdent && tokens[i].val == "class") ||
		(tokens[i].kind == tsTokIdent && tokens[i].val == "abstract" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "class") {
		if tokens[i].val == "abstract" {
			i++
		}
		i++ // skip 'class'
		name := ""
		if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val != "extends" && tokens[i].val != "implements" {
			name = tokens[i].val
			i++
		}
		if name == "" && !isDefault {
			return tsDecl{}, 0, false, false
		}
		openBraceIdx, closeBraceIdx, endIdx, ok := scanTSBlockDeclSpan(tokens, i)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		key := "class:" + name
		var syms []string
		if name != "" {
			syms = append(syms, "value:"+name, "type:"+name)
		}
		if isDefault {
			if name == "" {
				key = "export:default"
			}
			syms = append(syms, "export:default")
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
		decl.kind = tsDeclClass
		decl.declKeyword = "class"
		decl.containerHeaderRaw = strings.TrimRight(string(src[decl.start:tokens[openBraceIdx].start]), " \t\r\n")
		decl.containerHeaderNorm = strings.TrimSpace(decl.containerHeaderRaw)
		decl.openBraceOffset = tokens[openBraceIdx].start
		decl.closeBraceOffset = tokens[closeBraceIdx].start
		decl.closeSuffix = strings.TrimRight(string(src[tokens[closeBraceIdx].end:decl.end]), " \t\r\n")
		decl.srcBytes = src
		decl.indent = tsPyLeadingIndentAtOffset(src, tokens[startIdx].start)
		decl.isJSX = isJSX
		return decl, endIdx + 1, true, true
	}

	if hasDecorators {
		// Decorators on non-class top-level item; fail safe for Stage 2.
		endIdx := scanTSStatementEnd(tokens, i)
		return tsDecl{}, endIdx + 1, false, true
	}

	// `interface Name ... { ... }`
	if tokens[i].kind == tsTokIdent && tokens[i].val == "interface" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent {
		name := tokens[i+1].val
		openBraceIdx, closeBraceIdx, endIdx, ok := scanTSBlockDeclSpan(tokens, i+2)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "type:"+name, []string{"type:" + name})
		decl.kind = tsDeclInterface
		decl.declKeyword = "interface"
		decl.containerHeaderRaw = strings.TrimRight(string(src[decl.start:tokens[openBraceIdx].start]), " \t\r\n")
		decl.containerHeaderNorm = strings.TrimSpace(decl.containerHeaderRaw)
		decl.openBraceOffset = tokens[openBraceIdx].start
		decl.closeBraceOffset = tokens[closeBraceIdx].start
		decl.closeSuffix = strings.TrimRight(string(src[tokens[closeBraceIdx].end:decl.end]), " \t\r\n")
		decl.srcBytes = src
		decl.indent = tsPyLeadingIndentAtOffset(src, tokens[startIdx].start)
		decl.isJSX = isJSX
		return decl, endIdx + 1, true, true
	}

	// `[const] enum Name { ... }`
	if (tokens[i].kind == tsTokIdent && tokens[i].val == "enum") ||
		(tokens[i].kind == tsTokIdent && tokens[i].val == "const" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "enum") {
		if tokens[i].val == "const" {
			i++
		}
		i++ // skip 'enum'
		if i >= len(tokens) || tokens[i].kind != tsTokIdent {
			return tsDecl{}, 0, false, false
		}
		name := tokens[i].val
		endIdx, ok := scanTSBlockDeclEnd(tokens, i+1)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "enum:"+name, []string{"value:" + name, "type:" + name})
		decl.declKeyword = "enum"
		return decl, endIdx + 1, true, true
	}

	// `type Name [<T>] = ...`
	if tokens[i].kind == tsTokIdent && tokens[i].val == "type" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent {
		name := tokens[i+1].val
		endIdx := scanTSStatementEnd(tokens, i+2)
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "type:"+name, []string{"type:" + name})
		decl.declKeyword = "type"
		return decl, endIdx + 1, true, true
	}

	// `const` / `let` / `var`
	if tokens[i].kind == tsTokIdent && (tokens[i].val == "const" || tokens[i].val == "let" || tokens[i].val == "var") {
		varKw := tokens[i].val
		endIdx := scanTSStatementEnd(tokens, i+1)
		names := extractTSVarBindingNames(tokens[i+1 : endIdx+1])
		if len(names) == 0 {
			return tsDecl{}, endIdx + 1, false, true
		}
		syms := make([]string, 0, len(names))
		for _, n := range names {
			syms = append(syms, "value:"+n)
		}
		key := syms[0]
		if len(syms) > 1 {
			sorted := append([]string(nil), syms...)
			sort.Strings(sorted)
			key = "vars:" + strings.Join(sorted, ",")
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
		decl.declKeyword = varKw
		return decl, endIdx + 1, true, true
	}

	// Unrecognized top-level statement (e.g. function call, if/for/while, etc.)
	endIdx := scanTSStatementEnd(tokens, startIdx)
	return tsDecl{}, endIdx + 1, false, true
}

func parseTSBarrelNamedExport(src []byte, tokens []tsToken, comments []tsComment, startIdx, braceIdx int, isTypeOnly bool) (tsDecl, int, bool, bool) {
	openLine := tokens[braceIdx].line
	specs, nextIdx, indent, ok := parseTSNamedSpecifierList(src, tokens, braceIdx)
	if !ok {
		return tsDecl{}, 0, false, false
	}
	closeLine := tokens[nextIdx-1].endLine
	multiline := closeLine > openLine
	if indent == "" {
		indent = "  "
	}

	i := nextIdx
	fromMod := ""
	quoteChar := byte('\'')
	attributes := ""
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "from" {
		if i+1 >= len(tokens) || tokens[i+1].kind != tsTokString {
			return tsDecl{}, 0, false, false
		}
		m, ok := unquoteTSString(tokens[i+1].val)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		fromMod = m
		quoteChar = tokens[i+1].quote
		i += 2
		if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && (tokens[i].val == "with" || tokens[i].val == "assert") &&
			tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "{" {
			attrStart := tokens[i].start
			closeAttr, ok := tsFindMatchingBrace(tokens, i+1)
			if !ok {
				return tsDecl{}, 0, false, false
			}
			attributes = strings.TrimSpace(string(src[attrStart:tokens[closeAttr].end]))
			i = closeAttr + 1
		}
	}

	hasSemi := false
	endIdx := i - 1
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ";" {
		hasSemi = true
		endIdx = i
		i++
	} else if i < len(tokens) && !tokens[i].precededByNewline {
		return tsDecl{}, 0, false, false
	}

	var syms []string
	for _, sp := range specs {
		if isTypeOnly || sp.isType {
			syms = append(syms, "export-type:"+sp.local)
		} else {
			syms = append(syms, "export:"+sp.local)
		}
	}

	kindTag := "val"
	if isTypeOnly {
		kindTag = "type"
	}
	key := "reexport:" + kindTag + ":" + fromMod
	if attributes != "" {
		key += ":" + attributes
	}
	if fromMod == "" {
		key = "local-export:" + kindTag
	}

	decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
	decl.kind = tsDeclNamedExport
	decl.isTypeOnly = isTypeOnly
	decl.namedSpecs = specs
	decl.fromModule = fromMod
	decl.quoteChar = quoteChar
	decl.attributes = attributes
	decl.hasSemi = hasSemi
	decl.multiline = multiline
	decl.indent = indent

	tokStart := tokens[startIdx].start
	tokEnd := tokens[endIdx].end
	_, decl.leadingDoc = tsFindAttachedLeadingComments(src, comments, tokens, startIdx)
	_, decl.trailingComment = tsFindTrailingLineComment(src, comments, tokEnd)
	for _, c := range comments {
		if c.start > tokStart && c.start < tokEnd {
			decl.hasInnerComment = true
			break
		}
	}
	return decl, i, true, true
}

func parseTSBarrelStarExport(src []byte, tokens []tsToken, comments []tsComment, startIdx, starIdx int, isTypeOnly bool) (tsDecl, int, bool, bool) {
	i := starIdx + 1
	alias := ""
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "as" {
		i++
		if i >= len(tokens) || tokens[i].kind != tsTokIdent {
			return tsDecl{}, 0, false, false
		}
		alias = tokens[i].val
		i++
	}
	if i+1 >= len(tokens) || tokens[i].kind != tsTokIdent || tokens[i].val != "from" || tokens[i+1].kind != tsTokString {
		return tsDecl{}, 0, false, false
	}
	fromMod, ok := unquoteTSString(tokens[i+1].val)
	if !ok {
		return tsDecl{}, 0, false, false
	}
	i += 2
	if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && (tokens[i].val == "with" || tokens[i].val == "assert") &&
		tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "{" {
		closeAttr, ok := tsFindMatchingBrace(tokens, i+1)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		i = closeAttr + 1
	}
	endIdx := i - 1
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ";" {
		endIdx = i
		i++
	} else if i < len(tokens) && !tokens[i].precededByNewline {
		return tsDecl{}, 0, false, false
	}

	kindTag := "val"
	if isTypeOnly {
		kindTag = "type"
	}
	key := "reexport-star:" + kindTag + ":" + fromMod
	var syms []string
	if alias != "" {
		key += ":as:" + alias
		if isTypeOnly {
			syms = []string{"export-type:" + alias}
		} else {
			syms = []string{"export:" + alias}
		}
	} else {
		syms = []string{key}
	}
	return buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms), i, true, true
}

func buildTSDecl(src []byte, tokens []tsToken, comments []tsComment, startIdx, endIdx int, key string, syms []string) tsDecl {
	leadStart, leadDoc := tsFindAttachedLeadingComments(src, comments, tokens, startIdx)
	trailEnd, _ := tsFindTrailingLineComment(src, comments, tokens[endIdx].end)
	endOff := tsExtendToLineEndBytes(src, trailEnd)
	raw := strings.TrimRight(string(src[leadStart:endOff]), "\n")
	return tsDecl{
		kind:       tsDeclGeneric,
		key:        key,
		symbols:    syms,
		src:        raw,
		normSrc:    strings.TrimSpace(raw),
		start:      leadStart,
		end:        endOff,
		leadingDoc: leadDoc,
	}
}

func tsFindMatchingBrace(tokens []tsToken, openIdx int) (int, bool) {
	return tsFindMatchingDelim(tokens, openIdx, "{", "}")
}

func tsFindMatchingDelim(tokens []tsToken, openIdx int, openVal, closeVal string) (int, bool) {
	if openIdx >= len(tokens) || tokens[openIdx].kind != tsTokPunct || tokens[openIdx].val != openVal {
		return 0, false
	}
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		if tokens[i].kind == tsTokPunct {
			if tokens[i].val == openVal {
				depth++
			} else if tokens[i].val == closeVal {
				depth--
				if depth == 0 {
					return i, true
				}
			}
		}
	}
	return 0, false
}

func skipTSTypeAngleGroup(tokens []tsToken, openIdx int) (int, bool) {
	if openIdx >= len(tokens) || tokens[openIdx].kind != tsTokPunct || tokens[openIdx].val != "<" {
		return 0, false
	}
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 && t.kind == tsTokPunct {
			if t.val == ";" {
				return 0, false
			}
			if t.val == "<" {
				depth++
			} else if t.val == ">" {
				depth--
				if depth == 0 {
					return i, true
				}
			}
		}
	}
	return 0, false
}

func scanTSBlockDeclEnd(tokens []tsToken, startIdx int) (int, bool) {
	_, _, endIdx, ok := scanTSBlockDeclSpan(tokens, startIdx)
	return endIdx, ok
}

func scanTSBlockDeclSpan(tokens []tsToken, startIdx int) (openBraceIdx, closeBraceIdx, endIdx int, ok bool) {
	for i := startIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 && t.kind == tsTokPunct {
			if t.val == "<" {
				if closeAngle, ok := skipTSTypeAngleGroup(tokens, i); ok {
					i = closeAngle
					continue
				}
			}
			if t.val == "{" {
				closeIdx, ok := tsFindMatchingBrace(tokens, i)
				if !ok {
					return 0, 0, 0, false
				}
				if closeIdx+1 < len(tokens) && tokens[closeIdx+1].kind == tsTokPunct && tokens[closeIdx+1].val == ";" && !tokens[closeIdx+1].precededByNewline {
					return i, closeIdx, closeIdx + 1, true
				}
				return i, closeIdx, closeIdx, true
			}
		}
	}
	return 0, 0, 0, false
}

func scanTSBlockOrAmbientDeclEnd(tokens []tsToken, startIdx int) (int, bool) {
	i := startIdx
	// Skip optional generic type parameters `<T extends { ... }>`.
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "<" {
		if closeAngle, ok := skipTSTypeAngleGroup(tokens, i); ok {
			i = closeAngle + 1
		}
	}
	// Skip parameter list `(...)`.
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "(" {
		closeParen, ok := tsFindMatchingDelim(tokens, i, "(", ")")
		if !ok {
			return 0, false
		}
		i = closeParen + 1
	}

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
				// Inside a return type annotation, `{ ... }` preceded by a type
				// continuation token (e.g. `: { a: number }`, `| { b: string }`,
				// `=> { c: boolean }`) is an object type literal, not the function body.
				if inReturnType && i > startIdx && isTSTypeBracePrefix(tokens[i-1]) {
					closeTypeBrace, ok := tsFindMatchingBrace(tokens, i)
					if !ok {
						return 0, false
					}
					i = closeTypeBrace
					continue
				}
				closeIdx, ok := tsFindMatchingBrace(tokens, i)
				if !ok {
					return 0, false
				}
				if closeIdx+1 < len(tokens) && tokens[closeIdx+1].kind == tsTokPunct && tokens[closeIdx+1].val == ";" && !tokens[closeIdx+1].precededByNewline {
					return closeIdx + 1, true
				}
				return closeIdx, true
			}
			if t.kind == tsTokPunct && t.val == ";" {
				return i, true
			}
			if i > startIdx && t.precededByNewline && isTSDeclStartToken(tokens, i) {
				return i - 1, true
			}
		}
	}
	return len(tokens) - 1, true
}

func isTSTypeBracePrefix(prev tsToken) bool {
	if prev.kind == tsTokPunct {
		switch prev.val {
		case ":", "|", "&", "=>", "?", "(", "[", ",", "<":
			return true
		}
		return false
	}
	if prev.kind == tsTokIdent {
		switch prev.val {
		case "extends", "is", "asserts", "readonly", "keyof", "typeof", "infer":
			return true
		}
	}
	return false
}

func scanTSStatementEnd(tokens []tsToken, startIdx int) int {
	for i := startIdx; i < len(tokens); i++ {
		tok := tokens[i]
		// Check depth AFTER this token (for '{', '(', '[', and template heads/middles,
		// depth increases after tok; for '}', ')', ']', depth is already decremented).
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
		if tok.kind == tsTokPunct && tok.val == ";" {
			return i
		}
		if i+1 >= len(tokens) {
			return i
		}
		next := tokens[i+1]
		if !next.precededByNewline {
			continue
		}
		// ASI check at newline when depth == 0.
		if isTSDeclStartToken(tokens, i+1) && !isTSTrailContinuation(tok) {
			return i
		}
		if !isTSTrailContinuation(tok) && !isTSLeadContinuation(next) {
			return i
		}
	}
	return len(tokens) - 1
}

func isTSDeclStartToken(tokens []tsToken, idx int) bool {
	if idx >= len(tokens) {
		return false
	}
	tok := tokens[idx]
	if tok.kind == tsTokPunct && tok.val == "@" {
		return true
	}
	if tok.kind != tsTokIdent {
		return false
	}
	switch tok.val {
	case "export", "import", "function", "class", "interface", "enum", "const", "let", "var", "declare", "abstract":
		return true
	case "async":
		return idx+1 < len(tokens) && tokens[idx+1].kind == tsTokIdent && tokens[idx+1].val == "function" && !tokens[idx+1].precededByNewline
	case "type":
		return idx+1 < len(tokens) && tokens[idx+1].kind == tsTokIdent && !tokens[idx+1].precededByNewline
	}
	return false
}

func isTSTrailContinuation(tok tsToken) bool {
	if tok.kind == tsTokPunct {
		switch tok.val {
		case "=", ",", ".", "?.", ":", "?", "+", "-", "*", "/", "%", "**",
			"&", "&&", "|", "||", "??", "^", "!", "~", "<<", ">>", ">>>",
			"<", "<=", ">", ">=", "==", "===", "!=", "!==", "=>",
			"+=", "-=", "*=", "/=", "%=", "**=", "&=", "|=", "^=", "&&=", "||=", "??=",
			"<<=", ">>=", ">>>=":
			return true
		}
		return false
	}
	if tok.kind == tsTokIdent {
		switch tok.val {
		case "extends", "implements", "in", "instanceof", "of", "as", "satisfies",
			"is", "keyof", "typeof", "readonly", "infer", "new", "await", "yield",
			"return", "throw", "from", "with", "assert", "const", "let", "var",
			"export", "default", "async":
			return true
		}
	}
	return false
}

func isTSLeadContinuation(tok tsToken) bool {
	if tok.kind == tsTokPunct {
		switch tok.val {
		case ".", "?.", "?", ":", "&&", "||", "??", "|", "&", "=>", ",",
			"+", "-", "*", "/", "%", "**", "==", "===", "!=", "!==",
			"<=", ">=", "<<", ">>", ">>>":
			return true
		}
		return false
	}
	if tok.kind == tsTokIdent {
		switch tok.val {
		case "as", "satisfies", "extends", "instanceof", "in", "from", "with", "assert":
			return true
		}
	}
	return false
}

// extractTSVarBindingNames extracts top-level bound identifier names from the
// tokens following `const`/`let`/`var` in a variable declaration.
func extractTSVarBindingNames(tokens []tsToken) []string {
	var names []string
	i := 0
	for i < len(tokens) {
		extracted, nextIdx, ok := parseTSBindingPattern(tokens, i)
		if !ok || len(extracted) == 0 {
			return nil
		}
		names = append(names, extracted...)
		i = nextIdx
		seenEq := false
		// Skip optional type annotation `: ...` and initializer `= ...` until top-level `,` or `;`
		for i < len(tokens) {
			t := tokens[i]
			if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 {
				if t.kind == tsTokPunct && t.val == "=" {
					seenEq = true
					i++
					continue
				}
				if t.kind == tsTokPunct && t.val == "<" {
					if closeIdx, ok := matchTSGenericAngleGroup(tokens, i, !seenEq); ok {
						i = closeIdx + 1
						continue
					}
				}
				if t.kind == tsTokPunct && t.val == "," {
					i++
					break
				}
				if t.kind == tsTokPunct && t.val == ";" {
					return names
				}
			}
			i++
		}
	}
	return names
}

// matchTSGenericAngleGroup checks whether a `<` at openIdx begins a TypeScript
// generic type parameter or type argument list (e.g. `<T,>`, `<T extends X>`,
// `Map<string, number>`) and returns the index of the matching `>`.
func matchTSGenericAngleGroup(tokens []tsToken, openIdx int, inTypeAnnotation bool) (int, bool) {
	if openIdx >= len(tokens) || tokens[openIdx].kind != tsTokPunct || tokens[openIdx].val != "<" {
		return 0, false
	}
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 && t.kind == tsTokPunct {
			if t.val == ";" {
				return 0, false
			}
			if t.val == "<" {
				depth++
			} else if t.val == ">" {
				depth--
				if depth == 0 {
					if inTypeAnnotation {
						return i, true
					}
					// In an initializer expression, require a generic-following token
					// such as `(` (generic arrow or generic call), `;`, `,`, `)`, `}`, `.`, or EOF.
					if i+1 >= len(tokens) {
						return i, true
					}
					next := tokens[i+1]
					if next.kind == tsTokPunct && (next.val == "(" || next.val == ";" || next.val == "," || next.val == ")" || next.val == "}" || next.val == "." || next.val == "?.") {
						return i, true
					}
					return 0, false
				}
			}
		}
	}
	return 0, false
}

func parseTSBindingPattern(tokens []tsToken, idx int) ([]string, int, bool) {
	if idx >= len(tokens) {
		return nil, 0, false
	}
	tok := tokens[idx]
	if tok.kind == tsTokIdent {
		return []string{tok.val}, idx + 1, true
	}
	if tok.kind == tsTokPunct && tok.val == "{" {
		closeIdx, ok := tsFindMatchingBrace(tokens, idx)
		if !ok {
			return nil, 0, false
		}
		names := parseTSObjectBindingNames(tokens[idx+1 : closeIdx])
		return names, closeIdx + 1, len(names) > 0
	}
	if tok.kind == tsTokPunct && tok.val == "[" {
		closeIdx, ok := tsFindMatchingDelim(tokens, idx, "[", "]")
		if !ok {
			return nil, 0, false
		}
		names := parseTSArrayBindingNames(tokens[idx+1 : closeIdx])
		return names, closeIdx + 1, len(names) > 0
	}
	return nil, 0, false
}

func parseTSObjectBindingNames(tokens []tsToken) []string {
	var names []string
	i := 0
	for i < len(tokens) {
		if tokens[i].kind == tsTokPunct && tokens[i].val == "..." {
			i++
			if i < len(tokens) && tokens[i].kind == tsTokIdent {
				names = append(names, tokens[i].val)
				i++
			} else {
				return nil
			}
		} else if tokens[i].kind == tsTokIdent || tokens[i].kind == tsTokString {
			propName := tokens[i].val
			isIdent := tokens[i].kind == tsTokIdent
			i++
			if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ":" {
				i++
				sub, nextIdx, ok := parseTSBindingPattern(tokens, i)
				if !ok {
					return nil
				}
				names = append(names, sub...)
				i = nextIdx
			} else if isIdent {
				names = append(names, propName)
			} else {
				return nil
			}
		} else {
			return nil
		}
		// Skip optional default `= expr` until comma at same nesting depth
		baseDepth := 0
		if i < len(tokens) {
			baseDepth = tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
		}
		for i < len(tokens) {
			d := tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
			if d <= baseDepth && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
				i++
				break
			}
			i++
		}
	}
	return names
}

func parseTSArrayBindingNames(tokens []tsToken) []string {
	var names []string
	i := 0
	for i < len(tokens) {
		if tokens[i].kind == tsTokPunct && tokens[i].val == "," {
			i++
			continue
		}
		if tokens[i].kind == tsTokPunct && tokens[i].val == "..." {
			i++
		}
		sub, nextIdx, ok := parseTSBindingPattern(tokens, i)
		if !ok {
			return nil
		}
		names = append(names, sub...)
		i = nextIdx
		baseDepth := 0
		if i < len(tokens) {
			baseDepth = tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
		}
		for i < len(tokens) {
			d := tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
			if d <= baseDepth && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
				i++
				break
			}
			i++
		}
	}
	return names
}

// ---------------------------------------------------------------------------
// TS/JS Comment & Offset Helpers
// ---------------------------------------------------------------------------

func tsExtendToLineEndBytes(src []byte, off int) int {
	for off < len(src) && src[off] != '\n' {
		off++
	}
	if off < len(src) && src[off] == '\n' {
		off++
	}
	return off
}

func tsPyLeadingIndentAtOffset(src []byte, off int) string {
	lineStart := off
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}
	end := lineStart
	for end < off && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return string(src[lineStart:end])
}

func tsFindAttachedLeadingComments(src []byte, comments []tsComment, tokens []tsToken, tokIdx int) (int, string) {
	tokStart := tokens[tokIdx].start
	prevTokEnd := 0
	if tokIdx > 0 {
		prevTokEnd = tokens[tokIdx-1].end
	}
	// Walk backwards through comments strictly between prevTokEnd and tokStart
	// that are contiguous (no blank lines between consecutive comments or last comment and tokStart).
	targetStart := tokStart
	firstAttached := -1
	for i := len(comments) - 1; i >= 0; i-- {
		c := comments[i]
		if c.start >= tokStart {
			continue
		}
		if c.start < prevTokEnd {
			break
		}
		// Never steal a trailing inline comment on the same line as the previous token.
		if tokIdx > 0 && c.line == tokens[tokIdx-1].endLine {
			break
		}
		between := src[c.end:targetStart]
		if bytes.Count(between, []byte("\n")) > 1 {
			break
		}
		// Ensure only whitespace between c.end and targetStart.
		if len(bytes.TrimSpace(between)) > 0 {
			break
		}
		firstAttached = i
		targetStart = c.start
	}
	if firstAttached < 0 {
		return tsLineStartOffset(src, tokStart), ""
	}
	docStart := tsLineStartOffset(src, comments[firstAttached].start)
	// docEnd is the end of the last attached comment.
	lastAttached := firstAttached
	for lastAttached+1 < len(comments) && comments[lastAttached+1].start < tokStart {
		lastAttached++
	}
	doc := strings.TrimSpace(string(src[docStart:comments[lastAttached].end]))
	return docStart, doc
}

func tsLineStartOffset(src []byte, off int) int {
	ls := off
	for ls > 0 && src[ls-1] != '\n' {
		ls--
	}
	// Only back up to line start if everything before off on that line is whitespace.
	for i := ls; i < off; i++ {
		if src[i] != ' ' && src[i] != '\t' {
			return off
		}
	}
	return ls
}

func tsFindTrailingLineComment(src []byte, comments []tsComment, tokEnd int) (int, string) {
	// Find a comment on the exact same line after tokEnd.
	lineEnd := tokEnd
	for lineEnd < len(src) && src[lineEnd] != '\n' {
		lineEnd++
	}
	for _, c := range comments {
		if c.start >= tokEnd && c.start < lineEnd && c.end <= lineEnd {
			return c.end, strings.TrimSpace(string(src[c.start:c.end]))
		}
	}
	return tokEnd, ""
}

func unquoteTSString(raw string) (string, bool) {
	if len(raw) < 2 {
		return "", false
	}
	q := raw[0]
	if raw[len(raw)-1] != q {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	// Fast path: no escapes
	if !strings.ContainsRune(inner, '\\') {
		return inner, true
	}
	if q == '"' {
		if u, err := strconv.Unquote(raw); err == nil {
			return u, true
		}
	}
	var b strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
			switch inner[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '\\', '\'', '"':
				b.WriteByte(inner[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(inner[i])
			}
			continue
		}
		b.WriteByte(inner[i])
	}
	return b.String(), true
}

func quoteTSString(s string, q byte) string {
	if q != '"' {
		q = '\''
	}
	var b strings.Builder
	b.WriteByte(q)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if ch == q {
				b.WriteByte('\\')
			}
			b.WriteByte(ch)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// ---------------------------------------------------------------------------
// TS/JS Stage 1: Import Merging
// ---------------------------------------------------------------------------

func mergeTSImports(b, o, t *parsedTSFile) ([]byte, bool) {
	if bytes.Equal(o.importRaw, t.importRaw) {
		return o.importRaw, true
	}
	if bytes.Equal(b.importRaw, o.importRaw) {
		return t.importRaw, true
	}
	if bytes.Equal(b.importRaw, t.importRaw) {
		return o.importRaw, true
	}

	if b.hasDupImpKeys || o.hasDupImpKeys || t.hasDupImpKeys {
		return nil, false
	}
	if b.hasFloatImpCmt || o.hasFloatImpCmt || t.hasFloatImpCmt {
		return nil, false
	}

	baseIndex := make(map[tsImportKey]int, len(b.imports))
	for i, imp := range b.imports {
		baseIndex[imp.key] = i
	}

	indexSide := func(imps []tsImportStmt) (map[tsImportKey]tsImportStmt, [][]tsImportStmt, bool) {
		byKey := make(map[tsImportKey]tsImportStmt, len(imps))
		slots := make([][]tsImportStmt, len(b.imports)+1)
		lastBaseIdx := -1
		for _, imp := range imps {
			byKey[imp.key] = imp
			if idx, inBase := baseIndex[imp.key]; inBase {
				if idx < lastBaseIdx {
					// Surviving base imports were reordered; fail safe (especially important for side-effects).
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

	// Track additions by theirs across all slots so concurrent additions of the
	// same module key merge together cleanly instead of duplicating.
	addedTheirs := make(map[tsImportKey]tsImportStmt)
	for _, slot := range theirsSlots {
		for _, imp := range slot {
			addedTheirs[imp.key] = imp
		}
	}
	addedOurs := make(map[tsImportKey]tsImportStmt)
	for _, slot := range oursSlots {
		for _, imp := range slot {
			addedOurs[imp.key] = imp
		}
	}

	var merged []tsImportStmt
	emittedKeys := make(map[tsImportKey]struct{})

	emit := func(imp tsImportStmt) bool {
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
				comb, ok := mergeTwoAddedTSImports(oimp, timp)
				if !ok {
					return false
				}
				if !emit(comb) {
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
				continue // already merged & emitted above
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
			if !tsImportStmtsEqual(bimp, timp) {
				return nil, false // ours deleted, theirs modified
			}
		case inO && !inT:
			if !tsImportStmtsEqual(bimp, oimp) {
				return nil, false // theirs deleted, ours modified
			}
		default:
			comb, keep, ok := mergeThreeWayTSImport(bimp, oimp, timp)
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

	// Verify no local binding collisions across all merged imports, and no
	// conflicting default/namespace imports for the same module across separate keys.
	if !validateMergedTSImports(merged) {
		return nil, false
	}

	if len(merged) == 0 {
		return nil, true
	}

	var buf bytes.Buffer
	for i, imp := range merged {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(imp.raw)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), true
}

func tsImportStmtsEqual(a, b tsImportStmt) bool {
	if a.isSideEffect != b.isSideEffect || a.isTypeOnly != b.isTypeOnly ||
		a.defaultName != b.defaultName || a.namespace != b.namespace ||
		a.modulePath != b.modulePath || a.attributes != b.attributes ||
		a.leadingDoc != b.leadingDoc || a.trailingComment != b.trailingComment ||
		len(a.named) != len(b.named) {
		return false
	}
	for i := range a.named {
		if a.named[i] != b.named[i] {
			return false
		}
	}
	return true
}

func mergeThreeWayTSImport(b, o, t tsImportStmt) (tsImportStmt, bool, bool) {
	if tsImportStmtsEqual(o, t) {
		return o, true, true
	}
	if tsImportStmtsEqual(b, o) {
		return t, true, true
	}
	if tsImportStmtsEqual(b, t) {
		return o, true, true
	}

	if b.isSideEffect {
		// Side-effect imports only differ in comments/attributes -> conflict.
		return tsImportStmt{}, false, false
	}
	if b.hasInnerComment || o.hasInnerComment || t.hasInnerComment {
		return tsImportStmt{}, false, false
	}

	leadDoc, ok := tsPyMergeOptionalString3(b.leadingDoc, o.leadingDoc, t.leadingDoc)
	if !ok {
		return tsImportStmt{}, false, false
	}
	trailCmt, ok := tsPyMergeOptionalString3(b.trailingComment, o.trailingComment, t.trailingComment)
	if !ok {
		return tsImportStmt{}, false, false
	}
	defName, ok := tsPyMergeOptionalString3(b.defaultName, o.defaultName, t.defaultName)
	if !ok {
		return tsImportStmt{}, false, false
	}
	nsName, ok := tsPyMergeOptionalString3(b.namespace, o.namespace, t.namespace)
	if !ok {
		return tsImportStmt{}, false, false
	}

	named, ok := mergeTSNamedSpecs3(b.named, o.named, t.named)
	if !ok {
		return tsImportStmt{}, false, false
	}
	if nsName != "" && len(named) > 0 {
		// Invalid JS/TS syntax: cannot combine `* as ns` and `{ a }` in one import statement.
		return tsImportStmt{}, false, false
	}
	if defName == "" && nsName == "" && len(named) == 0 {
		// All bindings removed across both sides.
		return tsImportStmt{}, false, true
	}

	res := b
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.defaultName = defName
	res.namespace = nsName
	res.named = named
	res.multiline = b.multiline || o.multiline || t.multiline
	if o.indent != "" {
		res.indent = o.indent
	} else if t.indent != "" {
		res.indent = t.indent
	}
	res.raw = renderTSImportStmt(res)
	return res, true, true
}

func mergeTwoAddedTSImports(o, t tsImportStmt) (tsImportStmt, bool) {
	if tsImportStmtsEqual(o, t) {
		return o, true
	}
	if o.isSideEffect || t.isSideEffect {
		if o.modulePath == t.modulePath && o.attributes == t.attributes {
			// Deduplicate identical side-effect import if comments don't conflict.
			leadDoc, ok := tsPyMergeOptionalString2(o.leadingDoc, t.leadingDoc)
			if !ok {
				return tsImportStmt{}, false
			}
			trailCmt, ok := tsPyMergeOptionalString2(o.trailingComment, t.trailingComment)
			if !ok {
				return tsImportStmt{}, false
			}
			res := o
			res.leadingDoc = leadDoc
			res.trailingComment = trailCmt
			if res.leadingDoc != o.leadingDoc || res.trailingComment != o.trailingComment {
				res.raw = renderTSImportStmt(res)
			}
			return res, true
		}
		return tsImportStmt{}, false
	}
	if o.hasInnerComment || t.hasInnerComment {
		return tsImportStmt{}, false
	}

	leadDoc, ok := tsPyMergeOptionalString2(o.leadingDoc, t.leadingDoc)
	if !ok {
		return tsImportStmt{}, false
	}
	trailCmt, ok := tsPyMergeOptionalString2(o.trailingComment, t.trailingComment)
	if !ok {
		return tsImportStmt{}, false
	}
	defName, ok := tsPyMergeOptionalString2(o.defaultName, t.defaultName)
	if !ok {
		return tsImportStmt{}, false
	}
	nsName, ok := tsPyMergeOptionalString2(o.namespace, t.namespace)
	if !ok {
		return tsImportStmt{}, false
	}
	named, ok := mergeTSNamedSpecs3(nil, o.named, t.named)
	if !ok {
		return tsImportStmt{}, false
	}
	if nsName != "" && len(named) > 0 {
		return tsImportStmt{}, false
	}

	res := t
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.defaultName = defName
	res.namespace = nsName
	res.named = named
	res.multiline = o.multiline || t.multiline
	res.raw = renderTSImportStmt(res)
	return res, true
}

func tsPyMergeOptionalString3(b, o, t string) (string, bool) {
	if o == t {
		return o, true
	}
	if o == b {
		return t, true
	}
	if t == b {
		return o, true
	}
	return "", false
}

func tsPyMergeOptionalString2(o, t string) (string, bool) {
	if o == t {
		return o, true
	}
	if o == "" {
		return t, true
	}
	if t == "" {
		return o, true
	}
	return "", false
}

func mergeTSNamedSpecs3(baseSpecs, oursSpecs, theirsSpecs []tsNamedSpec) ([]tsNamedSpec, bool) {
	indexSpecs := func(specs []tsNamedSpec) (map[string]tsNamedSpec, bool) {
		m := make(map[string]tsNamedSpec, len(specs))
		locals := make(map[string]struct{}, len(specs))
		for _, s := range specs {
			if _, dup := m[s.imported]; dup {
				return nil, false
			}
			if _, dup := locals[s.local]; dup {
				return nil, false
			}
			m[s.imported] = s
			locals[s.local] = struct{}{}
		}
		return m, true
	}

	bMap, ok := indexSpecs(baseSpecs)
	if !ok {
		return nil, false
	}
	oMap, ok := indexSpecs(oursSpecs)
	if !ok {
		return nil, false
	}
	tMap, ok := indexSpecs(theirsSpecs)
	if !ok {
		return nil, false
	}

	var out []tsNamedSpec
	usedLocals := make(map[string]struct{})
	addOut := func(sp tsNamedSpec) bool {
		if _, dup := usedLocals[sp.local]; dup {
			return false
		}
		usedLocals[sp.local] = struct{}{}
		out = append(out, sp)
		return true
	}

	// Preserve base order for surviving specifiers.
	for _, bsp := range baseSpecs {
		osp, inO := oMap[bsp.imported]
		tsp, inT := tMap[bsp.imported]
		switch {
		case !inO && !inT:
			// Both deleted.
		case !inO && inT:
			if tsp != bsp {
				return nil, false // ours deleted, theirs modified
			}
		case inO && !inT:
			if osp != bsp {
				return nil, false // theirs deleted, ours modified
			}
		default:
			chosen := bsp
			if osp == tsp {
				chosen = osp
			} else if osp == bsp {
				chosen = tsp
			} else if tsp == bsp {
				chosen = osp
			} else {
				return nil, false // conflicting alias or type modifier edit
			}
			if !addOut(chosen) {
				return nil, false
			}
		}
	}

	// Collect new specifiers added by theirs and/or ours.
	var added []tsNamedSpec
	addedSet := make(map[string]tsNamedSpec)
	for _, tsp := range theirsSpecs {
		if _, inB := bMap[tsp.imported]; inB {
			continue
		}
		if osp, inO := oMap[tsp.imported]; inO && osp != tsp {
			return nil, false // conflicting concurrent addition of same symbol
		}
		added = append(added, tsp)
		addedSet[tsp.imported] = tsp
	}
	for _, osp := range oursSpecs {
		if _, inB := bMap[osp.imported]; inB {
			continue
		}
		if _, already := addedSet[osp.imported]; already {
			continue
		}
		added = append(added, osp)
	}

	// If base was sorted (or empty), sort the full list alphabetically by imported name;
	// otherwise sort only the newly added items and append them to preserve base order.
	baseSorted := isTSNamedSpecsSorted(baseSpecs)
	if baseSorted {
		for _, sp := range added {
			if !addOut(sp) {
				return nil, false
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].imported != out[j].imported {
				return out[i].imported < out[j].imported
			}
			return out[i].local < out[j].local
		})
	} else {
		sort.Slice(added, func(i, j int) bool {
			return added[i].imported < added[j].imported
		})
		for _, sp := range added {
			if !addOut(sp) {
				return nil, false
			}
		}
	}

	return out, true
}

func isTSNamedSpecsSorted(specs []tsNamedSpec) bool {
	for i := 1; i < len(specs); i++ {
		if specs[i].imported < specs[i-1].imported {
			return false
		}
	}
	return true
}

func validateMergedTSImports(imps []tsImportStmt) bool {
	locals := make(map[string]struct{})
	defaultByMod := make(map[string]string)
	nsByMod := make(map[string]string)

	for _, imp := range imps {
		if imp.isSideEffect {
			continue
		}
		modKey := imp.modulePath
		if imp.isTypeOnly {
			modKey = "type:" + modKey
		}
		if imp.defaultName != "" {
			if prev, exists := defaultByMod[modKey]; exists && prev != imp.defaultName {
				return false
			}
			defaultByMod[modKey] = imp.defaultName
			if _, dup := locals[imp.defaultName]; dup {
				return false
			}
			locals[imp.defaultName] = struct{}{}
		}
		if imp.namespace != "" {
			if prev, exists := nsByMod[modKey]; exists && prev != imp.namespace {
				return false
			}
			nsByMod[modKey] = imp.namespace
			if _, dup := locals[imp.namespace]; dup {
				return false
			}
			locals[imp.namespace] = struct{}{}
		}
		for _, sp := range imp.named {
			if _, dup := locals[sp.local]; dup {
				return false
			}
			locals[sp.local] = struct{}{}
		}
	}
	return true
}

func formatTSNamedSpec(sp tsNamedSpec) string {
	var b strings.Builder
	if sp.isType {
		b.WriteString("type ")
	}
	b.WriteString(sp.imported)
	if sp.local != sp.imported {
		b.WriteString(" as ")
		b.WriteString(sp.local)
	}
	return b.String()
}

func renderTSImportStmt(imp tsImportStmt) string {
	var b strings.Builder
	if imp.leadingDoc != "" {
		b.WriteString(imp.leadingDoc)
		b.WriteByte('\n')
	}
	b.WriteString("import ")
	if imp.isSideEffect {
		b.WriteString(quoteTSString(imp.modulePath, imp.quoteChar))
	} else {
		if imp.isTypeOnly {
			b.WriteString("type ")
		}
		needComma := false
		if imp.defaultName != "" {
			b.WriteString(imp.defaultName)
			needComma = true
		}
		if imp.namespace != "" {
			if needComma {
				b.WriteString(", ")
			}
			b.WriteString("* as ")
			b.WriteString(imp.namespace)
		} else if len(imp.named) > 0 {
			if needComma {
				b.WriteString(", ")
			}
			if imp.multiline {
				indent := imp.indent
				if indent == "" {
					indent = "  "
				}
				b.WriteString("{\n")
				for _, sp := range imp.named {
					b.WriteString(indent)
					b.WriteString(formatTSNamedSpec(sp))
					b.WriteString(",\n")
				}
				b.WriteByte('}')
			} else {
				b.WriteString("{ ")
				for i, sp := range imp.named {
					if i > 0 {
						b.WriteString(", ")
					}
					b.WriteString(formatTSNamedSpec(sp))
				}
				b.WriteString(" }")
			}
		}
		b.WriteString(" from ")
		b.WriteString(quoteTSString(imp.modulePath, imp.quoteChar))
	}
	if imp.attributes != "" {
		b.WriteByte(' ')
		b.WriteString(imp.attributes)
	}
	if imp.hasSemi {
		b.WriteByte(';')
	}
	if imp.trailingComment != "" {
		b.WriteByte(' ')
		b.WriteString(imp.trailingComment)
	}
	return b.String()
}

func renderTSNamedExportDecl(d tsDecl) string {
	var b strings.Builder
	if d.leadingDoc != "" {
		b.WriteString(d.leadingDoc)
		b.WriteByte('\n')
	}
	b.WriteString("export ")
	if d.isTypeOnly {
		b.WriteString("type ")
	}
	if d.multiline {
		indent := d.indent
		if indent == "" {
			indent = "  "
		}
		b.WriteString("{\n")
		for _, sp := range d.namedSpecs {
			b.WriteString(indent)
			b.WriteString(formatTSNamedSpec(sp))
			b.WriteString(",\n")
		}
		b.WriteByte('}')
	} else {
		b.WriteString("{ ")
		for i, sp := range d.namedSpecs {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(formatTSNamedSpec(sp))
		}
		b.WriteString(" }")
	}
	if d.fromModule != "" {
		b.WriteString(" from ")
		b.WriteString(quoteTSString(d.fromModule, d.quoteChar))
	}
	if d.attributes != "" {
		b.WriteByte(' ')
		b.WriteString(d.attributes)
	}
	if d.hasSemi {
		b.WriteByte(';')
	}
	if d.trailingComment != "" {
		b.WriteByte(' ')
		b.WriteString(d.trailingComment)
	}
	return b.String()
}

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

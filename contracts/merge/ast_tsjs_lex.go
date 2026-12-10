package merge

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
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

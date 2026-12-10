package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 1. Ruby (.rb)
// ===========================================================================

type rubyTokKind int

const (
	rubyTokIdent rubyTokKind = iota
	rubyTokNumber
	rubyTokString
	rubyTokSymbol
	rubyTokPunct
	rubyTokNewline
)

type rubyToken struct {
	kind       rubyTokKind
	val        string
	start      int
	end        int
	line       int // 0-indexed line
	isHashKey  bool
	afterDot   bool
	depth      int // bracket depth before token
	blockDepth int // end-block depth before token
	opensBlock bool
	closesBlk  bool
}

type rubyPendingHeredoc struct {
	term   string
	indent bool // <<- or <<~
}

func rubyLex(src string) ([]rubyToken, bool) {
	var toks []rubyToken
	var delimStack []byte
	var heredocs []rubyPendingHeredoc
	blockDepth := 0
	pos := 0
	line := 0
	atLineStart := true
	expectExpr := true // true when next token is in expression-start position

	consumeHeredocs := func() bool {
		for _, hd := range heredocs {
			found := false
			for pos < len(src) {
				lineStart := pos
				nl := strings.IndexByte(src[pos:], '\n')
				var lineEnd, nextPos int
				if nl < 0 {
					lineEnd = len(src)
					nextPos = len(src)
				} else {
					lineEnd = pos + nl
					nextPos = lineEnd + 1
				}
				content := src[lineStart:lineEnd]
				pos = nextPos
				line++
				check := content
				if hd.indent {
					check = strings.TrimLeft(content, " \t")
				}
				if check == hd.term {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		heredocs = nil
		return true
	}

	var prevTok *rubyToken

	for pos < len(src) {
		ch := src[pos]

		// Ruby =begin ... =end block comment at column 0.
		if atLineStart && strings.HasPrefix(src[pos:], "=begin") &&
			(pos+6 == len(src) || src[pos+6] == ' ' || src[pos+6] == '\t' || src[pos+6] == '\n') {
			closed := false
			for pos < len(src) {
				nl := strings.IndexByte(src[pos:], '\n')
				if nl < 0 {
					pos = len(src)
					break
				}
				pos += nl + 1
				line++
				if strings.HasPrefix(src[pos:], "=end") &&
					(pos+4 == len(src) || src[pos+4] == ' ' || src[pos+4] == '\t' || src[pos+4] == '\n') {
					nl2 := strings.IndexByte(src[pos:], '\n')
					if nl2 < 0 {
						pos = len(src)
					} else {
						pos += nl2 + 1
						line++
					}
					closed = true
					break
				}
			}
			if !closed {
				return nil, false
			}
			atLineStart = true
			continue
		}

		// __END__ data section: stop scanning Ruby code safely.
		if atLineStart && strings.HasPrefix(src[pos:], "__END__") &&
			(pos+7 == len(src) || src[pos+7] == '\n') {
			break
		}

		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}

		if ch == '\n' {
			toks = append(toks, rubyToken{
				kind:       rubyTokNewline,
				val:        "\n",
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos++
			line++
			atLineStart = true
			if len(heredocs) > 0 {
				if !consumeHeredocs() {
					return nil, false
				}
			}
			expectExpr = true
			continue
		}

		// Line continuation backslash
		if ch == '\\' && pos+1 < len(src) && src[pos+1] == '\n' {
			pos += 2
			line++
			continue
		}

		// Line comment
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		atLineStart = false

		// Heredoc: <<IDENT, <<-IDENT, <<~IDENT, <<'IDENT', <<"IDENT"
		// Not after `class` (class << self) and not when preceded by expr-end unless <<- or <<~ or quoted.
		if ch == '<' && pos+1 < len(src) && src[pos+1] == '<' {
			isClassSingleton := prevTok != nil && prevTok.kind == rubyTokIdent && prevTok.val == "class"
			if !isClassSingleton {
				if hd, nextPos, ok := rubyTryScanHeredocHeader(src, pos, expectExpr); ok {
					heredocs = append(heredocs, hd)
					toks = append(toks, rubyToken{
						kind:       rubyTokString,
						val:        src[pos:nextPos],
						start:      pos,
						end:        nextPos,
						line:       line,
						depth:      len(delimStack),
						blockDepth: blockDepth,
					})
					prevTok = &toks[len(toks)-1]
					pos = nextPos
					expectExpr = false
					continue
				}
			}
		}

		// Strings: '...', "...", `...`
		if ch == '\'' || ch == '"' || ch == '`' {
			start := pos
			startLine := line
			nextPos, nextLine, ok := rubyScanString(src, pos, line, ch)
			if !ok {
				return nil, false
			}
			toks = append(toks, rubyToken{
				kind:       rubyTokString,
				val:        src[start:nextPos],
				start:      start,
				end:        nextPos,
				line:       startLine,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos = nextPos
			line = nextLine
			expectExpr = false
			continue
		}

		// Percent literals: %w(...), %i[...], %q{...}, %Q(...), %r/.../, %s(...), %x(...), %(...)
		if ch == '%' && expectExpr {
			if nextPos, nextLine, ok := rubyTryScanPercentLiteral(src, pos, line); ok {
				toks = append(toks, rubyToken{
					kind:       rubyTokString,
					val:        src[pos:nextPos],
					start:      pos,
					end:        nextPos,
					line:       line,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				pos = nextPos
				line = nextLine
				expectExpr = false
				continue
			}
		}

		// Regex literal /.../ in expression-start position.
		if ch == '/' && expectExpr {
			if nextPos, nextLine, ok := rubyScanRegex(src, pos, line); ok {
				toks = append(toks, rubyToken{
					kind:       rubyTokString,
					val:        src[pos:nextPos],
					start:      pos,
					end:        nextPos,
					line:       line,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				pos = nextPos
				line = nextLine
				expectExpr = false
				continue
			}
		}

		// Symbols: :ident, :"...", :'...' (not ::)
		if ch == ':' && (pos+1 < len(src) && src[pos+1] != ':') && expectExpr {
			next := src[pos+1]
			if next == '"' || next == '\'' {
				start := pos
				startLine := line
				nextPos, nextLine, ok := rubyScanString(src, pos+1, line, next)
				if !ok {
					return nil, false
				}
				toks = append(toks, rubyToken{
					kind:       rubyTokSymbol,
					val:        src[start:nextPos],
					start:      start,
					end:        nextPos,
					line:       startLine,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				pos = nextPos
				line = nextLine
				expectExpr = false
				continue
			}
			if scriptIsIdentStart(next) || next == '@' || next == '$' {
				start := pos
				pos++
				for pos < len(src) && (src[pos] == '@' || src[pos] == '$') {
					pos++
				}
				for pos < len(src) && scriptIsIdentPart(src[pos]) {
					pos++
				}
				if pos < len(src) && (src[pos] == '?' || src[pos] == '!' || src[pos] == '=') {
					pos++
				}
				toks = append(toks, rubyToken{
					kind:       rubyTokSymbol,
					val:        src[start:pos],
					start:      start,
					end:        pos,
					line:       line,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				expectExpr = false
				continue
			}
		}

		// Character literal ?a or ?\n in expression-start position
		if ch == '?' && expectExpr && pos+1 < len(src) && src[pos+1] != ' ' && src[pos+1] != '\t' && src[pos+1] != '\n' {
			start := pos
			pos++
			if src[pos] == '\\' && pos+1 < len(src) {
				pos += 2
			} else {
				pos++
			}
			toks = append(toks, rubyToken{
				kind:       rubyTokString,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			expectExpr = false
			continue
		}

		// Opening delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, rubyToken{
				kind:       rubyTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			prevTok = &toks[len(toks)-1]
			pos++
			expectExpr = true
			continue
		}

		// Closing delimiters
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, rubyToken{
				kind:       rubyTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos++
			expectExpr = false
			continue
		}

		// Number literal
		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, rubyToken{
				kind:       rubyTokNumber,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			expectExpr = false
			continue
		}

		// Global / instance / class variable (@var, @@var, $var)
		if ch == '@' || ch == '$' {
			start := pos
			pos++
			if ch == '@' && pos < len(src) && src[pos] == '@' {
				pos++
			}
			if pos < len(src) && scriptIsIdentStart(src[pos]) {
				for pos < len(src) && scriptIsIdentPart(src[pos]) {
					pos++
				}
			} else if ch == '$' && pos < len(src) && src[pos] != ' ' && src[pos] != '\t' && src[pos] != '\n' {
				pos++
			}
			toks = append(toks, rubyToken{
				kind:       rubyTokIdent,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			expectExpr = false
			continue
		}

		// Identifier / keyword
		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && scriptIsIdentPart(src[pos]) {
				pos++
			}
			// Method suffixes ? or ! (or = after def name).
			if pos < len(src) && (src[pos] == '?' || src[pos] == '!') {
				if src[pos] == '!' || (pos+1 >= len(src) || src[pos+1] != '=') {
					pos++
				}
			}
			val := src[start:pos]
			isHashKey := pos < len(src) && src[pos] == ':' && (pos+1 >= len(src) || src[pos+1] != ':')
			afterDot := prevTok != nil && prevTok.kind == rubyTokPunct &&
				(prevTok.val == "." || prevTok.val == "&." || (prevTok.val == "::" && val[0] >= 'a' && val[0] <= 'z'))

			// Determine block opening / closing.
			opens := false
			closes := false
			curBlockDepth := blockDepth
			if !isHashKey && !afterDot {
				switch val {
				case "class", "module", "begin", "case", "do", "for":
					opens = true
					blockDepth++
				case "def":
					if !rubyIsEndlessDef(src, pos) {
						opens = true
						blockDepth++
					}
				case "if", "unless", "while", "until":
					if rubyStartsBlockStmt(prevTok) {
						opens = true
						blockDepth++
					}
				case "end":
					if blockDepth <= 0 {
						return nil, false
					}
					closes = true
					blockDepth--
					curBlockDepth = blockDepth
				}
			}

			toks = append(toks, rubyToken{
				kind:       rubyTokIdent,
				val:        val,
				start:      start,
				end:        pos,
				line:       line,
				isHashKey:  isHashKey,
				afterDot:   afterDot,
				depth:      len(delimStack),
				blockDepth: curBlockDepth,
				opensBlock: opens,
				closesBlk:  closes,
			})
			prevTok = &toks[len(toks)-1]
			switch val {
			case "if", "unless", "while", "until", "when", "elsif", "else", "then",
				"do", "and", "or", "not", "in", "return", "yield", "case", "begin",
				"rescue", "ensure", "def", "class", "module", "for":
				expectExpr = true
			default:
				expectExpr = false
			}
			continue
		}

		// Punctuation / operators
		pStart := pos
		pVal := rubyScanPunct(src, &pos)
		toks = append(toks, rubyToken{
			kind:       rubyTokPunct,
			val:        pVal,
			start:      pStart,
			end:        pos,
			line:       line,
			depth:      len(delimStack),
			blockDepth: blockDepth,
		})
		prevTok = &toks[len(toks)-1]
		expectExpr = true
	}

	if len(delimStack) > 0 || blockDepth != 0 || len(heredocs) > 0 {
		return nil, false
	}
	return toks, true
}

func rubyStartsBlockStmt(prev *rubyToken) bool {
	if prev == nil || prev.kind == rubyTokNewline {
		return true
	}
	if prev.kind == rubyTokPunct {
		switch prev.val {
		case ";", "=", "+=", "-=", "*=", "/=", "||=", "&&=", "(", "[", "{", ",", "=>",
			"&&", "||", "!", "?", ":", "+", "-", "*", "/", "%", "==", "!=", "<", ">", "<=", ">=":
			return true
		}
		return false
	}
	if prev.kind == rubyTokIdent && !prev.afterDot && !prev.isHashKey {
		switch prev.val {
		case "then", "else", "elsif", "when", "in", "rescue", "ensure", "do",
			"and", "or", "not", "begin", "case":
			return true
		}
	}
	return false
}

// rubyIsEndlessDef checks whether a `def` token (whose end offset is pos) is
// a Ruby 3.0+ endless method definition (`def foo(x) = expr`) on a single line.
func rubyIsEndlessDef(src string, pos int) bool {
	// Find end of current line.
	endLine := strings.IndexByte(src[pos:], '\n')
	var seg string
	if endLine < 0 {
		seg = src[pos:]
	} else {
		seg = src[pos : pos+endLine]
	}
	// Strip trailing comment outside strings.
	i := 0
	for i < len(seg) && (seg[i] == ' ' || seg[i] == '\t') {
		i++
	}
	// Scan method name (possibly self.name or operator).
	if i >= len(seg) {
		return false
	}
	for i < len(seg) && seg[i] != ' ' && seg[i] != '\t' && seg[i] != '(' && seg[i] != '#' && seg[i] != ';' {
		i++
	}
	for i < len(seg) && (seg[i] == ' ' || seg[i] == '\t') {
		i++
	}
	// Optional parenthesized parameter list.
	if i < len(seg) && seg[i] == '(' {
		depth := 0
		inQ := byte(0)
		for i < len(seg) {
			c := seg[i]
			if inQ != 0 {
				if c == '\\' && i+1 < len(seg) {
					i += 2
					continue
				}
				if c == inQ {
					inQ = 0
				}
				i++
				continue
			}
			if c == '\'' || c == '"' {
				inQ = c
			} else if c == '(' {
				depth++
			} else if c == ')' {
				depth--
				if depth == 0 {
					i++
					break
				}
			}
			i++
		}
		if depth != 0 {
			return false
		}
	}
	for i < len(seg) && (seg[i] == ' ' || seg[i] == '\t') {
		i++
	}
	// Must have single `=` (not `==` or `=>`).
	return i < len(seg) && seg[i] == '=' && (i+1 >= len(seg) || (seg[i+1] != '=' && seg[i+1] != '>'))
}

func rubyTryScanHeredocHeader(src string, pos int, expectExpr bool) (rubyPendingHeredoc, int, bool) {
	p := pos + 2 // skip "<<"
	indent := false
	if p < len(src) && (src[p] == '-' || src[p] == '~') {
		indent = true
		p++
	}
	if p >= len(src) {
		return rubyPendingHeredoc{}, 0, false
	}
	quote := byte(0)
	if src[p] == '\'' || src[p] == '"' || src[p] == '`' {
		quote = src[p]
		p++
	} else if !indent && !expectExpr {
		// Unquoted `<<ident` right after an expression (e.g. `arr << elem`) is shift/append!
		return rubyPendingHeredoc{}, 0, false
	}
	termStart := p
	if !scriptIsIdentStart(src[p]) {
		return rubyPendingHeredoc{}, 0, false
	}
	for p < len(src) && scriptIsIdentPart(src[p]) {
		p++
	}
	term := src[termStart:p]
	if quote != 0 {
		if p >= len(src) || src[p] != quote {
			return rubyPendingHeredoc{}, 0, false
		}
		p++
	}
	return rubyPendingHeredoc{term: term, indent: indent}, p, true
}

func rubyScanString(src string, pos, line int, quote byte) (int, int, bool) {
	pos++ // opening quote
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
		if quote != '\'' && ch == '#' && pos+1 < len(src) && src[pos+1] == '{' {
			nextPos, nextLine, ok := rubyScanInterp(src, pos+2, line)
			if !ok {
				return 0, 0, false
			}
			pos = nextPos
			line = nextLine
			continue
		}
		if ch == '\n' {
			line++
			pos++
			continue
		}
		if ch == quote {
			return pos + 1, line, true
		}
		pos++
	}
	return 0, 0, false
}

func rubyScanInterp(src string, pos, line int) (int, int, bool) {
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
		if ch == '\'' || ch == '"' || ch == '`' {
			nextPos, nextLine, ok := rubyScanString(src, pos, line, ch)
			if !ok {
				return 0, 0, false
			}
			pos = nextPos
			line = nextLine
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

func rubyTryScanPercentLiteral(src string, pos, line int) (int, int, bool) {
	p := pos + 1
	if p >= len(src) {
		return 0, 0, false
	}
	interp := true
	if src[p] >= 'a' && src[p] <= 'z' || src[p] >= 'A' && src[p] <= 'Z' {
		switch src[p] {
		case 'q', 'w', 'i', 's':
			interp = false
		case 'Q', 'W', 'I', 'r', 'x':
			interp = true
		default:
			return 0, 0, false
		}
		p++
	}
	if p >= len(src) {
		return 0, 0, false
	}
	open := src[p]
	if scriptIsIdentPart(open) || open == ' ' || open == '\t' || open == '\n' {
		return 0, 0, false
	}
	closeCh := scriptMatchingCloseDelim(open)
	paired := closeCh != open
	p++
	depth := 1
	for p < len(src) {
		ch := src[p]
		if ch == '\\' {
			p++
			if p >= len(src) {
				return 0, 0, false
			}
			if src[p] == '\n' {
				line++
			}
			p++
			continue
		}
		if interp && ch == '#' && p+1 < len(src) && src[p+1] == '{' {
			np, nl, ok := rubyScanInterp(src, p+2, line)
			if !ok {
				return 0, 0, false
			}
			p = np
			line = nl
			continue
		}
		if ch == '\n' {
			line++
			p++
			continue
		}
		if paired && ch == open {
			depth++
			p++
			continue
		}
		if ch == closeCh {
			depth--
			p++
			if depth == 0 {
				// Optional regex flags
				for p < len(src) && src[p] >= 'a' && src[p] <= 'z' {
					p++
				}
				return p, line, true
			}
			continue
		}
		p++
	}
	return 0, 0, false
}

func rubyScanRegex(src string, pos, line int) (int, int, bool) {
	p := pos + 1
	inClass := false
	for p < len(src) {
		ch := src[p]
		if ch == '\\' {
			p++
			if p >= len(src) {
				return 0, 0, false
			}
			if src[p] == '\n' {
				line++
			}
			p++
			continue
		}
		if ch == '\n' {
			line++
			p++
			continue
		}
		if !inClass && ch == '#' && p+1 < len(src) && src[p+1] == '{' {
			np, nl, ok := rubyScanInterp(src, p+2, line)
			if !ok {
				return 0, 0, false
			}
			p = np
			line = nl
			continue
		}
		if ch == '[' {
			inClass = true
		} else if ch == ']' {
			inClass = false
		} else if !inClass && ch == '/' {
			p++
			for p < len(src) && src[p] >= 'a' && src[p] <= 'z' {
				p++
			}
			return p, line, true
		}
		p++
	}
	return 0, 0, false
}

func rubyScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{
		"<=>", "===", "...", "||=", "&&=", "<<=", ">>=", "**=",
		"::", "&.", "=>", "->", "==", "!=", "<=", ">=", "&&", "||",
		"+=", "-=", "*=", "/=", "%=", "<<", ">>", "**", "..", "=~", "!~",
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

type rubyContainerMeta struct {
	kind           string // "class", "module", "singleton_class"
	headerLine     string // full first line of container (trimmed right)
	headerNorm     string
	bodyStartOff   int // byte offset right after header line's '\n'
	endLineStart   int // byte offset of the closing `end` line
	endLineText    string
	src            string // full source of container decl (with leading comments)
	relHeaderStart int
	relBodyStart   int
	relEndStart    int
}

type rubyParsedFile struct {
	src           string
	header        string
	reqRaw        string
	reqs          []systemsDecl
	bodyOffset    int
	decls         []systemsDecl
	footer        string
	hasImperative bool
	hasFloating   bool
	hasDupReq     bool
	hasDupDecl    bool
}

func rubyIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

func parseRubyFile(src string) (*rubyParsedFile, bool) {
	toks, ok := rubyLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &rubyParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	// Group tokens by line (excluding newlines).
	lineToks := make([][]rubyToken, len(lines))
	for _, tk := range toks {
		if tk.kind == rubyTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	// Leading header: shebang and magic comments (# frozen_string_literal:, # encoding:, # coding:, # -*-).
	curLine := 0
	headerEndLine := 0
	for curLine < len(lines) {
		tr := strings.TrimSpace(lines[curLine].text)
		if curLine == 0 && strings.HasPrefix(tr, "#!") {
			curLine++
			headerEndLine = curLine
			continue
		}
		if strings.HasPrefix(tr, "#") {
			low := strings.ToLower(tr)
			if strings.Contains(low, "frozen_string_literal") ||
				strings.Contains(low, "encoding:") ||
				strings.Contains(low, "coding:") ||
				strings.Contains(low, "-*-") {
				curLine++
				headerEndLine = curLine
				continue
			}
		}
		if tr == "" && headerEndLine > 0 {
			curLine++
			continue
		}
		break
	}
	if headerEndLine > 0 {
		res.header = src[:lines[headerEndLine-1].end]
	}

	// Scan leading contiguous require / require_relative block.
	reqStartLine := -1
	reqEndLine := headerEndLine
	seenReqs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		if len(lineToks[scanLine]) == 0 {
			scanLine++
			continue
		}
		lt := lineToks[scanLine]
		if lt[0].kind == rubyTokIdent && (lt[0].val == "require" || lt[0].val == "require_relative") &&
			len(lt) >= 2 && lt[0].blockDepth == 0 && lt[0].depth == 0 {
			// Check single-line require statement.
			argTok := lt[1]
			if argTok.val == "(" && len(lt) >= 4 && lt[len(lt)-1].val == ")" {
				argTok = lt[2]
			}
			if argTok.kind != rubyTokString {
				break
			}
			minLine := headerEndLine
			if reqStartLine >= 0 {
				minLine = reqEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, rubyIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if reqStartLine < 0 {
				reqStartLine = attachStart
			}
			key := lt[0].val + ":" + strings.Trim(argTok.val, `"'`)
			if _, dup := seenReqs[key]; dup {
				res.hasDupReq = true
			}
			seenReqs[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[scanLine].end]
			res.reqs = append(res.reqs, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[scanLine].end,
			})
			reqEndLine = scanLine + 1
			scanLine++
			continue
		}
		break
	}
	if reqStartLine >= 0 {
		res.reqRaw = src[lines[reqStartLine].start:lines[reqEndLine-1].end]
		// If there were comments between headerEndLine and reqStartLine, keep them in header.
		if reqStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[reqStartLine].start]) != "" {
			res.header = src[:lines[reqStartLine].start]
			res.hasFloating = false
		}
		res.bodyOffset = lines[reqEndLine-1].end
	} else {
		if headerEndLine > 0 {
			res.bodyOffset = lines[headerEndLine-1].end
		}
	}

	// Parse top-level declarations starting from reqEndLine.
	decls, footer, hasImp, hasFloat, hasDup, ok := parseRubyDeclsInRange(src, lines, lineToks, reqEndLine, len(lines), 0, false)
	if !ok {
		return nil, false
	}
	res.decls = decls
	res.footer = footer
	res.hasImperative = hasImp
	if hasFloat {
		res.hasFloating = true
	}
	res.hasDupDecl = hasDup
	return res, true
}

func parseRubyDeclsInRange(
	src string,
	lines []scriptLineSpan,
	lineToks [][]rubyToken,
	startLine, endLine int,
	baseBlockDepth int,
	inContainer bool,
) (decls []systemsDecl, footer string, hasImperative, hasFloating, hasDup, ok bool) {
	seenKeys := map[string]struct{}{}
	minLine := startLine
	visCount := 0
	i := startLine

	for i < endLine {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		first := lt[0]
		if first.blockDepth != baseBlockDepth || first.depth != 0 {
			return nil, "", false, false, false, false
		}

		// Block declarations: class, module, def.
		if first.kind == rubyTokIdent && !first.afterDot && !first.isHashKey {
			switch first.val {
			case "class", "module":
				endIdx, ok := rubyFindBlockEndLine(lineToks, i, endLine, baseBlockDepth)
				if !ok {
					return nil, "", false, false, false, false
				}
				key, kind, ok := rubyParseClassModuleKey(lt)
				if !ok {
					return nil, "", false, false, false, false
				}
				attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rubyIsCommentLine)
				if floating {
					hasFloating = true
				}
				if _, dup := seenKeys[key]; dup {
					hasDup = true
				}
				seenKeys[key] = struct{}{}
				declStart := lines[attachStart].start
				declEnd := lines[endIdx].end
				declSrc := src[declStart:declEnd]
				meta := rubyContainerMeta{
					kind:           kind,
					headerLine:     strings.TrimRight(lines[i].text, " \t"),
					headerNorm:     scriptNormSpaces(lines[i].text),
					bodyStartOff:   lines[i].end,
					endLineStart:   lines[endIdx].start,
					endLineText:    strings.TrimRight(lines[endIdx].text, " \t"),
					src:            declSrc,
					relHeaderStart: lines[i].start - declStart,
					relBodyStart:   lines[i].end - declStart,
					relEndStart:    lines[endIdx].start - declStart,
				}
				decls = append(decls, systemsDecl{
					key:     key,
					symbols: []string{key},
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
					meta:    meta,
				})
				minLine = endIdx + 1
				i = endIdx + 1
				continue

			case "def":
				endIdx := i
				if first.opensBlock {
					var found bool
					endIdx, found = rubyFindBlockEndLine(lineToks, i, endLine, baseBlockDepth)
					if !found {
						return nil, "", false, false, false, false
					}
				}
				key, ok := rubyParseDefKey(lt)
				if !ok {
					return nil, "", false, false, false, false
				}
				attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rubyIsCommentLine)
				if floating {
					hasFloating = true
				}
				if _, dup := seenKeys[key]; dup {
					hasDup = true
				}
				seenKeys[key] = struct{}{}
				declStart := lines[attachStart].start
				declEnd := lines[endIdx].end
				declSrc := src[declStart:declEnd]
				decls = append(decls, systemsDecl{
					key:     key,
					symbols: []string{key},
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
				})
				minLine = endIdx + 1
				i = endIdx + 1
				continue

			case "private", "protected", "public":
				if inContainer && len(lt) == 1 {
					visCount++
					key := fmt.Sprintf("vis:%s#%d", first.val, visCount)
					attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rubyIsCommentLine)
					if floating {
						hasFloating = true
					}
					declStart := lines[attachStart].start
					declEnd := lines[i].end
					declSrc := src[declStart:declEnd]
					decls = append(decls, systemsDecl{
						key:     key,
						src:     declSrc,
						normSrc: normalizeSystemsSrc(declSrc),
						start:   declStart,
						end:     declEnd,
						meta:    "visibility",
					})
					minLine = i + 1
					i++
					continue
				}

			case "include", "extend", "prepend", "attr_reader", "attr_writer", "attr_accessor":
				if inContainer && rubyLineBalanced(lt, baseBlockDepth) {
					key := "macro:" + scriptNormSpaces(lines[i].text)
					attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rubyIsCommentLine)
					if floating {
						hasFloating = true
					}
					if _, dup := seenKeys[key]; dup {
						hasDup = true
					}
					seenKeys[key] = struct{}{}
					declStart := lines[attachStart].start
					declEnd := lines[i].end
					declSrc := src[declStart:declEnd]
					decls = append(decls, systemsDecl{
						key:     key,
						src:     declSrc,
						normSrc: normalizeSystemsSrc(declSrc),
						start:   declStart,
						end:     declEnd,
					})
					minLine = i + 1
					i++
					continue
				}
			}

			// Constant assignment: CONST = ...
			if len(lt) >= 3 && first.val[0] >= 'A' && first.val[0] <= 'Z' && lt[1].kind == rubyTokPunct && lt[1].val == "=" {
				endIdx := rubyFindStmtEndLine(lineToks, i, endLine, baseBlockDepth)
				if endIdx < i {
					return nil, "", false, false, false, false
				}
				key := "const:" + first.val
				attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rubyIsCommentLine)
				if floating {
					hasFloating = true
				}
				if _, dup := seenKeys[key]; dup {
					hasDup = true
				}
				seenKeys[key] = struct{}{}
				declStart := lines[attachStart].start
				declEnd := lines[endIdx].end
				declSrc := src[declStart:declEnd]
				decls = append(decls, systemsDecl{
					key:     key,
					symbols: []string{key},
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
				})
				minLine = endIdx + 1
				i = endIdx + 1
				continue
			}
		}

		// Unrecognized / imperative statement.
		hasImperative = true
		return decls, "", true, hasFloating, hasDup, true
	}

	// Trailing comments after last declaration become footer.
	if minLine < endLine {
		tail := src[lines[minLine].start:lines[endLine-1].end]
		if strings.TrimSpace(tail) != "" {
			footer = tail
		}
	}
	return decls, footer, hasImperative, hasFloating, hasDup, true
}

func rubyLineBalanced(lt []rubyToken, baseBlockDepth int) bool {
	if len(lt) == 0 {
		return true
	}
	last := lt[len(lt)-1]
	d := last.blockDepth
	if last.opensBlock {
		d++
	}
	if d != baseBlockDepth {
		return false
	}
	br := last.depth
	if last.kind == rubyTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
		br++
	}
	return br == 0
}

func rubyFindBlockEndLine(lineToks [][]rubyToken, startLine, endLine, baseBlockDepth int) (int, bool) {
	// If the opener and closer are on the same line (e.g. `def foo; end`).
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.closesBlk && tk.blockDepth == baseBlockDepth {
				return j, true
			}
		}
	}
	return -1, false
}

func rubyFindStmtEndLine(lineToks [][]rubyToken, startLine, endLine, baseBlockDepth int) int {
	for j := startLine; j < endLine; j++ {
		lt := lineToks[j]
		if len(lt) == 0 {
			continue
		}
		if rubyLineBalanced(lt, baseBlockDepth) {
			return j
		}
	}
	return -1
}

func rubyParseClassModuleKey(lt []rubyToken) (string, string, bool) {
	if len(lt) < 2 {
		return "", "", false
	}
	if lt[0].val == "class" && lt[1].kind == rubyTokPunct && lt[1].val == "<<" {
		if len(lt) < 3 {
			return "", "", false
		}
		return "singleton_class:" + lt[2].val, "singleton_class", true
	}
	if lt[1].kind != rubyTokIdent {
		return "", "", false
	}
	var name strings.Builder
	name.WriteString(lt[1].val)
	for k := 2; k+1 < len(lt); k += 2 {
		if lt[k].kind == rubyTokPunct && lt[k].val == "::" && lt[k+1].kind == rubyTokIdent {
			name.WriteString("::")
			name.WriteString(lt[k+1].val)
		} else {
			break
		}
	}
	return lt[0].val + ":" + name.String(), lt[0].val, true
}

func rubyParseDefKey(lt []rubyToken) (string, bool) {
	if len(lt) < 2 {
		return "", false
	}
	// `def self.foo` or `def Obj.foo`
	if len(lt) >= 4 && lt[2].kind == rubyTokPunct && lt[2].val == "." {
		return "def:" + lt[1].val + "." + lt[3].val, true
	}
	// Operator method like `def ==(other)` or `def [](k)`
	if lt[1].kind == rubyTokPunct {
		if lt[1].val == "[" && len(lt) >= 3 && lt[2].val == "]" {
			if len(lt) >= 4 && lt[3].val == "=" {
				return "def:[]=", true
			}
			return "def:[]", true
		}
		return "def:" + lt[1].val, true
	}
	if lt[1].kind != rubyTokIdent {
		return "", false
	}
	// Setter method `def foo=(val)`
	if len(lt) >= 3 && lt[2].kind == rubyTokPunct && lt[2].val == "=" &&
		!(len(lt) >= 4 && lt[3].val == "=") {
		// Distinguish `def foo=(val)` from endless `def foo = expr` (no space before `=`)
		if lt[2].start == lt[1].end {
			return "def:" + lt[1].val + "=", true
		}
	}
	return "def:" + lt[1].val, true
}

func rubyMergeContainer(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(rubyContainerMeta)
	om, ok2 := o.meta.(rubyContainerMeta)
	tm, ok3 := t.meta.(rubyContainerMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	// Merge header line (must match or only one side changed).
	mergedHeader := bm.headerLine
	if om.headerNorm != bm.headerNorm && tm.headerNorm != bm.headerNorm {
		if om.headerNorm != tm.headerNorm {
			return systemsDecl{}, false
		}
		mergedHeader = om.headerLine
	} else if om.headerNorm != bm.headerNorm {
		mergedHeader = om.headerLine
	} else if tm.headerNorm != bm.headerNorm {
		mergedHeader = tm.headerLine
	}

	// Leading comments attached before the class/module header.
	bLead := bm.src[:bm.relHeaderStart]
	oLead := om.src[:om.relHeaderStart]
	tLead := tm.src[:tm.relHeaderStart]
	mergedLead, leadClean := diffutil.Merge3([]byte(bLead), []byte(oLead), []byte(tLead), "ours", "theirs")
	if !leadClean {
		return systemsDecl{}, false
	}

	parseInner := func(cm rubyContainerMeta) ([]systemsDecl, string, bool) {
		if cm.relBodyStart > cm.relEndStart || cm.relEndStart > len(cm.src) {
			return nil, "", false
		}
		body := cm.src[cm.relBodyStart:cm.relEndStart]
		toks, ok := rubyLex(body)
		if !ok {
			return nil, "", false
		}
		lines := scriptSplitLines(body)
		lineToks := make([][]rubyToken, len(lines))
		for _, tk := range toks {
			if tk.kind == rubyTokNewline || tk.line < 0 || tk.line >= len(lines) {
				continue
			}
			lineToks[tk.line] = append(lineToks[tk.line], tk)
		}
		decls, footer, hasImp, hasFloat, hasDup, ok := parseRubyDeclsInRange(body, lines, lineToks, 0, len(lines), 0, true)
		if !ok || hasImp || hasFloat || hasDup {
			return nil, "", false
		}
		return decls, footer, true
	}

	bInner, bFoot, ok := parseInner(bm)
	if !ok {
		return systemsDecl{}, false
	}
	oInner, oFoot, ok := parseInner(om)
	if !ok {
		return systemsDecl{}, false
	}
	tInner, tFoot, ok := parseInner(tm)
	if !ok {
		return systemsDecl{}, false
	}

	// Refuse if any side added or removed a bare visibility modifier (private/protected/public).
	countVis := func(ds []systemsDecl) []string {
		var vs []string
		for _, d := range ds {
			if s, ok := d.meta.(string); ok && s == "visibility" {
				vs = append(vs, d.normSrc)
			}
		}
		return vs
	}
	bVis := strings.Join(countVis(bInner), "|")
	if strings.Join(countVis(oInner), "|") != bVis || strings.Join(countVis(tInner), "|") != bVis {
		return systemsDecl{}, false
	}

	mergedInner, ok := mergeSystemsDecls(bInner, oInner, tInner, rubyMergeContainer)
	if !ok {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bFoot), []byte(oFoot), []byte(tFoot), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}

	sep := "\n\n"
	if len(bInner) >= 2 {
		body := bm.src[bm.relBodyStart:bm.relEndStart]
		sep = scriptDetectDeclSep(body, bInner)
	}
	var buf strings.Builder
	buf.Write(mergedLead)
	buf.WriteString(mergedHeader)
	buf.WriteByte('\n')
	if len(mergedInner) > 0 {
		buf.WriteString(scriptJoinDecls(mergedInner, sep))
	}
	if strings.TrimSpace(string(mergedFoot)) != "" {
		buf.WriteString(strings.TrimRight(string(mergedFoot), "\n"))
		buf.WriteByte('\n')
	}
	buf.WriteString(bm.endLineText)
	buf.WriteByte('\n')

	outSrc := buf.String()
	return systemsDecl{
		key:     b.key,
		symbols: b.symbols,
		src:     outSrc,
		normSrc: normalizeSystemsSrc(outSrc),
	}, true
}

func mergeRubyAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseRubyFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseRubyFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseRubyFile(tStr)
	if !ok {
		return nil, false
	}

	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	if b.hasDupReq || o.hasDupReq || t.hasDupReq {
		return nil, false
	}
	mergedReqs, ok := scriptMergeDirectiveItems(b.reqRaw, o.reqRaw, t.reqRaw, b.reqs, o.reqs, t.reqs, "\n")
	if !ok {
		return nil, false
	}

	// Stage 1: line-merge non-require body if clean.
	bodyBase := []byte(bStr[b.bodyOffset:])
	bodyOurs := []byte(oStr[o.bodyOffset:])
	bodyTheirs := []byte(tStr[t.bodyOffset:])
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		assembled := scriptAssembleSections(string(mergedHeader), mergedReqs, string(mergedBody))
		if _, ok := rubyLex(string(assembled)); ok {
			if _, valid := validateRubyMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	// Stage 2: structural merge of top-level class/module/def + sibling methods.
	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloating || o.hasFloating || t.hasFloating ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, rubyMergeContainer)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedReqs, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseRubyFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateRubyMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "ruby: merged output is not valid UTF-8 text", false
	}
	if _, ok := rubyLex(bStr); !ok {
		return "", true
	}
	if _, ok := rubyLex(mStr); !ok {
		return "ruby: merged output has syntax or unbalanced block/delimiter error", false
	}
	bParsed, bOK := parseRubyFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseRubyFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseRubyFile(oStr)
			_, tOK := parseRubyFile(tStr)
			if oOK && tOK {
				return "ruby: merged output failed structural parse", false
			}
		}
		return "", true
	}
	bCounts := collectRubyDeclCounts(bParsed.decls, "")
	mCounts := collectRubyDeclCounts(mParsed.decls, "")
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("ruby: duplicate definition %q", dup), false
	}
	return "", true
}

func collectRubyDeclCounts(decls []systemsDecl, scope string) map[string]int {
	counts := map[string]int{}
	var walk func(items []systemsDecl, sc string)
	walk = func(items []systemsDecl, sc string) {
		for _, d := range items {
			if strings.HasPrefix(d.key, "def:") || strings.HasPrefix(d.key, "const:") {
				k := d.key
				if sc != "" {
					k = sc + "::" + k
				}
				counts[k]++
			}
			if cm, ok := d.meta.(rubyContainerMeta); ok && cm.relEndStart > cm.relBodyStart && cm.relEndStart <= len(cm.src) {
				body := cm.src[cm.relBodyStart:cm.relEndStart]
				if toks, ok := rubyLex(body); ok {
					lines := scriptSplitLines(body)
					lineToks := make([][]rubyToken, len(lines))
					for _, tk := range toks {
						if tk.kind == rubyTokNewline || tk.line < 0 || tk.line >= len(lines) {
							continue
						}
						lineToks[tk.line] = append(lineToks[tk.line], tk)
					}
					if sub, _, _, _, _, ok := parseRubyDeclsInRange(body, lines, lineToks, 0, len(lines), 0, true); ok {
						nextScope := d.key
						if sc != "" {
							nextScope = sc + "::" + d.key
						}
						walk(sub, nextScope)
					}
				}
			}
		}
	}
	walk(decls, scope)
	return counts
}

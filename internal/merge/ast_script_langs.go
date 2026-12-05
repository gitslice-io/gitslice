package merge

import (
	"bytes"
	"fmt"
	"path"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// Scripting & end-block language families structural auto-merge:
//   - Ruby (.rb)
//   - Elixir (.ex, .exs)
//   - Lua (.lua)
//   - Bash / Shell (.sh, .bash, PKGBUILD)
//   - R (.R, .r, .Rprofile)
//   - MATLAB (.m)
//   - Fortran (.f, .for, .f90)
// ---------------------------------------------------------------------------

func scriptPrep3Way(base, ours, theirs []byte) (string, string, string, bool, bool) {
	if !tsPyIsValidTextSource(base) || !tsPyIsValidTextSource(ours) || !tsPyIsValidTextSource(theirs) {
		return "", "", "", false, false
	}
	useCRLF := bytes.Contains(base, []byte("\r\n"))
	bNorm, ok := tsPyNormalizeLineEndings(base)
	if !ok {
		return "", "", "", false, false
	}
	oNorm, ok := tsPyNormalizeLineEndings(ours)
	if !ok {
		return "", "", "", false, false
	}
	tNorm, ok := tsPyNormalizeLineEndings(theirs)
	if !ok {
		return "", "", "", false, false
	}
	return string(bNorm), string(oNorm), string(tNorm), useCRLF, true
}

func scriptNormSingle(data []byte) (string, bool) {
	if !tsPyIsValidTextSource(data) {
		return "", false
	}
	norm, ok := tsPyNormalizeLineEndings(data)
	if !ok {
		return "", false
	}
	return string(norm), true
}

type scriptLineSpan struct {
	start int // byte offset of line start
	end   int // byte offset right after '\n' (or len(src))
	text  string
}

func scriptSplitLines(src string) []scriptLineSpan {
	if len(src) == 0 {
		return nil
	}
	var lines []scriptLineSpan
	pos := 0
	for pos < len(src) {
		nl := strings.IndexByte(src[pos:], '\n')
		if nl < 0 {
			lines = append(lines, scriptLineSpan{start: pos, end: len(src), text: src[pos:]})
			break
		}
		end := pos + nl + 1
		lines = append(lines, scriptLineSpan{start: pos, end: end, text: src[pos : pos+nl]})
		pos = end
	}
	return lines
}

func scriptIsIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func scriptIsIdentPart(ch byte) bool {
	return scriptIsIdentStart(ch) || (ch >= '0' && ch <= '9')
}

func scriptNormSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// scriptMergeDirectiveItems merges a contiguous leading block of directives
// (require, alias/import/use, library, source, etc.) deterministically.
func scriptMergeDirectiveItems(
	bRaw, oRaw, tRaw string,
	bItems, oItems, tItems []systemsDecl,
	sep string,
) (string, bool) {
	if oRaw == bRaw {
		return tRaw, true
	}
	if tRaw == bRaw {
		return oRaw, true
	}
	if oRaw == tRaw {
		return oRaw, true
	}
	merged, ok := mergeSystemsDecls(bItems, oItems, tItems, nil)
	if !ok {
		return "", false
	}
	if len(merged) == 0 {
		return "", true
	}
	var buf strings.Builder
	for i, item := range merged {
		if i > 0 {
			buf.WriteString(sep)
		}
		buf.WriteString(strings.TrimRight(item.src, " \t\n"))
	}
	buf.WriteByte('\n')
	return buf.String(), true
}

func scriptJoinDecls(decls []systemsDecl, sep string) string {
	if len(decls) == 0 {
		return ""
	}
	var buf strings.Builder
	for i, d := range decls {
		if i > 0 {
			buf.WriteString(sep)
		}
		buf.WriteString(strings.TrimRight(d.src, " \t\n"))
	}
	buf.WriteByte('\n')
	return buf.String()
}

func scriptAssembleSections(sections ...string) []byte {
	var parts []string
	for _, s := range sections {
		trimmed := strings.Trim(s, "\n")
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		parts = append(parts, strings.TrimRight(trimmed, " \t\n"))
	}
	if len(parts) == 0 {
		return nil
	}
	return []byte(strings.Join(parts, "\n\n") + "\n")
}

// scriptAttachLeadingComments walks backward from declLineIdx across contiguous
// comment lines (stopping at minLineIdx or a blank line). It returns the first
// attached line index and whether any non-blank floating comment remains in
// [minLineIdx, attachedLineIdx).
func scriptAttachLeadingComments(lines []scriptLineSpan, declLineIdx, minLineIdx int, isComment func(string) bool) (attachedStart int, hasFloating bool) {
	attachedStart = declLineIdx
	for attachedStart > minLineIdx {
		prev := strings.TrimSpace(lines[attachedStart-1].text)
		if prev == "" {
			break
		}
		if isComment(lines[attachedStart-1].text) {
			attachedStart--
			continue
		}
		break
	}
	for i := minLineIdx; i < attachedStart; i++ {
		if strings.TrimSpace(lines[i].text) != "" {
			hasFloating = true
			break
		}
	}
	return attachedStart, hasFloating
}

func scriptDetectDeclSep(src string, decls []systemsDecl) string {
	if len(decls) < 2 {
		return "\n\n"
	}
	gap := src[decls[0].end:decls[1].start]
	if strings.Count(gap, "\n") <= 1 {
		return "\n"
	}
	return "\n\n"
}

func scriptMatchingCloseDelim(open byte) byte {
	switch open {
	case '(':
		return ')'
	case '[':
		return ']'
	case '{':
		return '}'
	case '<':
		return '>'
	default:
		return open
	}
}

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

// ===========================================================================
// 2. Elixir (.ex, .exs)
// ===========================================================================

type elixirTokKind int

const (
	elixirTokIdent elixirTokKind = iota
	elixirTokNumber
	elixirTokString
	elixirTokAtom
	elixirTokPunct
	elixirTokNewline
)

type elixirToken struct {
	kind       elixirTokKind
	val        string
	start      int
	end        int
	line       int
	isKwKey    bool // e.g. `do:`
	afterDot   bool
	depth      int
	blockDepth int
	opensBlock bool
	closesBlk  bool
}

func elixirLex(src string) ([]elixirToken, bool) {
	var toks []elixirToken
	var delimStack []byte
	blockDepth := 0
	pos := 0
	line := 0
	var prevTok *elixirToken

	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '\n' {
			toks = append(toks, elixirToken{
				kind:       elixirTokNewline,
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
			continue
		}
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Character codepoint ?x or ?\x
		if ch == '?' && pos+1 < len(src) && src[pos+1] != ' ' && src[pos+1] != '\t' && src[pos+1] != '\n' {
			start := pos
			pos++
			if src[pos] == '\\' && pos+1 < len(src) {
				pos += 2
			} else {
				pos++
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokNumber,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Sigils: ~r/foo/i, ~s(bar), ~S"""..."""
		if ch == '~' && pos+2 < len(src) && ((src[pos+1] >= 'a' && src[pos+1] <= 'z') || (src[pos+1] >= 'A' && src[pos+1] <= 'Z')) {
			if np, nl, ok := elixirScanSigil(src, pos, line); ok {
				toks = append(toks, elixirToken{
					kind:       elixirTokString,
					val:        src[pos:np],
					start:      pos,
					end:        np,
					line:       line,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				pos = np
				line = nl
				continue
			}
			return nil, false
		}

		// Triple-quoted strings / charlists
		if (ch == '"' || ch == '\'') && pos+2 < len(src) && src[pos+1] == ch && src[pos+2] == ch {
			start := pos
			startLine := line
			np, nl, ok := elixirScanTripleString(src, pos, line, ch)
			if !ok {
				return nil, false
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokString,
				val:        src[start:np],
				start:      start,
				end:        np,
				line:       startLine,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos = np
			line = nl
			continue
		}

		// Regular strings / charlists
		if ch == '"' || ch == '\'' {
			start := pos
			startLine := line
			np, nl, ok := rubyScanString(src, pos, line, ch)
			if !ok {
				return nil, false
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokString,
				val:        src[start:np],
				start:      start,
				end:        np,
				line:       startLine,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos = np
			line = nl
			continue
		}

		// Atoms :ident, :"..."
		if ch == ':' && pos+1 < len(src) && src[pos+1] != ':' && src[pos+1] != ' ' && src[pos+1] != '\t' && src[pos+1] != '\n' {
			start := pos
			startLine := line
			if src[pos+1] == '"' || src[pos+1] == '\'' {
				np, nl, ok := rubyScanString(src, pos+1, line, src[pos+1])
				if !ok {
					return nil, false
				}
				toks = append(toks, elixirToken{
					kind:       elixirTokAtom,
					val:        src[start:np],
					start:      start,
					end:        np,
					line:       startLine,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				pos = np
				line = nl
				continue
			}
			if scriptIsIdentStart(src[pos+1]) {
				pos++
				for pos < len(src) && (scriptIsIdentPart(src[pos]) || src[pos] == '@' || src[pos] == '.') {
					pos++
				}
				if pos < len(src) && (src[pos] == '?' || src[pos] == '!') {
					pos++
				}
				toks = append(toks, elixirToken{
					kind:       elixirTokAtom,
					val:        src[start:pos],
					start:      start,
					end:        pos,
					line:       line,
					depth:      len(delimStack),
					blockDepth: blockDepth,
				})
				prevTok = &toks[len(toks)-1]
				continue
			}
		}

		// Delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, elixirToken{
				kind:       elixirTokPunct,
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
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, elixirToken{
				kind:       elixirTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			pos++
			continue
		}

		// Number
		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, elixirToken{
				kind:       elixirTokNumber,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: blockDepth,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Identifier / keyword
		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && scriptIsIdentPart(src[pos]) {
				pos++
			}
			if pos < len(src) && (src[pos] == '?' || src[pos] == '!') {
				pos++
			}
			val := src[start:pos]
			isKwKey := pos < len(src) && src[pos] == ':' && (pos+1 >= len(src) || src[pos+1] != ':')
			afterDot := prevTok != nil && prevTok.kind == elixirTokPunct && prevTok.val == "."

			opens := false
			closes := false
			curBlk := blockDepth
			if !isKwKey && !afterDot {
				switch val {
				case "do", "fn":
					opens = true
					blockDepth++
				case "end":
					if blockDepth <= 0 {
						return nil, false
					}
					closes = true
					blockDepth--
					curBlk = blockDepth
				}
			}
			toks = append(toks, elixirToken{
				kind:       elixirTokIdent,
				val:        val,
				start:      start,
				end:        pos,
				line:       line,
				isKwKey:    isKwKey,
				afterDot:   afterDot,
				depth:      len(delimStack),
				blockDepth: curBlk,
				opensBlock: opens,
				closesBlk:  closes,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Punctuation
		pStart := pos
		pVal := elixirScanPunct(src, &pos)
		toks = append(toks, elixirToken{
			kind:       elixirTokPunct,
			val:        pVal,
			start:      pStart,
			end:        pos,
			line:       line,
			depth:      len(delimStack),
			blockDepth: blockDepth,
		})
		prevTok = &toks[len(toks)-1]
	}

	if len(delimStack) > 0 || blockDepth != 0 {
		return nil, false
	}
	return toks, true
}

func elixirScanSigil(src string, pos, line int) (int, int, bool) {
	interp := src[pos+1] >= 'a' && src[pos+1] <= 'z'
	p := pos + 2
	// Elixir 1.15+ supports multi-letter uppercase sigils ~MY...
	if !interp {
		for p < len(src) && ((src[p] >= 'A' && src[p] <= 'Z') || (src[p] >= '0' && src[p] <= '9')) {
			p++
		}
	}
	if p >= len(src) {
		return 0, 0, false
	}
	// Triple-quoted sigil
	if (src[p] == '"' || src[p] == '\'') && p+2 < len(src) && src[p+1] == src[p] && src[p+2] == src[p] {
		np, nl, ok := elixirScanTripleString(src, p, line, src[p])
		if !ok {
			return 0, 0, false
		}
		for np < len(src) && ((src[np] >= 'a' && src[np] <= 'z') || (src[np] >= 'A' && src[np] <= 'Z')) {
			np++
		}
		return np, nl, true
	}
	open := src[p]
	closeCh := scriptMatchingCloseDelim(open)
	p++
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
		if ch == closeCh {
			p++
			for p < len(src) && ((src[p] >= 'a' && src[p] <= 'z') || (src[p] >= 'A' && src[p] <= 'Z')) {
				p++
			}
			return p, line, true
		}
		p++
	}
	return 0, 0, false
}

func elixirScanTripleString(src string, pos, line int, quote byte) (int, int, bool) {
	p := pos + 3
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
		if ch == '#' && p+1 < len(src) && src[p+1] == '{' {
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
		if ch == quote && p+2 < len(src) && src[p+1] == quote && src[p+2] == quote {
			return p + 3, line, true
		}
		p++
	}
	return 0, 0, false
}

func elixirScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{
		"===", "!==", "<<<", ">>>", "~~~", "...",
		"\\\\", "|>", "->", "<-", "::", "==", "!=", "<=", ">=", "&&", "||",
		"<>", "++", "--", "<<", ">>", "=>",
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

type elixirModuleMeta struct {
	headerLine     string
	headerNorm     string
	endLineText    string
	src            string
	relHeaderStart int
	relBodyStart   int
	relEndStart    int
}

type elixirParsedScope struct {
	header        string
	dirRaw        string
	dirs          []systemsDecl
	bodyOffset    int
	decls         []systemsDecl
	footer        string
	hasImperative bool
	hasFloating   bool
	hasDupDir     bool
	hasDupDecl    bool
}

func elixirIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

func parseElixirScope(src string, inModule bool) (*elixirParsedScope, bool) {
	toks, ok := elixirLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &elixirParsedScope{}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]elixirToken, len(lines))
	for _, tk := range toks {
		if tk.kind == elixirTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	curLine := 0
	headerEndLine := 0

	// Optional leading @moduledoc inside module, or shebang at top level.
	for curLine < len(lines) {
		tr := strings.TrimSpace(lines[curLine].text)
		if !inModule && curLine == 0 && strings.HasPrefix(tr, "#!") {
			curLine++
			headerEndLine = curLine
			continue
		}
		if tr == "" || strings.HasPrefix(tr, "#") {
			curLine++
			continue
		}
		if inModule && len(lineToks[curLine]) >= 2 &&
			lineToks[curLine][0].val == "@" && lineToks[curLine][1].val == "moduledoc" {
			endIdx := elixirFindBalancedEndLine(lineToks, curLine, len(lines), 0)
			if endIdx < curLine {
				return nil, false
			}
			curLine = endIdx + 1
			headerEndLine = curLine
			continue
		}
		break
	}
	if headerEndLine > 0 {
		res.header = src[:lines[headerEndLine-1].end]
	}

	// Leading contiguous alias / import / require / use block.
	dirStartLine := -1
	dirEndLine := headerEndLine
	seenDirs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		lt := lineToks[scanLine]
		if len(lt) == 0 {
			scanLine++
			continue
		}
		if lt[0].kind == elixirTokIdent && !lt[0].afterDot && !lt[0].isKwKey &&
			(lt[0].val == "alias" || lt[0].val == "import" || lt[0].val == "require" || lt[0].val == "use") &&
			lt[0].blockDepth == 0 && lt[0].depth == 0 {
			endIdx := elixirFindBalancedEndLine(lineToks, scanLine, len(lines), 0)
			if endIdx < scanLine {
				return nil, false
			}
			minLine := headerEndLine
			if dirStartLine >= 0 {
				minLine = dirEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, elixirIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if dirStartLine < 0 {
				dirStartLine = attachStart
			}
			raw := src[lines[attachStart].start:lines[endIdx].end]
			stmtNorm := scriptNormSpaces(src[lines[scanLine].start:lines[endIdx].end])
			key := "dir:" + stmtNorm
			if _, dup := seenDirs[key]; dup {
				res.hasDupDir = true
			}
			seenDirs[key] = struct{}{}
			res.dirs = append(res.dirs, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[endIdx].end,
			})
			dirEndLine = endIdx + 1
			scanLine = endIdx + 1
			continue
		}
		break
	}
	if dirStartLine >= 0 {
		res.dirRaw = src[lines[dirStartLine].start:lines[dirEndLine-1].end]
		if dirStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[dirStartLine].start]) != "" {
			res.header = src[:lines[dirStartLine].start]
			res.hasFloating = false
		}
		res.bodyOffset = lines[dirEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Parse declarations from dirEndLine.
	seenKeys := map[string]struct{}{}
	minLine := dirEndLine
	i := dirEndLine
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		if lt[0].blockDepth != 0 || lt[0].depth != 0 {
			return nil, false
		}

		// Attach leading @doc / @spec / @impl / @deprecated attributes to following def*.
		attrStart := -1
		if inModule && lt[0].val == "@" && len(lt) >= 2 &&
			(lt[1].val == "doc" || lt[1].val == "spec" || lt[1].val == "impl" || lt[1].val == "deprecated") {
			attrStart = i
			j := i
			for j < len(lines) {
				lj := lineToks[j]
				if len(lj) == 0 {
					j++
					continue
				}
				if lj[0].val == "@" && len(lj) >= 2 &&
					(lj[1].val == "doc" || lj[1].val == "spec" || lj[1].val == "impl" || lj[1].val == "deprecated") {
					endA := elixirFindBalancedEndLine(lineToks, j, len(lines), 0)
					if endA < j {
						return nil, false
					}
					j = endA + 1
					continue
				}
				break
			}
			if j >= len(lines) || !elixirIsDefStart(lineToks[j]) {
				res.hasImperative = true
				return res, true
			}
			i = j
			lt = lineToks[i]
		}

		first := lt[0]
		if first.kind == elixirTokIdent && !first.afterDot && !first.isKwKey {
			// defmodule / defprotocol / defimpl
			if first.val == "defmodule" || first.val == "defprotocol" || first.val == "defimpl" {
				endIdx, ok := elixirFindBlockEndLine(lineToks, i, len(lines), 0)
				if !ok {
					return nil, false
				}
				modName, ok := elixirParseModuleName(lt)
				if !ok {
					return nil, false
				}
				key := first.val + ":" + modName
				attachAnchor := i
				if attrStart >= 0 {
					attachAnchor = attrStart
				}
				attachStart, floating := scriptAttachLeadingComments(lines, attachAnchor, minLine, elixirIsCommentLine)
				if floating {
					res.hasFloating = true
				}
				if _, dup := seenKeys[key]; dup {
					res.hasDupDecl = true
				}
				seenKeys[key] = struct{}{}
				declStart := lines[attachStart].start
				declEnd := lines[endIdx].end
				declSrc := src[declStart:declEnd]
				var meta any
				if first.val == "defmodule" {
					meta = elixirModuleMeta{
						headerLine:     strings.TrimRight(lines[i].text, " \t"),
						headerNorm:     scriptNormSpaces(lines[i].text),
						endLineText:    strings.TrimRight(lines[endIdx].text, " \t"),
						src:            declSrc,
						relHeaderStart: lines[i].start - declStart,
						relBodyStart:   lines[i].end - declStart,
						relEndStart:    lines[endIdx].start - declStart,
					}
				}
				res.decls = append(res.decls, systemsDecl{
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
			}

			// def / defp / defmacro / defmacrop / defguard / defguardp / defdelegate
			if elixirIsDefStart(lt) {
				kindGrp, fnName, minArity, maxArity, ok := elixirParseDefSig(lineToks, i, len(lines))
				if !ok {
					return nil, false
				}
				endIdx, ok := elixirFindDefEndLine(lineToks, i, len(lines), 0)
				if !ok {
					return nil, false
				}
				key := fmt.Sprintf("%s:%s/%d", kindGrp, fnName, maxArity)
				attachAnchor := i
				if attrStart >= 0 {
					attachAnchor = attrStart
				}
				attachStart, floating := scriptAttachLeadingComments(lines, attachAnchor, minLine, elixirIsCommentLine)
				if floating {
					res.hasFloating = true
				}

				// Group contiguous clauses with the same (kindGrp, fnName, maxArity).
				if len(res.decls) > 0 && res.decls[len(res.decls)-1].key == key && attrStart < 0 {
					last := &res.decls[len(res.decls)-1]
					last.end = lines[endIdx].end
					last.src = src[last.start:last.end]
					last.normSrc = normalizeSystemsSrc(last.src)
					// Expand symbols if this clause has defaults.
					for a := minArity; a <= maxArity; a++ {
						sym := fmt.Sprintf("fn:%s/%d", fnName, a)
						if !scriptContainsStr(last.symbols, sym) {
							last.symbols = append(last.symbols, sym)
						}
					}
					minLine = endIdx + 1
					i = endIdx + 1
					continue
				}

				if _, dup := seenKeys[key]; dup {
					res.hasDupDecl = true
				}
				seenKeys[key] = struct{}{}
				var syms []string
				for a := minArity; a <= maxArity; a++ {
					syms = append(syms, fmt.Sprintf("fn:%s/%d", fnName, a))
				}
				declStart := lines[attachStart].start
				declEnd := lines[endIdx].end
				declSrc := src[declStart:declEnd]
				res.decls = append(res.decls, systemsDecl{
					key:     key,
					symbols: syms,
					src:     declSrc,
					normSrc: normalizeSystemsSrc(declSrc),
					start:   declStart,
					end:     declEnd,
				})
				minLine = endIdx + 1
				i = endIdx + 1
				continue
			}

			// defstruct inside module
			if inModule && first.val == "defstruct" {
				endIdx := elixirFindBalancedEndLine(lineToks, i, len(lines), 0)
				if endIdx < i {
					return nil, false
				}
				key := "defstruct"
				attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, elixirIsCommentLine)
				if floating {
					res.hasFloating = true
				}
				if _, dup := seenKeys[key]; dup {
					res.hasDupDecl = true
				}
				seenKeys[key] = struct{}{}
				declStart := lines[attachStart].start
				declEnd := lines[endIdx].end
				declSrc := src[declStart:declEnd]
				res.decls = append(res.decls, systemsDecl{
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

		// Simple module attribute `@name value` (or `@type`, `@behaviour`, `@derive`, `@enforce_keys`).
		if inModule && first.val == "@" && len(lt) >= 2 && lt[1].kind == elixirTokIdent {
			endIdx := elixirFindBalancedEndLine(lineToks, i, len(lines), 0)
			if endIdx < i {
				return nil, false
			}
			attrName := lt[1].val
			key := "attr:" + attrName
			if attrName == "type" || attrName == "typep" || attrName == "opaque" || attrName == "callback" || attrName == "behaviour" || attrName == "derive" {
				key = "attr:" + attrName + ":" + scriptNormSpaces(src[lines[i].start:lines[endIdx].end])
			}
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, elixirIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = endIdx + 1
			i = endIdx + 1
			continue
		}

		res.hasImperative = true
		return res, true
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func scriptContainsStr(sl []string, s string) bool {
	for _, x := range sl {
		if x == s {
			return true
		}
	}
	return false
}

func elixirIsDefStart(lt []elixirToken) bool {
	if len(lt) < 2 || lt[0].kind != elixirTokIdent || lt[0].afterDot || lt[0].isKwKey {
		return false
	}
	switch lt[0].val {
	case "def", "defp", "defmacro", "defmacrop", "defguard", "defguardp", "defdelegate":
		return true
	}
	return false
}

func elixirFindBalancedEndLine(lineToks [][]elixirToken, startLine, endLine, baseBlk int) int {
	for j := startLine; j < endLine; j++ {
		lt := lineToks[j]
		if len(lt) == 0 {
			continue
		}
		last := lt[len(lt)-1]
		d := last.blockDepth
		if last.opensBlock {
			d++
		}
		br := last.depth
		if last.kind == elixirTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
			br++
		}
		if d == baseBlk && br == 0 {
			return j
		}
	}
	return -1
}

func elixirFindBlockEndLine(lineToks [][]elixirToken, startLine, endLine, baseBlk int) (int, bool) {
	opened := false
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.opensBlock && tk.blockDepth == baseBlk {
				opened = true
			}
			if opened && tk.closesBlk && tk.blockDepth == baseBlk {
				return j, true
			}
		}
	}
	return -1, false
}

func elixirFindDefEndLine(lineToks [][]elixirToken, startLine, endLine, baseBlk int) (int, bool) {
	// Check whether this def uses `do ... end` or `, do: ...` one-liner.
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.opensBlock && tk.blockDepth == baseBlk {
				return elixirFindBlockEndLine(lineToks, startLine, endLine, baseBlk)
			}
			if tk.isKwKey && tk.val == "do" && tk.blockDepth == baseBlk {
				endIdx := elixirFindBalancedEndLine(lineToks, j, endLine, baseBlk)
				if endIdx < j {
					return -1, false
				}
				return endIdx, true
			}
		}
	}
	return -1, false
}

func elixirParseModuleName(lt []elixirToken) (string, bool) {
	if len(lt) < 2 {
		return "", false
	}
	var name strings.Builder
	for k := 1; k < len(lt); k++ {
		if lt[k].kind == elixirTokIdent && lt[k].val == "do" && !lt[k].afterDot {
			break
		}
		if lt[k].val == "," {
			break
		}
		name.WriteString(lt[k].val)
	}
	if name.Len() == 0 {
		return "", false
	}
	return name.String(), true
}

func elixirParseDefSig(lineToks [][]elixirToken, startLine, endLine int) (kindGrp, name string, minArity, maxArity int, ok bool) {
	// Collect header tokens until `do` / `do:` / `when` at depth 0.
	var hdr []elixirToken
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.depth == 0 && (tk.opensBlock || (tk.isKwKey && tk.val == "do") || (tk.kind == elixirTokIdent && tk.val == "when")) {
				goto done
			}
			hdr = append(hdr, tk)
		}
		if len(hdr) > 0 && hdr[len(hdr)-1].depth == 0 {
			// Check if we already saw the closing paren of params or 0-arg def.
			if len(hdr) >= 2 && hdr[len(hdr)-1].val != "(" && hdr[len(hdr)-1].val != "," {
				// Might have `do` on next line; keep going only if open paren.
			}
		}
	}
done:
	if len(hdr) < 2 {
		return "", "", 0, 0, false
	}
	switch hdr[0].val {
	case "def", "defp", "defdelegate":
		kindGrp = "fn"
	case "defmacro", "defmacrop":
		kindGrp = "macro"
	case "defguard", "defguardp":
		kindGrp = "guard"
	default:
		return "", "", 0, 0, false
	}
	name = hdr[1].val
	if hdr[1].kind != elixirTokIdent {
		return "", "", 0, 0, false
	}
	// Arity: check if hdr[2] is `(`.
	if len(hdr) == 2 || hdr[2].val != "(" {
		return kindGrp, name, 0, 0, true
	}
	// Find matching `)` for hdr[2].
	depth := 0
	argCount := 0
	defaults := 0
	hasArgTokens := false
	closed := false
	for k := 2; k < len(hdr); k++ {
		tk := hdr[k]
		if tk.val == "(" || tk.val == "[" || tk.val == "{" {
			if depth > 0 {
				hasArgTokens = true
			}
			depth++
			continue
		}
		if tk.val == ")" || tk.val == "]" || tk.val == "}" {
			depth--
			if depth == 0 {
				if hasArgTokens {
					argCount++
				}
				closed = true
				break
			}
			continue
		}
		if depth == 1 && tk.val == "," {
			argCount++
			hasArgTokens = false
			continue
		}
		if depth == 1 && tk.val == "\\\\" {
			defaults++
		}
		if depth >= 1 {
			hasArgTokens = true
		}
	}
	if !closed {
		return "", "", 0, 0, false
	}
	minArity = argCount - defaults
	if minArity < 0 {
		minArity = 0
	}
	return kindGrp, name, minArity, argCount, true
}

func elixirMergeModule(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(elixirModuleMeta)
	om, ok2 := o.meta.(elixirModuleMeta)
	tm, ok3 := t.meta.(elixirModuleMeta)
	if !ok1 || !ok2 || !ok3 {
		return systemsDecl{}, false
	}
	if bm.headerNorm != om.headerNorm || bm.headerNorm != tm.headerNorm {
		return systemsDecl{}, false
	}
	bLead := bm.src[:bm.relHeaderStart]
	oLead := om.src[:om.relHeaderStart]
	tLead := tm.src[:tm.relHeaderStart]
	mergedLead, leadClean := diffutil.Merge3([]byte(bLead), []byte(oLead), []byte(tLead), "ours", "theirs")
	if !leadClean {
		return systemsDecl{}, false
	}

	bBody := bm.src[bm.relBodyStart:bm.relEndStart]
	oBody := om.src[om.relBodyStart:om.relEndStart]
	tBody := tm.src[tm.relBodyStart:tm.relEndStart]

	bs, ok := parseElixirScope(bBody, true)
	if !ok {
		return systemsDecl{}, false
	}
	os, ok := parseElixirScope(oBody, true)
	if !ok {
		return systemsDecl{}, false
	}
	ts, ok := parseElixirScope(tBody, true)
	if !ok {
		return systemsDecl{}, false
	}
	if bs.hasDupDir || os.hasDupDir || ts.hasDupDir {
		return systemsDecl{}, false
	}
	mergedHdr, hdrClean := diffutil.Merge3([]byte(bs.header), []byte(os.header), []byte(ts.header), "ours", "theirs")
	if !hdrClean {
		return systemsDecl{}, false
	}
	mergedDirs, ok := scriptMergeDirectiveItems(bs.dirRaw, os.dirRaw, ts.dirRaw, bs.dirs, os.dirs, ts.dirs, "\n")
	if !ok {
		return systemsDecl{}, false
	}

	// Stage 1 inside module: line-merge non-directive body if clean.
	if mergedRest, clean := diffutil.Merge3([]byte(bBody[bs.bodyOffset:]), []byte(oBody[os.bodyOffset:]), []byte(tBody[ts.bodyOffset:]), "ours", "theirs"); clean {
		inner := scriptAssembleSections(string(mergedHdr), mergedDirs, string(mergedRest))
		outSrc := string(mergedLead) + bm.headerLine + "\n" + string(inner) + bm.endLineText + "\n"
		if _, ok := elixirLex(outSrc); ok {
			return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
		}
	}

	// Stage 2 inside module: structural merge of sibling def/defp/defmacro/defmacrop/etc.
	if bs.hasImperative || os.hasImperative || ts.hasImperative ||
		bs.hasFloating || os.hasFloating || ts.hasFloating ||
		bs.hasDupDecl || os.hasDupDecl || ts.hasDupDecl {
		return systemsDecl{}, false
	}
	mergedDecls, ok := mergeSystemsDecls(bs.decls, os.decls, ts.decls, elixirMergeModule)
	if !ok {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bs.footer), []byte(os.footer), []byte(ts.footer), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}
	sep := scriptDetectDeclSep(bBody, bs.decls)
	inner := scriptAssembleSections(string(mergedHdr), mergedDirs, scriptJoinDecls(mergedDecls, sep), string(mergedFoot))
	outSrc := string(mergedLead) + bm.headerLine + "\n" + string(inner) + bm.endLineText + "\n"
	if _, ok := elixirLex(outSrc); !ok {
		return systemsDecl{}, false
	}
	return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeElixirAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseElixirScope(bStr, false)
	if !ok {
		return nil, false
	}
	o, ok := parseElixirScope(oStr, false)
	if !ok {
		return nil, false
	}
	t, ok := parseElixirScope(tStr, false)
	if !ok {
		return nil, false
	}
	if b.hasDupDir || o.hasDupDir || t.hasDupDir {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedDirs, ok := scriptMergeDirectiveItems(b.dirRaw, o.dirRaw, t.dirRaw, b.dirs, o.dirs, t.dirs, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHeader), mergedDirs, string(mergedBody))
		if _, ok := elixirLex(string(assembled)); ok {
			if _, valid := validateElixirMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloating || o.hasFloating || t.hasFloating ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, elixirMergeModule)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedDirs, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseElixirScope(string(assembled), false); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateElixirMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "elixir: merged output is not valid UTF-8 text", false
	}
	if _, ok := elixirLex(bStr); !ok {
		return "", true
	}
	if _, ok := elixirLex(mStr); !ok {
		return "elixir: merged output has syntax or unbalanced do/end error", false
	}
	bParsed, bOK := parseElixirScope(bStr, false)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseElixirScope(mStr, false)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseElixirScope(oStr, false)
			_, tOK := parseElixirScope(tStr, false)
			if oOK && tOK {
				return "elixir: merged output failed structural parse", false
			}
		}
		return "", true
	}
	bCounts := collectElixirDeclCounts(bParsed, "")
	mCounts := collectElixirDeclCounts(mParsed, "")
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("elixir: duplicate definition %q", dup), false
	}
	return "", true
}

func collectElixirDeclCounts(scope *elixirParsedScope, prefix string) map[string]int {
	counts := map[string]int{}
	var walk func(s *elixirParsedScope, sc string)
	walk = func(s *elixirParsedScope, sc string) {
		for _, d := range s.decls {
			for _, sym := range d.symbols {
				k := sym
				if sc != "" {
					k = sc + "::" + k
				}
				counts[k]++
			}
			if mm, ok := d.meta.(elixirModuleMeta); ok && mm.relEndStart > mm.relBodyStart && mm.relEndStart <= len(mm.src) {
				if sub, ok := parseElixirScope(mm.src[mm.relBodyStart:mm.relEndStart], true); ok {
					nextSc := d.key
					if sc != "" {
						nextSc = sc + "::" + d.key
					}
					walk(sub, nextSc)
				}
			}
		}
	}
	walk(scope, prefix)
	return counts
}

// ===========================================================================
// 3. Lua (.lua)
// ===========================================================================

type luaTokKind int

const (
	luaTokIdent luaTokKind = iota
	luaTokNumber
	luaTokString
	luaTokPunct
	luaTokNewline
)

type luaToken struct {
	kind       luaTokKind
	val        string
	start      int
	end        int
	line       int
	depth      int
	blockDepth int
	opensBlock bool
	closesBlk  bool
}

func luaTryLongBracket(src string, pos int) (eqCount int, bodyStart int, ok bool) {
	if pos >= len(src) || src[pos] != '[' {
		return 0, 0, false
	}
	p := pos + 1
	for p < len(src) && src[p] == '=' {
		p++
	}
	if p < len(src) && src[p] == '[' {
		return p - pos - 1, p + 1, true
	}
	return 0, 0, false
}

func luaScanLongBracket(src string, bodyStart, line, eqCount int) (int, int, bool) {
	closeSeq := "]" + strings.Repeat("=", eqCount) + "]"
	idx := strings.Index(src[bodyStart:], closeSeq)
	if idx < 0 {
		return 0, 0, false
	}
	endPos := bodyStart + idx + len(closeSeq)
	line += strings.Count(src[bodyStart:endPos], "\n")
	return endPos, line, true
}

func luaLex(src string) ([]luaToken, bool) {
	var toks []luaToken
	var delimStack []byte
	var blkStack []string // "function", "if", "for_wait_do", "for", "while_wait_do", "while", "do", "repeat"
	pos := 0
	line := 0

	// Optional shebang on line 1.
	if strings.HasPrefix(src, "#!") {
		nl := strings.IndexByte(src, '\n')
		if nl < 0 {
			return toks, true
		}
		pos = nl + 1
		line = 1
	}

	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '\n' {
			toks = append(toks, luaToken{
				kind:       luaTokNewline,
				val:        "\n",
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			pos++
			line++
			continue
		}

		// Comments: --[[ ... ]] or -- ...
		if ch == '-' && pos+1 < len(src) && src[pos+1] == '-' {
			pos += 2
			if eq, bodyStart, ok := luaTryLongBracket(src, pos); ok {
				np, nl, ok := luaScanLongBracket(src, bodyStart, line, eq)
				if !ok {
					return nil, false
				}
				pos = np
				line = nl
				continue
			}
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Long-bracket string [[...]] or [=[...]=]
		if ch == '[' {
			if eq, bodyStart, ok := luaTryLongBracket(src, pos); ok {
				start := pos
				startLine := line
				np, nl, ok := luaScanLongBracket(src, bodyStart, line, eq)
				if !ok {
					return nil, false
				}
				toks = append(toks, luaToken{
					kind:       luaTokString,
					val:        src[start:np],
					start:      start,
					end:        np,
					line:       startLine,
					depth:      len(delimStack),
					blockDepth: len(blkStack),
				})
				pos = np
				line = nl
				continue
			}
		}

		// Quoted strings
		if ch == '"' || ch == '\'' {
			start := pos
			startLine := line
			pos++
			closed := false
			for pos < len(src) {
				c := src[pos]
				if c == '\\' {
					pos++
					if pos >= len(src) {
						return nil, false
					}
					if src[pos] == '\n' {
						line++
					}
					pos++
					continue
				}
				if c == '\n' {
					return nil, false
				}
				if c == ch {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, luaToken{
				kind:       luaTokString,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       startLine,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			continue
		}

		// Delimiters
		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, luaToken{
				kind:       luaTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, luaToken{
				kind:       luaTokPunct,
				val:        src[pos : pos+1],
				start:      pos,
				end:        pos + 1,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			pos++
			continue
		}

		// Number
		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, luaToken{
				kind:       luaTokNumber,
				val:        src[start:pos],
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: len(blkStack),
			})
			continue
		}

		// Identifier / keyword
		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && scriptIsIdentPart(src[pos]) {
				pos++
			}
			val := src[start:pos]
			curBlk := len(blkStack)
			opens := false
			closes := false
			switch val {
			case "function", "if":
				blkStack = append(blkStack, val)
				opens = true
			case "for":
				blkStack = append(blkStack, "for_wait_do")
				opens = true
			case "while":
				blkStack = append(blkStack, "while_wait_do")
				opens = true
			case "do":
				if len(blkStack) > 0 && (blkStack[len(blkStack)-1] == "for_wait_do" || blkStack[len(blkStack)-1] == "while_wait_do") {
					blkStack[len(blkStack)-1] = strings.TrimSuffix(blkStack[len(blkStack)-1], "_wait_do")
				} else {
					blkStack = append(blkStack, "do")
					opens = true
				}
			case "repeat":
				blkStack = append(blkStack, "repeat")
				opens = true
			case "until":
				if len(blkStack) == 0 || blkStack[len(blkStack)-1] != "repeat" {
					return nil, false
				}
				blkStack = blkStack[:len(blkStack)-1]
				curBlk = len(blkStack)
				closes = true
			case "end":
				if len(blkStack) == 0 || blkStack[len(blkStack)-1] == "repeat" ||
					blkStack[len(blkStack)-1] == "for_wait_do" || blkStack[len(blkStack)-1] == "while_wait_do" {
					return nil, false
				}
				blkStack = blkStack[:len(blkStack)-1]
				curBlk = len(blkStack)
				closes = true
			}
			toks = append(toks, luaToken{
				kind:       luaTokIdent,
				val:        val,
				start:      start,
				end:        pos,
				line:       line,
				depth:      len(delimStack),
				blockDepth: curBlk,
				opensBlock: opens,
				closesBlk:  closes,
			})
			continue
		}

		// Punctuation
		pStart := pos
		pVal := luaScanPunct(src, &pos)
		toks = append(toks, luaToken{
			kind:       luaTokPunct,
			val:        pVal,
			start:      pStart,
			end:        pos,
			line:       line,
			depth:      len(delimStack),
			blockDepth: len(blkStack),
		})
	}

	if len(delimStack) > 0 || len(blkStack) > 0 {
		return nil, false
	}
	return toks, true
}

func luaScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	for _, op := range []string{"...", "==", "~=", "<=", ">=", "//", "<<", ">>", "::", ".."} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

type luaParsedFile struct {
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

func luaIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "--")
}

func parseLuaFile(src string) (*luaParsedFile, bool) {
	toks, ok := luaLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &luaParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]luaToken, len(lines))
	for _, tk := range toks {
		if tk.kind == luaTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	headerEndLine := 0
	if strings.HasPrefix(lines[0].text, "#!") {
		headerEndLine = 1
		res.header = src[:lines[0].end]
	}

	// Contiguous leading `local X = require(...)` / `local X = require "..."` / `require(...)` block.
	reqStartLine := -1
	reqEndLine := headerEndLine
	seenReqs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		lt := lineToks[scanLine]
		if len(lt) == 0 {
			scanLine++
			continue
		}
		reqKey, reqSym, isReq := luaMatchRequireLine(lt)
		if isReq {
			minLine := headerEndLine
			if reqStartLine >= 0 {
				minLine = reqEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if reqStartLine < 0 {
				reqStartLine = attachStart
			}
			if _, dup := seenReqs[reqKey]; dup {
				res.hasDupReq = true
			}
			seenReqs[reqKey] = struct{}{}
			raw := src[lines[attachStart].start:lines[scanLine].end]
			var syms []string
			if reqSym != "" {
				syms = []string{reqSym}
			}
			res.reqs = append(res.reqs, systemsDecl{
				key:     reqKey,
				symbols: syms,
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
		if reqStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[reqStartLine].start]) != "" {
			res.header = src[:lines[reqStartLine].start]
			res.hasFloating = false
		}
		res.bodyOffset = lines[reqEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Top-level declarations: `function ... end`, `local function ... end`,
	// optional module table `local M = {}` and trailing `return M`.
	seenKeys := map[string]struct{}{}
	minLine := reqEndLine
	i := reqEndLine
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		if lt[0].blockDepth != 0 || lt[0].depth != 0 {
			return nil, false
		}

		// `function name(...) ... end` or `local function name(...) ... end`
		isLocalFn := len(lt) >= 3 && lt[0].val == "local" && lt[1].val == "function"
		isGlobalFn := len(lt) >= 2 && lt[0].val == "function"
		if isLocalFn || isGlobalFn {
			nameIdx := 1
			if isLocalFn {
				nameIdx = 2
			}
			fnName, ok := luaParseFuncName(lt, nameIdx)
			if !ok {
				return nil, false
			}
			endIdx, ok := luaFindBlockEndLine(lineToks, i, len(lines), 0)
			if !ok {
				return nil, false
			}
			key := "fn:" + fnName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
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

		// Module table idiom: `local M = {}`
		if len(lt) == 5 && lt[0].val == "local" && lt[1].kind == luaTokIdent && lt[2].val == "=" && lt[3].val == "{" && lt[4].val == "}" {
			key := "local:" + lt[1].val
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[i].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = i + 1
			i++
			continue
		}

		// Trailing `return M`
		if len(lt) == 2 && lt[0].val == "return" && lt[1].kind == luaTokIdent {
			key := "return"
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, luaIsCommentLine)
			if floating {
				res.hasFloating = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[i].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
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

		res.hasImperative = true
		return res, true
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func luaMatchRequireLine(lt []luaToken) (key, sym string, ok bool) {
	if len(lt) < 2 || lt[0].blockDepth != 0 || lt[0].depth != 0 {
		return "", "", false
	}
	// `local X = require("mod")` or `local X = require "mod"`
	if len(lt) >= 5 && lt[0].val == "local" && lt[1].kind == luaTokIdent && lt[2].val == "=" && lt[3].val == "require" {
		if len(lt) == 5 && lt[4].kind == luaTokString {
			return "req:" + lt[1].val + "=" + strings.Trim(lt[4].val, `"'`), "local:" + lt[1].val, true
		}
		if len(lt) == 7 && lt[4].val == "(" && lt[5].kind == luaTokString && lt[6].val == ")" {
			return "req:" + lt[1].val + "=" + strings.Trim(lt[5].val, `"'`), "local:" + lt[1].val, true
		}
	}
	// `require("mod")` or `require "mod"`
	if lt[0].val == "require" {
		if len(lt) == 2 && lt[1].kind == luaTokString {
			return "req:" + strings.Trim(lt[1].val, `"'`), "", true
		}
		if len(lt) == 4 && lt[1].val == "(" && lt[2].kind == luaTokString && lt[3].val == ")" {
			return "req:" + strings.Trim(lt[2].val, `"'`), "", true
		}
	}
	return "", "", false
}

func luaParseFuncName(lt []luaToken, startIdx int) (string, bool) {
	if startIdx >= len(lt) || lt[startIdx].kind != luaTokIdent {
		return "", false
	}
	var name strings.Builder
	name.WriteString(lt[startIdx].val)
	k := startIdx + 1
	for k+1 < len(lt) && (lt[k].val == "." || lt[k].val == ":") && lt[k+1].kind == luaTokIdent {
		name.WriteString(lt[k].val)
		name.WriteString(lt[k+1].val)
		k += 2
	}
	return name.String(), true
}

func luaFindBlockEndLine(lineToks [][]luaToken, startLine, endLine, baseBlk int) (int, bool) {
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.closesBlk && tk.blockDepth == baseBlk {
				return j, true
			}
		}
	}
	return -1, false
}

func mergeLuaAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseLuaFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseLuaFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseLuaFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasDupReq || o.hasDupReq || t.hasDupReq {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedReqs, ok := scriptMergeDirectiveItems(b.reqRaw, o.reqRaw, t.reqRaw, b.reqs, o.reqs, t.reqs, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHeader), mergedReqs, string(mergedBody))
		if _, ok := luaLex(string(assembled)); ok {
			if _, valid := validateLuaMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloating || o.hasFloating || t.hasFloating ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, nil)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedReqs, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseLuaFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateLuaMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "lua: merged output is not valid UTF-8 text", false
	}
	if _, ok := luaLex(bStr); !ok {
		return "", true
	}
	if _, ok := luaLex(mStr); !ok {
		return "lua: merged output has syntax or unbalanced end/delimiter error", false
	}
	bParsed, bOK := parseLuaFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseLuaFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseLuaFile(oStr)
			_, tOK := parseLuaFile(tStr)
			if oOK && tOK {
				return "lua: merged output failed structural parse", false
			}
		}
		return "", true
	}
	countLua := func(f *luaParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			if strings.HasPrefix(d.key, "fn:") {
				c[d.key]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countLua(bParsed), countLua(mParsed)); found {
		return fmt.Sprintf("lua: duplicate function %q", dup), false
	}
	return "", true
}

// ===========================================================================
// 4. Bash / Shell (.sh, .bash, PKGBUILD)
// ===========================================================================

type bashPendingHeredoc struct {
	term       string
	stripTabs  bool
	allowSubst bool
}

type bashBalanceState struct {
	braceDepth int
	parenDepth int
	ifDepth    int
	caseDepth  int
	doDepth    int
	heredocs   []bashPendingHeredoc
}

// bashScanCheck verifies quotes, heredocs, braces, parens, and if/fi, case/esac,
// do/done balance across a shell script, and returns per-line end-of-line brace/control depths.
func bashScanLineStates(src string) ([]int, bool) {
	lines := scriptSplitLines(src)
	endDepths := make([]int, len(lines))
	st := bashBalanceState{}

	pos := 0
	line := 0
	wordStart := true
	cmdPos := true
	var curWord strings.Builder

	flushWord := func() bool {
		w := curWord.String()
		curWord.Reset()
		if w == "" {
			return true
		}
		if cmdPos {
			switch w {
			case "if":
				st.ifDepth++
				cmdPos = true
				return true
			case "then", "elif", "else", "!", "time":
				cmdPos = true
				return true
			case "fi":
				if st.ifDepth <= 0 {
					return false
				}
				st.ifDepth--
				cmdPos = true
				return true
			case "case":
				st.caseDepth++
				cmdPos = false
				return true
			case "esac":
				if st.caseDepth <= 0 {
					return false
				}
				st.caseDepth--
				cmdPos = true
				return true
			case "do":
				st.doDepth++
				cmdPos = true
				return true
			case "done":
				if st.doDepth <= 0 {
					return false
				}
				st.doDepth--
				cmdPos = true
				return true
			}
		}
		cmdPos = false
		return true
	}

	consumeHeredocs := func() bool {
		for _, hd := range st.heredocs {
			found := false
			for pos < len(src) {
				lStart := pos
				nl := strings.IndexByte(src[pos:], '\n')
				var lEnd, nextPos int
				if nl < 0 {
					lEnd = len(src)
					nextPos = len(src)
				} else {
					lEnd = pos + nl
					nextPos = lEnd + 1
				}
				content := src[lStart:lEnd]
				if line < len(endDepths) {
					endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth + 1
				}
				pos = nextPos
				line++
				check := content
				if hd.stripTabs {
					check = strings.TrimLeft(content, "\t")
				}
				if check == hd.term {
					found = true
					if line-1 < len(endDepths) {
						endDepths[line-1] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth
					}
					break
				}
			}
			if !found {
				return false
			}
		}
		st.heredocs = nil
		return true
	}

	for pos < len(src) {
		ch := src[pos]
		if ch == '\n' {
			if !flushWord() {
				return nil, false
			}
			if line < len(endDepths) {
				endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth
			}
			pos++
			line++
			wordStart = true
			cmdPos = true
			if len(st.heredocs) > 0 {
				if !consumeHeredocs() {
					return nil, false
				}
			}
			continue
		}

		// Backslash escape or line continuation
		if ch == '\\' {
			if pos+1 >= len(src) {
				return nil, false
			}
			if src[pos+1] == '\n' {
				if !flushWord() {
					return nil, false
				}
				if line < len(endDepths) {
					endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth + 1
				}
				pos += 2
				line++
				continue
			}
			pos += 2
			wordStart = false
			continue
		}

		// Comment (only at start of word)
		if ch == '#' && wordStart {
			if !flushWord() {
				return nil, false
			}
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			if !flushWord() {
				return nil, false
			}
			pos++
			wordStart = true
			continue
		}

		// Single quote '...' (no escapes)
		if ch == '\'' {
			curWord.Reset()
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\n' {
					if line < len(endDepths) {
						endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth + 1
					}
					line++
				}
				if src[pos] == '\'' {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			wordStart = false
			continue
		}

		// ANSI-C $'...'
		if ch == '$' && pos+1 < len(src) && src[pos+1] == '\'' {
			curWord.Reset()
			pos += 2
			closed := false
			for pos < len(src) {
				if src[pos] == '\\' {
					pos += 2
					continue
				}
				if src[pos] == '\n' {
					line++
				}
				if src[pos] == '\'' {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			wordStart = false
			continue
		}

		// Double quote "..."
		if ch == '"' {
			curWord.Reset()
			np, nl, ok := bashScanDoubleQuoted(src, pos, line, endDepths, st.braceDepth+st.parenDepth+st.ifDepth+st.caseDepth+st.doDepth)
			if !ok {
				return nil, false
			}
			pos = np
			line = nl
			wordStart = false
			continue
		}

		// Parameter expansion ${...} or command substitution $(...) or arithmetic $((...))
		if ch == '$' && pos+1 < len(src) && (src[pos+1] == '{' || src[pos+1] == '(') {
			curWord.Reset()
			np, nl, ok := bashScanSubst(src, pos+1, line)
			if !ok {
				return nil, false
			}
			pos = np
			line = nl
			wordStart = false
			continue
		}

		// Heredoc << or <<- (NOT <<<)
		if ch == '<' && pos+1 < len(src) && src[pos+1] == '<' && (pos+2 >= len(src) || src[pos+2] != '<') {
			if !flushWord() {
				return nil, false
			}
			p := pos + 2
			stripTabs := false
			if p < len(src) && src[p] == '-' {
				stripTabs = true
				p++
			}
			for p < len(src) && (src[p] == ' ' || src[p] == '\t') {
				p++
			}
			var term strings.Builder
			quoted := false
			for p < len(src) && src[p] != ' ' && src[p] != '\t' && src[p] != '\n' && src[p] != ';' && src[p] != '&' && src[p] != '|' && src[p] != ')' {
				if src[p] == '\'' || src[p] == '"' {
					q := src[p]
					quoted = true
					p++
					for p < len(src) && src[p] != q && src[p] != '\n' {
						term.WriteByte(src[p])
						p++
					}
					if p >= len(src) || src[p] != q {
						return nil, false
					}
					p++
				} else if src[p] == '\\' && p+1 < len(src) {
					quoted = true
					p++
					term.WriteByte(src[p])
					p++
				} else {
					term.WriteByte(src[p])
					p++
				}
			}
			if term.Len() == 0 {
				return nil, false
			}
			st.heredocs = append(st.heredocs, bashPendingHeredoc{term: term.String(), stripTabs: stripTabs, allowSubst: !quoted})
			pos = p
			wordStart = true
			continue
		}

		// Braces / parens
		if ch == '{' {
			if !flushWord() {
				return nil, false
			}
			st.braceDepth++
			pos++
			wordStart = true
			cmdPos = true
			continue
		}
		if ch == '}' {
			if !flushWord() {
				return nil, false
			}
			if st.braceDepth <= 0 {
				return nil, false
			}
			st.braceDepth--
			pos++
			wordStart = true
			cmdPos = true
			continue
		}
		if ch == '(' {
			if !flushWord() {
				return nil, false
			}
			st.parenDepth++
			pos++
			wordStart = true
			cmdPos = true
			continue
		}
		if ch == ')' {
			if !flushWord() {
				return nil, false
			}
			if st.parenDepth > 0 {
				st.parenDepth--
			} else if st.caseDepth == 0 {
				return nil, false
			}
			pos++
			wordStart = true
			cmdPos = true
			continue
		}

		if ch == ';' || ch == '&' || ch == '|' {
			if !flushWord() {
				return nil, false
			}
			pos++
			wordStart = true
			cmdPos = true
			continue
		}

		if scriptIsIdentPart(ch) {
			if wordStart || curWord.Len() > 0 {
				curWord.WriteByte(ch)
			}
			wordStart = false
			pos++
			continue
		}

		curWord.Reset()
		wordStart = false
		pos++
	}

	if !flushWord() {
		return nil, false
	}
	if st.braceDepth != 0 || st.parenDepth != 0 || st.ifDepth != 0 || st.caseDepth != 0 || st.doDepth != 0 || len(st.heredocs) > 0 {
		return nil, false
	}
	return endDepths, true
}

func bashScanDoubleQuoted(src string, pos, line int, endDepths []int, baseDepth int) (int, int, bool) {
	pos++ // opening "
	for pos < len(src) {
		ch := src[pos]
		if ch == '\\' {
			pos++
			if pos >= len(src) {
				return 0, 0, false
			}
			if src[pos] == '\n' {
				if line < len(endDepths) {
					endDepths[line] = baseDepth + 1
				}
				line++
			}
			pos++
			continue
		}
		if ch == '$' && pos+1 < len(src) && (src[pos+1] == '{' || src[pos+1] == '(') {
			np, nl, ok := bashScanSubst(src, pos+1, line)
			if !ok {
				return 0, 0, false
			}
			pos = np
			line = nl
			continue
		}
		if ch == '\n' {
			if line < len(endDepths) {
				endDepths[line] = baseDepth + 1
			}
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

func bashScanSubst(src string, openPos, line int) (int, int, bool) {
	openCh := src[openPos]
	closeCh := scriptMatchingCloseDelim(openCh)
	depth := 1
	pos := openPos + 1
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
		if ch == '\'' {
			pos++
			for pos < len(src) && src[pos] != '\'' {
				if src[pos] == '\n' {
					line++
				}
				pos++
			}
			if pos >= len(src) {
				return 0, 0, false
			}
			pos++
			continue
		}
		if ch == '"' {
			np, nl, ok := bashScanDoubleQuoted(src, pos, line, nil, 0)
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
		if ch == openCh {
			depth++
			pos++
			continue
		}
		if ch == closeCh {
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

type bashParsedFile struct {
	src        string
	header     string
	srcRaw     string
	sources    []systemsDecl
	bodyOffset int
	decls      []systemsDecl
	imperative []string // normalized top-level non-function statements
	footer     string
	hasFloat   bool
	hasDupSrc  bool
	hasDupFunc bool
}

func bashIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

func bashMatchFuncHeader(line string) (name string, hasOpenBrace bool, ok bool) {
	tr := strings.TrimSpace(line)
	// Strip trailing comment only if preceded by space and not inside quotes
	if strings.HasPrefix(tr, "function ") || strings.HasPrefix(tr, "function\t") {
		rest := strings.TrimSpace(tr[len("function"):])
		end := 0
		for end < len(rest) && (scriptIsIdentPart(rest[end]) || rest[end] == '-' || rest[end] == ':') {
			end++
		}
		if end == 0 {
			return "", false, false
		}
		name = rest[:end]
		after := strings.TrimSpace(rest[end:])
		if strings.HasPrefix(after, "()") {
			after = strings.TrimSpace(after[2:])
		}
		if after == "" {
			return name, false, true
		}
		if strings.HasPrefix(after, "{") {
			return name, true, true
		}
		return "", false, false
	}

	// `name() {` or `name () {`
	end := 0
	for end < len(tr) && (scriptIsIdentPart(tr[end]) || tr[end] == '-' || tr[end] == ':') {
		end++
	}
	if end == 0 || (tr[0] >= '0' && tr[0] <= '9') {
		return "", false, false
	}
	name = tr[:end]
	after := strings.TrimSpace(tr[end:])
	if !strings.HasPrefix(after, "()") {
		return "", false, false
	}
	after = strings.TrimSpace(after[2:])
	if after == "" {
		return name, false, true
	}
	if strings.HasPrefix(after, "{") {
		return name, true, true
	}
	return "", false, false
}

func bashIsSourceLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, "source ") || strings.HasPrefix(tr, "source\t") ||
		strings.HasPrefix(tr, ". ") || strings.HasPrefix(tr, ".\t")
}

func bashIsHeaderOptionLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, "set -") || strings.HasPrefix(tr, "set +") ||
		strings.HasPrefix(tr, "shopt ")
}

func parseBashFile(src string) (*bashParsedFile, bool) {
	endDepths, ok := bashScanLineStates(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &bashParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	// Leading header: shebang, leading comments, set -..., shopt ...
	curLine := 0
	headerEndLine := 0
	for curLine < len(lines) {
		tr := strings.TrimSpace(lines[curLine].text)
		if curLine == 0 && strings.HasPrefix(tr, "#!") {
			curLine++
			headerEndLine = curLine
			continue
		}
		if tr == "" || strings.HasPrefix(tr, "#") {
			curLine++
			continue
		}
		if bashIsHeaderOptionLine(lines[curLine].text) && endDepths[curLine] == 0 {
			curLine++
			headerEndLine = curLine
			continue
		}
		break
	}
	if headerEndLine > 0 {
		res.header = src[:lines[headerEndLine-1].end]
	}

	// Leading contiguous source / . block.
	srcStartLine := -1
	srcEndLine := headerEndLine
	seenSrcs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		tr := strings.TrimSpace(lines[scanLine].text)
		if tr == "" || strings.HasPrefix(tr, "#") {
			scanLine++
			continue
		}
		if bashIsSourceLine(lines[scanLine].text) && endDepths[scanLine] == 0 {
			minLine := headerEndLine
			if srcStartLine >= 0 {
				minLine = srcEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, bashIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if srcStartLine < 0 {
				srcStartLine = attachStart
			}
			key := "source:" + scriptNormSpaces(tr)
			if _, dup := seenSrcs[key]; dup {
				res.hasDupSrc = true
			}
			seenSrcs[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[scanLine].end]
			res.sources = append(res.sources, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[scanLine].end,
			})
			srcEndLine = scanLine + 1
			scanLine++
			continue
		}
		break
	}
	if srcStartLine >= 0 {
		res.srcRaw = src[lines[srcStartLine].start:lines[srcEndLine-1].end]
		if srcStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[srcStartLine].start]) != "" {
			res.header = src[:lines[srcStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[srcEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Top-level functions and non-function imperative statements.
	seenFuncs := map[string]struct{}{}
	minLine := srcEndLine
	impIdx := 0
	i := srcEndLine
	for i < len(lines) {
		tr := strings.TrimSpace(lines[i].text)
		if tr == "" || strings.HasPrefix(tr, "#") {
			i++
			continue
		}
		if fnName, hasBrace, isFn := bashMatchFuncHeader(lines[i].text); isFn {
			endIdx := i
			if !hasBrace {
				// Next non-empty line should open `{`
				if i+1 >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[i+1].text), "{") {
					return nil, false
				}
				endIdx = i + 1
			}
			for endIdx < len(lines) && endDepths[endIdx] > 0 {
				endIdx++
			}
			if endIdx >= len(lines) {
				return nil, false
			}
			key := "fn:" + fnName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, bashIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if _, dup := seenFuncs[key]; dup {
				res.hasDupFunc = true
			}
			seenFuncs[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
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

		// Top-level imperative statement (or variable assignment / block).
		endIdx := i
		for endIdx < len(lines) && endDepths[endIdx] > 0 {
			endIdx++
		}
		if endIdx >= len(lines) {
			return nil, false
		}
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, bashIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := src[declStart:declEnd]
		normStmt := normalizeSystemsSrc(src[lines[i].start:declEnd])
		res.imperative = append(res.imperative, normStmt)
		impIdx++
		res.decls = append(res.decls, systemsDecl{
			key:     fmt.Sprintf("imp:%d", impIdx),
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endIdx + 1
		i = endIdx + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func scriptSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mergeBashAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseBashFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseBashFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseBashFile(tStr)
	if !ok {
		return nil, false
	}

	// STRICT IMPERATIVE SAFETY: Only merge when top-level imperative statements
	// outside functions are completely unchanged across base, ours, and theirs.
	if !scriptSlicesEqual(b.imperative, o.imperative) || !scriptSlicesEqual(b.imperative, t.imperative) {
		return nil, false
	}

	if b.hasDupSrc || o.hasDupSrc || t.hasDupSrc {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedSources, ok := scriptMergeDirectiveItems(b.srcRaw, o.srcRaw, t.srcRaw, b.sources, o.sources, t.sources, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHeader), mergedSources, string(mergedBody))
		if _, ok := bashScanLineStates(string(assembled)); ok {
			if _, valid := validateBashMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupFunc || o.hasDupFunc || t.hasDupFunc {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, nil)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedSources, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseBashFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateBashMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "bash: merged output is not valid UTF-8 text", false
	}
	if _, ok := bashScanLineStates(bStr); !ok {
		return "", true
	}
	if _, ok := bashScanLineStates(mStr); !ok {
		return "bash: merged output has syntax or unbalanced block/quote error", false
	}
	bParsed, bOK := parseBashFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseBashFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseBashFile(oStr)
			_, tOK := parseBashFile(tStr)
			if oOK && tOK {
				return "bash: merged output failed structural parse", false
			}
		}
		return "", true
	}
	countBash := func(f *bashParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			if strings.HasPrefix(d.key, "fn:") {
				c[d.key]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countBash(bParsed), countBash(mParsed)); found {
		return fmt.Sprintf("bash: duplicate function %q", dup), false
	}
	return "", true
}

// ===========================================================================
// 5. R (.R, .r, .Rprofile)
// ===========================================================================

type rLangTokKind int

const (
	rLangTokIdent rLangTokKind = iota
	rLangTokNumber
	rLangTokString
	rLangTokPunct
	rLangTokNewline
)

type rLangToken struct {
	kind  rLangTokKind
	val   string
	start int
	end   int
	line  int
	depth int
}

func rLangLex(src string) ([]rLangToken, bool) {
	var toks []rLangToken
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
			toks = append(toks, rLangToken{kind: rLangTokNewline, val: "\n", start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			line++
			continue
		}
		if ch == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// R 4.0+ raw string r"(...)" / R"-(...)-"
		if (ch == 'r' || ch == 'R') && pos+2 < len(src) && (src[pos+1] == '"' || src[pos+1] == '\'') {
			if np, nl, ok := rLangScanRawString(src, pos, line); ok {
				toks = append(toks, rLangToken{kind: rLangTokString, val: src[pos:np], start: pos, end: np, line: line, depth: len(delimStack)})
				pos = np
				line = nl
				continue
			}
			return nil, false
		}

		// Regular strings and backtick identifiers
		if ch == '"' || ch == '\'' || ch == '`' {
			start := pos
			startLine := line
			pos++
			closed := false
			for pos < len(src) {
				c := src[pos]
				if c == '\\' {
					pos++
					if pos >= len(src) {
						return nil, false
					}
					if src[pos] == '\n' {
						line++
					}
					pos++
					continue
				}
				if c == '\n' {
					line++
				}
				if c == ch {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			kind := rLangTokString
			if ch == '`' {
				kind = rLangTokIdent
			}
			toks = append(toks, rLangToken{kind: kind, val: src[start:pos], start: start, end: pos, line: startLine, depth: len(delimStack)})
			continue
		}

		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, rLangToken{kind: rLangTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '}' {
			if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
				return nil, false
			}
			delimStack = delimStack[:len(delimStack)-1]
			toks = append(toks, rLangToken{kind: rLangTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack)})
			pos++
			continue
		}

		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, rLangToken{kind: rLangTokNumber, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		// R identifiers may contain dots (e.g. `my.func`, `.hidden`)
		if scriptIsIdentStart(ch) || (ch == '.' && pos+1 < len(src) && (scriptIsIdentStart(src[pos+1]) || src[pos+1] == '.')) {
			start := pos
			for pos < len(src) && (scriptIsIdentPart(src[pos]) || src[pos] == '.') {
				pos++
			}
			toks = append(toks, rLangToken{kind: rLangTokIdent, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack)})
			continue
		}

		pStart := pos
		pVal := rLangScanPunct(src, &pos)
		toks = append(toks, rLangToken{kind: rLangTokPunct, val: pVal, start: pStart, end: pos, line: line, depth: len(delimStack)})
	}

	if len(delimStack) > 0 {
		return nil, false
	}
	return toks, true
}

func rLangScanRawString(src string, pos, line int) (int, int, bool) {
	quote := src[pos+1]
	p := pos + 2
	dashes := 0
	for p < len(src) && src[p] == '-' {
		dashes++
		p++
	}
	if p >= len(src) {
		return 0, 0, false
	}
	open := src[p]
	if open != '(' && open != '[' && open != '{' {
		return 0, 0, false
	}
	closeSeq := string(scriptMatchingCloseDelim(open)) + strings.Repeat("-", dashes) + string(quote)
	p++
	idx := strings.Index(src[p:], closeSeq)
	if idx < 0 {
		return 0, 0, false
	}
	endPos := p + idx + len(closeSeq)
	line += strings.Count(src[p:endPos], "\n")
	return endPos, line, true
}

func rLangScanPunct(src string, pos *int) string {
	rem := src[*pos:]
	// Special infix operators `%...%`
	if rem[0] == '%' {
		if idx := strings.IndexByte(rem[1:], '%'); idx >= 0 && !strings.Contains(rem[1:idx+1], "\n") {
			*pos += idx + 2
			return rem[:idx+2]
		}
	}
	for _, op := range []string{"<<-", "->>", ":::", "<-", "->", "::", "==", "!=", "<=", ">=", "&&", "||", "|>"} {
		if strings.HasPrefix(rem, op) {
			*pos += len(op)
			return op
		}
	}
	s := src[*pos : *pos+1]
	*pos++
	return s
}

type rLangParsedFile struct {
	src        string
	header     string
	libRaw     string
	libs       []systemsDecl
	bodyOffset int
	decls      []systemsDecl
	imperative []string
	footer     string
	hasFloat   bool
	hasDupLib  bool
	hasDupDecl bool
}

func rLangIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

func parseRLangFile(src string) (*rLangParsedFile, bool) {
	toks, ok := rLangLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &rLangParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]rLangToken, len(lines))
	for _, tk := range toks {
		if tk.kind == rLangTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	headerEndLine := 0
	if strings.HasPrefix(lines[0].text, "#!") {
		headerEndLine = 1
		res.header = src[:lines[0].end]
	}

	// Leading contiguous library(...) / require(...) block.
	libStartLine := -1
	libEndLine := headerEndLine
	seenLibs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		lt := lineToks[scanLine]
		if len(lt) == 0 {
			scanLine++
			continue
		}
		if len(lt) >= 4 && lt[0].kind == rLangTokIdent && (lt[0].val == "library" || lt[0].val == "require") &&
			lt[1].val == "(" && lt[len(lt)-1].val == ")" && lt[len(lt)-1].depth == 0 {
			minLine := headerEndLine
			if libStartLine >= 0 {
				minLine = libEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, rLangIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if libStartLine < 0 {
				libStartLine = attachStart
			}
			pkg := strings.Trim(lt[2].val, `"'`)
			key := lt[0].val + ":" + pkg
			if _, dup := seenLibs[key]; dup {
				res.hasDupLib = true
			}
			seenLibs[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[scanLine].end]
			res.libs = append(res.libs, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[scanLine].end,
			})
			libEndLine = scanLine + 1
			scanLine++
			continue
		}
		break
	}
	if libStartLine >= 0 {
		res.libRaw = src[lines[libStartLine].start:lines[libEndLine-1].end]
		if libStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[libStartLine].start]) != "" {
			res.header = src[:lines[libStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[libEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Top-level `name <- function(...) { ... }` / `name = function(...) { ... }`
	seenKeys := map[string]struct{}{}
	minLine := libEndLine
	impIdx := 0
	i := libEndLine
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		if lt[0].depth != 0 {
			return nil, false
		}
		if len(lt) >= 4 && lt[0].kind == rLangTokIdent && (lt[1].val == "<-" || lt[1].val == "=") &&
			lt[2].kind == rLangTokIdent && lt[2].val == "function" {
			endIdx := rLangFindExprEndLine(lineToks, i, len(lines))
			if endIdx < i {
				return nil, false
			}
			key := "fn:" + lt[0].val
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rLangIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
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

		// Non-function top-level statement.
		endIdx := rLangFindExprEndLine(lineToks, i, len(lines))
		if endIdx < i {
			return nil, false
		}
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, rLangIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := src[declStart:declEnd]
		res.imperative = append(res.imperative, normalizeSystemsSrc(src[lines[i].start:declEnd]))
		impIdx++
		res.decls = append(res.decls, systemsDecl{
			key:     fmt.Sprintf("imp:%d", impIdx),
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endIdx + 1
		i = endIdx + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func rLangFindExprEndLine(lineToks [][]rLangToken, startLine, endLine int) int {
	for j := startLine; j < endLine; j++ {
		lt := lineToks[j]
		if len(lt) == 0 {
			continue
		}
		last := lt[len(lt)-1]
		br := last.depth
		if last.kind == rLangTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
			br++
		}
		if br == 0 {
			// Check if next non-empty line starts with `{` right after `function(...)` header.
			if j == startLine && last.val == ")" && j+1 < endLine && len(lineToks[j+1]) > 0 && lineToks[j+1][0].val == "{" {
				continue
			}
			return j
		}
	}
	return -1
}

func mergeRLangAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseRLangFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseRLangFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseRLangFile(tStr)
	if !ok {
		return nil, false
	}
	if b.hasDupLib || o.hasDupLib || t.hasDupLib {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedLibs, ok := scriptMergeDirectiveItems(b.libRaw, o.libRaw, t.libRaw, b.libs, o.libs, t.libs, "\n")
	if !ok {
		return nil, false
	}

	if scriptSlicesEqual(b.imperative, o.imperative) && scriptSlicesEqual(b.imperative, t.imperative) {
		if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
			assembled := scriptAssembleSections(string(mergedHeader), mergedLibs, string(mergedBody))
			if _, ok := rLangLex(string(assembled)); ok {
				if _, valid := validateRLangMerged(base, ours, theirs, assembled); valid {
					return tsPyRestoreLineEndings(assembled, useCRLF), true
				}
			}
		}
	} else {
		// Top-level imperative statements changed; only allow clean Stage 1 if ONLY libs conflicted and imperative was single-sided?
		// Fail safe on any imperative mutation conflict.
		return nil, false
	}

	if b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, nil)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedLibs, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseRLangFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateRLangMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "r: merged output is not valid UTF-8 text", false
	}
	if _, ok := rLangLex(bStr); !ok {
		return "", true
	}
	if _, ok := rLangLex(mStr); !ok {
		return "r: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseRLangFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseRLangFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseRLangFile(oStr)
			_, tOK := parseRLangFile(tStr)
			if oOK && tOK {
				return "r: merged output failed structural parse", false
			}
		}
		return "", true
	}
	countR := func(f *rLangParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			if strings.HasPrefix(d.key, "fn:") {
				c[d.key]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countR(bParsed), countR(mParsed)); found {
		return fmt.Sprintf("r: duplicate function %q", dup), false
	}
	return "", true
}

// ===========================================================================
// 6. MATLAB (.m)
// ===========================================================================

type matlabTokKind int

const (
	matlabTokIdent matlabTokKind = iota
	matlabTokNumber
	matlabTokString
	matlabTokPunct
	matlabTokNewline
)

type matlabToken struct {
	kind       matlabTokKind
	val        string
	start      int
	end        int
	line       int
	afterDot   bool
	depth      int
	blockDepth int
	opensBlock bool
	closesBlk  bool
}

func matlabLex(src string) ([]matlabToken, bool) {
	var toks []matlabToken
	var delimStack []byte
	blockDepth := 0
	pos := 0
	line := 0
	atLineStart := true
	var prevTok *matlabToken

	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '\n' {
			toks = append(toks, matlabToken{
				kind:       matlabTokNewline,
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
			continue
		}

		// Block comment %{ ... %} alone on line
		if atLineStart && ch == '%' && pos+1 < len(src) && src[pos+1] == '{' {
			nl := strings.IndexByte(src[pos:], '\n')
			rest := ""
			if nl < 0 {
				rest = src[pos+2:]
			} else {
				rest = src[pos+2 : pos+nl]
			}
			if strings.TrimSpace(rest) == "" {
				if nl < 0 {
					return nil, false
				}
				pos += nl + 1
				line++
				blkCmtDepth := 1
				for pos < len(src) && blkCmtDepth > 0 {
					nl2 := strings.IndexByte(src[pos:], '\n')
					var seg string
					if nl2 < 0 {
						seg = src[pos:]
						pos = len(src)
					} else {
						seg = src[pos : pos+nl2]
						pos += nl2 + 1
						line++
					}
					tr := strings.TrimSpace(seg)
					if tr == "%{" {
						blkCmtDepth++
					} else if tr == "%}" {
						blkCmtDepth--
					}
				}
				if blkCmtDepth != 0 {
					return nil, false
				}
				atLineStart = true
				continue
			}
		}

		// Single-line comment %
		if ch == '%' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		// Line continuation `...`
		if ch == '.' && pos+2 < len(src) && src[pos+1] == '.' && src[pos+2] == '.' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			if pos < len(src) && src[pos] == '\n' {
				pos++
				line++
			}
			continue
		}

		atLineStart = false

		// Double-quoted string "..." (escaped as "")
		if ch == '"' {
			start := pos
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\n' {
					return nil, false
				}
				if src[pos] == '"' {
					if pos+1 < len(src) && src[pos+1] == '"' {
						pos += 2
						continue
					}
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, matlabToken{kind: matlabTokString, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Single quote: transpose operator vs char vector '...'
		if ch == '\'' {
			isTranspose := prevTok != nil && (prevTok.kind == matlabTokIdent || prevTok.kind == matlabTokNumber ||
				(prevTok.kind == matlabTokPunct && (prevTok.val == ")" || prevTok.val == "]" || prevTok.val == "}" || prevTok.val == "." || prevTok.val == "'")))
			if isTranspose {
				toks = append(toks, matlabToken{kind: matlabTokPunct, val: "'", start: pos, end: pos + 1, line: line, depth: len(delimStack), blockDepth: blockDepth})
				prevTok = &toks[len(toks)-1]
				pos++
				continue
			}
			start := pos
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\n' {
					return nil, false
				}
				if src[pos] == '\'' {
					if pos+1 < len(src) && src[pos+1] == '\'' {
						pos += 2
						continue
					}
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, matlabToken{kind: matlabTokString, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			continue
		}

		if ch == '(' || ch == '[' || ch == '{' {
			toks = append(toks, matlabToken{kind: matlabTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack), blockDepth: blockDepth})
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
			toks = append(toks, matlabToken{kind: matlabTokPunct, val: src[pos : pos+1], start: pos, end: pos + 1, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			pos++
			continue
		}

		if ch >= '0' && ch <= '9' {
			start := pos
			pos = scanPyNumber(src, pos)
			toks = append(toks, matlabToken{kind: matlabTokNumber, val: src[start:pos], start: start, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
			prevTok = &toks[len(toks)-1]
			continue
		}

		if scriptIsIdentStart(ch) {
			start := pos
			for pos < len(src) && scriptIsIdentPart(src[pos]) {
				pos++
			}
			val := src[start:pos]
			afterDot := prevTok != nil && prevTok.kind == matlabTokPunct && prevTok.val == "."
			opens := false
			closes := false
			curBlk := blockDepth
			if !afterDot && len(delimStack) == 0 {
				switch val {
				case "function", "classdef", "properties", "methods", "events", "enumeration",
					"if", "for", "parfor", "while", "switch", "try", "spmd":
					// Only treat properties/methods/events/enumeration as block openers when at start of statement inside classdef (blockDepth >= 1).
					if (val == "properties" || val == "methods" || val == "events" || val == "enumeration") &&
						(blockDepth == 0 || (prevTok != nil && prevTok.kind != matlabTokNewline && prevTok.val != ";")) {
						// Variable or function call named properties/methods
					} else {
						opens = true
						blockDepth++
					}
				case "end":
					if blockDepth <= 0 {
						return nil, false
					}
					closes = true
					blockDepth--
					curBlk = blockDepth
				}
			}
			toks = append(toks, matlabToken{
				kind:       matlabTokIdent,
				val:        val,
				start:      start,
				end:        pos,
				line:       line,
				afterDot:   afterDot,
				depth:      len(delimStack),
				blockDepth: curBlk,
				opensBlock: opens,
				closesBlk:  closes,
			})
			prevTok = &toks[len(toks)-1]
			continue
		}

		// Punctuation (reject Objective-C `@interface` / `#import` cleanly via lexer or parser)
		pStart := pos
		pos++
		toks = append(toks, matlabToken{kind: matlabTokPunct, val: src[pStart:pos], start: pStart, end: pos, line: line, depth: len(delimStack), blockDepth: blockDepth})
		prevTok = &toks[len(toks)-1]
	}

	if len(delimStack) > 0 || blockDepth != 0 {
		return nil, false
	}
	return toks, true
}

type matlabContainerMeta struct {
	kind           string // "classdef", "methods", "properties"
	headerLine     string
	headerNorm     string
	endLineText    string
	src            string
	relHeaderStart int
	relBodyStart   int
	relEndStart    int
}

type matlabParsedFile struct {
	src        string
	decls      []systemsDecl
	imperative []string
	footer     string
	hasFloat   bool
	hasDupDecl bool
}

func matlabIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "%")
}

func matlabFindBlockEndLine(lineToks [][]matlabToken, startLine, endLine, baseBlk int) (int, bool) {
	for j := startLine; j < endLine; j++ {
		for _, tk := range lineToks[j] {
			if tk.closesBlk && tk.blockDepth == baseBlk {
				return j, true
			}
		}
	}
	return -1, false
}

func matlabParseFunctionName(lt []matlabToken) (string, bool) {
	// `function y = foo(x)`, `function [a, b] = foo(x)`, `function foo(x)`, `function foo`
	eqIdx := -1
	for k := 1; k < len(lt); k++ {
		if lt[k].depth == 0 && lt[k].kind == matlabTokPunct && lt[k].val == "=" {
			eqIdx = k
			break
		}
	}
	nameIdx := 1
	if eqIdx > 0 {
		nameIdx = eqIdx + 1
	}
	if nameIdx >= len(lt) || lt[nameIdx].kind != matlabTokIdent {
		return "", false
	}
	name := lt[nameIdx].val
	// Support `get.prop` / `set.prop`
	if nameIdx+2 < len(lt) && lt[nameIdx+1].val == "." && lt[nameIdx+2].kind == matlabTokIdent {
		name += "." + lt[nameIdx+2].val
	}
	return name, true
}

func matlabParseClassName(lt []matlabToken) (string, bool) {
	// `classdef Name` or `classdef (Sealed) Name < handle`
	k := 1
	if k < len(lt) && lt[k].val == "(" {
		for k < len(lt) && !(lt[k].val == ")" && lt[k].depth == 0) {
			k++
		}
		k++
	}
	if k >= len(lt) || lt[k].kind != matlabTokIdent {
		return "", false
	}
	return lt[k].val, true
}

func parseMatlabFile(src string) (*matlabParsedFile, bool) {
	toks, ok := matlabLex(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &matlabParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	lineToks := make([][]matlabToken, len(lines))
	for _, tk := range toks {
		if tk.kind == matlabTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}

	seenKeys := map[string]struct{}{}
	minLine := 0
	impIdx := 0
	i := 0
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		first := lt[0]
		if first.blockDepth != 0 || first.depth != 0 {
			return nil, false
		}
		if first.kind == matlabTokIdent && first.val == "classdef" {
			endIdx, ok := matlabFindBlockEndLine(lineToks, i, len(lines), 0)
			if !ok {
				return nil, false
			}
			clsName, ok := matlabParseClassName(lt)
			if !ok {
				return nil, false
			}
			key := "classdef:" + clsName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
				meta: matlabContainerMeta{
					kind:           "classdef",
					headerLine:     strings.TrimRight(lines[i].text, " \t"),
					headerNorm:     scriptNormSpaces(lines[i].text),
					endLineText:    strings.TrimRight(lines[endIdx].text, " \t"),
					src:            declSrc,
					relHeaderStart: lines[i].start - declStart,
					relBodyStart:   lines[i].end - declStart,
					relEndStart:    lines[endIdx].start - declStart,
				},
			})
			minLine = endIdx + 1
			i = endIdx + 1
			continue
		}
		if first.kind == matlabTokIdent && first.val == "function" {
			endIdx, ok := matlabFindBlockEndLine(lineToks, i, len(lines), 0)
			if !ok {
				return nil, false
			}
			fnName, ok := matlabParseFunctionName(lt)
			if !ok {
				return nil, false
			}
			key := "fn:" + fnName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if _, dup := seenKeys[key]; dup {
				res.hasDupDecl = true
			}
			seenKeys[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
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

		// Top-level imperative statement (script-style .m file).
		endIdx := i
		if first.opensBlock {
			var found bool
			endIdx, found = matlabFindBlockEndLine(lineToks, i, len(lines), 0)
			if !found {
				return nil, false
			}
		} else {
			for endIdx < len(lines) {
				le := lineToks[endIdx]
				if len(le) == 0 {
					endIdx++
					continue
				}
				last := le[len(le)-1]
				br := last.depth
				if last.kind == matlabTokPunct && (last.val == "(" || last.val == "[" || last.val == "{") {
					br++
				}
				if br == 0 && last.blockDepth == 0 {
					break
				}
				endIdx++
			}
			if endIdx >= len(lines) {
				return nil, false
			}
		}
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := src[declStart:declEnd]
		res.imperative = append(res.imperative, normalizeSystemsSrc(src[lines[i].start:declEnd]))
		impIdx++
		res.decls = append(res.decls, systemsDecl{
			key:     fmt.Sprintf("imp:%d", impIdx),
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endIdx + 1
		i = endIdx + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func parseMatlabClassdefBody(body string) (decls []systemsDecl, footer string, hasFloat, hasDup, ok bool) {
	// Wrap body in synthetic classdef so properties/methods/events/enumeration open blocks.
	wrapped := "classdef _\n" + body + "end\n"
	toks, ok := matlabLex(wrapped)
	if !ok {
		return nil, "", false, false, false
	}
	lines := scriptSplitLines(body)
	lineToks := make([][]matlabToken, len(lines))
	for _, tk := range toks {
		if tk.kind == matlabTokNewline {
			continue
		}
		ln := tk.line - 1
		if ln < 0 || ln >= len(lines) {
			continue
		}
		lineToks[ln] = append(lineToks[ln], tk)
	}
	seenKeys := map[string]struct{}{}
	minLine := 0
	i := 0
	for i < len(lines) {
		lt := lineToks[i]
		if len(lt) == 0 {
			i++
			continue
		}
		first := lt[0]
		if first.kind != matlabTokIdent || (first.val != "properties" && first.val != "methods" && first.val != "events" && first.val != "enumeration") {
			return nil, "", false, false, false
		}
		endIdx, ok := matlabFindBlockEndLine(lineToks, i, len(lines), 1)
		if !ok {
			return nil, "", false, false, false
		}
		hdrNorm := scriptNormSpaces(lines[i].text)
		key := "sec:" + hdrNorm
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
		if floating {
			hasFloat = true
		}
		if _, dup := seenKeys[key]; dup {
			hasDup = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := body[declStart:declEnd]
		var meta any
		if first.val == "methods" || first.val == "properties" {
			meta = matlabContainerMeta{
				kind:           first.val,
				headerLine:     strings.TrimRight(lines[i].text, " \t"),
				headerNorm:     hdrNorm,
				endLineText:    strings.TrimRight(lines[endIdx].text, " \t"),
				src:            declSrc,
				relHeaderStart: lines[i].start - declStart,
				relBodyStart:   lines[i].end - declStart,
				relEndStart:    lines[endIdx].start - declStart,
			}
		}
		decls = append(decls, systemsDecl{
			key:     key,
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
			meta:    meta,
		})
		minLine = endIdx + 1
		i = endIdx + 1
	}
	if minLine < len(lines) {
		tail := body[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			footer = tail
		}
	}
	return decls, footer, hasFloat, hasDup, true
}

func parseMatlabPropertiesBody(body string) (decls []systemsDecl, footer string, hasFloat, hasDup, ok bool) {
	toks, ok := matlabLex(body)
	if !ok {
		return nil, "", false, false, false
	}
	lines := scriptSplitLines(body)
	lineToks := make([][]matlabToken, len(lines))
	for _, tk := range toks {
		if tk.kind == matlabTokNewline || tk.line < 0 || tk.line >= len(lines) {
			continue
		}
		lineToks[tk.line] = append(lineToks[tk.line], tk)
	}
	seenKeys := map[string]struct{}{}
	minLine := 0
	for i := 0; i < len(lines); i++ {
		lt := lineToks[i]
		if len(lt) == 0 {
			continue
		}
		if lt[0].kind != matlabTokIdent || lt[0].depth != 0 {
			return nil, "", false, false, false
		}
		endIdx := i
		for endIdx < len(lines) {
			le := lineToks[endIdx]
			if len(le) > 0 && le[len(le)-1].depth == 0 {
				break
			}
			endIdx++
		}
		if endIdx >= len(lines) {
			return nil, "", false, false, false
		}
		key := "prop:" + lt[0].val
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, matlabIsCommentLine)
		if floating {
			hasFloat = true
		}
		if _, dup := seenKeys[key]; dup {
			hasDup = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := body[declStart:declEnd]
		decls = append(decls, systemsDecl{
			key:     key,
			symbols: []string{key},
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endIdx + 1
		i = endIdx
	}
	if minLine < len(lines) {
		tail := body[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			footer = tail
		}
	}
	return decls, footer, hasFloat, hasDup, true
}

func matlabMergeContainer(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(matlabContainerMeta)
	om, ok2 := o.meta.(matlabContainerMeta)
	tm, ok3 := t.meta.(matlabContainerMeta)
	if !ok1 || !ok2 || !ok3 || bm.kind != om.kind || bm.kind != tm.kind {
		return systemsDecl{}, false
	}
	if bm.headerNorm != om.headerNorm || bm.headerNorm != tm.headerNorm {
		return systemsDecl{}, false
	}
	bLead := bm.src[:bm.relHeaderStart]
	oLead := om.src[:om.relHeaderStart]
	tLead := tm.src[:tm.relHeaderStart]
	mergedLead, leadClean := diffutil.Merge3([]byte(bLead), []byte(oLead), []byte(tLead), "ours", "theirs")
	if !leadClean {
		return systemsDecl{}, false
	}

	bBody := bm.src[bm.relBodyStart:bm.relEndStart]
	oBody := om.src[om.relBodyStart:om.relEndStart]
	tBody := tm.src[tm.relBodyStart:tm.relEndStart]

	var bInner, oInner, tInner []systemsDecl
	var bFoot, oFoot, tFoot string
	var cb func(b, o, t systemsDecl) (systemsDecl, bool)

	switch bm.kind {
	case "classdef":
		var f1, f2, f3, d1, d2, d3, ok1, ok2, ok3 bool
		bInner, bFoot, f1, d1, ok1 = parseMatlabClassdefBody(bBody)
		oInner, oFoot, f2, d2, ok2 = parseMatlabClassdefBody(oBody)
		tInner, tFoot, f3, d3, ok3 = parseMatlabClassdefBody(tBody)
		if !ok1 || !ok2 || !ok3 || f1 || f2 || f3 || d1 || d2 || d3 {
			return systemsDecl{}, false
		}
		cb = matlabMergeContainer
	case "methods":
		bf, ok1 := parseMatlabFile(bBody)
		of, ok2 := parseMatlabFile(oBody)
		tf, ok3 := parseMatlabFile(tBody)
		if !ok1 || !ok2 || !ok3 || bf.hasFloat || of.hasFloat || tf.hasFloat ||
			bf.hasDupDecl || of.hasDupDecl || tf.hasDupDecl ||
			len(bf.imperative) > 0 || len(of.imperative) > 0 || len(tf.imperative) > 0 {
			return systemsDecl{}, false
		}
		bInner, oInner, tInner = bf.decls, of.decls, tf.decls
		bFoot, oFoot, tFoot = bf.footer, of.footer, tf.footer
	case "properties":
		var f1, f2, f3, d1, d2, d3, ok1, ok2, ok3 bool
		bInner, bFoot, f1, d1, ok1 = parseMatlabPropertiesBody(bBody)
		oInner, oFoot, f2, d2, ok2 = parseMatlabPropertiesBody(oBody)
		tInner, tFoot, f3, d3, ok3 = parseMatlabPropertiesBody(tBody)
		if !ok1 || !ok2 || !ok3 || f1 || f2 || f3 || d1 || d2 || d3 {
			return systemsDecl{}, false
		}
	default:
		return systemsDecl{}, false
	}

	mergedInner, ok := mergeSystemsDecls(bInner, oInner, tInner, cb)
	if !ok {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bFoot), []byte(oFoot), []byte(tFoot), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}
	sep := scriptDetectDeclSep(bBody, bInner)
	var buf strings.Builder
	buf.Write(mergedLead)
	buf.WriteString(bm.headerLine)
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
	return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeMatlabAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseMatlabFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseMatlabFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseMatlabFile(tStr)
	if !ok {
		return nil, false
	}
	// Fail safe on script-style .m files when top-level imperative statements changed.
	if !scriptSlicesEqual(b.imperative, o.imperative) || !scriptSlicesEqual(b.imperative, t.imperative) {
		return nil, false
	}
	if b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, matlabMergeContainer)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseMatlabFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateMatlabMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "matlab: merged output is not valid UTF-8 text", false
	}
	if _, ok := matlabLex(bStr); !ok {
		return "", true
	}
	if _, ok := matlabLex(mStr); !ok {
		return "matlab: merged output has syntax or unbalanced end/delimiter error", false
	}
	bParsed, bOK := parseMatlabFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseMatlabFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseMatlabFile(oStr)
			_, tOK := parseMatlabFile(tStr)
			if oOK && tOK {
				return "matlab: merged output failed structural parse", false
			}
		}
		return "", true
	}
	bCounts := collectMatlabDeclCounts(bParsed.decls)
	mCounts := collectMatlabDeclCounts(mParsed.decls)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("matlab: duplicate definition %q", dup), false
	}
	return "", true
}

func collectMatlabDeclCounts(decls []systemsDecl) map[string]int {
	counts := map[string]int{}
	for _, d := range decls {
		if strings.HasPrefix(d.key, "fn:") || strings.HasPrefix(d.key, "classdef:") {
			counts[d.key]++
		}
		if cm, ok := d.meta.(matlabContainerMeta); ok && cm.kind == "classdef" && cm.relEndStart > cm.relBodyStart {
			if secs, _, _, _, ok := parseMatlabClassdefBody(cm.src[cm.relBodyStart:cm.relEndStart]); ok {
				for _, sec := range secs {
					if sm, ok := sec.meta.(matlabContainerMeta); ok && sm.kind == "methods" && sm.relEndStart > sm.relBodyStart {
						if mf, ok := parseMatlabFile(sm.src[sm.relBodyStart:sm.relEndStart]); ok {
							for _, m := range mf.decls {
								if strings.HasPrefix(m.key, "fn:") {
									counts[d.key+"::"+m.key]++
								}
							}
						}
					}
					if sm, ok := sec.meta.(matlabContainerMeta); ok && sm.kind == "properties" && sm.relEndStart > sm.relBodyStart {
						if props, _, _, _, ok := parseMatlabPropertiesBody(sm.src[sm.relBodyStart:sm.relEndStart]); ok {
							for _, p := range props {
								counts[d.key+"::"+p.key]++
							}
						}
					}
				}
			}
		}
	}
	return counts
}

// ===========================================================================
// 7. Fortran (.f, .for, .f90)
// ===========================================================================

type fortranTokKind int

const (
	fortranTokIdent fortranTokKind = iota
	fortranTokNumber
	fortranTokString
	fortranTokPunct
	fortranTokNewline
)

type fortranToken struct {
	kind  fortranTokKind
	val   string // original case
	lower string // lowercase
	start int
	end   int
	line  int
	depth int
}

type fortranLogicalLine struct {
	startLine int
	endLine   int
	tokens    []fortranToken
}

func isFortranFixedForm(filePath string) bool {
	ext := strings.ToLower(path.Ext(filePath))
	return ext == ".f" || ext == ".for"
}

func fortranLexLines(src string, fixedForm bool) ([]fortranLogicalLine, int, bool) {
	lines := scriptSplitLines(src)
	var logical []fortranLogicalLine
	var delimStack []byte

	i := 0
	for i < len(lines) {
		startLine := i
		var toks []fortranToken
		continued := false

		for i < len(lines) {
			txt := lines[i].text
			// Fixed-form comment line: C, c, *, D, d in column 0.
			if fixedForm && len(txt) > 0 && (txt[0] == 'c' || txt[0] == 'C' || txt[0] == '*' || txt[0] == 'd' || txt[0] == 'D') {
				if !continued {
					break
				}
				i++
				continue
			}

			pos := 0
			lineContinued := false
			// Skip leading '&' on free-form continuation line.
			if continued && !fixedForm {
				for pos < len(txt) && (txt[pos] == ' ' || txt[pos] == '\t') {
					pos++
				}
				if pos < len(txt) && txt[pos] == '&' {
					pos++
				}
			}

			for pos < len(txt) {
				ch := txt[pos]
				if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
					pos++
					continue
				}
				if ch == '!' {
					break
				}
				if ch == '&' && !fixedForm {
					// Check only whitespace/comment follows '&'.
					rest := strings.TrimSpace(txt[pos+1:])
					if rest == "" || strings.HasPrefix(rest, "!") {
						lineContinued = true
						break
					}
				}
				if ch == '\'' || ch == '"' {
					start := pos
					pos++
					closed := false
					for pos < len(txt) {
						if txt[pos] == ch {
							if pos+1 < len(txt) && txt[pos+1] == ch {
								pos += 2
								continue
							}
							pos++
							closed = true
							break
						}
						pos++
					}
					if !closed {
						return nil, 0, false
					}
					v := txt[start:pos]
					toks = append(toks, fortranToken{kind: fortranTokString, val: v, lower: strings.ToLower(v), start: lines[i].start + start, end: lines[i].start + pos, line: i, depth: len(delimStack)})
					continue
				}
				if ch == '(' || ch == '[' {
					toks = append(toks, fortranToken{kind: fortranTokPunct, val: txt[pos : pos+1], lower: txt[pos : pos+1], start: lines[i].start + pos, end: lines[i].start + pos + 1, line: i, depth: len(delimStack)})
					delimStack = append(delimStack, scriptMatchingCloseDelim(ch))
					pos++
					continue
				}
				if ch == ')' || ch == ']' {
					if len(delimStack) == 0 || delimStack[len(delimStack)-1] != ch {
						return nil, 0, false
					}
					delimStack = delimStack[:len(delimStack)-1]
					toks = append(toks, fortranToken{kind: fortranTokPunct, val: txt[pos : pos+1], lower: txt[pos : pos+1], start: lines[i].start + pos, end: lines[i].start + pos + 1, line: i, depth: len(delimStack)})
					pos++
					continue
				}
				if ch >= '0' && ch <= '9' {
					start := pos
					for pos < len(txt) && ((txt[pos] >= '0' && txt[pos] <= '9') || txt[pos] == '.' || txt[pos] == 'e' || txt[pos] == 'E' || txt[pos] == 'd' || txt[pos] == 'D' || txt[pos] == '_') {
						pos++
					}
					v := txt[start:pos]
					toks = append(toks, fortranToken{kind: fortranTokNumber, val: v, lower: strings.ToLower(v), start: lines[i].start + start, end: lines[i].start + pos, line: i, depth: len(delimStack)})
					continue
				}
				if scriptIsIdentStart(ch) {
					start := pos
					for pos < len(txt) && scriptIsIdentPart(txt[pos]) {
						pos++
					}
					v := txt[start:pos]
					toks = append(toks, fortranToken{kind: fortranTokIdent, val: v, lower: strings.ToLower(v), start: lines[i].start + start, end: lines[i].start + pos, line: i, depth: len(delimStack)})
					continue
				}
				// Punctuation (::, =>, ==, /=, <=, >=)
				pStart := pos
				if pos+1 < len(txt) {
					two := txt[pos : pos+2]
					if two == "::" || two == "=>" || two == "==" || two == "/=" || two == "<=" || two == ">=" || two == "**" {
						pos += 2
						toks = append(toks, fortranToken{kind: fortranTokPunct, val: two, lower: two, start: lines[i].start + pStart, end: lines[i].start + pos, line: i, depth: len(delimStack)})
						continue
					}
				}
				pos++
				toks = append(toks, fortranToken{kind: fortranTokPunct, val: txt[pStart:pos], lower: txt[pStart:pos], start: lines[i].start + pStart, end: lines[i].start + pos, line: i, depth: len(delimStack)})
			}

			if !lineContinued {
				break
			}
			continued = true
			i++
		}

		if len(toks) > 0 {
			logical = append(logical, fortranLogicalLine{startLine: startLine, endLine: i, tokens: toks})
		}
		i++
	}

	if len(delimStack) > 0 {
		return nil, 0, false
	}

	// Verify block depth balance across logical lines.
	depth := 0
	for _, ll := range logical {
		delta, ok := fortranLineBlockDelta(ll.tokens)
		if !ok {
			return nil, 0, false
		}
		depth += delta
		if depth < 0 {
			return nil, 0, false
		}
	}
	if depth != 0 {
		return nil, 0, false
	}
	return logical, len(lines), true
}

func fortranSkipLabel(toks []fortranToken) []fortranToken {
	if len(toks) > 0 && toks[0].kind == fortranTokNumber {
		return toks[1:]
	}
	// Named construct `label: do ...`
	if len(toks) >= 2 && toks[0].kind == fortranTokIdent && toks[1].val == ":" {
		return toks[2:]
	}
	return toks
}

func fortranIsEndStmt(toks []fortranToken) (kind string, isEnd bool) {
	t := fortranSkipLabel(toks)
	if len(t) == 0 || t[0].kind != fortranTokIdent {
		return "", false
	}
	w := t[0].lower
	if w == "end" {
		if len(t) >= 2 && t[1].kind == fortranTokIdent {
			switch t[1].lower {
			case "module", "program", "subroutine", "function", "interface", "do",
				"select", "block", "associate", "critical", "enum", "type", "if", "where", "forall":
				return t[1].lower, true
			}
		}
		return "end", true
	}
	for _, fused := range []string{
		"endmodule", "endprogram", "endsubroutine", "endfunction", "endinterface",
		"enddo", "endselect", "endblock", "endassociate", "endcritical", "endenum",
		"endtype", "endif", "endwhere", "endforall",
	} {
		if w == fused {
			return strings.TrimPrefix(fused, "end"), true
		}
	}
	return "", false
}

func fortranParseUnitHeader(toks []fortranToken) (kind, name string, ok bool) {
	t := fortranSkipLabel(toks)
	if len(t) < 2 {
		return "", "", false
	}
	if t[0].kind == fortranTokIdent {
		switch t[0].lower {
		case "module":
			if t[1].kind == fortranTokIdent && t[1].lower != "procedure" {
				return "module", t[1].lower, true
			}
			return "", "", false
		case "program":
			if t[1].kind == fortranTokIdent {
				return "program", t[1].lower, true
			}
			return "", "", false
		}
	}
	// Subroutine or function (may have prefixes: pure, elemental, recursive, impure, integer, real(8), type(foo), etc.)
	for k := 0; k+1 < len(t); k++ {
		if t[k].depth != 0 || t[k].kind != fortranTokIdent {
			continue
		}
		if t[k].lower == "subroutine" || t[k].lower == "function" {
			// Guard against `end subroutine` / `end function`
			if k > 0 && t[k-1].lower == "end" {
				return "", "", false
			}
			if t[k+1].kind == fortranTokIdent {
				return t[k].lower, t[k+1].lower, true
			}
		}
	}
	return "", "", false
}

func fortranLineBlockDelta(toks []fortranToken) (int, bool) {
	if _, isEnd := fortranIsEndStmt(toks); isEnd {
		return -1, true
	}
	if _, _, ok := fortranParseUnitHeader(toks); ok {
		return 1, true
	}
	t := fortranSkipLabel(toks)
	if len(t) == 0 || t[0].kind != fortranTokIdent {
		return 0, true
	}
	switch t[0].lower {
	case "else":
		// `else` or `else if (...) then` does not change block depth.
		return 0, true
	case "if":
		// Multi-line `if (...) then` opens a block; single-line `if (x) call foo()` does not.
		if t[len(t)-1].kind == fortranTokIdent && t[len(t)-1].lower == "then" {
			return 1, true
		}
		return 0, true
	case "do":
		// Labeled `do 10 i = 1, n` is legacy fixed-form without `end do`; only unlabeled `do` opens an end-do block.
		if len(t) >= 2 && t[1].kind == fortranTokNumber {
			return 0, true
		}
		return 1, true
	case "select":
		if len(t) >= 2 && (t[1].lower == "case" || t[1].lower == "type" || t[1].lower == "rank") {
			return 1, true
		}
	case "interface", "block", "associate", "critical", "enum":
		return 1, true
	case "type":
		// `type :: foo`, `type, extends(bar) :: foo`, `type foo` open a block; `type(foo) :: x` does not!
		if len(t) >= 2 && t[1].val != "(" {
			return 1, true
		}
	case "where", "forall":
		// Block form has nothing after the closing `)` of the header mask.
		closeIdx := -1
		for k := 1; k < len(t); k++ {
			if t[k].val == ")" && t[k].depth == 0 {
				closeIdx = k
				break
			}
		}
		if closeIdx > 0 && closeIdx == len(t)-1 {
			return 1, true
		}
	}
	return 0, true
}

func fortranIsCommentLine(line string, fixedForm bool) bool {
	tr := strings.TrimSpace(line)
	if strings.HasPrefix(tr, "!") {
		return true
	}
	if fixedForm && len(line) > 0 && (line[0] == 'c' || line[0] == 'C' || line[0] == '*' || line[0] == 'd' || line[0] == 'D') {
		return true
	}
	return false
}

type fortranModuleMeta struct {
	headerLine     string
	headerNorm     string
	endLineText    string
	src            string
	relHeaderStart int
	relBodyStart   int
	relEndStart    int
	fixedForm      bool
}

type fortranParsedFile struct {
	src           string
	fixedForm     bool
	useRaw        string
	uses          []systemsDecl
	bodyOffset    int
	decls         []systemsDecl
	footer        string
	hasImperative bool
	hasFloat      bool
	hasDupUse     bool
	hasDupDecl    bool
}

func parseFortranTopLevel(src string, fixedForm bool) (*fortranParsedFile, bool) {
	logical, _, ok := fortranLexLines(src, fixedForm)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &fortranParsedFile{src: src, fixedForm: fixedForm}
	if len(lines) == 0 {
		return res, true
	}

	isCmt := func(l string) bool { return fortranIsCommentLine(l, fixedForm) }

	// Optional leading top-level `use ...` statements.
	useStartLine := -1
	useEndLine := 0
	seenUses := map[string]struct{}{}
	li := 0
	for li < len(logical) {
		ll := logical[li]
		t := fortranSkipLabel(ll.tokens)
		if len(t) >= 2 && t[0].kind == fortranTokIdent && t[0].lower == "use" {
			minLine := 0
			if useStartLine >= 0 {
				minLine = useEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, ll.startLine, minLine, isCmt)
			if floating {
				res.hasFloat = true
			}
			if useStartLine < 0 {
				useStartLine = attachStart
			}
			key := "use:" + strings.ToLower(scriptNormSpaces(src[lines[ll.startLine].start:lines[ll.endLine].end]))
			if _, dup := seenUses[key]; dup {
				res.hasDupUse = true
			}
			seenUses[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[ll.endLine].end]
			res.uses = append(res.uses, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[ll.endLine].end,
			})
			useEndLine = ll.endLine + 1
			li++
			continue
		}
		break
	}
	if useStartLine >= 0 {
		res.useRaw = src[lines[useStartLine].start:lines[useEndLine-1].end]
		res.bodyOffset = lines[useEndLine-1].end
	}

	// Top-level program units: module, subroutine, function, program.
	seenKeys := map[string]struct{}{}
	minLine := useEndLine
	for li < len(logical) {
		ll := logical[li]
		kind, name, ok := fortranParseUnitHeader(ll.tokens)
		if !ok {
			res.hasImperative = true
			return res, true
		}
		// Find matching end statement at depth 0.
		depth := 1
		endLi := li + 1
		for endLi < len(logical) && depth > 0 {
			delta, ok := fortranLineBlockDelta(logical[endLi].tokens)
			if !ok {
				return nil, false
			}
			depth += delta
			if depth == 0 {
				break
			}
			endLi++
		}
		if depth != 0 || endLi >= len(logical) {
			return nil, false
		}
		endLineIdx := logical[endLi].endLine
		key := kind + ":" + name
		attachStart, floating := scriptAttachLeadingComments(lines, ll.startLine, minLine, isCmt)
		if floating {
			res.hasFloat = true
		}
		if _, dup := seenKeys[key]; dup {
			res.hasDupDecl = true
		}
		seenKeys[key] = struct{}{}
		declStart := lines[attachStart].start
		declEnd := lines[endLineIdx].end
		declSrc := src[declStart:declEnd]
		var meta any
		if kind == "module" {
			meta = fortranModuleMeta{
				headerLine:     strings.TrimRight(lines[ll.startLine].text, " \t"),
				headerNorm:     strings.ToLower(scriptNormSpaces(lines[ll.startLine].text)),
				endLineText:    strings.TrimRight(lines[endLineIdx].text, " \t"),
				src:            declSrc,
				relHeaderStart: lines[ll.startLine].start - declStart,
				relBodyStart:   lines[ll.endLine].end - declStart,
				relEndStart:    lines[logical[endLi].startLine].start - declStart,
				fixedForm:      fixedForm,
			}
		}
		res.decls = append(res.decls, systemsDecl{
			key:     key,
			symbols: []string{key},
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
			meta:    meta,
		})
		minLine = endLineIdx + 1
		li = endLi + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

type fortranModuleParts struct {
	useRaw      string
	uses        []systemsDecl
	hasDupUse   bool
	specRest    string
	hasContains bool
	containsLn  string
	subprogs    []systemsDecl
	footer      string
	hasFloat    bool
	hasDupSub   bool
}

func parseFortranModuleBody(body string, fixedForm bool) (*fortranModuleParts, bool) {
	logical, _, ok := fortranLexLines(body, fixedForm)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(body)
	isCmt := func(l string) bool { return fortranIsCommentLine(l, fixedForm) }
	parts := &fortranModuleParts{}
	if len(lines) == 0 {
		return parts, true
	}

	// Find top-level `contains` inside the module body.
	containsLi := -1
	depth := 0
	for idx, ll := range logical {
		if depth == 0 && len(ll.tokens) == 1 && ll.tokens[0].kind == fortranTokIdent && ll.tokens[0].lower == "contains" {
			containsLi = idx
			break
		}
		delta, ok := fortranLineBlockDelta(ll.tokens)
		if !ok {
			return nil, false
		}
		depth += delta
	}

	specEndLine := len(lines)
	if containsLi >= 0 {
		parts.hasContains = true
		parts.containsLn = strings.TrimRight(lines[logical[containsLi].startLine].text, " \t")
		specEndLine = logical[containsLi].startLine
	}

	// Leading `use` statements in specification part.
	useStartLine := -1
	useEndLine := 0
	seenUses := map[string]struct{}{}
	li := 0
	specLimitLi := len(logical)
	if containsLi >= 0 {
		specLimitLi = containsLi
	}
	for li < specLimitLi {
		ll := logical[li]
		t := fortranSkipLabel(ll.tokens)
		if len(t) >= 2 && t[0].kind == fortranTokIdent && t[0].lower == "use" {
			minLine := 0
			if useStartLine >= 0 {
				minLine = useEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, ll.startLine, minLine, isCmt)
			if floating {
				parts.hasFloat = true
			}
			if useStartLine < 0 {
				useStartLine = attachStart
			}
			key := "use:" + strings.ToLower(scriptNormSpaces(body[lines[ll.startLine].start:lines[ll.endLine].end]))
			if _, dup := seenUses[key]; dup {
				parts.hasDupUse = true
			}
			seenUses[key] = struct{}{}
			raw := body[lines[attachStart].start:lines[ll.endLine].end]
			parts.uses = append(parts.uses, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[ll.endLine].end,
			})
			useEndLine = ll.endLine + 1
			li++
			continue
		}
		break
	}
	specRestStart := 0
	if useStartLine >= 0 {
		parts.useRaw = body[lines[useStartLine].start:lines[useEndLine-1].end]
		specRestStart = lines[useEndLine-1].end
	}
	if specEndLine > 0 && specRestStart < lines[specEndLine-1].end {
		parts.specRest = body[specRestStart:lines[specEndLine-1].end]
	}

	// Subprograms after `contains`.
	if containsLi >= 0 {
		subBodyStart := lines[logical[containsLi].endLine].end
		subParsed, ok := parseFortranTopLevel(body[subBodyStart:], fixedForm)
		if !ok || subParsed.hasImperative || len(subParsed.uses) > 0 {
			return nil, false
		}
		parts.subprogs = subParsed.decls
		parts.footer = subParsed.footer
		if subParsed.hasFloat {
			parts.hasFloat = true
		}
		parts.hasDupSub = subParsed.hasDupDecl
	}
	return parts, true
}

func fortranMergeModule(b, o, t systemsDecl) (systemsDecl, bool) {
	bm, ok1 := b.meta.(fortranModuleMeta)
	om, ok2 := o.meta.(fortranModuleMeta)
	tm, ok3 := t.meta.(fortranModuleMeta)
	if !ok1 || !ok2 || !ok3 || bm.headerNorm != om.headerNorm || bm.headerNorm != tm.headerNorm {
		return systemsDecl{}, false
	}
	bLead := bm.src[:bm.relHeaderStart]
	oLead := om.src[:om.relHeaderStart]
	tLead := tm.src[:tm.relHeaderStart]
	mergedLead, leadClean := diffutil.Merge3([]byte(bLead), []byte(oLead), []byte(tLead), "ours", "theirs")
	if !leadClean {
		return systemsDecl{}, false
	}

	bBody := bm.src[bm.relBodyStart:bm.relEndStart]
	oBody := om.src[om.relBodyStart:om.relEndStart]
	tBody := tm.src[tm.relBodyStart:tm.relEndStart]
	bp, ok1 := parseFortranModuleBody(bBody, bm.fixedForm)
	op, ok2 := parseFortranModuleBody(oBody, om.fixedForm)
	tp, ok3 := parseFortranModuleBody(tBody, tm.fixedForm)
	if !ok1 || !ok2 || !ok3 || bp.hasFloat || op.hasFloat || tp.hasFloat ||
		bp.hasDupUse || op.hasDupUse || tp.hasDupUse ||
		bp.hasDupSub || op.hasDupSub || tp.hasDupSub {
		return systemsDecl{}, false
	}
	if bp.hasContains != op.hasContains || bp.hasContains != tp.hasContains {
		return systemsDecl{}, false
	}
	mergedUses, ok := scriptMergeDirectiveItems(bp.useRaw, op.useRaw, tp.useRaw, bp.uses, op.uses, tp.uses, "\n")
	if !ok {
		return systemsDecl{}, false
	}
	mergedSpec, specClean := diffutil.Merge3([]byte(bp.specRest), []byte(op.specRest), []byte(tp.specRest), "ours", "theirs")
	if !specClean {
		return systemsDecl{}, false
	}
	mergedSubs, ok := mergeSystemsDecls(bp.subprogs, op.subprogs, tp.subprogs, nil)
	if !ok {
		return systemsDecl{}, false
	}
	mergedFoot, footClean := diffutil.Merge3([]byte(bp.footer), []byte(op.footer), []byte(tp.footer), "ours", "theirs")
	if !footClean {
		return systemsDecl{}, false
	}

	var buf strings.Builder
	buf.Write(mergedLead)
	buf.WriteString(bm.headerLine)
	buf.WriteByte('\n')
	if strings.TrimSpace(mergedUses) != "" {
		buf.WriteString(strings.TrimRight(mergedUses, "\n"))
		buf.WriteByte('\n')
	}
	if strings.TrimSpace(string(mergedSpec)) != "" {
		buf.WriteString(strings.Trim(string(mergedSpec), "\n"))
		buf.WriteByte('\n')
	}
	if bp.hasContains {
		buf.WriteString(bp.containsLn)
		buf.WriteByte('\n')
		if len(mergedSubs) > 0 {
			buf.WriteString(scriptJoinDecls(mergedSubs, "\n\n"))
		}
		if strings.TrimSpace(string(mergedFoot)) != "" {
			buf.WriteString(strings.TrimRight(string(mergedFoot), "\n"))
			buf.WriteByte('\n')
		}
	}
	buf.WriteString(bm.endLineText)
	buf.WriteByte('\n')
	outSrc := buf.String()
	if _, _, ok := fortranLexLines(outSrc, bm.fixedForm); !ok {
		return systemsDecl{}, false
	}
	return systemsDecl{key: b.key, symbols: b.symbols, src: outSrc, normSrc: normalizeSystemsSrc(outSrc)}, true
}

func mergeFortranAST(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	fixed := isFortranFixedForm(filePath)
	b, ok := parseFortranTopLevel(bStr, fixed)
	if !ok {
		return nil, false
	}
	o, ok := parseFortranTopLevel(oStr, fixed)
	if !ok {
		return nil, false
	}
	t, ok := parseFortranTopLevel(tStr, fixed)
	if !ok {
		return nil, false
	}
	if b.hasDupUse || o.hasDupUse || t.hasDupUse {
		return nil, false
	}
	mergedUses, ok := scriptMergeDirectiveItems(b.useRaw, o.useRaw, t.useRaw, b.uses, o.uses, t.uses, "\n")
	if !ok {
		return nil, false
	}
	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(mergedUses, string(mergedBody))
		if _, _, ok := fortranLexLines(string(assembled), fixed); ok {
			if _, valid := validateFortranMerged(filePath, base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasImperative || o.hasImperative || t.hasImperative ||
		b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupDecl || o.hasDupDecl || t.hasDupDecl {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, fortranMergeModule)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(mergedUses, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseFortranTopLevel(string(assembled), fixed); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateFortranMerged(filePath string, base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "fortran: merged output is not valid UTF-8 text", false
	}
	fixed := isFortranFixedForm(filePath)
	if _, _, ok := fortranLexLines(bStr, fixed); !ok {
		return "", true
	}
	if _, _, ok := fortranLexLines(mStr, fixed); !ok {
		return "fortran: merged output has syntax or unbalanced block/delimiter error", false
	}
	bParsed, bOK := parseFortranTopLevel(bStr, fixed)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseFortranTopLevel(mStr, fixed)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseFortranTopLevel(oStr, fixed)
			_, tOK := parseFortranTopLevel(tStr, fixed)
			if oOK && tOK {
				return "fortran: merged output failed structural parse", false
			}
		}
		return "", true
	}
	bCounts := collectFortranDeclCounts(bParsed)
	mCounts := collectFortranDeclCounts(mParsed)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("fortran: duplicate program unit %q", dup), false
	}
	return "", true
}

func collectFortranDeclCounts(f *fortranParsedFile) map[string]int {
	counts := map[string]int{}
	for _, d := range f.decls {
		counts[d.key]++
		if mm, ok := d.meta.(fortranModuleMeta); ok && mm.relEndStart > mm.relBodyStart && mm.relEndStart <= len(mm.src) {
			if mp, ok := parseFortranModuleBody(mm.src[mm.relBodyStart:mm.relEndStart], mm.fixedForm); ok {
				for _, sub := range mp.subprogs {
					counts[d.key+"::"+sub.key]++
				}
			}
		}
	}
	return counts
}

package merge

import (
	"bytes"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// HCL2 / Terraform (.tf, .hcl, .tfvars) pure-Go structural parser & 3-way merge
// ---------------------------------------------------------------------------

type hclTokKind int

const (
	htokEOF hclTokKind = iota
	htokIdent
	htokString
	htokHeredoc
	htokNumber
	htokSym
)

type hclComment struct {
	text      string
	start     int
	end       int
	startLine int
	endLine   int
}

type hclToken struct {
	kind            hclTokKind
	raw             string
	start           int
	end             int
	startLine       int
	endLine         int
	leadingComments []hclComment
}

type hclItemKind int

const (
	hclAttr hclItemKind = iota
	hclBlock
)

type hclItem struct {
	kind              hclItemKind
	key               string
	blockType         string
	labels            []string
	raw               string
	normRaw           string
	headComments      []string
	inlineComment     string
	openInlineComment string
	headerPrefix      string // e.g. "locals {"
	children          []*hclItem
	trailingComments  []string
	hasFloating       bool
	childIndent       string
	isLocals          bool
	rebuilt           bool
}

type parsedHCL struct {
	leadingComments  []string
	trailingComments []string
	items            []*hclItem
	hasFloating      bool
	trailingNewline  bool
}

func mergeHCL(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseHCL(base)
	if !ok {
		return nil, false
	}
	o, ok := parseHCL(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseHCL(theirs)
	if !ok {
		return nil, false
	}

	if b.hasFloating || o.hasFloating || t.hasFloating {
		return nil, false
	}

	leading, ok := mergeStringSlice3(b.leadingComments, o.leadingComments, t.leadingComments)
	if !ok {
		return nil, false
	}
	trailing, ok := mergeStringSlice3(b.trailingComments, o.trailingComments, t.trailingComments)
	if !ok {
		return nil, false
	}

	mergedItems, ok := mergeHCLItems(b.items, o.items, t.items)
	if !ok {
		return nil, false
	}

	out := renderHCL(&parsedHCL{
		leadingComments:  leading,
		trailingComments: trailing,
		items:            mergedItems,
		trailingNewline:  b.trailingNewline || o.trailingNewline || t.trailingNewline,
	})

	// Self-verify merged HCL re-parses cleanly with zero syntax errors or duplicate keys.
	if _, ok := parseHCL(out); !ok {
		return nil, false
	}
	return out, true
}

// ---------------------------------------------------------------------------
// HCL2 Lexer (comments, quoted strings with ${}/%{}, heredocs <<EOF/<<-EOF)
// ---------------------------------------------------------------------------

type hclLexer struct {
	src     string
	pos     int
	line    int
	pending []hclComment
}

func lexHCL(src string) ([]hclToken, bool) {
	l := &hclLexer{src: src, line: 1}
	var tokens []hclToken

	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if c == ' ' || c == '\t' || c == '\r' {
			l.pos++
			continue
		}
		if c == '\n' {
			l.line++
			l.pos++
			continue
		}
		// # comment
		if c == '#' {
			start := l.pos
			startLine := l.line
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
			l.pending = append(l.pending, hclComment{
				text:      strings.TrimRight(l.src[start:l.pos], " \t\r"),
				start:     start,
				end:       l.pos,
				startLine: startLine,
				endLine:   startLine,
			})
			continue
		}
		// // comment
		if c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '/' {
			start := l.pos
			startLine := l.line
			l.pos += 2
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
			l.pending = append(l.pending, hclComment{
				text:      strings.TrimRight(l.src[start:l.pos], " \t\r"),
				start:     start,
				end:       l.pos,
				startLine: startLine,
				endLine:   startLine,
			})
			continue
		}
		// /* block comment */
		if c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*' {
			start := l.pos
			startLine := l.line
			l.pos += 2
			closed := false
			for l.pos+1 < len(l.src) {
				if l.src[l.pos] == '\n' {
					l.line++
				}
				if l.src[l.pos] == '*' && l.src[l.pos+1] == '/' {
					l.pos += 2
					closed = true
					break
				}
				l.pos++
			}
			if !closed {
				return nil, false
			}
			l.pending = append(l.pending, hclComment{
				text:      l.src[start:l.pos],
				start:     start,
				end:       l.pos,
				startLine: startLine,
				endLine:   l.line,
			})
			continue
		}

		emit := func(kind hclTokKind, start, end, sLine, eLine int) {
			tokens = append(tokens, hclToken{
				kind:            kind,
				raw:             l.src[start:end],
				start:           start,
				end:             end,
				startLine:       sLine,
				endLine:         eLine,
				leadingComments: l.pending,
			})
			l.pending = nil
		}

		// Heredoc: <<EOF or <<-EOF
		if c == '<' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '<' {
			start := l.pos
			startLine := l.line
			if !l.scanHeredoc() {
				return nil, false
			}
			emit(htokHeredoc, start, l.pos, startLine, l.line)
			continue
		}

		// Quoted string with nested ${ ... } / %{ ... } template expressions.
		if c == '"' {
			start := l.pos
			startLine := l.line
			if !l.scanQuotedString() {
				return nil, false
			}
			emit(htokString, start, l.pos, startLine, l.line)
			continue
		}

		// Number
		if c >= '0' && c <= '9' {
			start := l.pos
			startLine := l.line
			for l.pos < len(l.src) {
				ch := l.src[l.pos]
				if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '.' {
					if (ch == 'e' || ch == 'E') && l.pos+1 < len(l.src) && (l.src[l.pos+1] == '+' || l.src[l.pos+1] == '-') {
						l.pos += 2
						continue
					}
					l.pos++
				} else {
					break
				}
			}
			emit(htokNumber, start, l.pos, startLine, l.line)
			continue
		}

		// Identifier (Unicode letter or '_', followed by letters, digits, '_', '-')
		r, size := utf8.DecodeRuneInString(l.src[l.pos:])
		if r == '_' || unicode.IsLetter(r) {
			start := l.pos
			startLine := l.line
			l.pos += size
			for l.pos < len(l.src) {
				nr, nsize := utf8.DecodeRuneInString(l.src[l.pos:])
				if nr == '_' || nr == '-' || unicode.IsLetter(nr) || unicode.IsDigit(nr) {
					l.pos += nsize
				} else {
					break
				}
			}
			emit(htokIdent, start, l.pos, startLine, l.line)
			continue
		}

		// Two-character operators
		if l.pos+1 < len(l.src) {
			two := l.src[l.pos : l.pos+2]
			switch two {
			case "==", "!=", "<=", ">=", "&&", "||", "=>":
				start := l.pos
				l.pos += 2
				emit(htokSym, start, l.pos, l.line, l.line)
				continue
			}
		}

		// Single-character symbols/operators
		switch c {
		case '{', '}', '[', ']', '(', ')', '=', ',', '.', ':', '?', '!', '+', '-', '*', '/', '%', '<', '>', '~':
			start := l.pos
			l.pos++
			emit(htokSym, start, l.pos, l.line, l.line)
		default:
			return nil, false
		}
	}

	tokens = append(tokens, hclToken{
		kind:            htokEOF,
		start:           len(l.src),
		end:             len(l.src),
		startLine:       l.line,
		endLine:         l.line,
		leadingComments: l.pending,
	})
	return tokens, true
}

func (l *hclLexer) scanHeredoc() bool {
	if l.pos+2 >= len(l.src) || l.src[l.pos] != '<' || l.src[l.pos+1] != '<' {
		return false
	}
	l.pos += 2
	indented := false
	if l.pos < len(l.src) && l.src[l.pos] == '-' {
		indented = true
		l.pos++
	}
	delimStart := l.pos
	for l.pos < len(l.src) {
		r, size := utf8.DecodeRuneInString(l.src[l.pos:])
		if r == '_' || r == '-' || unicode.IsLetter(r) || (l.pos > delimStart && unicode.IsDigit(r)) {
			l.pos += size
		} else {
			break
		}
	}
	delim := l.src[delimStart:l.pos]
	if delim == "" {
		return false
	}
	for l.pos < len(l.src) && (l.src[l.pos] == ' ' || l.src[l.pos] == '\t') {
		l.pos++
	}
	if l.pos >= len(l.src) || l.src[l.pos] != '\n' {
		return false
	}
	l.pos++
	l.line++

	for l.pos < len(l.src) {
		lineStart := l.pos
		for l.pos < len(l.src) && l.src[l.pos] != '\n' {
			l.pos++
		}
		lineText := strings.TrimRight(l.src[lineStart:l.pos], "\r")
		candidate := lineText
		if indented {
			candidate = strings.TrimLeft(candidate, " \t")
		}
		if candidate == delim {
			return true
		}
		if l.pos < len(l.src) && l.src[l.pos] == '\n' {
			l.pos++
			l.line++
		}
	}
	return false
}

func (l *hclLexer) scanQuotedString() bool {
	if l.pos >= len(l.src) || l.src[l.pos] != '"' {
		return false
	}
	l.pos++
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if c == '\n' {
			return false
		}
		if c == '\\' {
			if l.pos+1 >= len(l.src) {
				return false
			}
			l.pos += 2
			continue
		}
		if c == '"' {
			l.pos++
			return true
		}
		// Escaped template markers $${ and %%{
		if (c == '$' || c == '%') && l.pos+2 < len(l.src) && l.src[l.pos+1] == c && l.src[l.pos+2] == '{' {
			l.pos += 3
			continue
		}
		// Template interpolation ${ ... } or directive %{ ... }
		if (c == '$' || c == '%') && l.pos+1 < len(l.src) && l.src[l.pos+1] == '{' {
			l.pos += 2
			if !l.scanTemplateExpr() {
				return false
			}
			continue
		}
		l.pos++
	}
	return false
}

func (l *hclLexer) scanTemplateExpr() bool {
	depth := 1
	for l.pos < len(l.src) && depth > 0 {
		c := l.src[l.pos]
		if c == '\n' {
			l.line++
			l.pos++
			continue
		}
		if c == '#' {
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
			continue
		}
		if c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '/' {
			l.pos += 2
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
			continue
		}
		if c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*' {
			l.pos += 2
			closed := false
			for l.pos+1 < len(l.src) {
				if l.src[l.pos] == '\n' {
					l.line++
				}
				if l.src[l.pos] == '*' && l.src[l.pos+1] == '/' {
					l.pos += 2
					closed = true
					break
				}
				l.pos++
			}
			if !closed {
				return false
			}
			continue
		}
		if c == '"' {
			if !l.scanQuotedString() {
				return false
			}
			continue
		}
		if c == '<' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '<' {
			if !l.scanHeredoc() {
				return false
			}
			continue
		}
		if c == '{' {
			depth++
			l.pos++
			continue
		}
		if c == '}' {
			depth--
			l.pos++
			continue
		}
		l.pos++
	}
	return depth == 0
}

// ---------------------------------------------------------------------------
// HCL2 Structural Parser
// ---------------------------------------------------------------------------

type hclParser struct {
	src    string
	tokens []hclToken
	pos    int
}

func (p *hclParser) peek() hclToken {
	if p.pos >= len(p.tokens) {
		return hclToken{kind: htokEOF}
	}
	return p.tokens[p.pos]
}

func (p *hclParser) next() hclToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *hclParser) consumeHeadComments(tok hclToken) (head []string, floating bool, startOff int, detached []hclComment) {
	if len(tok.leadingComments) == 0 {
		return nil, false, tok.start, nil
	}
	comments := tok.leadingComments
	attachedIdx := len(comments)
	targetLine := tok.startLine
	for i := len(comments) - 1; i >= 0; i-- {
		if targetLine-comments[i].endLine <= 1 {
			attachedIdx = i
			targetLine = comments[i].startLine
		} else {
			break
		}
	}
	if attachedIdx > 0 {
		floating = true
		detached = comments[:attachedIdx]
	}
	if attachedIdx < len(comments) {
		for _, c := range comments[attachedIdx:] {
			head = append(head, c.text)
		}
		startOff = comments[attachedIdx].start
	} else {
		startOff = tok.start
	}
	return head, floating, startOff, detached
}

func (p *hclParser) peelTrailingInlineComment(endLine, itemEnd int) (string, int) {
	if p.pos >= len(p.tokens) {
		return "", itemEnd
	}
	comments := p.tokens[p.pos].leadingComments
	if len(comments) == 0 {
		return "", itemEnd
	}
	if comments[0].startLine == endLine && comments[0].endLine == endLine {
		c := comments[0]
		p.tokens[p.pos].leadingComments = comments[1:]
		return c.text, c.end
	}
	return "", itemEnd
}

func parseHCL(data []byte) (*parsedHCL, bool) {
	if !utf8.Valid(data) {
		return nil, false
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	src = strings.TrimPrefix(src, "\xef\xbb\xbf")
	if strings.TrimSpace(src) == "" {
		return nil, false
	}

	tokens, ok := lexHCL(src)
	if !ok || len(tokens) == 0 {
		return nil, false
	}

	p := &hclParser{src: src, tokens: tokens}
	items, leading, trailing, hasFloating, ok := p.parseBody(false, false)
	if !ok {
		return nil, false
	}
	if p.peek().kind != htokEOF {
		return nil, false
	}
	return &parsedHCL{
		leadingComments:  leading,
		trailingComments: trailing,
		items:            items,
		hasFloating:      hasFloating,
		trailingNewline:  strings.HasSuffix(src, "\n"),
	}, true
}

func (p *hclParser) parseBody(stopAtRBrace bool, attrsOnly bool) (items []*hclItem, leading []string, trailing []string, hasFloating bool, ok bool) {
	seenKeys := map[string]struct{}{}
	seenAny := false

	for {
		tok := p.peek()
		if stopAtRBrace && tok.kind == htokSym && tok.raw == "}" {
			for _, c := range tok.leadingComments {
				trailing = append(trailing, c.text)
			}
			return items, leading, trailing, hasFloating, true
		}
		if tok.kind == htokEOF {
			if stopAtRBrace {
				return nil, nil, nil, false, false
			}
			for _, c := range tok.leadingComments {
				trailing = append(trailing, c.text)
			}
			return items, leading, trailing, hasFloating, true
		}

		head, floating, startOff, detached := p.consumeHeadComments(tok)
		if !stopAtRBrace && !seenAny && len(detached) > 0 {
			for _, c := range detached {
				leading = append(leading, c.text)
			}
			floating = false
		}
		if floating {
			hasFloating = true
		}
		seenAny = true

		if tok.kind != htokIdent {
			return nil, nil, nil, false, false
		}

		// Look ahead to decide attribute (`name = expr`) vs block (`type [labels...] { ... }`).
		if p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].kind == htokSym && p.tokens[p.pos+1].raw == "=" {
			item, ok := p.parseAttr(head, startOff, stopAtRBrace)
			if !ok {
				return nil, nil, nil, false, false
			}
			if _, dup := seenKeys[item.key]; dup {
				return nil, nil, nil, false, false
			}
			seenKeys[item.key] = struct{}{}
			items = append(items, item)
			continue
		}

		if attrsOnly {
			return nil, nil, nil, false, false
		}

		item, ok := p.parseBlock(head, startOff)
		if !ok {
			return nil, nil, nil, false, false
		}
		if _, dup := seenKeys[item.key]; dup {
			return nil, nil, nil, false, false
		}
		seenKeys[item.key] = struct{}{}
		items = append(items, item)
	}
}

func (p *hclParser) parseAttr(head []string, startOff int, stopAtRBrace bool) (*hclItem, bool) {
	nameTok := p.next() // ident
	eqTok := p.next()   // '='
	if eqTok.kind != htokSym || eqTok.raw != "=" {
		return nil, false
	}
	if p.peek().kind == htokEOF || p.peek().startLine > eqTok.endLine {
		return nil, false
	}
	if stopAtRBrace && p.peek().kind == htokSym && p.peek().raw == "}" {
		return nil, false
	}

	var stack []byte
	exprTokens := 0
	lastTok := eqTok

	for p.peek().kind != htokEOF {
		tok := p.peek()
		if len(stack) == 0 {
			if exprTokens > 0 && tok.startLine > lastTok.endLine {
				break
			}
			if stopAtRBrace && tok.kind == htokSym && tok.raw == "}" {
				break
			}
		}
		p.next()
		exprTokens++
		lastTok = tok

		if tok.kind == htokSym {
			switch tok.raw {
			case "{":
				stack = append(stack, '}')
			case "[":
				stack = append(stack, ']')
			case "(":
				stack = append(stack, ')')
			case "}", "]", ")":
				if len(stack) == 0 || stack[len(stack)-1] != tok.raw[0] {
					return nil, false
				}
				stack = stack[:len(stack)-1]
			}
		}
	}

	if exprTokens == 0 || len(stack) != 0 {
		return nil, false
	}

	inline, endOff := p.peelTrailingInlineComment(lastTok.endLine, lastTok.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	return &hclItem{
		kind:          hclAttr,
		key:           "attr:" + nameTok.raw,
		raw:           raw,
		normRaw:       raw,
		headComments:  head,
		inlineComment: inline,
	}, true
}

func (p *hclParser) detectBlockChildIndent(openOff int) string {
	nl := strings.IndexByte(p.src[openOff:], '\n')
	if nl < 0 {
		return "  "
	}
	rest := p.src[openOff+nl+1:]
	for _, line := range strings.Split(rest, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "}") {
			continue
		}
		n := 0
		for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
			n++
		}
		if n > 0 {
			return line[:n]
		}
		break
	}
	return "  "
}

func (p *hclParser) parseBlock(head []string, startOff int) (*hclItem, bool) {
	typeTok := p.next() // ident
	headerLine := typeTok.startLine
	var labels []string

	for {
		tok := p.peek()
		if tok.kind == htokSym && tok.raw == "{" {
			if tok.startLine != headerLine {
				return nil, false
			}
			break
		}
		if tok.startLine != headerLine {
			return nil, false
		}
		if tok.kind == htokString {
			// Reject template interpolations in block labels.
			if strings.Contains(tok.raw, "${") || strings.Contains(tok.raw, "%{") {
				return nil, false
			}
			unq, err := strconv.Unquote(tok.raw)
			if err != nil {
				return nil, false
			}
			labels = append(labels, unq)
			p.next()
			continue
		}
		if tok.kind == htokIdent {
			labels = append(labels, tok.raw)
			p.next()
			continue
		}
		return nil, false
	}

	openTok := p.next() // '{'
	if openTok.kind != htokSym || openTok.raw != "{" {
		return nil, false
	}
	openInline, _ := p.peelTrailingInlineComment(openTok.endLine, openTok.end)
	headerPrefix := strings.TrimSpace(p.src[typeTok.start:openTok.end])
	childIndent := p.detectBlockChildIndent(openTok.end)

	isLocals := typeTok.raw == "locals" && len(labels) == 0
	var children []*hclItem
	var trailing []string
	hasFloating := false

	if isLocals {
		var ok bool
		children, _, trailing, hasFloating, ok = p.parseBody(true, true)
		if !ok {
			return nil, false
		}
		closeTok := p.next() // '}'
		if closeTok.kind != htokSym || closeTok.raw != "}" {
			return nil, false
		}
		inline, endOff := p.peelTrailingInlineComment(closeTok.endLine, closeTok.end)
		raw := strings.TrimSpace(p.src[startOff:endOff])
		return &hclItem{
			kind:              hclBlock,
			key:               buildHCLBlockKey(typeTok.raw, labels),
			blockType:         typeTok.raw,
			labels:            labels,
			raw:               raw,
			normRaw:           raw,
			headComments:      head,
			inlineComment:     inline,
			openInlineComment: openInline,
			headerPrefix:      headerPrefix,
			children:          children,
			trailingComments:  trailing,
			hasFloating:       hasFloating,
			childIndent:       childIndent,
			isLocals:          true,
		}, true
	}

	// Non-locals block: validate balanced {}, [], () until matching '}'.
	stack := []byte{'}'}
	var closeTok hclToken
	for len(stack) > 0 {
		tok := p.next()
		if tok.kind == htokEOF {
			return nil, false
		}
		if tok.kind == htokSym {
			switch tok.raw {
			case "{":
				stack = append(stack, '}')
			case "[":
				stack = append(stack, ']')
			case "(":
				stack = append(stack, ')')
			case "}", "]", ")":
				if stack[len(stack)-1] != tok.raw[0] {
					return nil, false
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					closeTok = tok
				}
			}
		}
	}

	inline, endOff := p.peelTrailingInlineComment(closeTok.endLine, closeTok.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	return &hclItem{
		kind:              hclBlock,
		key:               buildHCLBlockKey(typeTok.raw, labels),
		blockType:         typeTok.raw,
		labels:            labels,
		raw:               raw,
		normRaw:           raw,
		headComments:      head,
		inlineComment:     inline,
		openInlineComment: openInline,
		headerPrefix:      headerPrefix,
		childIndent:       childIndent,
	}, true
}

func buildHCLBlockKey(blockType string, labels []string) string {
	var sb strings.Builder
	sb.WriteString("block:")
	sb.WriteString(blockType)
	for _, lbl := range labels {
		sb.WriteByte(':')
		sb.WriteString(strconv.Quote(lbl))
	}
	return sb.String()
}

// ---------------------------------------------------------------------------
// 3-Way Structural Merge
// ---------------------------------------------------------------------------

func hclItemsSliceEqual(a, b []*hclItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].key != b[i].key || a[i].normRaw != b[i].normRaw {
			return false
		}
	}
	return true
}

func mergeHCLItems(baseItems, oursItems, theirsItems []*hclItem) ([]*hclItem, bool) {
	if hclItemsSliceEqual(oursItems, theirsItems) {
		return oursItems, true
	}
	if hclItemsSliceEqual(baseItems, oursItems) {
		return theirsItems, true
	}
	if hclItemsSliceEqual(baseItems, theirsItems) {
		return oursItems, true
	}

	baseIndex := make(map[string]int, len(baseItems))
	for i, it := range baseItems {
		baseIndex[it.key] = i
	}

	indexSide := func(items []*hclItem) (map[string]*hclItem, [][]*hclItem, bool) {
		byKey := make(map[string]*hclItem, len(items))
		slots := make([][]*hclItem, len(baseItems)+1)
		lastBaseIdx := -1
		for _, it := range items {
			byKey[it.key] = it
			if idx, inBase := baseIndex[it.key]; inBase {
				if idx < lastBaseIdx {
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], it)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(oursItems)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(theirsItems)
	if !ok {
		return nil, false
	}

	addedTheirs := map[string]*hclItem{}
	for _, slot := range theirsSlots {
		for _, it := range slot {
			addedTheirs[it.key] = it
		}
	}
	for _, slot := range oursSlots {
		for _, it := range slot {
			if ti, dup := addedTheirs[it.key]; dup && ti.normRaw != it.normRaw {
				return nil, false
			}
		}
	}

	var out []*hclItem
	emitted := map[string]struct{}{}
	emit := func(it *hclItem) bool {
		if _, dup := emitted[it.key]; dup {
			return false
		}
		emitted[it.key] = struct{}{}
		out = append(out, it)
		return true
	}
	emitSlot := func(idx int) bool {
		for _, ti := range theirsSlots[idx] {
			if !emit(ti) {
				return false
			}
		}
		for _, oi := range oursSlots[idx] {
			if ti, dup := addedTheirs[oi.key]; dup {
				if ti.normRaw != oi.normRaw {
					return false
				}
				continue
			}
			if !emit(oi) {
				return false
			}
		}
		return true
	}

	for i, bi := range baseItems {
		if !emitSlot(i) {
			return nil, false
		}
		oi, inO := oursByKey[bi.key]
		ti, inT := theirsByKey[bi.key]
		switch {
		case !inO && !inT:
			continue
		case !inO && inT:
			if ti.normRaw != bi.normRaw {
				return nil, false
			}
		case inO && !inT:
			if oi.normRaw != bi.normRaw {
				return nil, false
			}
		default:
			mi, ok := mergeHCLItem(bi, oi, ti)
			if !ok {
				return nil, false
			}
			if !emit(mi) {
				return nil, false
			}
		}
	}
	if !emitSlot(len(baseItems)) {
		return nil, false
	}
	return out, true
}

func mergeHCLItem(base, ours, theirs *hclItem) (*hclItem, bool) {
	if ours.normRaw == theirs.normRaw {
		return ours, true
	}
	if base.normRaw == ours.normRaw {
		return theirs, true
	}
	if base.normRaw == theirs.normRaw {
		return ours, true
	}

	// Only `locals { ... }` blocks merge distinct attributes internally.
	if base.isLocals && ours.isLocals && theirs.isLocals {
		if base.hasFloating || ours.hasFloating || theirs.hasFloating {
			return nil, false
		}
		head, ok := mergeStringSlice3(base.headComments, ours.headComments, theirs.headComments)
		if !ok {
			return nil, false
		}
		openInline, ok := mergeString3(base.openInlineComment, ours.openInlineComment, theirs.openInlineComment)
		if !ok {
			return nil, false
		}
		closeInline, ok := mergeString3(base.inlineComment, ours.inlineComment, theirs.inlineComment)
		if !ok {
			return nil, false
		}
		trailing, ok := mergeStringSlice3(base.trailingComments, ours.trailingComments, theirs.trailingComments)
		if !ok {
			return nil, false
		}
		mergedChildren, ok := mergeHCLItems(base.children, ours.children, theirs.children)
		if !ok {
			return nil, false
		}
		return &hclItem{
			kind:              hclBlock,
			key:               base.key,
			blockType:         base.blockType,
			headComments:      head,
			inlineComment:     closeInline,
			openInlineComment: openInline,
			headerPrefix:      base.headerPrefix,
			children:          mergedChildren,
			trailingComments:  trailing,
			childIndent:       base.childIndent,
			isLocals:          true,
			rebuilt:           true,
		}, true
	}

	return nil, false
}

// ---------------------------------------------------------------------------
// Renderer
// ---------------------------------------------------------------------------

func renderHCL(doc *parsedHCL) []byte {
	var buf bytes.Buffer
	written := false

	writeSep := func(double bool) {
		if !written {
			return
		}
		if double {
			buf.WriteString("\n\n")
		} else {
			buf.WriteByte('\n')
		}
	}

	if len(doc.leadingComments) > 0 {
		buf.WriteString(strings.Join(doc.leadingComments, "\n"))
		written = true
	}

	var prevKind hclItemKind
	hasPrev := false
	for _, it := range doc.items {
		if hasPrev {
			double := it.kind == hclBlock || prevKind == hclBlock || len(it.headComments) > 0
			writeSep(double)
		} else if written {
			writeSep(true)
		}
		buf.WriteString(renderHCLItem(it, ""))
		written = true
		hasPrev = true
		prevKind = it.kind
	}

	if len(doc.trailingComments) > 0 {
		writeSep(true)
		buf.WriteString(strings.Join(doc.trailingComments, "\n"))
	}

	if doc.trailingNewline {
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func renderHCLItem(it *hclItem, pad string) string {
	if !it.rebuilt && it.raw != "" {
		if pad == "" {
			return it.raw
		}
		return indentMultilineBlock(it.raw, pad)
	}

	var lines []string
	for _, hc := range it.headComments {
		lines = append(lines, indentMultilineBlock(hc, pad))
	}
	hdr := pad + it.headerPrefix
	if it.openInlineComment != "" {
		hdr += " " + it.openInlineComment
	}
	lines = append(lines, hdr)

	step := it.childIndent
	if step == "" {
		step = "  "
	}
	childPad := pad + step
	for _, c := range it.children {
		lines = append(lines, renderHCLItem(c, childPad))
	}
	for _, tc := range it.trailingComments {
		lines = append(lines, indentMultilineBlock(tc, childPad))
	}
	closeLine := pad + "}"
	if it.inlineComment != "" {
		closeLine += " " + it.inlineComment
	}
	lines = append(lines, closeLine)
	return strings.Join(lines, "\n")
}

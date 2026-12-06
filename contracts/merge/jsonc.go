package merge

import (
	"bytes"
	"encoding/json"
	"strings"
)

// ---------------------------------------------------------------------------
// JSONC (JSON with comments & trailing commas) 3-way structural merge
// Supports .jsonc, tsconfig.json, tsconfig.*.json, jsconfig.json, .vscode/*.json
// ---------------------------------------------------------------------------

type jsoncKind int

const (
	jsoncScalar jsoncKind = iota
	jsoncObject
	jsoncArray
)

type jsoncScalarKind int

const (
	jsoncNull jsoncScalarKind = iota
	jsoncBool
	jsoncNumber
	jsoncString
)

type jsoncComment struct {
	text      string
	startLine int
	endLine   int
}

type jsoncMember struct {
	key           string
	val           *jsoncNode
	headComments  []string
	midComments   []string
	inlineComment string
}

type jsoncArrayItem struct {
	val           *jsoncNode
	headComments  []string
	inlineComment string
}

type jsoncNode struct {
	kind             jsoncKind
	scalarKind       jsoncScalarKind
	raw              string // exact JSON literal for scalars (e.g. number, bool, null, string)
	strVal           string // decoded string for jsoncString
	members          []jsoncMember
	items            []jsoncArrayItem
	trailingComments []string
	hasTrailingComma bool
	hasFloating      bool
}

type jsoncDoc struct {
	leadingComments  []string
	root             *jsoncNode
	trailingComments []string
	indent           string
	trailingNewline  bool
}

type jsoncTokKind int

const (
	jtokEOF jsoncTokKind = iota
	jtokLBrace
	jtokRBrace
	jtokLBracket
	jtokRBracket
	jtokColon
	jtokComma
	jtokString
	jtokNumber
	jtokTrue
	jtokFalse
	jtokNull
)

type jsoncToken struct {
	kind            jsoncTokKind
	raw             string
	strVal          string
	startLine       int
	endLine         int
	leadingComments []jsoncComment
}

func mergeJSONC(base, ours, theirs []byte) ([]byte, bool) {
	bDoc, ok := parseJSONC(base)
	if !ok {
		return nil, false
	}
	oDoc, ok := parseJSONC(ours)
	if !ok {
		return nil, false
	}
	tDoc, ok := parseJSONC(theirs)
	if !ok {
		return nil, false
	}

	leading, ok := mergeStringSlice3(bDoc.leadingComments, oDoc.leadingComments, tDoc.leadingComments)
	if !ok {
		return nil, false
	}
	trailing, ok := mergeStringSlice3(bDoc.trailingComments, oDoc.trailingComments, tDoc.trailingComments)
	if !ok {
		return nil, false
	}

	mergedRoot, ok := mergeJSONCNode(bDoc.root, oDoc.root, tDoc.root)
	if !ok {
		return nil, false
	}

	indent := bDoc.indent
	if indent == "" {
		indent = oDoc.indent
	}
	if indent == "" {
		indent = tDoc.indent
	}

	outDoc := &jsoncDoc{
		leadingComments:  leading,
		root:             mergedRoot,
		trailingComments: trailing,
		indent:           indent,
		trailingNewline:  bDoc.trailingNewline || oDoc.trailingNewline || tDoc.trailingNewline,
	}

	var buf bytes.Buffer
	if !encodeJSONCDoc(&buf, outDoc) {
		return nil, false
	}
	out := buf.Bytes()

	// Self-verify merged output re-parses cleanly with zero errors or duplicate keys.
	if _, ok := parseJSONC(out); !ok {
		return nil, false
	}
	return out, true
}

func parseJSONC(data []byte) (*jsoncDoc, bool) {
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	// Strip UTF-8 BOM if present.
	src = strings.TrimPrefix(src, "\xef\xbb\xbf")
	if strings.TrimSpace(src) == "" {
		return nil, false
	}

	tokens, ok := lexJSONC(src)
	if !ok || len(tokens) == 0 {
		return nil, false
	}

	p := &jsoncParser{tokens: tokens}
	leading := extractCommentTexts(p.peek().leadingComments)
	root, ok := p.parseValue()
	if !ok {
		return nil, false
	}
	eofTok := p.peek()
	if eofTok.kind != jtokEOF {
		return nil, false
	}
	trailing := extractCommentTexts(eofTok.leadingComments)

	return &jsoncDoc{
		leadingComments:  leading,
		root:             root,
		trailingComments: trailing,
		indent:           detectJSONCIndent(src),
		trailingNewline:  strings.HasSuffix(src, "\n"),
	}, true
}

func lexJSONC(src string) ([]jsoncToken, bool) {
	var tokens []jsoncToken
	var pending []jsoncComment
	i := 0
	n := len(src)
	line := 1

	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '\n' {
			line++
			i++
			continue
		}
		// Line comment
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			startLine := line
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			pending = append(pending, jsoncComment{
				text:      strings.TrimRight(src[start:i], " \t\r"),
				startLine: startLine,
				endLine:   startLine,
			})
			continue
		}
		// Block comment
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			startLine := line
			i += 2
			closed := false
			for i+1 < n {
				if src[i] == '\n' {
					line++
				}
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
			pending = append(pending, jsoncComment{
				text:      src[start:i],
				startLine: startLine,
				endLine:   line,
			})
			continue
		}

		emit := func(kind jsoncTokKind, raw, strVal string, sLine, eLine int) {
			tokens = append(tokens, jsoncToken{
				kind:            kind,
				raw:             raw,
				strVal:          strVal,
				startLine:       sLine,
				endLine:         eLine,
				leadingComments: pending,
			})
			pending = nil
		}

		switch c {
		case '{':
			emit(jtokLBrace, "{", "", line, line)
			i++
		case '}':
			emit(jtokRBrace, "}", "", line, line)
			i++
		case '[':
			emit(jtokLBracket, "[", "", line, line)
			i++
		case ']':
			emit(jtokRBracket, "]", "", line, line)
			i++
		case ':':
			emit(jtokColon, ":", "", line, line)
			i++
		case ',':
			emit(jtokComma, ",", "", line, line)
			i++
		case '"':
			start := i
			startLine := line
			i++
			closed := false
			for i < n {
				ch := src[i]
				if ch == '\\' {
					if i+1 >= n {
						return nil, false
					}
					i += 2
					continue
				}
				if ch == '"' {
					i++
					closed = true
					break
				}
				if ch < 0x20 {
					// Raw control chars (including raw newline) are invalid in JSON/JSONC strings.
					return nil, false
				}
				i++
			}
			if !closed {
				return nil, false
			}
			raw := src[start:i]
			var decoded string
			if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
				return nil, false
			}
			emit(jtokString, raw, decoded, startLine, startLine)

		default:
			if c == '-' || (c >= '0' && c <= '9') {
				start := i
				for i < n {
					ch := src[i]
					if (ch >= '0' && ch <= '9') || ch == '-' || ch == '+' || ch == '.' || ch == 'e' || ch == 'E' {
						i++
					} else {
						break
					}
				}
				raw := src[start:i]
				if !json.Valid([]byte(raw)) {
					return nil, false
				}
				emit(jtokNumber, raw, "", line, line)
				continue
			}
			if strings.HasPrefix(src[i:], "true") && isJSONCDelimAfter(src, i+4) {
				emit(jtokTrue, "true", "", line, line)
				i += 4
				continue
			}
			if strings.HasPrefix(src[i:], "false") && isJSONCDelimAfter(src, i+5) {
				emit(jtokFalse, "false", "", line, line)
				i += 5
				continue
			}
			if strings.HasPrefix(src[i:], "null") && isJSONCDelimAfter(src, i+4) {
				emit(jtokNull, "null", "", line, line)
				i += 4
				continue
			}
			return nil, false
		}
	}

	tokens = append(tokens, jsoncToken{
		kind:            jtokEOF,
		startLine:       line,
		endLine:         line,
		leadingComments: pending,
	})
	return tokens, true
}

func isJSONCDelimAfter(src string, idx int) bool {
	if idx >= len(src) {
		return true
	}
	c := src[idx]
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' ||
		c == ',' || c == '}' || c == ']' || c == ':' || c == '/'
}

type jsoncParser struct {
	tokens []jsoncToken
	pos    int
}

func (p *jsoncParser) peek() jsoncToken {
	if p.pos >= len(p.tokens) {
		return jsoncToken{kind: jtokEOF}
	}
	return p.tokens[p.pos]
}

func (p *jsoncParser) next() jsoncToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *jsoncParser) parseValue() (*jsoncNode, bool) {
	tok := p.peek()
	switch tok.kind {
	case jtokLBrace:
		return p.parseObject()
	case jtokLBracket:
		return p.parseArray()
	case jtokString:
		p.next()
		return &jsoncNode{kind: jsoncScalar, scalarKind: jsoncString, raw: tok.raw, strVal: tok.strVal}, true
	case jtokNumber:
		p.next()
		return &jsoncNode{kind: jsoncScalar, scalarKind: jsoncNumber, raw: tok.raw}, true
	case jtokTrue, jtokFalse:
		p.next()
		return &jsoncNode{kind: jsoncScalar, scalarKind: jsoncBool, raw: tok.raw}, true
	case jtokNull:
		p.next()
		return &jsoncNode{kind: jsoncScalar, scalarKind: jsoncNull, raw: tok.raw}, true
	default:
		return nil, false
	}
}

func (p *jsoncParser) parseObject() (*jsoncNode, bool) {
	openTok := p.next() // '{'
	if openTok.kind != jtokLBrace {
		return nil, false
	}
	node := &jsoncNode{kind: jsoncObject}
	seen := map[string]struct{}{}

	if p.peek().kind == jtokRBrace {
		closeTok := p.next()
		node.trailingComments = extractCommentTexts(closeTok.leadingComments)
		return node, true
	}

	var carryComments []jsoncComment
	for {
		tok := p.peek()
		if tok.kind == jtokRBrace {
			allTrailing := append(carryComments, tok.leadingComments...)
			node.trailingComments = extractCommentTexts(allTrailing)
			p.next()
			return node, true
		}
		if tok.kind != jtokString {
			return nil, false
		}
		keyTok := p.next()
		if _, dup := seen[keyTok.strVal]; dup {
			return nil, false
		}
		seen[keyTok.strVal] = struct{}{}

		rawHead := append(carryComments, keyTok.leadingComments...)
		carryComments = nil
		head, floating := splitAttachedComments(rawHead, keyTok.startLine)
		if floating {
			node.hasFloating = true
		}

		colonTok := p.next()
		if colonTok.kind != jtokColon {
			return nil, false
		}
		var mid []string
		mid = append(mid, extractCommentTexts(colonTok.leadingComments)...)
		mid = append(mid, extractCommentTexts(p.peek().leadingComments)...)

		val, ok := p.parseValue()
		if !ok {
			return nil, false
		}
		valEndLine := p.tokens[p.pos-1].endLine

		var inlineComment string
		afterTok := p.peek()
		if afterTok.kind == jtokComma {
			commaTok := p.next()
			mid = append(mid, extractCommentTexts(commaTok.leadingComments)...)
			endLine := commaTok.endLine
			// Check if the next token's leading comments begin with an inline comment on endLine.
			nextTok := p.peek()
			inline, rem := peelInlineComment(nextTok.leadingComments, endLine)
			inlineComment = inline
			// Rewrite remaining comments into carryComments and clear nextTok's leading comments.
			carryComments = rem
			if p.pos < len(p.tokens) {
				p.tokens[p.pos].leadingComments = nil
			}
			node.members = append(node.members, jsoncMember{
				key:           keyTok.strVal,
				val:           val,
				headComments:  head,
				midComments:   mid,
				inlineComment: inlineComment,
			})
			if p.peek().kind == jtokRBrace {
				node.hasTrailingComma = true
				closeTok := p.next()
				allTrailing := append(carryComments, closeTok.leadingComments...)
				node.trailingComments = extractCommentTexts(allTrailing)
				return node, true
			}
			continue
		}
		if afterTok.kind == jtokRBrace {
			inline, rem := peelInlineComment(afterTok.leadingComments, valEndLine)
			inlineComment = inline
			node.members = append(node.members, jsoncMember{
				key:           keyTok.strVal,
				val:           val,
				headComments:  head,
				midComments:   mid,
				inlineComment: inlineComment,
			})
			node.trailingComments = extractCommentTexts(rem)
			p.next()
			return node, true
		}
		return nil, false
	}
}

func (p *jsoncParser) parseArray() (*jsoncNode, bool) {
	openTok := p.next() // '['
	if openTok.kind != jtokLBracket {
		return nil, false
	}
	node := &jsoncNode{kind: jsoncArray}

	if p.peek().kind == jtokRBracket {
		closeTok := p.next()
		node.trailingComments = extractCommentTexts(closeTok.leadingComments)
		return node, true
	}

	var carryComments []jsoncComment
	for {
		tok := p.peek()
		if tok.kind == jtokRBracket {
			allTrailing := append(carryComments, tok.leadingComments...)
			node.trailingComments = extractCommentTexts(allTrailing)
			p.next()
			return node, true
		}
		rawHead := append(carryComments, tok.leadingComments...)
		carryComments = nil
		if p.pos < len(p.tokens) {
			p.tokens[p.pos].leadingComments = nil
		}
		head := extractCommentTexts(rawHead)

		val, ok := p.parseValue()
		if !ok {
			return nil, false
		}
		valEndLine := p.tokens[p.pos-1].endLine

		var inlineComment string
		afterTok := p.peek()
		if afterTok.kind == jtokComma {
			commaTok := p.next()
			// Preserve any comment between value and comma as trailing head or fail safe?
			// Attach to inline if single-line; otherwise keep as comment.
			preComma := extractCommentTexts(commaTok.leadingComments)
			endLine := commaTok.endLine
			nextTok := p.peek()
			inline, rem := peelInlineComment(nextTok.leadingComments, endLine)
			if len(preComma) > 0 {
				if inline == "" && len(preComma) == 1 {
					inline = preComma[0]
				} else {
					head = append(head, preComma...)
				}
			}
			inlineComment = inline
			carryComments = rem
			if p.pos < len(p.tokens) {
				p.tokens[p.pos].leadingComments = nil
			}
			node.items = append(node.items, jsoncArrayItem{
				val:           val,
				headComments:  head,
				inlineComment: inlineComment,
			})
			if p.peek().kind == jtokRBracket {
				node.hasTrailingComma = true
				closeTok := p.next()
				allTrailing := append(carryComments, closeTok.leadingComments...)
				node.trailingComments = extractCommentTexts(allTrailing)
				return node, true
			}
			continue
		}
		if afterTok.kind == jtokRBracket {
			inline, rem := peelInlineComment(afterTok.leadingComments, valEndLine)
			inlineComment = inline
			node.items = append(node.items, jsoncArrayItem{
				val:           val,
				headComments:  head,
				inlineComment: inlineComment,
			})
			node.trailingComments = extractCommentTexts(rem)
			p.next()
			return node, true
		}
		return nil, false
	}
}

func extractCommentTexts(comments []jsoncComment) []string {
	if len(comments) == 0 {
		return nil
	}
	out := make([]string, len(comments))
	for i, c := range comments {
		out[i] = c.text
	}
	return out
}

// splitAttachedComments checks whether all leading comments form a contiguous
// block directly above targetLine (no blank line gap). If any comment is
// separated from the next comment or targetLine by a blank line, floating=true.
func splitAttachedComments(comments []jsoncComment, targetLine int) ([]string, bool) {
	if len(comments) == 0 {
		return nil, false
	}
	floating := false
	for i := 0; i < len(comments); i++ {
		nextLine := targetLine
		if i+1 < len(comments) {
			nextLine = comments[i+1].startLine
		}
		if nextLine-comments[i].endLine > 1 {
			floating = true
		}
	}
	return extractCommentTexts(comments), floating
}

func peelInlineComment(comments []jsoncComment, line int) (string, []jsoncComment) {
	if len(comments) == 0 {
		return "", nil
	}
	if comments[0].startLine == line && comments[0].endLine == line {
		return comments[0].text, comments[1:]
	}
	return "", comments
}

func jsoncEqual(a, b *jsoncNode) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case jsoncScalar:
		if a.scalarKind != b.scalarKind {
			return false
		}
		if a.scalarKind == jsoncString {
			return a.strVal == b.strVal
		}
		return a.raw == b.raw
	case jsoncArray:
		if len(a.items) != len(b.items) {
			return false
		}
		if !stringSlicesEqual(a.trailingComments, b.trailingComments) {
			return false
		}
		for i := range a.items {
			if !stringSlicesEqual(a.items[i].headComments, b.items[i].headComments) ||
				a.items[i].inlineComment != b.items[i].inlineComment ||
				!jsoncEqual(a.items[i].val, b.items[i].val) {
				return false
			}
		}
		return true
	case jsoncObject:
		if len(a.members) != len(b.members) {
			return false
		}
		if !stringSlicesEqual(a.trailingComments, b.trailingComments) {
			return false
		}
		bm := make(map[string]jsoncMember, len(b.members))
		for _, m := range b.members {
			bm[m.key] = m
		}
		for _, m := range a.members {
			om, ok := bm[m.key]
			if !ok || !jsoncMemberEqual(m, om) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func jsoncMemberEqual(a, b jsoncMember) bool {
	return a.key == b.key &&
		a.inlineComment == b.inlineComment &&
		stringSlicesEqual(a.headComments, b.headComments) &&
		stringSlicesEqual(a.midComments, b.midComments) &&
		jsoncEqual(a.val, b.val)
}

func mergeJSONCNode(base, ours, theirs *jsoncNode) (*jsoncNode, bool) {
	if jsoncEqual(ours, theirs) {
		return ours, true
	}
	if jsoncEqual(base, ours) {
		return theirs, true
	}
	if jsoncEqual(base, theirs) {
		return ours, true
	}
	if base.kind != jsoncObject || ours.kind != jsoncObject || theirs.kind != jsoncObject {
		return nil, false
	}
	// If any side has detached/floating comments inside an object that BOTH sides
	// modified, fail safe so comments are never ambiguously dropped or misattached.
	if base.hasFloating || ours.hasFloating || theirs.hasFloating {
		return nil, false
	}

	trailing, ok := mergeStringSlice3(base.trailingComments, ours.trailingComments, theirs.trailingComments)
	if !ok {
		return nil, false
	}

	bMap := make(map[string]jsoncMember, len(base.members))
	for _, m := range base.members {
		bMap[m.key] = m
	}
	oMap := make(map[string]jsoncMember, len(ours.members))
	for _, m := range ours.members {
		oMap[m.key] = m
	}
	tMap := make(map[string]jsoncMember, len(theirs.members))
	for _, m := range theirs.members {
		tMap[m.key] = m
	}

	var merged []jsoncMember
	handled := map[string]struct{}{}

	for _, tm := range theirs.members {
		k := tm.key
		handled[k] = struct{}{}
		bm, inB := bMap[k]
		om, inO := oMap[k]

		switch {
		case inB && inO:
			mv, ok := mergeJSONCNode(bm.val, om.val, tm.val)
			if !ok {
				return nil, false
			}
			head, ok := mergeStringSlice3(bm.headComments, om.headComments, tm.headComments)
			if !ok {
				return nil, false
			}
			mid, ok := mergeStringSlice3(bm.midComments, om.midComments, tm.midComments)
			if !ok {
				return nil, false
			}
			inline, ok := mergeString3(bm.inlineComment, om.inlineComment, tm.inlineComment)
			if !ok {
				return nil, false
			}
			merged = append(merged, jsoncMember{
				key:           k,
				val:           mv,
				headComments:  head,
				midComments:   mid,
				inlineComment: inline,
			})

		case inB && !inO:
			// Deleted by ours; only safe if theirs left value and comments unchanged.
			if !jsoncMemberEqual(bm, tm) {
				return nil, false
			}

		case !inB && !inO:
			merged = append(merged, tm)

		case !inB && inO:
			if !jsoncMemberEqual(om, tm) {
				return nil, false
			}
			merged = append(merged, om)
		}
	}

	for _, om := range ours.members {
		k := om.key
		if _, done := handled[k]; done {
			continue
		}
		handled[k] = struct{}{}
		if bm, inB := bMap[k]; inB {
			if !jsoncMemberEqual(bm, om) {
				return nil, false
			}
			continue
		}
		merged = append(merged, om)
	}

	useTrailingComma := base.hasTrailingComma || (ours.hasTrailingComma && theirs.hasTrailingComma)
	return &jsoncNode{
		kind:             jsoncObject,
		members:          merged,
		trailingComments: trailing,
		hasTrailingComma: useTrailingComma,
	}, true
}

func detectJSONCIndent(src string) string {
	lines := strings.Split(src, "\n")
	if len(lines) <= 1 {
		return "  "
	}
	inBlock := false
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if inBlock {
			if strings.Contains(trimmed, "*/") {
				inBlock = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasPrefix(trimmed, "/*") {
			if !strings.Contains(trimmed[2:], "*/") {
				inBlock = true
			}
			continue
		}
		if line[0] == '\t' {
			return "\t"
		}
		if line[0] == ' ' {
			n := 0
			for n < len(line) && line[n] == ' ' {
				n++
			}
			if n > 0 && n <= 8 {
				return strings.Repeat(" ", n)
			}
		}
	}
	return "  "
}

func encodeJSONCDoc(buf *bytes.Buffer, doc *jsoncDoc) bool {
	for _, c := range doc.leadingComments {
		buf.WriteString(c)
		buf.WriteByte('\n')
	}
	if !encodeJSONCNode(buf, doc.root, doc.indent, 0) {
		return false
	}
	for _, c := range doc.trailingComments {
		buf.WriteByte('\n')
		buf.WriteString(c)
	}
	if doc.trailingNewline {
		buf.WriteByte('\n')
	}
	return true
}

func writeIndentedComment(buf *bytes.Buffer, c, pad string) {
	lines := strings.Split(c, "\n")
	for i, l := range lines {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(pad)
		if i == 0 {
			buf.WriteString(strings.TrimSpace(l))
		} else {
			buf.WriteString(strings.TrimLeft(l, " \t"))
		}
	}
}

func encodeJSONCNode(buf *bytes.Buffer, n *jsoncNode, indent string, depth int) bool {
	if indent == "" {
		indent = "  "
	}
	switch n.kind {
	case jsoncScalar:
		buf.WriteString(n.raw)
		return true

	case jsoncArray:
		if len(n.items) == 0 && len(n.trailingComments) == 0 {
			buf.WriteString("[]")
			return true
		}
		buf.WriteByte('[')
		childPad := strings.Repeat(indent, depth+1)
		for i, item := range n.items {
			for _, hc := range item.headComments {
				buf.WriteByte('\n')
				writeIndentedComment(buf, hc, childPad)
			}
			buf.WriteByte('\n')
			buf.WriteString(childPad)
			if !encodeJSONCNode(buf, item.val, indent, depth+1) {
				return false
			}
			if i < len(n.items)-1 || n.hasTrailingComma {
				buf.WriteByte(',')
			}
			if item.inlineComment != "" {
				buf.WriteByte(' ')
				buf.WriteString(item.inlineComment)
			}
		}
		for _, tc := range n.trailingComments {
			buf.WriteByte('\n')
			writeIndentedComment(buf, tc, childPad)
		}
		buf.WriteByte('\n')
		buf.WriteString(strings.Repeat(indent, depth))
		buf.WriteByte(']')
		return true

	case jsoncObject:
		if len(n.members) == 0 && len(n.trailingComments) == 0 {
			buf.WriteString("{}")
			return true
		}
		buf.WriteByte('{')
		childPad := strings.Repeat(indent, depth+1)
		for i, m := range n.members {
			for _, hc := range m.headComments {
				buf.WriteByte('\n')
				writeIndentedComment(buf, hc, childPad)
			}
			buf.WriteByte('\n')
			buf.WriteString(childPad)
			keyBytes, err := json.Marshal(m.key)
			if err != nil {
				return false
			}
			buf.Write(keyBytes)
			buf.WriteString(": ")
			for _, mc := range m.midComments {
				if strings.HasPrefix(mc, "/*") {
					buf.WriteString(mc)
					buf.WriteByte(' ')
				} else {
					buf.WriteString(mc)
					buf.WriteByte('\n')
					buf.WriteString(childPad)
				}
			}
			if !encodeJSONCNode(buf, m.val, indent, depth+1) {
				return false
			}
			if i < len(n.members)-1 || n.hasTrailingComma {
				buf.WriteByte(',')
			}
			if m.inlineComment != "" {
				buf.WriteByte(' ')
				buf.WriteString(m.inlineComment)
			}
		}
		for _, tc := range n.trailingComments {
			buf.WriteByte('\n')
			writeIndentedComment(buf, tc, childPad)
		}
		buf.WriteByte('\n')
		buf.WriteString(strings.Repeat(indent, depth))
		buf.WriteByte('}')
		return true

	default:
		return false
	}
}

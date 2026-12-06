package merge

import (
	"bytes"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Protobuf (.proto) pure-Go structural parser and 3-way auto-merger
// ---------------------------------------------------------------------------

const (
	protoMaxFieldTag = 536870911 // 2^29 - 1
	protoResLow      = 19000
	protoResHigh     = 19999
)

type protoTokKind int

const (
	ptokEOF protoTokKind = iota
	ptokIdent
	ptokString
	ptokInt
	ptokFloat
	ptokSym
)

type protoComment struct {
	text      string
	start     int
	end       int
	startLine int
	endLine   int
}

type protoToken struct {
	kind            protoTokKind
	raw             string
	strVal          string
	start           int
	end             int
	startLine       int
	endLine         int
	leadingComments []protoComment
}

type protoTagRange struct {
	lo int64
	hi int64
}

type protoItemKind int

const (
	pitemSyntax protoItemKind = iota
	pitemPackage
	pitemOption
	pitemMessage
	pitemEnum
	pitemService
	pitemExtend
	pitemRPC
	pitemField
	pitemMapField
	pitemOneof
	pitemReserved
	pitemExtensions
	pitemEnumValue
)

type protoImport struct {
	modifier      string // "", "public", "weak"
	path          string
	headComments  []string
	inlineComment string
}

type protoItem struct {
	kind              protoItemKind
	key               string
	name              string // symbol name (message/enum/service/rpc/field/oneof/enumval)
	raw               string // verbatim source incl. attached head comments & trailing inline comment
	normRaw           string
	headComments      []string
	inlineComment     string
	hasTag            bool
	tag               int64
	reservedRanges    []protoTagRange
	reservedNames     []string
	isAllowAliasTrue  bool
	headerPrefix      string // e.g. "message User {"
	openInlineComment string
	children          []*protoItem
	trailingComments  []string
	hasFloating       bool
	childIndent       string
	rebuilt           bool // true when structurally merged (render from children instead of raw)
}

type protoFile struct {
	leadingComments  []string
	trailingComments []string
	syntaxKind       string // "syntax" or "edition" or ""
	syntaxItem       *protoItem
	packageItem      *protoItem
	imports          []protoImport
	decls            []*protoItem
	hasFloatingTop   bool
	trailingNewline  bool
}

func mergeProto(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseProto(base)
	if !ok {
		return nil, false
	}
	o, ok := parseProto(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseProto(theirs)
	if !ok {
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

	syntaxItem, ok := mergeProtoOptionalSingle(b.syntaxItem, o.syntaxItem, t.syntaxItem)
	if !ok {
		return nil, false
	}
	pkgItem, ok := mergeProtoOptionalSingle(b.packageItem, o.packageItem, t.packageItem)
	if !ok {
		return nil, false
	}

	imports, ok := mergeProtoImports(b.imports, o.imports, t.imports)
	if !ok {
		return nil, false
	}

	if b.hasFloatingTop || o.hasFloatingTop || t.hasFloatingTop {
		return nil, false
	}

	decls, ok := mergeProtoDeclSlice(b.decls, o.decls, t.decls)
	if !ok {
		return nil, false
	}

	merged := &protoFile{
		leadingComments:  leading,
		trailingComments: trailing,
		syntaxItem:       syntaxItem,
		packageItem:      pkgItem,
		imports:          imports,
		decls:            decls,
		trailingNewline:  b.trailingNewline || o.trailingNewline || t.trailingNewline,
	}

	if !validateProtoFile(merged) {
		return nil, false
	}

	out := renderProtoFile(merged)
	// Self-verify merged output re-parses and passes full semantic validation.
	recheck, ok := parseProto(out)
	if !ok || !validateProtoFile(recheck) {
		return nil, false
	}
	return out, true
}

// ---------------------------------------------------------------------------
// Lexer
// ---------------------------------------------------------------------------

func lexProto(src string) ([]protoToken, bool) {
	var tokens []protoToken
	var pending []protoComment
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
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			startLine := line
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			pending = append(pending, protoComment{
				text:      strings.TrimRight(src[start:i], " \t\r"),
				start:     start,
				end:       i,
				startLine: startLine,
				endLine:   startLine,
			})
			continue
		}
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
			pending = append(pending, protoComment{
				text:      src[start:i],
				start:     start,
				end:       i,
				startLine: startLine,
				endLine:   line,
			})
			continue
		}

		emit := func(kind protoTokKind, raw, strVal string, start, end, sLine, eLine int) {
			tokens = append(tokens, protoToken{
				kind:            kind,
				raw:             raw,
				strVal:          strVal,
				start:           start,
				end:             end,
				startLine:       sLine,
				endLine:         eLine,
				leadingComments: pending,
			})
			pending = nil
		}

		if c == '"' || c == '\'' {
			quote := c
			start := i
			startLine := line
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				ch := src[i]
				if ch == '\n' || ch == 0 {
					return nil, false
				}
				if ch == '\\' {
					if i+1 >= n {
						return nil, false
					}
					i++
					esc := src[i]
					switch esc {
					case 'a':
						sb.WriteByte('\a')
						i++
					case 'b':
						sb.WriteByte('\b')
						i++
					case 'f':
						sb.WriteByte('\f')
						i++
					case 'n':
						sb.WriteByte('\n')
						i++
					case 'r':
						sb.WriteByte('\r')
						i++
					case 't':
						sb.WriteByte('\t')
						i++
					case 'v':
						sb.WriteByte('\v')
						i++
					case '\\', '\'', '"', '?':
						sb.WriteByte(esc)
						i++
					case 'x', 'X':
						if i+2 >= n {
							return nil, false
						}
						v, err := strconv.ParseUint(src[i+1:i+3], 16, 8)
						if err != nil {
							return nil, false
						}
						sb.WriteByte(byte(v))
						i += 3
					case 'u':
						if i+4 >= n {
							return nil, false
						}
						v, err := strconv.ParseUint(src[i+1:i+5], 16, 32)
						if err != nil || !utf8.ValidRune(rune(v)) {
							return nil, false
						}
						sb.WriteRune(rune(v))
						i += 5
					case 'U':
						if i+8 >= n {
							return nil, false
						}
						v, err := strconv.ParseUint(src[i+1:i+9], 16, 32)
						if err != nil || !utf8.ValidRune(rune(v)) {
							return nil, false
						}
						sb.WriteRune(rune(v))
						i += 9
					default:
						if esc >= '0' && esc <= '7' {
							endOct := i + 1
							for endOct < n && endOct < i+3 && src[endOct] >= '0' && src[endOct] <= '7' {
								endOct++
							}
							v, err := strconv.ParseUint(src[i:endOct], 8, 8)
							if err != nil {
								return nil, false
							}
							sb.WriteByte(byte(v))
							i = endOct
						} else {
							return nil, false
						}
					}
					continue
				}
				if ch == quote {
					i++
					closed = true
					break
				}
				sb.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, false
			}
			emit(ptokString, src[start:i], sb.String(), start, i, startLine, startLine)
			continue
		}

		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			start := i
			for i < n {
				ch := src[i]
				if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' {
					i++
				} else {
					break
				}
			}
			emit(ptokIdent, src[start:i], "", start, i, line, line)
			continue
		}

		if c >= '0' && c <= '9' {
			start := i
			isFloat := false
			if c == '0' && i+1 < n && (src[i+1] == 'x' || src[i+1] == 'X') {
				i += 2
				hexStart := i
				for i < n && isHexDigit(src[i]) {
					i++
				}
				if i == hexStart {
					return nil, false
				}
				emit(ptokInt, src[start:i], "", start, i, line, line)
				continue
			}
			for i < n && src[i] >= '0' && src[i] <= '9' {
				i++
			}
			if i < n && src[i] == '.' {
				isFloat = true
				i++
				for i < n && src[i] >= '0' && src[i] <= '9' {
					i++
				}
			}
			if i < n && (src[i] == 'e' || src[i] == 'E') {
				isFloat = true
				i++
				if i < n && (src[i] == '+' || src[i] == '-') {
					i++
				}
				expStart := i
				for i < n && src[i] >= '0' && src[i] <= '9' {
					i++
				}
				if i == expStart {
					return nil, false
				}
			}
			if isFloat {
				emit(ptokFloat, src[start:i], "", start, i, line, line)
			} else {
				emit(ptokInt, src[start:i], "", start, i, line, line)
			}
			continue
		}

		switch c {
		case '{', '}', '(', ')', '[', ']', '<', '>', ';', ',', '=', '.', ':', '-', '+':
			emit(ptokSym, src[i:i+1], "", i, i+1, line, line)
			i++
		default:
			return nil, false
		}
	}

	tokens = append(tokens, protoToken{
		kind:            ptokEOF,
		start:           n,
		end:             n,
		startLine:       line,
		endLine:         line,
		leadingComments: pending,
	})
	return tokens, true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// ---------------------------------------------------------------------------
// Parser
// ---------------------------------------------------------------------------

type protoParser struct {
	src    string
	tokens []protoToken
	pos    int
}

func (p *protoParser) peek() protoToken {
	if p.pos >= len(p.tokens) {
		return protoToken{kind: ptokEOF}
	}
	return p.tokens[p.pos]
}

func (p *protoParser) next() protoToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *protoParser) matchSym(sym string) bool {
	tok := p.peek()
	if tok.kind == ptokSym && tok.raw == sym {
		p.pos++
		return true
	}
	return false
}

// consumeCommentsBefore returns attached head comments for the next token,
// whether any comment was detached (separated by a blank line), and the byte
// offset where the attached head comments begin (or tok.start if none).
func (p *protoParser) consumeHeadComments(tok protoToken) (head []string, floating bool, startOff int, detached []protoComment) {
	if len(tok.leadingComments) == 0 {
		return nil, false, tok.start, nil
	}
	// Walk backwards from tok.startLine to find the contiguous comment block directly above tok.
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

// peelTrailingInlineComment inspects the leading comments of the NEXT token
// after an item ending on endLine. If the first comment is on endLine, it is
// consumed from the next token and returned along with its end byte offset.
func (p *protoParser) peelTrailingInlineComment(endLine, itemEnd int) (string, int) {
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

func (p *protoParser) parseQualifiedIdent() (string, bool) {
	var sb strings.Builder
	if p.matchSym(".") {
		sb.WriteByte('.')
	}
	tok := p.next()
	if tok.kind != ptokIdent {
		return "", false
	}
	sb.WriteString(tok.raw)
	for p.matchSym(".") {
		nt := p.next()
		if nt.kind != ptokIdent {
			return "", false
		}
		sb.WriteByte('.')
		sb.WriteString(nt.raw)
	}
	return sb.String(), true
}

func (p *protoParser) parseOptionName() (string, bool) {
	var sb strings.Builder
	for {
		if p.matchSym("(") {
			sb.WriteByte('(')
			qid, ok := p.parseQualifiedIdent()
			if !ok || !p.matchSym(")") {
				return "", false
			}
			sb.WriteString(qid)
			sb.WriteByte(')')
		} else {
			tok := p.next()
			if tok.kind != ptokIdent {
				return "", false
			}
			sb.WriteString(tok.raw)
		}
		if p.matchSym(".") {
			sb.WriteByte('.')
			continue
		}
		break
	}
	return sb.String(), true
}

func (p *protoParser) parseOptionValue() (string, bool) {
	startPos := p.pos
	tok := p.peek()
	if tok.kind == ptokSym && tok.raw == "{" {
		if !p.skipBalanced("{", "}") {
			return "", false
		}
		return p.src[p.tokens[startPos].start:p.tokens[p.pos-1].end], true
	}
	// Scalar or signed scalar or concatenated strings or identifier.
	if tok.kind == ptokSym && (tok.raw == "-" || tok.raw == "+") {
		p.next()
		nt := p.next()
		if nt.kind != ptokInt && nt.kind != ptokFloat && nt.kind != ptokIdent {
			return "", false
		}
		return p.src[p.tokens[startPos].start:nt.end], true
	}
	if tok.kind == ptokString {
		p.next()
		for p.peek().kind == ptokString {
			p.next()
		}
		return p.src[p.tokens[startPos].start:p.tokens[p.pos-1].end], true
	}
	if tok.kind == ptokInt || tok.kind == ptokFloat || tok.kind == ptokIdent {
		p.next()
		return tok.raw, true
	}
	return "", false
}

func (p *protoParser) skipBalanced(openSym, closeSym string) bool {
	if !p.matchSym(openSym) {
		return false
	}
	depth := 1
	for depth > 0 {
		tok := p.next()
		if tok.kind == ptokEOF {
			return false
		}
		if tok.kind == ptokSym {
			if tok.raw == openSym {
				depth++
			} else if tok.raw == closeSym {
				depth--
			}
		}
	}
	return true
}

func (p *protoParser) parseCompactFieldOptions() bool {
	if !p.matchSym("[") {
		return true
	}
	if p.matchSym("]") {
		return false // empty [] is invalid in proto
	}
	for {
		if _, ok := p.parseOptionName(); !ok {
			return false
		}
		if !p.matchSym("=") {
			return false
		}
		if _, ok := p.parseOptionValue(); !ok {
			return false
		}
		if p.matchSym(",") {
			continue
		}
		return p.matchSym("]")
	}
}

func parseProtoInt64(raw string, neg bool) (int64, bool) {
	v, err := strconv.ParseInt(raw, 0, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		v = -v
	}
	return v, true
}

func parseProtoRaw(data []byte) (*protoFile, bool) {
	if !utf8.Valid(data) {
		return nil, false
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	src = strings.TrimPrefix(src, "\xef\xbb\xbf")
	if strings.TrimSpace(src) == "" {
		return nil, false
	}

	tokens, ok := lexProto(src)
	if !ok || len(tokens) == 0 {
		return nil, false
	}

	p := &protoParser{src: src, tokens: tokens}
	file := &protoFile{trailingNewline: strings.HasSuffix(src, "\n")}
	seenAny := false
	seenDeclAfterImports := false

	for p.peek().kind != ptokEOF {
		// Skip empty statements ';'.
		if p.peek().kind == ptokSym && p.peek().raw == ";" {
			if len(p.peek().leadingComments) > 0 {
				file.hasFloatingTop = true
			}
			p.next()
			continue
		}

		tok := p.peek()
		head, floating, startOff, detached := p.consumeHeadComments(tok)
		if !seenAny && len(detached) > 0 {
			for _, c := range detached {
				file.leadingComments = append(file.leadingComments, c.text)
			}
			floating = false
		}
		if floating {
			file.hasFloatingTop = true
		}
		seenAny = true

		if tok.kind != ptokIdent {
			return nil, false
		}

		switch tok.raw {
		case "syntax", "edition":
			if file.syntaxItem != nil {
				return nil, false
			}
			kw := p.next().raw
			if !p.matchSym("=") {
				return nil, false
			}
			valTok := p.next()
			if valTok.kind != ptokString {
				return nil, false
			}
			semi := p.next()
			if semi.kind != ptokSym || semi.raw != ";" {
				return nil, false
			}
			inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
			raw := strings.TrimSpace(src[startOff:endOff])
			file.syntaxKind = kw
			file.syntaxItem = &protoItem{
				kind:          pitemSyntax,
				key:           "syntax",
				name:          kw + "=" + valTok.strVal,
				raw:           raw,
				normRaw:       raw,
				headComments:  head,
				inlineComment: inline,
			}

		case "package":
			if file.packageItem != nil {
				return nil, false
			}
			p.next()
			pkgName, ok := p.parseQualifiedIdent()
			if !ok {
				return nil, false
			}
			semi := p.next()
			if semi.kind != ptokSym || semi.raw != ";" {
				return nil, false
			}
			inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
			raw := strings.TrimSpace(src[startOff:endOff])
			file.packageItem = &protoItem{
				kind:          pitemPackage,
				key:           "package",
				name:          pkgName,
				raw:           raw,
				normRaw:       raw,
				headComments:  head,
				inlineComment: inline,
			}

		case "import":
			if seenDeclAfterImports {
				// Interleaved import after top-level definitions; fail safe.
				return nil, false
			}
			p.next()
			mod := ""
			if p.peek().kind == ptokIdent && (p.peek().raw == "public" || p.peek().raw == "weak") {
				mod = p.next().raw
			}
			pathTok := p.next()
			if pathTok.kind != ptokString {
				return nil, false
			}
			semi := p.next()
			if semi.kind != ptokSym || semi.raw != ";" {
				return nil, false
			}
			inline, _ := p.peelTrailingInlineComment(semi.endLine, semi.end)
			file.imports = append(file.imports, protoImport{
				modifier:      mod,
				path:          pathTok.strVal,
				headComments:  head,
				inlineComment: inline,
			})

		case "option":
			item, ok := p.parseOptionItem(head, startOff)
			if !ok {
				return nil, false
			}
			file.decls = append(file.decls, item)

		case "message":
			seenDeclAfterImports = true
			item, ok := p.parseMessageItem(head, startOff)
			if !ok {
				return nil, false
			}
			file.decls = append(file.decls, item)

		case "enum":
			seenDeclAfterImports = true
			item, ok := p.parseEnumItem(head, startOff)
			if !ok {
				return nil, false
			}
			file.decls = append(file.decls, item)

		case "service":
			seenDeclAfterImports = true
			item, ok := p.parseServiceItem(head, startOff)
			if !ok {
				return nil, false
			}
			file.decls = append(file.decls, item)

		case "extend":
			seenDeclAfterImports = true
			item, ok := p.parseExtendItem(head, startOff)
			if !ok {
				return nil, false
			}
			file.decls = append(file.decls, item)

		default:
			return nil, false
		}
	}

	eofTok := p.peek()
	for _, c := range eofTok.leadingComments {
		file.trailingComments = append(file.trailingComments, c.text)
	}

	return file, true
}

func parseProto(data []byte) (*protoFile, bool) {
	file, ok := parseProtoRaw(data)
	if !ok || !validateProtoFile(file) {
		return nil, false
	}
	return file, true
}

func (p *protoParser) parseOptionItem(head []string, startOff int) (*protoItem, bool) {
	p.next() // "option"
	optName, ok := p.parseOptionName()
	if !ok {
		return nil, false
	}
	if !p.matchSym("=") {
		return nil, false
	}
	optVal, ok := p.parseOptionValue()
	if !ok {
		return nil, false
	}
	semi := p.next()
	if semi.kind != ptokSym || semi.raw != ";" {
		return nil, false
	}
	inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	return &protoItem{
		kind:             pitemOption,
		key:              "option:" + optName,
		name:             optName,
		raw:              raw,
		normRaw:          raw,
		headComments:     head,
		inlineComment:    inline,
		isAllowAliasTrue: optName == "allow_alias" && strings.TrimSpace(optVal) == "true",
	}, true
}

func (p *protoParser) parseReservedItem(head []string, startOff int, isEnum bool) (*protoItem, bool) {
	p.next() // "reserved"
	var ranges []protoTagRange
	var names []string
	maxVal := int64(protoMaxFieldTag)
	if isEnum {
		maxVal = math.MaxInt32
	}

	tok := p.peek()
	switch {
	case tok.kind == ptokString:
		for {
			st := p.next()
			if st.kind != ptokString {
				return nil, false
			}
			names = append(names, st.strVal)
			if p.matchSym(",") {
				continue
			}
			break
		}
	case tok.kind == ptokIdent:
		// Protobuf Editions 2023+ allows unquoted identifiers in `reserved foo, bar;`.
		for {
			id := p.next()
			if id.kind != ptokIdent {
				return nil, false
			}
			names = append(names, id.raw)
			if p.matchSym(",") {
				continue
			}
			break
		}
	case tok.kind == ptokInt || (tok.kind == ptokSym && tok.raw == "-"):
		for {
			neg := p.matchSym("-")
			loTok := p.next()
			if loTok.kind != ptokInt {
				return nil, false
			}
			lo, ok := parseProtoInt64(loTok.raw, neg)
			if !ok {
				return nil, false
			}
			hi := lo
			if p.peek().kind == ptokIdent && p.peek().raw == "to" {
				p.next()
				if p.peek().kind == ptokIdent && p.peek().raw == "max" {
					p.next()
					hi = maxVal
				} else {
					negHi := p.matchSym("-")
					hiTok := p.next()
					if hiTok.kind != ptokInt {
						return nil, false
					}
					v, ok := parseProtoInt64(hiTok.raw, negHi)
					if !ok {
						return nil, false
					}
					hi = v
				}
			}
			if hi < lo {
				return nil, false
			}
			ranges = append(ranges, protoTagRange{lo: lo, hi: hi})
			if p.matchSym(",") {
				continue
			}
			break
		}
	default:
		return nil, false
	}

	semi := p.next()
	if semi.kind != ptokSym || semi.raw != ";" {
		return nil, false
	}
	inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])

	var keyParts []string
	for _, r := range ranges {
		keyParts = append(keyParts, strconv.FormatInt(r.lo, 10)+".."+strconv.FormatInt(r.hi, 10))
	}
	for _, n := range names {
		keyParts = append(keyParts, strconv.Quote(n))
	}

	return &protoItem{
		kind:           pitemReserved,
		key:            "reserved:" + strings.Join(keyParts, ","),
		raw:            raw,
		normRaw:        raw,
		headComments:   head,
		inlineComment:  inline,
		reservedRanges: ranges,
		reservedNames:  names,
	}, true
}

func (p *protoParser) parseExtensionsItem(head []string, startOff int) (*protoItem, bool) {
	p.next() // "extensions"
	var ranges []protoTagRange
	for {
		loTok := p.next()
		if loTok.kind != ptokInt {
			return nil, false
		}
		lo, ok := parseProtoInt64(loTok.raw, false)
		if !ok || lo <= 0 {
			return nil, false
		}
		hi := lo
		if p.peek().kind == ptokIdent && p.peek().raw == "to" {
			p.next()
			if p.peek().kind == ptokIdent && p.peek().raw == "max" {
				p.next()
				hi = protoMaxFieldTag
			} else {
				hiTok := p.next()
				if hiTok.kind != ptokInt {
					return nil, false
				}
				v, ok := parseProtoInt64(hiTok.raw, false)
				if !ok {
					return nil, false
				}
				hi = v
			}
		}
		if hi < lo {
			return nil, false
		}
		ranges = append(ranges, protoTagRange{lo: lo, hi: hi})
		if p.matchSym(",") {
			continue
		}
		break
	}
	if !p.parseCompactFieldOptions() {
		return nil, false
	}
	semi := p.next()
	if semi.kind != ptokSym || semi.raw != ";" {
		return nil, false
	}
	inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	var keyParts []string
	for _, r := range ranges {
		keyParts = append(keyParts, strconv.FormatInt(r.lo, 10)+".."+strconv.FormatInt(r.hi, 10))
	}
	return &protoItem{
		kind:           pitemExtensions,
		key:            "extensions:" + strings.Join(keyParts, ","),
		raw:            raw,
		normRaw:        raw,
		headComments:   head,
		inlineComment:  inline,
		reservedRanges: ranges,
	}, true
}

func (p *protoParser) detectBlockChildIndent(openOff int) string {
	// Inspect line after '{' to determine child indentation (default 2 spaces).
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
		indentLen := 0
		for indentLen < len(line) && (line[indentLen] == ' ' || line[indentLen] == '\t') {
			indentLen++
		}
		if indentLen > 0 {
			return line[:indentLen]
		}
		break
	}
	return "  "
}

func (p *protoParser) parseServiceItem(head []string, startOff int) (*protoItem, bool) {
	kwTok := p.next() // "service"
	nameTok := p.next()
	if nameTok.kind != ptokIdent {
		return nil, false
	}
	openTok := p.next()
	if openTok.kind != ptokSym || openTok.raw != "{" {
		return nil, false
	}
	openInline, _ := p.peelTrailingInlineComment(openTok.endLine, openTok.end)
	headerPrefix := strings.TrimSpace(p.src[kwTok.start:openTok.end])
	childIndent := p.detectBlockChildIndent(openTok.end)

	var children []*protoItem
	hasFloating := false

	for !(p.peek().kind == ptokSym && p.peek().raw == "}") {
		if p.peek().kind == ptokEOF {
			return nil, false
		}
		if p.peek().kind == ptokSym && p.peek().raw == ";" {
			if len(p.peek().leadingComments) > 0 {
				hasFloating = true
			}
			p.next()
			continue
		}
		tok := p.peek()
		cHead, cFloat, cStart, _ := p.consumeHeadComments(tok)
		if cFloat {
			hasFloating = true
		}
		if tok.kind != ptokIdent {
			return nil, false
		}
		switch tok.raw {
		case "option":
			opt, ok := p.parseOptionItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, opt)
		case "rpc":
			rpcItem, ok := p.parseRPCItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, rpcItem)
		default:
			return nil, false
		}
	}

	closeTok := p.next() // "}"
	var trailing []string
	for _, c := range closeTok.leadingComments {
		trailing = append(trailing, c.text)
	}
	inline, endOff := p.peelTrailingInlineComment(closeTok.endLine, closeTok.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])

	return &protoItem{
		kind:              pitemService,
		key:               "service:" + nameTok.raw,
		name:              nameTok.raw,
		raw:               raw,
		normRaw:           raw,
		headComments:      head,
		inlineComment:     inline,
		headerPrefix:      headerPrefix,
		openInlineComment: openInline,
		children:          children,
		trailingComments:  trailing,
		hasFloating:       hasFloating,
		childIndent:       childIndent,
	}, true
}

func (p *protoParser) parseRPCItem(head []string, startOff int) (*protoItem, bool) {
	p.next() // "rpc"
	nameTok := p.next()
	if nameTok.kind != ptokIdent {
		return nil, false
	}
	if !p.matchSym("(") {
		return nil, false
	}
	if p.peek().kind == ptokIdent && p.peek().raw == "stream" {
		p.next()
	}
	if _, ok := p.parseQualifiedIdent(); !ok {
		return nil, false
	}
	if !p.matchSym(")") {
		return nil, false
	}
	retTok := p.next()
	if retTok.kind != ptokIdent || retTok.raw != "returns" {
		return nil, false
	}
	if !p.matchSym("(") {
		return nil, false
	}
	if p.peek().kind == ptokIdent && p.peek().raw == "stream" {
		p.next()
	}
	if _, ok := p.parseQualifiedIdent(); !ok {
		return nil, false
	}
	if !p.matchSym(")") {
		return nil, false
	}

	var endLine, endPos int
	if p.peek().kind == ptokSym && p.peek().raw == "{" {
		if !p.skipBalanced("{", "}") {
			return nil, false
		}
		lastTok := p.tokens[p.pos-1]
		endLine = lastTok.endLine
		endPos = lastTok.end
		// Optional trailing semicolon after '}'
		if p.peek().kind == ptokSym && p.peek().raw == ";" {
			semi := p.next()
			endLine = semi.endLine
			endPos = semi.end
		}
	} else {
		semi := p.next()
		if semi.kind != ptokSym || semi.raw != ";" {
			return nil, false
		}
		endLine = semi.endLine
		endPos = semi.end
	}
	inline, endOff := p.peelTrailingInlineComment(endLine, endPos)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	return &protoItem{
		kind:          pitemRPC,
		key:           "rpc:" + nameTok.raw,
		name:          nameTok.raw,
		raw:           raw,
		normRaw:       raw,
		headComments:  head,
		inlineComment: inline,
	}, true
}

func (p *protoParser) parseEnumItem(head []string, startOff int) (*protoItem, bool) {
	kwTok := p.next() // "enum"
	nameTok := p.next()
	if nameTok.kind != ptokIdent {
		return nil, false
	}
	openTok := p.next()
	if openTok.kind != ptokSym || openTok.raw != "{" {
		return nil, false
	}
	openInline, _ := p.peelTrailingInlineComment(openTok.endLine, openTok.end)
	headerPrefix := strings.TrimSpace(p.src[kwTok.start:openTok.end])
	childIndent := p.detectBlockChildIndent(openTok.end)

	var children []*protoItem
	hasFloating := false

	for !(p.peek().kind == ptokSym && p.peek().raw == "}") {
		if p.peek().kind == ptokEOF {
			return nil, false
		}
		if p.peek().kind == ptokSym && p.peek().raw == ";" {
			if len(p.peek().leadingComments) > 0 {
				hasFloating = true
			}
			p.next()
			continue
		}
		tok := p.peek()
		cHead, cFloat, cStart, _ := p.consumeHeadComments(tok)
		if cFloat {
			hasFloating = true
		}
		if tok.kind != ptokIdent {
			return nil, false
		}
		switch tok.raw {
		case "option":
			opt, ok := p.parseOptionItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, opt)
		case "reserved":
			res, ok := p.parseReservedItem(cHead, cStart, true)
			if !ok {
				return nil, false
			}
			children = append(children, res)
		default:
			valTok := p.next()
			if !p.matchSym("=") {
				return nil, false
			}
			neg := p.matchSym("-")
			numTok := p.next()
			if numTok.kind != ptokInt {
				return nil, false
			}
			tag, ok := parseProtoInt64(numTok.raw, neg)
			if !ok || tag < math.MinInt32 || tag > math.MaxInt32 {
				return nil, false
			}
			if !p.parseCompactFieldOptions() {
				return nil, false
			}
			semi := p.next()
			if semi.kind != ptokSym || semi.raw != ";" {
				return nil, false
			}
			inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
			raw := strings.TrimSpace(p.src[cStart:endOff])
			children = append(children, &protoItem{
				kind:          pitemEnumValue,
				key:           "enumval:" + valTok.raw,
				name:          valTok.raw,
				raw:           raw,
				normRaw:       raw,
				headComments:  cHead,
				inlineComment: inline,
				hasTag:        true,
				tag:           tag,
			})
		}
	}

	closeTok := p.next() // "}"
	var trailing []string
	for _, c := range closeTok.leadingComments {
		trailing = append(trailing, c.text)
	}
	inline, endOff := p.peelTrailingInlineComment(closeTok.endLine, closeTok.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])

	return &protoItem{
		kind:              pitemEnum,
		key:               "enum:" + nameTok.raw,
		name:              nameTok.raw,
		raw:               raw,
		normRaw:           raw,
		headComments:      head,
		inlineComment:     inline,
		headerPrefix:      headerPrefix,
		openInlineComment: openInline,
		children:          children,
		trailingComments:  trailing,
		hasFloating:       hasFloating,
		childIndent:       childIndent,
	}, true
}

func (p *protoParser) parseMessageItem(head []string, startOff int) (*protoItem, bool) {
	kwTok := p.next() // "message"
	nameTok := p.next()
	if nameTok.kind != ptokIdent {
		return nil, false
	}
	openTok := p.next()
	if openTok.kind != ptokSym || openTok.raw != "{" {
		return nil, false
	}
	openInline, _ := p.peelTrailingInlineComment(openTok.endLine, openTok.end)
	headerPrefix := strings.TrimSpace(p.src[kwTok.start:openTok.end])
	childIndent := p.detectBlockChildIndent(openTok.end)

	var children []*protoItem
	hasFloating := false

	for !(p.peek().kind == ptokSym && p.peek().raw == "}") {
		if p.peek().kind == ptokEOF {
			return nil, false
		}
		if p.peek().kind == ptokSym && p.peek().raw == ";" {
			if len(p.peek().leadingComments) > 0 {
				hasFloating = true
			}
			p.next()
			continue
		}
		tok := p.peek()
		cHead, cFloat, cStart, _ := p.consumeHeadComments(tok)
		if cFloat {
			hasFloating = true
		}

		// Distinguish keyword statements from fields named "option"/"message"/"map"/etc.
		// Check lookahead: e.g. `option foo = ...`, `message Foo {`, `enum Foo {`, `oneof foo {`,
		// `reserved ...;`, `extensions ...;`, `extend Foo {`, `map<K, V> name = N;`
		switch {
		case tok.kind == ptokIdent && tok.raw == "option":
			opt, ok := p.parseOptionItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, opt)

		case tok.kind == ptokIdent && tok.raw == "reserved":
			res, ok := p.parseReservedItem(cHead, cStart, false)
			if !ok {
				return nil, false
			}
			children = append(children, res)

		case tok.kind == ptokIdent && tok.raw == "extensions":
			ext, ok := p.parseExtensionsItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, ext)

		case tok.kind == ptokIdent && tok.raw == "message":
			sub, ok := p.parseMessageItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, sub)

		case tok.kind == ptokIdent && tok.raw == "enum":
			sub, ok := p.parseEnumItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, sub)

		case tok.kind == ptokIdent && tok.raw == "oneof":
			oo, ok := p.parseOneofItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, oo)

		case tok.kind == ptokIdent && tok.raw == "extend":
			ex, ok := p.parseExtendItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, ex)

		case tok.kind == ptokIdent && tok.raw == "map" && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].kind == ptokSym && p.tokens[p.pos+1].raw == "<":
			mf, ok := p.parseMapFieldItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, mf)

		default:
			f, ok := p.parseFieldItem(cHead, cStart, false)
			if !ok {
				return nil, false
			}
			children = append(children, f)
		}
	}

	closeTok := p.next() // "}"
	var trailing []string
	for _, c := range closeTok.leadingComments {
		trailing = append(trailing, c.text)
	}
	inline, endOff := p.peelTrailingInlineComment(closeTok.endLine, closeTok.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])

	return &protoItem{
		kind:              pitemMessage,
		key:               "message:" + nameTok.raw,
		name:              nameTok.raw,
		raw:               raw,
		normRaw:           raw,
		headComments:      head,
		inlineComment:     inline,
		headerPrefix:      headerPrefix,
		openInlineComment: openInline,
		children:          children,
		trailingComments:  trailing,
		hasFloating:       hasFloating,
		childIndent:       childIndent,
	}, true
}

func (p *protoParser) parseOneofItem(head []string, startOff int) (*protoItem, bool) {
	kwTok := p.next() // "oneof"
	nameTok := p.next()
	if nameTok.kind != ptokIdent {
		return nil, false
	}
	openTok := p.next()
	if openTok.kind != ptokSym || openTok.raw != "{" {
		return nil, false
	}
	openInline, _ := p.peelTrailingInlineComment(openTok.endLine, openTok.end)
	headerPrefix := strings.TrimSpace(p.src[kwTok.start:openTok.end])
	childIndent := p.detectBlockChildIndent(openTok.end)

	var children []*protoItem
	hasFloating := false

	for !(p.peek().kind == ptokSym && p.peek().raw == "}") {
		if p.peek().kind == ptokEOF {
			return nil, false
		}
		if p.peek().kind == ptokSym && p.peek().raw == ";" {
			if len(p.peek().leadingComments) > 0 {
				hasFloating = true
			}
			p.next()
			continue
		}
		tok := p.peek()
		cHead, cFloat, cStart, _ := p.consumeHeadComments(tok)
		if cFloat {
			hasFloating = true
		}
		if tok.kind == ptokIdent && tok.raw == "option" {
			opt, ok := p.parseOptionItem(cHead, cStart)
			if !ok {
				return nil, false
			}
			children = append(children, opt)
			continue
		}
		f, ok := p.parseFieldItem(cHead, cStart, true)
		if !ok {
			return nil, false
		}
		children = append(children, f)
	}

	closeTok := p.next() // "}"
	var trailing []string
	for _, c := range closeTok.leadingComments {
		trailing = append(trailing, c.text)
	}
	inline, endOff := p.peelTrailingInlineComment(closeTok.endLine, closeTok.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])

	return &protoItem{
		kind:              pitemOneof,
		key:               "oneof:" + nameTok.raw,
		name:              nameTok.raw,
		raw:               raw,
		normRaw:           raw,
		headComments:      head,
		inlineComment:     inline,
		headerPrefix:      headerPrefix,
		openInlineComment: openInline,
		children:          children,
		trailingComments:  trailing,
		hasFloating:       hasFloating,
		childIndent:       childIndent,
	}, true
}

func (p *protoParser) parseMapFieldItem(head []string, startOff int) (*protoItem, bool) {
	p.next() // "map"
	if !p.matchSym("<") {
		return nil, false
	}
	keyType := p.next()
	if keyType.kind != ptokIdent {
		return nil, false
	}
	if !p.matchSym(",") {
		return nil, false
	}
	if _, ok := p.parseQualifiedIdent(); !ok {
		return nil, false
	}
	if !p.matchSym(">") {
		return nil, false
	}
	nameTok := p.next()
	if nameTok.kind != ptokIdent {
		return nil, false
	}
	if !p.matchSym("=") {
		return nil, false
	}
	numTok := p.next()
	if numTok.kind != ptokInt {
		return nil, false
	}
	tag, ok := parseProtoInt64(numTok.raw, false)
	if !ok {
		return nil, false
	}
	if !p.parseCompactFieldOptions() {
		return nil, false
	}
	semi := p.next()
	if semi.kind != ptokSym || semi.raw != ";" {
		return nil, false
	}
	inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	return &protoItem{
		kind:          pitemMapField,
		key:           "field:" + nameTok.raw,
		name:          nameTok.raw,
		raw:           raw,
		normRaw:       raw,
		headComments:  head,
		inlineComment: inline,
		hasTag:        true,
		tag:           tag,
	}, true
}

func (p *protoParser) parseFieldItem(head []string, startOff int, inOneof bool) (*protoItem, bool) {
	if !inOneof {
		if p.peek().kind == ptokIdent && (p.peek().raw == "optional" || p.peek().raw == "required" || p.peek().raw == "repeated") {
			p.next()
		}
	}
	// Fail safe on legacy proto2 `group` declarations.
	if p.peek().kind == ptokIdent && p.peek().raw == "group" {
		return nil, false
	}
	if _, ok := p.parseQualifiedIdent(); !ok {
		return nil, false
	}
	nameTok := p.next()
	if nameTok.kind != ptokIdent {
		return nil, false
	}
	if !p.matchSym("=") {
		return nil, false
	}
	numTok := p.next()
	if numTok.kind != ptokInt {
		return nil, false
	}
	tag, ok := parseProtoInt64(numTok.raw, false)
	if !ok {
		return nil, false
	}
	if !p.parseCompactFieldOptions() {
		return nil, false
	}
	semi := p.next()
	if semi.kind != ptokSym || semi.raw != ";" {
		return nil, false
	}
	inline, endOff := p.peelTrailingInlineComment(semi.endLine, semi.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	return &protoItem{
		kind:          pitemField,
		key:           "field:" + nameTok.raw,
		name:          nameTok.raw,
		raw:           raw,
		normRaw:       raw,
		headComments:  head,
		inlineComment: inline,
		hasTag:        true,
		tag:           tag,
	}, true
}

func (p *protoParser) parseExtendItem(head []string, startOff int) (*protoItem, bool) {
	p.next() // "extend"
	target, ok := p.parseQualifiedIdent()
	if !ok {
		return nil, false
	}
	if p.peek().kind != ptokSym || p.peek().raw != "{" {
		return nil, false
	}
	if !p.skipBalanced("{", "}") {
		return nil, false
	}
	closeTok := p.tokens[p.pos-1]
	inline, endOff := p.peelTrailingInlineComment(closeTok.endLine, closeTok.end)
	raw := strings.TrimSpace(p.src[startOff:endOff])
	return &protoItem{
		kind:          pitemExtend,
		key:           "extend:" + target,
		name:          target,
		raw:           raw,
		normRaw:       raw,
		headComments:  head,
		inlineComment: inline,
	}, true
}

// ---------------------------------------------------------------------------
// Semantic Validation (Tag Uniqueness, Reserved Ranges/Names, Symbol Collisions)
// ---------------------------------------------------------------------------

func validateProtoFile(f *protoFile) bool {
	seenImports := map[string]struct{}{}
	for _, imp := range f.imports {
		if _, dup := seenImports[imp.path]; dup {
			return false
		}
		seenImports[imp.path] = struct{}{}
	}
	seenKeys := map[string]struct{}{}
	seenTopSymbols := map[string]struct{}{}
	for _, d := range f.decls {
		if _, dup := seenKeys[d.key]; dup {
			return false
		}
		seenKeys[d.key] = struct{}{}
		switch d.kind {
		case pitemMessage:
			if _, dup := seenTopSymbols[d.name]; dup {
				return false
			}
			seenTopSymbols[d.name] = struct{}{}
			if !validateProtoMessage(d) {
				return false
			}
		case pitemEnum:
			if _, dup := seenTopSymbols[d.name]; dup {
				return false
			}
			seenTopSymbols[d.name] = struct{}{}
			if !validateProtoEnum(d) {
				return false
			}
		case pitemService:
			if _, dup := seenTopSymbols[d.name]; dup {
				return false
			}
			seenTopSymbols[d.name] = struct{}{}
			if !validateProtoService(d) {
				return false
			}
		}
	}
	return true
}

func rangesOverlap(ranges []protoTagRange) bool {
	if len(ranges) <= 1 {
		return false
	}
	cp := append([]protoTagRange(nil), ranges...)
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].lo != cp[j].lo {
			return cp[i].lo < cp[j].lo
		}
		return cp[i].hi < cp[j].hi
	})
	for i := 1; i < len(cp); i++ {
		if cp[i].lo <= cp[i-1].hi {
			return true
		}
	}
	return false
}

func tagInRanges(tag int64, ranges []protoTagRange) bool {
	for _, r := range ranges {
		if tag >= r.lo && tag <= r.hi {
			return true
		}
	}
	return false
}

func validateProtoService(svc *protoItem) bool {
	seenKeys := map[string]struct{}{}
	seenRPC := map[string]struct{}{}
	for _, c := range svc.children {
		if _, dup := seenKeys[c.key]; dup {
			return false
		}
		seenKeys[c.key] = struct{}{}
		if c.kind == pitemRPC {
			if _, dup := seenRPC[c.name]; dup {
				return false
			}
			seenRPC[c.name] = struct{}{}
		}
	}
	return true
}

func validateProtoEnum(en *protoItem) bool {
	seenKeys := map[string]struct{}{}
	seenValNames := map[string]struct{}{}
	seenTags := map[int64]struct{}{}
	var resRanges []protoTagRange
	resNames := map[string]struct{}{}
	allowAlias := false

	for _, c := range en.children {
		if _, dup := seenKeys[c.key]; dup {
			return false
		}
		seenKeys[c.key] = struct{}{}
		if c.kind == pitemOption && c.isAllowAliasTrue {
			allowAlias = true
		}
		if c.kind == pitemReserved {
			resRanges = append(resRanges, c.reservedRanges...)
			for _, rn := range c.reservedNames {
				if _, dup := resNames[rn]; dup {
					return false
				}
				resNames[rn] = struct{}{}
			}
		}
	}
	if rangesOverlap(resRanges) {
		return false
	}

	for _, c := range en.children {
		if c.kind != pitemEnumValue {
			continue
		}
		if _, dup := seenValNames[c.name]; dup {
			return false
		}
		seenValNames[c.name] = struct{}{}
		if _, reserved := resNames[c.name]; reserved {
			return false
		}
		if tagInRanges(c.tag, resRanges) {
			return false
		}
		if !allowAlias {
			if _, dup := seenTags[c.tag]; dup {
				return false
			}
		}
		seenTags[c.tag] = struct{}{}
	}
	return true
}

func validateProtoMessage(msg *protoItem) bool {
	seenKeys := map[string]struct{}{}
	seenFieldNames := map[string]struct{}{}
	seenTags := map[int64]struct{}{}
	seenNestedTypes := map[string]struct{}{}
	var resRanges []protoTagRange
	var extRanges []protoTagRange
	resNames := map[string]struct{}{}

	for _, c := range msg.children {
		if _, dup := seenKeys[c.key]; dup {
			return false
		}
		seenKeys[c.key] = struct{}{}
		switch c.kind {
		case pitemReserved:
			resRanges = append(resRanges, c.reservedRanges...)
			for _, rn := range c.reservedNames {
				if _, dup := resNames[rn]; dup {
					return false
				}
				resNames[rn] = struct{}{}
			}
		case pitemExtensions:
			extRanges = append(extRanges, c.reservedRanges...)
		}
	}
	if rangesOverlap(resRanges) || rangesOverlap(extRanges) {
		return false
	}

	checkField := func(name string, tag int64) bool {
		if tag < 1 || tag > protoMaxFieldTag || (tag >= protoResLow && tag <= protoResHigh) {
			return false
		}
		if _, dup := seenFieldNames[name]; dup {
			return false
		}
		seenFieldNames[name] = struct{}{}
		if _, dup := seenTags[tag]; dup {
			return false
		}
		seenTags[tag] = struct{}{}
		if _, reserved := resNames[name]; reserved {
			return false
		}
		if tagInRanges(tag, resRanges) || tagInRanges(tag, extRanges) {
			return false
		}
		return true
	}

	for _, c := range msg.children {
		switch c.kind {
		case pitemField, pitemMapField:
			if !checkField(c.name, c.tag) {
				return false
			}
		case pitemOneof:
			if _, dup := seenFieldNames[c.name]; dup {
				return false
			}
			if _, reserved := resNames[c.name]; reserved {
				return false
			}
			seenFieldNames[c.name] = struct{}{}
			seenOneofKeys := map[string]struct{}{}
			for _, oc := range c.children {
				if _, dup := seenOneofKeys[oc.key]; dup {
					return false
				}
				seenOneofKeys[oc.key] = struct{}{}
				if oc.kind == pitemField {
					if !checkField(oc.name, oc.tag) {
						return false
					}
				}
			}
		case pitemMessage:
			if _, dup := seenNestedTypes[c.name]; dup {
				return false
			}
			seenNestedTypes[c.name] = struct{}{}
			if !validateProtoMessage(c) {
				return false
			}
		case pitemEnum:
			if _, dup := seenNestedTypes[c.name]; dup {
				return false
			}
			seenNestedTypes[c.name] = struct{}{}
			if !validateProtoEnum(c) {
				return false
			}
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// 3-Way Structural Merge
// ---------------------------------------------------------------------------

func mergeProtoOptionalSingle(base, ours, theirs *protoItem) (*protoItem, bool) {
	eq := func(a, b *protoItem) bool {
		if a == nil || b == nil {
			return a == b
		}
		return a.normRaw == b.normRaw
	}
	if eq(ours, theirs) {
		return ours, true
	}
	if eq(base, ours) {
		return theirs, true
	}
	if eq(base, theirs) {
		return ours, true
	}
	return nil, false
}

func protoImportEqual(a, b protoImport) bool {
	return a.modifier == b.modifier && a.path == b.path &&
		a.inlineComment == b.inlineComment && stringSlicesEqual(a.headComments, b.headComments)
}

func mergeProtoImports(base, ours, theirs []protoImport) ([]protoImport, bool) {
	bMap := make(map[string]protoImport, len(base))
	for _, imp := range base {
		bMap[imp.path] = imp
	}
	oMap := make(map[string]protoImport, len(ours))
	for _, imp := range ours {
		oMap[imp.path] = imp
	}
	tMap := make(map[string]protoImport, len(theirs))
	for _, imp := range theirs {
		tMap[imp.path] = imp
	}

	paths := map[string]struct{}{}
	for p := range bMap {
		paths[p] = struct{}{}
	}
	for p := range oMap {
		paths[p] = struct{}{}
	}
	for p := range tMap {
		paths[p] = struct{}{}
	}

	var merged []protoImport
	for p := range paths {
		bi, inB := bMap[p]
		oi, inO := oMap[p]
		ti, inT := tMap[p]
		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if !protoImportEqual(bi, ti) {
				return nil, false
			}
		case inB && inO && !inT:
			if !protoImportEqual(bi, oi) {
				return nil, false
			}
		case inB && inO && inT:
			mod, ok := mergeString3(bi.modifier, oi.modifier, ti.modifier)
			if !ok {
				return nil, false
			}
			head, ok := mergeStringSlice3(bi.headComments, oi.headComments, ti.headComments)
			if !ok {
				return nil, false
			}
			inline, ok := mergeString3(bi.inlineComment, oi.inlineComment, ti.inlineComment)
			if !ok {
				return nil, false
			}
			merged = append(merged, protoImport{modifier: mod, path: p, headComments: head, inlineComment: inline})
		case !inB && inO && !inT:
			merged = append(merged, oi)
		case !inB && !inO && inT:
			merged = append(merged, ti)
		case !inB && inO && inT:
			if oi.modifier != ti.modifier {
				return nil, false
			}
			head, ok := mergeStringSlice3(nil, oi.headComments, ti.headComments)
			if !ok {
				return nil, false
			}
			inline, ok := mergeString3("", oi.inlineComment, ti.inlineComment)
			if !ok {
				return nil, false
			}
			merged = append(merged, protoImport{modifier: oi.modifier, path: p, headComments: head, inlineComment: inline})
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		return merged[i].path < merged[j].path
	})
	return merged, true
}

func protoItemsSliceEqual(a, b []*protoItem) bool {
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

func mergeProtoDeclSlice(baseItems, oursItems, theirsItems []*protoItem) ([]*protoItem, bool) {
	if protoItemsSliceEqual(oursItems, theirsItems) {
		return oursItems, true
	}
	if protoItemsSliceEqual(baseItems, oursItems) {
		return theirsItems, true
	}
	if protoItemsSliceEqual(baseItems, theirsItems) {
		return oursItems, true
	}

	baseIndex := make(map[string]int, len(baseItems))
	for i, d := range baseItems {
		baseIndex[d.key] = i
	}

	indexSide := func(items []*protoItem) (map[string]*protoItem, [][]*protoItem, bool) {
		byKey := make(map[string]*protoItem, len(items))
		slots := make([][]*protoItem, len(baseItems)+1)
		lastBaseIdx := -1
		for _, d := range items {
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

	oursByKey, oursSlots, ok := indexSide(oursItems)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(theirsItems)
	if !ok {
		return nil, false
	}

	addedTheirs := map[string]*protoItem{}
	for _, slot := range theirsSlots {
		for _, d := range slot {
			addedTheirs[d.key] = d
		}
	}
	for _, slot := range oursSlots {
		for _, d := range slot {
			if td, dup := addedTheirs[d.key]; dup && td.normRaw != d.normRaw {
				return nil, false
			}
		}
	}

	var out []*protoItem
	emitted := map[string]struct{}{}
	emit := func(d *protoItem) bool {
		if _, dup := emitted[d.key]; dup {
			return false
		}
		emitted[d.key] = struct{}{}
		out = append(out, d)
		return true
	}
	emitSlot := func(idx int) bool {
		for _, td := range theirsSlots[idx] {
			if !emit(td) {
				return false
			}
		}
		for _, od := range oursSlots[idx] {
			if td, dup := addedTheirs[od.key]; dup {
				if td.normRaw != od.normRaw {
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

	for i, bd := range baseItems {
		if !emitSlot(i) {
			return nil, false
		}
		od, inO := oursByKey[bd.key]
		td, inT := theirsByKey[bd.key]
		switch {
		case !inO && !inT:
			continue
		case !inO && inT:
			if td.normRaw != bd.normRaw {
				return nil, false
			}
		case inO && !inT:
			if od.normRaw != bd.normRaw {
				return nil, false
			}
		default:
			md, ok := mergeProtoItem(bd, od, td)
			if !ok {
				return nil, false
			}
			if !emit(md) {
				return nil, false
			}
		}
	}
	if !emitSlot(len(baseItems)) {
		return nil, false
	}
	return out, true
}

func mergeProtoItem(base, ours, theirs *protoItem) (*protoItem, bool) {
	if ours.normRaw == theirs.normRaw {
		return ours, true
	}
	if base.normRaw == ours.normRaw {
		return theirs, true
	}
	if base.normRaw == theirs.normRaw {
		return ours, true
	}

	// Only container items (message, enum, service, oneof) can be merged internally.
	switch base.kind {
	case pitemMessage, pitemEnum, pitemService, pitemOneof:
		if ours.kind != base.kind || theirs.kind != base.kind {
			return nil, false
		}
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
		mergedChildren, ok := mergeProtoDeclSlice(base.children, ours.children, theirs.children)
		if !ok {
			return nil, false
		}

		// For enums, even if allow_alias=true, fail safe if ours and theirs both
		// added or changed enum values that collide on the SAME tag number.
		if base.kind == pitemEnum {
			if !checkProtoEnumConcurrentTagCollisions(base.children, ours.children, theirs.children, mergedChildren) {
				return nil, false
			}
		}

		merged := &protoItem{
			kind:              base.kind,
			key:               base.key,
			name:              base.name,
			headComments:      head,
			inlineComment:     closeInline,
			headerPrefix:      base.headerPrefix,
			openInlineComment: openInline,
			children:          mergedChildren,
			trailingComments:  trailing,
			childIndent:       base.childIndent,
			rebuilt:           true,
		}
		switch base.kind {
		case pitemMessage:
			if !validateProtoMessage(merged) {
				return nil, false
			}
		case pitemEnum:
			if !validateProtoEnum(merged) {
				return nil, false
			}
		case pitemService:
			if !validateProtoService(merged) {
				return nil, false
			}
		}
		return merged, true

	default:
		return nil, false
	}
}

func checkProtoEnumConcurrentTagCollisions(baseChildren, oursChildren, theirsChildren, mergedChildren []*protoItem) bool {
	baseTags := map[string]int64{}
	for _, c := range baseChildren {
		if c.kind == pitemEnumValue {
			baseTags[c.name] = c.tag
		}
	}
	touchedNames := map[string]struct{}{}
	markTouched := func(list []*protoItem) {
		for _, c := range list {
			if c.kind != pitemEnumValue {
				continue
			}
			bt, inB := baseTags[c.name]
			if !inB || bt != c.tag {
				touchedNames[c.name] = struct{}{}
			}
		}
	}
	markTouched(oursChildren)
	markTouched(theirsChildren)

	tagOwners := map[int64][]string{}
	for _, c := range mergedChildren {
		if c.kind == pitemEnumValue {
			tagOwners[c.tag] = append(tagOwners[c.tag], c.name)
		}
	}
	for _, owners := range tagOwners {
		if len(owners) <= 1 {
			continue
		}
		// If ANY newly added/modified enum value collides with another enum value's tag, fail safe.
		for _, name := range owners {
			if _, touched := touchedNames[name]; touched {
				return false
			}
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Renderer
// ---------------------------------------------------------------------------

func renderProtoFile(f *protoFile) []byte {
	var blocks []string

	if len(f.leadingComments) > 0 {
		blocks = append(blocks, strings.Join(f.leadingComments, "\n"))
	}
	if f.syntaxItem != nil {
		blocks = append(blocks, f.syntaxItem.raw)
	}
	if f.packageItem != nil {
		blocks = append(blocks, f.packageItem.raw)
	}
	if len(f.imports) > 0 {
		var impLines []string
		for _, imp := range f.imports {
			impLines = append(impLines, imp.headComments...)
			var sb strings.Builder
			sb.WriteString("import ")
			if imp.modifier != "" {
				sb.WriteString(imp.modifier)
				sb.WriteByte(' ')
			}
			sb.WriteString(strconv.Quote(imp.path))
			sb.WriteByte(';')
			if imp.inlineComment != "" {
				sb.WriteByte(' ')
				sb.WriteString(imp.inlineComment)
			}
			impLines = append(impLines, sb.String())
		}
		blocks = append(blocks, strings.Join(impLines, "\n"))
	}

	var optGroup []string
	flushOpts := func() {
		if len(optGroup) > 0 {
			blocks = append(blocks, strings.Join(optGroup, "\n"))
			optGroup = nil
		}
	}
	for _, d := range f.decls {
		if d.kind == pitemOption {
			optGroup = append(optGroup, renderProtoItem(d, ""))
			continue
		}
		flushOpts()
		blocks = append(blocks, renderProtoItem(d, ""))
	}
	flushOpts()

	if len(f.trailingComments) > 0 {
		blocks = append(blocks, strings.Join(f.trailingComments, "\n"))
	}

	var buf bytes.Buffer
	buf.WriteString(strings.Join(blocks, "\n\n"))
	if f.trailingNewline {
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func indentMultilineBlock(raw, pad string) string {
	lines := strings.Split(raw, "\n")
	// Detect minimum existing indentation of lines[1:] so we preserve relative nested indentation.
	minIndent := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		n := 0
		for n < len(lines[i]) && (lines[i][n] == ' ' || lines[i][n] == '\t') {
			n++
		}
		if minIndent < 0 || n < minIndent {
			minIndent = n
		}
	}
	if minIndent < 0 {
		minIndent = 0
	}

	var sb strings.Builder
	for i, line := range lines {
		if i > 0 {
			sb.WriteByte('\n')
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if i == 0 {
			sb.WriteString(pad)
			sb.WriteString(trimmed)
		} else {
			sub := line
			if len(sub) >= minIndent {
				sub = sub[minIndent:]
			} else {
				sub = strings.TrimLeft(sub, " \t")
			}
			sb.WriteString(pad)
			sb.WriteString(sub)
		}
	}
	return sb.String()
}

func renderProtoItem(item *protoItem, pad string) string {
	if !item.rebuilt && item.raw != "" {
		if pad == "" {
			return item.raw
		}
		return indentMultilineBlock(item.raw, pad)
	}

	var lines []string
	for _, hc := range item.headComments {
		lines = append(lines, indentMultilineBlock(hc, pad))
	}
	hdr := pad + item.headerPrefix
	if item.openInlineComment != "" {
		hdr += " " + item.openInlineComment
	}
	lines = append(lines, hdr)

	step := item.childIndent
	if step == "" {
		step = "  "
	}
	childPad := pad + step
	if pad != "" && strings.HasPrefix(step, pad) && len(step) > len(pad) {
		childPad = step
	}

	for _, c := range item.children {
		lines = append(lines, renderProtoItem(c, childPad))
	}
	for _, tc := range item.trailingComments {
		lines = append(lines, indentMultilineBlock(tc, childPad))
	}
	closeLine := pad + "}"
	if item.inlineComment != "" {
		closeLine += " " + item.inlineComment
	}
	lines = append(lines, closeLine)
	return strings.Join(lines, "\n")
}

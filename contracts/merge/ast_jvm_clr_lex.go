package merge

import (
	"strings"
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

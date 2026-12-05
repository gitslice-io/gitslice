package merge

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"
)

// braceLex tokenizes src according to prof, verifying UTF-8 validity, string
// and comment termination, PHP envelope purity, and balanced (), [], {}.
func braceLex(src []byte, prof braceLangProfile) ([]braceToken, bool) {
	if hasNulByte(src) || !utf8.Valid(src) {
		return nil, false
	}
	n := len(src)
	i := 0
	// Skip optional UTF-8 BOM.
	if n >= 3 && src[0] == 0xef && src[1] == 0xbb && src[2] == 0xbf {
		i = 3
	}

	var toks []braceToken
	var delimStack []byte
	line := 1
	lineStart := true

	// PHP requires a clean leading "<?php" tag (fail safe on mixed HTML/PHP templates).
	if prof.hasPHPEnvelope {
		if i+5 > n || !strings.EqualFold(string(src[i:i+5]), "<?php") {
			return nil, false
		}
		if i+5 < n && src[i+5] != ' ' && src[i+5] != '\t' && src[i+5] != '\r' && src[i+5] != '\n' {
			return nil, false
		}
		toks = append(toks, braceToken{
			kind:  braceTokPHPOpen,
			text:  string(src[i : i+5]),
			start: i,
			end:   i + 5,
			line:  line,
		})
		i += 5
		lineStart = false
	}

	countNewlines := func(start, end int) {
		for k := start; k < end; k++ {
			if src[k] == '\n' {
				line++
			}
		}
	}

	for i < n {
		c := src[i]
		if c == '\n' {
			line++
			lineStart = true
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}

		// PHP tags inside code: reject second "<?" and any "?>" followed by non-whitespace.
		if prof.hasPHPEnvelope {
			if c == '<' && i+1 < n && src[i+1] == '?' {
				return nil, false
			}
			if c == '?' && i+1 < n && src[i+1] == '>' {
				rest := bytes.TrimSpace(src[i+2:])
				if len(rest) > 0 {
					// Mixed HTML/PHP template: fail safe.
					return nil, false
				}
				toks = append(toks, braceToken{
					kind:  braceTokPHPClose,
					text:  "?>",
					start: i,
					end:   i + 2,
					line:  line,
				})
				i = n
				break
			}
		}

		// Swift preprocessor directives at start of line (#if, #elseif, #else, #endif).
		if prof.hasSwiftPreproc && lineStart && c == '#' {
			if dir, end, ok := braceScanSwiftPreproc(src, i); ok {
				toks = append(toks, braceToken{
					kind:      braceTokPreproc,
					text:      string(src[i:end]),
					directive: dir,
					start:     i,
					end:       end,
					line:      line,
				})
				i = end
				lineStart = false
				continue
			}
		}

		// DTS C-preprocessor directives at start of line (#include, #ifdef, #if, ...),
		// carefully excluding DTS property names like #address-cells or #size-cells.
		if prof.hasDTSPreproc && lineStart && c == '#' {
			if dir, end, ok := braceScanDTSPreproc(src, i); ok {
				startLine := line
				countNewlines(i, end)
				toks = append(toks, braceToken{
					kind:      braceTokPreproc,
					text:      string(src[i:end]),
					directive: dir,
					start:     i,
					end:       end,
					line:      startLine,
				})
				i = end
				lineStart = false
				continue
			}
		}

		// SystemVerilog backtick directives (`include, `ifdef, `timescale, ...) and macros (`WIDTH).
		if prof.hasSVBacktick && c == '`' {
			start := i
			j := i + 1
			for j < n && isIdentCont(src[j]) {
				j++
			}
			word := string(src[i+1 : j])
			if braceIsSVDirective(word) {
				end := braceScanLineContinued(src, j)
				startLine := line
				countNewlines(start, end)
				toks = append(toks, braceToken{
					kind:      braceTokPreproc,
					text:      string(src[start:end]),
					directive: strings.ToLower(word),
					start:     start,
					end:       end,
					line:      startLine,
				})
				i = end
				lineStart = false
				continue
			}
			if word != "" {
				toks = append(toks, braceToken{
					kind:  braceTokIdent,
					text:  string(src[start:j]),
					start: start,
					end:   j,
					line:  line,
				})
				i = j
				lineStart = false
				continue
			}
		}

		lineStart = false

		// Line comment: // ...
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			toks = append(toks, braceToken{kind: braceTokComment, text: string(src[start:i]), start: start, end: i, line: line})
			continue
		}

		// PHP hash line comment: # ... (NOT PHP 8 attribute "#[...]")
		if prof.hasHashComments && c == '#' && (i+1 >= n || src[i+1] != '[') {
			start := i
			i++
			for i < n && src[i] != '\n' {
				i++
			}
			toks = append(toks, braceToken{kind: braceTokComment, text: string(src[start:i]), start: start, end: i, line: line})
			continue
		}

		// Block comment: /* ... */ (with nesting for Kotlin, Swift, Scala)
		if prof.hasBlockComments && c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			startLine := line
			i += 2
			depth := 1
			for i < n && depth > 0 {
				if src[i] == '\n' {
					line++
				}
				if prof.nestedBlockComments && src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth != 0 {
				return nil, false
			}
			toks = append(toks, braceToken{kind: braceTokComment, text: string(src[start:i]), start: start, end: i, line: startLine})
			continue
		}

		// PHP heredoc / nowdoc: <<<IDENT ... IDENT
		if prof.hasPHPEnvelope && c == '<' && i+2 < n && src[i+1] == '<' && src[i+2] == '<' {
			if end, ok, matched := braceScanPHPHeredoc(src, i); matched {
				if !ok {
					return nil, false
				}
				startLine := line
				countNewlines(i, end)
				toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
				i = end
				continue
			}
		}

		// Swift extended string literals: #"..."#, ##"""..."""##
		if prof.hasSwiftStrings && c == '#' {
			if end, ok, matched := braceScanSwiftExtendedString(src, i); matched {
				if !ok {
					return nil, false
				}
				startLine := line
				countNewlines(i, end)
				toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
				i = end
				continue
			}
		}

		// Dart raw strings: r'...', r"...", r'''...''', r"""..."""
		if prof.hasDartRawStrings && c == 'r' && i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
			end, ok := braceScanDartRawString(src, i)
			if !ok {
				return nil, false
			}
			startLine := line
			countNewlines(i, end)
			toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
			i = end
			continue
		}

		// Triple double-quoted multiline string: """..."""
		if prof.hasTripleQuoteStr && c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			end, ok := braceScanTripleString(src, i, '"', prof)
			if !ok {
				return nil, false
			}
			startLine := line
			countNewlines(i, end)
			toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
			i = end
			continue
		}

		// Triple single-quoted multiline string (Dart): '''...'''
		if prof.hasTripleSingleStr && c == '\'' && i+2 < n && src[i+1] == '\'' && src[i+2] == '\'' {
			end, ok := braceScanTripleString(src, i, '\'', prof)
			if !ok {
				return nil, false
			}
			startLine := line
			countNewlines(i, end)
			toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
			i = end
			continue
		}

		// Double-quoted string: "..."
		if c == '"' {
			end, ok := braceScanQuotedString(src, i, '"', prof)
			if !ok {
				return nil, false
			}
			startLine := line
			countNewlines(i, end)
			toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
			i = end
			continue
		}

		// Single-quoted strings, char literals, Scala symbols, or SV sized literals.
		if c == '\'' {
			if prof.hasSVSizedLiterals {
				// SystemVerilog: '0, '1, 'x, 'z, 'hFF, 'd10, 'b01, '{...}
				start := i
				j := i + 1
				if j < n && isIdentCont(src[j]) {
					for j < n && (isIdentCont(src[j]) || src[j] == '?') {
						j++
					}
					toks = append(toks, braceToken{kind: braceTokNumber, text: string(src[start:j]), start: start, end: j, line: line})
					i = j
					continue
				}
				toks = append(toks, braceToken{kind: braceTokPunct, text: "'", start: start, end: start + 1, line: line})
				i++
				continue
			}
			if prof.hasSingleQuoteStr {
				end, ok := braceScanQuotedString(src, i, '\'', prof)
				if !ok {
					return nil, false
				}
				startLine := line
				countNewlines(i, end)
				toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
				i = end
				continue
			}
			if prof.hasCharLiteral {
				if end, ok := braceScanCharLiteral(src, i); ok {
					toks = append(toks, braceToken{kind: braceTokChar, text: string(src[i:end]), start: i, end: end, line: line})
					i = end
					continue
				}
				if prof.hasScalaSymbolLit && i+1 < n && isIdentStart(src[i+1]) {
					start := i
					j := i + 2
					for j < n && isIdentCont(src[j]) {
						j++
					}
					toks = append(toks, braceToken{kind: braceTokIdent, text: string(src[start:j]), start: start, end: j, line: line})
					i = j
					continue
				}
				return nil, false
			}
			// Swift/Gleam do not allow bare single quotes outside strings/comments.
			return nil, false
		}

		// Backtick: either QML JS template string or Kotlin/Swift/Scala backticked identifier.
		if c == '`' {
			if prof.hasBacktickTemplate {
				end, ok := braceScanBacktickTemplate(src, i)
				if !ok {
					return nil, false
				}
				startLine := line
				countNewlines(i, end)
				toks = append(toks, braceToken{kind: braceTokString, text: string(src[i:end]), start: i, end: end, line: startLine})
				i = end
				continue
			}
			if prof.hasBacktickIdent {
				start := i
				j := i + 1
				for j < n && src[j] != '`' && src[j] != '\n' && src[j] != '\r' {
					j++
				}
				if j >= n || src[j] != '`' || j == i+1 {
					return nil, false
				}
				j++
				toks = append(toks, braceToken{kind: braceTokIdent, text: string(src[start:j]), start: start, end: j, line: line})
				i = j
				continue
			}
		}

		// SystemVerilog escaped identifier: \non-whitespace
		if prof.hasBackslashIdent && c == '\\' && i+1 < n && src[i+1] > ' ' && src[i+1] < 0x7f {
			start := i
			j := i + 1
			for j < n && src[j] > ' ' && src[j] < 0x7f {
				j++
			}
			toks = append(toks, braceToken{kind: braceTokIdent, text: string(src[start:j]), start: start, end: j, line: line})
			i = j
			continue
		}

		// Identifier (including optional '$' prefix and Unicode letters).
		if isIdentStart(c) || (prof.hasDollarIdent && c == '$' && i+1 < n && (isIdentStart(src[i+1]) || (prof.lang == braceLangPHP && src[i+1] >= 0x80))) {
			start := i
			i++
			for i < n {
				if isIdentCont(src[i]) || (prof.hasDollarIdent && prof.lang != braceLangPHP && src[i] == '$') {
					i++
					continue
				}
				if prof.allowUnicodeIdent && src[i] >= 0x80 {
					r, sz := utf8.DecodeRune(src[i:])
					if sz > 0 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
						i += sz
						continue
					}
				}
				break
			}
			toks = append(toks, braceToken{kind: braceTokIdent, text: string(src[start:i]), start: start, end: i, line: line})
			continue
		}
		if prof.allowUnicodeIdent && c >= 0x80 {
			r, sz := utf8.DecodeRune(src[i:])
			if sz > 0 && unicode.IsLetter(r) {
				start := i
				i += sz
				for i < n {
					if isIdentCont(src[i]) {
						i++
						continue
					}
					if src[i] >= 0x80 {
						r2, sz2 := utf8.DecodeRune(src[i:])
						if sz2 > 0 && (unicode.IsLetter(r2) || unicode.IsDigit(r2) || r2 == '_') {
							i += sz2
							continue
						}
					}
					break
				}
				toks = append(toks, braceToken{kind: braceTokIdent, text: string(src[start:i]), start: start, end: i, line: line})
				continue
			}
		}

		// Number literal (including SystemVerilog sized numbers like 8'hFF, 32'sd0).
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n {
				if prof.hasSVSizedLiterals && src[i] == '\'' && i+1 < n && isIdentCont(src[i+1]) {
					i++
					for i < n && (isIdentCont(src[i]) || src[i] == '?') {
						i++
					}
					break
				}
				if (src[i] == 'e' || src[i] == 'E' || src[i] == 'p' || src[i] == 'P') && i+1 < n && (src[i+1] == '+' || src[i+1] == '-') {
					i += 2
					continue
				}
				if isIdentCont(src[i]) || (src[i] == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9') {
					i++
					continue
				}
				break
			}
			toks = append(toks, braceToken{kind: braceTokNumber, text: string(src[start:i]), start: start, end: i, line: line})
			continue
		}

		// Delimiters with balance verification.
		switch c {
		case '{', '(', '[':
			delimStack = append(delimStack, c)
			toks = append(toks, braceToken{kind: braceTokPunct, text: string(c), start: i, end: i + 1, line: line})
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
			toks = append(toks, braceToken{kind: braceTokPunct, text: string(c), start: i, end: i + 1, line: line})
			i++
			continue
		}

		// Multi-char punctuation.
		if i+2 < n {
			three := string(src[i : i+3])
			switch three {
			case "...", "===", "!==", "<<<", ">>>", "<=>":
				toks = append(toks, braceToken{kind: braceTokPunct, text: three, start: i, end: i + 3, line: line})
				i += 3
				continue
			}
		}
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "::", "->", "=>", "<-", "..", "==", "!=", "<=", ">=", "&&", "||", "<<", ">>",
				"+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "++", "--", "??", "?.", "?:", ":=", "|>":
				toks = append(toks, braceToken{kind: braceTokPunct, text: two, start: i, end: i + 2, line: line})
				i += 2
				continue
			}
		}

		if c >= 0x80 {
			return nil, false
		}
		toks = append(toks, braceToken{kind: braceTokPunct, text: string(c), start: i, end: i + 1, line: line})
		i++
	}

	if len(delimStack) != 0 {
		return nil, false
	}
	return toks, true
}

func braceScanSwiftPreproc(src []byte, start int) (string, int, bool) {
	n := len(src)
	j := start + 1
	for j < n && (src[j] == ' ' || src[j] == '\t') {
		j++
	}
	kwStart := j
	for j < n && isIdentCont(src[j]) {
		j++
	}
	dir := strings.ToLower(string(src[kwStart:j]))
	switch dir {
	case "if", "elseif", "else", "endif", "warning", "error", "sourcelocation":
		for j < n && src[j] != '\n' {
			j++
		}
		return dir, j, true
	default:
		return "", 0, false
	}
}

func braceScanDTSPreproc(src []byte, start int) (string, int, bool) {
	n := len(src)
	j := start + 1
	for j < n && (src[j] == ' ' || src[j] == '\t') {
		j++
	}
	kwStart := j
	for j < n && isIdentCont(src[j]) {
		j++
	}
	// If followed by '-', it is a DTS property name like #address-cells, not C preproc.
	if j < n && src[j] == '-' {
		return "", 0, false
	}
	dir := strings.ToLower(string(src[kwStart:j]))
	switch dir {
	case "include", "if", "ifdef", "ifndef", "elif", "else", "endif", "define", "undef", "pragma", "error", "warning", "line":
		end := braceScanLineContinued(src, j)
		return dir, end, true
	default:
		return "", 0, false
	}
}

func braceIsSVDirective(word string) bool {
	switch strings.ToLower(word) {
	case "include", "ifdef", "ifndef", "elsif", "else", "endif",
		"timescale", "default_nettype", "define", "undef", "undefineall",
		"pragma", "celldefine", "endcelldefine", "resetall", "line", "begin_keywords", "end_keywords":
		return true
	default:
		return false
	}
}

func braceScanLineContinued(src []byte, i int) int {
	n := len(src)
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
		if src[i] == '\n' {
			return i
		}
		i++
	}
	return i
}

func braceScanPHPHeredoc(src []byte, start int) (int, bool, bool) {
	n := len(src)
	j := start + 3
	for j < n && (src[j] == ' ' || src[j] == '\t') {
		j++
	}
	var quote byte
	if j < n && (src[j] == '\'' || src[j] == '"') {
		quote = src[j]
		j++
	}
	idStart := j
	if j >= n || !isIdentStart(src[j]) {
		return 0, false, false
	}
	for j < n && isIdentCont(src[j]) {
		j++
	}
	label := string(src[idStart:j])
	if quote != 0 {
		if j >= n || src[j] != quote {
			return 0, false, false
		}
		j++
	}
	for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r') {
		j++
	}
	if j >= n || src[j] != '\n' {
		return 0, false, false
	}
	j++ // first byte of heredoc body
	for j < n {
		lineStart := j
		k := j
		for k < n && (src[k] == ' ' || src[k] == '\t') {
			k++
		}
		if k+len(label) <= n && string(src[k:k+len(label)]) == label {
			after := k + len(label)
			if after == n || !isIdentCont(src[after]) {
				return after, true, true
			}
		}
		for j < n && src[j] != '\n' {
			j++
		}
		if j < n {
			j++
		}
		if j == lineStart {
			break
		}
	}
	return 0, false, true
}

func braceScanSwiftExtendedString(src []byte, start int) (int, bool, bool) {
	n := len(src)
	i := start
	hashes := 0
	for i < n && src[i] == '#' {
		hashes++
		i++
	}
	if i >= n || src[i] != '"' {
		return 0, false, false
	}
	isTriple := i+2 < n && src[i+1] == '"' && src[i+2] == '"'
	if isTriple {
		i += 3
	} else {
		i++
	}
	for i < n {
		if !isTriple && (src[i] == '\n' || src[i] == '\r') {
			return 0, false, true
		}
		if src[i] == '\\' {
			// Extended escape: \###( or \###"
			j := i + 1
			matched := 0
			for matched < hashes && j < n && src[j] == '#' {
				matched++
				j++
			}
			if matched == hashes && j < n {
				if src[j] == '(' {
					end, ok := braceScanParenInterp(src, j+1)
					if !ok {
						return 0, false, true
					}
					i = end
					continue
				}
				i = j + 1
				continue
			}
			i++
			continue
		}
		if src[i] == '"' {
			if isTriple {
				if i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
					j := i + 3
					matched := 0
					for matched < hashes && j < n && src[j] == '#' {
						matched++
						j++
					}
					if matched == hashes {
						return j, true, true
					}
				}
			} else {
				j := i + 1
				matched := 0
				for matched < hashes && j < n && src[j] == '#' {
					matched++
					j++
				}
				if matched == hashes {
					return j, true, true
				}
			}
		}
		i++
	}
	return 0, false, true
}

func braceScanDartRawString(src []byte, start int) (int, bool) {
	n := len(src)
	quote := src[start+1]
	if start+3 < n && src[start+2] == quote && src[start+3] == quote {
		i := start + 4
		for i+2 < n {
			if src[i] == quote && src[i+1] == quote && src[i+2] == quote {
				return i + 3, true
			}
			i++
		}
		return 0, false
	}
	i := start + 2
	for i < n {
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

func braceScanTripleString(src []byte, start int, quote byte, prof braceLangProfile) (int, bool) {
	n := len(src)
	i := start + 3
	// Kotlin and Scala raw triple-quoted strings do NOT process backslash escapes.
	noEscape := prof.lang == braceLangKotlin || prof.lang == braceLangScala
	for i < n {
		if !noEscape && src[i] == '\\' {
			if prof.hasSwiftStrings && i+1 < n && src[i+1] == '(' {
				end, ok := braceScanParenInterp(src, i+2)
				if !ok {
					return 0, false
				}
				i = end
				continue
			}
			i += 2
			continue
		}
		if prof.hasDollarInterp && src[i] == '$' && i+1 < n && src[i+1] == '{' {
			end, ok := braceScanBraceInterp(src, i+2)
			if !ok {
				return 0, false
			}
			i = end
			continue
		}
		if src[i] == quote && i+2 < n && src[i+1] == quote && src[i+2] == quote {
			// In Kotlin/Scala, consume any extra quotes so `""""` ends at the last 3 quotes.
			if noEscape {
				j := i + 3
				for j < n && src[j] == quote {
					j++
				}
				return j, true
			}
			return i + 3, true
		}
		i++
	}
	return 0, false
}

func braceScanQuotedString(src []byte, start int, quote byte, prof braceLangProfile) (int, bool) {
	n := len(src)
	i := start + 1
	for i < n {
		c := src[i]
		if !prof.hasMultilineQuotes && (c == '\n' || c == '\r') {
			return 0, false
		}
		if c == '\\' {
			if prof.hasSwiftStrings && i+1 < n && src[i+1] == '(' {
				end, ok := braceScanParenInterp(src, i+2)
				if !ok {
					return 0, false
				}
				i = end
				continue
			}
			if prof.lang == braceLangSystemVerilog && i+1 < n && src[i+1] == '\n' {
				i += 2
				continue
			}
			if i+1 >= n {
				return 0, false
			}
			i += 2
			continue
		}
		if prof.hasDollarInterp && c == '$' && i+1 < n && src[i+1] == '{' {
			end, ok := braceScanBraceInterp(src, i+2)
			if !ok {
				return 0, false
			}
			i = end
			continue
		}
		if c == quote {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func braceScanCharLiteral(src []byte, start int) (int, bool) {
	n := len(src)
	i := start + 1
	if i >= n || src[i] == '\'' || src[i] == '\n' || src[i] == '\r' {
		return 0, false
	}
	if src[i] == '\\' {
		i++
		if i >= n {
			return 0, false
		}
		switch src[i] {
		case 'u':
			i++
			for k := 0; k < 4 && i < n; k++ {
				i++
			}
		default:
			i++
		}
		if i < n && src[i] == '\'' {
			return i + 1, true
		}
		return 0, false
	}
	_, sz := utf8.DecodeRune(src[i:])
	if sz <= 0 || i+sz >= n {
		return 0, false
	}
	if src[i+sz] == '\'' {
		return i + sz + 1, true
	}
	return 0, false
}

func braceScanBacktickTemplate(src []byte, start int) (int, bool) {
	n := len(src)
	i := start + 1
	for i < n {
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == '$' && i+1 < n && src[i+1] == '{' {
			end, ok := braceScanBraceInterp(src, i+2)
			if !ok {
				return 0, false
			}
			i = end
			continue
		}
		if src[i] == '`' {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func braceScanBraceInterp(src []byte, start int) (int, bool) {
	n := len(src)
	i := start
	depth := 1
	for i < n && depth > 0 {
		switch src[i] {
		case '"':
			j := i + 1
			for j < n && src[j] != '"' {
				if src[j] == '\\' {
					j += 2
					continue
				}
				j++
			}
			if j >= n {
				return 0, false
			}
			i = j + 1
			continue
		case '\'':
			j := i + 1
			for j < n && src[j] != '\'' {
				if src[j] == '\\' {
					j += 2
					continue
				}
				j++
			}
			if j >= n {
				return 0, false
			}
			i = j + 1
			continue
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
		i++
	}
	return 0, false
}

func braceScanParenInterp(src []byte, start int) (int, bool) {
	n := len(src)
	i := start
	depth := 1
	for i < n && depth > 0 {
		switch src[i] {
		case '"':
			j := i + 1
			for j < n && src[j] != '"' {
				if src[j] == '\\' {
					if j+1 < n && src[j+1] == '(' {
						end, ok := braceScanParenInterp(src, j+2)
						if !ok {
							return 0, false
						}
						j = end
						continue
					}
					j += 2
					continue
				}
				j++
			}
			if j >= n {
				return 0, false
			}
			i = j + 1
			continue
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
		i++
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Shared token helpers
// ---------------------------------------------------------------------------

func braceHasBlankLine(src []byte, a, b int) bool {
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

func braceExtendToLineEnd(src []byte, off int) int {
	for off < len(src) && src[off] != '\n' {
		off++
	}
	if off < len(src) && src[off] == '\n' {
		off++
	}
	return off
}

func braceLineIndent(src []byte, off int) string {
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

func braceSkipBalanced(toks []braceToken, i int) (int, bool) {
	if i >= len(toks) || toks[i].kind != braceTokPunct {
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
		if toks[i].kind == braceTokPunct {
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

func braceSkipAngles(toks []braceToken, i int) (int, bool) {
	if i >= len(toks) || toks[i].kind != braceTokPunct || toks[i].text != "<" {
		return i, false
	}
	depth := 0
	for i < len(toks) {
		if toks[i].kind == braceTokPunct {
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
			case ">>>":
				depth -= 3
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

func braceNormalizeTokens(toks []braceToken) string {
	var b strings.Builder
	for _, tok := range toks {
		if tok.kind == braceTokComment {
			continue
		}
		if b.Len() > 0 {
			prev := b.String()[b.Len()-1]
			cur := tok.text[0]
			if (isIdentCont(prev) || prev == '>') && (isIdentStart(cur) || cur == '@' || cur == '$') {
				b.WriteByte(' ')
			}
		}
		b.WriteString(tok.text)
	}
	return b.String()
}

func braceSkipComments(toks []braceToken, i int) int {
	for i < len(toks) && toks[i].kind == braceTokComment {
		i++
	}
	return i
}

// braceAttachLeadingComments finds the start index of contiguous comments
// directly preceding toks[idx] without an intervening blank line.
func braceAttachLeadingComments(src []byte, toks []braceToken, commentStartIdx, idx int) (docStartIdx int, itemStart int) {
	docStartIdx = idx
	itemStart = toks[idx].start
	if commentStartIdx < idx {
		k := idx - 1
		nextStart := toks[idx].start
		for k >= commentStartIdx {
			if !braceHasBlankLine(src, toks[k].end, nextStart) {
				docStartIdx = k
				nextStart = toks[k].start
				k--
			} else {
				break
			}
		}
		if docStartIdx < idx {
			itemStart = toks[docStartIdx].start
		}
	}
	return docStartIdx, itemStart
}

func braceSameLine(toks []braceToken, a, b int) bool {
	return toks[a].line == toks[b].line
}

// braceHasPreprocHazard scans tokens for conditional-compilation directives
// that must force fail-safe fallback (Swift #if, SV `ifdef, DTS #ifdef/#if).
func braceHasPreprocHazard(toks []braceToken, prof braceLangProfile) bool {
	for _, tok := range toks {
		if tok.kind != braceTokPreproc {
			continue
		}
		switch prof.lang {
		case braceLangSwift:
			switch tok.directive {
			case "if", "elseif", "else", "endif":
				return true
			}
		case braceLangSystemVerilog:
			switch tok.directive {
			case "ifdef", "ifndef", "elsif", "else", "endif", "define", "undef", "undefineall":
				return true
			}
		case braceLangDTS:
			switch tok.directive {
			case "if", "ifdef", "ifndef", "elif", "else", "endif", "define", "undef":
				return true
			}
		}
	}
	return false
}

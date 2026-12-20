// Shared C-like lexer and token navigation utilities used by TypeScript/JS,
// Kotlin, Java, Rust, and Swift early-cutoff export surface extractors.
package codeintel

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type ecTokKind uint8

const (
	tokIdent ecTokKind = iota
	tokString
	tokNumber
	tokPunct
	tokNewline
)

type ecToken struct {
	kind ecTokKind
	val  string
}

type cLikeLexConfig struct {
	nestedBlockComments bool
	backtickStrings     bool
	tripleQuoteStrings  bool
	singleQuoteStrings  bool
	rustLifetimes       bool
	rustRawStrings      bool
	swiftRawStrings     bool
	jsRegexLiterals     bool
	keepNewlines        bool
}

func lexCLike(src []byte, cfg cLikeLexConfig) ([]ecToken, bool) {
	var toks []ecToken
	n := len(src)
	i := 0

	lastNonNL := func() (ecToken, bool) {
		for k := len(toks) - 1; k >= 0; k-- {
			if toks[k].kind != tokNewline {
				return toks[k], true
			}
		}
		return ecToken{}, false
	}

	for i < n {
		c := src[i]
		// Whitespace / newlines.
		if c == '\n' {
			if cfg.keepNewlines && (len(toks) == 0 || toks[len(toks)-1].kind != tokNewline) {
				toks = append(toks, ecToken{kind: tokNewline, val: "\n"})
			}
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}

		// Line comment `// ...`
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment `/* ... */`
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			depth := 1
			for i < n && depth > 0 {
				if cfg.nestedBlockComments && src[i] == '/' && i+1 < n && src[i+1] == '*' {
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
			continue
		}

		// JS/TS regex literal `/.../[flags]`
		if cfg.jsRegexLiterals && c == '/' {
			if prev, ok := lastNonNL(); !ok || jsCanPrecedeRegex(prev) {
				start := i
				i++
				inClass := false
				closed := false
				for i < n && src[i] != '\n' {
					if src[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if src[i] == '[' {
						inClass = true
					} else if src[i] == ']' {
						inClass = false
					} else if src[i] == '/' && !inClass {
						i++
						for i < n && isIdentASCII(src[i]) {
							i++
						}
						closed = true
						break
					}
					i++
				}
				if closed {
					toks = append(toks, ecToken{kind: tokString, val: string(src[start:i])})
					continue
				}
				// Not a regex; rewind and emit `/` as punctuation.
				i = start
			}
		}

		// Rust raw string: r"...", r#"..."#, br#"..."#
		if cfg.rustRawStrings && (c == 'r' || (c == 'b' && i+1 < n && src[i+1] == 'r')) {
			j := i
			if src[j] == 'b' {
				j++
			}
			if j < n && src[j] == 'r' {
				j++
				hashes := 0
				for j < n && src[j] == '#' {
					hashes++
					j++
				}
				if j < n && src[j] == '"' {
					j++
					closed := false
					for j < n {
						if src[j] == '"' {
							k := j + 1
							matched := 0
							for matched < hashes && k < n && src[k] == '#' {
								matched++
								k++
							}
							if matched == hashes {
								j = k
								closed = true
								break
							}
						}
						j++
					}
					if !closed {
						return nil, false
					}
					toks = append(toks, ecToken{kind: tokString, val: string(src[i:j])})
					i = j
					continue
				}
			}
		}

		// Swift raw string: #"..."#, ##"..."##
		if cfg.swiftRawStrings && c == '#' {
			j := i
			hashes := 0
			for j < n && src[j] == '#' {
				hashes++
				j++
			}
			if j < n && src[j] == '"' {
				triple := j+2 < n && src[j+1] == '"' && src[j+2] == '"'
				if triple {
					j += 3
				} else {
					j++
				}
				closed := false
				for j < n {
					if triple && src[j] == '"' && j+2 < n && src[j+1] == '"' && src[j+2] == '"' {
						k := j + 3
						matched := 0
						for matched < hashes && k < n && src[k] == '#' {
							matched++
							k++
						}
						if matched == hashes {
							j = k
							closed = true
							break
						}
					} else if !triple && src[j] == '"' {
						k := j + 1
						matched := 0
						for matched < hashes && k < n && src[k] == '#' {
							matched++
							k++
						}
						if matched == hashes {
							j = k
							closed = true
							break
						}
					}
					j++
				}
				if !closed {
					return nil, false
				}
				toks = append(toks, ecToken{kind: tokString, val: string(src[i:j])})
				i = j
				continue
			}
		}

		// Triple-quoted string `"""..."""`
		if cfg.tripleQuoteStrings && c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			start := i
			i += 3
			closed := false
			for i+2 < n {
				if src[i] == '"' && src[i+1] == '"' && src[i+2] == '"' {
					i += 3
					closed = true
					break
				}
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, ecToken{kind: tokString, val: string(src[start:i])})
			continue
		}

		// Double-quoted string `"..."`
		if c == '"' {
			start := i
			i++
			closed := false
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, ecToken{kind: tokString, val: string(src[start:i])})
			continue
		}

		// Backtick string / template literal (TS/JS) or escaped identifier (Kotlin)
		if cfg.backtickStrings && c == '`' {
			start := i
			i++
			closed := false
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if cfg.jsRegexLiterals && src[i] == '$' && i+1 < n && src[i+1] == '{' {
					// Skip balanced `${ ... }` interpolation inside template literal.
					i += 2
					depth := 1
					for i < n && depth > 0 {
						if src[i] == '\\' && i+1 < n {
							i += 2
							continue
						}
						if src[i] == '{' {
							depth++
						} else if src[i] == '}' {
							depth--
						} else if src[i] == '"' || src[i] == '\'' {
							q := src[i]
							i++
							for i < n && src[i] != q {
								if src[i] == '\\' && i+1 < n {
									i += 2
									continue
								}
								i++
							}
						}
						i++
					}
					continue
				}
				if src[i] == '`' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, ecToken{kind: tokString, val: string(src[start:i])})
			continue
		}

		// Single-quoted string / char literal / Rust lifetime.
		if c == '\'' {
			if cfg.rustLifetimes {
				// Distinguish Rust char literal ('a', '\n', '\x7f', '\u{1F600}') from lifetime ('a, 'static).
				if j, ok := scanRustCharLit(src, i); ok {
					toks = append(toks, ecToken{kind: tokString, val: string(src[i:j])})
					i = j
					continue
				}
				// Lifetime `'ident` or `'_`.
				j := i + 1
				for j < n && isIdentASCII(src[j]) {
					j++
				}
				if j > i+1 {
					toks = append(toks, ecToken{kind: tokIdent, val: string(src[i:j])})
					i = j
					continue
				}
				toks = append(toks, ecToken{kind: tokPunct, val: "'"})
				i++
				continue
			}
			start := i
			i++
			closed := false
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '\'' {
					i++
					closed = true
					break
				}
				if !cfg.singleQuoteStrings && src[i] == '\n' {
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, ecToken{kind: tokString, val: string(src[start:i])})
			continue
		}

		// Number literal.
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isIdentASCII(src[i]) || src[i] == '.') {
				if src[i] == '.' && i+1 < n && src[i+1] == '.' {
					break
				}
				i++
			}
			toks = append(toks, ecToken{kind: tokNumber, val: string(src[start:i])})
			continue
		}

		// Identifier / keyword.
		r, rSize := utf8.DecodeRune(src[i:])
		if r == '_' || r == '$' || unicode.IsLetter(r) {
			start := i
			i += rSize
			for i < n {
				r2, sz := utf8.DecodeRune(src[i:])
				if r2 == '_' || r2 == '$' || unicode.IsLetter(r2) || unicode.IsDigit(r2) {
					i += sz
				} else {
					break
				}
			}
			toks = append(toks, ecToken{kind: tokIdent, val: string(src[start:i])})
			continue
		}

		// Multi-char punctuation.
		if i+2 < n && src[i] == '.' && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, ecToken{kind: tokPunct, val: "..."})
			i += 3
			continue
		}
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "=>", "->", "::", "==", "!=", "<=", ">=", "&&", "||", "??", "?.", "..":
				toks = append(toks, ecToken{kind: tokPunct, val: two})
				i += 2
				continue
			}
		}
		toks = append(toks, ecToken{kind: tokPunct, val: string(c)})
		i++
	}

	// Verify balanced braces so truncated/broken syntax fails closed.
	braceDepth := 0
	for _, t := range toks {
		if t.kind == tokPunct {
			if t.val == "{" {
				braceDepth++
			} else if t.val == "}" {
				braceDepth--
				if braceDepth < 0 {
					return nil, false
				}
			}
		}
	}
	if braceDepth != 0 {
		return nil, false
	}
	return toks, true
}

func isIdentASCII(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func jsCanPrecedeRegex(prev ecToken) bool {
	if prev.kind == tokPunct {
		switch prev.val {
		case ")", "]", "++", "--":
			return false
		default:
			return true
		}
	}
	if prev.kind == tokIdent {
		switch prev.val {
		case "return", "throw", "case", "in", "of", "typeof", "void", "delete", "await", "yield", "new", "else", "do":
			return true
		}
	}
	return false
}

func scanRustCharLit(src []byte, i int) (int, bool) {
	n := len(src)
	if i+2 >= n || src[i] != '\'' {
		return 0, false
	}
	if src[i+1] == '\\' {
		j := i + 2
		for j < n && j < i+16 {
			if src[j] == '\'' {
				return j + 1, true
			}
			if src[j] == '\n' {
				return 0, false
			}
			j++
		}
		return 0, false
	}
	_, sz := utf8.DecodeRune(src[i+1:])
	if i+1+sz < n && src[i+1+sz] == '\'' {
		return i + 2 + sz, true
	}
	return 0, false
}

func skipBalancedBlock(toks []ecToken, openIdx int, openVal, closeVal string) int {
	if openIdx >= len(toks) || toks[openIdx].kind != tokPunct || toks[openIdx].val != openVal {
		return openIdx
	}
	depth := 1
	i := openIdx + 1
	for i < len(toks) && depth > 0 {
		if toks[i].kind == tokPunct {
			if toks[i].val == openVal {
				depth++
			} else if toks[i].val == closeVal {
				depth--
			}
		}
		i++
	}
	return i
}

func formatTokens(toks []ecToken) string {
	var b strings.Builder
	for i, t := range toks {
		if t.kind == tokNewline {
			continue
		}
		if t.kind == tokPunct && t.val == "," && i+1 < len(toks) {
			next := nextNonNL(toks, i+1)
			if next < len(toks) && toks[next].kind == tokPunct && (toks[next].val == ")" || toks[next].val == "]" || toks[next].val == "}" || toks[next].val == ">") {
				continue
			}
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(t.val)
	}
	return b.String()
}

func nextNonNL(toks []ecToken, i int) int {
	for i < len(toks) && toks[i].kind == tokNewline {
		i++
	}
	return i
}

func prevNonNL(toks []ecToken, i int) int {
	for i >= 0 && toks[i].kind == tokNewline {
		i--
	}
	return i
}

func nonNLTokens(toks []ecToken) []ecToken {
	out := make([]ecToken, 0, len(toks))
	for _, t := range toks {
		if t.kind != tokNewline {
			out = append(out, t)
		}
	}
	return out
}

func skipCLikeStatement(toks []ecToken, i int, stopAtNewline bool) int {
	paren, brack, brace := 0, 0, 0
	for i < len(toks) {
		t := toks[i]
		if t.kind == tokNewline {
			if stopAtNewline && paren == 0 && brack == 0 && brace == 0 {
				return i + 1
			}
			i++
			continue
		}
		if t.kind == tokPunct {
			switch t.val {
			case "(":
				paren++
			case ")":
				if paren > 0 {
					paren--
				}
			case "[":
				brack++
			case "]":
				if brack > 0 {
					brack--
				}
			case "{":
				brace++
			case "}":
				if brace > 0 {
					brace--
					if brace == 0 && paren == 0 && brack == 0 {
						return i + 1
					}
				} else {
					return i
				}
			case ";":
				if paren == 0 && brack == 0 && brace == 0 {
					return i + 1
				}
			}
		}
		i++
	}
	return i
}

func findTopLevelBrace(toks []ecToken, start, end int) int {
	paren, brack, angle := 0, 0, 0
	for i := start; i < end; i++ {
		if toks[i].kind == tokPunct {
			switch toks[i].val {
			case "(":
				paren++
			case ")":
				if paren > 0 {
					paren--
				}
			case "[":
				brack++
			case "]":
				if brack > 0 {
					brack--
				}
			case "<":
				angle++
			case ">":
				if angle > 0 {
					angle--
				}
			case "{":
				if paren == 0 && brack == 0 && angle == 0 {
					return i
				}
			case ";":
				if paren == 0 && brack == 0 && angle == 0 {
					return -1
				}
			}
		}
	}
	return -1
}

func findTopLevelSemi(toks []ecToken, start, end int) int {
	paren, brack, angle, brace := 0, 0, 0, 0
	for i := start; i < end; i++ {
		if toks[i].kind == tokPunct {
			switch toks[i].val {
			case "(":
				paren++
			case ")":
				if paren > 0 {
					paren--
				}
			case "[":
				brack++
			case "]":
				if brack > 0 {
					brack--
				}
			case "<":
				angle++
			case ">":
				if angle > 0 {
					angle--
				}
			case "{":
				brace++
			case "}":
				if brace > 0 {
					brace--
				}
			case ";":
				if paren == 0 && brack == 0 && angle == 0 && brace == 0 {
					return i
				}
			}
		}
	}
	return -1
}

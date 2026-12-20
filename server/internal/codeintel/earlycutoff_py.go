// Python public export surface extractor for early-cutoff fingerprinting.
package codeintel

import (
	"sort"
	"strings"
)

type pyLogicalLine struct {
	indent int
	text   string
}

func extractPythonExportSurface(src []byte) (string, bool) {
	lines, ok := parsePythonLogicalLines(src)
	if !ok {
		return "", false
	}
	var decls []string
	extractPythonScope(lines, 0, len(lines), 0, false, &decls)
	sort.Strings(decls)
	return strings.Join(decls, "\n"), true
}

func parsePythonLogicalLines(src []byte) ([]pyLogicalLine, bool) {
	var out []pyLogicalLine
	n := len(src)
	i := 0
	for i < n {
		// Measure leading indentation on a fresh logical line.
		indent := 0
		for i < n && (src[i] == ' ' || src[i] == '\t') {
			if src[i] == '\t' {
				indent += 4
			} else {
				indent++
			}
			i++
		}
		if i >= n {
			break
		}
		if src[i] == '\r' || src[i] == '\n' {
			i++
			continue
		}
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		var buf strings.Builder
		depth := 0
		for i < n {
			c := src[i]
			if c == '#' {
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			if c == '\\' && i+1 < n && (src[i+1] == '\n' || (src[i+1] == '\r' && i+2 < n && src[i+2] == '\n')) {
				i++
				if i < n && src[i] == '\r' {
					i++
				}
				if i < n && src[i] == '\n' {
					i++
				}
				buf.WriteByte(' ')
				continue
			}
			if c == '\r' {
				i++
				continue
			}
			if c == '\n' {
				i++
				if depth == 0 {
					break
				}
				buf.WriteByte(' ')
				continue
			}
			if c == '"' || c == '\'' {
				q := c
				triple := i+2 < n && src[i+1] == q && src[i+2] == q
				start := i
				if triple {
					i += 3
					closed := false
					for i+2 < n {
						if src[i] == '\\' && i+1 < n {
							i += 2
							continue
						}
						if src[i] == q && src[i+1] == q && src[i+2] == q {
							i += 3
							closed = true
							break
						}
						i++
					}
					if !closed {
						return nil, false
					}
				} else {
					i++
					closed := false
					for i < n && src[i] != '\n' {
						if src[i] == '\\' && i+1 < n {
							i += 2
							continue
						}
						if src[i] == q {
							i++
							closed = true
							break
						}
						i++
					}
					if !closed {
						return nil, false
					}
				}
				buf.Write(src[start:i])
				continue
			}
			switch c {
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				depth--
				if depth < 0 {
					return nil, false
				}
			}
			buf.WriteByte(c)
			i++
		}
		if depth != 0 {
			return nil, false
		}
		text := normalizePythonSpaces(buf.String())
		if text != "" {
			out = append(out, pyLogicalLine{indent: indent, text: text})
		}
	}
	return out, true
}

func normalizePythonSpaces(s string) string {
	var out []byte
	inSpace := false
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			out = append(out, c)
			if c == '\\' && i+1 < len(s) {
				i++
				out = append(out, s[i])
			} else if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			inSpace = false
			out = append(out, c)
			continue
		}
		if c == ' ' || c == '\t' {
			// Skip space right after opening delimiter.
			if len(out) > 0 && (out[len(out)-1] == '(' || out[len(out)-1] == '[' || out[len(out)-1] == '{') {
				continue
			}
			if !inSpace && len(out) > 0 {
				out = append(out, ' ')
				inSpace = true
			}
			continue
		}
		// Strip space before closing delimiters, commas, and colons.
		if c == ')' || c == ']' || c == '}' || c == ',' || c == ':' {
			if len(out) > 0 && out[len(out)-1] == ' ' {
				out = out[:len(out)-1]
			}
			// Drop trailing comma right before closing delimiter (e.g. multi-line params).
			if (c == ')' || c == ']' || c == '}') && len(out) > 0 && out[len(out)-1] == ',' {
				out = out[:len(out)-1]
				if len(out) > 0 && out[len(out)-1] == ' ' {
					out = out[:len(out)-1]
				}
			}
		}
		inSpace = false
		out = append(out, c)
	}
	return strings.TrimSpace(string(out))
}

func extractPythonScope(lines []pyLogicalLine, start, end, scopeIndent int, inClass bool, out *[]string) {
	var pendingDecorators []string
	i := start
	for i < end {
		ln := lines[i]
		if ln.indent < scopeIndent {
			break
		}
		if ln.indent > scopeIndent {
			i++
			continue
		}
		txt := ln.text
		// Skip docstrings / standalone string statements.
		if isPythonStringStmt(txt) {
			pendingDecorators = nil
			i++
			continue
		}
		if strings.HasPrefix(txt, "@") {
			pendingDecorators = append(pendingDecorators, txt)
			i++
			continue
		}
		if strings.HasPrefix(txt, "def ") || strings.HasPrefix(txt, "async def ") {
			bodyEnd := pyFindBlockEnd(lines, i, end, scopeIndent)
			name := pyExtractDeclName(txt)
			if pyIsPublicName(name, inClass) {
				sig := pyTrimDefBody(txt)
				if len(pendingDecorators) > 0 {
					sig = strings.Join(pendingDecorators, " ") + " " + sig
				}
				*out = append(*out, sig)
			}
			pendingDecorators = nil
			i = bodyEnd
			continue
		}
		if strings.HasPrefix(txt, "class ") {
			bodyEnd := pyFindBlockEnd(lines, i, end, scopeIndent)
			name := pyExtractDeclName(txt)
			if pyIsPublicName(name, false) {
				hdr := pyTrimDefBody(txt)
				if len(pendingDecorators) > 0 {
					hdr = strings.Join(pendingDecorators, " ") + " " + hdr
				}
				var members []string
				if i+1 < bodyEnd {
					extractPythonScope(lines, i+1, bodyEnd, lines[i+1].indent, true, &members)
				}
				sort.Strings(members)
				*out = append(*out, hdr+" { "+strings.Join(members, " ; ")+" }")
			}
			pendingDecorators = nil
			i = bodyEnd
			continue
		}
		pendingDecorators = nil

		// Keep `__all__` and non-private annotated attributes / top-level assignments.
		if strings.HasPrefix(txt, "import ") || strings.HasPrefix(txt, "from ") ||
			strings.HasPrefix(txt, "if ") || strings.HasPrefix(txt, "for ") ||
			strings.HasPrefix(txt, "while ") || strings.HasPrefix(txt, "try:") ||
			strings.HasPrefix(txt, "with ") || strings.HasPrefix(txt, "pass") {
			i = pyFindBlockEnd(lines, i, end, scopeIndent)
			continue
		}
		if lhs, hasAssign := pyExtractAssignLHS(txt); hasAssign {
			if lhs == "__all__" {
				*out = append(*out, txt)
			} else if pyIsPublicName(lhs, false) {
				if inClass {
					// Keep class-level annotated attributes (`x: int = ...` -> `x: int`)
					// and unannotated class constants/enum members verbatim.
					if colonIdx := pyTopLevelColon(txt); colonIdx > 0 {
						if eqIdx := pyTopLevelEq(txt, colonIdx+1); eqIdx > 0 {
							*out = append(*out, strings.TrimSpace(txt[:eqIdx]))
						} else {
							*out = append(*out, txt)
						}
					} else {
						*out = append(*out, txt)
					}
				} else {
					// Top-level annotated variable: keep annotation; strip value unless TypeAlias/Final.
					if colonIdx := pyTopLevelColon(txt); colonIdx > 0 {
						if eqIdx := pyTopLevelEq(txt, colonIdx+1); eqIdx > 0 && !strings.Contains(txt[colonIdx:eqIdx], "TypeAlias") && !strings.Contains(txt[colonIdx:eqIdx], "Final") {
							*out = append(*out, strings.TrimSpace(txt[:eqIdx]))
						} else {
							*out = append(*out, txt)
						}
					} else {
						*out = append(*out, txt)
					}
				}
			}
		}
		i++
	}
}

func isPythonStringStmt(txt string) bool {
	return strings.HasPrefix(txt, "\"") || strings.HasPrefix(txt, "'") ||
		strings.HasPrefix(txt, "r\"") || strings.HasPrefix(txt, "r'") ||
		strings.HasPrefix(txt, "f\"") || strings.HasPrefix(txt, "f'")
}

func pyFindBlockEnd(lines []pyLogicalLine, idx, end, baseIndent int) int {
	j := idx + 1
	for j < end && lines[j].indent > baseIndent {
		j++
	}
	return j
}

func pyExtractDeclName(txt string) string {
	rest := txt
	rest = strings.TrimPrefix(rest, "async ")
	rest = strings.TrimPrefix(rest, "def ")
	rest = strings.TrimPrefix(rest, "class ")
	rest = strings.TrimSpace(rest)
	i := 0
	for i < len(rest) && (isIdentASCII(rest[i])) {
		i++
	}
	return rest[:i]
}

func pyIsPublicName(name string, allowDunder bool) bool {
	if name == "" {
		return false
	}
	if !strings.HasPrefix(name, "_") {
		return true
	}
	return allowDunder && len(name) >= 4 && strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__")
}

func pyTrimDefBody(txt string) string {
	// Find the top-level `:` terminating `def ...(...):` or `class ...:`.
	depth := 0
	inQuote := byte(0)
	for i := 0; i < len(txt); i++ {
		c := txt[i]
		if inQuote != 0 {
			if c == '\\' && i+1 < len(txt) {
				i++
			} else if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			continue
		}
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ':':
			if depth == 0 {
				return strings.TrimSpace(txt[:i+1])
			}
		}
	}
	return txt
}

func pyExtractAssignLHS(txt string) (string, bool) {
	i := 0
	for i < len(txt) && isIdentASCII(txt[i]) {
		i++
	}
	if i == 0 {
		return "", false
	}
	rest := strings.TrimSpace(txt[i:])
	if strings.HasPrefix(rest, ":") || (strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "==")) {
		return txt[:i], true
	}
	return "", false
}

func pyTopLevelColon(txt string) int {
	depth := 0
	for i := 0; i < len(txt); i++ {
		switch txt[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ':':
			if depth == 0 {
				return i
			}
		case '=':
			if depth == 0 {
				return -1
			}
		}
	}
	return -1
}

func pyTopLevelEq(txt string, start int) int {
	depth := 0
	for i := start; i < len(txt); i++ {
		switch txt[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '=':
			if depth == 0 && (i+1 >= len(txt) || txt[i+1] != '=') {
				return i
			}
		}
	}
	return -1
}

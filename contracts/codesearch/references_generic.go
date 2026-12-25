package codesearch

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	tsImportFromRe = regexp.MustCompile(`^(?:import|export)\s+(?:type\s+)?(.+?)\s+from\s+["']([^"']+)["']`)
	tsSideImportRe = regexp.MustCompile(`^import\s+["']([^"']+)["']`)
	tsRequireRe    = regexp.MustCompile(`require\(\s*["']([^"']+)["']\s*\)`)

	pyFromImportRe = regexp.MustCompile(`^from\s+([A-Za-z0-9_.]+)\s+import\s+(.+)$`)
	pyImportRe     = regexp.MustCompile(`^import\s+(.+)$`)

	rsUseRe = regexp.MustCompile(`^(?:pub(?:\s*\([^)]*\))?\s+)?use\s+(.+?);`)

	javaImportRe  = regexp.MustCompile(`^import\s+(?:static\s+)?([A-Za-z0-9_.*]+)\s*;`)
	ktImportRe    = regexp.MustCompile(`^import\s+([A-Za-z0-9_.*]+)(?:\s+as\s+([A-Za-z_][A-Za-z0-9_]*))?\s*;?$`)
	swiftImportRe = regexp.MustCompile(`^(?:@[A-Za-z_][A-Za-z0-9_]*\s+)*import\s+(?:(?:typealias|struct|class|enum|protocol|let|var|func)\s+)?([A-Za-z0-9_.]+)`)
	csUsingRe     = regexp.MustCompile(`^using\s+(?:static\s+)?(?:([A-Za-z_][A-Za-z0-9_]*)\s*=\s*)?([A-Za-z0-9_.]+)\s*;`)

	cppIncludeRe   = regexp.MustCompile(`^#\s*include\s*[<"]([^>"]+)[>"]`)
	protoImportRe  = regexp.MustCompile(`^import\s+(?:(?:public|weak)\s+)?["']([^"']+)["']\s*;`)
	identSegmentRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

func analyzeGenericFile(filePath, ext string, src []byte, limits AnalysisLimits) FileAnalysis {
	syms := ExtractSymbols(filePath, src)
	var out FileAnalysis
	if len(syms) > limits.MaxSymbols {
		out.Symbols = syms[:limits.MaxSymbols]
	} else {
		out.Symbols = syms
	}

	type declKey struct {
		name string
		line int
	}
	declSites := make(map[declKey]int, len(syms))
	for _, s := range syms {
		declSites[declKey{name: s.Name, line: s.Line}]++
	}

	isPython := ext == ".py"
	allowDollar := isTSJSExt(ext)
	lines := strings.Split(string(src), "\n")
	inBlock := false
	tripleQuote := ""
	perSym := make(map[string]int, 64)
	var truncatedSymSet map[string]struct{}

	for i, raw := range lines {
		lineNum := i + 1
		rawLine := strings.TrimRight(raw, "\r")
		var code string

		if isPython {
			trimmed := strings.TrimSpace(rawLine)
			if tripleQuote != "" {
				if strings.Contains(trimmed, tripleQuote) {
					tripleQuote = ""
				}
				continue
			}
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.HasPrefix(trimmed, `"""`) || strings.HasPrefix(trimmed, `'''`) {
				q := trimmed[:3]
				if strings.Count(trimmed, q)%2 == 1 {
					tripleQuote = q
				}
				continue
			}
			code = stripPythonComment(rawLine)
		} else {
			var nextBlock bool
			code, nextBlock = stripCStyleCommentsPreserveCols(rawLine, inBlock)
			inBlock = nextBlock
		}

		trimmedCode := strings.TrimSpace(code)
		if trimmedCode == "" {
			continue
		}

		// Extract language-specific imports on this line.
		if imps := extractLineImports(ext, filePath, lineNum, rawLine, trimmedCode); len(imps) > 0 {
			for _, imp := range imps {
				if len(out.Imports) < limits.MaxImports {
					out.Imports = append(out.Imports, imp)
				}
			}
			// Do not emit duplicate bare references on pure import/include/use lines.
			if isPureImportLine(ext, trimmedCode) {
				continue
			}
		}

		masked := maskStringLiterals(code)
		snippet := trimSnippet(rawLine)
		scanIdentifiers(masked, allowDollar, func(name string, byteStart int) bool {
			if len(name) < 2 || isNoiseIdent(name) {
				return true
			}
			dk := declKey{name: name, line: lineNum}
			if declSites[dk] > 0 {
				declSites[dk]--
				return true
			}
			if perSym[name] >= limits.MaxRefsPerSymbol {
				out.RefsTruncated = true
				if truncatedSymSet == nil {
					truncatedSymSet = make(map[string]struct{}, 8)
				}
				truncatedSymSet[strings.ToLower(name)] = struct{}{}
				return true
			}
			if len(out.References) >= limits.MaxRefsPerFile {
				out.RefsTruncated = true
				out.RefsCappedAtFileLimit = true
				return false
			}
			perSym[name]++
			col := utf8.RuneCountInString(rawLine[:min(byteStart, len(rawLine))]) + 1
			out.References = append(out.References, Reference{
				Name:    name,
				Kind:    RefKindReference,
				Path:    filePath,
				Line:    lineNum,
				Column:  col,
				Snippet: snippet,
			})
			return true
		})
	}

	if len(truncatedSymSet) > 0 {
		out.TruncatedSymbols = sortedStringKeys(truncatedSymSet)
	}
	return out
}

func isTSJSExt(ext string) bool {
	switch ext {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

func isPureImportLine(ext, trimmed string) bool {
	switch {
	case isTSJSExt(ext):
		return strings.HasPrefix(trimmed, "import ") || (strings.HasPrefix(trimmed, "export ") && strings.Contains(trimmed, " from "))
	case ext == ".py":
		return strings.HasPrefix(trimmed, "import ") || strings.HasPrefix(trimmed, "from ")
	case ext == ".rs":
		return strings.HasPrefix(trimmed, "use ") || (strings.HasPrefix(trimmed, "pub ") && strings.Contains(trimmed, " use "))
	case ext == ".java", ext == ".cs", ext == ".kt", ext == ".kts":
		return strings.HasPrefix(trimmed, "import ") || strings.HasPrefix(trimmed, "using ") || strings.HasPrefix(trimmed, "package ")
	case ext == ".swift":
		return strings.HasPrefix(trimmed, "import ") || (strings.HasPrefix(trimmed, "@") && strings.Contains(trimmed, " import "))
	case ext == ".proto":
		return strings.HasPrefix(trimmed, "import ")
	default:
		return strings.HasPrefix(trimmed, "#include") || strings.HasPrefix(trimmed, "# include")
	}
}

func extractLineImports(ext, filePath string, lineNum int, rawLine, trimmed string) []Import {
	snippet := trimSnippet(rawLine)
	col := leadingRuneColumn(rawLine)

	switch {
	case isTSJSExt(ext):
		if m := tsImportFromRe.FindStringSubmatch(trimmed); len(m) == 3 {
			clause, target := strings.TrimSpace(m[1]), m[2]
			names := parseTSImportClause(clause)
			if len(names) == 0 {
				if base := ImportTargetBaseName(target); base != "" {
					names = []string{base}
				}
			}
			out := make([]Import, 0, len(names))
			for _, name := range names {
				out = append(out, Import{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			return out
		}
		if m := tsSideImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}
		if m := tsRequireRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".py":
		if m := pyFromImportRe.FindStringSubmatch(trimmed); len(m) == 3 {
			target := m[1]
			items := strings.Trim(strings.TrimSpace(m[2]), "()")
			var out []Import
			for _, part := range strings.Split(items, ",") {
				part = strings.TrimSpace(part)
				if part == "" || part == "*" {
					continue
				}
				fields := strings.Fields(part)
				if len(fields) >= 3 && fields[1] == "as" {
					out = append(out,
						Import{Name: fields[0], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
						Import{Name: fields[2], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
					)
				} else if len(fields) >= 1 {
					out = append(out, Import{Name: fields[0], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
				}
			}
			return out
		}
		if m := pyImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			var out []Import
			for _, part := range strings.Split(m[1], ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				fields := strings.Fields(part)
				if len(fields) == 0 {
					continue
				}
				target := fields[0]
				name := ImportTargetBaseName(target)
				if len(fields) >= 3 && fields[1] == "as" {
					name = fields[2]
				}
				out = append(out, Import{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			return out
		}

	case ext == ".rs":
		if m := rsUseRe.FindStringSubmatch(trimmed); len(m) == 2 {
			spec := strings.TrimSpace(m[1])
			return parseRustUse(spec, filePath, lineNum, col, snippet)
		}

	case ext == ".java":
		if m := javaImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			name := ImportTargetBaseName(strings.TrimSuffix(target, ".*"))
			return []Import{{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".kt", ext == ".kts":
		if m := ktImportRe.FindStringSubmatch(trimmed); len(m) >= 2 {
			target := m[1]
			clean := strings.TrimSuffix(target, ".*")
			base := clean
			if idx := strings.LastIndexByte(clean, '.'); idx >= 0 {
				base = clean[idx+1:]
			}
			alias := ""
			if len(m) >= 3 {
				alias = strings.TrimSpace(m[2])
			}
			var out []Import
			if base != "" {
				out = append(out, Import{Name: base, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			if alias != "" && alias != base {
				out = append(out, Import{Name: alias, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
			}
			return out
		}

	case ext == ".swift":
		if m := swiftImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".cs":
		if m := csUsingRe.FindStringSubmatch(trimmed); len(m) == 3 {
			target := m[2]
			name := m[1]
			if name == "" {
				name = ImportTargetBaseName(target)
			}
			return []Import{{Name: name, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	case ext == ".proto":
		if m := protoImportRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}

	default:
		if m := cppIncludeRe.FindStringSubmatch(trimmed); len(m) == 2 {
			target := m[1]
			return []Import{{Name: ImportTargetBaseName(target), Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
		}
	}
	return nil
}

func parseTSImportClause(clause string) []string {
	var names []string
	seen := make(map[string]struct{})
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" || n == "*" || n == "type" || n == "as" || n == "default" {
			return
		}
		if _, ok := seen[n]; ok {
			return
		}
		seen[n] = struct{}{}
		names = append(names, n)
	}

	// Extract braced bindings: { Foo, Bar as Baz, type Qux }
	if l := strings.Index(clause, "{"); l >= 0 {
		if r := strings.Index(clause[l+1:], "}"); r >= 0 {
			inner := clause[l+1 : l+1+r]
			for _, item := range strings.Split(inner, ",") {
				item = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(item), "type "))
				if item == "" {
					continue
				}
				fields := strings.Fields(item)
				if len(fields) >= 3 && fields[1] == "as" {
					add(fields[0])
					add(fields[2])
				} else if len(fields) >= 1 {
					add(fields[0])
				}
			}
			clause = strings.TrimSpace(clause[:l] + " " + clause[l+1+r+1:])
		}
	}

	// Handle remaining default or "* as Name" parts.
	for _, part := range strings.Split(clause, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Fields(part)
		if len(fields) >= 3 && fields[0] == "*" && fields[1] == "as" {
			add(fields[2])
		} else if len(fields) == 1 {
			add(fields[0])
		}
	}
	return names
}

func parseRustUse(spec, filePath string, lineNum, col int, snippet string) []Import {
	if l := strings.Index(spec, "{"); l >= 0 {
		if r := strings.LastIndex(spec, "}"); r > l {
			prefix := strings.TrimSuffix(strings.TrimSpace(spec[:l]), "::")
			inner := spec[l+1 : r]
			var out []Import
			for _, item := range strings.Split(inner, ",") {
				item = strings.TrimSpace(item)
				if item == "" || item == "*" {
					continue
				}
				if item == "self" {
					if idx := strings.LastIndex(prefix, "::"); idx >= 0 {
						out = append(out, Import{Name: prefix[idx+2:], Target: prefix, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
					} else if prefix != "" {
						out = append(out, Import{Name: prefix, Target: prefix, Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
					}
					continue
				}
				fields := strings.Fields(item)
				if len(fields) >= 3 && fields[1] == "as" {
					orig := fields[0]
					if idx := strings.LastIndex(orig, "::"); idx >= 0 {
						orig = orig[idx+2:]
					}
					target := prefix + "::" + fields[0]
					out = append(out,
						Import{Name: orig, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
						Import{Name: fields[2], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
					)
				} else if len(fields) >= 1 {
					orig := fields[0]
					if idx := strings.LastIndex(orig, "::"); idx >= 0 {
						orig = orig[idx+2:]
					}
					out = append(out, Import{Name: orig, Target: prefix + "::" + fields[0], Path: filePath, Line: lineNum, Column: col, Snippet: snippet})
				}
			}
			return out
		}
	}
	fields := strings.Fields(spec)
	if len(fields) >= 3 && fields[1] == "as" {
		target := fields[0]
		orig := target
		if idx := strings.LastIndex(orig, "::"); idx >= 0 {
			orig = orig[idx+2:]
		}
		return []Import{
			{Name: orig, Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
			{Name: fields[2], Target: target, Path: filePath, Line: lineNum, Column: col, Snippet: snippet},
		}
	}
	name := spec
	if idx := strings.LastIndex(name, "::"); idx >= 0 {
		name = name[idx+2:]
	}
	if name == "*" || !identSegmentRe.MatchString(name) {
		return nil
	}
	return []Import{{Name: name, Target: spec, Path: filePath, Line: lineNum, Column: col, Snippet: snippet}}
}

// stripCStyleCommentsPreserveCols replaces // and /* ... */ comments with
// spaces so byte and rune column offsets of remaining code tokens remain exact.
func stripCStyleCommentsPreserveCols(line string, inBlock bool) (string, bool) {
	b := make([]byte, len(line))
	inSingle, inDouble, inTick := false, false, false
	for i := 0; i < len(line); i++ {
		if inBlock {
			b[i] = ' '
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				b[i+1] = ' '
				inBlock = false
				i++
			}
			continue
		}
		ch := line[i]
		if inSingle {
			b[i] = ch
			if ch == '\\' && i+1 < len(line) {
				i++
				b[i] = line[i]
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			b[i] = ch
			if ch == '\\' && i+1 < len(line) {
				i++
				b[i] = line[i]
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inTick {
			b[i] = ch
			if ch == '\\' && i+1 < len(line) {
				i++
				b[i] = line[i]
			} else if ch == '`' {
				inTick = false
			}
			continue
		}
		if ch == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				for j := i; j < len(line); j++ {
					b[j] = ' '
				}
				break
			}
			if line[i+1] == '*' {
				b[i] = ' '
				b[i+1] = ' '
				inBlock = true
				i++
				continue
			}
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inTick = true
		}
		b[i] = ch
	}
	return string(b), inBlock
}

// maskStringLiterals replaces quoted string contents with spaces while keeping
// exact byte lengths so identifier scanning ignores string literals without
// shifting column numbers.
func maskStringLiterals(code string) string {
	b := make([]byte, len(code))
	inQuote := byte(0)
	for i := 0; i < len(code); i++ {
		ch := code[i]
		if inQuote != 0 {
			b[i] = ' '
			if ch == '\\' && i+1 < len(code) {
				i++
				b[i] = ' '
			} else if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			inQuote = ch
			b[i] = ' '
			continue
		}
		b[i] = ch
	}
	return string(b)
}

func scanIdentifiers(code string, allowDollar bool, fn func(name string, byteStart int) bool) {
	n := len(code)
	for i := 0; i < n; {
		ch := code[i]
		if !isIdentStart(ch, allowDollar) {
			i++
			continue
		}
		start := i
		i++
		for i < n && isIdentPart(code[i], allowDollar) {
			i++
		}
		if !fn(code[start:i], start) {
			return
		}
	}
}

func isIdentStart(ch byte, allowDollar bool) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_' || (allowDollar && ch == '$')
}

func isIdentPart(ch byte, allowDollar bool) bool {
	return isIdentStart(ch, allowDollar) || (ch >= '0' && ch <= '9')
}

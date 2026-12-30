// Multi-language declaration extractor for TypeScript/JS, Python, Rust, Java,
// C#, Kotlin, Swift, C/C++, and Protobuf.
package codeintel

import (
	"regexp"
	"strings"

	"gitslice.io/gitslice/contracts/codesearch"
)

var (
	reTSExportList    = regexp.MustCompile(`(?m)^\s*export\s+(?:type\s+)?\{([^}]*)\}\s*;?\s*$`)
	reTSExportDefault = regexp.MustCompile(`(?m)^\s*export\s+default\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*;?\s*$`)
	rePyAllList       = regexp.MustCompile(`(?s)__all__\s*=\s*[\[\(]([^\]\)]*)[\]\)]`)
	reQuotedIdent     = regexp.MustCompile(`['"]([A-Za-z_][A-Za-z0-9_]*)['"]`)
)

func extractGenericDeclarations(canonicalPath, lang string, src []byte) ([]FileDeclaration, bool) {
	if len(src) == 0 {
		return nil, true
	}
	if lang == "Protobuf" {
		return extractProtoDeclarations(canonicalPath, src)
	}
	syms := codesearch.ExtractSymbols(canonicalPath, src)
	lines := strings.Split(string(src), "\n")

	var tsNamedExports map[string]bool
	if lang == "TypeScript" || lang == "JavaScript" {
		tsNamedExports = collectTSFileNamedExports(string(src))
	}
	var pyAllExports map[string]bool
	if lang == "Python" {
		pyAllExports = collectPythonAllExports(string(src))
	}

	out := make([]FileDeclaration, 0, len(syms))
	for i, sym := range syms {
		if sym.Line < 1 || sym.Line > len(lines) || sym.Name == "" {
			continue
		}
		lineIdx := sym.Line - 1
		lineText := lines[lineIdx]
		sc, ec := findIdentSpanOnLine(lineText, sym.Name)
		nameRange := SourceRange{
			StartLine: int32(sym.Line),
			StartCol:  sc,
			EndLine:   int32(sym.Line),
			EndCol:    ec,
		}

		// Determine declaration span end line.
		nextLine := len(lines)
		if i+1 < len(syms) && syms[i+1].Line > sym.Line {
			nextLine = syms[i+1].Line - 1
		}
		endLine := findDeclEndLine(lang, lines, lineIdx, nextLine)
		declRange := SourceRange{
			StartLine: int32(sym.Line),
			StartCol:  1,
			EndLine:   int32(endLine),
			EndCol:    1,
		}

		// Extract full header & body (untruncated) for semantic hashing.
		headerText, bodyText := splitDeclHeaderAndBody(lang, lines, lineIdx, endLine-1)
		vis := detectGenericVisibility(lang, sym, headerText, lineText, tsNamedExports, pyAllExports)

		// For container types (class/struct/interface/trait/enum), avoid hashing
		// nested method bodies into the container's SignatureHash so editing a
		// method body does not falsely flag the container itself as signature_changed.
		sigInput := normalizeDeclFragment(lang, headerText)
		bodyInput := normalizeDeclFragment(lang, bodyText)
		if isContainerKind(sym.Kind) {
			sigInput = buildContainerContractSurface(lang, sym.Kind, headerText, bodyText)
			// Container body changes are represented by member declarations; keep body hash empty
			// unless the container has no extracted child members.
			bodyInput = ""
		}

		dispSig := sym.Signature
		if strings.TrimSpace(dispSig) == "" {
			dispSig = strings.TrimSpace(headerText)
		}
		dispSig = truncateRunes(collapseWhitespace(dispSig), maxDisplaySignatureRunes)

		doc := extractLeadingDocSummary(lang, lines, lineIdx, endLine-1)

		out = append(out, FileDeclaration{
			Name:             sym.Name,
			Kind:             NormalizeCatalogKind(sym.Kind),
			Receiver:         sym.Receiver,
			Visibility:       vis,
			NameRange:        nameRange,
			DeclRange:        declRange,
			DisplaySignature: dispSig,
			SignatureHash:    hashSemanticString(lang+":sig", sigInput),
			BodyHash:         hashSemanticString(lang+":body", bodyInput),
			DocSummary:       doc,
		})
	}
	return out, true
}

func isContainerKind(kind string) bool {
	switch NormalizeCatalogKind(kind) {
	case "struct", "interface", "class", "trait", "enum":
		return true
	default:
		return false
	}
}

func collectTSFileNamedExports(src string) map[string]bool {
	res := make(map[string]bool)
	for _, m := range reTSExportList.FindAllStringSubmatch(src, -1) {
		if len(m) < 2 {
			continue
		}
		for _, item := range strings.Split(m[1], ",") {
			item = strings.TrimSpace(item)
			item = strings.TrimPrefix(item, "type ")
			parts := strings.Fields(item)
			if len(parts) > 0 && parts[0] != "" {
				res[parts[0]] = true
			}
		}
	}
	for _, m := range reTSExportDefault.FindAllStringSubmatch(src, -1) {
		if len(m) >= 2 && m[1] != "" {
			res[m[1]] = true
		}
	}
	return res
}

func collectPythonAllExports(src string) map[string]bool {
	m := rePyAllList.FindStringSubmatch(src)
	if len(m) < 2 {
		return nil
	}
	res := make(map[string]bool)
	for _, q := range reQuotedIdent.FindAllStringSubmatch(m[1], -1) {
		if len(q) >= 2 {
			res[q[1]] = true
		}
	}
	return res
}

func detectGenericVisibility(
	lang string,
	sym codesearch.Symbol,
	headerText string,
	lineText string,
	tsExports map[string]bool,
	pyAll map[string]bool,
) string {
	hdr := " " + collapseWhitespace(headerText) + " "
	line := " " + collapseWhitespace(lineText) + " "
	switch lang {
	case "TypeScript", "JavaScript":
		if strings.Contains(hdr, " export ") || strings.Contains(hdr, " declare ") || tsExports[sym.Name] {
			return VisibilityPublic
		}
		// Class methods/members: inspect explicit TS visibility modifiers.
		if sym.Receiver != "" {
			if strings.Contains(hdr, " private ") || strings.HasPrefix(sym.Name, "#") {
				return VisibilityPrivate
			}
			if strings.Contains(hdr, " protected ") {
				return VisibilityRestricted
			}
			return VisibilityUnknown
		}
		return VisibilityPrivate

	case "Python":
		if sym.Receiver == "" && pyAll != nil {
			if pyAll[sym.Name] {
				return VisibilityPublic
			}
			return VisibilityPrivate
		}
		if strings.HasPrefix(sym.Name, "_") {
			return VisibilityPrivate
		}
		return VisibilityPublic

	case "Rust":
		if strings.Contains(hdr, " pub(self) ") {
			return VisibilityPrivate
		}
		if strings.Contains(hdr, " pub(") {
			return VisibilityRestricted
		}
		if strings.Contains(hdr, " pub ") {
			return VisibilityPublic
		}
		return VisibilityPrivate

	case "Java":
		if strings.Contains(hdr, " public ") {
			return VisibilityPublic
		}
		if strings.Contains(hdr, " private ") {
			return VisibilityPrivate
		}
		if strings.Contains(hdr, " protected ") {
			return VisibilityRestricted
		}
		return VisibilityRestricted

	case "C#":
		if strings.Contains(hdr, " public ") {
			return VisibilityPublic
		}
		if strings.Contains(hdr, " private ") {
			return VisibilityPrivate
		}
		if strings.Contains(hdr, " protected ") || strings.Contains(hdr, " internal ") {
			return VisibilityRestricted
		}
		return VisibilityPrivate

	case "Kotlin":
		if strings.Contains(hdr, " private ") {
			return VisibilityPrivate
		}
		if strings.Contains(hdr, " internal ") || strings.Contains(hdr, " protected ") {
			return VisibilityRestricted
		}
		return VisibilityPublic

	case "Swift":
		if strings.Contains(hdr, " public ") || strings.Contains(hdr, " open ") {
			return VisibilityPublic
		}
		if strings.Contains(hdr, " private ") || strings.Contains(hdr, " fileprivate ") {
			return VisibilityPrivate
		}
		return VisibilityRestricted

	case "C", "C++":
		if strings.Contains(line, " static ") {
			return VisibilityPrivate
		}
		return VisibilityUnknown

	default:
		return VisibilityUnknown
	}
}

func findDeclEndLine(lang string, lines []string, startIdx, maxEnd1Based int) int {
	n := len(lines)
	if startIdx < 0 || startIdx >= n {
		return startIdx + 1
	}
	if lang == "Python" {
		baseIndent := leadingIndentWidth(lines[startIdx])
		endIdx := startIdx
		for i := startIdx + 1; i < n; i++ {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if leadingIndentWidth(lines[i]) <= baseIndent {
				break
			}
			endIdx = i
		}
		return endIdx + 1
	}

	// Brace-delimited languages: track balanced `{ ... }` starting from startIdx.
	depth := 0
	sawBrace := false
	inBlockComment := false
	for i := startIdx; i < n; i++ {
		line := lines[i]
		inStr := byte(0)
		for j := 0; j < len(line); j++ {
			c := line[j]
			if inBlockComment {
				if c == '*' && j+1 < len(line) && line[j+1] == '/' {
					inBlockComment = false
					j++
				}
				continue
			}
			if inStr != 0 {
				if c == '\\' && j+1 < len(line) {
					j++
					continue
				}
				if c == inStr {
					inStr = 0
				}
				continue
			}
			if c == '/' && j+1 < len(line) && line[j+1] == '/' {
				break
			}
			if c == '/' && j+1 < len(line) && line[j+1] == '*' {
				inBlockComment = true
				j++
				continue
			}
			if c == '"' || c == '\'' || c == '`' {
				inStr = c
				continue
			}
			if c == '{' {
				depth++
				sawBrace = true
			} else if c == '}' {
				if depth > 0 {
					depth--
					if sawBrace && depth == 0 {
						return i + 1
					}
				}
			} else if !sawBrace && c == ';' && depth == 0 {
				return i + 1
			}
		}
		// Bound runaway scans for expression-bodied or signature-only declarations.
		if !sawBrace && i-startIdx >= 12 {
			if maxEnd1Based >= startIdx+1 && maxEnd1Based <= i+1 {
				return maxEnd1Based
			}
			return startIdx + 1
		}
	}
	if maxEnd1Based >= startIdx+1 && maxEnd1Based <= n {
		return maxEnd1Based
	}
	return startIdx + 1
}

func splitDeclHeaderAndBody(lang string, lines []string, startIdx, endIdx int) (header string, body string) {
	if startIdx < 0 || startIdx >= len(lines) {
		return "", ""
	}
	if endIdx < startIdx || endIdx >= len(lines) {
		endIdx = startIdx
	}
	block := strings.Join(lines[startIdx:endIdx+1], "\n")
	if lang == "Python" {
		// Split at the first top-level `:` outside parentheses/brackets/strings.
		colonPos := findPythonHeaderColon(block)
		if colonPos >= 0 {
			return strings.TrimSpace(block[:colonPos+1]), strings.TrimSpace(block[colonPos+1:])
		}
		return strings.TrimSpace(block), ""
	}
	// For brace languages, split at the first top-level `{` (outside parens/strings/comments).
	bracePos := findFirstTopLevelChar(block, '{')
	if bracePos >= 0 {
		return strings.TrimSpace(block[:bracePos]), strings.TrimSpace(block[bracePos:])
	}
	// Arrow function `=>` in TS/JS/Kotlin/C#:
	if arrowPos := findTopLevelArrow(block); arrowPos >= 0 {
		return strings.TrimSpace(block[:arrowPos+2]), strings.TrimSpace(block[arrowPos+2:])
	}
	return strings.TrimSpace(block), ""
}

func buildContainerContractSurface(lang, kind, headerText, bodyText string) string {
	normKind := NormalizeCatalogKind(kind)
	normHdr := normalizeDeclFragment(lang, headerText)
	if bodyText == "" {
		return normHdr
	}
	// For interfaces, structs, traits, and enums, keep non-method-body structure lines
	// so field / enum-variant / interface-method changes trigger signature_changed.
	if normKind == "interface" || normKind == "struct" || normKind == "trait" || normKind == "enum" {
		stripped := stripNestedMethodBodies(bodyText)
		return normHdr + " " + normalizeDeclFragment(lang, stripped)
	}
	// For classes, keep only the class header (extends/implements/generics);
	// individual methods & fields are tracked as their own declarations.
	return normHdr
}

func stripNestedMethodBodies(bodyText string) string {
	// Remove inner `{ ... }` blocks at brace depth >= 2 (method bodies inside a
	// container's outer `{ ... }`) while preserving depth-1 member signatures/fields.
	var b strings.Builder
	b.Grow(len(bodyText))
	depth := 0
	inStr := byte(0)
	inBlockComment := false
	inLineComment := false
	for i := 0; i < len(bodyText); i++ {
		c := bodyText[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(bodyText) && bodyText[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inStr != 0 {
			if depth <= 1 {
				b.WriteByte(c)
			}
			if c == '\\' && i+1 < len(bodyText) {
				i++
				if depth <= 1 {
					b.WriteByte(bodyText[i])
				}
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '/' && i+1 < len(bodyText) && bodyText[i+1] == '/' {
			inLineComment = true
			i++
			continue
		}
		if c == '/' && i+1 < len(bodyText) && bodyText[i+1] == '*' {
			inBlockComment = true
			i++
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			inStr = c
			if depth <= 1 {
				b.WriteByte(c)
			}
			continue
		}
		if c == '{' {
			depth++
			if depth == 1 {
				b.WriteByte('{')
			}
			continue
		}
		if c == '}' {
			if depth == 1 {
				b.WriteByte('}')
			}
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth <= 1 {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func normalizeDeclFragment(lang, text string) string {
	if text == "" {
		return ""
	}
	if lang == "Python" {
		return collapseWhitespace(stripPythonCommentsPreserveStrings(text))
	}
	return collapseWhitespace(stripCLikeCommentsPreserveStrings(text, lang == "TypeScript" || lang == "JavaScript"))
}

func stripCLikeCommentsPreserveStrings(src string, backtick bool) string {
	var b strings.Builder
	b.Grow(len(src))
	inStr := byte(0)
	inLine := false
	inBlock := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlock {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlock = false
				i++
				b.WriteByte(' ')
			}
			continue
		}
		if inStr != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(src) && inStr != '`' {
				i++
				b.WriteByte(src[i])
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			inLine = true
			i++
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			inBlock = true
			i++
			continue
		}
		if c == '"' || c == '\'' || (backtick && c == '`') {
			inStr = c
			b.WriteByte(c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func stripPythonCommentsPreserveStrings(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inStr := byte(0)
	triple := false
	inLine := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if inStr != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
				continue
			}
			if triple {
				if c == inStr && i+2 < len(src) && src[i+1] == inStr && src[i+2] == inStr {
					b.WriteByte(src[i+1])
					b.WriteByte(src[i+2])
					i += 2
					inStr = 0
					triple = false
				}
			} else if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '#' {
			inLine = true
			continue
		}
		if c == '"' || c == '\'' {
			inStr = c
			b.WriteByte(c)
			if i+2 < len(src) && src[i+1] == c && src[i+2] == c {
				triple = true
				b.WriteByte(c)
				b.WriteByte(c)
				i += 2
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func findFirstTopLevelChar(src string, target byte) int {
	paren, bracket := 0, 0
	inStr := byte(0)
	inLine, inBlock := false, false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
			}
			continue
		}
		if inBlock {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if inStr != 0 {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			inLine = true
			i++
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			inBlock = true
			i++
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			inStr = c
			continue
		}
		switch c {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		default:
			if c == target && paren == 0 && bracket == 0 {
				return i
			}
		}
	}
	return -1
}

func findTopLevelArrow(src string) int {
	paren, bracket := 0, 0
	inStr := byte(0)
	for i := 0; i+1 < len(src); i++ {
		c := src[i]
		if inStr != 0 {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			inStr = c
			continue
		}
		switch c {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		case '=':
			if paren == 0 && bracket == 0 && src[i+1] == '>' {
				return i
			}
		}
	}
	return -1
}

func findPythonHeaderColon(src string) int {
	paren, bracket, brace := 0, 0, 0
	inStr := byte(0)
	inLine := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
			}
			continue
		}
		if inStr != 0 {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '#' {
			inLine = true
			continue
		}
		if c == '"' || c == '\'' {
			inStr = c
			continue
		}
		switch c {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		case '{':
			brace++
		case '}':
			if brace > 0 {
				brace--
			}
		case ':':
			if paren == 0 && bracket == 0 && brace == 0 {
				return i
			}
		}
	}
	return -1
}

func leadingIndentWidth(line string) int {
	w := 0
	for i := 0; i < len(line); i++ {
		if line[i] == ' ' {
			w++
		} else if line[i] == '\t' {
			w += 4
		} else {
			break
		}
	}
	return w
}

func extractLeadingDocSummary(lang string, lines []string, startIdx, endIdx int) string {
	// Python docstring inside body.
	if lang == "Python" && startIdx+1 <= endIdx && startIdx+1 < len(lines) {
		for j := startIdx + 1; j <= endIdx && j <= startIdx+3; j++ {
			t := strings.TrimSpace(lines[j])
			if t == "" {
				continue
			}
			if strings.HasPrefix(t, `"""`) || strings.HasPrefix(t, `'''`) {
				q := t[:3]
				rest := strings.TrimPrefix(t, q)
				if idx := strings.Index(rest, q); idx >= 0 {
					return truncateRunes(strings.TrimSpace(rest[:idx]), maxDocSummaryRunes)
				}
				if strings.TrimSpace(rest) != "" {
					return truncateRunes(strings.TrimSpace(rest), maxDocSummaryRunes)
				}
				if j+1 <= endIdx {
					return truncateRunes(strings.TrimSpace(lines[j+1]), maxDocSummaryRunes)
				}
			}
			break
		}
	}

	// Scan immediately preceding comment lines (skipping decorators/attributes).
	var commentLines []string
	i := startIdx - 1
	for i >= 0 && startIdx-i <= 12 {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			if len(commentLines) > 0 {
				break
			}
			i--
			continue
		}
		if strings.HasPrefix(t, "@") || strings.HasPrefix(t, "#[") || strings.HasPrefix(t, "[") {
			if len(commentLines) > 0 {
				break
			}
			i--
			continue
		}
		if strings.HasPrefix(t, "//") || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "*") || strings.HasPrefix(t, "/*") || strings.HasSuffix(t, "*/") {
			commentLines = append(commentLines, t)
			i--
			continue
		}
		break
	}
	if len(commentLines) == 0 {
		return ""
	}
	// Reverse to top-down order.
	for l, r := 0, len(commentLines)-1; l < r; l, r = l+1, r-1 {
		commentLines[l], commentLines[r] = commentLines[r], commentLines[l]
	}
	return firstDocLine(strings.Join(commentLines, "\n"))
}

// --- Protobuf dedicated extractor (preserves service/rpc/message/enum kinds & contract fingerprints) ---

var (
	reProtoDecl = regexp.MustCompile(`^\s*(service|message|enum|rpc)\s+([A-Za-z_][A-Za-z0-9_]*)`)
)

func extractProtoDeclarations(canonicalPath string, src []byte) ([]FileDeclaration, bool) {
	lines := strings.Split(string(src), "\n")
	var (
		out         []FileDeclaration
		scopeStack  []string
		braceDepth  int
		scopeDepths []int
	)
	for i, line := range lines {
		clean := stripCLikeCommentsPreserveStrings(line, false)
		trimmed := strings.TrimSpace(clean)
		if m := reProtoDecl.FindStringSubmatch(trimmed); len(m) == 3 {
			kind := m[1]
			name := m[2]
			receiver := ""
			if len(scopeStack) > 0 {
				receiver = strings.Join(scopeStack, ".")
			}
			sc, ec := findIdentSpanOnLine(line, name)
			endLine := findDeclEndLine("Protobuf", lines, i, len(lines))
			block := strings.Join(lines[i:endLine], "\n")
			normContract := normalizeDeclFragment("Protobuf", block)
			disp := truncateRunes(collapseWhitespace(trimmed), maxDisplaySignatureRunes)
			if braceIdx := strings.Index(disp, "{"); braceIdx >= 0 {
				disp = strings.TrimSpace(disp[:braceIdx])
			}
			out = append(out, FileDeclaration{
				Name:             name,
				Kind:             kind,
				Receiver:         receiver,
				Visibility:       VisibilityPublic,
				NameRange:        SourceRange{StartLine: int32(i + 1), StartCol: sc, EndLine: int32(i + 1), EndCol: ec},
				DeclRange:        SourceRange{StartLine: int32(i + 1), StartCol: 1, EndLine: int32(endLine), EndCol: 1},
				DisplaySignature: disp,
				SignatureHash:    hashSemanticString("proto:"+kind, normContract),
				BodyHash:         "",
				DocSummary:       extractLeadingDocSummary("Protobuf", lines, i, endLine-1),
			})
			if kind != "rpc" && strings.Contains(clean, "{") && !strings.Contains(clean, "}") {
				scopeStack = append(scopeStack, name)
				scopeDepths = append(scopeDepths, braceDepth+1)
			}
		}
		for _, ch := range clean {
			if ch == '{' {
				braceDepth++
			} else if ch == '}' {
				if braceDepth > 0 {
					braceDepth--
				}
				for len(scopeDepths) > 0 && braceDepth < scopeDepths[len(scopeDepths)-1] {
					scopeDepths = scopeDepths[:len(scopeDepths)-1]
					scopeStack = scopeStack[:len(scopeStack)-1]
				}
			}
		}
	}
	return out, true
}

package merge

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// ===========================================================================
// 3. Starlark / Bazel / Buck
// ===========================================================================

type starlarkLoadCall struct {
	module  string
	symbols []starlarkLoadSym // positional first, then aliases
	quote   byte
	raw     string
	doc     []string
}

type starlarkLoadSym struct {
	localName  string
	remoteName string
	isAlias    bool
}

type starlarkKwarg struct {
	name          string
	rawVal        string
	doc           []string
	inlineComment string
}

type starlarkRuleCall struct {
	ruleName      string
	targetName    string
	kwargs        []starlarkKwarg
	indent        string
	multiline     bool
	trailingComma bool
	canMergeArgs  bool
}

type parsedStarlark struct {
	leadingComments  []string
	trailingComments []string
	docstring        string
	loads            []starlarkLoadCall
	items            []buildOrderedItem
	targetCounts     map[string]int
	defCounts        map[string]int
	hasFloatingTop   bool
	hasScatteredLoad bool
	trailingNewline  bool
}

// starlarkCheckSyntax validates balanced delimiters and well-formed string
// literals across the entire Starlark source.
func starlarkCheckSyntax(src string) bool {
	var stack []byte
	i := 0
	n := len(src)
	for i < n {
		c := src[i]
		if c == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '\'' || c == '"' {
			end, ok := starlarkScanString(src, i)
			if !ok {
				return false
			}
			i = end
			continue
		}
		if (c == 'r' || c == 'R' || c == 'b' || c == 'B') && i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
			end, ok := starlarkScanString(src, i+1)
			if !ok {
				return false
			}
			i = end
			continue
		}
		switch c {
		case '(':
			stack = append(stack, ')')
		case '[':
			stack = append(stack, ']')
		case '{':
			stack = append(stack, '}')
		case ')', ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return false
			}
			stack = stack[:len(stack)-1]
		}
		i++
	}
	return len(stack) == 0
}

func starlarkScanString(src string, start int) (int, bool) {
	n := len(src)
	if start >= n {
		return 0, false
	}
	q := src[start]
	if q != '\'' && q != '"' {
		return 0, false
	}
	isRaw := start > 0 && (src[start-1] == 'r' || src[start-1] == 'R')
	// Triple-quoted string?
	if start+2 < n && src[start+1] == q && src[start+2] == q {
		i := start + 3
		for i < n {
			if !isRaw && src[i] == '\\' {
				i += 2
				continue
			}
			if i+2 < n && src[i] == q && src[i+1] == q && src[i+2] == q {
				return i + 3, true
			}
			i++
		}
		return 0, false
	}
	i := start + 1
	for i < n {
		c := src[i]
		if c == '\n' {
			return 0, false
		}
		if c == '\\' {
			// Even in raw strings, `\"` avoids closing the quote immediately.
			i += 2
			continue
		}
		if c == q {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func starlarkUnquoteString(raw string) (string, byte, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 {
		return "", 0, false
	}
	isRaw := false
	if (raw[0] == 'r' || raw[0] == 'R') && len(raw) >= 3 && (raw[1] == '"' || raw[1] == '\'') {
		isRaw = true
		raw = raw[1:]
	}
	q := raw[0]
	if q != '"' && q != '\'' {
		return "", 0, false
	}
	// Reject triple-quoted strings for simple keys/names.
	if len(raw) >= 6 && raw[1] == q && raw[2] == q {
		return "", 0, false
	}
	if raw[len(raw)-1] != q {
		return "", 0, false
	}
	inner := raw[1 : len(raw)-1]
	if isRaw {
		return inner, q, true
	}
	var sb strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
			switch inner[i] {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'r':
				sb.WriteByte('\r')
			case '\\':
				sb.WriteByte('\\')
			case '"':
				sb.WriteByte('"')
			case '\'':
				sb.WriteByte('\'')
			default:
				sb.WriteByte('\\')
				sb.WriteByte(inner[i])
			}
			continue
		}
		sb.WriteByte(inner[i])
	}
	return sb.String(), q, true
}

func starlarkQuoteString(val string, q byte) string {
	if q != '\'' {
		return strconv.Quote(val)
	}
	var sb strings.Builder
	sb.WriteByte('\'')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			sb.WriteString(`\\`)
		case '\'':
			sb.WriteString(`\'`)
		case '\n':
			sb.WriteString(`\n`)
		case '\t':
			sb.WriteString(`\t`)
		case '\r':
			sb.WriteString(`\r`)
		default:
			sb.WriteByte(val[i])
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}

type starlarkTopStmt struct {
	raw     string
	doc     []string
	hasPrev bool
}

func starlarkSplitTopLevel(src string) ([]string, []starlarkTopStmt, []string, bool, bool) {
	if !starlarkCheckSyntax(src) {
		return nil, nil, nil, false, false
	}
	lines := strings.Split(src, "\n")
	if strings.HasSuffix(src, "\n") && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var leading []string
	var pending []string
	var stmts []starlarkTopStmt
	hasFloating := false
	seenContent := false
	hadBlank := false

	flushBlank := func() {
		hadBlank = true
		if len(pending) == 0 {
			return
		}
		if !seenContent && len(leading) == 0 {
			leading = append(leading, pending...)
		} else {
			hasFloating = true
		}
		pending = nil
	}

	// Track bracket depth and triple-quoted string state across lines.
	scanLogicalStmt := func(startIdx int) (int, bool) {
		depth := 0
		inTriple := byte(0)
		idx := startIdx
		for idx < len(lines) {
			line := lines[idx]
			for j := 0; j < len(line); j++ {
				c := line[j]
				if inTriple != 0 {
					if c == '\\' && j+1 < len(line) {
						j++
						continue
					}
					if j+2 < len(line) && line[j] == inTriple && line[j+1] == inTriple && line[j+2] == inTriple {
						inTriple = 0
						j += 2
					}
					continue
				}
				if c == '#' {
					break
				}
				if c == '\'' || c == '"' {
					if j+2 < len(line) && line[j+1] == c && line[j+2] == c {
						inTriple = c
						j += 2
						continue
					}
					end, ok := starlarkScanString(line, j)
					if !ok {
						return 0, false
					}
					j = end - 1
					continue
				}
				switch c {
				case '(', '[', '{':
					depth++
				case ')', ']', '}':
					depth--
					if depth < 0 {
						return 0, false
					}
				}
			}
			if inTriple == 0 && depth == 0 {
				trimmed := strings.TrimRight(line, " \t")
				if !strings.HasSuffix(trimmed, "\\") {
					return idx, true
				}
			}
			idx++
		}
		return 0, false
	}

	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flushBlank()
			i++
			continue
		}
		if strings.HasPrefix(trimmed, "#") && (len(line) == len(strings.TrimLeft(line, " \t"))) {
			pending = append(pending, strings.TrimRight(line, " \t"))
			i++
			continue
		}
		// Top-level statement must start at column 0.
		if line[0] == ' ' || line[0] == '\t' {
			return nil, nil, nil, false, false
		}

		endIdx, ok := scanLogicalStmt(i)
		if !ok {
			return nil, nil, nil, false, false
		}

		// If this starts a compound block (`def ...:`, `if ...:`, `for ...:`), absorb its indented body.
		headerTrim := strings.TrimSpace(starlarkStripLineComment(lines[endIdx]))
		if strings.HasSuffix(headerTrim, ":") && (strings.HasPrefix(trimmed, "def ") ||
			strings.HasPrefix(trimmed, "if ") || strings.HasPrefix(trimmed, "for ")) {
			bodyEnd := endIdx
			k := endIdx + 1
			for k < len(lines) {
				lt := strings.TrimSpace(lines[k])
				if lt == "" {
					k++
					continue
				}
				if lines[k][0] == ' ' || lines[k][0] == '\t' {
					// Scan logical line in case body contains multiline calls/strings.
					subEnd, ok := scanLogicalStmt(k)
					if !ok {
						return nil, nil, nil, false, false
					}
					bodyEnd = subEnd
					k = subEnd + 1
					continue
				}
				// Check for elif / else at column 0 belonging to an `if` block.
				if strings.HasPrefix(trimmed, "if ") && (strings.HasPrefix(lt, "elif ") || strings.HasPrefix(lt, "else:") || strings.HasPrefix(lt, "else ")) {
					subEnd, ok := scanLogicalStmt(k)
					if !ok {
						return nil, nil, nil, false, false
					}
					bodyEnd = subEnd
					k = subEnd + 1
					continue
				}
				break
			}
			endIdx = bodyEnd
		}

		seenContent = true
		raw := strings.Join(lines[i:endIdx+1], "\n")
		stmts = append(stmts, starlarkTopStmt{
			raw:     raw,
			doc:     pending,
			hasPrev: hadBlank,
		})
		pending = nil
		hadBlank = false
		i = endIdx + 1
	}

	return leading, stmts, pending, hasFloating, true
}

func starlarkStripLineComment(line string) string {
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\'' || c == '"' {
			end, ok := starlarkScanString(line, i)
			if !ok {
				return line
			}
			i = end - 1
			continue
		}
		if c == '#' {
			return line[:i]
		}
	}
	return line
}

func starlarkIsIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !unicode.IsLetter(r) && r != '_' {
				return false
			}
		} else {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
				return false
			}
		}
	}
	return true
}

func starlarkParseCallHeader(raw string) (funcName string, openIdx int, closeIdx int, ok bool) {
	trimmed := strings.TrimSpace(raw)
	// Find identifier followed by '('
	i := 0
	for i < len(trimmed) && (unicode.IsLetter(rune(trimmed[i])) || unicode.IsDigit(rune(trimmed[i])) || trimmed[i] == '_' || trimmed[i] == '.') {
		i++
	}
	if i == 0 {
		return "", 0, 0, false
	}
	funcName = trimmed[:i]
	for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
		i++
	}
	if i >= len(trimmed) || trimmed[i] != '(' {
		return "", 0, 0, false
	}
	openIdx = i
	// Find matching ')'.
	depth := 0
	for j := openIdx; j < len(trimmed); j++ {
		c := trimmed[j]
		if c == '#' {
			for j < len(trimmed) && trimmed[j] != '\n' {
				j++
			}
			continue
		}
		if c == '\'' || c == '"' {
			end, ok := starlarkScanString(trimmed, j)
			if !ok {
				return "", 0, 0, false
			}
			j = end - 1
			continue
		}
		if c == '(' || c == '[' || c == '{' {
			depth++
		} else if c == ')' || c == ']' || c == '}' {
			depth--
			if depth == 0 {
				if c != ')' {
					return "", 0, 0, false
				}
				closeIdx = j
				// After closeIdx only whitespace / comment may remain.
				rest := strings.TrimSpace(starlarkStripLineComment(trimmed[closeIdx+1:]))
				if rest != "" {
					return "", 0, 0, false
				}
				return funcName, openIdx, closeIdx, true
			}
		}
	}
	return "", 0, 0, false
}

// starlarkSplitTopArgs splits comma-separated arguments inside a call's inner
// text (between '(' and ')'), preserving comments attached to each argument.
func starlarkSplitTopArgs(inner string) ([]starlarkRawArg, bool, bool) {
	var args []starlarkRawArg
	hasTrailingComma := false
	hasFloating := false

	i := 0
	n := len(inner)
	var pendingComments []string

	for i < n {
		// Skip whitespace and capture leading line comments.
		for i < n {
			if inner[i] == ' ' || inner[i] == '\t' || inner[i] == '\n' {
				i++
				continue
			}
			if inner[i] == '#' {
				start := i
				for i < n && inner[i] != '\n' {
					i++
				}
				pendingComments = append(pendingComments, strings.TrimSpace(inner[start:i]))
				continue
			}
			break
		}
		if i >= n {
			if len(pendingComments) > 0 {
				hasFloating = true
			}
			break
		}

		argStart := i
		depth := 0
		for i < n {
			c := inner[i]
			if c == '#' {
				for i < n && inner[i] != '\n' {
					i++
				}
				continue
			}
			if c == '\'' || c == '"' {
				end, ok := starlarkScanString(inner, i)
				if !ok {
					return nil, false, false
				}
				i = end
				continue
			}
			if c == '(' || c == '[' || c == '{' {
				depth++
			} else if c == ')' || c == ']' || c == '}' {
				depth--
				if depth < 0 {
					return nil, false, false
				}
			} else if c == ',' && depth == 0 {
				break
			}
			i++
		}
		argEnd := i
		hasComma := false
		if i < n && inner[i] == ',' {
			hasComma = true
			i++
		}
		// Check for inline comment on the same line after comma or arg.
		inlineComment := ""
		for i < n && (inner[i] == ' ' || inner[i] == '\t') {
			i++
		}
		if i < n && inner[i] == '#' {
			start := i
			for i < n && inner[i] != '\n' {
				i++
			}
			inlineComment = strings.TrimSpace(inner[start:i])
		}

		rawArg := strings.TrimSpace(inner[argStart:argEnd])
		if rawArg == "" {
			return nil, false, false
		}
		args = append(args, starlarkRawArg{
			raw:           rawArg,
			doc:           pendingComments,
			inlineComment: inlineComment,
		})
		pendingComments = nil
		hasTrailingComma = hasComma
	}

	return args, hasTrailingComma, !hasFloating
}

type starlarkRawArg struct {
	raw           string
	doc           []string
	inlineComment string
}

func starlarkSplitKwarg(raw string) (key string, val string, isKw bool) {
	// Find top-level `=` before any delimiter/string.
	i := 0
	for i < len(raw) && (unicode.IsLetter(rune(raw[i])) || unicode.IsDigit(rune(raw[i])) || raw[i] == '_') {
		i++
	}
	if i == 0 || !starlarkIsIdent(raw[:i]) {
		return "", raw, false
	}
	k := raw[:i]
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i < len(raw) && raw[i] == '=' && (i+1 >= len(raw) || raw[i+1] != '=') {
		return k, strings.TrimSpace(raw[i+1:]), true
	}
	return "", raw, false
}

func starlarkParseLoadCall(raw string, doc []string) (starlarkLoadCall, bool) {
	fn, openIdx, closeIdx, ok := starlarkParseCallHeader(raw)
	if !ok || fn != "load" {
		return starlarkLoadCall{}, false
	}
	inner := strings.TrimSpace(raw)[openIdx+1 : closeIdx]
	rawArgs, _, noFloat := starlarkSplitTopArgs(inner)
	if !noFloat || len(rawArgs) < 2 {
		return starlarkLoadCall{}, false
	}
	// Reject inner comments inside load(...) so we never drop them on merge.
	for _, ra := range rawArgs {
		if len(ra.doc) > 0 || ra.inlineComment != "" {
			return starlarkLoadCall{}, false
		}
	}
	mod, quote, ok := starlarkUnquoteString(rawArgs[0].raw)
	if !ok || mod == "" {
		return starlarkLoadCall{}, false
	}
	seenLocal := map[string]struct{}{}
	var syms []starlarkLoadSym
	for _, ra := range rawArgs[1:] {
		if k, v, isKw := starlarkSplitKwarg(ra.raw); isKw {
			remote, _, ok := starlarkUnquoteString(v)
			if !ok || remote == "" {
				return starlarkLoadCall{}, false
			}
			if _, dup := seenLocal[k]; dup {
				return starlarkLoadCall{}, false
			}
			seenLocal[k] = struct{}{}
			syms = append(syms, starlarkLoadSym{localName: k, remoteName: remote, isAlias: true})
		} else {
			sym, _, ok := starlarkUnquoteString(ra.raw)
			if !ok || sym == "" {
				return starlarkLoadCall{}, false
			}
			if _, dup := seenLocal[sym]; dup {
				return starlarkLoadCall{}, false
			}
			seenLocal[sym] = struct{}{}
			syms = append(syms, starlarkLoadSym{localName: sym, remoteName: sym, isAlias: false})
		}
	}
	return starlarkLoadCall{
		module:  mod,
		symbols: syms,
		quote:   quote,
		raw:     raw,
		doc:     doc,
	}, true
}

func starlarkParseRuleCall(raw string) (*starlarkRuleCall, bool) {
	trimmed := strings.TrimSpace(raw)
	fn, openIdx, closeIdx, ok := starlarkParseCallHeader(trimmed)
	if !ok {
		return nil, false
	}
	inner := trimmed[openIdx+1 : closeIdx]
	rawArgs, trailingComma, noFloat := starlarkSplitTopArgs(inner)
	if len(rawArgs) == 0 {
		return &starlarkRuleCall{ruleName: fn, canMergeArgs: false}, true
	}

	rc := &starlarkRuleCall{
		ruleName:      fn,
		multiline:     strings.Contains(inner, "\n"),
		trailingComma: trailingComma,
		canMergeArgs:  noFloat,
		indent:        "    ",
	}
	// Detect indentation of first arg line.
	if rc.multiline {
		for _, ln := range strings.Split(inner, "\n") {
			if strings.TrimSpace(ln) != "" {
				wsLen := len(ln) - len(strings.TrimLeft(ln, " \t"))
				if wsLen > 0 {
					rc.indent = ln[:wsLen]
				}
				break
			}
		}
	}

	seenKw := map[string]struct{}{}
	for _, ra := range rawArgs {
		k, v, isKw := starlarkSplitKwarg(ra.raw)
		if !isKw {
			rc.canMergeArgs = false
			continue
		}
		if _, dup := seenKw[k]; dup {
			rc.canMergeArgs = false
			continue
		}
		seenKw[k] = struct{}{}
		rc.kwargs = append(rc.kwargs, starlarkKwarg{
			name:          k,
			rawVal:        v,
			doc:           ra.doc,
			inlineComment: ra.inlineComment,
		})
		if k == "name" {
			if nameVal, _, ok := starlarkUnquoteString(v); ok && nameVal != "" {
				rc.targetName = nameVal
			}
		}
	}
	return rc, true
}

func parseStarlark(data []byte, allowDups bool) (*parsedStarlark, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	leading, stmts, trailing, hasFloating, ok := starlarkSplitTopLevel(s)
	if !ok {
		return nil, false
	}
	res := &parsedStarlark{
		leadingComments:  leading,
		trailingComments: trailing,
		targetCounts:     map[string]int{},
		defCounts:        map[string]int{},
		hasFloatingTop:   hasFloating,
		trailingNewline:  trailingNL || len(stmts) == 0,
	}

	seenKeys := map[string]struct{}{}
	seenNonLoad := false
	opaqueIdx := 0

	for idx, st := range stmts {
		trimmed := strings.TrimSpace(st.raw)

		// Module docstring as very first statement.
		if idx == 0 && len(res.loads) == 0 && !seenNonLoad && (strings.HasPrefix(trimmed, `"""`) || strings.HasPrefix(trimmed, `'''`)) {
			end, ok := starlarkScanString(trimmed, 0)
			if ok && strings.TrimSpace(trimmed[end:]) == "" && len(st.doc) == 0 {
				res.docstring = st.raw
				continue
			}
		}

		// Top-level load(...)
		if strings.HasPrefix(trimmed, "load(") || strings.HasPrefix(trimmed, "load (") {
			if seenNonLoad {
				res.hasScatteredLoad = true
			}
			lc, ok := starlarkParseLoadCall(st.raw, st.doc)
			if !ok {
				return nil, false
			}
			res.loads = append(res.loads, lc)
			continue
		}

		seenNonLoad = true

		// Top-level def name(...):
		if strings.HasPrefix(trimmed, "def ") {
			rest := strings.TrimSpace(trimmed[4:])
			paren := strings.IndexByte(rest, '(')
			if paren <= 0 {
				return nil, false
			}
			defName := strings.TrimSpace(rest[:paren])
			if !starlarkIsIdent(defName) {
				return nil, false
			}
			res.defCounts[defName]++
			k := "def:" + defName
			if !allowDups {
				if _, dup := seenKeys[k]; dup {
					return res, false
				}
			}
			seenKeys[k] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      k,
				kind:     "def",
				raw:      st.raw,
				comments: st.doc,
				hasBlank: st.hasPrev,
			})
			continue
		}

		// Top-level function/rule call
		if rc, ok := starlarkParseRuleCall(st.raw); ok {
			if rc.targetName != "" {
				res.targetCounts[rc.targetName]++
				k := "target:" + rc.targetName
				if !allowDups {
					if _, dup := seenKeys[k]; dup {
						return res, false
					}
				}
				seenKeys[k] = struct{}{}
				res.items = append(res.items, buildOrderedItem{
					key:      k,
					kind:     "target",
					raw:      st.raw,
					comments: st.doc,
					hasBlank: st.hasPrev,
					payload:  rc,
				})
				continue
			}
			// Singleton package/exports_files/licenses/workspace calls without name="..."
			k := "call:" + rc.ruleName
			if _, dup := seenKeys[k]; !dup {
				seenKeys[k] = struct{}{}
				res.items = append(res.items, buildOrderedItem{
					key:      k,
					kind:     "call",
					raw:      st.raw,
					comments: st.doc,
					hasBlank: st.hasPrev,
					payload:  rc,
				})
				continue
			}
		}

		// Top-level simple assignment: IDENT = expr
		if k, _, isKw := starlarkSplitKwarg(trimmed); isKw {
			key := "assign:" + k
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "assign",
				raw:      st.raw,
				comments: st.doc,
				hasBlank: st.hasPrev,
			})
			continue
		}

		// Opaque top-level statement (if/for/repeated unnamed call).
		key := fmt.Sprintf("opaque:%d", opaqueIdx)
		opaqueIdx++
		res.items = append(res.items, buildOrderedItem{
			key:      key,
			kind:     "opaque",
			raw:      st.raw,
			comments: st.doc,
			hasBlank: st.hasPrev,
			opaque:   true,
		})
	}

	return res, true
}

func starlarkMergeLoads(bLoads, oLoads, tLoads []starlarkLoadCall) ([]starlarkLoadCall, bool) {
	// Fast paths when raw loads match.
	loadsEqual := func(a, b []starlarkLoadCall) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i].raw != b[i].raw || !stringSlicesEqual(a[i].doc, b[i].doc) {
				return false
			}
		}
		return true
	}
	if loadsEqual(oLoads, tLoads) {
		return oLoads, true
	}
	if loadsEqual(bLoads, oLoads) {
		return tLoads, true
	}
	if loadsEqual(bLoads, tLoads) {
		return oLoads, true
	}

	// Build module -> (localName -> starlarkLoadSym) maps.
	type modEntry struct {
		module string
		quote  byte
		doc    []string
		syms   map[string]starlarkLoadSym
		order  []string
		raw    string
		sorted bool
	}
	buildMap := func(loads []starlarkLoadCall) (map[string]*modEntry, []string, bool) {
		m := map[string]*modEntry{}
		var order []string
		globalLocal := map[string]string{}
		for _, lc := range loads {
			me, exists := m[lc.module]
			if !exists {
				me = &modEntry{
					module: lc.module,
					quote:  lc.quote,
					doc:    lc.doc,
					syms:   map[string]starlarkLoadSym{},
					raw:    lc.raw,
				}
				m[lc.module] = me
				order = append(order, lc.module)
			} else if len(lc.doc) > 0 {
				// Multiple load() calls for the same module with doc comments: fail safe.
				return nil, nil, false
			}
			for _, sym := range lc.symbols {
				if prevMod, dup := globalLocal[sym.localName]; dup {
					// Duplicate local symbol binding in the same file.
					_ = prevMod
					return nil, nil, false
				}
				globalLocal[sym.localName] = lc.module
				me.syms[sym.localName] = sym
				me.order = append(me.order, sym.localName)
			}
		}
		for _, me := range m {
			me.sorted = sort.StringsAreSorted(me.order)
		}
		return m, order, true
	}

	bm, bOrder, ok := buildMap(bLoads)
	if !ok {
		return nil, false
	}
	om, oOrder, ok := buildMap(oLoads)
	if !ok {
		return nil, false
	}
	tm, tOrder, ok := buildMap(tLoads)
	if !ok {
		return nil, false
	}

	// Collect module order: theirs order + ours newly added modules.
	var modOrder []string
	seenMod := map[string]struct{}{}
	for _, mod := range tOrder {
		seenMod[mod] = struct{}{}
		modOrder = append(modOrder, mod)
	}
	for _, mod := range oOrder {
		if _, ok := seenMod[mod]; !ok {
			seenMod[mod] = struct{}{}
			modOrder = append(modOrder, mod)
		}
	}

	allModsSorted := len(bOrder) > 1 && sort.StringsAreSorted(bOrder) && sort.StringsAreSorted(oOrder) && sort.StringsAreSorted(tOrder)
	if allModsSorted {
		sort.Strings(modOrder)
	}

	globalLocal := map[string]string{}
	var result []starlarkLoadCall

	for _, mod := range modOrder {
		bme, inB := bm[mod]
		ome, inO := om[mod]
		tme, inT := tm[mod]

		var mergedSyms []starlarkLoadSym
		var doc []string
		var quote byte = '"'
		if tme != nil {
			quote = tme.quote
		} else if ome != nil {
			quote = ome.quote
		}

		// Merge doc comments for this module's load call.
		var bDoc, oDoc, tDoc []string
		if bme != nil {
			bDoc = bme.doc
		}
		if ome != nil {
			oDoc = ome.doc
		}
		if tme != nil {
			tDoc = tme.doc
		}
		doc, ok = mergeStringSlice3(bDoc, oDoc, tDoc)
		if !ok {
			return nil, false
		}

		// Collect union of local symbol names for this module.
		var symNames []string
		seenSym := map[string]struct{}{}
		if tme != nil {
			for _, ln := range tme.order {
				seenSym[ln] = struct{}{}
				symNames = append(symNames, ln)
			}
		}
		if ome != nil {
			for _, ln := range ome.order {
				if _, ok := seenSym[ln]; !ok {
					seenSym[ln] = struct{}{}
					symNames = append(symNames, ln)
				}
			}
		}

		for _, ln := range symNames {
			var bs, os, ts starlarkLoadSym
			var sInB, sInO, sInT bool
			if inB {
				bs, sInB = bme.syms[ln]
			}
			if inO {
				os, sInO = ome.syms[ln]
			}
			if inT {
				ts, sInT = tme.syms[ln]
			}

			var chosen starlarkLoadSym
			keep := false
			switch {
			case sInB && !sInO && !sInT:
				keep = false
			case sInB && !sInO && sInT:
				if bs != ts {
					return nil, false
				}
				keep = false
			case sInB && sInO && !sInT:
				if bs != os {
					return nil, false
				}
				keep = false
			case sInB && sInO && sInT:
				switch {
				case os == ts:
					chosen, keep = os, true
				case bs == os:
					chosen, keep = ts, true
				case bs == ts:
					chosen, keep = os, true
				default:
					return nil, false
				}
			case !sInB && sInO && sInT:
				if os != ts {
					return nil, false
				}
				chosen, keep = os, true
			case !sInB && sInO && !sInT:
				chosen, keep = os, true
			case !sInB && !sInO && sInT:
				chosen, keep = ts, true
			}

			if keep {
				if prevMod, dup := globalLocal[chosen.localName]; dup {
					_ = prevMod
					return nil, false
				}
				globalLocal[chosen.localName] = mod
				mergedSyms = append(mergedSyms, chosen)
			}
		}

		if len(mergedSyms) == 0 {
			continue
		}

		// Starlark requires positional arguments before keyword alias arguments.
		var posSyms, kwSyms []starlarkLoadSym
		for _, s := range mergedSyms {
			if s.isAlias {
				kwSyms = append(kwSyms, s)
			} else {
				posSyms = append(posSyms, s)
			}
		}
		sort.Slice(posSyms, func(i, j int) bool { return posSyms[i].remoteName < posSyms[j].remoteName })
		sort.Slice(kwSyms, func(i, j int) bool { return kwSyms[i].localName < kwSyms[j].localName })
		orderedSyms := append(posSyms, kwSyms...)

		// Format load(...) call.
		rendered := starlarkFormatLoadCall(mod, orderedSyms, quote)
		result = append(result, starlarkLoadCall{
			module:  mod,
			symbols: orderedSyms,
			quote:   quote,
			raw:     rendered,
			doc:     doc,
		})
	}

	return result, true
}

func starlarkFormatLoadCall(mod string, syms []starlarkLoadSym, quote byte) string {
	args := make([]string, 0, len(syms)+1)
	args = append(args, starlarkQuoteString(mod, quote))
	for _, s := range syms {
		if s.isAlias {
			args = append(args, s.localName+" = "+starlarkQuoteString(s.remoteName, quote))
		} else {
			args = append(args, starlarkQuoteString(s.remoteName, quote))
		}
	}
	single := "load(" + strings.Join(args, ", ") + ")"
	if len(single) <= 88 && len(syms) <= 4 {
		return single
	}
	var sb strings.Builder
	sb.WriteString("load(\n")
	for _, a := range args {
		sb.WriteString("    ")
		sb.WriteString(a)
		sb.WriteString(",\n")
	}
	sb.WriteString(")")
	return sb.String()
}

type starlarkStringList struct {
	items         []string
	quote         byte
	multiline     bool
	indent        string
	closingIndent string
	trailingComma bool
}

func starlarkParseStringList(raw string) (*starlarkStringList, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, false
	}
	inner := trimmed[1 : len(trimmed)-1]
	if strings.TrimSpace(inner) == "" {
		return &starlarkStringList{
			quote:     '"',
			multiline: strings.Contains(inner, "\n"),
			indent:    "        ",
		}, true
	}
	rawArgs, trailingComma, noFloat := starlarkSplitTopArgs(inner)
	if !noFloat {
		return nil, false
	}
	res := &starlarkStringList{
		quote:         '"',
		multiline:     strings.Contains(inner, "\n"),
		trailingComma: trailingComma,
		indent:        "        ",
		closingIndent: "    ",
	}
	if res.multiline {
		lines := strings.Split(inner, "\n")
		for _, ln := range lines {
			if strings.TrimSpace(ln) != "" {
				wsLen := len(ln) - len(strings.TrimLeft(ln, " \t"))
				res.indent = ln[:wsLen]
				break
			}
		}
		lastLine := lines[len(lines)-1]
		if strings.TrimSpace(lastLine) == "" {
			res.closingIndent = lastLine
		}
	}
	seen := map[string]struct{}{}
	for i, ra := range rawArgs {
		// Reject comments inside string list when both sides edited the list.
		if len(ra.doc) > 0 || ra.inlineComment != "" {
			return nil, false
		}
		val, q, ok := starlarkUnquoteString(ra.raw)
		if !ok {
			return nil, false
		}
		if i == 0 {
			res.quote = q
		}
		if _, dup := seen[val]; dup {
			return nil, false
		}
		seen[val] = struct{}{}
		res.items = append(res.items, val)
	}
	return res, true
}

func starlarkMergeStringList(bRaw, oRaw, tRaw string) (string, bool) {
	bl, ok := starlarkParseStringList(bRaw)
	if !ok {
		return "", false
	}
	ol, ok := starlarkParseStringList(oRaw)
	if !ok {
		return "", false
	}
	tl, ok := starlarkParseStringList(tRaw)
	if !ok {
		return "", false
	}

	bSet := make(map[string]struct{}, len(bl.items))
	for _, it := range bl.items {
		bSet[it] = struct{}{}
	}
	oSet := make(map[string]struct{}, len(ol.items))
	for _, it := range ol.items {
		oSet[it] = struct{}{}
	}
	tSet := make(map[string]struct{}, len(tl.items))
	for _, it := range tl.items {
		tSet[it] = struct{}{}
	}

	var merged []string
	seen := map[string]struct{}{}
	for _, it := range tl.items {
		_, inB := bSet[it]
		_, inO := oSet[it]
		if inB && !inO {
			// Deleted by ours.
			continue
		}
		seen[it] = struct{}{}
		merged = append(merged, it)
	}
	for _, it := range ol.items {
		if _, ok := seen[it]; ok {
			continue
		}
		if _, inB := bSet[it]; inB {
			// Deleted by theirs.
			continue
		}
		seen[it] = struct{}{}
		merged = append(merged, it)
	}

	if sort.StringsAreSorted(bl.items) && sort.StringsAreSorted(ol.items) && sort.StringsAreSorted(tl.items) {
		sort.Strings(merged)
	}

	quote := bl.quote
	if len(bl.items) == 0 && len(tl.items) > 0 {
		quote = tl.quote
	}
	multiline := bl.multiline || ol.multiline || tl.multiline
	if len(merged) == 0 {
		return "[]", true
	}
	if !multiline {
		parts := make([]string, len(merged))
		for i, it := range merged {
			parts[i] = starlarkQuoteString(it, quote)
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	}
	indent := tl.indent
	closingIndent := tl.closingIndent
	if !tl.multiline && ol.multiline {
		indent = ol.indent
		closingIndent = ol.closingIndent
	}
	if !tl.multiline && !ol.multiline && bl.multiline {
		indent = bl.indent
		closingIndent = bl.closingIndent
	}
	var sb strings.Builder
	sb.WriteString("[\n")
	for _, it := range merged {
		sb.WriteString(indent)
		sb.WriteString(starlarkQuoteString(it, quote))
		sb.WriteString(",\n")
	}
	sb.WriteString(closingIndent)
	sb.WriteByte(']')
	return sb.String(), true
}

func starlarkMergeRuleTarget(bItem, oItem, tItem buildOrderedItem) (buildOrderedItem, bool) {
	brc, bOK := bItem.payload.(*starlarkRuleCall)
	orc, oOK := oItem.payload.(*starlarkRuleCall)
	trc, tOK := tItem.payload.(*starlarkRuleCall)
	if !bOK || !oOK || !tOK || !brc.canMergeArgs || !orc.canMergeArgs || !trc.canMergeArgs {
		return buildOrderedItem{}, false
	}
	ruleName, ok := mergeString3(brc.ruleName, orc.ruleName, trc.ruleName)
	if !ok {
		return buildOrderedItem{}, false
	}
	comments, ok := mergeStringSlice3(bItem.comments, oItem.comments, tItem.comments)
	if !ok {
		return buildOrderedItem{}, false
	}

	bMap := make(map[string]starlarkKwarg, len(brc.kwargs))
	for _, kw := range brc.kwargs {
		bMap[kw.name] = kw
	}
	oMap := make(map[string]starlarkKwarg, len(orc.kwargs))
	for _, kw := range orc.kwargs {
		oMap[kw.name] = kw
	}
	tMap := make(map[string]starlarkKwarg, len(trc.kwargs))
	for _, kw := range trc.kwargs {
		tMap[kw.name] = kw
	}

	kwEqual := func(a, b starlarkKwarg) bool {
		return a.name == b.name && a.rawVal == b.rawVal && a.inlineComment == b.inlineComment && stringSlicesEqual(a.doc, b.doc)
	}

	var mergedKw []starlarkKwarg
	handled := map[string]struct{}{}
	for _, tkw := range trc.kwargs {
		k := tkw.name
		handled[k] = struct{}{}
		bkw, inB := bMap[k]
		okw, inO := oMap[k]

		switch {
		case inB && inO:
			switch {
			case kwEqual(okw, tkw):
				mergedKw = append(mergedKw, okw)
			case kwEqual(bkw, okw):
				mergedKw = append(mergedKw, tkw)
			case kwEqual(bkw, tkw):
				mergedKw = append(mergedKw, okw)
			default:
				// Both sides edited the same attribute: attempt pure string-list merge.
				kwDoc, ok := mergeStringSlice3(bkw.doc, okw.doc, tkw.doc)
				if !ok {
					return buildOrderedItem{}, false
				}
				kwInline, ok := mergeString3(bkw.inlineComment, okw.inlineComment, tkw.inlineComment)
				if !ok {
					return buildOrderedItem{}, false
				}
				mergedVal, ok := starlarkMergeStringList(bkw.rawVal, okw.rawVal, tkw.rawVal)
				if !ok {
					return buildOrderedItem{}, false
				}
				mergedKw = append(mergedKw, starlarkKwarg{
					name:          k,
					rawVal:        mergedVal,
					doc:           kwDoc,
					inlineComment: kwInline,
				})
			}
		case inB && !inO:
			if !kwEqual(bkw, tkw) {
				return buildOrderedItem{}, false
			}
		case !inB && !inO:
			mergedKw = append(mergedKw, tkw)
		case !inB && inO:
			if !kwEqual(okw, tkw) {
				return buildOrderedItem{}, false
			}
			mergedKw = append(mergedKw, okw)
		}
	}

	for _, okw := range orc.kwargs {
		k := okw.name
		if _, done := handled[k]; done {
			continue
		}
		bkw, inB := bMap[k]
		if inB {
			if !kwEqual(bkw, okw) {
				return buildOrderedItem{}, false
			}
			continue
		}
		mergedKw = append(mergedKw, okw)
	}

	indent := trc.indent
	if indent == "" {
		indent = "    "
	}
	var sb strings.Builder
	sb.WriteString(ruleName)
	sb.WriteString("(\n")
	for _, kw := range mergedKw {
		for _, c := range kw.doc {
			sb.WriteString(indent)
			sb.WriteString(c)
			sb.WriteByte('\n')
		}
		sb.WriteString(indent)
		sb.WriteString(kw.name)
		sb.WriteString(" = ")
		sb.WriteString(kw.rawVal)
		sb.WriteByte(',')
		if kw.inlineComment != "" {
			sb.WriteString("  ")
			sb.WriteString(kw.inlineComment)
		}
		sb.WriteByte('\n')
	}
	sb.WriteByte(')')

	return buildOrderedItem{
		key:      bItem.key,
		kind:     bItem.kind,
		raw:      sb.String(),
		comments: comments,
		hasBlank: bItem.hasBlank || tItem.hasBlank || oItem.hasBlank,
	}, true
}

func mergeStarlark(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseStarlark(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseStarlark(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseStarlark(theirs, false)
	if !ok {
		return nil, false
	}
	if b.hasFloatingTop || o.hasFloatingTop || t.hasFloatingTop {
		return nil, false
	}
	if b.hasScatteredLoad || o.hasScatteredLoad || t.hasScatteredLoad {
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
	docstr, ok := mergeString3(b.docstring, o.docstring, t.docstring)
	if !ok {
		return nil, false
	}
	mergedLoads, ok := starlarkMergeLoads(b.loads, o.loads, t.loads)
	if !ok {
		return nil, false
	}

	itemEqual := func(a, b buildOrderedItem) bool {
		return a.raw == b.raw && stringSlicesEqual(a.comments, b.comments)
	}
	mergeSame := func(bi, oi, ti buildOrderedItem) (buildOrderedItem, bool) {
		if itemEqual(oi, ti) {
			return oi, true
		}
		if itemEqual(bi, oi) {
			return ti, true
		}
		if itemEqual(bi, ti) {
			return oi, true
		}
		if bi.kind == "target" && oi.kind == "target" && ti.kind == "target" {
			return starlarkMergeRuleTarget(bi, oi, ti)
		}
		return buildOrderedItem{}, false
	}

	mergedItems, ok := buildMergeOrderedItems(b.items, o.items, t.items, mergeSame, itemEqual)
	if !ok {
		return nil, false
	}

	var buf bytes.Buffer
	wroteAny := false
	if len(leading) > 0 {
		for _, c := range leading {
			buf.WriteString(c)
			buf.WriteByte('\n')
		}
		wroteAny = true
	}
	if docstr != "" {
		if wroteAny {
			buf.WriteByte('\n')
		}
		buf.WriteString(docstr)
		buf.WriteByte('\n')
		wroteAny = true
	}
	if len(mergedLoads) > 0 {
		if wroteAny {
			buf.WriteByte('\n')
		}
		for _, lc := range mergedLoads {
			for _, c := range lc.doc {
				buf.WriteString(c)
				buf.WriteByte('\n')
			}
			buf.WriteString(lc.raw)
			buf.WriteByte('\n')
		}
		wroteAny = true
	}
	for i, it := range mergedItems {
		if wroteAny && (i == 0 || it.hasBlank || it.kind == "target" || it.kind == "def") {
			buf.WriteByte('\n')
		}
		for _, c := range it.comments {
			buf.WriteString(c)
			buf.WriteByte('\n')
		}
		buf.WriteString(it.raw)
		buf.WriteByte('\n')
		wroteAny = true
	}
	if len(trailing) > 0 {
		if wroteAny {
			buf.WriteByte('\n')
		}
		for _, c := range trailing {
			buf.WriteString(c)
			buf.WriteByte('\n')
		}
	}

	out := buf.Bytes()
	if !(b.trailingNewline || o.trailingNewline || t.trailingNewline) && len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	if _, ok := parseStarlark(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validateStarlarkMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, _, ok := buildNormalizeText(base)
	if !ok || !starlarkCheckSyntax(bStr) {
		return "", true
	}
	mStr, _, ok := buildNormalizeText(merged)
	if !ok || !starlarkCheckSyntax(mStr) {
		return "starlark: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseStarlark(base, true)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseStarlark(merged, true)
	if !mOK {
		_, oOK := parseStarlark(ours, true)
		_, tOK := parseStarlark(theirs, true)
		if oOK && tOK {
			return "starlark: merged output failed structural parse", false
		}
		return "", true
	}
	if dup, found := findNewDuplicate(bParsed.targetCounts, mParsed.targetCounts); found {
		return fmt.Sprintf("starlark: duplicate target name %q", dup), false
	}
	if dup, found := findNewDuplicate(bParsed.defCounts, mParsed.defCounts); found {
		return fmt.Sprintf("starlark: duplicate def %q", dup), false
	}
	return "", true
}

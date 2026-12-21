// TypeScript and JavaScript public export surface extractor for early-cutoff fingerprinting.
package codeintel

import (
	"sort"
	"strings"
)

func extractTSExportSurface(src []byte) (string, bool) {
	toks, ok := lexCLike(src, cLikeLexConfig{
		backtickStrings:    true,
		singleQuoteStrings: true,
		jsRegexLiterals:    true,
		keepNewlines:       true,
	})
	if !ok {
		return "", false
	}
	var exports []string
	localDecls := make(map[string]string)
	reexportedNames := make(map[string]bool)

	extractTSScope(toks, 0, len(toks), false, &exports, localDecls, reexportedNames)

	for name := range reexportedNames {
		if decl, exists := localDecls[name]; exists {
			exports = append(exports, "local "+name+": "+decl)
		}
	}
	sort.Strings(exports)
	return strings.Join(exports, "\n"), true
}

func extractTSScope(
	toks []ecToken,
	start, end int,
	ambient bool,
	exports *[]string,
	localDecls map[string]string,
	reexported map[string]bool,
) {
	i := start
	for i < end {
		i = nextNonNL(toks, i)
		if i >= end {
			break
		}
		// Skip stray semicolons.
		if toks[i].kind == tokPunct && toks[i].val == ";" {
			i++
			continue
		}
		// Collect decorators `@...`
		decStart := i
		for i < end && toks[i].kind == tokPunct && toks[i].val == "@" {
			i++
			for i < end && (toks[i].kind == tokIdent || (toks[i].kind == tokPunct && toks[i].val == ".")) {
				i++
			}
			if i < end && toks[i].kind == tokPunct && toks[i].val == "(" {
				i = skipBalancedBlock(toks, i, "(", ")")
			}
			i = nextNonNL(toks, i)
		}
		if i >= end {
			break
		}

		isExport := ambient
		isDeclare := ambient
		if toks[i].kind == tokIdent && toks[i].val == "export" {
			isExport = true
			i = nextNonNL(toks, i+1)
			if i < end && toks[i].kind == tokIdent && toks[i].val == "declare" {
				isDeclare = true
				i = nextNonNL(toks, i+1)
			}
		} else if toks[i].kind == tokIdent && toks[i].val == "declare" {
			isExport = true
			isDeclare = true
			i = nextNonNL(toks, i+1)
		}

		if i >= end {
			break
		}
		decs := formatTokens(toks[decStart:i])
		if isExport {
			stmt, nextIdx := parseTSExportedDecl(toks, i, end, isDeclare, decs, reexported)
			if stmt != "" {
				*exports = append(*exports, stmt)
			}
			if nextIdx <= i {
				nextIdx = i + 1
			}
			i = nextIdx
			continue
		}

		// Record non-exported top-level declarations in case a later `export { name }`
		// or `export default name` exposes them.
		name, surface, nextIdx := parseTSLocalDecl(toks, i, end)
		if name != "" && surface != "" && localDecls != nil {
			localDecls[name] = surface
		}
		if nextIdx <= i {
			nextIdx = skipTSStatement(toks, i, end)
		}
		i = nextIdx
	}
}

func parseTSExportedDecl(
	toks []ecToken,
	i, end int,
	isDeclare bool,
	prefix string,
	reexported map[string]bool,
) (string, int) {
	if i >= end {
		return "", end
	}
	tok := toks[i]

	// `export * [as ns] from "..."`
	if tok.kind == tokPunct && tok.val == "*" {
		j := skipTSStatement(toks, i, end)
		return strings.TrimSpace(prefix + " " + formatTokens(toks[i:j])), j
	}
	// `export { a, b as c } [from "..."]` or `export type { ... } [from "..."]`
	if (tok.kind == tokPunct && tok.val == "{") ||
		(tok.kind == tokIdent && tok.val == "type" && nextNonNL(toks, i+1) < end && toks[nextNonNL(toks, i+1)].val == "{") {
		j := skipTSStatement(toks, i, end)
		hasFrom := false
		for k := i; k < j; k++ {
			if toks[k].kind == tokIdent && toks[k].val == "from" {
				hasFrom = true
				break
			}
		}
		if !hasFrom && reexported != nil {
			// Record local identifiers referenced in `export { a, b as c }`.
			braceIdx := i
			for braceIdx < j && toks[braceIdx].val != "{" {
				braceIdx++
			}
			for k := braceIdx + 1; k < j && toks[k].val != "}"; k++ {
				if toks[k].kind == tokIdent && toks[k].val != "type" && toks[k].val != "as" {
					prev := k - 1
					if prev >= braceIdx && toks[prev].val == "as" {
						continue
					}
					reexported[toks[k].val] = true
				}
			}
		}
		return strings.TrimSpace(prefix + " " + formatTokens(toks[i:j])), j
	}
	// `export default ...`
	if tok.kind == tokIdent && tok.val == "default" {
		next := nextNonNL(toks, i+1)
		if next < end && toks[next].kind == tokIdent {
			switch toks[next].val {
			case "async", "function":
				sig, nextIdx := parseTSFunction(toks, next, end)
				return "export default " + sig, nextIdx
			case "abstract", "class":
				cls, nextIdx := parseTSClass(toks, next, end)
				return "export default " + cls, nextIdx
			}
		}
		j := skipTSStatement(toks, next, end)
		// If `export default Foo;`, record Foo so its local signature is hashed too.
		bodyToks := nonNLTokens(toks[next:j])
		if len(bodyToks) == 1 && bodyToks[0].kind == tokIdent && reexported != nil {
			reexported[bodyToks[0].val] = true
		} else if len(bodyToks) == 2 && bodyToks[0].kind == tokIdent && bodyToks[1].val == ";" && reexported != nil {
			reexported[bodyToks[0].val] = true
		}
		return "export default " + formatTokens(toks[next:j]), j
	}

	// Handle `export namespace/module/global ... { ... }`
	if tok.kind == tokIdent && (tok.val == "namespace" || tok.val == "module" || tok.val == "global") {
		braceIdx := findTopLevelBrace(toks, i, end)
		if braceIdx < 0 {
			j := skipTSStatement(toks, i, end)
			return strings.TrimSpace(prefix + " " + formatTokens(toks[i:j])), j
		}
		closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
		var inner []string
		extractTSScope(toks, braceIdx+1, closeIdx-1, isDeclare, &inner, nil, nil)
		sort.Strings(inner)
		hdr := strings.TrimSpace(prefix + " " + formatTokens(toks[i:braceIdx]))
		return hdr + " { " + strings.Join(inner, " ; ") + " }", closeIdx
	}

	// `export type Foo = ...`, `export interface Foo { ... }`, `export [const] enum Foo { ... }`
	if tok.kind == tokIdent {
		switch tok.val {
		case "type", "interface", "enum":
			j := skipTSStatement(toks, i, end)
			return strings.TrimSpace(prefix + " " + formatTokens(toks[i:j])), j
		case "const":
			n2 := nextNonNL(toks, i+1)
			if n2 < end && toks[n2].kind == tokIdent && toks[n2].val == "enum" {
				j := skipTSStatement(toks, i, end)
				return strings.TrimSpace(prefix + " " + formatTokens(toks[i:j])), j
			}
			valSurface, nextIdx := parseTSVarDecl(toks, i, end)
			return strings.TrimSpace(prefix + " " + valSurface), nextIdx
		case "let", "var":
			valSurface, nextIdx := parseTSVarDecl(toks, i, end)
			return strings.TrimSpace(prefix + " " + valSurface), nextIdx
		case "async", "function":
			sig, nextIdx := parseTSFunction(toks, i, end)
			return strings.TrimSpace(prefix + " " + sig), nextIdx
		case "abstract", "class":
			cls, nextIdx := parseTSClass(toks, i, end)
			return strings.TrimSpace(prefix + " " + cls), nextIdx
		}
	}

	j := skipTSStatement(toks, i, end)
	return strings.TrimSpace(prefix + " " + formatTokens(toks[i:j])), j
}

func parseTSLocalDecl(toks []ecToken, i, end int) (string, string, int) {
	if i >= end || toks[i].kind != tokIdent {
		return "", "", i
	}
	switch toks[i].val {
	case "import":
		j := skipTSStatement(toks, i, end)
		return "", "", j
	case "async", "function":
		sig, nextIdx := parseTSFunction(toks, i, end)
		name := findIdentAfterKeyword(toks, i, nextIdx, "function")
		return name, sig, nextIdx
	case "abstract", "class":
		cls, nextIdx := parseTSClass(toks, i, end)
		name := findIdentAfterKeyword(toks, i, nextIdx, "class")
		return name, cls, nextIdx
	case "interface", "type", "enum":
		j := skipTSStatement(toks, i, end)
		name := findIdentAfterKeyword(toks, i, j, toks[i].val)
		return name, formatTokens(toks[i:j]), j
	case "const", "let", "var":
		valSurface, nextIdx := parseTSVarDecl(toks, i, end)
		n2 := nextNonNL(toks, i+1)
		name := ""
		if n2 < end && toks[n2].kind == tokIdent {
			name = toks[n2].val
		}
		return name, valSurface, nextIdx
	}
	return "", "", i
}

func findIdentAfterKeyword(toks []ecToken, start, end int, kw string) string {
	for i := start; i < end; i++ {
		if toks[i].kind == tokIdent && toks[i].val == kw {
			j := nextNonNL(toks, i+1)
			if j < end && toks[j].kind == tokPunct && toks[j].val == "*" {
				j = nextNonNL(toks, j+1)
			}
			if j < end && toks[j].kind == tokIdent {
				return toks[j].val
			}
		}
	}
	return ""
}

func parseTSFunction(toks []ecToken, start, end int) (string, int) {
	// Advance past parameter list `(...)` before searching for body `{`.
	i := start
	seenParams := false
	paren, brack, angle := 0, 0, 0
	for i < end {
		t := toks[i]
		if t.kind == tokNewline && seenParams && paren == 0 && brack == 0 && angle == 0 {
			nxt := nextNonNL(toks, i+1)
			if nxt < end && toks[nxt].val == "{" {
				return formatTokens(toks[start:i]), skipBalancedBlock(toks, nxt, "{", "}")
			}
			if nxt < end && toks[nxt].val != ":" && toks[nxt].val != "|" && toks[nxt].val != "&" {
				return formatTokens(toks[start:i]), i + 1
			}
		}
		if t.kind == tokPunct {
			switch t.val {
			case "(":
				paren++
			case ")":
				if paren > 0 {
					paren--
					if paren == 0 {
						seenParams = true
					}
				}
			case "[":
				brack++
			case "]":
				if brack > 0 {
					brack--
				}
			case "<":
				if !seenParams {
					angle++
				}
			case ">":
				if angle > 0 {
					angle--
				}
			case "{":
				if seenParams && paren == 0 && brack == 0 && angle == 0 {
					// Distinguish inline return type `{ a: number }` right after `:` vs function body `{`.
					prev := prevNonNL(toks, i-1)
					if prev >= start && (toks[prev].val == ":" || toks[prev].val == "|" || toks[prev].val == "&") {
						i = skipBalancedBlock(toks, i, "{", "}")
						continue
					}
					return formatTokens(toks[start:i]), skipBalancedBlock(toks, i, "{", "}")
				}
				i = skipBalancedBlock(toks, i, "{", "}")
				continue
			case ";":
				if paren == 0 && brack == 0 && angle == 0 {
					return formatTokens(toks[start:i]), i + 1
				}
			}
		}
		i++
	}
	return formatTokens(toks[start:end]), end
}

func parseTSClass(toks []ecToken, start, end int) (string, int) {
	braceIdx := findTopLevelBrace(toks, start, end)
	if braceIdx < 0 {
		j := skipTSStatement(toks, start, end)
		return formatTokens(toks[start:j]), j
	}
	closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
	header := formatTokens(toks[start:braceIdx])

	var members []string
	i := braceIdx + 1
	bodyEnd := closeIdx - 1
	for i < bodyEnd {
		i = nextNonNL(toks, i)
		if i >= bodyEnd {
			break
		}
		if toks[i].kind == tokPunct && toks[i].val == ";" {
			i++
			continue
		}
		memStart := i
		// Skip decorators on member.
		for i < bodyEnd && toks[i].kind == tokPunct && toks[i].val == "@" {
			i++
			for i < bodyEnd && (toks[i].kind == tokIdent || toks[i].val == ".") {
				i++
			}
			if i < bodyEnd && toks[i].val == "(" {
				i = skipBalancedBlock(toks, i, "(", ")")
			}
			i = nextNonNL(toks, i)
		}
		isPrivate := false
		// Scan member modifiers.
		for i < bodyEnd && toks[i].kind == tokIdent {
			switch toks[i].val {
			case "private":
				isPrivate = true
				i = nextNonNL(toks, i+1)
				continue
			case "public", "protected", "readonly", "static", "abstract", "override", "declare", "async", "accessor":
				if toks[i].val == "static" {
					nxt := nextNonNL(toks, i+1)
					if nxt < bodyEnd && toks[nxt].val == "{" {
						// Static initialization block `static { ... }` is implementation only.
						isPrivate = true
					}
				}
				i = nextNonNL(toks, i+1)
				continue
			}
			break
		}
		// `#privateField` / `#privateMethod`
		if i < bodyEnd && toks[i].kind == tokPunct && toks[i].val == "#" {
			isPrivate = true
		}

		// Find end of member (method body `{...}` or field `;`/newline).
		sig, nextIdx := parseTSClassMember(toks, memStart, bodyEnd)
		if !isPrivate && sig != "" {
			members = append(members, sig)
		}
		if nextIdx <= memStart {
			nextIdx = memStart + 1
		}
		i = nextIdx
	}
	sort.Strings(members)
	return header + " { " + strings.Join(members, " ; ") + " }", closeIdx
}

func parseTSClassMember(toks []ecToken, start, end int) (string, int) {
	i := start
	paren, brack, angle := 0, 0, 0
	colonIdx := -1
	eqIdx := -1
	seenMethodParen := false
	for i < end {
		t := toks[i]
		if t.kind == tokNewline && paren == 0 && brack == 0 && angle == 0 {
			nxt := nextNonNL(toks, i+1)
			if nxt < end && toks[nxt].val == "{" && seenMethodParen {
				return formatTokens(toks[start:i]), skipBalancedBlock(toks, nxt, "{", "}")
			}
			if nxt >= end || (toks[nxt].val != ":" && toks[nxt].val != "=" && toks[nxt].val != "|" && toks[nxt].val != "&") {
				return trimTSFieldInit(toks[start:i], colonIdx-start, eqIdx-start), i + 1
			}
		}
		if t.kind == tokPunct {
			switch t.val {
			case "(":
				if paren == 0 && brack == 0 && eqIdx < 0 && colonIdx < 0 {
					seenMethodParen = true
				}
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
				if paren == 0 && brack == 0 && eqIdx < 0 {
					angle++
				}
			case ">":
				if angle > 0 {
					angle--
				}
			case ":":
				if paren == 0 && brack == 0 && angle == 0 && eqIdx < 0 && !seenMethodParen && colonIdx < 0 {
					colonIdx = i
				}
			case "=":
				if paren == 0 && brack == 0 && angle == 0 && eqIdx < 0 {
					eqIdx = i
				}
			case "{":
				if paren == 0 && brack == 0 && angle == 0 {
					prev := prevNonNL(toks, i-1)
					if prev >= start && (toks[prev].val == ":" || toks[prev].val == "=" || toks[prev].val == "|" || toks[prev].val == "&" || toks[prev].val == "=>") {
						i = skipBalancedBlock(toks, i, "{", "}")
						continue
					}
					return formatTokens(toks[start:i]), skipBalancedBlock(toks, i, "{", "}")
				}
				i = skipBalancedBlock(toks, i, "{", "}")
				continue
			case ";":
				if paren == 0 && brack == 0 && angle == 0 {
					return trimTSFieldInit(toks[start:i], colonIdx-start, eqIdx-start), i + 1
				}
			}
		}
		i++
	}
	return trimTSFieldInit(toks[start:end], colonIdx-start, eqIdx-start), end
}

func trimTSFieldInit(stmt []ecToken, colonRel, eqRel int) string {
	if colonRel >= 0 && eqRel > colonRel && !hasAsConst(stmt[eqRel:]) {
		return formatTokens(stmt[:eqRel])
	}
	return formatTokens(stmt)
}

func parseTSVarDecl(toks []ecToken, start, end int) (string, int) {
	j := skipTSStatement(toks, start, end)
	stmt := toks[start:j]
	// Strip trailing semicolon token for consistency.
	for len(stmt) > 0 && (stmt[len(stmt)-1].kind == tokNewline || (stmt[len(stmt)-1].kind == tokPunct && stmt[len(stmt)-1].val == ";")) {
		stmt = stmt[:len(stmt)-1]
	}

	// Single simple binding: `const/let/var ident : Type = expr` (no `as const`, no comma bindings).
	paren, brack, brace, angle := 0, 0, 0, 0
	colonIdx := -1
	eqIdx := -1
	multiBinding := false
	for k := 1; k < len(stmt); k++ {
		t := stmt[k]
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
				}
			case "<":
				if eqIdx < 0 {
					angle++
				}
			case ">":
				if angle > 0 {
					angle--
				}
			case ",":
				if paren == 0 && brack == 0 && brace == 0 && angle == 0 {
					multiBinding = true
				}
			case ":":
				if paren == 0 && brack == 0 && brace == 0 && angle == 0 && eqIdx < 0 && colonIdx < 0 {
					colonIdx = k
				}
			case "=":
				if paren == 0 && brack == 0 && brace == 0 && angle == 0 && eqIdx < 0 {
					eqIdx = k
				}
			}
		}
	}
	if !multiBinding && colonIdx > 0 && eqIdx > colonIdx && !hasAsConst(stmt[eqIdx:]) {
		return formatTokens(stmt[:eqIdx]), j
	}
	return formatTokens(stmt), j
}

func hasAsConst(toks []ecToken) bool {
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].kind == tokIdent && toks[i].val == "as" {
			nxt := nextNonNL(toks, i+1)
			if nxt < len(toks) && toks[nxt].kind == tokIdent && toks[nxt].val == "const" {
				return true
			}
		}
	}
	return false
}

func skipTSStatement(toks []ecToken, start, end int) int {
	i := start
	paren, brack, brace := 0, 0, 0
	for i < end {
		t := toks[i]
		if t.kind == tokNewline && paren == 0 && brack == 0 && brace == 0 {
			prev := prevNonNL(toks, i-1)
			nxt := nextNonNL(toks, i+1)
			if !tsLineContinues(toks, start, prev, nxt, end) {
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
						// Check for trailing `from "..."` after `export { ... }` or `as const` or `;`.
						nxt := nextNonNL(toks, i+1)
						if nxt < end && toks[nxt].kind == tokIdent && (toks[nxt].val == "from" || toks[nxt].val == "as") {
							i++
							continue
						}
						if nxt < end && toks[nxt].val == ";" {
							return nxt + 1
						}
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
	return end
}

func tsLineContinues(toks []ecToken, start, prev, nxt, end int) bool {
	if prev >= start {
		switch toks[prev].val {
		case "=", ":", ",", "|", "&", "=>", "+", "-", "*", "/", "?", ".", "extends", "implements", "from", "export", "default", "as":
			return true
		}
	}
	if nxt < end {
		switch toks[nxt].val {
		case "|", "&", "?", ":", "extends", "implements", "from", "{":
			return true
		}
	}
	return false
}

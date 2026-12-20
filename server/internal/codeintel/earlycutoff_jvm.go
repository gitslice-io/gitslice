// Kotlin and Java public export surface extractors for early-cutoff fingerprinting.
package codeintel

import (
	"sort"
	"strings"
)

// --- Kotlin Public API Surface Extractor ---

func extractKotlinExportSurface(src []byte) (string, bool) {
	toks, ok := lexCLike(src, cLikeLexConfig{
		nestedBlockComments: true,
		backtickStrings:     true,
		tripleQuoteStrings:  true,
		keepNewlines:        true,
	})
	if !ok {
		return "", false
	}
	var decls []string
	pkg := extractKotlinScope(toks, 0, len(toks), false, &decls)
	sort.Strings(decls)
	if pkg != "" {
		return pkg + "\n" + strings.Join(decls, "\n"), true
	}
	return strings.Join(decls, "\n"), true
}

func extractKotlinScope(toks []ecToken, start, end int, inEnum bool, out *[]string) string {
	pkg := ""
	i := start

	// For enum class bodies, keep enum constants up to `;` (or end of body).
	if inEnum {
		enumStart := i
		paren := 0
		for i < end {
			if toks[i].kind == tokPunct {
				switch toks[i].val {
				case "(":
					paren++
				case ")":
					if paren > 0 {
						paren--
					}
				case "{":
					if paren == 0 {
						// Strip anonymous enum constant body `{ ... }`.
						*out = append(*out, "enum_const "+formatTokens(toks[enumStart:i]))
						i = skipBalancedBlock(toks, i, "{", "}")
						enumStart = i
						continue
					}
				case ";":
					if paren == 0 {
						if s := formatTokens(toks[enumStart:i]); s != "" {
							*out = append(*out, "enum_const "+s)
						}
						i++
						goto membersLoop
					}
				}
			}
			i++
		}
		if s := formatTokens(toks[enumStart:end]); s != "" {
			*out = append(*out, "enum_const "+s)
		}
		return ""
	}

membersLoop:
	for i < end {
		i = nextNonNL(toks, i)
		if i >= end {
			break
		}
		if toks[i].kind == tokPunct && toks[i].val == ";" {
			i++
			continue
		}
		if toks[i].kind == tokIdent && toks[i].val == "package" {
			j := skipCLikeStatement(toks, i, true)
			pkg = formatTokens(toks[i:j])
			i = j
			continue
		}
		if toks[i].kind == tokIdent && toks[i].val == "import" {
			i = skipCLikeStatement(toks, i, true)
			continue
		}
		if toks[i].kind == tokIdent && toks[i].val == "init" {
			nxt := nextNonNL(toks, i+1)
			if nxt < end && toks[nxt].val == "{" {
				i = skipBalancedBlock(toks, nxt, "{", "}")
				continue
			}
		}

		declStart := i
		isPrivate := false
		isConst := false
		isEnum := false
		// Scan annotations and modifiers.
		for i < end {
			if toks[i].kind == tokPunct && toks[i].val == "@" {
				i++
				for i < end && (toks[i].kind == tokIdent || toks[i].val == "." || toks[i].val == ":") {
					i++
				}
				if i < end && toks[i].val == "(" {
					i = skipBalancedBlock(toks, i, "(", ")")
				}
				i = nextNonNL(toks, i)
				continue
			}
			if toks[i].kind == tokIdent && isKotlinModifier(toks[i].val) {
				if toks[i].val == "private" {
					isPrivate = true
				}
				if toks[i].val == "const" {
					isConst = true
				}
				if toks[i].val == "enum" {
					isEnum = true
				}
				i = nextNonNL(toks, i+1)
				continue
			}
			break
		}
		if i >= end {
			break
		}

		kw := ""
		if toks[i].kind == tokIdent {
			kw = toks[i].val
		}
		switch kw {
		case "class", "interface", "object":
			braceIdx := findKotlinBodyBrace(toks, i, end)
			if braceIdx < 0 {
				j := skipCLikeStatement(toks, i, true)
				if !isPrivate {
					*out = append(*out, formatTokens(toks[declStart:j]))
				}
				i = j
				continue
			}
			closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
			if !isPrivate {
				var inner []string
				extractKotlinScope(toks, braceIdx+1, closeIdx-1, isEnum, &inner)
				sort.Strings(inner)
				hdr := formatTokens(toks[declStart:braceIdx])
				*out = append(*out, hdr+" { "+strings.Join(inner, " ; ")+" }")
			}
			i = closeIdx

		case "typealias":
			j := skipCLikeStatement(toks, i, true)
			if !isPrivate {
				*out = append(*out, formatTokens(toks[declStart:j]))
			}
			i = j

		case "fun", "constructor":
			sig, nextIdx := parseKotlinFun(toks, declStart, i, end)
			if !isPrivate && sig != "" {
				*out = append(*out, sig)
			}
			i = nextIdx

		case "val", "var":
			prop, nextIdx := parseKotlinProp(toks, declStart, i, end, isConst)
			if !isPrivate && prop != "" {
				*out = append(*out, prop)
			}
			i = nextIdx

		default:
			i = skipCLikeStatement(toks, i, true)
		}
	}
	return pkg
}

func isKotlinModifier(w string) bool {
	switch w {
	case "public", "private", "protected", "internal",
		"open", "final", "abstract", "sealed", "data", "enum", "annotation", "value", "inline",
		"inner", "companion", "override", "lateinit", "const", "suspend", "tailrec",
		"operator", "infix", "external", "expect", "actual", "noinline", "crossinline", "reified":
		return true
	}
	return false
}

func findKotlinBodyBrace(toks []ecToken, start, end int) int {
	paren, brack, angle := 0, 0, 0
	for i := start; i < end; i++ {
		t := toks[i]
		if t.kind == tokNewline && paren == 0 && brack == 0 && angle == 0 {
			nxt := nextNonNL(toks, i+1)
			if nxt < end && toks[nxt].val == "{" {
				return nxt
			}
			if nxt < end && toks[nxt].val != ":" && toks[nxt].val != "," && toks[nxt].val != "where" {
				return -1
			}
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

func parseKotlinFun(toks []ecToken, declStart, kwIdx, end int) (string, int) {
	i := kwIdx + 1
	seenParams := false
	hasReturnType := false
	paren, brack, angle := 0, 0, 0
	for i < end {
		t := toks[i]
		if t.kind == tokNewline && seenParams && paren == 0 && brack == 0 && angle == 0 {
			nxt := nextNonNL(toks, i+1)
			if nxt < end && toks[nxt].val == "{" {
				return formatTokens(toks[declStart:i]), skipBalancedBlock(toks, nxt, "{", "}")
			}
			if nxt >= end || (toks[nxt].val != ":" && toks[nxt].val != "=" && toks[nxt].val != "where") {
				return formatTokens(toks[declStart:i]), i + 1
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
			case ":":
				if seenParams && paren == 0 && brack == 0 && angle == 0 {
					hasReturnType = true
				}
			case "{":
				if seenParams && paren == 0 && brack == 0 && angle == 0 {
					return formatTokens(toks[declStart:i]), skipBalancedBlock(toks, i, "{", "}")
				}
				i = skipBalancedBlock(toks, i, "{", "}")
				continue
			case "=":
				if seenParams && paren == 0 && brack == 0 && angle == 0 {
					stmtEnd := skipCLikeStatement(toks, i+1, true)
					if hasReturnType {
						// Explicit return type: expression body does not affect public API.
						return formatTokens(toks[declStart:i]), stmtEnd
					}
					// Inferred return type: keep normalized expression body (fail-closed).
					return formatTokens(toks[declStart:stmtEnd]), stmtEnd
				}
			case ";":
				if paren == 0 && brack == 0 && angle == 0 {
					return formatTokens(toks[declStart:i]), i + 1
				}
			}
		}
		i++
	}
	return formatTokens(toks[declStart:end]), end
}

func parseKotlinProp(toks []ecToken, declStart, kwIdx, end int, isConst bool) (string, int) {
	i := kwIdx + 1
	colonIdx := -1
	eqOrByIdx := -1
	paren, brack, angle := 0, 0, 0
	for i < end {
		t := toks[i]
		if t.kind == tokNewline && paren == 0 && brack == 0 && angle == 0 {
			break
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
			case "<":
				angle++
			case ">":
				if angle > 0 {
					angle--
				}
			case ":":
				if paren == 0 && brack == 0 && angle == 0 && eqOrByIdx < 0 && colonIdx < 0 {
					colonIdx = i
				}
			case "=":
				if paren == 0 && brack == 0 && angle == 0 && eqOrByIdx < 0 {
					eqOrByIdx = i
				}
			case "{":
				i = skipBalancedBlock(toks, i, "{", "}")
				continue
			case ";":
				if paren == 0 && brack == 0 && angle == 0 {
					i++
					goto doneLine
				}
			}
		} else if t.kind == tokIdent && t.val == "by" && paren == 0 && brack == 0 && angle == 0 && eqOrByIdx < 0 {
			eqOrByIdx = i
		}
		i++
	}
doneLine:
	lineEnd := i
	// Skip optional custom `get()` / `set(...)` accessors on following lines.
	j := nextNonNL(toks, lineEnd)
	for j < end {
		k := j
		for k < end && toks[k].kind == tokIdent && isKotlinModifier(toks[k].val) {
			k = nextNonNL(toks, k+1)
		}
		if k < end && toks[k].kind == tokIdent && (toks[k].val == "get" || toks[k].val == "set") {
			nxt := nextNonNL(toks, k+1)
			if nxt < end && toks[nxt].val == "(" {
				afterP := skipBalancedBlock(toks, nxt, "(", ")")
				afterP = nextNonNL(toks, afterP)
				if afterP < end && toks[afterP].val == "{" {
					j = nextNonNL(toks, skipBalancedBlock(toks, afterP, "{", "}"))
					continue
				}
				if afterP < end && toks[afterP].val == "=" {
					j = nextNonNL(toks, skipCLikeStatement(toks, afterP+1, true))
					continue
				}
				j = nextNonNL(toks, afterP)
				continue
			}
		}
		break
	}
	if !isConst && colonIdx > 0 && eqOrByIdx > colonIdx {
		return formatTokens(toks[declStart:eqOrByIdx]), j
	}
	return formatTokens(toks[declStart:lineEnd]), j
}

// --- Java Public API Surface Extractor ---

func extractJavaExportSurface(src []byte) (string, bool) {
	toks, ok := lexCLike(src, cLikeLexConfig{
		tripleQuoteStrings: true,
		keepNewlines:       false,
	})
	if !ok {
		return "", false
	}
	var decls []string
	pkg := extractJavaScope(toks, 0, len(toks), false, &decls)
	sort.Strings(decls)
	if pkg != "" {
		return pkg + "\n" + strings.Join(decls, "\n"), true
	}
	return strings.Join(decls, "\n"), true
}

func extractJavaScope(toks []ecToken, start, end int, inEnum bool, out *[]string) string {
	pkg := ""
	i := start

	if inEnum {
		enumStart := i
		paren := 0
		for i < end {
			if toks[i].kind == tokPunct {
				switch toks[i].val {
				case "(":
					paren++
				case ")":
					if paren > 0 {
						paren--
					}
				case "{":
					if paren == 0 {
						*out = append(*out, "enum_const "+formatTokens(toks[enumStart:i]))
						i = skipBalancedBlock(toks, i, "{", "}")
						enumStart = i
						continue
					}
				case ";":
					if paren == 0 {
						if s := formatTokens(toks[enumStart:i]); s != "" {
							*out = append(*out, "enum_const "+s)
						}
						i++
						goto javaMembers
					}
				}
			}
			i++
		}
		if s := formatTokens(toks[enumStart:end]); s != "" {
			*out = append(*out, "enum_const "+s)
		}
		return ""
	}

javaMembers:
	for i < end {
		if toks[i].kind == tokPunct && toks[i].val == ";" {
			i++
			continue
		}
		if toks[i].kind == tokPunct && toks[i].val == "{" {
			// Instance initializer block `{ ... }` -> implementation only.
			i = skipBalancedBlock(toks, i, "{", "}")
			continue
		}
		if toks[i].kind == tokIdent && toks[i].val == "package" {
			j := skipCLikeStatement(toks, i, false)
			pkg = formatTokens(toks[i:j])
			i = j
			continue
		}
		if toks[i].kind == tokIdent && toks[i].val == "import" {
			i = skipCLikeStatement(toks, i, false)
			continue
		}
		// Static initializer block `static { ... }`.
		if toks[i].kind == tokIdent && toks[i].val == "static" && i+1 < end && toks[i+1].val == "{" {
			i = skipBalancedBlock(toks, i+1, "{", "}")
			continue
		}

		declStart := i
		isPrivate := false
		isStatic := false
		isFinal := false
		for i < end {
			if toks[i].kind == tokPunct && toks[i].val == "@" {
				// `@interface` is an annotation type declaration, NOT an annotation!
				if i+1 < end && toks[i+1].kind == tokIdent && toks[i+1].val == "interface" {
					break
				}
				i++
				for i < end && (toks[i].kind == tokIdent || toks[i].val == ".") {
					i++
				}
				if i < end && toks[i].val == "(" {
					i = skipBalancedBlock(toks, i, "(", ")")
				}
				continue
			}
			if toks[i].kind == tokIdent && isJavaModifier(toks[i].val) {
				switch toks[i].val {
				case "private":
					isPrivate = true
				case "static":
					isStatic = true
				case "final":
					isFinal = true
				}
				i++
				continue
			}
			break
		}
		if i >= end {
			break
		}

		// Type declaration: class / interface / enum / record / @interface
		isTypeDecl := false
		isEnumDecl := false
		if toks[i].kind == tokIdent && (toks[i].val == "class" || toks[i].val == "interface" || toks[i].val == "enum" || toks[i].val == "record") {
			isTypeDecl = true
			isEnumDecl = toks[i].val == "enum"
		} else if toks[i].val == "@" && i+1 < end && toks[i+1].val == "interface" {
			isTypeDecl = true
		}
		if isTypeDecl {
			braceIdx := findTopLevelBrace(toks, i, end)
			if braceIdx < 0 {
				i = skipCLikeStatement(toks, i, false)
				continue
			}
			closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
			if !isPrivate {
				var inner []string
				extractJavaScope(toks, braceIdx+1, closeIdx-1, isEnumDecl, &inner)
				sort.Strings(inner)
				*out = append(*out, formatTokens(toks[declStart:braceIdx])+" { "+strings.Join(inner, " ; ")+" }")
			}
			i = closeIdx
			continue
		}

		// Method, constructor, or field declaration.
		sig, nextIdx := parseJavaMember(toks, declStart, i, end, isStatic && isFinal)
		if !isPrivate && sig != "" {
			*out = append(*out, sig)
		}
		if nextIdx <= declStart {
			nextIdx = declStart + 1
		}
		i = nextIdx
	}
	return pkg
}

func isJavaModifier(w string) bool {
	switch w {
	case "public", "private", "protected", "static", "final", "abstract",
		"synchronized", "native", "strictfp", "transient", "volatile",
		"default", "sealed", "non-sealed":
		return true
	}
	return false
}

func parseJavaMember(toks []ecToken, declStart, scanStart, end int, keepConstInit bool) (string, int) {
	i := scanStart
	paren, brack, angle := 0, 0, 0
	eqIdx := -1
	for i < end {
		t := toks[i]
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
			case "<":
				if eqIdx < 0 {
					angle++
				}
			case ">":
				if angle > 0 {
					angle--
				}
			case "=":
				if paren == 0 && brack == 0 && angle == 0 && eqIdx < 0 {
					eqIdx = i
				}
			case "{":
				if paren == 0 && brack == 0 && angle == 0 {
					if eqIdx >= 0 {
						// Array initializer `= { ... }` on field.
						i = skipBalancedBlock(toks, i, "{", "}")
						continue
					}
					// Method/constructor body `{ ... }` -> strip body!
					return formatTokens(toks[declStart:i]), skipBalancedBlock(toks, i, "{", "}")
				}
				i = skipBalancedBlock(toks, i, "{", "}")
				continue
			case ";":
				if paren == 0 && brack == 0 && angle == 0 {
					if eqIdx >= 0 && !keepConstInit {
						return formatTokens(toks[declStart:eqIdx]), i + 1
					}
					return formatTokens(toks[declStart:i]), i + 1
				}
			}
		}
		i++
	}
	return formatTokens(toks[declStart:end]), end
}

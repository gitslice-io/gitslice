// Rust and Swift public export surface extractors for early-cutoff fingerprinting.
package codeintel

import (
	"sort"
	"strings"
)

// --- Rust Public API Surface Extractor ---

func extractRustExportSurface(src []byte) (string, bool) {
	toks, ok := lexCLike(src, cLikeLexConfig{
		nestedBlockComments: true,
		rustLifetimes:       true,
		rustRawStrings:      true,
		keepNewlines:        false,
	})
	if !ok {
		return "", false
	}
	var items []string
	extractRustScope(toks, 0, len(toks), false, &items)
	sort.Strings(items)
	return strings.Join(items, "\n"), true
}

func extractRustScope(toks []ecToken, start, end int, forcePub bool, out *[]string) {
	i := start
rustLoop:
	for i < end {
		if toks[i].kind == tokPunct && toks[i].val == ";" {
			i++
			continue
		}
		itemStart := i
		hasMacroExport := false
		// Collect attributes `#[...]` / `#![...]`
		for i < end && toks[i].kind == tokPunct && toks[i].val == "#" {
			attrStart := i
			i++
			if i < end && toks[i].val == "!" {
				i++
			}
			if i < end && toks[i].val == "[" {
				closeIdx := skipBalancedBlock(toks, i, "[", "]")
				for k := attrStart; k < closeIdx; k++ {
					if toks[k].kind == tokIdent && toks[k].val == "macro_export" {
						hasMacroExport = true
					}
				}
				i = closeIdx
			}
		}
		if i >= end {
			break
		}

		isPub := forcePub || hasMacroExport
		if toks[i].kind == tokIdent && toks[i].val == "pub" {
			isPub = true
			i++
			if i < end && toks[i].val == "(" {
				i = skipBalancedBlock(toks, i, "(", ")")
			}
		}
		// Consume item modifiers (`default`, `const`, `async`, `unsafe`, `extern "..."`).
	modLoop:
		for i < end && toks[i].kind == tokIdent {
			switch toks[i].val {
			case "default", "const", "async", "unsafe":
				// `const X: T = ...` vs `const fn ...`: peek next token.
				if toks[i].val == "const" && i+1 < end && toks[i+1].val != "fn" && toks[i+1].val != "unsafe" {
					break modLoop
				}
				i++
				continue
			case "extern":
				i++
				if i < end && toks[i].kind == tokString {
					i++
				}
				if i < end && toks[i].val == "{" {
					// `extern "C" { ... }` block.
					closeIdx := skipBalancedBlock(toks, i, "{", "}")
					var inner []string
					extractRustScope(toks, i+1, closeIdx-1, false, &inner)
					if len(inner) > 0 {
						sort.Strings(inner)
						*out = append(*out, formatTokens(toks[itemStart:i])+" { "+strings.Join(inner, " ; ")+" }")
					}
					i = closeIdx
					continue rustLoop
				}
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
		case "fn":
			braceIdx := findTopLevelBrace(toks, i, end)
			semiIdx := findTopLevelSemi(toks, i, end)
			if braceIdx >= 0 && (semiIdx < 0 || braceIdx < semiIdx) {
				closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
				if isPub {
					*out = append(*out, formatTokens(toks[itemStart:braceIdx]))
				}
				i = closeIdx
			} else {
				j := skipCLikeStatement(toks, i, false)
				if isPub {
					*out = append(*out, formatTokens(toks[itemStart:j]))
				}
				i = j
			}

		case "struct":
			braceIdx := findTopLevelBrace(toks, i, end)
			semiIdx := findTopLevelSemi(toks, i, end)
			if braceIdx >= 0 && (semiIdx < 0 || braceIdx < semiIdx) {
				closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
				if isPub {
					fields := extractRustStructFields(toks, braceIdx+1, closeIdx-1)
					*out = append(*out, formatTokens(toks[itemStart:braceIdx])+" { "+fields+" }")
				}
				i = closeIdx
			} else {
				j := skipCLikeStatement(toks, i, false)
				if isPub {
					*out = append(*out, formatTokens(toks[itemStart:j]))
				}
				i = j
			}

		case "enum":
			braceIdx := findTopLevelBrace(toks, i, end)
			if braceIdx >= 0 {
				closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
				if isPub {
					*out = append(*out, formatTokens(toks[itemStart:closeIdx]))
				}
				i = closeIdx
			} else {
				i = skipCLikeStatement(toks, i, false)
			}

		case "trait":
			braceIdx := findTopLevelBrace(toks, i, end)
			if braceIdx >= 0 {
				closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
				if isPub {
					var inner []string
					extractRustScope(toks, braceIdx+1, closeIdx-1, true, &inner)
					sort.Strings(inner)
					*out = append(*out, formatTokens(toks[itemStart:braceIdx])+" { "+strings.Join(inner, " ; ")+" }")
				}
				i = closeIdx
			} else {
				j := skipCLikeStatement(toks, i, false)
				if isPub {
					*out = append(*out, formatTokens(toks[itemStart:j]))
				}
				i = j
			}

		case "impl":
			braceIdx := findTopLevelBrace(toks, i, end)
			if braceIdx < 0 {
				i = skipCLikeStatement(toks, i, false)
				continue
			}
			closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
			// Trait impl (`impl ... Trait for Type`) is always part of the public API surface;
			// inherent impl (`impl Type`) only exposes its `pub` items.
			isTraitImpl := hasTopLevelFor(toks, i+1, braceIdx)
			var inner []string
			extractRustScope(toks, braceIdx+1, closeIdx-1, isTraitImpl, &inner)
			if isTraitImpl || len(inner) > 0 {
				sort.Strings(inner)
				*out = append(*out, formatTokens(toks[itemStart:braceIdx])+" { "+strings.Join(inner, " ; ")+" }")
			}
			i = closeIdx

		case "mod":
			braceIdx := findTopLevelBrace(toks, i, end)
			semiIdx := findTopLevelSemi(toks, i, end)
			if braceIdx >= 0 && (semiIdx < 0 || braceIdx < semiIdx) {
				closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
				if isPub {
					var inner []string
					extractRustScope(toks, braceIdx+1, closeIdx-1, false, &inner)
					sort.Strings(inner)
					*out = append(*out, formatTokens(toks[itemStart:braceIdx])+" { "+strings.Join(inner, " ; ")+" }")
				}
				i = closeIdx
			} else {
				j := skipCLikeStatement(toks, i, false)
				if isPub {
					*out = append(*out, formatTokens(toks[itemStart:j]))
				}
				i = j
			}

		case "type", "const", "use":
			j := skipCLikeStatement(toks, i, false)
			if isPub {
				*out = append(*out, formatTokens(toks[itemStart:j]))
			}
			i = j

		case "static":
			j := skipCLikeStatement(toks, i, false)
			if isPub {
				// Strip initializer expression from `pub static FOO: Type = expr;`.
				eqIdx := -1
				for k := i; k < j; k++ {
					if toks[k].val == "=" {
						eqIdx = k
						break
					}
				}
				if eqIdx > 0 {
					*out = append(*out, formatTokens(toks[itemStart:eqIdx]))
				} else {
					*out = append(*out, formatTokens(toks[itemStart:j]))
				}
			}
			i = j

		default:
			j := skipCLikeStatement(toks, i, false)
			if hasMacroExport {
				*out = append(*out, formatTokens(toks[itemStart:j]))
			}
			i = j
		}
	}
}

func extractRustStructFields(toks []ecToken, start, end int) string {
	var fields []string
	hasPrivate := false
	i := start
	for i < end {
		fStart := i
		paren, brack, angle, brace := 0, 0, 0, 0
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
				case ",":
					if paren == 0 && brack == 0 && angle == 0 && brace == 0 {
						goto fieldDone
					}
				}
			}
			i++
		}
	fieldDone:
		fEnd := i
		if i < end && toks[i].val == "," {
			i++
		}
		if fStart >= fEnd {
			continue
		}
		// Skip field attributes before checking `pub`.
		k := fStart
		for k < fEnd && toks[k].val == "#" {
			k++
			if k < fEnd && toks[k].val == "[" {
				k = skipBalancedBlock(toks, k, "[", "]")
			}
		}
		if k < fEnd && toks[k].kind == tokIdent && toks[k].val == "pub" {
			fields = append(fields, formatTokens(toks[fStart:fEnd]))
		} else {
			hasPrivate = true
		}
	}
	if hasPrivate {
		fields = append(fields, "..private")
	}
	return strings.Join(fields, " , ")
}

func hasTopLevelFor(toks []ecToken, start, end int) bool {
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
			}
		} else if toks[i].kind == tokIdent && toks[i].val == "for" && paren == 0 && brack == 0 && angle == 0 {
			return true
		}
	}
	return false
}

// --- Swift Public API Surface Extractor ---

func extractSwiftExportSurface(src []byte) (string, bool) {
	toks, ok := lexCLike(src, cLikeLexConfig{
		nestedBlockComments: true,
		tripleQuoteStrings:  true,
		swiftRawStrings:     true,
		keepNewlines:        true,
	})
	if !ok {
		return "", false
	}
	var decls []string
	extractSwiftScope(toks, 0, len(toks), &decls)
	sort.Strings(decls)
	return strings.Join(decls, "\n"), true
}

func extractSwiftScope(toks []ecToken, start, end int, out *[]string) {
	i := start
	for i < end {
		i = nextNonNL(toks, i)
		if i >= end {
			break
		}
		if toks[i].kind == tokPunct && toks[i].val == ";" {
			i++
			continue
		}
		declStart := i
		isPrivate := false
		isExportedImport := false

		// Scan attributes `@...` and modifiers.
		for i < end {
			if toks[i].kind == tokPunct && toks[i].val == "@" {
				i++
				if i < end && toks[i].kind == tokIdent {
					if toks[i].val == "_exported" {
						isExportedImport = true
					}
					i++
				}
				if i < end && toks[i].val == "(" {
					i = skipBalancedBlock(toks, i, "(", ")")
				}
				i = nextNonNL(toks, i)
				continue
			}
			if toks[i].kind == tokIdent && isSwiftModifier(toks[i].val) {
				mod := toks[i].val
				i = nextNonNL(toks, i+1)
				// Handle `private(set)` / `fileprivate(set)` — the getter remains visible!
				if (mod == "private" || mod == "fileprivate") && i < end && toks[i].val == "(" {
					i = skipBalancedBlock(toks, i, "(", ")")
					i = nextNonNL(toks, i)
					continue
				}
				if mod == "private" || mod == "fileprivate" {
					isPrivate = true
				}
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
		case "import":
			j := skipCLikeStatement(toks, i, true)
			if isExportedImport {
				*out = append(*out, formatTokens(toks[declStart:j]))
			}
			i = j

		case "struct", "class", "actor", "enum", "protocol", "extension":
			braceIdx := findTopLevelBrace(toks, i, end)
			if braceIdx < 0 {
				i = skipCLikeStatement(toks, i, true)
				continue
			}
			closeIdx := skipBalancedBlock(toks, braceIdx, "{", "}")
			if !isPrivate {
				var inner []string
				extractSwiftScope(toks, braceIdx+1, closeIdx-1, &inner)
				sort.Strings(inner)
				*out = append(*out, formatTokens(toks[declStart:braceIdx])+" { "+strings.Join(inner, " ; ")+" }")
			}
			i = closeIdx

		case "typealias", "associatedtype", "case":
			j := skipCLikeStatement(toks, i, true)
			if !isPrivate {
				*out = append(*out, formatTokens(toks[declStart:j]))
			}
			i = j

		case "func", "init", "subscript":
			sig, nextIdx := parseSwiftFunc(toks, declStart, i, end)
			if !isPrivate && sig != "" {
				*out = append(*out, sig)
			}
			i = nextIdx

		case "var", "let":
			prop, nextIdx := parseSwiftProp(toks, declStart, i, end)
			if !isPrivate && prop != "" {
				*out = append(*out, prop)
			}
			i = nextIdx

		case "deinit":
			braceIdx := findTopLevelBrace(toks, i, end)
			if braceIdx >= 0 {
				i = skipBalancedBlock(toks, braceIdx, "{", "}")
			} else {
				i = skipCLikeStatement(toks, i, true)
			}

		default:
			i = skipCLikeStatement(toks, i, true)
		}
	}
}

func isSwiftModifier(w string) bool {
	switch w {
	case "public", "open", "internal", "package", "private", "fileprivate",
		"static", "class", "final", "override", "mutating", "nonmutating",
		"lazy", "weak", "unowned", "convenience", "required", "optional",
		"indirect", "nonisolated", "isolated", "prefix", "postfix", "infix", "dynamic":
		return true
	}
	return false
}

func parseSwiftFunc(toks []ecToken, declStart, kwIdx, end int) (string, int) {
	i := kwIdx + 1
	paren, brack, angle := 0, 0, 0
	for i < end {
		t := toks[i]
		if t.kind == tokNewline && paren == 0 && brack == 0 && angle == 0 {
			nxt := nextNonNL(toks, i+1)
			if nxt < end && toks[nxt].val == "{" {
				return formatTokens(toks[declStart:i]), skipBalancedBlock(toks, nxt, "{", "}")
			}
			if nxt >= end || (toks[nxt].val != "->" && toks[nxt].val != "throws" && toks[nxt].val != "async" && toks[nxt].val != "where") {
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
					return formatTokens(toks[declStart:i]), skipBalancedBlock(toks, i, "{", "}")
				}
				i = skipBalancedBlock(toks, i, "{", "}")
				continue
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

func parseSwiftProp(toks []ecToken, declStart, kwIdx, end int) (string, int) {
	i := kwIdx + 1
	colonIdx := -1
	eqIdx := -1
	paren, brack, angle := 0, 0, 0
	for i < end {
		t := toks[i]
		if t.kind == tokNewline && paren == 0 && brack == 0 && angle == 0 {
			if colonIdx > 0 && eqIdx > colonIdx {
				return formatTokens(toks[declStart:eqIdx]), i + 1
			}
			return formatTokens(toks[declStart:i]), i + 1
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
				if paren == 0 && brack == 0 && angle == 0 && eqIdx < 0 && colonIdx < 0 {
					colonIdx = i
				}
			case "=":
				if paren == 0 && brack == 0 && angle == 0 && eqIdx < 0 {
					eqIdx = i
				}
			case "{":
				if paren == 0 && brack == 0 && angle == 0 {
					closeIdx := skipBalancedBlock(toks, i, "{", "}")
					// Strip computed property / observer body `{ ... }`.
					if colonIdx > 0 && eqIdx > colonIdx {
						return formatTokens(toks[declStart:eqIdx]), closeIdx
					}
					return formatTokens(toks[declStart:i]), closeIdx
				}
				i = skipBalancedBlock(toks, i, "{", "}")
				continue
			case ";":
				if paren == 0 && brack == 0 && angle == 0 {
					if colonIdx > 0 && eqIdx > colonIdx {
						return formatTokens(toks[declStart:eqIdx]), i + 1
					}
					return formatTokens(toks[declStart:i]), i + 1
				}
			}
		}
		i++
	}
	if colonIdx > 0 && eqIdx > colonIdx {
		return formatTokens(toks[declStart:eqIdx]), end
	}
	return formatTokens(toks[declStart:end]), end
}

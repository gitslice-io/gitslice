package merge

import (
	"strings"
)

func braceParseTopDecl(src []byte, toks []braceToken, idx, itemStart int, prof braceLangProfile) (systemsDecl, int, bool) {
	switch prof.lang {
	case braceLangKotlin:
		return braceParseKotlinDecl(src, toks, idx, itemStart, false)
	case braceLangSwift:
		return braceParseSwiftDecl(src, toks, idx, itemStart, false)
	case braceLangDart:
		return braceParseDartDecl(src, toks, idx, itemStart, "", "")
	case braceLangScala:
		return braceParseScalaDecl(src, toks, idx, itemStart, false)
	case braceLangPHP:
		return braceParsePHPDecl(src, toks, idx, itemStart, false)
	case braceLangSolidity:
		return braceParseSolidityDecl(src, toks, idx, itemStart, false)
	case braceLangGleam:
		return braceParseGleamDecl(src, toks, idx, itemStart)
	case braceLangQML:
		return braceParseQMLDecl(src, toks, idx, itemStart, false)
	case braceLangSystemVerilog:
		return braceParseSVDecl(src, toks, idx, itemStart, false)
	case braceLangDTS:
		return braceParseDTSDecl(src, toks, idx, itemStart, false)
	default:
		return systemsDecl{}, 0, false
	}
}

func braceParseContainerBody(meta braceContainerMeta, prof braceLangProfile) (*braceParsedBody, bool) {
	if meta.bodyStart < 0 || meta.bodyEnd < meta.bodyStart || meta.bodyEnd > len(meta.src) {
		return nil, false
	}
	inner := meta.src[meta.bodyStart:meta.bodyEnd]
	// For PHP container bodies, lex without requiring the leading <?php envelope.
	lexProf := prof
	if lexProf.lang == braceLangPHP {
		lexProf.hasPHPEnvelope = false
	}
	toks, ok := braceLex(inner, lexProf)
	if !ok {
		return nil, false
	}
	res := &braceParsedBody{}
	if braceHasPreprocHazard(toks, prof) {
		res.hasHazard = true
		return res, true
	}

	n := len(toks)
	idx := 0

	// For Kotlin / Dart enhanced enums, split enum constants prologue before ';'.
	if meta.hasEnumConst {
		semiIdx := braceFindSemiAtDepth0(toks, 0)
		if semiIdx < 0 {
			// Enum has only constants (no member section).
			res.enumConsts = strings.TrimSpace(string(inner))
			return res, true
		}
		res.enumConsts = strings.TrimSpace(string(inner[:toks[semiIdx].end]))
		idx = semiIdx + 1
		semiLineEnd := braceExtendToLineEnd(inner, toks[semiIdx].end)
		if idx < n && toks[idx].kind == braceTokComment && toks[idx].start < semiLineEnd {
			res.enumConsts = strings.TrimSpace(string(inner[:semiLineEnd]))
			idx++
		}
	}

	seenKeys := map[string]struct{}{}
	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == braceTokComment {
			idx++
		}
		if idx >= n {
			if commentStartIdx < idx {
				res.hasUnattached = true
			}
			break
		}
		if toks[idx].kind == braceTokPunct && toks[idx].text == ";" {
			idx++
			continue
		}
		if toks[idx].kind == braceTokPreproc {
			res.hasHazard = true
			return res, true
		}

		docStartIdx, itemStart := braceAttachLeadingComments(inner, toks, commentStartIdx, idx)
		if docStartIdx > commentStartIdx {
			res.hasUnattached = true
		}
		if res.memberIndent == "" {
			res.memberIndent = braceLineIndent(inner, itemStart)
		}

		var member systemsDecl
		var endTokIdx int
		switch prof.lang {
		case braceLangKotlin:
			member, endTokIdx, ok = braceParseKotlinDecl(inner, toks, idx, itemStart, true)
		case braceLangSwift:
			member, endTokIdx, ok = braceParseSwiftDecl(inner, toks, idx, itemStart, true)
		case braceLangDart:
			member, endTokIdx, ok = braceParseDartDecl(inner, toks, idx, itemStart, meta.name, meta.kind)
		case braceLangScala:
			member, endTokIdx, ok = braceParseScalaDecl(inner, toks, idx, itemStart, true)
		case braceLangPHP:
			member, endTokIdx, ok = braceParsePHPDecl(inner, toks, idx, itemStart, true)
		case braceLangSolidity:
			member, endTokIdx, ok = braceParseSolidityDecl(inner, toks, idx, itemStart, true)
		case braceLangQML:
			member, endTokIdx, ok = braceParseQMLDecl(inner, toks, idx, itemStart, true)
		case braceLangSystemVerilog:
			member, endTokIdx, ok = braceParseSVDecl(inner, toks, idx, itemStart, true)
		case braceLangDTS:
			member, endTokIdx, ok = braceParseDTSDecl(inner, toks, idx, itemStart, true)
		default:
			return nil, false
		}
		if !ok {
			return nil, false
		}

		itemEnd := braceExtendToLineEnd(inner, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == braceTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[member.key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[member.key] = struct{}{}
		member.end = itemEnd
		member.src = strings.TrimSpace(string(inner[itemStart:itemEnd]))
		member.normSrc = normalizeSystemsSrc(member.src)
		res.members = append(res.members, member)
		idx = nextIdx
	}

	return res, true
}

// braceScanExprEnd finds the end token index of an optional-semicolon
// expression or statement starting at start (at depth 0).
func braceScanExprEnd(toks []braceToken, start int) (int, bool) {
	n := len(toks)
	if start >= n {
		return 0, false
	}
	j := start
	lastNonComment := start
	for j < n {
		tok := toks[j]
		if tok.kind == braceTokComment {
			j++
			continue
		}
		if j > start && tok.line > toks[lastNonComment].line {
			if !braceContinuesAfter(toks[lastNonComment]) && !braceContinuesBefore(tok) {
				return lastNonComment, true
			}
		}
		if tok.kind == braceTokPunct {
			switch tok.text {
			case "(", "[", "{":
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				lastNonComment = after - 1
				j = after
				continue
			case ";":
				return j, true
			}
		}
		lastNonComment = j
		j++
	}
	return lastNonComment, true
}

func braceContinuesAfter(tok braceToken) bool {
	if tok.kind == braceTokPunct {
		switch tok.text {
		case "+", "-", "*", "/", "%", "=", "==", "!=", "<=", ">=", "<", ">",
			"&&", "||", "&", "|", "^", ".", "?.", "?:", "->", "=>", ",", ":", "?", "|>", "::":
			return true
		}
	}
	if tok.kind == braceTokIdent {
		switch tok.text {
		case "in", "is", "as", "and", "or", "extends", "with", "where", "by":
			return true
		}
	}
	return false
}

func braceContinuesBefore(tok braceToken) bool {
	if tok.kind == braceTokPunct {
		switch tok.text {
		case ".", "?.", "?:", "|>", "&&", "||", "+", "*", "/", "=>", "->":
			return true
		}
	}
	if tok.kind == braceTokIdent {
		switch tok.text {
		case "else", "catch", "finally", "where":
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Kotlin (.kt, .kts)
// ---------------------------------------------------------------------------

func braceSkipKotlinAnnotation(toks []braceToken, i int) (int, bool) {
	n := len(toks)
	if i >= n || toks[i].kind != braceTokPunct || toks[i].text != "@" {
		return i, false
	}
	j := i + 1
	// Optional use-site target: @file:, @get:, @set:, @field:, @param:, etc.
	if j+1 < n && toks[j].kind == braceTokIdent && toks[j+1].kind == braceTokPunct && toks[j+1].text == ":" {
		j += 2
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "[" {
			return braceSkipBalanced(toks, j)
		}
	}
	if j >= n || toks[j].kind != braceTokIdent {
		return 0, false
	}
	j++
	for j+1 < n && toks[j].kind == braceTokPunct && toks[j].text == "." && toks[j+1].kind == braceTokIdent {
		j += 2
	}
	if j < n && toks[j].kind == braceTokPunct && toks[j].text == "<" {
		if after, ok := braceSkipAngles(toks, j); ok {
			j = after
		}
	}
	if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
		after, ok := braceSkipBalanced(toks, j)
		if !ok {
			return 0, false
		}
		j = after
	}
	return j, true
}

func braceSkipKotlinModsAndAnnos(toks []braceToken, i int) (int, bool, bool, bool) {
	n := len(toks)
	isEnum := false
	isCompanion := false
	for i < n {
		if toks[i].kind == braceTokComment {
			i++
			continue
		}
		if toks[i].kind == braceTokPunct && toks[i].text == "@" {
			after, ok := braceSkipKotlinAnnotation(toks, i)
			if !ok {
				return 0, false, false, false
			}
			i = after
			continue
		}
		if toks[i].kind == braceTokIdent {
			switch toks[i].text {
			case "public", "private", "protected", "internal", "open", "final",
				"abstract", "sealed", "data", "inner", "annotation", "value",
				"inline", "noinline", "crossinline", "suspend", "tailrec",
				"operator", "infix", "external", "expect", "actual", "const",
				"lateinit", "override", "vararg", "reified":
				i++
				continue
			case "enum":
				isEnum = true
				i++
				continue
			case "companion":
				isCompanion = true
				i++
				continue
			case "fun":
				// `fun interface Foo` is a modifier on interface, NOT a function.
				next := braceSkipComments(toks, i+1)
				if next < n && toks[next].kind == braceTokIdent && toks[next].text == "interface" {
					i++
					continue
				}
			}
		}
		break
	}
	return i, isEnum, isCompanion, true
}

func braceParseKotlinDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur, isEnum, isCompanion, ok := braceSkipKotlinModsAndAnnos(toks, startIdx)
	if !ok || cur >= n || toks[cur].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}
	kw := toks[cur].text
	switch kw {
	case "class", "interface", "object":
		j := braceSkipComments(toks, cur+1)
		name := ""
		if isCompanion && kw == "object" {
			// `companion object { ... }` or `companion object Factory { ... }`
			if j < n && toks[j].kind == braceTokIdent {
				name = toks[j].text
				j++
			} else {
				name = "Companion"
			}
		} else {
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name = toks[j].text
			j++
		}
		// Scan class header up to '{' (container) or end of declaration (e.g., `data class Foo(val x: Int)`).
		braceIdx := -1
		lastTok := j - 1
		for j < n {
			if toks[j].kind == braceTokComment {
				j++
				continue
			}
			if toks[j].line > toks[lastTok].line && !braceContinuesAfter(toks[lastTok]) &&
				toks[j].text != "{" && toks[j].text != ":" && toks[j].text != "where" && toks[j].text != "constructor" {
				break
			}
			if toks[j].kind == braceTokPunct {
				switch toks[j].text {
				case "(", "[":
					after, ok := braceSkipBalanced(toks, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					lastTok = after - 1
					j = after
					continue
				case "<":
					if after, ok := braceSkipAngles(toks, j); ok {
						lastTok = after - 1
						j = after
						continue
					}
				case "{":
					braceIdx = j
				case ";":
					lastTok = j
					j++
					goto ktTypeDone
				}
			}
			if braceIdx >= 0 {
				break
			}
			lastTok = j
			j++
		}
	ktTypeDone:
		key := "type:" + name
		if isCompanion {
			key = "companion:" + name
		}
		if braceIdx < 0 {
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, lastTok, true
		}
		after, ok := braceSkipBalanced(toks, braceIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeIdx := after - 1
		headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
		meta := braceContainerMeta{
			lang:         braceLangKotlin,
			kind:         kw,
			name:         name,
			headerRaw:    headerRaw,
			headerNorm:   normalizeSystemsSrc(headerRaw),
			openDelim:    "{",
			closeDelim:   "}",
			bodyStart:    toks[braceIdx].end,
			bodyEnd:      toks[closeIdx].start,
			src:          src,
			indent:       braceLineIndent(src, toks[startIdx].start),
			hasEnumConst: isEnum,
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true

	case "fun":
		j := braceSkipComments(toks, cur+1)
		// Optional type params <T>
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "<" {
			if after, ok := braceSkipAngles(toks, j); ok {
				j = braceSkipComments(toks, after)
			}
		}
		// Optional receiver type `Receiver<T>.name` before `(`
		var nameParts []string
		for j < n && !(toks[j].kind == braceTokPunct && toks[j].text == "(") {
			if toks[j].kind == braceTokComment {
				j++
				continue
			}
			if toks[j].kind == braceTokPunct && toks[j].text == "<" {
				if after, ok := braceSkipAngles(toks, j); ok {
					j = after
					continue
				}
			}
			nameParts = append(nameParts, toks[j].text)
			j++
		}
		if len(nameParts) == 0 || j >= n || toks[j].text != "(" {
			return systemsDecl{}, 0, false
		}
		afterParams, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		paramSig := braceKotlinParamTypes(toks[j+1 : afterParams-1])
		fnName := strings.Join(nameParts, "")
		key := "fun:" + fnName + "(" + paramSig + ")"
		endTok, ok := braceScanKotlinCallableEnd(toks, afterParams)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "constructor":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "(" {
			return systemsDecl{}, 0, false
		}
		afterParams, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		paramSig := braceKotlinParamTypes(toks[j+1 : afterParams-1])
		key := "ctor:(" + paramSig + ")"
		endTok, ok := braceScanKotlinCallableEnd(toks, afterParams)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "init":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "{" {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: "init", symbols: []string{"init"}, start: itemStart}, after - 1, true

	case "val", "var":
		j := braceSkipComments(toks, cur+1)
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "<" {
			if after, ok := braceSkipAngles(toks, j); ok {
				j = braceSkipComments(toks, after)
			}
		}
		// Name or Receiver.name up to ':', '=', 'by', newline, or ';'
		var nameParts []string
		for j < n && toks[j].kind != braceTokComment {
			if toks[j].kind == braceTokPunct && (toks[j].text == ":" || toks[j].text == "=" || toks[j].text == ";") {
				break
			}
			if toks[j].kind == braceTokIdent && toks[j].text == "by" {
				break
			}
			if len(nameParts) > 0 && toks[j].line > toks[j-1].line {
				break
			}
			if toks[j].kind == braceTokPunct && toks[j].text == "<" {
				if after, ok := braceSkipAngles(toks, j); ok {
					j = after
					continue
				}
			}
			nameParts = append(nameParts, toks[j].text)
			j++
		}
		if len(nameParts) == 0 {
			return systemsDecl{}, 0, false
		}
		endTok := j - 1
		if j < n && ((toks[j].kind == braceTokPunct && (toks[j].text == ":" || toks[j].text == "=" || toks[j].text == ";")) ||
			(toks[j].kind == braceTokIdent && toks[j].text == "by")) {
			endTok, ok = braceScanExprEnd(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
		}
		// Attach trailing custom get() / set(...) accessors belonging to this property.
		for {
			next := braceSkipComments(toks, endTok+1)
			if next >= n {
				break
			}
			accCur, _, _, accOK := braceSkipKotlinModsAndAnnos(toks, next)
			if !accOK || accCur >= n || toks[accCur].kind != braceTokIdent {
				break
			}
			if (toks[accCur].text == "get" || toks[accCur].text == "set") &&
				accCur+1 < n && toks[accCur+1].kind == braceTokPunct && toks[accCur+1].text == "(" {
				afterP, ok := braceSkipBalanced(toks, accCur+1)
				if !ok {
					return systemsDecl{}, 0, false
				}
				accEnd, ok := braceScanKotlinCallableEnd(toks, afterP)
				if !ok {
					return systemsDecl{}, 0, false
				}
				endTok = accEnd
				continue
			}
			break
		}
		key := "prop:" + strings.Join(nameParts, "")
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "typealias":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "type:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
	}

	return systemsDecl{}, 0, false
}

func braceScanKotlinCallableEnd(toks []braceToken, afterParams int) (int, bool) {
	n := len(toks)
	j := afterParams
	lastTok := afterParams - 1
	for j < n {
		if toks[j].kind == braceTokComment {
			j++
			continue
		}
		if toks[j].line > toks[lastTok].line && !braceContinuesAfter(toks[lastTok]) &&
			toks[j].text != "{" && toks[j].text != "=" && toks[j].text != ":" && toks[j].text != "where" {
			return lastTok, true
		}
		if toks[j].kind == braceTokPunct {
			switch toks[j].text {
			case "{":
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				return after - 1, true
			case "=":
				return braceScanExprEnd(toks, j+1)
			case ";":
				return j, true
			case "(", "[":
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				lastTok = after - 1
				j = after
				continue
			case "<":
				if after, ok := braceSkipAngles(toks, j); ok {
					lastTok = after - 1
					j = after
					continue
				}
			}
		}
		lastTok = j
		j++
	}
	return lastTok, true
}

func braceKotlinParamTypes(inner []braceToken) string {
	parts := braceSplitCommaTokens(inner)
	var types []string
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		isVararg := false
		colonIdx := -1
		eqIdx := len(p)
		depth := 0
		for i, tok := range p {
			if tok.kind == braceTokIdent && tok.text == "vararg" && depth == 0 && colonIdx < 0 {
				isVararg = true
			}
			if tok.kind == braceTokPunct {
				switch tok.text {
				case "(", "[", "{", "<":
					depth++
				case ")", "]", "}", ">":
					depth--
				case ":":
					if depth == 0 && colonIdx < 0 {
						colonIdx = i
					}
				case "=":
					if depth == 0 && colonIdx >= 0 && eqIdx == len(p) {
						eqIdx = i
					}
				}
			}
		}
		if colonIdx < 0 || colonIdx+1 >= eqIdx {
			types = append(types, braceNormalizeTokens(p))
			continue
		}
		// Erase JVM generic type arguments `<...>` and nullable `?` suffix so
		// `List<Int>` vs `List<String>` and `String` vs `String?` collide safely.
		t := braceEraseJVMType(p[colonIdx+1:eqIdx], "<", ">")
		t = strings.TrimSuffix(t, "?")
		if isVararg {
			t = "vararg:" + t
		}
		types = append(types, t)
	}
	return strings.Join(types, ",")
}

func braceScalaParamTypes(inner []braceToken) string {
	parts := braceSplitCommaTokens(inner)
	var types []string
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		colonIdx := -1
		eqIdx := len(p)
		depth := 0
		for i, tok := range p {
			if tok.kind == braceTokPunct {
				switch tok.text {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
				case ":":
					if depth == 0 && colonIdx < 0 {
						colonIdx = i
					}
				case "=":
					if depth == 0 && colonIdx >= 0 && eqIdx == len(p) {
						eqIdx = i
					}
				}
			}
		}
		if colonIdx < 0 || colonIdx+1 >= eqIdx {
			types = append(types, braceNormalizeTokens(p))
			continue
		}
		// Erase JVM generic type arguments `[...]` so `List[Int]` vs `List[String]` collide safely.
		types = append(types, braceEraseJVMType(p[colonIdx+1:eqIdx], "[", "]"))
	}
	return strings.Join(types, ",")
}

func braceEraseJVMType(toks []braceToken, openCh, closeCh string) string {
	var filtered []braceToken
	depth := 0
	for _, tok := range toks {
		if tok.kind == braceTokComment {
			continue
		}
		if tok.kind == braceTokPunct {
			if tok.text == openCh {
				depth++
				continue
			}
			if tok.text == closeCh {
				if depth > 0 {
					depth--
				}
				continue
			}
			if openCh == "<" && (tok.text == ">>" || tok.text == ">>>") {
				depth -= len(tok.text)
				if depth < 0 {
					depth = 0
				}
				continue
			}
		}
		if depth == 0 {
			filtered = append(filtered, tok)
		}
	}
	return braceNormalizeTokens(filtered)
}

// ---------------------------------------------------------------------------
// Swift (.swift)
// ---------------------------------------------------------------------------

func braceSkipSwiftModsAndAttrs(toks []braceToken, i int) (int, string, bool) {
	n := len(toks)
	scopePrefix := ""
	for i < n {
		if toks[i].kind == braceTokComment {
			i++
			continue
		}
		if toks[i].kind == braceTokPunct && toks[i].text == "@" {
			j := i + 1
			if j >= n || toks[j].kind != braceTokIdent {
				return 0, "", false
			}
			j++
			if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, "", false
				}
				j = after
			}
			i = j
			continue
		}
		if toks[i].kind == braceTokIdent {
			switch toks[i].text {
			case "public", "private", "fileprivate", "internal", "open", "package",
				"final", "indirect", "nonisolated", "isolated", "mutating", "nonmutating",
				"override", "convenience", "required", "lazy", "weak", "unowned",
				"distributed", "consuming", "borrowing", "sending", "optional", "dynamic":
				i++
				if i < n && toks[i].kind == braceTokPunct && toks[i].text == "(" {
					// e.g., private(set), unowned(safe)
					after, ok := braceSkipBalanced(toks, i)
					if !ok {
						return 0, "", false
					}
					i = after
				}
				continue
			case "static":
				scopePrefix = "static:"
				i++
				continue
			case "class":
				// `class func` / `class var` / `class let` vs `class MyClass`
				next := braceSkipComments(toks, i+1)
				if next < n && toks[next].kind == braceTokIdent &&
					(toks[next].text == "func" || toks[next].text == "var" || toks[next].text == "let" || toks[next].text == "subscript") {
					scopePrefix = "class:"
					i++
					continue
				}
			}
		}
		break
	}
	return i, scopePrefix, true
}

func braceParseSwiftDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur, scopePrefix, ok := braceSkipSwiftModsAndAttrs(toks, startIdx)
	if !ok || cur >= n || toks[cur].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}
	kw := toks[cur].text
	switch kw {
	case "class", "struct", "enum", "protocol", "actor", "extension":
		braceIdx := braceFindOpeningBrace(toks, cur+1)
		if braceIdx < 0 {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, braceIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeIdx := after - 1
		var key, name string
		if kw == "extension" {
			extHeader := braceNormalizeTokens(toks[cur+1 : braceIdx])
			name = extHeader
			key = "ext:" + extHeader
		} else {
			nameIdx := braceSkipComments(toks, cur+1)
			if nameIdx >= braceIdx || toks[nameIdx].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name = toks[nameIdx].text
			key = "type:" + name
		}
		headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
		meta := braceContainerMeta{
			lang:       braceLangSwift,
			kind:       kw,
			name:       name,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "}",
			bodyStart:  toks[braceIdx].end,
			bodyEnd:    toks[closeIdx].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true

	case "func":
		j := braceSkipComments(toks, cur+1)
		if j >= n {
			return systemsDecl{}, 0, false
		}
		// Function name (identifier or operator punct).
		fnName := toks[j].text
		j++
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "<" {
			if after, ok := braceSkipAngles(toks, j); ok {
				j = after
			}
		}
		j = braceSkipComments(toks, j)
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "(" {
			return systemsDecl{}, 0, false
		}
		afterParams, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		sig := braceSwiftParamSig(toks[j+1 : afterParams-1])
		key := scopePrefix + "func:" + fnName + "(" + sig + ")"
		endTok, ok := braceScanSwiftCallableEnd(toks, afterParams)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "init":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := cur + 1
		if j < n && toks[j].kind == braceTokPunct && (toks[j].text == "?" || toks[j].text == "!") {
			j++
		}
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "<" {
			if after, ok := braceSkipAngles(toks, j); ok {
				j = after
			}
		}
		j = braceSkipComments(toks, j)
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "(" {
			return systemsDecl{}, 0, false
		}
		afterParams, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		sig := braceSwiftParamSig(toks[j+1 : afterParams-1])
		key := scopePrefix + "init:(" + sig + ")"
		endTok, ok := braceScanSwiftCallableEnd(toks, afterParams)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "deinit":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "{" {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: "deinit", symbols: []string{"deinit"}, start: itemStart}, after - 1, true

	case "subscript":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "<" {
			if after, ok := braceSkipAngles(toks, j); ok {
				j = braceSkipComments(toks, after)
			}
		}
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "(" {
			return systemsDecl{}, 0, false
		}
		afterParams, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		sig := braceSwiftParamSig(toks[j+1 : afterParams-1])
		key := scopePrefix + "subscript:(" + sig + ")"
		endTok, ok := braceScanSwiftCallableEnd(toks, afterParams)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "let", "var":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		// Attach computed property / observer `{ ... }` on same or next token if present.
		next := braceSkipComments(toks, endTok+1)
		if next < n && toks[next].kind == braceTokPunct && toks[next].text == "{" && toks[next].line <= toks[endTok].line+1 {
			after, ok := braceSkipBalanced(toks, next)
			if !ok {
				return systemsDecl{}, 0, false
			}
			endTok = after - 1
		}
		key := scopePrefix + "prop:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "case":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		var syms []string
		for _, part := range braceSplitCommaTokens(toks[j : endTok+1]) {
			if len(part) > 0 && part[0].kind == braceTokIdent {
				syms = append(syms, "case:"+part[0].text)
			}
		}
		if len(syms) == 0 {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: strings.Join(syms, ","), symbols: syms, start: itemStart}, endTok, true

	case "typealias", "associatedtype":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "type:" + name
		if kw == "associatedtype" {
			key = "assoc:" + name
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
	}

	return systemsDecl{}, 0, false
}

func braceScanSwiftCallableEnd(toks []braceToken, afterParams int) (int, bool) {
	n := len(toks)
	j := afterParams
	lastTok := afterParams - 1
	for j < n {
		if toks[j].kind == braceTokComment {
			j++
			continue
		}
		if toks[j].line > toks[lastTok].line && !braceContinuesAfter(toks[lastTok]) &&
			toks[j].text != "{" && toks[j].text != "->" && toks[j].text != "where" &&
			toks[j].text != "async" && toks[j].text != "throws" && toks[j].text != "rethrows" {
			return lastTok, true
		}
		if toks[j].kind == braceTokPunct {
			switch toks[j].text {
			case "{":
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				return after - 1, true
			case ";":
				return j, true
			case "(", "[":
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				lastTok = after - 1
				j = after
				continue
			case "<":
				if after, ok := braceSkipAngles(toks, j); ok {
					lastTok = after - 1
					j = after
					continue
				}
			}
		}
		lastTok = j
		j++
	}
	return lastTok, true
}

func braceSwiftParamSig(inner []braceToken) string {
	parts := braceSplitCommaTokens(inner)
	var out []string
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		colonIdx := -1
		eqIdx := len(p)
		depth := 0
		for i, tok := range p {
			if tok.kind == braceTokPunct {
				switch tok.text {
				case "(", "[", "{", "<":
					depth++
				case ")", "]", "}", ">":
					depth--
				case ":":
					if depth == 0 && colonIdx < 0 {
						colonIdx = i
					}
				case "=":
					if depth == 0 && colonIdx >= 0 && eqIdx == len(p) {
						eqIdx = i
					}
				}
			}
		}
		if colonIdx <= 0 || colonIdx+1 >= eqIdx {
			out = append(out, braceNormalizeTokens(p))
			continue
		}
		label := p[0].text
		typ := braceNormalizeTokens(p[colonIdx+1 : eqIdx])
		out = append(out, label+":"+typ)
	}
	return strings.Join(out, ",")
}

// ---------------------------------------------------------------------------
// Dart (.dart)
// ---------------------------------------------------------------------------

func braceSkipDartAnnosAndMods(toks []braceToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == braceTokComment {
			i++
			continue
		}
		if toks[i].kind == braceTokPunct && toks[i].text == "@" {
			j := i + 1
			if j >= n || toks[j].kind != braceTokIdent {
				return 0, false
			}
			j++
			for j+1 < n && toks[j].kind == braceTokPunct && toks[j].text == "." && toks[j+1].kind == braceTokIdent {
				j += 2
			}
			if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				j = after
			}
			i = j
			continue
		}
		if toks[i].kind == braceTokIdent {
			switch toks[i].text {
			case "abstract", "base", "interface", "final", "sealed", "external", "static", "const", "late", "covariant", "factory", "required":
				i++
				continue
			case "mixin":
				// `mixin class Foo` -> modifier on class; `mixin Bar` -> container keyword.
				next := braceSkipComments(toks, i+1)
				if next < n && toks[next].kind == braceTokIdent && toks[next].text == "class" {
					i++
					continue
				}
			}
		}
		break
	}
	return i, true
}

func braceParseDartDecl(src []byte, toks []braceToken, startIdx, itemStart int, enclosingName, enclosingKind string) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := braceSkipDartAnnosAndMods(toks, startIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}

	// Container declarations (top-level only in Dart).
	if enclosingName == "" && toks[cur].kind == braceTokIdent {
		switch toks[cur].text {
		case "class", "mixin", "enum", "extension":
			kw := toks[cur].text
			j := braceSkipComments(toks, cur+1)
			isExtType := false
			if kw == "extension" && j < n && toks[j].kind == braceTokIdent && toks[j].text == "type" {
				isExtType = true
				j = braceSkipComments(toks, j+1)
			}
			// Check mixin application `class C = A with B;`
			braceIdx := -1
			semiIdx := -1
			depth := 0
			for k := j; k < n; k++ {
				if toks[k].kind == braceTokPunct {
					switch toks[k].text {
					case "(", "[":
						depth++
					case ")", "]":
						depth--
					case "{":
						if depth == 0 {
							braceIdx = k
						}
					case ";":
						if depth == 0 {
							semiIdx = k
						}
					}
				}
				if braceIdx >= 0 || semiIdx >= 0 {
					break
				}
			}
			var key, name string
			if kw == "extension" && !isExtType {
				if j < n && toks[j].kind == braceTokIdent && toks[j].text != "on" {
					name = toks[j].text
					key = "ext:" + name
				} else {
					limit := braceIdx
					if limit < 0 {
						limit = semiIdx
					}
					if limit < 0 {
						return systemsDecl{}, 0, false
					}
					name = braceNormalizeTokens(toks[j:limit])
					key = "ext:" + name
				}
			} else {
				if j >= n || toks[j].kind != braceTokIdent {
					return systemsDecl{}, 0, false
				}
				name = toks[j].text
				key = "type:" + name
			}
			if semiIdx >= 0 && (braceIdx < 0 || semiIdx < braceIdx) {
				return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semiIdx, true
			}
			if braceIdx < 0 {
				return systemsDecl{}, 0, false
			}
			after, ok := braceSkipBalanced(toks, braceIdx)
			if !ok {
				return systemsDecl{}, 0, false
			}
			closeIdx := after - 1
			headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
			meta := braceContainerMeta{
				lang:         braceLangDart,
				kind:         kw,
				name:         name,
				headerRaw:    headerRaw,
				headerNorm:   normalizeSystemsSrc(headerRaw),
				openDelim:    "{",
				closeDelim:   "}",
				bodyStart:    toks[braceIdx].end,
				bodyEnd:      toks[closeIdx].start,
				src:          src,
				indent:       braceLineIndent(src, toks[startIdx].start),
				hasEnumConst: kw == "enum",
			}
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true

		case "typedef":
			semi := braceFindSemiAtDepth0(toks, cur+1)
			if semi < 0 {
				return systemsDecl{}, 0, false
			}
			j := braceSkipComments(toks, cur+1)
			if j >= semi || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name := toks[j].text
			// Legacy `typedef Ret Name(...)` vs modern `typedef Name = ...`
			if j+1 < semi && toks[j+1].kind == braceTokIdent {
				name = toks[j+1].text
			}
			key := "type:" + name
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
		}
	}

	// Constructor, getter, setter, operator, method, function, or field/variable.
	return braceParseDartCallableOrField(toks, cur, itemStart, enclosingName)
}

func braceParseDartCallableOrField(toks []braceToken, cur, itemStart int, enclosingName string) (systemsDecl, int, bool) {
	n := len(toks)
	// Scan to find '(', '=>', '{', '=', or ';' at depth 0 (tracking angle brackets).
	// Also detect `get name`, `set name`, `operator op`.
	parenIdx := -1
	eqIdx := -1
	arrowIdx := -1
	braceIdx := -1
	semiIdx := -1
	angleDepth := 0
	for j := cur; j < n; j++ {
		if toks[j].kind == braceTokComment {
			continue
		}
		if toks[j].kind == braceTokPunct {
			switch toks[j].text {
			case "<":
				angleDepth++
			case ">":
				if angleDepth > 0 {
					angleDepth--
				}
			case ">>":
				angleDepth -= 2
				if angleDepth < 0 {
					angleDepth = 0
				}
			case "(":
				if angleDepth == 0 && parenIdx < 0 && eqIdx < 0 && arrowIdx < 0 && braceIdx < 0 {
					parenIdx = j
				}
			case "=>":
				if angleDepth == 0 && arrowIdx < 0 && braceIdx < 0 {
					arrowIdx = j
				}
			case "=":
				if angleDepth == 0 && parenIdx < 0 && eqIdx < 0 && braceIdx < 0 {
					eqIdx = j
				}
			case "{":
				if angleDepth == 0 && braceIdx < 0 && eqIdx < 0 && arrowIdx < 0 {
					braceIdx = j
				}
			case ";":
				if angleDepth == 0 {
					semiIdx = j
				}
			}
		}
		if braceIdx >= 0 || semiIdx >= 0 || arrowIdx >= 0 || eqIdx >= 0 || parenIdx >= 0 {
			break
		}
	}

	// Getter: `[RetType] get name ({...} | => ...; | ;)`
	if parenIdx < 0 && eqIdx < 0 {
		limit := n
		if braceIdx >= 0 && braceIdx < limit {
			limit = braceIdx
		}
		if arrowIdx >= 0 && arrowIdx < limit {
			limit = arrowIdx
		}
		if semiIdx >= 0 && semiIdx < limit {
			limit = semiIdx
		}
		for k := cur; k+1 < limit; k++ {
			if toks[k].kind == braceTokIdent && toks[k].text == "get" && toks[k+1].kind == braceTokIdent {
				name := toks[k+1].text
				endTok, ok := braceScanDartBodyEnd(toks, k+2)
				if !ok {
					return systemsDecl{}, 0, false
				}
				key := "get:" + name
				return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
			}
		}
	}

	// Field / top-level variable (no '(' before '=' or ';')
	if parenIdx < 0 {
		semi := braceFindSemiAtDepth0(toks, cur)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		// Find identifier right before '=' (or before ';' if uninitialized).
		nameEnd := semi
		if eqIdx >= 0 && eqIdx < semi {
			nameEnd = eqIdx
		}
		name := ""
		for k := nameEnd - 1; k >= cur; k-- {
			if toks[k].kind == braceTokIdent {
				name = toks[k].text
				break
			}
		}
		if name == "" {
			return systemsDecl{}, 0, false
		}
		key := "field:" + name
		if enclosingName == "" {
			key = "var:" + name
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	// Callable (constructor, setter, operator, method, or top-level function) with '(' at parenIdx.
	afterParen, ok := braceSkipBalanced(toks, parenIdx)
	if !ok {
		return systemsDecl{}, 0, false
	}
	endTok, ok := braceScanDartBodyEnd(toks, afterParen)
	if !ok {
		return systemsDecl{}, 0, false
	}

	// Check setter `set name(...)` or operator `operator +(...)`
	for k := cur; k < parenIdx; k++ {
		if toks[k].kind == braceTokIdent && toks[k].text == "operator" && k+1 < parenIdx {
			op := braceNormalizeTokens(toks[k+1 : parenIdx])
			key := "op:" + op
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
		}
		if toks[k].kind == braceTokIdent && toks[k].text == "set" && k+1 < parenIdx && toks[k+1].kind == braceTokIdent {
			key := "set:" + toks[k+1].text
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
		}
	}

	// Extract name right before '(' (skipping optional generic `<T>` right before '(').
	namePos := parenIdx - 1
	for namePos >= cur && toks[namePos].kind == braceTokComment {
		namePos--
	}
	if namePos >= cur && toks[namePos].kind == braceTokPunct && toks[namePos].text == ">" {
		depth := 0
		for namePos >= cur {
			if toks[namePos].text == ">" {
				depth++
			} else if toks[namePos].text == "<" {
				depth--
				if depth == 0 {
					namePos--
					break
				}
			}
			namePos--
		}
	}
	if namePos < cur || toks[namePos].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}
	name := toks[namePos].text
	// Named constructor `ClassName.fromJson(...)`
	if enclosingName != "" && namePos >= cur+2 && toks[namePos-1].kind == braceTokPunct && toks[namePos-1].text == "." &&
		toks[namePos-2].kind == braceTokIdent && toks[namePos-2].text == enclosingName {
		key := "ctor:" + enclosingName + "." + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
	}
	if enclosingName != "" && name == enclosingName {
		key := "ctor:" + enclosingName
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
	}
	key := "fn:" + name
	return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
}

func braceScanDartBodyEnd(toks []braceToken, start int) (int, bool) {
	n := len(toks)
	depth := 0
	for j := start; j < n; j++ {
		if toks[j].kind == braceTokComment {
			continue
		}
		if toks[j].kind == braceTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "=>":
				if depth == 0 {
					semi := braceFindSemiAtDepth0(toks, j+1)
					if semi < 0 {
						return 0, false
					}
					return semi, true
				}
			case "{":
				if depth == 0 {
					after, ok := braceSkipBalanced(toks, j)
					if !ok {
						return 0, false
					}
					return after - 1, true
				}
			case ";":
				if depth == 0 {
					return j, true
				}
			}
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Scala (.scala, .sbt)
// ---------------------------------------------------------------------------

func braceSkipScalaModsAndAnnos(toks []braceToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == braceTokComment {
			i++
			continue
		}
		if toks[i].kind == braceTokPunct && toks[i].text == "@" {
			j := i + 1
			if j >= n || toks[j].kind != braceTokIdent {
				return 0, false
			}
			j++
			for j+1 < n && toks[j].kind == braceTokPunct && toks[j].text == "." && toks[j+1].kind == braceTokIdent {
				j += 2
			}
			if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, false
				}
				j = after
			}
			i = j
			continue
		}
		if toks[i].kind == braceTokIdent {
			switch toks[i].text {
			case "private", "protected", "abstract", "final", "sealed", "implicit",
				"lazy", "override", "case", "open", "transparent", "inline", "opaque", "erased":
				// Do NOT consume `case` when it's an enum case (`case Red`)!
				if toks[i].text == "case" {
					next := braceSkipComments(toks, i+1)
					if next >= n || toks[next].kind != braceTokIdent || (toks[next].text != "class" && toks[next].text != "object") {
						return i, true
					}
				}
				i++
				if i < n && toks[i].kind == braceTokPunct && toks[i].text == "[" {
					// e.g., private[pkg]
					after, ok := braceSkipBalanced(toks, i)
					if !ok {
						return 0, false
					}
					i = after
				}
				continue
			case "package":
				// `package object Foo`
				next := braceSkipComments(toks, i+1)
				if next < n && toks[next].kind == braceTokIdent && toks[next].text == "object" {
					i++
					continue
				}
			}
		}
		break
	}
	return i, true
}

func braceParseScalaDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := braceSkipScalaModsAndAnnos(toks, startIdx)
	if !ok || cur >= n || toks[cur].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}
	kw := toks[cur].text
	switch kw {
	case "class", "trait", "object", "enum":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		j++
		// Companion object shares name with class/trait/enum in Scala: key `object:` separately!
		key := "type:" + name
		if kw == "object" {
			key = "object:" + name
		}
		braceIdx := -1
		lastTok := j - 1
		for j < n {
			if toks[j].kind == braceTokComment {
				j++
				continue
			}
			if toks[j].line > toks[lastTok].line && !braceContinuesAfter(toks[lastTok]) &&
				toks[j].text != "{" && toks[j].text != "extends" && toks[j].text != "with" && toks[j].text != "derives" {
				break
			}
			if toks[j].kind == braceTokPunct {
				switch toks[j].text {
				case "(", "[":
					after, ok := braceSkipBalanced(toks, j)
					if !ok {
						return systemsDecl{}, 0, false
					}
					lastTok = after - 1
					j = after
					continue
				case "{":
					braceIdx = j
				case ":":
					// Scala 3 significant-indentation block (`class Foo:`) -> fail safe!
					if j+1 < n && toks[j+1].line > toks[j].line {
						return systemsDecl{}, 0, false
					}
				case ";":
					lastTok = j
					j++
					goto scalaTypeDone
				}
			}
			if braceIdx >= 0 {
				break
			}
			lastTok = j
			j++
		}
	scalaTypeDone:
		if braceIdx < 0 {
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, lastTok, true
		}
		after, ok := braceSkipBalanced(toks, braceIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeIdx := after - 1
		headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
		meta := braceContainerMeta{
			lang:       braceLangScala,
			kind:       kw,
			name:       name,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "}",
			bodyStart:  toks[braceIdx].end,
			bodyEnd:    toks[closeIdx].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true

	case "def":
		j := braceSkipComments(toks, cur+1)
		if j >= n {
			return systemsDecl{}, 0, false
		}
		fnName := toks[j].text
		j++
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "[" {
			after, ok := braceSkipBalanced(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
			j = after
		}
		var paramSigs []string
		for j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
			after, ok := braceSkipBalanced(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
			paramSigs = append(paramSigs, "("+braceScalaParamTypes(toks[j+1:after-1])+")")
			j = after
		}
		endTok, ok := braceScanExprEnd(toks, j-1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "def:" + fnName + strings.Join(paramSigs, "")
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "val", "var":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "val:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "type":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "type:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "case":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		var syms []string
		for _, part := range braceSplitCommaTokens(toks[j : endTok+1]) {
			if len(part) > 0 && part[0].kind == braceTokIdent {
				syms = append(syms, "case:"+part[0].text)
			}
		}
		if len(syms) == 0 {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: strings.Join(syms, ","), symbols: syms, start: itemStart}, endTok, true
	}

	return systemsDecl{}, 0, false
}

// ---------------------------------------------------------------------------
// PHP (.php, .phtml, .php3-.php5, .phps, .phpt)
// ---------------------------------------------------------------------------

func braceSkipPHPAttrsAndMods(toks []braceToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == braceTokComment {
			i++
			continue
		}
		// PHP 8 attribute: #[Route('/api')]
		if toks[i].kind == braceTokPunct && toks[i].text == "#" && i+1 < n && toks[i+1].kind == braceTokPunct && toks[i+1].text == "[" {
			after, ok := braceSkipBalanced(toks, i+1)
			if !ok {
				return 0, false
			}
			i = after
			continue
		}
		if toks[i].kind == braceTokIdent {
			switch strings.ToLower(toks[i].text) {
			case "public", "protected", "private", "static", "abstract", "final", "readonly", "var":
				i++
				continue
			}
		}
		break
	}
	return i, true
}

func braceParsePHPDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := braceSkipPHPAttrsAndMods(toks, startIdx)
	if !ok || cur >= n {
		return systemsDecl{}, 0, false
	}
	if toks[cur].kind == braceTokIdent {
		kw := strings.ToLower(toks[cur].text)
		switch kw {
		case "class", "interface", "trait", "enum":
			if isMember {
				return systemsDecl{}, 0, false
			}
			j := braceSkipComments(toks, cur+1)
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name := toks[j].text
			braceIdx := braceFindOpeningBrace(toks, j+1)
			if braceIdx < 0 {
				return systemsDecl{}, 0, false
			}
			after, ok := braceSkipBalanced(toks, braceIdx)
			if !ok {
				return systemsDecl{}, 0, false
			}
			closeIdx := after - 1
			headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
			key := "type:" + strings.ToLower(name)
			meta := braceContainerMeta{
				lang:       braceLangPHP,
				kind:       kw,
				name:       name,
				headerRaw:  headerRaw,
				headerNorm: normalizeSystemsSrc(headerRaw),
				openDelim:  "{",
				closeDelim: "}",
				bodyStart:  toks[braceIdx].end,
				bodyEnd:    toks[closeIdx].start,
				src:        src,
				indent:     braceLineIndent(src, toks[startIdx].start),
			}
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true

		case "function":
			j := braceSkipComments(toks, cur+1)
			if j < n && toks[j].kind == braceTokPunct && toks[j].text == "&" {
				j = braceSkipComments(toks, j+1)
			}
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name := toks[j].text
			j = braceSkipComments(toks, j+1)
			if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "(" {
				return systemsDecl{}, 0, false
			}
			afterParams, ok := braceSkipBalanced(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
			endTok, ok := braceScanSemiOrBraceEnd(toks, afterParams)
			if !ok {
				return systemsDecl{}, 0, false
			}
			// PHP function/method names are case-insensitive.
			key := "fn:" + strings.ToLower(name)
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

		case "const":
			semi := braceFindSemiAtDepth0(toks, cur+1)
			if semi < 0 {
				return systemsDecl{}, 0, false
			}
			// PHP 8.3 supports typed constants: `public const string FOO = 'x';`
			eqPos := semi
			for k := cur + 1; k < semi; k++ {
				if toks[k].kind == braceTokPunct && toks[k].text == "=" {
					eqPos = k
					break
				}
			}
			name := ""
			for k := eqPos - 1; k > cur; k-- {
				if toks[k].kind == braceTokIdent {
					name = toks[k].text
					break
				}
			}
			if name == "" {
				return systemsDecl{}, 0, false
			}
			key := "const:" + name
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true

		case "case":
			if !isMember {
				return systemsDecl{}, 0, false
			}
			semi := braceFindSemiAtDepth0(toks, cur+1)
			if semi < 0 {
				return systemsDecl{}, 0, false
			}
			j := braceSkipComments(toks, cur+1)
			if j >= semi || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			key := "case:" + toks[j].text
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true

		case "use":
			if !isMember {
				return systemsDecl{}, 0, false
			}
			endTok, ok := braceScanSemiOrBraceEnd(toks, cur+1)
			if !ok {
				return systemsDecl{}, 0, false
			}
			key := "trait_use:" + braceNormalizeTokens(toks[cur+1:endTok+1])
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
		}
	}

	// PHP class property: `[public|private|protected|static|readonly] [?Type|A|B] $name [= ...];`
	if isMember {
		semi := braceFindSemiAtDepth0(toks, cur)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		varName := ""
		for k := cur; k < semi; k++ {
			if toks[k].kind == braceTokPunct && toks[k].text == "=" {
				break
			}
			if toks[k].kind == braceTokIdent && strings.HasPrefix(toks[k].text, "$") {
				varName = toks[k].text
				break
			}
		}
		if varName == "" {
			return systemsDecl{}, 0, false
		}
		key := "prop:" + varName
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	return systemsDecl{}, 0, false
}

// ---------------------------------------------------------------------------
// Solidity (.sol)
// ---------------------------------------------------------------------------

func braceParseSolidityDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur := braceSkipComments(toks, startIdx)
	if cur >= n || toks[cur].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}
	if toks[cur].text == "abstract" {
		cur = braceSkipComments(toks, cur+1)
		if cur >= n || toks[cur].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
	}
	kw := toks[cur].text
	switch kw {
	case "contract", "interface", "library":
		if isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		braceIdx := braceFindOpeningBrace(toks, j+1)
		if braceIdx < 0 {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, braceIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeIdx := after - 1
		headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
		key := "type:" + name
		meta := braceContainerMeta{
			lang:       braceLangSolidity,
			kind:       kw,
			name:       name,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "}",
			bodyStart:  toks[braceIdx].end,
			bodyEnd:    toks[closeIdx].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true

	case "struct", "enum":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		braceIdx := braceFindOpeningBrace(toks, j+1)
		if braceIdx < 0 {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, braceIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "type:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, after - 1, true

	case "function":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		j = braceSkipComments(toks, j+1)
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "(" {
			return systemsDecl{}, 0, false
		}
		afterParams, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		paramSig := braceSolidityParamTypes(toks[j+1 : afterParams-1])
		endTok, ok := braceScanSemiOrBraceEnd(toks, afterParams)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "fn:" + name + "(" + paramSig + ")"
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "constructor", "receive", "fallback":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
			after, ok := braceSkipBalanced(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
			j = after
		}
		endTok, ok := braceScanSemiOrBraceEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: kw, symbols: []string{kw}, start: itemStart}, endTok, true

	case "modifier":
		if !isMember {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		endTok, ok := braceScanSemiOrBraceEnd(toks, j+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "modifier:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

	case "event", "error":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		j = braceSkipComments(toks, j+1)
		if j >= n || toks[j].kind != braceTokPunct || toks[j].text != "(" {
			return systemsDecl{}, 0, false
		}
		afterParams, ok := braceSkipBalanced(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		paramSig := braceSolidityParamTypes(toks[j+1 : afterParams-1])
		semi := braceFindSemiAtDepth0(toks, afterParams)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		key := kw + ":" + name + "(" + paramSig + ")"
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true

	case "type":
		semi := braceFindSemiAtDepth0(toks, cur+1)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		j := braceSkipComments(toks, cur+1)
		if j >= semi || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		key := "type:" + toks[j].text
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true

	case "using":
		semi := braceFindSemiAtDepth0(toks, cur+1)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		key := "using:" + braceNormalizeTokens(toks[cur+1:semi])
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	// State variable or top-level constant: `uint256 public totalSupply = 0;` / `mapping(address => uint256) public balances;`
	semi := braceFindSemiAtDepth0(toks, cur)
	if semi < 0 {
		return systemsDecl{}, 0, false
	}
	eqPos := semi
	depth := 0
	for k := cur; k < semi; k++ {
		if toks[k].kind == braceTokPunct {
			switch toks[k].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case "=":
				if depth == 0 && eqPos == semi {
					eqPos = k
				}
			}
		}
	}
	name := ""
	for k := eqPos - 1; k >= cur; k-- {
		if toks[k].kind == braceTokIdent {
			name = toks[k].text
			break
		}
	}
	if name == "" {
		return systemsDecl{}, 0, false
	}
	key := "var:" + name
	return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
}

func braceSolidityParamTypes(inner []braceToken) string {
	parts := braceSplitCommaTokens(inner)
	var out []string
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		var filtered []braceToken
		for _, tok := range p {
			if tok.kind == braceTokComment {
				continue
			}
			if tok.kind == braceTokIdent {
				switch tok.text {
				case "memory", "calldata", "storage", "indexed":
					continue
				}
			}
			filtered = append(filtered, tok)
		}
		// Drop trailing parameter name if there are at least 2 tokens and last token is a bare ident.
		if len(filtered) >= 2 && filtered[len(filtered)-1].kind == braceTokIdent &&
			filtered[len(filtered)-2].text != "." {
			filtered = filtered[:len(filtered)-1]
		}
		// Canonicalize Solidity ABI aliases (`uint` == `uint256`, `int` == `int256`, `byte` == `bytes1`).
		for i := range filtered {
			if filtered[i].kind == braceTokIdent {
				switch filtered[i].text {
				case "uint":
					filtered[i].text = "uint256"
				case "int":
					filtered[i].text = "int256"
				case "byte":
					filtered[i].text = "bytes1"
				}
			}
		}
		out = append(out, braceNormalizeTokens(filtered))
	}
	return strings.Join(out, ",")
}

// ---------------------------------------------------------------------------
// Shared brace/semi scanning helpers
// ---------------------------------------------------------------------------

func braceFindOpeningBrace(toks []braceToken, start int) int {
	depth := 0
	for j := start; j < len(toks); j++ {
		if toks[j].kind == braceTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "{":
				if depth == 0 {
					return j
				}
			case ";":
				if depth == 0 {
					return -1
				}
			}
		}
	}
	return -1
}

func braceScanSemiOrBraceEnd(toks []braceToken, start int) (int, bool) {
	depth := 0
	for j := start; j < len(toks); j++ {
		if toks[j].kind == braceTokPunct {
			switch toks[j].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "{":
				if depth == 0 {
					after, ok := braceSkipBalanced(toks, j)
					if !ok {
						return 0, false
					}
					return after - 1, true
				}
			case ";":
				if depth == 0 {
					return j, true
				}
			}
		}
	}
	return 0, false
}

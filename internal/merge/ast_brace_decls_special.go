package merge

import (
	"strings"
)

// ---------------------------------------------------------------------------
// Gleam (.gleam)
// ---------------------------------------------------------------------------

func braceSkipGleamAttrsAndMods(toks []braceToken, i int) (int, bool) {
	n := len(toks)
	for i < n {
		if toks[i].kind == braceTokComment {
			i++
			continue
		}
		// @external(...), @deprecated(...), @internal
		if toks[i].kind == braceTokPunct && toks[i].text == "@" {
			j := i + 1
			if j >= n || toks[j].kind != braceTokIdent {
				return 0, false
			}
			j++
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
		if toks[i].kind == braceTokIdent && (toks[i].text == "pub" || toks[i].text == "opaque") {
			i++
			continue
		}
		break
	}
	return i, true
}

func braceIsGleamDeclStart(toks []braceToken, i int) bool {
	if i >= len(toks) {
		return false
	}
	if toks[i].kind == braceTokPunct && toks[i].text == "@" {
		return true
	}
	if toks[i].kind == braceTokIdent {
		switch toks[i].text {
		case "pub", "fn", "type", "const", "import":
			return true
		}
	}
	return false
}

func braceParseGleamDecl(src []byte, toks []braceToken, startIdx, itemStart int) (systemsDecl, int, bool) {
	n := len(toks)
	cur, ok := braceSkipGleamAttrsAndMods(toks, startIdx)
	if !ok || cur >= n || toks[cur].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}
	kw := toks[cur].text
	switch kw {
	case "fn":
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
		// Scan optional return type `-> RetType` up to `{` (body) or next top-level decl (bodyless @external).
		k := afterParams
		lastTok := afterParams - 1
		for k < n {
			if toks[k].kind == braceTokComment {
				k++
				continue
			}
			if toks[k].kind == braceTokPunct && toks[k].text == "{" {
				afterBody, ok := braceSkipBalanced(toks, k)
				if !ok {
					return systemsDecl{}, 0, false
				}
				key := "fn:" + name
				return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, afterBody - 1, true
			}
			if toks[k].line > toks[lastTok].line && braceIsGleamDeclStart(toks, k) {
				break
			}
			if toks[k].kind == braceTokPunct && (toks[k].text == "(" || toks[k].text == "[") {
				after, ok := braceSkipBalanced(toks, k)
				if !ok {
					return systemsDecl{}, 0, false
				}
				lastTok = after - 1
				k = after
				continue
			}
			lastTok = k
			k++
		}
		key := "fn:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, lastTok, true

	case "type":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		j++
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
			after, ok := braceSkipBalanced(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
			j = after
		}
		k := braceSkipComments(toks, j)
		if k < n && toks[k].kind == braceTokPunct && toks[k].text == "{" {
			afterBody, ok := braceSkipBalanced(toks, k)
			if !ok {
				return systemsDecl{}, 0, false
			}
			key := "type:" + name
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, afterBody - 1, true
		}
		if k < n && toks[k].kind == braceTokPunct && toks[k].text == "=" {
			endTok, ok := braceScanExprEnd(toks, k+1)
			if !ok {
				return systemsDecl{}, 0, false
			}
			key := "type:" + name
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
		}
		// External opaque type: `pub type Handle`
		key := "type:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, j - 1, true

	case "const":
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		endTok, ok := braceScanExprEnd(toks, j)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "const:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
	}

	return systemsDecl{}, 0, false
}

// ---------------------------------------------------------------------------
// QML (.qml)
// ---------------------------------------------------------------------------

func braceParseQMLDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur := braceSkipComments(toks, startIdx)
	if cur >= n || toks[cur].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}

	// Top-level: root QML component `[Module.]TypeName { ... }`
	if !isMember {
		typeName, nextIdx, ok := braceScanQMLTypeName(toks, cur)
		if !ok || nextIdx >= n || toks[nextIdx].kind != braceTokPunct || toks[nextIdx].text != "{" {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, nextIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeIdx := after - 1
		headerRaw := strings.TrimRight(string(src[itemStart:toks[nextIdx].start]), " \t\r\n")
		key := "root:" + typeName
		meta := braceContainerMeta{
			lang:       braceLangQML,
			kind:       "qml_root",
			name:       typeName,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "}",
			bodyStart:  toks[nextIdx].end,
			bodyEnd:    toks[closeIdx].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true
	}

	// Inside a QML component body:
	kw := toks[cur].text

	// 1. Property declaration: `[default|readonly|required]* property <type|alias> <name> [: value]`
	if kw == "default" || kw == "readonly" || kw == "required" || kw == "property" {
		j := cur
		for j < n && toks[j].kind == braceTokIdent &&
			(toks[j].text == "default" || toks[j].text == "readonly" || toks[j].text == "required") {
			j = braceSkipComments(toks, j+1)
		}
		if j < n && toks[j].kind == braceTokIdent && toks[j].text == "property" {
			j = braceSkipComments(toks, j+1)
			// Skip property type: `alias`, `int`, `list<Item>`, `QtObject`, `var`, `Foo.Bar`
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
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
			j = braceSkipComments(toks, j)
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			propName := toks[j].text
			endTok, ok := braceScanQMLExprOrBlockEnd(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
			key := "prop:" + propName
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
		}
	}

	// 2. Signal declaration: `signal <name>[(params)]`
	if kw == "signal" {
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		sigName := toks[j].text
		endTok := j
		next := braceSkipComments(toks, j+1)
		if next < n && toks[next].kind == braceTokPunct && toks[next].text == "(" && braceSameLine(toks, j, next) {
			after, ok := braceSkipBalanced(toks, next)
			if !ok {
				return systemsDecl{}, 0, false
			}
			endTok = after - 1
		}
		if endTok+1 < n && toks[endTok+1].line == toks[endTok].line && toks[endTok+1].kind == braceTokPunct && toks[endTok+1].text == ";" {
			endTok++
		}
		key := "signal:" + sigName
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
	}

	// 3. Function declaration: `function <name>(...) [: Ret] { ... }`
	if kw == "function" {
		j := braceSkipComments(toks, cur+1)
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		fnName := toks[j].text
		braceIdx := braceFindOpeningBrace(toks, j+1)
		if braceIdx < 0 {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, braceIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "fn:" + fnName
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, after - 1, true
	}

	// 4. Enum declaration: `enum <Name> { ... }`
	if kw == "enum" {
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
		key := "enum:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, after - 1, true
	}

	// 5. Inline component: `component <Name> : <Base> { ... }`
	if kw == "component" {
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
		key := "component:" + name
		meta := braceContainerMeta{
			lang:       braceLangQML,
			kind:       "qml_component",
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
	}

	// 6. Check dotted path starting at cur:
	//    - `foo.bar: value` -> property binding (or `id: root` -> prop:id)
	//    - `anchors { ... }` -> grouped property container
	//    - `Button { ... }` or `Controls.Button { ... }` -> child QML item container
	//    - `Behavior on opacity { ... }` -> value interceptor container
	pathStr, afterPath, ok := braceScanQMLTypeName(toks, cur)
	if !ok {
		return systemsDecl{}, 0, false
	}
	afterPath = braceSkipComments(toks, afterPath)

	// Property binding: `lhs : value`
	if afterPath < n && toks[afterPath].kind == braceTokPunct && toks[afterPath].text == ":" {
		endTok, ok := braceScanQMLExprOrBlockEnd(toks, afterPath+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		key := "bind:" + pathStr
		if pathStr == "id" {
			key = "prop:id"
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
	}

	// Value interceptor: `Behavior on opacity { ... }` or `NumberAnimation on x { ... }`
	if afterPath < n && toks[afterPath].kind == braceTokIdent && toks[afterPath].text == "on" {
		target, afterTarget, ok := braceScanQMLTypeName(toks, afterPath+1)
		if !ok {
			return systemsDecl{}, 0, false
		}
		afterTarget = braceSkipComments(toks, afterTarget)
		if afterTarget >= n || toks[afterTarget].kind != braceTokPunct || toks[afterTarget].text != "{" {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, afterTarget)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeIdx := after - 1
		headerRaw := strings.TrimRight(string(src[itemStart:toks[afterTarget].start]), " \t\r\n")
		key := "interceptor:" + pathStr + ":on:" + target
		meta := braceContainerMeta{
			lang:       braceLangQML,
			kind:       "qml_interceptor",
			name:       key,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "}",
			bodyStart:  toks[afterTarget].end,
			bodyEnd:    toks[closeIdx].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, closeIdx, true
	}

	// Child QML item (`Button { ... }`) or grouped property (`anchors { ... }`)
	if afterPath < n && toks[afterPath].kind == braceTokPunct && toks[afterPath].text == "{" {
		after, ok := braceSkipBalanced(toks, afterPath)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeIdx := after - 1
		headerRaw := strings.TrimRight(string(src[itemStart:toks[afterPath].start]), " \t\r\n")
		lastSeg := braceLastSegment(pathStr, ".")
		isChildItem := len(lastSeg) > 0 && lastSeg[0] >= 'A' && lastSeg[0] <= 'Z'
		var key string
		var syms []string
		kind := "qml_group"
		if isChildItem {
			kind = "qml_child"
			childID := braceExtractQMLChildID(toks[afterPath+1 : closeIdx])
			if childID != "" {
				key = "child:" + pathStr + "#" + childID
				syms = []string{key, "id:" + childID}
			} else {
				key = "child:" + pathStr
				syms = []string{key}
			}
		} else {
			key = "group:" + pathStr
			syms = []string{key}
		}
		meta := braceContainerMeta{
			lang:       braceLangQML,
			kind:       kind,
			name:       pathStr,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "}",
			bodyStart:  toks[afterPath].end,
			bodyEnd:    toks[closeIdx].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: syms, start: itemStart, meta: meta}, closeIdx, true
	}

	return systemsDecl{}, 0, false
}

func braceScanQMLTypeName(toks []braceToken, start int) (string, int, bool) {
	n := len(toks)
	j := braceSkipComments(toks, start)
	if j >= n || toks[j].kind != braceTokIdent {
		return "", 0, false
	}
	var parts []string
	parts = append(parts, toks[j].text)
	j++
	for j+1 < n && toks[j].kind == braceTokPunct && toks[j].text == "." && toks[j+1].kind == braceTokIdent {
		parts = append(parts, ".", toks[j+1].text)
		j += 2
	}
	return strings.Join(parts, ""), j, true
}

func braceExtractQMLChildID(inner []braceToken) string {
	depth := 0
	for i := 0; i < len(inner); i++ {
		if inner[i].kind == braceTokPunct {
			switch inner[i].text {
			case "{", "(", "[":
				depth++
			case "}", ")", "]":
				depth--
			}
			continue
		}
		if depth == 0 && inner[i].kind == braceTokIdent && inner[i].text == "id" {
			k := braceSkipComments(inner, i+1)
			if k < len(inner) && inner[k].kind == braceTokPunct && inner[k].text == ":" {
				v := braceSkipComments(inner, k+1)
				if v < len(inner) && inner[v].kind == braceTokIdent {
					return inner[v].text
				}
			}
		}
	}
	return ""
}

func braceScanQMLExprOrBlockEnd(toks []braceToken, start int) (int, bool) {
	n := len(toks)
	j := braceSkipComments(toks, start)
	if j >= n {
		return 0, false
	}
	// If value starts directly with `{ ... }` (e.g., `onClicked: { ... }`), consume that block.
	if toks[j].kind == braceTokPunct && toks[j].text == "{" {
		after, ok := braceSkipBalanced(toks, j)
		if !ok {
			return 0, false
		}
		endTok := after - 1
		if endTok+1 < n && toks[endTok+1].line == toks[endTok].line && toks[endTok+1].kind == braceTokPunct && toks[endTok+1].text == ";" {
			endTok++
		}
		return endTok, true
	}
	return braceScanExprEnd(toks, j)
}

// ---------------------------------------------------------------------------
// SystemVerilog (.sv, .svh)
// ---------------------------------------------------------------------------

func braceSkipSVMods(toks []braceToken, i int) (int, bool) {
	n := len(toks)
	isExtern := false
	for i < n {
		if toks[i].kind == braceTokComment {
			i++
			continue
		}
		if toks[i].kind == braceTokIdent {
			switch toks[i].text {
			case "virtual", "static", "automatic", "local", "protected", "pure", "const", "rand", "randc":
				i++
				continue
			case "extern":
				isExtern = true
				i++
				continue
			}
		}
		break
	}
	return i, isExtern
}

func braceFindSVEndKeyword(toks []braceToken, start int, openKw, endKw string) (endKwIdx int, finalTokIdx int, ok bool) {
	n := len(toks)
	depth := 1
	for j := start; j < n; j++ {
		if toks[j].kind != braceTokIdent {
			continue
		}
		if toks[j].text == openKw {
			// Do not increment depth on `extern function` / `pure virtual function` prototypes!
			if (openKw == "function" || openKw == "task") && braceSVPrevIsExternOrPure(toks, j) {
				continue
			}
			depth++
			continue
		}
		if toks[j].text == endKw {
			depth--
			if depth == 0 {
				finalIdx := j
				// Optional `: name` after `endmodule : foo`
				if j+2 < n && toks[j+1].kind == braceTokPunct && toks[j+1].text == ":" && toks[j+2].kind == braceTokIdent {
					finalIdx = j + 2
				}
				return j, finalIdx, true
			}
		}
	}
	return 0, 0, false
}

func braceSVPrevIsExternOrPure(toks []braceToken, idx int) bool {
	for k := idx - 1; k >= 0; k-- {
		if toks[k].kind == braceTokComment {
			continue
		}
		if toks[k].kind == braceTokIdent {
			switch toks[k].text {
			case "extern", "pure":
				return true
			case "virtual", "static", "automatic", "local", "protected":
				continue
			}
		}
		break
	}
	return false
}

func braceParseSVDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur, isExtern := braceSkipSVMods(toks, startIdx)
	if cur >= n || toks[cur].kind != braceTokIdent {
		return systemsDecl{}, 0, false
	}
	kw := toks[cur].text

	// 1. Keyword-delimited container blocks: module, interface, package, class, program, checker
	var endKw string
	switch kw {
	case "module":
		endKw = "endmodule"
	case "interface":
		endKw = "endinterface"
	case "package":
		endKw = "endpackage"
	case "class":
		endKw = "endclass"
	case "program":
		endKw = "endprogram"
	case "checker":
		endKw = "endchecker"
	}
	if endKw != "" {
		// Handle `typedef class Foo;` (forward class decl) — handled under typedef, not here.
		j := braceSkipComments(toks, cur+1)
		if j < n && toks[j].kind == braceTokIdent && (toks[j].text == "automatic" || toks[j].text == "static") {
			j = braceSkipComments(toks, j+1)
		}
		if j >= n || toks[j].kind != braceTokIdent {
			return systemsDecl{}, 0, false
		}
		name := toks[j].text
		headerSemi := braceFindSemiAtDepth0(toks, j+1)
		if headerSemi < 0 {
			return systemsDecl{}, 0, false
		}
		endKwIdx, finalIdx, ok := braceFindSVEndKeyword(toks, headerSemi+1, kw, endKw)
		if !ok {
			return systemsDecl{}, 0, false
		}
		headerRaw := strings.TrimRight(string(src[itemStart:toks[headerSemi].end]), " \t\r\n")
		closeRaw := strings.TrimSpace(string(src[toks[endKwIdx].start:toks[finalIdx].end]))
		key := kw + ":" + name
		meta := braceContainerMeta{
			lang:       braceLangSystemVerilog,
			kind:       kw,
			name:       name,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "",
			closeDelim: closeRaw,
			bodyStart:  toks[headerSemi].end,
			bodyEnd:    toks[endKwIdx].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, finalIdx, true
	}

	// 2. function / task
	if kw == "function" || kw == "task" {
		endWord := "endfunction"
		if kw == "task" {
			endWord = "endtask"
		}
		headerSemi := braceFindSemiAtDepth0(toks, cur+1)
		if headerSemi < 0 {
			return systemsDecl{}, 0, false
		}
		name := braceExtractSVCallableName(toks[cur+1 : headerSemi])
		if name == "" {
			return systemsDecl{}, 0, false
		}
		key := kw + ":" + name
		if isExtern || braceSVHasPureMod(toks, startIdx, cur) {
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, headerSemi, true
		}
		_, finalIdx, ok := braceFindSVEndKeyword(toks, headerSemi+1, kw, endWord)
		if !ok {
			return systemsDecl{}, 0, false
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, finalIdx, true
	}

	// 3. Member-level or top-level import
	if kw == "import" {
		semi := braceFindSemiAtDepth0(toks, cur+1)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		key := "import:" + braceNormalizeTokens(toks[cur+1:semi])
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	// 4. typedef ... name;
	if kw == "typedef" {
		semi := braceFindSemiAtDepth0(toks, cur+1)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		name := ""
		for k := semi - 1; k > cur; k-- {
			if toks[k].kind == braceTokPunct && toks[k].text == "]" {
				// Skip trailing unpacked array dims `[3:0]`
				depth := 0
				for k > cur {
					if toks[k].text == "]" {
						depth++
					} else if toks[k].text == "[" {
						depth--
						if depth == 0 {
							break
						}
					}
					k--
				}
				continue
			}
			if toks[k].kind == braceTokIdent {
				name = toks[k].text
				break
			}
		}
		if name == "" {
			return systemsDecl{}, 0, false
		}
		key := "typedef:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	// 5. localparam / parameter
	if kw == "localparam" || kw == "parameter" {
		semi := braceFindSemiAtDepth0(toks, cur+1)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		name := braceExtractSVDeclName(toks[cur+1 : semi])
		if name == "" {
			return systemsDecl{}, 0, false
		}
		key := "param:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	// 6. Member-only blocks: constraint, covergroup, clocking, property, sequence, modport, assign, always*, initial
	if isMember {
		switch kw {
		case "constraint":
			j := braceSkipComments(toks, cur+1)
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name := toks[j].text
			endTok, ok := braceScanSemiOrBraceEnd(toks, j+1)
			if !ok {
				return systemsDecl{}, 0, false
			}
			key := "constraint:" + name
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true

		case "covergroup", "clocking", "property", "sequence":
			endWord := "end" + kw
			if kw == "covergroup" {
				endWord = "endgroup"
			}
			j := braceSkipComments(toks, cur+1)
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name := toks[j].text
			_, finalIdx, ok := braceFindSVEndKeyword(toks, j+1, kw, endWord)
			if !ok {
				return systemsDecl{}, 0, false
			}
			key := kw + ":" + name
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, finalIdx, true

		case "modport":
			j := braceSkipComments(toks, cur+1)
			if j >= n || toks[j].kind != braceTokIdent {
				return systemsDecl{}, 0, false
			}
			name := toks[j].text
			semi := braceFindSemiAtDepth0(toks, j+1)
			if semi < 0 {
				return systemsDecl{}, 0, false
			}
			key := "modport:" + name
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true

		case "assign":
			semi := braceFindSemiAtDepth0(toks, cur+1)
			if semi < 0 {
				return systemsDecl{}, 0, false
			}
			eqIdx := -1
			for k := cur + 1; k < semi; k++ {
				if toks[k].kind == braceTokPunct && toks[k].text == "=" {
					eqIdx = k
					break
				}
			}
			if eqIdx <= cur+1 {
				return systemsDecl{}, 0, false
			}
			key := "assign:" + braceNormalizeTokens(toks[cur+1:eqIdx])
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true

		case "always_ff", "always_comb", "always_latch", "always", "initial":
			endTok, label, ok := braceScanSVProceduralBlock(toks, cur+1)
			if !ok {
				return systemsDecl{}, 0, false
			}
			key := kw
			if label != "" {
				key = kw + ":" + label
			}
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, endTok, true
		}

		// Signal / variable / net / port declaration ending in ';'
		semi := braceFindSemiAtDepth0(toks, cur)
		if semi < 0 {
			return systemsDecl{}, 0, false
		}
		name := braceExtractSVDeclName(toks[cur:semi])
		if name == "" {
			return systemsDecl{}, 0, false
		}
		key := "var:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	return systemsDecl{}, 0, false
}

func braceSVHasPureMod(toks []braceToken, startIdx, cur int) bool {
	for k := startIdx; k < cur; k++ {
		if toks[k].kind == braceTokIdent && toks[k].text == "pure" {
			return true
		}
	}
	return false
}

func braceExtractSVCallableName(header []braceToken) string {
	// Find first '(' at depth 0; name is the identifier (possibly Class::name) right before it.
	limit := len(header)
	depth := 0
	for i, tok := range header {
		if tok.kind == braceTokPunct {
			switch tok.text {
			case "[", "{":
				depth++
			case "]", "}":
				depth--
			case "(":
				if depth == 0 {
					limit = i
					goto found
				}
			}
		}
	}
found:
	for k := limit - 1; k >= 0; k-- {
		if header[k].kind == braceTokIdent {
			name := header[k].text
			// Include `Class::` prefix for out-of-block method definitions.
			if k >= 2 && header[k-1].kind == braceTokPunct && header[k-1].text == "::" && header[k-2].kind == braceTokIdent {
				name = header[k-2].text + "::" + name
			}
			return name
		}
	}
	return ""
}

func braceExtractSVDeclName(declToks []braceToken) string {
	// Stop at '=' (initializer) or ',' (first declared name) at depth 0.
	limit := len(declToks)
	depth := 0
	for i, tok := range declToks {
		if tok.kind == braceTokPunct {
			switch tok.text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case "=", ",":
				if depth == 0 {
					limit = i
					goto done
				}
			}
		}
	}
done:
	for k := limit - 1; k >= 0; k-- {
		if declToks[k].kind == braceTokPunct && declToks[k].text == "]" {
			depth := 0
			for k >= 0 {
				if declToks[k].text == "]" {
					depth++
				} else if declToks[k].text == "[" {
					depth--
					if depth == 0 {
						break
					}
				}
				k--
			}
			continue
		}
		if declToks[k].kind == braceTokIdent {
			return declToks[k].text
		}
	}
	return ""
}

func braceScanSVProceduralBlock(toks []braceToken, start int) (int, string, bool) {
	n := len(toks)
	j := start
	// Skip sensitivity list `@(...)` or `@*`.
	for j < n {
		if toks[j].kind == braceTokComment {
			j++
			continue
		}
		if toks[j].kind == braceTokPunct && toks[j].text == "@" {
			j = braceSkipComments(toks, j+1)
			if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
				after, ok := braceSkipBalanced(toks, j)
				if !ok {
					return 0, "", false
				}
				j = after
				continue
			}
			if j < n && toks[j].kind == braceTokPunct && toks[j].text == "*" {
				j++
				continue
			}
		}
		break
	}
	if j >= n {
		return 0, "", false
	}
	if toks[j].kind == braceTokIdent && toks[j].text == "begin" {
		label := ""
		if j+2 < n && toks[j+1].kind == braceTokPunct && toks[j+1].text == ":" && toks[j+2].kind == braceTokIdent {
			label = toks[j+2].text
		}
		_, finalIdx, ok := braceFindSVEndKeyword(toks, j+1, "begin", "end")
		if !ok {
			return 0, "", false
		}
		return finalIdx, label, true
	}
	semi := braceFindSemiAtDepth0(toks, j)
	if semi < 0 {
		return 0, "", false
	}
	return semi, "", true
}

// ---------------------------------------------------------------------------
// Devicetree Source (.dts)
// ---------------------------------------------------------------------------

func braceParseDTSDecl(src []byte, toks []braceToken, startIdx, itemStart int, isMember bool) (systemsDecl, int, bool) {
	n := len(toks)
	cur := braceSkipComments(toks, startIdx)
	if cur >= n {
		return systemsDecl{}, 0, false
	}

	// 1. Slash directives: `/delete-node/ ...;`, `/delete-property/ ...;`, `/omit-if-no-ref/`, or root node `/ { ... };`
	if toks[cur].kind == braceTokPunct && toks[cur].text == "/" {
		next := braceSkipComments(toks, cur+1)
		// Root node: `/ { ... };`
		if !isMember && next < n && toks[next].kind == braceTokPunct && toks[next].text == "{" {
			after, ok := braceSkipBalanced(toks, next)
			if !ok {
				return systemsDecl{}, 0, false
			}
			closeBrace := after - 1
			semi := braceSkipComments(toks, after)
			if semi >= n || toks[semi].kind != braceTokPunct || toks[semi].text != ";" {
				return systemsDecl{}, 0, false
			}
			headerRaw := strings.TrimRight(string(src[itemStart:toks[next].start]), " \t\r\n")
			meta := braceContainerMeta{
				lang:       braceLangDTS,
				kind:       "dts_root",
				name:       "/",
				headerRaw:  headerRaw,
				headerNorm: normalizeSystemsSrc(headerRaw),
				openDelim:  "{",
				closeDelim: "};",
				bodyStart:  toks[next].end,
				bodyEnd:    toks[closeBrace].start,
				src:        src,
				indent:     braceLineIndent(src, toks[startIdx].start),
			}
			return systemsDecl{key: "node:/", symbols: []string{"node:/"}, start: itemStart, meta: meta}, semi, true
		}

		// `/delete-node/ target;` or `/delete-property/ prop;` or `/omit-if-no-ref/ node { ... };`
		dirName, afterSlash, ok := braceScanDTSSlashDirective(toks, cur)
		if !ok {
			return systemsDecl{}, 0, false
		}
		switch dirName {
		case "delete-node", "delete-property":
			semi := braceFindSemiAtDepth0(toks, afterSlash)
			if semi < 0 {
				return systemsDecl{}, 0, false
			}
			target := braceNormalizeTokens(toks[afterSlash:semi])
			key := dirName + ":" + target
			return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
		case "omit-if-no-ref":
			cur = braceSkipComments(toks, afterSlash)
			if cur >= n {
				return systemsDecl{}, 0, false
			}
		default:
			return systemsDecl{}, 0, false
		}
	}

	// 2. Reference overlay node (top-level): `&uart0 { ... };` or `&{/soc/uart@1000} { ... };`
	if !isMember && toks[cur].kind == braceTokPunct && toks[cur].text == "&" {
		braceIdx := -1
		var target string
		j := braceSkipComments(toks, cur+1)
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "{" {
			// Path reference `&{/soc/uart@1000} { ... };`
			afterRef, ok := braceSkipBalanced(toks, j)
			if !ok {
				return systemsDecl{}, 0, false
			}
			target = "&" + braceNormalizeTokens(toks[j:afterRef])
			braceIdx = braceSkipComments(toks, afterRef)
		} else if j < n && toks[j].kind == braceTokIdent {
			target = "&" + toks[j].text
			braceIdx = braceSkipComments(toks, j+1)
		} else {
			return systemsDecl{}, 0, false
		}
		if braceIdx >= n || toks[braceIdx].kind != braceTokPunct || toks[braceIdx].text != "{" {
			return systemsDecl{}, 0, false
		}
		after, ok := braceSkipBalanced(toks, braceIdx)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeBrace := after - 1
		semi := braceSkipComments(toks, after)
		if semi >= n || toks[semi].kind != braceTokPunct || toks[semi].text != ";" {
			return systemsDecl{}, 0, false
		}
		headerRaw := strings.TrimRight(string(src[itemStart:toks[braceIdx].start]), " \t\r\n")
		key := "ref:" + target
		meta := braceContainerMeta{
			lang:       braceLangDTS,
			kind:       "dts_ref",
			name:       target,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "};",
			bodyStart:  toks[braceIdx].end,
			bodyEnd:    toks[closeBrace].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart, meta: meta}, semi, true
	}

	// 3. Optional label(s): `label: node@addr { ... };` (or `l1: l2: node@addr { ... };`)
	var labels []string
	j := cur
	for j+1 < n && toks[j].kind == braceTokIdent && toks[j+1].kind == braceTokPunct && toks[j+1].text == ":" {
		labels = append(labels, toks[j].text)
		j = braceSkipComments(toks, j+2)
	}

	// Scan DTS node or property name up to `{`, `=`, or `;`.
	name, afterName, ok := braceScanDTSName(src, toks, j)
	if !ok || name == "" {
		return systemsDecl{}, 0, false
	}
	afterName = braceSkipComments(toks, afterName)
	if afterName >= n || toks[afterName].kind != braceTokPunct {
		return systemsDecl{}, 0, false
	}

	// 3a. Node block: `[label:] name[@addr] { ... };`
	if toks[afterName].text == "{" {
		after, ok := braceSkipBalanced(toks, afterName)
		if !ok {
			return systemsDecl{}, 0, false
		}
		closeBrace := after - 1
		semi := braceSkipComments(toks, after)
		if semi >= n || toks[semi].kind != braceTokPunct || toks[semi].text != ";" {
			return systemsDecl{}, 0, false
		}
		headerRaw := strings.TrimRight(string(src[itemStart:toks[afterName].start]), " \t\r\n")
		key := "node:" + name
		syms := []string{key}
		for _, lbl := range labels {
			syms = append(syms, "label:"+lbl)
		}
		meta := braceContainerMeta{
			lang:       braceLangDTS,
			kind:       "dts_node",
			name:       name,
			headerRaw:  headerRaw,
			headerNorm: normalizeSystemsSrc(headerRaw),
			openDelim:  "{",
			closeDelim: "};",
			bodyStart:  toks[afterName].end,
			bodyEnd:    toks[closeBrace].start,
			src:        src,
			indent:     braceLineIndent(src, toks[startIdx].start),
		}
		return systemsDecl{key: key, symbols: syms, start: itemStart, meta: meta}, semi, true
	}

	// 3b. Property inside a node: `prop = value;` or boolean `prop;`
	if isMember && (toks[afterName].text == "=" || toks[afterName].text == ";") {
		semi := afterName
		if toks[afterName].text == "=" {
			semi = braceFindSemiAtDepth0(toks, afterName+1)
			if semi < 0 {
				return systemsDecl{}, 0, false
			}
		}
		key := "prop:" + name
		return systemsDecl{key: key, symbols: []string{key}, start: itemStart}, semi, true
	}

	return systemsDecl{}, 0, false
}

func braceScanDTSSlashDirective(toks []braceToken, slashIdx int) (string, int, bool) {
	n := len(toks)
	if slashIdx >= n || toks[slashIdx].kind != braceTokPunct || toks[slashIdx].text != "/" {
		return "", 0, false
	}
	j := slashIdx + 1
	var parts []string
	for j < n && !(toks[j].kind == braceTokPunct && toks[j].text == "/") {
		if toks[j].line != toks[slashIdx].line {
			return "", 0, false
		}
		parts = append(parts, toks[j].text)
		j++
	}
	if j >= n || toks[j].text != "/" {
		return "", 0, false
	}
	return strings.Join(parts, ""), j + 1, true
}

func braceScanDTSName(src []byte, toks []braceToken, start int) (string, int, bool) {
	n := len(toks)
	if start >= n {
		return "", 0, false
	}
	j := start
	for j < n {
		tok := toks[j]
		if tok.kind == braceTokComment {
			break
		}
		if tok.kind == braceTokPunct {
			switch tok.text {
			case "{", "=", ";", ":":
				goto done
			case "-", ",", ".", "+", "@", "#", "?":
				// Valid punctuation inside DTS property/node names.
			default:
				goto done
			}
		} else if tok.kind != braceTokIdent && tok.kind != braceTokNumber {
			goto done
		}
		// Require contiguous bytes (no whitespace inside a DTS property/node name).
		if j > start && tok.start != toks[j-1].end {
			break
		}
		j++
	}
done:
	if j == start {
		return "", 0, false
	}
	return string(src[toks[start].start:toks[j-1].end]), j, true
}

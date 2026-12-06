package merge

import (
	"sort"
	"strings"
)

func braceParseFile(src []byte, prof braceLangProfile) (*braceParsedFile, bool) {
	toks, ok := braceLex(src, prof)
	if !ok {
		return nil, false
	}
	res := &braceParsedFile{
		prof:       prof,
		src:        src,
		headerMeta: map[string]string{},
	}
	if braceHasPreprocHazard(toks, prof) {
		res.hasPreprocHazard = true
		return res, true
	}

	n := len(toks)
	// Strip optional trailing PHP "?>" token at EOF so decl parser never sees it.
	if prof.lang == braceLangPHP && n > 0 && toks[n-1].kind == braceTokPHPClose {
		res.trailingClose = "?>"
		n--
		toks = toks[:n]
	}

	idx, headerEnd, ok := braceParseHeader(src, toks, prof, res)
	if !ok {
		return nil, false
	}

	res.header = src[:headerEnd]
	res.importStart = headerEnd
	res.importEnd = headerEnd
	res.bodyOffset = headerEnd

	seenNonImport := false
	firstNonImportStart := len(src)
	seenKeys := map[string]struct{}{}

	for idx < n {
		commentStartIdx := idx
		for idx < n && toks[idx].kind == braceTokComment {
			idx++
		}
		if idx >= n {
			if seenNonImport {
				res.hasUnattached = true
			}
			break
		}

		// Skip stray top-level semicolons where legal.
		if toks[idx].kind == braceTokPunct && toks[idx].text == ";" {
			idx++
			continue
		}

		// Check if a stray preprocessor directive appeared mid-file.
		if toks[idx].kind == braceTokPreproc {
			if !seenNonImport && (prof.lang == braceLangSystemVerilog || prof.lang == braceLangDTS) {
				// Might be `include or #include — handled below.
			} else {
				res.hasPreprocHazard = true
				return res, true
			}
		}

		docStartIdx, itemStart := braceAttachLeadingComments(src, toks, commentStartIdx, idx)

		// Try parsing an import/use/export/part/include directive.
		if specs, nextIdx, stmtEnd, matched, parseOK := braceParseImportStmt(src, toks, idx, docStartIdx, prof); matched {
			if !parseOK {
				return nil, false
			}
			if seenNonImport {
				// Interleaved imports after declarations: fail safe.
				return nil, false
			}
			if res.hasImports && docStartIdx > commentStartIdx {
				// Floating comment inside import block: fail safe.
				return nil, false
			}
			if !res.hasImports {
				res.hasImports = true
				res.importStart = itemStart
				if itemStart > headerEnd {
					res.header = src[:itemStart]
				}
			}
			res.importEnd = stmtEnd
			res.imports = append(res.imports, specs...)
			idx = nextIdx
			continue
		}

		// In DTS, `/dts-v1/;` occasionally appears after `#include` lines.
		if prof.lang == braceLangDTS && !seenNonImport && braceIsDTSHeaderDirective(toks, idx) {
			nextIdx, endOff, ok := braceConsumeDTSHeaderDirective(src, toks, idx, res)
			if !ok {
				return nil, false
			}
			if res.hasImports {
				// Keep post-include /dts-v1/; in postImport (handled cleanly below).
				if firstNonImportStart == len(src) {
					res.importRaw = src[res.importStart:res.importEnd]
					res.bodyOffset = res.importEnd
				}
			} else {
				headerEnd = endOff
				res.header = src[:headerEnd]
				res.importStart = headerEnd
				res.importEnd = headerEnd
				res.bodyOffset = headerEnd
			}
			idx = nextIdx
			continue
		}

		// Top-level declaration.
		if !seenNonImport {
			seenNonImport = true
			firstNonImportStart = itemStart
			if res.hasImports {
				res.importRaw = src[res.importStart:res.importEnd]
				res.bodyOffset = res.importEnd
			} else {
				res.bodyOffset = headerEnd
			}
		} else if docStartIdx > commentStartIdx {
			res.hasUnattached = true
		}

		decl, endTokIdx, ok := braceParseTopDecl(src, toks, idx, itemStart, prof)
		if !ok {
			return nil, false
		}
		itemEnd := braceExtendToLineEnd(src, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		if nextIdx < n && toks[nextIdx].kind == braceTokComment && toks[nextIdx].start < itemEnd {
			nextIdx++
		}
		if _, dup := seenKeys[decl.key]; dup {
			res.hasDupKeys = true
		}
		seenKeys[decl.key] = struct{}{}
		decl.end = itemEnd
		decl.src = strings.TrimSpace(string(src[itemStart:itemEnd]))
		decl.normSrc = normalizeSystemsSrc(decl.src)
		res.decls = append(res.decls, decl)
		idx = nextIdx
	}

	if res.hasImports && !seenNonImport {
		res.importRaw = src[res.importStart:res.importEnd]
		res.bodyOffset = res.importEnd
	}
	if len(res.decls) > 0 && firstNonImportStart > res.bodyOffset {
		res.postImport = src[res.bodyOffset:firstNonImportStart]
	} else if len(res.decls) == 0 && len(src) > res.bodyOffset {
		end := len(src)
		if res.trailingClose != "" {
			if closePos := bytesLastIndexClosePHP(src); closePos >= res.bodyOffset {
				end = closePos
			}
		}
		res.postImport = src[res.bodyOffset:end]
	}
	return res, true
}

func bytesLastIndexClosePHP(src []byte) int {
	return strings.LastIndex(string(src), "?>")
}

// ---------------------------------------------------------------------------
// Header parsing per language
// ---------------------------------------------------------------------------

func braceParseHeader(src []byte, toks []braceToken, prof braceLangProfile, res *braceParsedFile) (int, int, bool) {
	n := len(toks)
	idx := 0
	headerEnd := 0

	// Helper: advance past leading standalone comments separated by blank lines
	// or comments directly preceding a header directive.
	consumeLeadingComments := func(isHeaderStart func(i int) bool) {
		for idx < n && toks[idx].kind == braceTokComment {
			// Record Solidity SPDX license identifier if present.
			if prof.lang == braceLangSolidity {
				if spdx, ok := braceExtractSPDX(toks[idx].text); ok {
					res.headerMeta["spdx"] = spdx
				}
			}
			j := idx
			for j < n && toks[j].kind == braceTokComment {
				if prof.lang == braceLangSolidity {
					if spdx, ok := braceExtractSPDX(toks[j].text); ok {
						res.headerMeta["spdx"] = spdx
					}
				}
				if j > idx && braceHasBlankLine(src, toks[j-1].end, toks[j].start) {
					break
				}
				j++
			}
			if j >= n {
				headerEnd = braceExtendToLineEnd(src, toks[j-1].end)
				idx = j
				return
			}
			if isHeaderStart != nil && isHeaderStart(j) {
				idx = j
				return
			}
			if braceHasBlankLine(src, toks[j-1].end, toks[j].start) {
				headerEnd = braceExtendToLineEnd(src, toks[j-1].end)
				idx = j
				continue
			}
			// Attached doc comment for the first import or declaration.
			return
		}
	}

	switch prof.lang {
	case braceLangPHP:
		if idx >= n || toks[idx].kind != braceTokPHPOpen {
			return 0, 0, false
		}
		headerEnd = braceExtendToLineEnd(src, toks[idx].end)
		idx++
		for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
			idx++
		}
		isPHPHeader := func(j int) bool {
			if j >= n || toks[j].kind != braceTokIdent {
				return false
			}
			return toks[j].text == "declare" || toks[j].text == "namespace"
		}
		for idx < n {
			consumeLeadingComments(isPHPHeader)
			if idx >= n || toks[idx].kind != braceTokIdent {
				break
			}
			if toks[idx].text == "declare" {
				semi := braceFindSemiAtDepth0(toks, idx+1)
				if semi < 0 {
					return 0, 0, false
				}
				norm := braceNormalizeTokens(toks[idx : semi+1])
				res.headerMeta["declare"] = res.headerMeta["declare"] + ";" + norm
				headerEnd = braceExtendToLineEnd(src, toks[semi].end)
				idx = semi + 1
				for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
					idx++
				}
				continue
			}
			if toks[idx].text == "namespace" {
				// Reject braced `namespace Foo { ... }` in header (fail safe).
				semi := -1
				for j := idx + 1; j < n; j++ {
					if toks[j].kind == braceTokPunct {
						if toks[j].text == ";" {
							semi = j
							break
						}
						if toks[j].text == "{" {
							return 0, 0, false
						}
					}
				}
				if semi < 0 {
					return 0, 0, false
				}
				res.headerMeta["namespace"] = braceNormalizeTokens(toks[idx+1 : semi])
				headerEnd = braceExtendToLineEnd(src, toks[semi].end)
				idx = semi + 1
				for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
					idx++
				}
				continue
			}
			break
		}

	case braceLangKotlin:
		isKtHeader := func(j int) bool {
			if j >= n {
				return false
			}
			if toks[j].kind == braceTokIdent && toks[j].text == "package" {
				return true
			}
			// @file:... file-level annotation
			if toks[j].kind == braceTokPunct && toks[j].text == "@" && j+2 < n &&
				toks[j+1].kind == braceTokIdent && toks[j+1].text == "file" &&
				toks[j+2].kind == braceTokPunct && toks[j+2].text == ":" {
				return true
			}
			return false
		}
		for idx < n {
			consumeLeadingComments(isKtHeader)
			if idx >= n {
				break
			}
			// File-level annotation @file:JvmName("...") or @file:[...]
			if toks[idx].kind == braceTokPunct && toks[idx].text == "@" && idx+2 < n &&
				toks[idx+1].kind == braceTokIdent && toks[idx+1].text == "file" &&
				toks[idx+2].kind == braceTokPunct && toks[idx+2].text == ":" {
				after, ok := braceSkipKotlinAnnotation(toks, idx)
				if !ok {
					return 0, 0, false
				}
				headerEnd = braceExtendToLineEnd(src, toks[after-1].end)
				idx = after
				for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
					idx++
				}
				continue
			}
			if toks[idx].kind == braceTokIdent && toks[idx].text == "package" {
				endIdx, pkgPath, ok := braceScanDottedPathOnLine(toks, idx+1, true)
				if !ok || pkgPath == "" {
					return 0, 0, false
				}
				res.headerMeta["package"] = pkgPath
				headerEnd = braceExtendToLineEnd(src, toks[endIdx].end)
				idx = endIdx + 1
				for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
					idx++
				}
				break
			}
			break
		}

	case braceLangScala:
		isScalaHeader := func(j int) bool {
			if j >= n || toks[j].kind != braceTokIdent || toks[j].text != "package" {
				return false
			}
			// Do not consume `package object Foo` as a header directive.
			next := braceSkipComments(toks, j+1)
			if next < n && toks[next].kind == braceTokIdent && toks[next].text == "object" {
				return false
			}
			return true
		}
		var pkgs []string
		for idx < n {
			consumeLeadingComments(isScalaHeader)
			if !isScalaHeader(idx) {
				break
			}
			endIdx, pkgPath, ok := braceScanDottedPathOnLine(toks, idx+1, true)
			if !ok || pkgPath == "" {
				return 0, 0, false
			}
			// If followed by '{' on the same or next token (braced package), fail safe.
			check := braceSkipComments(toks, endIdx+1)
			if check < n && toks[check].kind == braceTokPunct && toks[check].text == "{" {
				return 0, 0, false
			}
			pkgs = append(pkgs, pkgPath)
			headerEnd = braceExtendToLineEnd(src, toks[endIdx].end)
			idx = endIdx + 1
			for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
				idx++
			}
		}
		if len(pkgs) > 0 {
			res.headerMeta["package"] = strings.Join(pkgs, ".")
		}

	case braceLangDart:
		isDartHeader := func(j int) bool {
			if j >= n || toks[j].kind != braceTokIdent {
				return false
			}
			if toks[j].text == "library" {
				return true
			}
			if toks[j].text == "part" {
				next := braceSkipComments(toks, j+1)
				return next < n && toks[next].kind == braceTokIdent && toks[next].text == "of"
			}
			return false
		}
		for idx < n {
			consumeLeadingComments(isDartHeader)
			if !isDartHeader(idx) {
				break
			}
			semi := braceFindSemiAtDepth0(toks, idx+1)
			if semi < 0 {
				return 0, 0, false
			}
			if toks[idx].text == "library" {
				res.headerMeta["library"] = braceNormalizeTokens(toks[idx+1 : semi])
			} else {
				res.headerMeta["part_of"] = braceNormalizeTokens(toks[idx+1 : semi])
			}
			headerEnd = braceExtendToLineEnd(src, toks[semi].end)
			idx = semi + 1
			for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
				idx++
			}
		}

	case braceLangSolidity:
		isSolHeader := func(j int) bool {
			return j < n && toks[j].kind == braceTokIdent && toks[j].text == "pragma"
		}
		for idx < n {
			consumeLeadingComments(isSolHeader)
			if !isSolHeader(idx) {
				break
			}
			semi := braceFindSemiAtDepth0(toks, idx+1)
			if semi < 0 {
				return 0, 0, false
			}
			norm := braceNormalizeTokens(toks[idx : semi+1])
			res.headerPragmas = append(res.headerPragmas, norm)
			kind := "generic"
			if idx+1 < semi && toks[idx+1].kind == braceTokIdent {
				kind = toks[idx+1].text
			}
			res.headerMeta["pragma:"+kind] = norm
			headerEnd = braceExtendToLineEnd(src, toks[semi].end)
			idx = semi + 1
			for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
				if spdx, ok := braceExtractSPDX(toks[idx].text); ok {
					res.headerMeta["spdx"] = spdx
				}
				idx++
			}
		}

	case braceLangQML:
		isQMLHeader := func(j int) bool {
			return j < n && toks[j].kind == braceTokIdent && toks[j].text == "pragma"
		}
		for idx < n {
			consumeLeadingComments(isQMLHeader)
			if !isQMLHeader(idx) {
				break
			}
			line := toks[idx].line
			endIdx := idx
			for endIdx+1 < n && toks[endIdx+1].line == line && toks[endIdx+1].kind != braceTokComment {
				endIdx++
			}
			norm := braceNormalizeTokens(toks[idx : endIdx+1])
			res.headerPragmas = append(res.headerPragmas, norm)
			res.headerMeta["pragma:"+norm] = norm
			headerEnd = braceExtendToLineEnd(src, toks[endIdx].end)
			idx = endIdx + 1
			for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
				idx++
			}
		}

	case braceLangSystemVerilog:
		isSVHeader := func(j int) bool {
			if j >= n || toks[j].kind != braceTokPreproc {
				return false
			}
			switch toks[j].directive {
			case "timescale", "default_nettype", "celldefine", "endcelldefine", "resetall", "begin_keywords", "end_keywords":
				return true
			}
			return false
		}
		for idx < n {
			consumeLeadingComments(isSVHeader)
			if !isSVHeader(idx) {
				break
			}
			norm := strings.TrimSpace(toks[idx].text)
			res.headerPragmas = append(res.headerPragmas, norm)
			res.headerMeta["sv:"+toks[idx].directive] = norm
			headerEnd = braceExtendToLineEnd(src, toks[idx].end)
			idx++
			for idx < n && toks[idx].kind == braceTokComment && toks[idx].start < headerEnd {
				idx++
			}
		}

	case braceLangDTS:
		for idx < n {
			consumeLeadingComments(func(j int) bool {
				return braceIsDTSHeaderDirective(toks, j)
			})
			if !braceIsDTSHeaderDirective(toks, idx) {
				break
			}
			nextIdx, endOff, ok := braceConsumeDTSHeaderDirective(src, toks, idx, res)
			if !ok {
				return 0, 0, false
			}
			headerEnd = endOff
			idx = nextIdx
		}

	default:
		// Swift, Gleam: standalone leading comments belong in header.
		consumeLeadingComments(nil)
	}

	return idx, headerEnd, true
}

func braceExtractSPDX(comment string) (string, bool) {
	lower := strings.ToLower(comment)
	pos := strings.Index(lower, "spdx-license-identifier:")
	if pos < 0 {
		return "", false
	}
	val := strings.TrimSpace(comment[pos+len("spdx-license-identifier:"):])
	val = strings.TrimSuffix(val, "*/")
	return strings.TrimSpace(val), true
}

func braceIsDTSHeaderDirective(toks []braceToken, idx int) bool {
	n := len(toks)
	if idx+2 >= n || toks[idx].kind != braceTokPunct || toks[idx].text != "/" {
		return false
	}
	// Match /dts-v1/, /plugin/, /memreserve/
	j := idx + 1
	var parts []string
	for j < n && !(toks[j].kind == braceTokPunct && toks[j].text == "/") {
		if toks[j].line != toks[idx].line {
			return false
		}
		parts = append(parts, toks[j].text)
		j++
	}
	if j >= n || toks[j].text != "/" {
		return false
	}
	name := strings.Join(parts, "")
	return name == "dts-v1" || name == "plugin" || name == "memreserve"
}

func braceConsumeDTSHeaderDirective(src []byte, toks []braceToken, idx int, res *braceParsedFile) (int, int, bool) {
	n := len(toks)
	semi := braceFindSemiAtDepth0(toks, idx)
	if semi < 0 {
		return 0, 0, false
	}
	norm := braceNormalizeTokens(toks[idx : semi+1])
	res.headerPragmas = append(res.headerPragmas, norm)
	res.headerMeta["dts:"+norm] = norm
	endOff := braceExtendToLineEnd(src, toks[semi].end)
	nextIdx := semi + 1
	for nextIdx < n && toks[nextIdx].kind == braceTokComment && toks[nextIdx].start < endOff {
		nextIdx++
	}
	return nextIdx, endOff, true
}

func braceFindSemiAtDepth0(toks []braceToken, start int) int {
	depth := 0
	for j := start; j < len(toks); j++ {
		if toks[j].kind == braceTokPunct {
			switch toks[j].text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ";":
				if depth == 0 {
					return j
				}
			}
		}
	}
	return -1
}

// braceScanDottedPathOnLine scans `a.b.c` (with optional trailing `;` and optional `.*` / `._`) on a single line.
func braceScanDottedPathOnLine(toks []braceToken, start int, allowSemi bool) (int, string, bool) {
	n := len(toks)
	if start >= n {
		return 0, "", false
	}
	line := toks[start].line
	j := start
	var parts []string
	for j < n && toks[j].line == line {
		if toks[j].kind == braceTokComment {
			break
		}
		if toks[j].kind == braceTokPunct && toks[j].text == ";" {
			if allowSemi {
				j++
			}
			break
		}
		if toks[j].kind == braceTokIdent && (toks[j].text == "as" || toks[j].text == "import" || toks[j].text == "package") {
			break
		}
		if toks[j].kind == braceTokIdent || (toks[j].kind == braceTokPunct && (toks[j].text == "." || toks[j].text == "*")) {
			parts = append(parts, toks[j].text)
			j++
			continue
		}
		break
	}
	if len(parts) == 0 {
		return 0, "", false
	}
	return j - 1, strings.Join(parts, ""), true
}

// ---------------------------------------------------------------------------
// Import / Use / Export / Part / Include parsing per language
// ---------------------------------------------------------------------------

func braceParseImportStmt(src []byte, toks []braceToken, idx, docStartIdx int, prof braceLangProfile) ([]braceImportSpec, int, int, bool, bool) {
	n := len(toks)
	if idx >= n {
		return nil, 0, 0, false, false
	}

	var docStr string
	if docStartIdx < idx {
		docStr = strings.TrimSpace(string(src[toks[docStartIdx].start:toks[idx-1].end]))
	}

	finishStmt := func(endTokIdx int) (int, int, string) {
		stmtEnd := braceExtendToLineEnd(src, toks[endTokIdx].end)
		nextIdx := endTokIdx + 1
		var trailing string
		if nextIdx < n && toks[nextIdx].kind == braceTokComment && toks[nextIdx].start < stmtEnd {
			trailing = strings.TrimSpace(toks[nextIdx].text)
			nextIdx++
		}
		return nextIdx, stmtEnd, trailing
	}

	switch prof.lang {
	case braceLangKotlin:
		if toks[idx].kind != braceTokIdent || toks[idx].text != "import" {
			return nil, 0, 0, false, false
		}
		line := toks[idx].line
		j := idx + 1
		var pathParts []string
		for j < n && toks[j].line == line && toks[j].kind != braceTokComment {
			if toks[j].kind == braceTokPunct && toks[j].text == ";" {
				break
			}
			if toks[j].kind == braceTokIdent && toks[j].text == "as" {
				break
			}
			if toks[j].kind == braceTokIdent || (toks[j].kind == braceTokPunct && (toks[j].text == "." || toks[j].text == "*")) {
				pathParts = append(pathParts, toks[j].text)
				j++
				continue
			}
			return nil, 0, 0, true, false
		}
		impPath := strings.Join(pathParts, "")
		if impPath == "" {
			return nil, 0, 0, true, false
		}
		alias := ""
		if j < n && toks[j].line == line && toks[j].kind == braceTokIdent && toks[j].text == "as" {
			j++
			if j >= n || toks[j].line != line || toks[j].kind != braceTokIdent {
				return nil, 0, 0, true, false
			}
			alias = toks[j].text
			j++
		}
		hasSemi := false
		if j < n && toks[j].line == line && toks[j].kind == braceTokPunct && toks[j].text == ";" {
			hasSemi = true
			j++
		}
		endTok := j - 1
		nextIdx, stmtEnd, trailing := finishStmt(endTok)
		raw := "import " + impPath
		if alias != "" {
			raw += " as " + alias
		}
		if hasSemi {
			raw += ";"
		}
		spec := braceImportSpec{
			group:      0,
			kind:       "import",
			key:        "import:" + impPath + "|as:" + alias,
			modulePath: impPath,
			alias:      alias,
			raw:        raw,
			doc:        docStr,
			comment:    trailing,
		}
		if strings.HasSuffix(impPath, ".*") {
			spec.wildcardScope = strings.TrimSuffix(impPath, ".*")
		} else if alias != "" {
			spec.localNames = []string{alias}
		} else {
			spec.localNames = []string{braceLastSegment(impPath, ".")}
		}
		return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true

	case braceLangSwift:
		// Optional attributes (@testable, @_exported, @_implementationOnly) & visibility before `import`.
		j := idx
		line := toks[idx].line
		for j < n && toks[j].line == line {
			if toks[j].kind == braceTokPunct && toks[j].text == "@" && j+1 < n && toks[j+1].kind == braceTokIdent {
				j += 2
				if j < n && toks[j].kind == braceTokPunct && toks[j].text == "(" {
					after, ok := braceSkipBalanced(toks, j)
					if !ok {
						return nil, 0, 0, false, false
					}
					j = after
				}
				continue
			}
			if toks[j].kind == braceTokIdent {
				switch toks[j].text {
				case "public", "internal", "package", "private", "fileprivate":
					j++
					continue
				}
			}
			break
		}
		if j >= n || toks[j].kind != braceTokIdent || toks[j].text != "import" {
			return nil, 0, 0, false, false
		}
		endIdx := j
		for endIdx+1 < n && toks[endIdx+1].line == line && toks[endIdx+1].kind != braceTokComment {
			endIdx++
		}
		if endIdx == j {
			return nil, 0, 0, true, false
		}
		nextIdx, stmtEnd, trailing := finishStmt(endIdx)
		raw := strings.TrimSpace(string(src[toks[idx].start:toks[endIdx].end]))
		key := "import:" + braceNormalizeTokens(toks[idx:endIdx+1])
		spec := braceImportSpec{
			group:   0,
			kind:    "import",
			key:     key,
			raw:     raw,
			doc:     docStr,
			comment: trailing,
		}
		return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true

	case braceLangDart:
		if toks[idx].kind != braceTokIdent {
			return nil, 0, 0, false, false
		}
		kw := toks[idx].text
		if kw != "import" && kw != "export" && kw != "part" {
			return nil, 0, 0, false, false
		}
		if kw == "part" {
			next := braceSkipComments(toks, idx+1)
			if next < n && toks[next].kind == braceTokIdent && toks[next].text == "of" {
				return nil, 0, 0, false, false
			}
		}
		semi := braceFindSemiAtDepth0(toks, idx+1)
		if semi < 0 {
			return nil, 0, 0, true, false
		}
		uriIdx := braceSkipComments(toks, idx+1)
		if uriIdx >= semi || toks[uriIdx].kind != braceTokString {
			return nil, 0, 0, true, false
		}
		uri := toks[uriIdx].text
		alias := ""
		for k := uriIdx + 1; k < semi; k++ {
			if toks[k].kind == braceTokIdent && toks[k].text == "as" && k+1 < semi && toks[k+1].kind == braceTokIdent {
				alias = toks[k+1].text
			}
		}
		nextIdx, stmtEnd, trailing := finishStmt(semi)
		raw := strings.TrimSpace(string(src[toks[idx].start:toks[semi].end]))
		grp := 0
		if kw == "export" {
			grp = 1
		} else if kw == "part" {
			grp = 2
		}
		// Key by kind + URI + alias so concurrent show/hide edits to the same URI collide safely.
		key := kw + ":" + uri + "|as:" + alias
		spec := braceImportSpec{
			group:      grp,
			kind:       kw,
			key:        key,
			modulePath: uri,
			alias:      alias,
			raw:        raw,
			doc:        docStr,
			comment:    trailing,
		}
		if alias != "" {
			spec.localNames = []string{alias}
		}
		return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true

	case braceLangScala:
		if toks[idx].kind != braceTokIdent || toks[idx].text != "import" {
			return nil, 0, 0, false, false
		}
		line := toks[idx].line
		j := idx + 1
		// Scan path tokens up to '{', 'as', newline, ';', or comment.
		var pathParts []string
		for j < n && toks[j].line == line && toks[j].kind != braceTokComment {
			if toks[j].kind == braceTokPunct && (toks[j].text == ";" || toks[j].text == "{") {
				break
			}
			if toks[j].kind == braceTokIdent && toks[j].text == "as" {
				break
			}
			if toks[j].kind == braceTokPunct && toks[j].text == "," {
				// Multi-import on a single line `import a.B, c.D` -> fail safe for now.
				return nil, 0, 0, true, false
			}
			pathParts = append(pathParts, toks[j].text)
			j++
		}
		basePath := strings.Join(pathParts, "")
		if basePath == "" {
			return nil, 0, 0, true, false
		}
		if j < n && toks[j].kind == braceTokPunct && toks[j].text == "{" {
			afterBrace, ok := braceSkipBalanced(toks, j)
			if !ok {
				return nil, 0, 0, true, false
			}
			closeIdx := afterBrace - 1
			endTok := closeIdx
			if endTok+1 < n && toks[endTok+1].line == toks[endTok].line && toks[endTok+1].kind == braceTokPunct && toks[endTok+1].text == ";" {
				endTok++
			}
			// Parse comma-separated selective items inside { ... }.
			items, localNames, hasWildcard, ok := braceParseSelectiveItems(toks[j+1:closeIdx], braceLangScala)
			if !ok {
				return nil, 0, 0, true, false
			}
			modPath := strings.TrimSuffix(basePath, ".")
			nextIdx, stmtEnd, trailing := finishStmt(endTok)
			raw := strings.TrimSpace(string(src[toks[idx].start:toks[endTok].end]))
			spec := braceImportSpec{
				group:      0,
				kind:       "import",
				key:        "import:sel:" + modPath,
				modulePath: modPath,
				selective:  items,
				localNames: localNames,
				raw:        raw,
				doc:        docStr,
				comment:    trailing,
			}
			if hasWildcard {
				spec.wildcardScope = modPath
				spec.selective = nil // do not auto-merge selective braces containing wildcard
				spec.key = "import:wild:" + braceNormalizeTokens(toks[idx:endTok+1])
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		alias := ""
		if j < n && toks[j].line == line && toks[j].kind == braceTokIdent && toks[j].text == "as" {
			j++
			if j >= n || toks[j].line != line || toks[j].kind != braceTokIdent {
				return nil, 0, 0, true, false
			}
			alias = toks[j].text
			j++
		}
		if j < n && toks[j].line == line && toks[j].kind == braceTokPunct && toks[j].text == ";" {
			j++
		}
		endTok := j - 1
		nextIdx, stmtEnd, trailing := finishStmt(endTok)
		raw := strings.TrimSpace(string(src[toks[idx].start:toks[endTok].end]))
		spec := braceImportSpec{
			group:      0,
			kind:       "import",
			key:        "import:" + basePath + "|as:" + alias,
			modulePath: basePath,
			alias:      alias,
			raw:        raw,
			doc:        docStr,
			comment:    trailing,
		}
		if strings.HasSuffix(basePath, "._") || strings.HasSuffix(basePath, ".*") {
			spec.wildcardScope = basePath[:len(basePath)-2]
		} else if alias != "" {
			spec.localNames = []string{alias}
		} else {
			spec.localNames = []string{braceLastSegment(basePath, ".")}
		}
		return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true

	case braceLangPHP:
		if toks[idx].kind != braceTokIdent || toks[idx].text != "use" {
			return nil, 0, 0, false, false
		}
		semi := braceFindSemiAtDepth0(toks, idx+1)
		if semi < 0 {
			return nil, 0, 0, true, false
		}
		j := braceSkipComments(toks, idx+1)
		useKind := ""
		grp := 0
		if j < semi && toks[j].kind == braceTokIdent && (toks[j].text == "function" || toks[j].text == "const") {
			useKind = toks[j].text
			if useKind == "function" {
				grp = 1
			} else {
				grp = 2
			}
			j = braceSkipComments(toks, j+1)
		}
		nextIdx, stmtEnd, trailing := finishStmt(semi)
		specs, ok := braceParsePHPUseItems(toks[j:semi], useKind, grp, docStr, trailing)
		if !ok {
			return nil, 0, 0, true, false
		}
		return specs, nextIdx, stmtEnd, true, true

	case braceLangSolidity:
		if toks[idx].kind != braceTokIdent || toks[idx].text != "import" {
			return nil, 0, 0, false, false
		}
		semi := braceFindSemiAtDepth0(toks, idx+1)
		if semi < 0 {
			return nil, 0, 0, true, false
		}
		nextIdx, stmtEnd, trailing := finishStmt(semi)
		raw := strings.TrimSpace(string(src[toks[idx].start:toks[semi].end]))
		j := braceSkipComments(toks, idx+1)
		if j >= semi {
			return nil, 0, 0, true, false
		}
		// Form 1: import "path"; or import "path" as Alias;
		if toks[j].kind == braceTokString {
			modPath := toks[j].text
			alias := ""
			k := braceSkipComments(toks, j+1)
			if k < semi && toks[k].kind == braceTokIdent && toks[k].text == "as" {
				k = braceSkipComments(toks, k+1)
				if k >= semi || toks[k].kind != braceTokIdent {
					return nil, 0, 0, true, false
				}
				alias = toks[k].text
			}
			spec := braceImportSpec{
				group:      0,
				kind:       "import",
				key:        "import:path:" + modPath + "|as:" + alias,
				modulePath: modPath,
				alias:      alias,
				raw:        raw,
				doc:        docStr,
				comment:    trailing,
			}
			if alias != "" {
				spec.localNames = []string{alias}
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		// Form 2: import * as Alias from "path";
		if toks[j].kind == braceTokPunct && toks[j].text == "*" {
			alias := ""
			modPath := ""
			for k := j + 1; k < semi; k++ {
				if toks[k].kind == braceTokIdent && toks[k].text == "as" && k+1 < semi && toks[k+1].kind == braceTokIdent {
					alias = toks[k+1].text
				}
				if toks[k].kind == braceTokString {
					modPath = toks[k].text
				}
			}
			if alias == "" || modPath == "" {
				return nil, 0, 0, true, false
			}
			spec := braceImportSpec{
				group:      0,
				kind:       "import",
				key:        "import:star:" + modPath + "|as:" + alias,
				modulePath: modPath,
				alias:      alias,
				localNames: []string{alias},
				raw:        raw,
				doc:        docStr,
				comment:    trailing,
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		// Form 3: import {A, B as C} from "path";
		if toks[j].kind == braceTokPunct && toks[j].text == "{" {
			afterBrace, ok := braceSkipBalanced(toks, j)
			if !ok || afterBrace >= semi {
				return nil, 0, 0, true, false
			}
			closeIdx := afterBrace - 1
			items, localNames, _, ok := braceParseSelectiveItems(toks[j+1:closeIdx], braceLangSolidity)
			if !ok {
				return nil, 0, 0, true, false
			}
			k := braceSkipComments(toks, afterBrace)
			if k >= semi || toks[k].kind != braceTokIdent || toks[k].text != "from" {
				return nil, 0, 0, true, false
			}
			k = braceSkipComments(toks, k+1)
			if k >= semi || toks[k].kind != braceTokString {
				return nil, 0, 0, true, false
			}
			modPath := toks[k].text
			spec := braceImportSpec{
				group:      0,
				kind:       "import",
				key:        "import:sel:" + modPath,
				modulePath: modPath,
				selective:  items,
				localNames: localNames,
				raw:        raw,
				doc:        docStr,
				comment:    trailing,
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		return nil, 0, 0, true, false

	case braceLangGleam:
		if toks[idx].kind != braceTokIdent || toks[idx].text != "import" {
			return nil, 0, 0, false, false
		}
		line := toks[idx].line
		j := idx + 1
		var modParts []string
		for j < n && toks[j].line == line && toks[j].kind != braceTokComment {
			if toks[j].kind == braceTokPunct && toks[j].text == "." {
				break
			}
			if toks[j].kind == braceTokIdent && toks[j].text == "as" {
				break
			}
			if toks[j].kind == braceTokIdent || (toks[j].kind == braceTokPunct && toks[j].text == "/") {
				modParts = append(modParts, toks[j].text)
				j++
				continue
			}
			return nil, 0, 0, true, false
		}
		modPath := strings.Join(modParts, "")
		if modPath == "" {
			return nil, 0, 0, true, false
		}
		var selective []string
		var localNames []string
		if j+1 < n && toks[j].kind == braceTokPunct && toks[j].text == "." && toks[j+1].kind == braceTokPunct && toks[j+1].text == "{" {
			afterBrace, ok := braceSkipBalanced(toks, j+1)
			if !ok {
				return nil, 0, 0, true, false
			}
			closeIdx := afterBrace - 1
			items, locals, _, ok := braceParseSelectiveItems(toks[j+2:closeIdx], braceLangGleam)
			if !ok {
				return nil, 0, 0, true, false
			}
			selective = items
			localNames = append(localNames, locals...)
			j = afterBrace
		}
		alias := ""
		if j < n && toks[j].line == toks[j-1].line && toks[j].kind == braceTokIdent && toks[j].text == "as" {
			j++
			if j >= n || toks[j].kind != braceTokIdent {
				return nil, 0, 0, true, false
			}
			alias = toks[j].text
			j++
		}
		endTok := j - 1
		nextIdx, stmtEnd, trailing := finishStmt(endTok)
		raw := strings.TrimSpace(string(src[toks[idx].start:toks[endTok].end]))
		if alias != "" {
			localNames = append(localNames, "mod:"+alias)
		} else {
			localNames = append(localNames, "mod:"+braceLastSegment(modPath, "/"))
		}
		spec := braceImportSpec{
			group:      0,
			kind:       "import",
			key:        "import:" + modPath,
			modulePath: modPath,
			selective:  selective,
			alias:      alias,
			localNames: localNames,
			raw:        raw,
			doc:        docStr,
			comment:    trailing,
		}
		return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true

	case braceLangQML:
		if toks[idx].kind != braceTokIdent || toks[idx].text != "import" {
			return nil, 0, 0, false, false
		}
		line := toks[idx].line
		endTok := idx
		for endTok+1 < n && toks[endTok+1].line == line && toks[endTok+1].kind != braceTokComment {
			endTok++
		}
		if endTok == idx {
			return nil, 0, 0, true, false
		}
		alias := ""
		for k := idx + 1; k < endTok; k++ {
			if toks[k].kind == braceTokIdent && toks[k].text == "as" && k+1 <= endTok && toks[k+1].kind == braceTokIdent {
				alias = toks[k+1].text
			}
		}
		nextIdx, stmtEnd, trailing := finishStmt(endTok)
		raw := strings.TrimSpace(string(src[toks[idx].start:toks[endTok].end]))
		key := "import:" + braceNormalizeTokens(toks[idx+1:endTok+1])
		spec := braceImportSpec{
			group:   0,
			kind:    "import",
			key:     key,
			alias:   alias,
			raw:     raw,
			doc:     docStr,
			comment: trailing,
		}
		if alias != "" {
			spec.localNames = []string{alias}
		}
		return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true

	case braceLangSystemVerilog:
		if toks[idx].kind == braceTokPreproc && toks[idx].directive == "include" {
			nextIdx, stmtEnd, trailing := finishStmt(idx)
			raw := strings.TrimSpace(toks[idx].text)
			spec := braceImportSpec{
				group:   0,
				kind:    "include",
				key:     "include:" + strings.Join(strings.Fields(raw), " "),
				raw:     raw,
				doc:     docStr,
				comment: trailing,
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		if toks[idx].kind == braceTokIdent && toks[idx].text == "import" {
			semi := braceFindSemiAtDepth0(toks, idx+1)
			if semi < 0 {
				return nil, 0, 0, true, false
			}
			nextIdx, stmtEnd, trailing := finishStmt(semi)
			raw := strings.TrimSpace(string(src[toks[idx].start:toks[semi].end]))
			norm := braceNormalizeTokens(toks[idx+1 : semi])
			spec := braceImportSpec{
				group:   1,
				kind:    "sv_import",
				key:     "sv_import:" + norm,
				raw:     raw,
				doc:     docStr,
				comment: trailing,
			}
			if strings.HasSuffix(norm, "::*") {
				spec.wildcardScope = strings.TrimSuffix(norm, "::*")
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		return nil, 0, 0, false, false

	case braceLangDTS:
		if toks[idx].kind == braceTokPreproc && toks[idx].directive == "include" {
			nextIdx, stmtEnd, trailing := finishStmt(idx)
			raw := strings.TrimSpace(toks[idx].text)
			spec := braceImportSpec{
				group:   0,
				kind:    "include",
				key:     "include:" + strings.Join(strings.Fields(raw), " "),
				raw:     raw,
				doc:     docStr,
				comment: trailing,
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		// /include/ "file.dtsi"
		if idx+3 < n && toks[idx].kind == braceTokPunct && toks[idx].text == "/" &&
			toks[idx+1].kind == braceTokIdent && toks[idx+1].text == "include" &&
			toks[idx+2].kind == braceTokPunct && toks[idx+2].text == "/" &&
			toks[idx+3].kind == braceTokString {
			endTok := idx + 3
			nextIdx, stmtEnd, trailing := finishStmt(endTok)
			raw := strings.TrimSpace(string(src[toks[idx].start:toks[endTok].end]))
			spec := braceImportSpec{
				group:   1,
				kind:    "dts_include",
				key:     "dts_include:" + toks[idx+3].text,
				raw:     raw,
				doc:     docStr,
				comment: trailing,
			}
			return []braceImportSpec{spec}, nextIdx, stmtEnd, true, true
		}
		return nil, 0, 0, false, false
	}

	return nil, 0, 0, false, false
}

func braceParsePHPUseItems(toks []braceToken, useKind string, grp int, docStr, trailing string) ([]braceImportSpec, bool) {
	if len(toks) == 0 {
		return nil, false
	}
	// Check for PHP grouped use: Foo\Bar\{Baz, Qux as Quux}
	openBrace := -1
	for i, tok := range toks {
		if tok.kind == braceTokComment {
			return nil, false // inner comments inside use stmt: fail safe
		}
		if tok.kind == braceTokPunct && tok.text == "{" {
			openBrace = i
			break
		}
	}
	prefix := "use "
	if useKind != "" {
		prefix = "use " + useKind + " "
	}
	buildSpec := func(fqn, alias string) braceImportSpec {
		fqn = strings.TrimPrefix(fqn, `\`)
		raw := prefix + fqn
		if alias != "" {
			raw += " as " + alias
		}
		raw += ";"
		local := alias
		if local == "" {
			local = braceLastSegment(fqn, `\`)
		}
		// PHP class/function names are case-insensitive; constants are case-sensitive.
		localKey := useKind + ":" + strings.ToLower(local)
		if useKind == "const" {
			localKey = "const:" + local
		}
		return braceImportSpec{
			group:      grp,
			kind:       "use:" + useKind,
			key:        "use:" + useKind + ":" + fqn + "|as:" + alias,
			modulePath: fqn,
			alias:      alias,
			localNames: []string{localKey},
			raw:        raw,
			doc:        docStr,
			comment:    trailing,
		}
	}

	if openBrace >= 0 {
		closeBrace := len(toks) - 1
		if toks[closeBrace].kind != braceTokPunct || toks[closeBrace].text != "}" {
			return nil, false
		}
		basePrefix := braceJoinPHPPath(toks[:openBrace])
		if basePrefix == "" {
			return nil, false
		}
		if !strings.HasSuffix(basePrefix, `\`) {
			basePrefix += `\`
		}
		var out []braceImportSpec
		parts := braceSplitCommaTokens(toks[openBrace+1 : closeBrace])
		for _, part := range parts {
			if len(part) == 0 {
				continue
			}
			// Optional per-item function/const inside group not supported -> fail safe.
			if part[0].kind == braceTokIdent && (part[0].text == "function" || part[0].text == "const") {
				return nil, false
			}
			subPath, alias, ok := braceParsePHPPathAndAlias(part)
			if !ok {
				return nil, false
			}
			out = append(out, buildSpec(basePrefix+subPath, alias))
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	}

	// Non-grouped `use A\B, C\D as E;`
	var out []braceImportSpec
	for _, part := range braceSplitCommaTokens(toks) {
		if len(part) == 0 {
			return nil, false
		}
		fqn, alias, ok := braceParsePHPPathAndAlias(part)
		if !ok {
			return nil, false
		}
		out = append(out, buildSpec(fqn, alias))
	}
	return out, len(out) > 0
}

func braceJoinPHPPath(toks []braceToken) string {
	var b strings.Builder
	for _, tok := range toks {
		if tok.kind == braceTokIdent || (tok.kind == braceTokPunct && tok.text == `\`) {
			b.WriteString(tok.text)
		} else {
			return ""
		}
	}
	return b.String()
}

func braceParsePHPPathAndAlias(toks []braceToken) (string, string, bool) {
	asIdx := -1
	for i, tok := range toks {
		if tok.kind == braceTokIdent && strings.EqualFold(tok.text, "as") {
			asIdx = i
			break
		}
	}
	if asIdx >= 0 {
		if asIdx == 0 || asIdx+1 != len(toks)-1 || toks[asIdx+1].kind != braceTokIdent {
			return "", "", false
		}
		p := braceJoinPHPPath(toks[:asIdx])
		if p == "" {
			return "", "", false
		}
		return p, toks[asIdx+1].text, true
	}
	p := braceJoinPHPPath(toks)
	if p == "" {
		return "", "", false
	}
	return p, "", true
}

func braceSplitCommaTokens(toks []braceToken) [][]braceToken {
	var parts [][]braceToken
	start := 0
	depth := 0
	for i, tok := range toks {
		if tok.kind == braceTokPunct {
			switch tok.text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ",":
				if depth == 0 {
					parts = append(parts, toks[start:i])
					start = i + 1
				}
			}
		}
	}
	if start < len(toks) {
		parts = append(parts, toks[start:])
	}
	return parts
}

func braceParseSelectiveItems(inner []braceToken, lang braceLang) (items []string, locals []string, hasWildcard bool, ok bool) {
	for _, tok := range inner {
		if tok.kind == braceTokComment {
			return nil, nil, false, false // preserve inner comments by failing safe
		}
	}
	parts := braceSplitCommaTokens(inner)
	for _, part := range parts {
		if len(part) == 0 {
			continue // trailing comma
		}
		// Wildcard check for Scala: _ or * or given
		if lang == braceLangScala {
			for _, tok := range part {
				if tok.text == "_" || tok.text == "*" || tok.text == "given" || tok.text == "=>" {
					hasWildcard = true
				}
			}
		}
		var normParts []string
		for _, tok := range part {
			normParts = append(normParts, tok.text)
		}
		itemStr := strings.Join(normParts, " ")
		items = append(items, itemStr)

		// Extract bound local name (rightmost ident; if `as Alias`, Alias; in Gleam `type Foo` -> `type:Foo`).
		local := part[len(part)-1].text
		if lang == braceLangGleam && part[0].kind == braceTokIdent && part[0].text == "type" {
			local = "type:" + local
		}
		locals = append(locals, local)
	}
	if len(items) == 0 {
		return nil, nil, false, false
	}
	sort.Strings(items)
	return items, locals, hasWildcard, true
}

func braceRenderSelectiveImport(spec braceImportSpec, lang braceLang) string {
	if len(spec.selective) == 0 {
		return spec.raw
	}
	items := append([]string(nil), spec.selective...)
	sort.Strings(items)
	joined := strings.Join(items, ", ")
	switch lang {
	case braceLangGleam:
		out := "import " + spec.modulePath + ".{" + joined + "}"
		if spec.alias != "" {
			out += " as " + spec.alias
		}
		return out
	case braceLangSolidity:
		return "import {" + joined + "} from " + spec.modulePath + ";"
	case braceLangScala:
		return "import " + spec.modulePath + ".{" + joined + "}"
	default:
		return spec.raw
	}
}

func braceLastSegment(path, sep string) string {
	if idx := strings.LastIndex(path, sep); idx >= 0 {
		return path[idx+len(sep):]
	}
	return path
}

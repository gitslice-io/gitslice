package merge

import (
	"bytes"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// TS/JS File Parsing
// ---------------------------------------------------------------------------

type tsNamedSpec struct {
	isType   bool
	imported string
	local    string
}

type tsImportKey struct {
	modulePath   string
	isSideEffect bool
	isTypeOnly   bool
	hasNamespace bool
	attributes   string
}

type tsImportStmt struct {
	key             tsImportKey
	raw             string
	leadingDoc      string
	trailingComment string
	hasInnerComment bool

	isSideEffect bool
	isTypeOnly   bool
	defaultName  string
	namespace    string
	named        []tsNamedSpec
	modulePath   string
	quoteChar    byte
	attributes   string
	hasSemi      bool
	multiline    bool
	indent       string
	start        int
	end          int
}

type tsDeclKind int

const (
	tsDeclGeneric tsDeclKind = iota
	tsDeclNamedExport
	tsDeclClass
	tsDeclInterface
)

type tsDecl struct {
	kind        tsDeclKind
	key         string
	symbols     []string
	src         string
	normSrc     string
	start       int
	end         int
	declKeyword string // "function", "class", "interface", "enum", "type", "const", "let", "var", "default"
	isOverload  bool   // true for ambient/overload function signatures without body
	// For barrel exports `export [type] { ... } [from '...']` that support specifier merging:
	isTypeOnly      bool
	namedSpecs      []tsNamedSpec
	fromModule      string
	quoteChar       byte
	attributes      string
	hasSemi         bool
	multiline       bool
	indent          string
	leadingDoc      string
	trailingComment string
	hasInnerComment bool
	// For class / interface container member merging:
	containerHeaderRaw  string
	containerHeaderNorm string
	openBraceOffset     int
	closeBraceOffset    int
	closeSuffix         string
	srcBytes            []byte
	isJSX               bool
}

type parsedTSFile struct {
	src            []byte
	header         []byte
	importStart    int
	importEnd      int
	importRaw      []byte
	imports        []tsImportStmt
	hasDupImpKeys  bool
	hasFloatImpCmt bool
	bodyOffset     int
	postImport     []byte
	decls          []tsDecl
	hasUnattached  bool
	hasDupDeclKeys bool
	defaultQuote   byte
	defaultSemi    bool
}

func mergeTSJS(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	if !tsPyIsValidTextSource(base) || !tsPyIsValidTextSource(ours) || !tsPyIsValidTextSource(theirs) {
		return nil, false
	}
	useCRLF := bytes.Contains(base, []byte("\r\n"))
	bSrc, ok := tsPyNormalizeLineEndings(base)
	if !ok {
		return nil, false
	}
	oSrc, ok := tsPyNormalizeLineEndings(ours)
	if !ok {
		return nil, false
	}
	tSrc, ok := tsPyNormalizeLineEndings(theirs)
	if !ok {
		return nil, false
	}

	b, ok := parseTSFileForMerge(filePath, bSrc)
	if !ok {
		return nil, false
	}
	o, ok := parseTSFileForMerge(filePath, oSrc)
	if !ok {
		return nil, false
	}
	t, ok := parseTSFileForMerge(filePath, tSrc)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedImports, importsOK := mergeTSImports(b, o, t)
	if !importsOK {
		return nil, false
	}

	// Stage 1: If the non-import body merges cleanly at line level, combine the
	// structurally merged imports with the line-merged body.
	bodyBase := b.src[b.bodyOffset:]
	bodyOurs := o.src[o.bodyOffset:]
	bodyTheirs := t.src[t.bodyOffset:]
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if assembled, ok := assembleAndVerifyTS(filePath, mergedHeader, mergedImports, nil, mergedBody, false); ok {
			return tsPyRestoreLineEndings(assembled, useCRLF), true
		}
	}

	// Stage 2: Top-level declarations & barrel exports 3-way structural merge.
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupDeclKeys || o.hasDupDeclKeys || t.hasDupDeclKeys {
		return nil, false
	}

	mergedPostImport, postImportClean := diffutil.Merge3(b.postImport, o.postImport, t.postImport, "ours", "theirs")
	if !postImportClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeTSDecls(b.decls, o.decls, t.decls, isTSJSXExt(filePath))
	if !declsOK {
		return nil, false
	}

	sep := detectTSDeclSeparator(b)
	var bodyBuf bytes.Buffer
	for i, d := range mergedDecls {
		if i > 0 {
			if d.kind == tsDeclNamedExport && mergedDecls[i-1].kind == tsDeclNamedExport && !d.multiline && !mergedDecls[i-1].multiline && d.leadingDoc == "" {
				bodyBuf.WriteString(detectTSBarrelSeparator(b))
			} else {
				bodyBuf.WriteString(sep)
			}
		}
		bodyBuf.WriteString(strings.TrimRight(d.src, " \t\n"))
	}
	if bodyBuf.Len() > 0 {
		bodyBuf.WriteByte('\n')
	}

	assembled, ok := assembleAndVerifyTS(filePath, mergedHeader, mergedImports, mergedPostImport, bodyBuf.Bytes(), true)
	if !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func tsPyIsValidTextSource(b []byte) bool {
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	return utf8.Valid(b)
}

func tsPyNormalizeLineEndings(b []byte) ([]byte, bool) {
	if bytes.IndexByte(b, '\r') < 0 {
		return b, true
	}
	// Reject bare CR not followed by LF.
	for i := 0; i < len(b); i++ {
		if b[i] == '\r' && (i+1 >= len(b) || b[i+1] != '\n') {
			return nil, false
		}
	}
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), true
}

func tsPyRestoreLineEndings(b []byte, useCRLF bool) []byte {
	if !useCRLF {
		return b
	}
	return bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n"))
}

func parseTSFileForMerge(filePath string, src []byte) (*parsedTSFile, bool) {
	srcStr := string(src)
	isJSX := isTSJSXExt(filePath)
	tokens, comments, ok := lexTSJS(srcStr, isJSX)
	if !ok {
		return nil, false
	}

	res := &parsedTSFile{
		src:          src,
		defaultQuote: '\'',
		defaultSemi:  true,
	}

	// Detect quote and semicolon preferences from imports/exports.
	singleQuotes, doubleQuotes := 0, 0
	semis, noSemis := 0, 0

	// Step 1: Skip leading directive prologues ('use strict', "use client", "use server").
	idx := 0
	headerEnd := 0
	for idx < len(tokens) && tokens[idx].kind == tsTokString && tokens[idx].braceDepth == 0 {
		// Directive prologue only if standalone string literal followed by ';' or newline/EOF.
		nextIdx := idx + 1
		endOff := tokens[idx].end
		if nextIdx < len(tokens) && tokens[nextIdx].kind == tsTokPunct && tokens[nextIdx].val == ";" {
			endOff = tokens[nextIdx].end
			nextIdx++
		} else if nextIdx < len(tokens) && !tokens[nextIdx].precededByNewline {
			break
		}
		headerEnd = tsExtendToLineEndBytes(src, endOff)
		idx = nextIdx
	}

	// Step 2: Parse contiguous top-level import declarations.
	seenNonImport := false
	firstImportStart := -1
	lastImportEnd := headerEnd
	seenImpKeys := map[tsImportKey]struct{}{}
	seenDeclKeys := map[string]struct{}{}
	firstNonImportStart := len(src)

	for idx < len(tokens) {
		tok := tokens[idx]
		if tok.kind == tsTokPunct && tok.val == ";" {
			// Empty statement at top level
			idx++
			continue
		}

		// Detect top-level `import` declaration (not `import(...)` or `import.meta`).
		if tok.kind == tsTokIdent && tok.val == "import" && !tsIsDynamicOrMetaImport(tokens, idx) {
			if seenNonImport {
				// Interleaved import after code; fail safe.
				return nil, false
			}
			imp, nextIdx, ok := parseTSImportDecl(src, tokens, comments, idx)
			if !ok {
				return nil, false
			}
			if imp.quoteChar == '\'' {
				singleQuotes++
			} else if imp.quoteChar == '"' {
				doubleQuotes++
			}
			if imp.hasSemi {
				semis++
			} else {
				noSemis++
			}
			if firstImportStart < 0 {
				firstImportStart = imp.start
			}
			lastImportEnd = imp.end
			if _, dup := seenImpKeys[imp.key]; dup {
				res.hasDupImpKeys = true
			}
			seenImpKeys[imp.key] = struct{}{}
			res.imports = append(res.imports, imp)
			idx = nextIdx
			continue
		}

		seenNonImport = true
		decl, nextIdx, recognized, ok := parseTSTopLevelItem(src, tokens, comments, idx, isJSX)
		if !ok {
			return nil, false
		}
		if !recognized || (nextIdx < len(tokens) && !tokens[nextIdx].precededByNewline) {
			res.hasUnattached = true
			if nextIdx > idx && tokens[idx].start < firstNonImportStart {
				firstNonImportStart = tokens[idx].start
			}
			idx = nextIdx
			continue
		}
		if decl.start < firstNonImportStart {
			firstNonImportStart = decl.start
		}
		if _, dup := seenDeclKeys[decl.key]; dup {
			res.hasDupDeclKeys = true
		}
		seenDeclKeys[decl.key] = struct{}{}
		res.decls = append(res.decls, decl)
		idx = nextIdx
	}

	if doubleQuotes > singleQuotes {
		res.defaultQuote = '"'
	}
	if noSemis > semis {
		res.defaultSemi = false
	}

	if firstImportStart >= 0 {
		res.header = src[:firstImportStart]
		res.importStart = firstImportStart
		res.importEnd = lastImportEnd
		res.importRaw = src[firstImportStart:lastImportEnd]
		res.bodyOffset = lastImportEnd

		// Check for floating comments between imports (not covered by any import span).
		for _, c := range comments {
			if c.start < res.importStart || c.start >= res.importEnd {
				continue
			}
			covered := false
			for _, imp := range res.imports {
				if c.start >= imp.start && c.start < imp.end {
					covered = true
					break
				}
			}
			if !covered {
				res.hasFloatImpCmt = true
				break
			}
		}
	} else {
		// No imports: everything before the first declaration (excluding attached leading doc) is header.
		if len(res.decls) > 0 {
			split := firstNonImportStart
			if split < headerEnd {
				split = headerEnd
			}
			res.header = src[:split]
			res.importStart = split
			res.importEnd = split
			res.bodyOffset = split
		} else {
			res.header = src[:headerEnd]
			res.importStart = headerEnd
			res.importEnd = headerEnd
			res.bodyOffset = headerEnd
		}
	}

	if len(res.decls) > 0 && firstNonImportStart > res.bodyOffset {
		res.postImport = src[res.bodyOffset:firstNonImportStart]
	} else if len(res.decls) == 0 && len(src) > res.bodyOffset {
		res.postImport = src[res.bodyOffset:]
	}

	// Check for unattached floating comments between or after non-import declarations.
	if !res.hasUnattached && len(res.decls) > 0 {
		for _, c := range comments {
			if c.start < firstNonImportStart {
				continue
			}
			covered := false
			for _, d := range res.decls {
				if c.start >= d.start && c.start < d.end {
					covered = true
					break
				}
			}
			if !covered {
				res.hasUnattached = true
				break
			}
		}
	}

	return res, true
}

func tsIsDynamicOrMetaImport(tokens []tsToken, idx int) bool {
	if idx+1 >= len(tokens) {
		return false
	}
	next := tokens[idx+1]
	return next.kind == tsTokPunct && (next.val == "(" || next.val == ".")
}

func parseTSImportDecl(src []byte, tokens []tsToken, comments []tsComment, startIdx int) (tsImportStmt, int, bool) {
	i := startIdx + 1 // skip 'import'
	if i >= len(tokens) {
		return tsImportStmt{}, 0, false
	}

	var imp tsImportStmt
	imp.indent = "  "

	// Side-effect import: `import 'mod';`
	if tokens[i].kind == tsTokString {
		modPath, ok := unquoteTSString(tokens[i].val)
		if !ok {
			return tsImportStmt{}, 0, false
		}
		imp.isSideEffect = true
		imp.modulePath = modPath
		imp.quoteChar = tokens[i].quote
		i++
	} else {
		// Check `import type ...` (where `type` is NOT followed by `from` or `,` or `=`).
		if tokens[i].kind == tsTokIdent && tokens[i].val == "type" && i+1 < len(tokens) {
			next := tokens[i+1]
			if !(next.kind == tsTokIdent && next.val == "from") && !(next.kind == tsTokPunct && (next.val == "," || next.val == "=")) {
				imp.isTypeOnly = true
				i++
			}
		}

		// Reject CommonJS `import x = require(...)` or `import x = Ns.Y` so we fail safe.
		if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "=" {
			return tsImportStmt{}, 0, false
		}

		// Optional default import
		if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val != "from" {
			imp.defaultName = tokens[i].val
			i++
			if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
				i++
			}
		}

		// Optional namespace `* as ns` or named `{ ... }`
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "*" {
			i++
			if i+1 >= len(tokens) || tokens[i].kind != tsTokIdent || tokens[i].val != "as" || tokens[i+1].kind != tsTokIdent {
				return tsImportStmt{}, 0, false
			}
			imp.namespace = tokens[i+1].val
			i += 2
		} else if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "{" {
			openLine := tokens[i].line
			specs, nextIdx, indent, ok := parseTSNamedSpecifierList(src, tokens, i)
			if !ok {
				return tsImportStmt{}, 0, false
			}
			closeLine := tokens[nextIdx-1].endLine
			imp.named = specs
			imp.multiline = closeLine > openLine
			if indent != "" {
				imp.indent = indent
			}
			i = nextIdx
		}

		if imp.defaultName == "" && imp.namespace == "" && imp.named == nil {
			return tsImportStmt{}, 0, false
		}

		// Expect `from 'module'`
		if i+1 >= len(tokens) || tokens[i].kind != tsTokIdent || tokens[i].val != "from" || tokens[i+1].kind != tsTokString {
			return tsImportStmt{}, 0, false
		}
		modPath, ok := unquoteTSString(tokens[i+1].val)
		if !ok {
			return tsImportStmt{}, 0, false
		}
		imp.modulePath = modPath
		imp.quoteChar = tokens[i+1].quote
		i += 2
	}

	// Optional import attributes: `with { ... }` or `assert { ... }`
	if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && (tokens[i].val == "with" || tokens[i].val == "assert") &&
		tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "{" {
		attrStart := tokens[i].start
		closeIdx, ok := tsFindMatchingBrace(tokens, i+1)
		if !ok {
			return tsImportStmt{}, 0, false
		}
		imp.attributes = strings.TrimSpace(string(src[attrStart:tokens[closeIdx].end]))
		i = closeIdx + 1
	}

	// Optional semicolon
	lastTokIdx := i - 1
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ";" {
		imp.hasSemi = true
		lastTokIdx = i
		i++
	}
	if i < len(tokens) && !tokens[i].precededByNewline {
		// Multiple statements or unexpected tokens on the same line; fail safe.
		return tsImportStmt{}, 0, false
	}

	tokStart := tokens[startIdx].start
	tokEnd := tokens[lastTokIdx].end
	leadStart, leadDoc := tsFindAttachedLeadingComments(src, comments, tokens, startIdx)
	trailEnd, trailCmt := tsFindTrailingLineComment(src, comments, tokEnd)

	// Detect any comments INSIDE the import statement (between tokStart and tokEnd).
	for _, c := range comments {
		if c.start > tokStart && c.start < tokEnd {
			imp.hasInnerComment = true
			break
		}
	}

	imp.leadingDoc = leadDoc
	imp.trailingComment = trailCmt
	imp.start = leadStart
	imp.end = tsExtendToLineEndBytes(src, trailEnd)
	imp.raw = strings.TrimRight(string(src[imp.start:imp.end]), "\n")
	imp.key = tsImportKey{
		modulePath:   imp.modulePath,
		isSideEffect: imp.isSideEffect,
		isTypeOnly:   imp.isTypeOnly,
		hasNamespace: imp.namespace != "" && imp.defaultName == "",
		attributes:   imp.attributes,
	}

	return imp, i, true
}

func parseTSNamedSpecifierList(src []byte, tokens []tsToken, openBraceIdx int) ([]tsNamedSpec, int, string, bool) {
	if openBraceIdx >= len(tokens) || tokens[openBraceIdx].kind != tsTokPunct || tokens[openBraceIdx].val != "{" {
		return nil, 0, "", false
	}
	i := openBraceIdx + 1
	specs := make([]tsNamedSpec, 0)
	indent := ""

	for i < len(tokens) {
		if tokens[i].kind == tsTokPunct && tokens[i].val == "}" {
			return specs, i + 1, indent, true
		}
		if indent == "" && tokens[i].line > tokens[openBraceIdx].line {
			indent = tsPyLeadingIndentAtOffset(src, tokens[i].start)
		}

		isType := false
		if tokens[i].kind == tsTokIdent && tokens[i].val == "type" && i+1 < len(tokens) {
			next := tokens[i+1]
			if next.kind == tsTokIdent || next.kind == tsTokString {
				if next.val != "as" || (i+2 < len(tokens) && tokens[i+2].kind == tsTokIdent && tokens[i+2].val == "as") {
					isType = true
					i++
				}
			}
		}

		if i >= len(tokens) || (tokens[i].kind != tsTokIdent && tokens[i].kind != tsTokString) {
			return nil, 0, "", false
		}
		imported := tokens[i].val
		local := imported
		i++

		if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "as" {
			i++
			if i >= len(tokens) || (tokens[i].kind != tsTokIdent && tokens[i].kind != tsTokString) {
				return nil, 0, "", false
			}
			local = tokens[i].val
			i++
		}

		specs = append(specs, tsNamedSpec{
			isType:   isType,
			imported: imported,
			local:    local,
		})

		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
			i++
			continue
		}
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "}" {
			return specs, i + 1, indent, true
		}
		return nil, 0, "", false
	}
	return nil, 0, "", false
}

func parseTSTopLevelItem(src []byte, tokens []tsToken, comments []tsComment, startIdx int, isJSX bool) (tsDecl, int, bool, bool) {
	i := startIdx

	// Consume leading decorators (`@Foo`, `@Bar(...)`) attached to a class declaration.
	hasDecorators := false
	for i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "@" {
		hasDecorators = true
		i++
		if i >= len(tokens) || tokens[i].kind != tsTokIdent {
			return tsDecl{}, 0, false, false
		}
		i++
		for i+1 < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "." && tokens[i+1].kind == tsTokIdent {
			i += 2
		}
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "(" {
			closeIdx, ok := tsFindMatchingDelim(tokens, i, "(", ")")
			if !ok {
				return tsDecl{}, 0, false, false
			}
			i = closeIdx + 1
		}
	}

	isExport := false
	isDefault := false
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "export" {
		isExport = true
		i++
		if i >= len(tokens) {
			return tsDecl{}, 0, false, false
		}
		if tokens[i].kind == tsTokIdent && tokens[i].val == "default" {
			isDefault = true
			i++
		}
	}

	if isExport && !isDefault && !hasDecorators && i < len(tokens) {
		// Check barrel exports: `export [type] { ... } [from '...']` and `export [type] * [as ns] from '...'`
		j := i
		isTypeOnly := false
		if tokens[j].kind == tsTokIdent && tokens[j].val == "type" && j+1 < len(tokens) &&
			tokens[j+1].kind == tsTokPunct && (tokens[j+1].val == "{" || tokens[j+1].val == "*") {
			isTypeOnly = true
			j++
		}
		if tokens[j].kind == tsTokPunct && tokens[j].val == "{" {
			return parseTSBarrelNamedExport(src, tokens, comments, startIdx, j, isTypeOnly)
		}
		if tokens[j].kind == tsTokPunct && tokens[j].val == "*" {
			return parseTSBarrelStarExport(src, tokens, comments, startIdx, j, isTypeOnly)
		}
	}

	isDeclare := false
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "declare" {
		isDeclare = true
		i++
	}

	if i >= len(tokens) {
		return tsDecl{}, 0, false, false
	}

	// `export default <expr>` when not function/class
	if isDefault {
		tok := tokens[i]
		isFunc := (tok.kind == tsTokIdent && tok.val == "function") ||
			(tok.kind == tsTokIdent && tok.val == "async" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "function" && !tokens[i+1].precededByNewline)
		isClass := (tok.kind == tsTokIdent && tok.val == "class") ||
			(tok.kind == tsTokIdent && tok.val == "abstract" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "class")
		if !isFunc && !isClass {
			endIdx := scanTSStatementEnd(tokens, i)
			decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "export:default", []string{"export:default"})
			decl.declKeyword = "default"
			return decl, endIdx + 1, true, true
		}
	}

	// `[async] function [*] [Name](...) { ... }`
	if (tokens[i].kind == tsTokIdent && tokens[i].val == "function") ||
		(tokens[i].kind == tsTokIdent && tokens[i].val == "async" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "function" && !tokens[i+1].precededByNewline) {
		if hasDecorators {
			return tsDecl{}, 0, false, false
		}
		if tokens[i].val == "async" {
			i++
		}
		i++ // skip 'function'
		if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "*" {
			i++
		}
		name := ""
		if i < len(tokens) && tokens[i].kind == tsTokIdent {
			name = tokens[i].val
			i++
		}
		if name == "" && !isDefault {
			return tsDecl{}, 0, false, false
		}
		endIdx, ok := scanTSBlockOrAmbientDeclEnd(tokens, i)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		hasBody := tokens[endIdx].kind == tsTokPunct && tokens[endIdx].val == "}"
		if !hasBody && tokens[endIdx].kind == tsTokPunct && tokens[endIdx].val == ";" && endIdx > i &&
			tokens[endIdx-1].kind == tsTokPunct && tokens[endIdx-1].val == "}" {
			hasBody = true
		}
		key := "func:" + name
		var syms []string
		if name != "" {
			syms = append(syms, "value:"+name)
		}
		if isDefault {
			if name == "" {
				key = "export:default"
			}
			syms = append(syms, "export:default")
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
		decl.declKeyword = "function"
		decl.isOverload = !hasBody || isDeclare
		return decl, endIdx + 1, true, true
	}

	// `[abstract] class [Name] ... { ... }`
	if (tokens[i].kind == tsTokIdent && tokens[i].val == "class") ||
		(tokens[i].kind == tsTokIdent && tokens[i].val == "abstract" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "class") {
		if tokens[i].val == "abstract" {
			i++
		}
		i++ // skip 'class'
		name := ""
		if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val != "extends" && tokens[i].val != "implements" {
			name = tokens[i].val
			i++
		}
		if name == "" && !isDefault {
			return tsDecl{}, 0, false, false
		}
		openBraceIdx, closeBraceIdx, endIdx, ok := scanTSBlockDeclSpan(tokens, i)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		key := "class:" + name
		var syms []string
		if name != "" {
			syms = append(syms, "value:"+name, "type:"+name)
		}
		if isDefault {
			if name == "" {
				key = "export:default"
			}
			syms = append(syms, "export:default")
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
		decl.kind = tsDeclClass
		decl.declKeyword = "class"
		decl.containerHeaderRaw = strings.TrimRight(string(src[decl.start:tokens[openBraceIdx].start]), " \t\r\n")
		decl.containerHeaderNorm = strings.TrimSpace(decl.containerHeaderRaw)
		decl.openBraceOffset = tokens[openBraceIdx].start
		decl.closeBraceOffset = tokens[closeBraceIdx].start
		decl.closeSuffix = strings.TrimRight(string(src[tokens[closeBraceIdx].end:decl.end]), " \t\r\n")
		decl.srcBytes = src
		decl.indent = tsPyLeadingIndentAtOffset(src, tokens[startIdx].start)
		decl.isJSX = isJSX
		return decl, endIdx + 1, true, true
	}

	if hasDecorators {
		// Decorators on non-class top-level item; fail safe for Stage 2.
		endIdx := scanTSStatementEnd(tokens, i)
		return tsDecl{}, endIdx + 1, false, true
	}

	// `interface Name ... { ... }`
	if tokens[i].kind == tsTokIdent && tokens[i].val == "interface" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent {
		name := tokens[i+1].val
		openBraceIdx, closeBraceIdx, endIdx, ok := scanTSBlockDeclSpan(tokens, i+2)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "type:"+name, []string{"type:" + name})
		decl.kind = tsDeclInterface
		decl.declKeyword = "interface"
		decl.containerHeaderRaw = strings.TrimRight(string(src[decl.start:tokens[openBraceIdx].start]), " \t\r\n")
		decl.containerHeaderNorm = strings.TrimSpace(decl.containerHeaderRaw)
		decl.openBraceOffset = tokens[openBraceIdx].start
		decl.closeBraceOffset = tokens[closeBraceIdx].start
		decl.closeSuffix = strings.TrimRight(string(src[tokens[closeBraceIdx].end:decl.end]), " \t\r\n")
		decl.srcBytes = src
		decl.indent = tsPyLeadingIndentAtOffset(src, tokens[startIdx].start)
		decl.isJSX = isJSX
		return decl, endIdx + 1, true, true
	}

	// `[const] enum Name { ... }`
	if (tokens[i].kind == tsTokIdent && tokens[i].val == "enum") ||
		(tokens[i].kind == tsTokIdent && tokens[i].val == "const" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent && tokens[i+1].val == "enum") {
		if tokens[i].val == "const" {
			i++
		}
		i++ // skip 'enum'
		if i >= len(tokens) || tokens[i].kind != tsTokIdent {
			return tsDecl{}, 0, false, false
		}
		name := tokens[i].val
		endIdx, ok := scanTSBlockDeclEnd(tokens, i+1)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "enum:"+name, []string{"value:" + name, "type:" + name})
		decl.declKeyword = "enum"
		return decl, endIdx + 1, true, true
	}

	// `type Name [<T>] = ...`
	if tokens[i].kind == tsTokIdent && tokens[i].val == "type" && i+1 < len(tokens) && tokens[i+1].kind == tsTokIdent {
		name := tokens[i+1].val
		endIdx := scanTSStatementEnd(tokens, i+2)
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, "type:"+name, []string{"type:" + name})
		decl.declKeyword = "type"
		return decl, endIdx + 1, true, true
	}

	// `const` / `let` / `var`
	if tokens[i].kind == tsTokIdent && (tokens[i].val == "const" || tokens[i].val == "let" || tokens[i].val == "var") {
		varKw := tokens[i].val
		endIdx := scanTSStatementEnd(tokens, i+1)
		names := extractTSVarBindingNames(tokens[i+1 : endIdx+1])
		if len(names) == 0 {
			return tsDecl{}, endIdx + 1, false, true
		}
		syms := make([]string, 0, len(names))
		for _, n := range names {
			syms = append(syms, "value:"+n)
		}
		key := syms[0]
		if len(syms) > 1 {
			sorted := append([]string(nil), syms...)
			sort.Strings(sorted)
			key = "vars:" + strings.Join(sorted, ",")
		}
		decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
		decl.declKeyword = varKw
		return decl, endIdx + 1, true, true
	}

	// Unrecognized top-level statement (e.g. function call, if/for/while, etc.)
	endIdx := scanTSStatementEnd(tokens, startIdx)
	return tsDecl{}, endIdx + 1, false, true
}

func parseTSBarrelNamedExport(src []byte, tokens []tsToken, comments []tsComment, startIdx, braceIdx int, isTypeOnly bool) (tsDecl, int, bool, bool) {
	openLine := tokens[braceIdx].line
	specs, nextIdx, indent, ok := parseTSNamedSpecifierList(src, tokens, braceIdx)
	if !ok {
		return tsDecl{}, 0, false, false
	}
	closeLine := tokens[nextIdx-1].endLine
	multiline := closeLine > openLine
	if indent == "" {
		indent = "  "
	}

	i := nextIdx
	fromMod := ""
	quoteChar := byte('\'')
	attributes := ""
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "from" {
		if i+1 >= len(tokens) || tokens[i+1].kind != tsTokString {
			return tsDecl{}, 0, false, false
		}
		m, ok := unquoteTSString(tokens[i+1].val)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		fromMod = m
		quoteChar = tokens[i+1].quote
		i += 2
		if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && (tokens[i].val == "with" || tokens[i].val == "assert") &&
			tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "{" {
			attrStart := tokens[i].start
			closeAttr, ok := tsFindMatchingBrace(tokens, i+1)
			if !ok {
				return tsDecl{}, 0, false, false
			}
			attributes = strings.TrimSpace(string(src[attrStart:tokens[closeAttr].end]))
			i = closeAttr + 1
		}
	}

	hasSemi := false
	endIdx := i - 1
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ";" {
		hasSemi = true
		endIdx = i
		i++
	} else if i < len(tokens) && !tokens[i].precededByNewline {
		return tsDecl{}, 0, false, false
	}

	var syms []string
	for _, sp := range specs {
		if isTypeOnly || sp.isType {
			syms = append(syms, "export-type:"+sp.local)
		} else {
			syms = append(syms, "export:"+sp.local)
		}
	}

	kindTag := "val"
	if isTypeOnly {
		kindTag = "type"
	}
	key := "reexport:" + kindTag + ":" + fromMod
	if attributes != "" {
		key += ":" + attributes
	}
	if fromMod == "" {
		key = "local-export:" + kindTag
	}

	decl := buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms)
	decl.kind = tsDeclNamedExport
	decl.isTypeOnly = isTypeOnly
	decl.namedSpecs = specs
	decl.fromModule = fromMod
	decl.quoteChar = quoteChar
	decl.attributes = attributes
	decl.hasSemi = hasSemi
	decl.multiline = multiline
	decl.indent = indent

	tokStart := tokens[startIdx].start
	tokEnd := tokens[endIdx].end
	_, decl.leadingDoc = tsFindAttachedLeadingComments(src, comments, tokens, startIdx)
	_, decl.trailingComment = tsFindTrailingLineComment(src, comments, tokEnd)
	for _, c := range comments {
		if c.start > tokStart && c.start < tokEnd {
			decl.hasInnerComment = true
			break
		}
	}
	return decl, i, true, true
}

func parseTSBarrelStarExport(src []byte, tokens []tsToken, comments []tsComment, startIdx, starIdx int, isTypeOnly bool) (tsDecl, int, bool, bool) {
	i := starIdx + 1
	alias := ""
	if i < len(tokens) && tokens[i].kind == tsTokIdent && tokens[i].val == "as" {
		i++
		if i >= len(tokens) || tokens[i].kind != tsTokIdent {
			return tsDecl{}, 0, false, false
		}
		alias = tokens[i].val
		i++
	}
	if i+1 >= len(tokens) || tokens[i].kind != tsTokIdent || tokens[i].val != "from" || tokens[i+1].kind != tsTokString {
		return tsDecl{}, 0, false, false
	}
	fromMod, ok := unquoteTSString(tokens[i+1].val)
	if !ok {
		return tsDecl{}, 0, false, false
	}
	i += 2
	if i+1 < len(tokens) && tokens[i].kind == tsTokIdent && (tokens[i].val == "with" || tokens[i].val == "assert") &&
		tokens[i+1].kind == tsTokPunct && tokens[i+1].val == "{" {
		closeAttr, ok := tsFindMatchingBrace(tokens, i+1)
		if !ok {
			return tsDecl{}, 0, false, false
		}
		i = closeAttr + 1
	}
	endIdx := i - 1
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ";" {
		endIdx = i
		i++
	} else if i < len(tokens) && !tokens[i].precededByNewline {
		return tsDecl{}, 0, false, false
	}

	kindTag := "val"
	if isTypeOnly {
		kindTag = "type"
	}
	key := "reexport-star:" + kindTag + ":" + fromMod
	var syms []string
	if alias != "" {
		key += ":as:" + alias
		if isTypeOnly {
			syms = []string{"export-type:" + alias}
		} else {
			syms = []string{"export:" + alias}
		}
	} else {
		syms = []string{key}
	}
	return buildTSDecl(src, tokens, comments, startIdx, endIdx, key, syms), i, true, true
}

func buildTSDecl(src []byte, tokens []tsToken, comments []tsComment, startIdx, endIdx int, key string, syms []string) tsDecl {
	leadStart, leadDoc := tsFindAttachedLeadingComments(src, comments, tokens, startIdx)
	trailEnd, _ := tsFindTrailingLineComment(src, comments, tokens[endIdx].end)
	endOff := tsExtendToLineEndBytes(src, trailEnd)
	raw := strings.TrimRight(string(src[leadStart:endOff]), "\n")
	return tsDecl{
		kind:       tsDeclGeneric,
		key:        key,
		symbols:    syms,
		src:        raw,
		normSrc:    strings.TrimSpace(raw),
		start:      leadStart,
		end:        endOff,
		leadingDoc: leadDoc,
	}
}

func tsFindMatchingBrace(tokens []tsToken, openIdx int) (int, bool) {
	return tsFindMatchingDelim(tokens, openIdx, "{", "}")
}

func tsFindMatchingDelim(tokens []tsToken, openIdx int, openVal, closeVal string) (int, bool) {
	if openIdx >= len(tokens) || tokens[openIdx].kind != tsTokPunct || tokens[openIdx].val != openVal {
		return 0, false
	}
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		if tokens[i].kind == tsTokPunct {
			if tokens[i].val == openVal {
				depth++
			} else if tokens[i].val == closeVal {
				depth--
				if depth == 0 {
					return i, true
				}
			}
		}
	}
	return 0, false
}

func skipTSTypeAngleGroup(tokens []tsToken, openIdx int) (int, bool) {
	if openIdx >= len(tokens) || tokens[openIdx].kind != tsTokPunct || tokens[openIdx].val != "<" {
		return 0, false
	}
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 && t.kind == tsTokPunct {
			if t.val == ";" {
				return 0, false
			}
			if t.val == "<" {
				depth++
			} else if t.val == ">" {
				depth--
				if depth == 0 {
					return i, true
				}
			}
		}
	}
	return 0, false
}

func scanTSBlockDeclEnd(tokens []tsToken, startIdx int) (int, bool) {
	_, _, endIdx, ok := scanTSBlockDeclSpan(tokens, startIdx)
	return endIdx, ok
}

func scanTSBlockDeclSpan(tokens []tsToken, startIdx int) (openBraceIdx, closeBraceIdx, endIdx int, ok bool) {
	for i := startIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 && t.kind == tsTokPunct {
			if t.val == "<" {
				if closeAngle, ok := skipTSTypeAngleGroup(tokens, i); ok {
					i = closeAngle
					continue
				}
			}
			if t.val == "{" {
				closeIdx, ok := tsFindMatchingBrace(tokens, i)
				if !ok {
					return 0, 0, 0, false
				}
				if closeIdx+1 < len(tokens) && tokens[closeIdx+1].kind == tsTokPunct && tokens[closeIdx+1].val == ";" && !tokens[closeIdx+1].precededByNewline {
					return i, closeIdx, closeIdx + 1, true
				}
				return i, closeIdx, closeIdx, true
			}
		}
	}
	return 0, 0, 0, false
}

func scanTSBlockOrAmbientDeclEnd(tokens []tsToken, startIdx int) (int, bool) {
	i := startIdx
	// Skip optional generic type parameters `<T extends { ... }>`.
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "<" {
		if closeAngle, ok := skipTSTypeAngleGroup(tokens, i); ok {
			i = closeAngle + 1
		}
	}
	// Skip parameter list `(...)`.
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == "(" {
		closeParen, ok := tsFindMatchingDelim(tokens, i, "(", ")")
		if !ok {
			return 0, false
		}
		i = closeParen + 1
	}

	inReturnType := false
	if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ":" {
		inReturnType = true
		i++
	}

	for ; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 {
			if t.kind == tsTokPunct && t.val == "<" && inReturnType {
				if closeAngle, ok := skipTSTypeAngleGroup(tokens, i); ok {
					i = closeAngle
					continue
				}
			}
			if t.kind == tsTokPunct && t.val == "{" {
				// Inside a return type annotation, `{ ... }` preceded by a type
				// continuation token (e.g. `: { a: number }`, `| { b: string }`,
				// `=> { c: boolean }`) is an object type literal, not the function body.
				if inReturnType && i > startIdx && isTSTypeBracePrefix(tokens[i-1]) {
					closeTypeBrace, ok := tsFindMatchingBrace(tokens, i)
					if !ok {
						return 0, false
					}
					i = closeTypeBrace
					continue
				}
				closeIdx, ok := tsFindMatchingBrace(tokens, i)
				if !ok {
					return 0, false
				}
				if closeIdx+1 < len(tokens) && tokens[closeIdx+1].kind == tsTokPunct && tokens[closeIdx+1].val == ";" && !tokens[closeIdx+1].precededByNewline {
					return closeIdx + 1, true
				}
				return closeIdx, true
			}
			if t.kind == tsTokPunct && t.val == ";" {
				return i, true
			}
			if i > startIdx && t.precededByNewline && isTSDeclStartToken(tokens, i) {
				return i - 1, true
			}
		}
	}
	return len(tokens) - 1, true
}

func isTSTypeBracePrefix(prev tsToken) bool {
	if prev.kind == tsTokPunct {
		switch prev.val {
		case ":", "|", "&", "=>", "?", "(", "[", ",", "<":
			return true
		}
		return false
	}
	if prev.kind == tsTokIdent {
		switch prev.val {
		case "extends", "is", "asserts", "readonly", "keyof", "typeof", "infer":
			return true
		}
	}
	return false
}

func scanTSStatementEnd(tokens []tsToken, startIdx int) int {
	for i := startIdx; i < len(tokens); i++ {
		tok := tokens[i]
		// Check depth AFTER this token (for '{', '(', '[', and template heads/middles,
		// depth increases after tok; for '}', ')', ']', depth is already decremented).
		atZero := tok.braceDepth == 0 && tok.parenDepth == 0 && tok.bracketDepth == 0
		if tok.kind == tsTokTemplateHead || tok.kind == tsTokTemplateMiddle {
			atZero = false
		}
		if tok.kind == tsTokPunct && (tok.val == "{" || tok.val == "(" || tok.val == "[") {
			atZero = false
		}
		if !atZero {
			continue
		}
		if tok.kind == tsTokPunct && tok.val == ";" {
			return i
		}
		if i+1 >= len(tokens) {
			return i
		}
		next := tokens[i+1]
		if !next.precededByNewline {
			continue
		}
		// ASI check at newline when depth == 0.
		if isTSDeclStartToken(tokens, i+1) && !isTSTrailContinuation(tok) {
			return i
		}
		if !isTSTrailContinuation(tok) && !isTSLeadContinuation(next) {
			return i
		}
	}
	return len(tokens) - 1
}

func isTSDeclStartToken(tokens []tsToken, idx int) bool {
	if idx >= len(tokens) {
		return false
	}
	tok := tokens[idx]
	if tok.kind == tsTokPunct && tok.val == "@" {
		return true
	}
	if tok.kind != tsTokIdent {
		return false
	}
	switch tok.val {
	case "export", "import", "function", "class", "interface", "enum", "const", "let", "var", "declare", "abstract":
		return true
	case "async":
		return idx+1 < len(tokens) && tokens[idx+1].kind == tsTokIdent && tokens[idx+1].val == "function" && !tokens[idx+1].precededByNewline
	case "type":
		return idx+1 < len(tokens) && tokens[idx+1].kind == tsTokIdent && !tokens[idx+1].precededByNewline
	}
	return false
}

func isTSTrailContinuation(tok tsToken) bool {
	if tok.kind == tsTokPunct {
		switch tok.val {
		case "=", ",", ".", "?.", ":", "?", "+", "-", "*", "/", "%", "**",
			"&", "&&", "|", "||", "??", "^", "!", "~", "<<", ">>", ">>>",
			"<", "<=", ">", ">=", "==", "===", "!=", "!==", "=>",
			"+=", "-=", "*=", "/=", "%=", "**=", "&=", "|=", "^=", "&&=", "||=", "??=",
			"<<=", ">>=", ">>>=":
			return true
		}
		return false
	}
	if tok.kind == tsTokIdent {
		switch tok.val {
		case "extends", "implements", "in", "instanceof", "of", "as", "satisfies",
			"is", "keyof", "typeof", "readonly", "infer", "new", "await", "yield",
			"return", "throw", "from", "with", "assert", "const", "let", "var",
			"export", "default", "async":
			return true
		}
	}
	return false
}

func isTSLeadContinuation(tok tsToken) bool {
	if tok.kind == tsTokPunct {
		switch tok.val {
		case ".", "?.", "?", ":", "&&", "||", "??", "|", "&", "=>", ",",
			"+", "-", "*", "/", "%", "**", "==", "===", "!=", "!==",
			"<=", ">=", "<<", ">>", ">>>":
			return true
		}
		return false
	}
	if tok.kind == tsTokIdent {
		switch tok.val {
		case "as", "satisfies", "extends", "instanceof", "in", "from", "with", "assert":
			return true
		}
	}
	return false
}

// extractTSVarBindingNames extracts top-level bound identifier names from the
// tokens following `const`/`let`/`var` in a variable declaration.
func extractTSVarBindingNames(tokens []tsToken) []string {
	var names []string
	i := 0
	for i < len(tokens) {
		extracted, nextIdx, ok := parseTSBindingPattern(tokens, i)
		if !ok || len(extracted) == 0 {
			return nil
		}
		names = append(names, extracted...)
		i = nextIdx
		seenEq := false
		// Skip optional type annotation `: ...` and initializer `= ...` until top-level `,` or `;`
		for i < len(tokens) {
			t := tokens[i]
			if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 {
				if t.kind == tsTokPunct && t.val == "=" {
					seenEq = true
					i++
					continue
				}
				if t.kind == tsTokPunct && t.val == "<" {
					if closeIdx, ok := matchTSGenericAngleGroup(tokens, i, !seenEq); ok {
						i = closeIdx + 1
						continue
					}
				}
				if t.kind == tsTokPunct && t.val == "," {
					i++
					break
				}
				if t.kind == tsTokPunct && t.val == ";" {
					return names
				}
			}
			i++
		}
	}
	return names
}

// matchTSGenericAngleGroup checks whether a `<` at openIdx begins a TypeScript
// generic type parameter or type argument list (e.g. `<T,>`, `<T extends X>`,
// `Map<string, number>`) and returns the index of the matching `>`.
func matchTSGenericAngleGroup(tokens []tsToken, openIdx int, inTypeAnnotation bool) (int, bool) {
	if openIdx >= len(tokens) || tokens[openIdx].kind != tsTokPunct || tokens[openIdx].val != "<" {
		return 0, false
	}
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.braceDepth == 0 && t.parenDepth == 0 && t.bracketDepth == 0 && t.kind == tsTokPunct {
			if t.val == ";" {
				return 0, false
			}
			if t.val == "<" {
				depth++
			} else if t.val == ">" {
				depth--
				if depth == 0 {
					if inTypeAnnotation {
						return i, true
					}
					// In an initializer expression, require a generic-following token
					// such as `(` (generic arrow or generic call), `;`, `,`, `)`, `}`, `.`, or EOF.
					if i+1 >= len(tokens) {
						return i, true
					}
					next := tokens[i+1]
					if next.kind == tsTokPunct && (next.val == "(" || next.val == ";" || next.val == "," || next.val == ")" || next.val == "}" || next.val == "." || next.val == "?.") {
						return i, true
					}
					return 0, false
				}
			}
		}
	}
	return 0, false
}

func parseTSBindingPattern(tokens []tsToken, idx int) ([]string, int, bool) {
	if idx >= len(tokens) {
		return nil, 0, false
	}
	tok := tokens[idx]
	if tok.kind == tsTokIdent {
		return []string{tok.val}, idx + 1, true
	}
	if tok.kind == tsTokPunct && tok.val == "{" {
		closeIdx, ok := tsFindMatchingBrace(tokens, idx)
		if !ok {
			return nil, 0, false
		}
		names := parseTSObjectBindingNames(tokens[idx+1 : closeIdx])
		return names, closeIdx + 1, len(names) > 0
	}
	if tok.kind == tsTokPunct && tok.val == "[" {
		closeIdx, ok := tsFindMatchingDelim(tokens, idx, "[", "]")
		if !ok {
			return nil, 0, false
		}
		names := parseTSArrayBindingNames(tokens[idx+1 : closeIdx])
		return names, closeIdx + 1, len(names) > 0
	}
	return nil, 0, false
}

func parseTSObjectBindingNames(tokens []tsToken) []string {
	var names []string
	i := 0
	for i < len(tokens) {
		if tokens[i].kind == tsTokPunct && tokens[i].val == "..." {
			i++
			if i < len(tokens) && tokens[i].kind == tsTokIdent {
				names = append(names, tokens[i].val)
				i++
			} else {
				return nil
			}
		} else if tokens[i].kind == tsTokIdent || tokens[i].kind == tsTokString {
			propName := tokens[i].val
			isIdent := tokens[i].kind == tsTokIdent
			i++
			if i < len(tokens) && tokens[i].kind == tsTokPunct && tokens[i].val == ":" {
				i++
				sub, nextIdx, ok := parseTSBindingPattern(tokens, i)
				if !ok {
					return nil
				}
				names = append(names, sub...)
				i = nextIdx
			} else if isIdent {
				names = append(names, propName)
			} else {
				return nil
			}
		} else {
			return nil
		}
		// Skip optional default `= expr` until comma at same nesting depth
		baseDepth := 0
		if i < len(tokens) {
			baseDepth = tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
		}
		for i < len(tokens) {
			d := tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
			if d <= baseDepth && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
				i++
				break
			}
			i++
		}
	}
	return names
}

func parseTSArrayBindingNames(tokens []tsToken) []string {
	var names []string
	i := 0
	for i < len(tokens) {
		if tokens[i].kind == tsTokPunct && tokens[i].val == "," {
			i++
			continue
		}
		if tokens[i].kind == tsTokPunct && tokens[i].val == "..." {
			i++
		}
		sub, nextIdx, ok := parseTSBindingPattern(tokens, i)
		if !ok {
			return nil
		}
		names = append(names, sub...)
		i = nextIdx
		baseDepth := 0
		if i < len(tokens) {
			baseDepth = tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
		}
		for i < len(tokens) {
			d := tokens[i].braceDepth + tokens[i].parenDepth + tokens[i].bracketDepth
			if d <= baseDepth && tokens[i].kind == tsTokPunct && tokens[i].val == "," {
				i++
				break
			}
			i++
		}
	}
	return names
}

// ---------------------------------------------------------------------------
// TS/JS Comment & Offset Helpers
// ---------------------------------------------------------------------------

func tsExtendToLineEndBytes(src []byte, off int) int {
	for off < len(src) && src[off] != '\n' {
		off++
	}
	if off < len(src) && src[off] == '\n' {
		off++
	}
	return off
}

func tsPyLeadingIndentAtOffset(src []byte, off int) string {
	lineStart := off
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}
	end := lineStart
	for end < off && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return string(src[lineStart:end])
}

func tsFindAttachedLeadingComments(src []byte, comments []tsComment, tokens []tsToken, tokIdx int) (int, string) {
	tokStart := tokens[tokIdx].start
	prevTokEnd := 0
	if tokIdx > 0 {
		prevTokEnd = tokens[tokIdx-1].end
	}
	// Walk backwards through comments strictly between prevTokEnd and tokStart
	// that are contiguous (no blank lines between consecutive comments or last comment and tokStart).
	targetStart := tokStart
	firstAttached := -1
	for i := len(comments) - 1; i >= 0; i-- {
		c := comments[i]
		if c.start >= tokStart {
			continue
		}
		if c.start < prevTokEnd {
			break
		}
		// Never steal a trailing inline comment on the same line as the previous token.
		if tokIdx > 0 && c.line == tokens[tokIdx-1].endLine {
			break
		}
		between := src[c.end:targetStart]
		if bytes.Count(between, []byte("\n")) > 1 {
			break
		}
		// Ensure only whitespace between c.end and targetStart.
		if len(bytes.TrimSpace(between)) > 0 {
			break
		}
		firstAttached = i
		targetStart = c.start
	}
	if firstAttached < 0 {
		return tsLineStartOffset(src, tokStart), ""
	}
	docStart := tsLineStartOffset(src, comments[firstAttached].start)
	// docEnd is the end of the last attached comment.
	lastAttached := firstAttached
	for lastAttached+1 < len(comments) && comments[lastAttached+1].start < tokStart {
		lastAttached++
	}
	doc := strings.TrimSpace(string(src[docStart:comments[lastAttached].end]))
	return docStart, doc
}

func tsLineStartOffset(src []byte, off int) int {
	ls := off
	for ls > 0 && src[ls-1] != '\n' {
		ls--
	}
	// Only back up to line start if everything before off on that line is whitespace.
	for i := ls; i < off; i++ {
		if src[i] != ' ' && src[i] != '\t' {
			return off
		}
	}
	return ls
}

func tsFindTrailingLineComment(src []byte, comments []tsComment, tokEnd int) (int, string) {
	// Find a comment on the exact same line after tokEnd.
	lineEnd := tokEnd
	for lineEnd < len(src) && src[lineEnd] != '\n' {
		lineEnd++
	}
	for _, c := range comments {
		if c.start >= tokEnd && c.start < lineEnd && c.end <= lineEnd {
			return c.end, strings.TrimSpace(string(src[c.start:c.end]))
		}
	}
	return tokEnd, ""
}

func unquoteTSString(raw string) (string, bool) {
	if len(raw) < 2 {
		return "", false
	}
	q := raw[0]
	if raw[len(raw)-1] != q {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	// Fast path: no escapes
	if !strings.ContainsRune(inner, '\\') {
		return inner, true
	}
	if q == '"' {
		if u, err := strconv.Unquote(raw); err == nil {
			return u, true
		}
	}
	var b strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
			switch inner[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '\\', '\'', '"':
				b.WriteByte(inner[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(inner[i])
			}
			continue
		}
		b.WriteByte(inner[i])
	}
	return b.String(), true
}

func quoteTSString(s string, q byte) string {
	if q != '"' {
		q = '\''
	}
	var b strings.Builder
	b.WriteByte(q)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if ch == q {
				b.WriteByte('\\')
			}
			b.WriteByte(ch)
		}
	}
	b.WriteByte(q)
	return b.String()
}

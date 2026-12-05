package merge

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// Safe Intra-Function Keyed-Literal 3-Way Auto-Merge (Go, TS/JS, Python)
//
// Ultra-conservative fail-safe contract:
//   - Only invoked when a single matching function/method body has conflicting
//     edits on both sides.
//   - Both sides must have modified ONLY entries inside the exact same single
//     keyed literal; everything outside that literal in the function/method
//     must be identical across base, ours, and theirs.
//   - Rejects spreads/unpacks, computed/dynamic keys, unkeyed elements,
//     duplicate keys, inner comments, reordering of surviving base keys,
//     same-key value conflicts, and delete-vs-modify clashes.
//   - Re-parses and self-verifies the merged output before returning true.
// ---------------------------------------------------------------------------

type keyedLitEntry struct {
	key     string // canonical unique key identity
	raw     string // original entry text (excluding trailing comma), preserving relative indent
	normVal string // normalized value representation for equality checks
}

// mergeKeyedEntries3 performs an order-preserving, fail-safe 3-way merge of
// uniquely keyed literal entries.
func mergeKeyedEntries3(base, ours, theirs []keyedLitEntry) ([]keyedLitEntry, bool) {
	baseIndex := make(map[string]int, len(base))
	for i, e := range base {
		if e.key == "" {
			return nil, false
		}
		if _, dup := baseIndex[e.key]; dup {
			return nil, false
		}
		baseIndex[e.key] = i
	}

	indexSide := func(entries []keyedLitEntry) (map[string]keyedLitEntry, [][]keyedLitEntry, bool) {
		byKey := make(map[string]keyedLitEntry, len(entries))
		slots := make([][]keyedLitEntry, len(base)+1)
		lastBaseIdx := -1
		for _, e := range entries {
			if e.key == "" {
				return nil, nil, false
			}
			if _, dup := byKey[e.key]; dup {
				return nil, nil, false
			}
			byKey[e.key] = e
			if idx, inBase := baseIndex[e.key]; inBase {
				if idx < lastBaseIdx {
					// Surviving base entries were reordered; fail safe.
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], e)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(ours)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(theirs)
	if !ok {
		return nil, false
	}

	// Pre-check concurrent additions with the same key across any slot.
	addedTheirs := make(map[string]keyedLitEntry)
	for _, slot := range theirsSlots {
		for _, e := range slot {
			addedTheirs[e.key] = e
		}
	}
	for _, slot := range oursSlots {
		for _, e := range slot {
			if te, exists := addedTheirs[e.key]; exists && te.normVal != e.normVal {
				return nil, false
			}
		}
	}

	var out []keyedLitEntry
	emitted := make(map[string]struct{}, len(base)+len(ours)+len(theirs))

	emit := func(e keyedLitEntry) bool {
		if _, dup := emitted[e.key]; dup {
			return false
		}
		emitted[e.key] = struct{}{}
		out = append(out, e)
		return true
	}

	emitSlot := func(slotIdx int) bool {
		for _, te := range theirsSlots[slotIdx] {
			if !emit(te) {
				return false
			}
		}
		for _, oe := range oursSlots[slotIdx] {
			if te, dup := addedTheirs[oe.key]; dup {
				if te.normVal != oe.normVal {
					return false
				}
				continue // already emitted identical addition from theirs
			}
			if !emit(oe) {
				return false
			}
		}
		return true
	}

	for i, be := range base {
		if !emitSlot(i) {
			return nil, false
		}
		oe, inOurs := oursByKey[be.key]
		te, inTheirs := theirsByKey[be.key]
		switch {
		case !inOurs && !inTheirs:
			// Both deleted.
		case !inOurs && inTheirs:
			if te.normVal != be.normVal {
				return nil, false // ours deleted, theirs modified
			}
		case inOurs && !inTheirs:
			if oe.normVal != be.normVal {
				return nil, false // theirs deleted, ours modified
			}
		default:
			oursChanged := oe.normVal != be.normVal
			theirsChanged := te.normVal != be.normVal
			switch {
			case !oursChanged && !theirsChanged:
				if !emit(be) {
					return nil, false
				}
			case oursChanged && !theirsChanged:
				if !emit(oe) {
					return nil, false
				}
			case !oursChanged && theirsChanged:
				if !emit(te) {
					return nil, false
				}
			case oe.normVal == te.normVal:
				if !emit(oe) {
					return nil, false
				}
			default:
				return nil, false // same-key value conflict
			}
		}
	}

	if !emitSlot(len(base)) {
		return nil, false
	}
	return out, true
}

// ---------------------------------------------------------------------------
// Go: tryMergeGoFuncBodyLiterals
// ---------------------------------------------------------------------------

type goCandidateLit struct {
	lit        *ast.CompositeLit
	lbraceOff  int
	rbraceOff  int
	isMapType  bool
	normSource string
}

type parsedGoFuncForLit struct {
	wrapped []byte
	fset    *token.FileSet
	file    *ast.File
	fn      *ast.FuncDecl
	lits    []goCandidateLit
	skel    []byte
}

func tryMergeGoFuncBodyLiterals(bd, od, td goDecl) (goDecl, bool) {
	if !isGoFuncOrMethodKey(bd.key) || bd.key != od.key || bd.key != td.key {
		return goDecl{}, false
	}

	bParsed, ok := parseGoFuncForLitMerge(bd.src)
	if !ok {
		return goDecl{}, false
	}
	oParsed, ok := parseGoFuncForLitMerge(od.src)
	if !ok {
		return goDecl{}, false
	}
	tParsed, ok := parseGoFuncForLitMerge(td.src)
	if !ok {
		return goDecl{}, false
	}

	if len(bParsed.lits) == 0 || len(bParsed.lits) != len(oParsed.lits) || len(bParsed.lits) != len(tParsed.lits) {
		return goDecl{}, false
	}
	if !bytes.Equal(bParsed.skel, oParsed.skel) || !bytes.Equal(bParsed.skel, tParsed.skel) {
		return goDecl{}, false
	}

	// Exactly one matching composite literal must be modified, and by both sides.
	targetIdx := -1
	oModCount := 0
	tModCount := 0
	bothModCount := 0
	for i := range bParsed.lits {
		oChanged := oParsed.lits[i].normSource != bParsed.lits[i].normSource
		tChanged := tParsed.lits[i].normSource != bParsed.lits[i].normSource
		if oChanged {
			oModCount++
		}
		if tChanged {
			tModCount++
		}
		if oChanged && tChanged {
			bothModCount++
			targetIdx = i
		}
	}
	if oModCount != 1 || tModCount != 1 || bothModCount != 1 || targetIdx < 0 {
		return goDecl{}, false
	}

	bLit := bParsed.lits[targetIdx]
	oLit := oParsed.lits[targetIdx]
	tLit := tParsed.lits[targetIdx]

	// Reject any comments inside the target literal on any side to avoid comment hazards.
	if goHasCommentInSpan(bParsed.fset, bParsed.file, bLit.lbraceOff, bLit.rbraceOff) ||
		goHasCommentInSpan(oParsed.fset, oParsed.file, oLit.lbraceOff, oLit.rbraceOff) ||
		goHasCommentInSpan(tParsed.fset, tParsed.file, tLit.lbraceOff, tLit.rbraceOff) {
		return goDecl{}, false
	}

	bEntries, ok := extractGoKeyedEntries(bParsed, bLit)
	if !ok {
		return goDecl{}, false
	}
	oEntries, ok := extractGoKeyedEntries(oParsed, oLit)
	if !ok {
		return goDecl{}, false
	}
	tEntries, ok := extractGoKeyedEntries(tParsed, tLit)
	if !ok {
		return goDecl{}, false
	}

	mergedEntries, ok := mergeKeyedEntries3(bEntries, oEntries, tEntries)
	if !ok {
		return goDecl{}, false
	}

	multiline := bytes.Contains(bParsed.wrapped[bLit.lbraceOff:bLit.rbraceOff+1], []byte("\n")) ||
		bytes.Contains(oParsed.wrapped[oLit.lbraceOff:oLit.rbraceOff+1], []byte("\n")) ||
		bytes.Contains(tParsed.wrapped[tLit.lbraceOff:tLit.rbraceOff+1], []byte("\n"))

	var interior bytes.Buffer
	if len(mergedEntries) > 0 {
		if multiline {
			interior.WriteByte('\n')
			for _, e := range mergedEntries {
				interior.WriteString(strings.TrimSpace(e.raw))
				interior.WriteString(",\n")
			}
		} else {
			for i, e := range mergedEntries {
				if i > 0 {
					interior.WriteString(", ")
				}
				interior.WriteString(strings.TrimSpace(e.raw))
			}
		}
	}

	var spliced bytes.Buffer
	spliced.Write(bParsed.wrapped[:bLit.lbraceOff+1])
	spliced.Write(interior.Bytes())
	spliced.Write(bParsed.wrapped[bLit.rbraceOff:])

	formatted, err := format.Source(spliced.Bytes())
	if err != nil {
		return goDecl{}, false
	}

	// Self-verify merged function re-parses cleanly with the exact same declaration key.
	reFset := token.NewFileSet()
	reFile, err := parser.ParseFile(reFset, "", formatted, parser.ParseComments)
	if err != nil || reFile == nil || len(reFile.Decls) != 1 {
		return goDecl{}, false
	}
	if _, isFunc := reFile.Decls[0].(*ast.FuncDecl); !isFunc {
		return goDecl{}, false
	}
	reKey, _, ok := goDeclIdentity(reFset, reFile.Decls[0])
	if !ok || reKey != bd.key {
		return goDecl{}, false
	}

	mergedSrc := strings.TrimSpace(strings.TrimPrefix(string(formatted), "package p"))
	if mergedSrc == "" {
		return goDecl{}, false
	}
	return goDecl{
		key:     bd.key,
		symbols: bd.symbols,
		src:     mergedSrc,
		normSrc: normalizeGoDeclSource(mergedSrc),
	}, true
}

func isGoFuncOrMethodKey(key string) bool {
	return strings.HasPrefix(key, "func:") || strings.HasPrefix(key, "method:")
}

func parseGoFuncForLitMerge(declSrc string) (*parsedGoFuncForLit, bool) {
	wrapped := []byte("package p\n\n" + declSrc + "\n")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", wrapped, parser.ParseComments)
	if err != nil || file == nil || len(file.Decls) != 1 {
		return nil, false
	}
	fn, ok := file.Decls[0].(*ast.FuncDecl)
	if !ok || fn.Body == nil {
		return nil, false
	}
	tf := fset.File(file.Pos())
	if tf == nil {
		return nil, false
	}

	var lits []goCandidateLit
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		isCandidate, isMap := classifyGoCompositeLitType(cl.Type)
		if !isCandidate {
			// Continue into slice/array literals in case they contain keyed literals,
			// or skip if unkeyed. Wait: stay ultra-conservative and only inspect
			// outermost keyed literals inside statements, not nested inside another
			// composite literal's elements.
			return true
		}
		if !cl.Lbrace.IsValid() || !cl.Rbrace.IsValid() {
			return false
		}
		lOff := tf.Offset(cl.Lbrace)
		rOff := tf.Offset(cl.Rbrace)
		if lOff < 0 || rOff >= len(wrapped) || lOff >= rOff {
			return false
		}
		norm, ok := formatGoNodeCanonical(fset, cl)
		if !ok {
			return false
		}
		lits = append(lits, goCandidateLit{
			lit:        cl,
			lbraceOff:  lOff,
			rbraceOff:  rOff,
			isMapType:  isMap,
			normSource: norm,
		})
		// Do not recurse into nested composite literals inside this candidate.
		return false
	})

	if len(lits) == 0 {
		return nil, false
	}

	// Verify strictly non-overlapping ascending order.
	for i := 1; i < len(lits); i++ {
		if lits[i].lbraceOff <= lits[i-1].rbraceOff {
			return nil, false
		}
	}

	// Build skeleton by emptying each candidate literal's braces `{}` and gofmt-normalizing.
	var skelBuf bytes.Buffer
	pos := 0
	for _, cl := range lits {
		skelBuf.Write(wrapped[pos : cl.lbraceOff+1])
		pos = cl.rbraceOff
	}
	skelBuf.Write(wrapped[pos:])

	normSkel, err := format.Source(skelBuf.Bytes())
	if err != nil {
		return nil, false
	}

	return &parsedGoFuncForLit{
		wrapped: wrapped,
		fset:    fset,
		file:    file,
		fn:      fn,
		lits:    lits,
		skel:    normSkel,
	}, true
}

func classifyGoCompositeLitType(typ ast.Expr) (isCandidate bool, isMap bool) {
	if typ == nil {
		return false, false
	}
	switch typ.(type) {
	case *ast.MapType:
		return true, true
	case *ast.StructType, *ast.Ident, *ast.SelectorExpr, *ast.IndexExpr, *ast.IndexListExpr:
		return true, false
	default:
		// Reject *ast.ArrayType (slices and arrays) and unknown types.
		return false, false
	}
}

func goHasCommentInSpan(fset *token.FileSet, file *ast.File, lbraceOff, rbraceOff int) bool {
	tf := fset.File(file.Pos())
	if tf == nil {
		return true
	}
	for _, cg := range file.Comments {
		cStart := tf.Offset(cg.Pos())
		cEnd := tf.Offset(cg.End())
		if cEnd > lbraceOff && cStart < rbraceOff+1 {
			return true
		}
	}
	return false
}

func extractGoKeyedEntries(parsed *parsedGoFuncForLit, cand goCandidateLit) ([]keyedLitEntry, bool) {
	tf := parsed.fset.File(parsed.file.Pos())
	if tf == nil {
		return nil, false
	}
	entries := make([]keyedLitEntry, 0, len(cand.lit.Elts))
	for _, elt := range cand.lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			// Unkeyed element (e.g. positional struct or slice literal): fail safe.
			return nil, false
		}
		key, ok := goStaticLiteralKey(kv.Key, cand.isMapType)
		if !ok {
			return nil, false
		}
		normVal, ok := formatGoNodeCanonical(parsed.fset, kv.Value)
		if !ok {
			return nil, false
		}
		startOff := tf.Offset(kv.Pos())
		endOff := tf.Offset(kv.End())
		if startOff < cand.lbraceOff || endOff > cand.rbraceOff || startOff >= endOff {
			return nil, false
		}
		raw := strings.TrimSpace(string(parsed.wrapped[startOff:endOff]))
		entries = append(entries, keyedLitEntry{
			key:     key,
			raw:     raw,
			normVal: normVal,
		})
	}
	return entries, true
}

func goStaticLiteralKey(expr ast.Expr, isMapType bool) (string, bool) {
	switch k := expr.(type) {
	case *ast.Ident:
		return "id:" + k.Name, true
	case *ast.BasicLit:
		switch k.Kind {
		case token.STRING:
			u, err := strconv.Unquote(k.Value)
			if err != nil {
				return "", false
			}
			return "str:" + u, true
		case token.INT:
			if !isMapType {
				// Reject integer keyed literals on non-map named types (could be a named array/slice).
				return "", false
			}
			v, err := strconv.ParseUint(k.Value, 0, 64)
			if err != nil {
				return "", false
			}
			return "num:" + strconv.FormatUint(v, 10), true
		case token.CHAR:
			if !isMapType {
				// Reject rune keyed literals on non-map named types.
				return "", false
			}
			if len(k.Value) < 2 || k.Value[0] != '\'' || k.Value[len(k.Value)-1] != '\'' {
				return "", false
			}
			r, _, tail, err := strconv.UnquoteChar(k.Value[1:len(k.Value)-1], '\'')
			if err != nil || tail != "" || r < 0 {
				return "", false
			}
			return "num:" + strconv.FormatUint(uint64(r), 10), true
		default:
			// Reject FLOAT and other literal kinds; fail safe.
			return "", false
		}
	case *ast.SelectorExpr:
		// Static package/const selector key like `http.MethodGet`.
		if x, ok := k.X.(*ast.Ident); ok && k.Sel != nil {
			return "sel:" + x.Name + "." + k.Sel.Name, true
		}
		return "", false
	default:
		// Dynamic or computed key expression (calls, binary ops, etc.): fail safe.
		return "", false
	}
}

func formatGoNodeCanonical(fset *token.FileSet, node ast.Node) (string, bool) {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, node); err != nil {
		return "", false
	}
	return strings.TrimSpace(buf.String()), true
}

// ---------------------------------------------------------------------------
// TypeScript / JavaScript: tryMergeTSFuncBodyLiterals
// ---------------------------------------------------------------------------

type tsCandidateObjLit struct {
	openIdx    int
	closeIdx   int
	openStart  int
	openEnd    int
	closeStart int
	closeEnd   int
	normToks   string
}

type parsedTSFuncForLit struct {
	src      string
	toks     []tsToken
	comments []tsComment
	lits     []tsCandidateObjLit
	skel     string
}

func isTSFuncDeclForLit(d tsDecl) bool {
	if d.kind != tsDeclGeneric || d.isOverload {
		return false
	}
	switch d.declKeyword {
	case "function", "const", "let", "var", "default":
		return true
	default:
		return false
	}
}

func tryMergeTSFuncDeclLiterals(bd, od, td tsDecl, isJSX bool) (tsDecl, bool) {
	if !isTSFuncDeclForLit(bd) || !isTSFuncDeclForLit(od) || !isTSFuncDeclForLit(td) {
		return tsDecl{}, false
	}
	mergedSrc, ok := tryMergeTSFuncBodyLiterals(bd.src, od.src, td.src, isJSX, false)
	if !ok {
		return tsDecl{}, false
	}
	res := bd
	res.src = mergedSrc
	res.normSrc = strings.TrimSpace(mergedSrc)
	return res, true
}

func tryMergeTSMethodLiterals(b, o, t systemsDecl, isJSX bool) (systemsDecl, bool) {
	bMeta, bOK := b.meta.(tsMemberMeta)
	oMeta, oOK := o.meta.(tsMemberMeta)
	tMeta, tOK := t.meta.(tsMemberMeta)
	if !bOK || !oOK || !tOK || !bMeta.isMethod || !bMeta.hasBody || !oMeta.isMethod || !oMeta.hasBody || !tMeta.isMethod || !tMeta.hasBody {
		return systemsDecl{}, false
	}
	mergedSrc, ok := tryMergeTSFuncBodyLiterals(b.src, o.src, t.src, isJSX, true)
	if !ok {
		return systemsDecl{}, false
	}
	res := b
	res.src = mergedSrc
	res.normSrc = normalizeSystemsSrc(mergedSrc)
	return res, true
}

func tryMergeTSFuncBodyLiterals(baseSrc, oursSrc, theirsSrc string, isJSX, isMethod bool) (string, bool) {
	bParsed, ok := parseTSFuncForLitMerge(baseSrc, isJSX, isMethod)
	if !ok {
		return "", false
	}
	oParsed, ok := parseTSFuncForLitMerge(oursSrc, isJSX, isMethod)
	if !ok {
		return "", false
	}
	tParsed, ok := parseTSFuncForLitMerge(theirsSrc, isJSX, isMethod)
	if !ok {
		return "", false
	}

	if len(bParsed.lits) == 0 || len(bParsed.lits) != len(oParsed.lits) || len(bParsed.lits) != len(tParsed.lits) {
		return "", false
	}
	if bParsed.skel != oParsed.skel || bParsed.skel != tParsed.skel {
		return "", false
	}

	// Exactly one matching object literal must be modified, and by both sides.
	targetIdx := -1
	oModCount := 0
	tModCount := 0
	bothModCount := 0
	for i := range bParsed.lits {
		oChanged := oParsed.lits[i].normToks != bParsed.lits[i].normToks
		tChanged := tParsed.lits[i].normToks != bParsed.lits[i].normToks
		if oChanged {
			oModCount++
		}
		if tChanged {
			tModCount++
		}
		if oChanged && tChanged {
			bothModCount++
			targetIdx = i
		}
	}
	if oModCount != 1 || tModCount != 1 || bothModCount != 1 || targetIdx < 0 {
		return "", false
	}

	bLit := bParsed.lits[targetIdx]
	oLit := oParsed.lits[targetIdx]
	tLit := tParsed.lits[targetIdx]

	// Reject any comments inside the target object literal on any side.
	if tsHasCommentInSpan(bParsed.comments, bLit.openStart, bLit.closeEnd) ||
		tsHasCommentInSpan(oParsed.comments, oLit.openStart, oLit.closeEnd) ||
		tsHasCommentInSpan(tParsed.comments, tLit.openStart, tLit.closeEnd) {
		return "", false
	}

	bEntries, bTrail, ok := extractTSObjectEntries(bParsed.src, bParsed.toks, bLit)
	if !ok {
		return "", false
	}
	oEntries, oTrail, ok := extractTSObjectEntries(oParsed.src, oParsed.toks, oLit)
	if !ok {
		return "", false
	}
	tEntries, tTrail, ok := extractTSObjectEntries(tParsed.src, tParsed.toks, tLit)
	if !ok {
		return "", false
	}

	mergedEntries, ok := mergeKeyedEntries3(bEntries, oEntries, tEntries)
	if !ok {
		return "", false
	}

	bInner := bParsed.src[bLit.openEnd:bLit.closeStart]
	oInner := oParsed.src[oLit.openEnd:oLit.closeStart]
	tInner := tParsed.src[tLit.openEnd:tLit.closeStart]
	multiline := strings.Contains(bInner, "\n") || strings.Contains(oInner, "\n") || strings.Contains(tInner, "\n")

	trailingComma := bTrail
	if len(bEntries) == 0 {
		trailingComma = oTrail || tTrail
	}

	entryIndent, closeIndent := detectLiteralIndent(
		[]string{bParsed.src, oParsed.src, tParsed.src},
		[]int{firstTSEntryStart(bParsed.toks, bLit), firstTSEntryStart(oParsed.toks, oLit), firstTSEntryStart(tParsed.toks, tLit)},
		[]int{bLit.openStart, oLit.openStart, tLit.openStart},
		[]int{bLit.closeStart, oLit.closeStart, tLit.closeStart},
		"  ",
	)

	rendered := renderKeyedLiteralInterior(mergedEntries, multiline, trailingComma, entryIndent, closeIndent, bInner)
	mergedSrc := bParsed.src[:bLit.openEnd] + rendered + bParsed.src[bLit.closeStart:]

	// Self-verify: re-lex and re-parse the merged function and target object literal.
	reParsed, ok := parseTSFuncForLitMerge(mergedSrc, isJSX, isMethod)
	if !ok || len(reParsed.lits) != len(bParsed.lits) || reParsed.skel != bParsed.skel {
		return "", false
	}
	reEntries, _, ok := extractTSObjectEntries(reParsed.src, reParsed.toks, reParsed.lits[targetIdx])
	if !ok || len(reEntries) != len(mergedEntries) {
		return "", false
	}
	seen := make(map[string]struct{}, len(reEntries))
	for _, e := range reEntries {
		if _, dup := seen[e.key]; dup {
			return "", false
		}
		seen[e.key] = struct{}{}
	}
	return mergedSrc, true
}

func parseTSFuncForLitMerge(src string, isJSX, isMethod bool) (*parsedTSFuncForLit, bool) {
	toks, comments, ok := lexTSJS(src, isJSX)
	if !ok || len(toks) < 3 {
		return nil, false
	}

	bodyOpen, bodyClose, isConciseObjArrow, ok := findTSFuncBodySpan(toks, isMethod)
	if !ok {
		return nil, false
	}

	var lits []tsCandidateObjLit
	if isConciseObjArrow {
		lits = append(lits, makeTSCandidateObjLit(toks, bodyOpen, bodyClose))
	} else {
		for i := bodyOpen + 1; i < bodyClose; i++ {
			if toks[i].kind != tsTokPunct || toks[i].val != "{" {
				continue
			}
			closeIdx := findMatchingTSCloseBrace(toks, i, bodyClose)
			if closeIdx < 0 {
				return nil, false
			}
			if isTSObjectLiteralCandidate(toks, i, closeIdx, bodyOpen, bodyClose) {
				lits = append(lits, makeTSCandidateObjLit(toks, i, closeIdx))
				i = closeIdx // outermost only; do not recurse inside this literal
			}
		}
	}

	if len(lits) == 0 {
		return nil, false
	}

	var skel strings.Builder
	pos := 0
	for _, lit := range lits {
		if lit.openEnd < pos || lit.closeStart < lit.openEnd {
			return nil, false
		}
		skel.WriteString(src[pos:lit.openEnd])
		pos = lit.closeStart
	}
	skel.WriteString(src[pos:])

	return &parsedTSFuncForLit{
		src:      src,
		toks:     toks,
		comments: comments,
		lits:     lits,
		skel:     strings.TrimSpace(skel.String()),
	}, true
}

func makeTSCandidateObjLit(toks []tsToken, openIdx, closeIdx int) tsCandidateObjLit {
	return tsCandidateObjLit{
		openIdx:    openIdx,
		closeIdx:   closeIdx,
		openStart:  toks[openIdx].start,
		openEnd:    toks[openIdx].end,
		closeStart: toks[closeIdx].start,
		closeEnd:   toks[closeIdx].end,
		normToks:   normalizeTSTokens(toks[openIdx+1 : closeIdx]),
	}
}

func findTSFuncBodySpan(toks []tsToken, isMethod bool) (bodyOpen, bodyClose int, isConciseObjArrow bool, ok bool) {
	n := len(toks)
	endTok := n - 1
	if endTok >= 0 && toks[endTok].kind == tsTokPunct && toks[endTok].val == ";" {
		endTok--
	}
	if endTok < 2 {
		return 0, 0, false, false
	}

	i := 0
	if isMethod {
		// Skip leading decorators (@dec or @dec(...)).
		for i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "@" {
			i++
			for i < endTok && (toks[i].kind == tsTokIdent || (toks[i].kind == tsTokPunct && toks[i].val == ".")) {
				i++
			}
			if i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "(" {
				closeP := findMatchingTSDelim(toks, i, endTok+1, "(", ")")
				if closeP < 0 {
					return 0, 0, false, false
				}
				i = closeP + 1
			}
		}
		// Skip method modifiers.
		for i < endTok {
			if toks[i].kind == tsTokIdent && (isTSMemberModifierKeyword(toks[i].val) || toks[i].val == "get" || toks[i].val == "set") {
				i++
				continue
			}
			if toks[i].kind == tsTokPunct && toks[i].val == "*" {
				i++
				continue
			}
			break
		}
		// Private `#name` or regular name.
		if i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "#" {
			i++
		}
		if i >= endTok || (toks[i].kind != tsTokIdent && toks[i].kind != tsTokString && toks[i].kind != tsTokNumber) {
			return 0, 0, false, false
		}
		i++
		if i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "<" {
			closeA := findMatchingTSAngle(toks, i, endTok+1)
			if closeA < 0 {
				return 0, 0, false, false
			}
			i = closeA + 1
		}
		if i >= endTok || toks[i].kind != tsTokPunct || toks[i].val != "(" {
			return 0, 0, false, false
		}
		closeP := findMatchingTSDelim(toks, i, endTok+1, "(", ")")
		if closeP < 0 {
			return 0, 0, false, false
		}
		return findTrailingTSBodyBlock(toks, closeP+1, endTok)
	}

	// Top-level declaration: skip optional `export` / `default`.
	isDefault := false
	if i < endTok && toks[i].kind == tsTokIdent && toks[i].val == "export" {
		i++
	}
	if i < endTok && toks[i].kind == tsTokIdent && toks[i].val == "default" {
		isDefault = true
		i++
	}

	// `[async] function [*] [Name] [<T>] (...) [: Ret] { ... }`
	if (i < endTok && toks[i].kind == tsTokIdent && toks[i].val == "function") ||
		(i+1 < endTok && toks[i].kind == tsTokIdent && toks[i].val == "async" && toks[i+1].kind == tsTokIdent && toks[i+1].val == "function") {
		if toks[i].val == "async" {
			i++
		}
		i++ // skip 'function'
		if i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "*" {
			i++
		}
		if i < endTok && toks[i].kind == tsTokIdent {
			i++
		}
		if i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "<" {
			closeA := findMatchingTSAngle(toks, i, endTok+1)
			if closeA < 0 {
				return 0, 0, false, false
			}
			i = closeA + 1
		}
		if i >= endTok || toks[i].kind != tsTokPunct || toks[i].val != "(" {
			return 0, 0, false, false
		}
		closeP := findMatchingTSDelim(toks, i, endTok+1, "(", ")")
		if closeP < 0 {
			return 0, 0, false, false
		}
		return findTrailingTSBodyBlock(toks, closeP+1, endTok)
	}

	// `const` / `let` / `var` initialized to a function or arrow function.
	if i < endTok && toks[i].kind == tsTokIdent && (toks[i].val == "const" || toks[i].val == "let" || toks[i].val == "var") {
		eqIdx := -1
		for k := i + 1; k < endTok; k++ {
			if toks[k].braceDepth == 0 && toks[k].parenDepth == 0 && toks[k].bracketDepth == 0 &&
				toks[k].kind == tsTokPunct && toks[k].val == "=" {
				eqIdx = k
				break
			}
		}
		if eqIdx < 0 || eqIdx+1 >= endTok {
			return 0, 0, false, false
		}
		return findTSFuncExprBodySpan(toks, eqIdx+1, endTok)
	}

	// `export default [async] (...) => { ... }` or `export default () => ({ ... })`
	if isDefault {
		return findTSFuncExprBodySpan(toks, i, endTok)
	}

	return 0, 0, false, false
}

func findTSFuncExprBodySpan(toks []tsToken, start, endTok int) (bodyOpen, bodyClose int, isConciseObjArrow bool, ok bool) {
	i := start
	if (i < endTok && toks[i].kind == tsTokIdent && toks[i].val == "function") ||
		(i+1 < endTok && toks[i].kind == tsTokIdent && toks[i].val == "async" && toks[i+1].kind == tsTokIdent && toks[i+1].val == "function") {
		if toks[i].val == "async" {
			i++
		}
		i++
		if i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "*" {
			i++
		}
		if i < endTok && toks[i].kind == tsTokIdent {
			i++
		}
		if i < endTok && toks[i].kind == tsTokPunct && toks[i].val == "<" {
			closeA := findMatchingTSAngle(toks, i, endTok+1)
			if closeA < 0 {
				return 0, 0, false, false
			}
			i = closeA + 1
		}
		if i >= endTok || toks[i].kind != tsTokPunct || toks[i].val != "(" {
			return 0, 0, false, false
		}
		closeP := findMatchingTSDelim(toks, i, endTok+1, "(", ")")
		if closeP < 0 {
			return 0, 0, false, false
		}
		return findTrailingTSBodyBlock(toks, closeP+1, endTok)
	}

	// Arrow function: find depth-0 `=>`.
	arrowIdx := -1
	for k := start; k < endTok; k++ {
		if toks[k].braceDepth == 0 && toks[k].parenDepth == 0 && toks[k].bracketDepth == 0 &&
			toks[k].kind == tsTokPunct && toks[k].val == "=>" {
			arrowIdx = k
			break
		}
	}
	if arrowIdx < 0 || arrowIdx+1 >= endTok {
		return 0, 0, false, false
	}
	next := arrowIdx + 1
	if toks[next].kind == tsTokPunct && toks[next].val == "{" {
		closeIdx := findMatchingTSCloseBrace(toks, next, endTok+1)
		if closeIdx == endTok {
			return next, closeIdx, false, true
		}
		return 0, 0, false, false
	}
	// Concise object-returning arrow: `() => ({ ... })`
	if toks[next].kind == tsTokPunct && toks[next].val == "(" &&
		next+1 < endTok && toks[next+1].kind == tsTokPunct && toks[next+1].val == "{" &&
		toks[endTok].kind == tsTokPunct && toks[endTok].val == ")" {
		closeIdx := findMatchingTSCloseBrace(toks, next+1, endTok)
		if closeIdx == endTok-1 {
			return next + 1, closeIdx, true, true
		}
	}
	return 0, 0, false, false
}

func findTrailingTSBodyBlock(toks []tsToken, searchFrom, endTok int) (int, int, bool, bool) {
	if toks[endTok].kind != tsTokPunct || toks[endTok].val != "}" {
		return 0, 0, false, false
	}
	// Find the depth-0 `{` at or after searchFrom whose matching `}` is endTok.
	for k := searchFrom; k < endTok; k++ {
		if toks[k].braceDepth == 0 && toks[k].parenDepth == 0 && toks[k].bracketDepth == 0 &&
			toks[k].kind == tsTokPunct && toks[k].val == "{" {
			closeIdx := findMatchingTSCloseBrace(toks, k, endTok+1)
			if closeIdx == endTok {
				return k, closeIdx, false, true
			}
			if closeIdx < 0 {
				return 0, 0, false, false
			}
			// Skip `{ ... }` inside a return type annotation.
			k = closeIdx
		}
	}
	return 0, 0, false, false
}

func findMatchingTSCloseBrace(toks []tsToken, openIdx, limit int) int {
	wantDepth := toks[openIdx].braceDepth
	for k := openIdx + 1; k < limit; k++ {
		if toks[k].kind == tsTokPunct && toks[k].val == "}" && toks[k].braceDepth == wantDepth {
			return k
		}
	}
	return -1
}

func findMatchingTSDelim(toks []tsToken, openIdx, limit int, openCh, closeCh string) int {
	depth := 0
	for k := openIdx; k < limit; k++ {
		if toks[k].kind == tsTokPunct {
			if toks[k].val == openCh {
				depth++
			} else if toks[k].val == closeCh {
				depth--
				if depth == 0 {
					return k
				}
			}
		}
	}
	return -1
}

func findMatchingTSAngle(toks []tsToken, openIdx, limit int) int {
	depth := 0
	for k := openIdx; k < limit; k++ {
		if toks[k].kind == tsTokPunct {
			switch toks[k].val {
			case "<":
				depth++
			case ">":
				depth--
				if depth == 0 {
					return k
				}
			case ">>":
				depth -= 2
				if depth <= 0 {
					return k
				}
			case ">>>":
				depth -= 3
				if depth <= 0 {
					return k
				}
			}
		}
	}
	return -1
}

func isTSObjectLiteralCandidate(toks []tsToken, openIdx, closeIdx, bodyOpen, bodyClose int) bool {
	if openIdx <= bodyOpen || closeIdx >= bodyClose {
		return false
	}
	prev := toks[openIdx-1]
	allowedPrev := false
	switch prev.kind {
	case tsTokIdent:
		switch prev.val {
		case "return", "throw", "yield", "await":
			allowedPrev = true
		}
	case tsTokPunct:
		switch prev.val {
		case "=", "(", "[", ",", "?", "||", "&&", "??":
			allowedPrev = true
		}
	}
	if !allowedPrev {
		return false
	}

	// Exclude local `type Foo = { ... }` type aliases inside a function body.
	if prev.kind == tsTokPunct && prev.val == "=" && openIdx >= 3 {
		if toks[openIdx-2].kind == tsTokIdent && toks[openIdx-3].kind == tsTokIdent && toks[openIdx-3].val == "type" {
			return false
		}
	}

	// Exclude destructuring assignments `({ a } = obj)`, typed/untyped arrow params
	// `({ a }: Props) =>` / `({ a }) =>`, and TS generic type argument literals `Map<string, { a: number }>`.
	if closeIdx+1 < bodyClose {
		next := toks[closeIdx+1]
		if next.kind == tsTokPunct {
			switch next.val {
			case "=", "=>", ">", ">>", ">>>", "|", "&":
				return false
			case ":":
				if prev.kind == tsTokPunct && (prev.val == "(" || prev.val == ",") {
					return false
				}
			case ")":
				if prev.kind == tsTokPunct && prev.val == "(" && closeIdx+2 < bodyClose {
					afterParen := toks[closeIdx+2]
					if afterParen.kind == tsTokPunct && afterParen.val == "=>" {
						return false
					}
				}
			}
		}
	}

	// Reject JSX tokens inside this literal span.
	for k := openIdx + 1; k < closeIdx; k++ {
		if toks[k].kind == tsTokJSXClose {
			return false
		}
	}
	return true
}

func tsHasCommentInSpan(comments []tsComment, startOff, endOff int) bool {
	for _, c := range comments {
		if c.end > startOff && c.start < endOff {
			return true
		}
	}
	return false
}

func extractTSObjectEntries(src string, toks []tsToken, lit tsCandidateObjLit) ([]keyedLitEntry, bool, bool) {
	innerBrace := toks[lit.openIdx].braceDepth + 1
	innerParen := toks[lit.openIdx].parenDepth
	innerBracket := toks[lit.openIdx].bracketDepth

	inner := toks[lit.openIdx+1 : lit.closeIdx]
	if len(inner) == 0 {
		return nil, false, true
	}

	var slices [][]tsToken
	trailingComma := false
	segStart := 0
	for i, tk := range inner {
		if tk.braceDepth == innerBrace && tk.parenDepth == innerParen && tk.bracketDepth == innerBracket &&
			tk.kind == tsTokPunct && tk.val == "," {
			if i == segStart {
				// Empty entry (double comma): fail safe.
				return nil, false, false
			}
			slices = append(slices, inner[segStart:i])
			segStart = i + 1
			if i == len(inner)-1 {
				trailingComma = true
			}
		}
	}
	if segStart < len(inner) {
		slices = append(slices, inner[segStart:])
	}

	entries := make([]keyedLitEntry, 0, len(slices))
	for _, eToks := range slices {
		if len(eToks) == 0 {
			return nil, false, false
		}
		// Reject spreads (`...x`) and computed keys (`[expr]: val`).
		if eToks[0].kind == tsTokPunct && (eToks[0].val == "..." || eToks[0].val == "[") {
			return nil, false, false
		}
		// Reject any top-level semicolon inside the object literal (indicates block/type literal).
		for _, tk := range eToks {
			if tk.braceDepth == innerBrace && tk.parenDepth == innerParen && tk.bracketDepth == innerBracket &&
				tk.kind == tsTokPunct && tk.val == ";" {
				return nil, false, false
			}
		}

		var key, normVal string
		if len(eToks) == 1 {
			// Shorthand property `{ foo }`: static identifier only, not a reserved keyword.
			if eToks[0].kind != tsTokIdent || isTSReservedForShorthand(eToks[0].val) {
				return nil, false, false
			}
			key = "k:" + eToks[0].val
			normVal = "shorthand:" + eToks[0].val
		} else {
			// Standard `key: value` entry; rejects getters, setters, methods, and optional type fields `k?: T`.
			if len(eToks) < 3 || eToks[1].kind != tsTokPunct || eToks[1].val != ":" {
				return nil, false, false
			}
			switch eToks[0].kind {
			case tsTokIdent:
				key = "k:" + eToks[0].val
			case tsTokString:
				u, ok := unquoteTSString(eToks[0].val)
				if !ok {
					return nil, false, false
				}
				key = "k:" + u
			default:
				return nil, false, false
			}
			normVal = normalizeTSTokens(eToks[2:])
		}

		raw := extractEntryRawPreservingIndent(src, eToks[0].start, eToks[len(eToks)-1].end)
		entries = append(entries, keyedLitEntry{
			key:     key,
			raw:     raw,
			normVal: normVal,
		})
	}
	return entries, trailingComma, true
}

func isTSReservedForShorthand(val string) bool {
	switch val {
	case "return", "throw", "break", "continue", "debugger", "yield", "await",
		"true", "false", "null", "this", "super", "class", "function", "import",
		"export", "default", "if", "else", "for", "while", "do", "switch", "case",
		"try", "catch", "finally", "new", "delete", "typeof", "void", "in", "instanceof":
		return true
	}
	return false
}

func normalizeTSTokens(toks []tsToken) string {
	var b strings.Builder
	for i, tk := range toks {
		if i > 0 {
			b.WriteByte(0)
		}
		b.WriteString(strconv.Itoa(int(tk.kind)))
		b.WriteByte(':')
		b.WriteString(tk.val)
	}
	return b.String()
}

func firstTSEntryStart(toks []tsToken, lit tsCandidateObjLit) int {
	if lit.openIdx+1 < lit.closeIdx {
		return toks[lit.openIdx+1].start
	}
	return -1
}

// ---------------------------------------------------------------------------
// Python: tryMergePyFuncBodyLiterals
// ---------------------------------------------------------------------------

type pyCandidateDictLit struct {
	toks       []pyToken // tokens from `{` through `}` inclusive
	openStart  int
	openEnd    int
	closeStart int
	closeEnd   int
	normToks   string
}

type parsedPyFuncForLit struct {
	src  string
	lits []pyCandidateDictLit
	skel string
}

func tryMergePyFuncDeclLiterals(bd, od, td pyDecl) (pyDecl, bool) {
	if bd.kind != pyDeclBlock || bd.isClass || od.kind != pyDeclBlock || od.isClass || td.kind != pyDeclBlock || td.isClass {
		return pyDecl{}, false
	}
	mergedSrc, ok := tryMergePyFuncBodyLiterals(bd.src, od.src, td.src)
	if !ok {
		return pyDecl{}, false
	}
	res := bd
	res.src = mergedSrc
	res.normSrc = strings.TrimSpace(mergedSrc)
	return res, true
}

func tryMergePyMethodLiterals(b, o, t systemsDecl) (systemsDecl, bool) {
	bMeta, bOK := b.meta.(pyClassMemberMeta)
	oMeta, oOK := o.meta.(pyClassMemberMeta)
	tMeta, tOK := t.meta.(pyClassMemberMeta)
	if !bOK || !oOK || !tOK || !bMeta.isMethod || !oMeta.isMethod || !tMeta.isMethod {
		return systemsDecl{}, false
	}
	mergedSrc, ok := tryMergePyFuncBodyLiterals(b.src, o.src, t.src)
	if !ok {
		return systemsDecl{}, false
	}
	res := b
	res.src = mergedSrc
	res.normSrc = normalizeSystemsSrc(mergedSrc)
	return res, true
}

func tryMergePyFuncBodyLiterals(baseSrc, oursSrc, theirsSrc string) (string, bool) {
	bParsed, ok := parsePyFuncForLitMerge(baseSrc)
	if !ok {
		return "", false
	}
	oParsed, ok := parsePyFuncForLitMerge(oursSrc)
	if !ok {
		return "", false
	}
	tParsed, ok := parsePyFuncForLitMerge(theirsSrc)
	if !ok {
		return "", false
	}

	if len(bParsed.lits) == 0 || len(bParsed.lits) != len(oParsed.lits) || len(bParsed.lits) != len(tParsed.lits) {
		return "", false
	}
	if bParsed.skel != oParsed.skel || bParsed.skel != tParsed.skel {
		return "", false
	}

	// Exactly one matching dict literal must be modified, and by both sides.
	targetIdx := -1
	oModCount := 0
	tModCount := 0
	bothModCount := 0
	for i := range bParsed.lits {
		oChanged := oParsed.lits[i].normToks != bParsed.lits[i].normToks
		tChanged := tParsed.lits[i].normToks != bParsed.lits[i].normToks
		if oChanged {
			oModCount++
		}
		if tChanged {
			tModCount++
		}
		if oChanged && tChanged {
			bothModCount++
			targetIdx = i
		}
	}
	if oModCount != 1 || tModCount != 1 || bothModCount != 1 || targetIdx < 0 {
		return "", false
	}

	bLit := bParsed.lits[targetIdx]
	oLit := oParsed.lits[targetIdx]
	tLit := tParsed.lits[targetIdx]

	// Reject any `#` comments inside the target dict literal on any side.
	if pyHasCommentInsideLit(bParsed.src, bLit.toks) ||
		pyHasCommentInsideLit(oParsed.src, oLit.toks) ||
		pyHasCommentInsideLit(tParsed.src, tLit.toks) {
		return "", false
	}

	bEntries, bTrail, ok := extractPyDictEntries(bParsed.src, bLit)
	if !ok {
		return "", false
	}
	oEntries, oTrail, ok := extractPyDictEntries(oParsed.src, oLit)
	if !ok {
		return "", false
	}
	tEntries, tTrail, ok := extractPyDictEntries(tParsed.src, tLit)
	if !ok {
		return "", false
	}

	mergedEntries, ok := mergeKeyedEntries3(bEntries, oEntries, tEntries)
	if !ok {
		return "", false
	}

	bInner := bParsed.src[bLit.openEnd:bLit.closeStart]
	oInner := oParsed.src[oLit.openEnd:oLit.closeStart]
	tInner := tParsed.src[tLit.openEnd:tLit.closeStart]
	multiline := strings.Contains(bInner, "\n") || strings.Contains(oInner, "\n") || strings.Contains(tInner, "\n")

	trailingComma := bTrail
	if len(bEntries) == 0 {
		trailingComma = oTrail || tTrail
	}

	entryIndent, closeIndent := detectLiteralIndent(
		[]string{bParsed.src, oParsed.src, tParsed.src},
		[]int{firstPyEntryStart(bLit), firstPyEntryStart(oLit), firstPyEntryStart(tLit)},
		[]int{bLit.openStart, oLit.openStart, tLit.openStart},
		[]int{bLit.closeStart, oLit.closeStart, tLit.closeStart},
		"    ",
	)

	rendered := renderKeyedLiteralInterior(mergedEntries, multiline, trailingComma, entryIndent, closeIndent, bInner)
	mergedSrc := bParsed.src[:bLit.openEnd] + rendered + bParsed.src[bLit.closeStart:]

	// Self-verify: re-lex and re-parse the merged function and target dict literal.
	reParsed, ok := parsePyFuncForLitMerge(mergedSrc)
	if !ok || len(reParsed.lits) != len(bParsed.lits) || reParsed.skel != bParsed.skel {
		return "", false
	}
	reEntries, _, ok := extractPyDictEntries(reParsed.src, reParsed.lits[targetIdx])
	if !ok || len(reEntries) != len(mergedEntries) {
		return "", false
	}
	seen := make(map[string]struct{}, len(reEntries))
	for _, e := range reEntries {
		if _, dup := seen[e.key]; dup {
			return "", false
		}
		seen[e.key] = struct{}{}
	}
	return mergedSrc, true
}

func parsePyFuncForLitMerge(src string) (*parsedPyFuncForLit, bool) {
	lines, ok := lexPythonLogicalLines(src)
	if !ok || len(lines) == 0 {
		return nil, false
	}

	// Skip leading blanks, comments, and `@decorator` lines to locate `def`/`async def`.
	idx := 0
	for idx < len(lines) {
		ll := lines[idx]
		if ll.isBlank || ll.isComment {
			idx++
			continue
		}
		if len(ll.tokens) > 0 && ll.tokens[0].kind == pyTokPunct && ll.tokens[0].val == "@" {
			idx++
			continue
		}
		break
	}
	if idx >= len(lines) {
		return nil, false
	}

	hdr := lines[idx]
	toks := hdr.tokens
	isDef := len(toks) >= 2 && toks[0].kind == pyTokIdent && toks[0].val == "def" && toks[1].kind == pyTokIdent
	isAsyncDef := len(toks) >= 3 && toks[0].kind == pyTokIdent && toks[0].val == "async" &&
		toks[1].kind == pyTokIdent && toks[1].val == "def" && toks[2].kind == pyTokIdent
	if !isDef && !isAsyncDef {
		return nil, false
	}

	// Locate the depth-0 `:` terminating the `def` signature (after the parameter list `(...)`).
	paramOpen := -1
	for k := 0; k < len(toks); k++ {
		if toks[k].depth == 0 && toks[k].kind == pyTokPunct && toks[k].val == "(" {
			paramOpen = k
			break
		}
	}
	if paramOpen < 0 {
		return nil, false
	}
	paramClose := -1
	for k := paramOpen + 1; k < len(toks); k++ {
		if toks[k].depth == 0 && toks[k].kind == pyTokPunct && toks[k].val == ")" {
			paramClose = k
			break
		}
	}
	if paramClose < 0 {
		return nil, false
	}
	hdrColonIdx := -1
	for k := paramClose + 1; k < len(toks); k++ {
		if toks[k].depth == 0 && toks[k].kind == pyTokPunct && toks[k].val == ":" {
			hdrColonIdx = k
			break
		}
	}
	if hdrColonIdx < 0 {
		return nil, false
	}

	var lits []pyCandidateDictLit
	collectFromTokens := func(lineToks []pyToken) bool {
		for k := 0; k < len(lineToks); k++ {
			if lineToks[k].kind != pyTokPunct || lineToks[k].val != "{" {
				continue
			}
			wantDepth := lineToks[k].depth
			closeIdx := -1
			for m := k + 1; m < len(lineToks); m++ {
				if lineToks[m].kind == pyTokPunct && lineToks[m].val == "}" && lineToks[m].depth == wantDepth {
					closeIdx = m
					break
				}
			}
			if closeIdx < 0 {
				return false
			}
			sub := lineToks[k : closeIdx+1]
			lits = append(lits, pyCandidateDictLit{
				toks:       sub,
				openStart:  sub[0].start,
				openEnd:    sub[0].end,
				closeStart: sub[len(sub)-1].start,
				closeEnd:   sub[len(sub)-1].end,
				normToks:   normalizePyTokens(sub[1 : len(sub)-1]),
			})
			k = closeIdx // outermost only
		}
		return true
	}

	// Handle optional single-line body after `def f(): ...`.
	if hdrColonIdx+1 < len(toks) {
		if !collectFromTokens(toks[hdrColonIdx+1:]) {
			return nil, false
		}
	}

	// Walk indented body logical lines.
	for j := idx + 1; j < len(lines); j++ {
		ll := lines[j]
		if ll.isBlank || ll.isComment {
			continue
		}
		if ll.indent <= hdr.indent {
			return nil, false
		}
		if !collectFromTokens(ll.tokens) {
			return nil, false
		}
	}

	if len(lits) == 0 {
		return nil, false
	}

	var skel strings.Builder
	pos := 0
	for _, lit := range lits {
		if lit.openEnd < pos || lit.closeStart < lit.openEnd {
			return nil, false
		}
		skel.WriteString(src[pos:lit.openEnd])
		pos = lit.closeStart
	}
	skel.WriteString(src[pos:])

	return &parsedPyFuncForLit{
		src:  src,
		lits: lits,
		skel: strings.TrimRight(skel.String(), " \t\n"),
	}, true
}

func pyHasCommentInsideLit(src string, toks []pyToken) bool {
	for i := 0; i+1 < len(toks); i++ {
		gap := src[toks[i].end:toks[i+1].start]
		if strings.IndexByte(gap, '#') >= 0 {
			return true
		}
	}
	return false
}

func extractPyDictEntries(src string, lit pyCandidateDictLit) ([]keyedLitEntry, bool, bool) {
	if len(lit.toks) < 2 {
		return nil, false, false
	}
	innerDepth := lit.toks[0].depth + 1
	inner := lit.toks[1 : len(lit.toks)-1]
	if len(inner) == 0 {
		return nil, false, true
	}

	var slices [][]pyToken
	trailingComma := false
	segStart := 0
	for i, tk := range inner {
		if tk.depth == innerDepth && tk.kind == pyTokPunct && tk.val == "," {
			if i == segStart {
				return nil, false, false
			}
			slices = append(slices, inner[segStart:i])
			segStart = i + 1
			if i == len(inner)-1 {
				trailingComma = true
			}
		}
	}
	if segStart < len(inner) {
		slices = append(slices, inner[segStart:])
	}

	entries := make([]keyedLitEntry, 0, len(slices))
	for _, eToks := range slices {
		if len(eToks) == 0 {
			return nil, false, false
		}
		// Reject `**unpack` (and `*unpack`).
		if eToks[0].kind == pyTokPunct && (eToks[0].val == "**" || eToks[0].val == "*") {
			return nil, false, false
		}
		// Reject dict comprehensions (`for` at innerDepth).
		colonIdx := -1
		for i, tk := range eToks {
			if tk.depth == innerDepth {
				if tk.kind == pyTokIdent && tk.val == "for" {
					return nil, false, false
				}
				if tk.kind == pyTokPunct && tk.val == ":" && colonIdx < 0 {
					colonIdx = i
				}
			}
		}
		// Must have `key: value` (rejects set literals `{"a", "b"}`).
		if colonIdx <= 0 || colonIdx >= len(eToks)-1 {
			return nil, false, false
		}

		key, ok := pyStaticDictKey(eToks[:colonIdx])
		if !ok {
			return nil, false, false
		}
		normVal := normalizePyTokens(eToks[colonIdx+1:])
		raw := extractEntryRawPreservingIndent(src, eToks[0].start, eToks[len(eToks)-1].end)
		entries = append(entries, keyedLitEntry{
			key:     key,
			raw:     raw,
			normVal: normVal,
		})
	}
	return entries, trailingComma, true
}

func pyStaticDictKey(keyToks []pyToken) (string, bool) {
	if len(keyToks) == 1 {
		tk := keyToks[0]
		switch tk.kind {
		case pyTokString:
			return pyCanonicalStringKey(tk.val)
		case pyTokNumber:
			v, ok := parsePyIntLiteral(tk.val)
			if !ok {
				return "", false
			}
			return "int:" + strconv.FormatInt(v, 10), true
		case pyTokIdent:
			// In Python, True == 1 and False == 0 as dict keys, so map them to the
			// same canonical key space to catch `{1: "a", True: "b"}` collisions.
			switch tk.val {
			case "True":
				return "int:1", true
			case "False":
				return "int:0", true
			case "None":
				return "none", true
			default:
				return "", false
			}
		default:
			return "", false
		}
	}
	// Negative integer literal `-1`.
	if len(keyToks) == 2 && keyToks[0].kind == pyTokPunct && keyToks[0].val == "-" && keyToks[1].kind == pyTokNumber {
		v, ok := parsePyIntLiteral(keyToks[1].val)
		if !ok {
			return "", false
		}
		return "int:" + strconv.FormatInt(-v, 10), true
	}
	return "", false
}

func pyCanonicalStringKey(raw string) (string, bool) {
	p := 0
	isBytes := false
	isRaw := false
	for p < len(raw) && raw[p] != '\'' && raw[p] != '"' {
		switch raw[p] {
		case 'f', 'F':
			// Reject f-string dynamic keys.
			return "", false
		case 'b', 'B':
			isBytes = true
		case 'r', 'R':
			isRaw = true
		case 'u', 'U':
		default:
			return "", false
		}
		p++
	}
	if p >= len(raw) {
		return "", false
	}
	q := raw[p]
	body := raw[p:]
	var inner string
	if len(body) >= 6 && body[0] == q && body[1] == q && body[2] == q &&
		body[len(body)-1] == q && body[len(body)-2] == q && body[len(body)-3] == q {
		inner = body[3 : len(body)-3]
	} else if len(body) >= 2 && body[0] == q && body[len(body)-1] == q {
		inner = body[1 : len(body)-1]
	} else {
		return "", false
	}

	var unquoted string
	if isRaw {
		if strings.IndexByte(inner, '\\') >= 0 {
			// Be conservative on raw strings containing backslashes.
			return "", false
		}
		unquoted = inner
	} else if !strings.ContainsRune(inner, '\\') {
		unquoted = inner
	} else {
		var b strings.Builder
		for i := 0; i < len(inner); i++ {
			if inner[i] != '\\' {
				b.WriteByte(inner[i])
				continue
			}
			if i+1 >= len(inner) {
				return "", false
			}
			i++
			switch inner[i] {
			case '\\', '\'', '"':
				b.WriteByte(inner[i])
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'a':
				b.WriteByte('\a')
			case 'v':
				b.WriteByte('\v')
			case '0':
				b.WriteByte(0)
			default:
				// Complex or unrecognized escape sequence; fail safe.
				return "", false
			}
		}
		unquoted = b.String()
	}

	if isBytes {
		return "bytes:" + unquoted, true
	}
	return "str:" + unquoted, true
}

func parsePyIntLiteral(raw string) (int64, bool) {
	if strings.ContainsAny(raw, ".eEjJ") {
		return 0, false
	}
	cleaned := strings.ReplaceAll(raw, "_", "")
	v, err := strconv.ParseInt(cleaned, 0, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func normalizePyTokens(toks []pyToken) string {
	var b strings.Builder
	for i, tk := range toks {
		if i > 0 {
			b.WriteByte(0)
		}
		b.WriteString(strconv.Itoa(int(tk.kind)))
		b.WriteByte(':')
		b.WriteString(tk.val)
	}
	return b.String()
}

func firstPyEntryStart(lit pyCandidateDictLit) int {
	if len(lit.toks) > 2 {
		return lit.toks[1].start
	}
	return -1
}

// ---------------------------------------------------------------------------
// Shared formatting / indentation helpers for TS/JS & Python literals
// ---------------------------------------------------------------------------

func extractEntryRawPreservingIndent(src string, startOff, endOff int) string {
	lineStart := startOff
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}
	onlyWS := true
	for i := lineStart; i < startOff; i++ {
		if src[i] != ' ' && src[i] != '\t' {
			onlyWS = false
			break
		}
	}
	if onlyWS {
		return strings.TrimRight(src[lineStart:endOff], " \t\r\n")
	}
	return strings.TrimSpace(src[startOff:endOff])
}

func detectLiteralIndent(srcs []string, firstEntryStarts, openStarts, closeStarts []int, indentStep string) (entryIndent, closeIndent string) {
	for i := range srcs {
		if closeStarts[i] >= 0 {
			ci := leadingIndentIfOwnLine(srcs[i], closeStarts[i])
			if ci != "" || isAtLineStart(srcs[i], closeStarts[i]) {
				closeIndent = ci
				break
			}
		}
	}
	if closeIndent == "" && len(srcs) > 0 && openStarts[0] >= 0 {
		closeIndent = tsPyLeadingIndentAtOffset([]byte(srcs[0]), openStarts[0])
	}

	for i := range srcs {
		if firstEntryStarts[i] >= 0 && isAtLineStart(srcs[i], firstEntryStarts[i]) {
			entryIndent = leadingIndentIfOwnLine(srcs[i], firstEntryStarts[i])
			if entryIndent != "" {
				break
			}
		}
	}
	if entryIndent == "" {
		if strings.Contains(closeIndent, "\t") {
			entryIndent = closeIndent + "\t"
		} else {
			entryIndent = closeIndent + indentStep
		}
	}
	return entryIndent, closeIndent
}

func isAtLineStart(src string, off int) bool {
	ls := off
	for ls > 0 && src[ls-1] != '\n' {
		ls--
	}
	for i := ls; i < off; i++ {
		if src[i] != ' ' && src[i] != '\t' {
			return false
		}
	}
	return true
}

func leadingIndentIfOwnLine(src string, off int) string {
	ls := off
	for ls > 0 && src[ls-1] != '\n' {
		ls--
	}
	for i := ls; i < off; i++ {
		if src[i] != ' ' && src[i] != '\t' {
			return ""
		}
	}
	return src[ls:off]
}

func renderKeyedLiteralInterior(entries []keyedLitEntry, multiline, trailingComma bool, entryIndent, closeIndent, baseInner string) string {
	if len(entries) == 0 {
		return ""
	}
	if !multiline {
		pad := ""
		if len(baseInner) > 0 && (baseInner[0] == ' ' || baseInner[len(baseInner)-1] == ' ') {
			pad = " "
		}
		var b strings.Builder
		b.WriteString(pad)
		for i, e := range entries {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strings.TrimSpace(e.raw))
		}
		if trailingComma {
			b.WriteByte(',')
		}
		b.WriteString(pad)
		return b.String()
	}

	var b strings.Builder
	b.WriteByte('\n')
	for i, e := range entries {
		b.WriteString(reindentPreservingRelative(e.raw, entryIndent))
		if trailingComma || i < len(entries)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(closeIndent)
	return b.String()
}

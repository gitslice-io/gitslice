package merge

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// mergeBraceLang runs the deterministic, fail-safe 2-stage structural 3-way
// auto-merge for the 10 brace-delimited / structured languages.
func mergeBraceLang(ext string, base, ours, theirs []byte) ([]byte, bool) {
	prof, ok := braceProfileForExt(ext)
	if !ok {
		return nil, false
	}

	b, ok := braceParseFile(base, prof)
	if !ok || b.hasPreprocHazard {
		return nil, false
	}
	o, ok := braceParseFile(ours, prof)
	if !ok || o.hasPreprocHazard {
		return nil, false
	}
	t, ok := braceParseFile(theirs, prof)
	if !ok || t.hasPreprocHazard {
		return nil, false
	}

	if !braceCompatibleHeaders(b, o, t) {
		return nil, false
	}
	trailingClose, ok := braceMergeOptionalString(b.trailingClose, o.trailingClose, t.trailingClose)
	if !ok {
		return nil, false
	}

	mergedHeader, headerClean := diffutil.Merge3(b.header, o.header, t.header, "ours", "theirs")
	if !headerClean {
		return nil, false
	}

	mergedImports, importsOK := braceMergeImports(b, o, t, prof)
	if !importsOK {
		return nil, false
	}

	// Stage 1: If the post-import body merges cleanly at line level, combine the
	// structurally merged imports with the line-merged body to preserve all body
	// formatting and comments verbatim.
	bodyBase := braceBodySlice(b)
	bodyOurs := braceBodySlice(o)
	bodyTheirs := braceBodySlice(t)
	if mergedBody, bodyClean := diffutil.Merge3(bodyBase, bodyOurs, bodyTheirs, "ours", "theirs"); bodyClean {
		if out, ok := braceAssembleAndVerify(prof, mergedHeader, mergedImports, nil, mergedBody, trailingClose); ok {
			return out, true
		}
	}

	// Stage 2: Full top-level declaration & recursive container member 3-way merge.
	if b.hasUnattached || o.hasUnattached || t.hasUnattached {
		return nil, false
	}
	if b.hasDupKeys || o.hasDupKeys || t.hasDupKeys {
		return nil, false
	}

	mergedPostImport, postImportClean := diffutil.Merge3(b.postImport, o.postImport, t.postImport, "ours", "theirs")
	if !postImportClean {
		return nil, false
	}

	mergedDecls, declsOK := mergeSystemsDecls(b.decls, o.decls, t.decls, braceMergeMatchingContainer(prof))
	if !declsOK {
		return nil, false
	}

	var bodyBuf bytes.Buffer
	for i, d := range mergedDecls {
		if i > 0 {
			bodyBuf.WriteString("\n\n")
		}
		bodyBuf.WriteString(strings.TrimSpace(d.src))
	}
	if bodyBuf.Len() > 0 {
		bodyBuf.WriteByte('\n')
	}

	return braceAssembleAndVerify(prof, mergedHeader, mergedImports, mergedPostImport, bodyBuf.Bytes(), trailingClose)
}

func braceBodySlice(f *braceParsedFile) []byte {
	end := len(f.src)
	if f.trailingClose != "" {
		if pos := bytesLastIndexClosePHP(f.src); pos >= f.bodyOffset {
			end = pos
		}
	}
	if f.bodyOffset > end {
		return nil
	}
	return f.src[f.bodyOffset:end]
}

func braceCompatibleHeaders(b, o, t *braceParsedFile) bool {
	keys := map[string]struct{}{}
	for k := range b.headerMeta {
		keys[k] = struct{}{}
	}
	for k := range o.headerMeta {
		keys[k] = struct{}{}
	}
	for k := range t.headerMeta {
		keys[k] = struct{}{}
	}
	for k := range keys {
		if !compatibleOptionalName(b.headerMeta[k], o.headerMeta[k], t.headerMeta[k]) {
			return false
		}
	}
	// Strict pragma compatibility (especially Solidity pragma solidity & QML pragma).
	bp := strings.Join(b.headerPragmas, "\n")
	op := strings.Join(o.headerPragmas, "\n")
	tp := strings.Join(t.headerPragmas, "\n")
	return compatibleOptionalName(bp, op, tp)
}

func braceMergeOptionalString(b, o, t string) (string, bool) {
	switch {
	case o == t:
		return o, true
	case o == b:
		return t, true
	case t == b:
		return o, true
	default:
		return "", false
	}
}

// ---------------------------------------------------------------------------
// Import / Use / Export / Part / Include 3-way merger
// ---------------------------------------------------------------------------

func braceMergeImports(b, o, t *braceParsedFile, prof braceLangProfile) ([]byte, bool) {
	specEqual := func(a, c braceImportSpec) bool {
		if a.key != c.key || a.raw != c.raw || a.alias != c.alias || a.doc != c.doc || a.comment != c.comment {
			return false
		}
		if len(a.selective) != len(c.selective) {
			return false
		}
		for i := range a.selective {
			if a.selective[i] != c.selective[i] {
				return false
			}
		}
		return true
	}
	listEqual := func(x, y []braceImportSpec) bool {
		if len(x) != len(y) {
			return false
		}
		xm := make(map[string]braceImportSpec, len(x))
		for _, s := range x {
			xm[s.key] = s
		}
		for _, s := range y {
			other, ok := xm[s.key]
			if !ok || !specEqual(other, s) {
				return false
			}
		}
		return true
	}

	if listEqual(o.imports, t.imports) {
		return o.importRaw, true
	}
	if listEqual(b.imports, o.imports) {
		return t.importRaw, true
	}
	if listEqual(b.imports, t.imports) {
		return o.importRaw, true
	}

	toMap := func(list []braceImportSpec) (map[string]braceImportSpec, bool) {
		m := make(map[string]braceImportSpec, len(list))
		for _, s := range list {
			if _, dup := m[s.key]; dup {
				return nil, false
			}
			m[s.key] = s
		}
		return m, true
	}

	bMap, ok := toMap(b.imports)
	if !ok {
		return nil, false
	}
	oMap, ok := toMap(o.imports)
	if !ok {
		return nil, false
	}
	tMap, ok := toMap(t.imports)
	if !ok {
		return nil, false
	}

	// Wildcard hazard check across concurrent additions/removals.
	var oChanges, tChanges []braceImportSpec
	for k, s := range oMap {
		if bs, inB := bMap[k]; !inB || !specEqual(bs, s) {
			oChanges = append(oChanges, s)
		}
	}
	for k, s := range tMap {
		if bs, inB := bMap[k]; !inB || !specEqual(bs, s) {
			tChanges = append(tChanges, s)
		}
	}
	for k, s := range bMap {
		if _, inO := oMap[k]; !inO {
			oChanges = append(oChanges, s)
		}
		if _, inT := tMap[k]; !inT {
			tChanges = append(tChanges, s)
		}
	}
	for _, a := range oChanges {
		for _, c := range tChanges {
			if a.wildcardScope != "" && c.wildcardScope != "" {
				return nil, false
			}
			if a.wildcardScope != "" && strings.HasPrefix(c.modulePath, a.wildcardScope) {
				return nil, false
			}
			if c.wildcardScope != "" && strings.HasPrefix(a.modulePath, c.wildcardScope) {
				return nil, false
			}
		}
	}

	mergedMap := make(map[string]braceImportSpec)

	// Base imports: kept, modified, or deleted.
	for k, bs := range bMap {
		os, inO := oMap[k]
		ts, inT := tMap[k]
		if !inO && !inT {
			continue
		}
		if !inO {
			if !specEqual(ts, bs) {
				return nil, false // ours deleted, theirs modified
			}
			continue
		}
		if !inT {
			if !specEqual(os, bs) {
				return nil, false // theirs deleted, ours modified
			}
			continue
		}
		oChanged := !specEqual(os, bs)
		tChanged := !specEqual(ts, bs)
		switch {
		case !oChanged && !tChanged:
			mergedMap[k] = bs
		case oChanged && !tChanged:
			mergedMap[k] = os
		case !oChanged && tChanged:
			mergedMap[k] = ts
		case specEqual(os, ts):
			mergedMap[k] = os
		default:
			// Attempt selective import set merge (Gleam, Solidity, Scala) if applicable.
			mergedSpec, ok := braceMergeSelectiveSpec(bs, os, ts, prof.lang)
			if !ok {
				return nil, false
			}
			mergedMap[k] = mergedSpec
		}
	}

	// Additions on theirs.
	for k, ts := range tMap {
		if _, inB := bMap[k]; !inB {
			mergedMap[k] = ts
		}
	}
	// Additions on ours.
	for k, os := range oMap {
		if _, inB := bMap[k]; !inB {
			if existing, exists := mergedMap[k]; exists {
				if specEqual(existing, os) {
					continue
				}
				if len(existing.selective) > 0 && len(os.selective) > 0 && existing.alias == os.alias {
					emptyBase := braceImportSpec{
						group:      existing.group,
						kind:       existing.kind,
						key:        existing.key,
						modulePath: existing.modulePath,
						alias:      existing.alias,
					}
					mergedSpec, ok := braceMergeSelectiveSpec(emptyBase, os, existing, prof.lang)
					if !ok {
						return nil, false
					}
					mergedMap[k] = mergedSpec
					continue
				}
				return nil, false
			}
			mergedMap[k] = os
		}
	}

	// Verify no local-name collisions across distinct merged imports.
	seenLocal := map[string]string{}
	specs := make([]braceImportSpec, 0, len(mergedMap))
	for _, s := range mergedMap {
		for _, ln := range s.localNames {
			if ln == "" {
				continue
			}
			if prevKey, dup := seenLocal[ln]; dup && prevKey != s.key {
				return nil, false
			}
			seenLocal[ln] = s.key
		}
		specs = append(specs, s)
	}

	sort.Slice(specs, func(i, j int) bool {
		if specs[i].group != specs[j].group {
			return specs[i].group < specs[j].group
		}
		if specs[i].key != specs[j].key {
			return specs[i].key < specs[j].key
		}
		return specs[i].raw < specs[j].raw
	})

	var buf bytes.Buffer
	prevGroup := -1
	for _, s := range specs {
		if prevGroup >= 0 && s.group != prevGroup {
			buf.WriteByte('\n')
		}
		prevGroup = s.group
		if s.doc != "" {
			buf.WriteString(s.doc)
			buf.WriteByte('\n')
		}
		buf.WriteString(s.raw)
		if s.comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(s.comment)
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes(), true
}

func braceMergeSelectiveSpec(bs, os, ts braceImportSpec, lang braceLang) (braceImportSpec, bool) {
	if len(os.selective) == 0 && len(ts.selective) == 0 {
		return braceImportSpec{}, false
	}
	if len(bs.selective) == 0 && (bs.raw != "" && (len(os.selective) == 0 || len(ts.selective) == 0)) {
		return braceImportSpec{}, false
	}
	alias, ok := braceMergeOptionalString(bs.alias, os.alias, ts.alias)
	if !ok {
		return braceImportSpec{}, false
	}
	doc, ok := braceMergeOptionalString(bs.doc, os.doc, ts.doc)
	if !ok {
		return braceImportSpec{}, false
	}
	comment, ok := braceMergeOptionalString(bs.comment, os.comment, ts.comment)
	if !ok {
		return braceImportSpec{}, false
	}

	toSet := func(xs []string) map[string]struct{} {
		m := make(map[string]struct{}, len(xs))
		for _, x := range xs {
			m[x] = struct{}{}
		}
		return m
	}
	bSet := toSet(bs.selective)
	oSet := toSet(os.selective)
	tSet := toSet(ts.selective)

	mergedSet := map[string]struct{}{}
	for x := range bSet {
		_, inO := oSet[x]
		_, inT := tSet[x]
		if inO && inT {
			mergedSet[x] = struct{}{}
		}
	}
	for x := range oSet {
		if _, inB := bSet[x]; !inB {
			mergedSet[x] = struct{}{}
		}
	}
	for x := range tSet {
		if _, inB := bSet[x]; !inB {
			mergedSet[x] = struct{}{}
		}
	}
	if len(mergedSet) == 0 {
		return braceImportSpec{}, false
	}
	mergedItems := make([]string, 0, len(mergedSet))
	for x := range mergedSet {
		mergedItems = append(mergedItems, x)
	}
	sort.Strings(mergedItems)

	// Recompute bound local names and verify no collisions inside the merged selective import.
	localSeen := map[string]struct{}{}
	var locals []string
	if lang == braceLangGleam {
		if alias != "" {
			locals = append(locals, "mod:"+alias)
		} else {
			locals = append(locals, "mod:"+braceLastSegment(bs.modulePath, "/"))
		}
	}
	for _, item := range mergedItems {
		fields := strings.Fields(item)
		if len(fields) == 0 {
			continue
		}
		local := fields[len(fields)-1]
		if lang == braceLangGleam && fields[0] == "type" {
			local = "type:" + local
		}
		if _, dup := localSeen[local]; dup {
			return braceImportSpec{}, false
		}
		localSeen[local] = struct{}{}
		locals = append(locals, local)
	}

	out := braceImportSpec{
		group:      bs.group,
		kind:       bs.kind,
		key:        bs.key,
		modulePath: bs.modulePath,
		selective:  mergedItems,
		alias:      alias,
		localNames: locals,
		doc:        doc,
		comment:    comment,
	}
	out.raw = braceRenderSelectiveImport(out, lang)
	return out, true
}

// ---------------------------------------------------------------------------
// Recursive container member 3-way merger
// ---------------------------------------------------------------------------

func braceMergeMatchingContainer(prof braceLangProfile) func(b, o, t systemsDecl) (systemsDecl, bool) {
	var mergeFn func(b, o, t systemsDecl) (systemsDecl, bool)
	mergeFn = func(bd, od, td systemsDecl) (systemsDecl, bool) {
		bm, ok1 := bd.meta.(braceContainerMeta)
		om, ok2 := od.meta.(braceContainerMeta)
		tm, ok3 := td.meta.(braceContainerMeta)
		if !ok1 || !ok2 || !ok3 {
			return systemsDecl{}, false
		}
		if bm.lang != om.lang || bm.lang != tm.lang || bm.kind != om.kind || bm.kind != tm.kind {
			return systemsDecl{}, false
		}
		if bm.openDelim != om.openDelim || bm.openDelim != tm.openDelim {
			return systemsDecl{}, false
		}

		// 3-way merge container header.
		mergedHeader := bm.headerRaw
		switch {
		case om.headerNorm == bm.headerNorm && tm.headerNorm == bm.headerNorm:
			mergedHeader = bm.headerRaw
		case om.headerNorm != bm.headerNorm && tm.headerNorm == bm.headerNorm:
			mergedHeader = om.headerRaw
		case tm.headerNorm != bm.headerNorm && om.headerNorm == bm.headerNorm:
			mergedHeader = tm.headerRaw
		case om.headerNorm == tm.headerNorm:
			mergedHeader = om.headerRaw
		default:
			return systemsDecl{}, false
		}

		// 3-way merge closing delimiter (e.g., `endmodule` vs `endmodule : foo`).
		mergedClose, ok := braceMergeOptionalString(bm.closeDelim, om.closeDelim, tm.closeDelim)
		if !ok {
			return systemsDecl{}, false
		}

		bBody, ok := braceParseContainerBody(bm, prof)
		if !ok || bBody.hasHazard {
			return systemsDecl{}, false
		}
		oBody, ok := braceParseContainerBody(om, prof)
		if !ok || oBody.hasHazard {
			return systemsDecl{}, false
		}
		tBody, ok := braceParseContainerBody(tm, prof)
		if !ok || tBody.hasHazard {
			return systemsDecl{}, false
		}
		if bBody.hasUnattached || oBody.hasUnattached || tBody.hasUnattached {
			return systemsDecl{}, false
		}
		if bBody.hasDupKeys || oBody.hasDupKeys || tBody.hasDupKeys {
			return systemsDecl{}, false
		}

		mergedEnumConsts := ""
		if bm.hasEnumConst {
			bC := normalizeSystemsSrc(bBody.enumConsts)
			oC := normalizeSystemsSrc(oBody.enumConsts)
			tC := normalizeSystemsSrc(tBody.enumConsts)
			switch {
			case oC == bC && tC == bC:
				mergedEnumConsts = bBody.enumConsts
			case oC != bC && tC == bC:
				mergedEnumConsts = oBody.enumConsts
			case tC != bC && oC == bC:
				mergedEnumConsts = tBody.enumConsts
			case oC == tC:
				mergedEnumConsts = oBody.enumConsts
			default:
				return systemsDecl{}, false
			}
		}

		mergedMembers, ok := mergeSystemsDecls(bBody.members, oBody.members, tBody.members, mergeFn)
		if !ok {
			return systemsDecl{}, false
		}

		memberIndent := bBody.memberIndent
		if memberIndent == "" {
			memberIndent = oBody.memberIndent
		}
		if memberIndent == "" {
			memberIndent = tBody.memberIndent
		}
		if memberIndent == "" {
			memberIndent = bm.indent + "    "
		}

		var buf bytes.Buffer
		buf.WriteString(mergedHeader)
		if bm.openDelim != "" {
			buf.WriteByte(' ')
			buf.WriteString(bm.openDelim)
		}
		buf.WriteByte('\n')

		wroteSection := false
		if strings.TrimSpace(mergedEnumConsts) != "" {
			buf.WriteString(reindentBlock(mergedEnumConsts, memberIndent))
			buf.WriteByte('\n')
			wroteSection = true
		}
		compactMembers := prof.lang == braceLangDTS || prof.lang == braceLangQML
		for i, m := range mergedMembers {
			if i > 0 || wroteSection {
				if !compactMembers || strings.Contains(m.src, "\n") || (i > 0 && strings.Contains(mergedMembers[i-1].src, "\n")) {
					buf.WriteByte('\n')
				}
			}
			buf.WriteString(reindentBlock(m.src, memberIndent))
			buf.WriteByte('\n')
		}
		buf.WriteString(bm.indent)
		buf.WriteString(mergedClose)

		outSrc := buf.String()
		return systemsDecl{
			key:     bd.key,
			symbols: bd.symbols,
			src:     outSrc,
			normSrc: normalizeSystemsSrc(outSrc),
		}, true
	}
	return mergeFn
}

func braceAssembleAndVerify(prof braceLangProfile, header, imports, postImport, body []byte, trailingClose string) ([]byte, bool) {
	var buf bytes.Buffer
	writePart := func(p []byte) {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) == 0 {
			return
		}
		if buf.Len() > 0 {
			if buf.Bytes()[buf.Len()-1] != '\n' {
				buf.WriteByte('\n')
			}
			buf.WriteByte('\n')
		}
		buf.Write(trimmed)
		buf.WriteByte('\n')
	}

	if len(bytes.TrimSpace(header)) > 0 {
		buf.Write(bytes.TrimRight(header, " \t\r\n"))
		buf.WriteByte('\n')
	}
	writePart(imports)
	writePart(postImport)
	writePart(body)
	if trailingClose != "" {
		buf.WriteString(trailingClose)
		buf.WriteByte('\n')
	}

	out := buf.Bytes()
	if len(out) == 0 {
		return out, true
	}
	parsed, ok := braceParseFile(out, prof)
	if !ok || parsed.hasDupKeys || parsed.hasPreprocHazard {
		return nil, false
	}
	return out, true
}

// ---------------------------------------------------------------------------
// Post-merge validation (ValidateMerged hook with conservative-parser guard)
// ---------------------------------------------------------------------------

func validateBraceLangMerged(ext string, base, ours, theirs, merged []byte) (string, bool) {
	prof, ok := braceProfileForExt(ext)
	if !ok {
		return "", true
	}

	// Hard syntax gate: if base lexes cleanly, merged MUST lex cleanly (balanced
	// delimiters, terminated strings/comments, valid PHP envelope).
	if _, ok := braceLex(base, prof); !ok {
		return "", true
	}
	if _, ok := braceLex(merged, prof); !ok {
		return fmt.Sprintf("%s: merged output has syntax or unbalanced delimiter error", prof.name), false
	}

	bParsed, bOK := braceParseFile(base, prof)
	if !bOK || bParsed.hasPreprocHazard {
		return "", true
	}
	mParsed, mOK := braceParseFile(merged, prof)
	if !mOK {
		// Conservative-parser subset guard (#75): only reject a failed structural
		// parse when BOTH ours and theirs parsed cleanly within the subset.
		oParsed, oOK := braceParseFile(ours, prof)
		tParsed, tOK := braceParseFile(theirs, prof)
		if oOK && !oParsed.hasPreprocHazard && tOK && !tParsed.hasPreprocHazard {
			return fmt.Sprintf("%s: merged output failed structural parse", prof.name), false
		}
		return "", true
	}
	if mParsed.hasPreprocHazard {
		return "", true
	}

	bCounts := braceCollectDeclCounts(bParsed.decls, prof)
	mCounts := braceCollectDeclCounts(mParsed.decls, prof)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("%s: duplicate declaration %q", prof.name, dup), false
	}
	return "", true
}

func braceCollectDeclCounts(decls []systemsDecl, prof braceLangProfile) map[string]int {
	counts := map[string]int{}
	var walk func(items []systemsDecl, scope string)
	walk = func(items []systemsDecl, scope string) {
		// Count container key occurrences in this scope to avoid conflating
		// members of two legally repeated blocks (e.g., Swift extensions or DTS &refs).
		keyFreq := map[string]int{}
		for _, d := range items {
			keyFreq[d.key]++
		}
		for _, d := range items {
			skipCount := false
			switch prof.lang {
			case braceLangKotlin:
				// Multiple `init { ... }` blocks in a Kotlin class are legal.
				if d.key == "init" {
					skipCount = true
				}
			case braceLangSwift:
				// Multiple `extension Foo` blocks in the same Swift file are legal.
				if strings.HasPrefix(d.key, "ext:") {
					skipCount = true
				}
			case braceLangQML:
				// Multiple unnamed child QML items (e.g., two `Rectangle { ... }` without id) are legal.
				if strings.HasPrefix(d.key, "child:") && !strings.Contains(d.key, "#") {
					skipCount = true
				}
			case braceLangSystemVerilog:
				// Multiple unlabeled procedural blocks (`always_comb`, `always_ff`, `initial`, ...) are legal.
				switch d.key {
				case "always_ff", "always_comb", "always_latch", "always", "initial":
					skipCount = true
				}
			case braceLangDTS:
				// Multiple `&ref { ... };` overlays in a DTS file are legal.
				if strings.HasPrefix(d.key, "ref:") {
					skipCount = true
				}
			}

			k := d.key
			if scope != "" {
				k = scope + "::" + k
			}
			if !skipCount {
				counts[k]++
				for _, sym := range d.symbols {
					if sym == "" || sym == d.key {
						continue
					}
					sk := sym
					if scope != "" && !strings.HasPrefix(sym, "label:") {
						sk = scope + "::" + sym
					}
					counts[sk]++
				}
			}

			if cm, isContainer := d.meta.(braceContainerMeta); isContainer && keyFreq[d.key] == 1 {
				if body, ok := braceParseContainerBody(cm, prof); ok && !body.hasHazard {
					walk(body.members, k)
				}
			}
		}
	}
	walk(decls, "")
	return counts
}

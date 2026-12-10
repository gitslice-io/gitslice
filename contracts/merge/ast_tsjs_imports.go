package merge

import (
	"bytes"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------
// TS/JS Stage 1: Import Merging
// ---------------------------------------------------------------------------

func mergeTSImports(b, o, t *parsedTSFile) ([]byte, bool) {
	if bytes.Equal(o.importRaw, t.importRaw) {
		return o.importRaw, true
	}
	if bytes.Equal(b.importRaw, o.importRaw) {
		return t.importRaw, true
	}
	if bytes.Equal(b.importRaw, t.importRaw) {
		return o.importRaw, true
	}

	if b.hasDupImpKeys || o.hasDupImpKeys || t.hasDupImpKeys {
		return nil, false
	}
	if b.hasFloatImpCmt || o.hasFloatImpCmt || t.hasFloatImpCmt {
		return nil, false
	}

	baseIndex := make(map[tsImportKey]int, len(b.imports))
	for i, imp := range b.imports {
		baseIndex[imp.key] = i
	}

	indexSide := func(imps []tsImportStmt) (map[tsImportKey]tsImportStmt, [][]tsImportStmt, bool) {
		byKey := make(map[tsImportKey]tsImportStmt, len(imps))
		slots := make([][]tsImportStmt, len(b.imports)+1)
		lastBaseIdx := -1
		for _, imp := range imps {
			byKey[imp.key] = imp
			if idx, inBase := baseIndex[imp.key]; inBase {
				if idx < lastBaseIdx {
					// Surviving base imports were reordered; fail safe (especially important for side-effects).
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], imp)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(o.imports)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(t.imports)
	if !ok {
		return nil, false
	}

	// Track additions by theirs across all slots so concurrent additions of the
	// same module key merge together cleanly instead of duplicating.
	addedTheirs := make(map[tsImportKey]tsImportStmt)
	for _, slot := range theirsSlots {
		for _, imp := range slot {
			addedTheirs[imp.key] = imp
		}
	}
	addedOurs := make(map[tsImportKey]tsImportStmt)
	for _, slot := range oursSlots {
		for _, imp := range slot {
			addedOurs[imp.key] = imp
		}
	}

	var merged []tsImportStmt
	emittedKeys := make(map[tsImportKey]struct{})

	emit := func(imp tsImportStmt) bool {
		if _, dup := emittedKeys[imp.key]; dup {
			return false
		}
		emittedKeys[imp.key] = struct{}{}
		merged = append(merged, imp)
		return true
	}

	emitSlot := func(slotIdx int) bool {
		for _, timp := range theirsSlots[slotIdx] {
			if oimp, bothAdded := addedOurs[timp.key]; bothAdded {
				comb, ok := mergeTwoAddedTSImports(oimp, timp)
				if !ok {
					return false
				}
				if !emit(comb) {
					return false
				}
				continue
			}
			if !emit(timp) {
				return false
			}
		}
		for _, oimp := range oursSlots[slotIdx] {
			if _, bothAdded := addedTheirs[oimp.key]; bothAdded {
				continue // already merged & emitted above
			}
			if !emit(oimp) {
				return false
			}
		}
		return true
	}

	for i, bimp := range b.imports {
		if !emitSlot(i) {
			return nil, false
		}
		oimp, inO := oursByKey[bimp.key]
		timp, inT := theirsByKey[bimp.key]

		switch {
		case !inO && !inT:
			// Both deleted.
		case !inO && inT:
			if !tsImportStmtsEqual(bimp, timp) {
				return nil, false // ours deleted, theirs modified
			}
		case inO && !inT:
			if !tsImportStmtsEqual(bimp, oimp) {
				return nil, false // theirs deleted, ours modified
			}
		default:
			comb, keep, ok := mergeThreeWayTSImport(bimp, oimp, timp)
			if !ok {
				return nil, false
			}
			if keep && !emit(comb) {
				return nil, false
			}
		}
	}
	if !emitSlot(len(b.imports)) {
		return nil, false
	}

	// Verify no local binding collisions across all merged imports, and no
	// conflicting default/namespace imports for the same module across separate keys.
	if !validateMergedTSImports(merged) {
		return nil, false
	}

	if len(merged) == 0 {
		return nil, true
	}

	var buf bytes.Buffer
	for i, imp := range merged {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(imp.raw)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), true
}

func tsImportStmtsEqual(a, b tsImportStmt) bool {
	if a.isSideEffect != b.isSideEffect || a.isTypeOnly != b.isTypeOnly ||
		a.defaultName != b.defaultName || a.namespace != b.namespace ||
		a.modulePath != b.modulePath || a.attributes != b.attributes ||
		a.leadingDoc != b.leadingDoc || a.trailingComment != b.trailingComment ||
		len(a.named) != len(b.named) {
		return false
	}
	for i := range a.named {
		if a.named[i] != b.named[i] {
			return false
		}
	}
	return true
}

func mergeThreeWayTSImport(b, o, t tsImportStmt) (tsImportStmt, bool, bool) {
	if tsImportStmtsEqual(o, t) {
		return o, true, true
	}
	if tsImportStmtsEqual(b, o) {
		return t, true, true
	}
	if tsImportStmtsEqual(b, t) {
		return o, true, true
	}

	if b.isSideEffect {
		// Side-effect imports only differ in comments/attributes -> conflict.
		return tsImportStmt{}, false, false
	}
	if b.hasInnerComment || o.hasInnerComment || t.hasInnerComment {
		return tsImportStmt{}, false, false
	}

	leadDoc, ok := tsPyMergeOptionalString3(b.leadingDoc, o.leadingDoc, t.leadingDoc)
	if !ok {
		return tsImportStmt{}, false, false
	}
	trailCmt, ok := tsPyMergeOptionalString3(b.trailingComment, o.trailingComment, t.trailingComment)
	if !ok {
		return tsImportStmt{}, false, false
	}
	defName, ok := tsPyMergeOptionalString3(b.defaultName, o.defaultName, t.defaultName)
	if !ok {
		return tsImportStmt{}, false, false
	}
	nsName, ok := tsPyMergeOptionalString3(b.namespace, o.namespace, t.namespace)
	if !ok {
		return tsImportStmt{}, false, false
	}

	named, ok := mergeTSNamedSpecs3(b.named, o.named, t.named)
	if !ok {
		return tsImportStmt{}, false, false
	}
	if nsName != "" && len(named) > 0 {
		// Invalid JS/TS syntax: cannot combine `* as ns` and `{ a }` in one import statement.
		return tsImportStmt{}, false, false
	}
	if defName == "" && nsName == "" && len(named) == 0 {
		// All bindings removed across both sides.
		return tsImportStmt{}, false, true
	}

	res := b
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.defaultName = defName
	res.namespace = nsName
	res.named = named
	res.multiline = b.multiline || o.multiline || t.multiline
	if o.indent != "" {
		res.indent = o.indent
	} else if t.indent != "" {
		res.indent = t.indent
	}
	res.raw = renderTSImportStmt(res)
	return res, true, true
}

func mergeTwoAddedTSImports(o, t tsImportStmt) (tsImportStmt, bool) {
	if tsImportStmtsEqual(o, t) {
		return o, true
	}
	if o.isSideEffect || t.isSideEffect {
		if o.modulePath == t.modulePath && o.attributes == t.attributes {
			// Deduplicate identical side-effect import if comments don't conflict.
			leadDoc, ok := tsPyMergeOptionalString2(o.leadingDoc, t.leadingDoc)
			if !ok {
				return tsImportStmt{}, false
			}
			trailCmt, ok := tsPyMergeOptionalString2(o.trailingComment, t.trailingComment)
			if !ok {
				return tsImportStmt{}, false
			}
			res := o
			res.leadingDoc = leadDoc
			res.trailingComment = trailCmt
			if res.leadingDoc != o.leadingDoc || res.trailingComment != o.trailingComment {
				res.raw = renderTSImportStmt(res)
			}
			return res, true
		}
		return tsImportStmt{}, false
	}
	if o.hasInnerComment || t.hasInnerComment {
		return tsImportStmt{}, false
	}

	leadDoc, ok := tsPyMergeOptionalString2(o.leadingDoc, t.leadingDoc)
	if !ok {
		return tsImportStmt{}, false
	}
	trailCmt, ok := tsPyMergeOptionalString2(o.trailingComment, t.trailingComment)
	if !ok {
		return tsImportStmt{}, false
	}
	defName, ok := tsPyMergeOptionalString2(o.defaultName, t.defaultName)
	if !ok {
		return tsImportStmt{}, false
	}
	nsName, ok := tsPyMergeOptionalString2(o.namespace, t.namespace)
	if !ok {
		return tsImportStmt{}, false
	}
	named, ok := mergeTSNamedSpecs3(nil, o.named, t.named)
	if !ok {
		return tsImportStmt{}, false
	}
	if nsName != "" && len(named) > 0 {
		return tsImportStmt{}, false
	}

	res := t
	res.leadingDoc = leadDoc
	res.trailingComment = trailCmt
	res.defaultName = defName
	res.namespace = nsName
	res.named = named
	res.multiline = o.multiline || t.multiline
	res.raw = renderTSImportStmt(res)
	return res, true
}

func tsPyMergeOptionalString3(b, o, t string) (string, bool) {
	if o == t {
		return o, true
	}
	if o == b {
		return t, true
	}
	if t == b {
		return o, true
	}
	return "", false
}

func tsPyMergeOptionalString2(o, t string) (string, bool) {
	if o == t {
		return o, true
	}
	if o == "" {
		return t, true
	}
	if t == "" {
		return o, true
	}
	return "", false
}

func mergeTSNamedSpecs3(baseSpecs, oursSpecs, theirsSpecs []tsNamedSpec) ([]tsNamedSpec, bool) {
	indexSpecs := func(specs []tsNamedSpec) (map[string]tsNamedSpec, bool) {
		m := make(map[string]tsNamedSpec, len(specs))
		locals := make(map[string]struct{}, len(specs))
		for _, s := range specs {
			if _, dup := m[s.imported]; dup {
				return nil, false
			}
			if _, dup := locals[s.local]; dup {
				return nil, false
			}
			m[s.imported] = s
			locals[s.local] = struct{}{}
		}
		return m, true
	}

	bMap, ok := indexSpecs(baseSpecs)
	if !ok {
		return nil, false
	}
	oMap, ok := indexSpecs(oursSpecs)
	if !ok {
		return nil, false
	}
	tMap, ok := indexSpecs(theirsSpecs)
	if !ok {
		return nil, false
	}

	var out []tsNamedSpec
	usedLocals := make(map[string]struct{})
	addOut := func(sp tsNamedSpec) bool {
		if _, dup := usedLocals[sp.local]; dup {
			return false
		}
		usedLocals[sp.local] = struct{}{}
		out = append(out, sp)
		return true
	}

	// Preserve base order for surviving specifiers.
	for _, bsp := range baseSpecs {
		osp, inO := oMap[bsp.imported]
		tsp, inT := tMap[bsp.imported]
		switch {
		case !inO && !inT:
			// Both deleted.
		case !inO && inT:
			if tsp != bsp {
				return nil, false // ours deleted, theirs modified
			}
		case inO && !inT:
			if osp != bsp {
				return nil, false // theirs deleted, ours modified
			}
		default:
			chosen := bsp
			if osp == tsp {
				chosen = osp
			} else if osp == bsp {
				chosen = tsp
			} else if tsp == bsp {
				chosen = osp
			} else {
				return nil, false // conflicting alias or type modifier edit
			}
			if !addOut(chosen) {
				return nil, false
			}
		}
	}

	// Collect new specifiers added by theirs and/or ours.
	var added []tsNamedSpec
	addedSet := make(map[string]tsNamedSpec)
	for _, tsp := range theirsSpecs {
		if _, inB := bMap[tsp.imported]; inB {
			continue
		}
		if osp, inO := oMap[tsp.imported]; inO && osp != tsp {
			return nil, false // conflicting concurrent addition of same symbol
		}
		added = append(added, tsp)
		addedSet[tsp.imported] = tsp
	}
	for _, osp := range oursSpecs {
		if _, inB := bMap[osp.imported]; inB {
			continue
		}
		if _, already := addedSet[osp.imported]; already {
			continue
		}
		added = append(added, osp)
	}

	// If base was sorted (or empty), sort the full list alphabetically by imported name;
	// otherwise sort only the newly added items and append them to preserve base order.
	baseSorted := isTSNamedSpecsSorted(baseSpecs)
	if baseSorted {
		for _, sp := range added {
			if !addOut(sp) {
				return nil, false
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].imported != out[j].imported {
				return out[i].imported < out[j].imported
			}
			return out[i].local < out[j].local
		})
	} else {
		sort.Slice(added, func(i, j int) bool {
			return added[i].imported < added[j].imported
		})
		for _, sp := range added {
			if !addOut(sp) {
				return nil, false
			}
		}
	}

	return out, true
}

func isTSNamedSpecsSorted(specs []tsNamedSpec) bool {
	for i := 1; i < len(specs); i++ {
		if specs[i].imported < specs[i-1].imported {
			return false
		}
	}
	return true
}

func validateMergedTSImports(imps []tsImportStmt) bool {
	locals := make(map[string]struct{})
	defaultByMod := make(map[string]string)
	nsByMod := make(map[string]string)

	for _, imp := range imps {
		if imp.isSideEffect {
			continue
		}
		modKey := imp.modulePath
		if imp.isTypeOnly {
			modKey = "type:" + modKey
		}
		if imp.defaultName != "" {
			if prev, exists := defaultByMod[modKey]; exists && prev != imp.defaultName {
				return false
			}
			defaultByMod[modKey] = imp.defaultName
			if _, dup := locals[imp.defaultName]; dup {
				return false
			}
			locals[imp.defaultName] = struct{}{}
		}
		if imp.namespace != "" {
			if prev, exists := nsByMod[modKey]; exists && prev != imp.namespace {
				return false
			}
			nsByMod[modKey] = imp.namespace
			if _, dup := locals[imp.namespace]; dup {
				return false
			}
			locals[imp.namespace] = struct{}{}
		}
		for _, sp := range imp.named {
			if _, dup := locals[sp.local]; dup {
				return false
			}
			locals[sp.local] = struct{}{}
		}
	}
	return true
}

func formatTSNamedSpec(sp tsNamedSpec) string {
	var b strings.Builder
	if sp.isType {
		b.WriteString("type ")
	}
	b.WriteString(sp.imported)
	if sp.local != sp.imported {
		b.WriteString(" as ")
		b.WriteString(sp.local)
	}
	return b.String()
}

func renderTSImportStmt(imp tsImportStmt) string {
	var b strings.Builder
	if imp.leadingDoc != "" {
		b.WriteString(imp.leadingDoc)
		b.WriteByte('\n')
	}
	b.WriteString("import ")
	if imp.isSideEffect {
		b.WriteString(quoteTSString(imp.modulePath, imp.quoteChar))
	} else {
		if imp.isTypeOnly {
			b.WriteString("type ")
		}
		needComma := false
		if imp.defaultName != "" {
			b.WriteString(imp.defaultName)
			needComma = true
		}
		if imp.namespace != "" {
			if needComma {
				b.WriteString(", ")
			}
			b.WriteString("* as ")
			b.WriteString(imp.namespace)
		} else if len(imp.named) > 0 {
			if needComma {
				b.WriteString(", ")
			}
			if imp.multiline {
				indent := imp.indent
				if indent == "" {
					indent = "  "
				}
				b.WriteString("{\n")
				for _, sp := range imp.named {
					b.WriteString(indent)
					b.WriteString(formatTSNamedSpec(sp))
					b.WriteString(",\n")
				}
				b.WriteByte('}')
			} else {
				b.WriteString("{ ")
				for i, sp := range imp.named {
					if i > 0 {
						b.WriteString(", ")
					}
					b.WriteString(formatTSNamedSpec(sp))
				}
				b.WriteString(" }")
			}
		}
		b.WriteString(" from ")
		b.WriteString(quoteTSString(imp.modulePath, imp.quoteChar))
	}
	if imp.attributes != "" {
		b.WriteByte(' ')
		b.WriteString(imp.attributes)
	}
	if imp.hasSemi {
		b.WriteByte(';')
	}
	if imp.trailingComment != "" {
		b.WriteByte(' ')
		b.WriteString(imp.trailingComment)
	}
	return b.String()
}

func renderTSNamedExportDecl(d tsDecl) string {
	var b strings.Builder
	if d.leadingDoc != "" {
		b.WriteString(d.leadingDoc)
		b.WriteByte('\n')
	}
	b.WriteString("export ")
	if d.isTypeOnly {
		b.WriteString("type ")
	}
	if d.multiline {
		indent := d.indent
		if indent == "" {
			indent = "  "
		}
		b.WriteString("{\n")
		for _, sp := range d.namedSpecs {
			b.WriteString(indent)
			b.WriteString(formatTSNamedSpec(sp))
			b.WriteString(",\n")
		}
		b.WriteByte('}')
	} else {
		b.WriteString("{ ")
		for i, sp := range d.namedSpecs {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(formatTSNamedSpec(sp))
		}
		b.WriteString(" }")
	}
	if d.fromModule != "" {
		b.WriteString(" from ")
		b.WriteString(quoteTSString(d.fromModule, d.quoteChar))
	}
	if d.attributes != "" {
		b.WriteByte(' ')
		b.WriteString(d.attributes)
	}
	if d.hasSemi {
		b.WriteByte(';')
	}
	if d.trailingComment != "" {
		b.WriteByte(' ')
		b.WriteString(d.trailingComment)
	}
	return b.String()
}

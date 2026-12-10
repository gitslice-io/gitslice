package merge

import (
	"bytes"
	"fmt"
	"strings"
)

// ===========================================================================
// 4. GNU Make (Makefile, GNUmakefile, .mk)
// ===========================================================================

type parsedMake struct {
	leadingComments  []string
	trailingComments []string
	items            []buildOrderedItem
	targetCounts     map[string]int
	hasFloatingTop   bool
	trailingNewline  bool
}

var makeSpecialTargets = map[string]bool{
	".PHONY":                true,
	".SUFFIXES":             true,
	".DEFAULT":              true,
	".PRECIOUS":             true,
	".INTERMEDIATE":         true,
	".SECONDARY":            true,
	".SECONDEXPANSION":      true,
	".DELETE_ON_ERROR":      true,
	".IGNORE":               true,
	".LOW_RESOLUTION_TIME":  true,
	".SILENT":               true,
	".EXPORT_ALL_VARIABLES": true,
	".NOTPARALLEL":          true,
	".ONESHELL":             true,
	".POSIX":                true,
}

func makeIsConditionalStart(trimmed string) bool {
	for _, kw := range []string{"ifeq", "ifneq", "ifdef", "ifndef"} {
		if trimmed == kw || strings.HasPrefix(trimmed, kw+" ") || strings.HasPrefix(trimmed, kw+"\t") || strings.HasPrefix(trimmed, kw+"(") {
			return true
		}
	}
	return false
}

func makeIsConditionalEnd(trimmed string) bool {
	return trimmed == "endif" || strings.HasPrefix(trimmed, "endif ") || strings.HasPrefix(trimmed, "endif\t") || strings.HasPrefix(trimmed, "endif#")
}

func makeIsDefineStart(trimmed string) (string, bool) {
	rest := trimmed
	for _, mod := range []string{"override ", "export ", "private "} {
		rest = strings.TrimPrefix(rest, mod)
		rest = strings.TrimSpace(rest)
	}
	if !strings.HasPrefix(rest, "define ") && !strings.HasPrefix(rest, "define\t") {
		return "", false
	}
	fields := strings.Fields(rest[len("define"):])
	if len(fields) == 0 {
		return "", false
	}
	name := strings.TrimRight(fields[0], ":?+=")
	if name == "" {
		return "", false
	}
	return name, true
}

func makeIsEndef(trimmed string) bool {
	return trimmed == "endef" || strings.HasPrefix(trimmed, "endef ") || strings.HasPrefix(trimmed, "endef\t") || strings.HasPrefix(trimmed, "endef#")
}

// makeParseVarAssign checks if a logical (joined) line is a variable assignment.
func makeParseVarAssign(joined string) (varName string, op string, ok bool) {
	trimmed := strings.TrimSpace(joined)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false
	}
	// Strip optional prefixes like export / override / private.
	rest := trimmed
	for {
		stripped := false
		for _, prefix := range []string{"export", "override", "private"} {
			if strings.HasPrefix(rest, prefix) && len(rest) > len(prefix) && (rest[len(prefix)] == ' ' || rest[len(prefix)] == '\t') {
				rest = strings.TrimSpace(rest[len(prefix):])
				stripped = true
			}
		}
		if !stripped {
			break
		}
	}

	// Scan LHS before assignment operator, ensuring no bare `:` (target rule) comes first.
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '#' {
			return "", "", false
		}
		if c == ':' {
			if i+1 < len(rest) && rest[i+1] == '=' {
				name := strings.TrimSpace(rest[:i])
				if makeValidVarName(name) {
					return name, ":=", true
				}
				return "", "", false
			}
			if i+2 < len(rest) && rest[i+1] == ':' && rest[i+2] == '=' {
				name := strings.TrimSpace(rest[:i])
				if makeValidVarName(name) {
					return name, "::=", true
				}
				return "", "", false
			}
			if i+3 < len(rest) && rest[i+1] == ':' && rest[i+2] == ':' && rest[i+3] == '=' {
				name := strings.TrimSpace(rest[:i])
				if makeValidVarName(name) {
					return name, ":::=", true
				}
				return "", "", false
			}
			// Bare `:` before `=` means target rule (possibly target-specific var).
			return "", "", false
		}
		if c == '?' || c == '+' || c == '!' {
			if i+1 < len(rest) && rest[i+1] == '=' {
				name := strings.TrimSpace(rest[:i])
				if makeValidVarName(name) {
					return name, rest[i : i+2], true
				}
				return "", "", false
			}
		}
		if c == '=' {
			name := strings.TrimSpace(rest[:i])
			if makeValidVarName(name) {
				return name, "=", true
			}
			return "", "", false
		}
	}
	return "", "", false
}

func makeValidVarName(name string) bool {
	if name == "" {
		return false
	}
	if strings.ContainsAny(name, " \t:#=") {
		return false
	}
	return true
}

func makeParseTargetLine(joined string) (targets []string, prereqs string, isDoubleColon bool, ok bool) {
	// Find unquoted `:` not part of `:=` or `$(...)`.
	depth := 0
	colonIdx := -1
	for i := 0; i < len(joined); i++ {
		c := joined[i]
		if c == '#' {
			break
		}
		if c == '(' || c == '{' {
			depth++
		} else if c == ')' || c == '}' {
			if depth > 0 {
				depth--
			}
		} else if c == ':' && depth == 0 {
			if i+1 < len(joined) && joined[i+1] == '=' {
				return nil, "", false, false
			}
			colonIdx = i
			if i+1 < len(joined) && joined[i+1] == ':' {
				isDoubleColon = true
			}
			break
		}
	}
	if colonIdx <= 0 {
		return nil, "", false, false
	}
	lhs := strings.TrimSpace(joined[:colonIdx])
	if lhs == "" {
		return nil, "", false, false
	}
	rhsStart := colonIdx + 1
	if isDoubleColon {
		rhsStart++
	}
	rhs := strings.TrimSpace(joined[rhsStart:])
	return strings.Fields(lhs), rhs, isDoubleColon, true
}

func parseMake(data []byte, allowDups bool) (*parsedMake, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	lines := buildSplitLines(s, trailingNL)
	res := &parsedMake{
		targetCounts:    map[string]int{},
		trailingNewline: trailingNL || len(lines) == 0,
	}

	var leading []string
	var pending []string
	seenContent := false
	hadBlank := false

	flushBlank := func() {
		hadBlank = true
		if len(pending) == 0 {
			return
		}
		if !seenContent && len(leading) == 0 {
			leading = append(leading, pending...)
		} else {
			res.hasFloatingTop = true
		}
		pending = nil
	}

	collectContinued := func(startIdx int) (endIdx int, joined string) {
		idx := startIdx
		var parts []string
		for idx < len(lines) {
			ln := lines[idx]
			if strings.HasSuffix(ln, "\\") {
				parts = append(parts, strings.TrimSpace(ln[:len(ln)-1]))
				idx++
				continue
			}
			parts = append(parts, strings.TrimSpace(ln))
			break
		}
		if idx >= len(lines) {
			idx = len(lines) - 1
		}
		return idx, strings.Join(parts, " ")
	}

	seenKeys := map[string]struct{}{}
	phonyCount := 0
	condIdx := 0
	dirIdx := 0

	i := 0
	for i < len(lines) {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			flushBlank()
			i++
			continue
		}
		if strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(raw, "\t") {
			pending = append(pending, strings.TrimRight(raw, " \t"))
			i++
			continue
		}
		// Stray top-level tab-indented recipe without a preceding target!
		if strings.HasPrefix(raw, "\t") {
			return nil, false
		}

		seenContent = true

		// 1. Conditional block: ifeq/ifneq/ifdef/ifndef ... endif
		if makeIsConditionalStart(trimmed) {
			start := i
			depth := 1
			i++
			for i < len(lines) && depth > 0 {
				t := strings.TrimSpace(lines[i])
				if makeIsConditionalStart(t) {
					depth++
				} else if makeIsConditionalEnd(t) {
					depth--
				}
				i++
			}
			if depth != 0 {
				return nil, false
			}
			key := fmt.Sprintf("cond:%d", condIdx)
			condIdx++
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "cond",
				raw:      strings.Join(lines[start:i], "\n"),
				comments: pending,
				hasBlank: hadBlank,
				opaque:   true,
			})
			pending = nil
			hadBlank = false
			continue
		}
		if makeIsConditionalEnd(trimmed) || trimmed == "else" || strings.HasPrefix(trimmed, "else ") || strings.HasPrefix(trimmed, "else\t") {
			return nil, false
		}

		// 2. Multiline define NAME ... endef
		if defName, ok := makeIsDefineStart(trimmed); ok {
			start := i
			i++
			closed := false
			for i < len(lines) {
				if makeIsEndef(strings.TrimSpace(lines[i])) {
					closed = true
					i++
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			key := "var:" + defName
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "var",
				raw:      strings.Join(lines[start:i], "\n"),
				comments: pending,
				hasBlank: hadBlank,
			})
			pending = nil
			hadBlank = false
			continue
		}
		if makeIsEndef(trimmed) {
			return nil, false
		}

		// 3. Variable assignment (with `\` continuations)
		endIdx, joined := collectContinued(i)
		if varName, _, isVar := makeParseVarAssign(joined); isVar {
			key := "var:" + varName
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "var",
				raw:      strings.Join(lines[i:endIdx+1], "\n"),
				comments: pending,
				hasBlank: hadBlank,
			})
			pending = nil
			hadBlank = false
			i = endIdx + 1
			continue
		}

		// 4. Target rule: target: prereqs + tab-indented recipe lines
		if targets, prereqs, isDoubleColon, isTarget := makeParseTargetLine(joined); isTarget {
			start := i
			recipeEnd := endIdx
			k := endIdx + 1
			for k < len(lines) {
				if strings.HasPrefix(lines[k], "\t") {
					// Absorb continued recipe lines.
					rEnd := k
					for rEnd < len(lines) && strings.HasSuffix(lines[rEnd], "\\") {
						rEnd++
					}
					if rEnd >= len(lines) {
						rEnd = len(lines) - 1
					}
					recipeEnd = rEnd
					k = rEnd + 1
					continue
				}
				// Blank or `#` comment line might sit between two recipe lines; look ahead.
				lt := strings.TrimSpace(lines[k])
				if lt == "" || strings.HasPrefix(lt, "#") {
					look := k + 1
					for look < len(lines) {
						llt := strings.TrimSpace(lines[look])
						if llt == "" || strings.HasPrefix(llt, "#") {
							look++
							continue
						}
						break
					}
					if look < len(lines) && strings.HasPrefix(lines[look], "\t") {
						k = look
						continue
					}
				}
				break
			}

			// Special handling for .PHONY
			if len(targets) == 1 && targets[0] == ".PHONY" && recipeEnd == endIdx {
				phonyTargets := strings.Fields(prereqs)
				phonyCount++
				key := fmt.Sprintf("phony:%d", phonyCount)
				res.items = append(res.items, buildOrderedItem{
					key:      key,
					kind:     "phony",
					raw:      strings.Join(lines[start:recipeEnd+1], "\n"),
					comments: pending,
					hasBlank: hadBlank,
					payload:  phonyTargets,
				})
				pending = nil
				hadBlank = false
				i = recipeEnd + 1
				continue
			}

			for _, tgt := range targets {
				if !makeSpecialTargets[tgt] && !isDoubleColon {
					res.targetCounts[tgt]++
					if !allowDups && res.targetCounts[tgt] > 1 {
						return res, false
					}
				}
			}
			key := "target:" + strings.Join(targets, " ")
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "target",
				raw:      strings.Join(lines[start:recipeEnd+1], "\n"),
				comments: pending,
				hasBlank: hadBlank,
			})
			pending = nil
			hadBlank = false
			i = recipeEnd + 1
			continue
		}

		// 5. Directives (include, -include, sinclude, export, unexport, vpath, etc.)
		key := fmt.Sprintf("dir:%d:%s", dirIdx, strings.TrimSpace(joined))
		dirIdx++
		if !allowDups {
			if _, dup := seenKeys[key]; dup {
				return res, false
			}
		}
		seenKeys[key] = struct{}{}
		res.items = append(res.items, buildOrderedItem{
			key:      key,
			kind:     "dir",
			raw:      strings.Join(lines[i:endIdx+1], "\n"),
			comments: pending,
			hasBlank: hadBlank,
		})
		pending = nil
		hadBlank = false
		i = endIdx + 1
	}

	// Re-key .PHONY items cleanly:
	// - If there is a single .PHONY in the file, key it as "phony:all" so list-merging works.
	// - If there are multiple single-target .PHONY lines, key each by "phony:target:<name>".
	if phonyCount == 1 {
		for idx := range res.items {
			if res.items[idx].kind == "phony" {
				res.items[idx].key = "phony:all"
			}
		}
	} else if phonyCount > 1 {
		seenPhony := map[string]struct{}{}
		for idx := range res.items {
			if res.items[idx].kind == "phony" {
				tgts, _ := res.items[idx].payload.([]string)
				if len(tgts) == 1 {
					k := "phony:target:" + tgts[0]
					if !allowDups {
						if _, dup := seenPhony[k]; dup {
							return res, false
						}
					}
					seenPhony[k] = struct{}{}
					res.items[idx].key = k
				}
			}
		}
	}

	res.leadingComments = leading
	res.trailingComments = pending
	return res, true
}

func makeMergePhony(bi, oi, ti buildOrderedItem) (buildOrderedItem, bool) {
	bTgts, _ := bi.payload.([]string)
	oTgts, _ := oi.payload.([]string)
	tTgts, _ := ti.payload.([]string)
	comments, ok := mergeStringSlice3(bi.comments, oi.comments, ti.comments)
	if !ok {
		return buildOrderedItem{}, false
	}

	bSet := make(map[string]struct{}, len(bTgts))
	for _, t := range bTgts {
		bSet[t] = struct{}{}
	}
	oSet := make(map[string]struct{}, len(oTgts))
	for _, t := range oTgts {
		oSet[t] = struct{}{}
	}
	var merged []string
	seen := map[string]struct{}{}
	for _, t := range tTgts {
		if _, inB := bSet[t]; inB {
			if _, inO := oSet[t]; !inO {
				continue
			}
		}
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			merged = append(merged, t)
		}
	}
	for _, t := range oTgts {
		if _, dup := seen[t]; dup {
			continue
		}
		if _, inB := bSet[t]; inB {
			continue
		}
		seen[t] = struct{}{}
		merged = append(merged, t)
	}
	return buildOrderedItem{
		key:      bi.key,
		kind:     "phony",
		raw:      ".PHONY: " + strings.Join(merged, " "),
		comments: comments,
		hasBlank: bi.hasBlank || oi.hasBlank || ti.hasBlank,
		payload:  merged,
	}, true
}

func mergeMake(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseMake(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseMake(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseMake(theirs, false)
	if !ok {
		return nil, false
	}
	if b.hasFloatingTop || o.hasFloatingTop || t.hasFloatingTop {
		return nil, false
	}

	leading, ok := mergeStringSlice3(b.leadingComments, o.leadingComments, t.leadingComments)
	if !ok {
		return nil, false
	}
	trailing, ok := mergeStringSlice3(b.trailingComments, o.trailingComments, t.trailingComments)
	if !ok {
		return nil, false
	}

	itemEqual := func(a, b buildOrderedItem) bool {
		return a.raw == b.raw && stringSlicesEqual(a.comments, b.comments)
	}
	mergeSame := func(bi, oi, ti buildOrderedItem) (buildOrderedItem, bool) {
		if itemEqual(oi, ti) {
			return oi, true
		}
		if itemEqual(bi, oi) {
			return ti, true
		}
		if itemEqual(bi, ti) {
			return oi, true
		}
		if bi.key == "phony:all" && oi.key == "phony:all" && ti.key == "phony:all" {
			return makeMergePhony(bi, oi, ti)
		}
		// Any other overlapping edit (including conditional blocks, same variable, same target) fails safe.
		return buildOrderedItem{}, false
	}

	mergedItems, ok := buildMergeOrderedItems(b.items, o.items, t.items, mergeSame, itemEqual)
	if !ok {
		return nil, false
	}

	var buf bytes.Buffer
	wroteAny := false
	if len(leading) > 0 {
		for _, c := range leading {
			buf.WriteString(c)
			buf.WriteByte('\n')
		}
		wroteAny = true
	}
	for i, it := range mergedItems {
		if wroteAny && (i == 0 || it.hasBlank || it.kind == "target" || it.kind == "cond") {
			buf.WriteByte('\n')
		}
		for _, c := range it.comments {
			buf.WriteString(c)
			buf.WriteByte('\n')
		}
		buf.WriteString(it.raw)
		buf.WriteByte('\n')
		wroteAny = true
	}
	if len(trailing) > 0 {
		if wroteAny {
			buf.WriteByte('\n')
		}
		for _, c := range trailing {
			buf.WriteString(c)
			buf.WriteByte('\n')
		}
	}

	out := buf.Bytes()
	if !(b.trailingNewline || o.trailingNewline || t.trailingNewline) && len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	if _, ok := parseMake(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validateMakeMerged(base, ours, theirs, merged []byte) (string, bool) {
	bParsed, bOK := parseMake(base, true)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseMake(merged, true)
	if !mOK {
		_, oOK := parseMake(ours, true)
		_, tOK := parseMake(theirs, true)
		if oOK && tOK {
			return "makefile: merged output has syntax or unbalanced conditional error", false
		}
		return "", true
	}
	if dup, found := findNewDuplicate(bParsed.targetCounts, mParsed.targetCounts); found {
		return fmt.Sprintf("makefile: duplicate target %q", dup), false
	}
	return "", true
}

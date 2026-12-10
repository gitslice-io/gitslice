package merge

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"
)

// ===========================================================================
// 5. CMake (CMakeLists.txt, .cmake)
// ===========================================================================

type cmakeCommand struct {
	name     string // lowercase command name
	args     []string
	raw      string
	comments []string
	hasBlank bool
}

type parsedCMake struct {
	leadingComments  []string
	trailingComments []string
	items            []buildOrderedItem
	funcCounts       map[string]int
	macroCounts      map[string]int
	targetCounts     map[string]int
	hasFloatingTop   bool
	trailingNewline  bool
}

func cmakeBracketOpenLen(src string, pos int) (int, int, bool) {
	// Matches `[=*[` starting at pos. Returns (eqCount, endOfOpenPos, ok).
	if pos >= len(src) || src[pos] != '[' {
		return 0, 0, false
	}
	j := pos + 1
	for j < len(src) && src[j] == '=' {
		j++
	}
	if j < len(src) && src[j] == '[' {
		return j - (pos + 1), j + 1, true
	}
	return 0, 0, false
}

func cmakeScanBracketClose(src string, pos int, eqCount int) (int, bool) {
	closeSeq := "]" + strings.Repeat("=", eqCount) + "]"
	idx := strings.Index(src[pos:], closeSeq)
	if idx < 0 {
		return 0, false
	}
	return pos + idx + len(closeSeq), true
}

func cmakeScanCommands(src string) ([]string, []cmakeCommand, []string, bool, bool) {
	var leading []string
	var pending []string
	var cmds []cmakeCommand
	hasFloating := false
	seenContent := false
	hadBlank := false

	i := 0
	n := len(src)

	flushBlank := func() {
		hadBlank = true
		if len(pending) == 0 {
			return
		}
		if !seenContent && len(leading) == 0 {
			leading = append(leading, pending...)
		} else {
			hasFloating = true
		}
		pending = nil
	}

	for i < n {
		// Skip spaces/tabs on line start.
		lineStart := i
		for i < n && (src[i] == ' ' || src[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		if src[i] == '\n' {
			i++
			flushBlank()
			continue
		}
		if src[i] == '#' {
			// Bracket comment `#[[...]]` or line comment `#...`
			if eq, openEnd, ok := cmakeBracketOpenLen(src, i+1); ok {
				end, ok := cmakeScanBracketClose(src, openEnd, eq)
				if !ok {
					return nil, nil, nil, false, false
				}
				pending = append(pending, strings.TrimRight(src[lineStart:end], " \t"))
				i = end
				for i < n && (src[i] == ' ' || src[i] == '\t') {
					i++
				}
				if i < n && src[i] == '\n' {
					i++
				}
				continue
			}
			for i < n && src[i] != '\n' {
				i++
			}
			pending = append(pending, strings.TrimRight(src[lineStart:i], " \t"))
			if i < n && src[i] == '\n' {
				i++
			}
			continue
		}

		// Command invocation: IDENT ( args )
		cmdStart := lineStart
		nameStart := i
		for i < n && (unicode.IsLetter(rune(src[i])) || unicode.IsDigit(rune(src[i])) || src[i] == '_') {
			i++
		}
		if i == nameStart {
			return nil, nil, nil, false, false
		}
		cmdName := strings.ToLower(src[nameStart:i])
		for i < n && (src[i] == ' ' || src[i] == '\t') {
			i++
		}
		if i >= n || src[i] != '(' {
			return nil, nil, nil, false, false
		}
		i++ // consume '('
		depth := 1
		var args []string
		for i < n && depth > 0 {
			c := src[i]
			if c == ' ' || c == '\t' || c == '\n' {
				i++
				continue
			}
			if c == '#' {
				if eq, openEnd, ok := cmakeBracketOpenLen(src, i+1); ok {
					end, ok := cmakeScanBracketClose(src, openEnd, eq)
					if !ok {
						return nil, nil, nil, false, false
					}
					i = end
					continue
				}
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			if c == '"' {
				i++
				var sb strings.Builder
				closed := false
				for i < n {
					if src[i] == '\\' && i+1 < n {
						i++
						sb.WriteByte(src[i])
						i++
						continue
					}
					if src[i] == '"' {
						i++
						closed = true
						break
					}
					sb.WriteByte(src[i])
					i++
				}
				if !closed {
					return nil, nil, nil, false, false
				}
				if depth == 1 {
					args = append(args, sb.String())
				}
				continue
			}
			if eq, openEnd, ok := cmakeBracketOpenLen(src, i); ok {
				end, ok := cmakeScanBracketClose(src, openEnd, eq)
				if !ok {
					return nil, nil, nil, false, false
				}
				if depth == 1 {
					args = append(args, src[openEnd:end-(eq+2)])
				}
				i = end
				continue
			}
			if c == '(' {
				depth++
				i++
				continue
			}
			if c == ')' {
				depth--
				i++
				continue
			}
			// Unquoted argument.
			aStart := i
			for i < n {
				cc := src[i]
				if cc == ' ' || cc == '\t' || cc == '\n' || cc == '(' || cc == ')' || cc == '#' {
					break
				}
				if cc == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if depth == 1 {
				args = append(args, src[aStart:i])
			}
		}
		if depth != 0 {
			return nil, nil, nil, false, false
		}
		// Consume optional trailing inline comment on same line.
		for i < n && (src[i] == ' ' || src[i] == '\t') {
			i++
		}
		if i < n && src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
		}
		cmdEnd := i
		if i < n && src[i] == '\n' {
			i++
		} else if i < n {
			// Two commands on the same line: fail safe.
			return nil, nil, nil, false, false
		}

		seenContent = true
		cmds = append(cmds, cmakeCommand{
			name:     cmdName,
			args:     args,
			raw:      strings.TrimRight(src[cmdStart:cmdEnd], " \t"),
			comments: pending,
			hasBlank: hadBlank,
		})
		pending = nil
		hadBlank = false
	}

	return leading, cmds, pending, hasFloating, true
}

var cmakeTargetCompanionCmds = map[string]bool{
	"target_link_libraries":      true,
	"target_include_directories": true,
	"target_compile_options":     true,
	"target_compile_definitions": true,
	"target_compile_features":    true,
	"target_sources":             true,
	"target_link_options":        true,
	"target_link_directories":    true,
	"set_target_properties":      true,
}

type cmakeGroupPayload struct {
	cmdName string
	entries []buildOrderedItem
}

func parseCMake(data []byte, allowDups bool) (*parsedCMake, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	leading, cmds, trailing, hasFloating, ok := cmakeScanCommands(s)
	if !ok {
		return nil, false
	}
	res := &parsedCMake{
		leadingComments:  leading,
		trailingComments: trailing,
		funcCounts:       map[string]int{},
		macroCounts:      map[string]int{},
		targetCounts:     map[string]int{},
		hasFloatingTop:   hasFloating,
		trailingNewline:  trailingNL || len(cmds) == 0,
	}

	seenKeys := map[string]struct{}{}
	condIdx := 0
	opaqueIdx := 0
	groupCounts := map[string]int{}

	collectBlock := func(start int, openCmd, closeCmd string) (int, bool) {
		depth := 1
		k := start + 1
		for k < len(cmds) && depth > 0 {
			switch cmds[k].name {
			case openCmd:
				depth++
			case closeCmd:
				depth--
			}
			k++
		}
		if depth != 0 {
			return 0, false
		}
		return k, true
	}

	renderCmdRange := func(slice []cmakeCommand) string {
		var sb strings.Builder
		for idx, c := range slice {
			if idx > 0 {
				sb.WriteByte('\n')
				if c.hasBlank {
					sb.WriteByte('\n')
				}
				for _, cm := range c.comments {
					sb.WriteString(cm)
					sb.WriteByte('\n')
				}
			}
			sb.WriteString(c.raw)
		}
		return sb.String()
	}

	i := 0
	for i < len(cmds) {
		c := cmds[i]
		switch c.name {
		case "endfunction", "endmacro", "endif", "endforeach", "endwhile", "endblock":
			// Unmatched closing directive.
			return nil, false

		case "function":
			end, ok := collectBlock(i, "function", "endfunction")
			if !ok || len(c.args) == 0 {
				return nil, false
			}
			fnName := strings.ToLower(c.args[0])
			res.funcCounts[fnName]++
			key := "function:" + fnName
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "function",
				raw:      renderCmdRange(cmds[i:end]),
				comments: c.comments,
				hasBlank: c.hasBlank,
			})
			i = end

		case "macro":
			end, ok := collectBlock(i, "macro", "endmacro")
			if !ok || len(c.args) == 0 {
				return nil, false
			}
			mName := strings.ToLower(c.args[0])
			res.macroCounts[mName]++
			key := "macro:" + mName
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "macro",
				raw:      renderCmdRange(cmds[i:end]),
				comments: c.comments,
				hasBlank: c.hasBlank,
			})
			i = end

		case "if", "foreach", "while", "block":
			closeMap := map[string]string{
				"if":      "endif",
				"foreach": "endforeach",
				"while":   "endwhile",
				"block":   "endblock",
			}
			end, ok := collectBlock(i, c.name, closeMap[c.name])
			if !ok {
				return nil, false
			}
			key := fmt.Sprintf("ctrl:%s:%d", c.name, condIdx)
			condIdx++
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "ctrl",
				raw:      renderCmdRange(cmds[i:end]),
				comments: c.comments,
				hasBlank: c.hasBlank,
				opaque:   true,
			})
			i = end

		case "find_package", "include", "add_subdirectory":
			// Collect contiguous run of the same directive command.
			start := i
			var entries []buildOrderedItem
			seenEntry := map[string]struct{}{}
			for i < len(cmds) && cmds[i].name == c.name {
				if len(cmds[i].args) == 0 {
					return nil, false
				}
				ek := c.name + ":" + cmds[i].args[0]
				if !allowDups {
					if _, dup := seenEntry[ek]; dup {
						return res, false
					}
				}
				seenEntry[ek] = struct{}{}
				entries = append(entries, buildOrderedItem{
					key:      ek,
					kind:     c.name,
					raw:      cmds[i].raw,
					comments: cmds[i].comments,
					hasBlank: cmds[i].hasBlank && i > start,
				})
				i++
			}
			groupCounts[c.name]++
			key := fmt.Sprintf("group:%s:%d", c.name, groupCounts[c.name])
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "group",
				raw:      renderCmdRange(cmds[start:i]),
				comments: cmds[start].comments,
				hasBlank: cmds[start].hasBlank,
				payload:  &cmakeGroupPayload{cmdName: c.name, entries: entries},
			})

		case "add_library", "add_executable":
			if len(c.args) == 0 {
				return nil, false
			}
			tgtName := c.args[0]
			res.targetCounts[tgtName]++
			key := "target:" + tgtName
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			end := i + 1
			// Attach immediately following target_*(tgtName ...) companion commands.
			for end < len(cmds) && cmakeTargetCompanionCmds[cmds[end].name] && len(cmds[end].args) > 0 && cmds[end].args[0] == tgtName {
				end++
			}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "target",
				raw:      renderCmdRange(cmds[i:end]),
				comments: c.comments,
				hasBlank: c.hasBlank,
			})
			i = end

		case "cmake_minimum_required", "project":
			key := "cmd:" + c.name
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     c.name,
				raw:      c.raw,
				comments: c.comments,
				hasBlank: c.hasBlank,
			})
			i++

		case "set", "option":
			if len(c.args) == 0 {
				return nil, false
			}
			key := c.name + ":" + c.args[0]
			if _, dup := seenKeys[key]; dup {
				// Multiple set(VAR ...) for same variable: opaque positional key.
				key = fmt.Sprintf("opaque:%d", opaqueIdx)
				opaqueIdx++
				res.items = append(res.items, buildOrderedItem{
					key:      key,
					kind:     "opaque",
					raw:      c.raw,
					comments: c.comments,
					hasBlank: c.hasBlank,
					opaque:   true,
				})
			} else {
				seenKeys[key] = struct{}{}
				res.items = append(res.items, buildOrderedItem{
					key:      key,
					kind:     c.name,
					raw:      c.raw,
					comments: c.comments,
					hasBlank: c.hasBlank,
				})
			}
			i++

		default:
			key := fmt.Sprintf("opaque:%d", opaqueIdx)
			opaqueIdx++
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "opaque",
				raw:      c.raw,
				comments: c.comments,
				hasBlank: c.hasBlank,
				opaque:   true,
			})
			i++
		}
	}

	return res, true
}

func cmakeMergeGroup(bi, oi, ti buildOrderedItem) (buildOrderedItem, bool) {
	bg, bOK := bi.payload.(*cmakeGroupPayload)
	og, oOK := oi.payload.(*cmakeGroupPayload)
	tg, tOK := ti.payload.(*cmakeGroupPayload)
	if !bOK || !oOK || !tOK || bg.cmdName != og.cmdName || bg.cmdName != tg.cmdName {
		return buildOrderedItem{}, false
	}

	entryEqual := func(a, b buildOrderedItem) bool {
		return a.raw == b.raw && stringSlicesEqual(a.comments, b.comments)
	}
	mergeSame := func(be, oe, te buildOrderedItem) (buildOrderedItem, bool) {
		if entryEqual(oe, te) {
			return oe, true
		}
		if entryEqual(be, oe) {
			return te, true
		}
		if entryEqual(be, te) {
			return oe, true
		}
		return buildOrderedItem{}, false
	}

	mergedEntries, ok := buildMergeOrderedItems(bg.entries, og.entries, tg.entries, mergeSame, entryEqual)
	if !ok {
		return buildOrderedItem{}, false
	}
	if len(mergedEntries) == 0 {
		return buildOrderedItem{}, false
	}

	var sb strings.Builder
	for idx, e := range mergedEntries {
		if idx > 0 {
			sb.WriteByte('\n')
			if e.hasBlank {
				sb.WriteByte('\n')
			}
			for _, cm := range e.comments {
				sb.WriteString(cm)
				sb.WriteByte('\n')
			}
		}
		sb.WriteString(e.raw)
	}

	return buildOrderedItem{
		key:      bi.key,
		kind:     "group",
		raw:      sb.String(),
		comments: mergedEntries[0].comments,
		hasBlank: bi.hasBlank || oi.hasBlank || ti.hasBlank,
		payload:  &cmakeGroupPayload{cmdName: bg.cmdName, entries: mergedEntries},
	}, true
}

func mergeCMake(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseCMake(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseCMake(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseCMake(theirs, false)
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
		if bi.kind == "group" && oi.kind == "group" && ti.kind == "group" {
			return cmakeMergeGroup(bi, oi, ti)
		}
		// Any other overlapping edit (if/endif, same target, same function/macro) fails safe.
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
		if wroteAny && (i == 0 || it.hasBlank || it.kind == "function" || it.kind == "macro" || it.kind == "target") {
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
	if _, ok := parseCMake(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validateCMakeMerged(base, ours, theirs, merged []byte) (string, bool) {
	bParsed, bOK := parseCMake(base, true)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseCMake(merged, true)
	if !mOK {
		_, oOK := parseCMake(ours, true)
		_, tOK := parseCMake(theirs, true)
		if oOK && tOK {
			return "cmake: merged output has syntax or unbalanced block error", false
		}
		return "", true
	}
	if dup, found := findNewDuplicate(bParsed.funcCounts, mParsed.funcCounts); found {
		return fmt.Sprintf("cmake: duplicate function %q", dup), false
	}
	if dup, found := findNewDuplicate(bParsed.macroCounts, mParsed.macroCounts); found {
		return fmt.Sprintf("cmake: duplicate macro %q", dup), false
	}
	if dup, found := findNewDuplicate(bParsed.targetCounts, mParsed.targetCounts); found {
		return fmt.Sprintf("cmake: duplicate target %q", dup), false
	}
	return "", true
}

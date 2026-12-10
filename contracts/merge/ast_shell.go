package merge

import (
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 4. Bash / Shell (.sh, .bash, PKGBUILD)
// ===========================================================================

type bashPendingHeredoc struct {
	term       string
	stripTabs  bool
	allowSubst bool
}

type bashBalanceState struct {
	braceDepth int
	parenDepth int
	ifDepth    int
	caseDepth  int
	doDepth    int
	heredocs   []bashPendingHeredoc
}

// bashScanCheck verifies quotes, heredocs, braces, parens, and if/fi, case/esac,
// do/done balance across a shell script, and returns per-line end-of-line brace/control depths.
func bashScanLineStates(src string) ([]int, bool) {
	lines := scriptSplitLines(src)
	endDepths := make([]int, len(lines))
	st := bashBalanceState{}

	pos := 0
	line := 0
	wordStart := true
	cmdPos := true
	var curWord strings.Builder

	flushWord := func() bool {
		w := curWord.String()
		curWord.Reset()
		if w == "" {
			return true
		}
		if cmdPos {
			switch w {
			case "if":
				st.ifDepth++
				cmdPos = true
				return true
			case "then", "elif", "else", "!", "time":
				cmdPos = true
				return true
			case "fi":
				if st.ifDepth <= 0 {
					return false
				}
				st.ifDepth--
				cmdPos = true
				return true
			case "case":
				st.caseDepth++
				cmdPos = false
				return true
			case "esac":
				if st.caseDepth <= 0 {
					return false
				}
				st.caseDepth--
				cmdPos = true
				return true
			case "do":
				st.doDepth++
				cmdPos = true
				return true
			case "done":
				if st.doDepth <= 0 {
					return false
				}
				st.doDepth--
				cmdPos = true
				return true
			}
		}
		cmdPos = false
		return true
	}

	consumeHeredocs := func() bool {
		for _, hd := range st.heredocs {
			found := false
			for pos < len(src) {
				lStart := pos
				nl := strings.IndexByte(src[pos:], '\n')
				var lEnd, nextPos int
				if nl < 0 {
					lEnd = len(src)
					nextPos = len(src)
				} else {
					lEnd = pos + nl
					nextPos = lEnd + 1
				}
				content := src[lStart:lEnd]
				if line < len(endDepths) {
					endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth + 1
				}
				pos = nextPos
				line++
				check := content
				if hd.stripTabs {
					check = strings.TrimLeft(content, "\t")
				}
				if check == hd.term {
					found = true
					if line-1 < len(endDepths) {
						endDepths[line-1] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth
					}
					break
				}
			}
			if !found {
				return false
			}
		}
		st.heredocs = nil
		return true
	}

	for pos < len(src) {
		ch := src[pos]
		if ch == '\n' {
			if !flushWord() {
				return nil, false
			}
			if line < len(endDepths) {
				endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth
			}
			pos++
			line++
			wordStart = true
			cmdPos = true
			if len(st.heredocs) > 0 {
				if !consumeHeredocs() {
					return nil, false
				}
			}
			continue
		}

		// Backslash escape or line continuation
		if ch == '\\' {
			if pos+1 >= len(src) {
				return nil, false
			}
			if src[pos+1] == '\n' {
				if !flushWord() {
					return nil, false
				}
				if line < len(endDepths) {
					endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth + 1
				}
				pos += 2
				line++
				continue
			}
			pos += 2
			wordStart = false
			continue
		}

		// Comment (only at start of word)
		if ch == '#' && wordStart {
			if !flushWord() {
				return nil, false
			}
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}

		if ch == ' ' || ch == '\t' || ch == '\f' || ch == '\v' {
			if !flushWord() {
				return nil, false
			}
			pos++
			wordStart = true
			continue
		}

		// Single quote '...' (no escapes)
		if ch == '\'' {
			curWord.Reset()
			pos++
			closed := false
			for pos < len(src) {
				if src[pos] == '\n' {
					if line < len(endDepths) {
						endDepths[line] = st.braceDepth + st.parenDepth + st.ifDepth + st.caseDepth + st.doDepth + 1
					}
					line++
				}
				if src[pos] == '\'' {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			wordStart = false
			continue
		}

		// ANSI-C $'...'
		if ch == '$' && pos+1 < len(src) && src[pos+1] == '\'' {
			curWord.Reset()
			pos += 2
			closed := false
			for pos < len(src) {
				if src[pos] == '\\' {
					pos += 2
					continue
				}
				if src[pos] == '\n' {
					line++
				}
				if src[pos] == '\'' {
					pos++
					closed = true
					break
				}
				pos++
			}
			if !closed {
				return nil, false
			}
			wordStart = false
			continue
		}

		// Double quote "..."
		if ch == '"' {
			curWord.Reset()
			np, nl, ok := bashScanDoubleQuoted(src, pos, line, endDepths, st.braceDepth+st.parenDepth+st.ifDepth+st.caseDepth+st.doDepth)
			if !ok {
				return nil, false
			}
			pos = np
			line = nl
			wordStart = false
			continue
		}

		// Parameter expansion ${...} or command substitution $(...) or arithmetic $((...))
		if ch == '$' && pos+1 < len(src) && (src[pos+1] == '{' || src[pos+1] == '(') {
			curWord.Reset()
			np, nl, ok := bashScanSubst(src, pos+1, line)
			if !ok {
				return nil, false
			}
			pos = np
			line = nl
			wordStart = false
			continue
		}

		// Heredoc << or <<- (NOT <<<)
		if ch == '<' && pos+1 < len(src) && src[pos+1] == '<' && (pos+2 >= len(src) || src[pos+2] != '<') {
			if !flushWord() {
				return nil, false
			}
			p := pos + 2
			stripTabs := false
			if p < len(src) && src[p] == '-' {
				stripTabs = true
				p++
			}
			for p < len(src) && (src[p] == ' ' || src[p] == '\t') {
				p++
			}
			var term strings.Builder
			quoted := false
			for p < len(src) && src[p] != ' ' && src[p] != '\t' && src[p] != '\n' && src[p] != ';' && src[p] != '&' && src[p] != '|' && src[p] != ')' {
				if src[p] == '\'' || src[p] == '"' {
					q := src[p]
					quoted = true
					p++
					for p < len(src) && src[p] != q && src[p] != '\n' {
						term.WriteByte(src[p])
						p++
					}
					if p >= len(src) || src[p] != q {
						return nil, false
					}
					p++
				} else if src[p] == '\\' && p+1 < len(src) {
					quoted = true
					p++
					term.WriteByte(src[p])
					p++
				} else {
					term.WriteByte(src[p])
					p++
				}
			}
			if term.Len() == 0 {
				return nil, false
			}
			st.heredocs = append(st.heredocs, bashPendingHeredoc{term: term.String(), stripTabs: stripTabs, allowSubst: !quoted})
			pos = p
			wordStart = true
			continue
		}

		// Braces / parens
		if ch == '{' {
			if !flushWord() {
				return nil, false
			}
			st.braceDepth++
			pos++
			wordStart = true
			cmdPos = true
			continue
		}
		if ch == '}' {
			if !flushWord() {
				return nil, false
			}
			if st.braceDepth <= 0 {
				return nil, false
			}
			st.braceDepth--
			pos++
			wordStart = true
			cmdPos = true
			continue
		}
		if ch == '(' {
			if !flushWord() {
				return nil, false
			}
			st.parenDepth++
			pos++
			wordStart = true
			cmdPos = true
			continue
		}
		if ch == ')' {
			if !flushWord() {
				return nil, false
			}
			if st.parenDepth > 0 {
				st.parenDepth--
			} else if st.caseDepth == 0 {
				return nil, false
			}
			pos++
			wordStart = true
			cmdPos = true
			continue
		}

		if ch == ';' || ch == '&' || ch == '|' {
			if !flushWord() {
				return nil, false
			}
			pos++
			wordStart = true
			cmdPos = true
			continue
		}

		if scriptIsIdentPart(ch) {
			if wordStart || curWord.Len() > 0 {
				curWord.WriteByte(ch)
			}
			wordStart = false
			pos++
			continue
		}

		curWord.Reset()
		wordStart = false
		pos++
	}

	if !flushWord() {
		return nil, false
	}
	if st.braceDepth != 0 || st.parenDepth != 0 || st.ifDepth != 0 || st.caseDepth != 0 || st.doDepth != 0 || len(st.heredocs) > 0 {
		return nil, false
	}
	return endDepths, true
}

func bashScanDoubleQuoted(src string, pos, line int, endDepths []int, baseDepth int) (int, int, bool) {
	pos++ // opening "
	for pos < len(src) {
		ch := src[pos]
		if ch == '\\' {
			pos++
			if pos >= len(src) {
				return 0, 0, false
			}
			if src[pos] == '\n' {
				if line < len(endDepths) {
					endDepths[line] = baseDepth + 1
				}
				line++
			}
			pos++
			continue
		}
		if ch == '$' && pos+1 < len(src) && (src[pos+1] == '{' || src[pos+1] == '(') {
			np, nl, ok := bashScanSubst(src, pos+1, line)
			if !ok {
				return 0, 0, false
			}
			pos = np
			line = nl
			continue
		}
		if ch == '\n' {
			if line < len(endDepths) {
				endDepths[line] = baseDepth + 1
			}
			line++
			pos++
			continue
		}
		if ch == '"' {
			return pos + 1, line, true
		}
		pos++
	}
	return 0, 0, false
}

func bashScanSubst(src string, openPos, line int) (int, int, bool) {
	openCh := src[openPos]
	closeCh := scriptMatchingCloseDelim(openCh)
	depth := 1
	pos := openPos + 1
	for pos < len(src) {
		ch := src[pos]
		if ch == '\\' {
			pos++
			if pos >= len(src) {
				return 0, 0, false
			}
			if src[pos] == '\n' {
				line++
			}
			pos++
			continue
		}
		if ch == '\'' {
			pos++
			for pos < len(src) && src[pos] != '\'' {
				if src[pos] == '\n' {
					line++
				}
				pos++
			}
			if pos >= len(src) {
				return 0, 0, false
			}
			pos++
			continue
		}
		if ch == '"' {
			np, nl, ok := bashScanDoubleQuoted(src, pos, line, nil, 0)
			if !ok {
				return 0, 0, false
			}
			pos = np
			line = nl
			continue
		}
		if ch == '\n' {
			line++
			pos++
			continue
		}
		if ch == openCh {
			depth++
			pos++
			continue
		}
		if ch == closeCh {
			depth--
			pos++
			if depth == 0 {
				return pos, line, true
			}
			continue
		}
		pos++
	}
	return 0, 0, false
}

type bashParsedFile struct {
	src        string
	header     string
	srcRaw     string
	sources    []systemsDecl
	bodyOffset int
	decls      []systemsDecl
	imperative []string // normalized top-level non-function statements
	footer     string
	hasFloat   bool
	hasDupSrc  bool
	hasDupFunc bool
}

func bashIsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

func bashMatchFuncHeader(line string) (name string, hasOpenBrace bool, ok bool) {
	tr := strings.TrimSpace(line)
	// Strip trailing comment only if preceded by space and not inside quotes
	if strings.HasPrefix(tr, "function ") || strings.HasPrefix(tr, "function\t") {
		rest := strings.TrimSpace(tr[len("function"):])
		end := 0
		for end < len(rest) && (scriptIsIdentPart(rest[end]) || rest[end] == '-' || rest[end] == ':') {
			end++
		}
		if end == 0 {
			return "", false, false
		}
		name = rest[:end]
		after := strings.TrimSpace(rest[end:])
		if strings.HasPrefix(after, "()") {
			after = strings.TrimSpace(after[2:])
		}
		if after == "" {
			return name, false, true
		}
		if strings.HasPrefix(after, "{") {
			return name, true, true
		}
		return "", false, false
	}

	// `name() {` or `name () {`
	end := 0
	for end < len(tr) && (scriptIsIdentPart(tr[end]) || tr[end] == '-' || tr[end] == ':') {
		end++
	}
	if end == 0 || (tr[0] >= '0' && tr[0] <= '9') {
		return "", false, false
	}
	name = tr[:end]
	after := strings.TrimSpace(tr[end:])
	if !strings.HasPrefix(after, "()") {
		return "", false, false
	}
	after = strings.TrimSpace(after[2:])
	if after == "" {
		return name, false, true
	}
	if strings.HasPrefix(after, "{") {
		return name, true, true
	}
	return "", false, false
}

func bashIsSourceLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, "source ") || strings.HasPrefix(tr, "source\t") ||
		strings.HasPrefix(tr, ". ") || strings.HasPrefix(tr, ".\t")
}

func bashIsHeaderOptionLine(line string) bool {
	tr := strings.TrimSpace(line)
	return strings.HasPrefix(tr, "set -") || strings.HasPrefix(tr, "set +") ||
		strings.HasPrefix(tr, "shopt ")
}

func parseBashFile(src string) (*bashParsedFile, bool) {
	endDepths, ok := bashScanLineStates(src)
	if !ok {
		return nil, false
	}
	lines := scriptSplitLines(src)
	res := &bashParsedFile{src: src}
	if len(lines) == 0 {
		return res, true
	}

	// Leading header: shebang, leading comments, set -..., shopt ...
	curLine := 0
	headerEndLine := 0
	for curLine < len(lines) {
		tr := strings.TrimSpace(lines[curLine].text)
		if curLine == 0 && strings.HasPrefix(tr, "#!") {
			curLine++
			headerEndLine = curLine
			continue
		}
		if tr == "" || strings.HasPrefix(tr, "#") {
			curLine++
			continue
		}
		if bashIsHeaderOptionLine(lines[curLine].text) && endDepths[curLine] == 0 {
			curLine++
			headerEndLine = curLine
			continue
		}
		break
	}
	if headerEndLine > 0 {
		res.header = src[:lines[headerEndLine-1].end]
	}

	// Leading contiguous source / . block.
	srcStartLine := -1
	srcEndLine := headerEndLine
	seenSrcs := map[string]struct{}{}
	scanLine := headerEndLine
	for scanLine < len(lines) {
		tr := strings.TrimSpace(lines[scanLine].text)
		if tr == "" || strings.HasPrefix(tr, "#") {
			scanLine++
			continue
		}
		if bashIsSourceLine(lines[scanLine].text) && endDepths[scanLine] == 0 {
			minLine := headerEndLine
			if srcStartLine >= 0 {
				minLine = srcEndLine
			}
			attachStart, floating := scriptAttachLeadingComments(lines, scanLine, minLine, bashIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if srcStartLine < 0 {
				srcStartLine = attachStart
			}
			key := "source:" + scriptNormSpaces(tr)
			if _, dup := seenSrcs[key]; dup {
				res.hasDupSrc = true
			}
			seenSrcs[key] = struct{}{}
			raw := src[lines[attachStart].start:lines[scanLine].end]
			res.sources = append(res.sources, systemsDecl{
				key:     key,
				src:     raw,
				normSrc: normalizeSystemsSrc(raw),
				start:   lines[attachStart].start,
				end:     lines[scanLine].end,
			})
			srcEndLine = scanLine + 1
			scanLine++
			continue
		}
		break
	}
	if srcStartLine >= 0 {
		res.srcRaw = src[lines[srcStartLine].start:lines[srcEndLine-1].end]
		if srcStartLine > headerEndLine && strings.TrimSpace(src[lines[headerEndLine].start:lines[srcStartLine].start]) != "" {
			res.header = src[:lines[srcStartLine].start]
			res.hasFloat = false
		}
		res.bodyOffset = lines[srcEndLine-1].end
	} else if headerEndLine > 0 {
		res.bodyOffset = lines[headerEndLine-1].end
	}

	// Top-level functions and non-function imperative statements.
	seenFuncs := map[string]struct{}{}
	minLine := srcEndLine
	impIdx := 0
	i := srcEndLine
	for i < len(lines) {
		tr := strings.TrimSpace(lines[i].text)
		if tr == "" || strings.HasPrefix(tr, "#") {
			i++
			continue
		}
		if fnName, hasBrace, isFn := bashMatchFuncHeader(lines[i].text); isFn {
			endIdx := i
			if !hasBrace {
				// Next non-empty line should open `{`
				if i+1 >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[i+1].text), "{") {
					return nil, false
				}
				endIdx = i + 1
			}
			for endIdx < len(lines) && endDepths[endIdx] > 0 {
				endIdx++
			}
			if endIdx >= len(lines) {
				return nil, false
			}
			key := "fn:" + fnName
			attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, bashIsCommentLine)
			if floating {
				res.hasFloat = true
			}
			if _, dup := seenFuncs[key]; dup {
				res.hasDupFunc = true
			}
			seenFuncs[key] = struct{}{}
			declStart := lines[attachStart].start
			declEnd := lines[endIdx].end
			declSrc := src[declStart:declEnd]
			res.decls = append(res.decls, systemsDecl{
				key:     key,
				symbols: []string{key},
				src:     declSrc,
				normSrc: normalizeSystemsSrc(declSrc),
				start:   declStart,
				end:     declEnd,
			})
			minLine = endIdx + 1
			i = endIdx + 1
			continue
		}

		// Top-level imperative statement (or variable assignment / block).
		endIdx := i
		for endIdx < len(lines) && endDepths[endIdx] > 0 {
			endIdx++
		}
		if endIdx >= len(lines) {
			return nil, false
		}
		attachStart, floating := scriptAttachLeadingComments(lines, i, minLine, bashIsCommentLine)
		if floating {
			res.hasFloat = true
		}
		declStart := lines[attachStart].start
		declEnd := lines[endIdx].end
		declSrc := src[declStart:declEnd]
		normStmt := normalizeSystemsSrc(src[lines[i].start:declEnd])
		res.imperative = append(res.imperative, normStmt)
		impIdx++
		res.decls = append(res.decls, systemsDecl{
			key:     fmt.Sprintf("imp:%d", impIdx),
			src:     declSrc,
			normSrc: normalizeSystemsSrc(declSrc),
			start:   declStart,
			end:     declEnd,
		})
		minLine = endIdx + 1
		i = endIdx + 1
	}

	if minLine < len(lines) {
		tail := src[lines[minLine].start:lines[len(lines)-1].end]
		if strings.TrimSpace(tail) != "" {
			res.footer = tail
		}
	}
	return res, true
}

func mergeBashAST(base, ours, theirs []byte) ([]byte, bool) {
	bStr, oStr, tStr, useCRLF, ok := scriptPrep3Way(base, ours, theirs)
	if !ok {
		return nil, false
	}
	b, ok := parseBashFile(bStr)
	if !ok {
		return nil, false
	}
	o, ok := parseBashFile(oStr)
	if !ok {
		return nil, false
	}
	t, ok := parseBashFile(tStr)
	if !ok {
		return nil, false
	}

	// STRICT IMPERATIVE SAFETY: Only merge when top-level imperative statements
	// outside functions are completely unchanged across base, ours, and theirs.
	if !stringSlicesEqual(b.imperative, o.imperative) || !stringSlicesEqual(b.imperative, t.imperative) {
		return nil, false
	}

	if b.hasDupSrc || o.hasDupSrc || t.hasDupSrc {
		return nil, false
	}
	mergedHeader, hdrClean := diffutil.Merge3([]byte(b.header), []byte(o.header), []byte(t.header), "ours", "theirs")
	if !hdrClean {
		return nil, false
	}
	mergedSources, ok := scriptMergeDirectiveItems(b.srcRaw, o.srcRaw, t.srcRaw, b.sources, o.sources, t.sources, "\n")
	if !ok {
		return nil, false
	}

	if mergedBody, clean := diffutil.Merge3([]byte(bStr[b.bodyOffset:]), []byte(oStr[o.bodyOffset:]), []byte(tStr[t.bodyOffset:]), "ours", "theirs"); clean {
		assembled := scriptAssembleSections(string(mergedHeader), mergedSources, string(mergedBody))
		if _, ok := bashScanLineStates(string(assembled)); ok {
			if _, valid := validateBashMerged(base, ours, theirs, assembled); valid {
				return tsPyRestoreLineEndings(assembled, useCRLF), true
			}
		}
	}

	if b.hasFloat || o.hasFloat || t.hasFloat ||
		b.hasDupFunc || o.hasDupFunc || t.hasDupFunc {
		return nil, false
	}
	mergedDecls, ok := mergeSystemsDecls(b.decls, o.decls, t.decls, nil)
	if !ok {
		return nil, false
	}
	mergedFooter, footClean := diffutil.Merge3([]byte(b.footer), []byte(o.footer), []byte(t.footer), "ours", "theirs")
	if !footClean {
		return nil, false
	}
	sep := scriptDetectDeclSep(bStr, b.decls)
	assembled := scriptAssembleSections(string(mergedHeader), mergedSources, scriptJoinDecls(mergedDecls, sep), string(mergedFooter))
	if _, ok := parseBashFile(string(assembled)); !ok {
		return nil, false
	}
	return tsPyRestoreLineEndings(assembled, useCRLF), true
}

func validateBashMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, ok := scriptNormSingle(base)
	if !ok {
		return "", true
	}
	mStr, ok := scriptNormSingle(merged)
	if !ok {
		return "bash: merged output is not valid UTF-8 text", false
	}
	if _, ok := bashScanLineStates(bStr); !ok {
		return "", true
	}
	if _, ok := bashScanLineStates(mStr); !ok {
		return "bash: merged output has syntax or unbalanced block/quote error", false
	}
	bParsed, bOK := parseBashFile(bStr)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseBashFile(mStr)
	if !mOK {
		oStr, oN := scriptNormSingle(ours)
		tStr, tN := scriptNormSingle(theirs)
		if oN && tN {
			_, oOK := parseBashFile(oStr)
			_, tOK := parseBashFile(tStr)
			if oOK && tOK {
				return "bash: merged output failed structural parse", false
			}
		}
		return "", true
	}
	countBash := func(f *bashParsedFile) map[string]int {
		c := map[string]int{}
		for _, d := range f.decls {
			if strings.HasPrefix(d.key, "fn:") {
				c[d.key]++
			}
		}
		return c
	}
	if dup, found := findNewDuplicate(countBash(bParsed), countBash(mParsed)); found {
		return fmt.Sprintf("bash: duplicate function %q", dup), false
	}
	return "", true
}

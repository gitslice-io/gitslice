package merge

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
)

// ===========================================================================
// 2. pip requirements (requirements.txt, requirements-*.txt, requirements_*.txt)
// ===========================================================================

type pipEntry struct {
	normName     string   // PEP-503 normalized package name
	rawLines     []string // exact raw lines (preserving `\` continuations, extras, hashes, inline comments)
	canonBody    string   // canonical joined line (for equality comparisons)
	doc          []string // attached leading `#` comments
	hasBlankPrev bool
}

type parsedPip struct {
	leadingComments  []string
	trailingComments []string
	options          []string // global option lines (`-r`, `-c`, `--index-url`, `-e`, etc.) with any attached doc comments
	entries          []pipEntry
	entryByName      map[string]pipEntry
	hasDuplicate     bool
	dupName          string
	hasFloating      bool
	hasInterleavedOp bool
	trailingNewline  bool
}

func pipNormalizeName(name string) string {
	var sb strings.Builder
	sb.Grow(len(name))
	prevDash := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '-' || c == '_' || c == '.' {
			if !prevDash {
				sb.WriteByte('-')
				prevDash = true
			}
			continue
		}
		prevDash = false
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

func pipIsNameChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
}

func pipIsAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func pipExtractPackageName(joined string) (string, bool) {
	trimmed := strings.TrimSpace(joined)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "#") {
		return "", false
	}
	// Reject URLs or local filesystem paths as package names.
	if strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "://") {
		// Check if it's a PEP-508 direct URL `pkg @ https://...`
		atIdx := strings.Index(trimmed, "@")
		if atIdx <= 0 {
			return "", false
		}
		beforeAt := strings.TrimSpace(trimmed[:atIdx])
		if strings.ContainsAny(beforeAt, ":/\\") {
			return "", false
		}
	}
	if !pipIsAlphaNum(trimmed[0]) {
		return "", false
	}
	i := 0
	for i < len(trimmed) && pipIsNameChar(trimmed[i]) {
		i++
	}
	name := trimmed[:i]
	if len(name) == 0 || !pipIsAlphaNum(name[len(name)-1]) {
		return "", false
	}
	if i < len(trimmed) {
		next := trimmed[i]
		// Valid characters immediately following a PEP-508 package name.
		switch next {
		case ' ', '\t', '[', '=', '!', '<', '>', '~', ';', '@', '#':
		default:
			return "", false
		}
	}
	return pipNormalizeName(name), true
}

func pipStripInlineComment(line string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '#' && !inSingle && !inDouble {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return strings.TrimRight(line[:i], " \t")
			}
		}
	}
	return strings.TrimRight(line, " \t")
}

func parsePipRequirements(data []byte, allowDups bool) (*parsedPip, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	lines := buildSplitLines(s, trailingNL)
	res := &parsedPip{
		entryByName:     map[string]pipEntry{},
		trailingNewline: trailingNL || len(lines) == 0,
	}

	var pendingComments []string
	seenAnyContent := false
	seenPackage := false
	hadBlank := false

	flushBlank := func() {
		hadBlank = true
		if len(pendingComments) == 0 {
			return
		}
		if !seenAnyContent && len(res.leadingComments) == 0 {
			res.leadingComments = append(res.leadingComments, pendingComments...)
		} else {
			res.hasFloating = true
		}
		pendingComments = nil
	}

	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			flushBlank()
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			pendingComments = append(pendingComments, strings.TrimRight(raw, " \t"))
			continue
		}

		// Collect `\`-continued logical line.
		rawLines := []string{strings.TrimRight(raw, " \t")}
		var joinedParts []string
		for {
			cur := strings.TrimRight(lines[i], " \t")
			if strings.HasSuffix(cur, "\\") {
				part := strings.TrimRight(cur[:len(cur)-1], " \t")
				joinedParts = append(joinedParts, strings.TrimSpace(part))
				if i+1 >= len(lines) {
					// Dangling line continuation at EOF.
					return nil, false
				}
				i++
				rawLines = append(rawLines, strings.TrimRight(lines[i], " \t"))
				continue
			}
			joinedParts = append(joinedParts, strings.TrimSpace(cur))
			break
		}

		joined := strings.Join(joinedParts, " ")
		noComment := strings.TrimSpace(pipStripInlineComment(joined))
		seenAnyContent = true

		// Option / flag / editable / VCS / local path line.
		if strings.HasPrefix(noComment, "-") {
			if seenPackage {
				res.hasInterleavedOp = true
			}
			var block strings.Builder
			for _, c := range pendingComments {
				block.WriteString(c)
				block.WriteByte('\n')
			}
			block.WriteString(strings.Join(rawLines, "\n"))
			res.options = append(res.options, block.String())
			pendingComments = nil
			hadBlank = false
			continue
		}

		normName, ok := pipExtractPackageName(noComment)
		if !ok {
			// Unrecognized / direct VCS URL / local path requirement.
			return nil, false
		}
		seenPackage = true

		canon := pipCanonRequirement(normName, noComment)
		entry := pipEntry{
			normName:     normName,
			rawLines:     rawLines,
			canonBody:    canon,
			doc:          pendingComments,
			hasBlankPrev: hadBlank,
		}
		pendingComments = nil
		hadBlank = false

		if _, dup := res.entryByName[normName]; dup {
			res.hasDuplicate = true
			if res.dupName == "" {
				res.dupName = normName
			}
			if !allowDups {
				return res, false
			}
		} else {
			res.entryByName[normName] = entry
		}
		res.entries = append(res.entries, entry)
	}

	if len(pendingComments) > 0 {
		res.trailingComments = append(res.trailingComments, pendingComments...)
	}
	return res, true
}

func pipCanonRequirement(normName, noComment string) string {
	// Replace leading package name with PEP-503 normalized name and collapse runs of spaces.
	i := 0
	for i < len(noComment) && pipIsNameChar(noComment[i]) {
		i++
	}
	rest := strings.TrimSpace(noComment[i:])
	return normName + " " + strings.Join(strings.Fields(rest), " ")
}

func pipEntryEqual(a, b pipEntry) bool {
	return a.normName == b.normName &&
		a.canonBody == b.canonBody &&
		stringSlicesEqual(a.rawLines, b.rawLines) &&
		stringSlicesEqual(a.doc, b.doc)
}

func pipIsSorted(entries []pipEntry) bool {
	for i := 1; i < len(entries); i++ {
		if entries[i-1].normName > entries[i].normName {
			return false
		}
	}
	return true
}

func mergePipRequirements(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parsePipRequirements(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parsePipRequirements(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parsePipRequirements(theirs, false)
	if !ok {
		return nil, false
	}
	if b.hasFloating || o.hasFloating || t.hasFloating {
		return nil, false
	}
	if b.hasInterleavedOp || o.hasInterleavedOp || t.hasInterleavedOp {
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
	// Fail safe if both sides touched -r/-c/--index-url/etc. flags differently!
	opts, ok := mergeStringSlice3(b.options, o.options, t.options)
	if !ok {
		return nil, false
	}

	var mergedEntries []pipEntry
	handled := make(map[string]struct{}, len(t.entries)+len(o.entries))

	for _, te := range t.entries {
		k := te.normName
		handled[k] = struct{}{}
		be, inB := b.entryByName[k]
		oe, inO := o.entryByName[k]

		switch {
		case inB && inO:
			switch {
			case pipEntryEqual(oe, te):
				mergedEntries = append(mergedEntries, oe)
			case pipEntryEqual(be, oe):
				mergedEntries = append(mergedEntries, te)
			case pipEntryEqual(be, te):
				mergedEntries = append(mergedEntries, oe)
			default:
				// Same normalized package modified differently on both sides.
				return nil, false
			}
		case inB && !inO:
			if !pipEntryEqual(be, te) {
				return nil, false
			}
		case !inB && !inO:
			mergedEntries = append(mergedEntries, te)
		case !inB && inO:
			if oe.canonBody != te.canonBody || !stringSlicesEqual(oe.doc, te.doc) {
				return nil, false
			}
			mergedEntries = append(mergedEntries, oe)
		}
	}

	for _, oe := range o.entries {
		k := oe.normName
		if _, done := handled[k]; done {
			continue
		}
		be, inB := b.entryByName[k]
		if inB {
			if !pipEntryEqual(be, oe) {
				return nil, false
			}
			continue
		}
		mergedEntries = append(mergedEntries, oe)
	}

	if len(b.entries) > 1 && pipIsSorted(b.entries) && pipIsSorted(o.entries) && pipIsSorted(t.entries) {
		sort.SliceStable(mergedEntries, func(i, j int) bool {
			return mergedEntries[i].normName < mergedEntries[j].normName
		})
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
	if len(opts) > 0 {
		if wroteAny {
			buf.WriteByte('\n')
		}
		for _, op := range opts {
			buf.WriteString(op)
			buf.WriteByte('\n')
		}
		wroteAny = true
	}
	if len(mergedEntries) > 0 {
		if wroteAny && (len(opts) > 0 || len(leading) > 0) {
			buf.WriteByte('\n')
		}
		for i, e := range mergedEntries {
			if i > 0 && e.hasBlankPrev {
				buf.WriteByte('\n')
			}
			for _, c := range e.doc {
				buf.WriteString(c)
				buf.WriteByte('\n')
			}
			for _, rl := range e.rawLines {
				buf.WriteString(rl)
				buf.WriteByte('\n')
			}
		}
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
	if _, ok := parsePipRequirements(out, false); !ok {
		return nil, false
	}
	return out, true
}

func pipEntryDupKey(e pipEntry) string {
	// Include normalized environment marker (if any) so OS-conditioned pins for
	// the same package (e.g. win32 vs linux) do not false-positive in ValidateMerged.
	if idx := strings.IndexByte(e.canonBody, ';'); idx >= 0 {
		marker := strings.TrimSpace(e.canonBody[idx+1:])
		if marker != "" {
			return e.normName + ";" + marker
		}
	}
	return e.normName
}

func validatePipMerged(base, ours, theirs, merged []byte) (string, bool) {
	b, bOK := parsePipRequirements(base, true)
	if !bOK {
		return "", true
	}
	m, mOK := parsePipRequirements(merged, true)
	if !mOK {
		_, oOK := parsePipRequirements(ours, true)
		_, tOK := parsePipRequirements(theirs, true)
		if oOK && tOK {
			return "pip requirements: merged output has invalid requirement syntax", false
		}
		return "", true
	}
	bCounts := map[string]int{}
	for _, e := range b.entries {
		bCounts[pipEntryDupKey(e)]++
	}
	mCounts := map[string]int{}
	for _, e := range m.entries {
		mCounts[pipEntryDupKey(e)]++
	}
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("pip requirements: duplicate package pin %q", dup), false
	}
	return "", true
}

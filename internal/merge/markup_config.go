package merge

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// 6. INI (.ini, .cfg)
// ===========================================================================

type iniEntry struct {
	key          string
	rawLines     []string // full raw lines (including indented continuations)
	doc          []string
	hasBlankPrev bool
	indent       int
}

type iniSection struct {
	name         string // "" for root/default section
	rawHeader    string
	headerDoc    []string
	entries      []iniEntry
	entryByKey   map[string]iniEntry
	hasBlankPrev bool
	hasFloating  bool
	hasDupKey    bool
	dupKey       string
}

type parsedINI struct {
	leadingComments  []string
	trailingComments []string
	sections         []*iniSection
	sectionByName    map[string]*iniSection
	hasFloatingTop   bool
	hasDupSection    bool
	dupSection       string
	trailingNewline  bool
}

func iniLeadingIndent(line string) int {
	n := 0
	for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
		n++
	}
	return n
}

func iniParseSectionHeader(trimmed string) (name string, ok bool) {
	if len(trimmed) < 3 || trimmed[0] != '[' {
		return "", false
	}
	closeIdx := strings.IndexByte(trimmed, ']')
	if closeIdx <= 1 {
		return "", false
	}
	// Reject nested '[' inside section name.
	inner := strings.TrimSpace(trimmed[1:closeIdx])
	if inner == "" || strings.ContainsAny(inner, "[]") {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[closeIdx+1:])
	if rest != "" && !strings.HasPrefix(rest, "#") && !strings.HasPrefix(rest, ";") {
		return "", false
	}
	return inner, true
}

func iniSplitKeyValue(line string) (key string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	eqIdx := strings.IndexByte(trimmed, '=')
	colIdx := strings.IndexByte(trimmed, ':')
	delim := -1
	if eqIdx >= 0 && colIdx >= 0 {
		if eqIdx < colIdx {
			delim = eqIdx
		} else {
			delim = colIdx
		}
	} else if eqIdx >= 0 {
		delim = eqIdx
	} else if colIdx >= 0 {
		delim = colIdx
	}
	if delim <= 0 {
		return "", false
	}
	k := strings.TrimSpace(trimmed[:delim])
	if k == "" || strings.ContainsAny(k, "[]") {
		return "", false
	}
	return k, true
}

func parseINI(data []byte, allowDups bool) (*parsedINI, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	lines := buildSplitLines(s, trailingNL)
	res := &parsedINI{
		sectionByName:   map[string]*iniSection{},
		trailingNewline: trailingNL || len(lines) == 0,
	}

	var pending []string
	seenContent := false
	hadBlank := false

	curSec := &iniSection{
		name:       "",
		entryByKey: map[string]iniEntry{},
	}
	rootAdded := false

	flushBlank := func() {
		hadBlank = true
		if len(pending) == 0 {
			return
		}
		if !seenContent && len(res.leadingComments) == 0 {
			res.leadingComments = append(res.leadingComments, pending...)
		} else if curSec != nil && (curSec.name != "" || rootAdded) {
			curSec.hasFloating = true
		} else {
			res.hasFloatingTop = true
		}
		pending = nil
	}

	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			flushBlank()
			continue
		}
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			pending = append(pending, strings.TrimRight(raw, " \t"))
			continue
		}

		// Section header `[name]`
		if strings.HasPrefix(trimmed, "[") {
			secName, ok := iniParseSectionHeader(trimmed)
			if !ok {
				return nil, false
			}
			seenContent = true
			if _, dup := res.sectionByName[secName]; dup {
				res.hasDupSection = true
				if res.dupSection == "" {
					res.dupSection = secName
				}
				if !allowDups {
					return res, false
				}
			}
			sec := &iniSection{
				name:         secName,
				rawHeader:    strings.TrimRight(raw, " \t"),
				headerDoc:    pending,
				entryByKey:   map[string]iniEntry{},
				hasBlankPrev: hadBlank,
			}
			pending = nil
			hadBlank = false
			res.sections = append(res.sections, sec)
			if _, exists := res.sectionByName[secName]; !exists {
				res.sectionByName[secName] = sec
			}
			curSec = sec
			continue
		}

		// Indented continuation line of previous entry (e.g., setup.cfg multiline values).
		indent := iniLeadingIndent(raw)
		if len(curSec.entries) > 0 && !hadBlank && len(pending) == 0 && indent > curSec.entries[len(curSec.entries)-1].indent {
			last := &curSec.entries[len(curSec.entries)-1]
			last.rawLines = append(last.rawLines, strings.TrimRight(raw, " \t"))
			if curSec.entryByKey[last.key].key == last.key {
				curSec.entryByKey[last.key] = *last
			}
			continue
		}

		key, ok := iniSplitKeyValue(raw)
		if !ok {
			return nil, false
		}
		seenContent = true
		if curSec.name == "" && !rootAdded {
			res.sections = append(res.sections, curSec)
			res.sectionByName[""] = curSec
			rootAdded = true
		}

		entry := iniEntry{
			key:          key,
			rawLines:     []string{strings.TrimRight(raw, " \t")},
			doc:          pending,
			hasBlankPrev: hadBlank,
			indent:       indent,
		}
		pending = nil
		hadBlank = false

		if _, dup := curSec.entryByKey[key]; dup {
			curSec.hasDupKey = true
			if curSec.dupKey == "" {
				curSec.dupKey = key
			}
			if !allowDups {
				return res, false
			}
		} else {
			curSec.entryByKey[key] = entry
		}
		curSec.entries = append(curSec.entries, entry)
	}

	if len(pending) > 0 {
		res.trailingComments = append(res.trailingComments, pending...)
	}
	return res, true
}

func iniEntryEqual(a, b iniEntry) bool {
	return a.key == b.key && stringSlicesEqual(a.rawLines, b.rawLines) && stringSlicesEqual(a.doc, b.doc)
}

func iniSectionEqual(a, b *iniSection) bool {
	if a.name != b.name || a.rawHeader != b.rawHeader || !stringSlicesEqual(a.headerDoc, b.headerDoc) {
		return false
	}
	if len(a.entries) != len(b.entries) {
		return false
	}
	for i := range a.entries {
		if !iniEntryEqual(a.entries[i], b.entries[i]) {
			return false
		}
	}
	return true
}

func iniMergeSection(b, o, t *iniSection) (*iniSection, bool) {
	if iniSectionEqual(o, t) {
		return o, true
	}
	if iniSectionEqual(b, o) {
		return t, true
	}
	if iniSectionEqual(b, t) {
		return o, true
	}
	if b.hasFloating || o.hasFloating || t.hasFloating {
		return nil, false
	}
	hdr, ok := mergeString3(b.rawHeader, o.rawHeader, t.rawHeader)
	if !ok {
		return nil, false
	}
	hDoc, ok := mergeStringSlice3(b.headerDoc, o.headerDoc, t.headerDoc)
	if !ok {
		return nil, false
	}

	var merged []iniEntry
	handled := make(map[string]struct{}, len(t.entries)+len(o.entries))
	for _, te := range t.entries {
		k := te.key
		handled[k] = struct{}{}
		be, inB := b.entryByKey[k]
		oe, inO := o.entryByKey[k]
		switch {
		case inB && inO:
			switch {
			case iniEntryEqual(oe, te):
				merged = append(merged, oe)
			case iniEntryEqual(be, oe):
				merged = append(merged, te)
			case iniEntryEqual(be, te):
				merged = append(merged, oe)
			default:
				return nil, false
			}
		case inB && !inO:
			if !iniEntryEqual(be, te) {
				return nil, false
			}
		case !inB && !inO:
			merged = append(merged, te)
		case !inB && inO:
			if !iniEntryEqual(oe, te) {
				return nil, false
			}
			merged = append(merged, oe)
		}
	}
	for _, oe := range o.entries {
		k := oe.key
		if _, done := handled[k]; done {
			continue
		}
		be, inB := b.entryByKey[k]
		if inB {
			if !iniEntryEqual(be, oe) {
				return nil, false
			}
			continue
		}
		merged = append(merged, oe)
	}

	sec := &iniSection{
		name:         b.name,
		rawHeader:    hdr,
		headerDoc:    hDoc,
		entries:      merged,
		entryByKey:   make(map[string]iniEntry, len(merged)),
		hasBlankPrev: b.hasBlankPrev || o.hasBlankPrev || t.hasBlankPrev,
	}
	for _, e := range merged {
		sec.entryByKey[e.key] = e
	}
	return sec, true
}

func mergeINI(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseINI(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseINI(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseINI(theirs, false)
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

	var mergedSecs []*iniSection
	handled := map[string]struct{}{}
	for _, ts := range t.sections {
		k := ts.name
		handled[k] = struct{}{}
		bs, inB := b.sectionByName[k]
		os, inO := o.sectionByName[k]
		switch {
		case inB && inO:
			ms, ok := iniMergeSection(bs, os, ts)
			if !ok {
				return nil, false
			}
			mergedSecs = append(mergedSecs, ms)
		case inB && !inO:
			if !iniSectionEqual(bs, ts) {
				return nil, false
			}
		case !inB && !inO:
			mergedSecs = append(mergedSecs, ts)
		case !inB && inO:
			if !iniSectionEqual(os, ts) {
				return nil, false
			}
			mergedSecs = append(mergedSecs, os)
		}
	}
	for _, os := range o.sections {
		k := os.name
		if _, done := handled[k]; done {
			continue
		}
		bs, inB := b.sectionByName[k]
		if inB {
			if !iniSectionEqual(bs, os) {
				return nil, false
			}
			continue
		}
		mergedSecs = append(mergedSecs, os)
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
	for _, sec := range mergedSecs {
		if wroteAny && (sec.name != "" || sec.hasBlankPrev) {
			buf.WriteByte('\n')
		}
		for _, c := range sec.headerDoc {
			buf.WriteString(c)
			buf.WriteByte('\n')
		}
		if sec.rawHeader != "" {
			buf.WriteString(sec.rawHeader)
			buf.WriteByte('\n')
		}
		for i, e := range sec.entries {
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
	if _, ok := parseINI(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validateINIMerged(base, ours, theirs, merged []byte) (string, bool) {
	b, bOK := parseINI(base, true)
	if !bOK {
		return "", true
	}
	m, mOK := parseINI(merged, true)
	if !mOK {
		_, oOK := parseINI(ours, true)
		_, tOK := parseINI(theirs, true)
		if oOK && tOK {
			return "ini: merged output has invalid INI syntax", false
		}
		return "", true
	}
	if !b.hasDupSection && m.hasDupSection {
		return fmt.Sprintf("ini: duplicate section [%s]", m.dupSection), false
	}
	bKeys := map[string]int{}
	for _, s := range b.sections {
		for _, e := range s.entries {
			bKeys[s.name+"."+e.key]++
		}
	}
	mKeys := map[string]int{}
	for _, s := range m.sections {
		for _, e := range s.entries {
			mKeys[s.name+"."+e.key]++
		}
	}
	if dup, found := findNewDuplicate(bKeys, mKeys); found {
		return fmt.Sprintf("ini: duplicate key %q", dup), false
	}
	return "", true
}

// ===========================================================================
// 7. Java .properties (.properties)
// ===========================================================================

type propEntry struct {
	key          string   // decoded canonical key
	val          string   // decoded canonical value
	rawLines     []string // exact original lines (preserving delimiter and `\` continuations)
	doc          []string
	hasBlankPrev bool
}

type parsedProperties struct {
	leadingComments  []string
	trailingComments []string
	entries          []propEntry
	entryByKey       map[string]propEntry
	hasFloating      bool
	hasDupKey        bool
	dupKey           string
	trailingNewline  bool
}

func propHasContinuation(line string) bool {
	bs := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		bs++
	}
	return bs%2 == 1
}

func propDecodeEscape(s string, idx int) (rune, int, bool) {
	if idx >= len(s) {
		return 0, idx, false
	}
	c := s[idx]
	idx++
	switch c {
	case 't':
		return '\t', idx, true
	case 'n':
		return '\n', idx, true
	case 'r':
		return '\r', idx, true
	case 'f':
		return '\f', idx, true
	case 'u':
		if idx+4 > len(s) {
			return 0, idx, false
		}
		v, err := strconv.ParseUint(s[idx:idx+4], 16, 32)
		if err != nil {
			return 0, idx, false
		}
		return rune(v), idx + 4, true
	default:
		return rune(c), idx, true
	}
}

func propParseLogicalLine(logical string) (key, val string, ok bool) {
	i := 0
	n := len(logical)
	for i < n && (logical[i] == ' ' || logical[i] == '\t' || logical[i] == '\f') {
		i++
	}
	if i >= n {
		return "", "", false
	}

	var kBuf strings.Builder
	for i < n {
		c := logical[i]
		if c == '\\' {
			r, nextIdx, ok := propDecodeEscape(logical, i+1)
			if !ok {
				return "", "", false
			}
			kBuf.WriteRune(r)
			i = nextIdx
			continue
		}
		if c == '=' || c == ':' || c == ' ' || c == '\t' || c == '\f' {
			break
		}
		kBuf.WriteByte(c)
		i++
	}
	key = kBuf.String()
	if key == "" {
		return "", "", false
	}

	for i < n && (logical[i] == ' ' || logical[i] == '\t' || logical[i] == '\f') {
		i++
	}
	if i < n && (logical[i] == '=' || logical[i] == ':') {
		i++
		for i < n && (logical[i] == ' ' || logical[i] == '\t' || logical[i] == '\f') {
			i++
		}
	}

	var vBuf strings.Builder
	for i < n {
		c := logical[i]
		if c == '\\' {
			r, nextIdx, ok := propDecodeEscape(logical, i+1)
			if !ok {
				return "", "", false
			}
			vBuf.WriteRune(r)
			i = nextIdx
			continue
		}
		vBuf.WriteByte(c)
		i++
	}
	return key, vBuf.String(), true
}

func parseProperties(data []byte, allowDups bool) (*parsedProperties, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	lines := buildSplitLines(s, trailingNL)
	res := &parsedProperties{
		entryByKey:      map[string]propEntry{},
		trailingNewline: trailingNL || len(lines) == 0,
	}

	var pending []string
	seenContent := false
	hadBlank := false

	flushBlank := func() {
		hadBlank = true
		if len(pending) == 0 {
			return
		}
		if !seenContent && len(res.leadingComments) == 0 {
			res.leadingComments = append(res.leadingComments, pending...)
		} else {
			res.hasFloating = true
		}
		pending = nil
	}

	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimLeft(raw, " \t\f")
		if trimmed == "" {
			flushBlank()
			continue
		}
		if trimmed[0] == '#' || trimmed[0] == '!' {
			pending = append(pending, strings.TrimRight(raw, " \t"))
			continue
		}

		// Collect logical line across `\` continuations.
		rawLines := []string{raw}
		var logical strings.Builder
		for {
			cur := lines[i]
			if propHasContinuation(cur) {
				logical.WriteString(cur[:len(cur)-1])
				if i+1 >= len(lines) {
					return nil, false
				}
				i++
				rawLines = append(rawLines, lines[i])
				// Per java.util.Properties: leading whitespace on continuation lines is stripped.
				linesNext := strings.TrimLeft(lines[i], " \t\f")
				if propHasContinuation(linesNext) {
					// Continue loop using lines[i] next iteration, but write stripped prefix here?
					// Simpler: handle directly by updating cur in next iteration!
					// Wait: write linesNext only if NOT continuing; if continuing, let next iteration handle it.
					// Actually let's do this cleanly without double-writing!
					cur = linesNext
					// Re-enter loop cleanly by tracking continuation flag instead.
					break
				}
				logical.WriteString(linesNext)
				break
			}
			logical.WriteString(cur)
			break
		}
		// Cleanly rebuild logical string from rawLines for multi-line continuations (>2 lines).
		if len(rawLines) > 1 {
			// Re-scan if last line itself had a continuation.
			for propHasContinuation(lines[i]) {
				if i+1 >= len(lines) {
					return nil, false
				}
				i++
				rawLines = append(rawLines, lines[i])
			}
			logical.Reset()
			for idx, rl := range rawLines {
				seg := rl
				if idx > 0 {
					seg = strings.TrimLeft(seg, " \t\f")
				}
				if idx < len(rawLines)-1 {
					seg = seg[:len(seg)-1]
				}
				logical.WriteString(seg)
			}
		}

		k, v, ok := propParseLogicalLine(logical.String())
		if !ok {
			return nil, false
		}
		seenContent = true

		entry := propEntry{
			key:          k,
			val:          v,
			rawLines:     rawLines,
			doc:          pending,
			hasBlankPrev: hadBlank,
		}
		pending = nil
		hadBlank = false

		if _, dup := res.entryByKey[k]; dup {
			res.hasDupKey = true
			if res.dupKey == "" {
				res.dupKey = k
			}
			if !allowDups {
				return res, false
			}
		} else {
			res.entryByKey[k] = entry
		}
		res.entries = append(res.entries, entry)
	}

	if len(pending) > 0 {
		res.trailingComments = append(res.trailingComments, pending...)
	}
	return res, true
}

func propEntryEqual(a, b propEntry) bool {
	return a.key == b.key && a.val == b.val && stringSlicesEqual(a.rawLines, b.rawLines) && stringSlicesEqual(a.doc, b.doc)
}

func mergeProperties(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseProperties(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseProperties(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseProperties(theirs, false)
	if !ok {
		return nil, false
	}
	if b.hasFloating || o.hasFloating || t.hasFloating {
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

	var merged []propEntry
	handled := make(map[string]struct{}, len(t.entries)+len(o.entries))
	for _, te := range t.entries {
		k := te.key
		handled[k] = struct{}{}
		be, inB := b.entryByKey[k]
		oe, inO := o.entryByKey[k]
		switch {
		case inB && inO:
			switch {
			case propEntryEqual(oe, te):
				merged = append(merged, oe)
			case propEntryEqual(be, oe):
				merged = append(merged, te)
			case propEntryEqual(be, te):
				merged = append(merged, oe)
			default:
				return nil, false
			}
		case inB && !inO:
			if !propEntryEqual(be, te) {
				return nil, false
			}
		case !inB && !inO:
			merged = append(merged, te)
		case !inB && inO:
			if !propEntryEqual(oe, te) {
				return nil, false
			}
			merged = append(merged, oe)
		}
	}
	for _, oe := range o.entries {
		k := oe.key
		if _, done := handled[k]; done {
			continue
		}
		be, inB := b.entryByKey[k]
		if inB {
			if !propEntryEqual(be, oe) {
				return nil, false
			}
			continue
		}
		merged = append(merged, oe)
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
	if len(merged) > 0 {
		if wroteAny {
			buf.WriteByte('\n')
		}
		for i, e := range merged {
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
	if _, ok := parseProperties(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validatePropertiesMerged(base, ours, theirs, merged []byte) (string, bool) {
	b, bOK := parseProperties(base, true)
	if !bOK {
		return "", true
	}
	m, mOK := parseProperties(merged, true)
	if !mOK {
		_, oOK := parseProperties(ours, true)
		_, tOK := parseProperties(theirs, true)
		if oOK && tOK {
			return "properties: merged output has invalid .properties syntax", false
		}
		return "", true
	}
	bCounts := map[string]int{}
	for _, e := range b.entries {
		bCounts[e.key]++
	}
	mCounts := map[string]int{}
	for _, e := range m.entries {
		mCounts[e.key]++
	}
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("properties: duplicate key %q", dup), false
	}
	return "", true
}

// ===========================================================================
// 8. XML / XHTML (.xml, .xhtml)
// ===========================================================================

type xmlAttr struct {
	qname string
	value string
}

type xmlElem struct {
	qname            string
	attrs            []xmlAttr
	selfClosing      bool
	text             string // non-empty when leaf text-only element
	hasText          bool   // non-whitespace character data present
	hasMixed         bool   // both non-whitespace text and child elements
	children         []*xmlElem
	comments         []string // preceding sibling comments attached to this element
	trailingComments []string // comments before </this>
	raw              string   // verbatim source slice when untouched/single-sided
	indentUnit       string
}

type parsedXMLDoc struct {
	prolog          []string
	epilog          []string
	root            *xmlElem
	trailingNewline bool
}

func xmlQName(n xml.Name) string {
	if n.Space != "" {
		return n.Space + ":" + n.Local
	}
	return n.Local
}

// xmlValidateWellFormed uses Go's stdlib strict encoding/xml decoder to verify
// well-formedness (single root element, balanced tags, valid namespaces/tokens).
func xmlValidateWellFormed(data []byte) bool {
	if !utf8.Valid(data) || len(bytes.TrimSpace(data)) == 0 {
		return false
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	rootCount := 0
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				rootCount++
			}
			depth++
		case xml.EndElement:
			depth--
			if depth < 0 {
				return false
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return false
			}
		}
	}
	return rootCount == 1 && depth == 0
}

func parseXMLDoc(data []byte) (*parsedXMLDoc, bool) {
	if !xmlValidateWellFormed(data) {
		return nil, false
	}
	norm, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	normBytes := []byte(norm)
	dec := xml.NewDecoder(bytes.NewReader(normBytes))
	dec.Strict = true

	doc := &parsedXMLDoc{trailingNewline: trailingNL}
	var stack []*xmlElem
	var startOffs []int
	var pendingComments []string

	for {
		prevOff := int(dec.InputOffset())
		tok, err := dec.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false
		}
		curOff := int(dec.InputOffset())

		switch t := tok.(type) {
		case xml.ProcInst:
			raw := strings.TrimSpace(string(normBytes[prevOff:curOff]))
			if len(stack) == 0 && doc.root == nil {
				doc.prolog = append(doc.prolog, raw)
			} else if len(stack) == 0 {
				doc.epilog = append(doc.epilog, raw)
			} else {
				// Processing instruction inside element body: fail safe.
				return nil, false
			}

		case xml.Directive:
			raw := strings.TrimSpace(string(normBytes[prevOff:curOff]))
			if len(stack) == 0 && doc.root == nil {
				doc.prolog = append(doc.prolog, raw)
			} else {
				return nil, false
			}

		case xml.Comment:
			raw := "<!--" + string(t) + "-->"
			if len(stack) == 0 && doc.root == nil {
				doc.prolog = append(doc.prolog, raw)
			} else if len(stack) == 0 {
				doc.epilog = append(doc.epilog, raw)
			} else {
				pendingComments = append(pendingComments, raw)
			}

		case xml.CharData:
			if len(stack) == 0 {
				continue
			}
			top := stack[len(stack)-1]
			txt := string(t)
			if strings.TrimSpace(txt) != "" {
				top.hasText = true
				top.text += txt
			} else if !top.hasText && len(top.children) == 0 {
				// Keep raw whitespace only if leaf becomes text-only later.
				top.text += txt
			}

		case xml.StartElement:
			// Locate the exact '<' for this start tag.
			tagStart := prevOff
			if idx := bytes.IndexByte(normBytes[prevOff:curOff], '<'); idx >= 0 {
				tagStart = prevOff + idx
			}
			rawStart := strings.TrimSpace(string(normBytes[tagStart:curOff]))
			selfClosing := strings.HasSuffix(rawStart, "/>")

			attrs := make([]xmlAttr, 0, len(t.Attr))
			seenAttr := map[string]struct{}{}
			for _, a := range t.Attr {
				aq := xmlQName(a.Name)
				if _, dup := seenAttr[aq]; dup {
					return nil, false
				}
				seenAttr[aq] = struct{}{}
				attrs = append(attrs, xmlAttr{qname: aq, value: a.Value})
			}

			elem := &xmlElem{
				qname:       xmlQName(t.Name),
				attrs:       attrs,
				selfClosing: selfClosing,
				comments:    pendingComments,
				indentUnit:  "  ",
			}
			pendingComments = nil

			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				if parent.hasText {
					parent.hasMixed = true
				}
				// Detect indentation from text immediately before this child.
				if tagStart > prevOff {
					ws := string(normBytes[prevOff:tagStart])
					if nl := strings.LastIndexByte(ws, '\n'); nl >= 0 {
						childIndent := ws[nl+1:]
						if len(childIndent) > 0 {
							parent.indentUnit = childIndent
						}
					}
				}
				parent.children = append(parent.children, elem)
			}
			stack = append(stack, elem)
			startOffs = append(startOffs, tagStart)

		case xml.EndElement:
			if len(stack) == 0 {
				return nil, false
			}
			top := stack[len(stack)-1]
			elemStart := startOffs[len(startOffs)-1]
			stack = stack[:len(stack)-1]
			startOffs = startOffs[:len(startOffs)-1]

			if xmlQName(t.Name) != top.qname {
				return nil, false
			}
			if len(pendingComments) > 0 {
				top.trailingComments = pendingComments
				pendingComments = nil
			}
			if len(top.children) > 0 && top.hasText {
				top.hasMixed = true
			}
			if len(top.children) > 0 {
				top.text = ""
			} else if !top.hasText {
				// Empty element (whitespace only or self-closing).
				top.text = ""
			}
			top.raw = string(normBytes[elemStart:curOff])
			if len(stack) == 0 {
				doc.root = top
			}
		}
	}
	if doc.root == nil || len(stack) != 0 {
		return nil, false
	}
	return doc, true
}

func xmlElemEqual(a, b *xmlElem) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.qname != b.qname || a.hasText != b.hasText || a.text != b.text || a.hasMixed != b.hasMixed {
		return false
	}
	if !stringSlicesEqual(a.comments, b.comments) || !stringSlicesEqual(a.trailingComments, b.trailingComments) {
		return false
	}
	if len(a.attrs) != len(b.attrs) {
		return false
	}
	for i := range a.attrs {
		if a.attrs[i] != b.attrs[i] {
			return false
		}
	}
	if len(a.children) != len(b.children) {
		return false
	}
	for i := range a.children {
		if !xmlElemEqual(a.children[i], b.children[i]) {
			return false
		}
	}
	return true
}

func xmlAttrLookup(attrs []xmlAttr, name string) (string, bool) {
	for _, a := range attrs {
		if a.qname == name {
			return a.value, true
		}
	}
	return "", false
}

func xmlChildText(e *xmlElem, childTag string) string {
	for _, c := range e.children {
		if c.qname == childTag && len(c.children) == 0 {
			return strings.TrimSpace(c.text)
		}
	}
	return ""
}

func xmlChildKey(e *xmlElem) string {
	// 1. Maven-style <dependency>, <plugin>, <extension>, <exclusion> keyed by groupId:artifactId.
	switch e.qname {
	case "dependency", "plugin", "extension", "exclusion":
		g := xmlChildText(e, "groupId")
		a := xmlChildText(e, "artifactId")
		if g != "" && a != "" {
			k := "maven:" + e.qname + ":" + g + ":" + a
			if cls := xmlChildText(e, "classifier"); cls != "" {
				k += ":" + cls
			}
			if typ := xmlChildText(e, "type"); typ != "" {
				k += ":" + typ
			}
			return k
		}
	}
	// 2. MSBuild / .csproj elements keyed by Include / Update / Remove attribute.
	switch e.qname {
	case "PackageReference", "ProjectReference", "Reference", "Compile", "Content", "None", "Folder", "EmbeddedResource":
		for _, attr := range []string{"Include", "Update", "Remove"} {
			if v, ok := xmlAttrLookup(e.attrs, attr); ok && v != "" {
				return "msbuild:" + e.qname + ":" + attr + "=" + v
			}
		}
	}
	// 3. Elements with unique id / name / key attributes.
	for _, attr := range []string{"id", "xml:id", "android:id", "name", "android:name", "key"} {
		if v, ok := xmlAttrLookup(e.attrs, attr); ok && v != "" {
			return "attr:" + e.qname + ":" + attr + "=" + v
		}
	}
	// 4. Unique tag name within parent (e.g., <head>, <body>, <dependencies>, <properties>).
	return "tag:" + e.qname
}

func xmlMergeAttrs(b, o, t []xmlAttr) ([]xmlAttr, bool) {
	bMap := make(map[string]string, len(b))
	for _, a := range b {
		bMap[a.qname] = a.value
	}
	oMap := make(map[string]string, len(o))
	for _, a := range o {
		oMap[a.qname] = a.value
	}
	tMap := make(map[string]string, len(t))
	for _, a := range t {
		tMap[a.qname] = a.value
	}

	var merged []xmlAttr
	handled := map[string]struct{}{}
	for _, ta := range t {
		k := ta.qname
		handled[k] = struct{}{}
		bv, inB := bMap[k]
		ov, inO := oMap[k]
		tv := ta.value
		switch {
		case inB && inO:
			mv, ok := mergeString3(bv, ov, tv)
			if !ok {
				return nil, false
			}
			merged = append(merged, xmlAttr{qname: k, value: mv})
		case inB && !inO:
			if bv != tv {
				return nil, false
			}
		case !inB && !inO:
			merged = append(merged, ta)
		case !inB && inO:
			if ov != tv {
				return nil, false
			}
			merged = append(merged, xmlAttr{qname: k, value: ov})
		}
	}
	for _, oa := range o {
		k := oa.qname
		if _, done := handled[k]; done {
			continue
		}
		bv, inB := bMap[k]
		if inB {
			if bv != oa.value {
				return nil, false
			}
			continue
		}
		merged = append(merged, oa)
	}
	return merged, true
}

func xmlMergeElement(b, o, t *xmlElem) (*xmlElem, bool) {
	if xmlElemEqual(o, t) {
		return o, true
	}
	if xmlElemEqual(b, o) {
		return t, true
	}
	if xmlElemEqual(b, t) {
		return o, true
	}
	if b.qname != o.qname || b.qname != t.qname {
		return nil, false
	}

	comments, ok := mergeStringSlice3(b.comments, o.comments, t.comments)
	if !ok {
		return nil, false
	}
	trailingComments, ok := mergeStringSlice3(b.trailingComments, o.trailingComments, t.trailingComments)
	if !ok {
		return nil, false
	}
	mergedAttrs, ok := xmlMergeAttrs(b.attrs, o.attrs, t.attrs)
	if !ok {
		return nil, false
	}

	// Reject mixed content (text + child elements) when both sides modified element.
	if b.hasMixed || o.hasMixed || t.hasMixed {
		return nil, false
	}

	// Text-only or empty element.
	if len(b.children) == 0 && len(o.children) == 0 && len(t.children) == 0 {
		mergedText, ok := mergeString3(b.text, o.text, t.text)
		if !ok {
			return nil, false
		}
		return &xmlElem{
			qname:            b.qname,
			attrs:            mergedAttrs,
			selfClosing:      mergedText == "" && (b.selfClosing || o.selfClosing || t.selfClosing) && len(trailingComments) == 0,
			text:             mergedText,
			hasText:          strings.TrimSpace(mergedText) != "",
			comments:         comments,
			trailingComments: trailingComments,
			indentUnit:       b.indentUnit,
		}, true
	}

	// Element-only container: reject if any side has non-whitespace text alongside children.
	if b.hasText || o.hasText || t.hasText {
		return nil, false
	}

	// Build key maps for children; fail safe on duplicate keys!
	buildMap := func(children []*xmlElem) (map[string]*xmlElem, []string, bool) {
		m := make(map[string]*xmlElem, len(children))
		keys := make([]string, 0, len(children))
		for _, c := range children {
			k := xmlChildKey(c)
			if _, dup := m[k]; dup {
				return nil, nil, false
			}
			m[k] = c
			keys = append(keys, k)
		}
		return m, keys, true
	}
	bMap, _, ok := buildMap(b.children)
	if !ok {
		return nil, false
	}
	oMap, oKeys, ok := buildMap(o.children)
	if !ok {
		return nil, false
	}
	tMap, tKeys, ok := buildMap(t.children)
	if !ok {
		return nil, false
	}

	var mergedChildren []*xmlElem
	handled := map[string]struct{}{}
	for _, k := range tKeys {
		handled[k] = struct{}{}
		tc := tMap[k]
		bc, inB := bMap[k]
		oc, inO := oMap[k]
		switch {
		case inB && inO:
			mc, ok := xmlMergeElement(bc, oc, tc)
			if !ok {
				return nil, false
			}
			mergedChildren = append(mergedChildren, mc)
		case inB && !inO:
			if !xmlElemEqual(bc, tc) {
				return nil, false
			}
		case !inB && !inO:
			mergedChildren = append(mergedChildren, tc)
		case !inB && inO:
			if !xmlElemEqual(oc, tc) {
				return nil, false
			}
			mergedChildren = append(mergedChildren, oc)
		}
	}
	for _, k := range oKeys {
		if _, done := handled[k]; done {
			continue
		}
		oc := oMap[k]
		bc, inB := bMap[k]
		if inB {
			if !xmlElemEqual(bc, oc) {
				return nil, false
			}
			continue
		}
		mergedChildren = append(mergedChildren, oc)
	}

	indent := b.indentUnit
	if indent == "" {
		indent = "  "
	}
	return &xmlElem{
		qname:            b.qname,
		attrs:            mergedAttrs,
		selfClosing:      len(mergedChildren) == 0 && len(trailingComments) == 0 && b.selfClosing,
		children:         mergedChildren,
		comments:         comments,
		trailingComments: trailingComments,
		indentUnit:       indent,
	}, true
}

func xmlEscapeAttrVal(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func xmlRenderElement(buf *bytes.Buffer, e *xmlElem, indent string, step string) {
	for _, c := range e.comments {
		buf.WriteString(indent)
		buf.WriteString(c)
		buf.WriteByte('\n')
	}
	// If element was untouched or came verbatim from one side, emit its raw text directly
	// (re-indenting the first line only if needed).
	if e.raw != "" {
		lines := strings.Split(e.raw, "\n")
		if len(lines) == 1 {
			buf.WriteString(indent)
			buf.WriteString(lines[0])
			return
		}
		// Compute base indent of closing line to re-indent cleanly if depth matches.
		lastLine := lines[len(lines)-1]
		origIndent := lastLine[:len(lastLine)-len(strings.TrimLeft(lastLine, " \t"))]
		for idx, ln := range lines {
			if idx > 0 {
				buf.WriteByte('\n')
			}
			if idx == 0 {
				buf.WriteString(indent)
				buf.WriteString(ln)
				continue
			}
			if origIndent != "" && strings.HasPrefix(ln, origIndent) {
				buf.WriteString(indent)
				buf.WriteString(ln[len(origIndent):])
			} else if strings.TrimSpace(ln) == "" {
				// Keep blank line empty.
			} else {
				buf.WriteString(indent)
				buf.WriteString(ln)
			}
		}
		return
	}

	buf.WriteString(indent)
	buf.WriteByte('<')
	buf.WriteString(e.qname)
	for _, a := range e.attrs {
		buf.WriteByte(' ')
		buf.WriteString(a.qname)
		buf.WriteString(`="`)
		buf.WriteString(xmlEscapeAttrVal(a.value))
		buf.WriteByte('"')
	}
	if e.selfClosing && len(e.children) == 0 && e.text == "" && len(e.trailingComments) == 0 {
		buf.WriteString("/>")
		return
	}
	buf.WriteByte('>')
	if len(e.children) == 0 && len(e.trailingComments) == 0 {
		_ = xml.EscapeText(buf, []byte(e.text))
		buf.WriteString("</")
		buf.WriteString(e.qname)
		buf.WriteByte('>')
		return
	}
	buf.WriteByte('\n')
	childIndent := indent + step
	for _, c := range e.children {
		xmlRenderElement(buf, c, childIndent, step)
		buf.WriteByte('\n')
	}
	for _, c := range e.trailingComments {
		buf.WriteString(childIndent)
		buf.WriteString(c)
		buf.WriteByte('\n')
	}
	buf.WriteString(indent)
	buf.WriteString("</")
	buf.WriteString(e.qname)
	buf.WriteByte('>')
}

func mergeXML(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseXMLDoc(base)
	if !ok {
		return nil, false
	}
	o, ok := parseXMLDoc(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseXMLDoc(theirs)
	if !ok {
		return nil, false
	}

	prolog, ok := mergeStringSlice3(b.prolog, o.prolog, t.prolog)
	if !ok {
		return nil, false
	}
	epilog, ok := mergeStringSlice3(b.epilog, o.epilog, t.epilog)
	if !ok {
		return nil, false
	}

	mergedRoot, ok := xmlMergeElement(b.root, o.root, t.root)
	if !ok {
		return nil, false
	}

	step := "  "
	if b.root.indentUnit != "" {
		step = b.root.indentUnit
	}

	var buf bytes.Buffer
	for _, p := range prolog {
		buf.WriteString(p)
		buf.WriteByte('\n')
	}
	xmlRenderElement(&buf, mergedRoot, "", step)
	buf.WriteByte('\n')
	for _, ep := range epilog {
		buf.WriteString(ep)
		buf.WriteByte('\n')
	}

	out := buf.Bytes()
	if !(b.trailingNewline || o.trailingNewline || t.trailingNewline) && len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	if !xmlValidateWellFormed(out) {
		return nil, false
	}
	return out, true
}

func validateXMLMerged(base, merged []byte) (string, bool) {
	if !xmlValidateWellFormed(base) {
		return "", true
	}
	if !xmlValidateWellFormed(merged) {
		return "xml: merged output is not well-formed XML", false
	}
	return "", true
}

// ===========================================================================
// 9. HTML (.html, .htm)
// ===========================================================================

var htmlVoidElements = map[string]bool{
	"area":   true,
	"base":   true,
	"br":     true,
	"col":    true,
	"embed":  true,
	"hr":     true,
	"img":    true,
	"input":  true,
	"link":   true,
	"meta":   true,
	"param":  true,
	"source": true,
	"track":  true,
	"wbr":    true,
}

type htmlAttr struct {
	name      string // original case
	lowerName string
	value     string
	hasVal    bool
	quote     byte // '"' or '\'' or 0
}

type htmlElem struct {
	tag              string // original case
	lowerTag         string
	attrs            []htmlAttr
	isVoid           bool
	selfClosing      bool
	text             string
	hasText          bool
	hasMixed         bool
	children         []*htmlElem
	comments         []string
	trailingComments []string
	raw              string
	indentUnit       string
}

type parsedHTMLDoc struct {
	prolog          []string // <!DOCTYPE ...> and leading comments
	epilog          []string
	roots           []*htmlElem
	idCounts        map[string]int
	trailingNewline bool
}

func htmlIsIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == ':'
}

func parseHTMLDoc(data []byte) (*parsedHTMLDoc, bool) {
	src, trailingNL, ok := buildNormalizeText(data)
	if !ok || strings.TrimSpace(src) == "" {
		return nil, false
	}
	doc := &parsedHTMLDoc{
		idCounts:        map[string]int{},
		trailingNewline: trailingNL,
	}

	var stack []*htmlElem
	var startOffs []int
	var pendingComments []string
	i := 0
	n := len(src)

	for i < n {
		if src[i] != '<' {
			start := i
			for i < n && src[i] != '<' {
				i++
			}
			txt := src[start:i]
			if len(stack) == 0 {
				if strings.TrimSpace(txt) != "" {
					// Bare non-whitespace text outside elements at root: fail safe.
					return nil, false
				}
				continue
			}
			top := stack[len(stack)-1]
			if strings.TrimSpace(txt) != "" {
				top.hasText = true
				top.text += txt
			} else if !top.hasText && len(top.children) == 0 {
				top.text += txt
			} else if nl := strings.LastIndexByte(txt, '\n'); nl >= 0 {
				ind := txt[nl+1:]
				if len(ind) > 0 && top.indentUnit == "" {
					top.indentUnit = ind
				}
			}
			continue
		}

		// Comment `<!-- ... -->`
		if strings.HasPrefix(src[i:], "<!--") {
			endIdx := strings.Index(src[i+4:], "-->")
			if endIdx < 0 {
				return nil, false
			}
			raw := src[i : i+4+endIdx+3]
			i = i + 4 + endIdx + 3
			if len(stack) == 0 && len(doc.roots) == 0 {
				doc.prolog = append(doc.prolog, raw)
			} else if len(stack) == 0 {
				doc.epilog = append(doc.epilog, raw)
			} else {
				pendingComments = append(pendingComments, raw)
			}
			continue
		}

		// Doctype `<!DOCTYPE ...>`
		if len(src[i:]) >= 9 && strings.EqualFold(src[i:i+9], "<!doctype") {
			closeIdx := strings.IndexByte(src[i:], '>')
			if closeIdx < 0 {
				return nil, false
			}
			raw := src[i : i+closeIdx+1]
			i = i + closeIdx + 1
			if len(stack) != 0 || len(doc.roots) > 0 {
				return nil, false
			}
			doc.prolog = append(doc.prolog, raw)
			continue
		}

		// Closing tag `</tag>`
		if i+1 < n && src[i+1] == '/' {
			j := i + 2
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n') {
				j++
			}
			nameStart := j
			for j < n && htmlIsIdentChar(src[j]) {
				j++
			}
			if j == nameStart {
				return nil, false
			}
			closeTag := strings.ToLower(src[nameStart:j])
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n') {
				j++
			}
			if j >= n || src[j] != '>' {
				return nil, false
			}
			j++ // consume '>'
			if len(stack) == 0 {
				return nil, false
			}
			top := stack[len(stack)-1]
			elemStart := startOffs[len(startOffs)-1]
			if top.lowerTag != closeTag {
				return nil, false
			}
			stack = stack[:len(stack)-1]
			startOffs = startOffs[:len(startOffs)-1]
			if len(pendingComments) > 0 {
				top.trailingComments = pendingComments
				pendingComments = nil
			}
			if len(top.children) > 0 && top.hasText {
				top.hasMixed = true
			}
			if len(top.children) > 0 {
				top.text = ""
			} else if !top.hasText {
				top.text = ""
			}
			top.raw = src[elemStart:j]
			if len(stack) == 0 {
				doc.roots = append(doc.roots, top)
			}
			i = j
			continue
		}

		// Opening tag `<tag ...>`
		tagStart := i
		j := i + 1
		if j >= n || !((src[j] >= 'a' && src[j] <= 'z') || (src[j] >= 'A' && src[j] <= 'Z')) {
			return nil, false
		}
		nameStart := j
		for j < n && htmlIsIdentChar(src[j]) {
			j++
		}
		tagName := src[nameStart:j]
		lowerTag := strings.ToLower(tagName)

		var attrs []htmlAttr
		seenAttr := map[string]struct{}{}
		selfClosing := false

		for {
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n') {
				j++
			}
			if j >= n {
				return nil, false
			}
			if src[j] == '>' {
				j++
				break
			}
			if src[j] == '/' {
				if j+1 < n && src[j+1] == '>' {
					selfClosing = true
					j += 2
					break
				}
				return nil, false
			}
			// Attribute name.
			aStart := j
			for j < n && src[j] != '=' && src[j] != '>' && src[j] != '/' && src[j] != ' ' && src[j] != '\t' && src[j] != '\n' && src[j] != '<' && src[j] != '"' && src[j] != '\'' {
				j++
			}
			if j == aStart {
				return nil, false
			}
			aName := src[aStart:j]
			aLower := strings.ToLower(aName)
			if _, dup := seenAttr[aLower]; dup {
				return nil, false
			}
			seenAttr[aLower] = struct{}{}

			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n') {
				j++
			}
			if j < n && src[j] == '=' {
				j++
				for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n') {
					j++
				}
				if j >= n {
					return nil, false
				}
				if src[j] == '"' || src[j] == '\'' {
					q := src[j]
					j++
					vStart := j
					for j < n && src[j] != q {
						j++
					}
					if j >= n {
						return nil, false
					}
					val := src[vStart:j]
					j++
					attrs = append(attrs, htmlAttr{name: aName, lowerName: aLower, value: val, hasVal: true, quote: q})
				} else {
					vStart := j
					for j < n && src[j] != ' ' && src[j] != '\t' && src[j] != '\n' && src[j] != '>' {
						j++
					}
					val := src[vStart:j]
					attrs = append(attrs, htmlAttr{name: aName, lowerName: aLower, value: val, hasVal: true, quote: 0})
				}
			} else {
				attrs = append(attrs, htmlAttr{name: aName, lowerName: aLower, hasVal: false})
			}
		}

		for _, a := range attrs {
			if a.lowerName == "id" && a.hasVal && a.value != "" {
				doc.idCounts[a.value]++
			}
		}

		isVoid := htmlVoidElements[lowerTag]
		elem := &htmlElem{
			tag:         tagName,
			lowerTag:    lowerTag,
			attrs:       attrs,
			isVoid:      isVoid,
			selfClosing: selfClosing,
			comments:    pendingComments,
		}
		pendingComments = nil

		if len(stack) > 0 {
			parent := stack[len(stack)-1]
			if parent.hasText {
				parent.hasMixed = true
			}
			// Detect indentation of child.
			if tagStart > 0 {
				lineStart := strings.LastIndexByte(src[:tagStart], '\n') + 1
				prefix := src[lineStart:tagStart]
				if strings.TrimSpace(prefix) == "" && len(prefix) > 0 && parent.indentUnit == "" {
					parent.indentUnit = prefix
				}
			}
			parent.children = append(parent.children, elem)
		}

		if isVoid || selfClosing {
			elem.raw = src[tagStart:j]
			if len(stack) == 0 {
				doc.roots = append(doc.roots, elem)
			}
			i = j
			continue
		}

		// Raw-text elements (<script>, <style>): scan until matching closing tag.
		if lowerTag == "script" || lowerTag == "style" {
			bodyStart := j
			closePattern := "</" + lowerTag
			foundClose := -1
			closeEnd := -1
			k := j
			for k < n {
				idx := strings.Index(strings.ToLower(src[k:]), closePattern)
				if idx < 0 {
					return nil, false
				}
				pos := k + idx
				after := pos + len(closePattern)
				for after < n && (src[after] == ' ' || src[after] == '\t' || src[after] == '\n') {
					after++
				}
				if after < n && src[after] == '>' {
					foundClose = pos
					closeEnd = after + 1
					break
				}
				k = pos + 2
			}
			if foundClose < 0 {
				return nil, false
			}
			elem.text = src[bodyStart:foundClose]
			elem.hasText = strings.TrimSpace(elem.text) != ""
			elem.raw = src[tagStart:closeEnd]
			if len(stack) == 0 {
				doc.roots = append(doc.roots, elem)
			}
			i = closeEnd
			continue
		}

		stack = append(stack, elem)
		startOffs = append(startOffs, tagStart)
		i = j
	}

	if len(stack) != 0 || len(doc.roots) == 0 {
		return nil, false
	}
	return doc, true
}

func htmlAttrLookup(attrs []htmlAttr, lowerName string) (string, bool) {
	for _, a := range attrs {
		if a.lowerName == lowerName && a.hasVal {
			return a.value, true
		}
	}
	return "", false
}

func htmlElemEqual(a, b *htmlElem) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.lowerTag != b.lowerTag || a.isVoid != b.isVoid || a.hasText != b.hasText || a.text != b.text || a.hasMixed != b.hasMixed {
		return false
	}
	if !stringSlicesEqual(a.comments, b.comments) || !stringSlicesEqual(a.trailingComments, b.trailingComments) {
		return false
	}
	if len(a.attrs) != len(b.attrs) {
		return false
	}
	for i := range a.attrs {
		if a.attrs[i].lowerName != b.attrs[i].lowerName || a.attrs[i].hasVal != b.attrs[i].hasVal || a.attrs[i].value != b.attrs[i].value {
			return false
		}
	}
	if len(a.children) != len(b.children) {
		return false
	}
	for i := range a.children {
		if !htmlElemEqual(a.children[i], b.children[i]) {
			return false
		}
	}
	return true
}

func htmlChildKey(parentLowerTag string, e *htmlElem) (string, bool) {
	if parentLowerTag == "head" {
		switch e.lowerTag {
		case "title", "base":
			return "head:" + e.lowerTag, true
		case "meta":
			if v, ok := htmlAttrLookup(e.attrs, "id"); ok && v != "" {
				return "meta:id:" + v, true
			}
			if _, ok := htmlAttrLookup(e.attrs, "charset"); ok {
				return "meta:charset", true
			}
			if v, ok := htmlAttrLookup(e.attrs, "name"); ok && v != "" {
				return "meta:name:" + strings.ToLower(v), true
			}
			if v, ok := htmlAttrLookup(e.attrs, "property"); ok && v != "" {
				return "meta:property:" + strings.ToLower(v), true
			}
			if v, ok := htmlAttrLookup(e.attrs, "http-equiv"); ok && v != "" {
				return "meta:http-equiv:" + strings.ToLower(v), true
			}
			return "", false
		case "link":
			if v, ok := htmlAttrLookup(e.attrs, "id"); ok && v != "" {
				return "link:id:" + v, true
			}
			rel, hasRel := htmlAttrLookup(e.attrs, "rel")
			href, hasHref := htmlAttrLookup(e.attrs, "href")
			if hasRel {
				lowRel := strings.ToLower(strings.TrimSpace(rel))
				switch lowRel {
				case "canonical", "manifest", "icon", "shortcut icon":
					return "link:rel:" + lowRel, true
				}
				if hasHref && href != "" {
					return "link:" + lowRel + ":" + href, true
				}
			}
			return "", false
		case "script":
			if v, ok := htmlAttrLookup(e.attrs, "id"); ok && v != "" {
				return "script:id:" + v, true
			}
			if v, ok := htmlAttrLookup(e.attrs, "src"); ok && v != "" {
				return "script:src:" + v, true
			}
			return "script:inline:" + strings.TrimSpace(e.text), true
		case "style":
			if v, ok := htmlAttrLookup(e.attrs, "id"); ok && v != "" {
				return "style:id:" + v, true
			}
			return "head:style", true
		}
	}

	if v, ok := htmlAttrLookup(e.attrs, "id"); ok && v != "" {
		return "id:" + v, true
	}
	// Unique tag name within parent (e.g. <head>, <body>, <header>, <main>, <footer>).
	// Duplicate sibling tags without `id` will collide and fail safe!
	return "tag:" + e.lowerTag, true
}

func htmlMergeAttrs(b, o, t []htmlAttr) ([]htmlAttr, bool) {
	bMap := make(map[string]htmlAttr, len(b))
	for _, a := range b {
		bMap[a.lowerName] = a
	}
	oMap := make(map[string]htmlAttr, len(o))
	for _, a := range o {
		oMap[a.lowerName] = a
	}
	tMap := make(map[string]htmlAttr, len(t))
	for _, a := range t {
		tMap[a.lowerName] = a
	}
	attrEq := func(a, b htmlAttr) bool {
		return a.lowerName == b.lowerName && a.hasVal == b.hasVal && a.value == b.value
	}

	var merged []htmlAttr
	handled := map[string]struct{}{}
	for _, ta := range t {
		k := ta.lowerName
		handled[k] = struct{}{}
		ba, inB := bMap[k]
		oa, inO := oMap[k]
		switch {
		case inB && inO:
			switch {
			case attrEq(oa, ta):
				merged = append(merged, oa)
			case attrEq(ba, oa):
				merged = append(merged, ta)
			case attrEq(ba, ta):
				merged = append(merged, oa)
			default:
				return nil, false
			}
		case inB && !inO:
			if !attrEq(ba, ta) {
				return nil, false
			}
		case !inB && !inO:
			merged = append(merged, ta)
		case !inB && inO:
			if !attrEq(oa, ta) {
				return nil, false
			}
			merged = append(merged, oa)
		}
	}
	for _, oa := range o {
		k := oa.lowerName
		if _, done := handled[k]; done {
			continue
		}
		ba, inB := bMap[k]
		if inB {
			if !attrEq(ba, oa) {
				return nil, false
			}
			continue
		}
		merged = append(merged, oa)
	}
	return merged, true
}

func htmlMergeElement(b, o, t *htmlElem) (*htmlElem, bool) {
	if htmlElemEqual(o, t) {
		return o, true
	}
	if htmlElemEqual(b, o) {
		return t, true
	}
	if htmlElemEqual(b, t) {
		return o, true
	}
	if b.lowerTag != o.lowerTag || b.lowerTag != t.lowerTag {
		return nil, false
	}

	comments, ok := mergeStringSlice3(b.comments, o.comments, t.comments)
	if !ok {
		return nil, false
	}
	trailingComments, ok := mergeStringSlice3(b.trailingComments, o.trailingComments, t.trailingComments)
	if !ok {
		return nil, false
	}
	mergedAttrs, ok := htmlMergeAttrs(b.attrs, o.attrs, t.attrs)
	if !ok {
		return nil, false
	}

	if b.isVoid {
		return &htmlElem{
			tag:         b.tag,
			lowerTag:    b.lowerTag,
			attrs:       mergedAttrs,
			isVoid:      true,
			selfClosing: b.selfClosing || o.selfClosing || t.selfClosing,
			comments:    comments,
		}, true
	}

	if b.hasMixed || o.hasMixed || t.hasMixed {
		return nil, false
	}

	if len(b.children) == 0 && len(o.children) == 0 && len(t.children) == 0 {
		mergedText, ok := mergeString3(b.text, o.text, t.text)
		if !ok {
			return nil, false
		}
		return &htmlElem{
			tag:              b.tag,
			lowerTag:         b.lowerTag,
			attrs:            mergedAttrs,
			text:             mergedText,
			hasText:          strings.TrimSpace(mergedText) != "",
			comments:         comments,
			trailingComments: trailingComments,
			indentUnit:       b.indentUnit,
		}, true
	}

	if b.hasText || o.hasText || t.hasText {
		return nil, false
	}

	buildMap := func(children []*htmlElem) (map[string]*htmlElem, []string, bool) {
		m := make(map[string]*htmlElem, len(children))
		keys := make([]string, 0, len(children))
		for _, c := range children {
			k, ok := htmlChildKey(b.lowerTag, c)
			if !ok {
				return nil, nil, false
			}
			if _, dup := m[k]; dup {
				return nil, nil, false
			}
			m[k] = c
			keys = append(keys, k)
		}
		return m, keys, true
	}
	bMap, _, ok := buildMap(b.children)
	if !ok {
		return nil, false
	}
	oMap, oKeys, ok := buildMap(o.children)
	if !ok {
		return nil, false
	}
	tMap, tKeys, ok := buildMap(t.children)
	if !ok {
		return nil, false
	}

	var mergedChildren []*htmlElem
	handled := map[string]struct{}{}
	for _, k := range tKeys {
		handled[k] = struct{}{}
		tc := tMap[k]
		bc, inB := bMap[k]
		oc, inO := oMap[k]
		switch {
		case inB && inO:
			mc, ok := htmlMergeElement(bc, oc, tc)
			if !ok {
				return nil, false
			}
			mergedChildren = append(mergedChildren, mc)
		case inB && !inO:
			if !htmlElemEqual(bc, tc) {
				return nil, false
			}
		case !inB && !inO:
			mergedChildren = append(mergedChildren, tc)
		case !inB && inO:
			if !htmlElemEqual(oc, tc) {
				return nil, false
			}
			mergedChildren = append(mergedChildren, oc)
		}
	}
	for _, k := range oKeys {
		if _, done := handled[k]; done {
			continue
		}
		oc := oMap[k]
		bc, inB := bMap[k]
		if inB {
			if !htmlElemEqual(bc, oc) {
				return nil, false
			}
			continue
		}
		mergedChildren = append(mergedChildren, oc)
	}

	return &htmlElem{
		tag:              b.tag,
		lowerTag:         b.lowerTag,
		attrs:            mergedAttrs,
		children:         mergedChildren,
		comments:         comments,
		trailingComments: trailingComments,
		indentUnit:       b.indentUnit,
	}, true
}

func htmlRenderElement(buf *bytes.Buffer, e *htmlElem, indent string, step string) {
	for _, c := range e.comments {
		buf.WriteString(indent)
		buf.WriteString(c)
		buf.WriteByte('\n')
	}
	if e.raw != "" {
		lines := strings.Split(e.raw, "\n")
		if len(lines) == 1 {
			buf.WriteString(indent)
			buf.WriteString(lines[0])
			return
		}
		lastLine := lines[len(lines)-1]
		origIndent := lastLine[:len(lastLine)-len(strings.TrimLeft(lastLine, " \t"))]
		for idx, ln := range lines {
			if idx > 0 {
				buf.WriteByte('\n')
			}
			if idx == 0 {
				buf.WriteString(indent)
				buf.WriteString(ln)
				continue
			}
			if origIndent != "" && strings.HasPrefix(ln, origIndent) {
				buf.WriteString(indent)
				buf.WriteString(ln[len(origIndent):])
			} else if strings.TrimSpace(ln) == "" {
				// Leave blank line empty.
			} else {
				buf.WriteString(indent)
				buf.WriteString(ln)
			}
		}
		return
	}

	buf.WriteString(indent)
	buf.WriteByte('<')
	buf.WriteString(e.tag)
	for _, a := range e.attrs {
		buf.WriteByte(' ')
		buf.WriteString(a.name)
		if a.hasVal {
			buf.WriteByte('=')
			q := a.quote
			if q == 0 {
				q = '"'
			}
			buf.WriteByte(q)
			buf.WriteString(a.value)
			buf.WriteByte(q)
		}
	}
	if e.isVoid {
		if e.selfClosing {
			buf.WriteString(" />")
		} else {
			buf.WriteByte('>')
		}
		return
	}
	buf.WriteByte('>')
	if len(e.children) == 0 && len(e.trailingComments) == 0 {
		buf.WriteString(e.text)
		buf.WriteString("</")
		buf.WriteString(e.tag)
		buf.WriteByte('>')
		return
	}
	buf.WriteByte('\n')
	childIndent := indent + step
	for _, c := range e.children {
		htmlRenderElement(buf, c, childIndent, step)
		buf.WriteByte('\n')
	}
	for _, c := range e.trailingComments {
		buf.WriteString(childIndent)
		buf.WriteString(c)
		buf.WriteByte('\n')
	}
	buf.WriteString(indent)
	buf.WriteString("</")
	buf.WriteString(e.tag)
	buf.WriteByte('>')
}

func mergeHTML(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseHTMLDoc(base)
	if !ok {
		return nil, false
	}
	o, ok := parseHTMLDoc(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseHTMLDoc(theirs)
	if !ok {
		return nil, false
	}
	if len(b.roots) != 1 || len(o.roots) != 1 || len(t.roots) != 1 {
		return nil, false
	}

	prolog, ok := mergeStringSlice3(b.prolog, o.prolog, t.prolog)
	if !ok {
		return nil, false
	}
	epilog, ok := mergeStringSlice3(b.epilog, o.epilog, t.epilog)
	if !ok {
		return nil, false
	}

	mergedRoot, ok := htmlMergeElement(b.roots[0], o.roots[0], t.roots[0])
	if !ok {
		return nil, false
	}

	step := "  "
	if b.roots[0].indentUnit != "" {
		step = b.roots[0].indentUnit
	}

	var buf bytes.Buffer
	for _, p := range prolog {
		buf.WriteString(p)
		buf.WriteByte('\n')
	}
	htmlRenderElement(&buf, mergedRoot, "", step)
	buf.WriteByte('\n')
	for _, ep := range epilog {
		buf.WriteString(ep)
		buf.WriteByte('\n')
	}

	out := buf.Bytes()
	if !(b.trailingNewline || o.trailingNewline || t.trailingNewline) && len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	mDoc, ok := parseHTMLDoc(out)
	if !ok {
		return nil, false
	}
	// Ensure no newly introduced duplicate id attributes across the entire document.
	if _, found := findNewDuplicate(b.idCounts, mDoc.idCounts); found {
		return nil, false
	}
	return out, true
}

func validateHTMLMerged(base, ours, theirs, merged []byte) (string, bool) {
	bDoc, bOK := parseHTMLDoc(base)
	if !bOK {
		return "", true
	}
	mDoc, mOK := parseHTMLDoc(merged)
	if !mOK {
		_, oOK := parseHTMLDoc(ours)
		_, tOK := parseHTMLDoc(theirs)
		if oOK && tOK {
			return "html: merged output has malformed or unbalanced tags", false
		}
		return "", true
	}
	if dup, found := findNewDuplicate(bDoc.idCounts, mDoc.idCounts); found {
		return fmt.Sprintf("html: duplicate element id %q", dup), false
	}
	return "", true
}

// ===========================================================================
// 10. Markdown (.md)
// ===========================================================================

type mdSection struct {
	level      int // 0 for virtual root, 1..6 for ATX headings
	key        string
	rawHeading string
	intro      string // body lines directly under this heading before first child heading
	children   []*mdSection
	raw        string // full verbatim text of this section (heading + intro + children)
}

type parsedMarkdown struct {
	hasFrontmatter  bool
	fmOpenDelim     string
	fmCloseDelim    string
	fmBody          string
	root            *mdSection
	unclosedFence   bool
	trailingNewline bool
}

func mdExtractFrontmatter(src string) (hasFM bool, openDelim, body, closeDelim, rest string, ok bool) {
	lines := strings.Split(src, "\n")
	if len(lines) < 2 {
		return false, "", "", "", src, true
	}
	firstTrim := strings.TrimRight(lines[0], " \t")
	if firstTrim != "---" {
		return false, "", "", "", src, true
	}
	for i := 1; i < len(lines); i++ {
		t := strings.TrimRight(lines[i], " \t")
		if t == "---" || t == "..." {
			fmBody := strings.Join(lines[1:i], "\n")
			if i > 1 {
				fmBody += "\n"
			}
			rest = strings.Join(lines[i+1:], "\n")
			return true, lines[0], fmBody, lines[i], rest, true
		}
	}
	// Unclosed frontmatter delimiter: treat as normal markdown (e.g. thematic break `---`).
	return false, "", "", "", src, true
}

func mdCheckFenceLine(line string) (fenceChar byte, fenceLen int, info string, isOpen bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, "", false
	}
	ch := line[i]
	start := i
	for i < len(line) && line[i] == ch {
		i++
	}
	fLen := i - start
	if fLen < 3 {
		return 0, 0, "", false
	}
	info = line[i:]
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, fLen, info, true
}

func mdIsClosingFence(line string, fenceChar byte, minLen int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || line[i] != fenceChar {
		return false
	}
	start := i
	for i < len(line) && line[i] == fenceChar {
		i++
	}
	if i-start < minLen {
		return false
	}
	return strings.TrimSpace(line[i:]) == ""
}

func mdParseATXHeading(line string) (level int, normTitle string, ok bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || line[i] != '#' {
		return 0, "", false
	}
	start := i
	for i < len(line) && line[i] == '#' {
		i++
	}
	level = i - start
	if level < 1 || level > 6 {
		return 0, "", false
	}
	if i < len(line) && line[i] != ' ' && line[i] != '\t' {
		return 0, "", false
	}
	title := strings.TrimSpace(line[i:])
	// Strip optional CommonMark closing `#` sequence preceded by space/tab.
	trimmedRight := strings.TrimRight(title, "#")
	if len(trimmedRight) < len(title) {
		if trimmedRight == "" || trimmedRight[len(trimmedRight)-1] == ' ' || trimmedRight[len(trimmedRight)-1] == '\t' {
			title = strings.TrimSpace(trimmedRight)
		}
	}
	return level, title, true
}

func parseMarkdownDoc(data []byte) (*parsedMarkdown, bool) {
	src, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	hasFM, fmOpen, fmBody, fmClose, body, ok := mdExtractFrontmatter(src)
	if !ok {
		return nil, false
	}

	bodyTrailingNL := strings.HasSuffix(body, "\n")
	lines := buildSplitLines(body, bodyTrailingNL)

	root := &mdSection{level: 0}
	stack := []*mdSection{root}
	var curLines []string

	flushIntro := func(sec *mdSection) {
		if len(curLines) == 0 {
			return
		}
		sec.intro += strings.Join(curLines, "\n") + "\n"
		curLines = nil
	}

	inFence := false
	var fenceChar byte
	fenceLen := 0

	for _, line := range lines {
		if inFence {
			curLines = append(curLines, line)
			if mdIsClosingFence(line, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if fc, fl, _, isOpen := mdCheckFenceLine(line); isOpen {
			inFence = true
			fenceChar = fc
			fenceLen = fl
			curLines = append(curLines, line)
			continue
		}
		if level, title, isHeading := mdParseATXHeading(line); isHeading {
			flushIntro(stack[len(stack)-1])
			for len(stack) > 1 && stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			sec := &mdSection{
				level:      level,
				key:        fmt.Sprintf("h%d:%s", level, title),
				rawHeading: line,
			}
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, sec)
			stack = append(stack, sec)
			continue
		}
		curLines = append(curLines, line)
	}
	flushIntro(stack[len(stack)-1])

	// Populate verbatim `raw` for each section bottom-up.
	var buildRaw func(s *mdSection) string
	buildRaw = func(s *mdSection) string {
		var sb strings.Builder
		if s.level > 0 {
			sb.WriteString(s.rawHeading)
			sb.WriteByte('\n')
		}
		sb.WriteString(s.intro)
		for _, c := range s.children {
			sb.WriteString(buildRaw(c))
		}
		s.raw = sb.String()
		return s.raw
	}
	buildRaw(root)

	return &parsedMarkdown{
		hasFrontmatter:  hasFM,
		fmOpenDelim:     fmOpen,
		fmCloseDelim:    fmClose,
		fmBody:          fmBody,
		root:            root,
		unclosedFence:   inFence,
		trailingNewline: trailingNL || len(lines) == 0,
	}, true
}

func mdIntroHasFence(intro string) bool {
	for _, ln := range strings.Split(intro, "\n") {
		if _, _, _, isOpen := mdCheckFenceLine(ln); isOpen {
			return true
		}
	}
	return false
}

func mdSplitTrailingBlanks(s string) (body string, trailing string) {
	trimmed := strings.TrimRight(s, "\n")
	if trimmed == "" {
		return "", s
	}
	if len(trimmed) < len(s) {
		return trimmed + "\n", s[len(trimmed)+1:]
	}
	return s, ""
}

func mdMergeIntro(bIntro, oIntro, tIntro string) (string, bool) {
	if oIntro == tIntro {
		return oIntro, true
	}
	if bIntro == oIntro {
		return tIntro, true
	}
	if bIntro == tIntro {
		return oIntro, true
	}

	bBody, bTrail := mdSplitTrailingBlanks(bIntro)
	oBody, oTrail := mdSplitTrailingBlanks(oIntro)
	tBody, tTrail := mdSplitTrailingBlanks(tIntro)

	var mergedTrail string
	switch {
	case oTrail == tTrail:
		mergedTrail = oTrail
	case bTrail == oTrail:
		mergedTrail = tTrail
	case bTrail == tTrail:
		mergedTrail = oTrail
	default:
		if len(oTrail) >= len(tTrail) {
			mergedTrail = oTrail
		} else {
			mergedTrail = tTrail
		}
	}

	switch {
	case oBody == tBody:
		return oBody + mergedTrail, true
	case bBody == oBody:
		return tBody + mergedTrail, true
	case bBody == tBody:
		return oBody + mergedTrail, true
	}

	// If either side edited a fenced code block inside this section intro, fail safe.
	if mdIntroHasFence(bBody) || mdIntroHasFence(oBody) || mdIntroHasFence(tBody) {
		return "", false
	}
	// Allow strictly non-overlapping line edits within a long section intro;
	// overlapping edits fall back safely to line conflict.
	merged, hunks := diffutil.Merge3WithHunks([]byte(bBody), []byte(oBody), []byte(tBody), "ours", "theirs")
	if len(hunks) > 0 {
		return "", false
	}
	return string(merged) + mergedTrail, true
}

func mdEnsureSectionSpacing(prev, next *mdSection) {
	// If a newly appended section immediately follows a section whose tail does not
	// end with a blank line, insert a blank line so headings stay cleanly separated.
	if prev == nil || next == nil {
		return
	}
	tail := prev
	for len(tail.children) > 0 {
		tail = tail.children[len(tail.children)-1]
	}
	if tail.intro == "" {
		tail.intro = "\n"
		return
	}
	if !strings.HasSuffix(tail.intro, "\n\n") {
		if strings.HasSuffix(tail.intro, "\n") {
			tail.intro += "\n"
		} else {
			tail.intro += "\n\n"
		}
	}
}

func mdCloneSection(s *mdSection) *mdSection {
	if s == nil {
		return nil
	}
	cp := &mdSection{
		level:      s.level,
		key:        s.key,
		rawHeading: s.rawHeading,
		intro:      s.intro,
		raw:        s.raw,
	}
	if len(s.children) > 0 {
		cp.children = make([]*mdSection, len(s.children))
		for i, c := range s.children {
			cp.children[i] = mdCloneSection(c)
		}
	}
	return cp
}

func mdRawContentEqual(a, b string) bool {
	return strings.TrimRight(a, "\n") == strings.TrimRight(b, "\n")
}

func mdMergeSection(b, o, t *mdSection) (*mdSection, bool) {
	if o.raw == t.raw {
		return mdCloneSection(o), true
	}
	if b.raw == o.raw {
		return mdCloneSection(t), true
	}
	if b.raw == t.raw {
		return mdCloneSection(o), true
	}
	if b.level != o.level || b.level != t.level {
		return nil, false
	}

	rawHeading, ok := mergeString3(b.rawHeading, o.rawHeading, t.rawHeading)
	if !ok {
		return nil, false
	}
	intro, ok := mdMergeIntro(b.intro, o.intro, t.intro)
	if !ok {
		return nil, false
	}

	buildMap := func(children []*mdSection) (map[string]*mdSection, []string, bool) {
		m := make(map[string]*mdSection, len(children))
		keys := make([]string, 0, len(children))
		for _, c := range children {
			if _, dup := m[c.key]; dup {
				return nil, nil, false
			}
			m[c.key] = c
			keys = append(keys, c.key)
		}
		return m, keys, true
	}

	bMap, _, ok := buildMap(b.children)
	if !ok {
		return nil, false
	}
	oMap, oKeys, ok := buildMap(o.children)
	if !ok {
		return nil, false
	}
	tMap, tKeys, ok := buildMap(t.children)
	if !ok {
		return nil, false
	}

	var mergedChildren []*mdSection
	handled := map[string]struct{}{}
	for _, k := range tKeys {
		handled[k] = struct{}{}
		tc := tMap[k]
		bc, inB := bMap[k]
		oc, inO := oMap[k]
		switch {
		case inB && inO:
			mc, ok := mdMergeSection(bc, oc, tc)
			if !ok {
				return nil, false
			}
			mergedChildren = append(mergedChildren, mc)
		case inB && !inO:
			if !mdRawContentEqual(bc.raw, tc.raw) {
				return nil, false
			}
		case !inB && !inO:
			mergedChildren = append(mergedChildren, mdCloneSection(tc))
		case !inB && inO:
			if !mdRawContentEqual(oc.raw, tc.raw) {
				return nil, false
			}
			mergedChildren = append(mergedChildren, mdCloneSection(oc))
		}
	}

	for _, k := range oKeys {
		if _, done := handled[k]; done {
			continue
		}
		oc := oMap[k]
		bc, inB := bMap[k]
		if inB {
			if !mdRawContentEqual(bc.raw, oc.raw) {
				return nil, false
			}
			continue
		}
		if len(mergedChildren) > 0 {
			mdEnsureSectionSpacing(mergedChildren[len(mergedChildren)-1], oc)
		}
		mergedChildren = append(mergedChildren, mdCloneSection(oc))
	}

	return &mdSection{
		level:      b.level,
		key:        b.key,
		rawHeading: rawHeading,
		intro:      intro,
		children:   mergedChildren,
	}, true
}

func mdRenderSection(buf *bytes.Buffer, s *mdSection) {
	if s.level > 0 {
		buf.WriteString(s.rawHeading)
		buf.WriteByte('\n')
	}
	buf.WriteString(s.intro)
	for _, c := range s.children {
		mdRenderSection(buf, c)
	}
}

func mergeMarkdown(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseMarkdownDoc(base)
	if !ok || b.unclosedFence {
		return nil, false
	}
	o, ok := parseMarkdownDoc(ours)
	if !ok || o.unclosedFence {
		return nil, false
	}
	t, ok := parseMarkdownDoc(theirs)
	if !ok || t.unclosedFence {
		return nil, false
	}

	// Merge YAML frontmatter if present.
	var hasFM bool
	var fmOpen, fmClose, fmBody string
	switch {
	case !b.hasFrontmatter && !o.hasFrontmatter && !t.hasFrontmatter:
		hasFM = false
	case o.hasFrontmatter == t.hasFrontmatter && o.fmBody == t.fmBody && o.fmOpenDelim == t.fmOpenDelim && o.fmCloseDelim == t.fmCloseDelim:
		hasFM, fmOpen, fmBody, fmClose = o.hasFrontmatter, o.fmOpenDelim, o.fmBody, o.fmCloseDelim
	case b.hasFrontmatter == o.hasFrontmatter && b.fmBody == o.fmBody && b.fmOpenDelim == o.fmOpenDelim && b.fmCloseDelim == o.fmCloseDelim:
		hasFM, fmOpen, fmBody, fmClose = t.hasFrontmatter, t.fmOpenDelim, t.fmBody, t.fmCloseDelim
	case b.hasFrontmatter == t.hasFrontmatter && b.fmBody == t.fmBody && b.fmOpenDelim == t.fmOpenDelim && b.fmCloseDelim == t.fmCloseDelim:
		hasFM, fmOpen, fmBody, fmClose = o.hasFrontmatter, o.fmOpenDelim, o.fmBody, o.fmCloseDelim
	case b.hasFrontmatter && o.hasFrontmatter && t.hasFrontmatter:
		mergedFM, ok := mergeYAML([]byte(b.fmBody), []byte(o.fmBody), []byte(t.fmBody))
		if !ok {
			return nil, false
		}
		hasFM = true
		fmOpen = b.fmOpenDelim
		fmClose = b.fmCloseDelim
		fmBody = string(mergedFM)
		if fmBody != "" && !strings.HasSuffix(fmBody, "\n") {
			fmBody += "\n"
		}
	default:
		// One side added/deleted frontmatter while the other changed it.
		return nil, false
	}

	mergedRoot, ok := mdMergeSection(b.root, o.root, t.root)
	if !ok {
		return nil, false
	}

	var buf bytes.Buffer
	if hasFM {
		buf.WriteString(fmOpen)
		buf.WriteByte('\n')
		buf.WriteString(fmBody)
		buf.WriteString(fmClose)
		buf.WriteByte('\n')
	}
	mdRenderSection(&buf, mergedRoot)

	out := buf.Bytes()
	if !(b.trailingNewline || o.trailingNewline || t.trailingNewline) && len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	mDoc, ok := parseMarkdownDoc(out)
	if !ok || mDoc.unclosedFence {
		return nil, false
	}
	if mDoc.hasFrontmatter {
		if _, valid := validateYAMLDocs([]byte(mDoc.fmBody)); !valid {
			return nil, false
		}
	}
	return out, true
}

func validateMarkdownMerged(base, merged []byte) (string, bool) {
	bDoc, bOK := parseMarkdownDoc(base)
	if !bOK {
		return "", true
	}
	mDoc, mOK := parseMarkdownDoc(merged)
	if !mOK {
		return "markdown: merged output is not valid UTF-8 text", false
	}
	if !bDoc.unclosedFence && mDoc.unclosedFence {
		return "markdown: merged output has unclosed fenced code block", false
	}
	if bDoc.hasFrontmatter && mDoc.hasFrontmatter {
		if _, bFMValid := validateYAMLDocs([]byte(bDoc.fmBody)); bFMValid {
			if reason, mFMValid := validateYAMLDocs([]byte(mDoc.fmBody)); !mFMValid {
				return "markdown frontmatter: " + reason, false
			}
		}
	}
	return "", true
}

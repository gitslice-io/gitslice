package merge

import (
	"bytes"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// TOML v1.0 pure-Go parser and section/key-level 3-way structural auto-merge
// ---------------------------------------------------------------------------

type tomlValKind int

const (
	tomlString tomlValKind = iota
	tomlBool
	tomlInt
	tomlFloat
	tomlDateTime
	tomlArray
	tomlInlineTable
)

type tomlValue struct {
	kind    tomlValKind
	raw     string
	strVal  string      // decoded value for strings
	entries []tomlEntry // populated for tomlInlineTable
}

type tomlEntry struct {
	keyPath       []string // decoded key segments relative to enclosing table/inline-table
	rawKey        string   // exact key text as written (e.g. `a.b` or `"foo.bar"`)
	canonKey      string   // canonical key identifier
	val           *tomlValue
	headComments  []string
	inlineComment string
}

type tomlSectionKind int

const (
	tomlSecRoot tomlSectionKind = iota
	tomlSecTable
	tomlSecArrayTable
)

type tomlSection struct {
	kind                tomlSectionKind
	path                []string
	rawHeader           string // e.g. `[dependencies]` or `[[bin]]`
	canonPath           string
	headerComments      []string
	headerInlineComment string
	entries             []tomlEntry
	rawBlock            string // verbatim block text (including header comments) when untouched/single-side
	startOff            int
	hasFloating         bool
}

type tomlUnit struct {
	key      string // "" for root, "table:<canon>", "aot:<canon>"
	isAOT    bool
	sections []*tomlSection // 1 for root/table, >=1 for array-of-tables (including its child subtables)
}

type parsedTOML struct {
	leadingComments  []string
	trailingComments []string
	units            []*tomlUnit
	hasFloatingTop   bool
	hasInterleaved   bool
	trailingNewline  bool
}

func mergeTOML(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseTOML(base)
	if !ok {
		return nil, false
	}
	o, ok := parseTOML(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseTOML(theirs)
	if !ok {
		return nil, false
	}
	if b.hasInterleaved || o.hasInterleaved || t.hasInterleaved {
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

	mergedUnits, ok := mergeTOMLUnits(b.units, o.units, t.units)
	if !ok {
		return nil, false
	}

	out := renderTOML(&parsedTOML{
		leadingComments:  leading,
		trailingComments: trailing,
		units:            mergedUnits,
		trailingNewline:  b.trailingNewline || o.trailingNewline || t.trailingNewline,
	})

	// Self-verify merged TOML parses cleanly and passes full TOML 1.0 semantic validation.
	if _, ok := parseTOML(out); !ok {
		return nil, false
	}
	return out, true
}

func canonTOMLPath(segs []string) string {
	var parts []string
	for _, s := range segs {
		parts = append(parts, strconv.Quote(s))
	}
	return strings.Join(parts, ".")
}

func isPathPrefix(prefix, full []string) bool {
	if len(full) <= len(prefix) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// TOML Parser
// ---------------------------------------------------------------------------

type tomlScanner struct {
	src string
	pos int
}

func (s *tomlScanner) eof() bool {
	return s.pos >= len(s.src)
}

func (s *tomlScanner) peek() byte {
	if s.pos >= len(s.src) {
		return 0
	}
	return s.src[s.pos]
}

func (s *tomlScanner) skipHSpace() {
	for s.pos < len(s.src) && (s.src[s.pos] == ' ' || s.src[s.pos] == '\t') {
		s.pos++
	}
}

func (s *tomlScanner) consumeLineEndingOrComment() (string, bool) {
	s.skipHSpace()
	var comment string
	if !s.eof() && s.peek() == '#' {
		start := s.pos
		for !s.eof() && s.peek() != '\n' {
			if s.peek() < 0x20 && s.peek() != '\t' {
				return "", false
			}
			s.pos++
		}
		comment = strings.TrimRight(s.src[start:s.pos], " \t")
	}
	if s.eof() {
		return comment, true
	}
	if s.peek() == '\n' {
		s.pos++
		return comment, true
	}
	return "", false
}

func parseTOML(data []byte) (*parsedTOML, bool) {
	if !utf8.Valid(data) {
		return nil, false
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	src = strings.TrimPrefix(src, "\xef\xbb\xbf")
	if strings.TrimSpace(src) == "" {
		return nil, false
	}

	sc := &tomlScanner{src: src}
	var sections []*tomlSection
	var leadingComments []string
	var pendingComments []string
	pendingStart := -1
	hasFloatingTop := false
	seenAnyContent := false

	curSec := &tomlSection{kind: tomlSecRoot, startOff: -1}
	rootAdded := false

	closeCurSection := func(endOff int) {
		if len(sections) == 0 {
			return
		}
		last := sections[len(sections)-1]
		if last.startOff >= 0 && endOff >= last.startOff && endOff <= len(src) {
			last.rawBlock = strings.TrimSpace(src[last.startOff:endOff])
		}
	}

	flushBlank := func() {
		if len(pendingComments) == 0 {
			return
		}
		if !seenAnyContent && len(leadingComments) == 0 {
			leadingComments = append(leadingComments, pendingComments...)
		} else if curSec != nil && (curSec.kind != tomlSecRoot || rootAdded) {
			curSec.hasFloating = true
		} else {
			hasFloatingTop = true
		}
		pendingComments = nil
		pendingStart = -1
	}

	for !sc.eof() {
		lineStart := sc.pos
		sc.skipHSpace()
		if sc.eof() {
			break
		}
		c := sc.peek()
		if c == '\n' {
			sc.pos++
			flushBlank()
			continue
		}
		if c == '#' {
			if len(pendingComments) == 0 {
				pendingStart = lineStart
			}
			start := sc.pos
			for !sc.eof() && sc.peek() != '\n' {
				if sc.peek() < 0x20 && sc.peek() != '\t' {
					return nil, false
				}
				sc.pos++
			}
			pendingComments = append(pendingComments, strings.TrimRight(sc.src[start:sc.pos], " \t"))
			if !sc.eof() && sc.peek() == '\n' {
				sc.pos++
			}
			continue
		}

		seenAnyContent = true
		if c == '[' {
			secStart := lineStart
			if len(pendingComments) > 0 && pendingStart >= 0 {
				secStart = pendingStart
			}
			closeCurSection(secStart)

			isAOT := false
			hdrStart := sc.pos
			sc.pos++
			if !sc.eof() && sc.peek() == '[' {
				isAOT = true
				sc.pos++
			}
			sc.skipHSpace()
			keyPath, _, ok := sc.parseKeyPath()
			if !ok || len(keyPath) == 0 {
				return nil, false
			}
			sc.skipHSpace()
			if sc.eof() || sc.peek() != ']' {
				return nil, false
			}
			sc.pos++
			if isAOT {
				if sc.eof() || sc.peek() != ']' {
					return nil, false
				}
				sc.pos++
			}
			rawHdr := sc.src[hdrStart:sc.pos]
			inlineComment, ok := sc.consumeLineEndingOrComment()
			if !ok {
				return nil, false
			}
			kind := tomlSecTable
			if isAOT {
				kind = tomlSecArrayTable
			}
			sec := &tomlSection{
				kind:                kind,
				path:                keyPath,
				rawHeader:           rawHdr,
				canonPath:           canonTOMLPath(keyPath),
				headerComments:      pendingComments,
				headerInlineComment: inlineComment,
				startOff:            secStart,
			}
			pendingComments = nil
			pendingStart = -1
			sections = append(sections, sec)
			curSec = sec
			continue
		}

		// Key = Value entry.
		entryStart := lineStart
		if len(pendingComments) > 0 && pendingStart >= 0 {
			entryStart = pendingStart
		}
		keyPath, rawKey, ok := sc.parseKeyPath()
		if !ok || len(keyPath) == 0 {
			return nil, false
		}
		sc.skipHSpace()
		if sc.eof() || sc.peek() != '=' {
			return nil, false
		}
		sc.pos++
		sc.skipHSpace()
		val, ok := sc.parseValue()
		if !ok {
			return nil, false
		}
		inlineComment, ok := sc.consumeLineEndingOrComment()
		if !ok {
			return nil, false
		}
		if curSec.kind == tomlSecRoot && !rootAdded {
			curSec.startOff = entryStart
			sections = append(sections, curSec)
			rootAdded = true
		}
		curSec.entries = append(curSec.entries, tomlEntry{
			keyPath:       keyPath,
			rawKey:        rawKey,
			canonKey:      canonTOMLPath(keyPath),
			val:           val,
			headComments:  pendingComments,
			inlineComment: inlineComment,
		})
		pendingComments = nil
		pendingStart = -1
	}

	endOff := len(src)
	if len(pendingComments) > 0 && pendingStart >= 0 {
		endOff = pendingStart
	}
	closeCurSection(endOff)
	trailingComments := pendingComments

	// Validate full TOML 1.0 semantics across all sections.
	if !validateTOMLSemantics(sections) {
		return nil, false
	}

	// Group sections into merge units (handling array-of-tables and their child subtables).
	var units []*tomlUnit
	unitByKey := map[string]*tomlUnit{}
	var activeAOTPath []string
	var activeAOTUnit *tomlUnit
	hasInterleaved := false

	for _, sec := range sections {
		switch sec.kind {
		case tomlSecRoot:
			u := &tomlUnit{key: "", sections: []*tomlSection{sec}}
			units = append(units, u)
			unitByKey[u.key] = u

		case tomlSecArrayTable:
			k := "aot:" + sec.canonPath
			if existing, ok := unitByKey[k]; ok {
				if activeAOTUnit != existing {
					hasInterleaved = true
				}
				existing.sections = append(existing.sections, sec)
				activeAOTUnit = existing
				activeAOTPath = sec.path
			} else {
				u := &tomlUnit{key: k, isAOT: true, sections: []*tomlSection{sec}}
				units = append(units, u)
				unitByKey[k] = u
				activeAOTUnit = u
				activeAOTPath = sec.path
			}

		case tomlSecTable:
			// If this table is a subtable of the currently active [[array.of.tables]], attach it to that unit.
			if activeAOTUnit != nil && isPathPrefix(activeAOTPath, sec.path) {
				activeAOTUnit.sections = append(activeAOTUnit.sections, sec)
				continue
			}
			activeAOTUnit = nil
			activeAOTPath = nil
			k := "table:" + sec.canonPath
			if _, dup := unitByKey[k]; dup {
				return nil, false
			}
			u := &tomlUnit{key: k, sections: []*tomlSection{sec}}
			units = append(units, u)
			unitByKey[k] = u
		}
	}

	return &parsedTOML{
		leadingComments:  leadingComments,
		trailingComments: trailingComments,
		units:            units,
		hasFloatingTop:   hasFloatingTop,
		hasInterleaved:   hasInterleaved,
		trailingNewline:  strings.HasSuffix(src, "\n"),
	}, true
}

func (s *tomlScanner) parseKeyPath() ([]string, string, bool) {
	start := s.pos
	var segs []string
	for {
		s.skipHSpace()
		seg, ok := s.parseSingleKey()
		if !ok {
			return nil, "", false
		}
		segs = append(segs, seg)
		endPos := s.pos
		s.skipHSpace()
		if !s.eof() && s.peek() == '.' {
			s.pos++
			continue
		}
		raw := strings.TrimSpace(s.src[start:endPos])
		return segs, raw, true
	}
}

func (s *tomlScanner) parseSingleKey() (string, bool) {
	if s.eof() {
		return "", false
	}
	switch s.peek() {
	case '"':
		return s.parseBasicString()
	case '\'':
		return s.parseLiteralString()
	default:
		start := s.pos
		for !s.eof() {
			c := s.peek()
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
				s.pos++
			} else {
				break
			}
		}
		if s.pos == start {
			return "", false
		}
		return s.src[start:s.pos], true
	}
}

func (s *tomlScanner) parseBasicString() (string, bool) {
	if s.eof() || s.peek() != '"' {
		return "", false
	}
	s.pos++
	var sb strings.Builder
	for !s.eof() {
		c := s.peek()
		if c == '"' {
			s.pos++
			return sb.String(), true
		}
		if c == '\n' || c == '\r' || (c < 0x20 && c != '\t') || c == 0x7f {
			return "", false
		}
		if c == '\\' {
			s.pos++
			r, ok := s.parseTOMLEscape()
			if !ok {
				return "", false
			}
			sb.WriteRune(r)
			continue
		}
		r, size := utf8.DecodeRuneInString(s.src[s.pos:])
		sb.WriteRune(r)
		s.pos += size
	}
	return "", false
}

func (s *tomlScanner) parseMultiLineBasicString() (string, bool) {
	if !strings.HasPrefix(s.src[s.pos:], `"""`) {
		return "", false
	}
	s.pos += 3
	if !s.eof() && s.peek() == '\n' {
		s.pos++
	}
	var sb strings.Builder
	for !s.eof() {
		if strings.HasPrefix(s.src[s.pos:], `"""`) {
			// Up to 2 extra quotes may immediately precede the closing """.
			quotes := 0
			for s.pos+quotes < len(s.src) && s.src[s.pos+quotes] == '"' {
				quotes++
			}
			if quotes > 5 {
				return "", false
			}
			for i := 0; i < quotes-3; i++ {
				sb.WriteByte('"')
			}
			s.pos += quotes
			return sb.String(), true
		}
		c := s.peek()
		if c == '\\' {
			s.pos++
			// Line-ending backslash trims whitespace and newlines.
			save := s.pos
			for !s.eof() && (s.peek() == ' ' || s.peek() == '\t') {
				s.pos++
			}
			if !s.eof() && s.peek() == '\n' {
				for !s.eof() && (s.peek() == ' ' || s.peek() == '\t' || s.peek() == '\n') {
					s.pos++
				}
				continue
			}
			s.pos = save
			r, ok := s.parseTOMLEscape()
			if !ok {
				return "", false
			}
			sb.WriteRune(r)
			continue
		}
		if c < 0x20 && c != '\t' && c != '\n' {
			return "", false
		}
		if c == 0x7f {
			return "", false
		}
		r, size := utf8.DecodeRuneInString(s.src[s.pos:])
		sb.WriteRune(r)
		s.pos += size
	}
	return "", false
}

func (s *tomlScanner) parseTOMLEscape() (rune, bool) {
	if s.eof() {
		return 0, false
	}
	c := s.peek()
	s.pos++
	switch c {
	case 'b':
		return '\b', true
	case 't':
		return '\t', true
	case 'n':
		return '\n', true
	case 'f':
		return '\f', true
	case 'r':
		return '\r', true
	case '"':
		return '"', true
	case '\\':
		return '\\', true
	case 'u':
		if s.pos+4 > len(s.src) {
			return 0, false
		}
		v, err := strconv.ParseUint(s.src[s.pos:s.pos+4], 16, 32)
		if err != nil || !utf8.ValidRune(rune(v)) {
			return 0, false
		}
		s.pos += 4
		return rune(v), true
	case 'U':
		if s.pos+8 > len(s.src) {
			return 0, false
		}
		v, err := strconv.ParseUint(s.src[s.pos:s.pos+8], 16, 32)
		if err != nil || !utf8.ValidRune(rune(v)) {
			return 0, false
		}
		s.pos += 8
		return rune(v), true
	default:
		return 0, false
	}
}

func (s *tomlScanner) parseLiteralString() (string, bool) {
	if s.eof() || s.peek() != '\'' {
		return "", false
	}
	s.pos++
	start := s.pos
	for !s.eof() {
		c := s.peek()
		if c == '\'' {
			out := s.src[start:s.pos]
			s.pos++
			return out, true
		}
		if c == '\n' || (c < 0x20 && c != '\t') || c == 0x7f {
			return "", false
		}
		s.pos++
	}
	return "", false
}

func (s *tomlScanner) parseMultiLineLiteralString() (string, bool) {
	if !strings.HasPrefix(s.src[s.pos:], `'''`) {
		return "", false
	}
	s.pos += 3
	if !s.eof() && s.peek() == '\n' {
		s.pos++
	}
	var sb strings.Builder
	for !s.eof() {
		if strings.HasPrefix(s.src[s.pos:], `'''`) {
			quotes := 0
			for s.pos+quotes < len(s.src) && s.src[s.pos+quotes] == '\'' {
				quotes++
			}
			if quotes > 5 {
				return "", false
			}
			for i := 0; i < quotes-3; i++ {
				sb.WriteByte('\'')
			}
			s.pos += quotes
			return sb.String(), true
		}
		c := s.peek()
		if (c < 0x20 && c != '\t' && c != '\n') || c == 0x7f {
			return "", false
		}
		sb.WriteByte(c)
		s.pos++
	}
	return "", false
}

func (s *tomlScanner) parseValue() (*tomlValue, bool) {
	if s.eof() {
		return nil, false
	}
	start := s.pos
	c := s.peek()
	switch {
	case strings.HasPrefix(s.src[s.pos:], `"""`):
		str, ok := s.parseMultiLineBasicString()
		if !ok {
			return nil, false
		}
		return &tomlValue{kind: tomlString, raw: s.src[start:s.pos], strVal: str}, true

	case c == '"':
		str, ok := s.parseBasicString()
		if !ok {
			return nil, false
		}
		return &tomlValue{kind: tomlString, raw: s.src[start:s.pos], strVal: str}, true

	case strings.HasPrefix(s.src[s.pos:], `'''`):
		str, ok := s.parseMultiLineLiteralString()
		if !ok {
			return nil, false
		}
		return &tomlValue{kind: tomlString, raw: s.src[start:s.pos], strVal: str}, true

	case c == '\'':
		str, ok := s.parseLiteralString()
		if !ok {
			return nil, false
		}
		return &tomlValue{kind: tomlString, raw: s.src[start:s.pos], strVal: str}, true

	case c == '[':
		return s.parseArray()

	case c == '{':
		return s.parseInlineTable()

	default:
		// Bare scalar: bool, datetime, int, or float.
		return s.parseBareScalar()
	}
}

func (s *tomlScanner) skipArrayTrivia() bool {
	for !s.eof() {
		c := s.peek()
		if c == ' ' || c == '\t' || c == '\n' {
			s.pos++
			continue
		}
		if c == '#' {
			for !s.eof() && s.peek() != '\n' {
				if s.peek() < 0x20 && s.peek() != '\t' {
					return false
				}
				s.pos++
			}
			continue
		}
		break
	}
	return true
}

func (s *tomlScanner) parseArray() (*tomlValue, bool) {
	start := s.pos
	if s.eof() || s.peek() != '[' {
		return nil, false
	}
	s.pos++
	if !s.skipArrayTrivia() {
		return nil, false
	}
	if !s.eof() && s.peek() == ']' {
		s.pos++
		return &tomlValue{kind: tomlArray, raw: s.src[start:s.pos]}, true
	}
	for {
		if !s.skipArrayTrivia() {
			return nil, false
		}
		if !s.eof() && s.peek() == ']' {
			s.pos++
			return &tomlValue{kind: tomlArray, raw: s.src[start:s.pos]}, true
		}
		if _, ok := s.parseValue(); !ok {
			return nil, false
		}
		if !s.skipArrayTrivia() {
			return nil, false
		}
		if s.eof() {
			return nil, false
		}
		if s.peek() == ',' {
			s.pos++
			continue
		}
		if s.peek() == ']' {
			s.pos++
			return &tomlValue{kind: tomlArray, raw: s.src[start:s.pos]}, true
		}
		return nil, false
	}
}

func (s *tomlScanner) parseInlineTable() (*tomlValue, bool) {
	start := s.pos
	if s.eof() || s.peek() != '{' {
		return nil, false
	}
	s.pos++
	s.skipHSpace()
	if !s.eof() && s.peek() == '}' {
		s.pos++
		return &tomlValue{kind: tomlInlineTable, raw: s.src[start:s.pos]}, true
	}

	var entries []tomlEntry
	for {
		s.skipHSpace()
		if s.eof() || s.peek() == '\n' || s.peek() == '}' {
			// TOML 1.0 forbids trailing comma and newlines inside inline tables.
			return nil, false
		}
		keyPath, rawKey, ok := s.parseKeyPath()
		if !ok || len(keyPath) == 0 {
			return nil, false
		}
		s.skipHSpace()
		if s.eof() || s.peek() != '=' {
			return nil, false
		}
		s.pos++
		s.skipHSpace()
		val, ok := s.parseValue()
		if !ok {
			return nil, false
		}
		entries = append(entries, tomlEntry{
			keyPath:  keyPath,
			rawKey:   rawKey,
			canonKey: canonTOMLPath(keyPath),
			val:      val,
		})
		s.skipHSpace()
		if s.eof() {
			return nil, false
		}
		if s.peek() == ',' {
			s.pos++
			continue
		}
		if s.peek() == '}' {
			s.pos++
			// Validate no duplicate keys inside inline table.
			root := newTOMLSemNode(semInlineTable)
			for _, e := range entries {
				if !insertTOMLSemEntry(root, e.keyPath, e.val) {
					return nil, false
				}
			}
			return &tomlValue{
				kind:    tomlInlineTable,
				raw:     s.src[start:s.pos],
				entries: entries,
			}, true
		}
		return nil, false
	}
}

func (s *tomlScanner) parseBareScalar() (*tomlValue, bool) {
	start := s.pos
	// Date-time can contain a space between date and time (e.g. 1979-05-27 07:32:00Z).
	for !s.eof() {
		c := s.peek()
		if c == ',' || c == ']' || c == '}' || c == '#' || c == '\n' {
			break
		}
		if c == ' ' || c == '\t' {
			// Check if this is the single space inside an RFC 3339 date-time like "YYYY-MM-DD HH:MM:SS".
			cur := s.src[start:s.pos]
			if len(cur) == 10 && isTOMLDate(cur) && s.pos+1 < len(s.src) && s.src[s.pos+1] >= '0' && s.src[s.pos+1] <= '9' {
				s.pos++
				continue
			}
			break
		}
		s.pos++
	}
	raw := s.src[start:s.pos]
	if raw == "" {
		return nil, false
	}
	if raw == "true" || raw == "false" {
		return &tomlValue{kind: tomlBool, raw: raw}, true
	}
	if isValidTOMLDateTime(raw) {
		return &tomlValue{kind: tomlDateTime, raw: raw}, true
	}
	if isValidTOMLInt(raw) {
		return &tomlValue{kind: tomlInt, raw: raw}, true
	}
	if isValidTOMLFloat(raw) {
		return &tomlValue{kind: tomlFloat, raw: raw}, true
	}
	return nil, false
}

func isValidTOMLInt(raw string) bool {
	if raw == "" {
		return false
	}
	s := raw
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0o") || strings.HasPrefix(s, "0b") {
		digits := s[2:]
		if !validTOMLDigitGroup(digits, s[1]) {
			return false
		}
		return true
	}
	if s[0] == '+' || s[0] == '-' {
		s = s[1:]
		if s == "" {
			return false
		}
	}
	if len(s) > 1 && s[0] == '0' {
		return false // leading zeros disallowed in TOML decimal integers
	}
	return validTOMLDigitGroup(s, 'd')
}

func validTOMLDigitGroup(s string, base byte) bool {
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' {
		return false
	}
	prevUnder := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			if prevUnder {
				return false
			}
			prevUnder = true
			continue
		}
		prevUnder = false
		switch base {
		case 'd':
			if c < '0' || c > '9' {
				return false
			}
		case 'x':
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		case 'o':
			if c < '0' || c > '7' {
				return false
			}
		case 'b':
			if c != '0' && c != '1' {
				return false
			}
		}
	}
	return true
}

func isValidTOMLFloat(raw string) bool {
	if raw == "inf" || raw == "+inf" || raw == "-inf" || raw == "nan" || raw == "+nan" || raw == "-nan" {
		return true
	}
	s := raw
	if s == "" {
		return false
	}
	if s[0] == '+' || s[0] == '-' {
		s = s[1:]
		if s == "" {
			return false
		}
	}
	hasDot := strings.ContainsRune(s, '.')
	hasExp := strings.ContainsAny(s, "eE")
	if !hasDot && !hasExp {
		return false
	}
	mant := s
	if hasExp {
		idx := strings.IndexAny(s, "eE")
		mant = s[:idx]
		exp := s[idx+1:]
		if exp == "" {
			return false
		}
		if exp[0] == '+' || exp[0] == '-' {
			exp = exp[1:]
		}
		if !validTOMLDigitGroup(exp, 'd') {
			return false
		}
	}
	if hasDot {
		intPart, fracPart, ok := strings.Cut(mant, ".")
		if !ok || strings.ContainsRune(fracPart, '.') {
			return false
		}
		if len(intPart) > 1 && intPart[0] == '0' {
			return false
		}
		if !validTOMLDigitGroup(intPart, 'd') || !validTOMLDigitGroup(fracPart, 'd') {
			return false
		}
		return true
	}
	if len(mant) > 1 && mant[0] == '0' {
		return false
	}
	return validTOMLDigitGroup(mant, 'd')
}

func isTOMLDate(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
		if !unicode.IsDigit(rune(s[idx])) {
			return false
		}
	}
	return true
}

func isTOMLTime(s string) bool {
	if len(s) < 8 || s[2] != ':' || s[5] != ':' {
		return false
	}
	for _, idx := range []int{0, 1, 3, 4, 6, 7} {
		if s[idx] < '0' || s[idx] > '9' {
			return false
		}
	}
	if len(s) == 8 {
		return true
	}
	if s[8] != '.' || len(s) == 9 {
		return false
	}
	for i := 9; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidTOMLDateTime(raw string) bool {
	if isTOMLDate(raw) || isTOMLTime(raw) {
		return true
	}
	if len(raw) < 19 || !isTOMLDate(raw[:10]) {
		return false
	}
	sep := raw[10]
	if sep != 'T' && sep != 't' && sep != ' ' {
		return false
	}
	rest := raw[11:]
	// Optional offset Z/z or +HH:MM / -HH:MM
	if strings.HasSuffix(rest, "Z") || strings.HasSuffix(rest, "z") {
		return isTOMLTime(rest[:len(rest)-1])
	}
	if idx := strings.LastIndexAny(rest, "+-"); idx > 0 {
		off := rest[idx+1:]
		if len(off) != 5 || off[2] != ':' {
			return false
		}
		for _, i := range []int{0, 1, 3, 4} {
			if off[i] < '0' || off[i] > '9' {
				return false
			}
		}
		return isTOMLTime(rest[:idx])
	}
	return isTOMLTime(rest)
}

// ---------------------------------------------------------------------------
// TOML 1.0 Semantic Validator
// ---------------------------------------------------------------------------

type tomlSemKind int

const (
	semImplicitTable tomlSemKind = iota
	semExplicitTable
	semDottedTable
	semInlineTable
	semArrayOfTables
	semLeaf
)

type tomlSemNode struct {
	kind     tomlSemKind
	children map[string]*tomlSemNode
	elements []*tomlSemNode
}

func newTOMLSemNode(kind tomlSemKind) *tomlSemNode {
	return &tomlSemNode{kind: kind, children: map[string]*tomlSemNode{}}
}

func validateTOMLSemantics(sections []*tomlSection) bool {
	root := newTOMLSemNode(semExplicitTable)
	for _, sec := range sections {
		var target *tomlSemNode
		switch sec.kind {
		case tomlSecRoot:
			target = root
		case tomlSecTable:
			t, ok := openTOMLTable(root, sec.path)
			if !ok {
				return false
			}
			target = t
		case tomlSecArrayTable:
			t, ok := openTOMLArrayTable(root, sec.path)
			if !ok {
				return false
			}
			target = t
		}
		for _, e := range sec.entries {
			if !insertTOMLSemEntry(target, e.keyPath, e.val) {
				return false
			}
		}
	}
	return true
}

func openTOMLTable(root *tomlSemNode, path []string) (*tomlSemNode, bool) {
	cur := root
	for i, seg := range path {
		isLast := i == len(path)-1
		child, exists := cur.children[seg]
		if !exists {
			if isLast {
				child = newTOMLSemNode(semExplicitTable)
			} else {
				child = newTOMLSemNode(semImplicitTable)
			}
			cur.children[seg] = child
			cur = child
			continue
		}
		if isLast {
			if child.kind != semImplicitTable {
				return nil, false
			}
			child.kind = semExplicitTable
			return child, true
		}
		switch child.kind {
		case semImplicitTable, semExplicitTable:
			cur = child
		case semArrayOfTables:
			if len(child.elements) == 0 {
				return nil, false
			}
			cur = child.elements[len(child.elements)-1]
		default:
			return nil, false
		}
	}
	return cur, true
}

func openTOMLArrayTable(root *tomlSemNode, path []string) (*tomlSemNode, bool) {
	cur := root
	for i, seg := range path {
		isLast := i == len(path)-1
		child, exists := cur.children[seg]
		if !exists {
			if isLast {
				aot := newTOMLSemNode(semArrayOfTables)
				elem := newTOMLSemNode(semExplicitTable)
				aot.elements = append(aot.elements, elem)
				cur.children[seg] = aot
				return elem, true
			}
			child = newTOMLSemNode(semImplicitTable)
			cur.children[seg] = child
			cur = child
			continue
		}
		if isLast {
			if child.kind != semArrayOfTables {
				return nil, false
			}
			elem := newTOMLSemNode(semExplicitTable)
			child.elements = append(child.elements, elem)
			return elem, true
		}
		switch child.kind {
		case semImplicitTable, semExplicitTable:
			cur = child
		case semArrayOfTables:
			if len(child.elements) == 0 {
				return nil, false
			}
			cur = child.elements[len(child.elements)-1]
		default:
			return nil, false
		}
	}
	return nil, false
}

func insertTOMLSemEntry(table *tomlSemNode, keyPath []string, val *tomlValue) bool {
	cur := table
	for i, seg := range keyPath {
		isLast := i == len(keyPath)-1
		child, exists := cur.children[seg]
		if !exists {
			if isLast {
				if val.kind == tomlInlineTable {
					it := newTOMLSemNode(semInlineTable)
					for _, e := range val.entries {
						if !insertTOMLSemEntry(it, e.keyPath, e.val) {
							return false
						}
					}
					cur.children[seg] = it
				} else {
					cur.children[seg] = newTOMLSemNode(semLeaf)
				}
				return true
			}
			child = newTOMLSemNode(semDottedTable)
			cur.children[seg] = child
			cur = child
			continue
		}
		if isLast {
			// Duplicate key!
			return false
		}
		if child.kind != semDottedTable {
			return false
		}
		cur = child
	}
	return false
}

// ---------------------------------------------------------------------------
// TOML 3-Way Structural Merge
// ---------------------------------------------------------------------------

func tomlValEqual(a, b *tomlValue) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case tomlString:
		return a.strVal == b.strVal && a.raw == b.raw
	case tomlInlineTable:
		if len(a.entries) != len(b.entries) {
			return false
		}
		bm := make(map[string]tomlEntry, len(b.entries))
		for _, e := range b.entries {
			bm[e.canonKey] = e
		}
		for _, e := range a.entries {
			be, ok := bm[e.canonKey]
			if !ok || !tomlValEqual(e.val, be.val) {
				return false
			}
		}
		return true
	default:
		return a.raw == b.raw
	}
}

func tomlEntryEqual(a, b tomlEntry) bool {
	return a.canonKey == b.canonKey &&
		a.inlineComment == b.inlineComment &&
		stringSlicesEqual(a.headComments, b.headComments) &&
		tomlValEqual(a.val, b.val)
}

func tomlSectionEqual(a, b *tomlSection) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.hasFloating || b.hasFloating {
		return a.kind == b.kind && a.canonPath == b.canonPath && a.rawBlock == b.rawBlock
	}
	if a.kind != b.kind || a.canonPath != b.canonPath ||
		a.headerInlineComment != b.headerInlineComment ||
		!stringSlicesEqual(a.headerComments, b.headerComments) ||
		len(a.entries) != len(b.entries) {
		return false
	}
	for i := range a.entries {
		if !tomlEntryEqual(a.entries[i], b.entries[i]) {
			return false
		}
	}
	return true
}

func tomlUnitEqual(a, b *tomlUnit) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.key != b.key || a.isAOT != b.isAOT || len(a.sections) != len(b.sections) {
		return false
	}
	for i := range a.sections {
		if !tomlSectionEqual(a.sections[i], b.sections[i]) {
			return false
		}
	}
	return true
}

func mergeTOMLUnits(baseUnits, oursUnits, theirsUnits []*tomlUnit) ([]*tomlUnit, bool) {
	baseIndex := make(map[string]int, len(baseUnits))
	for i, u := range baseUnits {
		baseIndex[u.key] = i
	}

	indexSide := func(units []*tomlUnit) (map[string]*tomlUnit, [][]*tomlUnit, bool) {
		byKey := make(map[string]*tomlUnit, len(units))
		slots := make([][]*tomlUnit, len(baseUnits)+1)
		lastBaseIdx := -1
		for _, u := range units {
			byKey[u.key] = u
			if idx, inBase := baseIndex[u.key]; inBase {
				if idx < lastBaseIdx {
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], u)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(oursUnits)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(theirsUnits)
	if !ok {
		return nil, false
	}

	addedTheirs := map[string]*tomlUnit{}
	for _, slot := range theirsSlots {
		for _, u := range slot {
			addedTheirs[u.key] = u
		}
	}
	for _, slot := range oursSlots {
		for _, u := range slot {
			if tu, dup := addedTheirs[u.key]; dup && !tomlUnitEqual(u, tu) {
				return nil, false
			}
		}
	}

	var out []*tomlUnit
	emitted := map[string]struct{}{}
	emit := func(u *tomlUnit) bool {
		if _, dup := emitted[u.key]; dup {
			return false
		}
		emitted[u.key] = struct{}{}
		out = append(out, u)
		return true
	}
	emitSlot := func(idx int) bool {
		for _, tu := range theirsSlots[idx] {
			if !emit(tu) {
				return false
			}
		}
		for _, ou := range oursSlots[idx] {
			if tu, dup := addedTheirs[ou.key]; dup {
				if !tomlUnitEqual(ou, tu) {
					return false
				}
				continue
			}
			if !emit(ou) {
				return false
			}
		}
		return true
	}

	for i, bu := range baseUnits {
		if !emitSlot(i) {
			return nil, false
		}
		ou, inO := oursByKey[bu.key]
		tu, inT := theirsByKey[bu.key]

		switch {
		case !inO && !inT:
			continue
		case !inO && inT:
			if !tomlUnitEqual(bu, tu) {
				return nil, false
			}
		case inO && !inT:
			if !tomlUnitEqual(bu, ou) {
				return nil, false
			}
		default:
			mu, ok := mergeTOMLUnit(bu, ou, tu)
			if !ok {
				return nil, false
			}
			if !emit(mu) {
				return nil, false
			}
		}
	}
	if !emitSlot(len(baseUnits)) {
		return nil, false
	}
	return out, true
}

func mergeTOMLUnit(base, ours, theirs *tomlUnit) (*tomlUnit, bool) {
	if tomlUnitEqual(ours, theirs) {
		return ours, true
	}
	if tomlUnitEqual(base, ours) {
		return theirs, true
	}
	if tomlUnitEqual(base, theirs) {
		return ours, true
	}
	// Conflicting [[array.of.tables]] edits on both sides fail safe.
	if base.isAOT || ours.isAOT || theirs.isAOT {
		return nil, false
	}
	if len(base.sections) != 1 || len(ours.sections) != 1 || len(theirs.sections) != 1 {
		return nil, false
	}
	ms, ok := mergeTOMLSection(base.sections[0], ours.sections[0], theirs.sections[0])
	if !ok {
		return nil, false
	}
	return &tomlUnit{key: base.key, sections: []*tomlSection{ms}}, true
}

func mergeTOMLSection(base, ours, theirs *tomlSection) (*tomlSection, bool) {
	if base.hasFloating || ours.hasFloating || theirs.hasFloating {
		return nil, false
	}
	hdrComments, ok := mergeStringSlice3(base.headerComments, ours.headerComments, theirs.headerComments)
	if !ok {
		return nil, false
	}
	hdrInline, ok := mergeString3(base.headerInlineComment, ours.headerInlineComment, theirs.headerInlineComment)
	if !ok {
		return nil, false
	}
	mergedEntries, ok := mergeTOMLEntries(base.entries, ours.entries, theirs.entries)
	if !ok {
		return nil, false
	}
	return &tomlSection{
		kind:                base.kind,
		path:                base.path,
		rawHeader:           base.rawHeader,
		canonPath:           base.canonPath,
		headerComments:      hdrComments,
		headerInlineComment: hdrInline,
		entries:             mergedEntries,
	}, true
}

func mergeTOMLEntries(baseEntries, oursEntries, theirsEntries []tomlEntry) ([]tomlEntry, bool) {
	baseIndex := make(map[string]int, len(baseEntries))
	for i, e := range baseEntries {
		baseIndex[e.canonKey] = i
	}

	indexSide := func(entries []tomlEntry) (map[string]tomlEntry, [][]tomlEntry, bool) {
		byKey := make(map[string]tomlEntry, len(entries))
		slots := make([][]tomlEntry, len(baseEntries)+1)
		lastBaseIdx := -1
		for _, e := range entries {
			byKey[e.canonKey] = e
			if idx, inBase := baseIndex[e.canonKey]; inBase {
				if idx < lastBaseIdx {
					return nil, nil, false
				}
				lastBaseIdx = idx
			} else {
				slots[lastBaseIdx+1] = append(slots[lastBaseIdx+1], e)
			}
		}
		return byKey, slots, true
	}

	oursByKey, oursSlots, ok := indexSide(oursEntries)
	if !ok {
		return nil, false
	}
	theirsByKey, theirsSlots, ok := indexSide(theirsEntries)
	if !ok {
		return nil, false
	}

	addedTheirs := map[string]tomlEntry{}
	for _, slot := range theirsSlots {
		for _, e := range slot {
			addedTheirs[e.canonKey] = e
		}
	}
	for _, slot := range oursSlots {
		for _, e := range slot {
			if te, dup := addedTheirs[e.canonKey]; dup && !tomlEntryEqual(e, te) {
				return nil, false
			}
		}
	}

	var out []tomlEntry
	emitted := map[string]struct{}{}
	emit := func(e tomlEntry) bool {
		if _, dup := emitted[e.canonKey]; dup {
			return false
		}
		emitted[e.canonKey] = struct{}{}
		out = append(out, e)
		return true
	}
	emitSlot := func(idx int) bool {
		for _, te := range theirsSlots[idx] {
			if !emit(te) {
				return false
			}
		}
		for _, oe := range oursSlots[idx] {
			if te, dup := addedTheirs[oe.canonKey]; dup {
				if !tomlEntryEqual(oe, te) {
					return false
				}
				continue
			}
			if !emit(oe) {
				return false
			}
		}
		return true
	}

	for i, be := range baseEntries {
		if !emitSlot(i) {
			return nil, false
		}
		oe, inO := oursByKey[be.canonKey]
		te, inT := theirsByKey[be.canonKey]

		switch {
		case !inO && !inT:
			continue
		case !inO && inT:
			if !tomlEntryEqual(be, te) {
				return nil, false
			}
		case inO && !inT:
			if !tomlEntryEqual(be, oe) {
				return nil, false
			}
		default:
			me, ok := mergeTOMLEntry(be, oe, te)
			if !ok {
				return nil, false
			}
			if !emit(me) {
				return nil, false
			}
		}
	}
	if !emitSlot(len(baseEntries)) {
		return nil, false
	}
	return out, true
}

func mergeTOMLEntry(base, ours, theirs tomlEntry) (tomlEntry, bool) {
	if tomlEntryEqual(ours, theirs) {
		return ours, true
	}
	if tomlEntryEqual(base, ours) {
		return theirs, true
	}
	if tomlEntryEqual(base, theirs) {
		return ours, true
	}
	mv, ok := mergeTOMLValue(base.val, ours.val, theirs.val)
	if !ok {
		return tomlEntry{}, false
	}
	head, ok := mergeStringSlice3(base.headComments, ours.headComments, theirs.headComments)
	if !ok {
		return tomlEntry{}, false
	}
	inline, ok := mergeString3(base.inlineComment, ours.inlineComment, theirs.inlineComment)
	if !ok {
		return tomlEntry{}, false
	}
	return tomlEntry{
		keyPath:       base.keyPath,
		rawKey:        base.rawKey,
		canonKey:      base.canonKey,
		val:           mv,
		headComments:  head,
		inlineComment: inline,
	}, true
}

func mergeTOMLValue(base, ours, theirs *tomlValue) (*tomlValue, bool) {
	if tomlValEqual(ours, theirs) {
		return ours, true
	}
	if tomlValEqual(base, ours) {
		return theirs, true
	}
	if tomlValEqual(base, theirs) {
		return ours, true
	}
	if base.kind == tomlInlineTable && ours.kind == tomlInlineTable && theirs.kind == tomlInlineTable {
		mergedEntries, ok := mergeTOMLEntries(base.entries, ours.entries, theirs.entries)
		if !ok {
			return nil, false
		}
		var sb strings.Builder
		sb.WriteString("{ ")
		for i, e := range mergedEntries {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(e.rawKey)
			sb.WriteString(" = ")
			sb.WriteString(e.val.raw)
		}
		if len(mergedEntries) == 0 {
			sb.Reset()
			sb.WriteString("{}")
		} else {
			sb.WriteString(" }")
		}
		return &tomlValue{
			kind:    tomlInlineTable,
			raw:     sb.String(),
			entries: mergedEntries,
		}, true
	}
	return nil, false
}

// ---------------------------------------------------------------------------
// TOML Renderer
// ---------------------------------------------------------------------------

func renderTOML(doc *parsedTOML) []byte {
	var blocks []string

	if len(doc.leadingComments) > 0 {
		blocks = append(blocks, strings.Join(doc.leadingComments, "\n"))
	}

	for _, u := range doc.units {
		for _, sec := range u.sections {
			if sec.rawBlock != "" {
				blocks = append(blocks, sec.rawBlock)
				continue
			}
			var lines []string
			lines = append(lines, sec.headerComments...)
			if sec.kind != tomlSecRoot {
				hdr := sec.rawHeader
				if sec.headerInlineComment != "" {
					hdr += " " + sec.headerInlineComment
				}
				lines = append(lines, hdr)
			}
			for _, e := range sec.entries {
				lines = append(lines, e.headComments...)
				line := e.rawKey + " = " + e.val.raw
				if e.inlineComment != "" {
					line += " " + e.inlineComment
				}
				lines = append(lines, line)
			}
			if len(lines) > 0 {
				blocks = append(blocks, strings.Join(lines, "\n"))
			}
		}
	}

	if len(doc.trailingComments) > 0 {
		blocks = append(blocks, strings.Join(doc.trailingComments, "\n"))
	}

	var buf bytes.Buffer
	buf.WriteString(strings.Join(blocks, "\n\n"))
	if doc.trailingNewline {
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

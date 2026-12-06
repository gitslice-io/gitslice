package merge

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Shared build-file text helpers
// ---------------------------------------------------------------------------

func buildNormalizeText(data []byte) (string, bool, bool) {
	if !utf8.Valid(data) {
		return "", false, false
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if strings.ContainsRune(s, '\r') || strings.ContainsRune(s, 0) {
		return "", false, false
	}
	s = strings.TrimPrefix(s, "\xef\xbb\xbf")
	trailingNL := strings.HasSuffix(s, "\n")
	return s, trailingNL, true
}

func buildSplitLines(s string, trailingNL bool) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if trailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// buildOrderedItem is a generic keyed block used by Make, CMake, and Starlark.
type buildOrderedItem struct {
	key      string
	kind     string
	raw      string
	comments []string
	hasBlank bool // blank line preceded this item in the original file
	opaque   bool // true when not safely keyable for concurrent edits
	payload  any
}

func buildMergeOrderedItems(
	base, ours, theirs []buildOrderedItem,
	mergeSame func(b, o, t buildOrderedItem) (buildOrderedItem, bool),
	equalItem func(a, b buildOrderedItem) bool,
) ([]buildOrderedItem, bool) {
	bMap := make(map[string]buildOrderedItem, len(base))
	for _, it := range base {
		if _, dup := bMap[it.key]; dup {
			return nil, false
		}
		bMap[it.key] = it
	}
	oMap := make(map[string]buildOrderedItem, len(ours))
	for _, it := range ours {
		if _, dup := oMap[it.key]; dup {
			return nil, false
		}
		oMap[it.key] = it
	}
	tMap := make(map[string]buildOrderedItem, len(theirs))
	for _, it := range theirs {
		if _, dup := tMap[it.key]; dup {
			return nil, false
		}
		tMap[it.key] = it
	}

	var merged []buildOrderedItem
	handled := make(map[string]struct{}, len(theirs)+len(ours))
	theirsAddedOpaque := false
	oursAddedOpaque := false

	// Emit items in theirs order (base + theirs additions, minus ours deletions).
	for _, ti := range theirs {
		k := ti.key
		handled[k] = struct{}{}
		bi, inB := bMap[k]
		oi, inO := oMap[k]
		switch {
		case inB && inO:
			mi, ok := mergeSame(bi, oi, ti)
			if !ok {
				return nil, false
			}
			merged = append(merged, mi)
		case inB && !inO:
			// Deleted by ours; fail safe if theirs modified it.
			if !equalItem(bi, ti) {
				return nil, false
			}
		case !inB && !inO:
			// Added by theirs only.
			if ti.opaque {
				theirsAddedOpaque = true
			}
			merged = append(merged, ti)
		case !inB && inO:
			// Added by both sides; safe only if identical.
			if !equalItem(oi, ti) {
				return nil, false
			}
			merged = append(merged, oi)
		}
	}

	// Process remaining items present in ours (ours additions or keys deleted by theirs).
	for _, oi := range ours {
		k := oi.key
		if _, done := handled[k]; done {
			continue
		}
		bi, inB := bMap[k]
		if inB {
			// Deleted by theirs; fail safe if ours modified it.
			if !equalItem(bi, oi) {
				return nil, false
			}
			continue
		}
		if oi.opaque {
			oursAddedOpaque = true
		}
		merged = append(merged, oi)
	}

	if oursAddedOpaque && theirsAddedOpaque {
		return nil, false
	}

	return merged, true
}

// ===========================================================================
// 1. go.sum / go.work.sum
// ===========================================================================

type gosumKey struct {
	module  string
	version string
}

type gosumEntry struct {
	key  gosumKey
	hash string
}

type parsedGoSum struct {
	entries         map[gosumKey]string
	hasDuplicate    bool
	hasHashConflict bool
	conflictKey     gosumKey
	trailingNewline bool
}

func parseGoSum(data []byte, allowIdenticalDup bool) (*parsedGoSum, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	res := &parsedGoSum{
		entries:         map[gosumKey]string{},
		trailingNewline: trailingNL || len(bytes.TrimSpace(data)) == 0,
	}
	lines := buildSplitLines(s, trailingNL)
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			// Blank lines are not standard in go.sum; allow empty file only.
			if len(lines) == 1 {
				continue
			}
			return nil, false
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, false
		}
		mod, ver, hash := fields[0], fields[1], fields[2]
		if !gosumValidModule(mod) || !gosumValidVersion(ver) || !gosumValidHash(hash) {
			return nil, false
		}
		k := gosumKey{module: mod, version: ver}
		if prev, exists := res.entries[k]; exists {
			res.hasDuplicate = true
			if prev != hash {
				res.hasHashConflict = true
				res.conflictKey = k
				return res, false
			}
			if !allowIdenticalDup {
				return res, false
			}
			continue
		}
		res.entries[k] = hash
	}
	return res, true
}

func gosumValidModule(m string) bool {
	if m == "" {
		return false
	}
	for i := 0; i < len(m); i++ {
		if m[i] <= ' ' || m[i] == 0x7f {
			return false
		}
	}
	return true
}

func gosumValidVersion(v string) bool {
	if len(v) < 2 || v[0] != 'v' {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] <= ' ' || v[i] == 0x7f {
			return false
		}
	}
	return true
}

func gosumValidHash(h string) bool {
	if !strings.HasPrefix(h, "h1:") || len(h) <= 3 {
		return false
	}
	for i := 3; i < len(h); i++ {
		c := h[i]
		isB64 := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' || c == '-' || c == '_'
		if !isB64 {
			return false
		}
	}
	return true
}

func mergeGoSum(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseGoSum(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseGoSum(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseGoSum(theirs, false)
	if !ok {
		return nil, false
	}

	keys := make(map[gosumKey]struct{}, len(b.entries)+len(o.entries)+len(t.entries))
	for k := range b.entries {
		keys[k] = struct{}{}
	}
	for k := range o.entries {
		keys[k] = struct{}{}
	}
	for k := range t.entries {
		keys[k] = struct{}{}
	}

	var merged []gosumEntry
	for k := range keys {
		bh, inB := b.entries[k]
		oh, inO := o.entries[k]
		th, inT := t.entries[k]

		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if th != bh {
				return nil, false
			}
		case inB && inO && !inT:
			if oh != bh {
				return nil, false
			}
		case inB && inO && inT:
			// Security-critical: never silently accept conflicting checksums for
			// the same (module, version) across branches.
			if oh != th {
				return nil, false
			}
			merged = append(merged, gosumEntry{key: k, hash: oh})
		case !inB && inO && inT:
			if oh != th {
				return nil, false
			}
			merged = append(merged, gosumEntry{key: k, hash: oh})
		case !inB && inO && !inT:
			merged = append(merged, gosumEntry{key: k, hash: oh})
		case !inB && !inO && inT:
			merged = append(merged, gosumEntry{key: k, hash: th})
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].key.module != merged[j].key.module {
			return merged[i].key.module < merged[j].key.module
		}
		return merged[i].key.version < merged[j].key.version
	})

	var buf bytes.Buffer
	for _, e := range merged {
		buf.WriteString(e.key.module)
		buf.WriteByte(' ')
		buf.WriteString(e.key.version)
		buf.WriteByte(' ')
		buf.WriteString(e.hash)
		buf.WriteByte('\n')
	}
	out := buf.Bytes()
	if _, ok := parseGoSum(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validateGoSumMerged(base, merged []byte) (string, bool) {
	b, bOK := parseGoSum(base, true)
	if !bOK {
		return "", true
	}
	m, mOK := parseGoSum(merged, true)
	if !mOK {
		if m != nil && m.hasHashConflict {
			return fmt.Sprintf("go.sum: conflicting checksums for %s %s", m.conflictKey.module, m.conflictKey.version), false
		}
		return "go.sum: merged output has malformed checksum line", false
	}
	if !b.hasDuplicate && m.hasDuplicate {
		return "go.sum: merged output contains duplicate module/version entry", false
	}
	return "", true
}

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

// ===========================================================================
// 3. Starlark / Bazel / Buck
// ===========================================================================

type starlarkLoadCall struct {
	module  string
	symbols []starlarkLoadSym // positional first, then aliases
	quote   byte
	raw     string
	doc     []string
}

type starlarkLoadSym struct {
	localName  string
	remoteName string
	isAlias    bool
}

type starlarkKwarg struct {
	name          string
	rawVal        string
	doc           []string
	inlineComment string
}

type starlarkRuleCall struct {
	ruleName      string
	targetName    string
	kwargs        []starlarkKwarg
	indent        string
	multiline     bool
	trailingComma bool
	canMergeArgs  bool
}

type parsedStarlark struct {
	leadingComments  []string
	trailingComments []string
	docstring        string
	loads            []starlarkLoadCall
	items            []buildOrderedItem
	targetCounts     map[string]int
	defCounts        map[string]int
	hasFloatingTop   bool
	hasScatteredLoad bool
	trailingNewline  bool
}

// starlarkCheckSyntax validates balanced delimiters and well-formed string
// literals across the entire Starlark source.
func starlarkCheckSyntax(src string) bool {
	var stack []byte
	i := 0
	n := len(src)
	for i < n {
		c := src[i]
		if c == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '\'' || c == '"' {
			end, ok := starlarkScanString(src, i)
			if !ok {
				return false
			}
			i = end
			continue
		}
		if (c == 'r' || c == 'R' || c == 'b' || c == 'B') && i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
			end, ok := starlarkScanString(src, i+1)
			if !ok {
				return false
			}
			i = end
			continue
		}
		switch c {
		case '(':
			stack = append(stack, ')')
		case '[':
			stack = append(stack, ']')
		case '{':
			stack = append(stack, '}')
		case ')', ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return false
			}
			stack = stack[:len(stack)-1]
		}
		i++
	}
	return len(stack) == 0
}

func starlarkScanString(src string, start int) (int, bool) {
	n := len(src)
	if start >= n {
		return 0, false
	}
	q := src[start]
	if q != '\'' && q != '"' {
		return 0, false
	}
	isRaw := start > 0 && (src[start-1] == 'r' || src[start-1] == 'R')
	// Triple-quoted string?
	if start+2 < n && src[start+1] == q && src[start+2] == q {
		i := start + 3
		for i < n {
			if !isRaw && src[i] == '\\' {
				i += 2
				continue
			}
			if i+2 < n && src[i] == q && src[i+1] == q && src[i+2] == q {
				return i + 3, true
			}
			i++
		}
		return 0, false
	}
	i := start + 1
	for i < n {
		c := src[i]
		if c == '\n' {
			return 0, false
		}
		if c == '\\' {
			// Even in raw strings, `\"` avoids closing the quote immediately.
			i += 2
			continue
		}
		if c == q {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func starlarkUnquoteString(raw string) (string, byte, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 {
		return "", 0, false
	}
	isRaw := false
	if (raw[0] == 'r' || raw[0] == 'R') && len(raw) >= 3 && (raw[1] == '"' || raw[1] == '\'') {
		isRaw = true
		raw = raw[1:]
	}
	q := raw[0]
	if q != '"' && q != '\'' {
		return "", 0, false
	}
	// Reject triple-quoted strings for simple keys/names.
	if len(raw) >= 6 && raw[1] == q && raw[2] == q {
		return "", 0, false
	}
	if raw[len(raw)-1] != q {
		return "", 0, false
	}
	inner := raw[1 : len(raw)-1]
	if isRaw {
		return inner, q, true
	}
	var sb strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
			switch inner[i] {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'r':
				sb.WriteByte('\r')
			case '\\':
				sb.WriteByte('\\')
			case '"':
				sb.WriteByte('"')
			case '\'':
				sb.WriteByte('\'')
			default:
				sb.WriteByte('\\')
				sb.WriteByte(inner[i])
			}
			continue
		}
		sb.WriteByte(inner[i])
	}
	return sb.String(), q, true
}

func starlarkQuoteString(val string, q byte) string {
	if q != '\'' {
		return strconv.Quote(val)
	}
	var sb strings.Builder
	sb.WriteByte('\'')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			sb.WriteString(`\\`)
		case '\'':
			sb.WriteString(`\'`)
		case '\n':
			sb.WriteString(`\n`)
		case '\t':
			sb.WriteString(`\t`)
		case '\r':
			sb.WriteString(`\r`)
		default:
			sb.WriteByte(val[i])
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}

type starlarkTopStmt struct {
	raw     string
	doc     []string
	hasPrev bool
}

func starlarkSplitTopLevel(src string) ([]string, []starlarkTopStmt, []string, bool, bool) {
	if !starlarkCheckSyntax(src) {
		return nil, nil, nil, false, false
	}
	lines := strings.Split(src, "\n")
	if strings.HasSuffix(src, "\n") && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var leading []string
	var pending []string
	var stmts []starlarkTopStmt
	hasFloating := false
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
			hasFloating = true
		}
		pending = nil
	}

	// Track bracket depth and triple-quoted string state across lines.
	scanLogicalStmt := func(startIdx int) (int, bool) {
		depth := 0
		inTriple := byte(0)
		idx := startIdx
		for idx < len(lines) {
			line := lines[idx]
			for j := 0; j < len(line); j++ {
				c := line[j]
				if inTriple != 0 {
					if c == '\\' && j+1 < len(line) {
						j++
						continue
					}
					if j+2 < len(line) && line[j] == inTriple && line[j+1] == inTriple && line[j+2] == inTriple {
						inTriple = 0
						j += 2
					}
					continue
				}
				if c == '#' {
					break
				}
				if c == '\'' || c == '"' {
					if j+2 < len(line) && line[j+1] == c && line[j+2] == c {
						inTriple = c
						j += 2
						continue
					}
					end, ok := starlarkScanString(line, j)
					if !ok {
						return 0, false
					}
					j = end - 1
					continue
				}
				switch c {
				case '(', '[', '{':
					depth++
				case ')', ']', '}':
					depth--
					if depth < 0 {
						return 0, false
					}
				}
			}
			if inTriple == 0 && depth == 0 {
				trimmed := strings.TrimRight(line, " \t")
				if !strings.HasSuffix(trimmed, "\\") {
					return idx, true
				}
			}
			idx++
		}
		return 0, false
	}

	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flushBlank()
			i++
			continue
		}
		if strings.HasPrefix(trimmed, "#") && (len(line) == len(strings.TrimLeft(line, " \t"))) {
			pending = append(pending, strings.TrimRight(line, " \t"))
			i++
			continue
		}
		// Top-level statement must start at column 0.
		if line[0] == ' ' || line[0] == '\t' {
			return nil, nil, nil, false, false
		}

		endIdx, ok := scanLogicalStmt(i)
		if !ok {
			return nil, nil, nil, false, false
		}

		// If this starts a compound block (`def ...:`, `if ...:`, `for ...:`), absorb its indented body.
		headerTrim := strings.TrimSpace(starlarkStripLineComment(lines[endIdx]))
		if strings.HasSuffix(headerTrim, ":") && (strings.HasPrefix(trimmed, "def ") ||
			strings.HasPrefix(trimmed, "if ") || strings.HasPrefix(trimmed, "for ")) {
			bodyEnd := endIdx
			k := endIdx + 1
			for k < len(lines) {
				lt := strings.TrimSpace(lines[k])
				if lt == "" {
					k++
					continue
				}
				if lines[k][0] == ' ' || lines[k][0] == '\t' {
					// Scan logical line in case body contains multiline calls/strings.
					subEnd, ok := scanLogicalStmt(k)
					if !ok {
						return nil, nil, nil, false, false
					}
					bodyEnd = subEnd
					k = subEnd + 1
					continue
				}
				// Check for elif / else at column 0 belonging to an `if` block.
				if strings.HasPrefix(trimmed, "if ") && (strings.HasPrefix(lt, "elif ") || strings.HasPrefix(lt, "else:") || strings.HasPrefix(lt, "else ")) {
					subEnd, ok := scanLogicalStmt(k)
					if !ok {
						return nil, nil, nil, false, false
					}
					bodyEnd = subEnd
					k = subEnd + 1
					continue
				}
				break
			}
			endIdx = bodyEnd
		}

		seenContent = true
		raw := strings.Join(lines[i:endIdx+1], "\n")
		stmts = append(stmts, starlarkTopStmt{
			raw:     raw,
			doc:     pending,
			hasPrev: hadBlank,
		})
		pending = nil
		hadBlank = false
		i = endIdx + 1
	}

	return leading, stmts, pending, hasFloating, true
}

func starlarkStripLineComment(line string) string {
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\'' || c == '"' {
			end, ok := starlarkScanString(line, i)
			if !ok {
				return line
			}
			i = end - 1
			continue
		}
		if c == '#' {
			return line[:i]
		}
	}
	return line
}

func starlarkIsIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !unicode.IsLetter(r) && r != '_' {
				return false
			}
		} else {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
				return false
			}
		}
	}
	return true
}

func starlarkParseCallHeader(raw string) (funcName string, openIdx int, closeIdx int, ok bool) {
	trimmed := strings.TrimSpace(raw)
	// Find identifier followed by '('
	i := 0
	for i < len(trimmed) && (unicode.IsLetter(rune(trimmed[i])) || unicode.IsDigit(rune(trimmed[i])) || trimmed[i] == '_' || trimmed[i] == '.') {
		i++
	}
	if i == 0 {
		return "", 0, 0, false
	}
	funcName = trimmed[:i]
	for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
		i++
	}
	if i >= len(trimmed) || trimmed[i] != '(' {
		return "", 0, 0, false
	}
	openIdx = i
	// Find matching ')'.
	depth := 0
	for j := openIdx; j < len(trimmed); j++ {
		c := trimmed[j]
		if c == '#' {
			for j < len(trimmed) && trimmed[j] != '\n' {
				j++
			}
			continue
		}
		if c == '\'' || c == '"' {
			end, ok := starlarkScanString(trimmed, j)
			if !ok {
				return "", 0, 0, false
			}
			j = end - 1
			continue
		}
		if c == '(' || c == '[' || c == '{' {
			depth++
		} else if c == ')' || c == ']' || c == '}' {
			depth--
			if depth == 0 {
				if c != ')' {
					return "", 0, 0, false
				}
				closeIdx = j
				// After closeIdx only whitespace / comment may remain.
				rest := strings.TrimSpace(starlarkStripLineComment(trimmed[closeIdx+1:]))
				if rest != "" {
					return "", 0, 0, false
				}
				return funcName, openIdx, closeIdx, true
			}
		}
	}
	return "", 0, 0, false
}

// starlarkSplitTopArgs splits comma-separated arguments inside a call's inner
// text (between '(' and ')'), preserving comments attached to each argument.
func starlarkSplitTopArgs(inner string) ([]starlarkRawArg, bool, bool) {
	var args []starlarkRawArg
	hasTrailingComma := false
	hasFloating := false

	i := 0
	n := len(inner)
	var pendingComments []string

	for i < n {
		// Skip whitespace and capture leading line comments.
		for i < n {
			if inner[i] == ' ' || inner[i] == '\t' || inner[i] == '\n' {
				i++
				continue
			}
			if inner[i] == '#' {
				start := i
				for i < n && inner[i] != '\n' {
					i++
				}
				pendingComments = append(pendingComments, strings.TrimSpace(inner[start:i]))
				continue
			}
			break
		}
		if i >= n {
			if len(pendingComments) > 0 {
				hasFloating = true
			}
			break
		}

		argStart := i
		depth := 0
		for i < n {
			c := inner[i]
			if c == '#' {
				for i < n && inner[i] != '\n' {
					i++
				}
				continue
			}
			if c == '\'' || c == '"' {
				end, ok := starlarkScanString(inner, i)
				if !ok {
					return nil, false, false
				}
				i = end
				continue
			}
			if c == '(' || c == '[' || c == '{' {
				depth++
			} else if c == ')' || c == ']' || c == '}' {
				depth--
				if depth < 0 {
					return nil, false, false
				}
			} else if c == ',' && depth == 0 {
				break
			}
			i++
		}
		argEnd := i
		hasComma := false
		if i < n && inner[i] == ',' {
			hasComma = true
			i++
		}
		// Check for inline comment on the same line after comma or arg.
		inlineComment := ""
		for i < n && (inner[i] == ' ' || inner[i] == '\t') {
			i++
		}
		if i < n && inner[i] == '#' {
			start := i
			for i < n && inner[i] != '\n' {
				i++
			}
			inlineComment = strings.TrimSpace(inner[start:i])
		}

		rawArg := strings.TrimSpace(inner[argStart:argEnd])
		if rawArg == "" {
			return nil, false, false
		}
		args = append(args, starlarkRawArg{
			raw:           rawArg,
			doc:           pendingComments,
			inlineComment: inlineComment,
		})
		pendingComments = nil
		hasTrailingComma = hasComma
	}

	return args, hasTrailingComma, !hasFloating
}

type starlarkRawArg struct {
	raw           string
	doc           []string
	inlineComment string
}

func starlarkSplitKwarg(raw string) (key string, val string, isKw bool) {
	// Find top-level `=` before any delimiter/string.
	i := 0
	for i < len(raw) && (unicode.IsLetter(rune(raw[i])) || unicode.IsDigit(rune(raw[i])) || raw[i] == '_') {
		i++
	}
	if i == 0 || !starlarkIsIdent(raw[:i]) {
		return "", raw, false
	}
	k := raw[:i]
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i < len(raw) && raw[i] == '=' && (i+1 >= len(raw) || raw[i+1] != '=') {
		return k, strings.TrimSpace(raw[i+1:]), true
	}
	return "", raw, false
}

func starlarkParseLoadCall(raw string, doc []string) (starlarkLoadCall, bool) {
	fn, openIdx, closeIdx, ok := starlarkParseCallHeader(raw)
	if !ok || fn != "load" {
		return starlarkLoadCall{}, false
	}
	inner := strings.TrimSpace(raw)[openIdx+1 : closeIdx]
	rawArgs, _, noFloat := starlarkSplitTopArgs(inner)
	if !noFloat || len(rawArgs) < 2 {
		return starlarkLoadCall{}, false
	}
	// Reject inner comments inside load(...) so we never drop them on merge.
	for _, ra := range rawArgs {
		if len(ra.doc) > 0 || ra.inlineComment != "" {
			return starlarkLoadCall{}, false
		}
	}
	mod, quote, ok := starlarkUnquoteString(rawArgs[0].raw)
	if !ok || mod == "" {
		return starlarkLoadCall{}, false
	}
	seenLocal := map[string]struct{}{}
	var syms []starlarkLoadSym
	for _, ra := range rawArgs[1:] {
		if k, v, isKw := starlarkSplitKwarg(ra.raw); isKw {
			remote, _, ok := starlarkUnquoteString(v)
			if !ok || remote == "" {
				return starlarkLoadCall{}, false
			}
			if _, dup := seenLocal[k]; dup {
				return starlarkLoadCall{}, false
			}
			seenLocal[k] = struct{}{}
			syms = append(syms, starlarkLoadSym{localName: k, remoteName: remote, isAlias: true})
		} else {
			sym, _, ok := starlarkUnquoteString(ra.raw)
			if !ok || sym == "" {
				return starlarkLoadCall{}, false
			}
			if _, dup := seenLocal[sym]; dup {
				return starlarkLoadCall{}, false
			}
			seenLocal[sym] = struct{}{}
			syms = append(syms, starlarkLoadSym{localName: sym, remoteName: sym, isAlias: false})
		}
	}
	return starlarkLoadCall{
		module:  mod,
		symbols: syms,
		quote:   quote,
		raw:     raw,
		doc:     doc,
	}, true
}

func starlarkParseRuleCall(raw string) (*starlarkRuleCall, bool) {
	trimmed := strings.TrimSpace(raw)
	fn, openIdx, closeIdx, ok := starlarkParseCallHeader(trimmed)
	if !ok {
		return nil, false
	}
	inner := trimmed[openIdx+1 : closeIdx]
	rawArgs, trailingComma, noFloat := starlarkSplitTopArgs(inner)
	if len(rawArgs) == 0 {
		return &starlarkRuleCall{ruleName: fn, canMergeArgs: false}, true
	}

	rc := &starlarkRuleCall{
		ruleName:      fn,
		multiline:     strings.Contains(inner, "\n"),
		trailingComma: trailingComma,
		canMergeArgs:  noFloat,
		indent:        "    ",
	}
	// Detect indentation of first arg line.
	if rc.multiline {
		for _, ln := range strings.Split(inner, "\n") {
			if strings.TrimSpace(ln) != "" {
				wsLen := len(ln) - len(strings.TrimLeft(ln, " \t"))
				if wsLen > 0 {
					rc.indent = ln[:wsLen]
				}
				break
			}
		}
	}

	seenKw := map[string]struct{}{}
	for _, ra := range rawArgs {
		k, v, isKw := starlarkSplitKwarg(ra.raw)
		if !isKw {
			rc.canMergeArgs = false
			continue
		}
		if _, dup := seenKw[k]; dup {
			rc.canMergeArgs = false
			continue
		}
		seenKw[k] = struct{}{}
		rc.kwargs = append(rc.kwargs, starlarkKwarg{
			name:          k,
			rawVal:        v,
			doc:           ra.doc,
			inlineComment: ra.inlineComment,
		})
		if k == "name" {
			if nameVal, _, ok := starlarkUnquoteString(v); ok && nameVal != "" {
				rc.targetName = nameVal
			}
		}
	}
	return rc, true
}

func parseStarlark(data []byte, allowDups bool) (*parsedStarlark, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	leading, stmts, trailing, hasFloating, ok := starlarkSplitTopLevel(s)
	if !ok {
		return nil, false
	}
	res := &parsedStarlark{
		leadingComments:  leading,
		trailingComments: trailing,
		targetCounts:     map[string]int{},
		defCounts:        map[string]int{},
		hasFloatingTop:   hasFloating,
		trailingNewline:  trailingNL || len(stmts) == 0,
	}

	seenKeys := map[string]struct{}{}
	seenNonLoad := false
	opaqueIdx := 0

	for idx, st := range stmts {
		trimmed := strings.TrimSpace(st.raw)

		// Module docstring as very first statement.
		if idx == 0 && len(res.loads) == 0 && !seenNonLoad && (strings.HasPrefix(trimmed, `"""`) || strings.HasPrefix(trimmed, `'''`)) {
			end, ok := starlarkScanString(trimmed, 0)
			if ok && strings.TrimSpace(trimmed[end:]) == "" && len(st.doc) == 0 {
				res.docstring = st.raw
				continue
			}
		}

		// Top-level load(...)
		if strings.HasPrefix(trimmed, "load(") || strings.HasPrefix(trimmed, "load (") {
			if seenNonLoad {
				res.hasScatteredLoad = true
			}
			lc, ok := starlarkParseLoadCall(st.raw, st.doc)
			if !ok {
				return nil, false
			}
			res.loads = append(res.loads, lc)
			continue
		}

		seenNonLoad = true

		// Top-level def name(...):
		if strings.HasPrefix(trimmed, "def ") {
			rest := strings.TrimSpace(trimmed[4:])
			paren := strings.IndexByte(rest, '(')
			if paren <= 0 {
				return nil, false
			}
			defName := strings.TrimSpace(rest[:paren])
			if !starlarkIsIdent(defName) {
				return nil, false
			}
			res.defCounts[defName]++
			k := "def:" + defName
			if !allowDups {
				if _, dup := seenKeys[k]; dup {
					return res, false
				}
			}
			seenKeys[k] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      k,
				kind:     "def",
				raw:      st.raw,
				comments: st.doc,
				hasBlank: st.hasPrev,
			})
			continue
		}

		// Top-level function/rule call
		if rc, ok := starlarkParseRuleCall(st.raw); ok {
			if rc.targetName != "" {
				res.targetCounts[rc.targetName]++
				k := "target:" + rc.targetName
				if !allowDups {
					if _, dup := seenKeys[k]; dup {
						return res, false
					}
				}
				seenKeys[k] = struct{}{}
				res.items = append(res.items, buildOrderedItem{
					key:      k,
					kind:     "target",
					raw:      st.raw,
					comments: st.doc,
					hasBlank: st.hasPrev,
					payload:  rc,
				})
				continue
			}
			// Singleton package/exports_files/licenses/workspace calls without name="..."
			k := "call:" + rc.ruleName
			if _, dup := seenKeys[k]; !dup {
				seenKeys[k] = struct{}{}
				res.items = append(res.items, buildOrderedItem{
					key:      k,
					kind:     "call",
					raw:      st.raw,
					comments: st.doc,
					hasBlank: st.hasPrev,
					payload:  rc,
				})
				continue
			}
		}

		// Top-level simple assignment: IDENT = expr
		if k, _, isKw := starlarkSplitKwarg(trimmed); isKw {
			key := "assign:" + k
			if !allowDups {
				if _, dup := seenKeys[key]; dup {
					return res, false
				}
			}
			seenKeys[key] = struct{}{}
			res.items = append(res.items, buildOrderedItem{
				key:      key,
				kind:     "assign",
				raw:      st.raw,
				comments: st.doc,
				hasBlank: st.hasPrev,
			})
			continue
		}

		// Opaque top-level statement (if/for/repeated unnamed call).
		key := fmt.Sprintf("opaque:%d", opaqueIdx)
		opaqueIdx++
		res.items = append(res.items, buildOrderedItem{
			key:      key,
			kind:     "opaque",
			raw:      st.raw,
			comments: st.doc,
			hasBlank: st.hasPrev,
			opaque:   true,
		})
	}

	return res, true
}

func starlarkMergeLoads(bLoads, oLoads, tLoads []starlarkLoadCall) ([]starlarkLoadCall, bool) {
	// Fast paths when raw loads match.
	loadsEqual := func(a, b []starlarkLoadCall) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i].raw != b[i].raw || !stringSlicesEqual(a[i].doc, b[i].doc) {
				return false
			}
		}
		return true
	}
	if loadsEqual(oLoads, tLoads) {
		return oLoads, true
	}
	if loadsEqual(bLoads, oLoads) {
		return tLoads, true
	}
	if loadsEqual(bLoads, tLoads) {
		return oLoads, true
	}

	// Build module -> (localName -> starlarkLoadSym) maps.
	type modEntry struct {
		module string
		quote  byte
		doc    []string
		syms   map[string]starlarkLoadSym
		order  []string
		raw    string
		sorted bool
	}
	buildMap := func(loads []starlarkLoadCall) (map[string]*modEntry, []string, bool) {
		m := map[string]*modEntry{}
		var order []string
		globalLocal := map[string]string{}
		for _, lc := range loads {
			me, exists := m[lc.module]
			if !exists {
				me = &modEntry{
					module: lc.module,
					quote:  lc.quote,
					doc:    lc.doc,
					syms:   map[string]starlarkLoadSym{},
					raw:    lc.raw,
				}
				m[lc.module] = me
				order = append(order, lc.module)
			} else if len(lc.doc) > 0 {
				// Multiple load() calls for the same module with doc comments: fail safe.
				return nil, nil, false
			}
			for _, sym := range lc.symbols {
				if prevMod, dup := globalLocal[sym.localName]; dup {
					// Duplicate local symbol binding in the same file.
					_ = prevMod
					return nil, nil, false
				}
				globalLocal[sym.localName] = lc.module
				me.syms[sym.localName] = sym
				me.order = append(me.order, sym.localName)
			}
		}
		for _, me := range m {
			me.sorted = sort.StringsAreSorted(me.order)
		}
		return m, order, true
	}

	bm, bOrder, ok := buildMap(bLoads)
	if !ok {
		return nil, false
	}
	om, oOrder, ok := buildMap(oLoads)
	if !ok {
		return nil, false
	}
	tm, tOrder, ok := buildMap(tLoads)
	if !ok {
		return nil, false
	}

	// Collect module order: theirs order + ours newly added modules.
	var modOrder []string
	seenMod := map[string]struct{}{}
	for _, mod := range tOrder {
		seenMod[mod] = struct{}{}
		modOrder = append(modOrder, mod)
	}
	for _, mod := range oOrder {
		if _, ok := seenMod[mod]; !ok {
			seenMod[mod] = struct{}{}
			modOrder = append(modOrder, mod)
		}
	}

	allModsSorted := len(bOrder) > 1 && sort.StringsAreSorted(bOrder) && sort.StringsAreSorted(oOrder) && sort.StringsAreSorted(tOrder)
	if allModsSorted {
		sort.Strings(modOrder)
	}

	globalLocal := map[string]string{}
	var result []starlarkLoadCall

	for _, mod := range modOrder {
		bme, inB := bm[mod]
		ome, inO := om[mod]
		tme, inT := tm[mod]

		var mergedSyms []starlarkLoadSym
		var doc []string
		var quote byte = '"'
		if tme != nil {
			quote = tme.quote
		} else if ome != nil {
			quote = ome.quote
		}

		// Merge doc comments for this module's load call.
		var bDoc, oDoc, tDoc []string
		if bme != nil {
			bDoc = bme.doc
		}
		if ome != nil {
			oDoc = ome.doc
		}
		if tme != nil {
			tDoc = tme.doc
		}
		doc, ok = mergeStringSlice3(bDoc, oDoc, tDoc)
		if !ok {
			return nil, false
		}

		// Collect union of local symbol names for this module.
		var symNames []string
		seenSym := map[string]struct{}{}
		if tme != nil {
			for _, ln := range tme.order {
				seenSym[ln] = struct{}{}
				symNames = append(symNames, ln)
			}
		}
		if ome != nil {
			for _, ln := range ome.order {
				if _, ok := seenSym[ln]; !ok {
					seenSym[ln] = struct{}{}
					symNames = append(symNames, ln)
				}
			}
		}

		for _, ln := range symNames {
			var bs, os, ts starlarkLoadSym
			var sInB, sInO, sInT bool
			if inB {
				bs, sInB = bme.syms[ln]
			}
			if inO {
				os, sInO = ome.syms[ln]
			}
			if inT {
				ts, sInT = tme.syms[ln]
			}

			var chosen starlarkLoadSym
			keep := false
			switch {
			case sInB && !sInO && !sInT:
				keep = false
			case sInB && !sInO && sInT:
				if bs != ts {
					return nil, false
				}
				keep = false
			case sInB && sInO && !sInT:
				if bs != os {
					return nil, false
				}
				keep = false
			case sInB && sInO && sInT:
				switch {
				case os == ts:
					chosen, keep = os, true
				case bs == os:
					chosen, keep = ts, true
				case bs == ts:
					chosen, keep = os, true
				default:
					return nil, false
				}
			case !sInB && sInO && sInT:
				if os != ts {
					return nil, false
				}
				chosen, keep = os, true
			case !sInB && sInO && !sInT:
				chosen, keep = os, true
			case !sInB && !sInO && sInT:
				chosen, keep = ts, true
			}

			if keep {
				if prevMod, dup := globalLocal[chosen.localName]; dup {
					_ = prevMod
					return nil, false
				}
				globalLocal[chosen.localName] = mod
				mergedSyms = append(mergedSyms, chosen)
			}
		}

		if len(mergedSyms) == 0 {
			continue
		}

		// Starlark requires positional arguments before keyword alias arguments.
		var posSyms, kwSyms []starlarkLoadSym
		for _, s := range mergedSyms {
			if s.isAlias {
				kwSyms = append(kwSyms, s)
			} else {
				posSyms = append(posSyms, s)
			}
		}
		sort.Slice(posSyms, func(i, j int) bool { return posSyms[i].remoteName < posSyms[j].remoteName })
		sort.Slice(kwSyms, func(i, j int) bool { return kwSyms[i].localName < kwSyms[j].localName })
		orderedSyms := append(posSyms, kwSyms...)

		// Format load(...) call.
		rendered := starlarkFormatLoadCall(mod, orderedSyms, quote)
		result = append(result, starlarkLoadCall{
			module:  mod,
			symbols: orderedSyms,
			quote:   quote,
			raw:     rendered,
			doc:     doc,
		})
	}

	return result, true
}

func starlarkFormatLoadCall(mod string, syms []starlarkLoadSym, quote byte) string {
	args := make([]string, 0, len(syms)+1)
	args = append(args, starlarkQuoteString(mod, quote))
	for _, s := range syms {
		if s.isAlias {
			args = append(args, s.localName+" = "+starlarkQuoteString(s.remoteName, quote))
		} else {
			args = append(args, starlarkQuoteString(s.remoteName, quote))
		}
	}
	single := "load(" + strings.Join(args, ", ") + ")"
	if len(single) <= 88 && len(syms) <= 4 {
		return single
	}
	var sb strings.Builder
	sb.WriteString("load(\n")
	for _, a := range args {
		sb.WriteString("    ")
		sb.WriteString(a)
		sb.WriteString(",\n")
	}
	sb.WriteString(")")
	return sb.String()
}

type starlarkStringList struct {
	items         []string
	quote         byte
	multiline     bool
	indent        string
	closingIndent string
	trailingComma bool
}

func starlarkParseStringList(raw string) (*starlarkStringList, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, false
	}
	inner := trimmed[1 : len(trimmed)-1]
	if strings.TrimSpace(inner) == "" {
		return &starlarkStringList{
			quote:     '"',
			multiline: strings.Contains(inner, "\n"),
			indent:    "        ",
		}, true
	}
	rawArgs, trailingComma, noFloat := starlarkSplitTopArgs(inner)
	if !noFloat {
		return nil, false
	}
	res := &starlarkStringList{
		quote:         '"',
		multiline:     strings.Contains(inner, "\n"),
		trailingComma: trailingComma,
		indent:        "        ",
		closingIndent: "    ",
	}
	if res.multiline {
		lines := strings.Split(inner, "\n")
		for _, ln := range lines {
			if strings.TrimSpace(ln) != "" {
				wsLen := len(ln) - len(strings.TrimLeft(ln, " \t"))
				res.indent = ln[:wsLen]
				break
			}
		}
		lastLine := lines[len(lines)-1]
		if strings.TrimSpace(lastLine) == "" {
			res.closingIndent = lastLine
		}
	}
	seen := map[string]struct{}{}
	for i, ra := range rawArgs {
		// Reject comments inside string list when both sides edited the list.
		if len(ra.doc) > 0 || ra.inlineComment != "" {
			return nil, false
		}
		val, q, ok := starlarkUnquoteString(ra.raw)
		if !ok {
			return nil, false
		}
		if i == 0 {
			res.quote = q
		}
		if _, dup := seen[val]; dup {
			return nil, false
		}
		seen[val] = struct{}{}
		res.items = append(res.items, val)
	}
	return res, true
}

func starlarkMergeStringList(bRaw, oRaw, tRaw string) (string, bool) {
	bl, ok := starlarkParseStringList(bRaw)
	if !ok {
		return "", false
	}
	ol, ok := starlarkParseStringList(oRaw)
	if !ok {
		return "", false
	}
	tl, ok := starlarkParseStringList(tRaw)
	if !ok {
		return "", false
	}

	bSet := make(map[string]struct{}, len(bl.items))
	for _, it := range bl.items {
		bSet[it] = struct{}{}
	}
	oSet := make(map[string]struct{}, len(ol.items))
	for _, it := range ol.items {
		oSet[it] = struct{}{}
	}
	tSet := make(map[string]struct{}, len(tl.items))
	for _, it := range tl.items {
		tSet[it] = struct{}{}
	}

	var merged []string
	seen := map[string]struct{}{}
	for _, it := range tl.items {
		_, inB := bSet[it]
		_, inO := oSet[it]
		if inB && !inO {
			// Deleted by ours.
			continue
		}
		seen[it] = struct{}{}
		merged = append(merged, it)
	}
	for _, it := range ol.items {
		if _, ok := seen[it]; ok {
			continue
		}
		if _, inB := bSet[it]; inB {
			// Deleted by theirs.
			continue
		}
		seen[it] = struct{}{}
		merged = append(merged, it)
	}

	if sort.StringsAreSorted(bl.items) && sort.StringsAreSorted(ol.items) && sort.StringsAreSorted(tl.items) {
		sort.Strings(merged)
	}

	quote := bl.quote
	if len(bl.items) == 0 && len(tl.items) > 0 {
		quote = tl.quote
	}
	multiline := bl.multiline || ol.multiline || tl.multiline
	if len(merged) == 0 {
		return "[]", true
	}
	if !multiline {
		parts := make([]string, len(merged))
		for i, it := range merged {
			parts[i] = starlarkQuoteString(it, quote)
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	}
	indent := tl.indent
	closingIndent := tl.closingIndent
	if !tl.multiline && ol.multiline {
		indent = ol.indent
		closingIndent = ol.closingIndent
	}
	if !tl.multiline && !ol.multiline && bl.multiline {
		indent = bl.indent
		closingIndent = bl.closingIndent
	}
	var sb strings.Builder
	sb.WriteString("[\n")
	for _, it := range merged {
		sb.WriteString(indent)
		sb.WriteString(starlarkQuoteString(it, quote))
		sb.WriteString(",\n")
	}
	sb.WriteString(closingIndent)
	sb.WriteByte(']')
	return sb.String(), true
}

func starlarkMergeRuleTarget(bItem, oItem, tItem buildOrderedItem) (buildOrderedItem, bool) {
	brc, bOK := bItem.payload.(*starlarkRuleCall)
	orc, oOK := oItem.payload.(*starlarkRuleCall)
	trc, tOK := tItem.payload.(*starlarkRuleCall)
	if !bOK || !oOK || !tOK || !brc.canMergeArgs || !orc.canMergeArgs || !trc.canMergeArgs {
		return buildOrderedItem{}, false
	}
	ruleName, ok := mergeString3(brc.ruleName, orc.ruleName, trc.ruleName)
	if !ok {
		return buildOrderedItem{}, false
	}
	comments, ok := mergeStringSlice3(bItem.comments, oItem.comments, tItem.comments)
	if !ok {
		return buildOrderedItem{}, false
	}

	bMap := make(map[string]starlarkKwarg, len(brc.kwargs))
	for _, kw := range brc.kwargs {
		bMap[kw.name] = kw
	}
	oMap := make(map[string]starlarkKwarg, len(orc.kwargs))
	for _, kw := range orc.kwargs {
		oMap[kw.name] = kw
	}
	tMap := make(map[string]starlarkKwarg, len(trc.kwargs))
	for _, kw := range trc.kwargs {
		tMap[kw.name] = kw
	}

	kwEqual := func(a, b starlarkKwarg) bool {
		return a.name == b.name && a.rawVal == b.rawVal && a.inlineComment == b.inlineComment && stringSlicesEqual(a.doc, b.doc)
	}

	var mergedKw []starlarkKwarg
	handled := map[string]struct{}{}
	for _, tkw := range trc.kwargs {
		k := tkw.name
		handled[k] = struct{}{}
		bkw, inB := bMap[k]
		okw, inO := oMap[k]

		switch {
		case inB && inO:
			switch {
			case kwEqual(okw, tkw):
				mergedKw = append(mergedKw, okw)
			case kwEqual(bkw, okw):
				mergedKw = append(mergedKw, tkw)
			case kwEqual(bkw, tkw):
				mergedKw = append(mergedKw, okw)
			default:
				// Both sides edited the same attribute: attempt pure string-list merge.
				kwDoc, ok := mergeStringSlice3(bkw.doc, okw.doc, tkw.doc)
				if !ok {
					return buildOrderedItem{}, false
				}
				kwInline, ok := mergeString3(bkw.inlineComment, okw.inlineComment, tkw.inlineComment)
				if !ok {
					return buildOrderedItem{}, false
				}
				mergedVal, ok := starlarkMergeStringList(bkw.rawVal, okw.rawVal, tkw.rawVal)
				if !ok {
					return buildOrderedItem{}, false
				}
				mergedKw = append(mergedKw, starlarkKwarg{
					name:          k,
					rawVal:        mergedVal,
					doc:           kwDoc,
					inlineComment: kwInline,
				})
			}
		case inB && !inO:
			if !kwEqual(bkw, tkw) {
				return buildOrderedItem{}, false
			}
		case !inB && !inO:
			mergedKw = append(mergedKw, tkw)
		case !inB && inO:
			if !kwEqual(okw, tkw) {
				return buildOrderedItem{}, false
			}
			mergedKw = append(mergedKw, okw)
		}
	}

	for _, okw := range orc.kwargs {
		k := okw.name
		if _, done := handled[k]; done {
			continue
		}
		bkw, inB := bMap[k]
		if inB {
			if !kwEqual(bkw, okw) {
				return buildOrderedItem{}, false
			}
			continue
		}
		mergedKw = append(mergedKw, okw)
	}

	indent := trc.indent
	if indent == "" {
		indent = "    "
	}
	var sb strings.Builder
	sb.WriteString(ruleName)
	sb.WriteString("(\n")
	for _, kw := range mergedKw {
		for _, c := range kw.doc {
			sb.WriteString(indent)
			sb.WriteString(c)
			sb.WriteByte('\n')
		}
		sb.WriteString(indent)
		sb.WriteString(kw.name)
		sb.WriteString(" = ")
		sb.WriteString(kw.rawVal)
		sb.WriteByte(',')
		if kw.inlineComment != "" {
			sb.WriteString("  ")
			sb.WriteString(kw.inlineComment)
		}
		sb.WriteByte('\n')
	}
	sb.WriteByte(')')

	return buildOrderedItem{
		key:      bItem.key,
		kind:     bItem.kind,
		raw:      sb.String(),
		comments: comments,
		hasBlank: bItem.hasBlank || tItem.hasBlank || oItem.hasBlank,
	}, true
}

func mergeStarlark(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseStarlark(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseStarlark(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseStarlark(theirs, false)
	if !ok {
		return nil, false
	}
	if b.hasFloatingTop || o.hasFloatingTop || t.hasFloatingTop {
		return nil, false
	}
	if b.hasScatteredLoad || o.hasScatteredLoad || t.hasScatteredLoad {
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
	docstr, ok := mergeString3(b.docstring, o.docstring, t.docstring)
	if !ok {
		return nil, false
	}
	mergedLoads, ok := starlarkMergeLoads(b.loads, o.loads, t.loads)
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
		if bi.kind == "target" && oi.kind == "target" && ti.kind == "target" {
			return starlarkMergeRuleTarget(bi, oi, ti)
		}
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
	if docstr != "" {
		if wroteAny {
			buf.WriteByte('\n')
		}
		buf.WriteString(docstr)
		buf.WriteByte('\n')
		wroteAny = true
	}
	if len(mergedLoads) > 0 {
		if wroteAny {
			buf.WriteByte('\n')
		}
		for _, lc := range mergedLoads {
			for _, c := range lc.doc {
				buf.WriteString(c)
				buf.WriteByte('\n')
			}
			buf.WriteString(lc.raw)
			buf.WriteByte('\n')
		}
		wroteAny = true
	}
	for i, it := range mergedItems {
		if wroteAny && (i == 0 || it.hasBlank || it.kind == "target" || it.kind == "def") {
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
	if _, ok := parseStarlark(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validateStarlarkMerged(base, ours, theirs, merged []byte) (string, bool) {
	bStr, _, ok := buildNormalizeText(base)
	if !ok || !starlarkCheckSyntax(bStr) {
		return "", true
	}
	mStr, _, ok := buildNormalizeText(merged)
	if !ok || !starlarkCheckSyntax(mStr) {
		return "starlark: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseStarlark(base, true)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseStarlark(merged, true)
	if !mOK {
		_, oOK := parseStarlark(ours, true)
		_, tOK := parseStarlark(theirs, true)
		if oOK && tOK {
			return "starlark: merged output failed structural parse", false
		}
		return "", true
	}
	if dup, found := findNewDuplicate(bParsed.targetCounts, mParsed.targetCounts); found {
		return fmt.Sprintf("starlark: duplicate target name %q", dup), false
	}
	if dup, found := findNewDuplicate(bParsed.defCounts, mParsed.defCounts); found {
		return fmt.Sprintf("starlark: duplicate def %q", dup), false
	}
	return "", true
}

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

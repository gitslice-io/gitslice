package merge

import (
	"bytes"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// go.mod structural 3-way merge (pure Go, zero external dependencies)
// ---------------------------------------------------------------------------

type goModSingle struct {
	value   string
	doc     []string
	comment string
}

type goModRequire struct {
	path         string
	version      string
	indirect     bool
	extraComment string // trailing comment other than "// indirect"
	doc          []string
}

type goModExclude struct {
	path    string
	version string
	doc     []string
	comment string
}

type goModReplace struct {
	oldPath    string
	oldVersion string
	newPath    string
	newVersion string
	doc        []string
	comment    string
}

type goModRetract struct {
	low     string
	high    string // empty when single version
	doc     []string
	comment string
}

type goModTool struct {
	path    string
	doc     []string
	comment string
}

type goModGodebug struct {
	key     string
	value   string
	doc     []string
	comment string
}

type parsedGoMod struct {
	leadingComments  []string
	trailingComments []string
	moduleDir        *goModSingle
	goDir            *goModSingle
	toolchainDir     *goModSingle
	requires         []goModRequire
	excludes         []goModExclude
	replaces         []goModReplace
	retracts         []goModRetract
	tools            []goModTool
	godebugs         []goModGodebug
	hadBlock         map[string]bool
	hasFloating      map[string]bool
	hasFloatingTop   bool
	trailingNewline  bool
}

func mergeGoMod(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseGoMod(base)
	if !ok {
		return nil, false
	}
	o, ok := parseGoMod(ours)
	if !ok {
		return nil, false
	}
	t, ok := parseGoMod(theirs)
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

	modDir, ok := mergeGoModSingle(b.moduleDir, o.moduleDir, t.moduleDir)
	if !ok || modDir == nil {
		return nil, false
	}
	goDir, ok := mergeGoModSingle(b.goDir, o.goDir, t.goDir)
	if !ok {
		return nil, false
	}
	toolchainDir, ok := mergeGoModSingle(b.toolchainDir, o.toolchainDir, t.toolchainDir)
	if !ok {
		return nil, false
	}

	requires, ok := mergeGoModRequires(b, o, t)
	if !ok {
		return nil, false
	}
	excludes, ok := mergeGoModExcludes(b, o, t)
	if !ok {
		return nil, false
	}
	replaces, ok := mergeGoModReplaces(b, o, t)
	if !ok {
		return nil, false
	}
	retracts, ok := mergeGoModRetracts(b, o, t)
	if !ok {
		return nil, false
	}
	tools, ok := mergeGoModTools(b, o, t)
	if !ok {
		return nil, false
	}
	godebugs, ok := mergeGoModGodebugs(b, o, t)
	if !ok {
		return nil, false
	}

	hadBlock := map[string]bool{}
	for _, kind := range []string{"require", "exclude", "replace", "retract", "tool", "godebug"} {
		hadBlock[kind] = b.hadBlock[kind] || o.hadBlock[kind] || t.hadBlock[kind]
	}

	merged := &parsedGoMod{
		leadingComments:  leading,
		trailingComments: trailing,
		moduleDir:        modDir,
		goDir:            goDir,
		toolchainDir:     toolchainDir,
		requires:         requires,
		excludes:         excludes,
		replaces:         replaces,
		retracts:         retracts,
		tools:            tools,
		godebugs:         godebugs,
		hadBlock:         hadBlock,
		trailingNewline:  b.trailingNewline || o.trailingNewline || t.trailingNewline,
	}

	out := renderGoMod(merged)
	// Self-verify the emitted go.mod parses cleanly with no duplicate keys.
	if _, ok := parseGoMod(out); !ok {
		return nil, false
	}
	return out, true
}

func parseGoMod(data []byte) (*parsedGoMod, bool) {
	return parseGoModInternal(data, false)
}

func parseGoModInternal(data []byte, allowDups bool) (*parsedGoMod, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, false
	}
	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	trailingNL := strings.HasSuffix(normalized, "\n")
	lines := strings.Split(normalized, "\n")
	if trailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	res := &parsedGoMod{
		hadBlock:        map[string]bool{},
		hasFloating:     map[string]bool{},
		trailingNewline: trailingNL,
	}

	seenReq := map[string]struct{}{}
	seenExc := map[string]struct{}{}
	seenRep := map[string]struct{}{}
	seenRet := map[string]struct{}{}
	seenTool := map[string]struct{}{}
	seenGodebug := map[string]struct{}{}

	inBlock := ""
	seenAnyDirective := false
	var pendingComments []string

	flushBlank := func() {
		if len(pendingComments) == 0 {
			return
		}
		if inBlock != "" {
			res.hasFloating[inBlock] = true
		} else if !seenAnyDirective && len(res.leadingComments) == 0 {
			res.leadingComments = append(res.leadingComments, pendingComments...)
		} else {
			res.hasFloatingTop = true
		}
		pendingComments = nil
	}

	parseEntry := func(kind string, args []string, doc []string, comment string) bool {
		switch kind {
		case "require":
			if len(args) != 2 || !isGoModVersion(args[1]) {
				return false
			}
			if !allowDups {
				if _, dup := seenReq[args[0]]; dup {
					return false
				}
			}
			seenReq[args[0]] = struct{}{}
			indirect, extra := splitGoModIndirectComment(comment)
			res.requires = append(res.requires, goModRequire{
				path:         args[0],
				version:      args[1],
				indirect:     indirect,
				extraComment: extra,
				doc:          doc,
			})
			return true

		case "exclude":
			if len(args) != 2 || !isGoModVersion(args[1]) {
				return false
			}
			k := args[0] + "\x00" + args[1]
			if !allowDups {
				if _, dup := seenExc[k]; dup {
					return false
				}
			}
			seenExc[k] = struct{}{}
			res.excludes = append(res.excludes, goModExclude{
				path:    args[0],
				version: args[1],
				doc:     doc,
				comment: comment,
			})
			return true

		case "replace":
			arrow := -1
			for i, a := range args {
				if a == "=>" {
					if arrow >= 0 {
						return false
					}
					arrow = i
				}
			}
			if arrow < 1 || arrow > 2 {
				return false
			}
			right := args[arrow+1:]
			if len(right) < 1 || len(right) > 2 {
				return false
			}
			oldPath := args[0]
			oldVer := ""
			if arrow == 2 {
				if !isGoModVersion(args[1]) {
					return false
				}
				oldVer = args[1]
			}
			newPath := right[0]
			newVer := ""
			if len(right) == 2 {
				if !isGoModVersion(right[1]) {
					return false
				}
				newVer = right[1]
			} else if !isLocalGoModPath(newPath) {
				return false
			}
			k := oldPath + "\x00" + oldVer
			if !allowDups {
				if _, dup := seenRep[k]; dup {
					return false
				}
			}
			seenRep[k] = struct{}{}
			res.replaces = append(res.replaces, goModReplace{
				oldPath:    oldPath,
				oldVersion: oldVer,
				newPath:    newPath,
				newVersion: newVer,
				doc:        doc,
				comment:    comment,
			})
			return true

		case "retract":
			low, high, ok := parseGoModRetractArgs(args)
			if !ok {
				return false
			}
			k := low + "\x00" + high
			if !allowDups {
				if _, dup := seenRet[k]; dup {
					return false
				}
			}
			seenRet[k] = struct{}{}
			res.retracts = append(res.retracts, goModRetract{
				low:     low,
				high:    high,
				doc:     doc,
				comment: comment,
			})
			return true

		case "tool":
			if len(args) != 1 || args[0] == "" {
				return false
			}
			if !allowDups {
				if _, dup := seenTool[args[0]]; dup {
					return false
				}
			}
			seenTool[args[0]] = struct{}{}
			res.tools = append(res.tools, goModTool{
				path:    args[0],
				doc:     doc,
				comment: comment,
			})
			return true

		case "godebug":
			if len(args) != 1 {
				return false
			}
			k, v, hasEq := strings.Cut(args[0], "=")
			if !hasEq || k == "" || v == "" {
				return false
			}
			if !allowDups {
				if _, dup := seenGodebug[k]; dup {
					return false
				}
			}
			seenGodebug[k] = struct{}{}
			res.godebugs = append(res.godebugs, goModGodebug{
				key:     k,
				value:   v,
				doc:     doc,
				comment: comment,
			})
			return true

		default:
			return false
		}
	}

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			flushBlank()
			continue
		}
		if strings.HasPrefix(trimmed, "//") {
			pendingComments = append(pendingComments, trimmed)
			continue
		}
		// Reject C-style block comments which are not valid go.mod syntax.
		if strings.HasPrefix(trimmed, "/*") {
			return nil, false
		}

		tokens, comment, ok := tokenizeGoModLine(trimmed)
		if !ok || len(tokens) == 0 {
			return nil, false
		}

		if inBlock != "" {
			if len(tokens) == 1 && tokens[0] == ")" {
				if len(pendingComments) > 0 || comment != "" {
					res.hasFloating[inBlock] = true
					pendingComments = nil
				}
				inBlock = ""
				continue
			}
			for _, tok := range tokens {
				if tok == "(" || tok == ")" {
					return nil, false
				}
			}
			doc := pendingComments
			pendingComments = nil
			if !parseEntry(inBlock, tokens, doc, comment) {
				return nil, false
			}
			continue
		}

		seenAnyDirective = true
		kind := tokens[0]
		rest := tokens[1:]

		switch kind {
		case "module":
			if res.moduleDir != nil || len(rest) != 1 || rest[0] == "(" || rest[0] == ")" {
				return nil, false
			}
			res.moduleDir = &goModSingle{value: rest[0], doc: pendingComments, comment: comment}
			pendingComments = nil

		case "go":
			if res.goDir != nil || len(rest) != 1 || rest[0] == "(" || rest[0] == ")" {
				return nil, false
			}
			res.goDir = &goModSingle{value: rest[0], doc: pendingComments, comment: comment}
			pendingComments = nil

		case "toolchain":
			if res.toolchainDir != nil || len(rest) != 1 || rest[0] == "(" || rest[0] == ")" {
				return nil, false
			}
			res.toolchainDir = &goModSingle{value: rest[0], doc: pendingComments, comment: comment}
			pendingComments = nil

		case "require", "exclude", "replace", "retract", "tool", "godebug":
			if len(rest) == 1 && rest[0] == "(" {
				if len(pendingComments) > 0 || comment != "" {
					res.hasFloating[kind] = true
					pendingComments = nil
				}
				res.hadBlock[kind] = true
				inBlock = kind
				continue
			}
			if len(rest) == 2 && rest[0] == "(" && rest[1] == ")" {
				if len(pendingComments) > 0 || comment != "" {
					res.hasFloating[kind] = true
					pendingComments = nil
				}
				res.hadBlock[kind] = true
				continue
			}
			for _, tok := range rest {
				if tok == "(" || tok == ")" {
					return nil, false
				}
			}
			doc := pendingComments
			pendingComments = nil
			if !parseEntry(kind, rest, doc, comment) {
				return nil, false
			}

		default:
			// Unknown directive or malformed line; fail safe.
			return nil, false
		}
	}

	if inBlock != "" {
		return nil, false
	}
	if len(pendingComments) > 0 {
		res.trailingComments = append(res.trailingComments, pendingComments...)
	}
	if res.moduleDir == nil {
		return nil, false
	}
	return res, true
}

func tokenizeGoModLine(line string) ([]string, string, bool) {
	var tokens []string
	var comment string
	i := 0
	n := len(line)

	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		if i+1 < n && line[i] == '/' && line[i+1] == '/' {
			comment = strings.TrimSpace(line[i:])
			break
		}
		if i+1 < n && line[i] == '/' && line[i+1] == '*' {
			return nil, "", false
		}
		switch line[i] {
		case '(', ')', '[', ']', ',':
			tokens = append(tokens, line[i:i+1])
			i++
		case '"':
			start := i
			i++
			closed := false
			for i < n {
				if line[i] == '\\' {
					i += 2
					continue
				}
				if line[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, "", false
			}
			unq, err := strconv.Unquote(line[start:i])
			if err != nil {
				return nil, "", false
			}
			tokens = append(tokens, unq)
		case '`':
			start := i
			i++
			closed := false
			for i < n {
				if line[i] == '`' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, "", false
			}
			tokens = append(tokens, line[start+1:i-1])
		default:
			start := i
			for i < n {
				c := line[i]
				if c == ' ' || c == '\t' || c == '(' || c == ')' || c == '[' || c == ']' || c == ',' || c == '"' || c == '`' {
					break
				}
				if c == '/' && i+1 < n && (line[i+1] == '/' || line[i+1] == '*') {
					break
				}
				i++
			}
			if i == start {
				return nil, "", false
			}
			tokens = append(tokens, line[start:i])
		}
	}
	return tokens, comment, true
}

func isGoModVersion(v string) bool {
	return len(v) >= 2 && v[0] == 'v'
}

func isLocalGoModPath(p string) bool {
	if strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") ||
		strings.HasPrefix(p, `.\\`) || strings.HasPrefix(p, `..\\`) || p == "." || p == ".." {
		return true
	}
	// Windows drive path e.g. C:\foo or C:/foo
	if len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '/' || p[2] == '\\') {
		return true
	}
	return false
}

func parseGoModRetractArgs(args []string) (string, string, bool) {
	if len(args) == 1 {
		if !isGoModVersion(args[0]) {
			return "", "", false
		}
		return args[0], "", true
	}
	if len(args) == 5 && args[0] == "[" && args[2] == "," && args[4] == "]" {
		if !isGoModVersion(args[1]) || !isGoModVersion(args[3]) {
			return "", "", false
		}
		return args[1], args[3], true
	}
	return "", "", false
}

func splitGoModIndirectComment(comment string) (bool, string) {
	if comment == "" {
		return false, ""
	}
	body := strings.TrimSpace(strings.TrimPrefix(comment, "//"))
	if body == "indirect" {
		return true, ""
	}
	if strings.HasPrefix(body, "indirect;") {
		rest := strings.TrimSpace(strings.TrimPrefix(body, "indirect;"))
		if rest == "" {
			return true, ""
		}
		return true, "// " + rest
	}
	if strings.HasPrefix(body, "indirect ") || strings.HasPrefix(body, "indirect\t") {
		rest := strings.TrimSpace(body[len("indirect"):])
		if rest == "" {
			return true, ""
		}
		return true, "// " + rest
	}
	return false, comment
}

func formatGoModToken(s string) string {
	if s == "" {
		return `""`
	}
	needsQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c == '"' || c == '`' || c == '(' || c == ')' || c == '[' || c == ']' || c == ',' {
			needsQuote = true
			break
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '/' {
			needsQuote = true
			break
		}
	}
	if needsQuote {
		return strconv.Quote(s)
	}
	return s
}

func mergeString3(base, ours, theirs string) (string, bool) {
	switch {
	case ours == theirs:
		return ours, true
	case base == ours:
		return theirs, true
	case base == theirs:
		return ours, true
	default:
		return "", false
	}
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mergeStringSlice3(base, ours, theirs []string) ([]string, bool) {
	switch {
	case stringSlicesEqual(ours, theirs):
		return append([]string(nil), ours...), true
	case stringSlicesEqual(base, ours):
		return append([]string(nil), theirs...), true
	case stringSlicesEqual(base, theirs):
		return append([]string(nil), ours...), true
	default:
		return nil, false
	}
}

func goModSingleEqual(a, b *goModSingle) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.value == b.value && a.comment == b.comment && stringSlicesEqual(a.doc, b.doc)
}

func mergeGoModSingle(base, ours, theirs *goModSingle) (*goModSingle, bool) {
	if goModSingleEqual(ours, theirs) {
		return ours, true
	}
	if goModSingleEqual(base, ours) {
		return theirs, true
	}
	if goModSingleEqual(base, theirs) {
		return ours, true
	}
	if base == nil || ours == nil || theirs == nil {
		return nil, false
	}
	val, ok := mergeString3(base.value, ours.value, theirs.value)
	if !ok {
		return nil, false
	}
	doc, ok := mergeStringSlice3(base.doc, ours.doc, theirs.doc)
	if !ok {
		return nil, false
	}
	comment, ok := mergeString3(base.comment, ours.comment, theirs.comment)
	if !ok {
		return nil, false
	}
	return &goModSingle{value: val, doc: doc, comment: comment}, true
}

func goModRequireEqual(a, b goModRequire) bool {
	return a.path == b.path && a.version == b.version && a.indirect == b.indirect &&
		a.extraComment == b.extraComment && stringSlicesEqual(a.doc, b.doc)
}

func mergeGoModRequires(b, o, t *parsedGoMod) ([]goModRequire, bool) {
	if b.hasFloating["require"] || o.hasFloating["require"] || t.hasFloating["require"] {
		return nil, false
	}

	bMap := make(map[string]goModRequire, len(b.requires))
	for _, r := range b.requires {
		bMap[r.path] = r
	}
	oMap := make(map[string]goModRequire, len(o.requires))
	for _, r := range o.requires {
		oMap[r.path] = r
	}
	tMap := make(map[string]goModRequire, len(t.requires))
	for _, r := range t.requires {
		tMap[r.path] = r
	}

	keys := map[string]struct{}{}
	for k := range bMap {
		keys[k] = struct{}{}
	}
	for k := range oMap {
		keys[k] = struct{}{}
	}
	for k := range tMap {
		keys[k] = struct{}{}
	}

	var merged []goModRequire
	for k := range keys {
		br, inB := bMap[k]
		or, inO := oMap[k]
		tr, inT := tMap[k]

		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if !goModRequireEqual(br, tr) {
				return nil, false
			}
		case inB && inO && !inT:
			if !goModRequireEqual(br, or) {
				return nil, false
			}
		case inB && inO && inT:
			ver, ok := mergeString3(br.version, or.version, tr.version)
			if !ok {
				return nil, false
			}
			var ind bool
			switch {
			case or.indirect == tr.indirect:
				ind = or.indirect
			case br.indirect == or.indirect:
				ind = tr.indirect
			case br.indirect == tr.indirect:
				ind = or.indirect
			default:
				return nil, false
			}
			extra, ok := mergeString3(br.extraComment, or.extraComment, tr.extraComment)
			if !ok {
				return nil, false
			}
			doc, ok := mergeStringSlice3(br.doc, or.doc, tr.doc)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModRequire{
				path:         k,
				version:      ver,
				indirect:     ind,
				extraComment: extra,
				doc:          doc,
			})
		case !inB && inO && !inT:
			merged = append(merged, or)
		case !inB && !inO && inT:
			merged = append(merged, tr)
		case !inB && inO && inT:
			if or.version != tr.version {
				return nil, false
			}
			// If both sides added the exact same module+version and one promoted it to direct, direct wins.
			ind := or.indirect && tr.indirect
			extra, ok := mergeString3("", or.extraComment, tr.extraComment)
			if !ok {
				return nil, false
			}
			doc, ok := mergeStringSlice3(nil, or.doc, tr.doc)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModRequire{
				path:         k,
				version:      or.version,
				indirect:     ind,
				extraComment: extra,
				doc:          doc,
			})
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		return merged[i].path < merged[j].path
	})
	return merged, true
}

func mergeGoModExcludes(b, o, t *parsedGoMod) ([]goModExclude, bool) {
	if b.hasFloating["exclude"] || o.hasFloating["exclude"] || t.hasFloating["exclude"] {
		return nil, false
	}
	keyOf := func(e goModExclude) string { return e.path + "\x00" + e.version }
	eq := func(a, c goModExclude) bool {
		return a.path == c.path && a.version == c.version && a.comment == c.comment && stringSlicesEqual(a.doc, c.doc)
	}
	bMap := map[string]goModExclude{}
	for _, e := range b.excludes {
		bMap[keyOf(e)] = e
	}
	oMap := map[string]goModExclude{}
	for _, e := range o.excludes {
		oMap[keyOf(e)] = e
	}
	tMap := map[string]goModExclude{}
	for _, e := range t.excludes {
		tMap[keyOf(e)] = e
	}
	keys := map[string]struct{}{}
	for k := range bMap {
		keys[k] = struct{}{}
	}
	for k := range oMap {
		keys[k] = struct{}{}
	}
	for k := range tMap {
		keys[k] = struct{}{}
	}

	var merged []goModExclude
	for k := range keys {
		be, inB := bMap[k]
		oe, inO := oMap[k]
		te, inT := tMap[k]
		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if !eq(be, te) {
				return nil, false
			}
		case inB && inO && !inT:
			if !eq(be, oe) {
				return nil, false
			}
		case inB && inO && inT:
			doc, ok := mergeStringSlice3(be.doc, oe.doc, te.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3(be.comment, oe.comment, te.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModExclude{path: be.path, version: be.version, doc: doc, comment: comment})
		case !inB && inO && !inT:
			merged = append(merged, oe)
		case !inB && !inO && inT:
			merged = append(merged, te)
		case !inB && inO && inT:
			doc, ok := mergeStringSlice3(nil, oe.doc, te.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3("", oe.comment, te.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModExclude{path: oe.path, version: oe.version, doc: doc, comment: comment})
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].path != merged[j].path {
			return merged[i].path < merged[j].path
		}
		return merged[i].version < merged[j].version
	})
	return merged, true
}

func mergeGoModReplaces(b, o, t *parsedGoMod) ([]goModReplace, bool) {
	if b.hasFloating["replace"] || o.hasFloating["replace"] || t.hasFloating["replace"] {
		return nil, false
	}
	keyOf := func(r goModReplace) string { return r.oldPath + "\x00" + r.oldVersion }
	targetOf := func(r goModReplace) string { return r.newPath + "\x00" + r.newVersion }
	eq := func(a, c goModReplace) bool {
		return a.oldPath == c.oldPath && a.oldVersion == c.oldVersion &&
			a.newPath == c.newPath && a.newVersion == c.newVersion &&
			a.comment == c.comment && stringSlicesEqual(a.doc, c.doc)
	}
	bMap := map[string]goModReplace{}
	for _, r := range b.replaces {
		bMap[keyOf(r)] = r
	}
	oMap := map[string]goModReplace{}
	for _, r := range o.replaces {
		oMap[keyOf(r)] = r
	}
	tMap := map[string]goModReplace{}
	for _, r := range t.replaces {
		tMap[keyOf(r)] = r
	}
	keys := map[string]struct{}{}
	for k := range bMap {
		keys[k] = struct{}{}
	}
	for k := range oMap {
		keys[k] = struct{}{}
	}
	for k := range tMap {
		keys[k] = struct{}{}
	}

	var merged []goModReplace
	for k := range keys {
		br, inB := bMap[k]
		or, inO := oMap[k]
		tr, inT := tMap[k]
		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if !eq(br, tr) {
				return nil, false
			}
		case inB && inO && !inT:
			if !eq(br, or) {
				return nil, false
			}
		case inB && inO && inT:
			tgt, ok := mergeString3(targetOf(br), targetOf(or), targetOf(tr))
			if !ok {
				return nil, false
			}
			newPath, newVer, _ := strings.Cut(tgt, "\x00")
			doc, ok := mergeStringSlice3(br.doc, or.doc, tr.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3(br.comment, or.comment, tr.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModReplace{
				oldPath:    br.oldPath,
				oldVersion: br.oldVersion,
				newPath:    newPath,
				newVersion: newVer,
				doc:        doc,
				comment:    comment,
			})
		case !inB && inO && !inT:
			merged = append(merged, or)
		case !inB && !inO && inT:
			merged = append(merged, tr)
		case !inB && inO && inT:
			if targetOf(or) != targetOf(tr) {
				return nil, false
			}
			doc, ok := mergeStringSlice3(nil, or.doc, tr.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3("", or.comment, tr.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModReplace{
				oldPath:    or.oldPath,
				oldVersion: or.oldVersion,
				newPath:    or.newPath,
				newVersion: or.newVersion,
				doc:        doc,
				comment:    comment,
			})
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].oldPath != merged[j].oldPath {
			return merged[i].oldPath < merged[j].oldPath
		}
		return merged[i].oldVersion < merged[j].oldVersion
	})
	return merged, true
}

func mergeGoModRetracts(b, o, t *parsedGoMod) ([]goModRetract, bool) {
	if b.hasFloating["retract"] || o.hasFloating["retract"] || t.hasFloating["retract"] {
		return nil, false
	}
	keyOf := func(r goModRetract) string { return r.low + "\x00" + r.high }
	eq := func(a, c goModRetract) bool {
		return a.low == c.low && a.high == c.high && a.comment == c.comment && stringSlicesEqual(a.doc, c.doc)
	}
	bMap := map[string]goModRetract{}
	for _, r := range b.retracts {
		bMap[keyOf(r)] = r
	}
	oMap := map[string]goModRetract{}
	for _, r := range o.retracts {
		oMap[keyOf(r)] = r
	}
	tMap := map[string]goModRetract{}
	for _, r := range t.retracts {
		tMap[keyOf(r)] = r
	}
	keys := map[string]struct{}{}
	for k := range bMap {
		keys[k] = struct{}{}
	}
	for k := range oMap {
		keys[k] = struct{}{}
	}
	for k := range tMap {
		keys[k] = struct{}{}
	}

	var merged []goModRetract
	for k := range keys {
		br, inB := bMap[k]
		or, inO := oMap[k]
		tr, inT := tMap[k]
		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if !eq(br, tr) {
				return nil, false
			}
		case inB && inO && !inT:
			if !eq(br, or) {
				return nil, false
			}
		case inB && inO && inT:
			doc, ok := mergeStringSlice3(br.doc, or.doc, tr.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3(br.comment, or.comment, tr.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModRetract{low: br.low, high: br.high, doc: doc, comment: comment})
		case !inB && inO && !inT:
			merged = append(merged, or)
		case !inB && !inO && inT:
			merged = append(merged, tr)
		case !inB && inO && inT:
			doc, ok := mergeStringSlice3(nil, or.doc, tr.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3("", or.comment, tr.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModRetract{low: or.low, high: or.high, doc: doc, comment: comment})
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].low != merged[j].low {
			return merged[i].low < merged[j].low
		}
		return merged[i].high < merged[j].high
	})
	return merged, true
}

func mergeGoModTools(b, o, t *parsedGoMod) ([]goModTool, bool) {
	if b.hasFloating["tool"] || o.hasFloating["tool"] || t.hasFloating["tool"] {
		return nil, false
	}
	eq := func(a, c goModTool) bool {
		return a.path == c.path && a.comment == c.comment && stringSlicesEqual(a.doc, c.doc)
	}
	bMap := map[string]goModTool{}
	for _, x := range b.tools {
		bMap[x.path] = x
	}
	oMap := map[string]goModTool{}
	for _, x := range o.tools {
		oMap[x.path] = x
	}
	tMap := map[string]goModTool{}
	for _, x := range t.tools {
		tMap[x.path] = x
	}
	keys := map[string]struct{}{}
	for k := range bMap {
		keys[k] = struct{}{}
	}
	for k := range oMap {
		keys[k] = struct{}{}
	}
	for k := range tMap {
		keys[k] = struct{}{}
	}

	var merged []goModTool
	for k := range keys {
		bx, inB := bMap[k]
		ox, inO := oMap[k]
		tx, inT := tMap[k]
		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if !eq(bx, tx) {
				return nil, false
			}
		case inB && inO && !inT:
			if !eq(bx, ox) {
				return nil, false
			}
		case inB && inO && inT:
			doc, ok := mergeStringSlice3(bx.doc, ox.doc, tx.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3(bx.comment, ox.comment, tx.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModTool{path: k, doc: doc, comment: comment})
		case !inB && inO && !inT:
			merged = append(merged, ox)
		case !inB && !inO && inT:
			merged = append(merged, tx)
		case !inB && inO && inT:
			doc, ok := mergeStringSlice3(nil, ox.doc, tx.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3("", ox.comment, tx.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModTool{path: k, doc: doc, comment: comment})
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].path < merged[j].path
	})
	return merged, true
}

func mergeGoModGodebugs(b, o, t *parsedGoMod) ([]goModGodebug, bool) {
	if b.hasFloating["godebug"] || o.hasFloating["godebug"] || t.hasFloating["godebug"] {
		return nil, false
	}
	eq := func(a, c goModGodebug) bool {
		return a.key == c.key && a.value == c.value && a.comment == c.comment && stringSlicesEqual(a.doc, c.doc)
	}
	bMap := map[string]goModGodebug{}
	for _, x := range b.godebugs {
		bMap[x.key] = x
	}
	oMap := map[string]goModGodebug{}
	for _, x := range o.godebugs {
		oMap[x.key] = x
	}
	tMap := map[string]goModGodebug{}
	for _, x := range t.godebugs {
		tMap[x.key] = x
	}
	keys := map[string]struct{}{}
	for k := range bMap {
		keys[k] = struct{}{}
	}
	for k := range oMap {
		keys[k] = struct{}{}
	}
	for k := range tMap {
		keys[k] = struct{}{}
	}

	var merged []goModGodebug
	for k := range keys {
		bx, inB := bMap[k]
		ox, inO := oMap[k]
		tx, inT := tMap[k]
		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if !eq(bx, tx) {
				return nil, false
			}
		case inB && inO && !inT:
			if !eq(bx, ox) {
				return nil, false
			}
		case inB && inO && inT:
			val, ok := mergeString3(bx.value, ox.value, tx.value)
			if !ok {
				return nil, false
			}
			doc, ok := mergeStringSlice3(bx.doc, ox.doc, tx.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3(bx.comment, ox.comment, tx.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModGodebug{key: k, value: val, doc: doc, comment: comment})
		case !inB && inO && !inT:
			merged = append(merged, ox)
		case !inB && !inO && inT:
			merged = append(merged, tx)
		case !inB && inO && inT:
			if ox.value != tx.value {
				return nil, false
			}
			doc, ok := mergeStringSlice3(nil, ox.doc, tx.doc)
			if !ok {
				return nil, false
			}
			comment, ok := mergeString3("", ox.comment, tx.comment)
			if !ok {
				return nil, false
			}
			merged = append(merged, goModGodebug{key: k, value: ox.value, doc: doc, comment: comment})
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].key < merged[j].key
	})
	return merged, true
}

func renderGoMod(m *parsedGoMod) []byte {
	var blocks []string

	if len(m.leadingComments) > 0 {
		blocks = append(blocks, strings.Join(m.leadingComments, "\n"))
	}

	writeSingle := func(keyword string, s *goModSingle) string {
		var sb strings.Builder
		for _, dl := range s.doc {
			sb.WriteString(dl)
			sb.WriteByte('\n')
		}
		sb.WriteString(keyword)
		sb.WriteByte(' ')
		sb.WriteString(formatGoModToken(s.value))
		if s.comment != "" {
			sb.WriteByte(' ')
			sb.WriteString(s.comment)
		}
		return sb.String()
	}

	blocks = append(blocks, writeSingle("module", m.moduleDir))
	if m.goDir != nil {
		blocks = append(blocks, writeSingle("go", m.goDir))
	}
	if m.toolchainDir != nil {
		blocks = append(blocks, writeSingle("toolchain", m.toolchainDir))
	}

	if len(m.godebugs) > 0 {
		blocks = append(blocks, renderGoModList("godebug", m.hadBlock["godebug"], len(m.godebugs), func(i int) ([]string, string, string) {
			g := m.godebugs[i]
			return g.doc, formatGoModToken(g.key + "=" + g.value), g.comment
		}))
	}

	// Render direct requires then indirect requires (matching `go mod tidy` canonical layout).
	var directReqs, indirectReqs []goModRequire
	for _, r := range m.requires {
		if r.indirect {
			indirectReqs = append(indirectReqs, r)
		} else {
			directReqs = append(directReqs, r)
		}
	}
	formatReqComment := func(r goModRequire) string {
		if !r.indirect {
			return r.extraComment
		}
		if r.extraComment == "" {
			return "// indirect"
		}
		return "// indirect; " + strings.TrimSpace(strings.TrimPrefix(r.extraComment, "//"))
	}
	if len(directReqs) > 0 {
		blocks = append(blocks, renderGoModList("require", m.hadBlock["require"], len(directReqs), func(i int) ([]string, string, string) {
			r := directReqs[i]
			return r.doc, formatGoModToken(r.path) + " " + r.version, formatReqComment(r)
		}))
	}
	if len(indirectReqs) > 0 {
		blocks = append(blocks, renderGoModList("require", m.hadBlock["require"] || len(directReqs) > 0, len(indirectReqs), func(i int) ([]string, string, string) {
			r := indirectReqs[i]
			return r.doc, formatGoModToken(r.path) + " " + r.version, formatReqComment(r)
		}))
	}

	if len(m.excludes) > 0 {
		blocks = append(blocks, renderGoModList("exclude", m.hadBlock["exclude"], len(m.excludes), func(i int) ([]string, string, string) {
			e := m.excludes[i]
			return e.doc, formatGoModToken(e.path) + " " + e.version, e.comment
		}))
	}

	if len(m.replaces) > 0 {
		blocks = append(blocks, renderGoModList("replace", m.hadBlock["replace"], len(m.replaces), func(i int) ([]string, string, string) {
			r := m.replaces[i]
			left := formatGoModToken(r.oldPath)
			if r.oldVersion != "" {
				left += " " + r.oldVersion
			}
			right := formatGoModToken(r.newPath)
			if r.newVersion != "" {
				right += " " + r.newVersion
			}
			return r.doc, left + " => " + right, r.comment
		}))
	}

	if len(m.retracts) > 0 {
		blocks = append(blocks, renderGoModList("retract", m.hadBlock["retract"], len(m.retracts), func(i int) ([]string, string, string) {
			r := m.retracts[i]
			spec := r.low
			if r.high != "" {
				spec = "[" + r.low + ", " + r.high + "]"
			}
			return r.doc, spec, r.comment
		}))
	}

	if len(m.tools) > 0 {
		blocks = append(blocks, renderGoModList("tool", m.hadBlock["tool"], len(m.tools), func(i int) ([]string, string, string) {
			t := m.tools[i]
			return t.doc, formatGoModToken(t.path), t.comment
		}))
	}

	if len(m.trailingComments) > 0 {
		blocks = append(blocks, strings.Join(m.trailingComments, "\n"))
	}

	out := strings.Join(blocks, "\n\n")
	if m.trailingNewline {
		out += "\n"
	}
	return []byte(out)
}

func renderGoModList(keyword string, preferBlock bool, n int, item func(int) (doc []string, body string, comment string)) string {
	if n == 1 && !preferBlock {
		doc, body, comment := item(0)
		var sb strings.Builder
		for _, dl := range doc {
			sb.WriteString(dl)
			sb.WriteByte('\n')
		}
		sb.WriteString(keyword)
		sb.WriteByte(' ')
		sb.WriteString(body)
		if comment != "" {
			sb.WriteByte(' ')
			sb.WriteString(comment)
		}
		return sb.String()
	}

	var sb strings.Builder
	sb.WriteString(keyword)
	sb.WriteString(" (\n")
	for i := 0; i < n; i++ {
		doc, body, comment := item(i)
		for _, dl := range doc {
			sb.WriteByte('\t')
			sb.WriteString(dl)
			sb.WriteByte('\n')
		}
		sb.WriteByte('\t')
		sb.WriteString(body)
		if comment != "" {
			sb.WriteByte(' ')
			sb.WriteString(comment)
		}
		sb.WriteByte('\n')
	}
	sb.WriteByte(')')
	return sb.String()
}

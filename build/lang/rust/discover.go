package rust

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/langutil"
)

// --- Rust (Cargo workspaces + local path & workspace dependency DAG) ---

var (
	// Matches include_str!("..."), include_bytes!("..."), include!("...") including multiline formatting, optional trailing comma, and raw strings r#"..."#.
	rustIncludeMacroRe = regexp.MustCompile(`\b(?:include_str|include_bytes|include)!\s*\(\s*(?:r(#*)"([^"]+)"#*|"([^"]+)")\s*,?\s*\)`)
	// Matches include_*(concat!(env!("CARGO_MANIFEST_DIR"), "/...")) including multiline formatting and optional trailing commas.
	rustIncludeManifestRe = regexp.MustCompile(`\b(?:include_str|include_bytes|include)!\s*\(\s*concat!\s*\(\s*env!\s*\(\s*"CARGO_MANIFEST_DIR"\s*\)\s*,\s*"([^"]+)"\s*,?\s*\)\s*,?\s*\)`)
	// Matches cargo:rerun-if-changed=... and cargo::rerun-if-changed=...
	cargoRerunIfChangedRe = regexp.MustCompile(`cargo::?rerun-if-changed=([^\r\n"'\\}]+)`)
)

type cargoDepRef struct {
	name      string
	pkgName   string
	path      string
	workspace bool
}

type cargoManifest struct {
	relDir        string
	absDir        string
	cargoTomlRel  string
	hasPackage    bool
	hasWorkspace  bool
	packageName   string
	buildScript   string
	buildDisabled bool
	workspaceDeps map[string]string // depName -> path relative to workspace Cargo.toml dir
	patchDeps     map[string]string // depName -> local override path from [patch.*]
	normalDeps    []cargoDepRef
	devDeps       []cargoDepRef
}

func parseCargoToml(relDir, absDir, raw string) cargoManifest {
	m := cargoManifest{
		relDir:        relDir,
		absDir:        absDir,
		cargoTomlRel:  langutil.JoinRel(relDir, "Cargo.toml"),
		workspaceDeps: make(map[string]string),
		patchDeps:     make(map[string]string),
	}

	// Join multi-line inline tables `{ ... }` so each assignment is a single logical line.
	logicalLines := joinTOMLLogicalLines(raw)

	section := ""
	subtableKind := "" // "ws", "patch", "normal", "dev"
	subtableDep := cargoDepRef{}
	hasSubtableDep := false

	// Track dotted-key properties (e.g. `foo.workspace = true`, `foo.path = "../foo"`) within a table.
	dottedDeps := make(map[string]*cargoDepRef)
	dottedKind := ""

	flushSubtable := func() {
		if !hasSubtableDep {
			return
		}
		switch subtableKind {
		case "ws":
			if subtableDep.path != "" && subtableDep.name != "" {
				m.workspaceDeps[subtableDep.name] = subtableDep.path
			}
		case "patch":
			if subtableDep.path != "" && subtableDep.name != "" {
				key := subtableDep.pkgName
				if key == "" {
					key = subtableDep.name
				}
				m.patchDeps[key] = subtableDep.path
				m.patchDeps[subtableDep.name] = subtableDep.path
			}
		case "normal":
			if subtableDep.name != "" {
				m.normalDeps = append(m.normalDeps, subtableDep)
			}
		case "dev":
			if subtableDep.name != "" {
				m.devDeps = append(m.devDeps, subtableDep)
			}
		}
		subtableKind = ""
		subtableDep = cargoDepRef{}
		hasSubtableDep = false
	}

	flushDotted := func() {
		if len(dottedDeps) == 0 {
			return
		}
		names := make([]string, 0, len(dottedDeps))
		for k := range dottedDeps {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			ref := dottedDeps[k]
			switch dottedKind {
			case "ws":
				if ref.path != "" {
					m.workspaceDeps[ref.name] = ref.path
				}
			case "patch":
				if ref.path != "" {
					key := ref.pkgName
					if key == "" {
						key = ref.name
					}
					m.patchDeps[key] = ref.path
					m.patchDeps[ref.name] = ref.path
				}
			case "normal":
				m.normalDeps = append(m.normalDeps, *ref)
			case "dev":
				m.devDeps = append(m.devDeps, *ref)
			}
		}
		dottedDeps = make(map[string]*cargoDepRef)
		dottedKind = ""
	}

	for _, line := range logicalLines {
		line = strings.TrimSpace(stripTOMLComment(line))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			flushSubtable()
			flushDotted()
			if strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]") {
				section = strings.TrimSpace(line[2 : len(line)-2])
				continue
			}
			if strings.HasSuffix(line, "]") {
				section = strings.TrimSpace(line[1 : len(line)-1])
				switch section {
				case "package":
					m.hasPackage = true
				case "workspace":
					m.hasWorkspace = true
				default:
					if strings.HasPrefix(section, "workspace.") {
						m.hasWorkspace = true
					}
					if kind, depName, ok := classifyCargoSubtable(section); ok {
						subtableKind = kind
						subtableDep = cargoDepRef{name: depName}
						hasSubtableDep = true
					}
				}
				continue
			}
		}

		eqIdx := findTOMLEquals(line)
		if eqIdx <= 0 {
			continue
		}
		lhs := strings.TrimSpace(line[:eqIdx])
		rhs := strings.TrimSpace(line[eqIdx+1:])

		if section == "package" {
			key := unquoteTOMLKey(lhs)
			switch key {
			case "name":
				if v, ok := parseTOMLString(rhs); ok {
					m.packageName = v
				}
			case "build":
				if rhs == "false" {
					m.buildDisabled = true
				} else if v, ok := parseTOMLString(rhs); ok {
					m.buildScript = v
				}
			}
			continue
		}

		if hasSubtableDep {
			key := unquoteTOMLKey(lhs)
			switch key {
			case "path":
				if v, ok := parseTOMLString(rhs); ok {
					subtableDep.path = v
				}
			case "workspace":
				if rhs == "true" {
					subtableDep.workspace = true
				}
			case "package":
				if v, ok := parseTOMLString(rhs); ok {
					subtableDep.pkgName = v
				}
			}
			continue
		}

		tableKind := classifyCargoDepTable(section)
		if tableKind == "" {
			continue
		}

		// Dotted key inside a dependency table: e.g. `foo.workspace = true` or `foo.path = "../foo"`.
		if depKey, prop, isDotted := splitTOMLDottedKey(lhs); isDotted {
			dottedKind = tableKind
			ref, ok := dottedDeps[depKey]
			if !ok {
				ref = &cargoDepRef{name: depKey}
				dottedDeps[depKey] = ref
			}
			switch prop {
			case "path":
				if v, ok := parseTOMLString(rhs); ok {
					ref.path = v
				}
			case "workspace":
				if rhs == "true" {
					ref.workspace = true
				}
			case "package":
				if v, ok := parseTOMLString(rhs); ok {
					ref.pkgName = v
				}
			}
			continue
		}

		depKey := unquoteTOMLKey(lhs)
		var ref cargoDepRef
		if strings.HasPrefix(rhs, "{") && strings.HasSuffix(rhs, "}") {
			ref = parseTOMLInlineDepTable(depKey, rhs[1:len(rhs)-1])
		} else if _, ok := parseTOMLString(rhs); ok {
			ref = cargoDepRef{name: depKey}
		} else {
			continue
		}
		switch tableKind {
		case "ws":
			if ref.path != "" {
				m.workspaceDeps[ref.name] = ref.path
			}
		case "patch":
			if ref.path != "" {
				key := ref.pkgName
				if key == "" {
					key = ref.name
				}
				m.patchDeps[key] = ref.path
				m.patchDeps[ref.name] = ref.path
			}
		case "normal":
			m.normalDeps = append(m.normalDeps, ref)
		case "dev":
			m.devDeps = append(m.devDeps, ref)
		}
	}

	flushSubtable()
	flushDotted()
	return m
}

func splitTOMLSectionPath(section string) []string {
	var parts []string
	start := 0
	inQuote := byte(0)
	for i := 0; i < len(section); i++ {
		c := section[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(section) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
		} else if c == '.' {
			parts = append(parts, unquoteTOMLKey(section[start:i]))
			start = i + 1
		}
	}
	if start <= len(section) {
		parts = append(parts, unquoteTOMLKey(section[start:]))
	}
	return parts
}

func classifyCargoDepTable(section string) string {
	switch section {
	case "workspace.dependencies":
		return "ws"
	case "dependencies", "build-dependencies":
		return "normal"
	case "dev-dependencies":
		return "dev"
	}
	segs := splitTOMLSectionPath(section)
	if len(segs) == 2 && segs[0] == "patch" && segs[1] != "" {
		return "patch"
	}
	if strings.HasPrefix(section, "target.") {
		if strings.HasSuffix(section, ".dependencies") || strings.HasSuffix(section, ".build-dependencies") {
			return "normal"
		}
		if strings.HasSuffix(section, ".dev-dependencies") {
			return "dev"
		}
	}
	return ""
}

func classifyCargoSubtable(section string) (kind string, depName string, ok bool) {
	if strings.HasPrefix(section, "workspace.dependencies.") {
		return "ws", unquoteTOMLKey(strings.TrimPrefix(section, "workspace.dependencies.")), true
	}
	segs := splitTOMLSectionPath(section)
	if len(segs) == 3 && segs[0] == "patch" && segs[2] != "" {
		return "patch", segs[2], true
	}
	if strings.HasPrefix(section, "dependencies.") {
		return "normal", unquoteTOMLKey(strings.TrimPrefix(section, "dependencies.")), true
	}
	if strings.HasPrefix(section, "build-dependencies.") {
		return "normal", unquoteTOMLKey(strings.TrimPrefix(section, "build-dependencies.")), true
	}
	if strings.HasPrefix(section, "dev-dependencies.") {
		return "dev", unquoteTOMLKey(strings.TrimPrefix(section, "dev-dependencies.")), true
	}
	if strings.HasPrefix(section, "target.") {
		for _, marker := range []struct {
			needle string
			kind   string
		}{
			{".dependencies.", "normal"},
			{".build-dependencies.", "normal"},
			{".dev-dependencies.", "dev"},
		} {
			if idx := strings.LastIndex(section, marker.needle); idx >= 0 {
				rest := section[idx+len(marker.needle):]
				if rest != "" {
					return marker.kind, unquoteTOMLKey(rest), true
				}
			}
		}
	}
	return "", "", false
}

func joinTOMLLogicalLines(raw string) []string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []string
	var buf strings.Builder
	braceDepth := 0
	for _, ln := range lines {
		cleaned := stripTOMLComment(ln)
		if braceDepth > 0 {
			buf.WriteByte(' ')
			buf.WriteString(strings.TrimSpace(cleaned))
		} else {
			buf.Reset()
			buf.WriteString(cleaned)
		}
		braceDepth += countTOMLBraceDelta(cleaned)
		if braceDepth < 0 {
			braceDepth = 0
		}
		if braceDepth == 0 {
			out = append(out, buf.String())
			buf.Reset()
		}
	}
	if buf.Len() > 0 {
		out = append(out, buf.String())
	}
	return out
}

func countTOMLBraceDelta(s string) int {
	delta := 0
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
		} else if c == '{' {
			delta++
		} else if c == '}' {
			delta--
		}
	}
	return delta
}

func stripTOMLComment(s string) string {
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
		} else if c == '#' {
			return s[:i]
		}
	}
	return s
}

func findTOMLEquals(s string) int {
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
		} else if c == '=' {
			return i
		}
	}
	return -1
}

func splitTOMLDottedKey(lhs string) (string, string, bool) {
	inQuote := byte(0)
	for i := 0; i < len(lhs); i++ {
		c := lhs[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(lhs) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
		} else if c == '.' {
			return unquoteTOMLKey(strings.TrimSpace(lhs[:i])), unquoteTOMLKey(strings.TrimSpace(lhs[i+1:])), true
		}
	}
	return "", "", false
}

func unquoteTOMLKey(k string) string {
	k = strings.TrimSpace(k)
	if len(k) >= 2 && ((k[0] == '"' && k[len(k)-1] == '"') || (k[0] == '\'' && k[len(k)-1] == '\'')) {
		return k[1 : len(k)-1]
	}
	return k
}

func parseTOMLString(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1], true
	}
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return v[1 : len(v)-1], true
	}
	return "", false
}

func parseTOMLInlineDepTable(depKey, body string) cargoDepRef {
	ref := cargoDepRef{name: depKey}
	// Split top-level commas outside quotes and nested brackets/braces.
	var parts []string
	start := 0
	depth := 0
	inQuote := byte(0)
	for i := 0; i < len(body); i++ {
		c := body[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(body) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inQuote = c
		case '[', '{':
			depth++
		case ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, body[start:i])
				start = i + 1
			}
		}
	}
	if start < len(body) {
		parts = append(parts, body[start:])
	}
	for _, part := range parts {
		eq := findTOMLEquals(part)
		if eq <= 0 {
			continue
		}
		k := unquoteTOMLKey(part[:eq])
		v := strings.TrimSpace(part[eq+1:])
		switch k {
		case "path":
			if s, ok := parseTOMLString(v); ok {
				ref.path = s
			}
		case "workspace":
			if v == "true" {
				ref.workspace = true
			}
		case "package":
			if s, ok := parseTOMLString(v); ok {
				ref.pkgName = s
			}
		}
	}
	return ref
}

func ancestorRelDirs(relDir string) []string {
	var out []string
	cur := langutil.CleanRel(relDir)
	for {
		out = append(out, cur)
		if cur == "" {
			break
		}
		parent := filepath.ToSlash(filepath.Dir(cur))
		if parent == "." || parent == cur {
			cur = ""
		} else {
			cur = langutil.CleanRel(parent)
		}
	}
	return out
}

func resolveWithinWorkspace(workspaceRoot, absPath string) (string, bool) {
	cleaned := filepath.Clean(absPath)
	rel, err := filepath.Rel(workspaceRoot, cleaned)
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return langutil.CleanRel(rel), true
}

func collectRustExtraInputs(workspaceRoot, crateDirAbs string, rsFiles []string, buildScriptRel string, buildDisabled bool) (extraAll []string, extraNonTest []string) {
	seenAll := make(map[string]bool)
	seenNonTest := make(map[string]bool)
	addFile := func(absPath string, isNonTest bool) {
		info, err := os.Stat(absPath)
		if err != nil {
			return
		}
		if info.IsDir() {
			_ = filepath.WalkDir(absPath, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() {
					if p != absPath && (langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "target") {
						return filepath.SkipDir
					}
					return nil
				}
				if rel, ok := resolveWithinWorkspace(workspaceRoot, p); ok && rel != "" {
					if !seenAll[rel] {
						seenAll[rel] = true
						extraAll = append(extraAll, rel)
					}
					if isNonTest && !seenNonTest[rel] {
						seenNonTest[rel] = true
						extraNonTest = append(extraNonTest, rel)
					}
				}
				return nil
			})
			return
		}
		if rel, ok := resolveWithinWorkspace(workspaceRoot, absPath); ok && rel != "" {
			if !seenAll[rel] {
				seenAll[rel] = true
				extraAll = append(extraAll, rel)
			}
			if isNonTest && !seenNonTest[rel] {
				seenNonTest[rel] = true
				extraNonTest = append(extraNonTest, rel)
			}
		}
	}

	for _, f := range rsFiles {
		rsAbs := filepath.Join(workspaceRoot, filepath.FromSlash(f))
		raw, err := os.ReadFile(rsAbs)
		if err != nil {
			continue
		}
		isNonTest := !strings.Contains(f, "/tests/") && !strings.HasSuffix(f, "_test.rs")
		src := string(raw)
		rsDir := filepath.Dir(rsAbs)
		for _, m := range rustIncludeMacroRe.FindAllStringSubmatch(src, -1) {
			incPath := m[2]
			if incPath == "" {
				incPath = m[3]
			}
			if incPath == "" {
				continue
			}
			addFile(filepath.Join(rsDir, filepath.FromSlash(incPath)), isNonTest)
		}
		for _, m := range rustIncludeManifestRe.FindAllStringSubmatch(src, -1) {
			incPath := strings.TrimPrefix(m[1], "/")
			if incPath == "" {
				continue
			}
			addFile(filepath.Join(crateDirAbs, filepath.FromSlash(incPath)), isNonTest)
		}
	}

	// Scan build.rs (or custom build script) for cargo:rerun-if-changed= paths.
	// Per Cargo's default rule, if a build script exists and emits NO static
	// `cargo:rerun-if-changed=` (or `cargo::rerun-if-changed=`) directives — or
	// emits a dynamic `{...}` directive we cannot statically resolve — Cargo
	// re-runs the build script whenever ANY file inside the crate changes, so
	// conservatively include all non-target/ files in the crate directory.
	if !buildDisabled {
		buildCandidates := []string{filepath.Join(crateDirAbs, "build.rs")}
		if buildScriptRel != "" && buildScriptRel != "build.rs" {
			buildCandidates = append(buildCandidates, filepath.Join(crateDirAbs, filepath.FromSlash(buildScriptRel)))
		}
		includeAllCrateFiles := false
		for _, bAbs := range buildCandidates {
			raw, err := os.ReadFile(bAbs)
			if err != nil {
				continue
			}
			addFile(bAbs, true)
			matches := cargoRerunIfChangedRe.FindAllStringSubmatch(string(raw), -1)
			staticCount := 0
			hasDynamic := false
			for _, m := range matches {
				p := strings.TrimSpace(m[1])
				if p == "" || strings.ContainsAny(p, "{}$") {
					hasDynamic = true
					continue
				}
				staticCount++
				addFile(filepath.Join(crateDirAbs, filepath.FromSlash(p)), true)
			}
			if staticCount == 0 || hasDynamic {
				includeAllCrateFiles = true
			}
		}
		if includeAllCrateFiles {
			_ = filepath.WalkDir(crateDirAbs, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() {
					if p != crateDirAbs {
						if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "target" {
							return filepath.SkipDir
						}
						if _, statErr := os.Stat(filepath.Join(p, "Cargo.toml")); statErr == nil {
							return filepath.SkipDir
						}
					}
					return nil
				}
				if rel, ok := resolveWithinWorkspace(workspaceRoot, p); ok && rel != "" {
					if !seenAll[rel] {
						seenAll[rel] = true
						extraAll = append(extraAll, rel)
					}
					if !seenNonTest[rel] {
						seenNonTest[rel] = true
						extraNonTest = append(extraNonTest, rel)
					}
				}
				return nil
			})
		}
	}

	sort.Strings(extraAll)
	sort.Strings(extraNonTest)
	return extraAll, extraNonTest
}

func dedupSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func discoverRustTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type crateInfo struct {
		manifest   cargoManifest
		checkAddr  string
		testAddr   string
		inputs     []string
		nonTest    []string
		normalDirs []string
		devDirs    []string
		patchDirs  []string
	}

	manifestsByDir := make(map[string]cargoManifest)
	var manifestDirs []string

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "target" || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "Cargo.toml" {
			return nil
		}
		dirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, dirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return nil
		}
		m := parseCargoToml(relDir, dirAbs, string(raw))
		manifestsByDir[relDir] = m
		manifestDirs = append(manifestDirs, relDir)
		return nil
	})

	if len(manifestDirs) == 0 {
		return nil
	}
	sort.Strings(manifestDirs)

	// Find nearest enclosing workspace Cargo.toml for a crate directory.
	findEnclosingWorkspace := func(relDir string) (cargoManifest, bool) {
		for _, anc := range ancestorRelDirs(relDir) {
			if wm, ok := manifestsByDir[anc]; ok && wm.hasWorkspace {
				return wm, true
			}
		}
		return cargoManifest{}, false
	}

	cratesByDir := make(map[string]*crateInfo)
	var ordered []*crateInfo

	for _, relDir := range manifestDirs {
		m := manifestsByDir[relDir]
		srcDir := filepath.Join(m.absDir, "src")
		hasSrc := false
		if info, err := os.Stat(srcDir); err == nil && info.IsDir() {
			hasSrc = true
		}
		// Skip pure virtual workspace roots (no [package] and no src/ directory).
		if !m.hasPackage && !hasSrc {
			continue
		}

		rsFiles := langutil.CollectFilesByExtWithSkip(workspaceRoot, m.absDir, []string{".rs"}, []string{"Cargo.toml"}, []string{"target"})
		// Require a src/ directory or at least one .rs source file so fixture
		// Cargo.toml files (e.g. parser test fixtures with no Rust code) are never
		// synthesized as broken Cargo targets.
		if !hasSrc && len(rsFiles) == 0 {
			continue
		}

		inputs := make([]string, 0, len(rsFiles)+8)
		inputs = append(inputs, m.cargoTomlRel)
		inputs = append(inputs, rsFiles...)

		var nonTest []string
		for _, f := range rsFiles {
			if !strings.Contains(f, "/tests/") && !strings.HasSuffix(f, "_test.rs") {
				nonTest = append(nonTest, f)
			}
		}

		// Include enclosing workspace Cargo.toml (virtual or root package) and ancestor
		// Cargo.lock, .cargo/config(.toml), rust-toolchain(.toml).
		ws, hasWS := findEnclosingWorkspace(relDir)
		if hasWS && ws.cargoTomlRel != m.cargoTomlRel {
			inputs = append(inputs, ws.cargoTomlRel)
		}
		for _, anc := range ancestorRelDirs(relDir) {
			ancAbs := workspaceRoot
			if anc != "" {
				ancAbs = filepath.Join(workspaceRoot, filepath.FromSlash(anc))
			}
			for _, cfg := range []string{
				"Cargo.lock",
				".cargo/config.toml",
				".cargo/config",
				"rust-toolchain.toml",
				"rust-toolchain",
			} {
				if info, err := os.Stat(filepath.Join(ancAbs, filepath.FromSlash(cfg))); err == nil && !info.IsDir() {
					inputs = append(inputs, langutil.JoinRel(anc, cfg))
				}
			}
		}

		extraAll, extraNonTest := collectRustExtraInputs(workspaceRoot, m.absDir, rsFiles, m.buildScript, m.buildDisabled)
		inputs = append(inputs, extraAll...)
		nonTest = append(nonTest, extraNonTest...)

		// Build effective [patch.*] local path lookup map (crate-local overrides workspace).
		effPatches := make(map[string]string)
		var allPatchDirs []string
		if hasWS {
			for depName, p := range ws.patchDeps {
				depAbs := filepath.Clean(filepath.Join(ws.absDir, filepath.FromSlash(p)))
				if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
					effPatches[depName] = depRel
					allPatchDirs = append(allPatchDirs, depRel)
				}
			}
		}
		for depName, p := range m.patchDeps {
			depAbs := filepath.Clean(filepath.Join(m.absDir, filepath.FromSlash(p)))
			if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
				effPatches[depName] = depRel
				allPatchDirs = append(allPatchDirs, depRel)
			}
		}

		resolveDepDirs := func(refs []cargoDepRef) []string {
			var dirs []string
			for _, ref := range refs {
				lookup := ref.pkgName
				if lookup == "" {
					lookup = ref.name
				}
				if patchedDir, ok := effPatches[lookup]; ok && patchedDir != "" {
					dirs = append(dirs, patchedDir)
					continue
				}
				if ref.pkgName != "" {
					if patchedDir, ok := effPatches[ref.name]; ok && patchedDir != "" {
						dirs = append(dirs, patchedDir)
						continue
					}
				}
				if ref.path != "" {
					depAbs := filepath.Clean(filepath.Join(m.absDir, filepath.FromSlash(ref.path)))
					if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
						dirs = append(dirs, depRel)
					}
				} else if ref.workspace && hasWS {
					if wsPath, ok := ws.workspaceDeps[lookup]; ok && wsPath != "" {
						depAbs := filepath.Clean(filepath.Join(ws.absDir, filepath.FromSlash(wsPath)))
						if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
							dirs = append(dirs, depRel)
						}
					} else if ref.pkgName != "" {
						if wsPath, ok := ws.workspaceDeps[ref.name]; ok && wsPath != "" {
							depAbs := filepath.Clean(filepath.Join(ws.absDir, filepath.FromSlash(wsPath)))
							if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
								dirs = append(dirs, depRel)
							}
						}
					}
				}
			}
			return dedupSorted(dirs)
		}

		ci := &crateInfo{
			manifest:   m,
			checkAddr:  (graph.Address{Account: account, Dir: relDir, Name: "cargo-check"}).Canonical(),
			testAddr:   (graph.Address{Account: account, Dir: relDir, Name: "cargo-test"}).Canonical(),
			inputs:     dedupSorted(inputs),
			nonTest:    dedupSorted(nonTest),
			normalDirs: resolveDepDirs(m.normalDeps),
			devDirs:    resolveDepDirs(m.devDeps),
			patchDirs:  dedupSorted(allPatchDirs),
		}
		cratesByDir[relDir] = ci
		ordered = append(ordered, ci)
	}

	if len(ordered) == 0 {
		return nil
	}

	// Conservatively wire workspace/crate [patch.*] local crates onto members
	// (when acyclic) so patches overriding transitive external crates also
	// invalidate downstream targets.
	canReachNormal := func(start, target *crateInfo) bool {
		visited := map[*crateInfo]bool{start: true}
		queue := []*crateInfo{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, depDir := range cur.normalDirs {
				if dep, ok := cratesByDir[depDir]; ok {
					if dep == target {
						return true
					}
					if !visited[dep] {
						visited[dep] = true
						queue = append(queue, dep)
					}
				}
			}
		}
		return false
	}
	for _, ci := range ordered {
		if len(ci.patchDirs) == 0 {
			continue
		}
		for _, pDir := range ci.patchDirs {
			pCrate, ok := cratesByDir[pDir]
			if !ok || pCrate == ci {
				continue
			}
			if !canReachNormal(pCrate, ci) {
				ci.normalDirs = append(ci.normalDirs, pDir)
			}
		}
		ci.normalDirs = dedupSorted(ci.normalDirs)
	}

	rustcVer := langutil.DetectToolVersionInEnv(env, "rust", "rustc", "--version")

	// Compute transitive local path runtime closure for :cargo-test.
	// Includes direct [dependencies], [build-dependencies], AND [dev-dependencies]
	// of start, then transitively follows normal/build dependencies of each dep
	// (matching Cargo semantics while keeping :cargo-check acyclic even when
	// [dev-dependencies] form a cycle with [dependencies]).
	transitiveRuntimeDeps := func(start *crateInfo) []string {
		visited := map[string]bool{start.checkAddr: true}
		var queue []*crateInfo
		enqueue := func(dirs []string) {
			for _, depDir := range dirs {
				if dep, ok := cratesByDir[depDir]; ok && !visited[dep.checkAddr] {
					visited[dep.checkAddr] = true
					queue = append(queue, dep)
				}
			}
		}
		enqueue(start.normalDirs)
		enqueue(start.devDirs)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			enqueue(cur.normalDirs)
		}
		out := make([]string, 0, len(visited))
		for addr := range visited {
			out = append(out, addr)
		}
		sort.Strings(out)
		return out
	}

	for _, ci := range ordered {
		var compileDeps []string
		seen := map[string]bool{}
		for _, depDir := range ci.normalDirs {
			if dep, ok := cratesByDir[depDir]; ok && dep.checkAddr != ci.checkAddr && !seen[dep.checkAddr] {
				seen[dep.checkAddr] = true
				compileDeps = append(compileDeps, dep.checkAddr)
			}
		}
		sort.Strings(compileDeps)
		runtimeDeps := transitiveRuntimeDeps(ci)

		_ = g.AddTarget(&graph.Target{
			Address:           ci.checkAddr,
			Language:          "rust",
			Kind:              graph.KindCompile,
			Dir:               ci.manifest.relDir,
			ModuleDir:         ci.manifest.relDir,
			Deps:              compileDeps,
			Command:           []string{"cargo", "check", "--message-format=json"},
			Inputs:            ci.inputs,
			NonTestInputs:     ci.nonTest,
			Toolchain:         rustcVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "cargo-json",
		})
		_ = g.AddTarget(&graph.Target{
			Address:           ci.testAddr,
			Language:          "rust",
			Kind:              graph.KindTest,
			Dir:               ci.manifest.relDir,
			ModuleDir:         ci.manifest.relDir,
			RuntimeDeps:       runtimeDeps,
			Command:           []string{"cargo", "test"},
			Inputs:            ci.inputs,
			NonTestInputs:     ci.nonTest,
			Toolchain:         rustcVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			DiagnosticsFormat: "cargo-test",
		})
	}
	return nil
}

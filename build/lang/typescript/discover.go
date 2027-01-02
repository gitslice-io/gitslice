package typescript

import (
	"encoding/json"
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

// --- TypeScript / JavaScript (pnpm/npm/yarn workspace DAG) ---

type packageJSON struct {
	Name                 string            `json:"name"`
	Scripts              map[string]string `json:"scripts"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
}

// parsePackageJSONLenient decodes package.json into a generic JSON object so
// non-string metadata fields (such as a malformed devDependencies entry) never
// drop runnable scripts. An invalid scripts object or test command
// requires a manifest check even when the package also has source files.
// Set incomplete=true whenever any expected string/map field
// has an unexpected type so downstream targets fail closed on caching.
func parsePackageJSONLenient(raw []byte) (pj packageJSON, incomplete bool, malformed bool) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return packageJSON{}, true, true
	}
	if v, exists := obj["name"]; exists && v != nil {
		if s, ok := v.(string); ok {
			pj.Name = s
		} else {
			incomplete = true
		}
	}
	extractMap := func(field string) map[string]string {
		v, exists := obj[field]
		if !exists {
			return nil
		}
		rawMap, ok := v.(map[string]any)
		if !ok {
			if field == "scripts" {
				malformed = true
			}
			incomplete = true
			return nil
		}
		out := make(map[string]string, len(rawMap))
		for k, mv := range rawMap {
			if s, ok := mv.(string); ok {
				out[k] = s
			} else {
				if field == "scripts" && (k == "test" || k == "test:spec") {
					malformed = true
				}
				incomplete = true
			}
		}
		return out
	}
	pj.Scripts = extractMap("scripts")
	pj.Dependencies = extractMap("dependencies")
	pj.DevDependencies = extractMap("devDependencies")
	pj.PeerDependencies = extractMap("peerDependencies")
	pj.OptionalDependencies = extractMap("optionalDependencies")
	return pj, incomplete, malformed
}

type tsConfigJSON struct {
	Extends         json.RawMessage `json:"extends"`
	CompilerOptions struct {
		OutDir string `json:"outDir"`
	} `json:"compilerOptions"`
	References []struct {
		Path string `json:"path"`
	} `json:"references"`
}

var (
	jsJSONRequireRe = regexp.MustCompile(`\brequire\s*\(\s*['"](\.[^'"]+\.json)['"]\s*\)`)
	jsJSONImportRe  = regexp.MustCompile(`\b(?:from\s+|import\s*\(\s*)['"](\.[^'"]+\.json)['"]`)
)

// stripJSONC removes // and /* */ comments and trailing commas outside string
// literals so tsconfig.json files with JSONC extensions parse cleanly.
func stripJSONC(src []byte) []byte {
	var noComments []byte
	n := len(src)
	inStr := false
	for i := 0; i < n; i++ {
		c := src[i]
		if inStr {
			noComments = append(noComments, c)
			if c == '\\' && i+1 < n {
				i++
				noComments = append(noComments, src[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			noComments = append(noComments, c)
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			if i < n {
				noComments = append(noComments, '\n')
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i++
			}
			continue
		}
		noComments = append(noComments, c)
	}
	// Strip trailing commas before '}' or ']'.
	out := make([]byte, 0, len(noComments))
	inStr = false
	for i := 0; i < len(noComments); i++ {
		c := noComments[i]
		if inStr {
			out = append(out, c)
			if c == '\\' && i+1 < len(noComments) {
				i++
				out = append(out, noComments[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(noComments) && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\r' || noComments[j] == '\n') {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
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

func resolveTSConfigPath(baseDir, spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" || (!strings.HasPrefix(spec, ".") && !strings.HasPrefix(spec, "/")) {
		return ""
	}
	cand := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(spec)))
	if info, err := os.Stat(cand); err == nil {
		if info.IsDir() {
			sub := filepath.Join(cand, "tsconfig.json")
			if fi, err := os.Stat(sub); err == nil && !fi.IsDir() {
				return sub
			}
			return ""
		}
		return cand
	}
	if !strings.HasSuffix(strings.ToLower(cand), ".json") {
		if fi, err := os.Stat(cand + ".json"); err == nil && !fi.IsDir() {
			return cand + ".json"
		}
	}
	return ""
}

// collectTSConfigGraph recursively collects tsconfig.json extends & references
// files within workspaceRoot, returning workspace-relative config paths,
// referenced project directories, and optional configured outDir.
func collectTSConfigGraph(workspaceRoot, tsconfigAbs string) (cfgFiles []string, refDirs []string, outDir string) {
	visited := make(map[string]bool)
	seenRef := make(map[string]bool)
	var walkCfg func(absPath string, isRoot bool)
	walkCfg = func(absPath string, isRoot bool) {
		absPath = filepath.Clean(absPath)
		if visited[absPath] {
			return
		}
		visited[absPath] = true
		if rel, ok := resolveWithinWorkspace(workspaceRoot, absPath); ok && rel != "" {
			cfgFiles = append(cfgFiles, rel)
		}
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return
		}
		var cfg tsConfigJSON
		if json.Unmarshal(stripJSONC(raw), &cfg) != nil {
			return
		}
		if isRoot && cfg.CompilerOptions.OutDir != "" {
			outDir = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(cfg.CompilerOptions.OutDir)), "./")
		}
		dir := filepath.Dir(absPath)
		// Parse `extends` (string or []string).
		if len(cfg.Extends) > 0 {
			var single string
			var multi []string
			if json.Unmarshal(cfg.Extends, &single) == nil && single != "" {
				multi = []string{single}
			} else {
				_ = json.Unmarshal(cfg.Extends, &multi)
			}
			for _, ext := range multi {
				if resolved := resolveTSConfigPath(dir, ext); resolved != "" {
					walkCfg(resolved, false)
				}
			}
		}
		for _, ref := range cfg.References {
			if resolved := resolveTSConfigPath(dir, ref.Path); resolved != "" {
				walkCfg(resolved, false)
				if refDirRel, ok := resolveWithinWorkspace(workspaceRoot, filepath.Dir(resolved)); ok {
					if !seenRef[refDirRel] {
						seenRef[refDirRel] = true
						refDirs = append(refDirs, refDirRel)
					}
				}
			}
		}
	}
	walkCfg(tsconfigAbs, true)
	sort.Strings(cfgFiles)
	sort.Strings(refDirs)
	return cfgFiles, refDirs, outDir
}

func collectJSJSONImports(workspaceRoot string, srcFiles []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, f := range srcFiles {
		abs := filepath.Join(workspaceRoot, filepath.FromSlash(f))
		raw, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		dir := filepath.Dir(abs)
		src := string(raw)
		for _, re := range []*regexp.Regexp{jsJSONRequireRe, jsJSONImportRe} {
			for _, m := range re.FindAllStringSubmatch(src, -1) {
				targetAbs := filepath.Clean(filepath.Join(dir, filepath.FromSlash(m[1])))
				if info, err := os.Stat(targetAbs); err == nil && !info.IsDir() {
					if rel, ok := resolveWithinWorkspace(workspaceRoot, targetAbs); ok && rel != "" && !seen[rel] {
						seen[rel] = true
						out = append(out, rel)
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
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

func buildTestCommand(pm, scriptName, scriptBody string) []string {
	if scriptName == "test" {
		switch pm {
		case "pnpm":
			return []string{"pnpm", "test"}
		case "yarn":
			return []string{"yarn", "test"}
		default:
			return []string{"npm", "test"}
		}
	}
	switch pm {
	case "pnpm":
		return []string{"pnpm", "run", scriptName}
	case "yarn":
		return []string{"yarn", "run", scriptName}
	default:
		return []string{"npm", "run", scriptName}
	}
}

func discoverTypeScriptTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type depSpec struct {
		name  string
		spec  string
		isDev bool
	}
	type tsPkg struct {
		name       string
		relDir     string
		absDir     string
		malformed  bool
		incomplete bool
		hasTSCfg   bool
		hasTest    bool
		testName   string
		testScript string
		checkAddr  string
		testAddr   string
		inputs     []string
		nonTest    []string
		depSpecs   []depSpec
		refDirs    []string
	}
	byName := make(map[string]*tsPkg)
	byRelDir := make(map[string]*tsPkg)
	var pkgs []*tsPkg

	hasRootPkgJSON := false
	if fi, err := os.Stat(filepath.Join(workspaceRoot, "package.json")); err == nil && !fi.IsDir() {
		hasRootPkgJSON = true
	}
	hasPnpmWorkspace := false
	if fi, err := os.Stat(filepath.Join(workspaceRoot, "pnpm-workspace.yaml")); err == nil && !fi.IsDir() {
		hasPnpmWorkspace = true
	}

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == "dist" || d.Name() == "coverage" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "package.json" {
			return nil
		}
		pkgDirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, pkgDirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		pkgJSONRel := langutil.JoinRel(relDir, "package.json")
		raw, err := os.ReadFile(absPath)
		if err != nil {
			p := &tsPkg{
				relDir:    relDir,
				absDir:    pkgDirAbs,
				malformed: true,
				checkAddr: (graph.Address{Account: account, Dir: relDir, Name: "manifest"}).Canonical(),
				inputs:    []string{pkgJSONRel},
			}
			byRelDir[relDir] = p
			pkgs = append(pkgs, p)
			return nil
		}
		pj, pkgIncomplete, malformed := parsePackageJSONLenient(raw)
		if malformed {
			p := &tsPkg{
				relDir:    relDir,
				absDir:    pkgDirAbs,
				malformed: true,
				checkAddr: (graph.Address{Account: account, Dir: relDir, Name: "manifest"}).Canonical(),
				inputs:    []string{pkgJSONRel},
			}
			byRelDir[relDir] = p
			pkgs = append(pkgs, p)
			return nil
		}

		tsconfigAbs := filepath.Join(pkgDirAbs, "tsconfig.json")
		_, tsCfgStatErr := os.Stat(tsconfigAbs)
		hasTSConfig := tsCfgStatErr == nil

		extraSkip := []string{"dist", "coverage"}
		var cfgFiles []string
		var refDirs []string
		if hasTSConfig {
			var outDir string
			cfgFiles, refDirs, outDir = collectTSConfigGraph(workspaceRoot, tsconfigAbs)
			if outDir != "" && !strings.Contains(outDir, "/") && outDir != "." {
				extraSkip = append(extraSkip, outDir)
			}
		}

		testName := ""
		testScript := ""
		if s, ok := pj.Scripts["test"]; ok && strings.TrimSpace(s) != "" {
			testName = "test"
			testScript = s
		} else if s, ok := pj.Scripts["test:spec"]; ok && strings.TrimSpace(s) != "" {
			testName = "test:spec"
			testScript = s
		}

		srcExts := []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs"}
		tsFiles := langutil.CollectFilesByExtWithSkip(workspaceRoot, pkgDirAbs, srcExts, []string{"package.json"}, extraSkip)
		if len(tsFiles) == 0 && !hasTSConfig && testName == "" {
			if pkgIncomplete {
				p := &tsPkg{
					relDir:    relDir,
					absDir:    pkgDirAbs,
					malformed: true,
					checkAddr: (graph.Address{Account: account, Dir: relDir, Name: "manifest"}).Canonical(),
					inputs:    []string{pkgJSONRel},
				}
				byRelDir[relDir] = p
				pkgs = append(pkgs, p)
			}
			return nil
		}

		inputs := make([]string, 0, len(tsFiles)+len(cfgFiles)+8)
		inputs = append(inputs, pkgJSONRel)
		inputs = append(inputs, tsFiles...)
		inputs = append(inputs, cfgFiles...)

		// Include local JSON fixtures/configs (excluding lockfiles) and explicitly imported relative JSON files.
		localJSON := langutil.CollectFilesByExtWithSkip(workspaceRoot, pkgDirAbs, []string{".json"}, []string{"package.json"}, extraSkip)
		for _, jf := range localJSON {
			base := filepath.Base(jf)
			if base == "package-lock.json" {
				continue
			}
			inputs = append(inputs, jf)
		}
		inputs = append(inputs, collectJSJSONImports(workspaceRoot, tsFiles)...)

		if hasRootPkgJSON && relDir != "" {
			inputs = append(inputs, "package.json")
		}
		if hasPnpmWorkspace {
			inputs = append(inputs, "pnpm-workspace.yaml")
		}
		for _, lock := range []string{"pnpm-lock.yaml", "package-lock.json", "yarn.lock", "bun.lockb", "bun.lock"} {
			if _, err := os.Stat(filepath.Join(workspaceRoot, lock)); err == nil {
				inputs = append(inputs, lock)
			}
			if relDir != "" {
				if _, err := os.Stat(filepath.Join(pkgDirAbs, lock)); err == nil {
					inputs = append(inputs, langutil.JoinRel(relDir, lock))
				}
			}
		}

		var nonTest []string
		for _, f := range tsFiles {
			if !strings.Contains(f, ".test.") && !strings.Contains(f, ".spec.") {
				nonTest = append(nonTest, f)
			}
		}

		var depSpecs []depSpec
		for k, v := range pj.Dependencies {
			depSpecs = append(depSpecs, depSpec{name: k, spec: v, isDev: false})
		}
		for k, v := range pj.PeerDependencies {
			depSpecs = append(depSpecs, depSpec{name: k, spec: v, isDev: false})
		}
		for k, v := range pj.OptionalDependencies {
			depSpecs = append(depSpecs, depSpec{name: k, spec: v, isDev: false})
		}
		for k, v := range pj.DevDependencies {
			depSpecs = append(depSpecs, depSpec{name: k, spec: v, isDev: true})
		}
		sort.Slice(depSpecs, func(i, j int) bool {
			if depSpecs[i].name != depSpecs[j].name {
				return depSpecs[i].name < depSpecs[j].name
			}
			return !depSpecs[i].isDev && depSpecs[j].isDev
		})

		p := &tsPkg{
			name:       pj.Name,
			relDir:     relDir,
			absDir:     pkgDirAbs,
			incomplete: pkgIncomplete,
			hasTSCfg:   hasTSConfig,
			hasTest:    testName != "",
			testName:   testName,
			testScript: testScript,
			checkAddr:  (graph.Address{Account: account, Dir: relDir, Name: "typecheck"}).Canonical(),
			testAddr:   (graph.Address{Account: account, Dir: relDir, Name: "js-test"}).Canonical(),
			inputs:     dedupSorted(inputs),
			nonTest:    dedupSorted(nonTest),
			depSpecs:   depSpecs,
			refDirs:    refDirs,
		}
		if pj.Name != "" {
			byName[pj.Name] = p
		}
		byRelDir[relDir] = p
		pkgs = append(pkgs, p)
		return nil
	})

	if len(pkgs) == 0 {
		return nil
	}

	pm := "pnpm"
	if _, err := os.Stat(filepath.Join(workspaceRoot, "pnpm-lock.yaml")); err == nil {
		pm = "pnpm"
	} else if _, err := os.Stat(filepath.Join(workspaceRoot, "package-lock.json")); err == nil {
		pm = "npm"
	} else if _, err := os.Stat(filepath.Join(workspaceRoot, "yarn.lock")); err == nil {
		pm = "yarn"
	} else if !hasPnpmWorkspace {
		pm = "npm"
	}

	tscCmd := []string{"pnpm", "exec", "tsc", "--noEmit", "--pretty", "false"}
	switch pm {
	case "npm":
		tscCmd = []string{"npx", "--no-install", "tsc", "--noEmit", "--pretty", "false"}
	case "yarn":
		tscCmd = []string{"yarn", "tsc", "--noEmit", "--pretty", "false"}
	}

	nodeVer := langutil.DetectToolVersionInEnv(env, "node", "node", "--version")

	// Resolve workspace package dependencies (both by package name and by file:/link: path or tsconfig reference).
	resolveDep := func(p *tsPkg, ds depSpec) *tsPkg {
		if dep, ok := byName[ds.name]; ok && dep != p {
			return dep
		}
		spec := strings.TrimSpace(ds.spec)
		for _, prefix := range []string{"file:", "link:"} {
			if strings.HasPrefix(spec, prefix) {
				targetAbs := filepath.Clean(filepath.Join(p.absDir, filepath.FromSlash(strings.TrimPrefix(spec, prefix))))
				if rel, ok := resolveWithinWorkspace(workspaceRoot, targetAbs); ok {
					if dep, exists := byRelDir[rel]; exists && dep != p {
						return dep
					}
				}
			}
		}
		return nil
	}

	normalDepPkgs := make(map[*tsPkg][]*tsPkg, len(pkgs))
	allDepPkgs := make(map[*tsPkg][]*tsPkg, len(pkgs))
	for _, p := range pkgs {
		seenNormal := map[*tsPkg]bool{}
		seenAll := map[*tsPkg]bool{}
		for _, ds := range p.depSpecs {
			dep := resolveDep(p, ds)
			if dep == nil {
				continue
			}
			if !seenAll[dep] {
				seenAll[dep] = true
				allDepPkgs[p] = append(allDepPkgs[p], dep)
			}
			if !ds.isDev && !seenNormal[dep] {
				seenNormal[dep] = true
				normalDepPkgs[p] = append(normalDepPkgs[p], dep)
			}
		}
		for _, rd := range p.refDirs {
			if dep, ok := byRelDir[rd]; ok && dep != p {
				if !seenAll[dep] {
					seenAll[dep] = true
					allDepPkgs[p] = append(allDepPkgs[p], dep)
				}
				if !seenNormal[dep] {
					seenNormal[dep] = true
					normalDepPkgs[p] = append(normalDepPkgs[p], dep)
				}
			}
		}
	}

	canReach := func(adj map[*tsPkg][]*tsPkg, start, target *tsPkg) bool {
		visited := map[*tsPkg]bool{start: true}
		queue := []*tsPkg{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range adj[cur] {
				if nxt == target {
					return true
				}
				if !visited[nxt] {
					visited[nxt] = true
					queue = append(queue, nxt)
				}
			}
		}
		return false
	}

	for _, p := range pkgs {
		// Collect transitive dependencies, tracking:
		// 1. Direct/reachable typecheck compile deps (hasTSCfg)
		// 2. Pure-JS workspace deps (!hasTSCfg): wire into RuntimeDeps when they have a test target
		//    (acyclic), and fold their inputs directly into this package's inputs so pure-JS library
		//    edits always invalidate dependents even when the dep has neither tsconfig nor tests!
		var compileDeps []string
		seenCompile := map[string]bool{}
		var foldedInputs []string
		var foldedNonTest []string

		// Direct deps for typecheck (plus traversing through pure-JS deps without tsconfig).
		visitedJS := map[*tsPkg]bool{p: true}
		var queue []*tsPkg
		for _, dep := range allDepPkgs[p] {
			// Skip devDep edges that would form a compile cycle.
			if canReach(normalDepPkgs, dep, p) {
				continue
			}
			if !visitedJS[dep] {
				visitedJS[dep] = true
				queue = append(queue, dep)
			}
		}
		for len(queue) > 0 {
			dep := queue[0]
			queue = queue[1:]
			if dep.hasTSCfg {
				if !seenCompile[dep.checkAddr] {
					seenCompile[dep.checkAddr] = true
					compileDeps = append(compileDeps, dep.checkAddr)
				}
			} else {
				foldedInputs = append(foldedInputs, dep.inputs...)
				foldedNonTest = append(foldedNonTest, dep.nonTest...)
				for _, nxt := range normalDepPkgs[dep] {
					if !visitedJS[nxt] {
						visitedJS[nxt] = true
						queue = append(queue, nxt)
					}
				}
			}
		}
		sort.Strings(compileDeps)

		checkInputs := dedupSorted(append(append([]string(nil), p.inputs...), foldedInputs...))
		checkNonTest := dedupSorted(append(append([]string(nil), p.nonTest...), foldedNonTest...))

		if p.malformed {
			_ = g.AddTarget(&graph.Target{
				Address:           p.checkAddr,
				Language:          "ts",
				Kind:              graph.KindVet,
				Dir:               p.relDir,
				ModuleDir:         p.relDir,
				Command:           []string{"node", "-e", "const v = JSON.parse(require('fs').readFileSync('package.json','utf8')); if (!v || typeof v !== 'object' || Array.isArray(v)) throw new Error('package.json must be a JSON object'); for (const k of ['scripts','dependencies','devDependencies','peerDependencies','optionalDependencies']) { if (v[k] !== undefined && (v[k] === null || typeof v[k] !== 'object' || Array.isArray(v[k]) || Object.values(v[k]).some(x => typeof x !== 'string'))) throw new Error('invalid package.json field: ' + k); }"},
				Inputs:            p.inputs,
				Toolchain:         nodeVer,
				Platform:          "any",
				CacheMode:         graph.CacheNone,
				InputCompleteness: graph.InputsUncertain,
				DiagnosticsFormat: "generic",
				Required:          true,
				AlwaysInclude:     true,
			})
			continue
		}
		targetCacheMode := graph.CacheStrict
		var targetCompleteness graph.InputCompleteness
		if p.incomplete {
			targetCacheMode = graph.CacheNone
			targetCompleteness = graph.InputsUncertain
		}
		if p.hasTSCfg {
			_ = g.AddTarget(&graph.Target{
				Address:           p.checkAddr,
				Language:          "ts",
				Kind:              graph.KindCompile,
				Dir:               p.relDir,
				ModuleDir:         p.relDir,
				Deps:              compileDeps,
				Command:           tscCmd,
				Inputs:            checkInputs,
				NonTestInputs:     checkNonTest,
				Toolchain:         nodeVer,
				Platform:          "any",
				CacheMode:         targetCacheMode,
				InputCompleteness: targetCompleteness,
				EarlyCutoff:       !p.incomplete,
				DiagnosticsFormat: "tsc",
			})
		}
		if p.hasTest {
			rdepSet := map[string]bool{}
			if p.hasTSCfg {
				rdepSet[p.checkAddr] = true
			}
			testInputs := append([]string(nil), p.inputs...)
			visitedRT := map[*tsPkg]bool{p: true}
			rtQueue := append([]*tsPkg(nil), allDepPkgs[p]...)
			for _, d := range rtQueue {
				visitedRT[d] = true
			}
			for len(rtQueue) > 0 {
				dep := rtQueue[0]
				rtQueue = rtQueue[1:]
				if dep.hasTSCfg {
					rdepSet[dep.checkAddr] = true
				} else {
					// Wire pure-JS workspace dep into RuntimeDeps whenever it owns a target
					// (without introducing a cycle) and always include its inputs so pure-JS
					// libraries without tests still invalidate downstream tests.
					if dep.hasTest && !canReach(allDepPkgs, dep, p) {
						rdepSet[dep.testAddr] = true
					}
					testInputs = append(testInputs, dep.inputs...)
				}
				for _, nxt := range normalDepPkgs[dep] {
					if !visitedRT[nxt] {
						visitedRT[nxt] = true
						rtQueue = append(rtQueue, nxt)
					}
				}
			}
			rdeps := make([]string, 0, len(rdepSet))
			for addr := range rdepSet {
				rdeps = append(rdeps, addr)
			}
			sort.Strings(rdeps)

			cmd := buildTestCommand(pm, p.testName, p.testScript)
			_ = g.AddTarget(&graph.Target{
				Address:           p.testAddr,
				Language:          "ts",
				Kind:              graph.KindTest,
				Dir:               p.relDir,
				ModuleDir:         p.relDir,
				RuntimeDeps:       rdeps,
				Command:           cmd,
				Env:               map[string]string{"CI": "1"},
				Inputs:            dedupSorted(testInputs),
				NonTestInputs:     checkNonTest,
				Toolchain:         nodeVer,
				Platform:          runtime.GOOS + "/" + runtime.GOARCH,
				CacheMode:         targetCacheMode,
				InputCompleteness: targetCompleteness,
				DiagnosticsFormat: "generic",
			})
		}
	}
	return nil
}

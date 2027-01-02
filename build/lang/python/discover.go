package python

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/langutil"
)

// --- Python (pyproject.toml / setup.cfg / pytest.ini / pytest) ---

var (
	pyNormRe       = regexp.MustCompile(`[-_.]+`)
	pyPathAssignRe = regexp.MustCompile(`path\s*=\s*["']([^"']+)["']`)
	pyFileURLRe    = regexp.MustCompile(`@\s*file://(?:\$\{[^}]+\}/?)?([^\s"',\]]+)`)
	pyReqNameRe    = regexp.MustCompile(`^\s*([A-Za-z0-9][A-Za-z0-9._-]*)`)
	pyQuotedStrRe  = regexp.MustCompile(`["']([^"']+)["']`)
)

func normalizePyPkgName(name string) string {
	return pyNormRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-")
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

type pyManifestInfo struct {
	pkgName        string
	normalDepNames []string
	devDepNames    []string
	normalDepPaths []string
	devDepPaths    []string
	hasDoctestCfg  bool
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

func parsePyprojectToml(raw string) pyManifestInfo {
	var info pyManifestInfo
	if strings.Contains(raw, "--doctest-modules") || strings.Contains(raw, "--doctest-glob") || strings.Contains(raw, "doctest_optionflags") {
		info.hasDoctestCfg = true
	}

	section := ""
	inListKey := ""
	inListIsDev := false
	bracketDepth := 0

	extractReqEntry := func(entry string, isDev bool) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return
		}
		if m := pyFileURLRe.FindStringSubmatch(entry); m != nil {
			p := strings.TrimSpace(m[1])
			if p != "" {
				if isDev {
					info.devDepPaths = append(info.devDepPaths, p)
				} else {
					info.normalDepPaths = append(info.normalDepPaths, p)
				}
			}
		}
		if m := pyReqNameRe.FindStringSubmatch(entry); m != nil {
			norm := normalizePyPkgName(m[1])
			if norm != "" && norm != "python" {
				if isDev {
					info.devDepNames = append(info.devDepNames, norm)
				} else {
					info.normalDepNames = append(info.normalDepNames, norm)
				}
			}
		}
	}

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if bracketDepth > 0 {
			for _, m := range pyQuotedStrRe.FindAllStringSubmatch(line, -1) {
				extractReqEntry(m[1], inListIsDev)
			}
			bracketDepth += strings.Count(line, "[") - strings.Count(line, "]")
			if bracketDepth <= 0 {
				bracketDepth = 0
				inListKey = ""
			}
			continue
		}

		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(strings.Trim(line, "[]"))
			continue
		}

		eqIdx := strings.IndexByte(line, '=')
		if eqIdx <= 0 {
			continue
		}
		key := strings.Trim(strings.TrimSpace(line[:eqIdx]), `"'`)
		val := strings.TrimSpace(line[eqIdx+1:])

		switch section {
		case "project", "tool.poetry":
			if key == "name" && info.pkgName == "" {
				if m := pyQuotedStrRe.FindStringSubmatch(val); m != nil {
					info.pkgName = normalizePyPkgName(m[1])
				}
			}
			if key == "dependencies" && section == "project" {
				for _, m := range pyQuotedStrRe.FindAllStringSubmatch(val, -1) {
					extractReqEntry(m[1], false)
				}
				if d := strings.Count(val, "[") - strings.Count(val, "]"); d > 0 {
					bracketDepth = d
					inListKey = key
					inListIsDev = false
				}
			}

		case "project.optional-dependencies", "dependency-groups":
			for _, m := range pyQuotedStrRe.FindAllStringSubmatch(val, -1) {
				extractReqEntry(m[1], true)
			}
			if d := strings.Count(val, "[") - strings.Count(val, "]"); d > 0 {
				bracketDepth = d
				inListKey = key
				inListIsDev = true
			}

		case "tool.poetry.dependencies", "tool.uv.sources":
			norm := normalizePyPkgName(key)
			if norm != "" && norm != "python" {
				info.normalDepNames = append(info.normalDepNames, norm)
			}
			if m := pyPathAssignRe.FindStringSubmatch(val); m != nil {
				info.normalDepPaths = append(info.normalDepPaths, m[1])
			}

		default:
			if strings.HasPrefix(section, "tool.poetry.dev-dependencies") ||
				(strings.HasPrefix(section, "tool.poetry.group.") && strings.HasSuffix(section, ".dependencies")) {
				norm := normalizePyPkgName(key)
				if norm != "" && norm != "python" {
					info.devDepNames = append(info.devDepNames, norm)
				}
				if m := pyPathAssignRe.FindStringSubmatch(val); m != nil {
					info.devDepPaths = append(info.devDepPaths, m[1])
				}
			} else if strings.HasPrefix(section, "tool.uv.sources.") {
				depName := normalizePyPkgName(strings.TrimPrefix(section, "tool.uv.sources."))
				if depName != "" {
					info.normalDepNames = append(info.normalDepNames, depName)
				}
				if key == "path" {
					if m := pyQuotedStrRe.FindStringSubmatch(val); m != nil {
						info.normalDepPaths = append(info.normalDepPaths, m[1])
					}
				}
			} else if strings.HasPrefix(section, "tool.poetry.dependencies.") {
				depName := normalizePyPkgName(strings.TrimPrefix(section, "tool.poetry.dependencies."))
				if depName != "" && depName != "python" {
					info.normalDepNames = append(info.normalDepNames, depName)
				}
				if key == "path" {
					if m := pyQuotedStrRe.FindStringSubmatch(val); m != nil {
						info.normalDepPaths = append(info.normalDepPaths, m[1])
					}
				}
			}
		}
		_ = inListKey
	}

	info.normalDepNames = dedupSorted(info.normalDepNames)
	info.devDepNames = dedupSorted(info.devDepNames)
	info.normalDepPaths = dedupSorted(info.normalDepPaths)
	info.devDepPaths = dedupSorted(info.devDepPaths)
	return info
}

func configHasDoctest(absPath string) bool {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return false
	}
	s := string(raw)
	return strings.Contains(s, "--doctest-modules") || strings.Contains(s, "--doctest-glob") || strings.Contains(s, "doctest_optionflags")
}

var pyTestFixtureExts = map[string]bool{
	".json": true,
	".txt":  true,
	".yaml": true,
	".yml":  true,
	".csv":  true,
	".toml": true,
	".ini":  true,
	".xml":  true,
}

func isPyBuildArtifactDir(projDirAbs, dirAbs, name string) bool {
	if name == "dist" || name == ".pytest_cache" || name == ".mypy_cache" || name == ".tox" || name == ".eggs" || strings.HasSuffix(name, ".egg-info") {
		return true
	}
	if name == "build" {
		// Never skip a Python package containing __init__.py/__init__.pyi or a
		// nested source directory named build/ (e.g. pkg/build/core.py). Only skip
		// setuptools-style top-level build/ output dirs lacking __init__.py.
		if _, err := os.Stat(filepath.Join(dirAbs, "__init__.py")); err == nil {
			return false
		}
		if _, err := os.Stat(filepath.Join(dirAbs, "__init__.pyi")); err == nil {
			return false
		}
		if projDirAbs != "" {
			return filepath.Clean(filepath.Dir(dirAbs)) == filepath.Clean(projDirAbs)
		}
		// During workspace manifest discovery, only skip build/ if it looks like a
		// setuptools output directory (contains lib/, bdist.*, or temp.*).
		if entries, err := os.ReadDir(dirAbs); err == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					n := ent.Name()
					if n == "lib" || strings.HasPrefix(n, "bdist.") || strings.HasPrefix(n, "temp.") {
						return true
					}
				}
			}
		}
		return false
	}
	return false
}

func collectPyFiles(workspaceRoot, projDirAbs string) []string {
	var out []string
	_ = filepath.WalkDir(projDirAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != projDirAbs {
				if langutil.ShouldSkipWalkDir(d.Name()) || isPyBuildArtifactDir(projDirAbs, p, d.Name()) {
					return filepath.SkipDir
				}
				if _, statErr := os.Stat(filepath.Join(p, "pyproject.toml")); statErr == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".py" || ext == ".pyi" {
			if rel, relErr := filepath.Rel(workspaceRoot, p); relErr == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func collectPyTestFixtures(workspaceRoot, projDirAbs string) []string {
	var out []string
	_ = filepath.WalkDir(projDirAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != projDirAbs {
				if langutil.ShouldSkipWalkDir(d.Name()) || isPyBuildArtifactDir(projDirAbs, p, d.Name()) {
					return filepath.SkipDir
				}
				if _, statErr := os.Stat(filepath.Join(p, "pyproject.toml")); statErr == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !pyTestFixtureExts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		relProj, err := filepath.Rel(projDirAbs, p)
		if err != nil {
			return nil
		}
		relSlash := "/" + strings.ToLower(filepath.ToSlash(relProj))
		if strings.Contains(relSlash, "/tests/") ||
			strings.Contains(relSlash, "/test/") ||
			strings.Contains(relSlash, "/testing/") ||
			strings.Contains(relSlash, "/testdata/") ||
			strings.Contains(relSlash, "/fixtures/") {
			if relWS, ok := resolveWithinWorkspace(workspaceRoot, p); ok && relWS != "" {
				out = append(out, relWS)
			}
		}
		return nil
	})
	return dedupSorted(out)
}

func isRequirementsTxt(name string) bool {
	low := strings.ToLower(name)
	return strings.HasPrefix(low, "requirements") && strings.HasSuffix(low, ".txt")
}

func discoverPythonTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type pyProj struct {
		relDir           string
		absDir           string
		pkgName          string
		checkAddr        string
		testAddr         string
		inputs           []string
		nonTest          []string
		hasRegularTests  bool
		hasDoctestConfig bool
		pyEnv            map[string]string
		manifestInfo     pyManifestInfo
	}

	pyprojectDirs := make(map[string]bool)
	fallbackDirs := make(map[string]bool)

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || isPyBuildArtifactDir("", absPath, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		dirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, dirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		switch name {
		case "pyproject.toml":
			pyprojectDirs[relDir] = true
		case "setup.py", "setup.cfg", "pytest.ini":
			fallbackDirs[relDir] = true
		}
		return nil
	})

	// Pick all pyproject.toml dirs, plus fallback dirs not inside any pyproject.toml dir.
	selectedSet := make(map[string]bool, len(pyprojectDirs)+len(fallbackDirs))
	for d := range pyprojectDirs {
		selectedSet[d] = true
	}
	for d := range fallbackDirs {
		covered := false
		for _, anc := range ancestorRelDirs(d) {
			if pyprojectDirs[anc] {
				covered = true
				break
			}
		}
		if !covered {
			// Also skip if a strict ancestor is already a fallback root.
			for _, anc := range ancestorRelDirs(d) {
				if anc != d && fallbackDirs[anc] {
					covered = true
					break
				}
			}
		}
		if !covered {
			selectedSet[d] = true
		}
	}

	if len(selectedSet) == 0 {
		return nil
	}

	var projRelDirs []string
	for d := range selectedSet {
		projRelDirs = append(projRelDirs, d)
	}
	sort.Strings(projRelDirs)

	byRelDir := make(map[string]*pyProj)
	byName := make(map[string]*pyProj)
	var projs []*pyProj

	for _, relDir := range projRelDirs {
		projDirAbs := workspaceRoot
		if relDir != "" {
			projDirAbs = filepath.Join(workspaceRoot, filepath.FromSlash(relDir))
		}
		pyFiles := collectPyFiles(workspaceRoot, projDirAbs)
		if len(pyFiles) == 0 {
			continue
		}

		var manifestInfo pyManifestInfo
		if raw, err := os.ReadFile(filepath.Join(projDirAbs, "pyproject.toml")); err == nil {
			manifestInfo = parsePyprojectToml(string(raw))
		}

		inputs := make([]string, 0, len(pyFiles)+12)
		inputs = append(inputs, pyFiles...)

		hasDoctestCfg := manifestInfo.hasDoctestCfg

		// Include local and ancestor config, lock, requirements, and conftest.py files.
		for _, anc := range ancestorRelDirs(relDir) {
			ancAbs := workspaceRoot
			if anc != "" {
				ancAbs = filepath.Join(workspaceRoot, filepath.FromSlash(anc))
			}
			for _, cfg := range []string{
				"pyproject.toml",
				"pytest.ini",
				"setup.cfg",
				"tox.ini",
				"setup.py",
				"uv.lock",
				"poetry.lock",
				"Pipfile.lock",
				"pdm.lock",
				"conftest.py",
			} {
				cfgAbs := filepath.Join(ancAbs, cfg)
				if fi, err := os.Stat(cfgAbs); err == nil && !fi.IsDir() {
					inputs = append(inputs, langutil.JoinRel(anc, cfg))
					if cfg == "pytest.ini" || cfg == "setup.cfg" || cfg == "tox.ini" || cfg == "pyproject.toml" {
						if configHasDoctest(cfgAbs) {
							hasDoctestCfg = true
						}
					}
				}
			}
			if entries, err := os.ReadDir(ancAbs); err == nil {
				for _, ent := range entries {
					if !ent.IsDir() && isRequirementsTxt(ent.Name()) {
						inputs = append(inputs, langutil.JoinRel(anc, ent.Name()))
					}
				}
			}
		}

		// Include test data fixtures under tests/ / testing/ / testdata/ / fixtures/.
		inputs = append(inputs, collectPyTestFixtures(workspaceRoot, projDirAbs)...)

		var nonTest []string
		hasRegularTests := false
		for _, f := range pyFiles {
			base := path.Base(f)
			lowPath := "/" + strings.ToLower(f)
			isTestFile := strings.HasPrefix(base, "test_") ||
				strings.HasSuffix(base, "_test.py") ||
				strings.Contains(lowPath, "/tests/") ||
				strings.Contains(lowPath, "/testing/")
			if isTestFile {
				hasRegularTests = true
			} else if base != "conftest.py" {
				nonTest = append(nonTest, f)
			}
		}

		var pyEnv map[string]string
		if info, err := os.Stat(filepath.Join(projDirAbs, "src")); err == nil && info.IsDir() {
			pyEnv = map[string]string{"PYTHONPATH": "src:."}
		}

		p := &pyProj{
			relDir:           relDir,
			absDir:           projDirAbs,
			pkgName:          manifestInfo.pkgName,
			checkAddr:        (graph.Address{Account: account, Dir: relDir, Name: "py-check"}).Canonical(),
			testAddr:         (graph.Address{Account: account, Dir: relDir, Name: "pytest"}).Canonical(),
			inputs:           dedupSorted(inputs),
			nonTest:          dedupSorted(nonTest),
			hasRegularTests:  hasRegularTests,
			hasDoctestConfig: hasDoctestCfg,
			pyEnv:            pyEnv,
			manifestInfo:     manifestInfo,
		}
		byRelDir[relDir] = p
		if p.pkgName != "" {
			byName[p.pkgName] = p
		}
		projs = append(projs, p)
	}

	if len(projs) == 0 {
		return nil
	}

	// Resolve cross-package local path and named dependencies across pyproject.toml packages.
	normalDeps := make(map[*pyProj][]*pyProj, len(projs))
	devDeps := make(map[*pyProj][]*pyProj, len(projs))

	resolveRefs := func(p *pyProj, paths, names []string) []*pyProj {
		seen := map[*pyProj]bool{p: true}
		var out []*pyProj
		for _, rp := range paths {
			depAbs := filepath.Clean(filepath.Join(p.absDir, filepath.FromSlash(rp)))
			if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
				if dep, exists := byRelDir[depRel]; exists && !seen[dep] {
					seen[dep] = true
					out = append(out, dep)
				}
			}
		}
		for _, nm := range names {
			if dep, exists := byName[nm]; exists && !seen[dep] {
				seen[dep] = true
				out = append(out, dep)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].relDir < out[j].relDir })
		return out
	}

	for _, p := range projs {
		normalDeps[p] = resolveRefs(p, p.manifestInfo.normalDepPaths, p.manifestInfo.normalDepNames)
		devDeps[p] = resolveRefs(p, p.manifestInfo.devDepPaths, p.manifestInfo.devDepNames)
	}

	canReach := func(start, target *pyProj) bool {
		visited := map[*pyProj]bool{start: true}
		queue := []*pyProj{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range normalDeps[cur] {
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

	pyVer := langutil.DetectToolVersionInEnv(env, "python", "python3", "--version")

	for _, p := range projs {
		var compileDeps []string
		seenC := map[string]bool{}
		for _, dep := range normalDeps[p] {
			if !canReach(dep, p) && !seenC[dep.checkAddr] {
				seenC[dep.checkAddr] = true
				compileDeps = append(compileDeps, dep.checkAddr)
			}
		}
		sort.Strings(compileDeps)

		_ = g.AddTarget(&graph.Target{
			Address:           p.checkAddr,
			Language:          "python",
			Kind:              graph.KindCompile,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			Deps:              compileDeps,
			Command:           []string{"python3", "-m", "compileall", "-q", "."},
			Env:               p.pyEnv,
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         pyVer,
			Platform:          "any",
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "generic",
		})

		hasTests := p.hasRegularTests || p.hasDoctestConfig
		if hasTests {
			rtSet := map[string]bool{p.checkAddr: true}
			visited := map[*pyProj]bool{p: true}
			var queue []*pyProj
			enqueue := func(list []*pyProj) {
				for _, dep := range list {
					if !visited[dep] {
						visited[dep] = true
						rtSet[dep.checkAddr] = true
						queue = append(queue, dep)
					}
				}
			}
			enqueue(normalDeps[p])
			enqueue(devDeps[p])
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				enqueue(normalDeps[cur])
			}
			runtimeDeps := make([]string, 0, len(rtSet))
			for addr := range rtSet {
				runtimeDeps = append(runtimeDeps, addr)
			}
			sort.Strings(runtimeDeps)

			pytestCmd := []string{"pytest", "-q"}
			_ = g.AddTarget(&graph.Target{
				Address:           p.testAddr,
				Language:          "python",
				Kind:              graph.KindTest,
				Dir:               p.relDir,
				ModuleDir:         p.relDir,
				RuntimeDeps:       runtimeDeps,
				Command:           pytestCmd,
				Env:               p.pyEnv,
				Inputs:            p.inputs,
				NonTestInputs:     p.nonTest,
				Toolchain:         pyVer,
				Platform:          runtime.GOOS + "/" + runtime.GOARCH,
				CacheMode:         graph.CacheStrict,
				DiagnosticsFormat: "pytest",
			})
		}
	}
	return nil
}

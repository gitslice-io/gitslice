package swift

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

// --- Swift (SwiftPM Package.swift) ---

var (
	swiftLocalPkgDepRe = regexp.MustCompile(`\.package\s*\([^)]*?\bpath\s*:\s*"([^"]+)"`)
	swiftSourceExts    = []string{".swift", ".c", ".cc", ".cpp", ".cxx", ".m", ".mm", ".h", ".hh", ".hpp", ".hxx", ".modulemap"}
	swiftResourceExts  = map[string]bool{
		".json":       true,
		".plist":      true,
		".txt":        true,
		".strings":    true,
		".xcstrings":  true,
		".metal":      true,
		".storyboard": true,
		".xib":        true,
		".yaml":       true,
		".yml":        true,
		".xml":        true,
		".csv":        true,
	}
)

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

func collectSwiftResources(workspaceRoot, pkgDirAbs string) []string {
	var out []string
	_ = filepath.WalkDir(pkgDirAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != pkgDirAbs {
				if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == ".build" || d.Name() == "DerivedData" {
					return filepath.SkipDir
				}
				if _, statErr := os.Stat(filepath.Join(p, "Package.swift")); statErr == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		relPkg, err := filepath.Rel(pkgDirAbs, p)
		if err != nil {
			return nil
		}
		relSlash := "/" + filepath.ToSlash(relPkg)
		lowSlash := strings.ToLower(relSlash)
		inResourcesDir := strings.Contains(lowSlash, "/resources/") || strings.Contains(lowSlash, ".xcassets/") || strings.Contains(lowSlash, ".lproj/")
		inSourcesOrTests := strings.HasPrefix(lowSlash, "/sources/") || strings.HasPrefix(lowSlash, "/tests/")
		if inResourcesDir || (inSourcesOrTests && swiftResourceExts[strings.ToLower(filepath.Ext(d.Name()))]) {
			if relWS, ok := resolveWithinWorkspace(workspaceRoot, p); ok && relWS != "" {
				out = append(out, relWS)
			}
		}
		return nil
	})
	return dedupSorted(out)
}

func discoverSwiftTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type swiftPkg struct {
		relDir    string
		absDir    string
		buildAddr string
		testAddr  string
		inputs    []string
		nonTest   []string
		depDirs   []string
	}

	byRel := make(map[string]*swiftPkg)
	var pkgs []*swiftPkg

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == ".build" || d.Name() == "DerivedData" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "Package.swift" {
			return nil
		}
		dirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, dirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		srcFiles := langutil.CollectFilesByExtWithSkip(
			workspaceRoot,
			dirAbs,
			swiftSourceExts,
			[]string{"Package.swift"},
			[]string{".build", "DerivedData"},
		)
		if len(srcFiles) == 0 {
			return nil
		}

		var nonTest []string
		for _, f := range srcFiles {
			if !strings.Contains(f, "/Tests/") && !strings.HasSuffix(f, "Tests.swift") && filepath.Base(f) != "Package.swift" {
				nonTest = append(nonTest, f)
			}
		}

		inputs := make([]string, 0, len(srcFiles)+8)
		inputs = append(inputs, langutil.JoinRel(relDir, "Package.swift"))
		inputs = append(inputs, srcFiles...)
		inputs = append(inputs, collectSwiftResources(workspaceRoot, dirAbs)...)

		// Include Package.resolved in package dir or ancestor workspace dirs.
		for _, anc := range ancestorRelDirs(relDir) {
			ancAbs := workspaceRoot
			if anc != "" {
				ancAbs = filepath.Join(workspaceRoot, filepath.FromSlash(anc))
			}
			if fi, statErr := os.Stat(filepath.Join(ancAbs, "Package.resolved")); statErr == nil && !fi.IsDir() {
				inputs = append(inputs, langutil.JoinRel(anc, "Package.resolved"))
			}
		}

		var depDirs []string
		if raw, readErr := os.ReadFile(absPath); readErr == nil {
			for _, m := range swiftLocalPkgDepRe.FindAllStringSubmatch(string(raw), -1) {
				depAbs := filepath.Clean(filepath.Join(dirAbs, filepath.FromSlash(m[1])))
				if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
					depDirs = append(depDirs, depRel)
				}
			}
		}

		p := &swiftPkg{
			relDir:    relDir,
			absDir:    dirAbs,
			buildAddr: (graph.Address{Account: account, Dir: relDir, Name: "swift-build"}).Canonical(),
			testAddr:  (graph.Address{Account: account, Dir: relDir, Name: "swift-test"}).Canonical(),
			inputs:    dedupSorted(inputs),
			nonTest:   dedupSorted(nonTest),
			depDirs:   dedupSorted(depDirs),
		}
		byRel[relDir] = p
		pkgs = append(pkgs, p)
		return nil
	})

	if len(pkgs) == 0 {
		return nil
	}

	adj := make(map[*swiftPkg][]*swiftPkg, len(pkgs))
	for _, p := range pkgs {
		seen := map[*swiftPkg]bool{p: true}
		for _, dd := range p.depDirs {
			if dep, ok := byRel[dd]; ok && !seen[dep] {
				seen[dep] = true
				adj[p] = append(adj[p], dep)
			}
		}
	}

	canReach := func(start, target *swiftPkg) bool {
		visited := map[*swiftPkg]bool{start: true}
		queue := []*swiftPkg{start}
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

	swiftVer := langutil.DetectToolVersionInEnv(env, "swift", "swift", "--version")

	for _, p := range pkgs {
		var compileDeps []string
		for _, dep := range adj[p] {
			if !canReach(dep, p) {
				compileDeps = append(compileDeps, dep.buildAddr)
			}
		}
		sort.Strings(compileDeps)

		rtSet := map[string]bool{p.buildAddr: true}
		visited := map[*swiftPkg]bool{p: true}
		queue := []*swiftPkg{p}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, dep := range adj[cur] {
				if !visited[dep] {
					visited[dep] = true
					rtSet[dep.buildAddr] = true
					queue = append(queue, dep)
				}
			}
		}
		runtimeDeps := make([]string, 0, len(rtSet))
		for addr := range rtSet {
			runtimeDeps = append(runtimeDeps, addr)
		}
		sort.Strings(runtimeDeps)

		_ = g.AddTarget(&graph.Target{
			Address:           p.buildAddr,
			Language:          "swift",
			Kind:              graph.KindCompile,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			Deps:              compileDeps,
			Command:           []string{"swift", "build"},
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         swiftVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "swift",
		})
		_ = g.AddTarget(&graph.Target{
			Address:           p.testAddr,
			Language:          "swift",
			Kind:              graph.KindTest,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			RuntimeDeps:       runtimeDeps,
			Command:           []string{"swift", "test"},
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         swiftVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			DiagnosticsFormat: "swift",
		})
	}
	return nil
}

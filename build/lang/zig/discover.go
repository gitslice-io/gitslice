package zig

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

// --- Zig (build.zig / build.zig.zon) ---

var zigEmbedFileRe = regexp.MustCompile(`@embedFile\s*\(\s*"([^"]+)"\s*\)`)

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

var zigZonPathDepRe = regexp.MustCompile(`\.path\s*=\s*"([^"]+)"`)

func discoverZigTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type zigPkg struct {
		relDir    string
		absDir    string
		buildAddr string
		testAddr  string
		inputs    []string
		nonTest   []string
		depDirs   []string
	}

	byRel := make(map[string]*zigPkg)
	var pkgs []*zigPkg

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == "zig-out" || d.Name() == ".zig-cache" || d.Name() == "zig-cache" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "build.zig" {
			return nil
		}
		dirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, dirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		zigFiles := langutil.CollectFilesByExtWithSkip(
			workspaceRoot,
			dirAbs,
			[]string{".zig"},
			[]string{"build.zig"},
			[]string{"zig-out", ".zig-cache", "zig-cache"},
		)
		if len(zigFiles) == 0 {
			return nil
		}
		var nonTest []string
		var embeddedFiles []string
		for _, f := range zigFiles {
			if filepath.Base(f) != "build.zig" {
				nonTest = append(nonTest, f)
			}
			fAbs := filepath.Join(workspaceRoot, filepath.FromSlash(f))
			if raw, readErr := os.ReadFile(fAbs); readErr == nil {
				fDir := filepath.Dir(fAbs)
				for _, m := range zigEmbedFileRe.FindAllStringSubmatch(string(raw), -1) {
					candAbs := filepath.Clean(filepath.Join(fDir, filepath.FromSlash(m[1])))
					if fi, statErr := os.Stat(candAbs); statErr == nil && !fi.IsDir() {
						if rel, ok := resolveWithinWorkspace(workspaceRoot, candAbs); ok && rel != "" {
							embeddedFiles = append(embeddedFiles, rel)
						}
					}
				}
			}
		}

		inputs := make([]string, 0, len(zigFiles)+len(embeddedFiles)+4)
		inputs = append(inputs, langutil.JoinRel(relDir, "build.zig"))
		inputs = append(inputs, zigFiles...)
		inputs = append(inputs, embeddedFiles...)
		nonTest = append(nonTest, embeddedFiles...)

		var depDirs []string
		for _, anc := range ancestorRelDirs(relDir) {
			ancAbs := workspaceRoot
			if anc != "" {
				ancAbs = filepath.Join(workspaceRoot, filepath.FromSlash(anc))
			}
			zonAbs := filepath.Join(ancAbs, "build.zig.zon")
			if fi, statErr := os.Stat(zonAbs); statErr == nil && !fi.IsDir() {
				inputs = append(inputs, langutil.JoinRel(anc, "build.zig.zon"))
				if raw, readErr := os.ReadFile(zonAbs); readErr == nil {
					for _, m := range zigZonPathDepRe.FindAllStringSubmatch(string(raw), -1) {
						depAbs := filepath.Clean(filepath.Join(ancAbs, filepath.FromSlash(m[1])))
						if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
							depDirs = append(depDirs, depRel)
						}
					}
				}
			}
		}

		p := &zigPkg{
			relDir:    relDir,
			absDir:    dirAbs,
			buildAddr: (graph.Address{Account: account, Dir: relDir, Name: "zig-build"}).Canonical(),
			testAddr:  (graph.Address{Account: account, Dir: relDir, Name: "zig-test"}).Canonical(),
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

	adj := make(map[*zigPkg][]*zigPkg, len(pkgs))
	for _, p := range pkgs {
		seen := map[*zigPkg]bool{p: true}
		for _, dd := range p.depDirs {
			if dep, ok := byRel[dd]; ok && !seen[dep] {
				seen[dep] = true
				adj[p] = append(adj[p], dep)
			}
		}
	}

	canReach := func(start, target *zigPkg) bool {
		visited := map[*zigPkg]bool{start: true}
		queue := []*zigPkg{start}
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

	zigVer := langutil.DetectToolVersionInEnv(env, "zig", "zig", "version")

	for _, p := range pkgs {
		var compileDeps []string
		for _, dep := range adj[p] {
			if !canReach(dep, p) {
				compileDeps = append(compileDeps, dep.buildAddr)
			}
		}
		sort.Strings(compileDeps)

		rtSet := map[string]bool{p.buildAddr: true}
		visited := map[*zigPkg]bool{p: true}
		queue := []*zigPkg{p}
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
			Language:          "zig",
			Kind:              graph.KindCompile,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			Deps:              compileDeps,
			Command:           []string{"zig", "build"},
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         zigVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "zig",
		})
		_ = g.AddTarget(&graph.Target{
			Address:           p.testAddr,
			Language:          "zig",
			Kind:              graph.KindTest,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			RuntimeDeps:       runtimeDeps,
			Command:           []string{"zig", "build", "test"},
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         zigVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			DiagnosticsFormat: "zig",
		})
	}
	return nil
}

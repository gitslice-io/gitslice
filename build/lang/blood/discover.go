package blood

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

// --- Blood (package.blood / workspace.blood) ---

var bloodPathDepRe = regexp.MustCompile(`\bpath\s*[:=]\s*"([^"]+)"`)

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

func discoverBloodTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type bloodPkg struct {
		relDir    string
		absDir    string
		checkAddr string
		testAddr  string
		inputs    []string
		nonTest   []string
		depDirs   []string
	}

	byRel := make(map[string]*bloodPkg)
	var pkgs []*bloodPkg

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == ".blood" || d.Name() == "target" || d.Name() == "build" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "package.blood" {
			return nil
		}
		dirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, dirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		bloodFiles := langutil.CollectFilesByExtWithSkip(
			workspaceRoot,
			dirAbs,
			[]string{".blood"},
			[]string{"package.blood"},
			[]string{".blood", "target", "build"},
		)
		if len(bloodFiles) == 0 {
			return nil
		}
		var nonTest []string
		for _, f := range bloodFiles {
			base := filepath.Base(f)
			if !strings.HasSuffix(base, "_tests.blood") && base != "package.blood" && base != "workspace.blood" {
				nonTest = append(nonTest, f)
			}
		}

		inputs := make([]string, 0, len(bloodFiles)+4)
		inputs = append(inputs, langutil.JoinRel(relDir, "package.blood"))
		inputs = append(inputs, bloodFiles...)

		// Include ancestor workspace.blood manifests.
		for _, anc := range ancestorRelDirs(relDir) {
			ancAbs := workspaceRoot
			if anc != "" {
				ancAbs = filepath.Join(workspaceRoot, filepath.FromSlash(anc))
			}
			if fi, statErr := os.Stat(filepath.Join(ancAbs, "workspace.blood")); statErr == nil && !fi.IsDir() {
				inputs = append(inputs, langutil.JoinRel(anc, "workspace.blood"))
			}
		}

		var depDirs []string
		if raw, readErr := os.ReadFile(absPath); readErr == nil {
			for _, m := range bloodPathDepRe.FindAllStringSubmatch(string(raw), -1) {
				depAbs := filepath.Clean(filepath.Join(dirAbs, filepath.FromSlash(m[1])))
				if depRel, ok := resolveWithinWorkspace(workspaceRoot, depAbs); ok {
					depDirs = append(depDirs, depRel)
				}
			}
		}

		p := &bloodPkg{
			relDir:    relDir,
			absDir:    dirAbs,
			checkAddr: (graph.Address{Account: account, Dir: relDir, Name: "blood-check"}).Canonical(),
			testAddr:  (graph.Address{Account: account, Dir: relDir, Name: "blood-test"}).Canonical(),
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

	adj := make(map[*bloodPkg][]*bloodPkg, len(pkgs))
	for _, p := range pkgs {
		seen := map[*bloodPkg]bool{p: true}
		for _, dd := range p.depDirs {
			if dep, ok := byRel[dd]; ok && !seen[dep] {
				seen[dep] = true
				adj[p] = append(adj[p], dep)
			}
		}
	}

	canReach := func(start, target *bloodPkg) bool {
		visited := map[*bloodPkg]bool{start: true}
		queue := []*bloodPkg{start}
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

	bloodVer := langutil.DetectToolVersionInEnv(env, "blood", "blood", "--version")

	for _, p := range pkgs {
		var compileDeps []string
		for _, dep := range adj[p] {
			if !canReach(dep, p) {
				compileDeps = append(compileDeps, dep.checkAddr)
			}
		}
		sort.Strings(compileDeps)

		rtSet := map[string]bool{p.checkAddr: true}
		visited := map[*bloodPkg]bool{p: true}
		queue := []*bloodPkg{p}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, dep := range adj[cur] {
				if !visited[dep] {
					visited[dep] = true
					rtSet[dep.checkAddr] = true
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
			Address:           p.checkAddr,
			Language:          "blood",
			Kind:              graph.KindCompile,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			Deps:              compileDeps,
			Command:           []string{"blood", "check", "--format=json", "."},
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         bloodVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "blood",
		})
		_ = g.AddTarget(&graph.Target{
			Address:           p.testAddr,
			Language:          "blood",
			Kind:              graph.KindTest,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			RuntimeDeps:       runtimeDeps,
			Command:           []string{"blood", "test", "--format=json", "."},
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         bloodVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			DiagnosticsFormat: "blood",
		})
	}
	return nil
}

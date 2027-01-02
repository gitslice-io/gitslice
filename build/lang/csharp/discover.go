package csharp

import (
	"encoding/xml"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/langutil"
)

// --- C# / .NET (*.csproj + <ProjectReference> DAG) ---

type csprojXML struct {
	Imports []struct {
		Project string `xml:"Project,attr"`
	} `xml:"Import"`
	PropertyGroups []struct {
		TargetFrameworks string `xml:"TargetFrameworks"`
		IsTestProject    string `xml:"IsTestProject"`
	} `xml:"PropertyGroup"`
	ItemGroups []struct {
		ProjectRefs []struct {
			Include string `xml:"Include,attr"`
		} `xml:"ProjectReference"`
		PackageRefs []struct {
			Include string `xml:"Include,attr"`
		} `xml:"PackageReference"`
	} `xml:"ItemGroup"`
}

var msbuildAncestorFiles = map[string]bool{
	"directory.build.props":    true,
	"directory.build.targets":  true,
	"directory.packages.props": true,
	"global.json":              true,
	"nuget.config":             true,
	"packages.lock.json":       true,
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

func sanitizeTargetStem(fileName string) string {
	ext := filepath.Ext(fileName)
	stem := strings.TrimSuffix(fileName, ext)
	var b strings.Builder
	for i := 0; i < len(stem); i++ {
		c := stem[i]
		if c >= 'A' && c <= 'Z' {
			c = c - 'A' + 'a'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-._")
	if s == "" {
		return "proj"
	}
	return s
}

func installedDotNetTFMs() map[string]bool {
	out := make(map[string]bool)
	raw, err := exec.Command("dotnet", "--list-runtimes").Output()
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "Microsoft.NETCore.App ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			major, _, _ := strings.Cut(fields[1], ".")
			if major != "" {
				out["net"+major+".0"] = true
			}
		}
	}
	return out
}

func pickBestMultiTFM(tfms []string, installed map[string]bool) string {
	var best string
	bestMajor := -1
	for _, raw := range tfms {
		for _, tok := range strings.Split(raw, ";") {
			t := strings.ToLower(strings.TrimSpace(tok))
			if !installed[t] {
				continue
			}
			if strings.HasPrefix(t, "net") && strings.HasSuffix(t, ".0") {
				var maj int
				if _, err := fmt.Sscanf(t, "net%d.0", &maj); err == nil && maj > bestMajor {
					bestMajor = maj
					best = t
				}
			}
		}
	}
	return best
}

func discoverCSharpTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type csProj struct {
		relDir     string
		relFile    string
		relPath    string
		buildAddr  string
		testAddr   string
		isTestProj bool
		tfm        string
		inputs     []string
		nonTest    []string
		refProjRel []string
		refDirs    []string
	}
	var projs []*csProj
	dirCounts := make(map[string]int)
	var installedTFMs map[string]bool

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == "bin" || d.Name() == "obj" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".csproj") {
			return nil
		}
		projDirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, projDirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		csFiles := langutil.CollectFilesByExtWithSkip(workspaceRoot, projDirAbs, []string{".cs"}, nil, []string{"bin", "obj"})
		if len(csFiles) == 0 {
			return nil
		}

		// Collect ancestor Directory.Build.props, Directory.Build.targets,
		// Directory.Packages.props, global.json, nuget.config, and packages.lock.json.
		var ancestorInputs []string
		var propsFiles []string
		var targetsFiles []string
		ancs := ancestorRelDirs(relDir)
		// Walk outermost -> innermost so child files override parent properties.
		for idx := len(ancs) - 1; idx >= 0; idx-- {
			anc := ancs[idx]
			ancAbs := workspaceRoot
			if anc != "" {
				ancAbs = filepath.Join(workspaceRoot, filepath.FromSlash(anc))
			}
			if entries, readErr := os.ReadDir(ancAbs); readErr == nil {
				for _, ent := range entries {
					if ent.IsDir() {
						continue
					}
					low := strings.ToLower(ent.Name())
					if msbuildAncestorFiles[low] {
						ancestorInputs = append(ancestorInputs, langutil.JoinRel(anc, ent.Name()))
					}
					if low == "directory.build.props" {
						propsFiles = append(propsFiles, filepath.Join(ancAbs, ent.Name()))
					} else if low == "directory.build.targets" {
						targetsFiles = append(targetsFiles, filepath.Join(ancAbs, ent.Name()))
					}
				}
			}
		}

		var refProjRel []string
		var refDirs []string
		var importedFiles []string
		var multiTFMs []string
		hasTestPkg := false
		explicitIsTest := ""

		resolveMSBuildPath := func(xmlDir, rawSpec string) string {
			spec := strings.ReplaceAll(strings.TrimSpace(rawSpec), "\\", "/")
			// Handle $(MSBuildThisFileDirectory) case-insensitively.
			lowSpec := strings.ToLower(spec)
			const marker = "$(msbuildthisfiledirectory)"
			if idx := strings.Index(lowSpec, marker); idx >= 0 {
				spec = spec[:idx] + filepath.ToSlash(xmlDir) + "/" + spec[idx+len(marker):]
			}
			if strings.Contains(spec, "$(") {
				return ""
			}
			if filepath.IsAbs(spec) {
				return filepath.Clean(filepath.FromSlash(spec))
			}
			candProj := filepath.Clean(filepath.Join(projDirAbs, filepath.FromSlash(spec)))
			if _, statErr := os.Stat(candProj); statErr == nil {
				return candProj
			}
			candXML := filepath.Clean(filepath.Join(xmlDir, filepath.FromSlash(spec)))
			if _, statErr := os.Stat(candXML); statErr == nil {
				return candXML
			}
			return candProj
		}

		applyMSBuildXML := func(xmlAbs string) {
			raw, readErr := os.ReadFile(xmlAbs)
			if readErr != nil {
				return
			}
			var parsed csprojXML
			if xml.Unmarshal(raw, &parsed) != nil {
				return
			}
			xmlDir := filepath.Dir(xmlAbs)
			for _, imp := range parsed.Imports {
				impAbs := resolveMSBuildPath(xmlDir, imp.Project)
				if impAbs == "" {
					continue
				}
				if fi, statErr := os.Stat(impAbs); statErr == nil && !fi.IsDir() {
					if rel, ok := resolveWithinWorkspace(workspaceRoot, impAbs); ok && rel != "" {
						importedFiles = append(importedFiles, rel)
					}
				}
			}
			for _, pg := range parsed.PropertyGroups {
				if strings.Contains(pg.TargetFrameworks, ";") {
					multiTFMs = append(multiTFMs, pg.TargetFrameworks)
				}
				if v := strings.ToLower(strings.TrimSpace(pg.IsTestProject)); v == "true" || v == "false" {
					explicitIsTest = v
				}
			}
			for _, ig := range parsed.ItemGroups {
				for _, pr := range ig.ProjectRefs {
					targetAbs := resolveMSBuildPath(xmlDir, pr.Include)
					if targetAbs == "" {
						continue
					}
					if rel, ok := resolveWithinWorkspace(workspaceRoot, targetAbs); ok && rel != "" {
						refProjRel = append(refProjRel, rel)
					}
					depDirAbs := filepath.Dir(targetAbs)
					if depRel, ok := resolveWithinWorkspace(workspaceRoot, depDirAbs); ok {
						refDirs = append(refDirs, depRel)
					}
				}
				for _, pkg := range ig.PackageRefs {
					low := strings.ToLower(pkg.Include)
					if strings.Contains(low, "microsoft.net.test.sdk") || strings.Contains(low, "xunit") || strings.Contains(low, "nunit") || strings.Contains(low, "mstest") {
						hasTestPkg = true
					}
				}
			}
		}

		// Evaluate MSBuild files in standard order:
		// Directory.Build.props (outer->inner) -> .csproj -> Directory.Build.targets (outer->inner).
		for _, pf := range propsFiles {
			applyMSBuildXML(pf)
		}
		applyMSBuildXML(absPath)
		for _, tf := range targetsFiles {
			applyMSBuildXML(tf)
		}

		isTest := explicitIsTest == "true" || (explicitIsTest != "false" && hasTestPkg)
		var chosenTFM string
		if len(multiTFMs) > 0 {
			if installedTFMs == nil {
				installedTFMs = installedDotNetTFMs()
			}
			chosenTFM = pickBestMultiTFM(multiTFMs, installedTFMs)
		}

		inputs := make([]string, 0, len(csFiles)+len(importedFiles)+len(ancestorInputs)+4)
		relProjPath := langutil.JoinRel(relDir, d.Name())
		inputs = append(inputs, relProjPath)
		inputs = append(inputs, csFiles...)
		inputs = append(inputs, importedFiles...)
		inputs = append(inputs, ancestorInputs...)

		p := &csProj{
			relDir:     relDir,
			relFile:    d.Name(),
			relPath:    relProjPath,
			isTestProj: isTest,
			tfm:        chosenTFM,
			inputs:     dedupSorted(inputs),
			nonTest:    dedupSorted(csFiles),
			refProjRel: refProjRel,
			refDirs:    refDirs,
		}
		dirCounts[relDir]++
		projs = append(projs, p)
		return nil
	})

	if len(projs) == 0 {
		return nil
	}

	sort.Slice(projs, func(i, j int) bool { return projs[i].relPath < projs[j].relPath })

	// Assign unique canonical target addresses, disambiguating multiple .csproj files
	// in the same directory so none are silently dropped on AddTarget collisions.
	usedAddrs := make(map[string]bool, len(projs)*2)
	byProjPath := make(map[string]*csProj, len(projs))
	byDir := make(map[string][]*csProj, len(dirCounts))

	for _, p := range projs {
		buildName := "dotnet-build"
		testName := "dotnet-test"
		if dirCounts[p.relDir] > 1 {
			stem := sanitizeTargetStem(p.relFile)
			buildName = "dotnet-build-" + stem
			testName = "dotnet-test-" + stem
		}
		bAddr := (graph.Address{Account: account, Dir: p.relDir, Name: buildName}).Canonical()
		tAddr := (graph.Address{Account: account, Dir: p.relDir, Name: testName}).Canonical()
		for suffix := 2; usedAddrs[bAddr] || usedAddrs[tAddr]; suffix++ {
			bAddr = (graph.Address{Account: account, Dir: p.relDir, Name: fmt.Sprintf("%s-%d", buildName, suffix)}).Canonical()
			tAddr = (graph.Address{Account: account, Dir: p.relDir, Name: fmt.Sprintf("%s-%d", testName, suffix)}).Canonical()
		}
		usedAddrs[bAddr] = true
		usedAddrs[tAddr] = true
		p.buildAddr = bAddr
		p.testAddr = tAddr
		byProjPath[strings.ToLower(p.relPath)] = p
		byDir[p.relDir] = append(byDir[p.relDir], p)
	}

	depAdj := make(map[*csProj][]*csProj, len(projs))
	for _, p := range projs {
		seen := map[*csProj]bool{p: true}
		for i, rp := range p.refProjRel {
			if dep, ok := byProjPath[strings.ToLower(rp)]; ok && !seen[dep] {
				seen[dep] = true
				depAdj[p] = append(depAdj[p], dep)
				continue
			}
			if i < len(p.refDirs) {
				if cands := byDir[p.refDirs[i]]; len(cands) == 1 && !seen[cands[0]] {
					seen[cands[0]] = true
					depAdj[p] = append(depAdj[p], cands[0])
				}
			}
		}
	}

	canReach := func(start, target *csProj) bool {
		visited := map[*csProj]bool{start: true}
		queue := []*csProj{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range depAdj[cur] {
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

	dotnetVer := langutil.DetectToolVersionInEnv(env, "dotnet", "dotnet", "--version")

	for _, p := range projs {
		var compileDeps []string
		for _, dep := range depAdj[p] {
			if !canReach(dep, p) {
				compileDeps = append(compileDeps, dep.buildAddr)
			}
		}
		sort.Strings(compileDeps)

		buildCmd := []string{"dotnet", "build", p.relFile, "--nologo"}
		// Do NOT pass --no-build: if dotnet-build hit cache after a workspace clean or
		// branch switch, --no-build either fails on missing bin/ or tests stale assemblies.
		testCmd := []string{"dotnet", "test", p.relFile, "--nologo"}
		if p.tfm != "" {
			buildCmd = append(buildCmd, "-f", p.tfm)
			testCmd = append(testCmd, "-f", p.tfm)
		}
		_ = g.AddTarget(&graph.Target{
			Address:           p.buildAddr,
			Language:          "csharp",
			Kind:              graph.KindCompile,
			Dir:               p.relDir,
			ModuleDir:         p.relDir,
			Deps:              compileDeps,
			Command:           buildCmd,
			Inputs:            p.inputs,
			NonTestInputs:     p.nonTest,
			Toolchain:         dotnetVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "msbuild",
		})
		if p.isTestProj {
			rtSet := map[string]bool{p.buildAddr: true}
			visited := map[*csProj]bool{p: true}
			queue := []*csProj{p}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				for _, dep := range depAdj[cur] {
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
				Address:           p.testAddr,
				Language:          "csharp",
				Kind:              graph.KindTest,
				Dir:               p.relDir,
				ModuleDir:         p.relDir,
				RuntimeDeps:       runtimeDeps,
				Command:           testCmd,
				Inputs:            p.inputs,
				NonTestInputs:     p.nonTest,
				Toolchain:         dotnetVer,
				Platform:          runtime.GOOS + "/" + runtime.GOARCH,
				CacheMode:         graph.CacheStrict,
				DiagnosticsFormat: "msbuild",
			})
		}
	}
	return nil
}

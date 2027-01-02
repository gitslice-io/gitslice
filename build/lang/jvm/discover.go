package jvm

import (
	"encoding/xml"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/langutil"
)

// --- Java & Kotlin (Gradle / Maven multi-module DAG) ---

var gradleProjDepRe = regexp.MustCompile(`project\(\s*["']:([^"']+)["']\s*\)`)

type mavenPomXML struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Parent     *struct {
		GroupID    string `xml:"groupId"`
		ArtifactID string `xml:"artifactId"`
	} `xml:"parent"`
	Dependencies []struct {
		GroupID    string `xml:"groupId"`
		ArtifactID string `xml:"artifactId"`
		Scope      string `xml:"scope"`
	} `xml:"dependencies>dependency"`
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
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

func collectAllFilesUnder(workspaceRoot, dirAbs string) []string {
	fi, err := os.Stat(dirAbs)
	if err != nil || !fi.IsDir() {
		return nil
	}
	var out []string
	_ = filepath.WalkDir(dirAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dirAbs && langutil.ShouldSkipWalkDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if rel, err := filepath.Rel(workspaceRoot, p); err == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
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

func discoverJVMTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	type mavenDep struct {
		groupID    string
		artifactID string
		isTest     bool
	}
	type jvmMod struct {
		relDir        string
		absDir        string
		manifest      string
		isMaven       bool
		groupID       string
		artifactID    string
		compileID     string
		testID        string
		inputs        []string
		nonTest       []string
		gradleCompile []string
		gradleTest    []string
		mavenDeps     []mavenDep
	}
	byRel := make(map[string]*jvmMod)
	byMavenArtifact := make(map[string]*jvmMod)
	byMavenGA := make(map[string]*jvmMod)
	var mods []*jvmMod

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == "build" || d.Name() == "target" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if name != "build.gradle" && name != "build.gradle.kts" && name != "pom.xml" {
			return nil
		}
		modAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, modAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		if _, exists := byRel[relDir]; exists {
			return nil
		}
		srcFiles := langutil.CollectFilesByExtWithSkip(
			workspaceRoot,
			modAbs,
			[]string{".java", ".kt", ".kts"},
			[]string{"pom.xml", "build.gradle", "build.gradle.kts"},
			[]string{"build", "target"},
		)
		if len(srcFiles) == 0 {
			return nil
		}
		var nonTest []string
		for _, f := range srcFiles {
			if !strings.Contains(f, "/test/") && !strings.HasSuffix(f, "Test.java") && !strings.HasSuffix(f, "Test.kt") {
				nonTest = append(nonTest, f)
			}
		}

		isMaven := name == "pom.xml"
		inputs := make([]string, 0, len(srcFiles)+16)
		inputs = append(inputs, langutil.JoinRel(relDir, name))
		inputs = append(inputs, srcFiles...)

		// Include src/main/resources/** and src/test/resources/**.
		inputs = append(inputs, collectAllFilesUnder(workspaceRoot, filepath.Join(modAbs, "src", "main", "resources"))...)
		inputs = append(inputs, collectAllFilesUnder(workspaceRoot, filepath.Join(modAbs, "src", "test", "resources"))...)

		// Include ancestor/root build manifests and version catalogs.
		for _, anc := range ancestorRelDirs(relDir) {
			ancAbs := workspaceRoot
			if anc != "" {
				ancAbs = filepath.Join(workspaceRoot, filepath.FromSlash(anc))
			}
			if isMaven {
				for _, cfg := range []string{"pom.xml", ".mvn/maven.config", ".mvn/jvm.config", ".mvn/extensions.xml"} {
					if fileExists(filepath.Join(ancAbs, filepath.FromSlash(cfg))) {
						inputs = append(inputs, langutil.JoinRel(anc, cfg))
					}
				}
			} else {
				for _, cfg := range []string{
					"settings.gradle",
					"settings.gradle.kts",
					"build.gradle",
					"build.gradle.kts",
					"gradle.properties",
					"gradle/libs.versions.toml",
					"gradle/wrapper/gradle-wrapper.properties",
				} {
					if fileExists(filepath.Join(ancAbs, filepath.FromSlash(cfg))) {
						inputs = append(inputs, langutil.JoinRel(anc, cfg))
					}
				}
				if entries, readErr := os.ReadDir(filepath.Join(ancAbs, "gradle")); readErr == nil {
					for _, ent := range entries {
						if !ent.IsDir() && strings.HasSuffix(strings.ToLower(ent.Name()), ".versions.toml") {
							inputs = append(inputs, langutil.JoinRel(anc, "gradle/"+ent.Name()))
						}
					}
				}
			}
		}

		m := &jvmMod{
			relDir:    relDir,
			absDir:    modAbs,
			manifest:  name,
			isMaven:   isMaven,
			compileID: (graph.Address{Account: account, Dir: relDir, Name: "jvm-compile"}).Canonical(),
			testID:    (graph.Address{Account: account, Dir: relDir, Name: "jvm-test"}).Canonical(),
			inputs:    dedupSorted(inputs),
			nonTest:   dedupSorted(nonTest),
		}

		if raw, readErr := os.ReadFile(absPath); readErr == nil {
			if isMaven {
				var pom mavenPomXML
				if xml.Unmarshal(raw, &pom) == nil {
					m.artifactID = strings.TrimSpace(pom.ArtifactID)
					m.groupID = strings.TrimSpace(pom.GroupID)
					if m.groupID == "" && pom.Parent != nil {
						m.groupID = strings.TrimSpace(pom.Parent.GroupID)
					}
					for _, dep := range pom.Dependencies {
						aid := strings.TrimSpace(dep.ArtifactID)
						if aid == "" {
							continue
						}
						gid := strings.TrimSpace(dep.GroupID)
						if gid == "${project.groupId}" || gid == "${pom.groupId}" {
							gid = m.groupID
						}
						scope := strings.ToLower(strings.TrimSpace(dep.Scope))
						m.mavenDeps = append(m.mavenDeps, mavenDep{
							groupID:    gid,
							artifactID: aid,
							isTest:     scope == "test",
						})
					}
				}
			} else {
				for _, line := range strings.Split(string(raw), "\n") {
					low := strings.ToLower(strings.TrimSpace(line))
					isTestLine := strings.HasPrefix(low, "testimplementation") ||
						strings.HasPrefix(low, "testcompileonly") ||
						strings.HasPrefix(low, "testruntimeonly") ||
						strings.HasPrefix(low, "testapi")
					for _, match := range gradleProjDepRe.FindAllStringSubmatch(line, -1) {
						dd := langutil.CleanRel(strings.ReplaceAll(match[1], ":", "/"))
						if isTestLine {
							m.gradleTest = append(m.gradleTest, dd)
						} else {
							m.gradleCompile = append(m.gradleCompile, dd)
						}
					}
				}
			}
		}

		byRel[relDir] = m
		if m.isMaven && m.artifactID != "" {
			byMavenArtifact[m.artifactID] = m
			if m.groupID != "" {
				byMavenGA[m.groupID+":"+m.artifactID] = m
			}
		}
		mods = append(mods, m)
		return nil
	})

	if len(mods) == 0 {
		return nil
	}

	// Build resolved compile and test dependency graphs across modules.
	compileAdj := make(map[*jvmMod][]*jvmMod, len(mods))
	testAdj := make(map[*jvmMod][]*jvmMod, len(mods))

	for _, m := range mods {
		seenC := map[*jvmMod]bool{m: true}
		seenT := map[*jvmMod]bool{m: true}
		addEdge := func(dep *jvmMod, isTest bool) {
			if dep == nil || dep == m {
				return
			}
			if isTest {
				if !seenT[dep] {
					seenT[dep] = true
					testAdj[m] = append(testAdj[m], dep)
				}
			} else {
				if !seenC[dep] {
					seenC[dep] = true
					compileAdj[m] = append(compileAdj[m], dep)
				}
			}
		}
		if m.isMaven {
			for _, md := range m.mavenDeps {
				var dep *jvmMod
				if md.groupID != "" {
					dep = byMavenGA[md.groupID+":"+md.artifactID]
				}
				if dep == nil {
					dep = byMavenArtifact[md.artifactID]
				}
				addEdge(dep, md.isTest)
			}
		} else {
			for _, dd := range m.gradleCompile {
				addEdge(byRel[dd], false)
			}
			for _, dd := range m.gradleTest {
				addEdge(byRel[dd], true)
			}
		}
	}

	canReach := func(start, target *jvmMod) bool {
		visited := map[*jvmMod]bool{start: true}
		queue := []*jvmMod{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range compileAdj[cur] {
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

	hasRootPom := fileExists(filepath.Join(workspaceRoot, "pom.xml"))
	hasRootGradlew := fileExists(filepath.Join(workspaceRoot, "gradlew"))
	hasRootSettings := fileExists(filepath.Join(workspaceRoot, "settings.gradle")) ||
		fileExists(filepath.Join(workspaceRoot, "settings.gradle.kts"))
	_, hasSystemGradleErr := exec.LookPath("gradle")
	hasSystemGradle := hasSystemGradleErr == nil

	javaVer := langutil.DetectToolVersionInEnv(env, "jvm", "java", "-version")

	for _, m := range mods {
		var compileDeps []string
		for _, dep := range compileAdj[m] {
			if !canReach(dep, m) {
				compileDeps = append(compileDeps, dep.compileID)
			}
		}
		sort.Strings(compileDeps)

		// Compute transitive runtime deps for jvm-test (own compile + transitive compile deps + test-scope deps).
		rtSet := map[string]bool{m.compileID: true}
		visited := map[*jvmMod]bool{m: true}
		var queue []*jvmMod
		enqueue := func(list []*jvmMod) {
			for _, dep := range list {
				if !visited[dep] {
					visited[dep] = true
					rtSet[dep.compileID] = true
					queue = append(queue, dep)
				}
			}
		}
		enqueue(compileAdj[m])
		enqueue(testAdj[m])
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			enqueue(compileAdj[cur])
		}
		runtimeDeps := make([]string, 0, len(rtSet))
		for addr := range rtSet {
			runtimeDeps = append(runtimeDeps, addr)
		}
		sort.Strings(runtimeDeps)

		var compileCmd, testCmd []string
		modDir := m.relDir
		if m.isMaven {
			if hasRootPom && m.relDir != "" {
				modDir = ""
				compileCmd = []string{"mvn", "-q", "-pl", m.relDir, "-am", "test-compile"}
				testCmd = []string{"mvn", "-q", "-pl", m.relDir, "test"}
			} else {
				compileCmd = []string{"mvn", "-q", "test-compile"}
				testCmd = []string{"mvn", "-q", "test"}
			}
		} else {
			hasLocalGradlew := fileExists(filepath.Join(m.absDir, "gradlew"))
			if m.relDir != "" && !hasLocalGradlew && (hasRootGradlew || hasRootSettings) {
				modDir = ""
				gradleBin := "./gradlew"
				if !hasRootGradlew && hasSystemGradle {
					gradleBin = "gradle"
				}
				sub := ":" + strings.ReplaceAll(m.relDir, "/", ":")
				compileCmd = []string{gradleBin, sub + ":testClasses"}
				testCmd = []string{gradleBin, sub + ":test"}
			} else {
				gradleBin := "./gradlew"
				if !hasLocalGradlew && !(m.relDir == "" && hasRootGradlew) && hasSystemGradle {
					gradleBin = "gradle"
				}
				compileCmd = []string{gradleBin, "testClasses"}
				testCmd = []string{gradleBin, "test"}
			}
		}

		_ = g.AddTarget(&graph.Target{
			Address:           m.compileID,
			Language:          "java",
			Kind:              graph.KindCompile,
			Dir:               m.relDir,
			ModuleDir:         modDir,
			Deps:              compileDeps,
			Command:           compileCmd,
			Inputs:            m.inputs,
			NonTestInputs:     m.nonTest,
			Toolchain:         javaVer,
			Platform:          "any",
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "jvm",
		})
		_ = g.AddTarget(&graph.Target{
			Address:           m.testID,
			Language:          "java",
			Kind:              graph.KindTest,
			Dir:               m.relDir,
			ModuleDir:         modDir,
			RuntimeDeps:       runtimeDeps,
			Command:           testCmd,
			Inputs:            m.inputs,
			NonTestInputs:     m.nonTest,
			Toolchain:         javaVer,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			DiagnosticsFormat: "jvm",
		})
	}
	return nil
}

package golang

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/langutil"
)

type goModule struct {
	Dir        string // workspace-relative slash path, "" for root
	AbsDir     string
	GoModPath  string // workspace-relative path to go.mod
	GoSumPath  string // workspace-relative path to go.sum (if present)
	ModulePath string
	Malformed  bool // true when go.mod is unreadable or lacks a valid module declaration
}

type goWorkConfig struct {
	Active   bool
	Invalid  bool
	WorkFile string // workspace-relative path (if inside workspace)
	AbsWork  string // absolute path to go.work
	SumFile  string // workspace-relative path to go.work.sum (if present)
	UseDirs  map[string]bool
}

type goListError struct {
	Pos string `json:"Pos"`
	Err string `json:"Err"`
}

type goListModule struct {
	Path    string        `json:"Path"`
	Version string        `json:"Version"`
	Replace *goListModule `json:"Replace"`
	Main    bool          `json:"Main"`
	Dir     string        `json:"Dir"`
	GoMod   string        `json:"GoMod"`
}

// isMutableExternalGoDep reports whether a non-stdlib Go package resolved
// outside workspaceRoot comes from a mutable local directory (such as a local
// `replace foo => ../shared`, an external `go.work use ../mod` main module, or
// an unversioned GOPATH package) rather than an immutable pinned module version
// in GOMODCACHE.
func isMutableExternalGoDep(depLP *goListPkg) bool {
	if depLP == nil || depLP.Standard {
		return false
	}
	m := depLP.Module
	if m == nil {
		return true
	}
	if m.Main {
		return true
	}
	if m.Replace != nil {
		return strings.TrimSpace(m.Replace.Version) == ""
	}
	return strings.TrimSpace(m.Version) == ""
}

type goListPkg struct {
	Dir             string        `json:"Dir"`
	ImportPath      string        `json:"ImportPath"`
	Name            string        `json:"Name"`
	ForTest         string        `json:"ForTest"`
	Standard        bool          `json:"Standard"`
	Module          *goListModule `json:"Module"`
	GoFiles         []string      `json:"GoFiles"`
	CgoFiles        []string      `json:"CgoFiles"`
	CFiles          []string      `json:"CFiles"`
	CXXFiles        []string      `json:"CXXFiles"`
	MFiles          []string      `json:"MFiles"`
	HFiles          []string      `json:"HFiles"`
	FFiles          []string      `json:"FFiles"`
	SFiles          []string      `json:"SFiles"`
	SwigFiles       []string      `json:"SwigFiles"`
	SwigCXXFiles    []string      `json:"SwigCXXFiles"`
	SysoFiles       []string      `json:"SysoFiles"`
	TestGoFiles     []string      `json:"TestGoFiles"`
	XTestGoFiles    []string      `json:"XTestGoFiles"`
	EmbedFiles      []string      `json:"EmbedFiles"`
	TestEmbedFiles  []string      `json:"TestEmbedFiles"`
	XTestEmbedFiles []string      `json:"XTestEmbedFiles"`
	Imports         []string      `json:"Imports"`
	TestImports     []string      `json:"TestImports"`
	XTestImports    []string      `json:"XTestImports"`
	Deps            []string      `json:"Deps"`
	Incomplete      bool          `json:"Incomplete"`
	Error           *goListError  `json:"Error"`
	DepsErrors      []goListError `json:"DepsErrors"`
}

func (p *goListPkg) hasError() bool {
	return p == nil || p.Incomplete || p.Error != nil || len(p.DepsErrors) > 0
}

func (p *goListPkg) nonTestBaseFiles() []string {
	var out []string
	for _, list := range [][]string{
		p.GoFiles, p.CgoFiles, p.CFiles, p.CXXFiles, p.MFiles, p.HFiles,
		p.FFiles, p.SFiles, p.SwigFiles, p.SwigCXXFiles, p.SysoFiles, p.EmbedFiles,
	} {
		out = append(out, list...)
	}
	return out
}

func (p *goListPkg) testBaseFiles() []string {
	var out []string
	for _, list := range [][]string{
		p.TestGoFiles, p.XTestGoFiles, p.TestEmbedFiles, p.XTestEmbedFiles,
	} {
		out = append(out, list...)
	}
	return out
}

type discoveredGoPkg struct {
	Module            *goModule
	Dir               string // workspace-relative slash path
	RelToModule       string
	ImportPath        string
	PkgName           string
	NonTestFiles      []string // workspace-relative
	TestFiles         []string // workspace-relative
	ExtraData         []string // testdata, migrations, package-local data
	VendorFiles       []string // workspace-relative vendored/external workspace files from -deps
	CompileDepDir     []string // direct workspace package dirs
	TestDepDir        []string // direct test-only workspace package dirs
	TestClosureDepDir []string // transitive workspace package dirs imported by tests (from go list -deps -test)
	HasTests          bool
	Incomplete        bool
}

// discoverGoTargets orchestrates the active Go toolchain (`go list -e -deps -test -json`)
// per module/workspace under the exact resolved execution environment and flags,
// translating compiler-selected files, embeds, vendored deps, and imports into
// graph.Graph targets without custom Go build-tag or parser re-implementation.
func discoverGoTargets(
	workspaceRoot, account, goVersion string,
	crossTargets map[string]bool,
	traceDeps bool,
	env map[string]string,
	g *graph.Graph,
) error {
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		absRoot = filepath.Clean(workspaceRoot)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		canonRoot = absRoot
	}

	modules, err := findGoModules(absRoot)
	if err != nil || len(modules) == 0 {
		return err
	}

	// Resolve GOENV, GOWORK, and GOFLAGS once for BOTH native `go list` discovery
	// and target execution so discovery and execution never diverge.
	// Load GOENV first with Go's exact readEnvFile rules (preserving exact path
	// bytes and raw unstripped values including quotes and trailing spaces).
	effectiveEnv := make(map[string]string, len(env)+2)
	for k, v := range env {
		effectiveEnv[k] = v
	}
	if effectiveEnv["GOENV"] == "" {
		effectiveEnv["GOENV"] = "off"
	}
	goEnvFileVals := loadGoEnvFileValues(effectiveEnv["GOENV"])
	lookupEff := func(key string) string {
		if v, ok := effectiveEnv[key]; ok && v != "" {
			return v
		}
		return goEnvFileVals[key]
	}
	goWork, effectiveEnv := resolveGoWorkConfig(absRoot, effectiveEnv, goEnvFileVals)
	cleanUserGoFlags, _ := StripGoTestFilterFlags(lookupEff("GOFLAGS"))
	unmodeledInputFlags := hasUnmodeledGoInputFlag(cleanUserGoFlags)

	vetGoFlags := "-mod=readonly -buildvcs=false"
	testGoFlags := "-mod=readonly -buildvcs=false"
	buildGoFlags := "-mod=readonly -buildvcs=false -trimpath"
	if cleanUserGoFlags != "" {
		vetGoFlags += " " + cleanUserGoFlags
		testGoFlags += " " + cleanUserGoFlags
		buildGoFlags += " " + cleanUserGoFlags
	}
	vendorMode := parseGoFlagsModMode(testGoFlags) == "vendor"

	modUsesGoWork := func(mod *goModule) bool {
		if !goWork.Active || mod == nil {
			return false
		}
		if goWork.Invalid {
			return true
		}
		return goWork.UseDirs[mod.Dir]
	}

	toWorkspaceRel := func(absPath string) (string, bool) {
		clean := filepath.Clean(absPath)
		if rel, err := filepath.Rel(absRoot, clean); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			rel = filepath.ToSlash(rel)
			if rel == "." {
				rel = ""
			}
			return rel, true
		}
		if canonRoot != absRoot {
			if rel, err := filepath.Rel(canonRoot, clean); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				rel = filepath.ToSlash(rel)
				if rel == "." {
					rel = ""
				}
				return rel, true
			}
		}
		return "", false
	}

	modByDir := make(map[string]*goModule, len(modules))
	for _, m := range modules {
		modByDir[m.Dir] = m
	}
	owningModule := func(relDir string) *goModule {
		cur := relDir
		for {
			if m, ok := modByDir[cur]; ok {
				return m
			}
			if cur == "" {
				return nil
			}
			next := path.Dir(cur)
			if next == "." {
				next = ""
			}
			if next == cur {
				return nil
			}
			cur = next
		}
	}

	// Collect workspace-local testdata/ (including hidden & underscore subdirs),
	// orphaned ancestor testdata/, migrations SQL, and package-local data files.
	auxData := scanGoAuxiliaryData(absRoot, modules)

	// Invoke `go list -e -deps -test -json ./...` per module concurrently using
	// the exact resolved execution env.
	type modListResult struct {
		mod      *goModule
		pkgs     []*goListPkg
		listFail bool
	}
	modResults := make([]modListResult, len(modules))
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxInt(2, runtime.GOMAXPROCS(0)))
	for i, m := range modules {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, mod *goModule) {
			defer wg.Done()
			defer func() { <-sem }()
			modEnv := buildGoSubprocessEnv(effectiveEnv, goWork, modUsesGoWork(mod), testGoFlags, nil)
			pkgs, ok := runGoListJSON(mod.AbsDir, modEnv, "-e", "-deps", "-test", "-json", "./...")
			modResults[idx] = modListResult{mod: mod, pkgs: pkgs, listFail: !ok}
		}(i, m)
	}
	wg.Wait()

	// Build unified package table across all modules, keeping go-list import
	// resolutions strictly scoped to each originating module's invocation so
	// independent local replace directives (e.g. GOWORK=off with module A -> liba
	// and module B -> libb) never bleed across modules.
	pkgByDir := make(map[string]*discoveredGoPkg)
	modListPkgByImport := make(map[string]map[string]*goListPkg, len(modules))
	modTestAuxDeps := make(map[string]map[string][]*goListPkg, len(modules))
	pkgListRaw := make(map[string]*goListPkg) // relDir -> main goListPkg
	modListFailed := make(map[string]bool)

	for _, mr := range modResults {
		if mr.listFail || mr.mod.Malformed {
			modListFailed[mr.mod.Dir] = true
		}
		impMap := modListPkgByImport[mr.mod.Dir]
		if impMap == nil {
			impMap = make(map[string]*goListPkg)
			modListPkgByImport[mr.mod.Dir] = impMap
		}
		auxMap := modTestAuxDeps[mr.mod.Dir]
		if auxMap == nil {
			auxMap = make(map[string][]*goListPkg)
			modTestAuxDeps[mr.mod.Dir] = auxMap
		}
		for _, lp := range mr.pkgs {
			if lp == nil {
				continue
			}
			if lp.ForTest == "" && lp.ImportPath != "" {
				if _, exists := impMap[lp.ImportPath]; !exists {
					impMap[lp.ImportPath] = lp
				}
			}
			if lp.ForTest != "" {
				auxMap[lp.ForTest] = append(auxMap[lp.ForTest], lp)
				continue
			}
			if lp.Standard || lp.Dir == "" {
				continue
			}
			relDir, inside := toWorkspaceRel(lp.Dir)
			if !inside || isUnderVendor(relDir) {
				continue
			}
			owner := owningModule(relDir)
			if owner == nil || owner.Dir != mr.mod.Dir {
				continue
			}
			if _, exists := pkgListRaw[relDir]; exists {
				continue
			}
			pkgListRaw[relDir] = lp
		}
	}

	// Fail-closed fallback: if `go list` failed completely for a module (e.g.
	// missing vendor/ under -mod=vendor or broken/unreadable go.mod), discover its
	// package directories directly on disk (or fall back to the module root itself
	// if no .go files exist yet) and mark every target CacheNone / InputsUncertain
	// so execution still runs and reports the real Go toolchain error.
	for _, m := range modules {
		if !modListFailed[m.Dir] {
			continue
		}
		fallbackDirs := findFallbackGoPkgDirs(absRoot, m, modules)
		if len(fallbackDirs) == 0 {
			fallbackDirs = []string{m.Dir}
		}
		for _, relDir := range fallbackDirs {
			if _, exists := pkgListRaw[relDir]; exists {
				continue
			}
			relToMod := relDirToModule(relDir, m.Dir)
			impPath := m.ModulePath
			if relToMod != "" {
				if impPath != "" {
					impPath = impPath + "/" + relToMod
				} else {
					impPath = relToMod
				}
			}
			goFiles, testFiles := listDirGoFiles(filepath.Join(absRoot, filepath.FromSlash(relDir)))
			pkgListRaw[relDir] = &goListPkg{
				Dir:         filepath.Join(absRoot, filepath.FromSlash(relDir)),
				ImportPath:  impPath,
				GoFiles:     goFiles,
				TestGoFiles: testFiles,
				Incomplete:  true,
			}
		}
	}

	// Index workspace package import paths -> relDir strictly as a fallback when
	// a module's go-list invocation failed to resolve imports.
	importToRelDir := make(map[string]string, len(pkgListRaw))
	for relDir, lp := range pkgListRaw {
		if lp.ImportPath != "" {
			if _, exists := importToRelDir[lp.ImportPath]; !exists {
				importToRelDir[lp.ImportPath] = relDir
			}
		}
	}

	collectPkgFiles := func(lp *goListPkg, relDir string) (nonTest, testFiles []string) {
		for _, f := range lp.nonTestBaseFiles() {
			nonTest = append(nonTest, langutil.JoinRel(relDir, f))
		}
		for _, f := range lp.testBaseFiles() {
			testFiles = append(testFiles, langutil.JoinRel(relDir, f))
		}
		// Resolve local `#include` headers in subdirectories (e.g. include/calc.h
		// or `#cgo CFLAGS: -I${SRCDIR}/../extinc`) when cgo or C sources are active.
		if len(lp.CgoFiles) > 0 || len(lp.CFiles) > 0 || len(lp.CXXFiles) > 0 {
			extraHeaders := resolveCgoIncludeHeaders(absRoot, lp.Dir, lp.CgoFiles, lp.CFiles, lp.CXXFiles, lp.HFiles)
			nonTest = append(nonTest, extraHeaders...)
		}
		return dedupeSortedStrings(nonTest), dedupeSortedStrings(testFiles)
	}

	// Translate each workspace package into a discoveredGoPkg.
	for relDir, lp := range pkgListRaw {
		owner := owningModule(relDir)
		if owner == nil {
			continue
		}
		ownerListByImport := modListPkgByImport[owner.Dir]
		ownerTestAux := modTestAuxDeps[owner.Dir]

		nonTest, testFiles := collectPkgFiles(lp, relDir)
		hasTests := len(testFiles) > 0
		if !hasTests && lp.hasError() {
			// Broken syntax inside a *_test.go can cause go list -e to omit TestGoFiles;
			// check disk so the failing test target is still created and executed.
			_, diskTests := listDirGoFiles(lp.Dir)
			if len(diskTests) > 0 {
				hasTests = true
				for _, f := range diskTests {
					testFiles = append(testFiles, langutil.JoinRel(relDir, f))
				}
				testFiles = dedupeSortedStrings(testFiles)
			}
		}

		// Collect workspace-internal compile & test deps, plus vendored/local-workspace
		// dep files not represented as workspace targets, strictly from owner's go list.
		compileDepSet := make(map[string]bool)
		testDepSet := make(map[string]bool)
		vendorFileSet := make(map[string]bool)
		hasMutableExternalDep := false

		addExternalDepFiles := func(depImp string) {
			depLP := ownerListByImport[depImp]
			if depLP == nil || depLP.Standard || depLP.Dir == "" {
				return
			}
			depRelDir, inside := toWorkspaceRel(depLP.Dir)
			if !inside {
				if isMutableExternalGoDep(depLP) {
					hasMutableExternalDep = true
				}
				return
			}
			if _, isWorkspacePkg := pkgListRaw[depRelDir]; isWorkspacePkg {
				return
			}
			nt, _ := collectPkgFiles(depLP, depRelDir)
			for _, f := range nt {
				vendorFileSet[f] = true
			}
		}

		resolveImportRelDir := func(imp string) (string, bool) {
			if depLP := ownerListByImport[imp]; depLP != nil && !depLP.Standard && depLP.Dir != "" {
				if depRelDir, inside := toWorkspaceRel(depLP.Dir); inside {
					if _, isWorkspacePkg := pkgListRaw[depRelDir]; isWorkspacePkg {
						return depRelDir, true
					}
				}
				return "", false
			}
			if modListFailed[owner.Dir] {
				depDir, ok := importToRelDir[imp]
				return depDir, ok
			}
			return "", false
		}

		for _, imp := range lp.Imports {
			if depDir, ok := resolveImportRelDir(imp); ok && depDir != relDir {
				compileDepSet[depDir] = true
			}
		}
		for _, depImp := range lp.Deps {
			addExternalDepFiles(depImp)
		}
		testClosureDepSet := make(map[string]bool)
		for _, imp := range append(append([]string(nil), lp.TestImports...), lp.XTestImports...) {
			if depDir, ok := resolveImportRelDir(imp); ok && depDir != relDir && !compileDepSet[depDir] {
				testDepSet[depDir] = true
				testClosureDepSet[depDir] = true
			}
		}
		for _, tlp := range ownerTestAux[lp.ImportPath] {
			for _, depImp := range tlp.Deps {
				addExternalDepFiles(depImp)
				if depDir, ok := resolveImportRelDir(depImp); ok && depDir != relDir {
					testClosureDepSet[depDir] = true
				}
			}
		}

		// Attach vendor/modules.txt when -mod=vendor is active.
		if vendorMode {
			for _, cand := range []string{
				langutil.JoinRel(owner.Dir, "vendor/modules.txt"),
				"vendor/modules.txt",
			} {
				if _, serr := os.Stat(filepath.Join(absRoot, filepath.FromSlash(cand))); serr == nil {
					vendorFileSet[cand] = true
				}
			}
		}

		incomplete := lp.hasError() || modListFailed[owner.Dir] || hasMutableExternalDep || unmodeledInputFlags || goWork.Invalid
		for _, tlp := range ownerTestAux[lp.ImportPath] {
			if tlp.hasError() {
				incomplete = true
			}
		}

		var extraData []string
		extraData = append(extraData, auxData.pkgData[relDir]...)
		extraData = append(extraData, auxData.modOrphanTestdata[owner.Dir]...)

		pkgByDir[relDir] = &discoveredGoPkg{
			Module:            owner,
			Dir:               relDir,
			RelToModule:       relDirToModule(relDir, owner.Dir),
			ImportPath:        lp.ImportPath,
			PkgName:           lp.Name,
			NonTestFiles:      nonTest,
			TestFiles:         testFiles,
			ExtraData:         dedupeSortedStrings(extraData),
			VendorFiles:       sortedStringKeys(vendorFileSet),
			CompileDepDir:     sortedPackageDirs(compileDepSet),
			TestDepDir:        sortedPackageDirs(testDepSet),
			TestClosureDepDir: sortedPackageDirs(testClosureDepSet),
			HasTests:          hasTests,
			Incomplete:        incomplete,
		}
	}

	// Deterministic package iteration order.
	pkgDirs := make([]string, 0, len(pkgByDir))
	for d := range pkgByDir {
		pkgDirs = append(pkgDirs, d)
	}
	sort.Strings(pkgDirs)

	vetAddrFor := func(p *discoveredGoPkg) string {
		return (graph.Address{Account: account, Dir: p.Dir, Name: "vet"}).Canonical()
	}

	// Reachability helper on compile edges so test-only dep edges stay strictly acyclic.
	canReachCompile := func(startDir, targetDir string) bool {
		if startDir == targetDir {
			return true
		}
		visited := map[string]bool{startDir: true}
		q := []string{startDir}
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			p := pkgByDir[cur]
			if p == nil {
				continue
			}
			for _, depDir := range p.CompileDepDir {
				if depDir == targetDir {
					return true
				}
				if !visited[depDir] {
					visited[depDir] = true
					q = append(q, depDir)
				}
			}
		}
		return false
	}

	toolchain := "go:" + goVersion
	hostPlatform := resolveGoPlatform(effectiveEnv, goEnvFileVals)

	for _, dir := range pkgDirs {
		p := pkgByDir[dir]
		if len(p.NonTestFiles) == 0 && len(p.TestFiles) == 0 && !p.Incomplete {
			continue
		}

		relPkgSpec := "."
		if p.RelToModule != "" {
			relPkgSpec = "./" + p.RelToModule
		}

		baseEnv := map[string]string{
			"GOENV": effectiveEnv["GOENV"],
		}
		if modUsesGoWork(p.Module) && goWork.AbsWork != "" {
			baseEnv["GOWORK"] = goWork.AbsWork
		} else {
			baseEnv["GOWORK"] = "off"
		}
		cloneWithFlags := func(flags string) map[string]string {
			m := make(map[string]string, len(baseEnv)+1)
			for k, v := range baseEnv {
				m[k] = v
			}
			m["GOFLAGS"] = flags
			return m
		}

		// Manifest inputs bound to every target in this package.
		var manifestInputs []string
		if p.Module.GoModPath != "" {
			manifestInputs = append(manifestInputs, p.Module.GoModPath)
		}
		if p.Module.GoSumPath != "" {
			manifestInputs = append(manifestInputs, p.Module.GoSumPath)
		}
		if modUsesGoWork(p.Module) {
			if goWork.WorkFile != "" {
				manifestInputs = append(manifestInputs, goWork.WorkFile)
			}
			if goWork.SumFile != "" {
				manifestInputs = append(manifestInputs, goWork.SumFile)
			}
		}
		if flagInputs := collectWorkspaceGoFlagInputs(cleanUserGoFlags, p.Module.AbsDir, toWorkspaceRel); len(flagInputs) > 0 {
			manifestInputs = append(manifestInputs, flagInputs...)
		}

		vetDeps := make([]string, 0, len(p.CompileDepDir))
		for _, depDir := range p.CompileDepDir {
			if depPkg := pkgByDir[depDir]; depPkg != nil {
				vetDeps = append(vetDeps, vetAddrFor(depPkg))
			}
		}
		sort.Strings(vetDeps)

		var testDepExtraFiles []string
		var nonCyclicTestDepVets []string
		vetIncomplete := p.Incomplete

		// Walk the full transitive compile closure reachable from all direct
		// test-only imports and go-list test aux Deps (including cyclic test
		// imports, without introducing vet<->vet DAG cycles) so `go vet`
		// invalidates whenever any transitive type/alias dependency changes.
		visitedTestClosure := map[string]bool{p.Dir: true}
		var testClosureQueue []string
		enqueueTestClosure := func(depDir string) {
			if visitedTestClosure[depDir] {
				return
			}
			visitedTestClosure[depDir] = true
			testClosureQueue = append(testClosureQueue, depDir)
		}
		for _, depDir := range p.TestDepDir {
			depPkg := pkgByDir[depDir]
			if depPkg == nil {
				vetIncomplete = true
				continue
			}
			enqueueTestClosure(depDir)
			if !canReachCompile(depDir, p.Dir) {
				nonCyclicTestDepVets = append(nonCyclicTestDepVets, vetAddrFor(depPkg))
			}
		}
		for _, depDir := range p.TestClosureDepDir {
			enqueueTestClosure(depDir)
		}
		for len(testClosureQueue) > 0 {
			curDir := testClosureQueue[0]
			testClosureQueue = testClosureQueue[1:]
			depPkg := pkgByDir[curDir]
			if depPkg == nil {
				vetIncomplete = true
				continue
			}
			if depPkg.Incomplete {
				vetIncomplete = true
			}
			testDepExtraFiles = append(testDepExtraFiles, depPkg.NonTestFiles...)
			testDepExtraFiles = append(testDepExtraFiles, depPkg.VendorFiles...)
			if depPkg.Module != nil {
				if depPkg.Module.GoModPath != "" {
					testDepExtraFiles = append(testDepExtraFiles, depPkg.Module.GoModPath)
				}
				if depPkg.Module.GoSumPath != "" {
					testDepExtraFiles = append(testDepExtraFiles, depPkg.Module.GoSumPath)
				}
			}
			for _, nextDir := range depPkg.CompileDepDir {
				enqueueTestClosure(nextDir)
			}
		}

		// Also propagate incompleteness from direct/transitive compile deps.
		if !vetIncomplete && len(p.CompileDepDir) > 0 {
			visitedCompile := map[string]bool{p.Dir: true}
			cq := append([]string(nil), p.CompileDepDir...)
			for len(cq) > 0 {
				curDir := cq[0]
				cq = cq[1:]
				if visitedCompile[curDir] {
					continue
				}
				visitedCompile[curDir] = true
				cp := pkgByDir[curDir]
				if cp == nil || cp.Incomplete {
					vetIncomplete = true
					break
				}
				cq = append(cq, cp.CompileDepDir...)
			}
		}

		nonTestInputs := dedupeSortedStrings(append([]string(nil), p.NonTestFiles...))
		compileOnlyInputs := dedupeSortedStrings(append(append(append([]string(nil), p.NonTestFiles...), manifestInputs...), p.VendorFiles...))
		vetInputs := dedupeSortedStrings(append(append(append([]string(nil), compileOnlyInputs...), p.TestFiles...), testDepExtraFiles...))

		staticCacheMode := graph.CacheStrict
		staticCompleteness := graph.InputsToolchainStatic
		if p.Incomplete {
			staticCacheMode = graph.CacheNone
			staticCompleteness = graph.InputsUncertain
		}
		vetCacheMode := staticCacheMode
		vetCompleteness := staticCompleteness
		if vetIncomplete {
			vetCacheMode = graph.CacheNone
			vetCompleteness = graph.InputsUncertain
		}

		// 1. `:vet` target (native `go vet` with compiler-selected inputs).
		vetTarget := &graph.Target{
			Address:           vetAddrFor(p),
			Language:          "go",
			Kind:              graph.KindVet,
			Dir:               p.Dir,
			ModuleDir:         p.Module.Dir,
			PackagePath:       p.ImportPath,
			Command:           []string{"go", "vet", relPkgSpec},
			Env:               cloneWithFlags(vetGoFlags),
			Deps:              vetDeps,
			Inputs:            vetInputs,
			NonTestInputs:     nonTestInputs,
			Toolchain:         toolchain,
			Platform:          hostPlatform,
			CacheMode:         vetCacheMode,
			InputCompleteness: vetCompleteness,
			DiagnosticsFormat: "go-vet",
			Required:          true,
		}
		if err := g.AddTarget(vetTarget); err != nil {
			return err
		}

		// 2. `:test` target (native `go test -json -count=1`).
		if p.HasTests {
			rtDepSet := map[string]bool{vetTarget.Address: true}
			for _, d := range vetDeps {
				rtDepSet[d] = true
			}
			for _, d := range nonCyclicTestDepVets {
				rtDepSet[d] = true
			}
			testInputs := append(append([]string(nil), vetInputs...), p.ExtraData...)

			testCacheMode := graph.CacheStrict
			testCompleteness := graph.InputsWholeWorkspace
			testTraceVFS := false
			if p.Incomplete {
				testCacheMode = graph.CacheNone
				testCompleteness = graph.InputsUncertain
			} else if traceDeps {
				testTraceVFS = true
				testCompleteness = graph.InputsToolchainAndTraced
			}

			testTarget := &graph.Target{
				Address:           (graph.Address{Account: account, Dir: p.Dir, Name: "test"}).Canonical(),
				Language:          "go",
				Kind:              graph.KindTest,
				Dir:               p.Dir,
				ModuleDir:         p.Module.Dir,
				PackagePath:       p.ImportPath,
				Command:           []string{"go", "test", "-json", "-count=1", relPkgSpec},
				Env:               cloneWithFlags(testGoFlags),
				RuntimeDeps:       sortedStringKeys(rtDepSet),
				Inputs:            dedupeSortedStrings(testInputs),
				NonTestInputs:     nonTestInputs,
				Toolchain:         toolchain,
				Platform:          hostPlatform,
				CacheMode:         testCacheMode,
				InputCompleteness: testCompleteness,
				TraceVFS:          testTraceVFS,
				DiagnosticsFormat: "go-test-json",
				Required:          true,
			}
			if err := g.AddTarget(testTarget); err != nil {
				return err
			}
		}

		// 3. `:build` target for `package main` binaries (+ optional `--cross-os`).
		if p.PkgName == "main" && len(p.NonTestFiles) > 0 {
			rtDeps := append([]string{vetTarget.Address}, vetDeps...)
			buildTarget := &graph.Target{
				Address:           (graph.Address{Account: account, Dir: p.Dir, Name: "build"}).Canonical(),
				Language:          "go",
				Kind:              graph.KindBuild,
				Dir:               p.Dir,
				ModuleDir:         p.Module.Dir,
				PackagePath:       p.ImportPath,
				Command:           []string{"go", "build", "-o", os.DevNull, relPkgSpec},
				Env:               cloneWithFlags(buildGoFlags),
				RuntimeDeps:       dedupeSortedStrings(rtDeps),
				Inputs:            compileOnlyInputs,
				NonTestInputs:     nonTestInputs,
				Toolchain:         toolchain,
				Platform:          hostPlatform,
				CacheMode:         staticCacheMode,
				InputCompleteness: staticCompleteness,
				DiagnosticsFormat: "go-build",
				Required:          true,
			}
			if err := g.AddTarget(buildTarget); err != nil {
				return err
			}

			if len(crossTargets) > 0 && (crossTargets["*"] || crossTargets[p.Dir] || crossTargets[p.RelToModule]) {
				for _, targetOS := range []string{"darwin", "windows"} {
					crossEnv := cloneWithFlags(buildGoFlags)
					crossEnv["CGO_ENABLED"] = "0"
					crossEnv["GOOS"] = targetOS
					crossEnv["GOARCH"] = "arm64"

					// Query the active Go toolchain itself for the cross-OS file closure!
					crossSubEnv := buildGoSubprocessEnv(effectiveEnv, goWork, modUsesGoWork(p.Module), buildGoFlags, map[string]string{
						"CGO_ENABLED": "0",
						"GOOS":        targetOS,
						"GOARCH":      "arm64",
					})
					crossPkgs, crossOK := runGoListJSON(p.Module.AbsDir, crossSubEnv, "-e", "-deps", "-json", relPkgSpec)

					crossInputSet := make(map[string]bool)
					for _, mf := range manifestInputs {
						crossInputSet[mf] = true
					}
					crossRTDepSet := map[string]bool{vetTarget.Address: true}
					crossIncomplete := !crossOK || p.Incomplete || unmodeledInputFlags

					if crossOK && len(crossPkgs) > 0 {
						for _, cp := range crossPkgs {
							if cp == nil {
								continue
							}
							if cp.hasError() {
								crossIncomplete = true
							}
							if cp.Standard || cp.Dir == "" {
								continue
							}
							cRelDir, inside := toWorkspaceRel(cp.Dir)
							if !inside {
								if isMutableExternalGoDep(cp) {
									crossIncomplete = true
								}
								continue
							}
							nt, _ := collectPkgFiles(cp, cRelDir)
							for _, f := range nt {
								crossInputSet[f] = true
							}
							if cp.Module != nil && cp.Module.GoMod != "" {
								if relMod, ok := toWorkspaceRel(cp.Module.GoMod); ok {
									crossInputSet[relMod] = true
									sumAbs := strings.TrimSuffix(cp.Module.GoMod, ".mod") + ".sum"
									if _, serr := os.Stat(sumAbs); serr == nil {
										if relSum, ok := toWorkspaceRel(sumAbs); ok {
											crossInputSet[relSum] = true
										}
									}
								}
							}
							if hostPkg := pkgByDir[cRelDir]; hostPkg != nil {
								crossRTDepSet[vetAddrFor(hostPkg)] = true
							}
						}
					} else {
						for _, f := range vetInputs {
							crossInputSet[f] = true
						}
					}
					if vendorMode {
						for _, cand := range []string{
							langutil.JoinRel(p.Module.Dir, "vendor/modules.txt"),
							"vendor/modules.txt",
						} {
							if _, serr := os.Stat(filepath.Join(absRoot, filepath.FromSlash(cand))); serr == nil {
								crossInputSet[cand] = true
							}
						}
					}

					crossCacheMode := graph.CacheStrict
					crossCompleteness := graph.InputsToolchainStatic
					if crossIncomplete {
						crossCacheMode = graph.CacheNone
						crossCompleteness = graph.InputsUncertain
					}

					crossTarget := &graph.Target{
						Address:           (graph.Address{Account: account, Dir: p.Dir, Name: "build-" + targetOS + "-arm64"}).Canonical(),
						Language:          "go",
						Kind:              graph.KindBuild,
						Dir:               p.Dir,
						ModuleDir:         p.Module.Dir,
						PackagePath:       p.ImportPath,
						Command:           []string{"go", "build", "-o", os.DevNull, relPkgSpec},
						Env:               crossEnv,
						RuntimeDeps:       sortedStringKeys(crossRTDepSet),
						Inputs:            sortedStringKeys(crossInputSet),
						NonTestInputs:     nonTestInputs,
						Toolchain:         toolchain,
						Platform:          targetOS + "/arm64",
						CacheMode:         crossCacheMode,
						InputCompleteness: crossCompleteness,
						DiagnosticsFormat: "go-build",
						Required:          true,
					}
					if err := g.AddTarget(crossTarget); err != nil {
						return err
					}
				}
			}
		}
	}

	// Collect resolved external Go modules (only modules inside GOMODCACHE, never
	// the entire host module cache) so isolated sandboxes materialize and content-hash
	// exclusively the resolved dependency tree and every action binds PinnedDepsDigest.
	collectPinnedGoModules(modules, effectiveEnv, goWork, modUsesGoWork, testGoFlags, vendorMode, absRoot, canonRoot, g)

	return nil
}

func collectPinnedGoModules(
	modules []*goModule,
	effectiveEnv map[string]string,
	goWork goWorkConfig,
	modUsesGoWork func(*goModule) bool,
	testGoFlags string,
	vendorMode bool,
	absRoot, canonRoot string,
	g *graph.Graph,
) {
	if g == nil || len(modules) == 0 || vendorMode {
		return
	}
	// Fast path: skip invoking `go list -m` when no module's go.mod declares
	// external requirements (stdlib-only workspaces need zero external modules),
	// unless an explicit `-modfile` flag may introduce external requirements.
	_, hasModFileFlag := graph.ExtractGoFlagValue(testGoFlags, "modfile")
	var modsWithRequire []*goModule
	for _, m := range modules {
		if m == nil || m.Malformed {
			continue
		}
		if hasModFileFlag {
			modsWithRequire = append(modsWithRequire, m)
			continue
		}
		raw, err := os.ReadFile(filepath.Join(absRoot, filepath.FromSlash(m.GoModPath)))
		if err != nil {
			continue
		}
		if strings.Contains(string(raw), "require") {
			modsWithRequire = append(modsWithRequire, m)
		}
	}
	if len(modsWithRequire) == 0 {
		return
	}

	// Resolve active GOMODCACHE under effectiveEnv.
	modCacheRoot := strings.TrimSpace(effectiveEnv["GOMODCACHE"])
	if modCacheRoot == "" {
		baseEnv := buildGoSubprocessEnv(effectiveEnv, goWork, false, "", nil)
		cmd := exec.Command("go", "env", "GOMODCACHE")
		cmd.Dir = absRoot
		cmd.Env = baseEnv
		if out, err := cmd.Output(); err == nil {
			modCacheRoot = strings.TrimSpace(string(out))
		}
	}
	if modCacheRoot != "" {
		if canon, err := filepath.EvalSymlinks(modCacheRoot); err == nil {
			modCacheRoot = filepath.Clean(canon)
		} else if abs, err := filepath.Abs(modCacheRoot); err == nil {
			modCacheRoot = filepath.Clean(abs)
		}
	}

	isUnderRoot := func(root, p string) (string, bool) {
		if root == "" || strings.TrimSpace(p) == "" {
			return "", false
		}
		c := filepath.Clean(p)
		if realP, err := filepath.EvalSymlinks(c); err == nil {
			c = filepath.Clean(realP)
		}
		rel, err := filepath.Rel(root, c)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", false
		}
		return c, true
	}
	isUnderWorkspace := func(p string) bool {
		if _, ok := isUnderRoot(absRoot, p); ok {
			return true
		}
		if canonRoot != "" && canonRoot != absRoot {
			if _, ok := isUnderRoot(canonRoot, p); ok {
				return true
			}
		}
		return false
	}
	isUnderModCache := func(p string) (string, bool) {
		c, ok := isUnderRoot(modCacheRoot, p)
		if !ok || c == modCacheRoot {
			return "", false
		}
		return c, true
	}

	dirSet := make(map[string]bool)
	fileSet := make(map[string]bool)
	sawExternalMod := false
	for _, m := range modsWithRequire {
		modEnv := buildGoSubprocessEnv(effectiveEnv, goWork, modUsesGoWork(m), testGoFlags, nil)
		cmd := exec.Command("go", "list", "-e", "-m", "-json", "all")
		cmd.Dir = m.AbsDir
		cmd.Env = modEnv
		out, runErr := cmd.Output()
		decodedAny := false
		dec := json.NewDecoder(bytes.NewReader(out))
		for dec.More() {
			var lm goListModule
			if err := dec.Decode(&lm); err != nil {
				break
			}
			decodedAny = true
			active := &lm
			if lm.Replace != nil {
				active = lm.Replace
			}
			if active.Main {
				continue
			}
			if active.Dir != "" && isUnderWorkspace(active.Dir) {
				continue
			}
			sawExternalMod = true
			if dirPath, ok := isUnderModCache(active.Dir); ok {
				dirSet[dirPath] = true
			}
			if gmPath, ok := isUnderModCache(active.GoMod); ok {
				fileSet[gmPath] = true
				if strings.HasSuffix(gmPath, ".mod") {
					prefix := strings.TrimSuffix(gmPath, ".mod")
					for _, ext := range []string{".ziphash", ".info"} {
						cand := prefix + ext
						if _, serr := os.Stat(cand); serr == nil {
							fileSet[cand] = true
						}
					}
				}
			}
		}
		if runErr != nil && !decodedAny {
			g.PinnedDepsRequired = true
			if g.PinnedDepsError == "" {
				g.PinnedDepsError = "failed to resolve Go module dependencies via `go list -m`: " + runErr.Error()
			}
		}
	}
	if sawExternalMod {
		g.PinnedDepsRequired = true
	}
	if len(dirSet) == 0 && len(fileSet) == 0 {
		return
	}
	g.PinnedDepRoot = modCacheRoot
	for d := range dirSet {
		g.PinnedDepDirs = append(g.PinnedDepDirs, d)
	}
	for f := range fileSet {
		g.PinnedDepFiles = append(g.PinnedDepFiles, f)
	}
	sort.Strings(g.PinnedDepDirs)
	sort.Strings(g.PinnedDepFiles)
}

func collectWorkspaceGoFlagInputs(goFlags, modAbsDir string, toWorkspaceRel func(string) (string, bool)) []string {
	if strings.TrimSpace(goFlags) == "" {
		return nil
	}
	resolveFlagAbs := func(raw string) string {
		if raw == "" {
			return ""
		}
		if filepath.IsAbs(raw) {
			return filepath.Clean(raw)
		}
		return filepath.Clean(filepath.Join(modAbsDir, raw))
	}
	var out []string
	if mf, ok := graph.ExtractGoFlagValue(goFlags, "modfile"); ok {
		abs := resolveFlagAbs(mf)
		if rel, ok := toWorkspaceRel(abs); ok && rel != "" {
			out = append(out, rel)
			sumAbs := strings.TrimSuffix(abs, ".mod") + ".sum"
			if _, serr := os.Stat(sumAbs); serr == nil {
				if sumRel, ok := toWorkspaceRel(sumAbs); ok && sumRel != "" {
					out = append(out, sumRel)
				}
			}
		}
	}
	if ov, ok := graph.ExtractGoFlagValue(goFlags, "overlay"); ok {
		abs := resolveFlagAbs(ov)
		if rel, ok := toWorkspaceRel(abs); ok && rel != "" {
			out = append(out, rel)
		}
		if raw, rerr := os.ReadFile(abs); rerr == nil {
			var parsed struct {
				Replace map[string]string `json:"Replace"`
			}
			if json.Unmarshal(raw, &parsed) == nil {
				for k, v := range parsed.Replace {
					if k != "" {
						if kRel, ok := toWorkspaceRel(resolveFlagAbs(k)); ok && kRel != "" {
							out = append(out, kRel)
						}
					}
					if v != "" {
						if vRel, ok := toWorkspaceRel(resolveFlagAbs(v)); ok && vRel != "" {
							out = append(out, vRel)
						}
					}
				}
			}
		}
	}
	return dedupeSortedStrings(out)
}

func runGoListJSON(workDir string, envSlice []string, args ...string) ([]*goListPkg, bool) {
	cmdArgs := append([]string{"list"}, args...)
	cmd := exec.Command("go", cmdArgs...)
	cmd.Dir = workDir
	cmd.Env = envSlice
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	var pkgs []*goListPkg
	dec := json.NewDecoder(&stdout)
	for dec.More() {
		var p goListPkg
		if derr := dec.Decode(&p); derr != nil {
			return pkgs, false
		}
		pkgs = append(pkgs, &p)
	}
	if err != nil {
		return pkgs, false
	}
	return pkgs, true
}

func buildGoSubprocessEnv(effectiveEnv map[string]string, goWork goWorkConfig, useWork bool, goFlags string, extra map[string]string) []string {
	m := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	// Scrub ambient Go build-control variables from the parent process so
	// discovery strictly honors effectiveEnv rather than leaking host GOFLAGS,
	// GOENV, GOWORK, arch-feature tags, or CGO_ENABLED.
	for _, k := range []string{
		"GOFLAGS", "GOENV", "GOWORK", "GOOS", "GOARCH",
		"GO386", "GOAMD64", "GOARM", "GOARM64", "GOLOONG64",
		"GOMIPS", "GOMIPS64", "GOPPC64", "GORISCV64", "GOWASM",
		"CGO_ENABLED", "GOEXPERIMENT", "GODEBUG",
	} {
		delete(m, k)
	}
	for k, v := range effectiveEnv {
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	if useWork && goWork.AbsWork != "" {
		m["GOWORK"] = goWork.AbsWork
	} else {
		m["GOWORK"] = "off"
	}
	if goFlags != "" {
		m["GOFLAGS"] = goFlags
	}
	for k, v := range extra {
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func resolveGoPlatform(effectiveEnv, goEnvFile map[string]string) string {
	goos := strings.TrimSpace(effectiveEnv["GOOS"])
	if goos == "" {
		goos = strings.TrimSpace(goEnvFile["GOOS"])
	}
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(effectiveEnv["GOARCH"])
	if goarch == "" {
		goarch = strings.TrimSpace(goEnvFile["GOARCH"])
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos + "/" + goarch
}

func findGoModules(workspaceRoot string) ([]*goModule, error) {
	var modules []*goModule
	err := filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if absPath != workspaceRoot && (shouldSkipGoWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "go.mod" {
			return nil
		}
		relMod, err := filepath.Rel(workspaceRoot, absPath)
		if err != nil {
			return nil
		}
		relMod = filepath.ToSlash(relMod)
		dir := path.Dir(relMod)
		if dir == "." {
			dir = ""
		}
		modPath := parseGoModModulePath(absPath)
		mod := &goModule{
			Dir:        dir,
			AbsDir:     filepath.Dir(absPath),
			GoModPath:  relMod,
			ModulePath: modPath,
			Malformed:  modPath == "",
		}
		if _, serr := os.Stat(filepath.Join(filepath.Dir(absPath), "go.sum")); serr == nil {
			mod.GoSumPath = langutil.JoinRel(dir, "go.sum")
		}
		modules = append(modules, mod)
		return nil
	})
	sort.Slice(modules, func(i, j int) bool { return modules[i].Dir < modules[j].Dir })
	return modules, err
}

func parseGoModModulePath(absPath string) string {
	f, err := os.Open(absPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], "\"`")
		}
	}
	return ""
}

func resolveGoWorkConfig(workspaceRoot string, env map[string]string, goEnvFileVals map[string]string) (goWorkConfig, map[string]string) {
	eff := make(map[string]string, len(env)+2)
	for k, v := range env {
		eff[k] = v
	}
	if eff["GOENV"] == "" {
		eff["GOENV"] = "off"
	}
	rawGoWork := eff["GOWORK"]
	if rawGoWork == "" && goEnvFileVals != nil {
		rawGoWork = goEnvFileVals["GOWORK"]
	}
	if strings.EqualFold(rawGoWork, "off") {
		return goWorkConfig{Active: false}, eff
	}

	var absWork string
	explicit := false
	if rawGoWork != "" && !strings.EqualFold(rawGoWork, "auto") {
		explicit = true
		if filepath.IsAbs(rawGoWork) {
			absWork = filepath.Clean(rawGoWork)
		} else {
			absWork = filepath.Clean(filepath.Join(workspaceRoot, rawGoWork))
		}
	} else {
		cand := filepath.Join(workspaceRoot, "go.work")
		if _, err := os.Stat(cand); err == nil {
			absWork = cand
		}
	}
	if absWork == "" {
		return goWorkConfig{Active: false}, eff
	}

	relWork := ""
	if rel, err := filepath.Rel(workspaceRoot, absWork); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		relWork = filepath.ToSlash(rel)
	}
	sumFile := ""
	if _, err := os.Stat(absWork + ".sum"); err == nil {
		if rel, err := filepath.Rel(workspaceRoot, absWork+".sum"); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			sumFile = filepath.ToSlash(rel)
		}
	}

	// If explicitly configured GOWORK does not exist (or cannot be stat'd),
	// preserve GOWORK active + invalid rather than silently switching to GOWORK=off.
	if _, err := os.Stat(absWork); err != nil {
		if explicit {
			return goWorkConfig{
				Active:   true,
				Invalid:  true,
				WorkFile: relWork,
				AbsWork:  absWork,
				SumFile:  sumFile,
			}, eff
		}
		return goWorkConfig{Active: false}, eff
	}

	// Validate the active workspace with native Go (`go list -m -json`) before
	// deciding module membership so syntax errors, unknown directives, or
	// missing `use` modules never silently degrade into standalone GOWORK=off builds.
	goUseDirs, valid := validateGoWorkWithGo(workspaceRoot, absWork, eff)
	if !valid {
		return goWorkConfig{
			Active:   true,
			Invalid:  true,
			WorkFile: relWork,
			AbsWork:  absWork,
			SumFile:  sumFile,
			UseDirs:  parseGoWorkUseDirs(workspaceRoot, filepath.Dir(absWork), absWork),
		}, eff
	}
	useDirs := goUseDirs
	if len(useDirs) == 0 {
		useDirs = parseGoWorkUseDirs(workspaceRoot, filepath.Dir(absWork), absWork)
	}
	return goWorkConfig{
		Active:   true,
		Invalid:  false,
		WorkFile: relWork,
		AbsWork:  absWork,
		SumFile:  sumFile,
		UseDirs:  useDirs,
	}, eff
}

func validateGoWorkWithGo(workspaceRoot, absWork string, env map[string]string) (map[string]bool, bool) {
	cmd := exec.Command("go", "list", "-m", "-json")
	cmd.Dir = workspaceRoot
	subEnv := make([]string, 0, len(os.Environ())+len(env)+4)
	skip := map[string]bool{"GOWORK": true, "GOENV": true, "GOFLAGS": true}
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && skip[k] {
			continue
		}
		subEnv = append(subEnv, kv)
	}
	for k, v := range env {
		if skip[k] || v == "" {
			continue
		}
		subEnv = append(subEnv, k+"="+v)
	}
	subEnv = append(subEnv, "GOWORK="+absWork, "GOENV=off", "GOFLAGS=-buildvcs=false")
	cmd.Env = subEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, false
	}
	useDirs := make(map[string]bool)
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var m goListModule
		if derr := dec.Decode(&m); derr != nil {
			break
		}
		if m.Dir == "" {
			continue
		}
		clean := filepath.Clean(m.Dir)
		if rel, rerr := filepath.Rel(workspaceRoot, clean); rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			rel = filepath.ToSlash(rel)
			if rel == "." {
				rel = ""
			}
			useDirs[rel] = true
		}
	}
	return useDirs, true
}

func parseGoWorkUseDirs(workspaceRoot, workAbsDir, absPath string) map[string]bool {
	useDirs := make(map[string]bool)
	f, err := os.Open(absPath)
	if err != nil {
		return useDirs
	}
	defer f.Close()

	addDir := func(raw string) {
		raw = strings.Trim(strings.TrimSpace(raw), "\"`")
		if raw == "" {
			return
		}
		abs := raw
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(workAbsDir, raw)
		}
		abs = filepath.Clean(abs)
		if rel, err := filepath.Rel(workspaceRoot, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			rel = filepath.ToSlash(rel)
			if rel == "." {
				rel = ""
			}
			useDirs[rel] = true
		}
	}

	inUseBlock := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if inUseBlock {
			if fields[0] == ")" {
				inUseBlock = false
				continue
			}
			addDir(fields[0])
			continue
		}
		if fields[0] == "use" {
			if len(fields) >= 2 && fields[1] == "(" {
				inUseBlock = true
			} else if len(fields) >= 2 {
				addDir(fields[1])
			}
		}
	}
	return useDirs
}

// loadGoEnvFileValues parses a GOENV file using Go's exact
// cmd/go/internal/cfg.readEnvFile rules: exact filename bytes are preserved
// without trimming, lines are split on '\n', comments/invalid keys are ignored,
// and values retain their exact raw bytes (including quotes and trailing
// spaces) until consumed by Go's flag parser.
func loadGoEnvFileValues(goEnvPath string) map[string]string {
	out := make(map[string]string)
	if goEnvPath == "" || strings.EqualFold(goEnvPath, "off") {
		return out
	}
	data, err := os.ReadFile(goEnvPath)
	if err != nil {
		return out
	}
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = line[:i], data[i+1:]
		} else {
			data = nil
		}
		i := bytes.IndexByte(line, '=')
		if i < 0 || line[0] < 'A' || 'Z' < line[0] {
			continue
		}
		out[string(line[:i])] = string(line[i+1:])
	}
	return out
}

type goAuxData struct {
	pkgData           map[string][]string
	modOrphanTestdata map[string][]string
}

func scanGoAuxiliaryData(workspaceRoot string, modules []*goModule) goAuxData {
	out := goAuxData{
		pkgData:           make(map[string][]string),
		modOrphanTestdata: make(map[string][]string),
	}
	modByDir := make(map[string]*goModule, len(modules))
	for _, m := range modules {
		modByDir[m.Dir] = m
	}
	owningModuleDir := func(relDir string) string {
		cur := relDir
		for {
			if _, ok := modByDir[cur]; ok {
				return cur
			}
			if cur == "" {
				return ""
			}
			next := path.Dir(cur)
			if next == "." {
				next = ""
			}
			if next == cur {
				return ""
			}
			cur = next
		}
	}

	dirHasGo := make(map[string]bool)
	var allFiles []string
	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(workspaceRoot, absPath)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		inTestdata := isUnderTestdata(rel)
		if d.IsDir() {
			if !inTestdata && (shouldSkipGoWalkDir(d.Name()) || d.Name() == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".go") && !inTestdata {
			pdir := path.Dir(rel)
			if pdir == "." {
				pdir = ""
			}
			dirHasGo[pdir] = true
		}
		allFiles = append(allFiles, rel)
		return nil
	})

	for _, rel := range allFiles {
		if ownerDir, ok := owningTestdataDir(rel); ok {
			if dirHasGo[ownerDir] {
				out.pkgData[ownerDir] = append(out.pkgData[ownerDir], rel)
			} else {
				modDir := owningModuleDir(ownerDir)
				out.modOrphanTestdata[modDir] = append(out.modOrphanTestdata[modDir], rel)
			}
			continue
		}
		if ownerDir, ok := owningMigrationsSubdir(rel); ok && dirHasGo[ownerDir] {
			out.pkgData[ownerDir] = append(out.pkgData[ownerDir], rel)
			continue
		}
		pdir := path.Dir(rel)
		if pdir == "." {
			pdir = ""
		}
		if dirHasGo[pdir] && isPackageLocalDataFile(path.Base(rel)) {
			out.pkgData[pdir] = append(out.pkgData[pdir], rel)
		}
	}
	return out
}

func isUnderTestdata(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if seg == "testdata" {
			return true
		}
	}
	return false
}

func owningTestdataDir(rel string) (string, bool) {
	parts := strings.Split(rel, "/")
	for i, seg := range parts {
		if seg == "testdata" && i < len(parts)-1 {
			if i == 0 {
				return "", true
			}
			return strings.Join(parts[:i], "/"), true
		}
	}
	return "", false
}

func owningMigrationsSubdir(rel string) (string, bool) {
	parts := strings.Split(rel, "/")
	for i, seg := range parts {
		if seg == "migrations_mysql" && i < len(parts)-1 {
			if i == 0 {
				return "", true
			}
			return strings.Join(parts[:i], "/"), true
		}
	}
	return "", false
}

func isPackageLocalDataFile(base string) bool {
	if base == "" || strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".go") {
		return false
	}
	switch strings.ToLower(base) {
	case "go.mod", "go.sum", "go.work", "go.work.sum", "readme.md", "license":
		return false
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".c", ".cc", ".cpp", ".cxx", ".h", ".hh", ".hpp", ".hxx",
		".m", ".mm", ".s", ".syso", ".f", ".for", ".f90", ".swig", ".swigcxx", ".md":
		return false
	}
	return true
}

func findFallbackGoPkgDirs(workspaceRoot string, mod *goModule, allMods []*goModule) []string {
	subMods := make(map[string]bool)
	for _, other := range allMods {
		if other.Dir != mod.Dir && (mod.Dir == "" || strings.HasPrefix(other.Dir, mod.Dir+"/")) {
			subMods[other.Dir] = true
		}
	}
	dirSet := make(map[string]bool)
	_ = filepath.WalkDir(mod.AbsDir, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(workspaceRoot, absPath)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = ""
		}
		if d.IsDir() {
			if rel != mod.Dir {
				if subMods[rel] || shouldSkipGoWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == "vendor" {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".go") {
			pdir := path.Dir(rel)
			if pdir == "." {
				pdir = ""
			}
			dirSet[pdir] = true
		}
		return nil
	})
	return sortedPackageDirs(dirSet)
}

func listDirGoFiles(absDir string) (nonTest, testFiles []string) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, nil
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasPrefix(e.Name(), ".") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		if strings.HasSuffix(e.Name(), "_test.go") {
			testFiles = append(testFiles, e.Name())
		} else {
			nonTest = append(nonTest, e.Name())
		}
	}
	sort.Strings(nonTest)
	sort.Strings(testFiles)
	return nonTest, testFiles
}

var (
	cgoIncludeRe = regexp.MustCompile(`(?m)^\s*(?://\s*|\*\s*)?#\s*include\s*["<]([^">]+)[">]`)
	cgoFlagLineR = regexp.MustCompile(`(?m)^\s*(?://\s*|\*\s*)?#cgo\b[^\n]*$`)
)

func resolveCgoIncludeHeaders(workspaceRoot, pkgAbsDir string, cgoFiles, cFiles, cxxFiles, hFiles []string) []string {
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		absRoot = filepath.Clean(workspaceRoot)
	}
	toRel := func(absFile string) (string, bool) {
		clean := filepath.Clean(absFile)
		rel, err := filepath.Rel(absRoot, clean)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", false
		}
		return filepath.ToSlash(rel), true
	}

	incDirSet := map[string]bool{filepath.Clean(pkgAbsDir): true}
	incDirs := []string{filepath.Clean(pkgAbsDir)}
	addIncDir := func(d string) {
		clean := filepath.Clean(d)
		if !incDirSet[clean] {
			incDirSet[clean] = true
			incDirs = append(incDirs, clean)
		}
	}

	var queue []string
	for _, list := range [][]string{cgoFiles, cFiles, cxxFiles, hFiles} {
		for _, f := range list {
			queue = append(queue, filepath.Join(pkgAbsDir, f))
		}
	}

	// Parse `-I<dir>` from `#cgo` lines in cgo Go files.
	for _, f := range cgoFiles {
		raw, err := os.ReadFile(filepath.Join(pkgAbsDir, f))
		if err != nil {
			continue
		}
		for _, line := range cgoFlagLineR.FindAllString(string(raw), -1) {
			_, after, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			toks, _ := graph.SplitGoFlags(strings.ReplaceAll(after, "${SRCDIR}", pkgAbsDir))
			for i := 0; i < len(toks); i++ {
				var rawDir string
				switch {
				case toks[i] == "-I" || toks[i] == "-isystem":
					if i+1 < len(toks) {
						i++
						rawDir = toks[i]
					}
				case strings.HasPrefix(toks[i], "-I") && len(toks[i]) > 2:
					rawDir = toks[i][2:]
				}
				if rawDir != "" {
					if !filepath.IsAbs(rawDir) {
						rawDir = filepath.Join(pkgAbsDir, rawDir)
					}
					addIncDir(rawDir)
				}
			}
		}
	}

	visited := make(map[string]bool)
	found := make(map[string]bool)
	for len(queue) > 0 {
		cur := filepath.Clean(queue[0])
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		raw, err := os.ReadFile(cur)
		if err != nil {
			continue
		}
		curDir := filepath.Dir(cur)
		for _, m := range cgoIncludeRe.FindAllSubmatch(raw, -1) {
			inc := string(m[1])
			searchDirs := append([]string{curDir}, incDirs...)
			for _, d := range searchDirs {
				cand := filepath.Clean(filepath.Join(d, filepath.FromSlash(inc)))
				info, serr := os.Stat(cand)
				if serr == nil && !info.IsDir() {
					if rel, ok := toRel(cand); ok {
						found[rel] = true
						if !visited[cand] {
							queue = append(queue, cand)
						}
					}
					break
				}
			}
		}
	}
	return sortedStringKeys(found)
}

// StripGoTestFilterFlags removes ambient Go test-subset selection flags
// (-run, -skip, -short, -fuzz, -list, and their -test.* / --* variants) from a
// GOFLAGS string so full/strict verification never executes a subset while
// reporting full coverage.
func StripGoTestFilterFlags(goflags string) (cleaned string, stripped []string) {
	return graph.StripGoTestFilterFlags(goflags)
}

// HasGoTestFilterFlags reports whether goflags contains any Go test-subset
// filter flag (-run, -skip, -short, -fuzz, -list, or -test.* variants).
func HasGoTestFilterFlags(goflags string) bool {
	_, stripped := StripGoTestFilterFlags(goflags)
	return len(stripped) > 0
}

func parseGoFlagsModMode(goflags string) string {
	tokens, err := graph.SplitGoFlags(goflags)
	if err != nil {
		return ""
	}
	mode := ""
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case strings.HasPrefix(tok, "-mod="):
			mode = strings.TrimPrefix(tok, "-mod=")
		case strings.HasPrefix(tok, "--mod="):
			mode = strings.TrimPrefix(tok, "--mod=")
		case tok == "-mod" || tok == "--mod":
			if i+1 < len(tokens) {
				i++
				mode = tokens[i]
			}
		}
	}
	return strings.TrimSpace(mode)
}

// hasUnmodeledGoInputFlag reports whether goFlags includes any Go build flag
// that pulls in external files or tool behavior outside the workspace-hashed
// static input closure (such as -overlay, -toolexec, -modfile, -pkgdir,
// non-off -pgo, or execution-suppressing flags like -n, -c, -exec). When true
// (or when goFlags fails Go quote parsing), discovery fails closed (CacheNone,
// InputsUncertain).
func hasUnmodeledGoInputFlag(goFlags string) bool {
	if len(graph.FindExecutionSuppressingGoFlags(goFlags)) > 0 {
		return true
	}
	tokens, err := graph.SplitGoFlags(goFlags)
	if err != nil {
		return true
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") {
			continue
		}
		flag := strings.TrimLeft(tok, "-")
		name, val, hasEq := strings.Cut(flag, "=")
		nextVal := ""
		if !hasEq && i+1 < len(tokens) {
			nextVal = tokens[i+1]
		}
		effVal := val
		if !hasEq {
			effVal = nextVal
		}
		switch name {
		case "overlay", "toolexec", "modfile", "pkgdir":
			if !hasEq || val != "" {
				return true
			}
		case "pgo":
			v := strings.ToLower(effVal)
			if v != "" && v != "off" {
				return true
			}
		}
	}
	return false
}

func shouldSkipGoWalkDir(name string) bool {
	if name == "" || name == "." {
		return false
	}
	if langutil.ShouldSkipWalkDir(name) {
		return true
	}
	return strings.HasPrefix(name, "_")
}

func isUnderVendor(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if seg == "vendor" {
			return true
		}
	}
	return false
}

func relDirToModule(relDir, modDir string) string {
	if modDir == "" {
		return relDir
	}
	r := strings.TrimPrefix(relDir, modDir)
	return strings.TrimPrefix(r, "/")
}

func dedupeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := append([]string(nil), in...)
	sort.Strings(cp)
	out := cp[:0]
	for _, s := range cp {
		if s == "" {
			continue
		}
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

func sortedStringKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// sortedPackageDirs returns all keys in m sorted lexicographically, preserving
// the empty string "" which represents the workspace root Go package.
func sortedPackageDirs(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

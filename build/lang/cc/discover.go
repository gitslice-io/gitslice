package cc

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/langutil"
)

// --- C / C++ (CMake / Meson) ---

var (
	ccSourceExts = map[string]bool{
		".c":   true,
		".cc":  true,
		".cpp": true,
		".cxx": true,
		".h":   true,
		".hh":  true,
		".hpp": true,
		".hxx": true,
		".inl": true,
		".tpp": true,
		".ipp": true,
		".s":   true,
	}
)

const (
	// cmakeEnsureBuildScript configures and builds CMake into a dedicated
	// Gitslice-owned cache output directory passed as $1, never touching or
	// deleting any user directory inside the checkout. If Ninja configuration
	// fails, the fallback generator receives its own separate empty directory.
	cmakeEnsureBuildScript = `set -e; out_base="$1"; shift; bdir="";` +
		` if [ -f "$out_base/active" ]; then cand="$(cat "$out_base/active")"; if [ -n "$cand" ] && [ -f "$cand/.gs_configured" ] && [ -f "$cand/CMakeCache.txt" ]; then bdir="$cand"; fi; fi;` +
		` if [ -n "$bdir" ]; then cmake -S . -B "$bdir";` +
		` else mkdir -p "$out_base";` +
		` if command -v ninja >/dev/null 2>&1; then ndir="$out_base/ninja-$$"; if cmake -S . -B "$ndir" -G Ninja 2>/dev/null; then : > "$ndir/.gs_configured"; printf '%s' "$ndir" > "$out_base/active"; bdir="$ndir"; fi; fi;` +
		` if [ -z "$bdir" ]; then ddir="$out_base/default-$$"; cmake -S . -B "$ddir"; : > "$ddir/.gs_configured"; printf '%s' "$ddir" > "$out_base/active"; bdir="$ddir"; fi;` +
		` fi;` +
		` cmake --build "$bdir" --parallel`

	// mesonEnsureBuildScript configures and compiles Meson into a dedicated
	// Gitslice-owned cache output directory passed as $1, never touching or
	// deleting any user directory inside the checkout.
	mesonEnsureBuildScript = `set -e; out_base="$1"; shift; bdir="";` +
		` if [ -f "$out_base/active" ]; then cand="$(cat "$out_base/active")"; if [ -n "$cand" ] && [ -f "$cand/.gs_configured" ] && [ -d "$cand/meson-private" ]; then bdir="$cand"; fi; fi;` +
		` if [ -z "$bdir" ]; then mkdir -p "$out_base"; mdir="$out_base/meson-$$"; meson setup "$mdir"; : > "$mdir/.gs_configured"; printf '%s' "$mdir" > "$out_base/active"; bdir="$mdir"; fi;` +
		` meson compile -C "$bdir"`
)

func resolveCCOutputRoot(env, options map[string]string) string {
	if options != nil {
		if v := strings.TrimSpace(options["cc.output_root"]); v != "" {
			return filepath.Clean(v)
		}
		if v := strings.TrimSpace(options["cache_dir"]); v != "" {
			return filepath.Join(filepath.Clean(v), "cc-out")
		}
	}
	if env != nil {
		if v := strings.TrimSpace(env["GS_BUILD_CACHE_DIR"]); v != "" {
			return filepath.Join(filepath.Clean(v), "cc-out")
		}
		if v := strings.TrimSpace(env["XDG_CACHE_HOME"]); v != "" {
			return filepath.Join(filepath.Clean(v), "gitslice", "cc-out")
		}
		if v := strings.TrimSpace(env["HOME"]); v != "" {
			return filepath.Join(filepath.Clean(v), ".cache", "gitslice", "cc-out")
		}
	}
	if dir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "gitslice", "cc-out")
	}
	return filepath.Join(os.TempDir(), "gitslice-cc-out")
}

func computeCCBuildOutDir(outputRoot, projectAbsDir, kind, toolchain string, env map[string]string) string {
	projSum := sha256.Sum256([]byte(filepath.Clean(projectAbsDir) + "\x00" + kind))
	projID := hex.EncodeToString(projSum[:8])

	cfgParts := []string{kind, toolchain}
	for _, k := range []string{"CC", "CXX", "CFLAGS", "CXXFLAGS", "CPPFLAGS", "LDFLAGS"} {
		v := ""
		if env != nil {
			v = env[k]
		}
		cfgParts = append(cfgParts, k+"="+v)
	}
	cfgSum := sha256.Sum256([]byte(strings.Join(cfgParts, "\x00")))
	cfgID := hex.EncodeToString(cfgSum[:8])
	return filepath.Join(outputRoot, projID, cfgID)
}

func isGeneratedCCBuildDir(absPath string) bool {
	if _, err := os.Stat(filepath.Join(absPath, "CMakeCache.txt")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(absPath, "meson-private")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(absPath, "meson-info")); err == nil {
		return true
	}
	return false
}

func isAncestorDir(anc, rel string) bool {
	if anc == rel {
		return false
	}
	if anc == "" {
		return rel != ""
	}
	return strings.HasPrefix(rel, anc+"/")
}

func isCCBuildManifest(kind, name string) bool {
	low := strings.ToLower(name)
	if kind == "cmake" {
		return name == "CMakeLists.txt" ||
			strings.HasSuffix(low, ".cmake") ||
			name == "CMakePresets.json" ||
			name == "CMakeUserPresets.json" ||
			strings.HasSuffix(low, ".h.in") ||
			strings.HasSuffix(low, ".hpp.in") ||
			strings.HasSuffix(low, ".cmake.in")
	}
	return name == "meson.build" ||
		name == "meson_options.txt" ||
		name == "meson.options" ||
		strings.HasSuffix(low, ".wrap")
}

func detectCCToolchain(kind string, env map[string]string) string {
	ccBin := "cc"
	if v := strings.TrimSpace(env["CC"]); v != "" {
		ccBin = v
	}
	cxxBin := "c++"
	if v := strings.TrimSpace(env["CXX"]); v != "" {
		cxxBin = v
	}
	ccVer := langutil.DetectToolVersionInEnv(env, "cc", ccBin, "--version")
	cxxVer := langutil.DetectToolVersionInEnv(env, "cxx", cxxBin, "--version")
	if kind == "meson" {
		mesonVer := langutil.DetectToolVersionInEnv(env, "meson", "meson", "--version")
		return ccVer + " | " + cxxVer + " | " + mesonVer
	}
	cmakeVer := langutil.DetectToolVersionInEnv(env, "cmake", "cmake", "--version")
	return ccVer + " | " + cxxVer + " | " + cmakeVer
}

func discoverCCTargets(workspaceRoot, account string, env, options map[string]string, g *graph.Graph) error {
	type ccRoot struct {
		relDir string
		absDir string
		kind   string // "cmake" or "meson"
	}

	cmakeDirs := make(map[string]string) // relDir -> absDir
	mesonDirs := make(map[string]string) // relDir -> absDir

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" || d.Name() == "cmake-build-debug" || d.Name() == "cmake-build-release" {
				return filepath.SkipDir
			}
			// Only skip build/builddir when they are actual generated CMake/Meson
			// output directories, never user source directories.
			if (d.Name() == "build" || d.Name() == "builddir") && isGeneratedCCBuildDir(absPath) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "CMakeLists.txt" && d.Name() != "meson.build" {
			return nil
		}
		dirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, dirAbs)
		if err != nil {
			return nil
		}
		relDir = langutil.CleanRel(relDir)
		if d.Name() == "CMakeLists.txt" {
			cmakeDirs[relDir] = dirAbs
		} else {
			mesonDirs[relDir] = dirAbs
		}
		return nil
	})

	// Keep only top-level project roots for each build system so nested
	// sub/CMakeLists.txt and sub/meson.build are included in their enclosing
	// project root's Inputs instead of being skipped or double-registered.
	pickTopRoots := func(dirs map[string]string, kind string) []ccRoot {
		keys := make([]string, 0, len(dirs))
		for k := range dirs {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			di := strings.Count(keys[i], "/")
			dj := strings.Count(keys[j], "/")
			if keys[i] == "" {
				di = -1
			}
			if keys[j] == "" {
				dj = -1
			}
			if di != dj {
				return di < dj
			}
			return keys[i] < keys[j]
		})
		var roots []ccRoot
		for _, k := range keys {
			nested := false
			for _, existing := range roots {
				if isAncestorDir(existing.relDir, k) {
					nested = true
					break
				}
			}
			if !nested {
				roots = append(roots, ccRoot{relDir: k, absDir: dirs[k], kind: kind})
			}
		}
		return roots
	}

	roots := pickTopRoots(cmakeDirs, "cmake")
	seenRootDir := make(map[string]bool, len(roots))
	for _, r := range roots {
		seenRootDir[r.relDir] = true
	}
	for _, r := range pickTopRoots(mesonDirs, "meson") {
		if !seenRootDir[r.relDir] {
			seenRootDir[r.relDir] = true
			roots = append(roots, r)
		}
	}

	if len(roots) == 0 {
		return nil
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].relDir < roots[j].relDir })

	var cmakeToolchain, mesonToolchain string
	outputRoot := resolveCCOutputRoot(env, options)

	for _, root := range roots {
		var ccFiles []string
		var manifestFiles []string
		_ = filepath.WalkDir(root.absDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != root.absDir {
					if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "cmake-build-debug" || d.Name() == "cmake-build-release" {
						return filepath.SkipDir
					}
					// Only skip build/ and builddir/ when they are actual generated
					// CMake/Meson output directories, preserving user source files
					// in build/ or builddir/ as well as nested src/build/helper.c.
					if (d.Name() == "build" || d.Name() == "builddir") && isGeneratedCCBuildDir(p) {
						return filepath.SkipDir
					}
				}
				return nil
			}
			rel, relErr := filepath.Rel(workspaceRoot, p)
			if relErr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if isCCBuildManifest(root.kind, d.Name()) {
				manifestFiles = append(manifestFiles, rel)
				return nil
			}
			if ccSourceExts[strings.ToLower(filepath.Ext(d.Name()))] {
				ccFiles = append(ccFiles, rel)
			}
			return nil
		})
		if len(ccFiles) == 0 {
			continue
		}
		sort.Strings(ccFiles)
		sort.Strings(manifestFiles)

		var nonTest []string
		for _, f := range ccFiles {
			if !strings.Contains(strings.ToLower(f), "test") {
				nonTest = append(nonTest, f)
			}
		}

		seen := make(map[string]bool, len(manifestFiles)+len(ccFiles))
		inputs := make([]string, 0, len(manifestFiles)+len(ccFiles))
		for _, f := range manifestFiles {
			if !seen[f] {
				seen[f] = true
				inputs = append(inputs, f)
			}
		}
		for _, f := range ccFiles {
			if !seen[f] {
				seen[f] = true
				inputs = append(inputs, f)
			}
		}
		sort.Strings(inputs)

		var buildCmd, testCmd []string
		var toolchain string
		if root.kind == "meson" {
			if mesonToolchain == "" {
				mesonToolchain = detectCCToolchain("meson", env)
			}
			toolchain = mesonToolchain
			outBase := computeCCBuildOutDir(outputRoot, root.absDir, root.kind, toolchain, env)
			buildCmd = []string{"sh", "-c", mesonEnsureBuildScript, "_", outBase}
			testCmd = []string{"sh", "-c", mesonEnsureBuildScript + ` && meson test -C "$bdir"`, "_", outBase}
		} else {
			if cmakeToolchain == "" {
				cmakeToolchain = detectCCToolchain("cmake", env)
			}
			toolchain = cmakeToolchain
			outBase := computeCCBuildOutDir(outputRoot, root.absDir, root.kind, toolchain, env)
			buildCmd = []string{"sh", "-c", cmakeEnsureBuildScript, "_", outBase}
			testCmd = []string{"sh", "-c", cmakeEnsureBuildScript + ` && ctest --test-dir "$bdir" --output-on-failure "$@"`, "_", outBase}
		}

		compileAddr := (graph.Address{Account: account, Dir: root.relDir, Name: "cc-build"}).Canonical()
		_ = g.AddTarget(&graph.Target{
			Address:           compileAddr,
			Language:          "cc",
			Kind:              graph.KindCompile,
			Dir:               root.relDir,
			ModuleDir:         root.relDir,
			Command:           buildCmd,
			Inputs:            inputs,
			NonTestInputs:     nonTest,
			Toolchain:         toolchain,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			EarlyCutoff:       true,
			DiagnosticsFormat: "clang",
		})
		_ = g.AddTarget(&graph.Target{
			Address:           (graph.Address{Account: account, Dir: root.relDir, Name: "cc-test"}).Canonical(),
			Language:          "cc",
			Kind:              graph.KindTest,
			Dir:               root.relDir,
			ModuleDir:         root.relDir,
			RuntimeDeps:       []string{compileAddr},
			Command:           testCmd,
			Inputs:            inputs,
			NonTestInputs:     nonTest,
			Toolchain:         toolchain,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			CacheMode:         graph.CacheStrict,
			DiagnosticsFormat: "clang",
		})
	}
	return nil
}

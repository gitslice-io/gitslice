package build_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type goListPkg struct {
	ImportPath   string   `json:"ImportPath"`
	Imports      []string `json:"Imports"`
	TestImports  []string `json:"TestImports"`
	XTestImports []string `json:"XTestImports"`
}

func listBuildPackages(t *testing.T) []goListPkg {
	t.Helper()
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -json ./...: %v\n%s%s", err, out, stderr.String())
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	var pkgs []goListPkg
	for dec.More() {
		var p goListPkg
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode go list json: %v", err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

func isStdlib(imp string) bool {
	if imp == "" {
		return true
	}
	first, _, _ := strings.Cut(imp, "/")
	return !strings.Contains(first, ".")
}

// TestBuildModuleArchitectureBoundaries enforces the modular standalone design
// of gitslice.io/gitslice/build:
//   - Pure Go stdlib only: zero third-party deps and zero imports of any other
//     gitslice module (cli, server, contracts, codeintel, proto, core, vfs, client).
//   - Pure core packages (graph, diag, cache) never import os/exec.
//   - Language plugins under build/lang/<eco> are strictly isolated from sibling
//     plugins and from engine/cache/workspace.
//   - build/engine never imports any concrete language plugin (only build/lang).
//   - Zero repository-specific literals (e.g. "cmd/gs", "GITSLICE_") anywhere in build/.
func TestBuildModuleArchitectureBoundaries(t *testing.T) {
	const mod = "gitslice.io/gitslice/build"

	pureNoExec := map[string]bool{
		"graph": true,
		"diag":  true,
		"cache": true,
	}

	pkgs := listBuildPackages(t)
	if len(pkgs) == 0 {
		t.Fatal("go list returned zero packages under build/")
	}

	for _, pkg := range pkgs {
		rel := strings.TrimPrefix(pkg.ImportPath, mod)
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			continue
		}

		// 1. Standalone stdlib-only invariant (production & test imports alike).
		allImps := append(append([]string{}, pkg.Imports...), pkg.TestImports...)
		allImps = append(allImps, pkg.XTestImports...)
		for _, imp := range allImps {
			if !isStdlib(imp) && imp != mod && !strings.HasPrefix(imp, mod+"/") {
				t.Errorf("standalone boundary violation: %s must only import stdlib or %s/*, got %s", pkg.ImportPath, mod, imp)
			}
		}

		// 2. Pure core packages must not invoke subprocesses.
		if pureNoExec[rel] {
			for _, imp := range pkg.Imports {
				if imp == "os/exec" {
					t.Errorf("purity violation: %s must not import os/exec", pkg.ImportPath)
				}
			}
		}

		// 3. Language plugin isolation: each build/lang/<eco> is self-contained.
		if strings.HasPrefix(rel, "lang/") && rel != "lang/langutil" && rel != "lang/all" {
			for _, imp := range pkg.Imports {
				if strings.HasPrefix(imp, mod+"/engine") ||
					strings.HasPrefix(imp, mod+"/cache") ||
					strings.HasPrefix(imp, mod+"/workspace") {
					t.Errorf("plugin isolation violation: %s must not import %s", pkg.ImportPath, imp)
				}
				if strings.HasPrefix(imp, mod+"/lang/") &&
					imp != mod+"/lang/langutil" &&
					imp != pkg.ImportPath {
					t.Errorf("plugin isolation violation: %s must not import sibling plugin %s", pkg.ImportPath, imp)
				}
			}
		}

		// 4. Engine neutrality: engine must depend only on lang.Plugin / Registry,
		// never on concrete language plugins (except in _test.go files).
		if rel == "engine" {
			for _, imp := range pkg.Imports {
				if strings.HasPrefix(imp, mod+"/lang/") {
					t.Errorf("engine neutrality violation: build/engine must not import concrete plugin %s", imp)
				}
			}
		}
	}

	// 5. No Gitslice-repo-specific literals leaked into generic build/ production source.
	forbiddenLiterals := []string{`"cmd/gs"`, `"cli/cmd/gs"`, `"GITSLICE_TEST_DATABASE_URL"`, `"GS_DISABLE_SELF_UPDATE"`}
	err := filepath.WalkDir(".", func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		text := string(raw)
		for _, lit := range forbiddenLiterals {
			if strings.Contains(text, lit) {
				t.Errorf("repo-coupling leak: %s contains Gitslice-specific literal %s", p, lit)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk build/: %v", err)
	}
}

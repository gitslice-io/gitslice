package contracts_test

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type goListPackage struct {
	ImportPath   string   `json:"ImportPath"`
	Imports      []string `json:"Imports"`
	TestImports  []string `json:"TestImports"`
	XTestImports []string `json:"XTestImports"`
}

func listContractsPackages(t *testing.T) []goListPackage {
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
	var pkgs []goListPackage
	for dec.More() {
		var pkg goListPackage
		if err := dec.Decode(&pkg); err != nil {
			t.Fatalf("decode go list package: %v", err)
		}
		pkgs = append(pkgs, pkg)
	}
	return pkgs
}

func isStdlibImport(imp string) bool {
	if imp == "" {
		return true
	}
	firstSeg, _, _ := strings.Cut(imp, "/")
	return !strings.Contains(firstSeg, ".")
}

func matchesPrefix(imp, prefix string) bool {
	return imp == prefix || strings.HasPrefix(imp, prefix+"/")
}

func allImports(pkg goListPackage) []string {
	out := make([]string, 0, len(pkg.Imports)+len(pkg.TestImports)+len(pkg.XTestImports))
	out = append(out, pkg.Imports...)
	out = append(out, pkg.TestImports...)
	out = append(out, pkg.XTestImports...)
	return out
}

// TestContractsModuleArchitectureBoundaries enforces module isolation and
// intra-module layering inside gitslice.io/gitslice/contracts:
//   - Zero server/cli/client/vfs/codeintel/DB/Cobra imports anywhere in contracts.
//   - Zero production os/exec imports anywhere in contracts.
//   - Stdlib-only invariant for pure leaf packages.
//   - Zero transport/RPC/MCP/edgeclient imports in config, validation, or merge layers.
//   - High-level protocol leaves (mcpserver, edgeclient) are never imported by sibling contracts packages.
func TestContractsModuleArchitectureBoundaries(t *testing.T) {
	const mod = "gitslice.io/gitslice/contracts"

	forbiddenEverywhere := []string{
		"gitslice.io/gitslice/server",
		"gitslice.io/gitslice/cli",
		"gitslice.io/gitslice/client",
		"gitslice.io/gitslice/vfs",
		"gitslice.io/gitslice/codeintel",
		"gitslice.io/gitslice/build",
		"github.com/grpc-ecosystem/grpc-gateway",
		"github.com/spf13/cobra",
		"github.com/jackc/pgx",
		"github.com/aws/aws-sdk-go-v2",
		"database/sql",
	}

	stdlibOnlyLeaves := map[string]bool{
		"clientversion": true,
		"codesearch":    true,
		"intents":       true,
		"keylock":       true,
		"rpclimits":     true,
		"secretmask":    true,
		"usernames":     true,
	}

	configAndValidationPkgs := map[string]bool{
		"agentconfig":               true,
		"cachecfg":                  true,
		"configvalidate":            true,
		"configvalidate/docgen":     true,
		"configvalidate/docgen/cmd": true,
		"fileschema":                true,
		"gitslicecfg":               true,
		"hooks":                     true,
		"mergerules":                true,
		"owners":                    true,
		"slicemanifest":             true,
		"workflowspec":              true,
	}

	forbiddenInConfigAndValidation := []string{
		"net/http",
		"google.golang.org/grpc",
		mod + "/mcpserver",
		mod + "/edgeclient",
		mod + "/grpccomp",
		mod + "/qoswire",
		mod + "/servicetoken",
	}

	mergePkgs := map[string]bool{
		"merge":      true,
		"mergehunks": true,
	}

	forbiddenInMerge := []string{
		"net/http",
		"google.golang.org/grpc",
		mod + "/mcpserver",
		mod + "/edgeclient",
		mod + "/configvalidate",
		mod + "/gitslicecfg",
		mod + "/workflowspec",
	}

	protocolLeaves := []string{
		mod + "/mcpserver",
		mod + "/edgeclient",
	}

	pkgs := listContractsPackages(t)
	if len(pkgs) == 0 {
		t.Fatal("go list returned zero contracts packages")
	}

	seen := make(map[string]bool, len(pkgs))
	for _, pkg := range pkgs {
		rel := strings.TrimPrefix(pkg.ImportPath, mod)
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			// Root contracts_test boundary suite itself.
			continue
		}
		seen[rel] = true

		for _, imp := range allImports(pkg) {
			for _, bad := range forbiddenEverywhere {
				if matchesPrefix(imp, bad) {
					t.Errorf("contracts boundary violation: %s must not import %s", pkg.ImportPath, imp)
				}
			}
			for _, leaf := range protocolLeaves {
				if matchesPrefix(imp, leaf) && !matchesPrefix(pkg.ImportPath, leaf) {
					t.Errorf("contracts layering violation: %s must not import protocol leaf %s", pkg.ImportPath, imp)
				}
			}
		}

		for _, imp := range pkg.Imports {
			if imp == "os/exec" {
				t.Errorf("contracts purity violation: production package %s must not import os/exec", pkg.ImportPath)
			}
			if stdlibOnlyLeaves[rel] && !isStdlibImport(imp) {
				t.Errorf("pure leaf package %s must stay stdlib-only, but imports %s", pkg.ImportPath, imp)
			}
			if configAndValidationPkgs[rel] {
				for _, bad := range forbiddenInConfigAndValidation {
					if matchesPrefix(imp, bad) {
						t.Errorf("config/validation package %s must not import %s", pkg.ImportPath, imp)
					}
				}
			}
			if mergePkgs[rel] {
				for _, bad := range forbiddenInMerge {
					if matchesPrefix(imp, bad) {
						t.Errorf("merge package %s must not import %s", pkg.ImportPath, imp)
					}
				}
			}
		}
	}

	for leaf := range stdlibOnlyLeaves {
		if !seen[leaf] {
			t.Errorf("expected stdlib-only leaf package %s/%s was not discovered by go list", mod, leaf)
		}
	}
	for _, retired := range []string{"automationspec", "checks"} {
		if seen[retired] {
			t.Errorf("retired v1 package %s/%s must remain deleted", mod, retired)
		}
	}
}

// TestYAMLStrictDecodeSingleSourceOfTruth ensures YAML alias-bomb expansion
// protection and strict yaml.Node decoding stay centralized in
// contracts/gitslicecfg rather than being re-implemented across config parsers.
func TestYAMLStrictDecodeSingleSourceOfTruth(t *testing.T) {
	fset := token.NewFileSet()
	forbiddenIdents := map[string]bool{
		"cloneYAMLNodeWithoutAliases": true,
		"decodeNodeStrict":            true,
		"maxYAMLAliasDepth":           true,
		"maxYAMLAliasNodes":           true,
	}

	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "gitslicecfg" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		file, parseErr := parser.ParseFile(fset, p, nil, 0)
		if parseErr != nil {
			t.Errorf("parse %s: %v", p, parseErr)
			return nil
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name != nil && forbiddenIdents[d.Name.Name] {
					t.Errorf("%s defines duplicate %s; use gitslicecfg.DecodeNodeStrict / gitslicecfg.CloneNodeWithoutAliases", p, d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, name := range vs.Names {
						if forbiddenIdents[name.Name] {
							t.Errorf("%s defines duplicate %s; use gitslicecfg alias limits", p, name.Name)
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk contracts/: %v", err)
	}
}

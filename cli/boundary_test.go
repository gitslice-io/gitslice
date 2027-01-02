package cli

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestCmdGSBinaryDoesNotLinkServerStorageStack(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "gitslice.io/gitslice/cli/cmd/gs").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps gitslice.io/gitslice/cli/cmd/gs: %v\n%s", err, out)
	}
	deps := strings.Split(strings.TrimSpace(string(out)), "\n")
	forbidden := []string{
		"gitslice.io/gitslice/server",
		"gitslice.io/gitslice/vfs",
		"gitslice.io/gitslice/core/objectstore/filesystem",
		"gitslice.io/gitslice/core/objectstore/packed",
		"gitslice.io/gitslice/core/objectstore/cache",
		"gitslice.io/gitslice/core/objectstore/latency",
		"gitslice.io/gitslice/core/treestore",
		"github.com/jackc/pgx",
		"github.com/aws/aws-sdk-go-v2",
	}
	required := map[string]bool{
		"gitslice.io/gitslice/cli/internal/selfupdate":     false,
		"gitslice.io/gitslice/contracts/mcpserver":         false,
		"gitslice.io/gitslice/cli/mountd":                  false,
		"gitslice.io/gitslice/cli/internal/runnerd":        false,
		"gitslice.io/gitslice/cli/internal/workspace":      false,
		"gitslice.io/gitslice/cli/internal/remoteshell":    false,
		"gitslice.io/gitslice/cli/clibase":                 false,
		"gitslice.io/gitslice/cli/internal/events":         false,
		"gitslice.io/gitslice/cli/internal/friction":       false,
		"gitslice.io/gitslice/cli/internal/transcripts":    false,
		"gitslice.io/gitslice/cli/internal/transfer":       false,
		"gitslice.io/gitslice/cli/internal/warmcache":      false,
		"gitslice.io/gitslice/cli/internal/worktree":       false,
		"gitslice.io/gitslice/cli/internal/buildadapter":   false,
		"gitslice.io/gitslice/build/engine":                false,
		"gitslice.io/gitslice/cli/internal/cmd/account":    false,
		"gitslice.io/gitslice/cli/internal/cmd/agent":      false,
		"gitslice.io/gitslice/cli/internal/cmd/alias":      false,
		"gitslice.io/gitslice/cli/internal/cmd/auth":       false,
		"gitslice.io/gitslice/cli/internal/cmd/blame":      false,
		"gitslice.io/gitslice/cli/internal/cmd/browse":     false,
		"gitslice.io/gitslice/cli/internal/cmd/build":      false,
		"gitslice.io/gitslice/cli/internal/cmd/cache":      false,
		"gitslice.io/gitslice/cli/internal/cmd/changeset":  false,
		"gitslice.io/gitslice/cli/internal/cmd/claims":     false,
		"gitslice.io/gitslice/cli/internal/cmd/codeintel":  false,
		"gitslice.io/gitslice/cli/internal/cmd/configcmd":  false,
		"gitslice.io/gitslice/cli/internal/cmd/contextcmd": false,
		"gitslice.io/gitslice/cli/internal/cmd/doctor":     false,
		"gitslice.io/gitslice/cli/internal/cmd/feedback":   false,
		"gitslice.io/gitslice/cli/internal/cmd/fs":         false,
		"gitslice.io/gitslice/cli/internal/cmd/group":      false,
		"gitslice.io/gitslice/cli/internal/cmd/history":    false,
		"gitslice.io/gitslice/cli/internal/cmd/hooks":      false,
		"gitslice.io/gitslice/cli/internal/cmd/importcmd":  false,
		"gitslice.io/gitslice/cli/internal/cmd/intent":     false,
		"gitslice.io/gitslice/cli/internal/cmd/issue":      false,
		"gitslice.io/gitslice/cli/internal/cmd/mcp":        false,
		"gitslice.io/gitslice/cli/internal/cmd/mount":      false,
		"gitslice.io/gitslice/cli/internal/cmd/policy":     false,
		"gitslice.io/gitslice/cli/internal/cmd/rpc":        false,
		"gitslice.io/gitslice/cli/internal/cmd/runner":     false,
		"gitslice.io/gitslice/cli/internal/cmd/schema":     false,
		"gitslice.io/gitslice/cli/internal/cmd/search":     false,
		"gitslice.io/gitslice/cli/internal/cmd/secret":     false,
		"gitslice.io/gitslice/cli/internal/cmd/shell":      false,
		"gitslice.io/gitslice/cli/internal/cmd/skill":      false,
		"gitslice.io/gitslice/cli/internal/cmd/slice":      false,
		"gitslice.io/gitslice/cli/internal/cmd/stack":      false,
		"gitslice.io/gitslice/cli/internal/cmd/tag":        false,
		"gitslice.io/gitslice/cli/internal/cmd/upgrade":    false,
		"gitslice.io/gitslice/cli/internal/cmd/workflow":   false,
		"gitslice.io/gitslice/cli/internal/cmd/workspace":  false,
	}
	for _, dep := range deps {
		dep = strings.TrimSpace(dep)
		if _, ok := required[dep]; ok {
			required[dep] = true
		}
		for _, bad := range forbidden {
			if dep == bad || strings.HasPrefix(dep, bad+"/") {
				t.Fatalf("cmd/gs unexpectedly depends on %q (matches forbidden %q)", dep, bad)
			}
		}
	}
	for pkg, seen := range required {
		if !seen {
			t.Fatalf("cmd/gs is missing expected extracted CLI subpackage %q", pkg)
		}
	}
}

func TestExtractedCLILibrariesHaveNoCLIDependencies(t *testing.T) {
	const cmdPrefix = "gitslice.io/gitslice/cli/internal/cmd/"
	forbiddenPrefix := []string{
		"github.com/spf13/cobra",
		"gitslice.io/gitslice/server",
		"gitslice.io/gitslice/vfs",
	}

	// Dynamically discover every non-cmd internal engine package under
	// cli/internal/... so new engines (e.g. friction, transcripts, warmcache)
	// are automatically guarded against Cobra, root cli, server, and vfs imports.
	pkgs := []string{
		"gitslice.io/gitslice/cli/mountd",
		"gitslice.io/gitslice/client/lazyfs",
		"gitslice.io/gitslice/contracts/mcpserver",
		"gitslice.io/gitslice/client/cache",
	}
	internalOut, err := exec.Command("go", "list", "./internal/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list ./internal/...: %v\n%s", err, internalOut)
	}
	internalCount := 0
	for _, pkg := range strings.Fields(string(internalOut)) {
		if pkg == "gitslice.io/gitslice/cli/internal/cmd" || strings.HasPrefix(pkg, cmdPrefix) {
			continue
		}
		pkgs = append(pkgs, pkg)
		internalCount++
	}
	if internalCount == 0 {
		t.Fatal("expected at least one non-cmd internal engine package under cli/internal/...")
	}

	for _, pkg := range pkgs {
		out, err := exec.Command("go", "list", "-deps", pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps %s: %v\n%s", pkg, err, out)
		}
		for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			dep = strings.TrimSpace(dep)
			if dep == "gitslice.io/gitslice/cli" || strings.HasPrefix(dep, cmdPrefix) {
				t.Fatalf("%s unexpectedly depends on CLI command/root package %q", pkg, dep)
			}
			for _, bad := range forbiddenPrefix {
				if dep == bad || strings.HasPrefix(dep, bad+"/") {
					t.Fatalf("%s unexpectedly depends on %q (matches forbidden %q)", pkg, dep, bad)
				}
			}
		}
	}
}

func TestNoDirectWriteJSONInCLICommands(t *testing.T) {
	allowed := map[string]bool{
		"cli.go":            true,
		"output.go":         true,
		"clibase_bridge.go": true,
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	fset := token.NewFileSet()
	checkFile := func(path string) {
		f, err := parser.ParseFile(fset, filepath.Clean(path), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				if fn.Name == "writeJSON" {
					t.Errorf("cli/%s calls raw writeJSON(); use app.WriteJSONOutput(opts, ...) or clibase.WriteSchemaOutput so --jq/--template/--fields work", path)
				}
			case *ast.SelectorExpr:
				if pkg, ok := fn.X.(*ast.Ident); ok && pkg.Name == "clibase" && fn.Sel.Name == "WriteJSON" {
					t.Errorf("cli/%s calls raw clibase.WriteJSON(); use app.WriteJSONOutput(opts, ...) or clibase.WriteSchemaOutput so --jq/--template/--fields work", path)
				}
			}
			return true
		})
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		checkFile(name)
	}
	if err := filepath.WalkDir("internal/cmd", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		checkFile(path)
		return nil
	}); err != nil {
		t.Fatalf("walk internal/cmd: %v", err)
	}
}

func TestCobraGroupCommandsRequireSubcommand(t *testing.T) {
	root := (Runner{}).rootCommand()
	var walk func(cmd *cobra.Command, path string)
	walk = func(cmd *cobra.Command, path string) {
		if len(cmd.Commands()) > 0 && path != "" && !cmd.Hidden && cmd.Name() != "help" && cmd.Name() != "completion" {
			if cmd.RunE == nil && cmd.Run == nil {
				t.Errorf("Cobra group command %q has subcommands but no RunE (missing requireSubcommand)", path)
			}
		}
		for _, sub := range cmd.Commands() {
			next := sub.Name()
			if path != "" {
				next = path + " " + next
			}
			walk(sub, next)
		}
	}
	walk(root, "")
}

func TestCLICommandSubpackagesAreIsolated(t *testing.T) {
	const (
		cliRoot   = "gitslice.io/gitslice/cli"
		clibasePk = "gitslice.io/gitslice/cli/clibase"
		cmdPrefix = "gitslice.io/gitslice/cli/internal/cmd/"
	)

	// cli/cmd/... must hold only executable main packages (cmd/gs).
	binPkgsOut, err := exec.Command("go", "list", "./cmd/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list ./cmd/...: %v\n%s", err, binPkgsOut)
	}
	for _, pkg := range strings.Fields(string(binPkgsOut)) {
		if pkg != "gitslice.io/gitslice/cli/cmd/gs" {
			t.Fatalf("cli/cmd/ must contain only executable main packages (put command libraries under cli/internal/cmd/), found %q", pkg)
		}
	}

	// clibase must not depend on cli root or any internal/cmd/* subpackage.
	baseDeps, err := exec.Command("go", "list", "-deps", clibasePk).CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps %s: %v\n%s", clibasePk, err, baseDeps)
	}
	for _, dep := range strings.Split(strings.TrimSpace(string(baseDeps)), "\n") {
		dep = strings.TrimSpace(dep)
		if dep == cliRoot || strings.HasPrefix(dep, cmdPrefix) {
			t.Fatalf("%s unexpectedly depends on %q", clibasePk, dep)
		}
	}

	// Discover every subpackage under cli/internal/cmd/... and verify each one
	// depends neither on cli root nor on any sibling internal/cmd/* package.
	pkgsOut, err := exec.Command("go", "list", "./internal/cmd/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list ./internal/cmd/...: %v\n%s", err, pkgsOut)
	}
	pkgs := strings.Fields(string(pkgsOut))
	if len(pkgs) == 0 {
		t.Fatal("expected at least one package under cli/internal/cmd/...")
	}
	for _, pkg := range pkgs {
		depsOut, err := exec.Command("go", "list", "-deps", pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps %s: %v\n%s", pkg, err, depsOut)
		}
		for _, dep := range strings.Split(strings.TrimSpace(string(depsOut)), "\n") {
			dep = strings.TrimSpace(dep)
			if dep == cliRoot {
				t.Fatalf("command subpackage %s unexpectedly depends on %s", pkg, cliRoot)
			}
			if strings.HasPrefix(dep, cmdPrefix) && dep != pkg {
				t.Fatalf("command subpackage %s unexpectedly depends on sibling %s", pkg, dep)
			}
		}
	}
}

// TestRootCLIPackageFileCountRatchet keeps the flat root cli package a thin
// composition root; new commands belong under cli/internal/cmd/<domain>/ and
// shared non-Cobra engines belong under cli/internal/<pkg>/.
func TestRootCLIPackageFileCountRatchet(t *testing.T) {
	const maxRootCLIFiles = 25
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	count := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		count++
	}
	if count > maxRootCLIFiles {
		t.Fatalf("root cli package has %d non-test .go files, exceeding ratchet ceiling %d; put new commands under cli/internal/cmd/<domain>/ or engines under cli/internal/<pkg>/", count, maxRootCLIFiles)
	}
}

// TestCLIModuleHasNoServerOrVFSImports enforces that no package or test
// anywhere in gitslice.io/gitslice/cli imports server, vfs, database drivers,
// or cloud SDKs, and that cli/go.mod consumes extracted libraries (core,
// client*) via released versions rather than local replace directives.
func TestCLIModuleHasNoServerOrVFSImports(t *testing.T) {
	type goListPkg struct {
		ImportPath   string   `json:"ImportPath"`
		Imports      []string `json:"Imports"`
		TestImports  []string `json:"TestImports"`
		XTestImports []string `json:"XTestImports"`
		Deps         []string `json:"Deps"`
	}
	type goModFile struct {
		Replace []struct {
			Old struct {
				Path string `json:"Path"`
			} `json:"Old"`
			New struct {
				Path string `json:"Path"`
			} `json:"New"`
		} `json:"Replace"`
	}

	forbidden := []string{
		"gitslice.io/gitslice/server",
		"gitslice.io/gitslice/vfs",
		"github.com/jackc/pgx",
		"github.com/go-sql-driver/mysql",
		"github.com/aws/aws-sdk-go-v2",
	}

	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -json ./...: %v\n%s%s", err, out, stderr.String())
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var pkg goListPkg
		if err := dec.Decode(&pkg); err != nil {
			t.Fatalf("decode go list package: %v", err)
		}
		var all []string
		all = append(all, pkg.Imports...)
		all = append(all, pkg.TestImports...)
		all = append(all, pkg.XTestImports...)
		all = append(all, pkg.Deps...)
		for _, imp := range all {
			for _, bad := range forbidden {
				if imp == bad || strings.HasPrefix(imp, bad+"/") {
					t.Errorf("CLI boundary violation: %s must not depend on %s (matches %s)", pkg.ImportPath, imp, bad)
				}
			}
		}
	}

	modCmd := exec.Command("go", "mod", "edit", "-json")
	modCmd.Env = append(os.Environ(), "GOWORK=off")
	var modStderr bytes.Buffer
	modCmd.Stderr = &modStderr
	modOut, err := modCmd.Output()
	if err != nil {
		t.Fatalf("go mod edit -json: %v\n%s%s", err, modOut, modStderr.String())
	}
	allowedReplaces := map[string]bool{
		"gitslice.io/gitslice/proto":     true,
		"gitslice.io/gitslice/build":     true,
		"gitslice.io/gitslice/contracts": true,
	}
	var mf goModFile
	if err := json.Unmarshal(modOut, &mf); err != nil {
		t.Fatalf("decode go mod edit -json: %v", err)
	}
	for _, rep := range mf.Replace {
		if !allowedReplaces[rep.Old.Path] {
			t.Errorf("cli/go.mod must not replace %s (=> %s); extracted libraries must be consumed via released versions", rep.Old.Path, rep.New.Path)
		}
	}
}

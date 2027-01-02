package server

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
	"slices"
	"strings"
	"testing"
)

type goListPackage struct {
	ImportPath   string   `json:"ImportPath"`
	Imports      []string `json:"Imports"`
	TestImports  []string `json:"TestImports"`
	XTestImports []string `json:"XTestImports"`
}

func allPackageImports(pkg goListPackage) []string {
	out := make([]string, 0, len(pkg.Imports)+len(pkg.TestImports)+len(pkg.XTestImports))
	out = append(out, pkg.Imports...)
	out = append(out, pkg.TestImports...)
	out = append(out, pkg.XTestImports...)
	return out
}

func repoRootFromServer(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Clean(filepath.Join(wd, ".."))
}

func listModulePackages(t *testing.T, dir string) []goListPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list failed in %s: %v\n%s%s", dir, err, out, stderr.String())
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

func TestGoBackendArchitectureBoundaries(t *testing.T) {
	root := repoRootFromServer(t)
	serverDir := filepath.Join(root, "server")
	const srvMod = "gitslice.io/gitslice/server"

	// 1. Zero dead grpc-gateway generated files under proto/.
	err := filepath.WalkDir(filepath.Join(root, "proto"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".pb.gw.go") {
			t.Errorf("dead grpc-gateway stub found (ConnectRPC is canonical): %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk proto/: %v", err)
	}

	const coreMod = "gitslice.io/gitslice/core"
	concreteObjectStoreDrivers := []string{
		coreMod + "/objectstore/filesystem",
		coreMod + "/objectstore/cache",
		coreMod + "/objectstore/packed",
		coreMod + "/objectstore/latency",
	}
	isConcreteObjectStoreDriver := func(imp string) bool {
		return slices.Contains(concreteObjectStoreDrivers, imp) ||
			strings.HasPrefix(imp, srvMod+"/internal/objectstore/")
	}

	pkgs := listModulePackages(t, serverDir)
	seenServerPkgs := make(map[string]bool, len(pkgs))
	for _, pkg := range pkgs {
		rel := strings.TrimPrefix(pkg.ImportPath, srvMod)
		rel = strings.TrimPrefix(rel, "/")
		seenServerPkgs[rel] = true

		// 2. Zero grpc-gateway, cli, client, or contracts/workspace imports anywhere in the server module (including tests).
		for _, imp := range allPackageImports(pkg) {
			if strings.HasPrefix(imp, "github.com/grpc-ecosystem/grpc-gateway") {
				t.Errorf("package %s imports deprecated grpc-gateway: %s", pkg.ImportPath, imp)
			}
			for _, forbiddenMod := range []string{
				"gitslice.io/gitslice/cli",
				"gitslice.io/gitslice/client",
				"gitslice.io/gitslice/contracts/workspace",
			} {
				if imp == forbiddenMod || strings.HasPrefix(imp, forbiddenMod+"/") {
					t.Errorf("module boundary violation: server package %s must not import %s", pkg.ImportPath, imp)
				}
			}
		}

		// 3. No server/internal/* (or storage/postgres/gitcompat/gitmirror/authctx) package imports service/, server root, or cmd/.
		// Exception: internal/connectgen reflects on server/service at go:generate time.
		isRuntimeLib := (strings.HasPrefix(rel, "internal/") && !strings.HasPrefix(rel, "internal/connectgen")) ||
			rel == "storage" || strings.HasPrefix(rel, "storage/") ||
			rel == "postgres" || strings.HasPrefix(rel, "postgres/") ||
			rel == "authctx" || rel == "gitcompat" || rel == "gitmirror"
		if isRuntimeLib {
			for _, imp := range pkg.Imports {
				if imp == srvMod || imp == srvMod+"/service" || strings.HasPrefix(imp, srvMod+"/service/") || strings.HasPrefix(imp, srvMod+"/cmd/") {
					t.Errorf("layer violation: %s must not import %s", pkg.ImportPath, imp)
				}
			}
			// Concrete objectstore drivers must not leak into other internal/* packages.
			// Exception: server/postgres and server/storage reference core/objectstore/packed.Index.
			if !strings.HasPrefix(rel, "internal/objectstore/") {
				for _, imp := range pkg.Imports {
					if (rel == "postgres" || rel == "storage") && imp == coreMod+"/objectstore/packed" {
						continue
					}
					if isConcreteObjectStoreDriver(imp) {
						t.Errorf("driver leak: %s must use core/objectstore interface instead of %s", pkg.ImportPath, imp)
					}
				}
			}
		}

		// 4. server/service must not import server root, cmd/, postgres, or concrete objectstore drivers.
		// Isolated domain sub-packages under server/service/<domain> must not import
		// parent server/service or sibling server/service/<other> packages (shared
		// helpers belong under server/service/internal/*).
		if rel == "service" || strings.HasPrefix(rel, "service/") {
			for _, imp := range pkg.Imports {
				if imp == srvMod ||
					strings.HasPrefix(imp, srvMod+"/cmd/") ||
					imp == srvMod+"/postgres" || strings.HasPrefix(imp, srvMod+"/postgres/") ||
					isConcreteObjectStoreDriver(imp) {
					t.Errorf("layer violation: %s must not import %s", pkg.ImportPath, imp)
				}
			}
			if strings.HasPrefix(rel, "service/") {
				sub := strings.TrimPrefix(rel, "service/")
				domain := strings.SplitN(sub, "/", 2)[0]
				for _, imp := range allPackageImports(pkg) {
					if imp == srvMod+"/service" {
						t.Errorf("service domain isolation violation: %s must not import parent %s", pkg.ImportPath, imp)
					}
					if strings.HasPrefix(imp, srvMod+"/service/") {
						impSub := strings.TrimPrefix(imp, srvMod+"/service/")
						impDomain := strings.SplitN(impSub, "/", 2)[0]
						if impDomain != "internal" && impDomain != domain {
							t.Errorf("service domain isolation violation: %s must not import sibling service domain %s", pkg.ImportPath, imp)
						}
						if domain == "internal" && impDomain != "internal" {
							t.Errorf("service domain isolation violation: shared helper %s must not import domain package %s", pkg.ImportPath, imp)
						}
					}
				}
			}
		}

		// 5. server/storage (and storage/memory) must not depend on postgres, events, workflows, service, or server root.
		// In addition, server/storage/memory must remain free of database/sql.
		if rel == "storage" || rel == "storage/memory" {
			forbidden := []string{
				srvMod + "/postgres",
				srvMod + "/internal/events",
				srvMod + "/internal/workflows",
				srvMod + "/service",
			}
			for _, imp := range pkg.Imports {
				if imp == srvMod {
					t.Errorf("layer violation: server/%s must not import %s", rel, imp)
				}
				if rel == "storage/memory" && imp == "database/sql" {
					t.Errorf("layer violation: server/storage/memory must not import database/sql")
				}
				for _, f := range forbidden {
					if imp == f || strings.HasPrefix(imp, f+"/") {
						t.Errorf("layer violation: server/%s must not import %s", rel, imp)
					}
				}
			}
		}

		// 6. Pure leaf runtime primitives stay free of storage/postgres/service/server.
		// Stdlib-only leaf packages must not introduce third-party or internal module deps.
		stdlibOnlyLeafPkgs := map[string]bool{
			"authctx":            true,
			"internal/activity":  true,
			"internal/doorbell":  true,
			"internal/logging":   true,
			"internal/metrics":   true,
			"internal/outbound":  true,
			"internal/pubsub":    true,
			"internal/ratelimit": true,
			"internal/requestid": true,
			"internal/secretbox": true,
			"internal/sqldb":     true,
		}
		if stdlibOnlyLeafPkgs[rel] {
			for _, imp := range pkg.Imports {
				if strings.Contains(imp, ".") {
					t.Errorf("layer violation: %s must remain stdlib-only, found %s", rel, imp)
				}
			}
		}
		minimalLeafPkgs := map[string]bool{
			"internal/analytics": true,
			"internal/avatar":    true,
			"internal/bgloop":    true,
			"internal/lru":       true,
			"internal/markdown":  true,
			"internal/runnerhub": true,
		}
		if minimalLeafPkgs[rel] {
			forbidden := []string{
				srvMod + "/storage",
				srvMod + "/postgres",
				srvMod + "/service",
			}
			for _, imp := range pkg.Imports {
				if imp == srvMod {
					t.Errorf("layer violation: %s must not import %s", pkg.ImportPath, imp)
				}
				for _, f := range forbidden {
					if imp == f || strings.HasPrefix(imp, f+"/") {
						t.Errorf("layer violation: %s must not import %s", pkg.ImportPath, imp)
					}
				}
			}
		}
	}

	// 4b. Registered isolated service domain packages and leaf packages must stay extracted.
	for _, domainPkg := range []string{
		"service/cache",
		"service/codeintel",
		"service/issue",
		"service/notification",
		"service/release",
		"service/secret",
	} {
		if !seenServerPkgs[domainPkg] {
			t.Errorf("service domain isolation violation: expected isolated package %s/%s to exist", srvMod, domainPkg)
		}
	}
	for _, leafPkg := range []string{
		"authctx",
		"internal/activity",
		"internal/doorbell",
		"internal/logging",
		"internal/metrics",
		"internal/outbound",
		"internal/pubsub",
		"internal/ratelimit",
		"internal/requestid",
		"internal/secretbox",
		"internal/sqldb",
		"internal/analytics",
		"internal/avatar",
		"internal/bgloop",
		"internal/lru",
		"internal/markdown",
		"internal/runnerhub",
	} {
		if !seenServerPkgs[leafPkg] {
			t.Errorf("architecture guard drift: expected leaf package %s/%s to exist", srvMod, leafPkg)
		}
	}
	if _, err := os.Stat(filepath.Join(serverDir, "internal", "codeintel")); err == nil {
		t.Errorf("module boundary violation: server/internal/codeintel must not exist (extracted to standalone workspace module codeintel/)")
	}

	// 6b. gitslice-server binary must not transitively link local CLI workspace logic.
	{
		cmd := exec.Command("go", "list", "-deps", "./cmd/gitslice-server")
		cmd.Dir = serverDir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list -deps ./cmd/gitslice-server: %v\n%s%s", err, out, stderr.String())
		}
		for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			dep = strings.TrimSpace(dep)
			if dep == "gitslice.io/gitslice/contracts/workspace" || strings.HasPrefix(dep, "gitslice.io/gitslice/contracts/workspace/") {
				t.Errorf("module boundary violation: cmd/gitslice-server must not transitively depend on %s", dep)
			}
		}
	}

	// 7. Contracts module must not import server, cli, client, or vfs (including tests);
	// contracts/workspace and contracts/edgefetch stay outside contracts/; and
	// contracts/merge stays pure (no proto/ or sibling contracts/* imports) so the
	// AST merge engine can be extracted independently.
	contractsDir := filepath.Join(root, "contracts")
	for _, removed := range []string{"workspace", "edgefetch"} {
		if _, err := os.Stat(filepath.Join(contractsDir, removed)); err == nil {
			t.Errorf("module boundary violation: contracts/%s must not exist in contracts/ (belongs in cli/internal/workspace or server/internal/edgefetch)", removed)
		}
	}
	if _, err := os.Stat(filepath.Join(contractsDir, "go.mod")); err == nil {
		for _, pkg := range listModulePackages(t, contractsDir) {
			for _, imp := range allPackageImports(pkg) {
				for _, forbiddenMod := range []string{
					"gitslice.io/gitslice/codeintel",
					"gitslice.io/gitslice/server",
					"gitslice.io/gitslice/cli",
					"gitslice.io/gitslice/client",
					"gitslice.io/gitslice/vfs",
				} {
					if imp == forbiddenMod || strings.HasPrefix(imp, forbiddenMod+"/") {
						t.Errorf("module boundary violation: contracts package %s must not import %s", pkg.ImportPath, imp)
					}
				}
				if pkg.ImportPath == "gitslice.io/gitslice/contracts/merge" {
					if imp == "gitslice.io/gitslice/proto" || strings.HasPrefix(imp, "gitslice.io/gitslice/proto/") ||
						(strings.HasPrefix(imp, "gitslice.io/gitslice/contracts/") && imp != "gitslice.io/gitslice/contracts/merge") {
						t.Errorf("package boundary violation: %s must remain free of proto/ and sibling contracts/* imports, found %s", pkg.ImportPath, imp)
					}
				}
			}
		}
	}

	// 7b. CodeIntel module stays a pure indexing/CAS/early-cutoff engine and must
	// never import server, cli, client, vfs, proto, or grpc packages.
	codeintelDir := filepath.Join(root, "codeintel")
	if _, err := os.Stat(filepath.Join(codeintelDir, "go.mod")); err == nil {
		for _, pkg := range listModulePackages(t, codeintelDir) {
			for _, imp := range allPackageImports(pkg) {
				for _, forbiddenMod := range []string{
					"gitslice.io/gitslice/proto",
					"gitslice.io/gitslice/server",
					"gitslice.io/gitslice/cli",
					"gitslice.io/gitslice/client",
					"gitslice.io/gitslice/vfs",
					"google.golang.org/grpc",
				} {
					if imp == forbiddenMod || strings.HasPrefix(imp, forbiddenMod+"/") {
						t.Errorf("module boundary violation: codeintel package %s must not import %s", pkg.ImportPath, imp)
					}
				}
			}
		}
	}

	// 8. Standalone server slice module boundaries: proto stays leaf-only, and
	// server/codeintel/contracts/proto must not replace extracted standalone libraries.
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
	checkModuleReplaces := func(dir string, allowed map[string]bool) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
			return
		}
		cmd := exec.Command("go", "mod", "edit", "-json")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go mod edit -json in %s: %v\n%s%s", dir, err, out, stderr.String())
		}
		var mf goModFile
		if err := json.Unmarshal(out, &mf); err != nil {
			t.Fatalf("decode go mod edit -json in %s: %v", dir, err)
		}
		for _, rep := range mf.Replace {
			if !allowed[rep.Old.Path] {
				t.Errorf("module %s must not replace %s (=> %s); extracted libraries must be consumed via released versions", filepath.Base(dir), rep.Old.Path, rep.New.Path)
			}
		}
	}
	checkModuleReplaces(serverDir, map[string]bool{
		"gitslice.io/gitslice/proto":     true,
		"gitslice.io/gitslice/contracts": true,
		"gitslice.io/gitslice/codeintel": true,
	})
	checkModuleReplaces(codeintelDir, map[string]bool{
		"gitslice.io/gitslice/contracts": true,
		"gitslice.io/gitslice/proto":     true,
	})
	checkModuleReplaces(contractsDir, map[string]bool{
		"gitslice.io/gitslice/proto": true,
	})
	buildDir := filepath.Join(root, "build")
	checkModuleReplaces(buildDir, map[string]bool{})
	protoDir := filepath.Join(root, "proto")
	checkModuleReplaces(protoDir, map[string]bool{})
	if _, err := os.Stat(filepath.Join(protoDir, "go.mod")); err == nil {
		for _, pkg := range listModulePackages(t, protoDir) {
			for _, imp := range allPackageImports(pkg) {
				if (imp == "gitslice.io/gitslice" || strings.HasPrefix(imp, "gitslice.io/gitslice/")) &&
					!strings.HasPrefix(imp, "gitslice.io/gitslice/proto") {
					t.Errorf("module boundary violation: proto package %s must remain leaf-only, found %s", pkg.ImportPath, imp)
				}
			}
		}
	}
}

func TestServerPackageWiringOnlyInvariants(t *testing.T) {
	root := repoRootFromServer(t)
	serverDir := filepath.Join(root, "server")
	entries, err := os.ReadDir(serverDir)
	if err != nil {
		t.Fatalf("readdir server/: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		filePath := filepath.Join(serverDir, name)
		f, err := parser.ParseFile(fset, filePath, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath == "database/sql" {
				t.Errorf("server/%s must not import database/sql directly", name)
			}
			if impPath == "gitslice.io/gitslice/server/postgres" && name != "server.go" {
				t.Errorf("server/%s must not import server/postgres (only composition root server.go may)", name)
			}
			if strings.HasPrefix(impPath, "gitslice.io/gitslice/server/internal/objectstore/") && name != "config.go" && name != "infra.go" {
				t.Errorf("server/%s must not import concrete objectstore driver %s (only config.go and infra.go may)", name, impPath)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if ok && id.Name == "activity" && sel.Sel.Name == "Default" {
				t.Errorf("server/%s references global activity.Default; inject per-App *activity.Gate instead", name)
			}
			return true
		})
	}
}

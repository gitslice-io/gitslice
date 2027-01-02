package csharp_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/csharp"
	"gitslice.io/gitslice/build/workspace"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCSharpRealToolchainSoundness(t *testing.T) {
	if _, err := exec.LookPath("dotnet"); err != nil {
		t.Skip("dotnet not installed")
	}
	ws := t.TempDir()
	writeFile(t, ws, "Directory.Build.props", `<Project>
  <PropertyGroup>
    <DefineConstants>$(DefineConstants);OK_VAL</DefineConstants>
  </PropertyGroup>
</Project>
`)
	writeFile(t, ws, "App/App.csproj", `<Project Sdk="Microsoft.NET.Sdk">
  <PropertyGroup>
    <OutputType>Library</OutputType>
    <TargetFramework>net10.0</TargetFramework>
    <EnableDefaultCompileItems>true</EnableDefaultCompileItems>
  </PropertyGroup>
</Project>
`)
	writeFile(t, ws, "App/Lib.cs", `#if !OK_VAL
#error missing OK_VAL from Directory.Build.props
#endif
public static class Lib { public static int X() => 1; }
`)

	reg := lang.NewRegistry(csharp.New())
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(reg, workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	run := func() *engine.RunResult {
		t.Helper()
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"csharp"},
			Tier:          1,
			Strict:        true,
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		return res
	}

	if s := run(); s.Report.Summary.Status != "passed" {
		t.Fatalf("initial dotnet strict build failed: %+v", s.Report)
	}

	// Mutate root Directory.Build.props -> MUST invalidate cache and FAIL!
	writeFile(t, ws, "Directory.Build.props", `<Project>
  <PropertyGroup>
    <DefineConstants>$(DefineConstants);OTHER</DefineConstants>
  </PropertyGroup>
</Project>
`)
	if s := run(); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating root Directory.Build.props: %+v", s.Report)
	}
}

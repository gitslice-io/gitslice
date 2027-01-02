package python_test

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
	"gitslice.io/gitslice/build/lang/python"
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

func TestPythonRealToolchainSoundness(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	if _, err := exec.LookPath("pytest"); err != nil {
		t.Skip("pytest not installed")
	}
	ws := t.TempDir()
	writeFile(t, ws, "pyproject.toml", "[project]\nname = \"demo\"\n")
	writeFile(t, ws, "pytest.ini", "[pytest]\n")
	writeFile(t, ws, "src/lib.py", `def val():
    """
    >>> val()
    999
    """
    return 42
`)
	writeFile(t, ws, "tests/data.json", `{"expected": 42}`)
	writeFile(t, ws, "tests/test_lib.py", `import json, pathlib, lib
def test_val():
    data = json.loads((pathlib.Path(__file__).parent / "data.json").read_text())
    assert lib.val() == data["expected"]
`)

	reg := lang.NewRegistry(python.New())
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(reg, workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	run := func(dir string) *engine.RunResult {
		t.Helper()
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: dir,
			Account:       "local",
			Languages:     []string{"python"},
			Tier:          1,
			Strict:        true,
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		return res
	}

	if s := run(ws); s.Report.Summary.Status != "passed" {
		t.Fatalf("initial python strict build failed: %+v", s.Report)
	}

	// 1. Mutate tests/data.json fixture -> MUST fail.
	writeFile(t, ws, "tests/data.json", `{"expected": 0}`)
	if s := run(ws); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating tests/data.json: %+v", s.Report)
	}
	writeFile(t, ws, "tests/data.json", `{"expected": 42}`)

	// 2. Enable --doctest-modules in pytest.ini exposing broken doctest -> MUST fail.
	writeFile(t, ws, "pytest.ini", "[pytest]\naddopts = --doctest-modules\n")
	if s := run(ws); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after enabling --doctest-modules in pytest.ini: %+v", s.Report)
	}

	// 3. Configured doctest-only repo (`addopts = --doctest-modules`) runs and passes/fails cleanly.
	docWS := t.TempDir()
	writeFile(t, docWS, "pyproject.toml", "[project]\nname = \"docdemo\"\n")
	writeFile(t, docWS, "pytest.ini", "[pytest]\naddopts = --doctest-modules\n")
	writeFile(t, docWS, "calc.py", `def inc(x):
    """
    >>> inc(2)
    3
    """
    return x + 1
`)
	if s := run(docWS); s.Report.Summary.Status != "passed" || s.Graph.Targets["//local:pytest"] == nil {
		t.Fatalf("configured doctest-only repo failed to discover/pass pytest: %+v", s.Report)
	}
	writeFile(t, docWS, "calc.py", `def inc(x):
    """
    >>> inc(2)
    999
    """
    return x + 1
`)
	if s := run(docWS); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS on broken configured doctest-only repo: %+v", s.Report)
	}

	// 4. Test-less library with illustrative >>> docstring and NO doctest config (#26.10)
	//    must NOT invent a bogus failing pytest target.
	libWS := t.TempDir()
	writeFile(t, libWS, "pyproject.toml", "[project]\nname = \"libdemo\"\n")
	writeFile(t, libWS, "client.py", `class Client:
    """
    >>> c = Client("https://example.invalid")
    >>> c.ping()
    True
    """
    def __init__(self, url):
        self.url = url
`)
	sLib := run(libWS)
	if sLib.Report.Summary.Status != "passed" {
		t.Fatalf("test-less library with illustrative >>> failed: %+v", sLib.Report)
	}
	if sLib.Graph.Targets["//local:pytest"] != nil {
		t.Fatalf("test-less library without doctest config must not synthesize :pytest target")
	}

	// 5. Real Python subpackage named build/ (`pkg/build/core.py`, #26.3) must NOT be skipped.
	bldWS := t.TempDir()
	writeFile(t, bldWS, "pyproject.toml", "[project]\nname = \"bldpkg\"\n")
	writeFile(t, bldWS, "src/pkg/__init__.py", "")
	writeFile(t, bldWS, "src/pkg/build/__init__.py", "")
	writeFile(t, bldWS, "src/pkg/build/core.py", "def val(): return 42\n")
	writeFile(t, bldWS, "tests/test_build_pkg.py", "from pkg.build.core import val\ndef test_val(): assert val() == 42\n")
	if s := run(bldWS); s.Report.Summary.Status != "passed" {
		t.Fatalf("initial nested pkg/build test failed: %+v", s.Report)
	}
	writeFile(t, bldWS, "src/pkg/build/core.py", "def val(): return 999\n")
	if s := run(bldWS); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after breaking nested Python package src/pkg/build/core.py (#26.3): %+v", s.Report)
	}
}

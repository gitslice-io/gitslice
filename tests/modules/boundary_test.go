package modules_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type goModFile struct {
	Require []struct {
		Path string `json:"Path"`
	} `json:"Require"`
	Replace []struct {
		Old struct {
			Path string `json:"Path"`
		} `json:"Old"`
		New struct {
			Path string `json:"Path"`
		} `json:"New"`
	} `json:"Replace"`
}

func readGoMod(t *testing.T, dir string) goModFile {
	t.Helper()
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
	return mf
}

// TestWorkspaceModuleDependencyDAG enforces the repository's top-level Go
// module dependency DAG and ensures extracted standalone libraries (core, vfs,
// client, client/fusefs, client/nfsfs) remain consumed as released versions
// rather than local path copies or replace directives inside /gitslice/src.
func TestWorkspaceModuleDependencyDAG(t *testing.T) {
	srcRoot := filepath.Clean("../..")

	// Extracted standalone library slices must not be re-vendored inside /gitslice/src.
	for _, extracted := range []string{"core", "vfs", "client"} {
		if _, err := os.Stat(filepath.Join(srcRoot, extracted, "go.mod")); err == nil {
			t.Errorf("extracted standalone slice %q must not exist under /gitslice/src/%s (lives in /gitslice/%s)", extracted, extracted, extracted)
		}
	}

	type modulePolicy struct {
		dir             string
		allowedGitslice map[string]bool
		allowedReplaces map[string]bool
	}

	policies := []modulePolicy{
		{
			dir:             "proto",
			allowedGitslice: map[string]bool{},
			allowedReplaces: map[string]bool{},
		},
		{
			dir:             "build",
			allowedGitslice: map[string]bool{},
			allowedReplaces: map[string]bool{},
		},
		{
			dir: "contracts",
			allowedGitslice: map[string]bool{
				"gitslice.io/gitslice/proto": true,
				"gitslice.io/gitslice/core":  true,
			},
			allowedReplaces: map[string]bool{
				"gitslice.io/gitslice/proto": true,
			},
		},
		{
			dir: "codeintel",
			allowedGitslice: map[string]bool{
				"gitslice.io/gitslice/contracts": true,
				"gitslice.io/gitslice/core":      true,
			},
			allowedReplaces: map[string]bool{
				"gitslice.io/gitslice/contracts": true,
				"gitslice.io/gitslice/proto":     true,
			},
		},
		{
			dir: "server",
			allowedGitslice: map[string]bool{
				"gitslice.io/gitslice/proto":     true,
				"gitslice.io/gitslice/build":     true,
				"gitslice.io/gitslice/contracts": true,
				"gitslice.io/gitslice/codeintel": true,
				"gitslice.io/gitslice/core":      true,
				"gitslice.io/gitslice/vfs":       true,
			},
			allowedReplaces: map[string]bool{
				"gitslice.io/gitslice/proto":     true,
				"gitslice.io/gitslice/build":     true,
				"gitslice.io/gitslice/contracts": true,
				"gitslice.io/gitslice/codeintel": true,
			},
		},
		{
			dir: "cli",
			allowedGitslice: map[string]bool{
				"gitslice.io/gitslice/proto":         true,
				"gitslice.io/gitslice/build":         true,
				"gitslice.io/gitslice/contracts":     true,
				"gitslice.io/gitslice/codeintel":     true,
				"gitslice.io/gitslice/core":          true,
				"gitslice.io/gitslice/client":        true,
				"gitslice.io/gitslice/client/fusefs": true,
				"gitslice.io/gitslice/client/nfsfs":  true,
			},
			allowedReplaces: map[string]bool{
				"gitslice.io/gitslice/proto":     true,
				"gitslice.io/gitslice/build":     true,
				"gitslice.io/gitslice/contracts": true,
				"gitslice.io/gitslice/codeintel": true,
			},
		},
		{
			dir: ".",
			allowedGitslice: map[string]bool{
				"gitslice.io/gitslice/proto":         true,
				"gitslice.io/gitslice/build":         true,
				"gitslice.io/gitslice/contracts":     true,
				"gitslice.io/gitslice/codeintel":     true,
				"gitslice.io/gitslice/core":          true,
				"gitslice.io/gitslice/vfs":           true,
				"gitslice.io/gitslice/client":        true,
				"gitslice.io/gitslice/client/fusefs": true,
				"gitslice.io/gitslice/client/nfsfs":  true,
				"gitslice.io/gitslice/server":        true,
				"gitslice.io/gitslice/cli":           true,
			},
			allowedReplaces: map[string]bool{
				"gitslice.io/gitslice/proto":     true,
				"gitslice.io/gitslice/build":     true,
				"gitslice.io/gitslice/contracts": true,
				"gitslice.io/gitslice/codeintel": true,
				"gitslice.io/gitslice/server":    true,
				"gitslice.io/gitslice/cli":       true,
			},
		},
	}

	for _, pol := range policies {
		t.Run(pol.dir, func(t *testing.T) {
			modDir := filepath.Join(srcRoot, pol.dir)
			mf := readGoMod(t, modDir)
			for _, req := range mf.Require {
				if req.Path == "gitslice.io/gitslice" || strings.HasPrefix(req.Path, "gitslice.io/gitslice/") {
					if !pol.allowedGitslice[req.Path] {
						t.Errorf("module %s must not require %s", pol.dir, req.Path)
					}
				}
			}
			for _, rep := range mf.Replace {
				if !pol.allowedReplaces[rep.Old.Path] {
					t.Errorf("module %s must not replace %s (=> %s); extracted libraries must be consumed via released versions", pol.dir, rep.Old.Path, rep.New.Path)
				}
			}
		})
	}
}

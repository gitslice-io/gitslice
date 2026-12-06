package automationspec

import (
	"reflect"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/checks"
)

func TestBashToCheckSpecAccountRelativeAndWorkspacePaths(t *testing.T) {
	bash := &BashAction{
		Image: "node:22",
		Build: &checks.Build{
			Dockerfile: "ci/Dockerfile",
			Context:    ".",
			Inputs:     []string{"package.json", "pnpm-lock.yaml"},
		},
		Include: []string{"/proto", "extra"},
	}

	// 1. Daemon/runner (workspaceIncludesAccount=false) at account root:
	rootDaemon := BashToCheckSpec("gitslice", "/gitslice", "build", "go build ./...", 5*time.Minute, bash, nil, false)
	if rootDaemon.WorkingDir != "/" {
		t.Fatalf("rootDaemon.WorkingDir = %q, want /", rootDaemon.WorkingDir)
	}
	if rootDaemon.Build == nil || rootDaemon.Build.ContextDir != "/" {
		t.Fatalf("rootDaemon.Build.ContextDir = %+v, want /", rootDaemon.Build)
	}
	if want := []string{"/", "/proto", "/extra"}; !reflect.DeepEqual(rootDaemon.MaterializePaths, want) {
		t.Fatalf("rootDaemon.MaterializePaths = %v, want %v", rootDaemon.MaterializePaths, want)
	}

	// 2. Daemon/runner (workspaceIncludesAccount=false) in subfolder:
	subDaemon := BashToCheckSpec("gitslice", "/gitslice/web", "web/build", "pnpm build", 5*time.Minute, bash, nil, false)
	if subDaemon.WorkingDir != "/web" {
		t.Fatalf("subDaemon.WorkingDir = %q, want /web", subDaemon.WorkingDir)
	}
	if subDaemon.Build == nil || subDaemon.Build.ContextDir != "/web" {
		t.Fatalf("subDaemon.Build.ContextDir = %+v, want /web", subDaemon.Build)
	}
	if want := []string{"/web", "/proto", "/web/extra"}; !reflect.DeepEqual(subDaemon.MaterializePaths, want) {
		t.Fatalf("subDaemon.MaterializePaths = %v, want %v", subDaemon.MaterializePaths, want)
	}

	// 3. Local workspace `gs ci` (workspaceIncludesAccount=true) in subfolder:
	subLocal := BashToCheckSpec("gitslice", "/gitslice/web", "web/build", "pnpm build", 5*time.Minute, bash, nil, true)
	if subLocal.WorkingDir != "/gitslice/web" {
		t.Fatalf("subLocal.WorkingDir = %q, want /gitslice/web", subLocal.WorkingDir)
	}
	if subLocal.Build == nil || subLocal.Build.ContextDir != "/gitslice/web" {
		t.Fatalf("subLocal.Build.ContextDir = %+v, want /gitslice/web", subLocal.Build)
	}
	if want := []string{"/gitslice/web", "/gitslice/proto", "/gitslice/web/extra"}; !reflect.DeepEqual(subLocal.MaterializePaths, want) {
		t.Fatalf("subLocal.MaterializePaths = %v, want %v", subLocal.MaterializePaths, want)
	}
}

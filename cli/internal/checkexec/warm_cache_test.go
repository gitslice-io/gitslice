package checkexec

import (
	"context"
	"slices"
	"testing"

	"gitslice.io/gitslice/contracts/workflowspec"
)

func TestWarmCachePathsContextAndContainerMounts(t *testing.T) {
	ctx := WithWarmCachePaths(context.Background(), []string{"acme/app/target", "./acme/app/target/", "acme/app/node_modules", "../escape"})
	got := WarmCachePaths(ctx)
	want := []string{"acme/app/target", "acme/app/node_modules"}
	if !slices.Equal(got, want) {
		t.Fatalf("WarmCachePaths = %v, want %v", got, want)
	}
	if !hasWarmCachePaths(ctx) {
		t.Fatalf("expected hasWarmCachePaths(ctx) == true")
	}

	// Verify staging behavior with GITSLICE_CHECK_STAGE_WORKSPACE=1:
	// Without warm cache paths, Docker/Podman stage /workspace into tmpfs.
	// With warm cache paths, Docker, Podman, and Apple container all mount root:/workspace directly.
	t.Setenv("GITSLICE_CHECK_STAGE_WORKSPACE", "1")
	root := t.TempDir()
	spec := workflowspec.ExecSpec{
		Name:       "build",
		Image:      "golang:1.24",
		WorkingDir: "acme/app",
		Run:        "go test ./...",
	}

	dockerRT := RuntimeInfo{Name: "docker", Path: "/usr/bin/docker"}
	if tmpfs := workspaceStageTmpfs(dockerRT, nil); tmpfs == "" {
		t.Fatalf("expected tmpfs staging enabled when GITSLICE_CHECK_STAGE_WORKSPACE=1")
	}

	// With warm cache paths, runContainer skips workspaceTmpfs -> direct -v root:/workspace.
	runtimes := []struct {
		name string
		rt   RuntimeInfo
	}{
		{name: "docker", rt: RuntimeInfo{Name: "docker", Path: "/usr/bin/docker"}},
		{name: "podman", rt: RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}},
		{name: "apple-container", rt: RuntimeInfo{Name: "container", Path: "/usr/local/bin/container"}},
	}
	for _, tc := range runtimes {
		t.Run(tc.name, func(t *testing.T) {
			run := containerRun{
				rootless:       tc.rt.Rootless,
				appleContainer: tc.rt.IsAppleContainer(),
			}
			if !hasWarmCachePaths(ctx) {
				run.workspaceTmpfs = workspaceStageTmpfs(tc.rt, nil)
			}
			args, err := containerRunArgs(root, spec.Image, "gitslice-run-warmtest", spec, run)
			if err != nil {
				t.Fatalf("containerRunArgs(%s): %v", tc.name, err)
			}
			wantBind := root + ":" + containerWorkspacePath
			if !slices.Contains(args, wantBind) {
				t.Fatalf("%s args missing direct workspace mount %q: %v", tc.name, wantBind, args)
			}
			if slices.Contains(args, "--tmpfs") {
				t.Fatalf("%s args unexpectedly used --tmpfs when warm cache paths are active: %v", tc.name, args)
			}
		})
	}
}

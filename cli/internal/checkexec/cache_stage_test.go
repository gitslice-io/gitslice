package checkexec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

func TestStageInlineWorkspaceCachesMovesAndRestores(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "work")
	cacheRoot := filepath.Join(base, "cache")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	pnpmBucket := filepath.Join(cacheRoot, "bucket-pnpm")
	goBucket := filepath.Join(cacheRoot, "bucket-go")
	if err := os.MkdirAll(pnpmBucket, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(goBucket, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pnpmBucket, "seed.txt"), []byte("warm"), 0o644); err != nil {
		t.Fatal(err)
	}

	cachePaths := []string{"/workspace/turbo/.pnpm-store", "/go/pkg/mod"}
	cacheDirs := map[string]string{
		"/workspace/turbo/.pnpm-store": pnpmBucket,
		"/go/pkg/mod":                  goBucket,
	}

	inlined, restore := stageInlineWorkspaceCaches(root, cachePaths, cacheDirs)
	if !inlined["/workspace/turbo/.pnpm-store"] {
		t.Fatalf("expected /workspace/turbo/.pnpm-store to be inlined, got %+v", inlined)
	}
	if inlined["/go/pkg/mod"] {
		t.Fatalf("expected non-workspace cache /go/pkg/mod not to be inlined, got %+v", inlined)
	}

	stagedFile := filepath.Join(root, "turbo", ".pnpm-store", "seed.txt")
	if got, err := os.ReadFile(stagedFile); err != nil || string(got) != "warm" {
		t.Fatalf("staged file = %q, %v; want warm", got, err)
	}
	if err := os.WriteFile(filepath.Join(root, "turbo", ".pnpm-store", "added.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	restore()

	if _, err := os.Stat(filepath.Join(root, "turbo", ".pnpm-store")); !os.IsNotExist(err) {
		t.Fatalf("expected staged dir to be moved out of workspace root, stat err = %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(pnpmBucket, "added.txt")); err != nil || string(got) != "new" {
		t.Fatalf("restored cache file = %q, %v; want new", got, err)
	}
}

func TestStageInlineWorkspaceCachesConcurrentSlots(t *testing.T) {
	base := t.TempDir()
	root1 := filepath.Join(base, "work1")
	root2 := filepath.Join(base, "work2")
	cacheBucket := filepath.Join(base, "cache", "bucket-shared")
	for _, d := range []string{root1, root2, cacheBucket} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cacheBucket, "slot0"), []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}

	paths := []string{"/workspace/app/.pnpm-store"}
	dirs := map[string]string{"/workspace/app/.pnpm-store": cacheBucket}

	inlined1, restore1 := stageInlineWorkspaceCaches(root1, paths, dirs)
	if !inlined1["/workspace/app/.pnpm-store"] {
		t.Fatal("first concurrent stage should inline into slot 0")
	}
	inlined2, restore2 := stageInlineWorkspaceCaches(root2, paths, dirs)
	if !inlined2["/workspace/app/.pnpm-store"] {
		t.Fatal("second concurrent stage should inline into slot 1")
	}

	if err := os.WriteFile(filepath.Join(root1, "app", ".pnpm-store", "from1"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root2, "app", ".pnpm-store", "from2"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}

	restore2()
	restore1()

	if got, err := os.ReadFile(filepath.Join(cacheBucket, "from1")); err != nil || string(got) != "1" {
		t.Fatalf("slot 0 restored file = %q, %v; want 1", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(cacheBucket+".s1", "from2")); err != nil || string(got) != "2" {
		t.Fatalf("slot 1 restored file = %q, %v; want 2", got, err)
	}
}

func TestStageInlineWorkspaceCachesFallbacksAndSymlinkSafety(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "work")
	outside := filepath.Join(base, "outside")
	cacheBucket := filepath.Join(base, "cache", "bucket-a")
	cacheBucketChild := filepath.Join(base, "cache", "bucket-b")
	for _, d := range []string{root, outside, cacheBucket, cacheBucketChild} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Non-empty tracked directory must not be clobbered.
	trackedDir := filepath.Join(root, "tracked", ".pnpm-store")
	if err := os.MkdirAll(trackedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trackedDir, ".gitkeep"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	inlined, restore := stageInlineWorkspaceCaches(root, []string{"/workspace/tracked/.pnpm-store"}, map[string]string{
		"/workspace/tracked/.pnpm-store": cacheBucket,
	})
	restore()
	if inlined["/workspace/tracked/.pnpm-store"] {
		t.Fatal("non-empty tracked directory must fall back to bind mount")
	}
	if got, err := os.ReadFile(filepath.Join(trackedDir, ".gitkeep")); err != nil || string(got) != "keep" {
		t.Fatalf("tracked file altered: %q, %v", got, err)
	}

	// 2. Symlink parent must be rejected.
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	inlined, restore = stageInlineWorkspaceCaches(root, []string{"/workspace/escape/.pnpm-store"}, map[string]string{
		"/workspace/escape/.pnpm-store": cacheBucket,
	})
	restore()
	if inlined["/workspace/escape/.pnpm-store"] {
		t.Fatal("symlink parent must fall back instead of moving cache outside workspace")
	}

	// 3. Overlapping cache paths must fall back to bind mounts.
	inlined, restore = stageInlineWorkspaceCaches(root, []string{"/workspace/a", "/workspace/a/b"}, map[string]string{
		"/workspace/a":   cacheBucket,
		"/workspace/a/b": cacheBucketChild,
	})
	restore()
	if len(inlined) != 0 {
		t.Fatalf("overlapping cache paths should not be inlined, got %+v", inlined)
	}

	// 4. Container replacing staged cache dir with a symlink must not move symlink back to CacheRoot.
	inlined, restore = stageInlineWorkspaceCaches(root, []string{"/workspace/clean/.pnpm-store"}, map[string]string{
		"/workspace/clean/.pnpm-store": cacheBucket,
	})
	if !inlined["/workspace/clean/.pnpm-store"] {
		t.Fatal("expected clean workspace cache path to inline")
	}
	stagedTarget := filepath.Join(root, "clean", ".pnpm-store")
	if err := os.RemoveAll(stagedTarget); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, stagedTarget); err != nil {
		t.Fatal(err)
	}
	restore()
	info, err := os.Lstat(cacheBucket)
	if err != nil {
		t.Fatalf("cache bucket missing after symlink replacement: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		t.Fatalf("cache bucket mode = %v, want real directory (not symlink)", info.Mode())
	}
}

func TestContainerRunArgsSkipsInlinedCacheBindMounts(t *testing.T) {
	args, err := containerRunArgs("/tmp/work", "node:22", "gitslice-run-inline", workflowspec.ExecSpec{
		Name:       "turbo-test",
		Run:        "pnpm test",
		WorkingDir: "/okou/turbo",
		Cache:      []string{"/workspace/okou/turbo/.pnpm-store", "/go/pkg/mod"},
	}, containerRun{
		user: []string{"--user", "1000:1000"},
		cacheDirs: map[string]string{
			"/workspace/okou/turbo/.pnpm-store": "/tmp/cache/pnpm",
			"/go/pkg/mod":                       "/tmp/cache/gomod",
		},
		inlinedCaches: map[string]bool{
			"/workspace/okou/turbo/.pnpm-store": true,
		},
	})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	joined := strings.Join(args, "\n")
	if strings.Contains(joined, "/tmp/cache/pnpm:/workspace/okou/turbo/.pnpm-store") {
		t.Fatalf("inlined workspace cache should not be passed as separate -v mount:\n%s", joined)
	}
	if !strings.Contains(joined, "/tmp/cache/gomod:/go/pkg/mod") {
		t.Fatalf("non-inlined cache should still be bind-mounted:\n%s", joined)
	}
}

func TestRunContainerWorkspaceCacheSupportsHardlinks(t *testing.T) {
	image := requireLocalImage(t, "busybox")
	base := t.TempDir()
	cacheRoot := filepath.Join(base, "check-cache")
	t.Setenv("GITSLICE_CHECK_CACHE_DIR", cacheRoot)

	work1 := filepath.Join(base, "work1")
	work2 := filepath.Join(base, "work2")
	for _, d := range []string{work1, work2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cachePath := "/workspace/sub/.pnpm-store"
	// Pass 1 populates the cache and verifies link(2) hardlinking within /workspace succeeds (no EXDEV).
	spec1 := workflowspec.ExecSpec{
		Name:       "hardlink-pass-1",
		Scope:      "slice-hardlink",
		Image:      image,
		WorkingDir: "/sub",
		Cache:      []string{cachePath},
		Run: `set -e
printf pkg-v1 > .pnpm-store/pkg.txt
mkdir -p node_modules
ln .pnpm-store/pkg.txt node_modules/pkg.txt
test "$(stat -c %i .pnpm-store/pkg.txt)" = "$(stat -c %i node_modules/pkg.txt)"`,
		Timeout: 30 * time.Second,
	}
	res1, err := Run(context.Background(), work1, spec1)
	if err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	if res1.Status != "passed" || res1.ExitCode != 0 {
		t.Fatalf("first result = %#v\nlog:\n%s", res1, res1.Log)
	}
	if res1.CacheHits != 0 || res1.CacheMisses != 1 {
		t.Fatalf("first cache telemetry = hits %d misses %d, want 0/1", res1.CacheHits, res1.CacheMisses)
	}

	// Pass 2 runs in a fresh workspace and verifies both persistence and zero-copy hardlinking.
	spec2 := workflowspec.ExecSpec{
		Name:       "hardlink-pass-2",
		Scope:      "slice-hardlink",
		Image:      image,
		WorkingDir: "/sub",
		Cache:      []string{cachePath},
		Run: `set -e
test "$(cat .pnpm-store/pkg.txt)" = "pkg-v1"
mkdir -p node_modules
ln .pnpm-store/pkg.txt node_modules/pkg.txt
test "$(stat -c %i .pnpm-store/pkg.txt)" = "$(stat -c %i node_modules/pkg.txt)"`,
		Timeout: 30 * time.Second,
	}
	res2, err := Run(context.Background(), work2, spec2)
	if err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if res2.Status != "passed" || res2.ExitCode != 0 {
		t.Fatalf("second result = %#v\nlog:\n%s", res2, res2.Log)
	}
	if res2.CacheHits != 1 || res2.CacheMisses != 0 {
		t.Fatalf("second cache telemetry = hits %d misses %d, want 1/0", res2.CacheHits, res2.CacheMisses)
	}
}

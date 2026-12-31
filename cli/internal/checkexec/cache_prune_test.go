package checkexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestCheckCacheMaxBytesEnv(t *testing.T) {
	t.Setenv(CheckCacheMaxEnv, "")
	got, err := CheckCacheMaxBytes()
	if err != nil || got != DefaultCheckCacheMaxBytes {
		t.Fatalf("default CheckCacheMaxBytes() = (%d, %v), want (%d, nil)", got, err, DefaultCheckCacheMaxBytes)
	}

	for _, disabled := range []string{"0", "off", "OFF"} {
		t.Setenv(CheckCacheMaxEnv, disabled)
		got, err := CheckCacheMaxBytes()
		if err != nil || got != 0 {
			t.Fatalf("CheckCacheMaxBytes(%q) = (%d, %v), want (0, nil)", disabled, got, err)
		}
	}

	t.Setenv(CheckCacheMaxEnv, "512m")
	got, err = CheckCacheMaxBytes()
	if err != nil || got != 512<<20 {
		t.Fatalf("CheckCacheMaxBytes(512m) = (%d, %v), want (%d, nil)", got, err, 512<<20)
	}

	t.Setenv(CheckCacheMaxEnv, "not-a-size")
	if _, err := CheckCacheMaxBytes(); err == nil {
		t.Fatal("expected error for invalid GITSLICE_CHECK_CACHE_MAX")
	}
}

func TestPruneCheckCacheEvictsOldestFilesAndPreservesMetadataAndRecent(t *testing.T) {
	root := t.TempDir()
	bucket := filepath.Join(root, "1f75eb98b697721d0768b6ba")
	oldDir := filepath.Join(bucket, "01")
	midDir := filepath.Join(bucket, "02")
	freshDir := filepath.Join(bucket, "03")
	for _, d := range []string{oldDir, midDir, freshDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	oldTime := now.Add(-4 * time.Hour)
	midTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-2 * time.Minute)

	readme := filepath.Join(bucket, "README")
	trim := filepath.Join(bucket, "trim.txt")
	for _, meta := range []string{readme, trim} {
		if err := os.WriteFile(meta, []byte("meta"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(meta, oldTime, oldTime)
	}

	// Simulate a read-only Go module/cache file inside a 0555 directory.
	oldFile := filepath.Join(oldDir, "oldest.bin")
	midFile := filepath.Join(midDir, "middle.bin")
	freshFile := filepath.Join(freshDir, "fresh.bin")
	for _, tc := range []struct {
		path string
		size int
		mt   time.Time
		mode os.FileMode
	}{
		{oldFile, 4096, oldTime, 0o444},
		{midFile, 4096, midTime, 0o644},
		{freshFile, 4096, freshTime, 0o644},
	} {
		if err := os.WriteFile(tc.path, make([]byte, tc.size), tc.mode); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(tc.path, tc.mt, tc.mt)
	}
	_ = os.Chmod(oldDir, 0o555)
	_ = os.Chtimes(oldDir, oldTime, oldTime)
	defer func() {
		_ = RemoveAllWritable(bucket)
	}()

	// Cap at 5000 bytes: oldest + middle (8192 bytes) should be evicted,
	// leaving freshFile (4096) + metadata (8 bytes) <= 5000.
	dry := PruneCheckCache(root, 5000, 15*time.Minute, true)
	if dry.RemovedFiles != 2 || dry.RemovedBytes != 8192 {
		t.Fatalf("dry PruneCheckCache() = %+v, want 2 files / 8192 bytes", dry)
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatal("dry run deleted oldFile")
	}

	res := PruneCheckCache(root, 5000, 15*time.Minute, false)
	if res.RemovedFiles != 2 || res.RemovedBytes != 8192 {
		t.Fatalf("PruneCheckCache() = %+v, want 2 files / 8192 bytes", res)
	}
	for _, gone := range []string{oldFile, midFile} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, err=%v", gone, err)
		}
	}
	for _, kept := range []string{freshFile, readme, trim} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s preserved, err=%v", kept, err)
		}
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected emptied oldDir removed, err=%v", err)
	}
}

func TestCleanupOrphanedTempDirs(t *testing.T) {
	origPID := currentPIDFn
	origAlive := pidAliveFunc
	currentPIDFn = func() int { return 5000 }
	pidAliveFunc = func(pid int) bool { return pid == 5000 || pid == 6000 }
	t.Cleanup(func() {
		currentPIDFn = origPID
		pidAliveFunc = origAlive
	})

	tmp := t.TempDir()
	now := time.Now()
	oldTime := now.Add(-4 * time.Hour)
	veryOldTime := now.Add(-7 * time.Hour)

	mkDir := func(name string, mt time.Time) string {
		p := filepath.Join(tmp, name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "f"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, mt, mt)
		return p
	}
	mkFile := func(name string, mt time.Time) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte("A=B\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, mt, mt)
		return p
	}

	deadCheck := mkDir("gitslice-check-p7000-dead", now)
	deadHome := mkDir("gs-check-home-p7000-dead", now)
	deadAgent := mkDir("gitslice-agent-p7000-run1-dead", now)
	deadRunner := mkDir("gitslice-runner-p7000-dead", now)
	deadImageBuild := mkDir("gitslice-image-build-p7000-dead", now)
	liveCheck := mkDir("gitslice-check-p6000-live", veryOldTime)
	liveAgent := mkDir("gitslice-agent-p6000-live", veryOldTime)
	selfCheck := mkDir("gitslice-check-p5000-self", veryOldTime)
	legacyOld := mkDir("gitslice-check-123456", oldTime)
	legacyEnvOld := mkFile("gitslice-ci-env-123456", oldTime)
	legacyFresh := mkDir("gitslice-check-999999", now)
	legacyAgentUnder6h := mkDir("gitslice-agent-run-4h", oldTime)
	legacyAgentOver6h := mkDir("gitslice-agent-run-7h", veryOldTime)
	legacyRunnerOver6h := mkDir("gitslice-runner-run-7h", veryOldTime)
	legacyImgBuildOver6h := mkDir("gitslice-image-build-7h", veryOldTime)
	unrelated := mkDir("other-app-dir", veryOldTime)

	removed := CleanupOrphanedTempDirs(tmp, 2*time.Hour)
	if removed != 10 {
		t.Fatalf("CleanupOrphanedTempDirs() = %d, want 10", removed)
	}
	for _, gone := range []string{
		deadCheck, deadHome, deadAgent, deadRunner, deadImageBuild,
		legacyOld, legacyEnvOld, legacyAgentOver6h, legacyRunnerOver6h, legacyImgBuildOver6h,
	} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, err=%v", gone, err)
		}
	}
	for _, kept := range []string{liveCheck, liveAgent, selfCheck, legacyFresh, legacyAgentUnder6h, unrelated} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s preserved, err=%v", kept, err)
		}
	}
}

func TestPruneAllBuiltImagesAcrossFamilies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	removedLog := filepath.Join(dir, "removed.txt")
	fakeDocker := filepath.Join(dir, "docker")
	images := strings.Join([]string{
		"2026-12-06 11:00:00 -0800 PST\tgitslice-ci/build-aaaa111122223333:tag1",
		"2026-12-06 10:00:00 -0800 PST\tgitslice-ci/build-bbbb111122223333:tag2",
		"2026-12-05 12:00:00 -0800 PST\tgitslice-ci/build-cccc111122223333:tag3",
		"2026-12-04 12:00:00 -0800 PST\tgitslice-ci/build-dddd111122223333:tag4",
	}, "\n") + "\n"
	imgFile := filepath.Join(dir, "images.txt")
	if err := os.WriteFile(imgFile, []byte(images), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "image" ] && [ "$2" = "ls" ]; then
  cat %q
  exit 0
fi
if [ "$1" = "image" ] && [ "$2" = "rm" ]; then
  last=""
  for arg in "$@"; do
    last="$arg"
  done
  echo "$last" >> %q
  exit 0
fi
exit 1
`, imgFile, removedLog)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Name: "docker", Path: fakeDocker}
	removed := pruneAllBuiltImages(context.Background(), rt, 2)
	if removed != 2 {
		t.Fatalf("pruneAllBuiltImages() = %d, want 2", removed)
	}
	raw, err := os.ReadFile(removedLog)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	sort.Strings(got)
	want := []string{
		"gitslice-ci/build-cccc111122223333:tag3",
		"gitslice-ci/build-dddd111122223333:tag4",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("removed images = %v, want %v", got, want)
	}
}

func TestPruneImageListingProtectingKeepsFreshlyBuiltRef(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	removedLog := filepath.Join(dir, "removed.txt")
	fakeDocker := filepath.Join(dir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "image" ] && [ "$2" = "rm" ]; then
  last=""
  for arg in "$@"; do
    last="$arg"
  done
  echo "$last" >> %q
  exit 0
fi
exit 1
`, removedLog)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate BuildKit reusing a cached layer so the freshly built image
	// has an older CreatedAt timestamp than unrelated images in the listing.
	raw := strings.Join([]string{
		"2026-12-06 11:00:00 -0800 PST\tgitslice-ci/build-aaaa111122223333:tag1",
		"2026-12-06 10:00:00 -0800 PST\tgitslice-ci/build-bbbb111122223333:tag2",
		"2026-12-05 12:00:00 -0800 PST\tgitslice-ci/build-cccc111122223333:tag3",
		"2026-12-04 12:00:00 -0800 PST\tgitslice-ci/build-dddd111122223333:fresh",
	}, "\n") + "\n"

	removed := pruneImageListingProtecting(context.Background(), fakeDocker, raw, 2, "gitslice-ci/build-dddd111122223333:fresh")
	if removed != 1 {
		t.Fatalf("pruneImageListingProtecting() = %d, want 1", removed)
	}
	data, err := os.ReadFile(removedLog)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(data))
	want := []string{"gitslice-ci/build-cccc111122223333:tag3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("removed images = %v, want %v (freshly built ref must stay)", got, want)
	}
}

func TestPruneBuilderCacheFallbackAndDisable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	callsLog := filepath.Join(dir, "calls.txt")
	fakeDocker := filepath.Join(dir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
for arg in "$@"; do
  if [ "$arg" = "--max-used-space" ]; then
    echo "unknown flag: --max-used-space" >&2
    exit 125
  fi
done
exit 0
`, callsLog)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv(BuilderCacheMaxEnv, "2g")
	PruneBuilderCache(context.Background(), RuntimeInfo{Name: "docker", Path: fakeDocker})
	raw, err := os.ReadFile(callsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("calls = %q, want 2 (max-used-space then keep-storage fallback)", string(raw))
	}
	wantBytes := fmt.Sprintf("%d", int64(2<<30))
	if !strings.Contains(lines[0], "--max-used-space "+wantBytes) || !strings.Contains(lines[1], "--keep-storage "+wantBytes) {
		t.Fatalf("unexpected prune calls: %#v", lines)
	}

	// Podman should invoke `builder prune -f`, falling back to `image prune -f` when unavailable.
	_ = os.Remove(callsLog)
	podmanFallback := filepath.Join(dir, "podman")
	podmanScript := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
if [ "$1" = "builder" ]; then
  echo "unknown command: builder" >&2
  exit 125
fi
exit 0
`, callsLog)
	if err := os.WriteFile(podmanFallback, []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}
	PruneBuilderCache(context.Background(), RuntimeInfo{Name: "podman", Path: podmanFallback})
	rawPodman, err := os.ReadFile(callsLog)
	if err != nil {
		t.Fatal(err)
	}
	podmanLines := strings.Split(strings.TrimSpace(string(rawPodman)), "\n")
	if len(podmanLines) != 2 || podmanLines[0] != "builder prune -f" || podmanLines[1] != "image prune -f" {
		t.Fatalf("podman prune calls = %#v, want [builder prune -f, image prune -f]", podmanLines)
	}

	// Apple container and disabled env should make zero calls.
	_ = os.Remove(callsLog)
	PruneBuilderCache(context.Background(), RuntimeInfo{Name: AppleContainerRuntimeName, Path: fakeDocker})
	t.Setenv(BuilderCacheMaxEnv, "off")
	PruneBuilderCache(context.Background(), RuntimeInfo{Name: "docker", Path: fakeDocker})
	PruneBuilderCache(context.Background(), RuntimeInfo{Name: "podman", Path: podmanFallback})
	if _, err := os.Stat(callsLog); !os.IsNotExist(err) {
		t.Fatalf("expected no builder prune calls for container/off, err=%v", err)
	}
}

func TestCheckCacheUsedBytes(t *testing.T) {
	if _, ok := CheckCacheUsedBytes(""); ok {
		t.Fatal("expected empty root to return ok=false")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if got, ok := CheckCacheUsedBytes(missing); !ok || got != 0 {
		t.Fatalf("missing dir = (%d, %v), want (0, true)", got, ok)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "go-build", "00"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go-build", "00", "a"), make([]byte, 1234), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go-build", "b"), make([]byte, 766), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Symlink(filepath.Join(root, "go-build", "b"), filepath.Join(root, "go-build", "link"))
	}
	if got, ok := CheckCacheUsedBytes(root); !ok || got != 2000 {
		t.Fatalf("CheckCacheUsedBytes(root) = (%d, %v), want (2000, true)", got, ok)
	}
	regularFile := filepath.Join(root, "go-build", "b")
	if _, ok := CheckCacheUsedBytes(regularFile); ok {
		t.Fatal("expected non-dir file path to return ok=false")
	}
}

func TestBuilderCacheUsedBytesAndParsing(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"0B", 0, true},
		{"512B", 512, true},
		{"10kB", 10000, true},
		{"1.5GiB", 1610612736, true},
		{"12.5GB (40%)", 12500000000, true},
		{"256MB", 256000000, true},
		{"", 0, false},
		{"unknown", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseHumanByteSize(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseHumanByteSize(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}

	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	fakeDocker := filepath.Join(dir, "docker")
	dockerScript := `#!/bin/sh
printf 'Images\t2.4GB\nContainers\t12MB\nBuild Cache\t12.5GB\n'
`
	if err := os.WriteFile(fakeDocker, []byte(dockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := BuilderCacheUsedBytes(context.Background(), RuntimeInfo{Name: "docker", Path: fakeDocker})
	if !ok || got != 12500000000 {
		t.Fatalf("BuilderCacheUsedBytes(docker) = (%d, %v), want (12500000000, true)", got, ok)
	}

	fakePodmanNoCache := filepath.Join(dir, "podman")
	podmanScript := `#!/bin/sh
printf 'Images\t1.0GB\nContainers\t0B\n'
`
	if err := os.WriteFile(fakePodmanNoCache, []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := BuilderCacheUsedBytes(context.Background(), RuntimeInfo{Name: "podman", Path: fakePodmanNoCache}); ok {
		t.Fatal("expected ok=false when podman df has no Build Cache row")
	}
	if _, ok := BuilderCacheUsedBytes(context.Background(), RuntimeInfo{Name: AppleContainerRuntimeName, Path: fakeDocker}); ok {
		t.Fatal("expected ok=false for unsupported Apple container runtime")
	}
}

func TestCleanupOrphanedAnonymousVolumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	removedLog := filepath.Join(dir, "vols.txt")
	fakeDocker := filepath.Join(dir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "volume" ] && [ "$2" = "ls" ]; then
  echo "vol-aaa"
  echo "vol-bbb"
  exit 0
fi
if [ "$1" = "volume" ] && [ "$2" = "rm" ]; then
  last=""
  for arg in "$@"; do
    last="$arg"
  done
  echo "$last" >> %q
  exit 0
fi
exit 1
`, removedLog)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	removed := CleanupOrphanedAnonymousVolumes(context.Background(), RuntimeInfo{Name: "docker", Path: fakeDocker})
	if removed != 2 {
		t.Fatalf("CleanupOrphanedAnonymousVolumes(docker) = %d, want 2", removed)
	}
	raw, err := os.ReadFile(removedLog)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	want := []string{"vol-aaa", "vol-bbb"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("removed docker volumes = %v, want %v", got, want)
	}

	// Podman removes only anonymous dangling volumes and preserves named volumes.
	podmanRemovedLog := filepath.Join(dir, "podman-vols.txt")
	fakePodman := filepath.Join(dir, "podman")
	podmanScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "volume" ] && [ "$2" = "ls" ]; then
  printf "true\tanon-vol-1\n"
  printf "false\tnamed-user-db\n"
  printf "true\tanon-vol-2\n"
  exit 0
fi
if [ "$1" = "volume" ] && [ "$2" = "rm" ]; then
  last=""
  for arg in "$@"; do
    last="$arg"
  done
  echo "$last" >> %q
  exit 0
fi
exit 1
`, podmanRemovedLog)
	if err := os.WriteFile(fakePodman, []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := CleanupOrphanedAnonymousVolumes(context.Background(), RuntimeInfo{Name: "podman", Path: fakePodman}); got != 2 {
		t.Fatalf("podman CleanupOrphanedAnonymousVolumes() = %d, want 2", got)
	}
	podmanRaw, err := os.ReadFile(podmanRemovedLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(podmanRaw)); !reflect.DeepEqual(got, []string{"anon-vol-1", "anon-vol-2"}) {
		t.Fatalf("removed podman volumes = %v, want [anon-vol-1 anon-vol-2]", got)
	}

	// Apple container should be a no-op.
	if got := CleanupOrphanedAnonymousVolumes(context.Background(), RuntimeInfo{Name: AppleContainerRuntimeName, Path: fakeDocker}); got != 0 {
		t.Fatalf("apple container CleanupOrphanedAnonymousVolumes() = %d, want 0", got)
	}
}

func TestPruneAgentSandboxImages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	removedLog := filepath.Join(dir, "removed.txt")
	fakeDocker := filepath.Join(dir, "docker")
	perHarnessImages := strings.Join([]string{
		"2026-12-06 12:00:00 -0800 PST\tgitslice-agent-sandbox/claude:fresh",
		"2026-12-06 11:00:00 -0800 PST\tgitslice-agent-sandbox/claude:aaa1",
		"2026-12-06 10:00:00 -0800 PST\tgitslice-agent-sandbox/claude:aaa2",
		"2026-12-06 09:00:00 -0800 PST\tgitslice-agent-sandbox/claude:aaa3",
		"2026-12-06 08:00:00 -0800 PST\tunrelated/image:v1",
	}, "\n") + "\n"
	imgFile := filepath.Join(dir, "images.txt")
	if err := os.WriteFile(imgFile, []byte(perHarnessImages), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "image" ] && [ "$2" = "ls" ]; then
  if [ "$4" = "label=io.gitslice.agent.sandbox=claude" ]; then
    cat %q
  fi
  exit 0
fi
if [ "$1" = "image" ] && [ "$2" = "rm" ]; then
  last=""
  for arg in "$@"; do
    last="$arg"
  done
  echo "$last" >> %q
  exit 0
fi
exit 1
`, imgFile, removedLog)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Name: "docker", Path: fakeDocker}
	removed := PruneAgentSandboxImages(context.Background(), rt, "claude", "gitslice-agent-sandbox/claude:fresh")
	if removed != 2 {
		t.Fatalf("PruneAgentSandboxImages() = %d, want 2", removed)
	}
	raw, err := os.ReadFile(removedLog)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	sort.Strings(got)
	want := []string{
		"gitslice-agent-sandbox/claude:aaa2",
		"gitslice-agent-sandbox/claude:aaa3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("removed agent sandbox images = %v, want %v", got, want)
	}
}

func TestRemoveAllWritableReadOnlyGoModTree(t *testing.T) {
	root := filepath.Join(t.TempDir(), "gs-check-home-gomod")
	modDir := filepath.Join(root, ".cache", "gitslice-deploy", "go-mod", "example.com", "dep@v1.2.3")
	nestedDir := filepath.Join(modDir, "internal")
	lockedDir := filepath.Join(root, "locked-dir")
	for _, d := range []string{nestedDir, lockedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	goModFile := filepath.Join(modDir, "go.mod")
	srcFile := filepath.Join(nestedDir, "dep.go")
	lockedFile := filepath.Join(lockedDir, "secret.txt")
	for _, f := range []string{goModFile, srcFile, lockedFile} {
		if err := os.WriteFile(f, []byte("module example.com/dep\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(nestedDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(modDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(lockedDir, 0o700)
		_ = os.Chmod(modDir, 0o700)
		_ = os.Chmod(nestedDir, 0o700)
	})

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.RemoveAll(root); err == nil {
			t.Fatal("expected plain os.RemoveAll to fail on read-only Go module tree when non-root")
		}
	}

	if err := RemoveAllWritable(root); err != nil {
		t.Fatalf("RemoveAllWritable(%s) failed: %v", root, err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed, Lstat err=%v", root, err)
	}
}

func TestRemoveAllWritableSymlinkSafe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink and chmod semantics test requires unix")
	}

	base := t.TempDir()
	extDir := filepath.Join(base, "external-dir")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extDirFile := filepath.Join(extDir, "inside.txt")
	if err := os.WriteFile(extDirFile, []byte("preserve-dir"), 0o444); err != nil {
		t.Fatal(err)
	}
	extFile := filepath.Join(base, "external.txt")
	if err := os.WriteFile(extFile, []byte("preserve-file"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(extDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(extDir, 0o755)
		_ = os.Chmod(extDirFile, 0o644)
		_ = os.Chmod(extFile, 0o644)
	})

	// 1. Directory containing read-only subdir + symlinks to external file, external dir, and dangling target.
	root := filepath.Join(base, "owned-tree")
	roSub := filepath.Join(root, "ro-sub")
	if err := os.MkdirAll(roSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roSub, "ro.txt"), []byte("owned"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extFile, filepath.Join(roSub, "link-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extDir, filepath.Join(roSub, "link-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "does-not-exist"), filepath.Join(roSub, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSub, 0o555); err != nil {
		t.Fatal(err)
	}

	if err := RemoveAllWritable(root); err != nil {
		t.Fatalf("RemoveAllWritable(root) failed: %v", err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed, err=%v", root, err)
	}

	// 2. Root itself is a symlink to external directory.
	rootLink := filepath.Join(base, "root-symlink")
	if err := os.Symlink(extDir, rootLink); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAllWritable(rootLink); err != nil {
		t.Fatalf("RemoveAllWritable(rootLink) failed: %v", err)
	}
	if _, err := os.Lstat(rootLink); !os.IsNotExist(err) {
		t.Fatalf("expected root symlink removed, err=%v", err)
	}

	// 3. removeFileWritable on a symlink inside a read-only dir must not chmod the external target.
	roLinkParent := filepath.Join(base, "ro-link-parent")
	if err := os.MkdirAll(roLinkParent, 0o755); err != nil {
		t.Fatal(err)
	}
	fileLink := filepath.Join(roLinkParent, "ext-link")
	if err := os.Symlink(extFile, fileLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roLinkParent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roLinkParent, 0o755) })
	if err := removeFileWritable(fileLink); err != nil {
		t.Fatalf("removeFileWritable(fileLink) failed: %v", err)
	}
	if _, err := os.Lstat(fileLink); !os.IsNotExist(err) {
		t.Fatalf("expected fileLink removed, err=%v", err)
	}

	// External targets must be completely untouched (contents and permissions).
	extFileInfo, err := os.Lstat(extFile)
	if err != nil {
		t.Fatalf("external file missing: %v", err)
	}
	if got := extFileInfo.Mode().Perm(); got != 0o444 {
		t.Fatalf("external file mode = %o, want 0444 (symlink target was modified)", got)
	}
	if raw, err := os.ReadFile(extFile); err != nil || string(raw) != "preserve-file" {
		t.Fatalf("external file content = (%q, %v), want preserve-file", string(raw), err)
	}

	extDirInfo, err := os.Lstat(extDir)
	if err != nil {
		t.Fatalf("external dir missing: %v", err)
	}
	if got := extDirInfo.Mode().Perm(); got != 0o555 {
		t.Fatalf("external dir mode = %o, want 0555 (symlink target dir was modified)", got)
	}
	if raw, err := os.ReadFile(extDirFile); err != nil || string(raw) != "preserve-dir" {
		t.Fatalf("external dir file = (%q, %v), want preserve-dir", string(raw), err)
	}
}

package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	cwd    string
	home   string
	env    map[string]string
}

func (a *stubApp) Stdin() io.Reader                       { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                      { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                      { return &a.stderr }
func (a *stubApp) Cwd() string                            { return a.cwd }
func (a *stubApp) HomeDir() string                        { return a.home }
func (a *stubApp) UserConfigPath() string                 { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a *stubApp) Version() string                        { return "test" }
func (a *stubApp) Getenv(key string) string               { return a.env[key] }
func (a *stubApp) ColorEnabled(opts clibase.Options) bool { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error      { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error)  { return workspace.Config{}, nil }
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestParseByteSizeAndLimit(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"1024", 1024},
		{"2K", 2 << 10},
		{"500M", 500 << 20},
		{"10G", 10 << 30},
		{"1GiB", 1 << 30},
		{"2TB", 2 << 40},
	}
	for _, tc := range cases {
		got, err := ParseByteSize(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseByteSize(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
	}
	if _, err := ParseByteSize("-5M"); err == nil {
		t.Fatal("expected error for negative size")
	}
	if _, err := ParseByteSize("nope"); err == nil {
		t.Fatal("expected error for invalid size")
	}

	t.Setenv("GS_CACHE_MAX", "off")
	if got, err := ObjectCacheLimit(); err != nil || got != 0 {
		t.Fatalf("ObjectCacheLimit(off) = (%d, %v), want (0, nil)", got, err)
	}
	t.Setenv("GS_CACHE_MAX", "256M")
	if got, err := ObjectCacheLimit(); err != nil || got != 256<<20 {
		t.Fatalf("ObjectCacheLimit(256M) = (%d, %v), want (%d, nil)", got, err, 256<<20)
	}
}

func TestCachePinsProtectsConflictsCheckpointsAndLazyEntryRefs(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", cacheDir)

	app := &stubApp{home: home, cwd: home}
	c, err := ObjectCache(app)
	if err != nil {
		t.Fatal(err)
	}
	pinnedEntry, err := c.PutBytes([]byte("active-entry-ref-content"))
	if err != nil {
		t.Fatal(err)
	}
	pinnedConflict, err := c.PutBytes([]byte("conflict-side-content"))
	if err != nil {
		t.Fatal(err)
	}
	pinnedCheckpoint, err := c.PutBytes([]byte("checkpoint-content"))
	if err != nil {
		t.Fatal(err)
	}
	evictable, err := c.PutBytes([]byte("unpinned-old-object"))
	if err != nil {
		t.Fatal(err)
	}

	// Age all objects past CacheMinAge.
	oldTime := time.Now().Add(-24 * time.Hour)
	for _, h := range []string{pinnedEntry.ContentHash, pinnedConflict.ContentHash, pinnedCheckpoint.ContentHash, evictable.ContentHash} {
		p, err := c.Path(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Register a workspace conflicts.json pointer.
	wsDir := t.TempDir()
	conflictsPath := filepath.Join(wsDir, ".gs", "conflicts.json")
	if err := os.MkdirAll(filepath.Dir(conflictsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(conflictsPath, workspace.ConflictState{
		Conflicts: []workspace.Conflict{{LocalContentHash: pinnedConflict.ContentHash}},
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	PinConflictContent(app, conflictsPath)

	// 2. Register a lazy workspace with active local/index entryRef and a checkpoint.
	mountsRoot := filepath.Join(home, ".local", "share", "gitslice", "mounts")
	id := "0123456789abcdef"
	stateDir := mountd.StateDir(mountsRoot, id)
	base, err := lazyfs.NewManifest("commit-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := lazyfs.Open(filepath.Join(stateDir, "local"), base, mountd.CacheContent{Cache: c}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Switch(base, map[string]*lazyfs.BaseEntry{
		"/rewound.txt": {Path: "/rewound.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: pinnedEntry.Size, ContentHash: pinnedEntry.ContentHash},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	cpDir := filepath.Join(stateDir, "checkpoints")
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(cpDir, "0001.json"), map[string]any{
		"number": 1,
		"edits":  []map[string]any{{"op": "upsert", "path": "/a.txt", "content_hash": pinnedCheckpoint.ContentHash}},
	}, 0o644); err != nil {
		t.Fatal(err)
	}

	deps := Deps{Home: home}
	var hookCalls atomic.Int32
	t.Cleanup(SetCachePinsHookForTest(func() { hookCalls.Add(1) }))

	// Under MaxBytes: CachePins must not be called.
	if _, _, err := PruneObjectCache(app, deps, 1<<20, false); err != nil {
		t.Fatal(err)
	}
	if got := hookCalls.Load(); got != 0 {
		t.Fatalf("CachePins called %d times under limit, want 0", got)
	}

	// Over MaxBytes: CachePins called once; pinned objects survive, evictable removed.
	if _, _, err := PruneObjectCache(app, deps, 1, false); err != nil {
		t.Fatal(err)
	}
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("CachePins called %d times, want 1", got)
	}
	for _, h := range []string{pinnedEntry.ContentHash, pinnedConflict.ContentHash, pinnedCheckpoint.ContentHash} {
		if !c.Exists(h) {
			t.Fatalf("pinned object %s was evicted", h)
		}
	}
	if c.Exists(evictable.ContentHash) {
		t.Fatal("evictable object should have been pruned")
	}
}

func TestPruneAuxCachesAndRunCommands(t *testing.T) {
	home := t.TempDir()
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	t.Setenv("GS_CLIENT_CACHE_DIR", cacheRoot)
	t.Setenv("GS_CACHE_MAX", "10M")

	checkCacheRoot := filepath.Join(cacheRoot, "check-cache")
	oldTime := time.Now().Add(-24 * time.Hour)

	// 6 tree templates -> oldest 2 pruned.
	for i := 0; i < 6; i++ {
		dir := filepath.Join(cacheRoot, "trees", "v1", "tmpl-"+string(rune('a'+i)))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ready := filepath.Join(dir, "ready.json")
		if err := os.WriteFile(ready, []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := oldTime.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(ready, mt, mt)
	}

	// Read-only stale check-cache directory.
	staleCheck := filepath.Join(checkCacheRoot, "old-job")
	sub := filepath.Join(staleCheck, "pkg", "mod")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "big.bin"), make([]byte, 4096), 0o444); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(sub, 0o555)
	_ = os.Chtimes(staleCheck, oldTime, oldTime)
	t.Cleanup(func() { _ = RemoveAllWritable(staleCheck) })

	app := &stubApp{home: home, cwd: home}
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"status"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache status failed: %v", err)
	}
	var statusOut map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &statusOut); err != nil {
		t.Fatalf("unmarshal status JSON: %v\n%s", err, app.stdout.String())
	}
	if statusOut["trees"].(float64) != 6 || statusOut["check_cache_bytes"].(float64) < 4096 {
		t.Fatalf("unexpected status JSON: %+v", statusOut)
	}

	// Dry-run prune.
	app.stdout.Reset()
	cmd = NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--max", "1K", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune --dry-run failed: %v", err)
	}
	var dryOut map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &dryOut); err != nil {
		t.Fatalf("unmarshal dry prune JSON: %v", err)
	}
	if dryOut["trees_removed"].(float64) != 2 || dryOut["check_cache_removed"].(float64) != 1 || dryOut["dry_run"] != true {
		t.Fatalf("unexpected dry prune JSON: %+v", dryOut)
	}
	if _, err := os.Stat(staleCheck); err != nil {
		t.Fatal("dry run deleted staleCheck")
	}

	// Real prune in text mode.
	app.stdout.Reset()
	opts.Format = "text"
	cmd = NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--max", "1K"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "removed 2 old CoW tree template(s)") ||
		!strings.Contains(app.stdout.String(), "removed 1 check-cache dir(s)") {
		t.Fatalf("unexpected prune text output:\n%s", app.stdout.String())
	}
	if _, err := os.Stat(staleCheck); !os.IsNotExist(err) {
		t.Fatalf("expected staleCheck removed, err=%v", err)
	}
}

func TestMaybePruneObjectCacheDoesNotCreateMissingCache(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "nonexistent-cache")
	t.Setenv("GS_CLIENT_CACHE_DIR", cacheDir)
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}

	MaybePruneObjectCache(app, Deps{})
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Fatalf("MaybePruneObjectCache created cache dir unexpectedly: err=%v", err)
	}
}

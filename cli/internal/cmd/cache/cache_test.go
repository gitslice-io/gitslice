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
		{"1024B", 1024},
		{"2K", 2 << 10},
		{"2KB", 2 << 10},
		{"2KiB", 2 << 10},
		{"500M", 500 << 20},
		{"512MB", 512 << 20},
		{"512MiB", 512 << 20},
		{"10G", 10 << 30},
		{"10GB", 10 << 30},
		{"2GiB", 2 << 30},
		{"1GiB", 1 << 30},
		{"2TB", 2 << 40},
		{"2TiB", 2 << 40},
	}
	for _, tc := range cases {
		got, err := ParseByteSize(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseByteSize(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "-5M", "nope", "NaN", "Inf", "100IB"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Fatalf("ParseByteSize(%q) unexpectedly succeeded", bad)
		}
	}

	t.Setenv("GS_CACHE_MAX", "")
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "")
	if got, err := ObjectCacheLimit(); err != nil || got != DefaultCacheMax {
		t.Fatalf("ObjectCacheLimit(default) = (%d, %v), want (%d, nil)", got, err, DefaultCacheMax)
	}

	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "512MB")
	if got, err := ObjectCacheLimit(); err != nil || got != 512<<20 {
		t.Fatalf("ObjectCacheLimit(GITSLICE_CACHE_MAX_BYTES=512MB) = (%d, %v), want (%d, nil)", got, err, 512<<20)
	}
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "1048576")
	if got, err := ObjectCacheLimit(); err != nil || got != 1048576 {
		t.Fatalf("ObjectCacheLimit(GITSLICE_CACHE_MAX_BYTES=1048576) = (%d, %v), want (1048576, nil)", got, err)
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

func TestParseDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"30m", 30 * time.Minute},
		{"24h", 24 * time.Hour},
		{"1h30m", 90 * time.Minute},
		{"7d", 7 * 24 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
		{"1d12h", 36 * time.Hour},
		{"0.5d", 12 * time.Hour},
	}
	for _, tc := range cases {
		got, err := ParseDuration(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseDuration(%q) = (%v, %v), want (%v, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "0s", "0d", "-1h", "-7d", "abc", "7x"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Fatalf("ParseDuration(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestCacheStatsTextAndJSON(t *testing.T) {
	home := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "gitslice-cache")
	t.Setenv("GS_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CACHE_DIR", cacheDir)
	t.Setenv("GS_CACHE_MAX", "")
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "2GiB")

	app := &stubApp{home: home, cwd: home}

	// Nonexistent cache dir: stats succeeds cleanly with zeros and does not create it.
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"stats"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache stats on missing dir failed: %v", err)
	}
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Fatalf("cache stats created nonexistent cache dir: err=%v", err)
	}
	var emptyStats StatsOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &emptyStats); err != nil {
		t.Fatalf("unmarshal empty stats JSON: %v", err)
	}
	if emptyStats.Path != cacheDir || emptyStats.Objects != 0 || emptyStats.Bytes != 0 || emptyStats.MaxBytes != 2<<30 {
		t.Fatalf("unexpected empty stats: %+v", emptyStats)
	}
	if emptyStats.OldestAccess != nil || emptyStats.NewestAccess != nil {
		t.Fatalf("expected nil access bounds on empty cache, got oldest=%v newest=%v", emptyStats.OldestAccess, emptyStats.NewestAccess)
	}

	// Populate objects with known timestamps, pack files, and .tmp files.
	c, err := ObjectCache(app)
	if err != nil {
		t.Fatal(err)
	}
	baseNow := time.Now().UTC().Truncate(time.Second)
	oldestTime := baseNow.Add(-72 * time.Hour)
	midTime := baseNow.Add(-24 * time.Hour)
	newestTime := baseNow.Add(-1 * time.Hour)

	payloads := []struct {
		data []byte
		at   time.Time
	}{
		{bytes.Repeat([]byte("a"), 1200), oldestTime},
		{bytes.Repeat([]byte("b"), 2400), midTime},
		{bytes.Repeat([]byte("c"), 3600), newestTime},
	}
	for _, p := range payloads {
		obj, err := c.PutBytes(p.data)
		if err != nil {
			t.Fatal(err)
		}
		objPath, err := c.Path(obj.ContentHash)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(objPath, p.at, p.at); err != nil {
			t.Fatal(err)
		}
	}

	// Add pack files under <cacheDir>/packs/trees.
	packDir := filepath.Join(cacheDir, "packs", "trees")
	if err := os.MkdirAll(packDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pack1 := filepath.Join(packDir, "p1.pack")
	pack2 := filepath.Join(packDir, "p2.pack")
	if err := os.WriteFile(pack1, bytes.Repeat([]byte("p"), 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pack2, bytes.Repeat([]byte("q"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(pack1, midTime, midTime)
	_ = os.Chtimes(pack2, midTime, midTime)

	// Add in-progress .tmp files that must NOT be counted as objects or packs.
	if err := os.WriteFile(filepath.Join(cacheDir, "tmp", "object-inflight"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "p3.pack.tmp"), []byte("partial-pack"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify JSON stats output.
	app.stdout.Reset()
	cmd = NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"stats"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache stats --json failed: %v", err)
	}
	var got StatsOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal stats JSON: %v\n%s", err, app.stdout.String())
	}
	if got.Objects != 3 || got.Bytes != 7200 {
		t.Fatalf("objects/bytes = (%d, %d), want (3, 7200)", got.Objects, got.Bytes)
	}
	if got.Packs != 2 || got.PackBytes != 3072 {
		t.Fatalf("packs/pack_bytes = (%d, %d), want (2, 3072)", got.Packs, got.PackBytes)
	}
	if got.TotalBytes != 7200+3072 {
		t.Fatalf("total_bytes = %d, want %d", got.TotalBytes, 7200+3072)
	}
	if got.MaxBytes != 2<<30 {
		t.Fatalf("max_bytes = %d, want %d", got.MaxBytes, 2<<30)
	}
	if got.OldestAccess == nil || !got.OldestAccess.Equal(oldestTime) {
		t.Fatalf("oldest_access = %v, want %v", got.OldestAccess, oldestTime)
	}
	if got.NewestAccess == nil || !got.NewestAccess.Equal(newestTime) {
		t.Fatalf("newest_access = %v, want %v", got.NewestAccess, newestTime)
	}

	// Verify human-readable text stats output.
	app.stdout.Reset()
	opts.Format = "text"
	cmd = NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"stats"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache stats text failed: %v", err)
	}
	textOut := app.stdout.String()
	for _, wantSubstr := range []string{
		"cache: " + cacheDir,
		"objects: 3",
		"packs: 2",
		"oldest access: " + oldestTime.Format(time.RFC3339),
		"newest access: " + newestTime.Format(time.RFC3339),
		"limit: 2.0 GiB (GITSLICE_CACHE_MAX_BYTES)",
	} {
		if !strings.Contains(textOut, wantSubstr) {
			t.Fatalf("stats text output missing %q:\n%s", wantSubstr, textOut)
		}
	}
}

func TestCachePruneLRUOrderingAndEnvMaxBytes(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CACHE_DIR", cacheDir)
	t.Setenv("GS_CACHE_MAX", "")
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "2500")

	app := &stubApp{home: home, cwd: home}
	c, err := ObjectCache(app)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	ages := []time.Duration{4 * time.Hour, 3 * time.Hour, 2 * time.Hour, 1 * time.Hour}
	hashes := make([]string, len(ages))
	for i, age := range ages {
		data := bytes.Repeat([]byte{byte('1' + i)}, 1000)
		obj, err := c.PutBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		hashes[i] = obj.ContentHash
		p, err := c.Path(obj.ContentHash)
		if err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	// Prune using GITSLICE_CACHE_MAX_BYTES env default (no --max-size flag).
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune failed: %v", err)
	}
	var out PruneOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal prune JSON: %v\n%s", err, app.stdout.String())
	}
	if out.MaxBytes != 2500 || out.Removed != 2 || out.RemovedBytes != 2000 || out.RemainingBytes != 2000 || out.RemainingObjects != 2 {
		t.Fatalf("unexpected prune result: %+v", out)
	}
	if len(out.Entries) != 2 || out.Entries[0].ContentHash != hashes[0] || out.Entries[1].ContentHash != hashes[1] {
		t.Fatalf("expected strict LRU eviction [%s, %s], got %+v", hashes[0], hashes[1], out.Entries)
	}
	for _, e := range out.Entries {
		if e.Reason != "max_size" {
			t.Fatalf("expected reason max_size, got %q", e.Reason)
		}
	}
	// Verify oldest 2 gone, newest 2 intact.
	for i := 0; i < 2; i++ {
		if c.Exists(hashes[i]) {
			t.Fatalf("expected old object %d (%s) evicted", i, hashes[i])
		}
	}
	for i := 2; i < 4; i++ {
		if !c.Exists(hashes[i]) {
			t.Fatalf("expected newer object %d (%s) retained", i, hashes[i])
		}
	}
}

func TestCachePruneOlderThanAndCombinedMaxSize(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CACHE_DIR", cacheDir)
	t.Setenv("GS_CACHE_MAX", "")
	// Even with a tiny env cap, --older-than alone must evict strictly by age.
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "500")

	app := &stubApp{home: home, cwd: home}
	c, err := ObjectCache(app)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	ages := []time.Duration{
		10 * 24 * time.Hour, // 10d
		5 * 24 * time.Hour,  // 5d
		2 * 24 * time.Hour,  // 2d
		1 * time.Hour,       // 1h
	}
	hashes := make([]string, len(ages))
	for i, age := range ages {
		obj, err := c.PutBytes(bytes.Repeat([]byte{byte('a' + i)}, 1000))
		if err != nil {
			t.Fatal(err)
		}
		hashes[i] = obj.ContentHash
		p, _ := c.Path(obj.ContentHash)
		mt := now.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	// 1. --older-than 3d alone: evicts 10d and 5d, preserves 2d and 1h.
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--older-than", "3d"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune --older-than 3d failed: %v", err)
	}
	var out PruneOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal older-than JSON: %v", err)
	}
	if out.Removed != 2 || out.RemainingObjects != 2 || out.OlderThan != "3d" {
		t.Fatalf("unexpected older-than result: %+v", out)
	}
	objectExistsOnDisk := func(h string) bool {
		p, err := c.Path(h)
		if err != nil {
			return false
		}
		_, err = os.Stat(p)
		return err == nil
	}
	if objectExistsOnDisk(hashes[0]) || objectExistsOnDisk(hashes[1]) {
		t.Fatal("objects older than 3d should have been evicted")
	}
	if !objectExistsOnDisk(hashes[2]) || !objectExistsOnDisk(hashes[3]) {
		t.Fatal("objects newer than 3d should have been preserved")
	}

	// 2. Combined --older-than 1d --max-size 500: evicts 2d (older_than) AND 1h (max_size).
	app.stdout.Reset()
	cmd = NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--older-than", "1d", "--max-size", "500"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune combined failed: %v", err)
	}
	var combined PruneOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &combined); err != nil {
		t.Fatalf("unmarshal combined JSON: %v", err)
	}
	if combined.Removed != 2 || combined.RemainingObjects != 0 {
		t.Fatalf("unexpected combined result: %+v", combined)
	}
	if len(combined.Entries) != 2 || combined.Entries[0].Reason != "older_than" || combined.Entries[1].Reason != "max_size" {
		t.Fatalf("unexpected combined eviction reasons: %+v", combined.Entries)
	}

	// 3. Conflicting --max and --max-size fails cleanly.
	cmd = NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--max", "1G", "--max-size", "2G"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected error for conflicting --max and --max-size")
	}
}

func TestCachePruneDryRunLeavesDiskUntouchedAndLogsClearly(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CACHE_DIR", cacheDir)
	t.Setenv("GS_CACHE_MAX", "")
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "")

	app := &stubApp{home: home, cwd: home}
	c, err := ObjectCache(app)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	var paths []string
	for i := 0; i < 3; i++ {
		obj, err := c.PutBytes(bytes.Repeat([]byte{byte('x' + i)}, 1000))
		if err != nil {
			t.Fatal(err)
		}
		p, _ := c.Path(obj.ContentHash)
		mt := now.Add(-time.Duration(3-i) * time.Hour)
		_ = os.Chtimes(p, mt, mt)
		paths = append(paths, p)
	}
	// Old temp file in tmp/ must also stay untouched on --dry-run.
	oldTmp := filepath.Join(cacheDir, "tmp", "object-stale")
	if err := os.WriteFile(oldTmp, []byte("in-flight"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-48 * time.Hour)
	_ = os.Chtimes(oldTmp, oldTime, oldTime)

	// Text dry-run.
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--max-size", "1500", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune --dry-run text failed: %v", err)
	}
	text := app.stdout.String()
	if !strings.Contains(text, "would remove 2 objects") || !strings.Contains(text, "CoW/hardlink-safe unlink") {
		t.Fatalf("dry-run text output missing clear summary:\n%s", text)
	}

	// JSON dry-run.
	app.stdout.Reset()
	opts.Format = "json"
	cmd = NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--max-size", "1500", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune --dry-run json failed: %v", err)
	}
	var dryOut PruneOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &dryOut); err != nil {
		t.Fatalf("unmarshal dry-run JSON: %v", err)
	}
	if !dryOut.DryRun || dryOut.Removed != 2 || len(dryOut.Entries) != 2 {
		t.Fatalf("unexpected dry-run JSON: %+v", dryOut)
	}

	// Nothing on disk was deleted.
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("dry-run removed cached object %s: %v", p, err)
		}
	}
	if _, err := os.Stat(oldTmp); err != nil {
		t.Fatalf("dry-run removed temp file %s: %v", oldTmp, err)
	}
}

func TestCachePrunePreservesTmpFilesAndActiveWorkspaceCoWAndHardlinks(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CACHE_DIR", cacheDir)
	t.Setenv("GS_CACHE_MAX", "")
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "")

	app := &stubApp{home: home, cwd: home}
	c, err := ObjectCache(app)
	if err != nil {
		t.Fatal(err)
	}

	cowPayload := bytes.Repeat([]byte("cow-workspace-file-content\n"), 128)
	hardlinkPayload := bytes.Repeat([]byte("hardlink-workspace-file-content\n"), 128)
	cowObj, err := c.PutBytes(cowPayload)
	if err != nil {
		t.Fatal(err)
	}
	hardlinkObj, err := c.PutBytes(hardlinkPayload)
	if err != nil {
		t.Fatal(err)
	}
	cowCachePath, err := c.Path(cowObj.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	hardlinkCachePath, err := c.Path(hardlinkObj.ContentHash)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Materialize a workspace file using workspace.ConfinedWriter (APFS/FICLONE CoW or copy fallback).
	wsDir := t.TempDir()
	writer, err := workspace.NewConfinedWriter(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	wsCoWPath, _, _, err := writer.CloneFromFile("src/cow.txt", 0o644, cowCachePath)
	if err != nil {
		t.Fatalf("CloneFromFile failed: %v", err)
	}

	// 2. Materialize a hardlinked workspace file pointing to the exact cache inode.
	wsHardlinkPath := filepath.Join(wsDir, "hardlinked.txt")
	if err := os.Link(hardlinkCachePath, wsHardlinkPath); err != nil {
		t.Fatalf("os.Link failed: %v", err)
	}

	// 3. Create in-progress temporary files in tmp/ and inside object shard dirs.
	tmpFiles := []string{
		filepath.Join(cacheDir, "tmp", "object-inflight-123"),
		filepath.Join(filepath.Dir(cowCachePath), "inprogress.tmp"),
		filepath.Join(filepath.Dir(hardlinkCachePath), ".tmp-writing"),
		filepath.Join(cacheDir, "objects", "upload.partial"),
	}
	for _, tf := range tmpFiles {
		if err := os.WriteFile(tf, []byte("do-not-delete:"+filepath.Base(tf)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Prune aggressively down to 1 byte so both cached objects are unlinked.
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--max-size", "1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune failed: %v", err)
	}
	var out PruneOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal prune JSON: %v", err)
	}
	if out.Removed != 2 {
		t.Fatalf("expected 2 objects evicted, got %+v", out)
	}
	if out.SkippedTemp < int64(len(tmpFiles)) {
		t.Fatalf("skipped_temp = %d, want >= %d", out.SkippedTemp, len(tmpFiles))
	}

	// Cached entries are gone.
	if c.Exists(cowObj.ContentHash) || c.Exists(hardlinkObj.ContentHash) {
		t.Fatal("expected both cached objects to be unlinked from cache")
	}

	// Every .tmp / .partial file is completely preserved.
	for _, tf := range tmpFiles {
		got, err := os.ReadFile(tf)
		if err != nil {
			t.Fatalf("temp file %s was removed or unreadable: %v", tf, err)
		}
		if want := "do-not-delete:" + filepath.Base(tf); string(got) != want {
			t.Fatalf("temp file %s content = %q, want %q", tf, string(got), want)
		}
	}

	// Both active workspace files (CoW clone AND hardlink) remain 100% intact.
	gotCoW, err := os.ReadFile(wsCoWPath)
	if err != nil {
		t.Fatalf("workspace CoW file unreadable after cache prune: %v", err)
	}
	if !bytes.Equal(gotCoW, cowPayload) {
		t.Fatal("workspace CoW file content corrupted after cache prune")
	}

	gotHardlink, err := os.ReadFile(wsHardlinkPath)
	if err != nil {
		t.Fatalf("workspace hardlinked file unreadable after cache prune: %v", err)
	}
	if !bytes.Equal(gotHardlink, hardlinkPayload) {
		t.Fatal("workspace hardlinked file content corrupted after cache prune")
	}
}

func TestCachePrunePreservesPinnedObjects(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CLIENT_CACHE_DIR", "")
	t.Setenv("GITSLICE_CACHE_DIR", cacheDir)
	t.Setenv("GS_CACHE_MAX", "")
	t.Setenv("GITSLICE_CACHE_MAX_BYTES", "")

	app := &stubApp{home: home, cwd: home}
	c, err := ObjectCache(app)
	if err != nil {
		t.Fatal(err)
	}
	pinnedObj, err := c.PutBytes([]byte("pinned-conflict-content"))
	if err != nil {
		t.Fatal(err)
	}
	evictObj, err := c.PutBytes([]byte("unpinned-old-content"))
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	for _, h := range []string{pinnedObj.ContentHash, evictObj.ContentHash} {
		p, _ := c.Path(h)
		_ = os.Chtimes(p, oldTime, oldTime)
	}

	wsDir := t.TempDir()
	conflictsPath := filepath.Join(wsDir, ".gs", "conflicts.json")
	if err := os.MkdirAll(filepath.Dir(conflictsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(conflictsPath, workspace.ConflictState{
		Conflicts: []workspace.Conflict{{LocalContentHash: pinnedObj.ContentHash}},
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	PinConflictContent(app, conflictsPath)

	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{Home: home})
	cmd.SetArgs([]string{"prune", "--older-than", "24h", "--max-size", "1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cache prune failed: %v", err)
	}
	var out PruneOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal prune JSON: %v", err)
	}
	if out.Removed != 1 || out.Pinned != 1 || out.RemainingObjects != 1 {
		t.Fatalf("unexpected pinned prune output: %+v", out)
	}
	if !c.Exists(pinnedObj.ContentHash) {
		t.Fatal("pinned object was unexpectedly evicted")
	}
	if c.Exists(evictObj.ContentHash) {
		t.Fatal("unpinned object should have been evicted")
	}
}

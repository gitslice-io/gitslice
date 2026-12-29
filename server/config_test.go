package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore/cache"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

// baseValidConfig returns a Config that passes Validate() so individual tests can
// mutate just the fields they care about.
func baseValidConfig() Config {
	return Config{
		Network: NetworkConfig{
			GRPCAddr: "127.0.0.1:50051",
		},
		Storage: StorageConfig{
			DatabaseURL:     "postgres://localhost/db",
			ObjectStoreType: "r2",
		},
	}
}

func TestValidateRequireR2(t *testing.T) {
	tests := []struct {
		name        string
		requireR2   bool
		storeType   string
		storeRoot   string
		wantErr     bool
		errContains string
	}{
		{name: "require r2 with r2 store", requireR2: true, storeType: "r2", wantErr: false},
		{name: "require r2 with s3 store", requireR2: true, storeType: "s3", wantErr: false},
		{name: "require r2 with filesystem store", requireR2: true, storeType: "filesystem", storeRoot: "/tmp/x", wantErr: true, errContains: "GITSLICE_REQUIRE_R2"},
		{name: "require r2 with empty store type", requireR2: true, storeType: "", wantErr: true, errContains: "GITSLICE_REQUIRE_R2"},
		{name: "invalid store type", requireR2: false, storeType: "bogus", wantErr: true, errContains: "OBJECT_STORE_TYPE"},
		{name: "no require, filesystem needs root", requireR2: false, storeType: "filesystem", storeRoot: "", wantErr: true, errContains: "GITSLICE_OBJECT_STORE_ROOT"},
		{name: "no require, filesystem with root", requireR2: false, storeType: "filesystem", storeRoot: "/tmp/x", wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.Storage.RequireR2 = tt.requireR2
			cfg.Storage.ObjectStoreType = tt.storeType
			cfg.Storage.ObjectStoreRoot = tt.storeRoot
			err := cfg.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Validate() = nil, want error")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("Validate() error = %q, want it to contain %q", err.Error(), tt.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestConfigFromEnvReadsRequireR2(t *testing.T) {
	t.Setenv("GITSLICE_REQUIRE_R2", "1")
	if !ConfigFromEnv().Storage.RequireR2 {
		t.Fatal("ConfigFromEnv() Storage.RequireR2 = false, want true when GITSLICE_REQUIRE_R2=1")
	}
	t.Setenv("GITSLICE_REQUIRE_R2", "0")
	t.Setenv("GITSLICE_REQUIRE_DURABLE_STORE", "0")
	if ConfigFromEnv().Storage.RequireR2 {
		t.Fatal("ConfigFromEnv() Storage.RequireR2 = true, want false when GITSLICE_REQUIRE_R2=0 and GITSLICE_REQUIRE_DURABLE_STORE=0")
	}
	t.Setenv("GITSLICE_REQUIRE_DURABLE_STORE", "1")
	if !ConfigFromEnv().Storage.RequireR2 {
		t.Fatal("ConfigFromEnv() Storage.RequireR2 = false, want true when GITSLICE_REQUIRE_DURABLE_STORE=1")
	}
}

func TestValidateRequireMetricsToken(t *testing.T) {
	tests := []struct {
		name         string
		requireToken bool
		token        string
		wantErr      bool
	}{
		{name: "required with token", requireToken: true, token: "metrics-token"},
		{name: "required without token", requireToken: true, wantErr: true},
		{name: "optional without token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.Integrations.RequireMetricsToken = tt.requireToken
			cfg.Integrations.MetricsToken = tt.token
			err := cfg.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatal("Validate() = nil, want error")
				}
				if !strings.Contains(err.Error(), "GITSLICE_REQUIRE_METRICS_TOKEN") {
					t.Fatalf("Validate() error = %q, want it to contain %q", err.Error(), "GITSLICE_REQUIRE_METRICS_TOKEN")
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestValidateRequireStrictCORS(t *testing.T) {
	tests := []struct {
		name          string
		requireStrict bool
		allowedOrigin string
		wantErr       bool
	}{
		{name: "strict with wildcard", requireStrict: true, allowedOrigin: "*", wantErr: true},
		{name: "strict with explicit origin", requireStrict: true, allowedOrigin: "https://app.example.com"},
		{name: "strict with wildcard in list", requireStrict: true, allowedOrigin: "https://a.com,*", wantErr: true},
		{name: "non-strict with wildcard", allowedOrigin: "*"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.Network.RequireStrictCORS = tt.requireStrict
			cfg.Network.HTTPAllowedOrigin = tt.allowedOrigin
			err := cfg.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatal("Validate() = nil, want error")
				}
				if !strings.Contains(err.Error(), "GITSLICE_REQUIRE_STRICT_CORS") {
					t.Fatalf("Validate() error = %q, want it to contain %q", err.Error(), "GITSLICE_REQUIRE_STRICT_CORS")
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestConfigFromEnvReadsProductionHardeningConfig(t *testing.T) {
	t.Setenv("GITSLICE_REQUIRE_METRICS_TOKEN", "1")
	t.Setenv("GITSLICE_REQUIRE_STRICT_CORS", "1")
	cfg := ConfigFromEnv()
	if !cfg.Integrations.RequireMetricsToken {
		t.Fatal("ConfigFromEnv() Integrations.RequireMetricsToken = false, want true")
	}
	if !cfg.Network.RequireStrictCORS {
		t.Fatal("ConfigFromEnv() Network.RequireStrictCORS = false, want true")
	}

	t.Setenv("GITSLICE_REQUIRE_METRICS_TOKEN", "0")
	t.Setenv("GITSLICE_REQUIRE_STRICT_CORS", "0")
	cfg = ConfigFromEnv()
	if cfg.Integrations.RequireMetricsToken {
		t.Fatal("ConfigFromEnv() Integrations.RequireMetricsToken = true, want false when GITSLICE_REQUIRE_METRICS_TOKEN=0")
	}
	if cfg.Network.RequireStrictCORS {
		t.Fatal("ConfigFromEnv() Network.RequireStrictCORS = true, want false when GITSLICE_REQUIRE_STRICT_CORS=0")
	}
}

func TestValidateRequireSecretsKey(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	tests := []struct {
		name        string
		requireKey  bool
		key         string
		wantErr     bool
		errContains string
	}{
		{name: "required with valid key", requireKey: true, key: validKey},
		{name: "required without key", requireKey: true, wantErr: true, errContains: "GITSLICE_REQUIRE_SECRETS_KEY"},
		{name: "required with invalid key", requireKey: true, key: "invalid!", wantErr: true, errContains: "GITSLICE_SECRETS_KEY"},
		{name: "optional without key"},
		{name: "optional with valid key", key: validKey},
		{name: "optional with invalid key", key: "invalid!", wantErr: true, errContains: "GITSLICE_SECRETS_KEY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.Storage.RequireSecretsKey = tt.requireKey
			cfg.Storage.SecretsKey = tt.key
			err := cfg.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatal("Validate() = nil, want error")
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("Validate() error = %q, want it to contain %q", err.Error(), tt.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestConfigFromEnvReadsSecretsKeyConfig(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	t.Setenv("GITSLICE_SECRETS_KEY", key)
	t.Setenv("GITSLICE_REQUIRE_SECRETS_KEY", "1")
	cfg := ConfigFromEnv()
	if cfg.Storage.SecretsKey != key {
		t.Fatalf("ConfigFromEnv() Storage.SecretsKey = %q, want configured key", cfg.Storage.SecretsKey)
	}
	if !cfg.Storage.RequireSecretsKey {
		t.Fatal("ConfigFromEnv() Storage.RequireSecretsKey = false, want true")
	}

	t.Setenv("GITSLICE_REQUIRE_SECRETS_KEY", "0")
	if ConfigFromEnv().Storage.RequireSecretsKey {
		t.Fatal("ConfigFromEnv() Storage.RequireSecretsKey = true, want false when GITSLICE_REQUIRE_SECRETS_KEY=0")
	}
}

func TestTrustedProxyCIDRsConfigAndValidation(t *testing.T) {
	t.Setenv("GITSLICE_TRUSTED_PROXIES", " 10.0.0.0/8 , 198.51.100.10 , 2001:db8::/32 ")
	cfg := ConfigFromEnv()
	if len(cfg.RateLimit.TrustedProxyCIDRs) != 3 {
		t.Fatalf("RateLimit.TrustedProxyCIDRs = %#v, want 3 entries", cfg.RateLimit.TrustedProxyCIDRs)
	}

	validCfg := baseValidConfig()
	validCfg.RateLimit.TrustedProxyCIDRs = cfg.RateLimit.TrustedProxyCIDRs
	if err := validCfg.Validate(); err != nil {
		t.Fatalf("Validate() with valid TrustedProxyCIDRs = %v, want nil", err)
	}

	for _, bad := range []string{"not-a-cidr", "10.0.0.0/99"} {
		badCfg := baseValidConfig()
		badCfg.RateLimit.TrustedProxyCIDRs = []string{bad}
		err := badCfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "GITSLICE_TRUSTED_PROXIES") {
			t.Fatalf("Validate(%q) error = %v, want GITSLICE_TRUSTED_PROXIES error", bad, err)
		}
	}
}

func TestConfigApplyDefaultsAndCIRunnerDaemonsSplitList(t *testing.T) {
	var cfg Config
	cfg.ApplyDefaults()
	if cfg.Workers.PublishBatchSize != 128 || cfg.Workers.PublishInterval != defaultPublishInterval || cfg.Workers.PublishBackoffMax != defaultPublishMaxInterval {
		t.Fatalf("publish defaults = %+v", cfg.Workers)
	}
	if cfg.Workers.IndexBatchSize != 128 || cfg.Workers.IndexInterval != defaultPublishInterval || cfg.Workers.IndexBackoffMax != 60*time.Second {
		t.Fatalf("index defaults = %+v", cfg.Workers)
	}

	t.Setenv("GITSLICE_CI_RUNNER_DAEMONS", " runner-a ; runner-b, runner-c \t runner-d ")
	got := ConfigFromEnv().Integrations.CIRunnerDaemons
	want := []string{"runner-a", "runner-b", "runner-c", "runner-d"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CIRunnerDaemons = %#v, want %#v", got, want)
	}
}

func TestReadDatabaseConfigFromEnvAndValidate(t *testing.T) {
	t.Setenv("GITSLICE_READ_DATABASE_URL", "")
	t.Setenv("GITSLICE_READ_DB_MAX_OPEN_CONNS", "")
	emptyCfg := ConfigFromEnv()
	if emptyCfg.Storage.ReadDatabaseURL != "" {
		t.Fatalf("ReadDatabaseURL = %q, want empty", emptyCfg.Storage.ReadDatabaseURL)
	}
	if emptyCfg.Storage.ReadMaxOpenConns != 0 {
		t.Fatalf("ReadMaxOpenConns = %d, want 0", emptyCfg.Storage.ReadMaxOpenConns)
	}

	t.Setenv("GITSLICE_READ_DATABASE_URL", " postgres://replica.example/db ")
	t.Setenv("GITSLICE_READ_DB_MAX_OPEN_CONNS", "24")
	envCfg := ConfigFromEnv()
	if envCfg.Storage.ReadDatabaseURL != "postgres://replica.example/db" {
		t.Fatalf("ReadDatabaseURL = %q, want trimmed url", envCfg.Storage.ReadDatabaseURL)
	}
	if envCfg.Storage.ReadMaxOpenConns != 24 {
		t.Fatalf("ReadMaxOpenConns = %d, want 24", envCfg.Storage.ReadMaxOpenConns)
	}

	valid := baseValidConfig()
	valid.Storage.ReadDatabaseURL = "postgres://replica.example/db"
	valid.Storage.ReadMaxOpenConns = 16
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate() with valid ReadDatabaseURL = %v, want nil", err)
	}

	negConns := baseValidConfig()
	negConns.Storage.ReadMaxOpenConns = -1
	if err := negConns.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_READ_DB_MAX_OPEN_CONNS") {
		t.Fatalf("Validate() negative ReadMaxOpenConns = %v, want error", err)
	}

	mismatch := baseValidConfig()
	mismatch.Storage.DatabaseURL = "postgres://primary.example/db"
	mismatch.Storage.ReadDatabaseURL = "mysql://user:pass@replica.example/db"
	if err := mismatch.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_READ_DATABASE_URL") {
		t.Fatalf("Validate() mismatched ReadDatabaseURL driver = %v, want error", err)
	}
}

func TestTreeV2AndPackedLocCacheConfigFromEnvAndValidate(t *testing.T) {
	t.Setenv("GITSLICE_TREE_FORMAT", "v2")
	t.Setenv("GITSLICE_TREE_MAX_FLAT_ENTRIES", "2048")
	t.Setenv("GITSLICE_PACKED_LOC_CACHE_SIZE", "1048576")

	envCfg := ConfigFromEnv()
	if envCfg.Storage.TreeFormat != "v2" {
		t.Fatalf("TreeFormat = %q, want v2", envCfg.Storage.TreeFormat)
	}
	if envCfg.Storage.TreeMaxFlatEntries != 2048 {
		t.Fatalf("TreeMaxFlatEntries = %d, want 2048", envCfg.Storage.TreeMaxFlatEntries)
	}
	if envCfg.Storage.PackedLocCacheSize != 1048576 {
		t.Fatalf("PackedLocCacheSize = %d, want 1048576", envCfg.Storage.PackedLocCacheSize)
	}

	valid := baseValidConfig()
	valid.Storage.TreeFormat = "auto"
	valid.Storage.TreeMaxFlatEntries = 1024
	valid.Storage.PackedLocCacheSize = 524288
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate() valid tree v2 / packed config = %v, want nil", err)
	}

	badFmt := baseValidConfig()
	badFmt.Storage.TreeFormat = "v3"
	if err := badFmt.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_TREE_FORMAT") {
		t.Fatalf("Validate() invalid TreeFormat = %v, want error", err)
	}

	negFlat := baseValidConfig()
	negFlat.Storage.TreeMaxFlatEntries = -1
	if err := negFlat.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_TREE_MAX_FLAT_ENTRIES") {
		t.Fatalf("Validate() negative TreeMaxFlatEntries = %v, want error", err)
	}

	negCache := baseValidConfig()
	negCache.Storage.PackedLocCacheSize = -1
	if err := negCache.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_PACKED_LOC_CACHE_SIZE") {
		t.Fatalf("Validate() negative PackedLocCacheSize = %v, want error", err)
	}
}

func TestSearchShardGCConfigFromEnvAndDefaults(t *testing.T) {
	// Default-on with 6h interval, 24h grace period, and dry_run=false.
	t.Setenv("GITSLICE_SEARCH_GC_ENABLED", "")
	t.Setenv("GITSLICE_SEARCH_GC_DRY_RUN", "")
	t.Setenv("GITSLICE_SEARCH_GC_INTERVAL", "")
	t.Setenv("GITSLICE_SEARCH_GC_GRACE_PERIOD", "")

	defCfg := ConfigFromEnv()
	if !defCfg.Workers.SearchGCEnabled {
		t.Fatalf("default SearchGCEnabled = false, want true")
	}
	if defCfg.Workers.SearchGCDryRun {
		t.Fatalf("default SearchGCDryRun = true, want false")
	}
	if defCfg.Workers.SearchGCInterval != 6*time.Hour {
		t.Fatalf("default SearchGCInterval = %v, want 6h", defCfg.Workers.SearchGCInterval)
	}
	if defCfg.Workers.SearchGCGracePeriod != 24*time.Hour {
		t.Fatalf("default SearchGCGracePeriod = %v, want 24h", defCfg.Workers.SearchGCGracePeriod)
	}

	// Opt-out via =0 and =false.
	for _, offVal := range []string{"0", "false"} {
		t.Setenv("GITSLICE_SEARCH_GC_ENABLED", offVal)
		if cfg := ConfigFromEnv(); cfg.Workers.SearchGCEnabled {
			t.Fatalf("SearchGCEnabled = true for GITSLICE_SEARCH_GC_ENABLED=%s, want false", offVal)
		}
	}

	// Explicit overrides.
	t.Setenv("GITSLICE_SEARCH_GC_ENABLED", "1")
	t.Setenv("GITSLICE_SEARCH_GC_DRY_RUN", "1")
	t.Setenv("GITSLICE_SEARCH_GC_INTERVAL", "30m")
	t.Setenv("GITSLICE_SEARCH_GC_GRACE_PERIOD", "12h")
	overCfg := ConfigFromEnv()
	if !overCfg.Workers.SearchGCEnabled || !overCfg.Workers.SearchGCDryRun {
		t.Fatalf("unexpected SearchGC booleans: %+v", overCfg.Workers)
	}
	if overCfg.Workers.SearchGCInterval != 30*time.Minute {
		t.Fatalf("SearchGCInterval = %v, want 30m", overCfg.Workers.SearchGCInterval)
	}
	if overCfg.Workers.SearchGCGracePeriod != 12*time.Hour {
		t.Fatalf("SearchGCGracePeriod = %v, want 12h", overCfg.Workers.SearchGCGracePeriod)
	}

	// Invalid / non-positive durations fall back to safe defaults.
	t.Setenv("GITSLICE_SEARCH_GC_INTERVAL", "0")
	t.Setenv("GITSLICE_SEARCH_GC_GRACE_PERIOD", "-5m")
	fallbackCfg := ConfigFromEnv()
	if fallbackCfg.Workers.SearchGCInterval != 6*time.Hour {
		t.Fatalf("invalid SearchGCInterval = %v, want 6h fallback", fallbackCfg.Workers.SearchGCInterval)
	}
	if fallbackCfg.Workers.SearchGCGracePeriod != 24*time.Hour {
		t.Fatalf("invalid SearchGCGracePeriod = %v, want 24h fallback", fallbackCfg.Workers.SearchGCGracePeriod)
	}

	// ApplyDefaults populates zero durations.
	var zeroCfg Config
	zeroCfg.ApplyDefaults()
	if zeroCfg.Workers.SearchGCInterval != 6*time.Hour || zeroCfg.Workers.SearchGCGracePeriod != 24*time.Hour {
		t.Fatalf("ApplyDefaults SearchGC durations = (%v, %v), want (6h, 24h)",
			zeroCfg.Workers.SearchGCInterval, zeroCfg.Workers.SearchGCGracePeriod)
	}
}

func TestRunSearchShardGCWorkerLeaseGateAndCacheBypass(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	uncached := packed.New(mem.Objects, &stubPackedIndex{})
	cached := cache.New(uncached, 1<<20, 64<<10)

	oldTime := time.Now().UTC().Add(-48 * time.Hour)
	putJSON := func(key string, v any, modTime time.Time) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%s): %v", key, err)
		}
		if err := mem.Objects.Put(ctx, key, bytes.NewReader(raw)); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
		mem.SetObjectModTime(key, modTime)
	}
	putBytes := func(key string, data []byte, modTime time.Time) {
		t.Helper()
		if err := mem.Objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
		mem.SetObjectModTime(key, modTime)
	}

	liveShardID := "sha256:aaaa1111live"
	staleShardID := "sha256:bbbb2222stale"
	liveManifestID := "sha256:cccc3333live"
	staleManifestID := "sha256:dddd4444stale"

	putBytes(searchshard.ShardTOCKey(liveShardID), []byte("live-toc"), oldTime)
	putBytes(searchshard.ShardDataKey(liveShardID), []byte("live-gidx"), oldTime)
	putBytes(searchshard.ShardTOCKey(staleShardID), []byte("stale-toc"), oldTime)
	putBytes(searchshard.ShardDataKey(staleShardID), []byte("stale-gidx"), oldTime)
	putJSON(searchshard.ManifestKey(liveManifestID), searchshard.Manifest{
		FormatVersion: searchshard.FormatVersion,
		TotalFiles:    1,
		Shards:        []searchshard.ShardMeta{{ShardID: liveShardID, DocCount: 1}},
	}, oldTime)
	putJSON(searchshard.ManifestKey(staleManifestID), searchshard.Manifest{
		FormatVersion: searchshard.FormatVersion,
		TotalFiles:    1,
		Shards:        []searchshard.ShardMeta{{ShardID: staleShardID, DocCount: 1}},
	}, oldTime)
	putJSON(searchshard.LatestHeadKey, searchshard.CommitManifestPointer{
		FormatVersion: searchshard.FormatVersion,
		CommitID:      "sha256:eeee5555live",
		ManifestID:    liveManifestID,
		UpdatedAt:     oldTime,
	}, oldTime)

	// 1. Disabled worker exits immediately without deleting anything.
	disabledApp := &App{
		cfg:    Config{Workers: WorkersConfig{SearchGCEnabled: false, SearchGCInterval: 10 * time.Millisecond}},
		nodeID: "node-disabled",
		infra: &infra{
			db:             stubGCBackend{coord: mem.Coordinator},
			rawObjectStore: mem.Objects,
			objectStore:    cached,
		},
	}
	disabledDone := make(chan struct{})
	go func() {
		defer close(disabledDone)
		disabledApp.runSearchShardGC(context.Background())
	}()
	select {
	case <-disabledDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("disabled runSearchShardGC did not exit immediately")
	}

	// 2. Non-listing object store (no rawObjectStore) exits cleanly without hanging.
	noListApp := &App{
		cfg:    Config{Workers: WorkersConfig{SearchGCEnabled: true, SearchGCInterval: 10 * time.Millisecond}},
		nodeID: "node-nolist",
		infra: &infra{
			db:          stubGCBackend{coord: mem.Coordinator},
			objectStore: cached,
		},
	}
	noListDone := make(chan struct{})
	go func() {
		defer close(noListDone)
		noListApp.runSearchShardGC(context.Background())
	}()
	select {
	case <-noListDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("runSearchShardGC on non-listing store did not exit immediately")
	}

	// 3. Enabled worker respects idle gate and lease "run_search_shard_gc", then sweeps once awake & lease free.
	gate := activity.NewIdle(time.Hour)
	held, err := mem.Coordinator.TryAcquireLease(ctx, searchshard.GCLeaseName, "other-replica", time.Minute)
	if err != nil || !held {
		t.Fatalf("TryAcquireLease(%s): held=%v err=%v", searchshard.GCLeaseName, held, err)
	}

	app := &App{
		cfg: Config{Workers: WorkersConfig{
			SearchGCEnabled:     true,
			SearchGCDryRun:      false,
			SearchGCInterval:    15 * time.Millisecond,
			SearchGCGracePeriod: 24 * time.Hour,
		}},
		nodeID: "node-gc",
		gate:   gate,
		infra: &infra{
			db:                  stubGCBackend{coord: mem.Coordinator},
			rawObjectStore:      mem.Objects,
			uncachedObjectStore: uncached,
			objectStore:         cached,
		},
	}

	runCtx, cancel := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		app.runSearchShardGC(runCtx)
	}()

	// While idle (and lease held), stale objects must remain untouched.
	time.Sleep(50 * time.Millisecond)
	if _, err := mem.Objects.Get(ctx, searchshard.ShardTOCKey(staleShardID), 0, 0); err != nil {
		cancel()
		<-workerDone
		t.Fatalf("expected stale shard preserved while gate idle & lease held, err=%v", err)
	}

	// Wake activity gate while lease is STILL held -> still must not sweep.
	endReq := gate.Begin()
	time.Sleep(50 * time.Millisecond)
	if _, err := mem.Objects.Get(ctx, searchshard.ShardTOCKey(staleShardID), 0, 0); err != nil {
		endReq()
		cancel()
		<-workerDone
		t.Fatalf("expected stale shard preserved while lease held by other-replica, err=%v", err)
	}

	// Release lease -> worker acquires "run_search_shard_gc" and reclaims stale objects.
	if err := mem.Coordinator.ReleaseLease(ctx, searchshard.GCLeaseName, "other-replica"); err != nil {
		endReq()
		cancel()
		<-workerDone
		t.Fatalf("ReleaseLease: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, err1 := mem.Objects.Get(ctx, searchshard.ShardTOCKey(staleShardID), 0, 0)
		_, err2 := mem.Objects.Get(ctx, searchshard.ManifestKey(staleManifestID), 0, 0)
		if errors.Is(err1, storage.ErrNotFound) && errors.Is(err2, storage.ErrNotFound) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := mem.Objects.Get(ctx, searchshard.ShardTOCKey(staleShardID), 0, 0); !errors.Is(err, storage.ErrNotFound) {
		endReq()
		cancel()
		<-workerDone
		t.Fatalf("expected stale shard TOC reclaimed after lease release, err=%v", err)
	}
	if _, err := mem.Objects.Get(ctx, searchshard.ShardDataKey(staleShardID), 0, 0); !errors.Is(err, storage.ErrNotFound) {
		endReq()
		cancel()
		<-workerDone
		t.Fatalf("expected stale shard data reclaimed after lease release, err=%v", err)
	}
	if _, err := mem.Objects.Get(ctx, searchshard.ManifestKey(staleManifestID), 0, 0); !errors.Is(err, storage.ErrNotFound) {
		endReq()
		cancel()
		<-workerDone
		t.Fatalf("expected stale manifest reclaimed after lease release, err=%v", err)
	}
	for _, keep := range []string{
		searchshard.LatestHeadKey,
		searchshard.ManifestKey(liveManifestID),
		searchshard.ShardTOCKey(liveShardID),
		searchshard.ShardDataKey(liveShardID),
	} {
		if _, err := mem.Objects.Get(ctx, keep, 0, 0); err != nil {
			endReq()
			cancel()
			<-workerDone
			t.Fatalf("expected live key %s preserved, err=%v", keep, err)
		}
	}

	// Update latest.json directly in rawObjectStore to a brand-new manifest (bypassing cache.Store);
	// stage new shard/manifest with fresh timestamps first so concurrent GC ticks cannot sweep them
	// before latest.json is updated, then backdate them past grace to verify reachability protection.
	newShardID := "sha256:ffff6666next"
	newManifestID := "sha256:77778888next"
	nowTime := time.Now().UTC()
	putBytes(searchshard.ShardTOCKey(newShardID), []byte("next-toc"), nowTime)
	putBytes(searchshard.ShardDataKey(newShardID), []byte("next-gidx"), nowTime)
	putJSON(searchshard.ManifestKey(newManifestID), searchshard.Manifest{
		FormatVersion: searchshard.FormatVersion,
		TotalFiles:    1,
		Shards:        []searchshard.ShardMeta{{ShardID: newShardID, DocCount: 1}},
	}, nowTime)
	putJSON(searchshard.LatestHeadKey, searchshard.CommitManifestPointer{
		FormatVersion: searchshard.FormatVersion,
		CommitID:      "sha256:99990000next",
		ManifestID:    newManifestID,
		UpdatedAt:     oldTime,
	}, oldTime)
	mem.SetObjectModTime(searchshard.ShardTOCKey(newShardID), oldTime)
	mem.SetObjectModTime(searchshard.ShardDataKey(newShardID), oldTime)
	mem.SetObjectModTime(searchshard.ManifestKey(newManifestID), oldTime)

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, err := mem.Objects.Get(ctx, searchshard.ManifestKey(liveManifestID), 0, 0)
		if errors.Is(err, storage.ErrNotFound) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	endReq()
	cancel()
	<-workerDone

	if _, err := mem.Objects.Get(ctx, searchshard.ManifestKey(liveManifestID), 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected superseded manifest reclaimed on second pass, err=%v", err)
	}
	for _, keep := range []string{
		searchshard.LatestHeadKey,
		searchshard.ManifestKey(newManifestID),
		searchshard.ShardTOCKey(newShardID),
		searchshard.ShardDataKey(newShardID),
	} {
		if _, err := mem.Objects.Get(ctx, keep, 0, 0); err != nil {
			t.Fatalf("expected new live key %s preserved on second pass, err=%v", keep, err)
		}
	}
}

func TestConfigFromEnvProductionDefaultsAndOptOuts(t *testing.T) {
	// Ensure zero-value Config{} stays untouched for predictable direct-struct tests.
	var zero Config
	zero.ApplyDefaults()
	if zero.Storage.PerAccountRefs || zero.Workers.DisableBlameWarmer || zero.Storage.TreeFormat != "" || zero.Storage.GitCacheMaxBytes != 0 || zero.Storage.DerivedCacheBytes != 0 {
		t.Fatalf("zero Config{} mutated unexpectedly: Storage=%+v Workers=%+v", zero.Storage, zero.Workers)
	}

	// Unset env vars should activate all production defaults in ConfigFromEnv.
	for _, key := range []string{
		"GITSLICE_PER_ACCOUNT_REFS",
		"GITSLICE_DISABLE_BLAME_WARMER",
		"GITSLICE_TREE_FORMAT",
		"GITSLICE_GIT_CACHE_MAX_BYTES",
		"GITSLICE_DERIVED_CACHE_BYTES",
	} {
		t.Setenv(key, "")
	}
	cfg := ConfigFromEnv()
	if !cfg.Storage.PerAccountRefs {
		t.Fatal("PerAccountRefs default = false, want true")
	}
	if !cfg.Workers.DisableBlameWarmer {
		t.Fatal("DisableBlameWarmer default = false, want true")
	}
	if cfg.Storage.TreeFormat != "v2" {
		t.Fatalf("TreeFormat default = %q, want v2", cfg.Storage.TreeFormat)
	}
	if cfg.Storage.GitCacheMaxBytes != 4<<30 {
		t.Fatalf("GitCacheMaxBytes default = %d, want %d", cfg.Storage.GitCacheMaxBytes, int64(4<<30))
	}
	if cfg.Storage.DerivedCacheBytes != 128<<20 {
		t.Fatalf("DerivedCacheBytes default = %d, want %d", cfg.Storage.DerivedCacheBytes, int64(128<<20))
	}

	// Explicit opt-outs ("0", "false", "no", "off") disable PerAccountRefs and DisableBlameWarmer.
	for _, offVal := range []string{"0", "false", "no", "off", " FALSE "} {
		t.Setenv("GITSLICE_PER_ACCOUNT_REFS", offVal)
		t.Setenv("GITSLICE_DISABLE_BLAME_WARMER", offVal)
		optOut := ConfigFromEnv()
		if optOut.Storage.PerAccountRefs {
			t.Fatalf("PerAccountRefs(%q) = true, want false", offVal)
		}
		if optOut.Workers.DisableBlameWarmer {
			t.Fatalf("DisableBlameWarmer(%q) = true, want false", offVal)
		}
	}

	// Explicit overrides for TreeFormat, GitCacheMaxBytes=0 (disables eviction), and DerivedCacheBytes.
	t.Setenv("GITSLICE_TREE_FORMAT", "auto")
	t.Setenv("GITSLICE_GIT_CACHE_MAX_BYTES", "0")
	t.Setenv("GITSLICE_DERIVED_CACHE_BYTES", "67108864")
	override := ConfigFromEnv()
	if override.Storage.TreeFormat != "auto" {
		t.Fatalf("TreeFormat override = %q, want auto", override.Storage.TreeFormat)
	}
	if override.Storage.GitCacheMaxBytes != 0 {
		t.Fatalf("GitCacheMaxBytes(0) = %d, want 0", override.Storage.GitCacheMaxBytes)
	}
	if override.Storage.DerivedCacheBytes != 67108864 {
		t.Fatalf("DerivedCacheBytes = %d, want 67108864", override.Storage.DerivedCacheBytes)
	}

	// Negative byte limits are rejected by Validate().
	negDerived := baseValidConfig()
	negDerived.Storage.DerivedCacheBytes = -1
	if err := negDerived.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_DERIVED_CACHE_BYTES") {
		t.Fatalf("Validate() negative DerivedCacheBytes = %v, want error", err)
	}
	negGit := baseValidConfig()
	negGit.Storage.GitCacheMaxBytes = -1
	if err := negGit.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_GIT_CACHE_MAX_BYTES") {
		t.Fatalf("Validate() negative GitCacheMaxBytes = %v, want error", err)
	}

	// FreezeGlobalRef defaults to false, parses truthy/falsy env values, and
	// requires PerAccountRefs=true in Validate().
	t.Setenv("GITSLICE_PER_ACCOUNT_REFS", "")
	t.Setenv("GITSLICE_FREEZE_GLOBAL_REF", "")
	if def := ConfigFromEnv(); def.Storage.FreezeGlobalRef {
		t.Fatal("FreezeGlobalRef default = true, want false")
	}
	for _, onVal := range []string{"1", "true", "yes", "on", " TRUE "} {
		t.Setenv("GITSLICE_FREEZE_GLOBAL_REF", onVal)
		if onCfg := ConfigFromEnv(); !onCfg.Storage.FreezeGlobalRef {
			t.Fatalf("FreezeGlobalRef(%q) = false, want true", onVal)
		}
	}
	incompat := baseValidConfig()
	incompat.Storage.PerAccountRefs = false
	incompat.Storage.FreezeGlobalRef = true
	if err := incompat.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_FREEZE_GLOBAL_REF") {
		t.Fatalf("Validate(PerAccountRefs=false, FreezeGlobalRef=true) = %v, want error", err)
	}
	compat := baseValidConfig()
	compat.Storage.PerAccountRefs = true
	compat.Storage.FreezeGlobalRef = true
	if err := compat.Validate(); err != nil {
		t.Fatalf("Validate(PerAccountRefs=true, FreezeGlobalRef=true) = %v, want nil", err)
	}
}

func TestConfigFromEnvDiskCacheAndSearchCompactDefaults(t *testing.T) {
	t.Setenv("GITSLICE_OBJECT_DISK_CACHE_DIR", "")
	t.Setenv("GITSLICE_OBJECT_DISK_CACHE_BYTES", "")
	t.Setenv("GITSLICE_SEARCH_COMPACT_MIN_INTERVAL", "")
	t.Setenv("GITSLICE_SEARCH_COMPACT_MAX_DELTA_FILES", "")

	def := ConfigFromEnv()
	if def.Storage.ObjectDiskCacheDir != "" {
		t.Fatalf("ObjectDiskCacheDir default = %q, want empty", def.Storage.ObjectDiskCacheDir)
	}
	if def.Storage.ObjectDiskCacheBytes != 4294967296 {
		t.Fatalf("ObjectDiskCacheBytes default = %d, want 4294967296", def.Storage.ObjectDiskCacheBytes)
	}
	if def.Workers.SearchCompactMinInterval != 15*time.Minute {
		t.Fatalf("SearchCompactMinInterval default = %v, want 15m", def.Workers.SearchCompactMinInterval)
	}
	if def.Workers.SearchCompactMaxDeltaFiles != 256 {
		t.Fatalf("SearchCompactMaxDeltaFiles default = %d, want 256", def.Workers.SearchCompactMaxDeltaFiles)
	}

	t.Setenv("GITSLICE_OBJECT_DISK_CACHE_DIR", "/var/lib/gitslice/object-cache")
	t.Setenv("GITSLICE_OBJECT_DISK_CACHE_BYTES", "1073741824")
	t.Setenv("GITSLICE_SEARCH_COMPACT_MIN_INTERVAL", "0")
	t.Setenv("GITSLICE_SEARCH_COMPACT_MAX_DELTA_FILES", "512")

	ov := ConfigFromEnv()
	if ov.Storage.ObjectDiskCacheDir != "/var/lib/gitslice/object-cache" {
		t.Fatalf("ObjectDiskCacheDir = %q", ov.Storage.ObjectDiskCacheDir)
	}
	if ov.Storage.ObjectDiskCacheBytes != 1073741824 {
		t.Fatalf("ObjectDiskCacheBytes = %d, want 1073741824", ov.Storage.ObjectDiskCacheBytes)
	}
	if ov.Workers.SearchCompactMinInterval != 0 {
		t.Fatalf("SearchCompactMinInterval(0) = %v, want 0", ov.Workers.SearchCompactMinInterval)
	}
	if ov.Workers.SearchCompactMaxDeltaFiles != 512 {
		t.Fatalf("SearchCompactMaxDeltaFiles = %d, want 512", ov.Workers.SearchCompactMaxDeltaFiles)
	}

	negDisk := baseValidConfig()
	negDisk.Storage.ObjectDiskCacheBytes = -1
	if err := negDisk.Validate(); err == nil || !strings.Contains(err.Error(), "GITSLICE_OBJECT_DISK_CACHE_BYTES") {
		t.Fatalf("Validate() negative ObjectDiskCacheBytes = %v, want error", err)
	}
}

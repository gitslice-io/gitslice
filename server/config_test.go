package server

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"
	"time"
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

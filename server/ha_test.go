package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/activity"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
)

func TestHAConfigFromEnvAndValidation(t *testing.T) {
	t.Setenv("GITSLICE_DATABASE_URL", "postgres://localhost/gitslice_dev")
	t.Setenv("GITSLICE_OBJECT_STORE_ROOT", t.TempDir())
	t.Setenv("GITSLICE_NODE_ID", "pod-7")
	t.Setenv("GITSLICE_IDLE_SLEEP", "0")
	t.Setenv("GITSLICE_CLUSTER_BUS", "auto")
	t.Setenv("GITSLICE_RATELIMIT_BACKEND", "postgres")
	t.Setenv("GITSLICE_GIT_CACHE_MAX_BYTES", "10737418240")
	t.Setenv("GITSLICE_SHUTDOWN_DRAIN_DELAY", "5s")
	t.Setenv("GITSLICE_SHUTDOWN_TIMEOUT", "30s")

	cfg := ConfigFromEnv()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Cluster.NodeID != "pod-7" {
		t.Fatalf("NodeID = %q, want pod-7", cfg.Cluster.NodeID)
	}
	if !cfg.Cluster.DisableIdleSleep {
		t.Fatal("expected DisableIdleSleep=true when GITSLICE_IDLE_SLEEP=0")
	}
	if !cfg.clusterBusEnabled() {
		t.Fatal("expected clusterBusEnabled=true in auto mode when DisableIdleSleep=true")
	}
	if !cfg.Cluster.ReadyzCheckDB {
		t.Fatal("expected ReadyzCheckDB=true by default when DisableIdleSleep=true")
	}
	if cfg.RateLimit.Backend != "postgres" {
		t.Fatalf("RateLimit.Backend = %q, want postgres", cfg.RateLimit.Backend)
	}
	if cfg.Storage.GitCacheMaxBytes != 10737418240 {
		t.Fatalf("GitCacheMaxBytes = %d, want 10737418240", cfg.Storage.GitCacheMaxBytes)
	}
	if cfg.Cluster.ShutdownDrainDelay != 5*time.Second || cfg.shutdownTimeout() != 30*time.Second {
		t.Fatalf("drain=%v timeout=%v", cfg.Cluster.ShutdownDrainDelay, cfg.shutdownTimeout())
	}

	// Backend-neutral aliases ("db") and explicit postgres/mysql/tidb drivers pass validation.
	dbAlias := cfg
	dbAlias.Storage.DatabaseDriver = "postgres"
	dbAlias.RateLimit.Backend = "db"
	dbAlias.Cluster.BusMode = "db"
	if err := dbAlias.Validate(); err != nil {
		t.Fatalf("Validate with db aliases: %v", err)
	}
	if !dbAlias.usesDatabaseRateLimit() || !dbAlias.clusterBusEnabled() || !dbAlias.clusterBusRequired() || dbAlias.usesRedisClusterBus() {
		t.Fatalf("expected db aliases to enable db rate limit and native cluster bus")
	}

	for _, tc := range []struct {
		name   string
		driver string
		url    string
		rate   string
	}{
		{name: "mysql_explicit", driver: "mysql", url: "mysql://user:pass@127.0.0.1:3306/gitslice", rate: "mysql"},
		{name: "mysql_inferred", driver: "", url: "mysql://user:pass@127.0.0.1:3306/gitslice", rate: "db"},
		{name: "tidb_explicit", driver: "tidb", url: "tidb://user:pass@127.0.0.1:4000/gitslice", rate: "tidb"},
		{name: "tidb_inferred", driver: "", url: "tidb://user:pass@127.0.0.1:4000/gitslice", rate: "db"},
	} {
		mc := cfg
		mc.Storage.DatabaseDriver = tc.driver
		mc.Storage.DatabaseURL = tc.url
		mc.RateLimit.Backend = tc.rate
		if err := mc.Validate(); err != nil {
			t.Fatalf("Validate(%s): %v", tc.name, err)
		}
		if !mc.usesDatabaseRateLimit() {
			t.Fatalf("Validate(%s): expected usesDatabaseRateLimit=true", tc.name)
		}
	}

	// Redis cluster bus works explicitly and in auto mode when BusRedisURL is set.
	redisCfg := cfg
	redisCfg.Cluster.BusMode = "redis"
	redisCfg.Cluster.BusRedisURL = "rediss://user:pass@redis.example.com:6380/1"
	if err := redisCfg.Validate(); err != nil {
		t.Fatalf("Validate with redis cluster bus: %v", err)
	}
	if !redisCfg.clusterBusEnabled() || !redisCfg.usesRedisClusterBus() {
		t.Fatal("expected redis cluster bus to be active")
	}
	autoRedisCfg := cfg
	autoRedisCfg.Cluster.DisableIdleSleep = false
	autoRedisCfg.Cluster.BusMode = "auto"
	autoRedisCfg.Cluster.BusRedisURL = "redis://127.0.0.1:6379"
	if err := autoRedisCfg.Validate(); err != nil {
		t.Fatalf("Validate with auto redis cluster bus: %v", err)
	}
	if !autoRedisCfg.clusterBusEnabled() || !autoRedisCfg.usesRedisClusterBus() {
		t.Fatal("expected auto mode with BusRedisURL to select Redis bus")
	}
	missingRedisURL := cfg
	missingRedisURL.Cluster.BusMode = "redis"
	missingRedisURL.Cluster.BusRedisURL = ""
	if err := missingRedisURL.Validate(); err == nil {
		t.Fatal("expected Validate error for GITSLICE_CLUSTER_BUS=redis without URL")
	}
	badRedisURL := cfg
	badRedisURL.Cluster.BusMode = "redis"
	badRedisURL.Cluster.BusRedisURL = "http://not-redis:6379"
	if err := badRedisURL.Validate(); err == nil {
		t.Fatal("expected Validate error for invalid GITSLICE_CLUSTER_BUS_REDIS_URL")
	}

	// Invalid values fail validation.
	badDriver := cfg
	badDriver.Storage.DatabaseDriver = "sqlite-unknown"
	if err := badDriver.Validate(); err == nil {
		t.Fatal("expected Validate error for unsupported GITSLICE_DATABASE_DRIVER")
	}
	badRate := cfg
	badRate.RateLimit.Backend = "memcached"
	if err := badRate.Validate(); err == nil {
		t.Fatal("expected Validate error for unsupported GITSLICE_RATELIMIT_BACKEND")
	}
	badBus := cfg
	badBus.Cluster.BusMode = "kafka"
	if err := badBus.Validate(); err == nil {
		t.Fatal("expected Validate error for unsupported GITSLICE_CLUSTER_BUS")
	}
}

func TestReadinessProbeReflectsDrainingAndDBFailure(t *testing.T) {
	var fail atomic.Bool
	handler := newHTTPHandler(http.NotFoundHandler(), nil, "", Config{}, false, newServerLimiters(Config{RateLimit: RateLimitConfig{Disabled: true}}), func(context.Context) error {
		if fail.Load() {
			return errors.New("draining")
		}
		return nil
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// Healthy state: both /healthz and /readyz return 200.
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
		}
	}

	// Draining/unready state: /healthz stays 200, /readyz flips to 503.
	fail.Store(true)
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz while unready = %d, want 200", resp.StatusCode)
	}
	resp, err = http.Get(srv.URL + "/readyz")
	if err != nil {
		t.Fatalf("GET /readyz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz while unready = %d, want 503", resp.StatusCode)
	}
}

func TestAppShutdownFlipsHealthAndDrainsBeforeStopping(t *testing.T) {
	hs := health.NewServer()
	hs.SetServingStatus("", healthv1.HealthCheckResponse_SERVING)
	app := &App{
		cfg: Config{
			Cluster: ClusterConfig{
				ShutdownDrainDelay: 60 * time.Millisecond,
				ShutdownTimeout:    time.Second,
			},
		},
		healthServer: hs,
	}

	if err := app.checkReady(context.Background()); err != nil {
		t.Fatalf("expected ready before shutdown: %v", err)
	}

	started := time.Now()
	app.Shutdown()
	elapsed := time.Since(started)
	if elapsed < 50*time.Millisecond {
		t.Fatalf("Shutdown returned in %v, expected >= 50ms drain delay", elapsed)
	}
	if err := app.checkReady(context.Background()); !errors.Is(err, errServerDraining) {
		t.Fatalf("checkReady after Shutdown = %v, want errServerDraining", err)
	}
	res, err := hs.Check(context.Background(), &healthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health check: %v", err)
	}
	if res.Status != healthv1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("gRPC health status = %v, want NOT_SERVING", res.Status)
	}
}

func TestAlwaysAwakeGateNeverSleeps(t *testing.T) {
	g := activity.NewAlwaysAwake()
	if !g.Awake() {
		t.Fatal("expected AlwaysAwake gate to be awake")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := g.Wait(ctx); err != nil {
		t.Fatalf("Wait on AlwaysAwake gate = %v, want nil", err)
	}
}

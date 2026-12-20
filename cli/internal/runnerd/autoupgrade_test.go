package runnerd

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func TestAutoUpgraderSkipsDevByDefaultAndRespectsOptIn(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "gs")
	if err := os.WriteFile(binPath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	lookups := 0
	u := NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "dev",
		HomeDir:        t.TempDir(),
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { lookups++; return "v0.9.0", nil },
	})
	if u.Enabled() {
		t.Fatal("expected dev build to skip auto-upgrade by default")
	}
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || lookups != 0 {
		t.Fatalf("dev build unexpectedly triggered upgrade or lookup (ok=%v lookups=%d)", ok, lookups)
	}

	installed := ""
	uDev := NewAutoUpgrader(AutoUpgradeConfig{
		AllowDev:       true,
		CurrentVersion: "dev",
		HomeDir:        t.TempDir(),
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { return "v0.9.0", nil },
		Install: func(_ context.Context, tag, path string) error {
			installed = tag + "@" + path
			return nil
		},
	})
	tag, path, ok := uDev.MaybeUpgrade(context.Background())
	if !ok || tag != "v0.9.0" || path != binPath || installed != "v0.9.0@"+binPath {
		t.Fatalf("AllowDev upgrade = (%q, %q, %v) installed=%q", tag, path, ok, installed)
	}
}

func TestAutoUpgraderUpgradesOnlyNewerVersionAndRespectsIntervalAndBackoff(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "gs")
	homeDir := t.TempDir()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	latest := "v0.4.8"
	installs := 0
	var installErr error
	var logs bytes.Buffer

	u := NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        homeDir,
		Stderr:         &logs,
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { return latest, nil },
		Install: func(context.Context, string, string) error {
			installs++
			return installErr
		},
		Now: func() time.Time { return now },
	})

	// Same version: no upgrade.
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || installs != 0 {
		t.Fatalf("same version triggered install: ok=%v installs=%d", ok, installs)
	}

	// Still within 1h interval: skipped even if latest changed.
	latest = "v0.5.0"
	now = now.Add(30 * time.Minute)
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || installs != 0 {
		t.Fatalf("check inside interval triggered install: ok=%v installs=%d", ok, installs)
	}

	// Past 1h interval, simulate transient install failure.
	now = now.Add(31 * time.Minute)
	installErr = errors.New("checksum mismatch")
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || installs != 1 {
		t.Fatalf("failed install returned ok=%v installs=%d", ok, installs)
	}
	if !strings.Contains(logs.String(), "checksum mismatch") {
		t.Fatalf("expected failure log, got %q", logs.String())
	}

	// A new upgrader process (simulating restart) backs off for the same failed tag.
	installErr = nil
	u2 := NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        homeDir,
		Stderr:         &logs,
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { return latest, nil },
		Install: func(context.Context, string, string) error {
			installs++
			return nil
		},
		Now: func() time.Time { return now.Add(10 * time.Minute) },
	})
	if _, _, ok := u2.MaybeUpgrade(context.Background()); ok || installs != 1 {
		t.Fatalf("expected backoff for recently failed tag, got ok=%v installs=%d", ok, installs)
	}

	// Once backoff expires (1 fail => 30m backoff), upgrade succeeds.
	now = now.Add(35 * time.Minute)
	u3 := NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        homeDir,
		Stderr:         &logs,
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { return latest, nil },
		Install: func(context.Context, string, string) error {
			installs++
			return nil
		},
		Now: func() time.Time { return now },
	})
	tag, path, ok := u3.MaybeUpgrade(context.Background())
	if !ok || tag != "v0.5.0" || path != binPath || installs != 2 {
		t.Fatalf("expected upgrade after backoff, got (%q, %q, %v) installs=%d", tag, path, ok, installs)
	}
}

func TestAutoUpgraderDisablesOnUnwritableBinary(t *testing.T) {
	var logs bytes.Buffer
	lookups := 0
	u := NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        t.TempDir(),
		Stderr:         &logs,
		ResolveBinary:  func() (string, error) { return "/usr/local/bin/gs", nil },
		CheckWritable:  func(string) error { return os.ErrPermission },
		LookupLatest:   func(context.Context) (string, error) { lookups++; return "v0.5.0", nil },
	})

	if _, _, ok := u.MaybeUpgrade(context.Background()); ok {
		t.Fatal("expected unwritable binary to skip upgrade")
	}
	if lookups != 0 {
		t.Fatalf("expected 0 release lookups when binary is unwritable, got %d", lookups)
	}
	if u.Enabled() {
		t.Fatal("expected upgrader to disable itself permanently after unwritable check")
	}
	if !strings.Contains(logs.String(), "not writable") {
		t.Fatalf("expected not-writable warning, got %q", logs.String())
	}
}

func TestResolveAutoUpgradeConfigEnvAndFlags(t *testing.T) {
	t.Setenv(AutoUpgradeEnv, "")
	t.Setenv(AutoUpgradeIntervalEnv, "")
	t.Setenv("GS_DISABLE_SELF_UPDATE", "")

	cfg, err := ResolveAutoUpgradeConfig(false, 0, false, "v0.4.8", t.TempDir(), "", nil, false)
	if err != nil || cfg.Disable || cfg.Interval != DefaultAutoUpgradeInterval {
		t.Fatalf("default cfg = %+v, err=%v", cfg, err)
	}

	t.Setenv(AutoUpgradeEnv, "0")
	cfg, err = ResolveAutoUpgradeConfig(false, 0, false, "v0.4.8", t.TempDir(), "", nil, false)
	if err != nil || !cfg.Disable {
		t.Fatalf("GS_RUNNER_AUTO_UPGRADE=0 cfg = %+v, err=%v", cfg, err)
	}

	t.Setenv(AutoUpgradeEnv, "1")
	t.Setenv(AutoUpgradeIntervalEnv, "15m")
	cfg, err = ResolveAutoUpgradeConfig(false, 0, false, "dev", t.TempDir(), "", nil, false)
	if err != nil || cfg.Disable || !cfg.AllowDev || cfg.Interval != 15*time.Minute {
		t.Fatalf("GS_RUNNER_AUTO_UPGRADE=1 cfg = %+v, err=%v", cfg, err)
	}

	// --no-auto-upgrade overrides env.
	cfg, err = ResolveAutoUpgradeConfig(true, 0, false, "v0.4.8", t.TempDir(), "", nil, false)
	if err != nil || !cfg.Disable {
		t.Fatalf("--no-auto-upgrade cfg = %+v, err=%v", cfg, err)
	}

	// Too-short interval is rejected.
	if _, err := ResolveAutoUpgradeConfig(false, 5*time.Second, true, "v0.4.8", t.TempDir(), "", nil, false); err == nil {
		t.Fatal("expected error for < 1m interval")
	}
}

func TestDaemonStandbyAutoUpgrade(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "gs")
	installedTag := ""

	d := NewDaemon(context.Background(), HostCallbacks{Version: "v0.4.8"})
	d.Quiet = true
	d.AutoUpgrade = NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Minute,
		HomeDir:        t.TempDir(),
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { return "v0.5.0", nil },
		Install: func(_ context.Context, tag, _ string) error {
			installedTag = tag
			return nil
		},
	})

	// When work is pending, Standby reconnects immediately without upgrading.
	d.StandbyPollFn = func(context.Context) (*corev1.StandbyPollResponse, error) {
		return &corev1.StandbyPollResponse{Pending: true}, nil
	}
	if err := d.Standby(context.Background()); err != nil {
		t.Fatalf("Standby(pending=true): %v", err)
	}
	if installedTag != "" {
		t.Fatalf("upgraded while work was pending: %q", installedTag)
	}

	// When idle (pending=false), Standby upgrades and returns ErrUpgradeRestart.
	d.StandbyPollFn = func(context.Context) (*corev1.StandbyPollResponse, error) {
		return &corev1.StandbyPollResponse{Pending: false, PollAfterMs: 5000}, nil
	}
	if err := d.Standby(context.Background()); !errors.Is(err, ErrUpgradeRestart) {
		t.Fatalf("Standby(idle) err = %v, want ErrUpgradeRestart", err)
	}
	if installedTag != "v0.5.0" || d.UpgradedBinaryPath() != binPath {
		t.Fatalf("installedTag=%q upgradedBinary=%q, want v0.5.0 and %q", installedTag, d.UpgradedBinaryPath(), binPath)
	}
}

func TestAutoUpgraderPushImmediateWhenIdleAndBackoffOnFailure(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "gs")
	homeDir := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	lookups := 0
	installs := 0
	var installErr error
	var installedTags []string

	u := NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        homeDir,
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { lookups++; return "v0.4.8", nil },
		Install: func(_ context.Context, tag, _ string) error {
			installs++
			installedTags = append(installedTags, tag)
			return installErr
		},
		Now: func() time.Time { return now },
	})

	// Initial periodic check sees same version (sets lastChecked=now).
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || lookups != 1 {
		t.Fatalf("initial check = (ok=%v lookups=%d), want (false, 1)", ok, lookups)
	}

	// Only 10 seconds later (well inside 1h interval), server pushes v0.5.0.
	now = now.Add(10 * time.Second)
	if !u.NotifyAvailable("v0.5.0") || !u.HasPending() || !u.Due() {
		t.Fatal("expected pushed v0.5.0 to become immediately pending and due")
	}

	// First install attempt fails -> retry backoff suppresses HasPending immediately.
	installErr = errors.New("download timeout")
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || installs != 1 || lookups != 1 {
		t.Fatalf("failed pushed install = (ok=%v installs=%d lookups=%d), want (false, 1, 1)", ok, installs, lookups)
	}
	if u.HasPending() {
		t.Fatal("expected failed tag to be suppressed by backoff")
	}
	// Re-notifying the same failed tag inside backoff stays suppressed.
	now = now.Add(time.Minute)
	if u.NotifyAvailable("v0.5.0") || u.HasPending() {
		t.Fatal("expected re-notified failed tag to remain in backoff")
	}

	// Pushing a newer patch v0.5.1 bypasses v0.5.0's backoff and upgrades immediately with 0 LookupLatest calls.
	installErr = nil
	if !u.NotifyAvailable("v0.5.1") || !u.HasPending() {
		t.Fatal("expected newer pushed tag v0.5.1 to be immediately ready")
	}
	tag, path, ok := u.MaybeUpgrade(context.Background())
	if !ok || tag != "v0.5.1" || path != binPath || lookups != 1 || installs != 2 {
		t.Fatalf("pushed upgrade = (%q, %q, %v) lookups=%d installs=%d", tag, path, ok, lookups, installs)
	}
	if u.HasPending() {
		t.Fatal("expected pending tag cleared after successful upgrade")
	}
}

type pushUpgradeTestRunnerServer struct {
	corev1.UnimplementedRunnerServiceServer
	pushCh      chan *corev1.ServerMessage
	connectedCh chan struct{}
	initialCLI  string
}

func (s *pushUpgradeTestRunnerServer) Connect(stream corev1.RunnerService_ConnectServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&corev1.ServerMessage{
		Payload: &corev1.ServerMessage_Registered{
			Registered: &corev1.DaemonRegistered{
				DaemonId:         "agent_push_1",
				LatestCliVersion: s.initialCLI,
			},
		},
	}); err != nil {
		return err
	}
	select {
	case s.connectedCh <- struct{}{}:
	default:
	}
	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case msg := <-s.pushCh:
			if err := stream.Send(msg); err != nil {
				return err
			}
		}
	}
}

func startPushUpgradeGRPCServer(t *testing.T, srv *pushUpgradeTestRunnerServer) func(context.Context, string) (*grpc.ClientConn, error) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	gs := grpc.NewServer()
	corev1.RegisterRunnerServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return func(_ context.Context, _ string) (*grpc.ClientConn, error) {
		return grpc.NewClient("passthrough:///bufnet",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		)
	}
}

func TestDaemonPushAutoUpgradeImmediateWhenIdle(t *testing.T) {
	// Isolate PATH so container runtime probes and startup disk cleanup do not
	// shell out to host Docker/Podman during this mock-stream unit test.
	t.Setenv("PATH", t.TempDir())
	binPath := filepath.Join(t.TempDir(), "gs")
	srv := &pushUpgradeTestRunnerServer{
		pushCh:      make(chan *corev1.ServerMessage, 4),
		connectedCh: make(chan struct{}, 4),
		initialCLI:  "v0.4.8",
	}
	dial := startPushUpgradeGRPCServer(t, srv)

	var lookups atomic.Int32
	var installedTag atomic.Value

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "bufnet",
		Version:    "v0.4.8",
		Dial:       dial,
		DialStream: dial,
	})
	d.Quiet = true
	d.AutoUpgrade = NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        t.TempDir(),
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { lookups.Add(1); return "v0.4.8", nil },
		Install: func(_ context.Context, tag, _ string) error {
			installedTag.Store(tag)
			return nil
		},
	})

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- d.Run(ctx, AutomationRuntimeName, 0, false)
	}()

	select {
	case <-srv.connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon connect")
	}

	// Push CliUpdateAvailable while runner is idle -> should upgrade immediately without waiting 1h.
	srv.pushCh <- &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_CliUpdateAvailable{
			CliUpdateAvailable: &corev1.CliUpdateAvailable{LatestVersion: "v0.5.0"},
		},
	}

	select {
	case err := <-runErrCh:
		if !errors.Is(err, ErrUpgradeRestart) {
			t.Fatalf("Daemon.Run err = %v, want ErrUpgradeRestart", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for immediate idle auto-upgrade")
	}
	if got, _ := installedTag.Load().(string); got != "v0.5.0" {
		t.Fatalf("installedTag = %q, want v0.5.0", got)
	}
	if lookups.Load() != 0 {
		t.Fatalf("expected 0 LookupLatest polls when server pushed update, got %d", lookups.Load())
	}
}

func TestDaemonPushAutoUpgradeDeferredWhileBusyThenImmediateOnEndWork(t *testing.T) {
	// Isolate PATH so container runtime probes and startup disk cleanup do not
	// shell out to host Docker/Podman during this mock-stream unit test.
	t.Setenv("PATH", t.TempDir())
	binPath := filepath.Join(t.TempDir(), "gs")
	srv := &pushUpgradeTestRunnerServer{
		pushCh:      make(chan *corev1.ServerMessage, 4),
		connectedCh: make(chan struct{}, 4),
		initialCLI:  "v0.4.8",
	}
	dial := startPushUpgradeGRPCServer(t, srv)

	var lookups atomic.Int32
	var installedTag atomic.Value

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "bufnet",
		Version:    "v0.4.8",
		Dial:       dial,
		DialStream: dial,
	})
	d.Quiet = true
	d.AutoUpgrade = NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        t.TempDir(),
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { lookups.Add(1); return "v0.4.8", nil },
		Install: func(_ context.Context, tag, _ string) error {
			installedTag.Store(tag)
			return nil
		},
	})

	// Mark runner busy before connecting.
	d.BeginWork()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- d.Run(ctx, AutomationRuntimeName, 0, false)
	}()

	select {
	case <-srv.connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon connect")
	}

	// Push CliUpdateAvailable while busy: must NOT interrupt active job.
	srv.pushCh <- &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_CliUpdateAvailable{
			CliUpdateAvailable: &corev1.CliUpdateAvailable{LatestVersion: "v0.5.2"},
		},
	}

	select {
	case err := <-runErrCh:
		t.Fatalf("daemon exited prematurely while busy: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if got, _ := installedTag.Load().(string); got != "" {
		t.Fatalf("unexpectedly installed %q while busy", got)
	}
	if !d.AutoUpgrade.HasPending() {
		t.Fatal("expected v0.5.2 to be latched while busy")
	}

	// Finish the active job: runner must upgrade immediately without waiting for the 1h interval.
	d.EndWork()

	select {
	case err := <-runErrCh:
		if !errors.Is(err, ErrUpgradeRestart) {
			t.Fatalf("Daemon.Run err = %v, want ErrUpgradeRestart", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for immediate upgrade after EndWork")
	}
	if got, _ := installedTag.Load().(string); got != "v0.5.2" {
		t.Fatalf("installedTag = %q, want v0.5.2", got)
	}
	if lookups.Load() != 0 {
		t.Fatalf("expected 0 LookupLatest polls when server pushed update, got %d", lookups.Load())
	}
}

func TestDaemonStandbyPushAutoUpgradeWithoutPollingLatest(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "gs")
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	lookups := 0
	installedTag := ""

	d := NewDaemon(context.Background(), HostCallbacks{Version: "v0.4.8"})
	d.Quiet = true
	d.AutoUpgrade = NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        t.TempDir(),
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { lookups++; return "v0.4.8", nil },
		Install: func(_ context.Context, tag, _ string) error {
			installedTag = tag
			return nil
		},
		Now: func() time.Time { return now },
	})
	// Satisfy periodic check window so LookupLatest is not due for 1h.
	d.AutoUpgrade.NotifyAvailable("v0.4.8")

	d.StandbyPollFn = func(context.Context) (*corev1.StandbyPollResponse, error) {
		return &corev1.StandbyPollResponse{
			Pending:          false,
			PollAfterMs:      60000,
			LatestCliVersion: "v0.5.3",
		}, nil
	}
	if err := d.Standby(context.Background()); !errors.Is(err, ErrUpgradeRestart) {
		t.Fatalf("Standby err = %v, want ErrUpgradeRestart", err)
	}
	if installedTag != "v0.5.3" || lookups != 0 {
		t.Fatalf("installedTag=%q lookups=%d, want v0.5.3 and 0", installedTag, lookups)
	}
}

func TestAutoUpgraderInMemoryBackoffWithoutHomeDirAndFailResetOnNewTag(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "gs")
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	installs := 0
	var installErr error = errors.New("checksum mismatch")

	// Empty HomeDir means disk state cannot be written; in-memory state must still enforce backoff.
	u := NewAutoUpgrader(AutoUpgradeConfig{
		CurrentVersion: "v0.4.8",
		Interval:       time.Hour,
		HomeDir:        "",
		ResolveBinary:  func() (string, error) { return binPath, nil },
		LookupLatest:   func(context.Context) (string, error) { return "v0.5.0", nil },
		Install: func(context.Context, string, string) error {
			installs++
			return installErr
		},
		Now: func() time.Time { return now },
	})

	if !u.NotifyAvailable("v0.5.0") {
		t.Fatal("expected v0.5.0 to be immediately pending")
	}
	// First failed attempt on v0.5.0 (ConsecutiveFails=1 => 30m backoff) must suppress both HasPending and Due.
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || installs != 1 {
		t.Fatalf("first failed attempt = (ok=%v installs=%d), want (false, 1)", ok, installs)
	}
	if u.HasPending() || u.Due() {
		t.Fatalf("expected HasPending=false and Due=false after failed pushed install without HomeDir (pending=%v due=%v)", u.HasPending(), u.Due())
	}

	// Simulate repeated failures on v0.5.0 to escalate backoff (>30m).
	now = now.Add(35 * time.Minute)
	if !u.HasPending() {
		t.Fatal("expected v0.5.0 backoff to expire after 35m")
	}
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || installs != 2 {
		t.Fatalf("second failed attempt = (ok=%v installs=%d), want (false, 2)", ok, installs)
	}
	// ConsecutiveFails=2 => 60m backoff; still suppressed at +45m.
	now = now.Add(45 * time.Minute)
	if u.HasPending() {
		t.Fatal("expected v0.5.0 to remain in 60m backoff at +45m")
	}

	// Pushing a newer tag v0.5.1 resets ConsecutiveFails so its first failure uses 30m backoff, not 2h.
	if !u.NotifyAvailable("v0.5.1") || !u.HasPending() {
		t.Fatal("expected newer tag v0.5.1 to bypass older tag backoff")
	}
	if _, _, ok := u.MaybeUpgrade(context.Background()); ok || installs != 3 {
		t.Fatalf("first failed attempt on v0.5.1 = (ok=%v installs=%d), want (false, 3)", ok, installs)
	}
	if u.HasPending() || u.Due() {
		t.Fatal("expected v0.5.1 suppressed immediately after failure")
	}
	now = now.Add(35 * time.Minute)
	if !u.HasPending() {
		t.Fatal("expected v0.5.1 backoff to reset to 30m (ready at +35m)")
	}
	installErr = nil
	tag, path, ok := u.MaybeUpgrade(context.Background())
	if !ok || tag != "v0.5.1" || path != binPath || installs != 4 {
		t.Fatalf("retry v0.5.1 = (%q, %q, %v) installs=%d, want v0.5.1", tag, path, ok, installs)
	}
}

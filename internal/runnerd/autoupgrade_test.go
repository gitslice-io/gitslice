package runnerd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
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

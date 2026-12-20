package runnerd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/internal/selfupdate"
)

const (
	// DefaultAutoUpgradeInterval is how often an idle runner checks for a newer
	// gs release when auto-upgrade is enabled.
	DefaultAutoUpgradeInterval = time.Hour

	// MinAutoUpgradeInterval prevents tight release-check polling loops from
	// CLI flags or environment variables.
	MinAutoUpgradeInterval = time.Minute

	// AutoUpgradeEnv overrides runner auto-upgrade ("0"/"false" disables;
	// "1"/"true"/"always" enables, including on dev builds).
	AutoUpgradeEnv = "GS_RUNNER_AUTO_UPGRADE"

	// AutoUpgradeIntervalEnv overrides the auto-upgrade check interval.
	AutoUpgradeIntervalEnv = "GS_RUNNER_AUTO_UPGRADE_INTERVAL"

	autoUpgradeLookupTimeout  = 15 * time.Second
	autoUpgradeInstallTimeout = 5 * time.Minute
	autoUpgradeBaseBackoff    = 15 * time.Minute
	autoUpgradeMaxBackoff     = 6 * time.Hour
)

// ErrUpgradeRestart is returned by Daemon.Run when a newer gs binary has been
// verified, installed atomically, and the runner process should restart into it.
var ErrUpgradeRestart = errors.New("runner upgraded; restart required")

// AutoUpgradeConfig configures idle automatic self-upgrades for a runner process.
type AutoUpgradeConfig struct {
	// Disable turns auto-upgrade off unconditionally (from --no-auto-upgrade).
	Disable bool
	// Interval overrides the check cadence when > 0.
	Interval time.Duration
	// AllowDev permits upgrading a non-release ("dev") binary.
	AllowDev bool
	// CurrentVersion is the running gs binary version (e.g. "v0.4.8" or "dev").
	CurrentVersion string
	// HomeDir is the user home directory where ~/.gitslice/runner-upgrade.json is stored.
	HomeDir string
	// ReleasePublicKey is the optional compiled-in Ed25519 release signing key.
	ReleasePublicKey string
	// Stderr receives status messages unless Quiet is true.
	Stderr io.Writer
	Quiet  bool

	// Injectable hooks for tests (default to internal/selfupdate and os/time).
	LookupLatest  func(ctx context.Context) (string, error)
	Install       func(ctx context.Context, tag, binaryPath string) error
	ResolveBinary func() (string, error)
	CheckWritable func(binaryPath string) error
	Now           func() time.Time
}

type autoUpgradeState struct {
	LastAttemptedTag string    `json:"last_attempted_tag,omitempty"`
	LastAttemptedAt  time.Time `json:"last_attempted_at,omitempty"`
	ConsecutiveFails int       `json:"consecutive_fails,omitempty"`
}

// AutoUpgrader checks for newer gs releases while a runner is idle, installs
// them via internal/selfupdate (SHA-256 + Ed25519 + smoke-test + atomic swap),
// and tracks attempt state to avoid crash/upgrade loops.
type AutoUpgrader struct {
	cfg AutoUpgradeConfig

	mu                  sync.Mutex
	lastChecked         time.Time
	pendingTag          string
	state               autoUpgradeState
	permanentlyDisabled bool
}

// ResolveAutoUpgradeConfig resolves CLI flags and environment variables into an
// AutoUpgradeConfig. Auto-upgrade is enabled by default for release builds and
// skipped by default for dev builds unless GS_RUNNER_AUTO_UPGRADE=1/always.
func ResolveAutoUpgradeConfig(noAutoUpgrade bool, intervalFlag time.Duration, intervalSet bool, currentVersion, homeDir, releasePubKey string, stderr io.Writer, quiet bool) (AutoUpgradeConfig, error) {
	cfg := AutoUpgradeConfig{
		Disable:          noAutoUpgrade,
		Interval:         DefaultAutoUpgradeInterval,
		CurrentVersion:   strings.TrimSpace(currentVersion),
		HomeDir:          strings.TrimSpace(homeDir),
		ReleasePublicKey: strings.TrimSpace(releasePubKey),
		Stderr:           stderr,
		Quiet:            quiet,
	}

	if selfupdate.Disabled() {
		cfg.Disable = true
	}

	if raw, ok := os.LookupEnv(AutoUpgradeEnv); ok && !noAutoUpgrade {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "0", "false", "no", "off", "disable", "disabled":
			cfg.Disable = true
		case "1", "true", "yes", "on", "always":
			cfg.AllowDev = true
		case "":
		default:
			return cfg, NewError("invalid_args", fmt.Sprintf("%s=%q is not valid", AutoUpgradeEnv, raw), "Use 0/false to disable or 1/true to enable.")
		}
	}

	if intervalSet {
		if intervalFlag < MinAutoUpgradeInterval {
			return cfg, NewError("invalid_args", fmt.Sprintf("--auto-upgrade-interval must be at least %s", MinAutoUpgradeInterval), "Use a duration such as 30m or 1h.")
		}
		cfg.Interval = intervalFlag
	} else if raw := strings.TrimSpace(os.Getenv(AutoUpgradeIntervalEnv)); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed < MinAutoUpgradeInterval {
			return cfg, NewError("invalid_args", fmt.Sprintf("%s=%q must be a duration >= %s", AutoUpgradeIntervalEnv, raw, MinAutoUpgradeInterval), "Use a duration such as 30m or 1h.")
		}
		cfg.Interval = parsed
	}

	return cfg, nil
}

// NewAutoUpgrader constructs an AutoUpgrader from cfg.
func NewAutoUpgrader(cfg AutoUpgradeConfig) *AutoUpgrader {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultAutoUpgradeInterval
	}
	return &AutoUpgrader{cfg: cfg}
}

// Enabled reports whether auto-upgrade is active for this runner process.
func (u *AutoUpgrader) Enabled() bool {
	if u == nil || u.cfg.Disable {
		return false
	}
	u.mu.Lock()
	disabled := u.permanentlyDisabled
	u.mu.Unlock()
	if disabled {
		return false
	}
	if !u.cfg.AllowDev && isDevRunnerVersion(u.cfg.CurrentVersion) {
		return false
	}
	return true
}

// Interval returns the configured check cadence.
func (u *AutoUpgrader) Interval() time.Duration {
	if u == nil || u.cfg.Interval <= 0 {
		return DefaultAutoUpgradeInterval
	}
	return u.cfg.Interval
}

// NotifyAvailable records a release tag advertised over a server push or
// long-poll channel. It returns true when tag is a newer upgrade candidate
// that is not currently suppressed by retry backoff and can upgrade as soon as
// the runner is idle. When the advertised tag matches or is older than the
// running version, it marks the periodic check window satisfied so the runner
// avoids redundant HTTP polling.
func (u *AutoUpgrader) NotifyAvailable(tag string) bool {
	if !u.Enabled() {
		return false
	}
	tag = strings.TrimSpace(tag)
	if tag == "" || selfupdate.ValidateReleaseTag(tag) != nil {
		return false
	}
	now := u.now()
	if !u.isUpgradeCandidate(tag) {
		u.mu.Lock()
		if !u.permanentlyDisabled {
			u.lastChecked = now
		}
		u.mu.Unlock()
		return false
	}
	u.mu.Lock()
	if u.permanentlyDisabled {
		u.mu.Unlock()
		return false
	}
	if u.pendingTag == "" || selfupdate.NewerVersion(tag, u.pendingTag) || (isDevRunnerVersion(u.cfg.CurrentVersion) && u.pendingTag != tag) {
		u.pendingTag = tag
	}
	pending := u.pendingTag
	u.mu.Unlock()
	return !u.inBackoff(pending, now)
}

// HasPending reports whether a newer CLI release has been latched and is ready
// to install immediately once idle (not currently suppressed by retry backoff).
func (u *AutoUpgrader) HasPending() bool {
	if !u.Enabled() {
		return false
	}
	u.mu.Lock()
	disabled := u.permanentlyDisabled
	pending := u.pendingTag
	u.mu.Unlock()
	if disabled || pending == "" {
		return false
	}
	return !u.inBackoff(pending, u.now())
}

// Due reports whether an upgrade check or latched pending upgrade should run
// now while idle.
func (u *AutoUpgrader) Due() bool {
	if !u.Enabled() {
		return false
	}
	if u.HasPending() {
		return true
	}
	now := u.now()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.permanentlyDisabled {
		return false
	}
	if u.lastChecked.IsZero() {
		return true
	}
	return now.Sub(u.lastChecked) >= u.cfg.Interval
}

// MaybeUpgrade checks if a newer gs release is available (using a pushed
// pending tag immediately when present, or falling back to periodic release
// lookup once Interval elapses) and, if so, verifies and atomically installs
// it. Callers MUST invoke MaybeUpgrade only when the runner is idle (no
// in-flight checks or jobs). It returns (tag, binaryPath, true) only when a
// new binary was installed and a restart is required.
func (u *AutoUpgrader) MaybeUpgrade(ctx context.Context) (string, string, bool) {
	if !u.Enabled() {
		return "", "", false
	}
	now := u.now()
	u.mu.Lock()
	if u.permanentlyDisabled {
		u.mu.Unlock()
		return "", "", false
	}
	pending := u.pendingTag
	periodicDue := u.lastChecked.IsZero() || now.Sub(u.lastChecked) >= u.cfg.Interval
	u.mu.Unlock()

	usePending := pending != "" && !u.inBackoff(pending, now)
	if !usePending && !periodicDue {
		return "", "", false
	}
	if !usePending {
		u.mu.Lock()
		if u.permanentlyDisabled || (!u.lastChecked.IsZero() && now.Sub(u.lastChecked) < u.cfg.Interval) {
			u.mu.Unlock()
			return "", "", false
		}
		u.lastChecked = now
		u.mu.Unlock()
	}

	binaryPath, err := u.resolveBinary()
	if err != nil {
		u.disablePermanently(fmt.Sprintf("could not locate gs binary: %v", err))
		return "", "", false
	}
	if strings.Contains(filepath.ToSlash(binaryPath), "/Cellar/gitslice/") {
		u.disablePermanently("gs binary is inside a Homebrew Cellar path (" + binaryPath + ")")
		return "", "", false
	}
	if err := u.checkWritable(binaryPath); err != nil {
		u.disablePermanently(fmt.Sprintf("binary path %s is not writable: %v", binaryPath, err))
		return "", "", false
	}

	latest := pending
	if !usePending {
		lookupCtx, cancelLookup := context.WithTimeout(ctx, autoUpgradeLookupTimeout)
		defer cancelLookup()
		var lookupErr error
		latest, lookupErr = u.lookupLatest(lookupCtx)
		if lookupErr != nil {
			return "", "", false
		}
	}
	latest = strings.TrimSpace(latest)
	if latest == "" {
		return "", "", false
	}
	if !u.isUpgradeCandidate(latest) {
		return "", "", false
	}

	state := u.readState()
	if state.LastAttemptedTag == latest && !state.LastAttemptedAt.IsZero() {
		backoff := autoUpgradeBackoff(state.ConsecutiveFails)
		if now.Sub(state.LastAttemptedAt) < backoff {
			return "", "", false
		}
	}

	// Record the attempt before installing so a crash/rollback loop backs off.
	// Reset consecutive failures when advancing to a different release tag so
	// failures on an older broken release do not carry a long backoff onto a
	// newer release's first attempt.
	if state.LastAttemptedTag != latest {
		state.ConsecutiveFails = 0
	}
	state.LastAttemptedTag = latest
	state.LastAttemptedAt = now.UTC()
	u.writeState(state)

	current := strings.TrimSpace(u.cfg.CurrentVersion)
	u.say(fmt.Sprintf("runner auto-upgrade: upgrading gs %s -> %s (%s)", firstNonEmptyRunner(current, "dev"), latest, binaryPath))

	installCtx, cancelInstall := context.WithTimeout(ctx, autoUpgradeInstallTimeout)
	defer cancelInstall()
	if err := u.install(installCtx, latest, binaryPath); err != nil {
		u.mu.Lock()
		u.lastChecked = now
		u.mu.Unlock()
		state.ConsecutiveFails++
		u.writeState(state)
		u.say(fmt.Sprintf("runner auto-upgrade failed (%s -> %s): %v; continuing on current version", firstNonEmptyRunner(current, "dev"), latest, err))
		return "", "", false
	}

	u.mu.Lock()
	if u.pendingTag == latest {
		u.pendingTag = ""
	}
	u.lastChecked = now
	u.mu.Unlock()
	state.ConsecutiveFails = 0
	u.writeState(state)
	u.say(fmt.Sprintf("runner auto-upgrade: upgraded gs %s -> %s; restarting", firstNonEmptyRunner(current, "dev"), latest))
	return latest, binaryPath, true
}

func (u *AutoUpgrader) isUpgradeCandidate(tag string) bool {
	if err := selfupdate.ValidateReleaseTag(tag); err != nil {
		return false
	}
	current := strings.TrimSpace(u.cfg.CurrentVersion)
	if selfupdate.SameVersion(current, tag) {
		return false
	}
	// Release builds only upgrade forward (never downgrade a newer binary).
	if !isDevRunnerVersion(current) && !selfupdate.NewerVersion(tag, current) {
		return false
	}
	return true
}

func (u *AutoUpgrader) inBackoff(tag string, now time.Time) bool {
	if tag == "" {
		return false
	}
	state := u.readState()
	if state.LastAttemptedTag == tag && !state.LastAttemptedAt.IsZero() {
		return now.Sub(state.LastAttemptedAt) < autoUpgradeBackoff(state.ConsecutiveFails)
	}
	return false
}

func (u *AutoUpgrader) now() time.Time {
	if u.cfg.Now != nil {
		return u.cfg.Now()
	}
	return time.Now()
}

func (u *AutoUpgrader) say(line string) {
	if u.cfg.Quiet || u.cfg.Stderr == nil {
		return
	}
	fmt.Fprintln(u.cfg.Stderr, line)
}

func (u *AutoUpgrader) disablePermanently(reason string) {
	u.mu.Lock()
	already := u.permanentlyDisabled
	u.permanentlyDisabled = true
	u.mu.Unlock()
	if !already {
		u.say("runner auto-upgrade disabled: " + reason)
	}
}

func (u *AutoUpgrader) resolveBinary() (string, error) {
	if u.cfg.ResolveBinary != nil {
		return u.cfg.ResolveBinary()
	}
	return selfupdate.ResolveBinaryTarget("")
}

func (u *AutoUpgrader) checkWritable(binaryPath string) error {
	if u.cfg.CheckWritable != nil {
		return u.cfg.CheckWritable(binaryPath)
	}
	dir := filepath.Dir(binaryPath)
	f, err := os.CreateTemp(dir, ".gs-upgrade-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

func (u *AutoUpgrader) lookupLatest(ctx context.Context) (string, error) {
	if u.cfg.LookupLatest != nil {
		return u.cfg.LookupLatest(ctx)
	}
	base := selfupdate.ReleasesBaseURL()
	baseURL, err := selfupdate.ValidateReleaseBaseURL(base)
	if err != nil {
		return "", err
	}
	client := selfupdate.NewReleaseHTTPClient(autoUpgradeLookupTimeout, baseURL)
	return selfupdate.LatestReleaseTag(ctx, client, base)
}

func (u *AutoUpgrader) install(ctx context.Context, tag, binaryPath string) error {
	if u.cfg.Install != nil {
		return u.cfg.Install(ctx, tag, binaryPath)
	}
	base := selfupdate.ReleasesBaseURL()
	baseURL, err := selfupdate.ValidateReleaseBaseURL(base)
	if err != nil {
		return err
	}
	client := selfupdate.NewReleaseHTTPClient(2*time.Minute, baseURL)
	return selfupdate.InstallRelease(ctx, client, base, tag, binaryPath, u.cfg.ReleasePublicKey)
}

func (u *AutoUpgrader) statePath() string {
	home := strings.TrimSpace(u.cfg.HomeDir)
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gitslice", "runner-upgrade.json")
}

func (u *AutoUpgrader) readState() autoUpgradeState {
	u.mu.Lock()
	mem := u.state
	u.mu.Unlock()

	path := u.statePath()
	if path == "" {
		return mem
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return mem
	}
	var disk autoUpgradeState
	if err := json.Unmarshal(raw, &disk); err != nil {
		return mem
	}
	if mem.LastAttemptedAt.IsZero() || disk.LastAttemptedAt.After(mem.LastAttemptedAt) || (disk.LastAttemptedAt.Equal(mem.LastAttemptedAt) && disk.ConsecutiveFails > mem.ConsecutiveFails) {
		u.mu.Lock()
		u.state = disk
		u.mu.Unlock()
		return disk
	}
	return mem
}

func (u *AutoUpgrader) writeState(st autoUpgradeState) {
	u.mu.Lock()
	u.state = st
	u.mu.Unlock()

	path := u.statePath()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func autoUpgradeBackoff(fails int) time.Duration {
	if fails <= 0 {
		return autoUpgradeBaseBackoff
	}
	shift := min(fails, 5)
	d := autoUpgradeBaseBackoff << shift
	if d > autoUpgradeMaxBackoff {
		return autoUpgradeMaxBackoff
	}
	return d
}

func isDevRunnerVersion(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || strings.EqualFold(v, "dev") || strings.HasPrefix(strings.ToLower(v), "dev-") {
		return true
	}
	// Any valid release version starts with "v<digit>" or "<digit>" (e.g. v0.4.8 or 0.4.8).
	trimmed := strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V")
	if trimmed == "" || trimmed[0] < '0' || trimmed[0] > '9' {
		return true
	}
	return !strings.Contains(trimmed, ".")
}

func firstNonEmptyRunner(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

package cli

import (
	"context"
	"fmt"
	"gitslice.io/gitslice/internal/cli/clibase"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/selfupdate"
)

// Once a day, a command also looks up the latest gs release, and when it is
// newer than this gs, says so on stderr after the command's own output. When
// the user already has a Gitslice SKILL.md installed in a harness directory,
// the same once-a-day pass silently refreshes it from <web-url>/SKILL.md using
// conditional HTTP (ETag). Both lookups run alongside the command and are
// dropped if slow, so they never hold a command up. GS_NO_UPDATE_CHECK=1 turns
// both off.

const (
	updateCheckInterval = 24 * time.Hour
	updateCheckTimeout  = 3 * time.Second
	// updateCheckGrace is how long a command that has finished waits for a
	// lookup still in flight.
	updateCheckGrace = 300 * time.Millisecond
	// versionLookupTimeout bounds the lookup gs version makes when the daily
	// check's answer is stale.
	versionLookupTimeout = 2 * time.Second
)

type updateCheckState struct {
	CheckedAt      time.Time `json:"checked_at"`
	Latest         string    `json:"latest"`
	SkillCheckedAt time.Time `json:"skill_checked_at,omitempty"`
	SkillETag      string    `json:"skill_etag,omitempty"`
}

type updateCheck struct {
	current     string
	wantRelease bool
	result      chan string
}

func (r Runner) updateCheckPath() string {
	return filepath.Join(r.homeDir(), ".gitslice", "update-check.json")
}

// startUpdateCheck begins the daily release lookup and/or silent skill refresh
// when either is due for the command args run. It returns nil when nothing is
// due.
func (r Runner) startUpdateCheck(ctx context.Context, args []string) *updateCheck {
	if updateCheckDisabled() {
		return nil
	}
	current := cliVersionInfo().Version
	var state updateCheckState
	_ = readJSONFile(r.updateCheckPath(), &state)

	wantRelease := updateNoticeWanted(args, current) && time.Since(state.CheckedAt) >= updateCheckInterval
	wantSkill := skillAutoUpdateWanted(args) &&
		time.Since(state.SkillCheckedAt) >= updateCheckInterval &&
		len(r.installedUserSkillFiles()) > 0
	if !wantRelease && !wantSkill {
		return nil
	}

	check := &updateCheck{
		current:     current,
		wantRelease: wantRelease,
		result:      make(chan string, 1),
	}
	go func() {
		bgCtx := context.WithoutCancel(ctx)
		latest := ""
		if wantRelease {
			latest = lookupLatestReleaseTag(bgCtx, updateCheckTimeout)
			state.CheckedAt = time.Now().UTC()
			state.Latest = latest
		}
		if wantSkill {
			_, newETag, ok := r.refreshInstalledSkills(bgCtx, defaultWebURL(), state.SkillETag, updateCheckTimeout)
			// Record even failed attempts so an offline machine tries once a
			// day rather than on every command.
			state.SkillCheckedAt = time.Now().UTC()
			if ok {
				state.SkillETag = newETag
			}
		}
		_ = r.writeUpdateCheckState(state)
		check.result <- latest
	}()
	return check
}

func lookupLatestReleaseTag(ctx context.Context, timeout time.Duration) string {
	if selfupdate.Disabled() {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := selfupdate.ReleasesBaseURL()
	baseURL, err := selfupdate.ValidateReleaseBaseURL(base)
	if err != nil {
		return ""
	}
	resolved, err := selfupdate.LatestReleaseTag(ctx, selfupdate.NewReleaseHTTPClient(timeout, baseURL), base)
	if err != nil {
		return ""
	}
	return resolved
}

// lookUpLatestRelease asks the release site for the latest release, within
// timeout, and records the answer for the daily check. It returns "" when the
// lookup fails.
func (r Runner) lookUpLatestRelease(ctx context.Context, timeout time.Duration) string {
	latest := lookupLatestReleaseTag(ctx, timeout)
	var state updateCheckState
	_ = readJSONFile(r.updateCheckPath(), &state)
	// A failed lookup is recorded too, so an offline machine tries once a
	// day rather than on every command.
	state.CheckedAt = time.Now().UTC()
	state.Latest = latest
	_ = r.writeUpdateCheckState(state)
	return latest
}

func (r Runner) recordSkillCheckState(etag string) {
	var state updateCheckState
	_ = readJSONFile(r.updateCheckPath(), &state)
	state.SkillCheckedAt = time.Now().UTC()
	if etag != "" {
		state.SkillETag = etag
	}
	_ = r.writeUpdateCheckState(state)
}

func (r Runner) writeUpdateCheckState(state updateCheckState) error {
	if err := os.MkdirAll(filepath.Dir(r.updateCheckPath()), 0o700); err != nil {
		return err
	}
	return writeJSONFile(r.updateCheckPath(), state, 0o600)
}

// latestKnownRelease is the latest release for gs version: the daily
// check's answer while it is fresh, else a quick lookup now. It returns ""
// when the check is off or the release is unknown.
func (r Runner) latestKnownRelease(ctx context.Context) string {
	if updateCheckDisabled() {
		return ""
	}
	var state updateCheckState
	if err := readJSONFile(r.updateCheckPath(), &state); err == nil && time.Since(state.CheckedAt) < updateCheckInterval {
		if state.Latest != "" && selfupdate.ValidateReleaseTag(state.Latest) != nil {
			return ""
		}
		return state.Latest
	}
	return r.lookUpLatestRelease(ctx, versionLookupTimeout)
}

func updateCheckDisabled() bool {
	if selfupdate.Disabled() {
		return true
	}
	v := strings.TrimSpace(os.Getenv("GS_NO_UPDATE_CHECK"))
	return v != "" && v != "0"
}

// homebrewMoveHint is how a gs that Homebrew installed gets newer releases:
// the tap stopped at v0.4.27 when releases moved off GitHub.
const homebrewMoveHint = "Homebrew no longer gets gs releases: run brew uninstall gitslice, then curl -fsSL https://gitslice.io/install.sh | sh"

// upgradeHint is how to install a newer gs: gs upgrade, or moving off
// Homebrew when Homebrew installed this one.
func upgradeHint() string {
	if homebrewInstalled() {
		return "brew uninstall gitslice, then curl -fsSL https://gitslice.io/install.sh | sh (Homebrew no longer gets gs releases)"
	}
	return "gs upgrade"
}

// homebrewInstalled reports whether this gs lives in a Homebrew Cellar, which
// Homebrew upgrades and gs upgrade must not overwrite.
func homebrewInstalled() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return strings.Contains(filepath.ToSlash(exe), "/Cellar/gitslice/")
}

// finish waits briefly for the background check and prints the release notice
// if a newer gs binary is available.
func (c *updateCheck) finish(r Runner) {
	if c == nil {
		return
	}
	var latest string
	select {
	case latest = <-c.result:
	case <-time.After(updateCheckGrace):
		return
	}
	if !c.wantRelease || latest == "" || !selfupdate.NewerVersion(latest, c.current) {
		return
	}
	fmt.Fprintf(r.stderr(), "\ngs %s is available (this is %s). Run %s to install it.\n", latest, c.current, upgradeHint())
}

func skillAutoUpdateWanted(args []string) bool {
	if updateCheckDisabled() {
		return false
	}
	if i := aliasExpansionIndex(args); i >= 0 {
		switch args[i] {
		case "skill", "upgrade", "completion", "__complete", "__completeNoDesc", "help", "schema":
			return false
		}
	}
	return true
}

func updateNoticeWanted(args []string, current string) bool {
	if updateCheckDisabled() {
		return false
	}
	if _, ok := selfupdate.ParseVersion(current); !ok {
		return false
	}
	if clibase.WantsJSON(args) {
		return false
	}
	for _, arg := range args {
		if arg == "--quiet" {
			return false
		}
	}
	if i := aliasExpansionIndex(args); i >= 0 {
		switch args[i] {
		// upgrade and doctor report versions themselves; the rest print
		// machine-read output or are not commands.
		case "upgrade", "doctor", "version", "completion", "__complete", "__completeNoDesc", "help", "schema":
			return false
		}
	}
	return true
}

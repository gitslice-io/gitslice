package upgrade

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/selfupdate"
)

// HomebrewMoveHint is how a gs that Homebrew installed gets newer releases:
// the tap stopped at v0.4.27 when releases moved off GitHub.
const HomebrewMoveHint = "Homebrew no longer gets gs releases: run brew uninstall gitslice, then curl -fsSL https://gitslice.io/install.sh | sh"

// UpgradeDeps supplies optional hooks for `gs upgrade`.
type UpgradeDeps struct {
	// ReleasePublicKey is an optional fallback hex- or base64-encoded Ed25519
	// public key compiled into release builds (overridable via GS_RELEASE_PUBLIC_KEY).
	ReleasePublicKey string
	// RefreshSkills optionally refreshes already-installed user-level agent
	// skills after an upgrade or up-to-date check.
	RefreshSkills func(ctx context.Context) []string
	// Interactive optionally overrides terminal interactivity detection for
	// post-upgrade configuration prompts (used by tests).
	Interactive func() bool
}

// Output is the structured JSON representation of `gs upgrade`.
type Output struct {
	Current  string `json:"current"`
	Latest   string `json:"latest"`
	Target   string `json:"target"`
	Path     string `json:"path,omitempty"`
	Upgraded bool   `json:"upgraded"`
	// UpToDate is true when no newer release exists (or the requested one is
	// already installed).
	UpToDate      bool     `json:"up_to_date"`
	SkillsUpdated []string `json:"skills_updated,omitempty"`
}

// Request configures an invocation of RunUpgrade.
type Request struct {
	Check   bool
	Force   bool
	Version string
	Path    string
}

// NewUpgradeCommand builds the `gs upgrade` command.
func NewUpgradeCommand(app clibase.App, opts *clibase.Options, deps ...UpgradeDeps) *cobra.Command {
	var d UpgradeDeps
	if len(deps) > 0 {
		d = deps[0]
	}
	var check, force bool
	var version, target string
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Upgrade gs to the latest release (or --version)",
		Long: "Download the latest gs release for this platform from https://gitslice.io/releases, " +
			"check it against the release checksums, and replace this gs with it. " +
			"--check only reports whether a newer release exists.",
		Args: clibase.NoArgs("gs upgrade [--check] [--version <tag>] [--force]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunUpgrade(app, cmd.Context(), *opts, Request{
				Check:   check,
				Force:   force,
				Version: version,
				Path:    target,
			}, d)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only report the installed and latest versions")
	cmd.Flags().BoolVar(&force, "force", false, "reinstall even if the version is already installed")
	cmd.Flags().StringVar(&version, "version", "", "release tag to install, such as v0.4.0 (default: the latest)")
	cmd.Flags().StringVar(&target, "path", "", "gs binary to replace (default: this one)")
	return cmd
}

// RunUpgrade executes the self-upgrade workflow for `gs upgrade`.
func RunUpgrade(app clibase.App, ctx context.Context, opts clibase.Options, req Request, deps ...UpgradeDeps) error {
	var d UpgradeDeps
	if len(deps) > 0 {
		d = deps[0]
	}
	if selfupdate.Disabled() {
		return clibase.UserError("self_update_disabled", "self-update is disabled by GS_DISABLE_SELF_UPDATE", "Unset GS_DISABLE_SELF_UPDATE or install gs through your internal package mirror.")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	requestedTag := strings.TrimSpace(req.Version)
	if requestedTag != "" {
		if err := selfupdate.ValidateReleaseTag(requestedTag); err != nil {
			return clibase.UserError("invalid_version", fmt.Sprintf("invalid release version %q: %v", requestedTag, err), "Pass a release tag such as v0.4.0.")
		}
	}
	base := selfupdate.ReleasesBaseURL()
	baseURL, err := selfupdate.ValidateReleaseBaseURL(base)
	if err != nil {
		return clibase.UserError("invalid_download_base", fmt.Sprintf("invalid release download base %q: %v", base, err), "Use an https:// release base URL.")
	}
	client := selfupdate.NewReleaseHTTPClient(2*time.Minute, baseURL)

	binary, err := selfupdate.ResolveBinaryTarget(req.Path)
	if err != nil {
		return err
	}
	current := app.Version()
	if strings.TrimSpace(req.Path) != "" {
		current = selfupdate.BinaryVersion(ctx, binary)
	}
	if current == "" {
		current = "dev"
	}
	out := Output{Current: current, Path: binary}
	latest, err := selfupdate.LatestReleaseTag(ctx, client, base)
	if err != nil {
		return clibase.UserError("release_lookup_failed", fmt.Sprintf("could not find the latest release: %v", err), "Check your network, or pass --version <tag>.")
	}
	out.Latest = latest
	out.Target = clibase.FirstNonEmpty(requestedTag, latest)
	if err := selfupdate.ValidateReleaseTag(out.Target); err != nil {
		return clibase.UserError("invalid_version", fmt.Sprintf("invalid target release tag %q: %v", out.Target, err), "")
	}
	out.UpToDate = selfupdate.SameVersion(out.Current, out.Target) || (requestedTag == "" && selfupdate.NewerVersion(out.Current, latest))

	if req.Check {
		return writeUpgrade(app, opts, out, true)
	}
	if out.UpToDate && !req.Force {
		if d.RefreshSkills != nil {
			out.SkillsUpdated = d.RefreshSkills(ctx)
		}
		if err := writeUpgrade(app, opts, out, false); err != nil {
			return err
		}
		maybePromptAttachConversation(app, opts, d)
		return nil
	}
	if strings.Contains(filepath.ToSlash(binary), "/Cellar/gitslice/") {
		return clibase.UserError("installed_by_homebrew", "this gs was installed with Homebrew ("+binary+"), which gs no longer supports", HomebrewMoveHint)
	}

	if err := selfupdate.InstallRelease(ctx, client, base, out.Target, binary, d.ReleasePublicKey); err != nil {
		var uerr *selfupdate.Error
		if errors.As(err, &uerr) {
			return clibase.UserError(uerr.Code, uerr.Message, uerr.Hint)
		}
		return err
	}
	out.Upgraded = true
	out.UpToDate = selfupdate.SameVersion(out.Target, out.Latest)
	if d.RefreshSkills != nil {
		out.SkillsUpdated = d.RefreshSkills(ctx)
	}
	if err := writeUpgrade(app, opts, out, false); err != nil {
		return err
	}
	maybePromptAttachConversation(app, opts, d)
	return nil
}

func writeUpgrade(app clibase.App, opts clibase.Options, out Output, check bool) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	switch {
	case out.Upgraded:
		verb := "upgraded"
		if selfupdate.SameVersion(out.Current, out.Target) {
			verb = "reinstalled"
		} else if selfupdate.NewerVersion(out.Current, out.Target) {
			verb = "downgraded"
		}
		fmt.Fprintf(app.Stdout(), "%s gs %s -> %s (%s)\n", verb, out.Current, out.Target, out.Path)
	case check && out.UpToDate:
		fmt.Fprintf(app.Stdout(), "gs %s is the latest release\n", out.Current)
	case check:
		fmt.Fprintf(app.Stdout(), "gs %s is installed; %s is available. Run %s.\n", out.Current, out.Latest, UpgradeHint())
	default:
		fmt.Fprintf(app.Stdout(), "gs %s is already installed\n", out.Current)
	}
	for _, p := range out.SkillsUpdated {
		fmt.Fprintf(app.Stdout(), "updated gitslice skill (%s)\n", p)
	}
	return nil
}

// UpgradeHint is how to install a newer gs: gs upgrade, or moving off
// Homebrew when Homebrew installed this one.
func UpgradeHint() string {
	if HomebrewInstalled() {
		return "brew uninstall gitslice, then curl -fsSL https://gitslice.io/install.sh | sh (Homebrew no longer gets gs releases)"
	}
	return "gs upgrade"
}

// HomebrewInstalled reports whether this gs lives in a Homebrew Cellar, which
// Homebrew upgrades and gs upgrade must not overwrite.
func HomebrewInstalled() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return strings.Contains(filepath.ToSlash(exe), "/Cellar/gitslice/")
}

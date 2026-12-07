package upgrade

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/selfupdate"
)

// VersionOutput is the structured JSON output of `gs version`.
type VersionOutput struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	BuildDate string `json:"build_date,omitempty"`
	GoVersion string `json:"go_version"`
	Dirty     bool   `json:"dirty"`
}

// VersionDeps supplies optional build metadata and update-check lookups for
// `gs version`.
type VersionDeps struct {
	// Info returns the CLI build version metadata. When nil, VersionInfo(app.Version(), "", "") is used.
	Info func() VersionOutput
	// LatestKnownRelease returns the latest known release tag (using the daily
	// cache or a short lookup). When nil, no update availability line is printed.
	LatestKnownRelease func(ctx context.Context) string
	// UpgradeHint overrides UpgradeHint() when non-nil.
	UpgradeHint func() string
}

// NewVersionCommand builds the `gs version` command.
func NewVersionCommand(app clibase.App, opts *clibase.Options, deps VersionDeps) *cobra.Command {
	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print CLI version information",
		Args:  clibase.NoArgs("gs version [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runVersion(app, deps, cmd.Context(), *opts)
		},
	}
	clibase.WithSchemaOutput[VersionOutput](versionCmd)

	return versionCmd
}

func runVersion(app clibase.App, deps VersionDeps, ctx context.Context, opts clibase.Options) error {
	var out VersionOutput
	if deps.Info != nil {
		out = deps.Info()
	} else {
		out = VersionInfo(app.Version(), "", "")
	}
	return clibase.WriteSchemaOutput[VersionOutput](app.Stdout(), opts, out, func() error {
		fmt.Fprintf(app.Stdout(), "gs version %s\n", out.Version)
		if out.Commit != "" {
			fmt.Fprintf(app.Stdout(), "commit: %s\n", out.Commit)
		}
		if out.BuildDate != "" {
			fmt.Fprintf(app.Stdout(), "built: %s\n", out.BuildDate)
		}
		fmt.Fprintf(app.Stdout(), "go: %s\n", out.GoVersion)
		if out.Dirty {
			fmt.Fprintln(app.Stdout(), "dirty: true")
		}
		// A release build says when a newer release is out (source builds have
		// no release to compare; --json stays offline).
		if _, ok := selfupdate.ParseVersion(out.Version); ok && deps.LatestKnownRelease != nil {
			if latest := deps.LatestKnownRelease(ctx); latest != "" && selfupdate.NewerVersion(latest, out.Version) {
				hint := UpgradeHint()
				if deps.UpgradeHint != nil {
					hint = deps.UpgradeHint()
				}
				fmt.Fprintf(app.Stdout(), "update: %s is available; run %s\n", latest, hint)
			}
		}
		return nil
	})
}

// VersionInfo resolves CLI build metadata from compiled-in values and Go
// runtime/debug build info.
func VersionInfo(version, buildCommit, buildDate string) VersionOutput {
	out := VersionOutput{
		Version:   version,
		Commit:    buildCommit,
		BuildDate: buildDate,
		GoVersion: runtime.Version(),
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if (out.Version == "" || out.Version == "dev") && info.Main.Version != "" && info.Main.Version != "(devel)" {
			out.Version = info.Main.Version
		}
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				if out.Commit == "" {
					out.Commit = setting.Value
				}
			case "vcs.time":
				if out.BuildDate == "" {
					out.BuildDate = setting.Value
				}
			case "vcs.modified":
				out.Dirty = setting.Value == "true"
			}
		}
	}
	if out.Version == "" {
		out.Version = "dev"
	}
	return out
}

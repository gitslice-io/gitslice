package runner

import (
	"bufio"
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
)

func containerInstallProbes(deps Deps) runnerd.ContainerInstallProbes {
	p := runnerd.MergeContainerInstallProbes(deps.ContainerInstallProbes)
	if deps.ContainerInstallProbes == nil {
		if deps.DoctorProbes != nil {
			if deps.DoctorProbes.DetectRuntime != nil {
				p.DetectRuntime = deps.DoctorProbes.DetectRuntime
			}
			if deps.DoctorProbes.LookPath != nil {
				p.LookPath = deps.DoctorProbes.LookPath
			}
		}
		if deps.ServiceProbes != nil {
			if deps.ServiceProbes.OSName != "" {
				p.OSName = deps.ServiceProbes.OSName
			}
			if deps.ServiceProbes.UID != nil {
				p.UID = deps.ServiceProbes.UID
			}
			if deps.ServiceProbes.LookPath != nil && (deps.DoctorProbes == nil || deps.DoctorProbes.LookPath == nil) {
				p.LookPath = deps.ServiceProbes.LookPath
			}
		}
	}
	return p
}

func canPromptContainerInstall(app clibase.App, opts clibase.Options, p runnerd.ContainerInstallProbes) bool {
	if opts.Quiet || opts.NonInteractive || opts.JSONOutput() {
		return false
	}
	if app.Getenv("TERM") == "dumb" || app.Getenv("CI") != "" {
		return false
	}
	if p.Interactive != nil {
		return p.Interactive()
	}
	return clibase.IsTerminal(app.Stdin())
}

// maybePromptInstallContainerRuntime checks whether a container runtime is
// missing during `gs runner start` or `gs runner install`. In interactive
// terminals it asks the user whether to install one right away; in
// non-interactive environments it emits a concise hint without blocking.
func maybePromptInstallContainerRuntime(ctx context.Context, app clibase.App, deps Deps, opts clibase.Options, preferredRuntime string, eventsOnly bool) {
	if eventsOnly || opts.Quiet || opts.JSONOutput() {
		return
	}
	serviceProbes := runnerd.MergeServiceProbes(deps.ServiceProbes)
	if runnerd.RunningUnderServiceManager(serviceProbes.Environ()) {
		return
	}

	pref := strings.TrimSpace(preferredRuntime)
	if pref == "" {
		pref = strings.TrimSpace(app.Getenv(checkexec.ContainerRuntimeEnv))
	}
	normalizedPref, err := checkexec.ValidateRuntimePreference(pref)
	if err != nil {
		return
	}

	p := containerInstallProbes(deps)
	missing, _ := runnerd.MissingContainerRuntime(ctx, p, normalizedPref)
	if !missing {
		return
	}

	plan := runnerd.PlanContainerInstall(p, normalizedPref)
	if !canPromptContainerInstall(app, opts, p) {
		if plan.CanRun() {
			if opts.NonInteractive {
				fmt.Fprintf(app.Stderr(), "hint: no container runtime (docker or podman) found; install %s with %q to enable containerized CI checks.\n", plan.Runtime, plan.Display)
			} else {
				fmt.Fprintf(app.Stderr(), "hint: no container runtime (docker or podman) found; ask the user whether to install %s (%s) so containerized CI checks can run.\n", plan.Runtime, plan.Display)
			}
		} else {
			fmt.Fprintf(app.Stderr(), "hint: no container runtime (docker or podman) found; install docker or podman (%s) to enable containerized CI checks.\n", plan.DocsURL)
		}
		return
	}

	fmt.Fprintf(app.Stderr(), "No container runtime (docker or podman) was found; containerized CI checks (image/build) will not run on this runner.\n")
	if !plan.CanRun() {
		fmt.Fprintf(app.Stderr(), "Install %s manually: %s\n", plan.Runtime, plan.DocsURL)
		return
	}

	fmt.Fprintf(app.Stderr(), "Install %s now via `%s`? [y/N]: ", plan.Runtime, plan.Display)
	line, readErr := bufio.NewReader(app.Stdin()).ReadString('\n')
	if readErr != nil && strings.TrimSpace(line) == "" {
		return
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	if answer != "y" && answer != "yes" {
		return
	}

	if err := runnerd.ExecuteContainerInstall(ctx, p, plan, app.Stdin(), app.Stdout(), app.Stderr()); err != nil {
		fmt.Fprintf(app.Stderr(), "warning: failed to install %s: %v; continuing without a container runtime.\n", plan.Runtime, err)
		return
	}
	info := p.DetectRuntime(ctx)
	if info.OK() {
		fmt.Fprintf(app.Stderr(), "Installed %s; containerized CI checks are now enabled.\n", info.Name)
		if p.MissingCgroupControllers != nil {
			if missing := p.MissingCgroupControllers(info); len(missing) > 0 {
				fmt.Fprintf(app.Stderr(), "note: cgroup controllers (%s) are not delegated to your user session; those limits will be skipped until delegated in /etc/systemd/system/user@.service.d/delegate.conf.\n", strings.Join(missing, ", "))
			}
		}
	} else if info.Err != nil {
		fmt.Fprintf(app.Stderr(), "Installed %s, though it is not ready yet (%v); start its daemon or restart your session if needed.\n", plan.Runtime, info.Err)
	}
}

package cli

import (
	"bufio"
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
)

func (r Runner) containerInstallProbes() runnerd.ContainerInstallProbes {
	p := runnerd.MergeContainerInstallProbes(r.RunnerContainerInstall)
	if r.RunnerContainerInstall == nil {
		if r.RunnerDoctorProbes != nil {
			if r.RunnerDoctorProbes.DetectRuntime != nil {
				p.DetectRuntime = r.RunnerDoctorProbes.DetectRuntime
			}
			if r.RunnerDoctorProbes.LookPath != nil {
				p.LookPath = r.RunnerDoctorProbes.LookPath
			}
		}
		if r.RunnerService != nil {
			if r.RunnerService.OSName != "" {
				p.OSName = r.RunnerService.OSName
			}
			if r.RunnerService.UID != nil {
				p.UID = r.RunnerService.UID
			}
			if r.RunnerService.LookPath != nil && (r.RunnerDoctorProbes == nil || r.RunnerDoctorProbes.LookPath == nil) {
				p.LookPath = r.RunnerService.LookPath
			}
		}
	}
	return p
}

func (r Runner) canPromptContainerInstall(opts commandOptions, p runnerd.ContainerInstallProbes) bool {
	if opts.Quiet || opts.NonInteractive || opts.JSONOutput() {
		return false
	}
	if r.Getenv("TERM") == "dumb" || r.Getenv("CI") != "" {
		return false
	}
	if p.Interactive != nil {
		return p.Interactive()
	}
	return isTerminal(r.stdin())
}

// maybePromptInstallContainerRuntime checks whether a container runtime is
// missing during `gs runner start` or `gs runner install`. In interactive
// terminals it asks the user whether to install one right away; in
// non-interactive environments it emits a concise hint without blocking.
func (r Runner) maybePromptInstallContainerRuntime(ctx context.Context, opts commandOptions, preferredRuntime string, eventsOnly bool) {
	if eventsOnly || opts.Quiet || opts.JSONOutput() {
		return
	}
	serviceProbes := runnerd.MergeServiceProbes(r.RunnerService)
	if runnerd.RunningUnderServiceManager(serviceProbes.Environ()) {
		return
	}

	pref := strings.TrimSpace(preferredRuntime)
	if pref == "" {
		pref = strings.TrimSpace(r.Getenv(checkexec.ContainerRuntimeEnv))
	}
	normalizedPref, err := checkexec.ValidateRuntimePreference(pref)
	if err != nil {
		return
	}

	p := r.containerInstallProbes()
	missing, _ := runnerd.MissingContainerRuntime(ctx, p, normalizedPref)
	if !missing {
		return
	}

	plan := runnerd.PlanContainerInstall(p, normalizedPref)
	if !r.canPromptContainerInstall(opts, p) {
		if plan.CanRun() {
			if opts.NonInteractive {
				fmt.Fprintf(r.stderr(), "hint: no container runtime (docker or podman) found; install %s with %q to enable containerized CI checks.\n", plan.Runtime, plan.Display)
			} else {
				fmt.Fprintf(r.stderr(), "hint: no container runtime (docker or podman) found; ask the user whether to install %s (%s) so containerized CI checks can run.\n", plan.Runtime, plan.Display)
			}
		} else {
			fmt.Fprintf(r.stderr(), "hint: no container runtime (docker or podman) found; install docker or podman (%s) to enable containerized CI checks.\n", plan.DocsURL)
		}
		return
	}

	fmt.Fprintf(r.stderr(), "No container runtime (docker or podman) was found; containerized CI checks (image/build) will not run on this runner.\n")
	if !plan.CanRun() {
		fmt.Fprintf(r.stderr(), "Install %s manually: %s\n", plan.Runtime, plan.DocsURL)
		return
	}

	fmt.Fprintf(r.stderr(), "Install %s now via `%s`? [y/N]: ", plan.Runtime, plan.Display)
	line, readErr := bufio.NewReader(r.stdin()).ReadString('\n')
	if readErr != nil && strings.TrimSpace(line) == "" {
		return
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	if answer != "y" && answer != "yes" {
		return
	}

	if err := runnerd.ExecuteContainerInstall(ctx, p, plan, r.stdin(), r.stdout(), r.stderr()); err != nil {
		fmt.Fprintf(r.stderr(), "warning: failed to install %s: %v; continuing without a container runtime.\n", plan.Runtime, err)
		return
	}
	info := p.DetectRuntime(ctx)
	if info.OK() {
		fmt.Fprintf(r.stderr(), "Installed %s; containerized CI checks are now enabled.\n", info.Name)
		if p.MissingCgroupControllers != nil {
			if missing := p.MissingCgroupControllers(info); len(missing) > 0 {
				fmt.Fprintf(r.stderr(), "note: cgroup controllers (%s) are not delegated to your user session; those limits will be skipped until delegated in /etc/systemd/system/user@.service.d/delegate.conf.\n", strings.Join(missing, ", "))
			}
		}
	} else if info.Err != nil {
		fmt.Fprintf(r.stderr(), "Installed %s, though it is not ready yet (%v); start its daemon or restart your session if needed.\n", plan.Runtime, info.Err)
	}
}

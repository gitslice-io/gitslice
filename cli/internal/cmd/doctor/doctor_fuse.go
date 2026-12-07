package doctor

import "fmt"

// CheckFUSEState evaluates a FUSE availability probe and returns the resulting
// diagnostic check.
func CheckFUSEState(installed bool, probe func() (timedOut bool, err error)) Check {
	var d doctor
	d.addFUSECheck(installed, probe)
	return d.checks[0]
}

// addFUSECheck records whether lazy workspaces (gs init --lazy) can mount.
// installed says whether macFUSE is on this machine; probe tries a real mount
// and says whether it ran out of time, which is how macFUSE looks while its
// system extension is waiting to be approved.
func (d *doctor) addFUSECheck(installed bool, probe func() (timedOut bool, err error)) {
	if !installed {
		d.add("fuse", "skip", "macFUSE is not installed; macOS lazy workspaces use local NFSv3 by default", "Install macFUSE from https://macfuse.github.io only if you want --backend fuse, or use gs init --lazy with the default local NFSv3 backend.")
		return
	}
	timedOut, err := probe()
	switch {
	case timedOut:
		d.add("fuse", "warn", "macFUSE is installed but a test mount did not finish: its system extension is probably not approved yet", MountTimeoutHint("darwin"))
	case err != nil:
		d.add("fuse", "warn", fmt.Sprintf("macFUSE is installed but a test mount failed: %v", err), "Reinstall macFUSE and restart your Mac; gs init (without --lazy) works without it.")
	default:
		d.add("fuse", "ok", "macFUSE works: a test mount succeeded", "")
	}
}

// MountTimeoutHint says what to do when the kernel did not bring a mount up.
// On macOS that is almost always macFUSE installed but not yet allowed to
// load: the mount call waits for an approval nobody has given.
func MountTimeoutHint(goos string) string {
	if goos == "darwin" {
		return "macFUSE is probably installed but its system extension is not approved yet. " +
			"Open System Settings > Privacy & Security, scroll to the message about blocked system software, " +
			"click Allow for macFUSE, and restart your Mac (on Apple silicon you may first need to allow " +
			"third-party extensions in Recovery mode: Startup Security Utility > Reduced Security). " +
			"Then run gs doctor to check it works. Until then, gs init (without --lazy) checks the slice out as plain files."
	}
	return "The kernel did not answer the FUSE mount. Check that /dev/fuse exists, fusermount3 is installed (package fuse3) and you may use it, then try again. Without FUSE, use gs init."
}

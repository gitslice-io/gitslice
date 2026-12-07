package doctor

import (
	"fmt"
	"runtime"

	"gitslice.io/gitslice/cli/internal/workspace"
)

// checkCoW probes whether copy-on-write reflinks work between the local client
// cache and the active workspace (or current working directory).
func (d *doctor) checkCoW() {
	targetDir := d.app.Cwd()
	if root, err := workspace.FindRoot(targetDir); err == nil {
		targetDir = root
	}
	res := workspace.ProbeCoW(d.deps.objectCacheRoot(d.app), targetDir)
	switch {
	case res.Supported:
		summary := fmt.Sprintf("copy-on-write cloning active (%s)", res.Mechanism)
		hint := ""
		if runtime.GOOS == "darwin" {
			hint = "On macOS APFS, du/Finder double-count clones; check df -h for actual allocated disk."
		}
		d.add("cow", "ok", summary, hint)
	case res.Disabled:
		d.add("cow", "warn", "copy-on-write cloning disabled (GS_DISABLE_COW=1)", "Unset GS_DISABLE_COW to restore copy-on-write workspace clones.")
	default:
		d.add("cow", "warn", fmt.Sprintf("copy-on-write cloning inactive (%s): %s", res.Mechanism, res.Reason),
			"Keep your client cache and workspaces on the same APFS/XFS/Btrfs volume (or set GS_CLIENT_CACHE_DIR to that volume).")
	}
}

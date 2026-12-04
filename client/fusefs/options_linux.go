//go:build linux

package fusefs

import (
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"
)

// errnoNoAttr is the platform-standard errno returned when an extended
// attribute does not exist on Linux (ENODATA, aliased as ENOATTR in glibc).
const errnoNoAttr = syscall.ENODATA

func platformMountOptions(opts Options) []string { return nil }

// platformDirOpenFlags returns FUSE open flags for directories on Linux.
// FOPEN_CACHE_DIR (Linux 4.20+ / FUSE 7.28+) caches readdir results in the
// kernel page cache; mutations through FUSE auto-invalidate the directory and
// external layer changes (rebase/switch/restore) explicitly invalidate via
// NotifyContent(0, 0).
func platformDirOpenFlags(opts Options) uint32 {
	if opts.DisableDirCache {
		return 0
	}
	return fuse.FOPEN_CACHE_DIR | fuse.FOPEN_KEEP_CACHE
}

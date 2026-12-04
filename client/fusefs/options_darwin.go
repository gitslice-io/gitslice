//go:build darwin

package fusefs

import (
	"strings"
	"syscall"
)

// errnoNoAttr is the platform-standard errno returned when an extended
// attribute does not exist on Darwin.
const errnoNoAttr = syscall.ENOATTR

// platformMountOptions are macFUSE's options for a workspace: Finder's
// AppleDouble (._*) and .DS_Store files and Apple's extended attributes would
// otherwise turn up as local edits. The volume is named after the slice
// (Finder treats ":" and "/" as separators, so they become spaces).
func platformMountOptions(opts Options) []string {
	options := []string{"noappledouble", "noapplexattr"}
	if opts.FsName != "" {
		options = append(options, "volname="+strings.NewReplacer(":", " ", "/", " ", ",", " ").Replace(opts.FsName))
	}
	return options
}

// platformDirOpenFlags returns FUSE open flags for directories on Darwin.
// macFUSE speaks FUSE protocol 7.19 and does not support Linux's 7.28+
// FOPEN_CACHE_DIR flag; leaving it unset avoids flag misinterpretation.
func platformDirOpenFlags(opts Options) uint32 { return 0 }

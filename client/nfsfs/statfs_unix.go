//go:build linux || darwin

package nfsfs

import (
	"os"
	"syscall"
)

const noFollowFlag = syscall.O_NOFOLLOW

func statNlinkOwner(info os.FileInfo) (nlink, uid, gid uint32, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, false
	}
	return uint32(st.Nlink), st.Uid, st.Gid, true
}

func localFSStat(path string) (tbytes, fbytes, abytes, tfiles, ffiles, afiles uint64, ok bool) {
	if path == "" {
		path = "/"
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, 0, 0, 0, 0, false
	}
	bsize := uint64(st.Bsize)
	if bsize == 0 {
		bsize = 4096
	}
	tbytes = uint64(st.Blocks) * bsize
	fbytes = uint64(st.Bfree) * bsize
	abytes = uint64(st.Bavail) * bsize
	tfiles = uint64(st.Files)
	ffiles = uint64(st.Ffree)
	afiles = uint64(st.Ffree)
	return tbytes, fbytes, abytes, tfiles, ffiles, afiles, true
}

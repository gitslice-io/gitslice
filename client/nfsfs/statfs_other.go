//go:build !linux && !darwin

package nfsfs

import "os"

const noFollowFlag = 0

func statNlinkOwner(_ os.FileInfo) (nlink, uid, gid uint32, ok bool) {
	return 0, 0, 0, false
}

func localFSStat(_ string) (tbytes, fbytes, abytes, tfiles, ffiles, afiles uint64, ok bool) {
	return 0, 0, 0, 0, 0, 0, false
}

//go:build linux

package warmcache

import (
	"os"
	"syscall"
)

func fileStatIdentity(info os.FileInfo) (ino uint64, ctimeNS int64) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0
	}
	return st.Ino, st.Ctim.Nano()
}

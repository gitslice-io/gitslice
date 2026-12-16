//go:build !linux && !darwin

package warmcache

import "os"

func fileStatIdentity(_ os.FileInfo) (ino uint64, ctimeNS int64) {
	return 0, 0
}

//go:build unix

package checkexec

import (
	"os"
	"syscall"
)

type cacheFileLock struct {
	file *os.File
}

// tryLockCacheSlot acquires a non-blocking exclusive flock on lockPath so
// concurrent runner processes on the same host never stage the same cache
// slot directory simultaneously. The kernel releases the lock automatically
// if the owning process exits or crashes.
func tryLockCacheSlot(lockPath string) (*cacheFileLock, bool) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, false
	}
	return &cacheFileLock{file: f}, true
}

func (l *cacheFileLock) Unlock() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

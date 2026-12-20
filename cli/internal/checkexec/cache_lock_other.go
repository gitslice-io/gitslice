//go:build !unix

package checkexec

type cacheFileLock struct{}

func tryLockCacheSlot(string) (*cacheFileLock, bool) {
	return &cacheFileLock{}, true
}

func (*cacheFileLock) Unlock() {}

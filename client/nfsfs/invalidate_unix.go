//go:build darwin || linux

package nfsfs

import (
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	clientFlushWorkers = 8
	clientFlushTimeout = 2 * time.Second
)

// osFlushClientCache forces the local OS NFSv3 client to immediately
// revalidate its cached vnodes, UBC/page cache, and directory/negative
// namecache entries for the given repository paths without waiting for
// actimeo to expire.
//
// Each path is touched via utimensat(parentFD, name, UTIME_NOW, AT_SYMLINK_NOFOLLOW)
// inside an os.Root confined to dir, so intermediate and leaf symlinks are
// never followed and handleSetAttr only updates in-memory server timestamps
// (never materializing or mutating lazyfs).
func osFlushClientCache(dir string, paths []string) {
	if dir == "" || len(paths) == 0 {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()

	// Sort deeper paths before parents so stale child vnodes are evicted before
	// parent directory caches are refreshed.
	ordered := make([]string, len(paths))
	copy(ordered, paths)
	sort.Slice(ordered, func(i, j int) bool {
		di := strings.Count(ordered[i], "/")
		dj := strings.Count(ordered[j], "/")
		if di != dj {
			return di > dj
		}
		return ordered[i] < ordered[j]
	})

	flushOne := func(repoPath string) {
		p := normalizeRepoPath(repoPath)
		if p == "/" {
			f, err := root.Open(".")
			if err != nil {
				return
			}
			defer f.Close()
			if sc, err := f.SyscallConn(); err == nil {
				_ = sc.Control(func(fd uintptr) {
					_ = unix.UtimesNanoAt(int(fd), ".", nil, 0)
				})
			}
			return
		}
		rel := strings.TrimPrefix(p, "/")
		parentRel := path.Dir(rel)
		baseName := path.Base(rel)
		if baseName == "" || baseName == "." || baseName == ".." {
			return
		}
		f, err := root.Open(parentRel)
		if err != nil {
			return
		}
		defer f.Close()
		if sc, err := f.SyscallConn(); err == nil {
			_ = sc.Control(func(fd uintptr) {
				_ = unix.UtimesNanoAt(int(fd), baseName, nil, unix.AT_SYMLINK_NOFOLLOW)
			})
		}
	}

	if len(ordered) <= 4 {
		for _, p := range ordered {
			flushOne(p)
		}
		return
	}

	deadline := time.Now().Add(clientFlushTimeout)
	workers := clientFlushWorkers
	if len(ordered) < workers {
		workers = len(ordered)
	}
	ch := make(chan string, len(ordered))
	for _, p := range ordered {
		ch <- p
	}
	close(ch)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for p := range ch {
				if time.Now().After(deadline) {
					return
				}
				flushOne(p)
			}
		}()
	}
	wg.Wait()
}

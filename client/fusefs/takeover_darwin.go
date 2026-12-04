//go:build darwin

package fusefs

import (
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
)

func mountPlatform(dir string, m *mount, root *node, opts Options, gofsOpts *gofs.Options, mountTimeout time.Duration) (*Mounted, error) {
	mounted := &Mounted{
		m:    m,
		root: root,
	}
	mounted.bindLifecycle()
	server, err := mountWithin(mountTimeout, func() (*fuse.Server, error) {
		return gofs.Mount(dir, root, gofsOpts)
	})
	if err != nil {
		mounted.stopBackground()
		return nil, err
	}
	mounted.Server = server
	return mounted, nil
}

// MountFromTakeover is not supported on Darwin/macFUSE because macFUSE ties
// mount lifetime to its mount_macfuse helper and does not support raw /dev/fuse
// descriptor takeover.
func MountFromTakeover(dir string, fuseFD int, state []byte, layer *lazyfs.FS, fetcher Fetcher, opts Options) (*Mounted, error) {
	return nil, ErrTakeoverUnsupported
}

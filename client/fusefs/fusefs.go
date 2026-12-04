//go:build linux || darwin

// Package fusefs serves a lazy workspace (package lazyfs) as a FUSE file
// system (design/30_lazy_workspaces.md). Listings and attributes come from the
// workspace's layers with no network; a base file's content is fetched on first
// open by the Fetcher and read from the local cache after that.
//
// Writes go to the workspace's local layer and nowhere else; nothing here
// talks to a server except the Fetcher, which only reads. With ReadOnly, the
// kernel refuses every write.
package fusefs

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
)

// Fetcher makes a base file's content readable on this machine.
type Fetcher interface {
	// Fetch returns the path of a local file holding the content of the base
	// file at p, fetching it if needed (and, if it likes, files next to it).
	// fetched reports whether it had to fetch.
	Fetch(ctx context.Context, p string, attr lazyfs.Attr) (local string, fetched bool, err error)
}

// Default tuning constants for FUSE mounts. Long kernel cache TTLs are safe
// because local mutations pass through kernel VFS directly and external layer
// changes (rebase, switch, restore) proactively invalidate via the async
// invalidation queue.
const (
	// DefaultMountTimeout is long enough for a driver that asks to be approved
	// and for a slow first mount, and short enough to be an answer.
	DefaultMountTimeout        = 30 * time.Second
	DefaultEntryTimeout        = 1 * time.Hour
	DefaultAttrTimeout         = 1 * time.Hour
	DefaultNegativeTimeout     = 1 * time.Hour
	DefaultMaxBackground       = 64
	DefaultCongestionThreshold = 48
	DefaultMaxWrite            = 1 << 20 // 1 MiB
)

// Options configure a mount.
type Options struct {
	// FsName is the source shown in the mount table, such as
	// "gitslice:acme/app".
	FsName string
	UID    uint32
	GID    uint32
	Debug  bool
	// ReadOnly mounts read-only.
	ReadOnly bool
	// GsDir, when set, is served at /.gs: the workspace state the gs CLI reads
	// and writes, kept on local disk outside the layers.
	GsDir string
	// MountTimeout is how long to wait for the kernel to bring the mount up;
	// zero means DefaultMountTimeout. A FUSE driver that is installed but not
	// allowed to load (macFUSE before its system extension is approved) makes
	// the mount call wait, not fail.
	MountTimeout time.Duration

	// Kernel cache TTLs. Zero uses the default (1 hour); a negative duration
	// explicitly disables caching (0s) for that class.
	EntryTimeout    time.Duration
	AttrTimeout     time.Duration
	NegativeTimeout time.Duration

	// FUSE kernel queue depth and request sizing. Zero selects defaults
	// (MaxBackground=64, CongestionThreshold=3/4*MaxBackground (48),
	// MaxWrite=1 MiB).
	MaxBackground       int
	CongestionThreshold int
	MaxWrite            int

	// DisableDirCache disables FOPEN_CACHE_DIR directory caching on Linux.
	DisableDirCache bool
	// DisableSymlinkCache disables FUSE_CAP_CACHE_SYMLINKS kernel symlink
	// caching.
	DisableSymlinkCache bool

	// SlowRequestThreshold and OnSlowRequest configure an optional request
	// stall watchdog. When both are set, any in-flight FUSE request exceeding
	// SlowRequestThreshold triggers OnSlowRequest once.
	SlowRequestThreshold time.Duration
	OnSlowRequest        func(InFlightRequest)
}

// ErrMountTimeout is a mount that did not come up in time.
var ErrMountTimeout = errors.New("the mount did not come up in time")

// mountWithin runs mount and waits at most timeout for it. A mount that comes
// up after the wait is unmounted again: nobody is serving it.
func mountWithin(timeout time.Duration, mount func() (*fuse.Server, error)) (*fuse.Server, error) {
	type outcome struct {
		server *fuse.Server
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		server, err := mount()
		done <- outcome{server, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-done:
		return result.server, result.err
	case <-timer.C:
		go func() {
			if late := <-done; late.err == nil && late.server != nil {
				_ = late.server.Unmount()
			}
		}()
		return nil, ErrMountTimeout
	}
}

// Stats count what a mount has done.
type Stats struct {
	Opens     int64
	Fetches   int64 // opens that had to fetch content
	Errors    int64
	LastError string
}

// Mounted is a live mount.
type Mounted struct {
	Server *fuse.Server
	m      *mount
	root   *node

	session *devFuseSession

	invalMu    sync.Mutex
	inval      *invalQueue
	invalLimit int
	stopped    bool

	onNotifyEntry   func(parent *gofs.Inode, name string)
	onNotifyContent func(child *gofs.Inode)
}

func (m *Mounted) bindLifecycle() {
	if m == nil {
		return
	}
	if m.m != nil {
		if !m.m.setOnRootForget(m.stopBackground) {
			// Root was already forgotten; do not spawn an invalidator.
			m.stopBackground()
			return
		}
	}
	m.ensureInvalidator()
}

func (m *Mounted) stopBackground() {
	if m == nil {
		return
	}
	m.stopInvalidator()
	if m.m != nil {
		m.m.stopBackground()
	}
}

// Unmount unmounts the filesystem and shuts down background workers. It is
// idempotent and works uniformly for both Mount and MountFromTakeover. If
// unmounting fails (e.g. EBUSY), background workers remain alive so the still-
// mounted filesystem continues processing invalidations and stall checks.
func (m *Mounted) Unmount() error {
	if m == nil {
		return nil
	}
	if m.session != nil {
		if err := m.session.unmount(); err != nil {
			return err
		}
		m.stopBackground()
		return nil
	}
	if m.Server != nil {
		if err := m.Server.Unmount(); err != nil {
			return err
		}
		m.stopBackground()
		return nil
	}
	m.stopBackground()
	return nil
}

// Wait blocks until the mount's FUSE server loop exits and then stops
// background workers.
func (m *Mounted) Wait() {
	if m == nil {
		return
	}
	if m.session != nil {
		m.session.wait()
	} else if m.Server != nil {
		m.Server.Wait()
	}
	m.stopBackground()
}

// Stats returns the mount's counters.
func (m *Mounted) Stats() Stats {
	if m == nil || m.m == nil {
		return Stats{}
	}
	m.m.mu.Lock()
	last := m.m.lastError
	m.m.mu.Unlock()
	return Stats{Opens: m.m.opens.Load(), Fetches: m.m.fetches.Load(), Errors: m.m.errors.Load(), LastError: last}
}

type mount struct {
	layer   *lazyfs.FS
	fetcher Fetcher
	opts    Options
	started time.Time
	gs      gofs.InodeEmbedder // served at /.gs, or nil

	opens   atomic.Int64
	fetches atomic.Int64
	errors  atomic.Int64

	access   *AccessTracker
	inflight *inflightTracker
	inodes   *inodeTracker

	genSeq     atomic.Uint64
	rootGen    atomic.Uint64
	genMu      sync.RWMutex
	pathGen    map[string]uint64
	subtreeGen map[string]uint64

	mu            sync.Mutex
	lastError     string
	onRootForget  func()
	rootForgotten bool
}

func (m *mount) setOnRootForget(fn func()) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	already := m.rootForgotten
	if !already {
		m.onRootForget = fn
	}
	m.mu.Unlock()
	if already && fn != nil {
		fn()
	}
	return !already
}

func newMountState(layer *lazyfs.FS, fetcher Fetcher, opts Options) (*mount, error) {
	m := &mount{
		layer:    layer,
		fetcher:  fetcher,
		opts:     opts,
		started:  time.Now(),
		access:   NewAccessTracker(DefaultMaxTrackedPIDs),
		inflight: newInflightTracker(opts.SlowRequestThreshold, opts.OnSlowRequest),
		inodes:   newInodeTracker(),
	}
	m.rootGen.Store(1)
	m.genSeq.Store(1)
	if opts.GsDir != "" {
		gs, err := gofs.NewLoopbackRoot(opts.GsDir)
		if err != nil {
			m.stopBackground()
			return nil, err
		}
		m.gs = gs
	}
	return m, nil
}

func (m *mount) stopBackground() {
	if m == nil {
		return
	}
	if m.inflight != nil {
		m.inflight.stop()
	}
}

func resolveTTL(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	if d < 0 {
		return 0
	}
	return d
}

func buildGoFSOptions(opts Options) *gofs.Options {
	entryTimeout := resolveTTL(opts.EntryTimeout, DefaultEntryTimeout)
	attrTimeout := resolveTTL(opts.AttrTimeout, DefaultAttrTimeout)
	negativeTimeout := resolveTTL(opts.NegativeTimeout, DefaultNegativeTimeout)

	maxBackground := opts.MaxBackground
	if maxBackground <= 0 {
		maxBackground = DefaultMaxBackground
	}
	congestionThreshold := opts.CongestionThreshold
	if congestionThreshold <= 0 {
		congestionThreshold = maxBackground * 3 / 4
		if congestionThreshold <= 0 {
			congestionThreshold = 1
		}
	}
	if congestionThreshold > maxBackground {
		congestionThreshold = maxBackground
	}
	maxWrite := opts.MaxWrite
	if maxWrite <= 0 {
		maxWrite = DefaultMaxWrite
	}

	mountOptions := platformMountOptions(opts)
	if opts.ReadOnly {
		mountOptions = append(mountOptions, "ro")
	}

	// ExplicitDataCacheControl asks Linux not to auto-invalidate cached file
	// pages on mtime/size ticks (it is a no-op on Darwin). WritebackCache is
	// intentionally NOT enabled because gs status/diff/create hashes backing
	// local files directly on disk via lazyfs.Edits() and would miss unflushed
	// dirty pages in kernel writeback cache (and macOS FUSE implementations
	// have O_APPEND/size-consistency caveats under writeback caching).
	return &gofs.Options{
		MountOptions: fuse.MountOptions{
			FsName:                   opts.FsName,
			Name:                     "gitslice",
			Options:                  mountOptions,
			Debug:                    opts.Debug,
			ExplicitDataCacheControl: true,
			EnableSymlinkCaching:     !opts.DisableSymlinkCache,
			MaxBackground:            maxBackground,
			CongestionThreshold:      congestionThreshold,
			MaxWrite:                 maxWrite,
		},
		EntryTimeout:    &entryTimeout,
		AttrTimeout:     &attrTimeout,
		NegativeTimeout: &negativeTimeout,
		UID:             opts.UID,
		GID:             opts.GID,
	}
}

// Mount serves layer at dir until the returned mount is unmounted or detached.
func Mount(dir string, layer *lazyfs.FS, fetcher Fetcher, opts Options) (*Mounted, error) {
	m, err := newMountState(layer, fetcher, opts)
	if err != nil {
		return nil, err
	}
	gofsOpts := buildGoFSOptions(opts)
	root := &node{m: m}
	mountTimeout := opts.MountTimeout
	if mountTimeout <= 0 {
		mountTimeout = DefaultMountTimeout
	}
	mounted, err := mountPlatform(dir, m, root, opts, gofsOpts, mountTimeout)
	if err != nil {
		m.stopBackground()
		return nil, err
	}
	return mounted, nil
}

// Probe finds out whether FUSE works here: it mounts an empty folder at a
// temporary mount point and unmounts it again. It returns ErrMountTimeout when
// the mount does not come up in time, which is what a driver that is installed
// but not approved to load looks like.
func Probe(timeout time.Duration) error {
	source, err := os.MkdirTemp("", "gs-fuse-probe-src-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(source)
	point, err := os.MkdirTemp("", "gs-fuse-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(point)
	root, err := gofs.NewLoopbackRoot(source)
	if err != nil {
		return err
	}
	server, err := mountWithin(timeout, func() (*fuse.Server, error) {
		return gofs.Mount(point, root, &gofs.Options{
			MountOptions: fuse.MountOptions{FsName: "gitslice-probe", Name: "gitslice"},
		})
	})
	if err != nil {
		return err
	}
	return server.Unmount()
}

func (m *mount) recordError(pid uint32, p string, err error) {
	if m == nil {
		return
	}
	m.errors.Add(1)
	m.mu.Lock()
	m.lastError = p + ": " + err.Error()
	m.mu.Unlock()
	if m.access != nil {
		m.access.RecordError(pid, p)
	}
}

func (m *mount) recordOpen(pid uint32, p string) {
	if m != nil && m.access != nil {
		m.access.RecordOpen(pid, p)
	}
}

func (m *mount) recordFetch(pid uint32, p string) {
	if m != nil && m.access != nil {
		m.access.RecordFetch(pid, p)
	}
}

func (m *mount) recordRead(pid uint32, p string) {
	if m != nil && m.access != nil {
		m.access.RecordRead(pid, p)
	}
}

func (m *mount) recordWrite(pid uint32, p string) {
	if m != nil && m.access != nil {
		m.access.RecordWrite(pid, p)
	}
}

func (m *mount) recordLookup(pid uint32, p string) {
	if m != nil && m.access != nil {
		m.access.RecordLookup(pid, p)
	}
}

func (m *mount) beginRequest(ctx context.Context, op, p string) func() {
	if m == nil || m.inflight == nil {
		return func() {}
	}
	return m.inflight.begin(ctx, op, p)
}

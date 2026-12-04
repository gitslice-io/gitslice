// Package nfsfs serves a lazy workspace (package lazyfs) over a local,
// kext-less NFSv3 + MOUNTv3 loopback server (RFC 1813 + RFC 5531).
//
// Inspired by Meta's EdenFS macOS architecture, the server binds strictly to
// 127.0.0.1 on an ephemeral TCP port and multiplexes MOUNTv3 and NFSv3 over the
// same socket, avoiding portmap/rpcbind and requiring no kernel extensions.
package nfsfs

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

// Fetcher makes a base file's content readable on this machine.
// Its signature matches fusefs.Fetcher so mountd can share one Fetcher across
// both backends.
type Fetcher interface {
	Fetch(ctx context.Context, p string, attr lazyfs.Attr) (local string, fetched bool, err error)
}

// Options configure a local NFSv3 loopback server and mount.
type Options struct {
	// FsName identifies the mounted workspace, such as "gitslice:acme/app".
	FsName string
	UID    uint32
	GID    uint32
	Debug  bool
	// ReadOnly refuses all mutating NFSv3 operations with NFS3ERR_ROFS and
	// mounts the filesystem read-only.
	ReadOnly bool
	// GsDir, when set, is exposed at /.gs as a confined local passthrough
	// directory for workspace state (e.g. .gs/workspace.json).
	GsDir string
	// MountTimeout bounds how long Mount waits for the OS mount command.
	// Zero defaults to DefaultMountTimeout.
	MountTimeout time.Duration
	// AttrCacheTimeout sets the NFS client attribute cache timeout (actimeo).
	// Zero defaults to DefaultAttrCacheTimeout; negative disables attribute
	// caching (noac).
	AttrCacheTimeout time.Duration
	// SyncWrites forces an fsync(2) on every NFSv3 FILE_SYNC WRITE and COMMIT
	// RPC. Disabled by default for local loopback mounts where writes already
	// land in the local host's unified buffer cache (matching fusefs Flush
	// semantics and avoiding multi-millisecond APFS fsync latency per file).
	SyncWrites bool
}

const (
	// DefaultMountTimeout is the default timeout waiting for mount_nfs/mount.
	DefaultMountTimeout = 30 * time.Second
	// DefaultAttrCacheTimeout is the default NFS client attribute cache TTL.
	DefaultAttrCacheTimeout = 30 * time.Second
	// DefaultProbeTimeout is the timeout used by Probe().
	DefaultProbeTimeout = 10 * time.Second
)

var (
	// ErrMountTimeout is returned when the OS NFS mount command does not finish in time.
	ErrMountTimeout = errors.New("the NFS mount did not come up in time")
	// ErrUnsupported is returned when OS NFS loopback mounting is unsupported.
	ErrUnsupported = errors.New("unprivileged NFS loopback mount is not supported on this OS")
)

// Stats summarize activity on a Server or Mounted workspace.
type Stats struct {
	Opens     int64
	Fetches   int64
	Errors    int64
	LastError string
}

// Server is a running pure-Go loopback NFSv3 + MOUNTv3 TCP server over lazyfs.
type Server struct {
	layer         *lazyfs.FS
	fetcher       Fetcher
	opts          Options
	exportPath    string
	noAppleDouble bool
	started       time.Time
	fsid          uint64
	writeVerf     [nfs3WriteVerfSize]byte

	gsRoot *os.Root
	gsDir  string

	// nsMu serializes namespace mutations + handleTable updates against
	// concurrent LOOKUP/READDIR/READDIRPLUS snapshots (never held across
	// Fetcher.Fetch or READ/WRITE file I/O).
	nsMu    sync.RWMutex
	handles *handleTable

	ln     net.Listener
	port   int
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	done   chan struct{}

	connsMu sync.Mutex
	conns   map[net.Conn]struct{}

	mountsMu     sync.Mutex
	activeMounts []activeMount
	onUmnt       func(dirpath string)

	opens   atomic.Int64
	fetches atomic.Int64
	errors  atomic.Int64

	errMu     sync.Mutex
	lastError string

	closeOnce sync.Once
	closeErr  error
}

// Serve starts a loopback-only (127.0.0.1:0) NFSv3 + MOUNTv3 server backed by
// layer without invoking the OS mount command.
func Serve(layer *lazyfs.FS, fetcher Fetcher, opts Options) (*Server, error) {
	return serve(layer, fetcher, opts, false)
}

func serve(layer *lazyfs.FS, fetcher Fetcher, opts Options, noAppleDouble bool) (*Server, error) {
	if layer == nil {
		return nil, errors.New("nfsfs: layer must not be nil")
	}

	var gsRoot *os.Root
	var gsDir string
	if opts.GsDir != "" {
		var err error
		gsRoot, gsDir, err = openGsRoot(opts.GsDir)
		if err != nil {
			return nil, err
		}
	}

	// Strictly bind to IPv4 loopback only so the server is never exposed on
	// any external network interface.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		if gsRoot != nil {
			_ = gsRoot.Close()
		}
		return nil, fmt.Errorf("nfsfs: listen 127.0.0.1:0: %w", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		_ = ln.Close()
		if gsRoot != nil {
			_ = gsRoot.Close()
		}
		return nil, errors.New("nfsfs: listener did not bind to loopback")
	}

	started := time.Now().UTC()
	var writeVerf [nfs3WriteVerfSize]byte
	if _, err := rand.Read(writeVerf[:]); err != nil {
		binary.BigEndian.PutUint64(writeVerf[:], uint64(started.UnixNano()))
	}
	var fsidBytes [8]byte
	if _, err := rand.Read(fsidBytes[:]); err != nil {
		binary.BigEndian.PutUint64(fsidBytes[:], uint64(tcpAddr.Port)^0x67736e6673)
	}
	fsid := binary.BigEndian.Uint64(fsidBytes[:])
	if fsid == 0 {
		fsid = 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		layer:         layer,
		fetcher:       fetcher,
		opts:          opts,
		exportPath:    exportPathFor(opts.FsName),
		noAppleDouble: noAppleDouble,
		started:       started,
		fsid:          fsid,
		writeVerf:     writeVerf,
		gsRoot:        gsRoot,
		gsDir:         gsDir,
		handles:       newHandleTable(gsRoot != nil, started),
		ln:            ln,
		port:          tcpAddr.Port,
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
		conns:         make(map[net.Conn]struct{}),
	}

	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || s.ctx.Err() != nil {
				return
			}
			s.debugf("accept error: %v", err)
			continue
		}
		if !s.trackConn(conn) {
			_ = conn.Close()
			return
		}
		s.wg.Add(1)
		go s.serveConn(conn)
	}
}

func (s *Server) trackConn(c net.Conn) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Server) untrackConn(c net.Conn) {
	s.connsMu.Lock()
	delete(s.conns, c)
	s.connsMu.Unlock()
}

func (s *Server) setOnUmnt(fn func(dirpath string)) {
	s.mountsMu.Lock()
	s.onUmnt = fn
	s.mountsMu.Unlock()
}

// Addr returns the loopback "127.0.0.1:<port>" address the server listens on.
func (s *Server) Addr() string {
	return s.ln.Addr().String()
}

// Port returns the ephemeral TCP port bound on 127.0.0.1.
func (s *Server) Port() int {
	return s.port
}

// ExportPath returns the MOUNTv3 exported path accepted by this server.
func (s *Server) ExportPath() string {
	return s.exportPath
}

// Stats returns the server's activity counters.
func (s *Server) Stats() Stats {
	s.errMu.Lock()
	last := s.lastError
	s.errMu.Unlock()
	return Stats{
		Opens:     s.opens.Load(),
		Fetches:   s.fetches.Load(),
		Errors:    s.errors.Load(),
		LastError: last,
	}
}

// Invalidate bumps ctime/mtime floors and directory cookie verifiers for p
// (and its parent directory, plus descendants when p is a directory) and evicts
// handles whose backing objects vanished or changed type so NFS clients
// immediately refresh cached attributes, pages, and listings.
func (s *Server) Invalidate(p string) {
	if s == nil {
		return
	}
	s.InvalidatePaths([]string{p})
}

// InvalidatePaths invalidates multiple repository paths at once.
func (s *Server) InvalidatePaths(paths []string) {
	_ = s.invalidatePaths(paths)
}

func (s *Server) invalidatePaths(paths []string) []string {
	if s == nil || len(paths) == 0 {
		return nil
	}
	return s.handles.invalidateRepo(paths, func(p string) (lazyfs.Kind, bool) {
		attr, err := s.layer.Stat(p)
		if err != nil {
			return 0, false
		}
		return attr.Kind, true
	})
}

// Close stops accepting new connections, closes active client sockets, waits
// for in-flight RPCs to drain, and releases resources.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.cancel()
		err := s.ln.Close()
		if errors.Is(err, net.ErrClosed) {
			err = nil
		}
		s.connsMu.Lock()
		for c := range s.conns {
			_ = c.Close()
		}
		s.connsMu.Unlock()
		s.wg.Wait()
		if s.gsRoot != nil {
			if gerr := s.gsRoot.Close(); gerr != nil && err == nil {
				err = gerr
			}
		}
		s.closeErr = err
		close(s.done)
	})
	return s.closeErr
}

// Wait blocks until the server has completely shut down.
func (s *Server) Wait() {
	if s == nil {
		return
	}
	<-s.done
}

func (s *Server) recordError(p string, err error) {
	s.errors.Add(1)
	s.errMu.Lock()
	s.lastError = p + ": " + err.Error()
	s.errMu.Unlock()
}

func (s *Server) debugf(format string, args ...any) {
	if s.opts.Debug {
		log.Printf("nfsfs: "+format, args...)
	}
}

// Mounted represents a live OS NFS mount backed by a local loopback Server.
type Mounted struct {
	Server *Server
	dir    string

	unmounting  atomic.Bool
	unmountOnce sync.Once
	unmountErr  error
}

// Mount starts a local loopback NFSv3/MOUNTv3 server and mounts it at dir via
// the host OS NFS mount utility (mount_nfs on macOS, mount -t nfs on Linux).
func Mount(dir string, layer *lazyfs.FS, fetcher Fetcher, opts Options) (*Mounted, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("nfsfs: mountpoint %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("nfsfs: mountpoint %q is not a directory", dir)
	}

	server, err := serve(layer, fetcher, opts, suppressAppleDouble())
	if err != nil {
		return nil, err
	}

	timeout := opts.MountTimeout
	if timeout <= 0 {
		timeout = DefaultMountTimeout
	}

	mountDone := make(chan error, 1)
	mountCtx, mountCancel := context.WithTimeout(context.Background(), timeout)
	defer mountCancel()

	go func() {
		mountDone <- osMount(mountCtx, dir, server.Port(), server.ExportPath(), opts)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case merr := <-mountDone:
		if merr != nil {
			_ = server.Close()
			return nil, merr
		}
	case <-timer.C:
		mountCancel()
		go func() {
			if lateErr := <-mountDone; lateErr == nil {
				uCtx, uCancel := context.WithTimeout(context.Background(), 10*time.Second)
				_ = osUnmount(uCtx, dir)
				uCancel()
			}
			_ = server.Close()
		}()
		return nil, ErrMountTimeout
	}

	m := &Mounted{
		Server: server,
		dir:    dir,
	}

	// If an external `umount <dir>` occurs, macOS sends MOUNTPROC3_UMNT; shut
	// down the server cleanly once the kernel mount table confirms unmount so
	// Wait() returns just like fusefs.Mounted.Wait().
	server.setOnUmnt(func(_ string) {
		for i := 0; i < 10; i++ {
			if !osIsMounted(dir) {
				_ = server.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	return m, nil
}

// Addr returns the loopback "127.0.0.1:<port>" address of the backing server.
func (m *Mounted) Addr() string {
	if m == nil || m.Server == nil {
		return ""
	}
	return m.Server.Addr()
}

// Dir returns the mounted filesystem directory path.
func (m *Mounted) Dir() string {
	if m == nil {
		return ""
	}
	return m.dir
}

// Invalidate bumps attributes/verifiers for p and its parent directory so the
// kernel NFS client re-fetches cached metadata and file data immediately.
func (m *Mounted) Invalidate(p string) {
	if m == nil || m.Server == nil {
		return
	}
	m.InvalidatePaths([]string{p})
}

// InvalidatePaths invalidates multiple repository paths at once and flushes
// the local OS NFS client's cached vnodes/dentries for affected tracked paths.
func (m *Mounted) InvalidatePaths(paths []string) {
	if m == nil || m.Server == nil || len(paths) == 0 {
		return
	}
	affected := m.Server.invalidatePaths(paths)
	if len(affected) == 0 || m.dir == "" || m.Server.opts.ReadOnly || m.unmounting.Load() {
		return
	}
	osFlushClientCache(m.dir, affected)
}

// Stats returns the mount's activity counters.
func (m *Mounted) Stats() Stats {
	if m == nil || m.Server == nil {
		return Stats{}
	}
	return m.Server.Stats()
}

// Unmount unmounts the OS NFS filesystem while the server is still alive (so
// dirty writes and UMNT complete cleanly) and then shuts down the TCP server.
func (m *Mounted) Unmount() error {
	if m == nil {
		return nil
	}
	m.unmountOnce.Do(func() {
		m.unmounting.Store(true)
		if m.Server != nil {
			m.Server.setOnUmnt(nil)
		}
		ctx, cancel := context.WithTimeout(context.Background(), DefaultMountTimeout)
		defer cancel()
		uerr := osUnmount(ctx, m.dir)
		var serr error
		if m.Server != nil {
			serr = m.Server.Close()
		}
		if uerr != nil {
			m.unmountErr = uerr
		} else {
			m.unmountErr = serr
		}
	})
	return m.unmountErr
}

// Wait blocks until the mount has been unmounted and the server has stopped.
func (m *Mounted) Wait() {
	if m == nil || m.Server == nil {
		return
	}
	m.Server.Wait()
}

// Probe verifies whether unprivileged loopback NFS mounting works on this host
// by mounting an empty lazy workspace at a temporary directory and immediately
// unmounting it.
func Probe() error {
	return ProbeTimeout(DefaultProbeTimeout)
}

// ProbeTimeout runs Probe with a custom mount timeout.
func ProbeTimeout(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	localDir, err := os.MkdirTemp("", "gs-nfs-probe-local-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(localDir)

	mountDir, err := os.MkdirTemp("", "gs-nfs-probe-mnt-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(mountDir)

	manifest, err := lazyfs.NewManifest("probe", nil)
	if err != nil {
		return err
	}
	layer, err := lazyfs.Open(localDir, manifest, nil, lazyfs.Options{NoSync: true})
	if err != nil {
		return err
	}
	defer layer.Close()

	mounted, err := Mount(mountDir, layer, nil, Options{
		FsName:           "gitslice-probe",
		UID:              uint32(os.Getuid()),
		GID:              uint32(os.Getgid()),
		ReadOnly:         true,
		MountTimeout:     timeout,
		AttrCacheTimeout: time.Second,
	})
	if err != nil {
		return err
	}
	return mounted.Unmount()
}

// Available reports whether unprivileged loopback NFS mounting works on the
// current host.
func Available() bool {
	return Probe() == nil
}

func exportPathFor(fsName string) string {
	if fsName == "" {
		return "/"
	}
	var b strings.Builder
	b.Grow(len(fsName) + 1)
	b.WriteByte('/')
	prevSlash := true
	for i := 0; i < len(fsName); i++ {
		c := fsName[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.':
			b.WriteByte(c)
			prevSlash = false
		case c == '/' || c == ':':
			if !prevSlash {
				b.WriteByte('/')
				prevSlash = true
			}
		default:
			b.WriteByte('_')
			prevSlash = false
		}
	}
	res := path.Clean(b.String())
	if res == "" || res == "." || !strings.HasPrefix(res, "/") {
		return "/"
	}
	for _, seg := range strings.Split(res, "/") {
		if seg == ".." || seg == "." {
			return "/"
		}
	}
	return res
}

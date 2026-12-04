package cli

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/internal/mountd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type (
	mountRecord         = mountd.Record
	mountControlRequest = mountd.ControlRequest
	mountControlReply   = mountd.ControlReply
	mountResolution     = mountd.Resolution
	mountdRequest       = mountd.SupervisorRequest
	mountdReply         = mountd.SupervisorReply
)

var (
	errInvalidMountID      = mountd.ErrInvalidID
	errMountUnreachable    = mountd.ErrUnreachable
	maxMountRuntimeDirLen  = mountd.MaxRuntimeDirLen
	isValidMountID         = mountd.IsValidID
	validateMountID        = mountd.ValidateID
	newMountID             = mountd.NewID
	prefetchEntries        = mountd.PrefetchEntries
	manifestFileCount      = mountd.ManifestFileCount
	writeManifest          = mountd.WriteManifest
	readManifest           = mountd.ReadManifest
	manifestEntries        = mountd.ManifestEntries
	lazyWorkspaceID        = mountd.LazyWorkspaceID
	multisetFileHash       = mountd.MultisetFileHash
	manifestDigest         = mountd.ManifestDigest
	editFingerprint        = mountd.EditFingerprint
	populateReplyBaseFiles = mountd.PopulateReplyBaseFiles
	serveMountControl      = mountd.ServeMountControl
	isMounted              = mountd.IsMounted
	forceUnmount           = mountd.ForceUnmount
	callMountd             = mountd.CallSupervisor
)

func (r Runner) mountsRoot() string {
	if dataHome := r.Getenv("XDG_DATA_HOME"); dataHome != "" && r.Home == "" {
		return filepath.Join(dataHome, "gitslice", "mounts")
	}
	return filepath.Join(r.homeDir(), ".local", "share", "gitslice", "mounts")
}

func (r Runner) mountRuntimeDir() string {
	return mountd.RuntimeDir(r.Home, r.homeDir(), r.Env, r.Getenv)
}

func (r Runner) mountStateDir(id string) string {
	return mountd.StateDir(r.mountsRoot(), id)
}

func (r Runner) mountGsDir(id string) string {
	return mountd.GsDir(r.mountsRoot(), id)
}

func (r Runner) mountControlPath(id string) string {
	return mountd.ControlPath(r.mountRuntimeDir(), id)
}

func (r Runner) mountSupervisorSocket() string {
	return mountd.SupervisorSocket(r.mountRuntimeDir(), r.mountsRoot())
}

func (r Runner) readMountRecord(id string) (mountRecord, error) {
	return mountd.ReadRecord(r.mountsRoot(), id)
}

func (r Runner) writeMountRecord(rec mountRecord) error {
	return mountd.WriteRecord(r.mountsRoot(), rec)
}

func (r Runner) mountRecords() ([]mountRecord, error) {
	return mountd.Records(r.mountsRoot())
}

func (r Runner) findMountRecord(selector string) (mountRecord, error) {
	return mountd.FindRecord(r.mountsRoot(), r.cwd(), selector)
}

func (r Runner) mountManifestPath(id, commitID string) string {
	return mountd.ManifestPath(r.mountsRoot(), id, commitID)
}

func (r Runner) loadMountManifest(rec mountRecord) (*lazyfs.Manifest, error) {
	return mountd.LoadManifest(r.mountsRoot(), rec)
}

func (r Runner) removeStaleManifests(id string, keep ...string) {
	mountd.RemoveStaleManifests(r.mountsRoot(), id, keep...)
}

func (r Runner) callMountDaemon(id string, req mountControlRequest) (mountControlReply, error) {
	return mountd.CallDaemon(r.mountRuntimeDir(), id, req)
}

func (r Runner) listenMountControl(id string) (net.Listener, func()) {
	return mountd.ListenMountControl(r.mountRuntimeDir(), id)
}

// userConfigCache caches UserConfig for mountd's on-demand RPCs and reloads
// automatically whenever ~/.gitslice/config.json (or GS_TOKEN/server env)
// changes on disk.
type userConfigCache struct {
	r Runner

	mu        sync.Mutex
	loaded    bool
	path      string
	envToken  string
	envServer string
	info      os.FileInfo
	size      int64
	modTime   time.Time
	cfg       UserConfig
}

func (c *userConfigCache) get() (UserConfig, error) {
	path := c.r.userConfigPath()
	envToken := strings.TrimSpace(c.r.Getenv("GS_TOKEN"))
	envServer := c.r.envServerAddrOverride()
	info, statErr := os.Stat(path)

	c.mu.Lock()
	defer c.mu.Unlock()

	if statErr == nil {
		if c.loaded &&
			c.path == path &&
			c.envToken == envToken &&
			c.envServer == envServer &&
			c.info != nil &&
			os.SameFile(c.info, info) &&
			c.size == info.Size() &&
			c.modTime.Equal(info.ModTime()) {
			return c.cfg, nil
		}
		cfg, err := c.r.readUserConfig()
		if err != nil {
			return cfg, err
		}
		c.loaded = true
		c.path = path
		c.envToken = envToken
		c.envServer = envServer
		c.info = info
		c.size = info.Size()
		c.modTime = info.ModTime()
		c.cfg = cfg
		return cfg, nil
	}

	if errors.Is(statErr, os.ErrNotExist) && envToken != "" {
		if c.loaded &&
			c.info == nil &&
			c.path == path &&
			c.envToken == envToken &&
			c.envServer == envServer {
			return c.cfg, nil
		}
		cfg, err := c.r.readUserConfig()
		if err != nil {
			return cfg, err
		}
		c.loaded = true
		c.path = path
		c.envToken = envToken
		c.envServer = envServer
		c.info = nil
		c.size = 0
		c.modTime = time.Time{}
		c.cfg = cfg
		return cfg, nil
	}

	return c.r.readUserConfig()
}

func (r Runner) mountEnv(ctx context.Context) mountd.Env {
	cfgCache := &userConfigCache{r: r}
	return mountd.Env{
		Home:             r.Home,
		MountsRoot:       r.mountsRoot(),
		RuntimeDir:       r.mountRuntimeDir(),
		Insecure:         r.Insecure || insecureFromContext(ctx),
		ObjectCache:      r.objectCache,
		PruneObjectCache: r.maybePruneObjectCache,
		DialLazy:         dialLazyReadOnly,
		FetchFiles: func(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache) (int, int64, error) {
			cfg, err := cfgCache.get()
			if err != nil {
				return 0, 0, err
			}
			// mountd.Fetcher already filtered out cached objects before calling FetchFiles.
			return fetchBaseFilesWithOptions(authContext(ctx, cfg), conn, slice, commitID, entries, cache, true)
		},
		WriteLazyWorkspaceInit: r.writeLazyWorkspaceState,
		AuthContext: func(ctx context.Context) (context.Context, error) {
			cfg, err := cfgCache.get()
			if err != nil {
				return nil, err
			}
			return authContext(ctx, cfg), nil
		},
	}
}

func (r Runner) serveMount(ctx context.Context, rec mountRecord, debug bool, ready func()) error {
	return r.mountEnv(ctx).ServeMount(ctx, rec, debug, ready)
}

func (r Runner) attachViaSupervisor(rec mountRecord) error {
	return r.mountEnv(context.Background()).AttachViaSupervisor(rec)
}

func (r Runner) runMountSupervisor(ctx context.Context) error {
	return r.mountEnv(ctx).RunSupervisor(ctx)
}

func (r Runner) runMountSupervisorTakeover(ctx context.Context) error {
	return r.mountEnv(ctx).RunSupervisorWithTakeover(ctx)
}

func fetchBaseFiles(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache) (int, int64, error) {
	return fetchBaseFilesWithOptions(ctx, conn, slice, commitID, entries, cache, false)
}

func fetchBaseFilesWithOptions(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache, skipExistingCheck bool) (int, int64, error) {
	targets := make([]remoteReadTarget, 0, len(entries))
	for _, entry := range entries {
		targets = append(targets, remoteReadTarget{Path: entry.Path, ContentHash: entry.ContentHash, Size: entry.Size})
	}
	tm := NewTransferManager(corev1.NewRepositoryServiceClient(conn), corev1.NewBlobServiceClient(conn), slice, cache)
	res, err := tm.FetchFilesToCache(ctx, TransferFetchRequest{
		CommitID:          commitID,
		Targets:           targets,
		SkipExistingCheck: skipExistingCheck,
		Workers:           1,
	})
	return res.FetchedFiles, res.FetchedBytes, err
}

// fetchConcurrently fetches uncached entries concurrently across workers.
// Callers (such as gs fetch) pre-filter cached entries before calling.
func fetchConcurrently(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache) (int, int64, error) {
	return mountd.FetchConcurrently(ctx, entries, func(ctx context.Context, group []lazyfs.BaseEntry) (int, int64, error) {
		return fetchBaseFilesWithOptions(ctx, conn, slice, commitID, group, cache, true)
	})
}

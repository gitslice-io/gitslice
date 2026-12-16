package mount

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/edgeclient"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// Mutable hooks for mount state inspection, unmounting, and manifest writing
// so unit tests can stub host filesystem/FUSE boundaries cleanly.
var (
	IsMounted     = mountd.IsMounted
	ForceUnmount  = mountd.ForceUnmount
	WriteManifest = mountd.WriteManifest
)

// ListingRetryBackoff paces retries of the listing a new mount fetches.
var ListingRetryBackoff = []time.Duration{250 * time.Millisecond, 750 * time.Millisecond, 2 * time.Second}

// MountsRoot returns the directory where lazy workspace state lives.
func MountsRoot(app clibase.App, deps Deps) string {
	if dataHome := app.Getenv("XDG_DATA_HOME"); dataHome != "" && deps.Home == "" {
		return filepath.Join(dataHome, "gitslice", "mounts")
	}
	return filepath.Join(app.HomeDir(), ".local", "share", "gitslice", "mounts")
}

// RuntimeDir returns the socket runtime directory for mountd IPC.
func RuntimeDir(app clibase.App, deps Deps) string {
	return mountd.RuntimeDir(deps.Home, app.HomeDir(), deps.Env, app.Getenv)
}

// StateDir returns the per-workspace state directory under MountsRoot.
func StateDir(app clibase.App, deps Deps, id string) string {
	return mountd.StateDir(MountsRoot(app, deps), id)
}

// GsDir returns the .gs metadata directory for lazy workspace id.
func GsDir(app clibase.App, deps Deps, id string) string {
	return mountd.GsDir(MountsRoot(app, deps), id)
}

// ControlPath returns the Unix control socket path for workspace id.
func ControlPath(app clibase.App, deps Deps, id string) string {
	return mountd.ControlPath(RuntimeDir(app, deps), id)
}

// SupervisorSocket returns the mount supervisor's control socket path.
func SupervisorSocket(app clibase.App, deps Deps) string {
	return mountd.SupervisorSocket(RuntimeDir(app, deps), MountsRoot(app, deps))
}

// ReadRecord reads mount.json for lazy workspace id.
func ReadRecord(app clibase.App, deps Deps, id string) (mountd.Record, error) {
	return mountd.ReadRecord(MountsRoot(app, deps), id)
}

// WriteRecord persists mount.json for rec.
func WriteRecord(app clibase.App, deps Deps, rec mountd.Record) error {
	return mountd.WriteRecord(MountsRoot(app, deps), rec)
}

// Records returns all lazy workspace mount records on this machine.
func Records(app clibase.App, deps Deps) ([]mountd.Record, error) {
	return mountd.Records(MountsRoot(app, deps))
}

// FindRecord resolves a lazy workspace record by id, mount path, or cwd.
func FindRecord(app clibase.App, deps Deps, selector string) (mountd.Record, error) {
	return mountd.FindRecord(MountsRoot(app, deps), app.Cwd(), selector)
}

// ManifestPath returns the manifest file path for workspace id at commitID.
func ManifestPath(app clibase.App, deps Deps, id, commitID string) string {
	return mountd.ManifestPath(MountsRoot(app, deps), id, commitID)
}

// LoadManifest loads rec's base manifest from disk.
func LoadManifest(app clibase.App, deps Deps, rec mountd.Record) (*lazyfs.Manifest, error) {
	return mountd.LoadManifest(MountsRoot(app, deps), rec)
}

// CallDaemon sends a control request to workspace id's mount daemon.
func CallDaemon(app clibase.App, deps Deps, id string, req mountd.ControlRequest) (mountd.ControlReply, error) {
	return mountd.CallDaemon(RuntimeDir(app, deps), id, req)
}

// ListenControl listens on workspace id's control socket.
func ListenControl(app clibase.App, deps Deps, id string) (net.Listener, func()) {
	return mountd.ListenMountControl(RuntimeDir(app, deps), id)
}

// UserConfigCache caches workspace.UserConfig for mountd's on-demand RPCs and
// reloads automatically whenever ~/.gitslice/config.json (or GS_TOKEN/server env)
// changes on disk.
type UserConfigCache struct {
	app clibase.App

	mu        sync.Mutex
	loaded    bool
	path      string
	envToken  string
	envServer string
	info      os.FileInfo
	size      int64
	modTime   time.Time
	cfg       workspace.UserConfig
}

// NewUserConfigCache creates a UserConfigCache backed by app.
func NewUserConfigCache(app clibase.App) *UserConfigCache {
	return &UserConfigCache{app: app}
}

// Get returns the current user configuration, reloading if the file or env changed.
func (c *UserConfigCache) Get() (workspace.UserConfig, error) {
	path := c.app.UserConfigPath()
	envToken := strings.TrimSpace(c.app.Getenv("GS_TOKEN"))
	envServer := envServerAddrOverride(c.app)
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
		cfg, err := c.app.ReadUserConfig()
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
		cfg, err := c.app.ReadUserConfig()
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

	return c.app.ReadUserConfig()
}

type mountEdgeKey struct {
	serverAddr string
	edgeURL    string
	token      string
	account    string
	slice      string
	commitID   string
	insecure   bool
}

type mountEdgeEntry struct {
	client   *edgeclient.Client
	disabled atomic.Bool
}

type mountEdgePool struct {
	getenv   func(string) string
	insecure bool

	mu      sync.Mutex
	entries map[mountEdgeKey]*mountEdgeEntry
}

func newMountEdgePool(app clibase.App, insecure bool) *mountEdgePool {
	getenv := os.Getenv
	if app != nil {
		getenv = app.Getenv
	}
	return &mountEdgePool{
		getenv:   getenv,
		insecure: insecure,
		entries:  map[mountEdgeKey]*mountEdgeEntry{},
	}
}

func (p *mountEdgePool) lookup(cfg workspace.UserConfig, slice *corev1.SliceRef, commitID string) *mountEdgeEntry {
	if p == nil || slice == nil {
		return nil
	}
	if v := strings.ToLower(strings.TrimSpace(p.getenv("GS_DISABLE_EDGE_READ"))); v == "1" || v == "true" || v == "yes" {
		return nil
	}
	serverAddr := strings.TrimSpace(cfg.ServerAddr)
	token := strings.TrimSpace(cfg.Token)
	account := strings.TrimSpace(slice.GetAccount())
	sliceName := strings.TrimSpace(slice.GetSlice())
	if serverAddr == "" || token == "" || account == "" || sliceName == "" {
		return nil
	}
	edgeURL := strings.TrimSpace(p.getenv("GS_EDGE_URL"))
	key := mountEdgeKey{
		serverAddr: serverAddr,
		edgeURL:    edgeURL,
		token:      token,
		account:    account,
		slice:      sliceName,
		commitID:   strings.TrimSpace(commitID),
		insecure:   p.insecure,
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.entries[key]; ok {
		return entry
	}
	if len(p.entries) >= 32 {
		clear(p.entries)
	}
	client, err := transfer.NewEdgeClient(transfer.EdgeConfig{
		ServerAddr: serverAddr,
		EdgeURL:    edgeURL,
		Token:      token,
		Insecure:   p.insecure,
		SliceRef:   slice,
		CommitID:   key.commitID,
	})
	if err != nil || client == nil {
		return nil
	}
	entry := &mountEdgeEntry{client: client}
	p.entries[key] = entry
	return entry
}

// MountEnv builds a mountd.Env wired to app and deps.
func MountEnv(app clibase.App, deps Deps, ctx context.Context) mountd.Env {
	cfgCache := NewUserConfigCache(app)
	mountsRoot := MountsRoot(app, deps)
	insecure := deps.Insecure || deps.insecureFromContext(ctx)
	edgePool := newMountEdgePool(app, insecure)
	return mountd.Env{
		Home:             deps.Home,
		MountsRoot:       mountsRoot,
		RuntimeDir:       RuntimeDir(app, deps),
		Insecure:         insecure,
		ObjectCache:      deps.ObjectCache,
		PruneObjectCache: deps.PruneObjectCache,
		DialLazy:         deps.DialLazy,
		FetchFiles: func(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache) (int, int64, error) {
			cfg, err := cfgCache.Get()
			if err != nil {
				return 0, 0, err
			}
			var edge *edgeclient.Client
			edgeEntry := edgePool.lookup(cfg, slice, commitID)
			if edgeEntry != nil && !edgeEntry.disabled.Load() {
				edge = edgeEntry.client
			}
			// mountd.Fetcher already filtered out cached objects before calling FetchFiles.
			files, bytes, edgeDisabled, fetchErr := fetchBaseFilesWithEdge(deps.authContext(ctx, cfg), conn, slice, commitID, entries, cache, true, edge)
			if edgeDisabled && edgeEntry != nil {
				edgeEntry.disabled.Store(true)
			}
			return files, bytes, fetchErr
		},
		WriteLazyWorkspaceInit: func(rec mountd.Record, manifest *lazyfs.Manifest) error {
			return WriteLazyWorkspaceState(mountsRoot, rec, manifest)
		},
		AuthContext: func(ctx context.Context) (context.Context, error) {
			cfg, err := cfgCache.Get()
			if err != nil {
				return nil, err
			}
			return deps.authContext(ctx, cfg), nil
		},
	}
}

// ServeMount serves rec in the foreground.
func ServeMount(app clibase.App, deps Deps, ctx context.Context, rec mountd.Record, debug bool, ready func()) error {
	return MountEnv(app, deps, ctx).ServeMount(ctx, rec, debug, ready)
}

// AttachViaSupervisor attaches rec through the background mount supervisor.
func AttachViaSupervisor(app clibase.App, deps Deps, rec mountd.Record) error {
	return MountEnv(app, deps, context.Background()).AttachViaSupervisor(rec)
}

// RunSupervisor runs the background mount supervisor (`gs mountd`).
func RunSupervisor(app clibase.App, deps Deps, ctx context.Context) error {
	return MountEnv(app, deps, ctx).RunSupervisor(ctx)
}

// RunSupervisorTakeover runs the mount supervisor with live mount takeover (`gs mountd --takeover`).
func RunSupervisorTakeover(app clibase.App, deps Deps, ctx context.Context) error {
	return MountEnv(app, deps, ctx).RunSupervisorWithTakeover(ctx)
}

// FetchBaseFilesWithOptions fetches entries into cache via transfer.Manager.
func FetchBaseFilesWithOptions(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache, skipExistingCheck bool) (int, int64, error) {
	files, bytes, _, err := fetchBaseFilesWithEdge(ctx, conn, slice, commitID, entries, cache, skipExistingCheck, nil)
	return files, bytes, err
}

func fetchBaseFilesWithEdge(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache, skipExistingCheck bool, edge *edgeclient.Client) (int, int64, bool, error) {
	targets := make([]transfer.RemoteReadTarget, 0, len(entries))
	for _, entry := range entries {
		targets = append(targets, transfer.RemoteReadTarget{Path: entry.Path, ContentHash: entry.ContentHash, Size: entry.Size})
	}
	tm := transfer.NewManager(corev1.NewRepositoryServiceClient(conn), corev1.NewBlobServiceClient(conn), slice, cache)
	tm.Edge = edge
	res, err := tm.FetchFilesToCache(ctx, transfer.FetchRequest{
		CommitID:          commitID,
		Targets:           targets,
		SkipExistingCheck: skipExistingCheck,
		Workers:           1,
	})
	return res.FetchedFiles, res.FetchedBytes, tm.EdgeDisabled(), err
}

// FetchConcurrently fetches uncached entries concurrently across workers.
// Callers (such as gs fetch) pre-filter cached entries before calling.
func FetchConcurrently(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache) (int, int64, error) {
	return mountd.FetchConcurrently(ctx, entries, func(ctx context.Context, group []lazyfs.BaseEntry) (int, int64, error) {
		return FetchBaseFilesWithOptions(ctx, conn, slice, commitID, group, cache, true)
	})
}

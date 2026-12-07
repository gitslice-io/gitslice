package checkpoint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// DefaultListingRetryBackoff paces retries when fetching a checkout listing
// for a forked checkpoint whose base manifest is not cached locally.
var DefaultListingRetryBackoff = []time.Duration{
	250 * time.Millisecond,
	750 * time.Millisecond,
	2 * time.Second,
}

// LazyHandle describes a lazy workspace without importing internal/cmd/mount.
// Raw optionally carries the host's opaque *mount.LazyWorkspace pointer so
// host callbacks can forward it directly without reconstructing state.
type LazyHandle struct {
	ID         string
	Root       string
	Rec        mountd.Record
	BaseCommit string
	Manifest   *lazyfs.Manifest
	Raw        any
}

// EffectiveBaseCommit returns the handle's active base commit ID.
func (h LazyHandle) EffectiveBaseCommit() string {
	if h.Manifest != nil {
		return h.Manifest.CommitID()
	}
	if h.BaseCommit != "" {
		return h.BaseCommit
	}
	return h.Rec.BaseCommit
}

// Record is a single lazy-workspace checkpoint stored on disk.
type Record struct {
	Number     int    `json:"number"`
	CreatedAt  string `json:"created_at"`
	Message    string `json:"message,omitempty"`
	Auto       bool   `json:"auto,omitempty"`
	BaseCommit string `json:"base_commit"`
	Edits      []Edit `json:"edits"`
}

// Edit describes a single file upsert or delete recorded in a checkpoint.
type Edit struct {
	Op          string `json:"op"` // upsert or delete
	Path        string `json:"path"`
	ContentHash string `json:"content_hash,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
}

// SummaryOutput is the structured JSON output for `gs checkpoint` and `gs rewind`.
type SummaryOutput struct {
	Number     int    `json:"number"`
	CreatedAt  string `json:"created_at"`
	Message    string `json:"message"`
	Auto       bool   `json:"auto"`
	BaseCommit string `json:"base_commit"`
	Edits      int    `json:"edits"`
}

// ListOutput is the structured JSON output for `gs checkpoint list`.
type ListOutput struct {
	Checkpoints []SummaryOutput `json:"checkpoints"`
}

// ForkOutput is the structured JSON output for `gs fork`.
type ForkOutput struct {
	SummaryOutput
	MountPath string `json:"mount_path"`
}

// ReportedEdits holds filtered workspace edits returned by ComputeReportedEdits
// along with an optional opaque Payload for forwarding back into host switch
// callbacks without recomputing workspace edits.
type ReportedEdits struct {
	Edits   []*corev1.FileEdit
	Payload any
}

func reportedPayload(r *ReportedEdits) any {
	if r == nil {
		return nil
	}
	if r.Payload != nil {
		return r.Payload
	}
	return r
}

// SwitchOptions configures SwitchLazyWorkspaceWithDiff so callers can reuse
// pre-fetched edits, reported edit paths, and checkpoint state.
type SwitchOptions struct {
	EditsSnap                 any
	ReportedEditPaths         map[string]bool
	ReportedPayload           any
	ExistingCheckpoints       []Record
	ExistingCheckpointsLoaded bool
	SkipAutoCheckpoint        bool
}

// CheckoutListing holds the slice metadata, commit ID, and tree entries
// returned by ReceiveCheckoutListingAt.
type CheckoutListing struct {
	Slice    *corev1.Slice
	CommitID string
	Entries  []*corev1.TreeEntry
}

// ForkMountFunc mounts a forked lazy workspace at dirArg.
type ForkMountFunc func(ctx context.Context, opts clibase.Options, sliceArg, dirArg, workspaceID string) error

// Deps supplies host CLI and mount callbacks so the checkpoint package stays
// 100% isolated from root cli and sibling internal/cmd/* packages.
type Deps struct {
	// CurrentLazyWorkspace returns the lazy workspace enclosing dir (or nil in
	// an eager workspace).
	CurrentLazyWorkspace func(dir string) (*LazyHandle, error)
	// LazyWorkspaceAt reports whether dir is a registered lazy workspace mount.
	LazyWorkspaceAt func(dir string) (mountd.Record, bool)
	// UnmountLazyWorkspace unmounts a lazy workspace record.
	UnmountLazyWorkspace func(rec mountd.Record) error
	// SwitchLazyWorkspaceWithDiff applies a precomputed diff to a lazy workspace.
	SwitchLazyWorkspaceWithDiff func(ctx context.Context, lw *LazyHandle, ws workspace.Config, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts SwitchOptions) error
	// LazyCheckpointEditsDiff builds a lazyfs switch diff directly from checkpoint edits.
	LazyCheckpointEditsDiff func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lw *LazyHandle, targetManifest *lazyfs.Manifest, edits []Edit) (map[string]*lazyfs.BaseEntry, error)
	// LazyCrossBaseCheckpointDiff computes a cross-base lazyfs switch diff from checkpoint edits.
	LazyCrossBaseCheckpointDiff func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, oldManifest, newManifest *lazyfs.Manifest, edits []Edit) (map[string]*lazyfs.BaseEntry, error)
	// FetchEditsSnapshot fetches raw edits from lw's live mount daemon in one IPC.
	FetchEditsSnapshot func(lw *LazyHandle) (any, error)
	// ComputeReportedEdits computes .gitignore- and redirect-filtered edits for lw.
	// When editsSnap is nil, implementations should inspect lw's layer view directly.
	ComputeReportedEdits func(ctx context.Context, lw *LazyHandle, ws workspace.Config, editsSnap any) (*ReportedEdits, error)
	// MountFork mounts a new or existing lazy workspace for `gs fork`.
	MountFork ForkMountFunc
	// LoadManifest loads rec's base manifest from disk.
	LoadManifest func(rec mountd.Record) (*lazyfs.Manifest, error)
	// WriteMountRecord persists mount.json for rec.
	WriteMountRecord func(rec mountd.Record) error
	// WriteLazyWorkspaceState writes .gs metadata for a new lazy mount record.
	WriteLazyWorkspaceState func(rec mountd.Record, manifest *lazyfs.Manifest) error
	// CheckMountDir validates that dir can be used as a new mount point.
	CheckMountDir func(dir string) error
	// ForceUnmount forcefully unmounts path; defaults to mountd.ForceUnmount when nil.
	ForceUnmount func(path string) error
	// IsMounted reports whether path is currently mounted; defaults to mountd.IsMounted when nil.
	IsMounted func(path string) bool
	// MountsRoot returns the directory holding lazy workspace state.
	MountsRoot func() string
	// MountStateDir returns the state directory for lazy workspace id.
	MountStateDir func(id string) string
	// MountManifestPath returns the manifest path for lazy workspace id at commitID.
	MountManifestPath func(id, commitID string) string
	// LazyRemote opens a non-blocking gRPC connection for cache-miss reads.
	LazyRemote func() (workspace.UserConfig, *grpc.ClientConn, error)
	// ReceiveCheckoutListingAt fetches the slice listing at commitID (or head when empty).
	ReceiveCheckoutListingAt func(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*CheckoutListing, error)
	// ObjectCache opens this machine's shared client object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)

	// Optional supporting callbacks with built-in fallbacks when nil:
	// AuthContext attaches bearer credentials from cfg onto ctx.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// LazyListingAt resolves a lazy workspace manifest at commitID (supporting
	// lazy-tree workspaces). Falls back to ReceiveCheckoutListingAt when nil.
	LazyListingAt func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, lw *LazyHandle, commitID string) (*lazyfs.Manifest, error)
	// CommitWorkspaceBase updates .gs/{slice,base_snapshot,state}.json at dir.
	CommitWorkspaceBase func(dir string, ws workspace.Config, state workspace.State, snapshot workspace.BaseSnapshot) error
	// ReadWorkspaceConfigAt reads .gs/slice.json for dir.
	ReadWorkspaceConfigAt func(dir string) (workspace.Config, error)
	// WriteManifest writes a manifest file; defaults to mountd.WriteManifest when nil.
	WriteManifest func(path string, entries []lazyfs.BaseEntry) error
	// ListingRetryBackoff overrides retry pacing for ReceiveCheckoutListingAt.
	ListingRetryBackoff []time.Duration
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	return ctx
}

func (d Deps) objectCache() (*clientcache.ObjectCache, error) {
	if d.ObjectCache == nil {
		return nil, clibase.UserError("cache_unavailable", "object cache is not configured", "")
	}
	return d.ObjectCache()
}

func (d Deps) isMounted(path string) bool {
	if d.IsMounted != nil {
		return d.IsMounted(path)
	}
	return mountd.IsMounted(path)
}

func (d Deps) forceUnmount(path string) error {
	if d.ForceUnmount != nil {
		return d.ForceUnmount(path)
	}
	return mountd.ForceUnmount(path)
}

func (d Deps) writeManifest(path string, entries []lazyfs.BaseEntry) error {
	if d.WriteManifest != nil {
		return d.WriteManifest(path, entries)
	}
	return mountd.WriteManifest(path, entries)
}

func (d Deps) mountStateDir(id string) string {
	if d.MountStateDir != nil {
		return d.MountStateDir(id)
	}
	if d.MountsRoot != nil {
		return mountd.StateDir(d.MountsRoot(), id)
	}
	return id
}

func (d Deps) mountManifestPath(id, commitID string) string {
	if d.MountManifestPath != nil {
		return d.MountManifestPath(id, commitID)
	}
	if d.MountsRoot != nil {
		return mountd.ManifestPath(d.MountsRoot(), id, commitID)
	}
	return filepath.Join(d.mountStateDir(id), "manifest-"+commitID)
}

func (d Deps) listingRetryBackoff() []time.Duration {
	if len(d.ListingRetryBackoff) > 0 {
		return d.ListingRetryBackoff
	}
	return DefaultListingRetryBackoff
}

func readWorkspaceConfigAt(app clibase.App, deps Deps, dir string) (workspace.Config, error) {
	if deps.ReadWorkspaceConfigAt != nil {
		return deps.ReadWorkspaceConfigAt(dir)
	}
	if dir == "" || dir == app.Cwd() {
		return app.ReadWorkspaceConfig()
	}
	root, err := workspace.FindRoot(dir)
	if err != nil {
		return workspace.Config{}, translateWorkspaceError(err)
	}
	var ws workspace.Config
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ws, clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
		}
		return ws, err
	}
	return ws, nil
}

func translateWorkspaceError(err error) error {
	if err == nil {
		return nil
	}
	var reserved *workspace.ReservedPathError
	if errors.As(err, &reserved) {
		return clibase.UserError("reserved_path", reserved.Error(), "Choose a path outside .gs.")
	}
	var damaged *workspace.DamagedError
	if errors.As(err, &damaged) {
		return clibase.UserError("workspace_damaged", damaged.Error(),
			"Restore .gs/slice.json, or move the files you want to keep out and run gs init <slice|account:slice> in a new empty directory.")
	}
	if errors.Is(err, workspace.ErrNotInWorkspace) {
		return clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
	}
	var outside *workspace.OutsideSliceError
	if errors.As(err, &outside) {
		return clibase.UserError("outside_slice", outside.Error(), "Use a path under the workspace's bound slice.")
	}
	return err
}

func ensureNotReservedGsPath(p string) error {
	return translateWorkspaceError(workspace.EnsureNotReservedGsPath(p))
}

func cleanConfinedRelPath(rel string) (string, error) {
	out, err := workspace.CleanConfinedRelPath(rel)
	return out, translateWorkspaceError(err)
}

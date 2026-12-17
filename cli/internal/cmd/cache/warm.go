package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/warmcache"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/cachecfg"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

var warmCacheErrorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not support CacheService",
		Hint:    "Upgrade the server to enable warm build-cache snapshots.",
	},
	codes.Unavailable: {
		Hint: "Warm build-cache storage is unavailable on this server.",
	},
	codes.PermissionDenied: {
		Hint: "Writing to main cache scope requires slice write/submit access; draft changesets must use --scope draft:<changeset-id>.",
	},
}

// MountCmdOptions configures `gs cache mount`.
type MountCmdOptions struct {
	Name  string
	Scope string
}

// PushCmdOptions configures `gs cache push`.
type PushCmdOptions struct {
	Name      string
	Scope     string
	Changeset string
	Force     bool
}

// ListCmdOptions configures `gs cache list`.
type ListCmdOptions struct {
	Name           string
	Scope          string
	Slice          string
	Limit          int32
	IncludeExpired bool
}

// DeleteCmdOptions configures `gs cache delete`.
type DeleteCmdOptions struct {
	SnapshotID string
	Slice      string
}

// MountOutput is the structured JSON output for `gs cache mount`.
type MountOutput struct {
	Workspace string                  `json:"workspace"`
	Scope     string                  `json:"scope"`
	Hits      int                     `json:"hits"`
	Misses    int                     `json:"misses"`
	Mounts    []warmcache.MountResult `json:"mounts"`
}

// PushOutput is the structured JSON output for `gs cache push`.
type PushOutput struct {
	Workspace string                 `json:"workspace"`
	Scope     string                 `json:"scope"`
	Pushed    int                    `json:"pushed"`
	Skipped   int                    `json:"skipped"`
	Mounts    []warmcache.PushResult `json:"mounts"`
}

// SnapshotOutput is one warm build-cache snapshot in `gs cache list --json`.
type SnapshotOutput struct {
	ID               string `json:"id"`
	Slice            string `json:"slice"`
	MountName        string `json:"mount_name"`
	Key              string `json:"key"`
	Scope            string `json:"scope"`
	RootTreeID       string `json:"root_tree_id"`
	TotalBytes       int64  `json:"total_bytes"`
	FileCount        int64  `json:"file_count"`
	RetentionSeconds int64  `json:"retention_seconds"`
	ExpiresAt        string `json:"expires_at,omitempty"`
	CreatedBy        string `json:"created_by,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
	LastAccessedAt   string `json:"last_accessed_at,omitempty"`
	ChangesetID      string `json:"changeset_id,omitempty"`
}

// ListOutput is the structured JSON output for `gs cache list`.
type ListOutput struct {
	Slice     string           `json:"slice"`
	MountName string           `json:"mount_name,omitempty"`
	Scope     string           `json:"scope,omitempty"`
	Snapshots []SnapshotOutput `json:"snapshots"`
}

// DeleteOutput is the structured JSON output for `gs cache delete`.
type DeleteOutput struct {
	Slice      string `json:"slice"`
	SnapshotID string `json:"snapshot_id"`
	Deleted    bool   `json:"deleted"`
}

// RunMount executes `gs cache mount`.
func RunMount(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cmdOpts MountCmdOptions) error {
	_ = deps
	wsRoot, ws, state, err := loadWorkspaceCacheContext(app)
	if err != nil {
		return err
	}
	locs, err := discoverWorkspaceCacheConfigs(app, wsRoot, ws)
	if err != nil {
		return err
	}
	selected, err := warmcache.SelectMounts(locs, cmdOpts.Name)
	if err != nil {
		return clibase.UserError("cache_mount_not_found", err.Error(), "Check the mount names defined in .gitslice/cache.yaml.")
	}
	scope, err := warmcache.ResolveScope(cmdOpts.Scope, state.CurrentChangesetID)
	if err != nil {
		return clibase.UserError("invalid_scope", err.Error(), "Use --scope main or --scope draft:<changeset-id>.")
	}
	objCache, err := ObjectCache(app)
	if err != nil {
		return err
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	out := MountOutput{
		Workspace: ws.Account + "/" + ws.Slice,
		Scope:     scope,
		Mounts:    make([]warmcache.MountResult, 0, len(selected)),
	}
	err = app.WithSession(ctx, func(s clibase.Session) error {
		cfg := s.Config()
		clients := warmcache.Clients{
			Cache:       corev1.NewCacheServiceClient(s.Conn()),
			Blob:        s.Blob(),
			ObjectCache: objCache,
		}
		if v := strings.ToLower(strings.TrimSpace(app.Getenv("GS_DISABLE_EDGE_READ"))); v != "1" && v != "true" && v != "yes" {
			if edgeClient, edgeErr := transfer.NewEdgeClient(transfer.EdgeConfig{
				ServerAddr: cfg.ServerAddr,
				EdgeURL:    app.Getenv("GS_EDGE_URL"),
				Token:      cfg.Token,
				SliceRef:   sliceRef,
			}); edgeErr == nil {
				clients.Edge = edgeClient
			}
		}
		for _, item := range selected {
			res, herr := warmcache.HydrateMount(s.Ctx(), clients, wsRoot, item.Location, item.Mount, sliceRef, scope, warmcache.MountOptions{})
			if herr != nil {
				return clibase.WithDomainErrorHints(herr, warmCacheErrorHints)
			}
			out.Mounts = append(out.Mounts, res)
			if res.Hit {
				out.Hits++
			} else {
				out.Misses++
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	w := app.Stdout()
	for _, m := range out.Mounts {
		if !m.Hit {
			fmt.Fprintf(w, "cache %s (%s): miss (scope=%s, key=%s)\n", m.MountName, m.RelMountPath, m.Scope, m.Key)
			continue
		}
		matchKind := "exact"
		if !m.ExactMatch {
			matchKind = fmt.Sprintf("fallback %q", m.MatchedFallbackPrefix)
		}
		extra := ""
		if m.CowClones > 0 {
			extra = fmt.Sprintf(" [%d copy-on-write]", m.CowClones)
		}
		fmt.Fprintf(w, "cache %s (%s): hit (%s, snapshot=%s) — hydrated %d file(s) (%s, %d local hit(s), %d downloaded)%s\n",
			m.MountName, m.RelMountPath, matchKind, m.SnapshotID, m.FilesHydrated, humanBytes(m.BytesHydrated), m.CacheHits, m.CacheMisses, extra)
	}
	return nil
}

// RunPush executes `gs cache push`.
func RunPush(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cmdOpts PushCmdOptions) error {
	_ = deps
	wsRoot, ws, state, err := loadWorkspaceCacheContext(app)
	if err != nil {
		return err
	}
	locs, err := discoverWorkspaceCacheConfigs(app, wsRoot, ws)
	if err != nil {
		return err
	}
	selected, err := warmcache.SelectMounts(locs, cmdOpts.Name)
	if err != nil {
		return clibase.UserError("cache_mount_not_found", err.Error(), "Check the mount names defined in .gitslice/cache.yaml.")
	}

	changesetID := strings.TrimSpace(cmdOpts.Changeset)
	if changesetID == "" && strings.TrimSpace(cmdOpts.Scope) == "" && strings.TrimSpace(state.CurrentChangesetID) != "" {
		changesetID = strings.TrimSpace(state.CurrentChangesetID)
	}
	scope, err := warmcache.ResolveScope(cmdOpts.Scope, changesetID)
	if err != nil {
		return clibase.UserError("invalid_scope", err.Error(), "Use --scope main or --scope draft:<changeset-id>.")
	}

	objCache, err := ObjectCache(app)
	if err != nil {
		return err
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	out := PushOutput{
		Workspace: ws.Account + "/" + ws.Slice,
		Scope:     scope,
		Mounts:    make([]warmcache.PushResult, 0, len(selected)),
	}
	err = app.WithSession(ctx, func(s clibase.Session) error {
		clients := warmcache.Clients{
			Cache:       corev1.NewCacheServiceClient(s.Conn()),
			Blob:        s.Blob(),
			ObjectCache: objCache,
		}
		for _, item := range selected {
			res, perr := warmcache.PushMount(s.Ctx(), clients, wsRoot, item.Location, item.Mount, sliceRef, scope, warmcache.PushOptions{
				ChangesetID: changesetID,
				Trigger:     cachecfg.WriteOnManual,
				Force:       cmdOpts.Force,
			})
			if perr != nil {
				return clibase.WithDomainErrorHints(perr, warmCacheErrorHints)
			}
			out.Mounts = append(out.Mounts, res)
			if res.Skipped {
				out.Skipped++
			} else {
				out.Pushed++
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	w := app.Stdout()
	for _, m := range out.Mounts {
		if m.Skipped {
			fmt.Fprintf(w, "cache %s (%s): skipped (%s)\n", m.MountName, m.RelMountPath, m.SkippedReason)
			continue
		}
		fmt.Fprintf(w, "cache %s (%s): pushed snapshot %s (scope=%s, key=%s, %d file(s), %s; %d blob(s) uploaded, %d deduplicated)\n",
			m.MountName, m.RelMountPath, m.SnapshotID, m.Scope, m.Key, m.FileCount, humanBytes(m.TotalBytes), m.UploadedBlobs, m.DeduplicatedBlobs)
	}
	return nil
}

// RunList executes `gs cache list`.
func RunList(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cmdOpts ListCmdOptions) error {
	_ = deps
	var out ListOutput
	err := app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, err := s.ResolveSliceRef(cmdOpts.Slice, true)
		if err != nil {
			return err
		}
		scope := strings.TrimSpace(cmdOpts.Scope)
		if scope != "" {
			scope, err = warmcache.ResolveScope(scope, "")
			if err != nil {
				return clibase.UserError("invalid_scope", err.Error(), "Use --scope main or --scope draft:<changeset-id>.")
			}
		}
		resp, err := corev1.NewCacheServiceClient(s.Conn()).ListCacheSnapshots(s.Ctx(), &corev1.ListCacheSnapshotsRequest{
			Slice:          sliceRef,
			MountName:      strings.TrimSpace(cmdOpts.Name),
			Scope:          scope,
			Limit:          cmdOpts.Limit,
			IncludeExpired: cmdOpts.IncludeExpired,
		})
		if err != nil {
			return clibase.WithDomainErrorHints(err, warmCacheErrorHints)
		}
		out = ListOutput{
			Slice:     sliceRef.GetAccount() + "/" + sliceRef.GetSlice(),
			MountName: strings.TrimSpace(cmdOpts.Name),
			Scope:     scope,
			Snapshots: make([]SnapshotOutput, 0, len(resp.GetSnapshots())),
		}
		for _, snap := range resp.GetSnapshots() {
			out.Snapshots = append(out.Snapshots, snapshotOutputFromProto(snap))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	w := app.Stdout()
	if len(out.Snapshots) == 0 {
		fmt.Fprintf(w, "no warm build-cache snapshots found for %s\n", out.Slice)
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tMOUNT\tSCOPE\tKEY\tFILES\tSIZE\tEXPIRES")
	for _, snap := range out.Snapshots {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			snap.ID, snap.MountName, snap.Scope, snap.Key, snap.FileCount, humanBytes(snap.TotalBytes), snap.ExpiresAt)
	}
	return tw.Flush()
}

// RunDelete executes `gs cache delete <snapshot-id>`.
func RunDelete(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cmdOpts DeleteCmdOptions) error {
	_ = deps
	snapshotID := strings.TrimSpace(cmdOpts.SnapshotID)
	if snapshotID == "" {
		return clibase.UserError("invalid_args", "snapshot id is required", "Usage: gs cache delete <snapshot-id>")
	}
	var out DeleteOutput
	err := app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, err := s.ResolveSliceRef(cmdOpts.Slice, true)
		if err != nil {
			return err
		}
		if _, err := corev1.NewCacheServiceClient(s.Conn()).DeleteCacheSnapshot(s.Ctx(), &corev1.DeleteCacheSnapshotRequest{
			Slice:      sliceRef,
			SnapshotId: snapshotID,
		}); err != nil {
			return clibase.WithDomainErrorHints(err, warmCacheErrorHints)
		}
		out = DeleteOutput{
			Slice:      sliceRef.GetAccount() + "/" + sliceRef.GetSlice(),
			SnapshotID: snapshotID,
			Deleted:    true,
		}
		return nil
	})
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "deleted cache snapshot %s from %s\n", out.SnapshotID, out.Slice)
	return nil
}

func snapshotOutputFromProto(snap *corev1.CacheSnapshot) SnapshotOutput {
	if snap == nil {
		return SnapshotOutput{}
	}
	sliceStr := ""
	if sl := snap.GetSlice(); sl != nil && sl.GetAccount() != "" && sl.GetSlice() != "" {
		sliceStr = sl.GetAccount() + "/" + sl.GetSlice()
	}
	createdBy := strings.TrimSpace(snap.GetCreatedByUsername())
	if createdBy == "" {
		createdBy = strings.TrimSpace(snap.GetCreatedBySubjectId())
	}
	return SnapshotOutput{
		ID:               snap.GetId(),
		Slice:            sliceStr,
		MountName:        snap.GetMountName(),
		Key:              snap.GetKey(),
		Scope:            snap.GetScope(),
		RootTreeID:       snap.GetRootTreeId(),
		TotalBytes:       snap.GetTotalBytes(),
		FileCount:        snap.GetFileCount(),
		RetentionSeconds: snap.GetRetentionSeconds(),
		ExpiresAt:        snap.GetExpiresAt(),
		CreatedBy:        createdBy,
		CreatedAt:        snap.GetCreatedAt(),
		LastAccessedAt:   snap.GetLastAccessedAt(),
		ChangesetID:      snap.GetChangesetId(),
	}
}

func loadWorkspaceCacheContext(app clibase.App) (string, workspace.Config, workspace.State, error) {
	wsRoot, err := workspace.FindRoot(app.Cwd())
	if err != nil {
		return "", workspace.Config{}, workspace.State{}, clibase.UserError("not_in_workspace", "not inside a gitslice workspace", "Run this command inside a workspace initialized with gs init.")
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return "", workspace.Config{}, workspace.State{}, err
	}
	var state workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(wsRoot, ".gs", "state.json"), &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", workspace.Config{}, workspace.State{}, err
	}
	return wsRoot, ws, state, nil
}

func discoverWorkspaceCacheConfigs(app clibase.App, wsRoot string, ws workspace.Config) ([]warmcache.ConfigLocation, error) {
	searchRoots := make([]string, 0, len(ws.IncludedPaths)+1)
	if cwd := strings.TrimSpace(app.Cwd()); cwd != "" {
		if rel, err := filepath.Rel(wsRoot, cwd); err == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
			searchRoots = append(searchRoots, filepath.ToSlash(rel))
		}
	}
	for _, p := range ws.IncludedPaths {
		rel, relErr := workspace.RelPath(ws, p)
		if relErr != nil {
			rel = strings.TrimPrefix(strings.TrimSpace(p), "/")
		}
		if rel != "" && rel != "." {
			searchRoots = append(searchRoots, rel)
		}
	}
	locs, err := warmcache.DiscoverConfigs(wsRoot, searchRoots)
	if err != nil {
		return nil, clibase.UserError("invalid_cache_config", err.Error(), "Fix .gitslice/config.yaml (or .gitslice/cache.yaml) and validate with gs validate.")
	}
	if len(locs) == 0 {
		return nil, clibase.UserError("no_cache_config", "no warm cache config (.gitslice/config.yaml cache section or .gitslice/cache.yaml) found in this workspace", "Add a cache section to .gitslice/config.yaml declaring warm build-cache mounts.")
	}
	return locs, nil
}

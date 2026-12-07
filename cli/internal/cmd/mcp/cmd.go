package mcp

import (
	"context"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/mcpserver"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Deps supplies host CLI helpers that are not on clibase.App.
// Every field is optional and falls back to a standalone default when nil.
type Deps struct {
	// ObjectCache opens or returns the local content-addressed object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)
	// Trace receives structured MCP tool-call trace events (matches mcpserver.Server.Trace).
	Trace func(event map[string]any)
	// FormatError formats errors into MCP tool error payloads (matches mcpserver.Server.FormatError).
	FormatError func(err error) map[string]any
	// ResolveSliceRef resolves a slice handle using the caller's per-tool context.
	// When nil, falls back to s.ResolveSliceRef(value, false).
	ResolveSliceRef func(ctx context.Context, s clibase.Session, value string) (*corev1.SliceRef, error)
}

func (d Deps) objectCache(app clibase.App) (*clientcache.ObjectCache, error) {
	if d.ObjectCache != nil {
		return d.ObjectCache()
	}
	root := app.Getenv("GS_CLIENT_CACHE_DIR")
	if root == "" {
		root = app.Getenv("GITSLICE_CLIENT_CACHE_DIR")
	}
	if root == "" {
		root = clientcache.DefaultRoot(app.HomeDir(), app.Getenv)
	}
	return clientcache.New(root)
}

// NewCommand builds `gs mcp`, the stdio Model Context Protocol server command.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	slice := ""
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve Gitslice to an agent over MCP (stdio): read, search and change slices without a workspace",
		Long: "gs mcp is a Model Context Protocol server on stdin and stdout, for agents that speak MCP. " +
			"Its tools read files, list folders, search, show history and blame, and make changesets " +
			"(write, delete, move, copy) and submit them, as the signed-in user. Errors come back structured: " +
			"a refused submit names its reason (a pending check, a conflict and its paths). " +
			"--slice sets the slice tools use when a call names none; inside a workspace it defaults to the workspace's. " +
			"Set GS_TRACE to a file path to log every server call and tool call there as JSON lines.\n\n" +
			"Add it to an MCP client as the command: gs mcp [--slice account/slice]",
		Args: clibase.MaxArgs(0, "gs mcp [--slice account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMCP(app, deps, cmd.Context(), *opts, slice)
		},
	}
	cmd.Flags().StringVar(&slice, "slice", "", "the slice tools use when a call names none (default: the workspace's)")
	return cmd
}

// NewSessionBackend builds the MCP tool backend bound to an authenticated CLI session
// and local object cache using cli/internal/transfer.
func NewSessionBackend(s clibase.Session, cache *clientcache.ObjectCache, defaultSlice string, deps Deps) *mcpserver.Backend {
	repoClient := s.Repository()
	blobClient := s.Blob()
	resolveSliceRef := func(ctx context.Context, value string) (*corev1.SliceRef, error) {
		if deps.ResolveSliceRef != nil {
			return deps.ResolveSliceRef(ctx, s, value)
		}
		return s.ResolveSliceRef(value, false)
	}
	return mcpserver.NewBackend(mcpserver.BackendDeps{
		Conn:            s.Conn(),
		AuthCtx:         s.AuthCtx,
		DefaultSlice:    defaultSlice,
		ResolveSliceRef: resolveSliceRef,
		FetchSingle: func(ctx context.Context, slice *corev1.SliceRef, commitID, path string) ([]byte, bool, error) {
			return transfer.FetchSingleRemoteTarget(ctx, repoClient, blobClient, slice, cache, commitID, transfer.RemoteReadTarget{Path: path})
		},
		FetchSingleAtTree: func(ctx context.Context, slice *corev1.SliceRef, commitID, rootTreeID, path string) ([]byte, bool, error) {
			return transfer.NewManager(repoClient, blobClient, slice, cache).FetchSingleTarget(ctx, commitID, rootTreeID, transfer.RemoteReadTarget{Path: path})
		},
		PrefetchToCache: func(ctx context.Context, slice *corev1.SliceRef, commitID string, targets []mcpserver.ReadTarget) (map[string][]byte, error) {
			conv := make([]transfer.RemoteReadTarget, len(targets))
			for i, t := range targets {
				conv[i] = transfer.RemoteReadTarget{Path: t.Path, ContentHash: t.ContentHash, Size: t.Size}
			}
			return transfer.PrefetchRemoteFilesToCache(ctx, repoClient, blobClient, slice, cache, commitID, conv)
		},
		HasCached: func(hash string) bool {
			return cache != nil && cache.Exists(hash)
		},
		ReadCached: func(hash string) ([]byte, bool, error) {
			return transfer.ReadVerifiedCachedBytes(cache, hash)
		},
		WriteCached: func(data []byte) error {
			if cache == nil {
				return nil
			}
			_, err := cache.PutBytes(data)
			return err
		},
		UploadEdits: func(ctx context.Context, slice *corev1.SliceRef, edits []*corev1.FileEdit, byHash map[string][]byte) error {
			tm := transfer.NewManager(nil, blobClient, slice, cache)
			_, err := tm.AttachAndUploadBlobs(ctx, edits, transfer.BlobBytesSources(byHash), nil, transfer.DefaultUploadConcurrency())
			return err
		},
		WebResourceURL: clibase.WebResourceURL,
	})
}

func runMCP(app clibase.App, deps Deps, ctx context.Context, _ clibase.Options, defaultSlice string) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		cache, err := deps.objectCache(app)
		if err != nil {
			return err
		}
		if strings.TrimSpace(defaultSlice) == "" {
			if ws, err := app.ReadWorkspaceConfig(); err == nil && ws.Account != "" {
				defaultSlice = ws.Account + "/" + ws.Slice
			}
		}
		backend := NewSessionBackend(s, cache, defaultSlice, deps)
		server := &mcpserver.Server{
			Tools:       backend.Tools(),
			Version:     app.Version(),
			Trace:       deps.Trace,
			FormatError: deps.FormatError,
			Out:         app.Stdout(),
		}
		return server.Serve(ctx, app.Stdin())
	})
}

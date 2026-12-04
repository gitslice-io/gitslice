package mountd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const DefaultTreeLoaderPageSize int32 = 1000

// DirectoryLister is the minimal read-only RepositoryService RPC subset needed
// to lazily populate directories in a lazyfs.Manifest. Narrowing to this
// single read-only RPC structurally enforces the read-only client contract.
type DirectoryLister interface {
	ListDirectory(ctx context.Context, in *corev1.ListDirectoryRequest, opts ...grpc.CallOption) (*corev1.ListDirectoryResponse, error)
}

// TreeLoaderOption configures an RPCTreeLoader.
type TreeLoaderOption func(*RPCTreeLoader)

// WithTreeLoaderAuth installs an optional callback that attaches per-call
// authentication metadata to each ListDirectory context.
func WithTreeLoaderAuth(fn func(context.Context) (context.Context, error)) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		l.authCtx = fn
	}
}

// WithTreeLoaderPageSize overrides the page size requested per ListDirectory RPC.
func WithTreeLoaderPageSize(pageSize int32) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		if pageSize > 0 {
			l.pageSize = pageSize
		}
	}
}

// WithTreeLoaderRetryBackoff overrides the retry pauses used when ListDirectory
// returns gRPC Unavailable.
func WithTreeLoaderRetryBackoff(pauses []time.Duration) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		l.retryBackoff = append([]time.Duration(nil), pauses...)
		l.customBackoff = true
	}
}

// RPCTreeLoader loads single-level directory listings on demand over the
// read-only RepositoryService.ListDirectory RPC, matching lazyfs.TreeLoader's
// ListDir(ctx, commitID, dirPath) ([]lazyfs.BaseEntry, error) contract.
type RPCTreeLoader struct {
	client        DirectoryLister
	slice         *corev1.SliceRef
	authCtx       func(context.Context) (context.Context, error)
	pageSize      int32
	retryBackoff  []time.Duration
	customBackoff bool
}

// NewRPCTreeLoader constructs a read-only RPCTreeLoader backed by client.
func NewRPCTreeLoader(client DirectoryLister, slice *corev1.SliceRef, opts ...TreeLoaderOption) *RPCTreeLoader {
	var sliceCopy *corev1.SliceRef
	if slice != nil {
		sliceCopy = &corev1.SliceRef{Account: slice.GetAccount(), Slice: slice.GetSlice()}
	}
	l := &RPCTreeLoader{
		client:   client,
		slice:    sliceCopy,
		pageSize: DefaultTreeLoaderPageSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l
}

// NewConnTreeLoader constructs an RPCTreeLoader backed by a gRPC ClientConn.
func NewConnTreeLoader(conn *grpc.ClientConn, slice *corev1.SliceRef, opts ...TreeLoaderOption) *RPCTreeLoader {
	var client DirectoryLister
	if conn != nil {
		client = corev1.NewRepositoryServiceClient(conn)
	}
	return NewRPCTreeLoader(client, slice, opts...)
}

// ListDir fetches the direct children of dirPath at commitID via the read-only
// ListDirectory RPC, paginating across cursors until complete.
func (l *RPCTreeLoader) ListDir(ctx context.Context, commitID, dirPath string) ([]lazyfs.BaseEntry, error) {
	if l == nil || l.client == nil {
		return nil, errors.New("tree loader client is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanDir, err := validateTreeLoaderDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	callCtx := ctx
	if l.authCtx != nil {
		callCtx, err = l.authCtx(ctx)
		if err != nil {
			return nil, err
		}
	}
	pageSize := l.pageSize
	if pageSize <= 0 {
		pageSize = DefaultTreeLoaderPageSize
	}
	pauses := FetchRetryBackoff
	if l.customBackoff {
		pauses = l.retryBackoff
	}

	var all []*corev1.TreeEntry
	cursor := ""
	for {
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		req := &corev1.ListDirectoryRequest{
			CommitId:  commitID,
			Path:      cleanDir,
			Cursor:    cursor,
			PageSize:  pageSize,
			Slice:     l.slice,
			Recursive: false,
		}
		var resp *corev1.ListDirectoryResponse
		err := RetryUnavailable(callCtx, pauses, func() error {
			var rpcErr error
			resp, rpcErr = l.client.ListDirectory(callCtx, req)
			return rpcErr
		})
		if err != nil {
			if grpcstatus.Code(err) == codes.NotFound {
				return nil, fmt.Errorf("directory %s not found at commit %s: %w", cleanDir, commitID, fs.ErrNotExist)
			}
			return nil, err
		}
		if resp != nil && len(resp.GetEntries()) > 0 {
			all = append(all, resp.GetEntries()...)
		}
		nextCursor := strings.TrimSpace(resp.GetNextCursor())
		if nextCursor == "" {
			break
		}
		if nextCursor == cursor {
			return nil, fmt.Errorf("directory pagination did not advance for %s (cursor %q)", cleanDir, cursor)
		}
		cursor = nextCursor
	}

	converted := ManifestEntries(all)
	out := make([]lazyfs.BaseEntry, 0, len(converted))
	for _, entry := range converted {
		if !strings.HasPrefix(entry.Path, "/") {
			entry.Path = joinGlobalPath(cleanDir, strings.TrimLeft(entry.Path, "/"))
		}
		entry.Path = path.Clean(entry.Path)
		if hasReservedGsSegment(entry.Path) {
			continue
		}
		out = append(out, entry)
	}
	return out, nil
}

func validateTreeLoaderDirPath(dirPath string) (string, error) {
	if dirPath == "" || !strings.HasPrefix(dirPath, "/") {
		return "", fmt.Errorf("tree loader path %q must be absolute: %w", dirPath, fs.ErrInvalid)
	}
	if strings.ContainsRune(dirPath, '\x00') {
		return "", fmt.Errorf("tree loader path %q contains NUL byte: %w", dirPath, fs.ErrInvalid)
	}
	for _, seg := range strings.Split(dirPath, "/") {
		if seg == ".." {
			return "", fmt.Errorf("tree loader path %q contains parent traversal: %w", dirPath, fs.ErrInvalid)
		}
	}
	clean := path.Clean(dirPath)
	if hasReservedGsSegment(clean) {
		return "", fmt.Errorf("tree loader path %q uses reserved .gs segment: %w", dirPath, fs.ErrInvalid)
	}
	return clean, nil
}

func hasReservedGsSegment(clean string) bool {
	return clean == "/.gs" || strings.HasPrefix(clean, "/.gs/") || strings.HasSuffix(clean, "/.gs") || strings.Contains(clean, "/.gs/")
}

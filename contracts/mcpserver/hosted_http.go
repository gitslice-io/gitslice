package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"gitslice.io/gitslice/contracts/rpclimits"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const hostedMCPReadConcurrency = 8

// FileReader is the unary file-read interface used by the hosted MCP handler.
type FileReader interface {
	ReadFile(ctx context.Context, req *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error)
}

// BlobUploader is the unary blob-upload interface used by the hosted MCP handler.
type BlobUploader interface {
	UploadBlob(ctx context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error)
}

// HostedDeps supplies narrow proto-based dependencies for NewHostedHTTPHandler.
// All service fields are satisfied directly by *service.Handlers fields without
// importing service/ or storage packages into internal/mcpserver.
type HostedDeps struct {
	Slices          SliceClient
	Repo            RepositoryClient
	Files           FileReader // optional if Repo also implements FileReader
	Changesets      ChangesetClient
	Checks          CheckClient         // optional
	Workflows       WorkflowClient      // optional
	Stacks          StackClient         // optional
	CodeIntel       CodeIntelClient     // optional; enables go_to_definition, symbol_hover, and semantic find_references
	SymbolIndex     SymbolIndex         // optional; accelerates find_symbols and find_references
	CodeSearchIndex CodeSearchIndex     // optional; accelerates search_code via stateless range-read shards
	DirectoryStats  DirectoryStatsIndex // optional; accelerates codebase_map via derived fsnodes
	Blobs           BlobUploader
	WebBaseURL      string
}

// NewHostedHTTPHandler exposes Gitslice's MCP tool suite over stateless
// Streamable HTTP JSON-RPC 2.0 at POST /mcp (design/40_agent_onboarding.md).
// Mounted behind the server auth middleware, every request inherits Bearer
// authentication, scoped API key enforcement, rate limiting, and activity
// tracking with zero background loops.
func NewHostedHTTPHandler(deps HostedDeps) http.Handler {
	files := deps.Files
	if isNilDep(files) && !isNilDep(deps.Repo) {
		if r, ok := deps.Repo.(FileReader); ok {
			files = r
		}
	}
	checks := deps.Checks
	if isNilDep(checks) {
		checks = nil
	}
	workflows := deps.Workflows
	if isNilDep(workflows) {
		workflows = nil
	}
	stacks := deps.Stacks
	if isNilDep(stacks) {
		stacks = nil
	}
	codeIntel := deps.CodeIntel
	if isNilDep(codeIntel) {
		codeIntel = nil
	}
	symbolIndex := deps.SymbolIndex
	if isNilDep(symbolIndex) {
		symbolIndex = nil
	}
	codeSearchIndex := deps.CodeSearchIndex
	if isNilDep(codeSearchIndex) {
		codeSearchIndex = nil
	}
	directoryStats := deps.DirectoryStats
	if isNilDep(directoryStats) {
		directoryStats = nil
	}
	ready := !isNilDep(deps.Slices) && !isNilDep(deps.Repo) && !isNilDep(files) && !isNilDep(deps.Changesets) && !isNilDep(deps.Blobs)
	webBaseURL := deps.WebBaseURL

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "method_not_allowed",
					"message": "POST a JSON-RPC 2.0 MCP message to /mcp",
				},
			})
			return
		}
		if !ready {
			http.Error(w, "MCP endpoint is unavailable", http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, rpclimits.MaxUnaryMessageBytes+1))
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		if int64(len(body)) > rpclimits.MaxUnaryMessageBytes {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": InvalidRequest, "message": "request body too large"},
			})
			return
		}

		defaultSlice := strings.TrimSpace(r.URL.Query().Get("slice"))
		if defaultSlice == "" {
			defaultSlice = strings.TrimSpace(r.Header.Get("X-Gitslice-Slice"))
		}
		backend := NewBackend(BackendDeps{
			Slices:          deps.Slices,
			Repo:            deps.Repo,
			Changesets:      deps.Changesets,
			Checks:          checks,
			Workflows:       workflows,
			Stacks:          stacks,
			CodeIntel:       codeIntel,
			SymbolIndex:     symbolIndex,
			CodeSearchIndex: codeSearchIndex,
			DirectoryStats:  directoryStats,
			DefaultSlice:    defaultSlice,
			ResolveSliceRef: resolveHostedMCPSliceRef,
			FetchSingle: func(ctx context.Context, slice *corev1.SliceRef, commitID, path string) ([]byte, bool, error) {
				resp, err := files.ReadFile(ctx, &corev1.ReadFileRequest{
					CommitId: commitID,
					Path:     path,
					Slice:    slice,
				})
				if grpcstatus.Code(err) == codes.NotFound {
					return nil, false, nil
				}
				if err != nil {
					return nil, false, err
				}
				return resp.GetData(), true, nil
			},
			FetchSingleAtTree: func(ctx context.Context, slice *corev1.SliceRef, commitID, rootTreeID, path string) ([]byte, bool, error) {
				resp, err := files.ReadFile(ctx, &corev1.ReadFileRequest{
					CommitId:   commitID,
					RootTreeId: rootTreeID,
					Path:       path,
					Slice:      slice,
				})
				if grpcstatus.Code(err) == codes.NotFound {
					return nil, false, nil
				}
				if err != nil {
					return nil, false, err
				}
				return resp.GetData(), true, nil
			},
			PrefetchToCache: func(ctx context.Context, slice *corev1.SliceRef, commitID string, targets []ReadTarget) (map[string][]byte, error) {
				out := make(map[string][]byte, len(targets))
				if len(targets) == 0 {
					return out, nil
				}
				var mu sync.Mutex
				g, gctx := errgroup.WithContext(ctx)
				g.SetLimit(hostedMCPReadConcurrency)
				for _, target := range targets {
					t := target
					g.Go(func() error {
						resp, err := files.ReadFile(gctx, &corev1.ReadFileRequest{
							CommitId: commitID,
							Path:     t.Path,
							Slice:    slice,
						})
						if grpcstatus.Code(err) == codes.NotFound {
							return nil
						}
						if err != nil {
							return err
						}
						mu.Lock()
						out[t.Path] = resp.GetData()
						mu.Unlock()
						return nil
					})
				}
				if err := g.Wait(); err != nil {
					return nil, err
				}
				return out, nil
			},
			UploadEdits: func(ctx context.Context, slice *corev1.SliceRef, edits []*corev1.FileEdit, byHash map[string][]byte) error {
				uploaded := make(map[string]string, len(byHash))
				for hash, data := range byHash {
					resp, err := deps.Blobs.UploadBlob(ctx, &corev1.UploadBlobRequest{
						ContentHash: hash,
						Data:        data,
						Slice:       slice,
					})
					if err != nil {
						return err
					}
					uploaded[hash] = resp.GetBlobId()
				}
				for _, edit := range edits {
					if blobID, ok := uploaded[edit.GetContentHash()]; ok {
						edit.BlobId = blobID
					}
				}
				return nil
			},
			WebResourceURL: func(path string) string {
				base := strings.TrimRight(strings.TrimSpace(webBaseURL), "/")
				if base == "" {
					base = "https://gitslice.io"
				}
				return base + "/" + strings.TrimLeft(path, "/")
			},
		})

		srv := &Server{
			Tools:       backend.Tools(),
			Version:     "hosted",
			FormatError: formatHostedMCPError,
		}
		statusCode, respBody := srv.HandleJSONRPC(r.Context(), body)
		if len(respBody) == 0 {
			w.WriteHeader(statusCode)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(statusCode)
		_, _ = w.Write(respBody)
	})
}

func isNilDep(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

func resolveHostedMCPSliceRef(_ context.Context, value string) (*corev1.SliceRef, error) {
	trimmed := strings.TrimSpace(value)
	var account, slice string
	var ok bool
	if strings.Contains(trimmed, "/") {
		account, slice, ok = strings.Cut(trimmed, "/")
	} else if strings.Contains(trimmed, ":") {
		account, slice, ok = strings.Cut(trimmed, ":")
	}
	account = strings.TrimSpace(account)
	slice = strings.TrimSpace(slice)
	if !ok || account == "" || slice == "" || strings.ContainsAny(account+slice, "/:") {
		return nil, &UserError{
			Code:    "invalid_slice",
			Message: "invalid slice reference " + trimmed,
			Hint:    "Pass slice as account/slice, e.g. gitslice/gitslice.",
		}
	}
	return &corev1.SliceRef{Account: account, Slice: slice}, nil
}

func formatHostedMCPError(err error) map[string]any {
	if err == nil {
		return map[string]any{"code": "error"}
	}
	var uerr *UserError
	if errors.As(err, &uerr) {
		out := map[string]any{"code": uerr.Code, "message": uerr.Message}
		if uerr.Hint != "" {
			out["hint"] = uerr.Hint
		}
		return out
	}
	if st, ok := grpcstatus.FromError(err); ok && st.Code() != codes.OK {
		out := map[string]any{
			"code":    strings.ToLower(st.Code().String()),
			"message": st.Message(),
		}
		switch st.Code() {
		case codes.Unauthenticated:
			out["hint"] = "Send an Authorization: Bearer <gsk_...> header with a valid Gitslice API key."
			out["remediation_command"] = "gs onboard --email <owner-email>"
		case codes.PermissionDenied:
			out["hint"] = "Ensure your agent has access to this slice (or use a key scoped to this slice with sufficient role)."
			out["remediation_command"] = "gs slice share <account>/<slice> <agent-username> --role writer"
		}
		return out
	}
	return map[string]any{"code": "error", "message": err.Error()}
}

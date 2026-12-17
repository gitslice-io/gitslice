package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/contracts/rpclimits"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	edgeObjectsPrefix      = "/v1/objects/"
	edgeTokenPath          = "/v1/objects/token"
	edgeBlobsPrefix        = "/v1/objects/blobs/"
	edgeTreesPrefix        = "/v1/objects/trees/"
	edgeBlobsBatchPath     = "/v1/objects/blobs:batch"
	edgeTreesBatchPath     = "/v1/objects/trees:batch"
	edgeBatchBinaryMIME    = "application/vnd.gitslice.batch.v1"
	edgeBatchBinaryMagic   = "GSB1"
	edgeImmutableCacheCtrl = "private, max-age=31536000, immutable"

	// EdgeBatchMaxItems caps the number of object IDs per :batch request.
	EdgeBatchMaxItems = 256
	// EdgeBatchMaxBytes caps total raw object bytes returned by a single :batch request.
	EdgeBatchMaxBytes int64 = 32 << 20

	maxEdgeTokenMintBodyBytes  int64 = 64 << 10
	maxEdgeBatchReqBodyBytes   int64 = 1 << 20
	maxEdgeTreeBytes           int64 = 32 << 20
	maxEdgeCompressBufferBytes int64 = 16 << 20
	edgeCompressMinBytes             = 256
	edgeBatchFetchConcurrency        = 32
	edgePresignMaxTTL                = 5 * time.Minute
	edgePresignMinTTL                = 10 * time.Second
)

// Presigner is an optional interface implemented by object stores (such as an
// R2/S3 store) that can emit short-lived presigned GET URLs for loose objects.
// Returning ok=false signals the handler to fall back to streaming from origin.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, bool, error)
}

// RangePresigner is an optional interface implemented by object stores (such
// as an R2/S3 store) that can emit short-lived presigned byte-range GET URLs
// for uncompressed (CodecRaw) packed objects.
type RangePresigner interface {
	PresignGetRange(ctx context.Context, key string, offset, length int64, ttl time.Duration) (string, bool, error)
}

// EdgeReadHandlerConfig configures the immutable HTTP object read data plane.
type EdgeReadHandlerConfig struct {
	ResolvePrincipal PrincipalResolver
	Auth             storage.RoleLookupStore
	Blobs            storage.BlobStore
	Repository       storage.RepositoryStore
	Slices           storage.SliceStore
	ObjectStore      service.ObjectStore
	// RawObjectStore is the unwrapped backing store (e.g. *r2.Store) checked
	// for Presigner/RangePresigner so zero-egress redirects work even when
	// ObjectStore is wrapped by cache.Store and packed.Store.
	RawObjectStore service.ObjectStore
	// PackedObjects optionally supplies the packfile location index so
	// tryPresignRedirect knows whether an object is loose, raw-packed, or
	// compressed-packed.
	PackedObjects packed.Index
	TokenKey      []byte
	Now           func() time.Time
	MaxBatchItems int
	MaxBatchBytes int64
}

type edgeReadHandler struct {
	resolve        PrincipalResolver
	svc            *service.EdgeReadService
	objectStore    service.ObjectStore
	rawObjectStore service.ObjectStore
	packedObjects  packed.Index
	maxBatchItems  int
	maxBatchBytes  int64
	zstdPool       sync.Pool
	gzipPool       sync.Pool
}

// NewEdgeReadHandler constructs the HTTP handler serving:
//   - POST /v1/objects/token
//   - GET/HEAD /v1/objects/blobs/{blob_id}
//   - GET/HEAD /v1/objects/trees/{tree_id}
//   - POST /v1/objects/blobs:batch
//   - POST /v1/objects/trees:batch
func NewEdgeReadHandler(cfg EdgeReadHandlerConfig) http.Handler {
	maxItems := cfg.MaxBatchItems
	if maxItems <= 0 || maxItems > EdgeBatchMaxItems {
		maxItems = EdgeBatchMaxItems
	}
	maxBytes := cfg.MaxBatchBytes
	if maxBytes <= 0 || maxBytes > EdgeBatchMaxBytes {
		maxBytes = EdgeBatchMaxBytes
	}
	if maxBytes > rpclimits.MaxUnaryMessageBytes {
		maxBytes = rpclimits.MaxUnaryMessageBytes
	}
	return &edgeReadHandler{
		resolve: cfg.ResolvePrincipal,
		svc: &service.EdgeReadService{
			Auth:        cfg.Auth,
			Blobs:       cfg.Blobs,
			Repository:  cfg.Repository,
			Slices:      cfg.Slices,
			ObjectStore: cfg.ObjectStore,
			TokenKey:    cfg.TokenKey,
			Now:         cfg.Now,
		},
		objectStore:    cfg.ObjectStore,
		rawObjectStore: cfg.RawObjectStore,
		packedObjects:  cfg.PackedObjects,
		maxBatchItems:  maxItems,
		maxBatchBytes:  maxBytes,
	}
}

// mountEdgeReadRoutes dispatches /v1/objects/* to edge while preserving all
// other gateway routes untouched.
func mountEdgeReadRoutes(base, edge http.Handler) http.Handler {
	if edge == nil {
		return base
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, edgeObjectsPrefix) {
			edge.ServeHTTP(w, r)
			return
		}
		base.ServeHTTP(w, r)
	})
}

func (h *edgeReadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == edgeTokenPath:
		h.handleMintToken(w, r)
	case path == edgeBlobsBatchPath:
		h.handleBatchBlobs(w, r)
	case path == edgeTreesBatchPath:
		h.handleBatchTrees(w, r)
	case strings.HasPrefix(path, edgeBlobsPrefix):
		h.handleGetBlob(w, r)
	case strings.HasPrefix(path, edgeTreesPrefix):
		h.handleGetTree(w, r)
	default:
		writeEdgeError(w, http.StatusNotFound, "not found")
	}
}

func (h *edgeReadHandler) handleMintToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeEdgeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx, err := h.authenticateNormalCaller(r)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="gitslice"`)
		writeEdgeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	bodyLimit := minInt64(maxEdgeTokenMintBodyBytes, rpclimits.MaxUnaryMessageBytes)
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
	var req service.EdgeTokenMintRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		if isMaxBytesError(err) {
			writeEdgeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeEdgeError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
		return
	}

	resp, err := h.svc.MintToken(ctx, req)
	if err != nil {
		writeEdgeServiceError(w, err)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *edgeReadHandler) authenticateNormalCaller(r *http.Request) (context.Context, error) {
	token, ok, err := authctx.ParseBearerAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		return nil, err
	}
	if !ok || token == "" {
		return nil, errors.New("missing bearer token")
	}
	if h.resolve == nil {
		return nil, errors.New("authentication is not configured")
	}
	principal, err := h.resolve(r.Context(), token)
	if err != nil || principal == nil {
		return nil, errors.New("invalid bearer token")
	}
	return authctx.WithPrincipal(r.Context(), *principal), nil
}

func (h *edgeReadHandler) verifyCapabilityToken(r *http.Request) (service.EdgeReadClaims, int, string) {
	token, err := extractEdgeCapabilityToken(r)
	if err != nil || token == "" {
		return service.EdgeReadClaims{}, http.StatusUnauthorized, "missing edge read token"
	}
	claims, err := h.svc.VerifyToken(token)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrEdgeTokenKeyMissing):
			return service.EdgeReadClaims{}, http.StatusServiceUnavailable, err.Error()
		case errors.Is(err, service.ErrEdgeTokenExpired):
			return service.EdgeReadClaims{}, http.StatusUnauthorized, err.Error()
		default:
			return service.EdgeReadClaims{}, http.StatusUnauthorized, "invalid edge read token"
		}
	}
	return claims, 0, ""
}

func extractEdgeCapabilityToken(r *http.Request) (string, error) {
	if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); authHeader != "" {
		tok, ok, err := authctx.ParseBearerAuthorization(authHeader)
		if err != nil {
			return "", err
		}
		if ok {
			return tok, nil
		}
	}
	if tok := strings.TrimSpace(r.Header.Get("X-Gitslice-Edge-Token")); tok != "" {
		return tok, nil
	}
	return "", nil
}

func parseSingleObjectID(r *http.Request, prefix string) (string, error) {
	rawPath := r.URL.EscapedPath()
	if rawPath == "" {
		rawPath = r.URL.Path
	}
	rest, ok := strings.CutPrefix(rawPath, prefix)
	if !ok || rest == "" {
		return "", errors.New("missing object id")
	}
	lower := strings.ToLower(rest)
	if strings.Contains(rest, "/") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return "", errors.New("invalid object id")
	}
	if err := service.ValidateEdgeObjectID(rest); err != nil {
		return "", err
	}
	return rest, nil
}

func (h *edgeReadHandler) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeEdgeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	blobID, err := parseSingleObjectID(r, edgeBlobsPrefix)
	if err != nil {
		writeEdgeError(w, http.StatusBadRequest, err.Error())
		return
	}
	claims, statusCode, msg := h.verifyCapabilityToken(r)
	if statusCode != 0 {
		if statusCode == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gitslice-edge"`)
		}
		writeEdgeError(w, statusCode, msg)
		return
	}

	allowed, err := h.svc.AuthorizeBlobs(r.Context(), claims, []string{blobID})
	if err != nil {
		writeEdgeServiceError(w, err)
		return
	}
	if !allowed[blobID] {
		writeEdgeError(w, http.StatusForbidden, "blob is not accessible with this token")
		return
	}

	etag := `"` + blobID + `"`
	if etagHeaderMatches(r.Header.Get("If-None-Match"), etag) {
		setImmutableHeaders(w, etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}

	objectKey := objectstore.BlobKey(blobID)
	if wantsPresignRedirect(r) && h.tryPresignRedirect(w, r, claims, objectKey) {
		return
	}

	if h.objectStore == nil {
		writeEdgeError(w, http.StatusServiceUnavailable, "object store is not configured")
		return
	}
	rc, err := h.objectStore.Get(r.Context(), objectKey, 0, 0)
	if err != nil {
		if isObjectNotFound(err) {
			writeEdgeError(w, http.StatusNotFound, "blob not found")
			return
		}
		writeEdgeError(w, http.StatusInternalServerError, "failed to read blob")
		return
	}
	defer rc.Close()

	// Buffer small/medium blobs (<= 16 MiB) so we can compute exact
	// Content-Length and apply zstd/gzip compression; stream larger blobs raw.
	head, err := io.ReadAll(io.LimitReader(rc, maxEdgeCompressBufferBytes+1))
	if err != nil {
		writeEdgeError(w, http.StatusInternalServerError, "failed to read blob")
		return
	}

	setImmutableHeaders(w, etag)
	w.Header().Set("Content-Type", "application/octet-stream")
	if int64(len(head)) <= maxEdgeCompressBufferBytes {
		h.writeCompressedOrRaw(w, r, head)
		return
	}
	// Large blob (> 16 MiB): stream uncompressed without holding full body in RAM.
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, io.MultiReader(bytes.NewReader(head), rc))
}

func (h *edgeReadHandler) handleGetTree(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeEdgeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	treeID, err := parseSingleObjectID(r, edgeTreesPrefix)
	if err != nil {
		writeEdgeError(w, http.StatusBadRequest, err.Error())
		return
	}
	claims, statusCode, msg := h.verifyCapabilityToken(r)
	if statusCode != 0 {
		if statusCode == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gitslice-edge"`)
		}
		writeEdgeError(w, statusCode, msg)
		return
	}

	allowed, err := h.svc.AuthorizeTrees(r.Context(), claims, []string{treeID})
	if err != nil {
		writeEdgeServiceError(w, err)
		return
	}
	if !allowed[treeID] {
		writeEdgeError(w, http.StatusForbidden, "tree is not accessible with this token")
		return
	}

	etag := `"` + treeID + `"`
	if etagHeaderMatches(r.Header.Get("If-None-Match"), etag) {
		setImmutableHeaders(w, etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}

	objectKey := treestore.Key(treeID)
	if wantsPresignRedirect(r) && h.tryPresignRedirect(w, r, claims, objectKey) {
		return
	}

	data, err := h.readTreeBytes(r.Context(), treeID)
	if err != nil {
		if isObjectNotFound(err) {
			writeEdgeError(w, http.StatusNotFound, "tree not found")
			return
		}
		if errors.Is(err, errEdgeObjectTooLarge) {
			writeEdgeError(w, http.StatusRequestEntityTooLarge, "tree exceeds maximum size")
			return
		}
		writeEdgeError(w, http.StatusInternalServerError, "failed to read tree")
		return
	}

	setImmutableHeaders(w, etag)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	h.writeCompressedOrRaw(w, r, data)
}

var (
	errEdgeObjectTooLarge = errors.New("edge object exceeds size limit")
	emptyTreeJSONPayload  = []byte(`{"version":"gitslice.tree.v1","entries":[]}`)
)

func (h *edgeReadHandler) readTreeBytes(ctx context.Context, treeID string) ([]byte, error) {
	if h.objectStore == nil {
		if treeID == treestore.EmptyRootID() {
			return emptyTreeJSONPayload, nil
		}
		return nil, storage.ErrNotFound
	}
	rc, err := h.objectStore.Get(ctx, treestore.Key(treeID), 0, 0)
	if err != nil {
		if isObjectNotFound(err) && treeID == treestore.EmptyRootID() {
			return emptyTreeJSONPayload, nil
		}
		return nil, err
	}
	defer rc.Close()

	limit := minInt64(maxEdgeTreeBytes, rpclimits.MaxUnaryMessageBytes)
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errEdgeObjectTooLarge
	}
	return data, nil
}

type edgeBatchRequest struct {
	IDs     []string `json:"ids"`
	BlobIDs []string `json:"blob_ids,omitempty"`
	TreeIDs []string `json:"tree_ids,omitempty"`
}

type edgeBatchBlobItem struct {
	ID         string `json:"id"`
	Found      bool   `json:"found"`
	Size       int64  `json:"size,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
}

type edgeBatchBlobsResponse struct {
	Objects []edgeBatchBlobItem `json:"objects"`
	Missing []string            `json:"missing,omitempty"`
}

type edgeBatchTreeItem struct {
	ID    string          `json:"id"`
	Found bool            `json:"found"`
	Tree  json.RawMessage `json:"tree,omitempty"`
}

type edgeBatchTreesResponse struct {
	Objects []edgeBatchTreeItem `json:"objects"`
	Missing []string            `json:"missing,omitempty"`
}

type fetchedBatchObject struct {
	id    string
	found bool
	data  []byte
}

func (h *edgeReadHandler) handleBatchBlobs(w http.ResponseWriter, r *http.Request) {
	h.handleBatch(w, r, service.EdgeObjectKindBlobs)
}

func (h *edgeReadHandler) handleBatchTrees(w http.ResponseWriter, r *http.Request) {
	h.handleBatch(w, r, service.EdgeObjectKindTrees)
}

func (h *edgeReadHandler) handleBatch(w http.ResponseWriter, r *http.Request, kind service.EdgeObjectKind) {
	if r.Method != http.MethodPost {
		writeEdgeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims, statusCode, msg := h.verifyCapabilityToken(r)
	if statusCode != 0 {
		if statusCode == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gitslice-edge"`)
		}
		writeEdgeError(w, statusCode, msg)
		return
	}
	if !claims.AllowsKind(kind) {
		writeEdgeError(w, http.StatusForbidden, "token scope does not allow this object kind")
		return
	}

	reqLimit := minInt64(maxEdgeBatchReqBodyBytes, rpclimits.MaxUnaryMessageBytes)
	r.Body = http.MaxBytesReader(w, r.Body, reqLimit)
	var req edgeBatchRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		if isMaxBytesError(err) {
			writeEdgeError(w, http.StatusRequestEntityTooLarge, "batch request body too large")
			return
		}
		writeEdgeError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
		return
	}

	rawIDs := req.IDs
	if len(rawIDs) == 0 {
		if kind == service.EdgeObjectKindBlobs {
			rawIDs = req.BlobIDs
		} else {
			rawIDs = req.TreeIDs
		}
	}
	if len(rawIDs) == 0 {
		writeEdgeError(w, http.StatusBadRequest, "ids must be non-empty")
		return
	}
	if len(rawIDs) > h.maxBatchItems {
		writeEdgeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("batch request exceeds maximum of %d items", h.maxBatchItems))
		return
	}

	ids := make([]string, 0, len(rawIDs))
	seen := make(map[string]struct{}, len(rawIDs))
	for _, raw := range rawIDs {
		id := strings.TrimSpace(raw)
		if err := service.ValidateEdgeObjectID(id); err != nil {
			writeEdgeError(w, http.StatusBadRequest, fmt.Sprintf("invalid object id %q: %v", raw, err))
			return
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	var (
		allowed map[string]bool
		err     error
	)
	if kind == service.EdgeObjectKindBlobs {
		allowed, err = h.svc.AuthorizeBlobs(r.Context(), claims, ids)
	} else {
		allowed, err = h.svc.AuthorizeTrees(r.Context(), claims, ids)
	}
	if err != nil {
		writeEdgeServiceError(w, err)
		return
	}
	for _, id := range ids {
		if !allowed[id] {
			writeEdgeError(w, http.StatusForbidden, fmt.Sprintf("object %s is not accessible with this token", id))
			return
		}
	}

	if h.objectStore == nil && kind == service.EdgeObjectKindBlobs {
		writeEdgeError(w, http.StatusServiceUnavailable, "object store is not configured")
		return
	}

	results := make([]fetchedBatchObject, len(ids))
	var totalBytes atomic.Int64
	g, groupCtx := errgroup.WithContext(r.Context())
	g.SetLimit(edgeBatchFetchConcurrency)

	for i, id := range ids {
		i, id := i, id
		g.Go(func() error {
			var (
				data []byte
				err  error
			)
			if kind == service.EdgeObjectKindTrees {
				data, err = h.readTreeBytes(groupCtx, id)
			} else {
				rc, getErr := h.objectStore.Get(groupCtx, objectstore.BlobKey(id), 0, 0)
				if getErr != nil {
					err = getErr
				} else {
					defer rc.Close()
					remaining := h.maxBatchBytes - totalBytes.Load()
					if remaining < 0 {
						return errEdgeObjectTooLarge
					}
					data, err = io.ReadAll(io.LimitReader(rc, remaining+1))
					if err == nil && int64(len(data)) > remaining {
						err = errEdgeObjectTooLarge
					}
				}
			}
			if err != nil {
				if isObjectNotFound(err) {
					results[i] = fetchedBatchObject{id: id, found: false}
					return nil
				}
				return err
			}
			if totalBytes.Add(int64(len(data))) > h.maxBatchBytes {
				return errEdgeObjectTooLarge
			}
			results[i] = fetchedBatchObject{id: id, found: true, data: data}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		if errors.Is(err, errEdgeObjectTooLarge) {
			writeEdgeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("batch response exceeds %d byte limit", h.maxBatchBytes))
			return
		}
		writeEdgeError(w, http.StatusInternalServerError, "failed to fetch batch objects")
		return
	}

	w.Header().Set("Cache-Control", "private, no-store")
	appendVaryHeader(w.Header(), "Accept-Encoding")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if acceptsMediaType(r.Header.Get("Accept"), edgeBatchBinaryMIME) {
		payload := encodeBinaryBatch(results)
		w.Header().Set("Content-Type", edgeBatchBinaryMIME)
		h.writeCompressedOrRaw(w, r, payload)
		return
	}

	var payload []byte
	if kind == service.EdgeObjectKindBlobs {
		resp := edgeBatchBlobsResponse{Objects: make([]edgeBatchBlobItem, 0, len(results))}
		for _, item := range results {
			if !item.found {
				resp.Missing = append(resp.Missing, item.id)
				resp.Objects = append(resp.Objects, edgeBatchBlobItem{ID: item.id, Found: false})
				continue
			}
			resp.Objects = append(resp.Objects, edgeBatchBlobItem{
				ID:         item.id,
				Found:      true,
				Size:       int64(len(item.data)),
				DataBase64: base64.StdEncoding.EncodeToString(item.data),
			})
		}
		payload, err = json.Marshal(resp)
	} else {
		resp := edgeBatchTreesResponse{Objects: make([]edgeBatchTreeItem, 0, len(results))}
		for _, item := range results {
			if !item.found {
				resp.Missing = append(resp.Missing, item.id)
				resp.Objects = append(resp.Objects, edgeBatchTreeItem{ID: item.id, Found: false})
				continue
			}
			resp.Objects = append(resp.Objects, edgeBatchTreeItem{
				ID:    item.id,
				Found: true,
				Tree:  json.RawMessage(item.data),
			})
		}
		payload, err = json.Marshal(resp)
	}
	if err != nil {
		writeEdgeError(w, http.StatusInternalServerError, "failed to encode batch response")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	h.writeCompressedOrRaw(w, r, payload)
}

// encodeBinaryBatch encodes objects in the GSB1 length-framed binary format:
//
//	[4B magic "GSB1"][4B uint32 count]
//	repeat count:
//	  [2B uint16 idLen][idLen B utf-8 id][1B status: 0=ok, 1=missing][4B uint32 dataLen][dataLen B data]
func encodeBinaryBatch(items []fetchedBatchObject) []byte {
	total := 8
	for _, item := range items {
		total += 2 + len(item.id) + 1 + 4 + len(item.data)
	}
	buf := make([]byte, 0, total)
	buf = append(buf, edgeBatchBinaryMagic...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(items)))
	for _, item := range items {
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(item.id)))
		buf = append(buf, item.id...)
		if item.found {
			buf = append(buf, 0)
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(item.data)))
			buf = append(buf, item.data...)
		} else {
			buf = append(buf, 1)
			buf = binary.BigEndian.AppendUint32(buf, 0)
		}
	}
	return buf
}

func (h *edgeReadHandler) tryPresignRedirect(w http.ResponseWriter, r *http.Request, claims service.EdgeReadClaims, objectKey string) bool {
	presignStore := h.rawObjectStore
	if presignStore == nil {
		presignStore = h.objectStore
	}
	presigner, ok := presignStore.(Presigner)
	if !ok {
		return false
	}
	ttl := edgePresignMaxTTL
	now := time.Now().UTC()
	if h.svc != nil && h.svc.Now != nil {
		now = h.svc.Now().UTC()
	}
	remaining := time.Until(time.Unix(claims.ExpiresAt, 0))
	if h.svc != nil && h.svc.Now != nil {
		remaining = time.Unix(claims.ExpiresAt, 0).Sub(now)
	}
	if remaining < ttl {
		ttl = remaining
	}
	if ttl < edgePresignMinTTL {
		ttl = edgePresignMinTTL
	}
	var (
		url string
		err error
	)
	if h.packedObjects != nil {
		loc, found, lookupErr := h.packedObjects.Lookup(r.Context(), objectKey)
		if lookupErr != nil {
			return false
		}
		if found {
			if loc.Codec != packed.CodecRaw || loc.Offset < 0 || loc.Length <= 0 || strings.TrimSpace(loc.PackKey) == "" {
				return false
			}
			rangePresigner, hasRange := presigner.(RangePresigner)
			if !hasRange {
				return false
			}
			url, ok, err = rangePresigner.PresignGetRange(r.Context(), loc.PackKey, loc.Offset, loc.Length, ttl)
		} else {
			url, ok, err = presigner.PresignGet(r.Context(), objectKey, ttl)
		}
	} else {
		url, ok, err = presigner.PresignGet(r.Context(), objectKey, ttl)
	}
	if err != nil || !ok || strings.TrimSpace(url) == "" {
		return false
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Location", url)
	w.WriteHeader(http.StatusTemporaryRedirect)
	return true
}

func wantsPresignRedirect(r *http.Request) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("redirect")))
	return v == "1" || v == "true"
}

func (h *edgeReadHandler) writeCompressedOrRaw(w http.ResponseWriter, r *http.Request, raw []byte) {
	enc := negotiateContentEncoding(r.Header.Get("Accept-Encoding"))
	body := raw
	if enc != "" && len(raw) >= edgeCompressMinBytes {
		if compressed, ok := h.compressBytes(enc, raw); ok && len(compressed) < len(raw) {
			w.Header().Set("Content-Encoding", enc)
			body = compressed
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func (h *edgeReadHandler) compressBytes(encoding string, raw []byte) ([]byte, bool) {
	switch encoding {
	case "zstd":
		var enc *zstd.Encoder
		if pooled := h.zstdPool.Get(); pooled != nil {
			enc = pooled.(*zstd.Encoder)
		} else {
			var err error
			enc, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
			if err != nil {
				return nil, false
			}
		}
		out := enc.EncodeAll(raw, make([]byte, 0, len(raw)/2))
		h.zstdPool.Put(enc)
		return out, true
	case "gzip":
		var buf bytes.Buffer
		var gw *gzip.Writer
		if pooled := h.gzipPool.Get(); pooled != nil {
			gw = pooled.(*gzip.Writer)
			gw.Reset(&buf)
		} else {
			var err error
			gw, err = gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
			if err != nil {
				return nil, false
			}
		}
		_, err := gw.Write(raw)
		closeErr := gw.Close()
		gw.Reset(io.Discard)
		h.gzipPool.Put(gw)
		if err != nil || closeErr != nil {
			return nil, false
		}
		return buf.Bytes(), true
	default:
		return nil, false
	}
}

// negotiateContentEncoding selects "zstd" > "gzip" > "" from Accept-Encoding
// while honoring q=0 exclusions.
func negotiateContentEncoding(header string) string {
	if strings.TrimSpace(header) == "" {
		return ""
	}
	var zstdQ, gzipQ float64
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(fields[0]))
		q := 1.0
		for _, param := range fields[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					q = parsed
				}
			}
		}
		switch coding {
		case "zstd":
			if q > zstdQ {
				zstdQ = q
			}
		case "gzip":
			if q > gzipQ {
				gzipQ = q
			}
		}
	}
	if zstdQ > 0 && zstdQ >= gzipQ {
		return "zstd"
	}
	if gzipQ > 0 {
		return "gzip"
	}
	return ""
}

func acceptsMediaType(acceptHeader, target string) bool {
	for _, part := range strings.Split(acceptHeader, ",") {
		media := strings.TrimSpace(strings.Split(part, ";")[0])
		if strings.EqualFold(media, target) {
			return true
		}
	}
	return false
}

func setImmutableHeaders(w http.ResponseWriter, etag string) {
	w.Header().Set("Cache-Control", edgeImmutableCacheCtrl)
	w.Header().Set("ETag", etag)
	appendVaryHeader(w.Header(), "Authorization")
	appendVaryHeader(w.Header(), "X-Gitslice-Edge-Token")
	appendVaryHeader(w.Header(), "Accept-Encoding")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func appendVaryHeader(h http.Header, value string) {
	for _, existing := range h.Values("Vary") {
		for _, token := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(token), value) {
				return
			}
		}
	}
	h.Add("Vary", value)
}

func etagHeaderMatches(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" || c == etag || c == "W/"+etag {
			return true
		}
	}
	return false
}

func decodeStrictJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing data after JSON object")
	}
	return nil
}

func isMaxBytesError(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

func isObjectNotFound(err error) bool {
	return errors.Is(err, storage.ErrNotFound) || errors.Is(err, treestore.ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

func writeEdgeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrEdgeTokenKeyMissing):
		writeEdgeError(w, http.StatusServiceUnavailable, err.Error())
		return
	case errors.Is(err, service.ErrEdgeTokenScopeDenied):
		writeEdgeError(w, http.StatusForbidden, err.Error())
		return
	case errors.Is(err, service.ErrEdgeTokenExpired), errors.Is(err, service.ErrEdgeTokenInvalid):
		writeEdgeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unauthenticated:
			writeEdgeError(w, http.StatusUnauthorized, st.Message())
		case codes.PermissionDenied:
			writeEdgeError(w, http.StatusForbidden, st.Message())
		case codes.NotFound:
			writeEdgeError(w, http.StatusNotFound, st.Message())
		case codes.InvalidArgument:
			writeEdgeError(w, http.StatusBadRequest, st.Message())
		case codes.ResourceExhausted:
			writeEdgeError(w, http.StatusTooManyRequests, st.Message())
		default:
			writeEdgeError(w, http.StatusInternalServerError, st.Message())
		}
		return
	}
	if errors.Is(err, storage.ErrNotFound) {
		writeEdgeError(w, http.StatusNotFound, "not found")
		return
	}
	if errors.Is(err, storage.ErrUnauthorized) {
		writeEdgeError(w, http.StatusForbidden, "permission denied")
		return
	}
	writeEdgeError(w, http.StatusInternalServerError, "internal error")
}

func writeEdgeError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

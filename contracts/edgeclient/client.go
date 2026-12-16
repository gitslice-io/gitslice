// Package edgeclient implements a shared Go client for Gitslice's immutable
// HTTP object read data plane (/v1/objects/*).
//
// It manages short-lived HMAC capability token minting and automatic
// single-flight refresh (/v1/objects/token), single-object blob and tree reads
// (including /v1/objects/blobs/{id}?redirect=1 with Authorization stripping on
// cross-host 307 redirects to presigned R2/S3 URLs), batched fetches via the
// GSB1 binary protocol (/v1/objects/blobs:batch and /v1/objects/trees:batch),
// zstd/gzip decompression, mandatory SHA-256 verification, and structured
// FallbackError signaling for transparent RPC fallback.
package edgeclient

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
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/core/objectid"
)

// TreeNode is the wire representation of a gitslice.tree.v1 directory node
// returned by /v1/objects/trees/*. Defining it here avoids linking server
// storage packages (core/treestore) into client binaries such as cmd/gs.
type TreeNode struct {
	Version string      `json:"version"`
	Entries []TreeEntry `json:"entries"`
}

// TreeEntry is one directory entry inside a [TreeNode].
type TreeEntry struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Mode        uint32 `json:"mode,omitempty"`
	TreeID      string `json:"tree_id,omitempty"`
	BlobID      string `json:"blob_id,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
	Size        int64  `json:"size,omitempty"`
}

const (
	batchBinaryMIME  = "application/vnd.gitslice.batch.v1"
	batchBinaryMagic = "GSB1"

	defaultRefreshMargin = 60 * time.Second
	defaultMaxBatchItems = 256
	maxBlobResponseBytes = 128 << 20
	maxTreeResponseBytes = 32 << 20
	maxBatchRespBytes    = 64 << 20
	maxErrorBodyBytes    = 8 << 10
)

var (
	// ErrNotFound indicates the requested object does not exist.
	ErrNotFound = errors.New("edge object not found")
	// ErrUnauthorized indicates authentication or capability token failure.
	ErrUnauthorized = errors.New("edge read unauthorized")
	// ErrForbidden indicates the token or caller lacks permission for the object/slice.
	ErrForbidden = errors.New("edge read forbidden")
	// ErrContentHashMismatch indicates received bytes failed SHA-256 verification.
	ErrContentHashMismatch = errors.New("edge object sha256 content hash mismatch")
	// ErrEdgeUnavailable indicates the edge endpoint is unavailable or unsupported.
	ErrEdgeUnavailable = errors.New("edge read data plane unavailable")
)

// FallbackError wraps an error indicating the caller should fall back to origin
// gRPC/ConnectRPC reads (for example: network failure, 5xx/503/429, unsupported
// edge endpoint, batch size cap, or corrupted response payload).
type FallbackError struct {
	Op         string
	StatusCode int
	Reason     string
	Err        error
}

func (e *FallbackError) Error() string {
	if e == nil {
		return ""
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("edgeclient %s fallback (status %d): %s", e.Op, e.StatusCode, e.Reason)
	}
	if e.Err != nil {
		return fmt.Sprintf("edgeclient %s fallback (%s): %v", e.Op, e.Reason, e.Err)
	}
	return fmt.Sprintf("edgeclient %s fallback: %s", e.Op, e.Reason)
}

func (e *FallbackError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ShouldFallback reports whether err signals that the caller should fall back
// to the primary RPC data plane. Context cancellation is never a fallback.
func ShouldFallback(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var fb *FallbackError
	return errors.As(err, &fb)
}

// Config configures an edgeclient Client.
type Config struct {
	// EdgeBaseURL is the base URL serving /v1/objects/* (Cloudflare Worker or origin).
	EdgeBaseURL string
	// TokenBaseURL optionally overrides where POST /v1/objects/token is sent.
	// Defaults to EdgeBaseURL when empty.
	TokenBaseURL string

	// AuthToken is the caller's normal Gitslice bearer token for minting capability tokens.
	AuthToken string
	// AuthTokenProvider optionally returns a fresh normal bearer token on each mint call.
	AuthTokenProvider func(ctx context.Context) (string, error)

	// Slice scope for minted capability tokens.
	Account         string
	Slice           string
	SliceID         string
	CommitID        string
	Kind            string
	TokenTTLSeconds int

	// RefreshMargin refreshes the cached capability token this long before expiry.
	// Defaults to 60s.
	RefreshMargin time.Duration
	// MaxBatchItems overrides the per-request batch chunk size (default 256).
	MaxBatchItems int
	// PreferBinaryBatch requests GSB1 binary framing on :batch calls (default true).
	PreferBinaryBatch *bool
	// AllowRedirect appends ?redirect=1 on single-object GETs so the origin may
	// return 307 redirects to presigned R2/S3 URLs.
	AllowRedirect bool
	// HTTPClient optionally overrides the underlying HTTP client.
	HTTPClient *http.Client
	// Now optionally overrides time.Now for deterministic tests.
	Now func() time.Time
}

// Client fetches immutable blobs and trees from Gitslice's edge HTTP data plane.
type Client struct {
	edgeBaseURL       string
	tokenBaseURL      string
	authToken         string
	authTokenProvider func(ctx context.Context) (string, error)
	account           string
	slice             string
	sliceID           string
	commitID          string
	kind              string
	tokenTTLSeconds   int
	refreshMargin     time.Duration
	maxBatchItems     int
	preferBinaryBatch bool
	allowRedirect     bool
	httpClient        *http.Client
	nowFn             func() time.Time

	mu            sync.Mutex
	token         string
	tokenExpiry   time.Time
	refreshFlight *tokenRefresh
	zstdDecPool   sync.Pool
}

// EdgeBaseURL returns the configured base URL for /v1/objects/* requests.
func (c *Client) EdgeBaseURL() string {
	if c == nil {
		return ""
	}
	return c.edgeBaseURL
}

type tokenRefresh struct {
	done chan struct{}
	tok  string
	exp  time.Time
	err  error
}

// New constructs a validated edgeclient Client.
func New(cfg Config) (*Client, error) {
	edgeURL := strings.TrimRight(strings.TrimSpace(cfg.EdgeBaseURL), "/")
	if edgeURL == "" {
		return nil, errors.New("edgeclient: EdgeBaseURL is required")
	}
	tokenURL := strings.TrimRight(strings.TrimSpace(cfg.TokenBaseURL), "/")
	if tokenURL == "" {
		tokenURL = edgeURL
	}
	if strings.TrimSpace(cfg.SliceID) == "" && (strings.TrimSpace(cfg.Account) == "" || strings.TrimSpace(cfg.Slice) == "") {
		return nil, errors.New("edgeclient: account and slice (or slice_id) are required")
	}
	refreshMargin := cfg.RefreshMargin
	if refreshMargin <= 0 {
		refreshMargin = defaultRefreshMargin
	}
	maxBatch := cfg.MaxBatchItems
	if maxBatch <= 0 || maxBatch > defaultMaxBatchItems {
		maxBatch = defaultMaxBatchItems
	}
	preferBinary := true
	if cfg.PreferBinaryBatch != nil {
		preferBinary = *cfg.PreferBinaryBatch
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConns = 128
		transport.MaxIdleConnsPerHost = 64
		// Disable automatic transparent gzip so we handle zstd & gzip uniformly.
		transport.DisableCompression = true
		httpClient = &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
		}
	} else {
		// Copy shallowly so we can enforce CheckRedirect without mutating caller's client.
		copied := *httpClient
		httpClient = &copied
	}
	origRedirect := httpClient.CheckRedirect
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Never forward edge capability Authorization headers across redirects
		// (especially cross-host 307 redirects to presigned R2/S3 URLs).
		req.Header.Del("Authorization")
		req.Header.Del("X-Gitslice-Edge-Token")
		if origRedirect != nil {
			return origRedirect(req, via)
		}
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		return nil
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Client{
		edgeBaseURL:       edgeURL,
		tokenBaseURL:      tokenURL,
		authToken:         strings.TrimSpace(cfg.AuthToken),
		authTokenProvider: cfg.AuthTokenProvider,
		account:           strings.TrimSpace(cfg.Account),
		slice:             strings.TrimSpace(cfg.Slice),
		sliceID:           strings.TrimSpace(cfg.SliceID),
		commitID:          strings.TrimSpace(cfg.CommitID),
		kind:              strings.TrimSpace(cfg.Kind),
		tokenTTLSeconds:   cfg.TokenTTLSeconds,
		refreshMargin:     refreshMargin,
		maxBatchItems:     maxBatch,
		preferBinaryBatch: preferBinary,
		allowRedirect:     cfg.AllowRedirect,
		httpClient:        httpClient,
		nowFn:             nowFn,
	}, nil
}

// InvalidateToken clears any cached capability token so the next request mints a new one.
func (c *Client) InvalidateToken() {
	c.mu.Lock()
	c.token = ""
	c.tokenExpiry = time.Time{}
	c.mu.Unlock()
}

// EnsureToken returns a valid cached capability token or mints a fresh one
// using single-flight coordination across concurrent goroutines.
func (c *Client) EnsureToken(ctx context.Context) (string, error) {
	return c.getToken(ctx, false)
}

func (c *Client) getToken(ctx context.Context, forceRefresh bool) (string, error) {
	for {
		now := c.nowFn().UTC()
		c.mu.Lock()
		if !forceRefresh && c.token != "" && now.Add(c.refreshMargin).Before(c.tokenExpiry) {
			tok := c.token
			c.mu.Unlock()
			return tok, nil
		}
		flight := c.refreshFlight
		if flight == nil {
			flight = &tokenRefresh{done: make(chan struct{})}
			c.refreshFlight = flight
			// Detach from leader cancellation so canceling one caller never
			// aborts an in-flight token mint shared with uncanceled peers.
			refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			go func(f *tokenRefresh) {
				defer cancel()
				tok, exp, err := c.mintToken(refreshCtx)
				f.tok = tok
				f.exp = exp
				f.err = err
				c.mu.Lock()
				if err == nil {
					c.token = tok
					c.tokenExpiry = exp
				}
				if c.refreshFlight == f {
					c.refreshFlight = nil
				}
				close(f.done)
				c.mu.Unlock()
			}(flight)
		}
		c.mu.Unlock()

		select {
		case <-flight.done:
			if flight.err != nil {
				return "", flight.err
			}
			if flight.tok != "" && c.nowFn().UTC().Before(flight.exp) {
				return flight.tok, nil
			}
			forceRefresh = false
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

type mintTokenRequest struct {
	Account    string `json:"account,omitempty"`
	Slice      string `json:"slice,omitempty"`
	SliceID    string `json:"slice_id,omitempty"`
	CommitID   string `json:"commit_id,omitempty"`
	Kind       string `json:"kind,omitempty"`
	TTLSeconds int    `json:"ttl_seconds,omitempty"`
}

type mintTokenResponse struct {
	Token      string `json:"token"`
	ExpiresAt  string `json:"expires_at"`
	TTLSeconds int    `json:"ttl_seconds"`
}

func (c *Client) resolveAuthBearer(ctx context.Context) (string, error) {
	if c.authTokenProvider != nil {
		tok, err := c.authTokenProvider(ctx)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(tok), nil
	}
	return c.authToken, nil
}

func (c *Client) mintToken(ctx context.Context) (string, time.Time, error) {
	bearer, err := c.resolveAuthBearer(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	if bearer == "" {
		return "", time.Time{}, fmt.Errorf("%w: missing auth token", ErrUnauthorized)
	}

	reqPayload, err := json.Marshal(mintTokenRequest{
		Account:    c.account,
		Slice:      c.slice,
		SliceID:    c.sliceID,
		CommitID:   c.commitID,
		Kind:       c.kind,
		TTLSeconds: c.tokenTTLSeconds,
	})
	if err != nil {
		return "", time.Time{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenBaseURL+"/v1/objects/token", bytes.NewReader(reqPayload))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", time.Time{}, err
		}
		return "", time.Time{}, &FallbackError{Op: "MintToken", Reason: "transport error", Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg := c.readDecodedErrorSnippet(resp)
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return "", time.Time{}, fmt.Errorf("%w: %s", ErrUnauthorized, msg)
		case http.StatusForbidden:
			return "", time.Time{}, fmt.Errorf("%w: %s", ErrForbidden, msg)
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusServiceUnavailable, http.StatusTooManyRequests:
			return "", time.Time{}, &FallbackError{Op: "MintToken", StatusCode: resp.StatusCode, Reason: msg, Err: ErrEdgeUnavailable}
		default:
			if resp.StatusCode >= 500 {
				return "", time.Time{}, &FallbackError{Op: "MintToken", StatusCode: resp.StatusCode, Reason: msg, Err: ErrEdgeUnavailable}
			}
			return "", time.Time{}, fmt.Errorf("edgeclient MintToken: HTTP %d: %s", resp.StatusCode, msg)
		}
	}

	rawBody, err := c.decodeResponseBody("MintToken", resp, 64<<10)
	if err != nil {
		return "", time.Time{}, err
	}
	var out mintTokenResponse
	if err := json.Unmarshal(rawBody, &out); err != nil {
		return "", time.Time{}, &FallbackError{Op: "MintToken", Reason: "invalid token response json", Err: err}
	}
	if strings.TrimSpace(out.Token) == "" {
		return "", time.Time{}, &FallbackError{Op: "MintToken", Reason: "empty token returned", Err: ErrEdgeUnavailable}
	}
	var exp time.Time
	if out.ExpiresAt != "" {
		if parsed, err := time.Parse(time.RFC3339, out.ExpiresAt); err == nil {
			exp = parsed.UTC()
		}
	}
	if exp.IsZero() {
		ttl := time.Duration(out.TTLSeconds) * time.Second
		if ttl <= 0 {
			ttl = 5 * time.Minute
		}
		exp = c.nowFn().UTC().Add(ttl)
	}
	return out.Token, exp, nil
}

// GetBlob fetches a single immutable blob by content hash ("sha256:<64-hex>"),
// transparently decompresses zstd/gzip, and verifies SHA-256(body) == blobID.
func (c *Client) GetBlob(ctx context.Context, blobID string) ([]byte, error) {
	if err := validateObjectID(blobID); err != nil {
		return nil, err
	}
	endpoint := c.edgeBaseURL + "/v1/objects/blobs/" + blobID
	if c.allowRedirect {
		endpoint += "?redirect=1"
	}
	data, err := c.doAuthenticatedGET(ctx, "GetBlob", endpoint, maxBlobResponseBytes)
	if err != nil {
		return nil, err
	}
	if got := objectid.RawContentHash(data); got != blobID {
		return nil, &FallbackError{
			Op:     "GetBlob",
			Reason: fmt.Sprintf("expected %s got %s", blobID, got),
			Err:    ErrContentHashMismatch,
		}
	}
	return data, nil
}

// GetTree fetches a single immutable tree node ("sha256:<64-hex>"),
// decompresses zstd/gzip, parses the gitslice.tree.v1 JSON, and verifies that
// the decoded node hashes to treeID.
func (c *Client) GetTree(ctx context.Context, treeID string) (*TreeNode, []byte, error) {
	if err := validateObjectID(treeID); err != nil {
		return nil, nil, err
	}
	endpoint := c.edgeBaseURL + "/v1/objects/trees/" + treeID
	if c.allowRedirect {
		endpoint += "?redirect=1"
	}
	raw, err := c.doAuthenticatedGET(ctx, "GetTree", endpoint, maxTreeResponseBytes)
	if err != nil {
		return nil, nil, err
	}
	node, err := decodeAndVerifyTree(treeID, raw)
	if err != nil {
		return nil, nil, &FallbackError{
			Op:     "GetTree",
			Reason: err.Error(),
			Err:    ErrContentHashMismatch,
		}
	}
	return node, raw, nil
}

// GetBlobsBatch fetches multiple blobs in chunked POST /v1/objects/blobs:batch
// round-trips, decompressing zstd/gzip and verifying SHA-256 on every blob.
func (c *Client) GetBlobsBatch(ctx context.Context, blobIDs []string) (map[string][]byte, []string, error) {
	if len(blobIDs) == 0 {
		return map[string][]byte{}, nil, nil
	}
	unique, err := validateAndDedupeIDs(blobIDs)
	if err != nil {
		return nil, nil, err
	}

	found := make(map[string][]byte, len(unique))
	var missing []string
	for start := 0; start < len(unique); start += c.maxBatchItems {
		end := min(start+c.maxBatchItems, len(unique))
		chunk := unique[start:end]
		items, err := c.doBatchFetch(ctx, "GetBlobsBatch", "/v1/objects/blobs:batch", chunk, true)
		if err != nil {
			return nil, nil, err
		}
		expected := make(map[string]struct{}, len(chunk))
		for _, id := range chunk {
			expected[id] = struct{}{}
		}
		seen := make(map[string]struct{}, len(chunk))
		for _, item := range items {
			if _, ok := expected[item.id]; !ok {
				return nil, nil, &FallbackError{
					Op:     "GetBlobsBatch",
					Reason: fmt.Sprintf("unexpected blob id %q in batch response", item.id),
					Err:    ErrContentHashMismatch,
				}
			}
			seen[item.id] = struct{}{}
			if !item.found {
				missing = append(missing, item.id)
				continue
			}
			if got := objectid.RawContentHash(item.data); got != item.id {
				return nil, nil, &FallbackError{
					Op:     "GetBlobsBatch",
					Reason: fmt.Sprintf("blob %s hash mismatch: got %s", item.id, got),
					Err:    ErrContentHashMismatch,
				}
			}
			found[item.id] = item.data
		}
		if len(seen) != len(expected) {
			return nil, nil, &FallbackError{
				Op:     "GetBlobsBatch",
				Reason: fmt.Sprintf("incomplete batch response: got %d of %d items", len(seen), len(expected)),
				Err:    ErrEdgeUnavailable,
			}
		}
	}
	return found, missing, nil
}

// GetTreesBatch fetches multiple trees in chunked POST /v1/objects/trees:batch
// round-trips, verifying the content-addressed TreeID of every received node.
func (c *Client) GetTreesBatch(ctx context.Context, treeIDs []string) (map[string]*TreeNode, []string, error) {
	if len(treeIDs) == 0 {
		return map[string]*TreeNode{}, nil, nil
	}
	unique, err := validateAndDedupeIDs(treeIDs)
	if err != nil {
		return nil, nil, err
	}

	found := make(map[string]*TreeNode, len(unique))
	var missing []string
	for start := 0; start < len(unique); start += c.maxBatchItems {
		end := min(start+c.maxBatchItems, len(unique))
		chunk := unique[start:end]
		items, err := c.doBatchFetch(ctx, "GetTreesBatch", "/v1/objects/trees:batch", chunk, false)
		if err != nil {
			return nil, nil, err
		}
		expected := make(map[string]struct{}, len(chunk))
		for _, id := range chunk {
			expected[id] = struct{}{}
		}
		seen := make(map[string]struct{}, len(chunk))
		for _, item := range items {
			if _, ok := expected[item.id]; !ok {
				return nil, nil, &FallbackError{
					Op:     "GetTreesBatch",
					Reason: fmt.Sprintf("unexpected tree id %q in batch response", item.id),
					Err:    ErrContentHashMismatch,
				}
			}
			seen[item.id] = struct{}{}
			if !item.found {
				missing = append(missing, item.id)
				continue
			}
			node, err := decodeAndVerifyTree(item.id, item.data)
			if err != nil {
				return nil, nil, &FallbackError{
					Op:     "GetTreesBatch",
					Reason: err.Error(),
					Err:    ErrContentHashMismatch,
				}
			}
			found[item.id] = node
		}
		if len(seen) != len(expected) {
			return nil, nil, &FallbackError{
				Op:     "GetTreesBatch",
				Reason: fmt.Sprintf("incomplete batch response: got %d of %d items", len(seen), len(expected)),
				Err:    ErrEdgeUnavailable,
			}
		}
	}
	return found, missing, nil
}

func (c *Client) doAuthenticatedGET(ctx context.Context, op, endpoint string, maxBytes int64) ([]byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept-Encoding", "zstd, gzip")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			return nil, &FallbackError{Op: op, Reason: "transport error", Err: err}
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			c.InvalidateToken()
			continue
		}
		data, err := c.readAndDecodeBody(op, resp, maxBytes)
		_ = resp.Body.Close()
		return data, err
	}
	return nil, ErrUnauthorized
}

type batchItemResult struct {
	id    string
	found bool
	data  []byte
}

func (c *Client) doBatchFetch(ctx context.Context, op, path string, ids []string, isBlob bool) ([]batchItemResult, error) {
	reqBody, err := json.Marshal(struct {
		IDs []string `json:"ids"`
	}{IDs: ids})
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.edgeBaseURL+path, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", "zstd, gzip")
		if c.preferBinaryBatch {
			req.Header.Set("Accept", batchBinaryMIME+", application/json")
		} else {
			req.Header.Set("Accept", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			return nil, &FallbackError{Op: op, Reason: "transport error", Err: err}
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			c.InvalidateToken()
			continue
		}
		raw, err := c.readAndDecodeBody(op, resp, maxBatchRespBytes)
		contentType := resp.Header.Get("Content-Type")
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}

		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), batchBinaryMIME) {
			items, err := decodeBinaryBatch(raw)
			if err != nil {
				return nil, &FallbackError{Op: op, Reason: "corrupt binary batch response", Err: err}
			}
			return items, nil
		}
		items, err := decodeJSONBatch(raw, isBlob)
		if err != nil {
			return nil, &FallbackError{Op: op, Reason: "corrupt json batch response", Err: err}
		}
		return items, nil
	}
	return nil, ErrUnauthorized
}

func (c *Client) readAndDecodeBody(op string, resp *http.Response, maxBytes int64) ([]byte, error) {
	if resp.StatusCode != http.StatusOK {
		msg := c.readDecodedErrorSnippet(resp)
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, fmt.Errorf("%w: %s", ErrNotFound, msg)
		case http.StatusUnauthorized:
			return nil, fmt.Errorf("%w: %s", ErrUnauthorized, msg)
		case http.StatusForbidden:
			return nil, fmt.Errorf("%w: %s", ErrForbidden, msg)
		case http.StatusTooManyRequests, http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable:
			return nil, &FallbackError{Op: op, StatusCode: resp.StatusCode, Reason: msg, Err: ErrEdgeUnavailable}
		default:
			if resp.StatusCode >= 500 {
				return nil, &FallbackError{Op: op, StatusCode: resp.StatusCode, Reason: msg, Err: ErrEdgeUnavailable}
			}
			return nil, fmt.Errorf("edgeclient %s: HTTP %d: %s", op, resp.StatusCode, msg)
		}
	}
	return c.decodeResponseBody(op, resp, maxBytes)
}

func (c *Client) decodeResponseBody(op string, resp *http.Response, maxBytes int64) ([]byte, error) {
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	switch encoding {
	case "", "identity":
		return readBounded(resp.Body, maxBytes, op)
	case "gzip":
		gr, err := gzip.NewReader(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return nil, &FallbackError{Op: op, Reason: "invalid gzip stream", Err: err}
		}
		defer gr.Close()
		return readBounded(gr, maxBytes, op)
	case "zstd":
		var dec *zstd.Decoder
		if pooled := c.zstdDecPool.Get(); pooled != nil {
			dec = pooled.(*zstd.Decoder)
			if err := dec.Reset(io.LimitReader(resp.Body, maxBytes+1)); err != nil {
				return nil, &FallbackError{Op: op, Reason: "zstd reset failed", Err: err}
			}
		} else {
			var err error
			dec, err = zstd.NewReader(io.LimitReader(resp.Body, maxBytes+1), zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil, &FallbackError{Op: op, Reason: "zstd init failed", Err: err}
			}
		}
		data, err := readBounded(dec, maxBytes, op)
		_ = dec.Reset(nil)
		c.zstdDecPool.Put(dec)
		return data, err
	default:
		return nil, &FallbackError{Op: op, Reason: fmt.Sprintf("unsupported Content-Encoding %q", encoding), Err: ErrEdgeUnavailable}
	}
}

func (c *Client) readDecodedErrorSnippet(resp *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	decoded := raw
	switch encoding {
	case "gzip":
		if gr, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
			if b, err := io.ReadAll(io.LimitReader(gr, maxErrorBodyBytes)); err == nil {
				decoded = b
			}
			_ = gr.Close()
		}
	case "zstd":
		if dec, err := zstd.NewReader(bytes.NewReader(raw), zstd.WithDecoderConcurrency(1)); err == nil {
			if b, err := io.ReadAll(io.LimitReader(dec, maxErrorBodyBytes)); err == nil {
				decoded = b
			}
			dec.Close()
		}
	}
	return formatErrorSnippet(decoded)
}

func readBounded(r io.Reader, maxBytes int64, op string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, &FallbackError{Op: op, Reason: "read body failed", Err: err}
	}
	if int64(len(data)) > maxBytes {
		return nil, &FallbackError{Op: op, Reason: fmt.Sprintf("response exceeds %d byte limit", maxBytes), Err: ErrEdgeUnavailable}
	}
	return data, nil
}

func decodeBinaryBatch(raw []byte) ([]batchItemResult, error) {
	if len(raw) < 8 || string(raw[:4]) != batchBinaryMagic {
		return nil, errors.New("invalid GSB1 magic")
	}
	count := int(binary.BigEndian.Uint32(raw[4:8]))
	if count > defaultMaxBatchItems*4 {
		return nil, fmt.Errorf("GSB1 item count %d exceeds safe bound", count)
	}
	out := make([]batchItemResult, 0, count)
	pos := 8
	for i := 0; i < count; i++ {
		if pos+2 > len(raw) {
			return nil, io.ErrUnexpectedEOF
		}
		idLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
		pos += 2
		if pos+idLen+1+4 > len(raw) {
			return nil, io.ErrUnexpectedEOF
		}
		id := string(raw[pos : pos+idLen])
		pos += idLen
		statusByte := raw[pos]
		pos++
		dataLen := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		pos += 4
		if pos+dataLen > len(raw) {
			return nil, io.ErrUnexpectedEOF
		}
		var data []byte
		if dataLen > 0 {
			data = append([]byte(nil), raw[pos:pos+dataLen]...)
			pos += dataLen
		}
		out = append(out, batchItemResult{
			id:    id,
			found: statusByte == 0,
			data:  data,
		})
	}
	if pos != len(raw) {
		return nil, errors.New("trailing bytes in GSB1 batch response")
	}
	return out, nil
}

func decodeJSONBatch(raw []byte, isBlob bool) ([]batchItemResult, error) {
	if isBlob {
		var resp struct {
			Objects []struct {
				ID         string `json:"id"`
				Found      bool   `json:"found"`
				DataBase64 string `json:"data_base64"`
			} `json:"objects"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, err
		}
		out := make([]batchItemResult, 0, len(resp.Objects))
		for _, obj := range resp.Objects {
			if !obj.Found {
				out = append(out, batchItemResult{id: obj.ID, found: false})
				continue
			}
			data, err := base64.StdEncoding.DecodeString(obj.DataBase64)
			if err != nil {
				return nil, fmt.Errorf("decode base64 for %s: %w", obj.ID, err)
			}
			out = append(out, batchItemResult{id: obj.ID, found: true, data: data})
		}
		return out, nil
	}

	var resp struct {
		Objects []struct {
			ID    string          `json:"id"`
			Found bool            `json:"found"`
			Tree  json.RawMessage `json:"tree"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := make([]batchItemResult, 0, len(resp.Objects))
	for _, obj := range resp.Objects {
		if !obj.Found {
			out = append(out, batchItemResult{id: obj.ID, found: false})
			continue
		}
		out = append(out, batchItemResult{id: obj.ID, found: true, data: []byte(obj.Tree)})
	}
	return out, nil
}

func decodeAndVerifyTree(expectedTreeID string, raw []byte) (*TreeNode, error) {
	var node TreeNode
	if err := json.Unmarshal(raw, &node); err != nil {
		return nil, fmt.Errorf("decode tree %s: %w", expectedTreeID, err)
	}
	if node.Version != "" && node.Version != "gitslice.tree.v1" {
		return nil, fmt.Errorf("tree %s has unsupported version %q", expectedTreeID, node.Version)
	}
	node.Version = "gitslice.tree.v1"
	sort.Slice(node.Entries, func(i, j int) bool {
		return node.Entries[i].Name < node.Entries[j].Name
	})
	entries := make([]objectid.TreeEntry, 0, len(node.Entries))
	for _, e := range node.Entries {
		entries = append(entries, objectid.TreeEntry{
			Name:        e.Name,
			Kind:        e.Kind,
			Mode:        e.Mode,
			TreeID:      e.TreeID,
			BlobID:      e.BlobID,
			Size:        e.Size,
			ContentHash: e.ContentHash,
		})
	}
	if computed := objectid.TreeID(entries); computed != expectedTreeID {
		return nil, fmt.Errorf("tree %s content hash mismatch: computed %s", expectedTreeID, computed)
	}
	return &node, nil
}

func validateObjectID(id string) error {
	if len(id) != 71 || !strings.HasPrefix(id, "sha256:") {
		return fmt.Errorf("edgeclient: invalid object id %q", id)
	}
	for i := 7; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("edgeclient: invalid object id %q", id)
		}
	}
	return nil
}

func validateAndDedupeIDs(ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if err := validateObjectID(id); err != nil {
			return nil, err
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func formatErrorSnippet(b []byte) string {
	var parsed struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &parsed) == nil && strings.TrimSpace(parsed.Error) != "" {
		return strings.TrimSpace(parsed.Error)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "empty response"
	}
	return s
}

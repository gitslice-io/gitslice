package transfer

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/edgeclient"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type edgeClientContextKey struct{}

// WithEdgeClient attaches an *edgeclient.Client to ctx so downstream worktree
// hydration and batch fetch helpers can reuse a single token-caching edge
// client without widening every intermediate function signature.
func WithEdgeClient(ctx context.Context, client *edgeclient.Client) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		return ctx
	}
	return context.WithValue(ctx, edgeClientContextKey{}, client)
}

// EdgeClientFromContext retrieves an *edgeclient.Client previously attached
// with WithEdgeClient, or nil when absent.
func EdgeClientFromContext(ctx context.Context) *edgeclient.Client {
	if ctx == nil {
		return nil
	}
	client, _ := ctx.Value(edgeClientContextKey{}).(*edgeclient.Client)
	return client
}

const (
	// MaxEdgeBlobBytes matches edgeclient's single-object response ceiling (128 MiB).
	// Blobs larger than this skip Edge.GetBlob and stream directly via ReadBlobStream.
	MaxEdgeBlobBytes int64 = 128 << 20

	defaultEdgeHTTPTimeout     = 60 * time.Second
	defaultEdgeHeaderTimeout   = 10 * time.Second
	edgeUnavailableNegativeTTL = 2 * time.Minute
)

// EdgeConfig configures an immutable HTTP object read client (/v1/objects/*)
// derived from CLI/daemon connection settings.
type EdgeConfig struct {
	ServerAddr string
	EdgeURL    string
	Token      string
	Insecure   bool
	SliceRef   *corev1.SliceRef
	CommitID   string
}

var (
	sharedEdgeTransportOnce sync.Once
	sharedEdgeTransport     *http.Transport
	edgeUnavailableUntil    sync.Map // baseURL string -> time.Time
)

func pooledEdgeTransport() *http.Transport {
	sharedEdgeTransportOnce.Do(func() {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = 128
		tr.MaxIdleConnsPerHost = 64
		tr.IdleConnTimeout = 90 * time.Second
		tr.ResponseHeaderTimeout = defaultEdgeHeaderTimeout
		// Disable transparent stdlib gzip so edgeclient manages zstd & gzip directly.
		tr.DisableCompression = true
		sharedEdgeTransport = tr
	})
	return sharedEdgeTransport
}

// MarkEdgeUnavailable records that client's base URL does not currently serve
// /v1/objects/* (for example a gRPC-only port or older server) so subsequent
// NewEdgeClient calls in this process skip straight to gRPC for a short TTL.
func MarkEdgeUnavailable(client *edgeclient.Client) {
	if client == nil {
		return
	}
	baseURL := strings.TrimSpace(client.EdgeBaseURL())
	if baseURL == "" {
		return
	}
	edgeUnavailableUntil.Store(baseURL, time.Now().Add(edgeUnavailableNegativeTTL))
}

func isEdgeBaseURLUnavailable(baseURL string) bool {
	if baseURL == "" {
		return false
	}
	v, ok := edgeUnavailableUntil.Load(baseURL)
	if !ok {
		return false
	}
	until, _ := v.(time.Time)
	if time.Now().Before(until) {
		return true
	}
	edgeUnavailableUntil.Delete(baseURL)
	return false
}

// EdgeReadDisabled reports whether the edge HTTP object read data plane is
// explicitly disabled via GS_DISABLE_EDGE_READ.
func EdgeReadDisabled() bool {
	return isEnvTruthy(os.Getenv("GS_DISABLE_EDGE_READ"))
}

// NewEdgeClient constructs an *edgeclient.Client from cfg, respecting
// GS_DISABLE_EDGE_READ=1 and optional GS_EDGE_URL overrides. Returns (nil, nil)
// when edge reads are disabled or when required auth/address/slice fields are
// absent so callers transparently use gRPC.
func NewEdgeClient(cfg EdgeConfig) (*edgeclient.Client, error) {
	if EdgeReadDisabled() {
		return nil, nil
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, nil
	}
	if cfg.SliceRef == nil {
		return nil, nil
	}
	account := strings.TrimSpace(cfg.SliceRef.GetAccount())
	slice := strings.TrimSpace(cfg.SliceRef.GetSlice())
	if account == "" || slice == "" {
		return nil, nil
	}

	insecure := cfg.Insecure || isEnvTruthy(os.Getenv("GS_INSECURE"))
	baseURL := ResolveEdgeBaseURL(cfg.ServerAddr, cfg.EdgeURL, insecure)
	if baseURL == "" || isEdgeBaseURLUnavailable(baseURL) {
		return nil, nil
	}

	preferBinary := true
	return edgeclient.New(edgeclient.Config{
		EdgeBaseURL:       baseURL,
		AuthToken:         token,
		Account:           account,
		Slice:             slice,
		CommitID:          strings.TrimSpace(cfg.CommitID),
		AllowRedirect:     true,
		PreferBinaryBatch: &preferBinary,
		HTTPClient: &http.Client{
			Transport: pooledEdgeTransport(),
			Timeout:   defaultEdgeHTTPTimeout,
		},
	})
}

// ResolveEdgeBaseURL determines the HTTP(S) base URL for /v1/objects/* from an
// explicit override, GS_EDGE_URL, or ServerAddr. Loopback addresses and insecure
// connections default to http://; all other servers default to https://.
func ResolveEdgeBaseURL(serverAddr, explicitEdgeURL string, insecure bool) string {
	raw := strings.TrimSpace(explicitEdgeURL)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("GS_EDGE_URL"))
	}
	if raw == "" {
		raw = strings.TrimSpace(serverAddr)
	}
	if raw == "" {
		return ""
	}
	raw = strings.TrimRight(raw, "/")
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return raw
	}
	// Strip gRPC resolver prefixes if present.
	for _, prefix := range []string{"dns:///", "passthrough:///"} {
		if strings.HasPrefix(lower, prefix) {
			raw = raw[len(prefix):]
			lower = strings.ToLower(raw)
			break
		}
	}
	if raw == "" {
		return ""
	}
	scheme := "https://"
	if insecure || isLoopbackServerAddr(raw) {
		scheme = "http://"
	}
	return scheme + raw
}

// IsValidEdgeObjectID reports whether id has canonical "sha256:<64-lowercase-hex>" format.
func IsValidEdgeObjectID(id string) bool {
	if len(id) != 71 || !strings.HasPrefix(id, "sha256:") {
		return false
	}
	for i := 7; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ShouldDisableEdge reports whether err indicates that the remote server does
// not support or cannot serve the /v1/objects/* edge data plane, signaling that
// the caller should trip its circuit breaker and skip straight to gRPC for
// subsequent requests.
func ShouldDisableEdge(err error) bool {
	if !edgeclient.ShouldFallback(err) {
		return false
	}
	var fb *edgeclient.FallbackError
	if !errors.As(err, &fb) {
		return false
	}
	switch fb.StatusCode {
	case http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
		// Per-batch cap or transient throttling: fall back for this request only.
		return false
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusServiceUnavailable:
		return true
	}
	if fb.Op == "MintToken" {
		// Transport failure, 5xx, or ErrEdgeUnavailable during token minting means
		// the server is unreachable or does not serve /v1/objects/token.
		return true
	}
	return false
}

func isLoopbackServerAddr(addr string) bool {
	host := addr
	if slash := strings.IndexByte(host, '/'); slash >= 0 {
		host = host[:slash]
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isEnvTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

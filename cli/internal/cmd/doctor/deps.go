package doctor

import (
	"context"
	"net"
	"os"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"google.golang.org/grpc/metadata"
)

// Deps supplies root CLI runtime helpers that are not on clibase.App.
// Every function field is optional and falls back to a standalone default when nil.
type Deps struct {
	// DefaultServerAddr returns the default server gRPC address.
	DefaultServerAddr func() string
	// ResolveDialTarget strips any URI scheme from addr and reports whether TLS is enabled.
	ResolveDialTarget func(addr string) (target string, useTLS bool)
	// AuthContext attaches the user's bearer token to ctx for gRPC calls dialed via app.DialServer.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// ObjectCacheRoot returns the client object cache root directory without creating it.
	ObjectCacheRoot func() string
	// ServerHTTPBaseURL resolves a server address into its HTTP(S) base URL.
	ServerHTTPBaseURL func(serverAddr string, allowInsecure bool) string
	// Insecure mirrors Runner.Insecure for callers that enable plaintext HTTP/gRPC programmatically.
	Insecure bool
}

func (d Deps) defaultServerAddr() string {
	if d.DefaultServerAddr != nil {
		return d.DefaultServerAddr()
	}
	if value := os.Getenv("GS_SERVER_ADDR"); value != "" {
		return value
	}
	if value := os.Getenv("GITSLICE_GRPC_ADDR"); value != "" {
		return value
	}
	if value := os.Getenv("GITSLICE_SERVER_ADDR"); value != "" {
		return value
	}
	return "api.gitslice.io:443"
}

func (d Deps) resolveDialTarget(addr string) (string, bool) {
	if d.ResolveDialTarget != nil {
		return d.ResolveDialTarget(addr)
	}
	addr = strings.TrimSpace(addr)
	useTLS := false
	switch {
	case strings.HasPrefix(addr, "grpcs://"):
		addr, useTLS = strings.TrimPrefix(addr, "grpcs://"), true
	case strings.HasPrefix(addr, "https://"):
		addr, useTLS = strings.TrimPrefix(addr, "https://"), true
	case strings.HasPrefix(addr, "grpc://"):
		addr = strings.TrimPrefix(addr, "grpc://")
	case strings.HasPrefix(addr, "http://"):
		addr = strings.TrimPrefix(addr, "http://")
	}
	addr = strings.TrimSuffix(addr, "/")
	return addr, useTLS
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

func (d Deps) objectCacheRoot(app clibase.App) string {
	if d.ObjectCacheRoot != nil {
		return d.ObjectCacheRoot()
	}
	root := os.Getenv("GS_CLIENT_CACHE_DIR")
	if root == "" {
		root = os.Getenv("GITSLICE_CLIENT_CACHE_DIR")
	}
	if root == "" {
		root = clientcache.DefaultRoot(app.HomeDir(), app.Getenv)
	}
	return root
}

func (d Deps) serverHTTPBaseURL(serverAddr string, allowInsecure bool) string {
	if d.ServerHTTPBaseURL != nil {
		return d.ServerHTTPBaseURL(serverAddr, allowInsecure)
	}
	addr := strings.TrimSpace(serverAddr)
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "https://" + addr
	}
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if allowInsecure || isLoopback {
		return "http://" + addr
	}
	if port == "443" {
		return "https://" + host
	}
	return "https://" + addr
}

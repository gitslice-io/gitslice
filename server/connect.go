package server

//go:generate go run ./internal/connectgen/cmd -out connect_adapters_gen.go

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"gitslice.io/gitslice/internal/avatar"
	"gitslice.io/gitslice/internal/derived"
	"gitslice.io/gitslice/internal/mcpserver"
	"gitslice.io/gitslice/internal/qos"
	"gitslice.io/gitslice/internal/socialcard"
	"gitslice.io/gitslice/service"
	"google.golang.org/grpc/status"
)

// NewPrincipalConnectHandler builds the ConnectRPC and public HTTP asset mux
// guarded by resolve and optional rate-limiting configuration from cfgs.
func NewPrincipalConnectHandler(resolve PrincipalResolver, handlers *service.Handlers, cfgs ...Config) http.Handler {
	var cfg Config
	var limiters *serverLimiters
	var qosCtrl *qos.Controller
	if len(cfgs) > 0 {
		cfg = cfgs[0]
		limiters = newServerLimiters(cfg)
		qosCtrl = newServerQoSController(cfg, limiters)
	}
	return newPrincipalConnectHandler(resolve, handlers, limiters, cfg.webBaseURL(), qosCtrl)
}

func newPrincipalConnectHandler(resolve PrincipalResolver, handlers *service.Handlers, limiters *serverLimiters, webBaseURL string, qosCtrl ...*qos.Controller) http.Handler {
	mux := http.NewServeMux()
	guard := newRPCGuard(resolve, limiters)
	var qosMW func(http.Handler) http.Handler
	if len(qosCtrl) > 0 && qosCtrl[0] != nil {
		qosMW = qosCtrl[0].HTTPMiddleware()
	} else {
		qosMW = func(next http.Handler) http.Handler { return next }
	}
	opts := []connect.HandlerOption{connect.WithInterceptors(connectMetricsInterceptor())}
	mount := func(pattern string, handler http.Handler) {
		mux.Handle(pattern, guard.connectMiddleware()(qosMW(handler)))
	}
	// Shared-link preview images; anonymous by design (internal/socialcard).
	var slices socialcard.SliceResolver
	var avatars avatar.Source
	if handlers != nil {
		slices = handlers.Slice
		avatars = handlers.Auth
	}
	mux.Handle("/og/", limiters.httpIPMiddleware()(socialcard.NewHandler(slices)))
	// Account pictures; public, like the profile they belong to (internal/avatar).
	mux.Handle("/avatars/", limiters.httpIPMiddleware()(avatar.NewHandler(avatars)))
	// Public repository images referenced by rendered READMEs; anonymous by
	// design, immutable per commit, and cached at Cloudflare's edge.
	mux.Handle("/repo-images/", limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.Repository == nil {
			http.NotFound(w, r)
			return
		}
		handlers.Repository.ServePublicImageHTTP(w, r)
	})))
	// Bash automation checkout archive; authenticated by per-run bearer token.
	mux.Handle("/automation-archive", limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeArchiveHTTP(w, r)
	})))
	// Automation run artifacts (PUT/GET /automation-artifacts/{name}, GET /automation-artifacts).
	artifactsHandler := limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeArtifactsHTTP(w, r)
	}))
	mux.Handle("/automation-artifacts", artifactsHandler)
	mux.Handle("/automation-artifacts/", artifactsHandler)
	// Automation build caches (GET /automation-cache/plan, GET/PUT /automation-cache).
	cacheHandler := limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeCacheHTTP(w, r)
	}))
	mux.Handle("/automation-cache", cacheHandler)
	mux.Handle("/automation-cache/", cacheHandler)
	// Async HTTP automation callbacks (POST /automation-callback/<run_id>/<sig>).
	mux.Handle("/automation-callback/", limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeCallbackHTTP(w, r)
	})))
	// Self-hosted bash runner job claim (POST /automation-runner/claim, standard bearer auth).
	mount("/automation-runner/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeRunnerHTTP(w, r)
	}))
	// Pre-flight .gitslice/automations.yaml validation against the live server schema.
	mount("/automation-validate", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.Automation == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.Automation.ServeValidateHTTP(w, r)
	}))
	// Unified .gitslice/{automations,checks,owners,merge}.yaml validation against the live server schema.
	mount("/config/validate", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.Automation == nil {
			http.Error(w, "config validation is not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.Automation.ServeConfigValidateHTTP(w, r)
	}))
	// Hosted Streamable HTTP MCP endpoint (design/40_agent_onboarding.md).
	mount("/mcp", mcpserver.NewHostedHTTPHandler(hostedMCPDeps(handlers, webBaseURL)))
	mountConnectServices(mount, handlers, limiters, opts...)
	return mux
}

func hostedMCPDeps(handlers *service.Handlers, webBaseURL string) mcpserver.HostedDeps {
	deps := mcpserver.HostedDeps{WebBaseURL: webBaseURL}
	if handlers == nil {
		return deps
	}
	deps.Slices = handlers.Slice
	deps.Repo = handlers.Repository
	deps.Files = handlers.Repository
	deps.Changesets = handlers.Changeset
	deps.Checks = handlers.Check
	deps.Stacks = handlers.Stack
	deps.Blobs = handlers.Blob
	if handlers.Repository != nil && handlers.Repository.Derived != nil {
		deps.SymbolIndex = derivedSymbolIndexAdapter{mgr: handlers.Repository.Derived}
	}
	return deps
}

type derivedSymbolIndexAdapter struct {
	mgr *derived.Manager
}

func (a derivedSymbolIndexAdapter) SupportsCommit(commitID string) bool {
	if a.mgr == nil || commitID == "" {
		return false
	}
	if _, err := derived.ParseSHA256ID(commitID); err != nil {
		return false
	}
	_, ok := a.mgr.Deriver(derived.SymbolsName)
	return ok
}

func (a derivedSymbolIndexAdapter) QuerySymbols(ctx context.Context, opts mcpserver.SymbolIndexQueryOptions) (*mcpserver.SymbolIndexQueryResult, error) {
	res, err := a.mgr.QuerySymbols(ctx, derived.SymbolQueryOptions{
		CommitID:       opts.CommitID,
		PathPrefixes:   opts.PathPrefixes,
		Query:          opts.Query,
		Kind:           opts.Kind,
		MaxResults:     opts.MaxResults,
		IncludeIgnored: opts.IncludeIgnored,
	})
	if err != nil {
		return nil, err
	}
	return &mcpserver.SymbolIndexQueryResult{
		CommitID:          res.CommitID,
		Symbols:           res.Symbols,
		Truncated:         res.Truncated,
		TreesVisited:      res.TreesVisited,
		TreesPruned:       res.TreesPruned,
		FilesScanned:      res.FilesScanned,
		FilesSkippedLarge: res.FilesSkippedLarge,
	}, nil
}

func (a derivedSymbolIndexAdapter) FindReferences(ctx context.Context, opts mcpserver.SymbolIndexRefOptions) (*mcpserver.SymbolIndexRefResult, error) {
	res, err := a.mgr.FindReferences(ctx, derived.ReferenceQueryOptions{
		CommitID:       opts.CommitID,
		PathPrefixes:   opts.PathPrefixes,
		Symbol:         opts.Symbol,
		Kind:           opts.Kind,
		CaseSensitive:  opts.CaseSensitive,
		MaxResults:     opts.MaxResults,
		IncludeIgnored: opts.IncludeIgnored,
	})
	if err != nil {
		return nil, err
	}
	return &mcpserver.SymbolIndexRefResult{
		CommitID:          res.CommitID,
		References:        res.References,
		Truncated:         res.Truncated,
		TreesVisited:      res.TreesVisited,
		TreesPruned:       res.TreesPruned,
		FilesScanned:      res.FilesScanned,
		FilesSkippedLarge: res.FilesSkippedLarge,
	}, nil
}

func connectResponse[T any](msg *T, err error) (*connect.Response[T], error) {
	if err != nil {
		return nil, connectError(err)
	}
	return connect.NewResponse(msg), nil
}

func connectError(err error) error {
	if err == nil {
		return nil
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return err
	}
	if st, ok := status.FromError(err); ok {
		return connect.NewError(connect.Code(st.Code()), errors.New(st.Message()))
	}
	return err
}

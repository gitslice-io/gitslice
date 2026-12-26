package server

//go:generate go run ./internal/connectgen/cmd -out connect_adapters_gen.go

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"connectrpc.com/connect"
	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/contracts/mcpserver"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/avatar"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/qos"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/internal/socialcard"
	"gitslice.io/gitslice/server/service"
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
		mux.Handle(pattern, guard.connectMiddleware()(qosMW(withStreamingHeaders(handler))))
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
	// Bash automation checkout archive (/automation-archive, /automation-archive/manifest, /automation-archive/blobs); authenticated by per-run bearer token.
	archiveHandler := limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeArchiveHTTP(w, r)
	}))
	mux.Handle("/automation-archive", archiveHandler)
	mux.Handle("/automation-archive/", archiveHandler)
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
	// Automation run SCIP code intelligence query & upload (GET/POST/PUT /automation-codeintel).
	mux.Handle("/automation-codeintel", limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeCodeIntelHTTP(w, r)
	})))
	// Async HTTP automation callbacks (POST /automation-callback/<run_id>/<sig>).
	mux.Handle("/automation-callback/", limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeCallbackHTTP(w, r)
	})))
	// Authenticated inbound webhooks (POST /inbound-webhooks/<account>/<automation_id>).
	mux.Handle("/inbound-webhooks/", limiters.httpIPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.AutomationRun == nil {
			http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.AutomationRun.ServeInboundWebhookHTTP(w, r)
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
	// User-facing downloadable CI artifacts (GET /v1/artifacts/{run_id}/{name}).
	mount("/v1/artifacts/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.Automation == nil {
			http.Error(w, "artifacts are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.Automation.ServeUserArtifactHTTP(w, r)
	}))
	// Slice release asset download & upload (GET/PUT /v1/releases/{release_id}/assets/{name}).
	mount("/v1/releases/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlers == nil || handlers.Release == nil {
			http.Error(w, "releases are not enabled on this server", http.StatusServiceUnavailable)
			return
		}
		handlers.Release.ServeAssetHTTP(w, r)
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
	deps.CodeIntel = handlers.CodeIntel
	deps.Blobs = handlers.Blob
	if handlers.Repository != nil {
		if handlers.Repository.SearchIndex != nil {
			deps.CodeSearchIndex = searchShardCodeAdapter{svc: handlers.Repository.SearchIndex}
		}
		if handlers.Repository.Derived != nil || handlers.Repository.SearchIndex != nil {
			deps.SymbolIndex = derivedSymbolIndexAdapter{
				mgr:    handlers.Repository.Derived,
				search: handlers.Repository.SearchIndex,
			}
		}
		if handlers.Repository.Derived != nil {
			deps.DirectoryStats = derivedDirectoryStatsAdapter{repo: handlers.Repository}
		}
	}
	return deps
}

type derivedDirectoryStatsAdapter struct {
	repo *service.RepositoryService
}

func (a derivedDirectoryStatsAdapter) SupportsCommit(commitID string) bool {
	if a.repo == nil || a.repo.Derived == nil || commitID == "" {
		return false
	}
	if _, err := derived.ParseSHA256ID(commitID); err != nil {
		return false
	}
	_, ok := a.repo.Derived.Deriver(derived.FsnodesName)
	return ok
}

func (a derivedDirectoryStatsAdapter) GetDirectoryStats(ctx context.Context, slice *corev1.SliceRef, commitID, dirPath string) (*mcpserver.DirectoryStatsSummary, error) {
	if a.repo == nil {
		return nil, nil
	}
	stats, err := a.repo.GetDirectoryStats(ctx, slice, commitID, dirPath)
	if err != nil || stats == nil {
		return nil, err
	}
	return &mcpserver.DirectoryStatsSummary{
		DirectFiles: stats.DirectFiles,
		DirectDirs:  stats.DirectDirs,
		TotalFiles:  stats.TotalFiles,
		TotalDirs:   stats.TotalDirs,
		TotalBytes:  stats.TotalBytes,
	}, nil
}

type searchShardCodeAdapter struct {
	svc *searchshard.Service
}

func (a searchShardCodeAdapter) SupportsCommit(commitID string) bool {
	if a.svc == nil || commitID == "" {
		return false
	}
	_, err := derived.ParseSHA256ID(commitID)
	return err == nil
}

func (a searchShardCodeAdapter) SearchCode(ctx context.Context, opts mcpserver.CodeSearchIndexOptions) (*mcpserver.CodeSearchIndexResult, bool, error) {
	if a.svc == nil {
		return nil, false, nil
	}
	var pathFilter func(string) bool
	if opts.PathFilter != nil {
		pathFilter = func(normPath string) bool {
			return opts.PathFilter("/" + normPath)
		}
	}
	res, used, err := a.svc.SearchCodeAtCommit(ctx, opts.CommitID, searchshard.SearchCodeRequest{
		Pattern:       opts.Query,
		Regex:         opts.Regex,
		CaseSensitive: opts.CaseSensitive,
		PathPrefixes:  opts.PathPrefixes,
		PathFilter:    pathFilter,
		MaxResults:    opts.MaxResults,
	})
	if err != nil || !used || res == nil {
		return nil, used, err
	}
	matches := make([]mcpserver.CodeSearchIndexMatch, 0, len(res.Matches))
	for _, m := range res.Matches {
		matches = append(matches, mcpserver.CodeSearchIndexMatch{
			Path:   "/" + m.Path,
			Line:   m.Line,
			Column: m.Column,
			Text:   m.Snippet,
		})
	}
	return &mcpserver.CodeSearchIndexResult{
		CommitID:          opts.CommitID,
		Matches:           matches,
		Truncated:         res.Truncated,
		ShardsTotal:       res.Stats.ShardsTotal,
		ShardsRouted:      res.Stats.ShardsRouted,
		RangeReads:        res.Stats.RangeReads,
		RangeBytesRead:    res.Stats.BytesRead,
		BlobsFetched:      res.Stats.BlobsFetched,
		DeltaFilesScanned: res.Stats.DeltaFilesScanned,
	}, true, nil
}

type derivedSymbolIndexAdapter struct {
	mgr    *derived.Manager
	search *searchshard.Service
}

func (a derivedSymbolIndexAdapter) SupportsCommit(commitID string) bool {
	if commitID == "" {
		return false
	}
	if _, err := derived.ParseSHA256ID(commitID); err != nil {
		return false
	}
	if a.search != nil {
		return true
	}
	if a.mgr == nil {
		return false
	}
	_, ok := a.mgr.Deriver(derived.SymbolsName)
	return ok
}

func (a derivedSymbolIndexAdapter) QuerySymbols(ctx context.Context, opts mcpserver.SymbolIndexQueryOptions) (*mcpserver.SymbolIndexQueryResult, error) {
	// Route exact/indexed symbol lookups through stateless searchshard first
	// (matching FindReferences), falling back to bounded derived.Symbols for
	// substring/prefix/empty queries or when no shard manifest exists.
	if a.search != nil && strings.TrimSpace(opts.Query) != "" {
		var pathFilter func(string) bool
		if !opts.IncludeIgnored {
			pathFilter = func(normPath string) bool {
				return !codesearch.IsDefaultIgnoredPath("/" + normPath)
			}
		}
		res, used, err := a.search.FindSymbolsAtCommit(ctx, opts.CommitID, searchshard.FindSymbolsRequest{
			Name:         strings.TrimSpace(opts.Query),
			Kind:         opts.Kind,
			PathPrefixes: opts.PathPrefixes,
			PathFilter:   pathFilter,
			MaxResults:   opts.MaxResults,
		})
		if err == nil && used && res != nil && (len(res.Symbols) > 0 || a.mgr == nil) {
			syms := make([]codesearch.Symbol, 0, len(res.Symbols))
			for _, sym := range res.Symbols {
				syms = append(syms, codesearch.Symbol{
					Name:      sym.Name,
					Kind:      sym.Kind,
					Path:      "/" + sym.Path,
					Line:      sym.Line,
					Signature: sym.Signature,
				})
			}
			return &mcpserver.SymbolIndexQueryResult{
				CommitID:     opts.CommitID,
				IndexSource:  "searchshard",
				Symbols:      syms,
				Truncated:    res.Truncated,
				FilesScanned: int(res.Stats.CandidatesChecked),
			}, nil
		}
	}
	if a.mgr == nil {
		return &mcpserver.SymbolIndexQueryResult{CommitID: opts.CommitID}, nil
	}
	res, err := a.mgr.QuerySymbols(ctx, derived.SymbolQueryOptions{
		CommitID:          opts.CommitID,
		PathPrefixes:      opts.PathPrefixes,
		Query:             opts.Query,
		Kind:              opts.Kind,
		MaxResults:        opts.MaxResults,
		IncludeIgnored:    opts.IncludeIgnored,
		MaxColdDeriveDirs: derived.DefaultMCPMaxColdDeriveDirs,
	})
	if err != nil {
		return nil, err
	}
	return &mcpserver.SymbolIndexQueryResult{
		CommitID:          res.CommitID,
		IndexSource:       "derived",
		Symbols:           res.Symbols,
		Truncated:         res.Truncated,
		TreesVisited:      res.TreesVisited,
		TreesPruned:       res.TreesPruned,
		FilesScanned:      res.FilesScanned,
		FilesSkippedLarge: res.FilesSkippedLarge,
	}, nil
}

func (a derivedSymbolIndexAdapter) FindReferences(ctx context.Context, opts mcpserver.SymbolIndexRefOptions) (*mcpserver.SymbolIndexRefResult, error) {
	// Prefer stateless range-read searchshard index when a sharded manifest is
	// available for this commit (or ancestor + commit-exact delta overlay).
	if a.search != nil {
		var pathFilter func(string) bool
		if !opts.IncludeIgnored {
			pathFilter = func(normPath string) bool {
				return !codesearch.IsDefaultIgnoredPath("/" + normPath)
			}
		}
		res, used, err := a.search.FindReferencesAtCommit(ctx, opts.CommitID, searchshard.FindReferencesRequest{
			Symbol:        opts.Symbol,
			Kind:          opts.Kind,
			CaseSensitive: opts.CaseSensitive,
			PathPrefixes:  opts.PathPrefixes,
			PathFilter:    pathFilter,
			MaxResults:    opts.MaxResults,
		})
		if err == nil && used && res != nil {
			refs := make([]codesearch.Reference, 0, len(res.References))
			for _, ref := range res.References {
				refs = append(refs, codesearch.Reference{
					Name:   ref.Name,
					Kind:   ref.Kind,
					Path:   "/" + ref.Path,
					Line:   ref.Line,
					Column: ref.Column,
					Target: ref.Target,
				})
			}
			sortSearchReferences(refs)
			return &mcpserver.SymbolIndexRefResult{
				CommitID:     opts.CommitID,
				IndexSource:  "searchshard",
				References:   refs,
				Truncated:    res.Truncated,
				FilesScanned: int(res.Stats.CandidatesChecked),
			}, nil
		}
	}
	if a.mgr == nil {
		return &mcpserver.SymbolIndexRefResult{CommitID: opts.CommitID}, nil
	}
	res, err := a.mgr.FindReferences(ctx, derived.ReferenceQueryOptions{
		CommitID:          opts.CommitID,
		PathPrefixes:      opts.PathPrefixes,
		Symbol:            opts.Symbol,
		Kind:              opts.Kind,
		CaseSensitive:     opts.CaseSensitive,
		MaxResults:        opts.MaxResults,
		IncludeIgnored:    opts.IncludeIgnored,
		MaxColdDeriveDirs: derived.DefaultMCPMaxColdDeriveDirs,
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

func searchRefKindOrder(kind string) int {
	switch kind {
	case codesearch.RefKindDeclaration:
		return 0
	case codesearch.RefKindImport:
		return 1
	default:
		return 2
	}
}

func sortSearchReferences(refs []codesearch.Reference) {
	sort.Slice(refs, func(i, j int) bool {
		ri, rj := searchRefKindOrder(refs[i].Kind), searchRefKindOrder(refs[j].Kind)
		if ri != rj {
			return ri < rj
		}
		if refs[i].Path != refs[j].Path {
			return refs[i].Path < refs[j].Path
		}
		if refs[i].Line != refs[j].Line {
			return refs[i].Line < refs[j].Line
		}
		if refs[i].Column != refs[j].Column {
			return refs[i].Column < refs[j].Column
		}
		return refs[i].Name < refs[j].Name
	})
}

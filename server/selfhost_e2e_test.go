package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"gitslice.io/gitslice/client/edgefetch"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/activity"
	"gitslice.io/gitslice/internal/auth/oidc"
	"gitslice.io/gitslice/internal/commitgraph"
	"gitslice.io/gitslice/internal/derived"
	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/service"
)

type selfhostTreeRepo struct {
	*treeCommitOverlay
}

func (r *selfhostTreeRepo) ReadSubtreeAtTree(ctx context.Context, rootTreeID, p string, opts storage.SubtreeOptions) (*storage.SubtreeResult, error) {
	r.mu.RLock()
	isTreeRoot := r.roots[rootTreeID]
	r.mu.RUnlock()
	if !isTreeRoot || r.trees == nil {
		return r.RepositoryStore.ReadSubtreeAtTree(ctx, rootTreeID, p, opts)
	}
	res, err := r.trees.ReadSubtree(ctx, rootTreeID, p, treestore.SubtreeOptions{
		MaxDepth:       opts.MaxDepth,
		MaxNodes:       opts.MaxNodes,
		MaxEntries:     opts.MaxEntries,
		ExcludeTreeIDs: opts.ExcludeTreeIDs,
		PathFilter:     opts.PathFilter,
	})
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := &storage.SubtreeResult{
		Nodes:     make([]storage.SubtreeNode, len(res.Nodes)),
		Truncated: res.Truncated,
	}
	for i, n := range res.Nodes {
		entries := make([]storage.TreeEntry, len(n.Entries))
		for j, e := range n.Entries {
			entries[j] = storage.TreeEntry{
				Path:        e.Path,
				Name:        e.Name,
				Kind:        e.Kind,
				TreeID:      e.TreeID,
				BlobID:      e.BlobID,
				ContentHash: e.ContentHash,
				Size:        e.Size,
				Mode:        e.Mode,
			}
		}
		out.Nodes[i] = storage.SubtreeNode{
			Path:      n.Path,
			TreeID:    n.TreeID,
			Entries:   entries,
			Truncated: n.Truncated,
		}
	}
	return out, nil
}

// TestSelfHostedDeployRoutingConfigs guards both single-host self-hosted reverse
// proxy configurations (Docker Compose Caddyfile and Helm Ingress template) so
// every server-owned endpoint — including /v1/objects/* — stays routed to
// gitslice-server instead of falling through to gitslice-web.
func TestSelfHostedDeployRoutingConfigs(t *testing.T) {
	root := repoRootFromServer(t)

	caddyPath := filepath.Join(root, "deploy", "docker-compose", "caddy", "Caddyfile")
	caddyBytes, err := os.ReadFile(caddyPath)
	if err != nil {
		t.Fatalf("read %s: %v", caddyPath, err)
	}
	caddy := string(caddyBytes)
	requiredCaddyHandlers := []string{
		"handle /dex*",
		"handle /gitslice.*",
		"handle /grpc.*",
		"handle /auth/oidc/*",
		"handle /v1/objects/*",
		"handle /git/*",
		"handle /healthz",
		"handle /readyz",
		"handle /metrics",
		"handle /mcp*",
		"handle /og/*",
		"handle /avatars/*",
		"reverse_proxy gitslice-web:3000",
	}
	for _, want := range requiredCaddyHandlers {
		if !strings.Contains(caddy, want) {
			t.Errorf("Caddyfile missing required single-host route %q", want)
		}
	}

	ingressPath := filepath.Join(root, "deploy", "helm", "gitslice", "templates", "ingress.yaml")
	ingressBytes, err := os.ReadFile(ingressPath)
	if err != nil {
		t.Fatalf("read %s: %v", ingressPath, err)
	}
	ingress := string(ingressBytes)
	singleHostIdx := strings.Index(ingress, "{{- if not $apiHost }}")
	singleHostEnd := strings.Index(ingress, "{{- if .Values.web.enabled }}")
	if singleHostIdx < 0 || singleHostEnd <= singleHostIdx {
		t.Fatalf("Helm ingress.yaml missing expected single-host block delimiters")
	}
	singleHostBlock := ingress[singleHostIdx:singleHostEnd]
	requiredIngressPaths := []string{
		"- path: /gitslice.",
		"- path: /auth/oidc/",
		"- path: /v1/objects/",
		"- path: /git/",
		"- path: /mcp",
	}
	for _, want := range requiredIngressPaths {
		if !strings.Contains(singleHostBlock, want) {
			t.Errorf("Helm ingress.yaml single-host block missing required path %q", want)
		}
	}
	if !strings.Contains(ingress, "{{- if $apiHost }}") {
		t.Errorf("Helm ingress.yaml missing split-host ($apiHost) routing block")
	}
}

// TestSelfHostedSingleHostEndToEnd exercises the full self-hosted single-host
// deployment topology end-to-end with zero external SaaS dependencies:
//
//   - Single-host reverse proxy matching deploy/docker-compose/caddy/Caddyfile
//     in front of: mock Dex OIDC IdP (/dex*), gitslice-server Connect/HTTP/OIDC/
//     EdgeRead (/gitslice.*, /auth/oidc/*, /v1/objects/*, /healthz, /readyz),
//     and stub gitslice-web SSR frontend (fallback /).
//   - Filesystem object store (durable on disk) + real treestore + commitgraph
//     IdDag + derived.Manager (fsnodes & skeleton_manifests) + QoS controller.
//   - Full flow through the single-host URL:
//     1. /healthz, /readyz, Web SSR (/ without Clerk), OIDC discovery (/dex/...)
//     2. Browser OIDC Authorization Code + PKCE login -> HttpOnly session cookie
//     -> POST /auth/oidc/token -> websess_ bearer token
//     3. Authenticated ConnectRPC (AuthService/GetAuthStatus & RepositoryService/
//     ReadTrees with x-gitslice-priority: interactive)
//     4. Immutable /v1/objects/* data plane via both raw HTTP and the real
//     edgefetch.Client (token mint, single/batch blobs & trees, zstd/gzip,
//     SHA-256 verification, immutable Cache-Control, ETag/304, cross-slice 403)
//     5. Derived data (fsnodes & skeleton_manifests) + IdDag commit graph queries
//     6. POST /auth/oidc/logout -> immediate session revocation across ConnectRPC,
//     /v1/objects/token, and /auth/oidc/token cookie replay.
func TestSelfHostedSingleHostEndToEnd(t *testing.T) {
	ctx := context.Background()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}

	var (
		proxyURLMu  sync.RWMutex
		proxyURL    string
		nonceMu     sync.Mutex
		issuedNonce string
	)
	getProxyURL := func() string {
		proxyURLMu.RLock()
		defer proxyURLMu.RUnlock()
		return proxyURL
	}

	// 1. Mock local Dex OIDC IdP served behind /dex/* on the single-host proxy.
	dexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := getProxyURL() + "/dex"
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/dex/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 issuer,
				"authorization_endpoint": issuer + "/authorize",
				"token_endpoint":         issuer + "/token",
				"jwks_uri":               issuer + "/jwks",
			})
		case "/dex/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "RSA",
					"use": "sig",
					"kid": "selfhost-k1",
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(rsaKey.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.PublicKey.E)).Bytes()),
				}},
			})
		case "/dex/token":
			nonceMu.Lock()
			nonce := issuedNonce
			nonceMu.Unlock()
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss":            issuer,
				"sub":            "dex-admin-1",
				"aud":            "gitslice-selfhost",
				"email":          "admin@example.com",
				"email_verified": true,
				"name":           "Selfhost Admin",
				"nonce":          nonce,
				"exp":            time.Now().Add(time.Hour).Unix(),
			})
			tok.Header["kid"] = "selfhost-k1"
			signed, err := tok.SignedString(rsaKey)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id_token":   signed,
				"token_type": "Bearer",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer dexSrv.Close()

	// 2. Stub gitslice-web SSR upstream (serves / in OIDC mode, 404 HTML for unknown paths).
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/" {
			_, _ = io.WriteString(w, `<!doctype html><html><body><button>Sign in with SSO</button></body></html>`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<!doctype html><html><body>404 Web Not Found</body></html>`)
	}))
	defer webSrv.Close()

	// 3. Start the single-host reverse proxy first so we know its exact public URL
	//    (mirrors Caddy listening on :8080 with GITSLICE_OIDC_ISSUER_URL=<base>/dex).
	var serverProxyMu sync.RWMutex
	var serverHTTPProxy *httputil.ReverseProxy
	dexTarget, _ := url.Parse(dexSrv.URL)
	webTarget, _ := url.Parse(webSrv.URL)
	dexProxy := httputil.NewSingleHostReverseProxy(dexTarget)
	webProxy := httputil.NewSingleHostReverseProxy(webTarget)

	singleHostProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/dex"):
			dexProxy.ServeHTTP(w, r)
		case strings.HasPrefix(p, "/gitslice."),
			strings.HasPrefix(p, "/grpc."),
			strings.HasPrefix(p, "/auth/oidc/"),
			strings.HasPrefix(p, "/v1/objects/"),
			strings.HasPrefix(p, "/git/"),
			p == "/healthz",
			p == "/readyz",
			p == "/metrics",
			strings.HasPrefix(p, "/mcp"),
			strings.HasPrefix(p, "/og/"),
			strings.HasPrefix(p, "/avatars/"):
			serverProxyMu.RLock()
			sp := serverHTTPProxy
			serverProxyMu.RUnlock()
			if sp == nil {
				http.Error(w, "server upstream not ready", http.StatusServiceUnavailable)
				return
			}
			sp.ServeHTTP(w, r)
		default:
			webProxy.ServeHTTP(w, r)
		}
	}))
	defer singleHostProxy.Close()

	proxyURLMu.Lock()
	proxyURL = singleHostProxy.URL
	proxyURLMu.Unlock()

	// 4. Wire the real gitslice-server stack (filesystem object store, treestore,
	//    commitgraph, derived.Manager, QoS, OIDC, ConnectRPC, and EdgeReadHandler).
	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}
	mem := memory.New()
	ts := treestore.New(objStore)

	repoOverlay := &treeCommitOverlay{RepositoryStore: mem.Repository, trees: ts}
	dag := commitgraph.New()
	commitRepo := commitgraph.WrapRepository(&selfhostTreeRepo{treeCommitOverlay: repoOverlay}, dag)

	derivedMgr, err := derived.NewDefaultManager(derived.Config{
		Objects: objStore,
		Commits: commitRepo,
	})
	if err != nil {
		t.Fatalf("derived.NewDefaultManager: %v", err)
	}

	secretsKey := "selfhost-e2e-secrets-key-32bytes!!"
	cfg := Config{
		Network: NetworkConfig{
			WebBaseURL:        singleHostProxy.URL,
			HTTPAllowedOrigin: singleHostProxy.URL,
		},
		Storage: StorageConfig{
			SecretsKey: secretsKey,
		},
		Auth: AuthConfig{
			Provider: "oidc",
			OIDC: oidc.Config{
				IssuerURL:           singleHostProxy.URL + "/dex",
				ClientID:            "gitslice-selfhost",
				ClientSecret:        "selfhost-dex-secret",
				AllowedDomains:      []string{"example.com"},
				CookieSecret:        "selfhost-cookie-secret",
				AllowInsecureIssuer: true,
			},
		},
	}
	cfg.ApplyDefaults()

	resolvePrincipal, oidcProvider, err := newPrincipalResolverWithOIDC(mem.Auth, cfg)
	if err != nil {
		t.Fatalf("newPrincipalResolverWithOIDC: %v", err)
	}
	handlers := service.New(service.Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: commitRepo,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}, objStore, nil, service.Options{
		Derived:      derivedMgr,
		ActivityGate: activity.NewAlwaysAwake(),
	})

	limiters := newServerLimitersWithFactory(cfg, nil)
	qosCtrl := newServerQoSController(cfg, limiters)
	apiHandler := newPrincipalConnectHandler(resolvePrincipal, handlers, limiters, cfg.webBaseURL(), qosCtrl)
	oidcHandler := newOIDCHTTPHandler(oidcProvider, mem.Auth, cfg)
	gatewayMux := newHTTPHandlerWithOpts(apiHandler, http.NotFoundHandler(), cfg.Network.HTTPAllowedOrigin, cfg, true, limiters, httpHandlerOpts{
		readiness:   func(context.Context) error { return nil },
		oidcHandler: oidcHandler,
	})
	edgeReadHandler := NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: resolvePrincipal,
		Auth:             mem.Auth,
		Blobs:            mem.Blobs,
		Repository:       commitRepo,
		Slices:           mem.Slices,
		ObjectStore:      objStore,
		TokenKey:         service.DeriveEdgeTokenKey(cfg.Storage.SecretsKey),
	})
	gatewayMux = mountEdgeReadRoutes(gatewayMux, limiters.httpIPMiddleware()(qosCtrl.HTTPMiddleware()(withCORS(edgeReadHandler, cfg.Network.HTTPAllowedOrigin))))

	gitsliceSrv := httptest.NewServer(gatewayMux)
	defer gitsliceSrv.Close()

	gsTarget, _ := url.Parse(gitsliceSrv.URL)
	serverProxyMu.Lock()
	serverHTTPProxy = httputil.NewSingleHostReverseProxy(gsTarget)
	serverProxyMu.Unlock()

	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Step 1: Verify /healthz, /readyz, Web SSR (/), and Dex discovery via single-host proxy.
	for _, probe := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(singleHostProxy.URL + probe)
		if err != nil {
			t.Fatalf("GET %s: %v", probe, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
			t.Fatalf("GET %s = %d %q, want 200 ok", probe, resp.StatusCode, string(body))
		}
	}

	homeResp, err := http.Get(singleHostProxy.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	homeBody, _ := io.ReadAll(homeResp.Body)
	homeResp.Body.Close()
	if homeResp.StatusCode != http.StatusOK || !strings.Contains(string(homeBody), "Sign in with SSO") || strings.Contains(string(homeBody), "clerk.browser.js") {
		t.Fatalf("GET / unexpected SSR body: %d %q", homeResp.StatusCode, string(homeBody))
	}

	discResp, err := http.Get(singleHostProxy.URL + "/dex/.well-known/openid-configuration")
	if err != nil {
		t.Fatalf("GET discovery: %v", err)
	}
	discBody, _ := io.ReadAll(discResp.Body)
	discResp.Body.Close()
	if discResp.StatusCode != http.StatusOK || !strings.Contains(string(discBody), `"authorization_endpoint"`) {
		t.Fatalf("GET /dex discovery = %d %q", discResp.StatusCode, string(discBody))
	}

	// Step 2: Full OIDC PKCE login through single-host proxy.
	loginResp, err := httpClient.Get(singleHostProxy.URL + "/auth/oidc/login?return_to=/slices")
	if err != nil {
		t.Fatalf("GET /auth/oidc/login: %v", err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d, want 302", loginResp.StatusCode)
	}
	authLoc, err := url.Parse(loginResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse login redirect: %v", err)
	}
	state := authLoc.Query().Get("state")
	nonce := authLoc.Query().Get("nonce")
	if state == "" || nonce == "" || !strings.HasPrefix(authLoc.String(), singleHostProxy.URL+"/dex/authorize") {
		t.Fatalf("unexpected OIDC authorize redirect: %q", authLoc.String())
	}
	nonceMu.Lock()
	issuedNonce = nonce
	nonceMu.Unlock()

	var stateCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == oidcStateCookieName {
			stateCookie = c
		}
	}
	if stateCookie == nil || !stateCookie.HttpOnly {
		t.Fatalf("missing HttpOnly state cookie")
	}

	cbReq, _ := http.NewRequest(http.MethodGet, singleHostProxy.URL+"/auth/oidc/callback?code=dex-code-1&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(stateCookie)
	cbResp, err := httpClient.Do(cbReq)
	if err != nil {
		t.Fatalf("GET /auth/oidc/callback: %v", err)
	}
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound || cbResp.Header.Get("Location") != "/slices" {
		t.Fatalf("callback = %d -> %q, want 302 -> /slices", cbResp.StatusCode, cbResp.Header.Get("Location"))
	}
	var sessionCookie *http.Cookie
	for _, c := range cbResp.Cookies() {
		if c.Name == oidcSessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly {
		t.Fatalf("missing HttpOnly session cookie")
	}

	tokReq, _ := http.NewRequest(http.MethodPost, singleHostProxy.URL+"/auth/oidc/token", nil)
	tokReq.Header.Set(oidcAuthHeader, "1")
	tokReq.AddCookie(sessionCookie)
	tokResp, err := httpClient.Do(tokReq)
	if err != nil {
		t.Fatalf("POST /auth/oidc/token: %v", err)
	}
	tokBytes, _ := io.ReadAll(tokResp.Body)
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth/oidc/token = %d %s", tokResp.StatusCode, string(tokBytes))
	}
	var tokBody struct {
		Token   string `json:"token"`
		Session struct {
			SubjectID string `json:"subjectId"`
			Email     string `json:"email"`
		} `json:"session"`
	}
	if err := json.Unmarshal(tokBytes, &tokBody); err != nil {
		t.Fatalf("decode /auth/oidc/token: %v", err)
	}
	if !strings.HasPrefix(tokBody.Token, "websess_") || tokBody.Session.SubjectID == "" || tokBody.Session.Email != "admin@example.com" {
		t.Fatalf("unexpected OIDC token payload: %+v", tokBody)
	}
	sessionToken := tokBody.Token
	adminSubject := tokBody.Session.SubjectID

	// Step 3: Authenticated ConnectRPC (GetAuthStatus) through single-host proxy.
	connectPost := func(path string, bearer string, headers map[string]string, payload any) (int, []byte) {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal %s: %v", path, err)
		}
		req, _ := http.NewRequest(http.MethodPost, singleHostProxy.URL+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	statusCode, authStatusBytes := connectPost("/gitslice.core.v1.AuthService/GetAuthStatus", sessionToken, nil, map[string]any{})
	if statusCode != http.StatusOK || !strings.Contains(string(authStatusBytes), adminSubject) {
		t.Fatalf("GetAuthStatus = %d %s, want 200 with %q", statusCode, string(authStatusBytes), adminSubject)
	}

	// Seed a real slice, filesystem-backed blobs, canonical treestore trees, and a commit
	// owned by the OIDC-authenticated admin, plus a separate private slice owned by another user.
	mem.AddAccount(adminSubject, "corp")
	mem.AddAccount("user_other", "other")
	appSlice := mem.PutSlice(&corev1.SliceRef{Account: "corp", Slice: "app"}, []string{"/corp/app"}, "private")
	_ = appSlice
	_ = mem.PutSlice(&corev1.SliceRef{Account: "other", Slice: "vault"}, []string{"/other/vault"}, "private")

	readmeBytes := []byte("hello self-hosted gitslice\n")
	readmeHash := objectid.RawContentHash(readmeBytes)
	bigBytes := bytes.Repeat([]byte("selfhost-edge-compressible-line-0123456789\n"), 64)
	bigHash := objectid.RawContentHash(bigBytes)
	secretBytes := []byte("other-account-private-secret\n")
	secretHash := objectid.RawContentHash(secretBytes)

	for k, data := range map[string][]byte{
		objectstore.BlobKey(readmeHash): readmeBytes,
		objectstore.BlobKey(bigHash):    bigBytes,
		objectstore.BlobKey(secretHash): secretBytes,
	} {
		if err := objStore.Put(ctx, k, bytes.NewReader(data)); err != nil {
			t.Fatalf("put object %s: %v", k, err)
		}
	}

	rootTreeID, err := ts.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{
		{
			Op:   "upsert",
			Path: "/corp/app/README.md",
			File: &treestore.FileEntry{
				Path:        "/corp/app/README.md",
				BlobID:      objectid.BlobID(readmeBytes),
				ContentHash: readmeHash,
				Mode:        0o100644,
				Size:        int64(len(readmeBytes)),
			},
		},
		{
			Op:   "upsert",
			Path: "/corp/app/src/main.go",
			File: &treestore.FileEntry{
				Path:        "/corp/app/src/main.go",
				BlobID:      objectid.BlobID(bigBytes),
				ContentHash: bigHash,
				Mode:        0o100644,
				Size:        int64(len(bigBytes)),
			},
		},
		{
			Op:   "upsert",
			Path: "/other/vault/secret.txt",
			File: &treestore.FileEntry{
				Path:        "/other/vault/secret.txt",
				BlobID:      objectid.BlobID(secretBytes),
				ContentHash: secretHash,
				Mode:        0o100644,
				Size:        int64(len(secretBytes)),
			},
		},
	})
	if err != nil {
		t.Fatalf("ts.ApplyEdits: %v", err)
	}

	commitID := objectid.RawContentHash([]byte("selfhost-e2e-commit:" + rootTreeID))
	commit := &corev1.Commit{
		Id:         commitID,
		RootTreeId: rootTreeID,
		Message:    "initial selfhost commit",
	}
	repoOverlay.putCommit(commit)
	dag.AddCommit(commitID, nil)

	appEntry, err := ts.GetEntry(ctx, rootTreeID, "/corp/app")
	if err != nil {
		t.Fatalf("GetEntry(/corp/app): %v", err)
	}
	srcEntry, err := ts.GetEntry(ctx, rootTreeID, "/corp/app/src")
	if err != nil {
		t.Fatalf("GetEntry(/corp/app/src): %v", err)
	}
	vaultEntry, err := ts.GetEntry(ctx, rootTreeID, "/other/vault")
	if err != nil {
		t.Fatalf("GetEntry(/other/vault): %v", err)
	}

	// Step 3b: Verify batched ReadTrees ConnectRPC with QoS priority header through single-host proxy.
	rtCode, rtBytes := connectPost(
		"/gitslice.core.v1.RepositoryService/ReadTrees",
		sessionToken,
		map[string]string{"x-gitslice-priority": "interactive"},
		map[string]any{
			"slice":    map[string]any{"account": "corp", "slice": "app"},
			"commitId": commitID,
			"path":     "/corp/app",
			"maxDepth": 4,
			"maxNodes": 64,
		},
	)
	if rtCode != http.StatusOK {
		t.Fatalf("ReadTrees = %d %s", rtCode, string(rtBytes))
	}
	var rtResp struct {
		CommitID string `json:"commitId"`
		Trees    []struct {
			Path   string `json:"path"`
			TreeID string `json:"treeId"`
		} `json:"trees"`
	}
	if err := json.Unmarshal(rtBytes, &rtResp); err != nil {
		t.Fatalf("decode ReadTrees: %v", err)
	}
	if rtResp.CommitID != commitID || len(rtResp.Trees) != 2 || rtResp.Trees[0].TreeID != appEntry.TreeID || rtResp.Trees[1].TreeID != srcEntry.TreeID {
		t.Fatalf("unexpected ReadTrees response: %+v (%s)", rtResp, string(rtBytes))
	}

	// Step 4: Verify single-host /v1/objects/* routing, headers, and real edgefetch.Client.
	unauthResp, err := http.Get(singleHostProxy.URL + "/v1/objects/blobs/" + readmeHash)
	if err != nil {
		t.Fatalf("GET unauth blob: %v", err)
	}
	unauthBody, _ := io.ReadAll(unauthResp.Body)
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(unauthBody), `"error"`) {
		t.Fatalf("unauth /v1/objects/blobs/* = %d %q, want 401 JSON (not web 404)", unauthResp.StatusCode, string(unauthBody))
	}

	efClient, err := edgefetch.New(edgefetch.Config{
		EdgeBaseURL: singleHostProxy.URL,
		AuthToken:   sessionToken,
		Account:     "corp",
		Slice:       "app",
		CommitID:    commitID,
	})
	if err != nil {
		t.Fatalf("edgefetch.New: %v", err)
	}

	gotBig, err := efClient.GetBlob(ctx, bigHash)
	if err != nil || !bytes.Equal(gotBig, bigBytes) {
		t.Fatalf("edgefetch.GetBlob(big) err=%v len=%d", err, len(gotBig))
	}
	gotTree, _, err := efClient.GetTree(ctx, appEntry.TreeID)
	if err != nil || gotTree.Version != "gitslice.tree.v1" || len(gotTree.Entries) != 2 {
		t.Fatalf("edgefetch.GetTree(/corp/app) err=%v node=%+v", err, gotTree)
	}
	gotBlobs, missingBlobs, err := efClient.GetBlobsBatch(ctx, []string{readmeHash, bigHash})
	if err != nil || len(missingBlobs) != 0 || !bytes.Equal(gotBlobs[readmeHash], readmeBytes) || !bytes.Equal(gotBlobs[bigHash], bigBytes) {
		t.Fatalf("edgefetch.GetBlobsBatch err=%v missing=%v", err, missingBlobs)
	}
	gotTrees, missingTrees, err := efClient.GetTreesBatch(ctx, []string{appEntry.TreeID, srcEntry.TreeID})
	if err != nil || len(missingTrees) != 0 || len(gotTrees) != 2 {
		t.Fatalf("edgefetch.GetTreesBatch err=%v missing=%v len=%d", err, missingTrees, len(gotTrees))
	}

	// Cross-slice isolation: private slice owned by another account must be denied (403, not fallback).
	if _, err := efClient.GetBlob(ctx, secretHash); err == nil || edgefetch.ShouldFallback(err) {
		t.Fatalf("expected non-fallback 403 for cross-slice blob, got %v", err)
	}
	if _, _, err := efClient.GetTree(ctx, vaultEntry.TreeID); err == nil || edgefetch.ShouldFallback(err) {
		t.Fatalf("expected non-fallback 403 for cross-slice tree, got %v", err)
	}

	// Verify immutable cache headers and ETag/304 behavior through single-host proxy.
	mintBody, _ := json.Marshal(service.EdgeTokenMintRequest{
		Account:  "corp",
		Slice:    "app",
		CommitID: commitID,
	})
	mintReq, _ := http.NewRequest(http.MethodPost, singleHostProxy.URL+"/v1/objects/token", bytes.NewReader(mintBody))
	mintReq.Header.Set("Authorization", "Bearer "+sessionToken)
	mintReq.Header.Set("Content-Type", "application/json")
	mintResp, err := http.DefaultClient.Do(mintReq)
	if err != nil {
		t.Fatalf("POST /v1/objects/token: %v", err)
	}
	var minted service.EdgeTokenMintResponse
	if err := json.NewDecoder(mintResp.Body).Decode(&minted); err != nil {
		mintResp.Body.Close()
		t.Fatalf("decode minted edge token: %v", err)
	}
	mintResp.Body.Close()
	if mintResp.StatusCode != http.StatusOK || minted.Token == "" {
		t.Fatalf("POST /v1/objects/token = %d %+v", mintResp.StatusCode, minted)
	}

	blobReq, _ := http.NewRequest(http.MethodGet, singleHostProxy.URL+"/v1/objects/blobs/"+readmeHash, nil)
	blobReq.Header.Set("Authorization", "Bearer "+minted.Token)
	blobResp, err := http.DefaultClient.Do(blobReq)
	if err != nil {
		t.Fatalf("GET /v1/objects/blobs: %v", err)
	}
	blobPayload, _ := io.ReadAll(blobResp.Body)
	blobResp.Body.Close()
	if blobResp.StatusCode != http.StatusOK || !bytes.Equal(blobPayload, readmeBytes) {
		t.Fatalf("GET blob = %d len=%d", blobResp.StatusCode, len(blobPayload))
	}
	if cc := blobResp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable", cc)
	}
	etag := blobResp.Header.Get("ETag")
	if etag == "" {
		t.Fatalf("expected ETag header on immutable blob response")
	}

	condReq, _ := http.NewRequest(http.MethodGet, singleHostProxy.URL+"/v1/objects/blobs/"+readmeHash, nil)
	condReq.Header.Set("Authorization", "Bearer "+minted.Token)
	condReq.Header.Set("If-None-Match", etag)
	condResp, err := http.DefaultClient.Do(condReq)
	if err != nil {
		t.Fatalf("conditional GET blob: %v", err)
	}
	condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional GET with matching ETag = %d, want 304", condResp.StatusCode)
	}

	// Step 5: Verify derived data (fsnodes & skeleton_manifests) and IdDag commit graph.
	fsSummary, err := derivedMgr.GetFsnode(ctx, commitID, "/corp/app")
	if err != nil || fsSummary == nil || fsSummary.TotalFiles != 2 || fsSummary.TotalBytes != int64(len(readmeBytes)+len(bigBytes)) {
		t.Fatalf("GetFsnode(/corp/app) = (%+v, %v), want TotalFiles=2 TotalBytes=%d", fsSummary, err, len(readmeBytes)+len(bigBytes))
	}
	skManifest, err := derivedMgr.GetSkeletonManifest(ctx, commitID, "/corp/app")
	if err != nil || skManifest == nil || len(skManifest.Entries) != 2 {
		t.Fatalf("GetSkeletonManifest(/corp/app) = (%+v, %v), want 2 entries", skManifest, err)
	}
	if ok, known := dag.IsAncestor(commitID, commitID); !known || !ok {
		t.Fatalf("expected IdDag to know self-hosted commit %s (known=%v ok=%v)", commitID, known, ok)
	}

	// Step 6: Logout via POST /auth/oidc/logout and verify immediate revocation everywhere.
	logoutReq, _ := http.NewRequest(http.MethodPost, singleHostProxy.URL+"/auth/oidc/logout", nil)
	logoutReq.Header.Set(oidcAuthHeader, "1")
	logoutReq.AddCookie(sessionCookie)
	logoutResp, err := httpClient.Do(logoutReq)
	if err != nil {
		t.Fatalf("POST /auth/oidc/logout: %v", err)
	}
	logoutBytes, _ := io.ReadAll(logoutResp.Body)
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK || !strings.Contains(string(logoutBytes), `"ok":true`) {
		t.Fatalf("logout = %d %s", logoutResp.StatusCode, string(logoutBytes))
	}

	revokedConnectCode, _ := connectPost("/gitslice.core.v1.AuthService/GetAuthStatus", sessionToken, nil, map[string]any{})
	if revokedConnectCode != http.StatusUnauthorized {
		t.Fatalf("revoked ConnectRPC status = %d, want 401", revokedConnectCode)
	}

	revokedEdgeReq, _ := http.NewRequest(http.MethodPost, singleHostProxy.URL+"/v1/objects/token", bytes.NewReader(mintBody))
	revokedEdgeReq.Header.Set("Authorization", "Bearer "+sessionToken)
	revokedEdgeReq.Header.Set("Content-Type", "application/json")
	revokedEdgeResp, err := http.DefaultClient.Do(revokedEdgeReq)
	if err != nil {
		t.Fatalf("revoked POST /v1/objects/token: %v", err)
	}
	revokedEdgeResp.Body.Close()
	if revokedEdgeResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked /v1/objects/token status = %d, want 401", revokedEdgeResp.StatusCode)
	}

	replayCookieReq, _ := http.NewRequest(http.MethodPost, singleHostProxy.URL+"/auth/oidc/token", nil)
	replayCookieReq.Header.Set(oidcAuthHeader, "1")
	replayCookieReq.AddCookie(sessionCookie)
	replayCookieResp, err := httpClient.Do(replayCookieReq)
	if err != nil {
		t.Fatalf("replayed cookie POST /auth/oidc/token: %v", err)
	}
	replayCookieResp.Body.Close()
	if replayCookieResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed revoked cookie status = %d, want 401", replayCookieResp.StatusCode)
	}
}

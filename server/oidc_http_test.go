package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"gitslice.io/gitslice/server/internal/auth/oidc"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestOIDCHTTPLoginCallbackTokenAndLogoutFlow(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	var idpURL string
	var issuedNonce string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idpURL,
				"authorization_endpoint": idpURL + "/authorize",
				"token_endpoint":         idpURL + "/token",
				"jwks_uri":               idpURL + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "RSA",
					"use": "sig",
					"kid": "k1",
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(rsaKey.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.PublicKey.E)).Bytes()),
				}},
			})
		case "/token":
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss":            idpURL,
				"sub":            "oidc-user-1",
				"aud":            "gitslice-web",
				"email":          "alice@corp.com",
				"email_verified": true,
				"name":           "Alice Corp",
				"nonce":          issuedNonce,
				"exp":            time.Now().Add(time.Hour).Unix(),
			})
			tok.Header["kid"] = "k1"
			signed, err := tok.SignedString(rsaKey)
			if err != nil {
				t.Fatal(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id_token":   signed,
				"token_type": "Bearer",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	idpURL = idp.URL

	mem := memory.New()
	cfg := Config{
		Network: NetworkConfig{WebBaseURL: "http://gitslice.local"},
		Auth: AuthConfig{
			Provider: "oidc",
			OIDC: oidc.Config{
				IssuerURL:           idpURL,
				ClientID:            "gitslice-web",
				ClientSecret:        "secret",
				AllowedDomains:      []string{"corp.com"},
				CookieSecret:        "cookie-signing-secret",
				AllowInsecureIssuer: true,
			},
		},
	}

	resolve, provider, err := newPrincipalResolverWithOIDC(mem.Auth, cfg)
	if err != nil {
		t.Fatalf("newPrincipalResolverWithOIDC: %v", err)
	}
	handler := newOIDCHTTPHandler(provider, mem.Auth, cfg)

	// 1. GET /auth/oidc/login sets signed state cookie and redirects to IdP.
	loginReq := httptest.NewRequest(http.MethodGet, "http://gitslice.local/auth/oidc/login?return_to=/slices", nil)
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("login status = %d, want 302", loginRec.Code)
	}
	loc, err := url.Parse(loginRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	state := loc.Query().Get("state")
	issuedNonce = loc.Query().Get("nonce")
	if state == "" || issuedNonce == "" {
		t.Fatalf("missing state or nonce in redirect %q", loc)
	}
	var stateCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == oidcStateCookieName {
			stateCookie = c
		}
	}
	if stateCookie == nil || !stateCookie.HttpOnly {
		t.Fatalf("expected HttpOnly state cookie, got %+v", stateCookie)
	}

	// 2. GET /auth/oidc/callback exchanges code, provisions subject, sets session cookie.
	cbReq := httptest.NewRequest(http.MethodGet, "http://gitslice.local/auth/oidc/callback?code=authcode1&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(stateCookie)
	cbRec := httptest.NewRecorder()
	handler.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound || cbRec.Header().Get("Location") != "/slices" {
		t.Fatalf("callback = %d -> %q, want 302 -> /slices", cbRec.Code, cbRec.Header().Get("Location"))
	}
	var sessionCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == oidcSessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", sessionCookie)
	}

	// 3. POST /auth/oidc/token rejects cross-origin calls without header, succeeds same-origin.
	badTokReq := httptest.NewRequest(http.MethodPost, "http://gitslice.local/auth/oidc/token", nil)
	badTokReq.Header.Set("Sec-Fetch-Site", "cross-site")
	badTokReq.AddCookie(sessionCookie)
	badTokRec := httptest.NewRecorder()
	handler.ServeHTTP(badTokRec, badTokReq)
	if badTokRec.Code != http.StatusForbidden {
		t.Fatalf("cross-site token status = %d, want 403", badTokRec.Code)
	}

	tokReq := httptest.NewRequest(http.MethodPost, "http://gitslice.local/auth/oidc/token", nil)
	tokReq.Header.Set(oidcAuthHeader, "1")
	tokReq.AddCookie(sessionCookie)
	tokRec := httptest.NewRecorder()
	handler.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("token status = %d (%s), want 200", tokRec.Code, tokRec.Body.String())
	}
	var tokBody struct {
		Token   string `json:"token"`
		Session struct {
			SubjectID string `json:"subjectId"`
			Email     string `json:"email"`
			Name      string `json:"name"`
		} `json:"session"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tokBody); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tokBody.Token, "websess_") || tokBody.Session.Email != "alice@corp.com" {
		t.Fatalf("unexpected token response: %+v", tokBody)
	}

	// 4. The minted session token authenticates via principalResolver.
	principal, err := resolve(context.Background(), tokBody.Token)
	if err != nil || principal.SubjectID != tokBody.Session.SubjectID {
		t.Fatalf("resolve(sessionToken) = (%+v, %v), want subject %q", principal, err, tokBody.Session.SubjectID)
	}

	// 5. Verified email was recorded on the provisioned subject.
	emails, err := mem.Auth.VerifiedEmails(context.Background(), principal.SubjectID)
	if err != nil || len(emails) != 1 || emails[0] != "alice@corp.com" {
		t.Fatalf("VerifiedEmails = (%v, %v), want [alice@corp.com]", emails, err)
	}

	// 6. POST /auth/oidc/logout revokes the session immediately.
	outReq := httptest.NewRequest(http.MethodPost, "http://gitslice.local/auth/oidc/logout", nil)
	outReq.Header.Set(oidcAuthHeader, "1")
	outReq.AddCookie(sessionCookie)
	outRec := httptest.NewRecorder()
	handler.ServeHTTP(outRec, outReq)
	if outRec.Code != http.StatusOK {
		t.Fatalf("logout status = %d, want 200", outRec.Code)
	}
	if _, err := resolve(context.Background(), tokBody.Token); err == nil {
		t.Fatal("expected revoked session token to fail authentication")
	}

	// 7. Replaying the old session cookie to /auth/oidc/token now returns 401.
	tokReq2 := httptest.NewRequest(http.MethodPost, "http://gitslice.local/auth/oidc/token", nil)
	tokReq2.Header.Set(oidcAuthHeader, "1")
	tokReq2.AddCookie(sessionCookie)
	tokRec2 := httptest.NewRecorder()
	handler.ServeHTTP(tokRec2, tokReq2)
	if tokRec2.Code != http.StatusUnauthorized {
		t.Fatalf("replayed revoked cookie status = %d, want 401", tokRec2.Code)
	}

	// 8. Direct OIDC JWT bearer token also resolves cleanly.
	directJWT := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":            idpURL,
		"sub":            "oidc-user-1",
		"aud":            "gitslice-web",
		"email":          "alice@corp.com",
		"email_verified": true,
		"exp":            time.Now().Add(time.Hour).Unix(),
	})
	directJWT.Header["kid"] = "k1"
	signedDirect, err := directJWT.SignedString(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	directPrincipal, err := resolve(context.Background(), signedDirect)
	if err != nil || directPrincipal.SubjectID != principal.SubjectID {
		t.Fatalf("resolve(directJWT) = (%+v, %v), want subject %q", directPrincipal, err, principal.SubjectID)
	}
}

func TestOIDCHTTPForwardedHeaderTrustAndValidation(t *testing.T) {
	p, err := oidc.NewProvider(oidc.Config{
		IssuerURL:           "https://idp.corp.example",
		ClientID:            "gitslice-web",
		ClientSecret:        "secret",
		AllowInsecureIssuer: true,
	})
	if err != nil {
		t.Fatalf("oidc.NewProvider: %v", err)
	}

	// Handler without WebBaseURL and default trusted proxies (private/loopback only).
	hNoBase := newOIDCHTTPHandler(p, memory.New().Auth, Config{})

	// 1. Public untrusted peer cannot spoof X-Forwarded-Host or X-Forwarded-Proto.
	untrustedReq := httptest.NewRequest(http.MethodPost, "http://gitslice.local/auth/oidc/token", nil)
	untrustedReq.RemoteAddr = "198.51.100.42:54321"
	untrustedReq.Header.Set("X-Forwarded-Host", "evil.example")
	untrustedReq.Header.Set("X-Forwarded-Proto", "https")
	untrustedReq.Header.Set("Origin", "https://evil.example")
	if got := hNoBase.callbackURL(untrustedReq); got != "http://gitslice.local/auth/oidc/callback" {
		t.Fatalf("callbackURL(untrusted peer) = %q, want http://gitslice.local/auth/oidc/callback", got)
	}
	if hNoBase.isTrustedOIDCSameOriginPost(untrustedReq) {
		t.Fatal("expected untrusted peer with spoofed X-Forwarded-Host to be rejected")
	}

	// 2. Trusted loopback/private proxy may forward a valid host and proto when WebBaseURL is unset.
	trustedReq := httptest.NewRequest(http.MethodPost, "http://gitslice-server:8080/auth/oidc/token", nil)
	trustedReq.RemoteAddr = "127.0.0.1:41234"
	trustedReq.Header.Set("X-Forwarded-Host", "gitslice.corp")
	trustedReq.Header.Set("X-Forwarded-Proto", "https")
	trustedReq.Header.Set("Origin", "https://gitslice.corp")
	if got := hNoBase.callbackURL(trustedReq); got != "https://gitslice.corp/auth/oidc/callback" {
		t.Fatalf("callbackURL(trusted proxy) = %q, want https://gitslice.corp/auth/oidc/callback", got)
	}
	if !hNoBase.isTrustedOIDCSameOriginPost(trustedReq) {
		t.Fatal("expected trusted proxy with matching Origin to succeed")
	}

	// 3. Malformed X-Forwarded-Host even from a trusted proxy is ignored and falls back to r.Host.
	malformedReq := httptest.NewRequest(http.MethodGet, "http://gitslice.local/auth/oidc/login", nil)
	malformedReq.RemoteAddr = "127.0.0.1:41234"
	malformedReq.Header.Set("X-Forwarded-Host", "evil.example/steal?x=1")
	if got := hNoBase.callbackURL(malformedReq); got != "http://gitslice.local/auth/oidc/callback" {
		t.Fatalf("callbackURL(malformed X-Forwarded-Host) = %q, want http://gitslice.local/auth/oidc/callback", got)
	}

	// 4. When WebBaseURL is configured, Origin must match WebBaseURL even if X-Forwarded-Host differs.
	hWithBase := newOIDCHTTPHandler(p, memory.New().Auth, Config{
		Network: NetworkConfig{WebBaseURL: "https://gitslice.corp"},
	})
	overrideReq := httptest.NewRequest(http.MethodPost, "http://gitslice-server:8080/auth/oidc/token", nil)
	overrideReq.RemoteAddr = "127.0.0.1:41234"
	overrideReq.Header.Set("X-Forwarded-Host", "evil.example")
	overrideReq.Header.Set("Origin", "https://evil.example")
	if hWithBase.isTrustedOIDCSameOriginPost(overrideReq) {
		t.Fatal("expected WebBaseURL to prevent X-Forwarded-Host override of Origin check")
	}
	overrideReq.Header.Set("Origin", "https://gitslice.corp")
	if !hWithBase.isTrustedOIDCSameOriginPost(overrideReq) {
		t.Fatal("expected Origin matching WebBaseURL to succeed")
	}

	// 5. Cross-origin Origin is rejected even when X-Gitslice-OIDC-Auth is present and Sec-Fetch-Site is omitted.
	headerWithBadOrigin := httptest.NewRequest(http.MethodPost, "http://gitslice-server:8080/auth/oidc/token", nil)
	headerWithBadOrigin.RemoteAddr = "127.0.0.1:41234"
	headerWithBadOrigin.Header.Set(oidcAuthHeader, "1")
	headerWithBadOrigin.Header.Set("Origin", "https://evil.example")
	if hWithBase.isTrustedOIDCSameOriginPost(headerWithBadOrigin) {
		t.Fatal("expected cross-origin Origin with custom header to be rejected")
	}

	// 6. Scheme mismatch is rejected when WebBaseURL is unset.
	schemeMismatchReq := httptest.NewRequest(http.MethodPost, "http://gitslice-server:8080/auth/oidc/token", nil)
	schemeMismatchReq.RemoteAddr = "127.0.0.1:41234"
	schemeMismatchReq.Header.Set("X-Forwarded-Host", "gitslice.corp")
	schemeMismatchReq.Header.Set("X-Forwarded-Proto", "https")
	schemeMismatchReq.Header.Set("Origin", "http://gitslice.corp")
	if hNoBase.isTrustedOIDCSameOriginPost(schemeMismatchReq) {
		t.Fatal("expected Origin scheme mismatch against HTTPS request to be rejected")
	}
}

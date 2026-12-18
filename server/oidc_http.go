package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/auth/oidc"
	"gitslice.io/gitslice/server/storage"
)

const (
	oidcStateCookieName   = "gs_oidc_state"
	oidcSessionCookieName = "gs_oidc_session"
	oidcAuthHeader        = "X-Gitslice-OIDC-Auth"
	oidcStateTTL          = 10 * time.Minute
)

type oidcStateCookie struct {
	State       string `json:"state"`
	Verifier    string `json:"verifier"`
	Nonce       string `json:"nonce"`
	ReturnTo    string `json:"return_to"`
	RedirectURL string `json:"redirect_url"`
	Exp         int64  `json:"exp"`
}

type oidcSessionCookie struct {
	Token     string `json:"token"`
	SubjectID string `json:"subject_id"`
	Email     string `json:"email,omitempty"`
	Name      string `json:"name,omitempty"`
	ExpiresAt string `json:"expires_at"`
	Exp       int64  `json:"exp"`
}

type oidcHTTPHandler struct {
	provider   *oidc.Provider
	auth       storage.AuthStore
	webBaseURL string
	webURL     *url.URL
	proxies    trustedProxies
	cookieKey  []byte
	now        func() time.Time
}

func newOIDCHTTPHandler(provider *oidc.Provider, auth storage.AuthStore, cfg Config) *oidcHTTPHandler {
	key := deriveOIDCCookieKey(cfg)
	webBaseURL := strings.TrimRight(strings.TrimSpace(cfg.Network.WebBaseURL), "/")
	var webURL *url.URL
	if webBaseURL != "" {
		if parsed, err := url.Parse(webBaseURL); err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https") {
			webURL = parsed
		}
	}
	proxies, err := parseTrustedProxies(cfg.RateLimit.TrustedProxyCIDRs)
	if err != nil {
		slog.Warn("invalid GITSLICE_TRUSTED_PROXIES for OIDC handler; falling back to default private proxy trust", "error", err)
	}
	return &oidcHTTPHandler{
		provider:   provider,
		auth:       auth,
		webBaseURL: webBaseURL,
		webURL:     webURL,
		proxies:    proxies,
		cookieKey:  key,
		now:        time.Now,
	}
}

func deriveOIDCCookieKey(cfg Config) []byte {
	if secret := strings.TrimSpace(cfg.Auth.OIDC.CookieSecret); secret != "" {
		sum := sha256.Sum256([]byte(secret))
		return sum[:]
	}
	if secret := strings.TrimSpace(cfg.Storage.SecretsKey); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte("gitslice oidc cookies v1"))
		return mac.Sum(nil)
	}
	slog.Warn("OIDC_COOKIE_SECRET and GITSLICE_SECRETS_KEY are unset; using an ephemeral OIDC cookie signing key (set one for multi-replica HA)")
	buf := make([]byte, 32)
	_, _ = rand.Read(buf)
	return buf
}

func (h *oidcHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/auth/oidc/login":
		h.handleLogin(w, r)
	case "/auth/oidc/callback":
		h.handleCallback(w, r)
	case "/auth/oidc/token":
		h.handleToken(w, r)
	case "/auth/oidc/logout":
		h.handleLogout(w, r)
	case "/auth/oidc/config":
		h.handleConfig(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *oidcHTTPHandler) timeNow() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *oidcHTTPHandler) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSONNoStore(w, http.StatusOK, map[string]any{
		"provider": "oidc",
		"loginUrl": "/auth/oidc/login",
	})
}

func (h *oidcHTTPHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	state, err := randomURLToken(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	nonce, err := randomURLToken(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	returnTo := sanitizeReturnTo(r.URL.Query().Get("return_to"))
	redirectURL := h.callbackURL(r)

	authURL, err := h.provider.AuthCodeURL(r.Context(), state, verifier, nonce, redirectURL)
	if err != nil {
		slog.Error("oidc login redirect failed", "error", err)
		http.Error(w, "OIDC provider unavailable", http.StatusBadGateway)
		return
	}

	cookieVal, err := h.signJSON(oidcStateCookie{
		State:       state,
		Verifier:    verifier,
		Nonce:       nonce,
		ReturnTo:    returnTo,
		RedirectURL: redirectURL,
		Exp:         h.timeNow().Add(oidcStateTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookieName,
		Value:    cookieVal,
		Path:     "/",
		HttpOnly: true,
		Secure:   h.isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oidcStateTTL.Seconds()),
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (h *oidcHTTPHandler) handleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	secure := h.isSecureRequest(r)
	clearCookie := func(name string) {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
	}
	clearCookie(oidcStateCookieName)

	if errParam := strings.TrimSpace(r.URL.Query().Get("error")); errParam != "" {
		desc := strings.TrimSpace(r.URL.Query().Get("error_description"))
		msg := errParam
		if desc != "" {
			msg += ": " + desc
		}
		h.redirectLoginError(w, r, msg)
		return
	}

	stateCookie, err := r.Cookie(oidcStateCookieName)
	if err != nil || stateCookie.Value == "" {
		h.redirectLoginError(w, r, "missing or expired login state")
		return
	}
	var st oidcStateCookie
	if err := h.verifyJSON(stateCookie.Value, &st); err != nil {
		h.redirectLoginError(w, r, "invalid login state")
		return
	}
	if h.timeNow().Unix() > st.Exp {
		h.redirectLoginError(w, r, "login state expired")
		return
	}
	gotState := strings.TrimSpace(r.URL.Query().Get("state"))
	if gotState == "" || subtle.ConstantTimeCompare([]byte(gotState), []byte(st.State)) != 1 {
		h.redirectLoginError(w, r, "state mismatch")
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		h.redirectLoginError(w, r, "missing authorization code")
		return
	}

	claims, err := h.provider.ExchangeCode(r.Context(), code, st.Verifier, st.Nonce, st.RedirectURL)
	if err != nil {
		slog.Warn("oidc callback exchange failed", "error", err)
		h.redirectLoginError(w, r, err.Error())
		return
	}

	subjectID, err := h.auth.EnsureExternalSubject(r.Context(), storage.ProviderOIDC, claims.ExternalID(), claims.Email)
	if err != nil {
		slog.Error("oidc provision subject failed", "error", err)
		h.redirectLoginError(w, r, "failed to provision user account")
		return
	}
	if claims.EmailVerified && claims.Email != "" {
		if err := h.auth.SetVerifiedEmails(r.Context(), subjectID, storage.ProviderOIDC, []string{claims.Email}); err != nil {
			slog.Warn("oidc set verified email failed", "subject_id", subjectID, "error", err)
		}
	}

	ttl := h.provider.Config().SessionTTL
	sessionToken, expiresAt, err := h.auth.CreateSession(r.Context(), subjectID, ttl)
	if err != nil {
		slog.Error("oidc create session failed", "subject_id", subjectID, "error", err)
		h.redirectLoginError(w, r, "failed to create session")
		return
	}

	displayName := claims.Name
	if displayName == "" {
		displayName = claims.PreferredUsername
	}
	if displayName == "" {
		displayName = claims.Email
	}
	sessionVal, err := h.signJSON(oidcSessionCookie{
		Token:     sessionToken,
		SubjectID: subjectID,
		Email:     claims.Email,
		Name:      displayName,
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
		Exp:       expiresAt.Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oidcSessionCookieName,
		Value:    sessionVal,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ttl.Seconds()),
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, sanitizeReturnTo(st.ReturnTo), http.StatusFound)
}

func (h *oidcHTTPHandler) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.isTrustedOIDCSameOriginPost(r) {
		writeJSONNoStore(w, http.StatusForbidden, map[string]any{"error": "cross-origin token request rejected"})
		return
	}
	c, err := r.Cookie(oidcSessionCookieName)
	if err != nil || c.Value == "" {
		writeJSONNoStore(w, http.StatusUnauthorized, map[string]any{"error": "not signed in"})
		return
	}
	var sess oidcSessionCookie
	if err := h.verifyJSON(c.Value, &sess); err != nil || h.timeNow().Unix() > sess.Exp || sess.Token == "" {
		h.clearSessionCookie(w, r)
		writeJSONNoStore(w, http.StatusUnauthorized, map[string]any{"error": "session expired"})
		return
	}
	principal, err := h.auth.AuthenticateToken(r.Context(), sess.Token)
	if err != nil {
		if errors.Is(err, storage.ErrUnauthenticated) {
			h.clearSessionCookie(w, r)
			writeJSONNoStore(w, http.StatusUnauthorized, map[string]any{"error": "session revoked"})
			return
		}
		writeJSONNoStore(w, http.StatusInternalServerError, map[string]any{"error": "session validation failed"})
		return
	}
	writeJSONNoStore(w, http.StatusOK, map[string]any{
		"token": sess.Token,
		"session": map[string]any{
			"subjectId": principal.SubjectID,
			"email":     sess.Email,
			"name":      sess.Name,
			"expiresAt": sess.ExpiresAt,
		},
	})
}

func (h *oidcHTTPHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.isTrustedOIDCSameOriginPost(r) {
		writeJSONNoStore(w, http.StatusForbidden, map[string]any{"error": "cross-origin logout request rejected"})
		return
	}
	if c, err := r.Cookie(oidcSessionCookieName); err == nil && c.Value != "" {
		var sess oidcSessionCookie
		if err := h.verifyJSON(c.Value, &sess); err == nil && sess.Token != "" {
			if err := h.auth.RevokeSession(r.Context(), sess.Token); err != nil {
				slog.Warn("oidc revoke session failed", "error", err)
			}
		}
	}
	h.clearSessionCookie(w, r)
	writeJSONNoStore(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *oidcHTTPHandler) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcSessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   h.isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (h *oidcHTTPHandler) callbackURL(r *http.Request) string {
	if configured := strings.TrimSpace(h.provider.Config().RedirectURL); configured != "" {
		return configured
	}
	if h.webBaseURL != "" {
		return h.webBaseURL + "/auth/oidc/callback"
	}
	scheme := "http"
	if h.isSecureRequest(r) {
		scheme = "https"
	}
	host := h.trustedForwardedHost(r)
	if host == "" {
		host = parseValidHost(r.Host)
	}
	return fmt.Sprintf("%s://%s/auth/oidc/callback", scheme, host)
}

func (h *oidcHTTPHandler) redirectLoginError(w http.ResponseWriter, r *http.Request, msg string) {
	target := "/login?error=" + url.QueryEscape(msg)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

func (h *oidcHTTPHandler) signJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, h.cookieKey)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

func (h *oidcHTTPHandler) verifyJSON(token string, out any) error {
	dot := strings.LastIndexByte(token, '.')
	if dot <= 0 || dot == len(token)-1 {
		return errors.New("malformed signed cookie")
	}
	payload := token[:dot]
	gotSig, err := base64.RawURLEncoding.DecodeString(token[dot+1:])
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, h.cookieKey)
	mac.Write([]byte(payload))
	wantSig := mac.Sum(nil)
	if subtle.ConstantTimeCompare(gotSig, wantSig) != 1 {
		return errors.New("invalid cookie signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func randomURLToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func sanitizeReturnTo(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n") {
		return "/"
	}
	return raw
}

func parseValidHost(raw string) string {
	candidate := strings.TrimSpace(raw)
	if candidate == "" || strings.ContainsAny(candidate, " \t\r\n/\\?#@,") {
		return ""
	}
	u, err := url.Parse("https://" + candidate)
	if err != nil || u.Host != candidate || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return candidate
}

func (h *oidcHTTPHandler) peerIsTrustedProxy(r *http.Request) bool {
	if r == nil {
		return false
	}
	addr, err := netip.ParseAddr(hostFromAddr(r.RemoteAddr))
	if err != nil {
		return false
	}
	return h.proxies.isTrusted(addr)
}

func (h *oidcHTTPHandler) trustedForwardedHost(r *http.Request) string {
	if !h.peerIsTrustedProxy(r) {
		return ""
	}
	raw := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if raw == "" {
		return ""
	}
	if comma := strings.IndexByte(raw, ','); comma >= 0 {
		raw = raw[:comma]
	}
	return parseValidHost(raw)
}

func (h *oidcHTTPHandler) isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if strings.HasPrefix(strings.ToLower(h.webBaseURL), "https://") {
		return true
	}
	if h.peerIsTrustedProxy(r) && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		return true
	}
	return false
}

func (h *oidcHTTPHandler) isTrustedOIDCSameOriginPost(r *http.Request) bool {
	fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if fetchSite != "" && fetchSite != "same-origin" && fetchSite != "none" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return r.Header.Get(oidcAuthHeader) == "1"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if h.webURL != nil && h.webURL.Host != "" {
		return strings.EqualFold(u.Scheme, h.webURL.Scheme) && strings.EqualFold(u.Host, h.webURL.Host)
	}
	expectedScheme := "http"
	if h.isSecureRequest(r) {
		expectedScheme = "https"
	}
	reqHost := h.trustedForwardedHost(r)
	if reqHost == "" {
		reqHost = parseValidHost(r.Host)
	}
	if reqHost == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, expectedScheme) && strings.EqualFold(u.Host, reqHost)
}

func writeJSONNoStore(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

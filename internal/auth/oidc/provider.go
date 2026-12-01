package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"
)

const (
	maxDiscoveryBytes     = 1 << 20
	maxJWKSBytes          = 1 << 20
	maxTokenResponseBytes = 1 << 20
	httpTimeout           = 10 * time.Second
	discoveryTTL          = 15 * time.Minute
	jwksRefreshCooldown   = 30 * time.Second
)

// Claims contains verified OIDC identity claims extracted from an ID or access JWT.
type Claims struct {
	Issuer            string
	Subject           string
	Email             string
	EmailVerified     bool
	Name              string
	PreferredUsername string
	Nonce             string
	Groups            []string
	Expiry            time.Time
	Raw               map[string]any
}

// ExternalID returns the provider-scoped stable external identity key recorded
// in Gitslice's subjects table ("<issuer>|<sub").
func (c *Claims) ExternalID() string {
	return strings.TrimRight(c.Issuer, "/") + "|" + c.Subject
}

type discoveryDoc struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
}

// Provider handles OIDC discovery, JWKS key caching, JWT verification, and
// Authorization Code + PKCE exchange.
type Provider struct {
	cfg       Config
	client    *http.Client
	now       func() time.Time
	audiences map[string]struct{}
	domains   map[string]struct{}

	discSF singleflight.Group
	discMu sync.RWMutex
	disc   *discoveryDoc
	discAt time.Time

	jwksSF singleflight.Group
	jwksMu sync.RWMutex
	keys   map[string]any
	jwksAt time.Time
}

// NewProvider validates cfg and returns a lazy-discovering OIDC provider.
func NewProvider(cfg Config) (*Provider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg.IssuerURL = strings.TrimRight(strings.TrimSpace(cfg.IssuerURL), "/")
	cfg.DiscoveryURL = strings.TrimRight(strings.TrimSpace(cfg.DiscoveryURL), "/")
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = DefaultGroupsClaim
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"openid", "profile", "email"}
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = DefaultSessionTTL
	}
	auds := make(map[string]struct{})
	for _, a := range cfg.Audiences {
		if a = strings.TrimSpace(a); a != "" {
			auds[a] = struct{}{}
		}
	}
	if len(auds) == 0 && cfg.ClientID != "" {
		auds[cfg.ClientID] = struct{}{}
	}
	domains := make(map[string]struct{})
	for _, d := range lowercaseList(cfg.AllowedDomains) {
		domains[d] = struct{}{}
	}
	return &Provider{
		cfg:       cfg,
		client:    &http.Client{Timeout: httpTimeout},
		now:       time.Now,
		audiences: auds,
		domains:   domains,
	}, nil
}

// Config returns the normalized provider configuration.
func (p *Provider) Config() Config {
	return p.cfg
}

// SetHTTPClient overrides the HTTP client (primarily for tests).
func (p *Provider) SetHTTPClient(c *http.Client) {
	if c != nil {
		p.client = c
	}
}

func (p *Provider) timeNow() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// rewriteBackchannel swaps the scheme+host of endpoint to DiscoveryURL's
// scheme+host when DiscoveryURL is configured and endpoint points at IssuerURL.
// This lets Docker/K8s server containers talk to Dex/Keycloak over an internal
// service address while keeping browser redirects on IssuerURL.
func (p *Provider) rewriteBackchannel(endpoint string) string {
	if p.cfg.DiscoveryURL == "" || endpoint == "" {
		return endpoint
	}
	issuerU, err1 := url.Parse(p.cfg.IssuerURL)
	discU, err2 := url.Parse(p.cfg.DiscoveryURL)
	targetU, err3 := url.Parse(endpoint)
	if err1 != nil || err2 != nil || err3 != nil {
		return endpoint
	}
	if strings.EqualFold(targetU.Host, issuerU.Host) && strings.EqualFold(targetU.Scheme, issuerU.Scheme) {
		targetU.Scheme = discU.Scheme
		targetU.Host = discU.Host
		return targetU.String()
	}
	return endpoint
}

func (p *Provider) discovery(ctx context.Context) (*discoveryDoc, error) {
	p.discMu.RLock()
	if p.disc != nil && p.timeNow().Sub(p.discAt) < discoveryTTL {
		doc := p.disc
		p.discMu.RUnlock()
		return doc, nil
	}
	p.discMu.RUnlock()

	if ctx == nil {
		ctx = context.Background()
	}
	ch := p.discSF.DoChan("discovery", func() (any, error) {
		base := p.cfg.DiscoveryURL
		if base == "" {
			base = p.cfg.IssuerURL
		}
		endpoint := strings.TrimRight(base, "/") + "/.well-known/openid-configuration"
		fetchCtx, cancel := context.WithTimeout(context.Background(), httpTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("oidc: build discovery request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := p.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("oidc: fetch discovery %s: %w", endpoint, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("oidc: discovery %s returned HTTP %d", endpoint, resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBytes+1))
		if err != nil {
			return nil, fmt.Errorf("oidc: read discovery: %w", err)
		}
		if len(body) > maxDiscoveryBytes {
			return nil, errors.New("oidc: discovery document too large")
		}
		var doc discoveryDoc
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, fmt.Errorf("oidc: decode discovery: %w", err)
		}
		doc.Issuer = strings.TrimRight(strings.TrimSpace(doc.Issuer), "/")
		if doc.Issuer != p.cfg.IssuerURL {
			return nil, fmt.Errorf("oidc: discovery issuer %q does not match configured OIDC_ISSUER_URL %q", doc.Issuer, p.cfg.IssuerURL)
		}
		if strings.TrimSpace(doc.JWKSURI) == "" {
			return nil, errors.New("oidc: discovery document missing jwks_uri")
		}
		p.discMu.Lock()
		p.disc = &doc
		p.discAt = p.timeNow()
		p.discMu.Unlock()
		return &doc, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*discoveryDoc), nil
	}
}

// AuthCodeURL builds the OIDC authorization redirect URL with PKCE S256 and nonce.
func (p *Provider) AuthCodeURL(ctx context.Context, state, codeVerifier, nonce, redirectURL string) (string, error) {
	if p.cfg.ClientID == "" {
		return "", errors.New("oidc: OIDC_CLIENT_ID is required for browser login")
	}
	doc, err := p.discovery(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(doc.AuthorizationEndpoint) == "" {
		return "", errors.New("oidc: discovery document missing authorization_endpoint")
	}
	u, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("oidc: invalid authorization_endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.cfg.ClientID)
	q.Set("redirect_uri", redirectURL)
	q.Set("scope", strings.Join(p.cfg.Scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", PKCEChallengeS256(codeVerifier))
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// PKCEChallengeS256 computes the RFC 7636 S256 code challenge for verifier.
func PKCEChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ExchangeCode exchanges an authorization code + PKCE verifier at the IdP's
// token_endpoint and cryptographically verifies the returned ID token (and nonce).
func (p *Provider) ExchangeCode(ctx context.Context, code, codeVerifier, expectedNonce, redirectURL string) (*Claims, error) {
	if p.cfg.ClientID == "" {
		return nil, errors.New("oidc: OIDC_CLIENT_ID is required for token exchange")
	}
	doc, err := p.discovery(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(doc.TokenEndpoint) == "" {
		return nil, errors.New("oidc: discovery document missing token_endpoint")
	}
	tokenURL := p.rewriteBackchannel(doc.TokenEndpoint)

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURL)
	form.Set("code_verifier", codeVerifier)
	form.Set("client_id", p.cfg.ClientID)
	if p.cfg.ClientSecret != "" {
		form.Set("client_secret", p.cfg.ClientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("oidc: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.cfg.ClientSecret != "" {
		req.SetBasicAuth(p.cfg.ClientID, p.cfg.ClientSecret)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc: token exchange failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("oidc: read token response: %w", err)
	}
	if len(body) > maxTokenResponseBytes {
		return nil, errors.New("oidc: token response too large")
	}
	var tokenResp struct {
		IDToken          string `json:"id_token"`
		AccessToken      string `json:"access_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("oidc: decode token response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := tokenResp.ErrorDescription
		if msg == "" {
			msg = tokenResp.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("oidc: token endpoint rejected code: %s", msg)
	}
	if strings.TrimSpace(tokenResp.IDToken) == "" {
		return nil, errors.New("oidc: token response missing id_token")
	}
	claims, err := p.VerifyJWT(ctx, tokenResp.IDToken)
	if err != nil {
		return nil, err
	}
	if expectedNonce != "" && claims.Nonce != expectedNonce {
		return nil, errors.New("oidc: id_token nonce mismatch")
	}
	return claims, nil
}

// VerifyJWT cryptographically verifies a JWT against the provider's JWKS and
// enforces issuer, audience, expiry, AllowedDomains, and RequiredGroup policy.
func (p *Provider) VerifyJWT(ctx context.Context, rawToken string) (*Claims, error) {
	if p == nil {
		return nil, errors.New("oidc: provider is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	mapClaims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{
			jwt.SigningMethodRS256.Alg(),
			jwt.SigningMethodRS384.Alg(),
			jwt.SigningMethodRS512.Alg(),
			jwt.SigningMethodES256.Alg(),
			jwt.SigningMethodES384.Alg(),
			jwt.SigningMethodES512.Alg(),
			jwt.SigningMethodEdDSA.Alg(),
		}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(p.cfg.IssuerURL),
		jwt.WithTimeFunc(p.timeNow),
	)

	parsed, err := parser.ParseWithClaims(rawToken, mapClaims, func(tok *jwt.Token) (any, error) {
		return p.keyForToken(ctx, tok)
	})
	if err != nil || !parsed.Valid {
		if err == nil {
			err = errors.New("invalid token")
		}
		return nil, fmt.Errorf("oidc: verify jwt: %w", err)
	}

	if err := p.checkAudience(mapClaims); err != nil {
		return nil, err
	}

	sub, _ := mapClaims.GetSubject()
	sub = strings.TrimSpace(sub)
	if sub == "" {
		return nil, errors.New("oidc: token missing subject")
	}
	exp, err := mapClaims.GetExpirationTime()
	if err != nil || exp == nil {
		return nil, errors.New("oidc: token missing exp")
	}
	iss, _ := mapClaims.GetIssuer()

	claims := &Claims{
		Issuer:            strings.TrimRight(strings.TrimSpace(iss), "/"),
		Subject:           sub,
		Email:             strings.TrimSpace(stringClaim(mapClaims, "email")),
		EmailVerified:     boolClaim(mapClaims, "email_verified"),
		Name:              strings.TrimSpace(stringClaim(mapClaims, "name")),
		PreferredUsername: strings.TrimSpace(stringClaim(mapClaims, "preferred_username")),
		Nonce:             strings.TrimSpace(stringClaim(mapClaims, "nonce")),
		Groups:            stringSliceClaim(mapClaims, p.cfg.GroupsClaim),
		Expiry:            exp.Time,
		Raw:               map[string]any(mapClaims),
	}

	if err := p.enforceAccessPolicy(claims); err != nil {
		return nil, err
	}
	return claims, nil
}

func (p *Provider) checkAudience(claims jwt.MapClaims) error {
	if len(p.audiences) == 0 {
		return nil
	}
	auds, err := claims.GetAudience()
	if err != nil || len(auds) == 0 {
		return errors.New("oidc: token missing audience")
	}
	matched := false
	for _, a := range auds {
		if _, ok := p.audiences[a]; ok {
			matched = true
			break
		}
	}
	if !matched {
		return fmt.Errorf("oidc: token audience %v not allowed", auds)
	}
	if len(auds) > 1 && p.cfg.ClientID != "" {
		if azp := strings.TrimSpace(stringClaim(claims, "azp")); azp != "" {
			if _, ok := p.audiences[azp]; !ok {
				return fmt.Errorf("oidc: token azp %q not allowed", azp)
			}
		}
	}
	return nil
}

func (p *Provider) enforceAccessPolicy(c *Claims) error {
	if len(p.domains) > 0 {
		if c.Email == "" || !c.EmailVerified {
			return errors.New("oidc: verified email is required by OIDC_ALLOWED_DOMAINS")
		}
		at := strings.LastIndex(c.Email, "@")
		if at < 0 || at == len(c.Email)-1 {
			return errors.New("oidc: malformed email claim")
		}
		domain := strings.ToLower(strings.TrimSpace(c.Email[at+1:]))
		if _, ok := p.domains[domain]; !ok {
			return fmt.Errorf("oidc: email domain %q is not in OIDC_ALLOWED_DOMAINS", domain)
		}
	}
	if req := strings.TrimSpace(p.cfg.RequiredGroup); req != "" {
		found := false
		for _, g := range c.Groups {
			if g == req {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("oidc: user does not belong to required group %q", req)
		}
	}
	return nil
}

func (p *Provider) keyForToken(ctx context.Context, tok *jwt.Token) (any, error) {
	kid, _ := tok.Header["kid"].(string)
	kid = strings.TrimSpace(kid)
	if key := p.cachedKey(kid); key != nil {
		return key, nil
	}
	if !p.canRefreshJWKS() {
		return nil, fmt.Errorf("oidc: no JWKS key found for kid %q", kid)
	}
	if err := p.refreshJWKS(ctx); err != nil {
		return nil, err
	}
	if key := p.cachedKey(kid); key != nil {
		return key, nil
	}
	return nil, fmt.Errorf("oidc: no JWKS key found for kid %q", kid)
}

func (p *Provider) cachedKey(kid string) any {
	p.jwksMu.RLock()
	defer p.jwksMu.RUnlock()
	if len(p.keys) == 0 {
		return nil
	}
	if kid != "" {
		return p.keys[kid]
	}
	if len(p.keys) == 1 {
		for _, k := range p.keys {
			return k
		}
	}
	return nil
}

func (p *Provider) canRefreshJWKS() bool {
	p.jwksMu.RLock()
	defer p.jwksMu.RUnlock()
	if p.keys == nil {
		return true
	}
	return p.timeNow().Sub(p.jwksAt) >= jwksRefreshCooldown
}

func (p *Provider) refreshJWKS(ctx context.Context) error {
	doc, err := p.discovery(ctx)
	if err != nil {
		return err
	}
	jwksURL := p.rewriteBackchannel(doc.JWKSURI)
	ch := p.jwksSF.DoChan("jwks", func() (any, error) {
		if !p.canRefreshJWKS() {
			return nil, nil
		}
		fetchCtx, cancel := context.WithTimeout(context.Background(), httpTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, jwksURL, nil)
		if err != nil {
			return nil, fmt.Errorf("oidc: build jwks request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := p.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("oidc: fetch jwks %s: %w", jwksURL, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("oidc: jwks %s returned HTTP %d", jwksURL, resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
		if err != nil {
			return nil, fmt.Errorf("oidc: read jwks: %w", err)
		}
		if len(body) > maxJWKSBytes {
			return nil, errors.New("oidc: jwks response too large")
		}
		parsedKeys, err := parseJWKS(body)
		if err != nil {
			return nil, err
		}
		p.jwksMu.Lock()
		p.keys = parsedKeys
		p.jwksAt = p.timeNow()
		p.jwksMu.Unlock()
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-ch:
		return res.Err
	}
}

type jwkSet struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func parseJWKS(data []byte) (map[string]any, error) {
	var set jwkSet
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("oidc: decode jwks: %w", err)
	}
	out := make(map[string]any, len(set.Keys))
	for i, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := parseJWK(k)
		if err != nil {
			continue
		}
		kid := strings.TrimSpace(k.Kid)
		if kid == "" {
			kid = fmt.Sprintf("_anon_%d", i)
		}
		out[kid] = pub
	}
	if len(out) == 0 {
		return nil, errors.New("oidc: jwks contained no supported signing keys")
	}
	return out, nil
}

func parseJWK(k jwkKey) (any, error) {
	switch k.Kty {
	case "RSA":
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, err
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, err
		}
		e := 0
		for _, b := range eb {
			e = e<<8 | int(b)
		}
		if e < 2 {
			return nil, errors.New("invalid RSA exponent")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported EC curve %q", k.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, err
		}
		yb, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, err
		}
		return &ecdsa.PublicKey{
			Curve: curve,
			X:     new(big.Int).SetBytes(xb),
			Y:     new(big.Int).SetBytes(yb),
		}, nil
	case "OKP":
		if k.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported OKP curve %q", k.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(xb) != ed25519.PublicKeySize {
			return nil, errors.New("invalid Ed25519 key")
		}
		return ed25519.PublicKey(xb), nil
	default:
		return nil, fmt.Errorf("unsupported kty %q", k.Kty)
	}
}

func stringClaim(m jwt.MapClaims, key string) string {
	v, _ := m[key].(string)
	return v
}

func boolClaim(m jwt.MapClaims, key string) bool {
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	default:
		return false
	}
}

func stringSliceClaim(m jwt.MapClaims, key string) []string {
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	case []string:
		return v
	case string:
		return splitList(v)
	default:
		return nil
	}
}

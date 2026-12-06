// Package oidc implements generic OpenID Connect discovery, JWKS/JWT
// verification, and Authorization Code + PKCE token exchange for self-hosted
// enterprise deployments (Okta, Entra ID, Keycloak, Dex, Google Workspace, etc.).
package oidc

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	DefaultSessionTTL  = 24 * time.Hour
	DefaultGroupsClaim = "groups"
)

// Config holds the OIDC provider configuration loaded from environment
// variables or tests.
type Config struct {
	// IssuerURL is the canonical OIDC issuer URL (OIDC_ISSUER_URL), e.g.
	// https://corp.okta.com/oauth2/default. Must match the JWT "iss" claim.
	IssuerURL string
	// DiscoveryURL optionally overrides the backchannel base URL used by
	// gitslice-server to fetch /.well-known/openid-configuration, JWKS, and
	// exchange authorization codes (OIDC_DISCOVERY_URL). Useful in Docker/K8s
	// when the browser reaches the IdP at a public URL while the server calls
	// it over an internal service URL.
	DiscoveryURL string
	// ClientID is the OIDC client ID (OIDC_CLIENT_ID).
	ClientID string
	// ClientSecret is the optional OIDC client secret (OIDC_CLIENT_SECRET).
	// Omit for public PKCE clients.
	ClientSecret string
	// RedirectURL optionally overrides the OAuth callback URL
	// (OIDC_REDIRECT_URL). When empty, the HTTP handler derives
	// <origin>/auth/oidc/callback from WebBaseURL or the incoming request.
	RedirectURL string
	// Audiences is the list of accepted JWT "aud" values (OIDC_AUDIENCE).
	// Defaults to [ClientID] when empty.
	Audiences []string
	// Scopes is the OAuth scope list requested on login (OIDC_SCOPES).
	// Defaults to ["openid", "profile", "email"].
	Scopes []string
	// GroupsClaim names the JWT claim containing group memberships
	// (OIDC_GROUPS_CLAIM; default "groups").
	GroupsClaim string
	// AllowedDomains restricts logins to verified emails whose domain matches
	// one of these entries (OIDC_ALLOWED_DOMAINS, comma-separated).
	AllowedDomains []string
	// RequiredGroup restricts logins to users belonging to this group in
	// GroupsClaim (OIDC_REQUIRED_GROUP).
	RequiredGroup string
	// SessionTTL controls the lifetime of server-minted browser sessions
	// (OIDC_SESSION_TTL; default 24h).
	SessionTTL time.Duration
	// CookieSecret signs stateless PKCE state and browser session cookies
	// (OIDC_COOKIE_SECRET).
	CookieSecret string
	// AllowInsecureIssuer permits http:// issuer/discovery URLs for local
	// development and Docker Compose PoCs (OIDC_ALLOW_INSECURE_ISSUER=1).
	AllowInsecureIssuer bool
}

// ConfigFromEnv loads OIDC configuration from standard OIDC_* env vars.
func ConfigFromEnv() Config {
	ttl := DefaultSessionTTL
	if raw := strings.TrimSpace(os.Getenv("OIDC_SESSION_TTL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			ttl = d
		}
	}
	scopes := splitList(os.Getenv("OIDC_SCOPES"))
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	groupsClaim := strings.TrimSpace(os.Getenv("OIDC_GROUPS_CLAIM"))
	if groupsClaim == "" {
		groupsClaim = DefaultGroupsClaim
	}
	return Config{
		IssuerURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("OIDC_ISSUER_URL")), "/"),
		DiscoveryURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("OIDC_DISCOVERY_URL")), "/"),
		ClientID:            strings.TrimSpace(os.Getenv("OIDC_CLIENT_ID")),
		ClientSecret:        strings.TrimSpace(os.Getenv("OIDC_CLIENT_SECRET")),
		RedirectURL:         strings.TrimSpace(os.Getenv("OIDC_REDIRECT_URL")),
		Audiences:           splitList(os.Getenv("OIDC_AUDIENCE")),
		Scopes:              scopes,
		GroupsClaim:         groupsClaim,
		AllowedDomains:      lowercaseList(splitList(os.Getenv("OIDC_ALLOWED_DOMAINS"))),
		RequiredGroup:       strings.TrimSpace(os.Getenv("OIDC_REQUIRED_GROUP")),
		SessionTTL:          ttl,
		CookieSecret:        strings.TrimSpace(os.Getenv("OIDC_COOKIE_SECRET")),
		AllowInsecureIssuer: envBool(os.Getenv("OIDC_ALLOW_INSECURE_ISSUER")),
	}
}

// Validate checks static OIDC config invariants before starting the server.
func (c Config) Validate() error {
	issuer := strings.TrimRight(strings.TrimSpace(c.IssuerURL), "/")
	if issuer == "" {
		return fmt.Errorf("oidc: OIDC_ISSUER_URL is required")
	}
	if err := validateEndpointURL(issuer, c.AllowInsecureIssuer); err != nil {
		return fmt.Errorf("oidc: invalid OIDC_ISSUER_URL: %w", err)
	}
	if disc := strings.TrimRight(strings.TrimSpace(c.DiscoveryURL), "/"); disc != "" {
		if err := validateEndpointURL(disc, c.AllowInsecureIssuer); err != nil {
			return fmt.Errorf("oidc: invalid OIDC_DISCOVERY_URL: %w", err)
		}
	}
	if strings.TrimSpace(c.ClientID) == "" && len(c.Audiences) == 0 {
		return fmt.Errorf("oidc: OIDC_CLIENT_ID (or OIDC_AUDIENCE) is required")
	}
	if redir := strings.TrimSpace(c.RedirectURL); redir != "" {
		if err := validateEndpointURL(redir, c.AllowInsecureIssuer); err != nil {
			return fmt.Errorf("oidc: invalid OIDC_REDIRECT_URL: %w", err)
		}
	}
	return nil
}

func validateEndpointURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Host == "" {
		return fmt.Errorf("missing host in %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if allowHTTP {
			return nil
		}
		return fmt.Errorf("must use https:// (set OIDC_ALLOW_INSECURE_ISSUER=1 for local HTTP dev): %q", raw)
	default:
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
}

func splitList(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func lowercaseList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(v), "@"))
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func envBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

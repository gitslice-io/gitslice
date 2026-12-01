package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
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
)

type mockIDP struct {
	server *httptest.Server
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey
	edPub  ed25519.PublicKey
	edPriv ed25519.PrivateKey

	lastCode         string
	lastCodeVerifier string
	nextIDToken      string
}

func newMockIDP(t *testing.T) *mockIDP {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	m := &mockIDP{rsaKey: rsaKey, ecKey: ecKey, edPub: edPub, edPriv: edPriv}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 m.server.URL,
			"authorization_endpoint": m.server.URL + "/authorize",
			"token_endpoint":         m.server.URL + "/token",
			"jwks_uri":               m.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": "RSA",
					"use": "sig",
					"kid": "rsa-1",
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(rsaKey.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.PublicKey.E)).Bytes()),
				},
				{
					"kty": "EC",
					"use": "sig",
					"kid": "ec-1",
					"alg": "ES256",
					"crv": "P-256",
					"x":   base64.RawURLEncoding.EncodeToString(ecKey.PublicKey.X.FillBytes(make([]byte, 32))),
					"y":   base64.RawURLEncoding.EncodeToString(ecKey.PublicKey.Y.FillBytes(make([]byte, 32))),
				},
				{
					"kty": "OKP",
					"use": "sig",
					"kid": "ed-1",
					"alg": "EdDSA",
					"crv": "Ed25519",
					"x":   base64.RawURLEncoding.EncodeToString(edPub),
				},
			},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		m.lastCode = r.FormValue("code")
		m.lastCodeVerifier = r.FormValue("code_verifier")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id_token":     m.nextIDToken,
			"access_token": "acc_123",
			"token_type":   "Bearer",
		})
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockIDP) signRSA(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "rsa-1"
	signed, err := tok.SignedString(m.rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func (m *mockIDP) signEC(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = "ec-1"
	signed, err := tok.SignedString(m.ecKey)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func (m *mockIDP) signEd(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = "ed-1"
	signed, err := tok.SignedString(m.edPriv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestProviderVerifyJWTAlgorithmsAndPolicies(t *testing.T) {
	idp := newMockIDP(t)
	provider, err := NewProvider(Config{
		IssuerURL:           idp.server.URL,
		ClientID:            "gitslice-app",
		AllowedDomains:      []string{"corp.com"},
		RequiredGroup:       "engineering",
		AllowInsecureIssuer: true,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	validClaims := func() jwt.MapClaims {
		return jwt.MapClaims{
			"iss":            idp.server.URL,
			"sub":            "user-42",
			"aud":            "gitslice-app",
			"email":          "alice@corp.com",
			"email_verified": true,
			"name":           "Alice",
			"groups":         []string{"engineering", "platform"},
			"exp":            time.Now().Add(time.Hour).Unix(),
		}
	}

	for name, tok := range map[string]string{
		"RS256": idp.signRSA(t, validClaims()),
		"ES256": idp.signEC(t, validClaims()),
		"EdDSA": idp.signEd(t, validClaims()),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := provider.VerifyJWT(context.Background(), tok)
			if err != nil {
				t.Fatalf("VerifyJWT(%s): %v", name, err)
			}
			if got.Subject != "user-42" || got.Email != "alice@corp.com" || !got.EmailVerified {
				t.Fatalf("unexpected claims: %+v", got)
			}
			if want := idp.server.URL + "|user-42"; got.ExternalID() != want {
				t.Fatalf("ExternalID() = %q, want %q", got.ExternalID(), want)
			}
		})
	}

	// Wrong domain rejected.
	wrongDomain := validClaims()
	wrongDomain["email"] = "alice@gmail.com"
	if _, err := provider.VerifyJWT(context.Background(), idp.signRSA(t, wrongDomain)); err == nil {
		t.Fatal("expected wrong email domain to fail")
	}

	// Unverified email rejected when AllowedDomains is configured.
	unverified := validClaims()
	unverified["email_verified"] = false
	if _, err := provider.VerifyJWT(context.Background(), idp.signRSA(t, unverified)); err == nil {
		t.Fatal("expected unverified email to fail AllowedDomains check")
	}

	// Missing required group rejected.
	wrongGroup := validClaims()
	wrongGroup["groups"] = []string{"marketing"}
	if _, err := provider.VerifyJWT(context.Background(), idp.signRSA(t, wrongGroup)); err == nil {
		t.Fatal("expected missing RequiredGroup to fail")
	}

	// Wrong audience rejected.
	wrongAud := validClaims()
	wrongAud["aud"] = "other-client"
	if _, err := provider.VerifyJWT(context.Background(), idp.signRSA(t, wrongAud)); err == nil {
		t.Fatal("expected wrong audience to fail")
	}

	// Expired token rejected.
	expired := validClaims()
	expired["exp"] = time.Now().Add(-time.Minute).Unix()
	if _, err := provider.VerifyJWT(context.Background(), idp.signRSA(t, expired)); err == nil {
		t.Fatal("expected expired token to fail")
	}
}

func TestProviderAuthCodeURLAndExchangeCode(t *testing.T) {
	idp := newMockIDP(t)
	provider, err := NewProvider(Config{
		IssuerURL:           idp.server.URL,
		ClientID:            "gitslice-app",
		ClientSecret:        "top-secret",
		AllowInsecureIssuer: true,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	authURL, err := provider.AuthCodeURL(context.Background(), "st-1", "ver-1", "nonce-1", "http://localhost:8080/auth/oidc/callback")
	if err != nil {
		t.Fatalf("AuthCodeURL: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	if parsed.Query().Get("code_challenge") != PKCEChallengeS256("ver-1") ||
		parsed.Query().Get("code_challenge_method") != "S256" ||
		parsed.Query().Get("nonce") != "nonce-1" ||
		parsed.Query().Get("state") != "st-1" {
		t.Fatalf("unexpected auth URL query: %s", parsed.RawQuery)
	}

	idp.nextIDToken = idp.signRSA(t, jwt.MapClaims{
		"iss":            idp.server.URL,
		"sub":            "u-1",
		"aud":            "gitslice-app",
		"email":          "bob@corp.com",
		"email_verified": true,
		"nonce":          "nonce-1",
		"exp":            time.Now().Add(time.Hour).Unix(),
	})

	claims, err := provider.ExchangeCode(context.Background(), "code-abc", "ver-1", "nonce-1", "http://localhost:8080/auth/oidc/callback")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if idp.lastCode != "code-abc" || idp.lastCodeVerifier != "ver-1" {
		t.Fatalf("token endpoint received code=%q verifier=%q", idp.lastCode, idp.lastCodeVerifier)
	}
	if claims.Subject != "u-1" || claims.Email != "bob@corp.com" {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	// Nonce mismatch must fail.
	if _, err := provider.ExchangeCode(context.Background(), "code-abc", "ver-1", "wrong-nonce", "http://localhost:8080/auth/oidc/callback"); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("expected nonce mismatch error, got %v", err)
	}
}

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestConfigValidateHTTPMountEndToEnd(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	handlers := service.New(service.Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    mem.Runners,
		Workflows:  mem.Workflows,
	}, mem.Objects, nil)
	handlers.Auth.AgentSignupEnabled = true

	reg, err := handlers.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{
		Username:   "validator-bot",
		OwnerEmail: "owner@example.com",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	resolve, err := newPrincipalResolver(mem.Auth, Config{})
	if err != nil {
		t.Fatalf("newPrincipalResolver: %v", err)
	}
	httpHandler := NewPrincipalConnectHandler(resolve, handlers, Config{})

	payload, err := json.Marshal(map[string]string{
		"account": "acme",
		"folder":  "/acme",
		"path":    "/acme/.gitslice/config.yaml",
		"content": "version: 2\nchecks:\n  test:\n    required: true\n    container:\n      image: golang:1.24\n    run: go test ./...\n",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	// Unauthenticated request is rejected with 401.
	unauthReq := httptest.NewRequest(http.MethodPost, "/v1/config/validate", bytes.NewReader(payload))
	unauthRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /v1/config/validate status = %d, want 401", unauthRec.Code)
	}

	// Authenticated request succeeds through Connect mux + rpcGuard.
	authReq := httptest.NewRequest(http.MethodPost, "/v1/config/validate", bytes.NewReader(payload))
	authReq.Header.Set("Authorization", "Bearer "+reg.GetApiKey())
	authReq.Header.Set("Content-Type", "application/json")
	authRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("authenticated POST /v1/config/validate status = %d, want 200; body=%s", authRec.Code, authRec.Body.String())
	}
	var resp struct {
		Valid  bool `json:"valid"`
		Issues []struct {
			File    string `json:"file"`
			Message string `json:"message"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(authRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.Valid || len(resp.Issues) != 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

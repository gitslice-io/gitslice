package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/protobuf/encoding/protojson"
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
		Agents:     mem.Agents,
		Checks:     mem.Checks,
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

	payload, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(&configv1.ValidateConfigRequest{
		Files: []*configv1.ConfigFileInput{
			{
				Path:    ".gitslice/config.yaml",
				Content: []byte("version: 1\nmerge:\n  rules:\n    - paths: ['go.sum']\n      merge: union\n"),
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	// Unauthenticated request is rejected with 401.
	unauthReq := httptest.NewRequest(http.MethodPost, "/config/validate", bytes.NewReader(payload))
	unauthRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /config/validate status = %d, want 401", unauthRec.Code)
	}

	// Authenticated request succeeds through Connect mux + rpcGuard.
	authReq := httptest.NewRequest(http.MethodPost, "/config/validate", bytes.NewReader(payload))
	authReq.Header.Set("Authorization", "Bearer "+reg.GetApiKey())
	authReq.Header.Set("Content-Type", "application/json")
	authRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("authenticated POST /config/validate status = %d, want 200; body=%s", authRec.Code, authRec.Body.String())
	}
	var resp configv1.ValidateConfigResponse
	if err := protojson.Unmarshal(authRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.GetValid() || len(resp.GetFiles()) != 1 || resp.GetFiles()[0].GetEntryCount() != 1 {
		t.Fatalf("unexpected response: %+v", &resp)
	}
}

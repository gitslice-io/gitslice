package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/service"
)

func TestHostedMCPEndpointEndToEnd(t *testing.T) {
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

	// Register an agent so we get a real gsk_ API key and private home slice.
	reg, err := handlers.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{
		Username:   "mcp-bot",
		OwnerEmail: "owner@example.com",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	resolve, err := newPrincipalResolver(mem.Auth, Config{})
	if err != nil {
		t.Fatalf("newPrincipalResolver: %v", err)
	}
	httpHandler := NewPrincipalConnectHandler(resolve, handlers, Config{
		Network: NetworkConfig{WebBaseURL: "https://web.gitslice.test"},
	})

	callMCP := func(body string, token string, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp"+query, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		httpHandler.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET returns 405 Method Not Allowed.
	getReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	getRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", getRec.Code)
	}

	// 2. initialize + tools/list work without auth (capability discovery).
	initRec := callMCP(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, "", "")
	if initRec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body = %s", initRec.Code, initRec.Body.String())
	}
	if !strings.Contains(initRec.Body.String(), `"serverInfo"`) {
		t.Fatalf("unexpected initialize body: %s", initRec.Body.String())
	}

	// 3. Notifications return 202 Accepted with empty body.
	notifRec := callMCP(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", "")
	if notifRec.Code != http.StatusAccepted || notifRec.Body.Len() != 0 {
		t.Fatalf("notification status = %d len = %d, want 202 empty", notifRec.Code, notifRec.Body.Len())
	}

	// 4. Authenticated agent can create_changeset + submit and read_file over /mcp.
	createPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "create_changeset",
			"arguments": map[string]any{
				"title":  "Add hello via hosted MCP",
				"submit": true,
				"edits": []map[string]any{
					{"op": "write", "path": "hello.txt", "content": "hello hosted mcp\n"},
				},
			},
		},
	})
	createRec := callMCP(string(createPayload), reg.GetApiKey(), "?slice=mcp-bot/home")
	if createRec.Code != http.StatusOK {
		t.Fatalf("create_changeset status = %d, body = %s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("unmarshal create_changeset: %v", err)
	}
	if createResp.Result.IsError {
		t.Fatalf("create_changeset returned tool error: %s", createRec.Body.String())
	}
	if !strings.Contains(createRec.Body.String(), "https://web.gitslice.test/") {
		t.Fatalf("create_changeset response did not use configured WebBaseURL: %s", createRec.Body.String())
	}

	// Publish pending changeset so read_file sees it at head.
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}

	readPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "read_file",
			"arguments": map[string]any{"path": "hello.txt"},
		},
	})
	readRec := callMCP(string(readPayload), reg.GetApiKey(), "?slice=mcp-bot/home")
	if readRec.Code != http.StatusOK || !bytes.Contains(readRec.Body.Bytes(), []byte("hello hosted mcp")) {
		t.Fatalf("read_file failed: status=%d body=%s", readRec.Code, readRec.Body.String())
	}

	// 5. Unauthenticated access to private slice fails with structured remediation.
	unauthRec := callMCP(string(readPayload), "", "?slice=mcp-bot/home")
	if unauthRec.Code != http.StatusOK || !strings.Contains(unauthRec.Body.String(), `"isError":true`) {
		t.Fatalf("expected MCP tool error on unauthenticated private read, got status=%d body=%s", unauthRec.Code, unauthRec.Body.String())
	}
	_ = storage.APIKeyPrefix
}

func TestHostedMCPCodebaseMapSearchAndSymbolsCommitExact(t *testing.T) {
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
		Username:   "code-bot",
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

	callTool := func(id int, name string, args map[string]any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/mcp?slice=code-bot/home", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+reg.GetApiKey())
		rec := httptest.NewRecorder()
		httpHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s HTTP %d: %s", name, rec.Code, rec.Body.String())
		}
		var env struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal %s: %v (%s)", name, err, rec.Body.String())
		}
		if env.Result.IsError {
			t.Fatalf("%s returned tool error: %s", name, rec.Body.String())
		}
		return env.Result.StructuredContent
	}

	// 0. tools/list advertises codebase_map, search_code, and find_symbols.
	listReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"tools/list"}`))
	listReq.Header.Set("Content-Type", "application/json")
	listRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK ||
		!strings.Contains(listRec.Body.String(), `"codebase_map"`) ||
		!strings.Contains(listRec.Body.String(), `"search_code"`) ||
		!strings.Contains(listRec.Body.String(), `"find_symbols"`) {
		t.Fatalf("tools/list missing new tools: status=%d body=%s", listRec.Code, listRec.Body.String())
	}

	// Commit 1: initial files + AGENTS.md + pkg/README.md.
	cs1 := callTool(1, "create_changeset", map[string]any{
		"title":  "Initial code",
		"submit": true,
		"edits": []map[string]any{
			{"op": "write", "path": "AGENTS.md", "content": "# Bot Guide\n"},
			{"op": "write", "path": "pkg/README.md", "content": "# Pkg\n"},
			{"op": "write", "path": "pkg/calc.go", "content": "package pkg\nfunc Add(a, b int) int { return a + b }\n"},
			{"op": "write", "path": "web/app.ts", "content": "export function formatSum(n: number) { return String(n); }\n"},
		},
	})
	if cs1["status"] == "blocked" {
		t.Fatalf("commit 1 blocked: %+v", cs1)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending c1: %v", err)
	}
	c1Map := callTool(2, "codebase_map", map[string]any{})
	commit1, _ := c1Map["commit_id"].(string)
	if commit1 == "" {
		t.Fatalf("missing commit_id in codebase_map: %+v", c1Map)
	}

	// Commit 2: add Multiply function to pkg/calc.go.
	cs2 := callTool(3, "create_changeset", map[string]any{
		"title":  "Add Multiply",
		"submit": true,
		"edits": []map[string]any{
			{"op": "write", "path": "pkg/calc.go", "content": "package pkg\nfunc Add(a, b int) int { return a + b }\nfunc Multiply(a, b int) int { return a * b }\n"},
		},
	})
	if cs2["status"] == "blocked" {
		t.Fatalf("commit 2 blocked: %+v", cs2)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending c2: %v", err)
	}

	// 1. codebase_map spots AGENTS.md and pkg/README.md and counts Go + TypeScript.
	c2Map := callTool(4, "codebase_map", map[string]any{})
	commit2, _ := c2Map["commit_id"].(string)
	if commit2 == "" || commit2 == commit1 {
		t.Fatalf("expected new commit2 != commit1 (%q vs %q)", commit2, commit1)
	}
	guidesJSON, _ := json.Marshal(c2Map["guide_files"])
	if !strings.Contains(string(guidesJSON), "AGENTS.md") || !strings.Contains(string(guidesJSON), "pkg/README.md") {
		t.Fatalf("codebase_map guide_files = %s", string(guidesJSON))
	}

	// 2. search_code at HEAD finds Multiply; pinned to commit1 finds 0 matches.
	headSearch := callTool(5, "search_code", map[string]any{"query": "Multiply"})
	if len(headSearch["matches"].([]any)) != 1 {
		t.Fatalf("head search_code = %+v, want 1 match", headSearch)
	}
	oldSearch := callTool(6, "search_code", map[string]any{"commit": commit1, "query": "Multiply"})
	if len(oldSearch["matches"].([]any)) != 0 || oldSearch["commit_id"] != commit1 {
		t.Fatalf("commit1 search_code = %+v, want 0 matches at %s", oldSearch, commit1)
	}

	// 3. find_symbols at HEAD finds Multiply (Go) and formatSum (TS); pinned to commit1 does not find Multiply.
	headSyms := callTool(7, "find_symbols", map[string]any{"query": "Multiply", "kind": "function"})
	if len(headSyms["symbols"].([]any)) != 1 {
		t.Fatalf("head find_symbols(Multiply) = %+v, want 1", headSyms)
	}
	oldSyms := callTool(8, "find_symbols", map[string]any{"commit": commit1, "query": "Multiply", "kind": "function"})
	if len(oldSyms["symbols"].([]any)) != 0 || oldSyms["commit_id"] != commit1 {
		t.Fatalf("commit1 find_symbols(Multiply) = %+v, want 0 at %s", oldSyms, commit1)
	}
	tsSyms := callTool(9, "find_symbols", map[string]any{"query": "formatSum"})
	if len(tsSyms["symbols"].([]any)) != 1 {
		t.Fatalf("find_symbols(formatSum) = %+v, want 1", tsSyms)
	}
}

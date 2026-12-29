package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitslice.io/gitslice/server/authctx"
)

func authConfigValidateCtx() context.Context {
	return authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:           "usr_config_validate_test",
		SubjectKind:         "user",
		ControllerSubjectID: "usr_config_validate_test",
	})
}

type configValidateHTTPResponse struct {
	Valid  bool                  `json:"valid"`
	Issues []configValidateIssue `json:"issues"`
}

func postConfigValidateV2(t *testing.T, svc *WorkflowService, ctx context.Context, req configValidateRequest) (*httptest.ResponseRecorder, *configValidateHTTPResponse) {
	t.Helper()
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal configValidateRequest: %v", err)
	}
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/config/validate", bytes.NewReader(payload))
	httpReq.Header.Set("Content-Type", "application/json")
	if ctx != nil {
		httpReq = httpReq.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	svc.ServeConfigValidateHTTP(rec, httpReq)
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	var resp configValidateHTTPResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode config validate response: %v\nbody=%s", err, rec.Body.String())
	}
	return rec, &resp
}

func TestServeConfigValidateHTTPAllKinds(t *testing.T) {
	svc := &WorkflowService{}
	ctx := authConfigValidateCtx()

	// 1. Valid v2 .gitslice/config.yaml with checks.
	rec, resp := postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "acme",
		Folder:  "/acme",
		Path:    "/acme/.gitslice/config.yaml",
		Content: `version: 2
checks:
  ci:
    required: true
    runs_on: pool
    container:
      image: alpine
    run: go test ./...
`,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("config.yaml status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if !resp.Valid || len(resp.Issues) != 0 {
		t.Fatalf("expected valid config.yaml, got valid=%v issues=%+v", resp.Valid, resp.Issues)
	}

	// 2. Valid standalone v2 workflow file in .gitslice/workflows/*.yaml.
	rec, resp = postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "acme",
		Folder:  "/acme",
		Path:    "/acme/.gitslice/workflows/nightly.yaml",
		Content: `version: 2
on: [manual]
runs_on: pool
bash:
  container:
    image: alpine
  run: echo nightly
`,
	})
	if rec.Code != http.StatusOK || !resp.Valid || len(resp.Issues) != 0 {
		t.Fatalf("valid workflow file = (code=%d, resp=%+v), want valid=true", rec.Code, resp)
	}

	// 3. Valid v2 template file (kind: template).
	rec, resp = postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "acme",
		Folder:  "/acme/templates",
		Path:    "/acme/templates/build.yaml",
		Content: `version: 2
kind: template
bash:
  run: echo ok
`,
	})
	if rec.Code != http.StatusOK || !resp.Valid || len(resp.Issues) != 0 {
		t.Fatalf("valid template file = (code=%d, resp=%+v), want valid=true", rec.Code, resp)
	}

	// 4. Retired .gitslice/automations/ directory is rejected with legacy_automations_dir.
	rec, resp = postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "acme",
		Folder:  "/acme",
		Path:    "/acme/.gitslice/automations/nightly.yaml",
		Content: "version: 2\non: [manual]\nbash:\n  run: echo hi\n",
	})
	if rec.Code != http.StatusOK || resp.Valid || len(resp.Issues) != 1 || resp.Issues[0].Code != "legacy_automations_dir" {
		t.Fatalf("legacy automations dir = (code=%d, resp=%+v), want legacy_automations_dir", rec.Code, resp)
	}

	// 5a. Basic version: 1 config.yaml (without checks/automations) is accepted for backward compatibility.
	rec, resp = postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "o8pen",
		Folder:  "/o8pen/awyesapps",
		Path:    "/o8pen/awyesapps/.gitslice/config.yaml",
		Content: "version: 1\nmerge:\n  merge_on_submit: true\n",
	})
	if rec.Code != http.StatusOK || !resp.Valid || len(resp.Issues) != 0 {
		t.Fatalf("basic v1 config.yaml = (code=%d, resp=%+v), want valid=true", rec.Code, resp)
	}

	// 5b. Legacy version: 1 config.yaml with automations is rejected.
	rec, resp = postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "acme",
		Folder:  "/acme/web",
		Path:    "/acme/web/.gitslice/config.yaml",
		Content: `version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      bash:
        run: echo ok
`,
	})
	if rec.Code != http.StatusOK || resp.Valid || len(resp.Issues) == 0 {
		t.Fatalf("v1 config.yaml with automations = (code=%d, resp=%+v), want valid=false with issues", rec.Code, resp)
	}

	// 6. Unknown top-level field in v2 config.yaml is rejected.
	rec, resp = postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "acme",
		Folder:  "/acme",
		Path:    "/acme/.gitslice/config.yaml",
		Content: "version: 2\nfuture_opt: true\n",
	})
	if rec.Code != http.StatusOK || resp.Valid || len(resp.Issues) == 0 {
		t.Fatalf("unknown field config.yaml = (code=%d, resp=%+v), want valid=false with issues", rec.Code, resp)
	}

	// 7. Unsupported non-YAML file path returns unsupported_file issue.
	rec, resp = postConfigValidateV2(t, svc, ctx, configValidateRequest{
		Account: "acme",
		Folder:  "/acme",
		Path:    "/acme/README.md",
		Content: "# readme\n",
	})
	if rec.Code != http.StatusOK || resp.Valid || len(resp.Issues) != 1 || resp.Issues[0].Code != "unsupported_file" {
		t.Fatalf("unsupported file = (code=%d, resp=%+v), want unsupported_file", rec.Code, resp)
	}
}

func TestServeConfigValidateHTTPErrors(t *testing.T) {
	svc := &WorkflowService{}
	ctx := authConfigValidateCtx()

	t.Run("method not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/config/validate", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/config/validate", strings.NewReader(`{"path":"/acme/.gitslice/config.yaml","content":"version: 2\n"}`))
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("bad json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/config/validate", strings.NewReader(`{not-json`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("oversized body", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), maxConfigValidateRequestBytes+1024)
		req := httptest.NewRequest(http.MethodPost, "/v1/config/validate", bytes.NewReader(oversized)).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 400 or 413", rec.Code)
		}
	})
}

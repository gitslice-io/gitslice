package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/configvalidate"
	configv1 "gitslice.io/gitslice/proto/config/v1"
	"gitslice.io/gitslice/server/authctx"
	"google.golang.org/protobuf/encoding/protojson"
)

func authConfigValidateCtx() context.Context {
	return authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:           "usr_config_validate_test",
		SubjectKind:         "user",
		ControllerSubjectID: "usr_config_validate_test",
	})
}

func postConfigValidate(t *testing.T, svc *AutomationService, ctx context.Context, req *configv1.ValidateConfigRequest) (*httptest.ResponseRecorder, *configv1.ValidateConfigResponse) {
	t.Helper()
	payload, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(req)
	if err != nil {
		t.Fatalf("marshal ValidateConfigRequest: %v", err)
	}
	httpReq := httptest.NewRequest(http.MethodPost, "/config/validate", bytes.NewReader(payload))
	httpReq.Header.Set("Content-Type", "application/json")
	if ctx != nil {
		httpReq = httpReq.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	svc.ServeConfigValidateHTTP(rec, httpReq)
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	var resp configv1.ValidateConfigResponse
	if err := protojson.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal ValidateConfigResponse: %v\nbody=%s", err, rec.Body.String())
	}
	return rec, &resp
}

func TestServeConfigValidateHTTPAllKinds(t *testing.T) {
	svc := &AutomationService{}
	ctx := authConfigValidateCtx()

	validReq := &configv1.ValidateConfigRequest{
		Files: []*configv1.ConfigFileInput{
			{
				Path: ".gitslice/config.yaml",
				Content: []byte(`version: 1
owners:
  - paths: ["**"]
    owners: ["alice"]
merge:
  rules:
    - paths: ["go.sum"]
      merge: union
automations:
  ci:
    on: [changeset.created]
    required: true
    action:
      bash:
        run: go test ./...
  notify:
    on: [push]
    action:
      http:
        url: https://hooks.example.com/events
`),
			},
			{
				Path: ".gitslice/automations/nightly.yaml",
				Content: []byte(`version: 1
on: [manual]
action:
  bash:
    run: echo nightly
`),
			},
		},
	}

	rec, resp := postConfigValidate(t, svc, ctx, validReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	// Verify proto names are used in JSON output.
	if !strings.Contains(rec.Body.String(), `"schema_version"`) {
		t.Fatalf("expected snake_case proto names in JSON, got: %s", rec.Body.String())
	}
	if !resp.GetValid() || resp.GetErrorCount() != 0 || resp.GetWarningCount() != 0 {
		t.Fatalf("expected valid response, got valid=%v err=%d warn=%d issues=%+v",
			resp.GetValid(), resp.GetErrorCount(), resp.GetWarningCount(), resp.GetIssues())
	}
	if len(resp.GetFiles()) != 2 {
		t.Fatalf("got %d file results, want 2", len(resp.GetFiles()))
	}
	for _, f := range resp.GetFiles() {
		if f.GetParsed() != nil {
			t.Fatalf("expected parsed proto to be omitted (IncludeParsed=false) for %s", f.GetPath())
		}
	}

	// Legacy action.check in config.yaml is rejected as unknown_field.
	legacyReq := &configv1.ValidateConfigRequest{
		Files: []*configv1.ConfigFileInput{
			{
				Path: "web/.gitslice/config.yaml",
				Content: []byte(`version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      check: [build]
`),
			},
		},
	}
	rec, resp = postConfigValidate(t, svc, ctx, legacyReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy action.check status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if resp.GetValid() || resp.GetErrorCount() != 1 || len(resp.GetIssues()) != 1 {
		t.Fatalf("expected 1 unknown_field error, got valid=%v err=%d issues=%+v",
			resp.GetValid(), resp.GetErrorCount(), resp.GetIssues())
	}
	iss := resp.GetIssues()[0]
	if iss.GetCode() != configvalidate.CodeUnknownField || iss.GetPath() != "web/.gitslice/config.yaml" {
		t.Fatalf("unexpected legacy issue: %+v", iss)
	}

	// Retired legacy standalone config file is rejected as unsupported_config.
	retiredReq := &configv1.ValidateConfigRequest{
		Files: []*configv1.ConfigFileInput{
			{
				Path:    ".gitslice/owners.yaml",
				Content: []byte("version: 1\nowners: []\n"),
			},
		},
	}
	rec, resp = postConfigValidate(t, svc, ctx, retiredReq)
	if rec.Code != http.StatusOK || resp.GetValid() || len(resp.GetIssues()) != 1 || resp.GetIssues()[0].GetCode() != configvalidate.CodeUnsupportedConfig {
		t.Fatalf("retired owners.yaml = (code=%d, resp=%+v), want unsupported_config", rec.Code, resp)
	}
}

func TestServeConfigValidateHTTPSeverityAndUnknownFieldLine(t *testing.T) {
	svc := &AutomationService{}
	ctx := authConfigValidateCtx()

	unknownFieldInput := []*configv1.ConfigFileInput{
		{
			Path:    ".gitslice/config.yaml",
			Content: []byte("version: 1\nfuture_opt: true\nautomations: {}\n"),
		},
	}

	// Default / ERROR severity -> valid=false, error_count=1, unknown_field at line 2.
	rec, errResp := postConfigValidate(t, svc, ctx, &configv1.ValidateConfigRequest{
		Files:    unknownFieldInput,
		Severity: configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if errResp.GetValid() {
		t.Fatal("ERROR severity: expected valid=false")
	}
	if errResp.GetErrorCount() != 1 || errResp.GetWarningCount() != 0 {
		t.Fatalf("ERROR severity: counts=(err=%d warn=%d), want (1, 0)", errResp.GetErrorCount(), errResp.GetWarningCount())
	}
	iss := errResp.GetIssues()[0]
	if iss.GetCode() != configvalidate.CodeUnknownField || iss.GetLine() != 2 || iss.GetSeverity() != configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
		t.Fatalf("unexpected ERROR issue: %+v", iss)
	}

	// WARNING severity -> valid=true, error_count=0, warning_count=1, unknown_field at line 2.
	rec, warnResp := postConfigValidate(t, svc, ctx, &configv1.ValidateConfigRequest{
		Files:    unknownFieldInput,
		Severity: configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !warnResp.GetValid() {
		t.Fatal("WARNING severity: expected valid=true")
	}
	if warnResp.GetErrorCount() != 0 || warnResp.GetWarningCount() != 1 {
		t.Fatalf("WARNING severity: counts=(err=%d warn=%d), want (0, 1)", warnResp.GetErrorCount(), warnResp.GetWarningCount())
	}
	wIss := warnResp.GetIssues()[0]
	if wIss.GetCode() != configvalidate.CodeUnknownField || wIss.GetLine() != 2 || wIss.GetSeverity() != configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
		t.Fatalf("unexpected WARNING issue: %+v", wIss)
	}
}

func TestServeConfigValidateHTTPErrors(t *testing.T) {
	svc := &AutomationService{}
	ctx := authConfigValidateCtx()

	t.Run("method not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/config/validate", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
			t.Fatalf("Allow = %q, want POST", allow)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/config/validate", strings.NewReader(`{"files":[]}`))
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("bad json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/config/validate", strings.NewReader(`{not-json`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("empty files", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/config/validate", strings.NewReader(`{"files":[]}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("oversized body", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), maxConfigValidateBytes+1024)
		req := httptest.NewRequest(http.MethodPost, "/config/validate", bytes.NewReader(oversized)).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.ServeConfigValidateHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
	})
}

func TestServeValidateHTTPLegacyBackwardsCompatibility(t *testing.T) {
	svc := &AutomationService{}
	ctx := authConfigValidateCtx()

	validYAML := []byte("version: 1\nautomations:\n  ci:\n    on: [push]\n    action:\n      http:\n        url: https://hooks.example.com/events\n")
	req := httptest.NewRequest(http.MethodPost, "/automation-validate", bytes.NewReader(validYAML)).WithContext(ctx)
	rec := httptest.NewRecorder()
	svc.ServeValidateHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy status = %d, want 200", rec.Code)
	}
	var payload automationValidateResponse
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode legacy response: %v", err)
	}
	if !payload.Valid || payload.AutomationCount != 1 || len(payload.Automations) != 1 || payload.Automations[0] != "ci" {
		t.Fatalf("unexpected legacy payload: %+v", payload)
	}

	// Unauthenticated still returns 401.
	unauthReq := httptest.NewRequest(http.MethodPost, "/automation-validate", bytes.NewReader(validYAML))
	unauthRec := httptest.NewRecorder()
	svc.ServeValidateHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy unauth status = %d, want 401", unauthRec.Code)
	}
}

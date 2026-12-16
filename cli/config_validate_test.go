package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/auto"
	"gitslice.io/gitslice/cli/internal/cmd/doctor"
	"gitslice.io/gitslice/contracts/configvalidate"
	configv1 "gitslice.io/gitslice/proto/config/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func writeTestConfigFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func newTestValidateRunner(dir, home string, serverURL, token string) (Runner, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	env := map[string]string{}
	if serverURL != "" && token != "" {
		env["GS_SERVER_ADDR"] = serverURL
		env["GS_TOKEN"] = token
	}
	return Runner{
		Stdout:   &stdout,
		Stderr:   &stderr,
		Dir:      dir,
		Home:     home,
		Insecure: true,
		Env:      env,
	}, &stdout, &stderr
}

func newFakeConfigValidateServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func standardConfigValidateHandler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/config/validate" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req configv1.ValidateConfigRequest
		if err := protojson.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := configvalidate.ValidateRequest(&req, false)
		encoded, err := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: false}).Marshal(resp)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	}
}

func TestValidateCommandAllKindsAndCrossFileChecks(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 1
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
`)
	writeTestConfigFile(t, root, ".gitslice/automations/run-script.yaml", `version: 1
on: [push]
action:
  worker: ops/worker.js
`)
	writeTestConfigFile(t, root, ".gitslice/ops/worker.js", "export default {};\n")

	// Valid across config.yaml and split automations/*.yaml in local mode.
	r, stdout, stderr := newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--target=local", "--json"}); err != nil {
		t.Fatalf("gs validate --target=local --json failed: %v\nstderr=%s", err, stderr.String())
	}
	var out doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON: %v\nout=%s", err, stdout.String())
	}
	if !out.Valid || out.ErrorCount != 0 || out.WarningCount != 0 || !out.LocalValidated || out.ServerValidated {
		t.Fatalf("unexpected output: %+v", out)
	}
	if len(out.Files) != 2 {
		t.Fatalf("got %d files, want 2: %+v", len(out.Files), out.Files)
	}

	// --kind=merge restricts to config.yaml (which contains a merge: section).
	r, stdout, stderr = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--offline", "--kind=merge", "--json"}); err != nil {
		t.Fatalf("gs validate --kind=merge failed: %v\nstderr=%s", err, stderr.String())
	}
	var mergeOut doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &mergeOut); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if len(mergeOut.Files) != 1 || mergeOut.Files[0].Kind != "config" || mergeOut.Files[0].Path != ".gitslice/config.yaml" {
		t.Fatalf("expected only .gitslice/config.yaml, got %+v", mergeOut.Files)
	}

	// Legacy standalone config file (.gitslice/merge.yaml) is rejected with unsupported_config.
	legacyMerge := writeTestConfigFile(t, root, ".gitslice/merge.yaml", "version: 1\nrules:\n  - paths: [\"go.sum\"]\n    merge: union\n")
	r, stdout, _ = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--local", "--json"}); err == nil {
		t.Fatal("expected unsupported_config error for legacy .gitslice/merge.yaml")
	}
	var legacyOut doctor.ConfigValidateOutput
	if uerr := json.Unmarshal(stdout.Bytes(), &legacyOut); uerr != nil {
		t.Fatalf("decode legacy error JSON: %v\nout=%s", uerr, stdout.String())
	}
	if legacyOut.Valid || legacyOut.ErrorCount != 1 || len(legacyOut.Issues) != 1 || legacyOut.Issues[0].Code != configvalidate.CodeUnsupportedConfig {
		t.Fatalf("expected 1 unsupported_config error, got %+v", legacyOut)
	}
	if err := os.Remove(legacyMerge); err != nil {
		t.Fatal(err)
	}

	// Legacy action.check in config.yaml automations is rejected as unknown_field with --severity=error.
	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      check: [unit]
`)
	r, stdout, stderr = newTestValidateRunner(root, home, "", "")
	err := r.Run(context.Background(), []string{"validate", "--local", "--json"})
	if err == nil {
		t.Fatal("expected error for removed action.check with --severity=error")
	}
	var errOut doctor.ConfigValidateOutput
	if uerr := json.Unmarshal(stdout.Bytes(), &errOut); uerr != nil {
		t.Fatalf("decode error JSON: %v\nout=%s", uerr, stdout.String())
	}
	if errOut.Valid || errOut.ErrorCount != 1 || len(errOut.Issues) != 1 || errOut.Issues[0].Code != configvalidate.CodeUnknownField {
		t.Fatalf("expected 1 unknown_field error, got %+v", errOut)
	}
}

func TestValidateCommandSeverityWarnVsError(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/config.yaml", "version: 1\nautomations: {}\nbogus_field: true\n")

	// --severity=error exits non-zero and reports error.
	r, stdout, stderr := newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--target=local", "--severity=error"}); err == nil {
		t.Fatal("expected non-zero error with --severity=error")
	}
	if !strings.Contains(stderr.String(), "error:") || !strings.Contains(stderr.String(), "unknown_field") {
		t.Fatalf("expected error + unknown_field on stderr, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// --severity=warn exits 0 and reports warnings (both text and JSON).
	r, stdout, stderr = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--target=local", "--severity=warn"}); err != nil {
		t.Fatalf("expected exit 0 with --severity=warn, got err=%v stderr=%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning:") || !strings.Contains(stdout.String(), "0 error(s), 1 warning(s)") {
		t.Fatalf("unexpected warn text output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	r, stdout, stderr = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--target=local", "--severity=warn", "--json"}); err != nil {
		t.Fatalf("expected exit 0 with --severity=warn --json, got err=%v", err)
	}
	var out doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !out.Valid || out.ErrorCount != 0 || out.WarningCount != 1 || len(out.Issues) != 1 || out.Issues[0].Severity != "warning" || out.Issues[0].Line != 3 {
		t.Fatalf("unexpected warn JSON output: %+v", out)
	}
}

func TestValidateCommandTargetsAndServerSchemaSkew(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/automations/ci.yaml", `version: 1
on: [push]
action:
  http:
    url: https://hooks.example.com/events
`)
	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 1
merge:
  rules:
    - paths: ["go.sum"]
      merge: union
`)

	// 1. Live server agreeing with local -> --target=server and --target=both both pass.
	okSrv := newFakeConfigValidateServer(t, standardConfigValidateHandler(t))

	r, stdout, stderr := newTestValidateRunner(root, home, okSrv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=server", "--json"}); err != nil {
		t.Fatalf("--target=server failed: %v\nstderr=%s", err, stderr.String())
	}
	var srvOnly doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &srvOnly); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !srvOnly.Valid || srvOnly.LocalValidated || !srvOnly.ServerValidated || len(srvOnly.Files) != 2 {
		t.Fatalf("unexpected --target=server output: %+v", srvOnly)
	}

	r, stdout, stderr = newTestValidateRunner(root, home, okSrv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=both", "--json"}); err != nil {
		t.Fatalf("--target=both failed: %v\nstderr=%s", err, stderr.String())
	}
	var bothOut doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &bothOut); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !bothOut.Valid || !bothOut.LocalValidated || !bothOut.ServerValidated {
		t.Fatalf("unexpected --target=both output: %+v", bothOut)
	}

	// 2. --target=server fails when unauthenticated.
	r, _, _ = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--target=server"}); err == nil {
		t.Fatal("expected --target=server to fail when not logged in")
	}

	// 3. Server schema skew in --target=both: local is valid, older live server rejects a newer field!
	skewSrv := newFakeConfigValidateServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req configv1.ValidateConfigRequest
		if err := protojson.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sev := req.GetSeverity()
		if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_UNSPECIFIED {
			sev = configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR
		}
		iss := &configv1.ValidationIssue{
			Path:     ".gitslice/automations/ci.yaml",
			Kind:     configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS,
			Entry:    "ci",
			Code:     configvalidate.CodeUnknownField,
			Severity: sev,
			Message:  "automation ci: yaml: unmarshal errors:\n  line 6: field new_feature not found in type automations.rawHTTP",
			Line:     6,
		}
		resp := &configv1.ValidateConfigResponse{
			Valid:         sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
			SchemaVersion: "v1",
			Issues:        []*configv1.ValidationIssue{iss},
			Files: []*configv1.FileValidationResult{
				{
					Path:   ".gitslice/automations/ci.yaml",
					Kind:   configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS,
					Valid:  sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
					Issues: []*configv1.ValidationIssue{iss},
				},
				{
					Path:       ".gitslice/config.yaml",
					Kind:       configv1.ConfigKind_CONFIG_KIND_CONFIG,
					Valid:      true,
					EntryCount: 1,
				},
			},
		}
		if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
			resp.WarningCount = 1
		} else {
			resp.ErrorCount = 1
		}
		encoded, _ := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: false}).Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	})

	r, stdout, stderr = newTestValidateRunner(root, home, skewSrv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=both", "--json"}); err == nil {
		t.Fatal("expected --target=both to fail when server rejects newer schema field")
	}
	var skewOut doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &skewOut); err != nil {
		t.Fatalf("decode skew JSON: %v\nout=%s", err, stdout.String())
	}
	if skewOut.Valid || skewOut.ErrorCount != 1 || len(skewOut.Issues) != 1 || skewOut.Issues[0].Source != "server" || skewOut.Issues[0].Code != configvalidate.CodeUnknownField || skewOut.Issues[0].Line != 6 {
		t.Fatalf("unexpected skew output: %+v", skewOut)
	}

	// Same skew with --severity=warn exits 0 with warning from server.
	r, stdout, _ = newTestValidateRunner(root, home, skewSrv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=both", "--severity=warn", "--json"}); err != nil {
		t.Fatalf("expected --severity=warn to exit 0 on skew, got: %v", err)
	}
	var skewWarn doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &skewWarn); err != nil {
		t.Fatalf("decode skewWarn JSON: %v", err)
	}
	if !skewWarn.Valid || skewWarn.WarningCount != 1 || skewWarn.Issues[0].Source != "server" || skewWarn.Issues[0].Severity != "warning" {
		t.Fatalf("unexpected skewWarn output: %+v", skewWarn)
	}

	// 4. Unreachable server in --target=both without --strict-server records server_warning and succeeds.
	r, stdout, _ = newTestValidateRunner(root, home, "http://127.0.0.1:1", "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=both", "--json"}); err != nil {
		t.Fatalf("expected --target=both without --strict-server to succeed with warning, got: %v", err)
	}
	var unreachOut doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &unreachOut); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !unreachOut.Valid || unreachOut.ServerValidated || unreachOut.ServerWarning == "" {
		t.Fatalf("expected valid + server_warning when unreachable, got: %+v", unreachOut)
	}

	// With --strict-server, unreachable server fails.
	r, _, _ = newTestValidateRunner(root, home, "http://127.0.0.1:1", "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=both", "--strict-server"}); err == nil {
		t.Fatal("expected --strict-server to fail when server is unreachable")
	}
}

func TestValidateCommand404FallbackToAutomationValidate(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/automations/ci.yaml", `version: 1
on: [push]
action:
  http:
    url: https://hooks.example.com/events
`)
	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 1
merge:
  rules:
    - paths: ["go.sum"]
      merge: union
`)

	legacyHits := 0
	legacySrv := newFakeConfigValidateServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config/validate" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/automation-validate" {
			legacyHits++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"valid":            true,
				"automation_count": 1,
				"automations":      []string{"ci"},
			})
			return
		}
		http.NotFound(w, r)
	})

	r, stdout, stderr := newTestValidateRunner(root, home, legacySrv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=both", "--json"}); err != nil {
		t.Fatalf("404 fallback failed: %v\nstderr=%s", err, stderr.String())
	}
	if legacyHits != 1 {
		t.Fatalf("expected 1 hit to /automation-validate fallback, got %d", legacyHits)
	}
	var out doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !out.Valid || !out.ServerValidated || !strings.Contains(out.ServerWarning, "/automation-validate") {
		t.Fatalf("unexpected fallback output: %+v", out)
	}
	byPath := map[string]doctor.ConfigValidateFileOutput{}
	for _, f := range out.Files {
		byPath[f.Path] = f
	}
	if !byPath[".gitslice/automations/ci.yaml"].ServerValidated {
		t.Fatalf("expected automations/ci.yaml to be server_validated via fallback: %+v", byPath[".gitslice/automations/ci.yaml"])
	}
	if byPath[".gitslice/config.yaml"].ServerValidated {
		t.Fatalf("expected config.yaml NOT to be server_validated on legacy server: %+v", byPath[".gitslice/config.yaml"])
	}

	// Legacy server rejecting automations/ci.yaml via /automation-validate must surface as server error.
	legacyRejectSrv := newFakeConfigValidateServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config/validate" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/automation-validate" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"valid": false,
				"error": "automation ci: yaml: line 4: field newer_opt not found in type automations.rawAutomation",
			})
			return
		}
		http.NotFound(w, r)
	})
	r, stdout, _ = newTestValidateRunner(root, home, legacyRejectSrv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"validate", "--target=both", "--kind=automations", "--json"}); err == nil {
		t.Fatal("expected error when legacy /automation-validate rejects file")
	}
	var rejectOut doctor.ConfigValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &rejectOut); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if rejectOut.Valid || len(rejectOut.Issues) != 1 || rejectOut.Issues[0].Source != "server" || rejectOut.Issues[0].Code != configvalidate.CodeUnknownField || rejectOut.Issues[0].Line != 4 {
		t.Fatalf("unexpected legacy reject output: %+v", rejectOut)
	}
}

func TestAutomationValidateBackwardsCompatibility(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/automations/deploy.yaml", `version: 1
on: [manual]
action:
  worker: ops/deploy.js
`)
	writeTestConfigFile(t, root, ".gitslice/ops/deploy.js", "export default {};\n")
	// Also write an invalid slice config to ensure `gs automation validate` only validates automation configs.
	writeTestConfigFile(t, root, ".gitslice/slices/bad.yaml", "version: 99\n")

	srv := newFakeConfigValidateServer(t, standardConfigValidateHandler(t))

	// 1. JSON output shape preserved (local + server).
	r, stdout, stderr := newTestValidateRunner(root, home, srv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"automation", "validate", "--json"}); err != nil {
		t.Fatalf("gs automation validate --json failed: %v\nstderr=%s", err, stderr.String())
	}
	var out auto.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON: %v\nout=%s", err, stdout.String())
	}
	if !out.Valid || len(out.Files) != 1 || out.Files[0].AutomationCount != 1 || !out.Files[0].ServerValidated || len(out.Files[0].Automations) != 1 || out.Files[0].Automations[0] != "deploy" {
		t.Fatalf("unexpected automation validate output: %+v", out)
	}

	// 2. --offline skips server.
	r, stdout, _ = newTestValidateRunner(root, home, srv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"automation", "validate", "--offline", "--json"}); err != nil {
		t.Fatalf("gs automation validate --offline failed: %v", err)
	}
	var offlineOut auto.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &offlineOut); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !offlineOut.Valid || offlineOut.Files[0].ServerValidated {
		t.Fatalf("expected offline valid with server_validated=false, got %+v", offlineOut)
	}

	// 3. Missing worker script on disk fails under --severity=error, warns and exits 0 under --severity=warn.
	if err := os.Remove(filepath.Join(root, ".gitslice", "ops", "deploy.js")); err != nil {
		t.Fatal(err)
	}
	r, stdout, _ = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"automation", "validate", "--offline", "--json"}); err == nil {
		t.Fatal("expected missing worker script to fail gs automation validate")
	}
	var missErr auto.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &missErr); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if missErr.Valid || len(missErr.Files[0].Errors) != 1 || !strings.Contains(missErr.Files[0].Errors[0], "ops/deploy.js") {
		t.Fatalf("unexpected missing script output: %+v", missErr)
	}

	r, stdout, _ = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"automation", "validate", "--offline", "--severity=warn", "--json"}); err != nil {
		t.Fatalf("expected --severity=warn to exit 0, got: %v", err)
	}
	var missWarn auto.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &missWarn); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !missWarn.Valid || len(missWarn.Files[0].Warnings) != 1 {
		t.Fatalf("expected valid + 1 warning, got: %+v", missWarn)
	}
}

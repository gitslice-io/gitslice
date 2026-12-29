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

	"gitslice.io/gitslice/cli/internal/cmd/doctor"
	"gitslice.io/gitslice/cli/internal/cmd/workflow"
	"gitslice.io/gitslice/contracts/configvalidate"
	configv2 "gitslice.io/gitslice/proto/config/v2"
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
		if r.URL.Path != "/v1/config/validate" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Account string `json:"account"`
			Folder  string `json:"folder"`
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res := configvalidate.ValidateRequest(&configv2.ValidateConfigRequest{
			Files: []*configv2.ConfigFileInput{{
				Path:    req.Path,
				Content: []byte(req.Content),
			}},
		}, false)
		type issueOut struct {
			File    string `json:"file"`
			Name    string `json:"name,omitempty"`
			Code    string `json:"code,omitempty"`
			Message string `json:"message"`
		}
		var issues []issueOut
		for _, iss := range res.GetIssues() {
			issues = append(issues, issueOut{
				File:    iss.GetPath(),
				Name:    iss.GetEntry(),
				Code:    iss.GetCode(),
				Message: iss.GetMessage(),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"valid":  len(issues) == 0,
			"issues": issues,
		})
	}
}

func TestValidateCommandAllKindsAndCrossFileChecks(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 2
owners:
  - paths: ["**"]
    owners: ["alice"]
merge:
  rules:
    - paths: ["go.sum"]
      merge: union
checks:
  ci:
    runs_on: pool
    container:
      image: golang:1.24
    run: go test ./...
`)
	writeTestConfigFile(t, root, ".gitslice/workflows/run-script.yaml", `version: 2
on:
  push: {}
worker:
  entry: ops/worker.js
`)
	writeTestConfigFile(t, root, ".gitslice/ops/worker.js", "export default {};\n")

	// Valid across config.yaml and workflows/*.yaml in local mode.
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
	legacyMerge := writeTestConfigFile(t, root, ".gitslice/merge.yaml", "version: 2\nrules:\n  - paths: [\"go.sum\"]\n    merge: union\n")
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

	// Legacy v1 .gitslice/automations/*.yaml is rejected cleanly as unsupported_config.
	legacyAuto := writeTestConfigFile(t, root, ".gitslice/automations/old.yaml", "version: 1\non: [push]\n")
	r, stdout, _ = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"validate", "--local", "--json"}); err == nil {
		t.Fatal("expected unsupported_config error for legacy .gitslice/automations/old.yaml")
	}
	var autoOut doctor.ConfigValidateOutput
	if uerr := json.Unmarshal(stdout.Bytes(), &autoOut); uerr != nil {
		t.Fatalf("decode legacy auto JSON: %v\nout=%s", uerr, stdout.String())
	}
	if autoOut.Valid || autoOut.ErrorCount != 1 || len(autoOut.Issues) != 1 || autoOut.Issues[0].Code != configvalidate.CodeUnsupportedConfig {
		t.Fatalf("expected 1 unsupported_config error for automations dir, got %+v", autoOut)
	}
	if err := os.Remove(legacyAuto); err != nil {
		t.Fatal(err)
	}
}

func TestValidateCommandSeverityWarnVsError(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/config.yaml", "version: 2\nchecks: {}\nbogus_field: true\n")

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

	writeTestConfigFile(t, root, ".gitslice/workflows/notify.yaml", `version: 2
on:
  push: {}
egress: http-gate
network: [hooks.example.com]
http:
  url: https://hooks.example.com/events
`)
	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 2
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
		var req struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Path == ".gitslice/workflows/notify.yaml" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"valid": false,
				"issues": []map[string]any{{
					"file":    ".gitslice/workflows/notify.yaml",
					"name":    "notify",
					"code":    configvalidate.CodeUnknownField,
					"message": "workflow notify: yaml: unmarshal errors:\n  line 6: field new_feature not found in type workflowspec.rawHTTP",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"valid":  true,
			"issues": []any{},
		})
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

func TestWorkflowValidateCommandV2(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/workflows/deploy.yaml", `version: 2
on:
  manual: {}
worker:
  entry: ops/deploy.js
`)
	writeTestConfigFile(t, root, ".gitslice/ops/deploy.js", "export default {};\n")
	// Also write an invalid slice config to ensure `gs workflow validate` only validates workflow configs.
	writeTestConfigFile(t, root, ".gitslice/slices/bad.yaml", "version: 99\n")

	srv := newFakeConfigValidateServer(t, standardConfigValidateHandler(t))

	// 1. JSON output shape preserved (local + server).
	r, stdout, stderr := newTestValidateRunner(root, home, srv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"workflow", "validate", "--json"}); err != nil {
		t.Fatalf("gs workflow validate --json failed: %v\nstderr=%s", err, stderr.String())
	}
	var out workflow.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON: %v\nout=%s", err, stdout.String())
	}
	if !out.Valid || len(out.Files) != 1 || out.Files[0].WorkflowCount != 1 || !out.Files[0].ServerValidated || len(out.Files[0].Workflows) != 1 || out.Files[0].Workflows[0] != "deploy" {
		t.Fatalf("unexpected workflow validate output: %+v", out)
	}

	// 2. --offline skips server.
	r, stdout, _ = newTestValidateRunner(root, home, srv.URL, "test-token")
	if err := r.Run(context.Background(), []string{"wf", "validate", "--offline", "--json"}); err != nil {
		t.Fatalf("gs wf validate --offline failed: %v", err)
	}
	var offlineOut workflow.ValidateOutput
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
	if err := r.Run(context.Background(), []string{"workflow", "validate", "--offline", "--json"}); err == nil {
		t.Fatal("expected missing worker script to fail gs workflow validate")
	}
	var missErr workflow.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &missErr); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if missErr.Valid || len(missErr.Files[0].Errors) != 1 || !strings.Contains(missErr.Files[0].Errors[0], "ops/deploy.js") {
		t.Fatalf("unexpected missing script output: %+v", missErr)
	}

	r, stdout, _ = newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"workflow", "validate", "--offline", "--severity=warn", "--json"}); err != nil {
		t.Fatalf("expected --severity=warn to exit 0, got: %v", err)
	}
	var missWarn workflow.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &missWarn); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !missWarn.Valid || len(missWarn.Files[0].Warnings) != 1 {
		t.Fatalf("expected valid + 1 warning, got: %+v", missWarn)
	}
}

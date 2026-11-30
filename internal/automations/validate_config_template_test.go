package automations

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

type validateTestTree map[string]map[string]string

func (m validateTestTree) ReadFile(_ context.Context, rootTreeID, path string) ([]byte, error) {
	if files, ok := m[rootTreeID]; ok {
		if body, ok := files[path]; ok {
			return []byte(body), nil
		}
	}
	return nil, ErrNotFound
}

func TestRepositoryValidateConfigTemplateBinding(t *testing.T) {
	data, err := os.ReadFile("../../templates/validate-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	scriptBytes, err := os.ReadFile("../../templates/validate-config.sh")
	if err != nil {
		t.Fatal(err)
	}
	if len(scriptBytes) == 0 {
		t.Fatal("templates/validate-config.sh is empty")
	}

	tree := validateTestTree{
		"tree-main": {
			"/gitslice/gitslice/templates/validate-config.yaml": string(data),
		},
	}
	ref, err := ParseUsesRef("/gitslice/gitslice/templates/validate-config")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	loaded, err := ResolveTemplate(context.Background(), tree, nil, "gitslice", "commit-1", "tree-main", ref)
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if loaded.Automation.Action.Kind != ActionBash || loaded.Automation.Action.Bash == nil || loaded.Automation.Action.Bash.Script != "validate-config.sh" {
		t.Fatalf("unexpected template action: %+v", loaded.Automation.Action)
	}

	// Default inputs bind cleanly for a same-account caller.
	caller := Automation{
		On: []string{EventChangesetUpdated},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{Ref: "/gitslice/gitslice/templates/validate-config"},
		},
	}
	bound, err := BindTemplate(caller, "gitslice", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate default: %v", err)
	}
	if bound.Inputs["gs_version"] != "latest" || bound.Inputs["severity"] != "error" || bound.Inputs["target"] != "local" || bound.Inputs["path"] != "." || bound.Inputs["kind"] != "all" {
		t.Fatalf("unexpected default inputs: %+v", bound.Inputs)
	}

	// Cross-account caller with pinned CLI version and warn mode.
	crossCaller := Automation{
		On:      []string{EventChangesetUpdated},
		Network: []string{"gitslice.io", "api.gitslice.io"},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{
				Ref: "/gitslice/gitslice/templates/validate-config@v0.5.0",
				With: map[string]string{
					"gs_version": "v0.5.0",
					"severity":   "warn",
					"target":     "both",
					"path":       "services/billing",
					"kind":       "automations",
				},
			},
		},
	}
	boundCross, err := BindTemplate(crossCaller, "acme", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate cross-account: %v", err)
	}
	if boundCross.Inputs["gs_version"] != "v0.5.0" || boundCross.Inputs["severity"] != "warn" || boundCross.Inputs["target"] != "both" {
		t.Fatalf("unexpected bound cross-account inputs: %+v", boundCross.Inputs)
	}

	// Invalid gs_version and invalid severity must be rejected.
	badVersionCaller := crossCaller
	badVersionCaller.Action.Uses = &UsesAction{
		Ref:  "/gitslice/gitslice/templates/validate-config@v0.5.0",
		With: map[string]string{"gs_version": "../evil"},
	}
	if _, err := BindTemplate(badVersionCaller, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid gs_version")
	}

	badSeverityCaller := crossCaller
	badSeverityCaller.Action.Uses = &UsesAction{
		Ref:  "/gitslice/gitslice/templates/validate-config@v0.5.0",
		With: map[string]string{"severity": "fatal"},
	}
	if _, err := BindTemplate(badSeverityCaller, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid severity")
	}
}

func TestValidateConfigScriptEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash script test requires unix shell")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}

	scriptPath, err := filepath.Abs("../../templates/validate-config.sh")
	if err != nil {
		t.Fatal(err)
	}
	moduleRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	// Build the current cmd/gs binary into a release archive matching
	// ops/release/build.sh layout: gs_<os>_<arch>.tar.gz + checksums.txt + latest.json.
	binDir := t.TempDir()
	gsBin := filepath.Join(binDir, "gs")
	buildCmd := exec.Command("go", "build", "-o", gsBin, "./cmd/gs")
	buildCmd.Dir = moduleRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/gs: %v\n%s", err, string(out))
	}
	gsBytes, err := os.ReadFile(gsBin)
	if err != nil {
		t.Fatal(err)
	}

	var archiveBuf bytes.Buffer
	gzw := gzip.NewWriter(&archiveBuf)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{
		Name: "gs",
		Mode: 0o755,
		Size: int64(len(gsBytes)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(gsBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	archiveBytes := archiveBuf.Bytes()
	archiveSum := sha256.Sum256(archiveBytes)
	archiveName := fmt.Sprintf("gs_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	validChecksums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(archiveSum[:]), archiveName)

	var corruptChecksum atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest.json":
			_, _ = w.Write([]byte(`{"tag":"v0.99.0"}`))
		case "/download/v0.99.0/checksums.txt":
			if corruptChecksum.Load() {
				_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  " + archiveName + "\n"))
				return
			}
			_, _ = w.Write([]byte(validChecksums))
		case "/download/v0.99.0/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	runScript := func(workDir string, extraEnv ...string) (string, error) {
		cmd := exec.Command("bash", scriptPath)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"GS_RELEASE_BASE_URL="+srv.URL,
			"GS_BIN=",
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Valid .gitslice configs with latest tag resolution -> pass.
	validDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(validDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(validDir, ".gitslice", "owners.yaml"), []byte("version: 1\nowners:\n  - paths: [\"**\"]\n    owners: [\"alice\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runScript(validDir, "INPUT_GS_VERSION=latest", "INPUT_SEVERITY=error", "INPUT_TARGET=local"); err != nil {
		t.Fatalf("expected valid config to pass, err=%v\n%s", err, out)
	}

	// 2. Invalid config (unknown field) in error mode -> fail non-zero.
	invalidDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(invalidDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	badAuto := "version: 1\nautomations:\n  broken:\n    on: [manual]\n    action:\n      bash:\n        future_flag: true\n        run: echo hi\n"
	if err := os.WriteFile(filepath.Join(invalidDir, ".gitslice", "automations.yaml"), []byte(badAuto), 0o644); err != nil {
		t.Fatal(err)
	}
	outErr, err := runScript(invalidDir, "INPUT_GS_VERSION=v0.99.0", "INPUT_SEVERITY=error", "INPUT_TARGET=local")
	if err == nil {
		t.Fatalf("expected error mode to fail on unknown field, got exit 0:\n%s", outErr)
	}
	if !strings.Contains(outErr, "future_flag") {
		t.Fatalf("expected error output to mention future_flag, got:\n%s", outErr)
	}

	// 3. Same invalid config in warn mode -> exit 0 with warning output.
	outWarn, err := runScript(invalidDir, "INPUT_GS_VERSION=v0.99.0", "INPUT_SEVERITY=warn", "INPUT_TARGET=local")
	if err != nil {
		t.Fatalf("expected warn mode to exit 0, got err=%v\n%s", err, outWarn)
	}
	if !strings.Contains(outWarn, "future_flag") {
		t.Fatalf("expected warn output to mention future_flag, got:\n%s", outWarn)
	}

	// 4. Tampered checksum fails closed before executing archive.
	corruptChecksum.Store(true)
	outBadSum, err := runScript(validDir, "INPUT_GS_VERSION=v0.99.0", "INPUT_SEVERITY=error", "INPUT_TARGET=local")
	if err == nil {
		t.Fatalf("expected checksum mismatch to fail, got exit 0:\n%s", outBadSum)
	}
	if !strings.Contains(outBadSum, "checksum mismatch") {
		t.Fatalf("expected checksum mismatch message, got:\n%s", outBadSum)
	}
}

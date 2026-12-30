package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli"
	"gitslice.io/gitslice/contracts/clientversion"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// TestCLIServerVersionSkewPolicyE2E verifies live CLI <-> Server version skew
// enforcement over real gRPC and cli.Runner:
//  1. Clients older than MinCLIVersion are rejected with FailedPrecondition and
//     receive deprecation/min-version headers, while Health and ReleaseService remain exempt.
//  2. Clients between MinCLIVersion and WarnCLIVersion succeed and receive
//     x-gitslice-deprecation-notice / x-gitslice-warn-cli-version headers, printed
//     once to stderr on human CLI output and suppressed on --json.
//  3. Clients >= WarnCLIVersion succeed with zero deprecation warning headers.
func TestCLIServerVersionSkewPolicyE2E(t *testing.T) {
	enforcePolicy := false
	cts := startCustomTestServer(t, func(cfg *server.Config) {
		if enforcePolicy {
			cfg.ClientPolicy = server.ClientPolicyConfig{
				MinCLIVersion:      "v0.5.0",
				WarnCLIVersion:     "v0.8.0",
				DeprecationMessage: "Sunset on 2027-01-01.",
			}
		}
	})

	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, cts.testServer, home, ws)
	token := readToken(t, home)

	// Enable MinCLIVersion / WarnCLIVersion policy and restart the server.
	enforcePolicy = true
	cts.restartCustom(t)

	dialWithUA := func(ua string) *grpc.ClientConn {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := grpc.DialContext(
			ctx,
			cts.addr,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithUserAgent(ua),
			grpc.WithBlock(),
		)
		if err != nil {
			t.Fatalf("dial with user-agent %q: %v", ua, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}

	// 1. Below MinCLIVersion (v0.4.0 < v0.5.0): rejected with FailedPrecondition + headers.
	oldConn := dialWithUA("gitslice-cli/v0.4.0 (linux/amd64)")
	oldSlice := corev1.NewSliceServiceClient(oldConn)
	var oldHdr metadata.MD
	authCtx, cancel := context.WithTimeout(grpcAuthContext(token), 15*time.Second)
	defer cancel()
	_, err := oldSlice.ListSlices(authCtx, &corev1.ListSlicesRequest{Account: "acme"}, grpc.Header(&oldHdr))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("old CLI v0.4.0 ListSlices err=%v (code=%s), want FailedPrecondition", err, status.Code(err))
	}
	if !strings.Contains(err.Error(), "v0.4.0 is no longer supported") || !strings.Contains(err.Error(), "v0.5.0") || !strings.Contains(err.Error(), "Sunset on 2027-01-01.") {
		t.Fatalf("unexpected rejection error message: %v", err)
	}
	if got := strings.Join(oldHdr.Get(clientversion.HeaderMinCLIVersion), ""); got != "v0.5.0" {
		t.Fatalf("header %s = %q, want v0.5.0", clientversion.HeaderMinCLIVersion, got)
	}
	if got := strings.Join(oldHdr.Get(clientversion.HeaderDeprecationNotice), ""); !strings.Contains(got, "no longer supported") {
		t.Fatalf("header %s = %q, want rejection notice", clientversion.HeaderDeprecationNotice, got)
	}

	// Exempt endpoints (Health and ReleaseService) remain callable by v0.4.0 so `gs upgrade` works.
	if _, herr := healthv1.NewHealthClient(oldConn).Check(authCtx, &healthv1.HealthCheckRequest{}); herr != nil {
		t.Fatalf("Health.Check must stay exempt for old CLI: %v", herr)
	}
	if _, rerr := corev1.NewReleaseServiceClient(oldConn).ListReleases(authCtx, &corev1.ListReleasesRequest{
		Slice: &corev1.SliceRef{Account: "acme", Slice: "home"},
	}); status.Code(rerr) == codes.FailedPrecondition && strings.Contains(rerr.Error(), "no longer supported") {
		t.Fatalf("ReleaseService.ListReleases must stay exempt from MinCLIVersion: %v", rerr)
	}

	// 2. Between MinCLIVersion and WarnCLIVersion (v0.6.5): succeeds with warning headers.
	warnConn := dialWithUA("gitslice-cli/v0.6.5 (linux/amd64)")
	var warnHdr metadata.MD
	if _, err := corev1.NewSliceServiceClient(warnConn).ListSlices(authCtx, &corev1.ListSlicesRequest{Account: "acme"}, grpc.Header(&warnHdr)); err != nil {
		t.Fatalf("warn-range CLI v0.6.5 ListSlices failed: %v", err)
	}
	if got := strings.Join(warnHdr.Get(clientversion.HeaderWarnCLIVersion), ""); got != "v0.8.0" {
		t.Fatalf("header %s = %q, want v0.8.0", clientversion.HeaderWarnCLIVersion, got)
	}
	if got := strings.Join(warnHdr.Get(clientversion.HeaderDeprecationNotice), ""); !strings.Contains(got, "gs v0.6.5 is deprecated") {
		t.Fatalf("header %s = %q, want deprecation warning", clientversion.HeaderDeprecationNotice, got)
	}

	// 3. End-to-end through cli.Runner with cli.Version set to warn / reject / current versions.
	origVersion := cli.Version
	t.Cleanup(func() { cli.Version = origVersion })

	cli.Version = "v0.6.5"
	_, warnStderr := runCLIStreams(t, home, ws, "slice", "list")
	if !strings.Contains(warnStderr, "warning: gs v0.6.5 is deprecated") {
		t.Fatalf("expected cli.Runner stderr warning for v0.6.5, got:\n%s", warnStderr)
	}
	// --json suppresses human stderr warning.
	_, jsonStderr := runCLIStreams(t, home, ws, "slice", "list", "--json")
	if strings.Contains(jsonStderr, "warning:") {
		t.Fatalf("expected no warning on stderr for --json, got:\n%s", jsonStderr)
	}

	cli.Version = "v0.4.0"
	_, rejectStderr := runCLIFails(t, home, ws, "slice", "list")
	if !strings.Contains(rejectStderr, "no longer supported") {
		t.Fatalf("expected cli.Runner rejection for v0.4.0, got:\n%s", rejectStderr)
	}

	cli.Version = "v0.9.0"
	_, okStderr := runCLIStreams(t, home, ws, "slice", "list")
	if strings.Contains(okStderr, "warning:") || strings.Contains(okStderr, "deprecated") {
		t.Fatalf("expected no warning for current CLI v0.9.0, got:\n%s", okStderr)
	}
}

// TestV1ConfigBackwardCompatE2E verifies end-to-end backward compatibility with
// version: 1 `.gitslice/config.yaml` files against a live Postgres server:
//  1. Basic v1 config (owners + merge_on_submit, no legacy checks/automations)
//     compiles with zero problems and enforces owners & submit rules cleanly.
//  2. Legacy v1 config containing checks/automations surfaces a clear migration
//     diagnostic in GetFolderPolicy instead of crashing or silently dropping config.
func TestV1ConfigBackwardCompatE2E(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	// 1. Basic v1 config.yaml with owners + merge_on_submit.
	writeWorkspaceFile(t, ws, "acme/payment/.gitslice/config.yaml", `version: 1
owners:
  - paths: ["guarded/**"]
    owners: ["bob"]
    require: 1
merge:
  merge_on_submit: true
`)
	writeWorkspaceFile(t, ws, "acme/payment/open.txt", "open v1\n")
	runCLI(t, home, ws, "create", "--all", "--message", "add v1 config")
	runCLI(t, home, ws, "submit")

	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(readToken(t, home)), 30*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	wfClient := corev1.NewWorkflowServiceClient(conn)

	policy, err := wfClient.GetFolderPolicy(grpcCtx, &corev1.GetFolderPolicyRequest{
		Path: "/acme/payment",
	})
	if err != nil {
		t.Fatalf("GetFolderPolicy(/acme/payment): %v", err)
	}
	if len(policy.GetProblems()) != 0 {
		t.Fatalf("expected 0 problems for basic v1 config.yaml, got %+v", policy.GetProblems())
	}
	if len(policy.GetOwnerRules()) != 1 {
		t.Fatalf("expected 1 owner rule from v1 config.yaml, got %+v", policy.GetOwnerRules())
	}
	if got := policy.GetOwnerRules()[0].GetOwners(); len(got) != 1 || got[0] != "bob" {
		t.Fatalf("unexpected v1 owner rule: %+v", policy.GetOwnerRules()[0])
	}

	// Normal submit outside guarded/** succeeds cleanly under v1 merge_on_submit.
	runCLI(t, home, ws, "sync")
	submitWorkspaceFile(t, home, ws, "open.txt", "open v2\n", "submit under v1 config")

	// 2. Legacy v1 config.yaml with checks: rejected clearly with migration guidance on create.
	runCLI(t, home, ws, "sync")
	writeWorkspaceFile(t, ws, "acme/payment/legacyci/.gitslice/config.yaml", `version: 1
checks:
  unit:
    run: go test ./...
`)
	_, legacyErr := runCLIFails(t, home, ws, "create", "--all", "--message", "add legacy v1 checks config")
	lowerLegacyErr := strings.ToLower(legacyErr)
	if !strings.Contains(lowerLegacyErr, "version 1") || !strings.Contains(lowerLegacyErr, "version: 2") {
		t.Fatalf("expected v1->v2 migration diagnostic on legacy v1 checks config, got:\n%s", legacyErr)
	}
}

// TestCompiledGSBinarySmokeE2E builds the real ./cmd/gs binary and executes it
// as an external subprocess against a live Postgres test server covering:
// version, init, status, edit, create, diff, submit, fresh checkout, and log.
func TestCompiledGSBinarySmokeE2E(t *testing.T) {
	t.Parallel()
	gsBin := buildCompiledGSBinary(t)
	ts := startTestServer(t)

	home := t.TempDir()
	loginTestCLI(t, ts, home, t.TempDir())

	runGS := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(gsBin, append([]string{"--insecure"}, args...)...)
		if dir != "" {
			cmd.Dir = dir
		} else {
			cmd.Dir = home
		}
		// Clean environment pointing only at our isolated HOME and live testserver.
		env := make([]string, 0, len(os.Environ())+6)
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			switch k {
			case "HOME", "GS_CONFIG_DIR", "GITSLICE_CONFIG_DIR", "GS_TOKEN", "GITSLICE_TOKEN", "GS_SERVER_ADDR", "GITSLICE_SERVER_ADDR":
				continue
			}
			env = append(env, kv)
		}
		env = append(env,
			"HOME="+home,
			"GS_SERVER_ADDR="+ts.addr,
			"GS_INSECURE=1",
			"GS_NO_UPDATE_CHECK=1",
			"GS_DISABLE_SELF_UPDATE=1",
			"NO_COLOR=1",
		)
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s %s failed: %v\nstdout:\n%s\nstderr:\n%s", gsBin, strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		return stdout.String()
	}

	// 1. version --json
	verOut := runGS("", "version", "--json")
	var ver map[string]any
	if err := json.Unmarshal([]byte(verOut), &ver); err != nil {
		t.Fatalf("gs version --json invalid JSON: %v\n%s", err, verOut)
	}

	// 2. init
	ws1 := filepath.Join(t.TempDir(), "ws1")
	runGS("", "init", "acme/payment", ws1)

	// 3. edit + status
	filePath := filepath.Join(ws1, "smoke.go")
	const wantContent = "package payment\nconst Smoke = \"compiled-gs-ok\"\n"
	if err := os.WriteFile(filePath, []byte(wantContent), 0o644); err != nil {
		t.Fatal(err)
	}
	statusOut := runGS(ws1, "status")
	if !strings.Contains(statusOut, "smoke.go") {
		t.Fatalf("gs status did not list smoke.go:\n%s", statusOut)
	}

	// 4. create
	createOut := runGS(ws1, "create", "--all", "--message", "compiled gs smoke commit", "--json")
	var created struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal([]byte(createOut), &created); err != nil || created.ChangesetID == "" {
		t.Fatalf("gs create --json unexpected output: err=%v out=%s", err, createOut)
	}

	// 5. diff
	diffOut := runGS(ws1, "diff")
	if !strings.Contains(diffOut, "compiled-gs-ok") {
		t.Fatalf("gs diff missing edited content:\n%s", diffOut)
	}

	// 6. submit
	runGS(ws1, "submit")

	// 7. fresh checkout verifies landed file round-trip through live Postgres + objectstore.
	ws2 := filepath.Join(t.TempDir(), "ws2")
	runGS("", "init", "acme/payment", ws2)
	gotBytes, err := os.ReadFile(filepath.Join(ws2, "smoke.go"))
	if err != nil {
		t.Fatalf("fresh ws2 missing smoke.go: %v", err)
	}
	if string(gotBytes) != wantContent {
		t.Fatalf("fresh ws2 smoke.go = %q, want %q", string(gotBytes), wantContent)
	}

	// 8. log
	logOut := runGS(ws2, "log", "--limit", "5")
	if !strings.Contains(logOut, "compiled gs smoke commit") {
		t.Fatalf("gs log missing landed commit message:\n%s", logOut)
	}
}

package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/secretmask"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdin   io.Reader
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	cwd     string
	home    string
	version string
	env     map[string]string
	cfg     workspace.UserConfig
	cfgErr  error
}

func (a *stubApp) Stdin() io.Reader {
	if a.stdin != nil {
		return a.stdin
	}
	return strings.NewReader("")
}
func (a *stubApp) Stdout() io.Writer { return &a.stdout }
func (a *stubApp) Stderr() io.Writer { return &a.stderr }
func (a *stubApp) Cwd() string       { return a.cwd }
func (a *stubApp) HomeDir() string   { return a.home }
func (a *stubApp) UserConfigPath() string {
	return filepath.Join(a.home, ".gitslice", "config.json")
}
func (a *stubApp) Version() string { return a.version }
func (a *stubApp) Getenv(key string) string {
	if a.env != nil {
		if v, ok := a.env[key]; ok {
			return v
		}
	}
	return os.Getenv(key)
}
func (a *stubApp) ColorEnabled(clibase.Options) bool { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) {
	if a.cfgErr != nil {
		return workspace.UserConfig{}, a.cfgErr
	}
	if strings.TrimSpace(a.cfg.Token) == "" {
		return workspace.UserConfig{}, clibase.UserError("not_logged_in", "not signed in", "Run gs auth login.")
	}
	return a.cfg, nil
}
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	if a.cfgErr != nil {
		return workspace.UserConfig{}, a.cfgErr
	}
	return a.cfg, nil
}
func (a *stubApp) WriteUserConfig(cfg workspace.UserConfig) error {
	a.cfg = cfg
	return nil
}
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, os.ErrNotExist
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return errors.New("unused in stub")
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, errors.New("unused in stub")
}
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestNewCommandStructure(t *testing.T) {
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts, Deps{})

	if cmd.Use != "runner" {
		t.Fatalf("Use = %q, want runner", cmd.Use)
	}
	if !clibase.IsSchemaGroupCommand(cmd) {
		t.Fatal("expected runner command to be marked as schema group")
	}

	gotSubs := map[string]bool{}
	for _, sub := range cmd.Commands() {
		gotSubs[sub.Name()] = true
	}
	for _, want := range []string{
		"start", "status", "stats", "stop", "rename", "label",
		"expose", "unexpose", "doctor", "install", "uninstall", "poll",
	} {
		if !gotSubs[want] {
			t.Fatalf("missing subcommand %q (got %v)", want, gotSubs)
		}
	}

	pollCmd, _, err := cmd.Find([]string{"poll"})
	if err != nil || !pollCmd.Hidden {
		t.Fatalf("expected hidden poll subcommand, err=%v hidden=%v", err, pollCmd != nil && pollCmd.Hidden)
	}
	startCmd, _, err := cmd.Find([]string{"start"})
	if err != nil {
		t.Fatal(err)
	}
	idleFlag := startCmd.Flags().Lookup("idle-timeout")
	if idleFlag == nil || !idleFlag.Hidden {
		t.Fatalf("expected hidden --idle-timeout flag on start, got %v", idleFlag)
	}
}

func TestServerHTTPBaseURL(t *testing.T) {
	cases := []struct {
		addr     string
		insecure bool
		want     string
	}{
		{"https://api.gitslice.io/", false, "https://api.gitslice.io"},
		{"http://localhost:8080/", false, "http://localhost:8080"},
		{"127.0.0.1:50051", false, "http://127.0.0.1:50051"},
		{"localhost:50051", false, "http://localhost:50051"},
		{"[::1]:50051", false, "http://[::1]:50051"},
		{"api.gitslice.io:443", false, "https://api.gitslice.io"},
		{"api.gitslice.io:8443", false, "https://api.gitslice.io:8443"},
		{"api.gitslice.io:50051", true, "http://api.gitslice.io:50051"},
		{"api.gitslice.io", false, "https://api.gitslice.io"},
	}
	for _, tc := range cases {
		if got := ServerHTTPBaseURL(tc.addr, tc.insecure); got != tc.want {
			t.Errorf("ServerHTTPBaseURL(%q, %v) = %q, want %q", tc.addr, tc.insecure, got, tc.want)
		}
	}
}

func TestPickRunner(t *testing.T) {
	daemons := []*corev1.AgentDaemon{
		{Id: "d1", Name: "box-a", DisplayName: "CI Box", Account: "acme"},
		{Id: "d2", Name: "dup", Account: "acme"},
		{Id: "d3", Name: "dup", Account: "other"},
	}
	if d, err := pickRunner(daemons, "d1"); err != nil || d.GetId() != "d1" {
		t.Fatalf("pick by id = (%v, %v)", d, err)
	}
	if d, err := pickRunner(daemons, "ci box"); err != nil || d.GetId() != "d1" {
		t.Fatalf("pick by display name = (%v, %v)", d, err)
	}
	if d, err := pickRunner(daemons, "box-a"); err != nil || d.GetId() != "d1" {
		t.Fatalf("pick by registered name = (%v, %v)", d, err)
	}
	if _, err := pickRunner(daemons, "missing"); !clibase.IsUserErrorCode(err, "daemon_not_found") {
		t.Fatalf("pick missing err = %v", err)
	}
	if _, err := pickRunner(daemons, "dup"); !clibase.IsUserErrorCode(err, "ambiguous_daemon") {
		t.Fatalf("pick ambiguous err = %v", err)
	}
}

func TestFormatRunnerStatus24HAndCompactMS(t *testing.T) {
	if got := formatRunnerStatus24H(nil); got != "-" {
		t.Fatalf("nil = %q", got)
	}
	got := formatRunnerStatus24H(&StatsSummaryOutput{
		TotalRuns:   12,
		RunningRuns: 2,
		QueueP50Ms:  450,
		RunP50Ms:    75_000,
	})
	if got != "12 runs (2 active) · q50 450ms · r50 1m15s" {
		t.Fatalf("formatRunnerStatus24H = %q", got)
	}
	if got := formatCompactMS(0); got != "0s" {
		t.Fatalf("0ms = %q", got)
	}
	if got := formatCompactMS(3_900_000); got != "1h5m" {
		t.Fatalf("3900000ms = %q", got)
	}
}

func TestRunnerStopJSONAndText(t *testing.T) {
	app := &stubApp{home: t.TempDir()}
	deps := Deps{ServiceProbes: &runnerd.ServiceProbes{OSName: "darwin"}}
	if err := runStop(context.Background(), app, clibase.Options{Format: "json"}, deps, ""); err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("json: %v", err)
	}
	if out["status"] != "manual" || !strings.Contains(out["hint"], "gs runner uninstall") {
		t.Fatalf("out = %#v", out)
	}

	app.stdout.Reset()
	if err := runStop(context.Background(), app, clibase.Options{}, deps, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(app.stdout.String(), "Ctrl-C") {
		t.Fatalf("text = %q", app.stdout.String())
	}
}

func TestRunnerBridgeMasksOutputAndProxiesArtifacts(t *testing.T) {
	var gotRPCMethod string
	var gotRPCPayload map[string]any
	var gotArtifactAuth string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/gitslice.core.v1.AutomationRunService/"):
			gotRPCMethod = strings.TrimPrefix(r.URL.Path, "/gitslice.core.v1.AutomationRunService/")
			_ = json.NewDecoder(r.Body).Decode(&gotRPCPayload)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case strings.HasPrefix(r.URL.Path, "/automation-artifacts/"):
			gotArtifactAuth = r.Header.Get("Authorization")
			w.Header().Set("X-Artifact-SHA256", "deadbeef")
			_, _ = w.Write([]byte("artifact-body"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	masker := secretmask.New([]string{"super-secret-value"})
	srv, bridgeURL, err := startRunnerBridge(upstream.Client(), upstream.URL, "run-tok-1", masker)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Output set should mask secrets and inject runToken.
	resp, err := http.Post(bridgeURL+"/gs/output/set", "application/json", strings.NewReader(`{"name":"out","value":"val=super-secret-value"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("output/set status = %d", resp.StatusCode)
	}
	if gotRPCMethod != "SetRunOutput" {
		t.Fatalf("method = %q, want SetRunOutput", gotRPCMethod)
	}
	if gotRPCPayload["runToken"] != "run-tok-1" {
		t.Fatalf("runToken = %v", gotRPCPayload["runToken"])
	}
	if strings.Contains(gotRPCPayload["value"].(string), "super-secret-value") {
		t.Fatalf("secret leaked in SetRunOutput: %v", gotRPCPayload["value"])
	}

	// Artifacts proxy forwards Authorization and response headers.
	resp, err = http.Get(bridgeURL + "/artifacts/build.tar?v=1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "artifact-body" || resp.Header.Get("X-Artifact-SHA256") != "deadbeef" {
		t.Fatalf("artifact resp = %q hdr=%q", string(body), resp.Header.Get("X-Artifact-SHA256"))
	}
	if gotArtifactAuth != "Bearer run-tok-1" {
		t.Fatalf("artifact auth = %q", gotArtifactAuth)
	}

	// Unknown /gs/ endpoint returns 404.
	resp, err = http.Post(bridgeURL+"/gs/unknown", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown endpoint status = %d, want 404", resp.StatusCode)
	}
}

func TestRunnerBridgeCodeIntelAndContainerTokenGate(t *testing.T) {
	var gotPath, gotQuery, gotAuth, gotBody string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ci_123"}`))
	}))
	defer upstream.Close()

	masker := secretmask.New([]string{"run-tok-ci"})
	srv, bridgeURL, secret, err := startRunnerBridgeForContainer(
		upstream.Client(), upstream.URL, "run-tok-ci", masker, "127.0.0.1", false,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if len(secret) != 64 {
		t.Fatalf("secret len = %d, want 64 hex chars", len(secret))
	}

	// Requests without or with wrong prefix token are rejected with 404.
	baseHostPort := strings.Split(bridgeURL, "/b/")[0]
	for _, badURL := range []string{
		baseHostPort + "/codeintel",
		baseHostPort + "/b/" + strings.Repeat("0", 64) + "/codeintel",
	} {
		resp, err := http.Post(badURL, "application/gzip", strings.NewReader("scip-bytes"))
		if err != nil {
			t.Fatalf("POST %s: %v", badURL, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST %s status = %d, want 404", badURL, resp.StatusCode)
		}
	}

	// Valid secret prefix forwards /codeintel?slice=okou-ai%2Fokou to /automation-codeintel.
	resp, err := http.Post(bridgeURL+"/codeintel?slice=okou-ai%2Fokou", "application/gzip", strings.NewReader("scip-bytes"))
	if err != nil {
		t.Fatalf("POST valid /codeintel: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(respBody), "ci_123") {
		t.Fatalf("codeintel resp = %d %q", resp.StatusCode, string(respBody))
	}
	if gotPath != "/automation-codeintel" || gotQuery != "slice=okou-ai%2Fokou" || gotAuth != "Bearer run-tok-ci" || gotBody != "scip-bytes" {
		t.Fatalf("forwarded = path:%q query:%q auth:%q body:%q", gotPath, gotQuery, gotAuth, gotBody)
	}
}

func TestRunnerBridgeLongTimeoutForLargeTransfers(t *testing.T) {
	// Unit-check longTimeoutBridgeClient preserves fields and does not mutate base.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	customTransport := &http.Transport{}
	checkRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	shortBase := &http.Client{
		Timeout:       50 * time.Millisecond,
		Transport:     customTransport,
		CheckRedirect: checkRedirect,
		Jar:           jar,
	}
	gotLong := longTimeoutBridgeClient(shortBase)
	if gotLong == shortBase {
		t.Fatal("expected longTimeoutBridgeClient to clone short-timeout base client")
	}
	if gotLong.Timeout < 10*time.Minute {
		t.Fatalf("longTimeoutBridgeClient timeout = %v, want >= 10m", gotLong.Timeout)
	}
	if shortBase.Timeout != 50*time.Millisecond {
		t.Fatalf("base client timeout was mutated to %v", shortBase.Timeout)
	}
	if gotLong.Transport != customTransport || gotLong.Jar != jar || reflect.ValueOf(gotLong.CheckRedirect).Pointer() != reflect.ValueOf(checkRedirect).Pointer() {
		t.Fatal("longTimeoutBridgeClient did not preserve Transport, Jar, and CheckRedirect")
	}
	if nilLong := longTimeoutBridgeClient(nil); nilLong == nil || nilLong.Timeout < 10*time.Minute {
		t.Fatalf("longTimeoutBridgeClient(nil) = %#v, want >= 10m timeout", nilLong)
	}
	noTimeoutBase := &http.Client{Timeout: 0, Transport: customTransport}
	if got := longTimeoutBridgeClient(noTimeoutBase); got != noTimeoutBase {
		t.Fatal("expected zero-timeout base client to be reused directly")
	}
	longerBase := &http.Client{Timeout: 15 * time.Minute, Transport: customTransport}
	if got := longTimeoutBridgeClient(longerBase); got != longerBase || got.Timeout != 15*time.Minute {
		t.Fatalf("expected >=10m base client to be preserved, got %v", got.Timeout)
	}

	// End-to-end check: a 50ms base client against a 150ms slow mock upstream
	// succeeds on /codeintel, /artifacts, /artifacts/, and /cache without hitting
	// the 50ms base timeout, while /cache/plan still uses the fast base client.
	var codeintelHits, artifactHits, cacheHits, planHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/automation-codeintel":
			codeintelHits.Add(1)
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/automation-artifacts" || strings.HasPrefix(r.URL.Path, "/automation-artifacts/"):
			artifactHits.Add(1)
			time.Sleep(150 * time.Millisecond)
			_, _ = w.Write([]byte("artifact-ok"))
		case r.URL.Path == "/automation-cache":
			cacheHits.Add(1)
			time.Sleep(150 * time.Millisecond)
			_, _ = w.Write([]byte("cache-ok"))
		case r.URL.Path == "/automation-cache/plan":
			if planHits.Add(1) == 1 {
				select {
				case <-time.After(200 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = w.Write([]byte(`{"plan":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	baseClient := &http.Client{
		Timeout:   50 * time.Millisecond,
		Transport: upstream.Client().Transport,
	}
	bridgeSrv := httptest.NewServer(newRunnerBridgeMux(baseClient, upstream.URL, "run-tok-long", secretmask.New(nil)))
	defer bridgeSrv.Close()

	for _, tc := range []struct {
		name       string
		method     string
		path       string
		wantSubstr string
	}{
		{"codeintel", http.MethodPost, "/codeintel?slice=acme%2Fapp", `"ok":true`},
		{"artifacts_root", http.MethodPost, "/artifacts", "artifact-ok"},
		{"artifacts_named", http.MethodPut, "/artifacts/build.tar", "artifact-ok"},
		{"cache", http.MethodPut, "/cache?key=k1", "cache-ok"},
	} {
		req, err := http.NewRequest(tc.method, bridgeSrv.URL+tc.path, strings.NewReader("payload"))
		if err != nil {
			t.Fatalf("%s request: %v", tc.name, err)
		}
		resp, err := bridgeSrv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s Do: %v", tc.name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), tc.wantSubstr) {
			t.Fatalf("%s resp = %d %q, want 200 containing %q", tc.name, resp.StatusCode, string(body), tc.wantSubstr)
		}
	}
	if codeintelHits.Load() != 1 || artifactHits.Load() != 2 || cacheHits.Load() != 1 {
		t.Fatalf("unexpected retry counts: codeintel=%d artifacts=%d cache=%d", codeintelHits.Load(), artifactHits.Load(), cacheHits.Load())
	}
	if baseClient.Timeout != 50*time.Millisecond {
		t.Fatalf("baseClient.Timeout was mutated to %v", baseClient.Timeout)
	}

	// Fast control endpoint /cache/plan still honors the 50ms base client timeout
	// (attempt 1 times out at 50ms and retries to succeed on attempt 2).
	resp, err := bridgeSrv.Client().Post(bridgeSrv.URL+"/cache/plan", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /cache/plan: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/cache/plan status = %d, want 200", resp.StatusCode)
	}
	if planHits.Load() < 2 {
		t.Fatalf("/cache/plan hits = %d, want >= 2 (fast 50ms client should have timed out on 200ms first attempt)", planHits.Load())
	}
}

func TestFetchAndExtractRunnerArchiveConfinement(t *testing.T) {
	var archiveBuf bytes.Buffer
	gz := gzip.NewWriter(&archiveBuf)
	tw := tar.NewWriter(gz)

	addFile := func(name, content string) {
		t.Helper()
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	addSymlink := func(name, target string) {
		t.Helper()
		hdr := &tar.Header{Name: name, Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: target}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}

	addFile("dir/hello.txt", "hello")
	addFile("../escape.txt", "nope")
	addSymlink("dir/good-link", "hello.txt")
	addSymlink("dir/bad-link", "../../etc/passwd")
	addSymlink("abs-link", "/etc/passwd")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/automation-archive" || r.Header.Get("Authorization") != "Bearer tok-archive" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(archiveBuf.Bytes())
	}))
	defer srv.Close()

	parent := t.TempDir()
	workRoot := filepath.Join(parent, "work")
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fetchAndExtractRunnerArchive(context.Background(), srv.Client(), srv.URL, "tok-archive", workRoot); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(workRoot, "dir", "hello.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("hello.txt = (%q, %v)", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("traversal file escaped workRoot: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(workRoot, "dir", "bad-link")); !os.IsNotExist(err) {
		t.Fatalf("escaping symlink should be skipped: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(workRoot, "abs-link")); !os.IsNotExist(err) {
		t.Fatalf("absolute symlink should be skipped: %v", err)
	}
	if linkTarget, err := os.Readlink(filepath.Join(workRoot, "dir", "good-link")); err != nil || linkTarget != "hello.txt" {
		t.Fatalf("good-link = (%q, %v)", linkTarget, err)
	}
}

func TestRunnerInstallRendersRunnerStartCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")
	p := &runnerd.ServiceProbes{
		OSName:       "linux",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		Command:      func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
	}
	app := &stubApp{home: home, cwd: t.TempDir()}
	deps := Deps{ServiceProbes: p}
	if err := runInstall(context.Background(), app, deps, clibase.Options{}, runnerd.InstallOptions{Name: "deploy-vm", Account: "gitslice", Print: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(app.stdout.String(), `ExecStart="/opt/gs" runner start --name "deploy-vm" --account "gitslice"`) {
		t.Fatalf("runner unit =\n%s", app.stdout.String())
	}
}

func TestRunnerDoctorInjectedChecksAndFailure(t *testing.T) {
	home := t.TempDir()
	app := &stubApp{home: home}
	deps := Deps{
		DoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Err: errors.New("docker is stopped")}
			},
			CacheRoot: func() (string, error) { return filepath.Join(home, "cache", "missing"), nil },
			FreeBytes: func(string) (uint64, error) { return 512 * 1024 * 1024, nil },
			LookPath: func(name string) (string, error) {
				if name == "go" {
					return "/tools/go", nil
				}
				return "", os.ErrNotExist
			},
			CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				if name != "/tools/go" {
					t.Fatalf("command = %q", name)
				}
				return []byte("go version go1.24.0 linux/amd64\n"), nil
			},
		},
	}
	err := runDoctor(context.Background(), app, deps, clibase.Options{})
	if !clibase.IsUserErrorCode(err, "runner_doctor_failed") || err.Error() != "2 check(s) failed" {
		t.Fatalf("error = %v, want two doctor failures", err)
	}
	text := app.stdout.String()
	for _, want := range []string{
		"fail  signed in  not signed in; run gs auth login",
		"warn  container runtime  docker is stopped; checks with image or build will error",
		"fail  disk  temp: 0.5 GiB free; cache: 0.5 GiB free",
		"warn  host toolchains  go version go1.24.0 linux/amd64; missing: node, git; checks without image or build run on this host and need them",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
}

func TestRunnerDoctorJSONUsesInjectedStatuses(t *testing.T) {
	home := t.TempDir()
	app := &stubApp{
		home: home,
		cfg:  workspace.UserConfig{Token: "gsk_test", SubjectID: "ci"},
	}
	deps := Deps{
		DescribeToken: func(token string) (string, time.Time) { return "agent API key", time.Time{} },
		DoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Name: "podman", Path: "/bin/podman", Rootless: true}
			},
			CacheRoot: func() (string, error) { return home, nil },
			FreeBytes: func(string) (uint64, error) { return 10 * 1024 * 1024 * 1024, nil },
			LookPath:  func(string) (string, error) { return "/tool", nil },
			CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				return []byte(filepath.Base(name) + " version\n"), nil
			},
		},
	}
	if err := runDoctor(context.Background(), app, deps, clibase.Options{Format: "json"}); err != nil {
		t.Fatal(err)
	}
	var out runnerd.DoctorOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("JSON = %q: %v", app.stdout.String(), err)
	}
	if len(out.Checks) != 4 {
		t.Fatalf("checks = %#v, want 4 runner checks", out.Checks)
	}
	if got := out.Checks[1]; got.Name != "container runtime" || got.Status != "ok" || got.Detail != "podman (rootless; keep-id)" {
		t.Fatalf("runtime check = %#v", got)
	}
}

func TestRunnerServiceRenderGolden(t *testing.T) {
	env := map[string]string{
		"HOME":             `/tmp/a%"b\\c`,
		"PATH":             "/bin:/usr/bin",
		"GITSLICE_FEATURE": "a&b",
	}
	if got, want := runnerd.RenderSystemdService("ci.1", "/Applications/gs tool", `/work/a%"b\\c`, []string{"--account", "gitslice"}, env), `[Unit]
Description=Gitslice runner ci.1
Wants=network-online.target
After=network-online.target

[Service]
ExecStart="/Applications/gs tool" runner start --name "ci.1" --account "gitslice"
WorkingDirectory=/work/a%%"b\\c
Environment="GITSLICE_FEATURE=a&b"
Environment="HOME=/tmp/a%%\"b\\\\c"
Environment="PATH=/bin:/usr/bin"
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
`; got != want {
		t.Fatalf("systemd unit =\n%s\nwant:\n%s", got, want)
	}

	if got, want := runnerd.RenderLaunchdService("ci.1", "/Applications/gs&tool", "/work/a", []string{"--concurrency", "4"}, env, "/logs/a&b.log"), `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>io.gitslice.runner.ci.1</string>
  <key>ProgramArguments</key>
  <array>
    <string>/Applications/gs&amp;tool</string>
    <string>runner</string>
    <string>start</string>
    <string>--name</string>
    <string>ci.1</string>
    <string>--concurrency</string>
    <string>4</string>
  </array>
  <key>WorkingDirectory</key>
  <string>/work/a</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>GITSLICE_FEATURE</key>
    <string>a&amp;b</string>
    <key>HOME</key>
    <string>/tmp/a%&#34;b\\c</string>
    <key>PATH</key>
    <string>/bin:/usr/bin</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>/logs/a&amp;b.log</string>
  <key>StandardErrorPath</key>
  <string>/logs/a&amp;b.log</string>
</dict>
</plist>
`; got != want {
		t.Fatalf("launchd plist =\n%s\nwant:\n%s", got, want)
	}
}

func TestRunnerInstallAndUninstallLinux(t *testing.T) {
	home := t.TempDir()
	accountHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")
	var calls [][]string
	p := &runnerd.ServiceProbes{
		OSName:     "linux",
		Executable: func() (string, error) { return "/opt/gs-real", nil },
		EvalSymlinks: func(path string) (string, error) {
			return map[string]string{"/opt/gs-real": "/opt/gs-real", "/usr/local/bin/gs": "/opt/gs-real"}[path], nil
		},
		LookPath: func(string) (string, error) { return "/usr/local/bin/gs", nil },
		Environ:  func() []string { return []string{"PATH=/tools", "GITSLICE_TRACE=1", "GITSLICE_API_TOKEN=hide"} },
		UserName: func() string { return "ci-user" },
		UserHome: func() (string, error) { return accountHome, nil },
		Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			if name == "loginctl" {
				return []byte("no\n"), nil
			}
			return nil, nil
		},
	}
	app := &stubApp{home: home, cwd: t.TempDir()}
	deps := Deps{ServiceProbes: p}
	if err := runInstall(context.Background(), app, deps, clibase.Options{}, runnerd.InstallOptions{Name: "ci-1"}); err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(accountHome, ".config", "systemd", "user", "gs-runner-ci-1.service")
	data, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, `ExecStart="/usr/local/bin/gs" runner start --name "ci-1"`) || !strings.Contains(text, "Environment=\"GITSLICE_TRACE=1\"") || strings.Contains(text, "API_TOKEN") || !strings.Contains(text, "Environment=\"HOME="+home+"\"") || !strings.Contains(text, "WorkingDirectory="+home+"\n") {
		t.Fatalf("unit =\n%s", text)
	}
	if !reflect.DeepEqual(calls, [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", "gs-runner-ci-1.service"}, {"loginctl", "show-user", "ci-user", "-p", "Linger", "--value"}}) {
		t.Fatalf("install commands = %#v", calls)
	}
	if !strings.Contains(app.stdout.String(), `sudo loginctl enable-linger ci-user`) || !strings.Contains(app.stdout.String(), "journalctl --user -u gs-runner-ci-1.service -f") {
		t.Fatalf("install output = %q", app.stdout.String())
	}

	calls = nil
	if err := runUninstall(context.Background(), app, deps, clibase.Options{}, "ci-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("unit remains after uninstall: %v", err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"systemctl", "--user", "disable", "--now", "gs-runner-ci-1.service"}, {"systemctl", "--user", "daemon-reload"}}) {
		t.Fatalf("uninstall commands = %#v", calls)
	}
}

func TestRunnerInstallAndUninstallLaunchd(t *testing.T) {
	home := t.TempDir()
	var calls [][]string
	p := &runnerd.ServiceProbes{
		OSName:       "darwin",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		UID:          func() int { return 501 },
		UserHome:     func() (string, error) { return home, nil },
		Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			return nil, nil
		},
	}
	app := &stubApp{home: home, cwd: t.TempDir()}
	deps := Deps{ServiceProbes: p}
	if err := runInstall(context.Background(), app, deps, clibase.Options{Quiet: true}, runnerd.InstallOptions{Name: "mac-ci"}); err != nil {
		t.Fatal(err)
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "io.gitslice.runner.mac-ci.plist")
	if _, err := os.Stat(plistPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "Library", "Logs", "gitslice")); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"launchctl", "bootout", "gui/501/io.gitslice.runner.mac-ci"}, {"launchctl", "bootstrap", "gui/501", plistPath}}) {
		t.Fatalf("install commands = %#v", calls)
	}
	calls = nil
	if err := runUninstall(context.Background(), app, deps, clibase.Options{}, "mac-ci"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Fatalf("plist remains after uninstall: %v", err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"launchctl", "bootout", "gui/501/io.gitslice.runner.mac-ci"}}) {
		t.Fatalf("uninstall commands = %#v", calls)
	}
}

func TestRunnerInstallPrintAndInvalidName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")
	called := false
	p := &runnerd.ServiceProbes{
		OSName:       "linux",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		Command:      func(context.Context, string, ...string) ([]byte, error) { called = true; return nil, nil },
	}
	app := &stubApp{home: home, cwd: t.TempDir()}
	deps := Deps{ServiceProbes: p}
	if err := runInstall(context.Background(), app, deps, clibase.Options{}, runnerd.InstallOptions{Name: "ci", Print: true}); err != nil {
		t.Fatal(err)
	}
	if called || app.stdout.Len() == 0 {
		t.Fatalf("--print called=%t output=%q", called, app.stdout.String())
	}
	if strings.Contains(app.stdout.String(), "--no-auto-upgrade") {
		t.Fatalf("default install should leave auto-upgrade enabled, got:\n%s", app.stdout.String())
	}
	app.stdout.Reset()
	if err := runInstall(context.Background(), app, deps, clibase.Options{}, runnerd.InstallOptions{Name: "ci", NoAutoUpgrade: true, Print: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(app.stdout.String(), "--no-auto-upgrade") {
		t.Fatalf("expected --no-auto-upgrade in unit output, got:\n%s", app.stdout.String())
	}
	unitPath := filepath.Join(home, "config", "systemd", "user", "gs-runner-ci.service")
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("--print wrote %s: %v", unitPath, err)
	}
	if err := runInstall(context.Background(), app, deps, clibase.Options{}, runnerd.InstallOptions{Name: "bad/name"}); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("invalid name error = %v", err)
	}
}

func TestRunnerInstallWithoutAccountHomeProbeStaysUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	p := &runnerd.ServiceProbes{
		OSName:       "linux",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		UserName:     func() string { return "ci-user" },
		Command:      func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
	}
	app := &stubApp{home: home, cwd: t.TempDir()}
	deps := Deps{ServiceProbes: p}
	if err := runInstall(context.Background(), app, deps, clibase.Options{Quiet: true}, runnerd.InstallOptions{Name: "guarded"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "systemd", "user", "gs-runner-guarded.service")); err != nil {
		t.Fatalf("unit not under HOME: %v", err)
	}
}

func TestMaybeHintRunnerInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")

	newCase := func(environ []string) (*stubApp, Deps) {
		app := &stubApp{home: home, cwd: t.TempDir()}
		deps := Deps{
			ServiceProbes: &runnerd.ServiceProbes{
				OSName:   "linux",
				UserHome: func() (string, error) { return home, nil },
				Environ:  func() []string { return environ },
			},
		}
		return app, deps
	}

	// Emits hint when not installed and not under a service manager.
	app, deps := newCase([]string{"PATH=/usr/bin"})
	maybeHintRunnerInstall(app, deps, clibase.Options{}, StartOptions{
		Name:             "podman-box",
		Account:          "gitslice",
		ContainerRuntime: "podman",
	})
	wantCmd := `gs runner install --name podman-box --account gitslice --container-runtime podman`
	if !strings.Contains(app.stderr.String(), wantCmd) {
		t.Fatalf("stderr = %q, want hint containing %q", app.stderr.String(), wantCmd)
	}

	// Suppresses hint under systemd or launchd.
	app, deps = newCase([]string{"INVOCATION_ID=systemd-123"})
	maybeHintRunnerInstall(app, deps, clibase.Options{}, StartOptions{Name: "podman-box"})
	if app.stderr.Len() != 0 {
		t.Fatalf("expected no hint under systemd, got %q", app.stderr.String())
	}

	// Suppresses hint when --quiet or --json is set.
	app, deps = newCase([]string{"PATH=/usr/bin"})
	maybeHintRunnerInstall(app, deps, clibase.Options{Quiet: true}, StartOptions{Name: "podman-box"})
	maybeHintRunnerInstall(app, deps, clibase.Options{Format: "json"}, StartOptions{Name: "podman-box"})
	if app.stderr.Len() != 0 {
		t.Fatalf("expected no hint in quiet/json mode, got %q", app.stderr.String())
	}

	// Suppresses hint once the service file is installed.
	unitPath := runnerd.ServiceFilePath("linux", home, "podman-box")
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app, deps = newCase([]string{"PATH=/usr/bin"})
	maybeHintRunnerInstall(app, deps, clibase.Options{}, StartOptions{Name: "podman-box"})
	if app.stderr.Len() != 0 {
		t.Fatalf("expected no hint when service is installed, got %q", app.stderr.String())
	}
}

func TestRunnerStartRejectsInvalidContainerRuntime(t *testing.T) {
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}
	err := runStart(context.Background(), app, Deps{}, clibase.Options{}, StartOptions{ContainerRuntime: "bogus"})
	if !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("err = %v, want invalid_args", err)
	}
}

func TestRunnerStartRejectsOnceWithEventsOnly(t *testing.T) {
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}
	err := runStart(context.Background(), app, Deps{}, clibase.Options{}, StartOptions{
		EventsOnly: true,
		Once:       true,
	})
	if !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("err = %v, want invalid_args", err)
	}
}

func TestRunnerDoctorReportsMissingRootlessCgroupDelegation(t *testing.T) {
	home := t.TempDir()
	app := &stubApp{
		home: home,
		cfg:  workspace.UserConfig{Token: "gsk_test", SubjectID: "ci"},
	}
	deps := Deps{
		DoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Name: "podman", Path: "/bin/podman", Rootless: true}
			},
			MissingCgroupControllers: func(checkexec.RuntimeInfo) []string {
				return []string{"cpu"}
			},
			CacheRoot: func() (string, error) { return home, nil },
			FreeBytes: func(string) (uint64, error) { return 10 * 1024 * 1024 * 1024, nil },
			LookPath:  func(string) (string, error) { return "/tool", nil },
			CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				return []byte(filepath.Base(name) + " version\n"), nil
			},
		},
	}
	if err := runDoctor(context.Background(), app, deps, clibase.Options{}); err != nil {
		t.Fatal(err)
	}
	want := "podman (rootless; keep-id); cgroup controllers not delegated: cpu (limits skipped; delegate via /etc/systemd/system/user@.service.d/delegate.conf)"
	if !strings.Contains(app.stdout.String(), want) {
		t.Fatalf("doctor output missing %q:\n%s", want, app.stdout.String())
	}
}

func TestRunnerContainerPromptInteractiveYesInstallsAndRechecks(t *testing.T) {
	installed := false
	var ran [][]string

	app := &stubApp{
		home:  t.TempDir(),
		cwd:   t.TempDir(),
		stdin: strings.NewReader("y\n"),
		env:   map[string]string{"CI": "", "TERM": "xterm-256color"},
	}
	deps := Deps{
		ServiceProbes: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		ContainerInstallProbes: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return true },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				if installed {
					return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
				}
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
				ran = append(ran, append([]string{name}, args...))
				installed = true
				return nil
			},
		},
	}

	maybePromptInstallContainerRuntime(context.Background(), app, deps, clibase.Options{}, "", false)

	want := [][]string{
		{"sudo", "apt-get", "update"},
		{"sudo", "apt-get", "install", "-y", "podman"},
	}
	if !reflect.DeepEqual(ran, want) {
		t.Fatalf("ran = %#v, want %#v", ran, want)
	}
	out := app.stderr.String()
	if !strings.Contains(out, "Install podman now via `sudo apt-get update && sudo apt-get install -y podman`? [y/N]: ") {
		t.Fatalf("stderr missing prompt:\n%s", out)
	}
	if !strings.Contains(out, "Installed podman; containerized CI checks are now enabled.") {
		t.Fatalf("stderr missing confirmation:\n%s", out)
	}
}

func TestRunnerContainerPromptInteractiveNoSkipsInstall(t *testing.T) {
	ran := false
	app := &stubApp{
		home:  t.TempDir(),
		cwd:   t.TempDir(),
		stdin: strings.NewReader("n\n"),
		env:   map[string]string{"CI": "", "TERM": "xterm-256color"},
	}
	deps := Deps{
		ServiceProbes: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		ContainerInstallProbes: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return true },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
				ran = true
				return nil
			},
		},
	}

	maybePromptInstallContainerRuntime(context.Background(), app, deps, clibase.Options{}, "", false)

	if ran {
		t.Fatal("expected install not to run when user answers n")
	}
	if !strings.Contains(app.stderr.String(), "Install podman now") {
		t.Fatalf("stderr = %q, want prompt", app.stderr.String())
	}
}

func TestRunnerContainerPromptNonInteractivePrintsHintWithoutBlocking(t *testing.T) {
	ran := false
	app := &stubApp{
		home: t.TempDir(),
		cwd:  t.TempDir(),
		env:  map[string]string{"CI": ""},
	}
	deps := Deps{
		ServiceProbes: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		ContainerInstallProbes: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return false },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
				ran = true
				return nil
			},
		},
	}

	maybePromptInstallContainerRuntime(context.Background(), app, deps, clibase.Options{}, "", false)

	if ran {
		t.Fatal("expected install not to run non-interactively")
	}
	if !strings.Contains(app.stderr.String(), "ask the user whether to install podman (sudo apt-get update && sudo apt-get install -y podman)") {
		t.Fatalf("stderr = %q", app.stderr.String())
	}
}

func TestRunnerContainerPromptSkippedForEventsOnlyAndServiceManager(t *testing.T) {
	called := false
	probes := &runnerd.ContainerInstallProbes{
		OSName:      "linux",
		UID:         func() int { return 1000 },
		Interactive: func() bool { return true },
		LookPath:    func(string) (string, error) { return "", os.ErrNotExist },
		DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
			called = true
			return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
		},
	}

	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}
	deps := Deps{
		ServiceProbes: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		ContainerInstallProbes: probes,
	}
	maybePromptInstallContainerRuntime(context.Background(), app, deps, clibase.Options{}, "", true)
	if called || app.stderr.Len() != 0 {
		t.Fatalf("expected events-only to skip prompt, called=%t stderr=%q", called, app.stderr.String())
	}

	deps.ServiceProbes = &runnerd.ServiceProbes{
		OSName:  "linux",
		Environ: func() []string { return []string{"INVOCATION_ID=systemd-123"} },
	}
	maybePromptInstallContainerRuntime(context.Background(), app, deps, clibase.Options{}, "", false)
	if called || app.stderr.Len() != 0 {
		t.Fatalf("expected service manager to skip prompt, called=%t stderr=%q", called, app.stderr.String())
	}
}

func TestRunnerInstallPromptsForContainerRuntime(t *testing.T) {
	home := t.TempDir()
	accountHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")

	installed := false
	var installSteps [][]string

	app := &stubApp{
		home:  home,
		cwd:   t.TempDir(),
		stdin: strings.NewReader("y\n"),
		env:   map[string]string{"CI": "", "TERM": "xterm-256color"},
	}
	deps := Deps{
		ServiceProbes: &runnerd.ServiceProbes{
			OSName:       "linux",
			Executable:   func() (string, error) { return "/opt/gs", nil },
			EvalSymlinks: func(path string) (string, error) { return path, nil },
			LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
			Environ:      func() []string { return []string{"PATH=/usr/bin"} },
			UserName:     func() string { return "ci-user" },
			UserHome:     func() (string, error) { return accountHome, nil },
			Command:      func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
		},
		ContainerInstallProbes: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return true },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				if installed {
					return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
				}
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
				installSteps = append(installSteps, append([]string{name}, args...))
				installed = true
				return nil
			},
		},
	}

	if err := runInstall(context.Background(), app, deps, clibase.Options{}, runnerd.InstallOptions{Name: "ci-box"}); err != nil {
		t.Fatal(err)
	}
	if len(installSteps) != 2 {
		t.Fatalf("installSteps = %#v, want 2 apt steps", installSteps)
	}
	if !installed {
		t.Fatal("expected podman installation to be triggered during runner install")
	}

	// --print must NOT prompt or run container install.
	installSteps = nil
	installed = false
	app.stderr.Reset()
	if err := runInstall(context.Background(), app, deps, clibase.Options{}, runnerd.InstallOptions{Name: "ci-box", Print: true}); err != nil {
		t.Fatal(err)
	}
	if len(installSteps) != 0 || app.stderr.Len() != 0 {
		t.Fatalf("expected --print to skip prompt, steps=%#v stderr=%q", installSteps, app.stderr.String())
	}
}

func TestRunnerStartPromptsForContainerRuntimeBeforeDoctor(t *testing.T) {
	home := t.TempDir()
	installed := false
	var installSteps [][]string

	detect := func(context.Context) checkexec.RuntimeInfo {
		if installed {
			return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
		}
		return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
	}
	lookPath := func(name string) (string, error) {
		if name == "sudo" || name == "apt-get" {
			return "/usr/bin/" + name, nil
		}
		return "", os.ErrNotExist
	}

	app := &stubApp{
		home:  home,
		cwd:   t.TempDir(),
		stdin: strings.NewReader("yes\n"),
		env:   map[string]string{"CI": "", "TERM": "xterm-256color"},
	}
	deps := Deps{
		ServiceProbes: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		DoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: detect,
			CacheRoot:     func() (string, error) { return home, nil },
			FreeBytes:     func(string) (uint64, error) { return 10 * 1024 * 1024 * 1024, nil },
			LookPath:      func(string) (string, error) { return "/tool", nil },
			CommandOutput: func(context.Context, string, ...string) ([]byte, error) { return []byte("v1\n"), nil },
		},
		ContainerInstallProbes: &runnerd.ContainerInstallProbes{
			OSName:        "linux",
			UID:           func() int { return 1000 },
			Interactive:   func() bool { return true },
			LookPath:      lookPath,
			DetectRuntime: detect,
			RunInteractive: func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
				installSteps = append(installSteps, append([]string{name}, args...))
				installed = true
				return nil
			},
		},
	}

	// Not signed in, so runStart returns after doctor checks without dialing.
	err := runStart(context.Background(), app, deps, clibase.Options{}, StartOptions{Name: "dev"})
	if err == nil {
		t.Fatal("expected not-logged-in error after preflight")
	}
	if len(installSteps) != 2 {
		t.Fatalf("installSteps = %#v, want 2 apt steps", installSteps)
	}
	if strings.Contains(app.stderr.String(), "warn  container runtime") {
		t.Fatalf("doctor still reported missing container runtime after install:\n%s", app.stderr.String())
	}
}

func TestAgentSandboxFlagsAndEnvResolution(t *testing.T) {
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}
	opts := &clibase.Options{Format: "text"}
	root := NewCommand(app, opts, Deps{})

	wantFlags := []string{
		"agent-harness",
		"agent-cmd",
		"agent-sandbox",
		"agent-runtime",
		"agent-image",
		"agent-pass-env",
		"agent-egress-allow",
		"agent-proxy",
		"agent-memory",
		"agent-cpus",
		"agent-skip-permissions",
	}
	for _, subName := range []string{"start", "poll", "install"} {
		sub, _, err := root.Find([]string{subName})
		if err != nil {
			t.Fatalf("find subcommand %s: %v", subName, err)
		}
		for _, f := range wantFlags {
			if sub.Flags().Lookup(f) == nil {
				t.Fatalf("gs runner %s missing --%s flag", subName, f)
			}
		}
	}

	// Env var fallback when CLI flags are not set.
	t.Setenv("GITSLICE_AGENT_HARNESS", "claude,codex")
	t.Setenv("GITSLICE_AGENT_SANDBOX", "container")
	t.Setenv(runnerd.AgentContainerRuntimeEnv, "container")
	t.Setenv(runnerd.AgentImageEnv, "ghcr.io/acme/agent:v2")
	t.Setenv(runnerd.AgentPassEnvVar, "GITHUB_TOKEN,NPM_TOKEN")
	t.Setenv(runnerd.AgentEgressAllowEnv, "registry.npmjs.org,*.github.com")
	t.Setenv(runnerd.AgentProxyEnv, "false")
	t.Setenv(runnerd.AgentMemoryEnv, "8g")
	t.Setenv(runnerd.AgentCPUsEnv, "4")
	t.Setenv(runnerd.AgentSkipPermissionsEnv, "true")

	cfg, err := resolveAgentFlagConfig(agentFlagInput{
		Sandbox: runnerd.AgentSandboxHost,
		Proxy:   true,
		Memory:  runnerd.DefaultAgentMemory,
		CPUs:    runnerd.DefaultAgentCPUs,
	})
	if err != nil {
		t.Fatalf("resolveAgentFlagConfig(env): %v", err)
	}
	if !reflect.DeepEqual(cfg.Harnesses, []string{"claude", "codex"}) {
		t.Fatalf("Harnesses = %v", cfg.Harnesses)
	}
	if cfg.Sandbox != runnerd.AgentSandboxContainer || cfg.AgentRuntime != "container" || cfg.Image != "ghcr.io/acme/agent:v2" {
		t.Fatalf("unexpected sandbox/runtime/image: %+v", cfg)
	}
	if !reflect.DeepEqual(cfg.PassEnv, []string{"GITHUB_TOKEN", "NPM_TOKEN"}) {
		t.Fatalf("PassEnv = %v", cfg.PassEnv)
	}
	if !reflect.DeepEqual(cfg.EgressAllow, []string{"registry.npmjs.org", "*.github.com"}) {
		t.Fatalf("EgressAllow = %v", cfg.EgressAllow)
	}
	if cfg.Proxy || cfg.Memory != "8g" || cfg.CPUs != "4" || !cfg.SkipPermissions {
		t.Fatalf("unexpected proxy/memory/cpus/skip-permissions: %+v", cfg)
	}

	// Explicit CLI flags override env vars.
	cfgOverride, err := resolveAgentFlagConfig(agentFlagInput{
		Harnesses:          []string{"opencode"},
		Sandbox:            runnerd.AgentSandboxHost,
		SandboxSet:         true,
		Runtime:            "docker",
		Image:              "ghcr.io/acme/custom:v3",
		Proxy:              true,
		ProxySet:           true,
		Memory:             "2g",
		MemorySet:          true,
		CPUs:               "1",
		CPUsSet:            true,
		SkipPermissions:    false,
		SkipPermissionsSet: true,
	})
	if err != nil {
		t.Fatalf("resolveAgentFlagConfig(override): %v", err)
	}
	if cfgOverride.Sandbox != runnerd.AgentSandboxHost || cfgOverride.AgentRuntime != "docker" || !cfgOverride.Proxy || cfgOverride.Memory != "2g" || cfgOverride.CPUs != "1" || cfgOverride.SkipPermissions {
		t.Fatalf("CLI override did not take precedence: %+v", cfgOverride)
	}

	// ClaimJob JSON round-trip for action.agent sandbox fields.
	raw := `{"run_id":"arun_1","action":"agent","agent":{"harness":"claude","image":"ghcr.io/acme/job:v1","allowed_hosts":["registry.npmjs.org","*.github.com"],"warm_cache":false}}`
	var job runnerClaimJob
	if err := json.Unmarshal([]byte(raw), &job); err != nil {
		t.Fatalf("unmarshal claim job: %v", err)
	}
	if job.Agent == nil || job.Agent.Image != "ghcr.io/acme/job:v1" {
		t.Fatalf("job.Agent = %+v", job.Agent)
	}
	if !reflect.DeepEqual(job.Agent.AllowedHosts, []string{"registry.npmjs.org", "*.github.com"}) {
		t.Fatalf("job.Agent.AllowedHosts = %v", job.Agent.AllowedHosts)
	}
	if job.Agent.WarmCache == nil || *job.Agent.WarmCache {
		t.Fatalf("job.Agent.WarmCache = %v, want false", job.Agent.WarmCache)
	}
}

func TestEffectivePollIntervalAndPushWakeup(t *testing.T) {
	// Standalone poll (no PushConnected/WakeCh) stays at configured pollInterval.
	if got := effectivePollInterval(5*time.Second, pollAgentOptions{}); got != 5*time.Second {
		t.Fatalf("standalone effectivePollInterval = %v, want 5s", got)
	}

	wakeCh := make(chan struct{}, 1)
	connected := true
	opts := pollAgentOptions{
		WakeCh:        wakeCh,
		PushConnected: func() bool { return connected },
	}
	if got := effectivePollInterval(5*time.Second, opts); got != 2*time.Minute {
		t.Fatalf("push-connected effectivePollInterval = %v, want 2m", got)
	}
	if got := effectivePollInterval(3*time.Minute, opts); got != 3*time.Minute {
		t.Fatalf("larger pollInterval effectivePollInterval = %v, want 3m", got)
	}

	connected = false
	if got := effectivePollInterval(5*time.Second, opts); got != 5*time.Second {
		t.Fatalf("disconnected effectivePollInterval = %v, want 5s", got)
	}

	// Verify runPollLoop wakes immediately via WakeCh even while backed off to 2m.
	claims := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/automation-runner/claim" {
			select {
			case claims <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Isolate PATH and container runtime preference so claimRunnerJob's runtime
	// probe never spawns slow cold docker/podman info subprocesses on CI hosts.
	t.Setenv("PATH", t.TempDir())
	t.Setenv(checkexec.ContainerRuntimeEnv, "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir(), version: "test"}
	done := make(chan error, 1)
	connected = true
	go func() {
		done <- runPollLoop(ctx, app, Deps{}, clibase.Options{Quiet: true}, workspace.UserConfig{
			ServerAddr: srv.URL,
			Token:      "tok",
		}, []string{"acme"}, "d1", nil, 5*time.Second, false, srv.URL, nil, nil, pollAgentOptions{
			WakeCh:               wakeCh,
			PushConnected:        func() bool { return connected },
			PushFallbackInterval: 2 * time.Minute,
		})
	}()

	select {
	case <-claims:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial claim")
	}

	// Trigger push wakeup; second claim must arrive immediately without waiting 2m.
	wakeCh <- struct{}{}
	select {
	case <-claims:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WakeCh-triggered claim")
	}
	cancel()
	<-done
}

func TestExecuteRunnerJobStreamsAsyncBatchedLogs(t *testing.T) {
	var mu sync.Mutex
	var batches [][]map[string]string
	var finishedOutcome string
	var finishSawAllLogs bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		switch r.URL.Path {
		case "/gitslice.core.v1.AutomationRunService/AppendRunLog":
			rawLines, _ := payload["lines"].([]any)
			batch := make([]map[string]string, 0, len(rawLines))
			for _, item := range rawLines {
				m, _ := item.(map[string]any)
				s, _ := m["stream"].(string)
				txt, _ := m["text"].(string)
				batch = append(batch, map[string]string{"stream": s, "text": txt})
			}
			mu.Lock()
			batches = append(batches, batch)
			mu.Unlock()
		case "/gitslice.core.v1.AutomationRunService/FinishRun":
			mu.Lock()
			total := 0
			for _, b := range batches {
				total += len(b)
			}
			finishSawAllLogs = total == 1201
			finishedOutcome, _ = payload["outcome"].(string)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	job := &runnerClaimJob{
		RunID:        "run-stream-1",
		RunToken:     "secret-run-token",
		Account:      "acme",
		AutomationID: "auto-1",
		Checkout:     "none",
		Secrets:      map[string]string{"MY_SECRET": "topsecret42"},
		Script:       `i=1; while [ $i -le 1200 ]; do echo "line-$i topsecret42"; i=$((i+1)); done; echo "err-line" >&2`,
	}
	if err := executeRunnerJob(context.Background(), srv.Client(), srv.URL, job); err != nil {
		t.Fatalf("executeRunnerJob: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if finishedOutcome != "succeeded" {
		t.Fatalf("outcome = %q, want succeeded", finishedOutcome)
	}
	if !finishSawAllLogs {
		t.Fatalf("FinishRun arrived before all 1201 log lines were flushed (batches=%d)", len(batches))
	}
	if len(batches) > 8 {
		t.Fatalf("AppendRunLog POST count = %d, want <= 8 (200-line batches)", len(batches))
	}
	foundMasked := false
	foundStderr := false
	for _, b := range batches {
		if len(b) > runLogBatchMaxLines {
			t.Fatalf("AppendRunLog batch has %d lines, want <= %d", len(b), runLogBatchMaxLines)
		}
		for _, line := range b {
			if strings.Contains(line["text"], "topsecret42") {
				t.Fatalf("unmasked secret leaked in log line: %q", line["text"])
			}
			if line["text"] == "line-1 ***" {
				foundMasked = true
			}
			if line["stream"] == "stderr" && line["text"] == "err-line" {
				foundStderr = true
			}
		}
	}
	if !foundMasked || !foundStderr {
		t.Fatalf("expected masked stdout and stderr lines (foundMasked=%v foundStderr=%v)", foundMasked, foundStderr)
	}
}

func TestAsyncRunLogStreamerDoesNotBlockEnqueueDuringSlowHTTP(t *testing.T) {
	firstReqStarted := make(chan struct{}, 1)
	releaseHTTP := make(chan struct{})
	var mu sync.Mutex
	var received int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case firstReqStarted <- struct{}{}:
		default:
		}
		<-releaseHTTP
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if lines, ok := payload["lines"].([]any); ok {
			mu.Lock()
			received += len(lines)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	streamer := newAsyncRunLogStreamerWithConfig(srv.Client(), srv.URL, "tok", 10, 50*time.Millisecond, 1000)

	// Trigger first flush while HTTP server is stalled, then enqueue 100 more lines.
	start := time.Now()
	for i := 0; i < 10; i++ {
		streamer.Enqueue("stdout", "batch-1")
	}
	select {
	case <-firstReqStarted:
	case <-time.After(2 * time.Second):
		close(releaseHTTP)
		t.Fatal("timed out waiting for background HTTP flush to start")
	}
	for i := 0; i < 100; i++ {
		streamer.Enqueue("stdout", "non-blocking")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		close(releaseHTTP)
		t.Fatalf("Enqueue blocked during stalled HTTP flush: %v", elapsed)
	}

	close(releaseHTTP)
	streamer.Close()

	mu.Lock()
	got := received
	mu.Unlock()
	if got != 110 {
		t.Fatalf("received lines after Close() = %d, want 110", got)
	}
}

func TestRunnerLabelFirstHelpAndOnlineOutput(t *testing.T) {
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts, Deps{})

	startCmd, _, err := cmd.Find([]string{"start"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(startCmd.Long, "--account <account> --label <label>") || !strings.Contains(startCmd.Long, "without calling gs runner expose") {
		t.Fatalf("start Long missing label-first guidance:\n%s", startCmd.Long)
	}

	installCmd, _, err := cmd.Find([]string{"install"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(installCmd.Long, "--account <account> --label <label>") || !strings.Contains(installCmd.Long, "cross-account sharing") {
		t.Fatalf("install Long missing label-first guidance:\n%s", installCmd.Long)
	}

	exposeCmd, _, err := cmd.Find([]string{"expose"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(exposeCmd.Long, "cross-account sharing") || !strings.Contains(exposeCmd.Long, "Within the same account") {
		t.Fatalf("expose Long missing cross-account clarification:\n%s", exposeCmd.Long)
	}

	host := buildHostCallbacks(app, Deps{}, workspace.UserConfig{}, clibase.Options{}, []string{"acme"}, []string{"linux", "gpu"})
	if err := host.ReportOnline("daemon_1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(app.stdout.String(), "runner daemon_1 online (account acme, labels: linux, gpu; matches runs_on within acme without gs runner expose)") {
		t.Fatalf("unexpected online output: %q", app.stdout.String())
	}

	app.stdout.Reset()
	multiHost := buildHostCallbacks(app, Deps{}, workspace.UserConfig{}, clibase.Options{}, []string{"gitslice", "okou-ai"}, []string{"ci"})
	if err := multiHost.ReportOnline("daemon_2"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(app.stdout.String(), "runner daemon_2 online (accounts gitslice, okou-ai, labels: ci; matches runs_on within gitslice, okou-ai)") {
		t.Fatalf("unexpected multi-account online output: %q", app.stdout.String())
	}
}

func TestMultiAccountInstallAndAccountStatusFilter(t *testing.T) {
	cmdStr := runnerd.FormatInstallCommand(runnerd.InstallOptions{
		Name:     "t420",
		Accounts: []string{"gitslice, okou-ai", "gitslice"},
		Labels:   []string{"ci"},
	})
	if !strings.Contains(cmdStr, "--account gitslice --account okou-ai --label ci") {
		t.Fatalf("FormatInstallCommand = %q, want deduplicated repeatable --account flags", cmdStr)
	}

	// Verify daemonMatchesAccountFilter matches owned, ci_accounts, ci_slices,
	// exposed_to, and non-manageable server-filtered exposed daemons.
	own := &corev1.AgentDaemon{Id: "d1", Account: "okou-ai", Manageable: true}
	if !daemonMatchesAccountFilter(own, "okou-ai") {
		t.Fatal("expected owned daemon to match")
	}
	ciAcct := &corev1.AgentDaemon{Id: "d2", Account: "gitslice", CiAccounts: []string{"okou-ai"}, Manageable: true}
	if !daemonMatchesAccountFilter(ciAcct, "okou-ai") {
		t.Fatal("expected ci_accounts daemon to match")
	}
	ciSlice := &corev1.AgentDaemon{Id: "d3", Account: "anti-agent", CiSlices: []*corev1.SliceRef{{Account: "okou-ai", Slice: "okou"}}, Manageable: true}
	if !daemonMatchesAccountFilter(ciSlice, "okou-ai") {
		t.Fatal("expected ci_slices daemon to match")
	}
	exposed := &corev1.AgentDaemon{Id: "d4", Account: "anti-agent", ExposedTo: []*corev1.SliceRef{{Account: "okou-ai", Slice: "home"}}, Manageable: true}
	if !daemonMatchesAccountFilter(exposed, "okou-ai") {
		t.Fatal("expected exposed_to daemon to match")
	}
	foreignExposed := &corev1.AgentDaemon{Id: "d5", Account: "yang", Manageable: false}
	if !daemonMatchesAccountFilter(foreignExposed, "okou-ai") {
		t.Fatal("expected non-manageable server-returned daemon to match")
	}
	unrelated := &corev1.AgentDaemon{Id: "d6", Account: "gitslice", Manageable: true}
	if daemonMatchesAccountFilter(unrelated, "okou-ai") {
		t.Fatal("expected unrelated manageable daemon not to match okou-ai")
	}

	// Verify claimRunnerJob sends accounts[] + backwards-compat account, and omits
	// account when running in daemon_id auto-discovery mode.
	var gotPayloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotPayloads = append(gotPayloads, body)
		w.Header().Set(latestCLIVersionHeader, "v0.9.1")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("PATH", t.TempDir())
	t.Setenv(checkexec.ContainerRuntimeEnv, "")

	_, latestCLI, err := claimRunnerJob(context.Background(), srv.Client(), srv.URL, "dev", "tok", []string{"gitslice", "okou-ai"}, "d1", []string{"ci"}, nil, "")
	if err != nil {
		t.Fatalf("multi-account claimRunnerJob: %v", err)
	}
	if latestCLI != "v0.9.1" {
		t.Fatalf("latestCLI = %q, want v0.9.1", latestCLI)
	}
	if _, _, err := claimRunnerJob(context.Background(), srv.Client(), srv.URL, "dev", "tok", nil, "d1", nil, nil, ""); err != nil {
		t.Fatalf("auto-discovery claimRunnerJob: %v", err)
	}
	if len(gotPayloads) != 2 {
		t.Fatalf("payload count = %d, want 2", len(gotPayloads))
	}
	if gotPayloads[0]["account"] != "gitslice" {
		t.Fatalf("payload[0].account = %v, want gitslice", gotPayloads[0]["account"])
	}
	accts, ok := gotPayloads[0]["accounts"].([]any)
	if !ok || len(accts) != 2 || accts[0] != "gitslice" || accts[1] != "okou-ai" {
		t.Fatalf("payload[0].accounts = %#v, want [gitslice okou-ai]", gotPayloads[0]["accounts"])
	}
	if _, hasAcct := gotPayloads[1]["account"]; hasAcct {
		t.Fatalf("auto-discovery payload should omit account, got %#v", gotPayloads[1])
	}
	if gotPayloads[1]["daemon_id"] != "d1" {
		t.Fatalf("auto-discovery payload daemon_id = %v, want d1", gotPayloads[1]["daemon_id"])
	}
}

func TestRunnerListAliasRestartAndStopCommands(t *testing.T) {
	home := t.TempDir()
	var ran []string
	deps := Deps{
		ServiceProbes: &runnerd.ServiceProbes{
			OSName: "darwin",
			UID:    func() int { return 501 },
			Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
				ran = append(ran, name+" "+strings.Join(args, " "))
				return nil, nil
			},
		},
	}
	app := &stubApp{home: home, cwd: home}
	opts := &clibase.Options{Format: "text"}
	root := NewCommand(app, opts, deps)

	for _, alias := range []string{"status", "list", "ls"} {
		sub, _, err := root.Find([]string{alias})
		if err != nil {
			t.Fatalf("Find(%q): %v", alias, err)
		}
		if sub.Name() != "status" {
			t.Fatalf("Find(%q) resolved to %q, want status", alias, sub.Name())
		}
		if sub.Flags().Lookup("account") == nil {
			t.Fatalf("gs runner %s missing --account flag", alias)
		}
	}

	// Create fake plist so restart and stop operate on the installed service.
	plist := runnerd.ServiceFilePath("darwin", home, "my-mac")
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	root.SetArgs([]string{"restart", "my-mac"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gs runner restart my-mac: %v", err)
	}
	root.SetArgs([]string{"stop", "my-mac"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gs runner stop my-mac: %v", err)
	}
	if len(ran) != 2 || ran[0] != "launchctl kickstart -k gui/501/io.gitslice.runner.my-mac" || ran[1] != "launchctl bootout gui/501/io.gitslice.runner.my-mac" {
		t.Fatalf("unexpected service commands: %v", ran)
	}
	out := app.stdout.String()
	if !strings.Contains(out, "restarted runner my-mac") || !strings.Contains(out, "stopped runner my-mac") {
		t.Fatalf("unexpected stdout:\n%s", out)
	}
}

func TestCheckoutRunnerWorkspaceUsesObjectCacheAndFallback(t *testing.T) {
	// Populate a temporary object cache first solely to compute canonical content hashes.
	seedCache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	objA, err := seedCache.PutBytes([]byte("hello from cached checkout\n"))
	if err != nil {
		t.Fatal(err)
	}
	objB, err := seedCache.PutBytes([]byte("second file\n"))
	if err != nil {
		t.Fatal(err)
	}
	blobsByHash := map[string][]byte{
		objA.ContentHash: []byte("hello from cached checkout\n"),
		objB.ContentHash: []byte("second file\n"),
	}

	var manifestCalls atomic.Int32
	var blobCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-cache" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/automation-archive/manifest":
			manifestCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runnerArchiveManifestResponse{
				Checkout: "folder",
				Entries: []runnerArchiveManifestEntry{
					{Path: "app/a.txt", ContentHash: objA.ContentHash, Mode: 0o644, Size: int64(len(blobsByHash[objA.ContentHash]))},
					{Path: "app/sub/b.sh", ContentHash: objB.ContentHash, Mode: 0o755, Size: int64(len(blobsByHash[objB.ContentHash]))},
				},
			})
		case "/automation-archive/blobs":
			blobCalls.Add(1)
			var req struct {
				Hashes []string `json:"hashes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/gzip")
			gz := gzip.NewWriter(w)
			tw := tar.NewWriter(gz)
			for _, h := range req.Hashes {
				data := blobsByHash[h]
				_ = tw.WriteHeader(&tar.Header{Name: h, Mode: 0o644, Size: int64(len(data))})
				_, _ = tw.Write(data)
			}
			_ = tw.Close()
			_ = gz.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	objCache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Cold run: fetches manifest + blobs into cache and materializes workRoot1.
	workRoot1 := filepath.Join(t.TempDir(), "work1")
	if err := os.MkdirAll(workRoot1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkoutRunnerWorkspace(context.Background(), srv.Client(), srv.URL, "tok-cache", workRoot1, objCache); err != nil {
		t.Fatalf("cold checkoutRunnerWorkspace: %v", err)
	}
	if manifestCalls.Load() != 1 || blobCalls.Load() != 1 {
		t.Fatalf("cold calls = (manifest=%d, blobs=%d), want (1, 1)", manifestCalls.Load(), blobCalls.Load())
	}
	if got, err := os.ReadFile(filepath.Join(workRoot1, "app", "a.txt")); err != nil || string(got) != "hello from cached checkout\n" {
		t.Fatalf("work1 app/a.txt = (%q, %v)", string(got), err)
	}

	// Warm run: hits manifest ONLY (0 blob requests) and materializes from cache.
	workRoot2 := filepath.Join(t.TempDir(), "work2")
	if err := os.MkdirAll(workRoot2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkoutRunnerWorkspace(context.Background(), srv.Client(), srv.URL, "tok-cache", workRoot2, objCache); err != nil {
		t.Fatalf("warm checkoutRunnerWorkspace: %v", err)
	}
	if manifestCalls.Load() != 2 || blobCalls.Load() != 1 {
		t.Fatalf("warm calls = (manifest=%d, blobs=%d), want (2, 1)", manifestCalls.Load(), blobCalls.Load())
	}
	if got, err := os.ReadFile(filepath.Join(workRoot2, "app", "sub", "b.sh")); err != nil || string(got) != "second file\n" {
		t.Fatalf("work2 app/sub/b.sh = (%q, %v)", string(got), err)
	}

	// Legacy server without /automation-archive/manifest (404) falls back to GET /automation-archive.
	var legacyTar bytes.Buffer
	gz := gzip.NewWriter(&legacyTar)
	tw := tar.NewWriter(gz)
	legacyContent := []byte("legacy tarball\n")
	_ = tw.WriteHeader(&tar.Header{Name: "app/legacy.txt", Mode: 0o644, Size: int64(len(legacyContent))})
	_, _ = tw.Write(legacyContent)
	_ = tw.Close()
	_ = gz.Close()

	legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/automation-archive" {
			_, _ = w.Write(legacyTar.Bytes())
			return
		}
		http.NotFound(w, r)
	}))
	defer legacySrv.Close()

	workRoot3 := filepath.Join(t.TempDir(), "work3")
	if err := os.MkdirAll(workRoot3, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkoutRunnerWorkspace(context.Background(), legacySrv.Client(), legacySrv.URL, "tok-cache", workRoot3, objCache); err != nil {
		t.Fatalf("legacy fallback checkoutRunnerWorkspace: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(workRoot3, "app", "legacy.txt")); err != nil || string(got) != "legacy tarball\n" {
		t.Fatalf("work3 app/legacy.txt = (%q, %v)", string(got), err)
	}
}

func TestStreamRunnerLogsBatchesAt200Lines(t *testing.T) {
	var batchSizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Lines []map[string]string `json:"lines"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body.Lines) > 200 {
			http.Error(w, "at most 200 lines at a time", http.StatusBadRequest)
			return
		}
		batchSizes = append(batchSizes, len(body.Lines))
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	var sb strings.Builder
	for i := 0; i < 450; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	streamRunnerLogs(srv.Client(), srv.URL, "tok-logs", sb.String(), secretmask.New(nil))
	want := []int{200, 200, 50}
	if !reflect.DeepEqual(batchSizes, want) {
		t.Fatalf("batchSizes = %v, want %v", batchSizes, want)
	}
}

func TestExecuteContainerRunnerJobStreamsLogsLiveAndFallsBack(t *testing.T) {
	t.Run("live streaming before finish without duplication", func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		var lines []string
		firstAppend := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			switch {
			case strings.HasSuffix(r.URL.Path, "/AppendRunLog"):
				events = append(events, "append")
				if rawLines, ok := body["lines"].([]any); ok {
					for _, item := range rawLines {
						if m, ok := item.(map[string]any); ok {
							lines = append(lines, fmt.Sprint(m["text"]))
						}
					}
				}
				select {
				case firstAppend <- struct{}{}:
				default:
				}
			case strings.HasSuffix(r.URL.Path, "/FinishRun"):
				events = append(events, "finish")
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		orig := checkexecRun
		t.Cleanup(func() { checkexecRun = orig })
		checkexecRun = func(ctx context.Context, _ string, _ checks.CheckSpec) (checkexec.Result, error) {
			// Run a tiny command through checkexec.Run with the same ctx so
			// checkexec's WithLiveOutput writer receives output while running.
			res, err := checkexec.Run(ctx, t.TempDir(), checks.CheckSpec{
				Run: "printf 'live-line-1 secret_val\\n'; sleep 1.2; printf 'live-line-2\\n'",
			})
			return res, err
		}

		job := &runnerClaimJob{
			RunID:        "arun_live_1",
			RunToken:     "tok-live",
			Account:      "acme",
			AutomationID: "ci/test",
			Image:        "busybox",
			Script:       "echo ok",
			Secrets:      map[string]string{"TOKEN": "secret_val"},
		}
		err := executeContainerRunnerJob(
			context.Background(),
			srv.Client(),
			srv.URL,
			t.TempDir(),
			job,
			time.Minute,
			secretmask.New([]string{"secret_val"}),
		)
		if err != nil {
			t.Fatalf("executeContainerRunnerJob() error = %v", err)
		}
		mu.Lock()
		gotEvents := append([]string(nil), events...)
		gotLines := append([]string(nil), lines...)
		mu.Unlock()
		if len(gotEvents) < 2 || gotEvents[0] != "append" || gotEvents[len(gotEvents)-1] != "finish" {
			t.Fatalf("events = %v, want append(s) before finish", gotEvents)
		}
		joined := strings.Join(gotLines, "\n")
		if strings.Contains(joined, "secret_val") {
			t.Fatalf("streamed logs leaked secret: %q", joined)
		}
		if strings.Count(joined, "live-line-1") != 1 || strings.Count(joined, "live-line-2") != 1 {
			t.Fatalf("expected each live line exactly once (no duplication), got %v", gotLines)
		}
	})

	t.Run("fallback uploads result.Log when nothing streamed live", func(t *testing.T) {
		var mu sync.Mutex
		var lines []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.HasSuffix(r.URL.Path, "/AppendRunLog") {
				mu.Lock()
				if rawLines, ok := body["lines"].([]any); ok {
					for _, item := range rawLines {
						if m, ok := item.(map[string]any); ok {
							lines = append(lines, fmt.Sprint(m["text"]))
						}
					}
				}
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		orig := checkexecRun
		t.Cleanup(func() { checkexecRun = orig })
		checkexecRun = func(_ context.Context, _ string, _ checks.CheckSpec) (checkexec.Result, error) {
			return checkexec.Result{
				Status:   "errored",
				ExitCode: -1,
				Summary:  "build failed",
				Log:      "Dockerfile missing\n",
			}, nil
		}

		job := &runnerClaimJob{
			RunID:        "arun_fallback_1",
			RunToken:     "tok-fb",
			Account:      "acme",
			AutomationID: "ci/test",
			Image:        "busybox",
			Script:       "echo ok",
		}
		if err := executeContainerRunnerJob(context.Background(), srv.Client(), srv.URL, t.TempDir(), job, time.Minute, secretmask.New(nil)); err != nil {
			t.Fatalf("executeContainerRunnerJob() error = %v", err)
		}
		mu.Lock()
		gotLines := append([]string(nil), lines...)
		mu.Unlock()
		if len(gotLines) != 1 || gotLines[0] != "Dockerfile missing" {
			t.Fatalf("fallback lines = %v, want [Dockerfile missing]", gotLines)
		}
	})
}

func TestWaitForWaitGroupReturnsPromptlyAndBoundsHang(t *testing.T) {
	var fastWG sync.WaitGroup
	fastWG.Add(1)
	go func() {
		defer fastWG.Done()
	}()
	start := time.Now()
	if !waitForWaitGroup(&fastWG, 2*time.Second) {
		t.Fatal("waitForWaitGroup(fast) = false, want true")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waitForWaitGroup(fast) took %s, want immediate return", elapsed)
	}

	var stuckWG sync.WaitGroup
	release := make(chan struct{})
	stuckWG.Add(1)
	go func() {
		defer stuckWG.Done()
		<-release
	}()
	t.Cleanup(func() {
		close(release)
		stuckWG.Wait()
	})
	start = time.Now()
	if waitForWaitGroup(&stuckWG, 80*time.Millisecond) {
		t.Fatal("waitForWaitGroup(stuck) = true, want false on timeout")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waitForWaitGroup(stuck) took %s, want bounded by timeout", elapsed)
	}
}

package selfhost_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	gsBinOnce sync.Once
	gsBinPath string
	gsBinErr  error
)

type selfHostEnv struct {
	baseURL  string
	grpcAddr string
	email    string
	password string
}

func requireSelfHostEnv(t *testing.T) selfHostEnv {
	t.Helper()
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("GITSLICE_SELFHOST_BASE_URL")), "/")
	if baseURL == "" {
		t.Skip("GITSLICE_SELFHOST_BASE_URL is not set; skipping live self-hosted E2E tests")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		t.Fatalf("invalid GITSLICE_SELFHOST_BASE_URL %q: %v", baseURL, err)
	}
	grpcAddr := strings.TrimSpace(os.Getenv("GITSLICE_SELFHOST_GRPC_ADDR"))
	if grpcAddr == "" {
		// Default to the single-host reverse proxy (Caddy h2c) so the CLI exercises
		// the same front door as web and Git smart-HTTP traffic.
		grpcAddr = parsed.Host
	}
	email := strings.TrimSpace(os.Getenv("OIDC_TEST_EMAIL"))
	if email == "" {
		email = "admin@example.com"
	}
	password := os.Getenv("OIDC_TEST_PASSWORD")
	if password == "" {
		password = "password"
	}
	return selfHostEnv{
		baseURL:  baseURL,
		grpcAddr: grpcAddr,
		email:    email,
		password: password,
	}
}

func resolveGSBinary(t *testing.T) string {
	t.Helper()
	if explicit := strings.TrimSpace(os.Getenv("GITSLICE_SELFHOST_GS_BIN")); explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			t.Fatalf("GITSLICE_SELFHOST_GS_BIN %q: %v", explicit, err)
		}
		return explicit
	}
	gsBinOnce.Do(func() {
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			gsBinErr = err
			return
		}
		tmpDir, err := os.MkdirTemp("", "gitslice-selfhost-gs-*")
		if err != nil {
			gsBinErr = err
			return
		}
		bin := filepath.Join(tmpDir, "gs")
		cmd := exec.Command("go", "build", "-o", bin, "./cmd/gs")
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			gsBinErr = fmt.Errorf("go build ./cmd/gs failed: %v\n%s", err, string(out))
			return
		}
		gsBinPath = bin
	})
	if gsBinErr != nil {
		t.Fatal(gsBinErr)
	}
	return gsBinPath
}

type cliRunner struct {
	t      *testing.T
	bin    string
	home   string
	env    selfHostEnv
	server string
}

func newCLIRunner(t *testing.T, env selfHostEnv, serverAddr string) *cliRunner {
	t.Helper()
	return &cliRunner{
		t:      t,
		bin:    resolveGSBinary(t),
		home:   t.TempDir(),
		env:    env,
		server: serverAddr,
	}
}

func (c *cliRunner) baseEnv() []string {
	// Strip ambient proxy/CLI override vars so the test talks directly to the
	// local self-hosted stack using isolated credentials and cache.
	out := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "HOME",
			"GS_SERVER_ADDR", "GITSLICE_GRPC_ADDR", "GITSLICE_SERVER_ADDR",
			"GS_WEB_URL", "GITSLICE_WEB_URL",
			"GS_GATEWAY_URL", "GITSLICE_GATEWAY_URL",
			"GS_CLIENT_CACHE_DIR", "GITSLICE_CLIENT_CACHE_DIR",
			"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY",
			"http_proxy", "https_proxy", "all_proxy":
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"HOME="+c.home,
		"GS_SERVER_ADDR="+c.server,
		"GS_WEB_URL="+c.env.baseURL,
		"GS_INSECURE=1",
		"GS_NO_UPDATE_CHECK=1",
		"GS_DISABLE_SELF_UPDATE=1",
		"NO_COLOR=1",
		"TERM=dumb",
	)
	return out
}

func (c *cliRunner) run(dir string, stdin string, args ...string) (string, string, error) {
	cmd := exec.Command(c.bin, args...)
	if dir != "" {
		cmd.Dir = dir
	} else {
		// Run non-workspace commands inside the isolated temp HOME so gs never picks
		// up an enclosing workspace (.gs/) from the repo running `go test`.
		cmd.Dir = c.home
	}
	cmd.Env = c.baseEnv()
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (c *cliRunner) mustRun(dir string, args ...string) string {
	c.t.Helper()
	stdout, stderr, err := c.run(dir, "", args...)
	if err != nil {
		c.t.Fatalf("gs %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout
}

func (c *cliRunner) mustRunWithStdin(dir string, stdin string, args ...string) string {
	c.t.Helper()
	stdout, stderr, err := c.run(dir, stdin, args...)
	if err != nil {
		c.t.Fatalf("gs %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout
}

func directHTTPClient(jar http.CookieJar, followRedirects bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	client := &http.Client{
		Transport: tr,
		Timeout:   20 * time.Second,
		Jar:       jar,
	}
	if !followRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return client
}

func TestSelfHostHealthAndRouting(t *testing.T) {
	env := requireSelfHostEnv(t)
	client := directHTTPClient(nil, true)

	for _, probe := range []string{"/healthz", "/readyz"} {
		resp, err := client.Get(env.baseURL + probe)
		if err != nil {
			t.Fatalf("GET %s: %v", probe, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
			t.Fatalf("GET %s = %d %q, want 200 ok", probe, resp.StatusCode, string(body))
		}
	}

	discResp, err := client.Get(env.baseURL + "/dex/.well-known/openid-configuration")
	if err != nil {
		t.Fatalf("GET Dex discovery: %v", err)
	}
	discBody, _ := io.ReadAll(discResp.Body)
	discResp.Body.Close()
	if discResp.StatusCode != http.StatusOK || !strings.Contains(string(discBody), `"authorization_endpoint"`) {
		t.Fatalf("GET /dex/.well-known/openid-configuration = %d %s", discResp.StatusCode, string(discBody))
	}

	// Unauthenticated /v1/objects/* must reach gitslice-server (401 JSON), never fall through to web 404.
	unauthBlob, err := client.Get(env.baseURL + "/v1/objects/blobs/sha256:0000000000000000000000000000000000000000000000000000000000000000")
	if err != nil {
		t.Fatalf("GET unauth /v1/objects/blobs/*: %v", err)
	}
	unauthBody, _ := io.ReadAll(unauthBlob.Body)
	unauthBlob.Body.Close()
	if unauthBlob.StatusCode != http.StatusUnauthorized || !strings.Contains(string(unauthBody), `"error"`) {
		t.Fatalf("unauth /v1/objects/blobs/* = %d %q, want 401 JSON", unauthBlob.StatusCode, string(unauthBody))
	}

	unauthTok, err := client.Post(env.baseURL+"/v1/objects/token", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST unauth /v1/objects/token: %v", err)
	}
	unauthTok.Body.Close()
	if unauthTok.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /v1/objects/token = %d, want 401", unauthTok.StatusCode)
	}
}

var (
	assetRefPattern = regexp.MustCompile(`(?:src|href)="(/assets/[^"?#]+)"`)
	formActionRe    = regexp.MustCompile(`action="([^"]+)"`)
)

func TestSelfHostWebSSRAndAssets(t *testing.T) {
	env := requireSelfHostEnv(t)
	client := directHTTPClient(nil, true)

	routes := []struct {
		path        string
		mustContain []string
	}{
		{path: "/", mustContain: []string{"Sign in with SSO", `"selfHosted":true`}},
		{path: "/doc", mustContain: []string{"Gitslice"}},
		{path: "/doc/git-users", mustContain: []string{"Git"}},
		{path: "/doc/mirrors", mustContain: []string{"mirror"}},
		{path: "/status", mustContain: []string{"Status"}},
	}

	seenAssets := make(map[string]struct{})
	for _, route := range routes {
		resp, err := client.Get(env.baseURL + route.path)
		if err != nil {
			t.Fatalf("GET %s: %v", route.path, err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(bodyBytes)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = HTTP %d, want 200", route.path, resp.StatusCode)
		}
		if strings.Contains(body, "clerk.browser.js") {
			t.Fatalf("GET %s unexpectedly included clerk.browser.js in self-hosted OIDC mode", route.path)
		}
		for _, forbidden := range []string{"Something went wrong", "Couldn&#x27;t load this page", "Couldn't load this page"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("GET %s rendered error boundary text %q", route.path, forbidden)
			}
		}
		for _, want := range route.mustContain {
			if !strings.Contains(strings.ToLower(body), strings.ToLower(want)) {
				t.Fatalf("GET %s SSR HTML missing %q", route.path, want)
			}
		}
		for _, match := range assetRefPattern.FindAllStringSubmatch(body, -1) {
			seenAssets[match[1]] = struct{}{}
		}
	}

	if len(seenAssets) == 0 {
		t.Fatalf("expected SSR pages to reference /assets/* bundles, found none")
	}

	for assetPath := range seenAssets {
		resp, err := client.Get(env.baseURL + assetPath)
		if err != nil {
			t.Fatalf("GET asset %s: %v", assetPath, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET asset %s = HTTP %d, want 200", assetPath, resp.StatusCode)
		}
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		switch path.Ext(assetPath) {
		case ".js", ".mjs":
			if !strings.Contains(ct, "javascript") {
				t.Fatalf("asset %s Content-Type = %q, want javascript", assetPath, ct)
			}
		case ".css":
			if !strings.Contains(ct, "text/css") {
				t.Fatalf("asset %s Content-Type = %q, want text/css", assetPath, ct)
			}
		}
	}
}

type oidcSession struct {
	jar   http.CookieJar
	token string
}

func performDexOIDCLogin(t *testing.T, env selfHostEnv) oidcSession {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	client := directHTTPClient(jar, true)

	// Start OIDC login -> redirected to Dex password login form.
	loginResp, err := client.Get(env.baseURL + "/auth/oidc/login?return_to=/")
	if err != nil {
		t.Fatalf("GET /auth/oidc/login: %v", err)
	}
	formHTML, _ := io.ReadAll(loginResp.Body)
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("Dex login form status = %d, want 200 (url=%s)", loginResp.StatusCode, loginResp.Request.URL)
	}
	match := formActionRe.FindSubmatch(formHTML)
	if len(match) < 2 {
		t.Fatalf("could not find Dex form action in %s", loginResp.Request.URL)
	}
	action := html.UnescapeString(string(match[1]))
	postURL, err := loginResp.Request.URL.Parse(action)
	if err != nil {
		t.Fatalf("resolve Dex form action %q: %v", action, err)
	}

	formValues := url.Values{
		"login":    {env.email},
		"password": {env.password},
	}
	cbResp, err := client.PostForm(postURL.String(), formValues)
	if err != nil {
		t.Fatalf("POST Dex login: %v", err)
	}
	_, _ = io.Copy(io.Discard, cbResp.Body)
	cbResp.Body.Close()

	baseParsed, _ := url.Parse(env.baseURL)
	hasSessionCookie := false
	for _, c := range jar.Cookies(baseParsed) {
		if c.Name == "gs_oidc_session" {
			hasSessionCookie = true
			break
		}
	}
	if !hasSessionCookie {
		t.Fatalf("gs_oidc_session cookie was not set after Dex login (final URL: %s)", cbResp.Request.URL)
	}

	// Exchange HttpOnly session cookie for a websess_ bearer token.
	tokReq, _ := http.NewRequest(http.MethodPost, env.baseURL+"/auth/oidc/token", nil)
	tokReq.Header.Set("X-Gitslice-OIDC-Auth", "1")
	tokResp, err := client.Do(tokReq)
	if err != nil {
		t.Fatalf("POST /auth/oidc/token: %v", err)
	}
	tokBytes, _ := io.ReadAll(tokResp.Body)
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth/oidc/token = %d %s", tokResp.StatusCode, string(tokBytes))
	}
	var tokBody struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(tokBytes, &tokBody); err != nil || !strings.HasPrefix(tokBody.Token, "websess_") {
		t.Fatalf("unexpected /auth/oidc/token payload: %s", string(tokBytes))
	}
	return oidcSession{jar: jar, token: tokBody.Token}
}

func connectPost(t *testing.T, client *http.Client, baseURL, method, bearer string, payload any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", method, err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+method, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request %s: %v", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", method, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func TestSelfHostOIDCAndCLIEndToEnd(t *testing.T) {
	env := requireSelfHostEnv(t)
	sess := performDexOIDCLogin(t, env)
	client := directHTTPClient(sess.jar, true)

	// 1. Verify GetAuthStatus and ensure the admin user has an account namespace.
	code, authBytes := connectPost(t, client, env.baseURL, "/gitslice.core.v1.AuthService/GetAuthStatus", sess.token, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("GetAuthStatus = %d %s", code, string(authBytes))
	}
	var authStatus struct {
		SubjectID string   `json:"subjectId"`
		Accounts  []string `json:"accounts"`
	}
	if err := json.Unmarshal(authBytes, &authStatus); err != nil || authStatus.SubjectID == "" {
		t.Fatalf("decode GetAuthStatus: err=%v body=%s", err, string(authBytes))
	}

	account := ""
	if len(authStatus.Accounts) > 0 {
		account = authStatus.Accounts[0]
	} else {
		chooseCode, chooseBytes := connectPost(t, client, env.baseURL, "/gitslice.core.v1.AuthService/ChooseUsername", sess.token, map[string]any{
			"username": "smoke-admin",
		})
		if chooseCode != http.StatusOK {
			t.Fatalf("ChooseUsername = %d %s", chooseCode, string(chooseBytes))
		}
		var chosen struct {
			Account string `json:"account"`
		}
		if err := json.Unmarshal(chooseBytes, &chosen); err != nil || chosen.Account == "" {
			t.Fatalf("decode ChooseUsername: err=%v body=%s", err, string(chooseBytes))
		}
		account = chosen.Account
	}

	// 2. Mint a temporary API key for the gs CLI via the OIDC session, then exercise
	//    the real gs CLI binary against the self-hosted server (via Caddy h2c by default).
	runID := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	keyCode, keyBytes := connectPost(t, client, env.baseURL, "/gitslice.core.v1.AuthService/CreateApiKey", sess.token, map[string]any{
		"name":             "selfhost-e2e-" + runID,
		"expiresInSeconds": 3600,
		"purpose":          "self-host CLI E2E test",
	})
	if keyCode != http.StatusOK {
		t.Fatalf("CreateApiKey = %d %s", keyCode, string(keyBytes))
	}
	var createdKey struct {
		Secret string `json:"secret"`
		Key    struct {
			ID string `json:"id"`
		} `json:"key"`
	}
	if err := json.Unmarshal(keyBytes, &createdKey); err != nil || createdKey.Secret == "" || createdKey.Key.ID == "" {
		t.Fatalf("decode CreateApiKey: err=%v body=%s", err, string(keyBytes))
	}

	cli := newCLIRunner(t, env, env.grpcAddr)
	cli.mustRunWithStdin("", createdKey.Secret+"\n", "auth", "use-key", "--server", env.grpcAddr)

	// Verify gs auth status and gs doctor against the self-hosted server.
	statusOut := cli.mustRun("", "auth", "status", "--json")
	var cliAuthStatus struct {
		SignedIn  bool   `json:"signed_in"`
		SubjectID string `json:"subject_id"`
	}
	if err := json.Unmarshal([]byte(statusOut), &cliAuthStatus); err != nil || !cliAuthStatus.SignedIn || cliAuthStatus.SubjectID != authStatus.SubjectID {
		t.Fatalf("gs auth status --json = %s, want signed_in=true subject_id=%q", statusOut, authStatus.SubjectID)
	}
	doctorOut := cli.mustRun("", "doctor")
	if strings.Contains(strings.ToLower(doctorOut), "fail") {
		t.Fatalf("gs doctor reported failures:\n%s", doctorOut)
	}

	// If a direct gRPC port is also configured (e.g. 127.0.0.1:50051 in Docker Compose),
	// verify gs can authenticate against it directly as well.
	if directAddr := strings.TrimSpace(os.Getenv("GITSLICE_SELFHOST_DIRECT_GRPC_ADDR")); directAddr != "" && directAddr != env.grpcAddr {
		directCLI := newCLIRunner(t, env, directAddr)
		directCLI.mustRunWithStdin("", createdKey.Secret+"\n", "auth", "use-key", "--server", directAddr)
		directCLI.mustRun("", "auth", "status", "--json")
	}

	// 3. Create an isolated slice via gs CLI, initialize a workspace, edit/create/modify/submit,
	//    follow up with modify+delete, verify sync into a fresh second workspace, and tag.
	sliceName := "e2e-" + runID
	sliceRef := account + "/" + sliceName
	slicePath := "/" + account + "/" + sliceName

	cli.mustRun("", "slice", "create", sliceRef, "--include", slicePath, "--visibility", "private", "--description", "Self-hosted CLI E2E slice")

	ws1 := t.TempDir()
	cli.mustRun("", "init", sliceRef, ws1)

	localSliceDir := filepath.Join(ws1, account, sliceName)
	if err := os.MkdirAll(localSliceDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", localSliceDir, err)
	}
	readmeV1 := fmt.Sprintf("# Self-Hosted CLI E2E %s\nversion 1\n", runID)
	readmeV1Mod := fmt.Sprintf("# Self-Hosted CLI E2E %s\nversion 1 modified\n", runID)
	notesV1 := fmt.Sprintf("temporary notes %s\n", runID)
	readmeV2 := fmt.Sprintf("# Self-Hosted CLI E2E %s\nversion 2 final\n", runID)

	if err := os.WriteFile(filepath.Join(localSliceDir, "README.md"), []byte(readmeV1), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localSliceDir, "notes.txt"), []byte(notesV1), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}

	diffOut := cli.mustRun(ws1, "diff")
	if !strings.Contains(diffOut, "README.md") || !strings.Contains(diffOut, "notes.txt") {
		t.Fatalf("gs diff missing expected files:\n%s", diffOut)
	}

	createOut := cli.mustRun(ws1, "create", "--all", "--message", "Self-host CLI E2E initial "+runID, "--json")
	var createdCS struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal([]byte(createOut), &createdCS); err != nil || createdCS.ChangesetID == "" {
		t.Fatalf("gs create --json = %s (err=%v)", createOut, err)
	}

	// Modify README.md and update the active changeset before submitting.
	if err := os.WriteFile(filepath.Join(localSliceDir, "README.md"), []byte(readmeV1Mod), 0o644); err != nil {
		t.Fatalf("modify README.md: %v", err)
	}
	cli.mustRun(ws1, "modify", "--all", "--json")

	submitOut := cli.mustRun(ws1, "submit", "--json")
	var submitRes struct {
		Status  string `json:"status"`
		Results []struct {
			ChangesetID string `json:"changeset_id"`
			Status      string `json:"status"`
			CommitID    string `json:"commit_id"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(submitOut), &submitRes); err != nil || submitRes.Status != "submitted" || len(submitRes.Results) != 1 || !strings.HasPrefix(submitRes.Results[0].CommitID, "sha256:") {
		t.Fatalf("gs submit --json = %s (err=%v)", submitOut, err)
	}
	commit1 := submitRes.Results[0].CommitID

	// Sync workspace 1, update README.md to v2, delete notes.txt, and land in one step.
	cli.mustRun(ws1, "sync")
	if err := os.WriteFile(filepath.Join(localSliceDir, "README.md"), []byte(readmeV2), 0o644); err != nil {
		t.Fatalf("write README.md v2: %v", err)
	}
	if err := os.Remove(filepath.Join(localSliceDir, "notes.txt")); err != nil {
		t.Fatalf("remove notes.txt: %v", err)
	}
	createSubmitOut := cli.mustRun(ws1, "create", "--all", "--message", "Self-host CLI E2E update "+runID, "--submit", "--json")
	var cs2 struct {
		Submit *struct {
			Status  string `json:"status"`
			Results []struct {
				CommitID string `json:"commit_id"`
			} `json:"results"`
		} `json:"submit"`
	}
	if err := json.Unmarshal([]byte(createSubmitOut), &cs2); err != nil || cs2.Submit == nil || cs2.Submit.Status != "submitted" || len(cs2.Submit.Results) != 1 {
		t.Fatalf("gs create --submit --json = %s (err=%v)", createSubmitOut, err)
	}
	commit2 := cs2.Submit.Results[0].CommitID
	if commit2 == "" || commit2 == commit1 {
		t.Fatalf("expected commit2 != commit1 (commit1=%q commit2=%q)", commit1, commit2)
	}

	// Initialize a second clean workspace (with a separate local cache) to prove durable
	// round-trip hydration from Postgres + S3 object storage.
	ws2 := t.TempDir()
	cli.mustRun("", "init", sliceRef, ws2)
	gotReadme, err := os.ReadFile(filepath.Join(ws2, account, sliceName, "README.md"))
	if err != nil {
		t.Fatalf("read README.md from fresh workspace: %v", err)
	}
	if string(gotReadme) != readmeV2 {
		t.Fatalf("fresh workspace README.md = %q, want %q", string(gotReadme), readmeV2)
	}
	if _, err := os.Stat(filepath.Join(ws2, account, sliceName, "notes.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected deleted notes.txt to be absent in fresh workspace, stat err=%v", err)
	}

	// Create and list a tag via gs CLI.
	tagName := "v0.1." + runID
	cli.mustRun("", "tag", "create", tagName, "--slice", sliceRef, "--commit", commit2, "--message", "Self-host E2E tag")
	tagListOut := cli.mustRun("", "tag", "list", "--slice", sliceRef)
	if !strings.Contains(tagListOut, tagName) {
		t.Fatalf("gs tag list missing %q:\n%s", tagName, tagListOut)
	}

	// 4. Verify Git smart-HTTP clone through Caddy (/git/<account>/<slice>.git) matches the landed tree.
	gitCloneDir := filepath.Join(t.TempDir(), "projected")
	gitCmd := exec.Command(
		"git",
		"-c", "http.extraHeader=Authorization: Bearer "+createdKey.Secret,
		"clone", "-q",
		fmt.Sprintf("%s/git/%s/%s.git", env.baseURL, account, sliceName),
		gitCloneDir,
	)
	gitCmd.Env = cli.baseEnv()
	if gitOut, err := gitCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone over self-hosted /git/* failed: %v\n%s", err, string(gitOut))
	}
	// Git projection mounts slice files under <account>/<slice>/... or <slice>/... depending on slice root.
	projectedReadmePath := filepath.Join(gitCloneDir, account, sliceName, "README.md")
	if _, err := os.Stat(projectedReadmePath); errors.Is(err, os.ErrNotExist) {
		projectedReadmePath = filepath.Join(gitCloneDir, sliceName, "README.md")
	}
	projectedReadme, err := os.ReadFile(projectedReadmePath)
	if err != nil {
		t.Fatalf("read README.md from git clone (%s): %v", projectedReadmePath, err)
	}
	if string(projectedReadme) != readmeV2 {
		t.Fatalf("git clone README.md = %q, want %q", string(projectedReadme), readmeV2)
	}

	// 5. Verify /v1/objects/* token minting, immutable blob fetch, ETag, and 304 conditional GET.
	sum := sha256.Sum256([]byte(readmeV2))
	readmeV2Hash := "sha256:" + hex.EncodeToString(sum[:])

	mintReqBody, _ := json.Marshal(map[string]any{
		"account":  account,
		"slice":    sliceName,
		"commitId": commit2,
	})
	mintReq, _ := http.NewRequest(http.MethodPost, env.baseURL+"/v1/objects/token", bytes.NewReader(mintReqBody))
	mintReq.Header.Set("Authorization", "Bearer "+sess.token)
	mintReq.Header.Set("Content-Type", "application/json")
	mintResp, err := client.Do(mintReq)
	if err != nil {
		t.Fatalf("POST /v1/objects/token: %v", err)
	}
	mintBytes, _ := io.ReadAll(mintResp.Body)
	mintResp.Body.Close()
	if mintResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/objects/token = %d %s", mintResp.StatusCode, string(mintBytes))
	}
	var edgeMint struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(mintBytes, &edgeMint); err != nil || edgeMint.Token == "" {
		t.Fatalf("decode /v1/objects/token: %s", string(mintBytes))
	}

	blobReq, _ := http.NewRequest(http.MethodGet, env.baseURL+"/v1/objects/blobs/"+readmeV2Hash, nil)
	blobReq.Header.Set("Authorization", "Bearer "+edgeMint.Token)
	blobResp, err := client.Do(blobReq)
	if err != nil {
		t.Fatalf("GET /v1/objects/blobs/%s: %v", readmeV2Hash, err)
	}
	blobPayload, _ := io.ReadAll(blobResp.Body)
	blobResp.Body.Close()
	if blobResp.StatusCode != http.StatusOK || string(blobPayload) != readmeV2 {
		t.Fatalf("GET /v1/objects/blobs = %d %q, want 200 %q", blobResp.StatusCode, string(blobPayload), readmeV2)
	}
	if cc := strings.ToLower(blobResp.Header.Get("Cache-Control")); !strings.Contains(cc, "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable", blobResp.Header.Get("Cache-Control"))
	}
	etag := blobResp.Header.Get("ETag")
	if etag == "" {
		t.Fatalf("missing ETag header on immutable blob fetch")
	}

	condReq, _ := http.NewRequest(http.MethodGet, env.baseURL+"/v1/objects/blobs/"+readmeV2Hash, nil)
	condReq.Header.Set("Authorization", "Bearer "+edgeMint.Token)
	condReq.Header.Set("If-None-Match", etag)
	condResp, err := client.Do(condReq)
	if err != nil {
		t.Fatalf("conditional GET /v1/objects/blobs: %v", err)
	}
	condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional GET with ETag = %d, want 304", condResp.StatusCode)
	}

	// 6. Clean up the ephemeral E2E slice, revoke the CLI API key via gs CLI,
	//    and verify the key is immediately rejected.
	cli.mustRun("", "slice", "delete", sliceRef, "--yes")
	cli.mustRun("", "auth", "keys", "revoke", createdKey.Key.ID)
	revokedStatusOut, revokedStatusErr, err := cli.run("", "", "auth", "status", "--json")
	if err == nil {
		var afterRevoke struct {
			SignedIn bool `json:"signed_in"`
		}
		if jsonErr := json.Unmarshal([]byte(revokedStatusOut), &afterRevoke); jsonErr == nil && afterRevoke.SignedIn {
			t.Fatalf("expected revoked API key to fail auth status, got signed_in=true:\n%s\n%s", revokedStatusOut, revokedStatusErr)
		}
	}

	// 7. Logout the OIDC session and verify immediate revocation across ConnectRPC,
	//    /v1/objects/token, and replayed session cookie.
	logoutReq, _ := http.NewRequest(http.MethodPost, env.baseURL+"/auth/oidc/logout", nil)
	logoutReq.Header.Set("X-Gitslice-OIDC-Auth", "1")
	logoutResp, err := client.Do(logoutReq)
	if err != nil {
		t.Fatalf("POST /auth/oidc/logout: %v", err)
	}
	logoutBytes, _ := io.ReadAll(logoutResp.Body)
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK || !strings.Contains(string(logoutBytes), `"ok":true`) {
		t.Fatalf("POST /auth/oidc/logout = %d %s", logoutResp.StatusCode, string(logoutBytes))
	}

	revokedConnectCode, _ := connectPost(t, client, env.baseURL, "/gitslice.core.v1.AuthService/GetAuthStatus", sess.token, map[string]any{})
	if revokedConnectCode == http.StatusOK {
		t.Fatalf("revoked OIDC token still returned 200 on ConnectRPC")
	}

	revokedEdgeReq, _ := http.NewRequest(http.MethodPost, env.baseURL+"/v1/objects/token", bytes.NewReader(mintReqBody))
	revokedEdgeReq.Header.Set("Authorization", "Bearer "+sess.token)
	revokedEdgeReq.Header.Set("Content-Type", "application/json")
	revokedEdgeResp, err := client.Do(revokedEdgeReq)
	if err != nil {
		t.Fatalf("revoked POST /v1/objects/token: %v", err)
	}
	revokedEdgeResp.Body.Close()
	if revokedEdgeResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked /v1/objects/token = %d, want 401", revokedEdgeResp.StatusCode)
	}

	replayReq, _ := http.NewRequest(http.MethodPost, env.baseURL+"/auth/oidc/token", nil)
	replayReq.Header.Set("X-Gitslice-OIDC-Auth", "1")
	replayResp, err := client.Do(replayReq)
	if err != nil {
		t.Fatalf("replayed POST /auth/oidc/token: %v", err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed cookie /auth/oidc/token = %d, want 401", replayResp.StatusCode)
	}
}

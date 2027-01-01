package gitimport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizedGitEnvStripsAmbientCredentialsAndConfig(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"GIT_ALLOW_PROTOCOL=ssh:file",
		"GIT_TERMINAL_PROMPT=1",
		"GIT_ASKPASS=/usr/local/bin/leak-token",
		"SSH_ASKPASS=/usr/local/bin/leak-ssh",
		"GIT_SSH=/usr/local/bin/custom-ssh",
		"GIT_SSH_COMMAND=ssh -i /root/.ssh/id_ed25519",
		"GIT_CONFIG_GLOBAL=/home/server/.gitconfig",
		"GIT_CONFIG_SYSTEM=/etc/gitconfig",
		"GIT_CONFIG_NOSYSTEM=0",
		"GIT_CONFIG_PARAMETERS='http.extraHeader=Authorization: Bearer secret'",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Bearer secret",
		"GIT_CREDENTIAL_HELPER=store",
		"HTTPS_PROXY=http://ambient-proxy:3128",
	}

	// Without pinned proxy: ambient credentials/configs are stripped, credential.helper is cleared.
	envNoProxy := envMap(sanitizedGitEnv(base, "https", ""))
	for _, forbidden := range []string{
		"SSH_ASKPASS",
		"GIT_SSH",
		"GIT_SSH_COMMAND",
		"GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_PARAMETERS",
		"GIT_CREDENTIAL_HELPER",
		"GIT_CONFIG_KEY_1",
		"GIT_CONFIG_VALUE_1",
	} {
		if _, exists := envNoProxy[forbidden]; exists {
			t.Fatalf("expected %s to be stripped from env, got %q", forbidden, envNoProxy[forbidden])
		}
	}
	wantNoProxy := map[string]string{
		"PATH":                "/usr/bin:/bin",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ASKPASS":         "",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_ALLOW_PROTOCOL":  "https",
		"GIT_CONFIG_COUNT":    "1",
		"GIT_CONFIG_KEY_0":    "credential.helper",
		"GIT_CONFIG_VALUE_0":  "",
	}
	for k, want := range wantNoProxy {
		if got := envNoProxy[k]; got != want {
			t.Fatalf("env[%s] = %q, want %q", k, got, want)
		}
	}

	// With pinned proxy: proxy env vars are also stripped and both credential.helper and http.proxy are set.
	const proxyURL = "http://gs:tok@127.0.0.1:43210"
	envProxy := envMap(sanitizedGitEnv(base, "https", proxyURL))
	if _, exists := envProxy["HTTPS_PROXY"]; exists {
		t.Fatalf("expected HTTPS_PROXY stripped when pinned proxy is configured")
	}
	if envProxy["GIT_CONFIG_COUNT"] != "2" ||
		envProxy["GIT_CONFIG_KEY_0"] != "credential.helper" ||
		envProxy["GIT_CONFIG_VALUE_0"] != "" ||
		envProxy["GIT_CONFIG_KEY_1"] != "http.proxy" ||
		envProxy["GIT_CONFIG_VALUE_1"] != proxyURL {
		t.Fatalf("unexpected proxy git config entries: %+v", envProxy)
	}
}

func TestRunGitIgnoresAmbientGitConfigAndCredentials(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	tmp := t.TempDir()
	poisonCfg := filepath.Join(tmp, "poison.gitconfig")
	cfgData := "[credential]\n\thelper = !echo leaked\n[http]\n\textraHeader = Authorization: Basic c2VjcmV0\n"
	if err := os.WriteFile(poisonCfg, []byte(cfgData), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_CONFIG_GLOBAL", poisonCfg)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.extraHeader")
	t.Setenv("GIT_CONFIG_VALUE_0", "Authorization: Basic env-secret")
	t.Setenv("GIT_ASKPASS", "/bin/echo")

	// git config --get http.extraHeader must exit non-zero (unset) under sanitizedGitEnv.
	cmd := exec.CommandContext(context.Background(), "git", "config", "--get", "http.extraHeader")
	cmd.Env = sanitizedGitEnv(os.Environ(), "https", "")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected http.extraHeader to be unset, got %q", strings.TrimSpace(string(out)))
	}

	// git config --get-all credential.helper must only return the empty reset value.
	cmd = exec.CommandContext(context.Background(), "git", "config", "--get-all", "credential.helper")
	cmd.Env = sanitizedGitEnv(os.Environ(), "https", "")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git config --get-all credential.helper failed: %v (%s)", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("expected empty credential.helper, got %q", string(out))
	}
}

func envMap(entries []string) map[string]string {
	m := make(map[string]string, len(entries))
	for _, kv := range entries {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

package cli

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A Runner with its own Home keeps the mount sockets under that home, even
// when the host user has XDG_RUNTIME_DIR and a HOME of their own.
func TestMountRuntimeDirFollowsRunnerHome(t *testing.T) {
	hostRun := shortTempDir(t, "gshostrun-")
	hostHome := shortTempDir(t, "gshosthome-")
	t.Setenv("XDG_RUNTIME_DIR", hostRun)
	t.Setenv("HOME", hostHome)

	if got := (Runner{}).mountRuntimeDir(); got != hostRun {
		t.Fatalf("host runner mountRuntimeDir = %q, want XDG_RUNTIME_DIR %q", got, hostRun)
	}

	isolated := shortTempDir(t, "gsiso-")
	r := Runner{Home: isolated}
	want := filepath.Join(isolated, ".gitslice", "run")
	if got := r.mountRuntimeDir(); got != want {
		t.Fatalf("isolated mountRuntimeDir = %q, want %q (not the host's %q)", got, want, hostRun)
	}
	if got := r.mountControlPath("0123456789abcdef"); filepath.Dir(got) != want {
		t.Fatalf("control socket %q is outside the runner's run dir %q", got, want)
	}
	if got := r.mountSupervisorSocket(); filepath.Dir(got) != want {
		t.Fatalf("supervisor socket %q is outside the runner's run dir %q", got, want)
	}

	// Naming XDG_RUNTIME_DIR in Env is explicit: it is honored.
	named := Runner{Home: isolated, Env: map[string]string{"XDG_RUNTIME_DIR": hostRun}}
	if got := named.mountRuntimeDir(); got != hostRun {
		t.Fatalf("mountRuntimeDir with Env XDG_RUNTIME_DIR = %q, want %q", got, hostRun)
	}
}

// Two homes too long for a Unix socket path must not share the /tmp fallback.
func TestMountRuntimeDirFallbackIsPrivatePerHome(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	long := strings.Repeat("d", maxMountRuntimeDirLen)
	a := Runner{Home: filepath.Join(t.TempDir(), long)}.mountRuntimeDir()
	b := Runner{Home: filepath.Join(t.TempDir(), long)}.mountRuntimeDir()
	host := Runner{Home: ""}.mountRuntimeDir()
	if a == b {
		t.Fatalf("two isolated homes share the fallback runtime dir %q", a)
	}
	if a == host || b == host {
		t.Fatalf("isolated runtime dirs %q, %q collide with the host's %q", a, b, host)
	}
	if len(a) > maxMountRuntimeDirLen {
		t.Fatalf("fallback runtime dir %q is too long for a socket path", a)
	}
}

func TestRunnerGetenvOverridesAndHidesHostCredentials(t *testing.T) {
	t.Setenv("GS_TOKEN", "host-token")
	t.Setenv("SOME_PLAIN_SETTING", "host-value")

	if got := (Runner{}).Getenv("GS_TOKEN"); got != "host-token" {
		t.Fatalf("plain Runner Getenv(GS_TOKEN) = %q, want the host's", got)
	}
	r := Runner{Env: map[string]string{"GS_TOKEN": "child-token"}}
	if got := r.Getenv("GS_TOKEN"); got != "child-token" {
		t.Fatalf("Getenv(GS_TOKEN) = %q, want the override", got)
	}
	hidden := Runner{Env: map[string]string{"UNRELATED": "x"}}
	if got := hidden.Getenv("GS_TOKEN"); got != "" {
		t.Fatalf("isolated Runner sees host GS_TOKEN %q", got)
	}
	if got := hidden.Getenv("SOME_PLAIN_SETTING"); got != "host-value" {
		t.Fatalf("isolated Runner Getenv(plain setting) = %q, want pass-through", got)
	}
}

// --insecure belongs to one run: concurrent Runners never see each other's.
func TestInsecureIsPerRunNotProcessGlobal(t *testing.T) {
	t.Setenv("GS_INSECURE", "")
	t.Setenv("GS_TLS", "")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		insecure := i%2 == 0
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := withInsecure(context.Background(), insecure)
			for j := 0; j < 200; j++ {
				if got := insecureFromContext(ctx); got != insecure {
					t.Errorf("insecureFromContext = %v, want %v", got, insecure)
					return
				}
				_, useTLS, _ := resolveDialTargetPolicy("api.gitslice.io:50051", insecureFromContext(ctx))
				if useTLS == insecure {
					t.Errorf("insecure=%v gave useTLS=%v for a remote address", insecure, useTLS)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Running a command with --insecure leaves nothing behind for the next.
	var out, errOut strings.Builder
	r := Runner{Stdout: &out, Stderr: &errOut, Insecure: true}
	if err := r.Run(context.Background(), []string{"version"}); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	if insecureTransportRequested(false) {
		t.Fatal("an earlier --insecure run left plaintext transport enabled")
	}
	if _, useTLS, _ := resolveDialTargetPolicy("api.gitslice.io:50051", false); !useTLS {
		t.Fatal("remote address no longer defaults to TLS after an --insecure run")
	}
}

func TestUserConfigDirEnvAndGSTokenPreservesFields(t *testing.T) {
	home := t.TempDir()
	cfgDir := t.TempDir()
	localCI := true
	attach := true
	saved := UserConfig{
		ServerAddr:          "api.gitslice.io:443",
		Token:               "file-token",
		SubjectID:           "user_file",
		ActiveAccount:       "gitslice",
		Aliases:             map[string]string{"st": "status"},
		AttachConversation:  &attach,
		ConversationMode:    "messages",
		ConversationHarness: "agy",
		LocalCI:             &localCI,
		LocalCICPUs:         "4",
		LocalCIMemory:       "8g",
		FeedbackPrompt:      "auto",
	}
	if err := writeJSONFile(filepath.Join(cfgDir, "config.json"), saved, 0o600); err != nil {
		t.Fatal(err)
	}

	// Process-level GS_CONFIG_DIR is honored by a plain Runner, while an isolated
	// Runner with an explicit Home keeps its config under Home unless Env names it.
	t.Setenv("GS_CONFIG_DIR", cfgDir)
	if got := (Runner{}).userConfigPath(); got != filepath.Join(cfgDir, "config.json") {
		t.Fatalf("plain Runner userConfigPath(GS_CONFIG_DIR) = %q, want %q", got, filepath.Join(cfgDir, "config.json"))
	}
	if got := (Runner{Home: home}).userConfigPath(); got != filepath.Join(home, ".gitslice", "config.json") {
		t.Fatalf("isolated Runner{Home} userConfigPath = %q, want under Home", got)
	}

	// GS_CONFIG_DIR in Env takes precedence over Home/.gitslice/config.json.
	rGS := Runner{Home: home, Env: map[string]string{"GS_CONFIG_DIR": cfgDir}}
	if got := rGS.userConfigPath(); got != filepath.Join(cfgDir, "config.json") {
		t.Fatalf("userConfigPath(GS_CONFIG_DIR) = %q, want %q", got, filepath.Join(cfgDir, "config.json"))
	}
	// GITSLICE_CONFIG_DIR also works when GS_CONFIG_DIR is unset.
	rAlt := Runner{Home: home, Env: map[string]string{"GITSLICE_CONFIG_DIR": cfgDir}}
	if got := rAlt.userConfigPath(); got != filepath.Join(cfgDir, "config.json") {
		t.Fatalf("userConfigPath(GITSLICE_CONFIG_DIR) = %q, want %q", got, filepath.Join(cfgDir, "config.json"))
	}

	// GS_TOKEN overrides credentials while preserving all non-credential config fields.
	rTok := Runner{
		Home: home,
		Env: map[string]string{
			"GS_CONFIG_DIR": cfgDir,
			"GS_TOKEN":      "env-ephemeral-token",
		},
	}
	cfg, err := rTok.readUserConfig()
	if err != nil {
		t.Fatalf("readUserConfig: %v", err)
	}
	if cfg.Token != "env-ephemeral-token" {
		t.Fatalf("Token = %q, want env-ephemeral-token", cfg.Token)
	}
	if cfg.SubjectID != "" {
		t.Fatalf("SubjectID = %q, want cleared when GS_TOKEN overrides token", cfg.SubjectID)
	}
	if cfg.ServerAddr != "api.gitslice.io:443" || cfg.ActiveAccount != "gitslice" ||
		!cfg.LocalCIEnabled() || cfg.LocalCICPUs != "4" || cfg.LocalCIMemory != "8g" ||
		!cfg.AttachConversationEnabled() || cfg.ConversationMode != "messages" ||
		cfg.ConversationHarness != "agy" || cfg.FeedbackPrompt != "auto" || cfg.Aliases["st"] != "status" {
		t.Fatalf("readEnvUserConfig dropped config fields: %+v", cfg)
	}
}

func TestCaptureResultSummary(t *testing.T) {
	got := captureResult{Outcome: captureCaptured, ChangesetID: "cs_abcdef1234567890", PatchsetNumber: 3}.Summary()
	if got != "captured changeset abcdef1234 v3" {
		t.Fatalf("Summary = %q", got)
	}
}

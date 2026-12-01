package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// latestReleaseServer serves /releases/latest leading to tag, and counts the
// lookups.
func latestReleaseServer(t *testing.T, tag string) (string, *atomic.Int64) {
	t.Helper()
	var lookups atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		http.Redirect(w, r, "/releases/tag/"+tag, http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/"+tag, func(w http.ResponseWriter, r *http.Request) {})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/releases", &lookups
}

func withVersion(t *testing.T, version string) {
	t.Helper()
	old := Version
	Version = version
	t.Cleanup(func() { Version = old })
}

func TestUpdateNoticeOncePerDay(t *testing.T) {
	base, lookups := latestReleaseServer(t, "v9.9.9")
	t.Setenv("GS_DOWNLOAD_BASE", base)
	t.Setenv("GS_NO_UPDATE_CHECK", "")
	withVersion(t, "v0.1.0")
	home := t.TempDir()
	run := func(args ...string) string {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: home, Stdout: &stdout, Stderr: &stderr}
		_ = r.Run(context.Background(), args)
		return stderr.String()
	}

	stderr := run("config", "list")
	if !strings.Contains(stderr, "gs v9.9.9 is available (this is v0.1.0). Run gs upgrade to install it.") {
		t.Fatalf("missing the notice:\n%s", stderr)
	}
	if _, err := os.Stat(home + "/.gitslice/update-check.json"); err != nil {
		t.Fatalf("the lookup was not recorded: %v", err)
	}
	// Within the day, no lookup and no notice.
	if stderr := run("config", "list"); strings.Contains(stderr, "available") || lookups.Load() != 1 {
		t.Fatalf("second run looked up %d times, stderr:\n%s", lookups.Load(), stderr)
	}

	// Machine output, --quiet, upgrade itself, and the opt-out skip it.
	if err := os.Remove(home + "/.gitslice/update-check.json"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"config", "list", "--json"},
		{"config", "list", "--quiet"},
		{"--format", "json", "config", "list"},
		{"upgrade", "--check"},
	} {
		if stderr := run(args...); strings.Contains(stderr, "is available (this is") {
			t.Fatalf("%v printed the notice:\n%s", args, stderr)
		}
	}
	if lookups.Load() != 2 { // gs upgrade --check looks up for itself
		t.Fatalf("lookups = %d, want 2", lookups.Load())
	}
	t.Setenv("GS_NO_UPDATE_CHECK", "1")
	if stderr := run("config", "list"); strings.Contains(stderr, "available") || lookups.Load() != 2 {
		t.Fatalf("GS_NO_UPDATE_CHECK=1 still looked up (%d):\n%s", lookups.Load(), stderr)
	}
}

func TestUpdateNoticeQuietWhenCurrent(t *testing.T) {
	base, lookups := latestReleaseServer(t, "v0.4.3")
	t.Setenv("GS_DOWNLOAD_BASE", base)
	t.Setenv("GS_NO_UPDATE_CHECK", "")
	for _, version := range []string{"v0.4.3", "v0.4.4-0.20261011000000-abcdef", "dev"} {
		withVersion(t, version)
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		_ = r.Run(context.Background(), []string{"config", "list"})
		if strings.Contains(stderr.String(), "available") {
			t.Fatalf("%s printed a notice:\n%s", version, stderr.String())
		}
	}
	if lookups.Load() != 2 { // a source build ("dev") does not look
		t.Fatalf("lookups = %d, want 2", lookups.Load())
	}
}

func TestVersionSaysWhenAnUpdateIsOut(t *testing.T) {
	base, lookups := latestReleaseServer(t, "v9.9.9")
	t.Setenv("GS_DOWNLOAD_BASE", base)
	t.Setenv("GS_NO_UPDATE_CHECK", "")
	withVersion(t, "v0.1.0")
	home := t.TempDir()
	run := func(args ...string) (string, string) {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: home, Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), args); err != nil {
			t.Fatalf("gs %v: %v", args, err)
		}
		return stdout.String(), stderr.String()
	}

	stdout, stderr := run("version")
	if !strings.HasPrefix(stdout, "gs version v0.1.0\n") || !strings.HasSuffix(stdout, "update: v9.9.9 is available; run gs upgrade\n") || stderr != "" {
		t.Fatalf("version:\n%s\nstderr: %s", stdout, stderr)
	}
	// The lookup is recorded, so the next gs version (or command) does not
	// look again that day.
	if stdout, _ := run("version"); !strings.Contains(stdout, "update: v9.9.9") || lookups.Load() != 1 {
		t.Fatalf("second version looked up %d times:\n%s", lookups.Load(), stdout)
	}
	// JSON stays offline and unchanged; the opt-out and current releases say
	// nothing.
	if stdout, _ := run("version", "--json"); strings.Contains(stdout, "update") {
		t.Fatalf("version --json:\n%s", stdout)
	}
	t.Setenv("GS_NO_UPDATE_CHECK", "1")
	if stdout, _ := run("version"); strings.Contains(stdout, "update:") {
		t.Fatalf("GS_NO_UPDATE_CHECK=1:\n%s", stdout)
	}
	t.Setenv("GS_NO_UPDATE_CHECK", "")
	withVersion(t, "v9.9.9")
	if stdout, _ := run("version"); strings.Contains(stdout, "update:") {
		t.Fatalf("the latest release:\n%s", stdout)
	}
	if lookups.Load() != 1 {
		t.Fatalf("lookups = %d, want 1", lookups.Load())
	}
}

func TestDailySkillAutoUpdate(t *testing.T) {
	const (
		oldSkill = "---\nname: gitslice\n---\nold content\n"
		newSkill = "---\nname: gitslice\n---\nnew content\n"
		etagV2   = `"skill-v2"`
	)
	var skillRequests atomic.Int64
	var lastIfNoneMatch atomic.Value
	skillSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/SKILL.md" {
			http.NotFound(w, r)
			return
		}
		skillRequests.Add(1)
		inm := r.Header.Get("If-None-Match")
		lastIfNoneMatch.Store(inm)
		w.Header().Set("ETag", etagV2)
		if inm == etagV2 {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(newSkill))
	}))
	t.Cleanup(skillSrv.Close)

	t.Setenv("GS_WEB_URL", skillSrv.URL)
	t.Setenv("GS_NO_UPDATE_CHECK", "")
	withVersion(t, "dev") // disable CLI release lookup so only skill auto-update runs

	// Home with no installed skill must not make any network call.
	emptyHome := t.TempDir()
	{
		var stdout, stderr bytes.Buffer
		r := Runner{Home: emptyHome, Stdout: &stdout, Stderr: &stderr}
		_ = r.Run(context.Background(), []string{"config", "list"})
		if skillRequests.Load() != 0 {
			t.Fatalf("expected 0 requests when no skill is installed, got %d", skillRequests.Load())
		}
	}

	// Pre-install outdated skills in .agents and .claude; leave .gemini absent.
	home := t.TempDir()
	agentsSkill := filepath.Join(home, ".agents", "skills", "gitslice", "SKILL.md")
	claudeSkill := filepath.Join(home, ".claude", "skills", "gitslice", "SKILL.md")
	geminiDir := filepath.Join(home, ".gemini")
	for _, p := range []string{agentsSkill, claudeSkill} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(oldSkill), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	run := func(args ...string) string {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: home, Stdout: &stdout, Stderr: &stderr}
		_ = r.Run(context.Background(), args)
		return stderr.String()
	}

	// First run silently updates both installed skills with no stderr noise (even under --json).
	if stderr := run("config", "list", "--json"); stderr != "" {
		t.Fatalf("expected silent skill auto-update, got stderr:\n%s", stderr)
	}
	if skillRequests.Load() != 1 {
		t.Fatalf("skillRequests = %d, want 1", skillRequests.Load())
	}
	for _, p := range []string{agentsSkill, claudeSkill} {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if string(got) != newSkill {
			t.Fatalf("%s = %q, want updated skill", p, string(got))
		}
	}
	if _, err := os.Stat(geminiDir); !os.IsNotExist(err) {
		t.Fatalf("auto-update must not create new harness directories, found %s", geminiDir)
	}

	// Second run within 24h must not hit the network.
	_ = run("config", "list")
	if skillRequests.Load() != 1 {
		t.Fatalf("expected 1 request within 24h, got %d", skillRequests.Load())
	}

	// Simulate >24h passing: next run sends If-None-Match and handles 304 Not Modified.
	statePath := filepath.Join(home, ".gitslice", "update-check.json")
	var state updateCheckState
	if err := readJSONFile(statePath, &state); err != nil {
		t.Fatalf("read update-check.json: %v", err)
	}
	if state.SkillETag != etagV2 {
		t.Fatalf("recorded SkillETag = %q, want %q", state.SkillETag, etagV2)
	}
	state.SkillCheckedAt = time.Now().UTC().Add(-25 * time.Hour)
	if err := writeJSONFile(statePath, state, 0o600); err != nil {
		t.Fatal(err)
	}

	_ = run("config", "list")
	if skillRequests.Load() != 2 {
		t.Fatalf("expected 2 requests after 24h, got %d", skillRequests.Load())
	}
	if got, _ := lastIfNoneMatch.Load().(string); got != etagV2 {
		t.Fatalf("If-None-Match = %q, want %q", got, etagV2)
	}

	// GS_NO_UPDATE_CHECK=1 disables skill auto-update too.
	state.SkillCheckedAt = time.Now().UTC().Add(-25 * time.Hour)
	if err := writeJSONFile(statePath, state, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GS_NO_UPDATE_CHECK", "1")
	_ = run("config", "list")
	if skillRequests.Load() != 2 {
		t.Fatalf("GS_NO_UPDATE_CHECK=1 still fetched skill (%d)", skillRequests.Load())
	}
}

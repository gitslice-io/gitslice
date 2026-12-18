package friction

import (
	"strings"
	"testing"
	"time"
)

func TestSanitizeCommandStripsArgsAndValues(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"runner", "list", "--account", "gitslice"}, "gs runner list --account"},
		{[]string{"push", "--all", "-m", "secret commit title", "--description=private notes"}, "gs push --all -m --description"},
		{[]string{"auto", "logs", "arun_12345", "-f", "--tail", "20"}, "gs auto logs -f --tail"},
		{[]string{"fs", "write", "/secret/path.txt", "--text", "gsk_supersecret"}, "gs fs write --text"},
	}
	for _, tc := range cases {
		if got := SanitizeCommand(tc.args); got != tc.want {
			t.Errorf("SanitizeCommand(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestRecordPendingCooldownAndClear(t *testing.T) {
	cfgDir := t.TempDir()
	ws := WorkspaceKey("gitslice/home", "/tmp/work")
	t0 := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)

	// Ignored commands do not record.
	if err := RecordError(cfgDir, ws, []string{"feedback", "oops"}, "invalid_args", "bad", t0); err != nil {
		t.Fatal(err)
	}
	if err := RecordError(cfgDir, ws, []string{"create"}, "nothing_to_change", "no edits", t0); err != nil {
		t.Fatal(err)
	}
	if entries, ok := PendingSessionFriction(cfgDir, ws, DefaultWindow, DefaultCooldown, t0); ok || len(entries) != 0 {
		t.Fatalf("expected no pending friction, got %+v", entries)
	}

	// Real CLI errors record and surface as pending.
	if err := RecordError(cfgDir, ws, []string{"runner", "list", "--account", "acme"}, "missing_subcommand", "missing runner subcommand", t0); err != nil {
		t.Fatal(err)
	}
	if err := RecordError(cfgDir, ws, []string{"auto", "runs", "--watch"}, "unknown_flag", "unknown flag: --watch", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	pending, ok := PendingSessionFriction(cfgDir, ws, DefaultWindow, DefaultCooldown, t0.Add(2*time.Minute))
	if !ok || len(pending) != 2 {
		t.Fatalf("pending = (%+v, %v), want 2 entries", pending, ok)
	}
	nudge := FormatNudge(pending, ModeAsk)
	if !strings.Contains(nudge, "2 gs CLI errors") || !strings.Contains(nudge, "`gs auto runs --watch`") || !strings.Contains(nudge, "`gs runner list --account`") {
		t.Fatalf("unexpected nudge: %s", nudge)
	}
	if strings.Contains(nudge, "acme") {
		t.Fatalf("nudge leaked flag value: %s", nudge)
	}

	// MarkPrompted enforces cooldown and suppresses already-prompted entries.
	if err := MarkPrompted(cfgDir, ws, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, ok := PendingSessionFriction(cfgDir, ws, DefaultWindow, DefaultCooldown, t0.Add(5*time.Minute)); ok {
		t.Fatal("expected cooldown to suppress nudge")
	}

	// ClearWorkspace removes entries for this workspace.
	if err := ClearWorkspace(cfgDir, ws); err != nil {
		t.Fatal(err)
	}
	if entries := RecentEntries(cfgDir, ws, DefaultWindow, t0.Add(3*time.Minute)); len(entries) != 0 {
		t.Fatalf("expected cleared workspace entries, got %+v", entries)
	}
}

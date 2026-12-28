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

func TestShouldRecordErrorFiltersNonCLIFriction(t *testing.T) {
	ignored := []struct {
		name string
		args []string
		code string
		msg  string
	}{
		{"automation test failure code", []string{"auto", "watch", "arun_1"}, "automation_failed", "automation run arun_1 ended with status failed"},
		{"automation test failure msg", []string{"auto", "run", "tests", "--follow"}, "command_failed", "automation run arun_1 ended with status failed"},
		{"ci check failure", []string{"ci"}, "command_failed", "2 check(s) failed"},
		{"config validation", []string{"validate", "--local"}, "invalid_config", "1 validation error"},
		{"no agent config", []string{"workspace", "agent-setup"}, "no_agent_config", "no agent config found"},
		{"transient dns", []string{"auto", "runs"}, "command_failed", "lookup api.gitslice.io: server misbehaving"},
		{"context deadline", []string{"auto", "logs", "arun_1"}, "command_failed", "context deadline exceeded"},
		{"approval gate", []string{"land"}, "approval_required", "approval required"},
	}
	for _, tc := range ignored {
		if ShouldRecordError(tc.args, tc.code, tc.msg) {
			t.Errorf("%s: ShouldRecordError(%v, %q, %q) = true, want false", tc.name, tc.args, tc.code, tc.msg)
		}
	}

	recorded := []struct {
		name string
		args []string
		code string
		msg  string
	}{
		{"unknown flag", []string{"auto", "validate", "--local"}, "unknown_flag", "unknown flag: --local"},
		{"runner internal error", []string{"auto", "watch", "arun_1"}, "command_failed", "automation run arun_1 ended with status errored"},
		{"missing subcommand", []string{"runner", "list"}, "missing_subcommand", "missing runner subcommand"},
	}
	for _, tc := range recorded {
		if !ShouldRecordError(tc.args, tc.code, tc.msg) {
			t.Errorf("%s: ShouldRecordError(%v, %q, %q) = false, want true", tc.name, tc.args, tc.code, tc.msg)
		}
	}
}

func TestIsSuppressed(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "yes", "on", " 1 "} {
		if !IsSuppressed(v) {
			t.Errorf("IsSuppressed(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"", "0", "false", "no", "off", "invalid"} {
		if IsSuppressed(v) {
			t.Errorf("IsSuppressed(%q) = true, want false", v)
		}
	}
}

func TestRecordSuccessDetectsBehavioralFriction(t *testing.T) {
	cfgDir := t.TempDir()
	ws := WorkspaceKey("okou-ai/okou", "/tmp/work")
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// Pattern 1: gs modify -m followed by gs cs edit -m.
	if err := RecordSuccess(cfgDir, ws, []string{"modify", "--all", "-m", "fix formatting"}, t0); err != nil {
		t.Fatal(err)
	}
	if err := RecordSuccess(cfgDir, ws, []string{"cs", "edit", "cs_1", "-m", "restore title"}, t0.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Pattern 2: gs auto run --follow --json followed by gs auto watch.
	if err := RecordSuccess(cfgDir, ws, []string{"auto", "run", "lint", "--follow", "--json"}, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := RecordSuccess(cfgDir, ws, []string{"auto", "watch", "arun_1"}, t0.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Pattern 3: switching validate between --local and --offline.
	if err := RecordSuccess(cfgDir, ws, []string{"validate", "--local"}, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := RecordSuccess(cfgDir, ws, []string{"auto", "validate", "--offline"}, t0.Add(150*time.Second)); err != nil {
		t.Fatal(err)
	}

	entries, ok := PendingSessionFriction(cfgDir, ws, DefaultWindow, DefaultCooldown, t0.Add(3*time.Minute))
	if !ok || len(entries) != 3 {
		t.Fatalf("pending = (%+v, %v), want 3 behavioral entries", entries, ok)
	}
	wantCodes := []string{"behavior_title_overwrite", "behavior_ignored_flag", "behavior_flag_mismatch"}
	for i, want := range wantCodes {
		if entries[i].ErrorCode != want {
			t.Errorf("entries[%d].ErrorCode = %q, want %q", i, entries[i].ErrorCode, want)
		}
	}
	nudge := FormatNudge(entries, ModeAuto)
	if !strings.Contains(nudge, "3 gs friction signals") {
		t.Fatalf("expected behavioral nudge label, got %q", nudge)
	}
}

func TestIsMilestoneCommandExcludesMidIterationModify(t *testing.T) {
	for _, yes := range [][]string{
		{"create", "--all"},
		{"push", "--all"},
		{"land"},
		{"submit"},
		{"cs", "create"},
		{"cs", "submit"},
		{"cs", "land"},
	} {
		if !IsMilestoneCommand(yes) {
			t.Errorf("IsMilestoneCommand(%v) = false, want true", yes)
		}
	}
	for _, no := range [][]string{
		{"modify", "--all"},
		{"cs", "update"},
		{"auto", "runs"},
		{"status"},
	} {
		if IsMilestoneCommand(no) {
			t.Errorf("IsMilestoneCommand(%v) = true, want false", no)
		}
	}
}

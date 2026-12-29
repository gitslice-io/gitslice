package friction

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/secretmask"
)

const (
	logFileName     = "cli_friction.jsonl"
	stateFileName   = "cli_friction_state.json"
	maxLogEntries   = 50
	maxMessageRunes = 160

	// DefaultWindow is how far back recent session CLI errors are considered.
	DefaultWindow = 30 * time.Minute
	// DefaultCooldown prevents nudging more than once per workspace in this span.
	DefaultCooldown = 15 * time.Minute

	ModeAsk  = "ask"
	ModeAuto = "auto"
	ModeOff  = "off"

	// SuppressEnvVar disables CLI friction recording and session nudges for
	// internal best-effort helper invocations (such as runnerd bootstrap).
	SuppressEnvVar = "GITSLICE_SUPPRESS_FRICTION"
)

// IsSuppressed reports whether raw (typically os.Getenv(SuppressEnvVar))
// disables friction recording and nudges for the current CLI invocation.
func IsSuppressed(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// Entry captures one sanitized CLI friction event (no file paths, arguments,
// tokens, or secrets).
type Entry struct {
	Timestamp string `json:"ts"`
	Workspace string `json:"workspace,omitempty"`
	Command   string `json:"command"`
	ErrorCode string `json:"error_code"`
	Message   string `json:"message,omitempty"`
}

type recentCommand struct {
	Timestamp string `json:"ts"`
	Command   string `json:"command"`
}

type promptState struct {
	LastPrompted   map[string]string          `json:"last_prompted,omitempty"`
	RecentCommands map[string][]recentCommand `json:"recent_commands,omitempty"`
}

const (
	maxRecentCommands = 6
	behaviorWindow    = 10 * time.Minute
)

// NormalizeMode validates a feedback_prompt setting ("ask", "auto", "off").
func NormalizeMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ModeAsk:
		return ModeAsk, true
	case ModeAuto:
		return ModeAuto, true
	case ModeOff, "false", "0", "none", "disabled":
		return ModeOff, true
	default:
		return "", false
	}
}

// EffectiveMode resolves the active feedback_prompt mode from env override and
// user config, defaulting to ModeAsk.
func EffectiveMode(envVal, cfgVal string) string {
	if strings.TrimSpace(envVal) != "" {
		if m, ok := NormalizeMode(envVal); ok {
			return m
		}
	}
	if strings.TrimSpace(cfgVal) != "" {
		if m, ok := NormalizeMode(cfgVal); ok {
			return m
		}
	}
	return ModeAsk
}

// WorkspaceKey turns a workspace label or path into a short, privacy-safe key
// so raw local directories and usernames are never persisted in friction logs.
func WorkspaceKey(wsLabel, cwd string) string {
	wsLabel = strings.TrimSpace(wsLabel)
	if wsLabel != "" {
		return wsLabel
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return "global"
	}
	sum := sha256.Sum256([]byte(filepath.Clean(cwd)))
	return "dir:" + hex.EncodeToString(sum[:6])
}

// SanitizeCommand returns only the command path and flag names (e.g.
// "gs auto logs --follow --tail"), stripping all positional arguments and flag
// values so secrets, file names, and user text are never recorded.
func SanitizeCommand(args []string) string {
	if len(args) == 0 {
		return "gs"
	}
	parts := []string{"gs"}
	subcmdCount := 0
	skipNextValue := false
	for _, raw := range args {
		arg := strings.TrimSpace(raw)
		if arg == "" {
			continue
		}
		if skipNextValue {
			skipNextValue = false
			continue
		}
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			name, hasEq := arg, false
			if eq := strings.IndexByte(arg, '='); eq >= 0 {
				name = arg[:eq]
				hasEq = true
			}
			parts = append(parts, name)
			if !hasEq && !isKnownBoolFlag(name) {
				skipNextValue = true
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			parts = append(parts, arg)
			if arg == "-m" || arg == "-d" || arg == "-C" || arg == "-n" || arg == "-i" {
				skipNextValue = true
			}
			continue
		}
		// Keep at most the first 2 safe subcommand tokens (letters/digits/-/_).
		if subcmdCount < 2 && isSubcommandToken(arg) {
			parts = append(parts, arg)
			subcmdCount++
		}
	}
	return strings.Join(parts, " ")
}

func isSubcommandToken(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func isKnownBoolFlag(flag string) bool {
	switch flag {
	case "--all", "--yes", "--force", "--quiet", "--verbose", "--debug", "--trace",
		"--insecure", "--non-interactive", "--no-color", "--follow", "--watch",
		"--submit", "--land", "--wait", "--no-watch", "--local-ci", "--no-local-ci",
		"--attach-conversation", "--no-attach-conversation", "--dry-run", "--stdin",
		"--json", "--help", "--version", "--if-changed", "--allow-empty", "--sync",
		"--mine", "--failures", "--reland", "--failed", "--if-missing", "--attach-friction",
		"--local", "--offline", "--queued":
		return true
	default:
		return false
	}
}

// ShouldRecord reports whether a CLI failure represents actionable Gitslice
// CLI/backend friction rather than normal control flow or help/feedback usage.
func ShouldRecord(args []string, errCode string) bool {
	return ShouldRecordError(args, errCode, "")
}

// ShouldRecordError reports whether a CLI failure represents actionable
// Gitslice CLI/backend friction rather than normal user/repo test failures,
// expected config validation errors, transient network/DNS blips, or help usage.
func ShouldRecordError(args []string, errCode, errMsg string) bool {
	if len(args) == 0 {
		return false
	}
	first := strings.ToLower(strings.TrimSpace(args[0]))
	switch first {
	case "feedback", "help", "version", "completion", "__complete":
		return false
	}
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "--version" {
			return false
		}
	}
	code := strings.ToLower(strings.TrimSpace(errCode))
	switch code {
	case "",
		// Normal workflow / auth / control-flow outcomes.
		"nothing_to_change", "not_in_workspace", "no_current_changeset", "no_agent_config",
		"auth_required", "unauthenticated", "not_logged_in",
		"canceled", "user_aborted", "confirmation_required",
		"permission_denied", "forbidden", "not_found", "conflict", "already_exists",
		"approval_required", "unresolved_conflicts", "parent_landed_needs_sync",
		// Expected user/repo test & schema validation failures.
		"workflow_failed", "check_failed", "checks_failed", "ci_failed",
		"invalid_config", "invalid_workflows", "validation_failed",
		"schema_validation_failed", "file_schema_failed",
		// Transient transport / DNS failures.
		"deadline_exceeded", "unavailable", "server_unreachable",
		"network_error", "dns_error", "connection_refused":
		return false
	}
	lowerMsg := strings.ToLower(strings.TrimSpace(errMsg))
	if isTransientTransportMessage(lowerMsg) {
		return false
	}
	// Normal remote check/test failures (e.g. pytest/ruff/vitest exiting non-zero)
	// are repo failures, not gs CLI friction. Keep internal runner errors
	// ("ended with conclusion infra_error" / "status errored") so real runner bugs are still captured.
	if isNormalWorkflowTestFailure(args, lowerMsg) {
		return false
	}
	return true
}

func isTransientTransportMessage(lowerMsg string) bool {
	if lowerMsg == "" {
		return false
	}
	for _, needle := range []string{
		"context deadline exceeded",
		"server misbehaving",
		"no such host",
		"temporary failure in name resolution",
		"connection refused",
		"connection reset by peer",
		"i/o timeout",
		"network is unreachable",
		"tls handshake timeout",
	} {
		if strings.Contains(lowerMsg, needle) {
			return true
		}
	}
	return false
}

func isNormalWorkflowTestFailure(args []string, lowerMsg string) bool {
	if len(args) == 0 || lowerMsg == "" {
		return false
	}
	first := strings.ToLower(strings.TrimSpace(args[0]))
	if first == "ci" {
		return strings.Contains(lowerMsg, "check(s) failed") || strings.Contains(lowerMsg, "checks failed")
	}
	if first == "workflow" || first == "wf" || first == "workflows" {
		// Keep runner/system errors ("infra_error", "status errored"); skip normal test script failures.
		if strings.Contains(lowerMsg, "ended with conclusion failure") ||
			strings.Contains(lowerMsg, "ended with status failed") ||
			strings.Contains(lowerMsg, "did not succeed") {
			return true
		}
	}
	return false
}

// IsMilestoneCommand reports whether args invoked a completion milestone
// command where a one-line session-friction nudge is appropriate.
// Mid-iteration commands like `gs modify` are excluded so nudges surface at
// task-completion milestones rather than interrupting active debugging.
func IsMilestoneCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "push", "land", "submit", "create":
		return true
	}
	if strings.EqualFold(strings.TrimSpace(args[0]), "cs") && len(args) >= 2 {
		switch strings.ToLower(strings.TrimSpace(args[1])) {
		case "create", "submit", "land":
			return true
		}
	}
	return false
}

// RecordError appends one sanitized friction event into configDir/cli_friction.jsonl,
// keeping the file bounded to maxLogEntries.
func RecordError(configDir, workspaceKey string, args []string, errCode, errMsg string, now time.Time) error {
	configDir = strings.TrimSpace(configDir)
	if configDir == "" || !ShouldRecordError(args, errCode, errMsg) {
		return nil
	}
	return appendFrictionEntry(configDir, workspaceKey, SanitizeCommand(args), errCode, errMsg, now)
}

// RecordSuccess updates the workspace's recent-command ring buffer and records
// behavioral UX friction when a sequence of successful commands reveals a
// rough edge (for example, `gs modify -m` immediately followed by `gs cs edit -m`
// to restore an accidentally overwritten title).
func RecordSuccess(configDir, workspaceKey string, args []string, now time.Time) error {
	configDir = strings.TrimSpace(configDir)
	if configDir == "" || len(args) == 0 {
		return nil
	}
	first := strings.ToLower(strings.TrimSpace(args[0]))
	switch first {
	case "feedback", "help", "version", "completion", "__complete":
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cmd := SanitizeCommand(args)
	st := readState(configDir)
	if st.RecentCommands == nil {
		st.RecentCommands = map[string][]recentCommand{}
	}
	cutoff := now.UTC().Add(-behaviorWindow)
	prev := st.RecentCommands[workspaceKey]
	var fresh []recentCommand
	for _, rc := range prev {
		if ts, err := time.Parse(time.RFC3339, rc.Timestamp); err == nil && !ts.Before(cutoff) {
			fresh = append(fresh, rc)
		}
	}

	if code, msg := detectBehavioralFriction(fresh, cmd); code != "" {
		_ = appendFrictionEntry(configDir, workspaceKey, cmd, code, msg, now)
	}

	fresh = append(fresh, recentCommand{
		Timestamp: now.UTC().Format(time.RFC3339),
		Command:   cmd,
	})
	if len(fresh) > maxRecentCommands {
		fresh = fresh[len(fresh)-maxRecentCommands:]
	}
	st.RecentCommands[workspaceKey] = fresh
	return writeState(configDir, st)
}

func detectBehavioralFriction(recent []recentCommand, current string) (code, msg string) {
	if len(recent) == 0 {
		return "", ""
	}
	// Pattern 1: `gs modify -m/--message/--title` followed shortly by
	// `gs cs edit -m/--message/--title` suggests an accidental title overwrite.
	if isChangesetRetitleCommand(current) {
		for i := len(recent) - 1; i >= 0; i-- {
			if isModifyWithMessageCommand(recent[i].Command) {
				return "behavior_title_overwrite", "gs modify -m followed by gs cs edit -m (possible accidental title overwrite)"
			}
		}
	}
	// Pattern 2: `gs workflow run --follow --json` followed by `gs workflow watch`
	// suggests `--follow` did not wait under `--json`.
	if strings.HasPrefix(current, "gs workflow watch") || strings.HasPrefix(current, "gs wf watch") {
		for i := len(recent) - 1; i >= 0; i-- {
			prev := recent[i].Command
			if (strings.HasPrefix(prev, "gs workflow run") || strings.HasPrefix(prev, "gs wf run")) &&
				hasFlagToken(prev, "--follow", "-f") && hasFlagToken(prev, "--json") {
				return "behavior_ignored_flag", "gs workflow run --follow --json followed by gs workflow watch"
			}
		}
	}
	// Pattern 3: `gs validate` / `gs workflow validate` retried switching between
	// `--local` and `--offline`.
	if isValidateCommand(current) && hasFlagToken(current, "--local", "--offline") {
		curHasLocal := hasFlagToken(current, "--local")
		curHasOffline := hasFlagToken(current, "--offline")
		for i := len(recent) - 1; i >= 0; i-- {
			prev := recent[i].Command
			if !isValidateCommand(prev) {
				continue
			}
			if (curHasLocal && hasFlagToken(prev, "--offline")) || (curHasOffline && hasFlagToken(prev, "--local")) {
				return "behavior_flag_mismatch", "retried validate switching between --local and --offline"
			}
		}
	}
	return "", ""
}

func isModifyWithMessageCommand(cmd string) bool {
	return strings.HasPrefix(cmd, "gs modify") && hasFlagToken(cmd, "-m", "--message", "--title")
}

func isChangesetRetitleCommand(cmd string) bool {
	return (strings.HasPrefix(cmd, "gs cs edit") || strings.HasPrefix(cmd, "gs changeset edit")) &&
		hasFlagToken(cmd, "-m", "--message", "--title")
}

func isValidateCommand(cmd string) bool {
	return strings.HasPrefix(cmd, "gs validate") || strings.HasPrefix(cmd, "gs workflow validate") || strings.HasPrefix(cmd, "gs wf validate")
}

func hasFlagToken(cmd string, flags ...string) bool {
	fields := strings.Fields(cmd)
	for _, field := range fields {
		for _, flag := range flags {
			if field == flag {
				return true
			}
		}
	}
	return false
}

func appendFrictionEntry(configDir, workspaceKey, sanitizedCmd, errCode, errMsg string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	entry := Entry{
		Timestamp: now.UTC().Format(time.RFC3339),
		Workspace: workspaceKey,
		Command:   sanitizedCmd,
		ErrorCode: strings.TrimSpace(errCode),
		Message:   scrubMessage(errMsg),
	}
	entries := readEntries(configDir)
	entries = append(entries, entry)
	if len(entries) > maxLogEntries {
		entries = entries[len(entries)-maxLogEntries:]
	}
	return writeEntries(configDir, entries)
}

func scrubMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = strings.TrimSpace(msg[:idx])
	}
	msg = secretmask.New(nil).Mask(msg)
	runes := []rune(msg)
	if len(runes) > maxMessageRunes {
		return string(runes[:maxMessageRunes-1]) + "…"
	}
	return msg
}

// RecentEntries returns friction entries for workspaceKey (or all workspaces
// if workspaceKey is empty) within window.
func RecentEntries(configDir, workspaceKey string, window time.Duration, now time.Time) []Entry {
	if strings.TrimSpace(configDir) == "" {
		return nil
	}
	if window <= 0 {
		window = DefaultWindow
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.UTC().Add(-window)
	all := readEntries(configDir)
	var out []Entry
	for _, e := range all {
		if workspaceKey != "" && e.Workspace != "" && e.Workspace != workspaceKey {
			continue
		}
		ts, err := time.Parse(time.RFC3339, e.Timestamp)
		if err != nil || ts.Before(cutoff) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// PendingSessionFriction returns unprompted recent friction entries for
// workspaceKey if the workspace is outside cooldown.
func PendingSessionFriction(configDir, workspaceKey string, window, cooldown time.Duration, now time.Time) ([]Entry, bool) {
	if strings.TrimSpace(configDir) == "" {
		return nil, false
	}
	if window <= 0 {
		window = DefaultWindow
	}
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	st := readState(configDir)
	var lastPrompt time.Time
	if raw := st.LastPrompted[workspaceKey]; raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			lastPrompt = parsed
			if now.UTC().Sub(lastPrompt) < cooldown {
				return nil, false
			}
		}
	}
	recent := RecentEntries(configDir, workspaceKey, window, now)
	var pending []Entry
	for _, e := range recent {
		ts, err := time.Parse(time.RFC3339, e.Timestamp)
		if err != nil {
			continue
		}
		if !lastPrompt.IsZero() && !ts.After(lastPrompt) {
			continue
		}
		pending = append(pending, e)
	}
	return pending, len(pending) > 0
}

// MarkPrompted records that a reflection nudge was emitted for workspaceKey.
func MarkPrompted(configDir, workspaceKey string, now time.Time) error {
	if strings.TrimSpace(configDir) == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	st := readState(configDir)
	if st.LastPrompted == nil {
		st.LastPrompted = map[string]string{}
	}
	st.LastPrompted[workspaceKey] = now.UTC().Format(time.RFC3339)
	return writeState(configDir, st)
}

// ClearWorkspace removes stored friction entries for workspaceKey after
// feedback has been submitted.
func ClearWorkspace(configDir, workspaceKey string) error {
	if strings.TrimSpace(configDir) == "" {
		return nil
	}
	all := readEntries(configDir)
	if len(all) == 0 {
		return nil
	}
	var kept []Entry
	for _, e := range all {
		if workspaceKey != "" && e.Workspace != workspaceKey {
			kept = append(kept, e)
		}
	}
	return writeEntries(configDir, kept)
}

// FormatNudge formats a concise one-line reflection prompt for agents/users.
func FormatNudge(entries []Entry, mode string) string {
	if len(entries) == 0 {
		return ""
	}
	cmds := uniqueCommands(entries, 3)
	cmdList := strings.Join(cmds, ", ")
	hasBehavior := false
	for _, e := range entries {
		if strings.HasPrefix(e.ErrorCode, "behavior_") {
			hasBehavior = true
			break
		}
	}
	noun := "gs CLI error"
	if hasBehavior {
		noun = "gs friction signal"
	}
	countLabel := fmt.Sprintf("%d %s", len(entries), noun)
	if len(entries) != 1 {
		countLabel += "s"
	}
	if mode == ModeAuto {
		return fmt.Sprintf(
			"[gs feedback] %s in this session (%s). Reflect briefly: if this was a Gitslice bug or UX rough edge (not a repo/user error), send concise feedback with `gs feedback --category bug --attach-friction \"<summary>\"`.",
			countLabel, cmdList,
		)
	}
	return fmt.Sprintf(
		"[gs feedback] %s in this session (%s). If you hit a Gitslice bug or UX gap, run `gs feedback --category bug --attach-friction \"<summary>\"` (or `gs config set feedback_prompt off` to silence).",
		countLabel, cmdList,
	)
}

// SummarizeForContext builds a compact single-line summary suitable for
// `gs feedback --attach-friction` context metadata.
func SummarizeForContext(entries []Entry) string {
	if len(entries) == 0 {
		return ""
	}
	seen := map[string]int{}
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		key := e.Command
		if e.ErrorCode != "" {
			key += " [" + e.ErrorCode + "]"
		}
		if seen[key] == 0 {
			order = append(order, key)
		}
		seen[key]++
	}
	if len(order) > 5 {
		order = order[len(order)-5:]
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		if seen[k] > 1 {
			parts = append(parts, fmt.Sprintf("%s x%d", k, seen[k]))
		} else {
			parts = append(parts, k)
		}
	}
	return strings.Join(parts, "; ")
}

func uniqueCommands(entries []Entry, limit int) []string {
	seen := map[string]bool{}
	var out []string
	for i := len(entries) - 1; i >= 0; i-- {
		c := "`" + entries[i].Command + "`"
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func readEntries(configDir string) []Entry {
	f, err := os.Open(filepath.Join(configDir, logFileName))
	if err != nil {
		return nil
	}
	defer f.Close()
	var entries []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 256*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Entry
		if json.Unmarshal([]byte(line), &e) == nil && e.Command != "" {
			entries = append(entries, e)
		}
	}
	return entries
}

func writeEntries(configDir string, entries []Entry) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(configDir, logFileName)
	var b strings.Builder
	for _, e := range entries {
		raw, err := json.Marshal(e)
		if err != nil {
			continue
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readState(configDir string) promptState {
	raw, err := os.ReadFile(filepath.Join(configDir, stateFileName))
	if err != nil {
		return promptState{}
	}
	var st promptState
	if json.Unmarshal(raw, &st) != nil {
		return promptState{}
	}
	return st
}

func writeState(configDir string, st promptState) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	path := filepath.Join(configDir, stateFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

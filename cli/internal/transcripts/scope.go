package transcripts

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const defaultAutoDiscoveryMaxAge = 24 * time.Hour

// ExtractOptions controls how a scoped conversation slice is discovered and
// extracted for a changeset patchset.
type ExtractOptions struct {
	WorkspaceRoot  string
	CWD            string
	Harness        string
	TranscriptPath string
	Mode           string // "messages" (default) or "full"
	FromCursor     string // optional explicit start event ID
	AffectedPaths  []string
	// HomeDir overrides os.UserHomeDir() for deterministic testing.
	HomeDir string
	// MaxAutoDiscoveryAge caps how old a non-exact auto-discovered transcript
	// may be (defaults to 24h when <= 0).
	MaxAutoDiscoveryAge time.Duration
	// Now overrides time.Now for deterministic testing.
	Now func() time.Time
}

// ExtractScopedSlice locates the active harness transcript, parses it, slices
// strictly to the turns that produced the current workspace/changeset edits,
// normalizes paths, and scrubs secrets.
func ExtractScopedSlice(opts ExtractOptions) (*ScopedSlice, error) {
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "messages"
	}
	if mode != "messages" && mode != "full" {
		return nil, fmt.Errorf("unsupported conversation mode %q (want messages or full)", mode)
	}
	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	wsRoot := opts.WorkspaceRoot
	if wsRoot == "" {
		wsRoot = opts.CWD
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxAge := opts.MaxAutoDiscoveryAge
	if maxAge <= 0 {
		maxAge = defaultAutoDiscoveryMaxAge
	}

	cursors, _ := LoadWorkspaceCursors(wsRoot)
	harness := NormalizeHarness(firstNonEmpty(opts.Harness, os.Getenv("GS_CONVERSATION_HARNESS")))
	transcriptPath := strings.TrimSpace(firstNonEmpty(opts.TranscriptPath, os.Getenv("GS_TRANSCRIPT_PATH")))

	extractFrom := func(h, p string, sc *SessionCursor, requireRelevant bool) (*ScopedSlice, error) {
		var floor *CursorPoint
		if sc != nil && !sc.Floor.isEmpty() {
			floor = sc.Floor
		}
		session, err := parseTranscriptWithFloor(h, p, floor)
		if err != nil {
			return nil, err
		}
		if sc != nil {
			if session.HarnessVersion == "" && sc.HarnessVersion != "" {
				session.HarnessVersion = sc.HarnessVersion
			}
			if session.ExternalSessionID == "" && sc.SessionID != "" {
				session.ExternalSessionID = sc.SessionID
			}
		}
		if cursors != nil && sc == nil {
			sc = cursors.FindSession(session.Harness, session.ExternalSessionID, session.TranscriptPath)
		}
		scopedTurns, startCursor, endCursor, endLine, endTS := sliceTurnsForChangeset(
			session.Turns,
			sc,
			opts.FromCursor,
			wsRoot,
			opts.AffectedPaths,
			requireRelevant,
		)
		if len(scopedTurns) == 0 {
			return nil, fmt.Errorf("no conversation turns found for this changeset in %s session %s", session.Harness, session.ExternalSessionID)
		}

		return finalizeScopedSlice(session, scopedTurns, mode, wsRoot, startCursor, endCursor, endLine, endTS), nil
	}

	// Priority 1: Explicit transcript path (flag or GS_TRANSCRIPT_PATH).
	if transcriptPath != "" {
		if harness == "" {
			harness = detectHarnessFromPath(transcriptPath)
		}
		var sc *SessionCursor
		if cursors != nil {
			sc = cursors.FindSession(harness, "", transcriptPath)
		}
		return extractFrom(harness, transcriptPath, sc, false)
	}

	// Priority 2: Workspace cursor recorded by harness hooks.
	// If the user did not pin a harness and the previously active cursor's
	// transcript is missing or already exhausted (e.g. user switched harnesses),
	// fall through to Priority 3 instead of staying wedged on the old harness.
	var cursorErr error
	if cursors != nil {
		if sc := cursors.ActiveSession(); sc != nil && sc.TranscriptPath != "" {
			if harness == "" || sc.Harness == harness {
				out, err := extractFrom(sc.Harness, sc.TranscriptPath, sc, false)
				if err == nil {
					return out, nil
				}
				if harness != "" {
					return nil, err
				}
				cursorErr = err
			}
		}
	}

	// Priority 3: Zero-hook auto-discovery via env vars + recent workspace match.
	hits, staleSkipped, err := discoverActiveTranscriptCandidates(harness, wsRoot, opts.CWD, homeDir, nowFn(), maxAge)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		if cursorErr != nil && staleSkipped == 0 {
			return nil, cursorErr
		}
		if harness != "" {
			if staleSkipped > 0 {
				return nil, fmt.Errorf("no recent %s transcript found for workspace %s (skipped %d stale session(s) older than %s; pass --transcript <path> or set GS_TRANSCRIPT_PATH)", harness, wsRoot, staleSkipped, maxAge)
			}
			return nil, fmt.Errorf("no active %s transcript found for workspace %s (pass --transcript <path>, set GS_TRANSCRIPT_PATH, or install hooks via gs workspace agent-setup)", harness, wsRoot)
		}
		if staleSkipped > 0 {
			return nil, fmt.Errorf("no recent active agent transcript found for workspace %s (skipped %d stale session(s) older than %s; pass --conversation-harness and --transcript or set GS_TRANSCRIPT_PATH)", wsRoot, staleSkipped, maxAge)
		}
		return nil, fmt.Errorf("no active agent transcript found for workspace %s (pass --transcript <path>, set GS_TRANSCRIPT_PATH, or install hooks via gs workspace agent-setup)", wsRoot)
	}

	explicitSelection := harness != "" || strings.TrimSpace(opts.FromCursor) != ""
	var checkedHarnesses []string
	var lastErr error
	for _, h := range hits {
		var sc *SessionCursor
		if cursors != nil {
			sc = cursors.FindSession(h.harness, "", h.path)
		}
		requireRelevant := !h.exact && !explicitSelection && len(opts.AffectedPaths) > 0
		out, extractErr := extractFrom(h.harness, h.path, sc, requireRelevant)
		if extractErr == nil {
			return out, nil
		}
		checkedHarnesses = append(checkedHarnesses, h.harness)
		lastErr = extractErr
	}
	if !explicitSelection && len(opts.AffectedPaths) > 0 && len(checkedHarnesses) > 0 {
		return nil, fmt.Errorf("no recent coding-agent transcript matched files in this changeset (checked: %s; pass --conversation-harness or --transcript to attach explicitly)", strings.Join(checkedHarnesses, ", "))
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no active agent transcript found for workspace %s", wsRoot)
}

func finalizeScopedSlice(
	session *SessionTranscript,
	scopedTurns []Turn,
	mode, wsRoot, startCursor, endCursor string,
	endLine int,
	endTS string,
) *ScopedSlice {
	// Normalize tool paths relative to workspace root and aggregate metadata.
	var models []string
	seenModels := map[string]bool{}
	var totalIn, totalOut int64
	for i := range scopedTurns {
		t := &scopedTurns[i]
		if t.Provider == "" && t.Model != "" {
			t.Provider = inferProvider(t.Model)
		}
		if t.Model != "" && !seenModels[t.Model] {
			seenModels[t.Model] = true
			models = append(models, t.Model)
		}
		totalIn += max(t.InputTokens, int64(0))
		totalOut += max(t.OutputTokens, int64(0))
		for j := range t.ToolCalls {
			if t.ToolCalls[j].Path != "" {
				t.ToolCalls[j].Path = normalizeToolPath(t.ToolCalls[j].Path, wsRoot)
			}
		}
	}

	out := &ScopedSlice{
		Harness:           session.Harness,
		HarnessVersion:    session.HarnessVersion,
		ExternalSessionID: session.ExternalSessionID,
		TranscriptPath:    session.TranscriptPath,
		Mode:              mode,
		StartCursor:       startCursor,
		EndCursor:         endCursor,
		EndLine:           endLine,
		EndTimestamp:      endTS,
		Models:            models,
		InputTokens:       totalIn,
		OutputTokens:      totalOut,
		Turns:             scopedTurns,
	}
	out.Redact()
	return out
}

func parseTranscript(harness, transcriptPath string) (*SessionTranscript, error) {
	return parseTranscriptWithFloor(harness, transcriptPath, nil)
}

func parseTranscriptWithFloor(harness, transcriptPath string, floor *CursorPoint) (*SessionTranscript, error) {
	switch NormalizeHarness(harness) {
	case HarnessClaude:
		return parseClaudeTranscriptWithFloor(transcriptPath, floor)
	case HarnessCodex:
		return parseCodexTranscriptWithFloor(transcriptPath, floor)
	case HarnessCursor:
		return parseCursorTranscriptWithFloor(transcriptPath, floor)
	case HarnessOpenCode:
		return parseOpenCodeTranscript(transcriptPath)
	case HarnessAGY:
		return parseAntigravityTranscriptWithFloor(transcriptPath, floor)
	default:
		return nil, fmt.Errorf("unsupported harness %q (supported: %s)", harness, strings.Join(SupportedHarnesses, ", "))
	}
}

func detectHarnessFromPath(path string) string {
	lower := strings.ToLower(filepath.ToSlash(path))
	switch {
	case strings.Contains(lower, "/.claude/"):
		return HarnessClaude
	case strings.Contains(lower, "/.codex/"), strings.Contains(filepath.Base(lower), "rollout-"):
		return HarnessCodex
	case strings.Contains(lower, "/.cursor/"), strings.Contains(lower, "agent-transcripts"):
		return HarnessCursor
	case strings.Contains(lower, "/opencode/"):
		return HarnessOpenCode
	case strings.Contains(lower, "/antigravity/"), strings.Contains(lower, "/antigravity-cli/"), strings.Contains(lower, "/jetski/"), strings.Contains(lower, "/brain/"):
		return HarnessAGY
	default:
		return HarnessClaude
	}
}

type discoveredTranscriptHit struct {
	harness string
	path    string
	mtime   int64
	exact   bool
}

func discoverActiveTranscriptCandidates(preferredHarness, wsRoot, cwd, homeDir string, now time.Time, maxAge time.Duration) ([]discoveredTranscriptHit, int, error) {
	candidates := SupportedHarnesses
	if preferredHarness != "" {
		candidates = []string{preferredHarness}
	}

	var hits []discoveredTranscriptHit
	staleSkipped := 0

	consider := func(harness, path string, exact bool) {
		if path == "" {
			return
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			return
		}
		if !exact && maxAge > 0 && now.Sub(info.ModTime()) > maxAge {
			staleSkipped++
			return
		}
		hits = append(hits, discoveredTranscriptHit{
			harness: harness,
			path:    path,
			mtime:   info.ModTime().UnixNano(),
			exact:   exact,
		})
	}

	for _, h := range candidates {
		switch h {
		case HarnessClaude:
			p, exact := discoverClaudeTranscript(wsRoot, cwd, homeDir)
			consider(h, p, exact)
		case HarnessCodex:
			p, exact := discoverCodexTranscript(wsRoot, cwd, homeDir)
			consider(h, p, exact)
		case HarnessCursor:
			p, exact := discoverCursorTranscript(wsRoot, cwd, homeDir)
			consider(h, p, exact)
		case HarnessOpenCode:
			p, exact := discoverOpenCodeTranscript(wsRoot, cwd, homeDir)
			consider(h, p, exact)
		case HarnessAGY:
			p, exact := discoverAntigravityTranscript(wsRoot, cwd, homeDir)
			consider(h, p, exact)
		}
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].exact != hits[j].exact {
			return hits[i].exact
		}
		return hits[i].mtime > hits[j].mtime
	})
	return hits, staleSkipped, nil
}

// sliceTurnsForChangeset strictly bounds turns to ONLY the segment that
// generated the current changeset/patchset:
//  1. Drops every turn at or before the workspace Floor (prior features).
//  2. Starts at explicit FromCursor, or hook-pinned ChangesetStart, or (without
//     hooks) the user prompt immediately preceding the earliest workspace edit.
//  3. Drops interleaved turns whose tool calls exclusively modified files
//     outside this workspace.
func sliceTurnsForChangeset(
	turns []Turn,
	cursor *SessionCursor,
	explicitFromCursor string,
	wsRoot string,
	affectedPaths []string,
	requireRelevant bool,
) ([]Turn, string, string, int, string) {
	if len(turns) == 0 {
		return nil, "", "", 0, ""
	}

	// Step 1: Apply floor boundary (strictly exclude everything from prior features).
	floorIdx := -1
	if cursor != nil && !cursor.Floor.isEmpty() {
		floorIdx = findCursorIndex(turns, cursor.Floor)
	}
	afterFloor := turns
	if floorIdx >= 0 {
		if floorIdx+1 >= len(turns) {
			return nil, "", "", 0, ""
		}
		afterFloor = turns[floorIdx+1:]
	}

	// Step 2: Determine start index within afterFloor.
	startIdx := -1
	if explicit := strings.TrimSpace(explicitFromCursor); explicit != "" {
		for i, t := range afterFloor {
			if (t.EventID != "" && t.EventID == explicit) ||
				(t.LineOffset > 0 && fmt.Sprintf("line:%d", t.LineOffset) == explicit) {
				startIdx = i
				break
			}
		}
	}
	if startIdx < 0 && cursor != nil && !cursor.ChangesetStart.isEmpty() {
		idx := findCursorIndex(afterFloor, cursor.ChangesetStart)
		if idx >= 0 {
			// Walk back if cursor landed on a non-user turn inside the initiating prompt.
			startIdx = walkBackToUserTurn(afterFloor, idx)
		}
	}
	if startIdx < 0 {
		// Zero-hook deterministic scoping: find earliest turn touching affectedPaths
		// or writing inside wsRoot, then walk back to its initiating user prompt.
		if editIdx := findEarliestRelevantEditTurn(afterFloor, wsRoot, affectedPaths); editIdx >= 0 {
			startIdx = walkBackToUserTurn(afterFloor, editIdx)
		}
	}
	if startIdx < 0 && requireRelevant {
		// For heuristic cross-harness auto-discovery, also allow shell-only
		// sessions that explicitly reference an affected file path/basename in
		// their tool summaries or messages, but refuse completely unrelated
		// conversations instead of blindly uploading the last user turn.
		if mentionIdx := findEarliestAffectedMentionTurn(afterFloor, affectedPaths); mentionIdx >= 0 {
			startIdx = walkBackToUserTurn(afterFloor, mentionIdx)
		} else {
			return nil, "", "", 0, ""
		}
	}
	if startIdx < 0 {
		// Fallback when no file tool calls are logged (e.g. shell-only edits):
		// if a floor was set, take from the first user turn after floor;
		// otherwise take only from the most recent user turn so we never
		// accidentally upload an entire long multi-feature session.
		if floorIdx >= 0 {
			startIdx = firstUserTurnIndex(afterFloor)
		} else {
			startIdx = lastUserTurnIndex(afterFloor)
		}
	}
	if startIdx < 0 {
		startIdx = 0
	}

	window := afterFloor[startIdx:]

	// Step 3: Filter out interleaved turns whose tool calls exclusively modified
	// files outside this workspace (e.g. user worked on two repos in one session).
	filtered := make([]Turn, 0, len(window))
	for _, t := range window {
		if isPurelyExternalEditTurn(t, wsRoot, affectedPaths) {
			continue
		}
		filtered = append(filtered, t)
	}
	if len(filtered) == 0 {
		filtered = window
	}

	first := filtered[0]
	last := filtered[len(filtered)-1]
	startCur := firstNonEmpty(first.EventID, fmt.Sprintf("line:%d", first.LineOffset))
	endCur := firstNonEmpty(last.EventID, fmt.Sprintf("line:%d", last.LineOffset))
	return filtered, startCur, endCur, last.LineOffset, last.Timestamp
}

func findCursorIndex(turns []Turn, pt *CursorPoint) int {
	if pt == nil {
		return -1
	}
	if pt.EventID != "" {
		for i, t := range turns {
			if t.EventID == pt.EventID {
				return i
			}
		}
	}
	if pt.Line > 0 {
		best := -1
		for i, t := range turns {
			if t.LineOffset > 0 && t.LineOffset <= pt.Line {
				best = i
			}
		}
		if best >= 0 {
			return best
		}
	}
	if pt.Timestamp != "" {
		best := -1
		for i, t := range turns {
			if t.Timestamp != "" && t.Timestamp <= pt.Timestamp {
				best = i
			}
		}
		return best
	}
	return -1
}

func walkBackToUserTurn(turns []Turn, idx int) int {
	for i := idx; i >= 0; i-- {
		if turns[i].Role == "user" {
			return i
		}
	}
	return idx
}

func firstUserTurnIndex(turns []Turn) int {
	for i, t := range turns {
		if t.Role == "user" {
			return i
		}
	}
	return 0
}

func lastUserTurnIndex(turns []Turn) int {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "user" {
			return i
		}
	}
	return 0
}

func findEarliestRelevantEditTurn(turns []Turn, wsRoot string, affectedPaths []string) int {
	normAffected := make([]string, 0, len(affectedPaths))
	for _, p := range affectedPaths {
		trimmed := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "/")
		if trimmed != "" {
			normAffected = append(normAffected, trimmed)
		}
	}
	matchesAffected := func(rawPath string) bool {
		if rawPath == "" || len(normAffected) == 0 {
			return false
		}
		norm := strings.TrimPrefix(normalizeToolPath(rawPath, wsRoot), "/")
		for _, aff := range normAffected {
			if norm == aff || strings.HasSuffix(norm, "/"+aff) || strings.HasSuffix(aff, "/"+norm) {
				return true
			}
		}
		return false
	}

	// Prefer a write tool touching one of the changeset's affected paths.
	for i, t := range turns {
		for _, tc := range t.ToolCalls {
			if tc.IsWrite && matchesAffected(tc.Path) {
				return i
			}
		}
	}
	// Next, any write tool inside wsRoot.
	for i, t := range turns {
		for _, tc := range t.ToolCalls {
			if tc.IsWrite && pathUnderRoot(tc.Path, wsRoot) {
				return i
			}
		}
	}
	// Next, any tool referencing an affected path.
	for i, t := range turns {
		for _, tc := range t.ToolCalls {
			if matchesAffected(tc.Path) {
				return i
			}
		}
	}
	return -1
}

func isPurelyExternalEditTurn(t Turn, wsRoot string, affectedPaths []string) bool {
	if wsRoot == "" || len(t.ToolCalls) == 0 {
		return false
	}
	hasWrite := false
	for _, tc := range t.ToolCalls {
		if !tc.IsWrite || tc.Path == "" {
			continue
		}
		hasWrite = true
		if pathUnderRoot(tc.Path, wsRoot) {
			return false
		}
		norm := strings.TrimPrefix(filepath.ToSlash(tc.Path), "/")
		for _, aff := range affectedPaths {
			trimmed := strings.TrimPrefix(filepath.ToSlash(aff), "/")
			if trimmed != "" && (norm == trimmed || strings.HasSuffix(norm, "/"+trimmed)) {
				return false
			}
		}
	}
	return hasWrite && strings.TrimSpace(t.Content) == ""
}

func findEarliestAffectedMentionTurn(turns []Turn, affectedPaths []string) int {
	var needles []string
	seen := map[string]bool{}
	addNeedle := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		needles = append(needles, s)
	}
	for _, raw := range affectedPaths {
		trimmed := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "/")
		if trimmed == "" {
			continue
		}
		addNeedle(trimmed)
		// Strip slice prefix (e.g. "gitslice/src/foo.go" -> "src/foo.go").
		if _, rest, ok := strings.Cut(trimmed, "/"); ok && rest != "" {
			addNeedle(rest)
		}
		base := filepath.Base(trimmed)
		if len(base) >= 5 && strings.Contains(base, ".") {
			addNeedle(base)
		}
	}
	if len(needles) == 0 {
		return -1
	}
	containsNeedle := func(text string) bool {
		if text == "" {
			return false
		}
		for _, n := range needles {
			if strings.Contains(text, n) {
				return true
			}
		}
		return false
	}
	for i, t := range turns {
		for _, tc := range t.ToolCalls {
			if containsNeedle(tc.Path) || containsNeedle(tc.Summary) {
				return i
			}
		}
		if containsNeedle(t.Content) {
			return i
		}
	}
	return -1
}

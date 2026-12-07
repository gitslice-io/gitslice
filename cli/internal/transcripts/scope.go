package transcripts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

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

	cursors, _ := LoadWorkspaceCursors(wsRoot)
	var sessionCursor *SessionCursor

	harness := NormalizeHarness(opts.Harness)
	transcriptPath := strings.TrimSpace(opts.TranscriptPath)

	// Priority 1: Explicit transcript path.
	if transcriptPath != "" {
		if harness == "" {
			harness = detectHarnessFromPath(transcriptPath)
		}
		if cursors != nil {
			sessionCursor = cursors.FindSession(harness, "", transcriptPath)
		}
	} else {
		// Priority 2: Workspace cursor recorded by harness hooks.
		if cursors != nil {
			if sc := cursors.ActiveSession(); sc != nil {
				if harness == "" || sc.Harness == harness {
					sessionCursor = sc
					harness = sc.Harness
					transcriptPath = sc.TranscriptPath
				}
			}
		}
		// Priority 3: Zero-hook auto-discovery via env vars + workspace/cwd match.
		if transcriptPath == "" {
			discoveredHarness, discoveredPath, err := discoverActiveTranscript(harness, wsRoot, opts.CWD, homeDir)
			if err != nil {
				return nil, err
			}
			harness = discoveredHarness
			transcriptPath = discoveredPath
			if cursors != nil {
				sessionCursor = cursors.FindSession(harness, "", transcriptPath)
			}
		}
	}

	session, err := parseTranscript(harness, transcriptPath)
	if err != nil {
		return nil, err
	}
	if sessionCursor != nil && session.HarnessVersion == "" && sessionCursor.HarnessVersion != "" {
		session.HarnessVersion = sessionCursor.HarnessVersion
	}
	if cursors != nil && sessionCursor == nil {
		sessionCursor = cursors.FindSession(session.Harness, session.ExternalSessionID, session.TranscriptPath)
	}

	scopedTurns, startCursor, endCursor, endLine, endTS := sliceTurnsForChangeset(
		session.Turns,
		sessionCursor,
		opts.FromCursor,
		wsRoot,
		opts.AffectedPaths,
	)
	if len(scopedTurns) == 0 {
		return nil, fmt.Errorf("no conversation turns found for this changeset in %s session %s", session.Harness, session.ExternalSessionID)
	}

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
	return out, nil
}

func parseTranscript(harness, transcriptPath string) (*SessionTranscript, error) {
	switch NormalizeHarness(harness) {
	case HarnessClaude:
		return parseClaudeTranscript(transcriptPath)
	case HarnessCodex:
		return parseCodexTranscript(transcriptPath)
	case HarnessCursor:
		return parseCursorTranscript(transcriptPath)
	case HarnessOpenCode:
		return parseOpenCodeTranscript(transcriptPath)
	case HarnessAGY:
		return parseAntigravityTranscript(transcriptPath)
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
	case strings.Contains(lower, "/antigravity/"), strings.Contains(lower, "/brain/"):
		return HarnessAGY
	default:
		return HarnessClaude
	}
}

func discoverActiveTranscript(preferredHarness, wsRoot, cwd, homeDir string) (string, string, error) {
	candidates := SupportedHarnesses
	if preferredHarness != "" {
		candidates = []string{preferredHarness}
	}

	type hit struct {
		harness string
		path    string
		mtime   int64
		exact   bool
	}
	var best *hit

	consider := func(harness, path string, exact bool) {
		if path == "" {
			return
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			return
		}
		mt := info.ModTime().UnixNano()
		if best == nil || (exact && !best.exact) || (exact == best.exact && mt > best.mtime) {
			best = &hit{harness: harness, path: path, mtime: mt, exact: exact}
		}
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

	if best == nil {
		if preferredHarness != "" {
			return "", "", fmt.Errorf("no active %s transcript found for workspace %s (pass --transcript <path> or install hooks via gs workspace agent-setup)", preferredHarness, wsRoot)
		}
		return "", "", fmt.Errorf("no active agent transcript found for workspace %s (pass --harness and --transcript, or install hooks via gs workspace agent-setup)", wsRoot)
	}
	return best.harness, best.path, nil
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

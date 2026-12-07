package workspace

import (
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transcripts"
	"gitslice.io/gitslice/cli/internal/workspace"
)

const maxHookStdinBytes = 1 << 20 // 1 MiB cap so hooks stay fast and bounded.

// RunAgentHook handles `gs workspace agent-hook <harness> <event>`.
// It reads an optional JSON hook payload from stdin, updates the local
// workspace transcript cursor (.gs/transcript_cursor.json), and fails open
// (always returning nil) so coding-agent lifecycle hooks never block the user.
func RunAgentHook(app clibase.App, opts clibase.Options, harness, event string) error {
	var raw []byte
	if stdin := app.Stdin(); stdin != nil && !clibase.IsTerminal(stdin) {
		raw, _ = io.ReadAll(io.LimitReader(stdin, maxHookStdinBytes))
	}
	wsRoot, err := workspace.FindRoot(app.Cwd())
	if err == nil && strings.TrimSpace(wsRoot) != "" {
		_ = transcripts.RecordHookEvent(wsRoot, harness, event, raw)
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"ok": true})
	}
	// Harnesses such as Claude Code and Cursor accept empty stdout or `{}`.
	// Emit nothing in default text mode so hooks stay completely silent.
	return nil
}

package workspace

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/friction"
	"gitslice.io/gitslice/cli/internal/transcripts"
	"gitslice.io/gitslice/cli/internal/workspace"
)

const maxHookStdinBytes = 1 << 20 // 1 MiB cap so hooks stay fast and bounded.

// RunAgentHook handles `gs workspace agent-hook <harness> <event>`.
// It reads an optional JSON hook payload from stdin, updates the local
// workspace transcript cursor (.gs/transcript_cursor.json), and fails open
// (always returning nil) so coding-agent lifecycle hooks never block the user.
// On `stop`, if unprompted gs CLI friction occurred during the session and
// feedback_prompt is not "off", it emits a one-line reflection prompt.
func RunAgentHook(app clibase.App, opts clibase.Options, harness, event string) error {
	var raw []byte
	if stdin := app.Stdin(); stdin != nil && !clibase.IsTerminal(stdin) {
		raw, _ = io.ReadAll(io.LimitReader(stdin, maxHookStdinBytes))
	}
	wsRoot, err := workspace.FindRoot(app.Cwd())
	if err == nil && strings.TrimSpace(wsRoot) != "" {
		_ = transcripts.RecordHookEvent(wsRoot, harness, event, raw)
	}

	var feedbackNudge string
	if strings.EqualFold(strings.TrimSpace(event), "stop") && !friction.IsSuppressed(app.Getenv(friction.SuppressEnvVar)) {
		cfg, _ := app.ReadPartialUserConfig()
		mode := friction.EffectiveMode(app.Getenv("GITSLICE_FEEDBACK_PROMPT"), cfg.FeedbackPrompt)
		if mode != friction.ModeOff {
			if cfgPath := app.UserConfigPath(); cfgPath != "" {
				wsLabel := ""
				if ws, werr := app.ReadWorkspaceConfig(); werr == nil && ws.Account != "" {
					wsLabel = ws.Account + "/" + ws.Slice
				}
				configDir := filepath.Dir(cfgPath)
				wsKey := friction.WorkspaceKey(wsLabel, app.Cwd())
				now := time.Now()
				if entries, ok := friction.PendingSessionFriction(configDir, wsKey, friction.DefaultWindow, friction.DefaultCooldown, now); ok {
					_ = friction.MarkPrompted(configDir, wsKey, now)
					feedbackNudge = friction.FormatNudge(entries, mode)
				}
			}
		}
	}

	if opts.JSONOutput() {
		payload := map[string]any{"ok": true}
		if feedbackNudge != "" {
			payload["feedback_prompt"] = feedbackNudge
		}
		return app.WriteJSONOutput(opts, payload)
	}
	if !opts.Quiet && feedbackNudge != "" {
		fmt.Fprintln(app.Stdout(), feedbackNudge)
	}
	// When there is no pending friction, emit nothing so hooks stay silent.
	return nil
}

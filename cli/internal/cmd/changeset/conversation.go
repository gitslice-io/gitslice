package changeset

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transcripts"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// ConversationAttachOptions configures optional agent-conversation attachment
// during `gs create`, `gs modify`, `gs cs create`, and `gs cs update`.
type ConversationAttachOptions struct {
	Attach         bool
	NoAttach       bool
	Harness        string
	TranscriptPath string
	Mode           string
	FromCursor     string
}

// AddConversationFlags registers agent conversation attachment flags on cmd.
func (o *ConversationAttachOptions) AddFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&o.Attach, "attach-conversation", false, "attach the scoped coding-agent conversation slice that generated this patchset")
	cmd.Flags().BoolVar(&o.NoAttach, "no-attach-conversation", false, "skip attaching an agent conversation even when attach_conversation is enabled in config")
	cmd.Flags().StringVar(&o.Harness, "conversation-harness", "", "override coding-agent harness (claude, codex, cursor, opencode, agy)")
	cmd.Flags().StringVar(&o.TranscriptPath, "transcript", "", "explicit path to the coding-agent session transcript file or directory")
	cmd.Flags().StringVar(&o.Mode, "conversation-mode", "", "conversation capture verbosity: messages (default) or full")
	cmd.Flags().StringVar(&o.FromCursor, "from-cursor", "", "explicit starting event ID inside the session transcript")
}

// Validate rejects conflicting conversation flags.
func (o ConversationAttachOptions) Validate() error {
	if o.Attach && o.NoAttach {
		return clibase.UserError("invalid_args", "use --attach-conversation or --no-attach-conversation, not both", "")
	}
	if h := strings.TrimSpace(o.Harness); h != "" && transcripts.NormalizeHarness(h) == "" {
		return clibase.UserError("invalid_args", fmt.Sprintf("unsupported harness %q", h), "Use claude, codex, cursor, opencode, or agy.")
	}
	if m := strings.ToLower(strings.TrimSpace(o.Mode)); m != "" && m != "messages" && m != "full" {
		return clibase.UserError("invalid_args", fmt.Sprintf("unsupported conversation mode %q", o.Mode), "Use --conversation-mode messages or --conversation-mode full.")
	}
	return nil
}

// ExplicitlyRequested reports whether the caller explicitly asked to attach a
// conversation via flags.
func (o ConversationAttachOptions) ExplicitlyRequested() bool {
	return o.Attach || strings.TrimSpace(o.TranscriptPath) != "" || strings.TrimSpace(o.FromCursor) != ""
}

// AttachConversationOutput is the structured output of `gs cs attach-conversation`
// and the nested conversation summary on `ChangesetOutput`.
type AttachConversationOutput struct {
	ChangesetID       string   `json:"changeset_id"`
	PatchsetID        string   `json:"patchset_id"`
	PatchsetNumber    int64    `json:"patchset_number,omitempty"`
	Harness           string   `json:"harness"`
	HarnessVersion    string   `json:"harness_version,omitempty"`
	ExternalSessionID string   `json:"external_session_id,omitempty"`
	Mode              string   `json:"mode"`
	TurnCount         int32    `json:"turn_count"`
	ModelsUsed        []string `json:"models_used,omitempty"`
	StartCursor       string   `json:"start_cursor,omitempty"`
	EndCursor         string   `json:"end_cursor,omitempty"`
	TotalInputTokens  int64    `json:"total_input_tokens,omitempty"`
	TotalOutputTokens int64    `json:"total_output_tokens,omitempty"`
	Redacted          bool     `json:"redacted"`
	DryRun            bool     `json:"dry_run,omitempty"`
	TranscriptPath    string   `json:"transcript_path,omitempty"`
	WebURL            string   `json:"web_url,omitempty"`
}

// RunAttachConversation extracts the strictly scoped coding-agent conversation
// slice for a changeset patchset and attaches it (or previews it on --dry-run).
func RunAttachConversation(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	requestedID string,
	patchsetSelector string,
	harness string,
	transcriptPath string,
	mode string,
	fromCursor string,
	fromStdin bool,
	dryRun bool,
	ifMissing ...bool,
) error {
	skipIfAttached := len(ifMissing) > 0 && ifMissing[0]
	if fromStdin && strings.TrimSpace(transcriptPath) != "" {
		return clibase.UserError("invalid_args", "use --from-stdin or --transcript, not both", "")
	}
	if fromStdin && strings.TrimSpace(fromCursor) != "" {
		return clibase.UserError("invalid_args", "use --from-stdin or --from-cursor, not both", "")
	}
	if !fromStdin {
		if h := strings.TrimSpace(harness); h != "" && transcripts.NormalizeHarness(h) == "" {
			return clibase.UserError("invalid_args", fmt.Sprintf("unsupported harness %q", h), "Use claude, codex, cursor, opencode, or agy.")
		}
	}
	if m := strings.ToLower(strings.TrimSpace(mode)); m != "" && m != "messages" && m != "full" {
		return clibase.UserError("invalid_args", fmt.Sprintf("unsupported conversation mode %q", mode), "Use --mode messages or --mode full.")
	}

	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		ps, err := selectPatchsetForConversation(cs, patchsetSelector)
		if err != nil {
			return err
		}
		if skipIfAttached && ps.GetConversationSummary() != nil {
			summary := ps.GetConversationSummary()
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, AttachConversationOutput{
					ChangesetID:       cs.Id,
					PatchsetID:        ps.Id,
					PatchsetNumber:    ps.Number,
					Harness:           summary.GetHarness(),
					HarnessVersion:    summary.GetHarnessVersion(),
					ExternalSessionID: summary.GetExternalSessionId(),
					Mode:              summary.GetMode(),
					TurnCount:         summary.GetTurnCount(),
					ModelsUsed:        summary.GetModels(),
					StartCursor:       summary.GetStartCursor(),
					EndCursor:         summary.GetEndCursor(),
					TotalInputTokens:  summary.GetInputTokens(),
					TotalOutputTokens: summary.GetOutputTokens(),
					Redacted:          summary.GetRedacted(),
				})
			}
			return nil
		}
		if strings.TrimSpace(harness) == "" {
			harness = strings.TrimSpace(target.Config.ConversationHarness)
		}
		if mode == "" {
			mode = strings.TrimSpace(target.Config.ConversationMode)
		}
		if mode == "" {
			mode = "messages"
		}
		wsRoot, _ := deps.workspaceRoot(app)
		var scoped *transcripts.ScopedSlice
		if fromStdin {
			scoped, err = transcripts.ExtractFromReader(app.Stdin(), transcripts.ReaderExtractOptions{
				WorkspaceRoot: wsRoot,
				Harness:       harness,
				Mode:          mode,
			})
			if err != nil {
				return clibase.UserError("invalid_transcript", err.Error(), "Pipe JSON, JSONL, or plain-text/Markdown conversation content to stdin.")
			}
		} else {
			scoped, err = transcripts.ExtractScopedSlice(transcripts.ExtractOptions{
				WorkspaceRoot:  wsRoot,
				CWD:            app.Cwd(),
				Harness:        harness,
				TranscriptPath: transcriptPath,
				Mode:           mode,
				FromCursor:     fromCursor,
				AffectedPaths:  PatchsetChangedPaths(ps),
				HomeDir:        app.HomeDir(),
			})
			if err != nil {
				return clibase.UserError("transcript_not_found", err.Error(), "Pass --transcript <path>, --from-stdin, or --harness <claude|codex|cursor|opencode|agy>, set GS_TRANSCRIPT_PATH, or install hooks via gs workspace agent-setup --conversation-hooks.")
			}
		}

		label := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)
		webURL := clibase.WebResourceURL("/cs/" + label + "?conversation=" + ps.Id)
		out := AttachConversationOutput{
			ChangesetID:       cs.Id,
			PatchsetID:        ps.Id,
			PatchsetNumber:    ps.Number,
			Harness:           scoped.Harness,
			HarnessVersion:    scoped.HarnessVersion,
			ExternalSessionID: scoped.ExternalSessionID,
			Mode:              scoped.Mode,
			TurnCount:         int32(len(scoped.Turns)),
			ModelsUsed:        scoped.Models,
			StartCursor:       scoped.StartCursor,
			EndCursor:         scoped.EndCursor,
			TotalInputTokens:  scoped.InputTokens,
			TotalOutputTokens: scoped.OutputTokens,
			Redacted:          scoped.Redacted,
			DryRun:            dryRun,
			TranscriptPath:    scoped.TranscriptPath,
			WebURL:            webURL,
		}

		if dryRun {
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, out)
			}
			if opts.Quiet {
				return nil
			}
			printAttachConversationPreview(app.Stdout(), label, out, scoped)
			return nil
		}

		summary, err := corev1.NewChangesetServiceClient(s.Conn()).AttachPatchsetConversation(s.Ctx(), scoped.ToAttachRequest(cs.Id, ps.Id))
		if err != nil {
			return err
		}
		out.TurnCount = summary.GetTurnCount()
		out.ModelsUsed = summary.GetModels()
		out.TotalInputTokens = summary.GetInputTokens()
		out.TotalOutputTokens = summary.GetOutputTokens()
		out.Redacted = summary.GetRedacted()

		if wsRoot != "" && !fromStdin {
			_ = transcripts.AdvanceWorkspaceFloor(wsRoot, scoped.Harness, scoped.ExternalSessionID, scoped.TranscriptPath, &transcripts.CursorPoint{
				EventID:   scoped.EndCursor,
				Line:      scoped.EndLine,
				Timestamp: scoped.EndTimestamp,
			})
		}

		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "attached conversation to %s v%d (%s)\n", label, ps.Number, formatConversationBrief(out))
		if webURL != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", webURL)
		}
		return nil
	})
}

// DetachConversationOutput is the structured output of `gs cs detach-conversation`.
type DetachConversationOutput struct {
	ChangesetID    string `json:"changeset_id"`
	PatchsetID     string `json:"patchset_id"`
	PatchsetNumber int64  `json:"patchset_number,omitempty"`
	Detached       bool   `json:"detached"`
}

// RunDetachConversation removes an attached agent conversation from a changeset patchset.
func RunDetachConversation(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	requestedID string,
	patchsetSelector string,
) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		ps, err := selectPatchsetForConversation(cs, patchsetSelector)
		if err != nil {
			return err
		}
		if _, err := corev1.NewChangesetServiceClient(s.Conn()).DeletePatchsetConversation(s.Ctx(), &corev1.DeletePatchsetConversationRequest{
			ChangesetId: cs.Id,
			PatchsetId:  ps.Id,
		}); err != nil {
			return err
		}
		out := DetachConversationOutput{
			ChangesetID:    cs.Id,
			PatchsetID:     ps.Id,
			PatchsetNumber: ps.Number,
			Detached:       true,
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		label := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)
		fmt.Fprintf(app.Stdout(), "detached conversation from %s v%d\n", label, ps.Number)
		return nil
	})
}

// maybeAttachOrAdvanceConversation runs after a patchset is created/updated.
// When explicitly requested (or enabled in user config), it extracts and
// attaches the scoped conversation slice. Even when attachment is skipped, it
// advances any existing workspace transcript floor so subsequent changesets in
// the same session remain strictly scoped to their own feature.
func maybeAttachOrAdvanceConversation(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	csID string,
	patchset *corev1.Patchset,
) (*AttachConversationOutput, error) {
	wsRoot, _ := deps.workspaceRoot(app)
	convOpts := deps.Conversation

	explicit := convOpts.ExplicitlyRequested()
	shouldAttach := !convOpts.NoAttach && (explicit || cfg.AttachConversationEnabled())

	if !shouldAttach {
		if wsRoot != "" {
			_ = transcripts.AdvanceWorkspaceFloor(wsRoot, "", "", "", nil)
		}
		return nil, nil
	}

	mode := strings.TrimSpace(convOpts.Mode)
	if mode == "" {
		mode = strings.TrimSpace(cfg.ConversationMode)
	}
	if mode == "" {
		mode = "messages"
	}

	harness := strings.TrimSpace(convOpts.Harness)
	if harness == "" {
		harness = strings.TrimSpace(cfg.ConversationHarness)
	}

	scoped, err := transcripts.ExtractScopedSlice(transcripts.ExtractOptions{
		WorkspaceRoot:  wsRoot,
		CWD:            app.Cwd(),
		Harness:        harness,
		TranscriptPath: convOpts.TranscriptPath,
		Mode:           mode,
		FromCursor:     convOpts.FromCursor,
		AffectedPaths:  PatchsetChangedPaths(patchset),
		HomeDir:        app.HomeDir(),
	})
	if err != nil {
		if explicit {
			return nil, clibase.UserError("transcript_not_found", err.Error(), "Pass --transcript <path> or --conversation-harness <claude|codex|cursor|opencode|agy>, set GS_TRANSCRIPT_PATH, or run gs cs attach-conversation --from-stdin after creating the changeset.")
		}
		if !opts.Quiet && !opts.JSONOutput() {
			if opts.Verbose || transcripts.MarkNoTranscriptWarned(wsRoot) {
				fmt.Fprintf(app.Stderr(), "warning: skipped attaching agent conversation: %v\n", err)
				if !opts.Verbose {
					fmt.Fprintf(app.Stderr(), "hint: set GS_TRANSCRIPT_PATH, pipe with gs cs attach-conversation --from-stdin, or disable with gs config set attach_conversation false (further notices suppressed in this workspace)\n")
				}
			}
		}
		if wsRoot != "" {
			_ = transcripts.AdvanceWorkspaceFloor(wsRoot, "", "", "", nil)
		}
		return nil, nil
	}

	summary, err := corev1.NewChangesetServiceClient(conn).AttachPatchsetConversation(deps.authContext(ctx, cfg), scoped.ToAttachRequest(csID, patchset.GetId()))
	if err != nil {
		if explicit {
			return nil, err
		}
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stderr(), "warning: failed to attach agent conversation: %v\n", err)
		}
		return nil, nil
	}

	if wsRoot != "" {
		_ = transcripts.AdvanceWorkspaceFloor(wsRoot, scoped.Harness, scoped.ExternalSessionID, scoped.TranscriptPath, &transcripts.CursorPoint{
			EventID:   scoped.EndCursor,
			Line:      scoped.EndLine,
			Timestamp: scoped.EndTimestamp,
		})
	}

	return &AttachConversationOutput{
		ChangesetID:       csID,
		PatchsetID:        patchset.GetId(),
		PatchsetNumber:    patchset.GetNumber(),
		Harness:           summary.GetHarness(),
		HarnessVersion:    summary.GetHarnessVersion(),
		ExternalSessionID: summary.GetExternalSessionId(),
		Mode:              summary.GetMode(),
		TurnCount:         summary.GetTurnCount(),
		ModelsUsed:        summary.GetModels(),
		StartCursor:       summary.GetStartCursor(),
		EndCursor:         summary.GetEndCursor(),
		TotalInputTokens:  summary.GetInputTokens(),
		TotalOutputTokens: summary.GetOutputTokens(),
		Redacted:          summary.GetRedacted(),
	}, nil
}

func selectPatchsetForConversation(cs *corev1.Changeset, selector string) (*corev1.Patchset, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		if ps := CurrentPatchset(cs); ps != nil {
			return ps, nil
		}
		return nil, clibase.UserError("patchset_not_found", "changeset has no patchsets yet", "")
	}
	if num, err := strconv.ParseInt(selector, 10, 64); err == nil {
		for _, ps := range cs.GetPatchsets() {
			if ps.GetNumber() == num {
				return ps, nil
			}
		}
	}
	for _, ps := range cs.GetPatchsets() {
		if ps.GetId() == selector {
			return ps, nil
		}
	}
	return nil, clibase.UserError("patchset_not_found", fmt.Sprintf("patchset %q not found on changeset %s", selector, clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.GetId())), "Run gs cs versions to list available patchsets.")
}

func formatConversationBrief(out AttachConversationOutput) string {
	parts := []string{}
	harnessLabel := out.Harness
	if out.HarnessVersion != "" {
		harnessLabel += " " + out.HarnessVersion
	}
	if harnessLabel != "" {
		parts = append(parts, harnessLabel)
	}
	parts = append(parts, fmt.Sprintf("%d turns", out.TurnCount))
	if len(out.ModelsUsed) > 0 {
		parts = append(parts, strings.Join(out.ModelsUsed, ", "))
	}
	if out.Mode != "" {
		parts = append(parts, out.Mode)
	}
	return strings.Join(parts, " · ")
}

func formatConversationSummaryLine(summary *corev1.PatchsetConversationSummary) string {
	if summary == nil || summary.GetTurnCount() <= 0 {
		return ""
	}
	parts := []string{}
	harness := summary.GetHarness()
	if v := summary.GetHarnessVersion(); v != "" {
		harness += " " + v
	}
	if harness != "" {
		parts = append(parts, harness)
	}
	parts = append(parts, fmt.Sprintf("%d turns", summary.GetTurnCount()))
	if len(summary.GetModels()) > 0 {
		parts = append(parts, strings.Join(summary.GetModels(), ", "))
	}
	return strings.Join(parts, " · ")
}

func printAttachConversationPreview(w io.Writer, label string, out AttachConversationOutput, scoped *transcripts.ScopedSlice) {
	fmt.Fprintf(w, "[dry-run] conversation slice for %s v%d\n", label, out.PatchsetNumber)
	fmt.Fprintf(w, "  harness: %s", out.Harness)
	if out.HarnessVersion != "" {
		fmt.Fprintf(w, " %s", out.HarnessVersion)
	}
	fmt.Fprintln(w)
	if out.ExternalSessionID != "" {
		fmt.Fprintf(w, "  session: %s\n", out.ExternalSessionID)
	}
	if len(out.ModelsUsed) > 0 {
		fmt.Fprintf(w, "  models: %s\n", strings.Join(out.ModelsUsed, ", "))
	}
	fmt.Fprintf(w, "  turns: %d (mode: %s, redacted: %t)\n", out.TurnCount, out.Mode, out.Redacted)
	if out.StartCursor != "" || out.EndCursor != "" {
		fmt.Fprintf(w, "  cursors: %s .. %s\n", out.StartCursor, out.EndCursor)
	}
	if out.TotalInputTokens > 0 || out.TotalOutputTokens > 0 {
		fmt.Fprintf(w, "  tokens: %d in / %d out\n", out.TotalInputTokens, out.TotalOutputTokens)
	}
	for i, turn := range scoped.Turns {
		snippet := strings.ReplaceAll(strings.TrimSpace(turn.Content), "\n", " ")
		if !utf8.ValidString(snippet) {
			snippet = strings.ToValidUTF8(snippet, "\uFFFD")
		}
		if len(snippet) > 96 {
			cut := 93
			for cut > 0 && !utf8.RuneStart(snippet[cut]) {
				cut--
			}
			snippet = snippet[:cut] + "..."
		}
		meta := turn.Role
		if turn.Model != "" {
			meta += " (" + turn.Model + ")"
		}
		if len(turn.ToolCalls) > 0 {
			meta += fmt.Sprintf(" [%d tool calls]", len(turn.ToolCalls))
		}
		fmt.Fprintf(w, "  %2d. %s: %s\n", i+1, meta, snippet)
	}
}

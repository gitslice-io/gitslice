package feedback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/friction"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	defaultFeedbackSlice = "gitslice/gitslice"
	feedbackLabel        = "feedback"
	contextMarker        = "\n\n---\n_Context: "
	maxTitleRunes        = 120
	maxBodyRunes         = 20000
	maxContextEntries    = 20
	maxContextKeyRunes   = 64
	maxContextValRunes   = 1000
)

var validCategories = []string{"bug", "idea", "docs", "other"}

type output struct {
	ID         string            `json:"id"`
	Number     int64             `json:"number"`
	Slice      string            `json:"slice"`
	Title      string            `json:"title"`
	SubjectID  string            `json:"subject_id"`
	Account    string            `json:"account,omitempty"`
	Body       string            `json:"body"`
	Category   string            `json:"category"`
	Labels     []string          `json:"labels,omitempty"`
	Context    map[string]string `json:"context,omitempty"`
	Status     string            `json:"status"`
	Resolution string            `json:"resolution,omitempty"`
	ResolvedBy string            `json:"resolved_by,omitempty"`
	ResolvedAt string            `json:"resolved_at,omitempty"`
	CreatedAt  string            `json:"created_at"`
}

type listOutput struct {
	Feedback []output `json:"feedback"`
}

type sendOptions struct {
	category       string
	title          string
	slice          string
	stdin          bool
	context        []string
	attachFriction bool
	noDedupe       bool
}

type checkSessionOutput struct {
	HasFriction bool             `json:"has_friction"`
	Mode        string           `json:"mode"`
	Entries     []friction.Entry `json:"entries,omitempty"`
	Prompt      string           `json:"prompt,omitempty"`
}

// NewCommand builds the `gs feedback` command group backed by IssueService on
// the target slice (default: gitslice/gitslice).
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	send := sendOptions{}
	addSendFlags := func(cmd *cobra.Command) {
		cmd.Flags().StringVar(&send.category, "category", "", "bug, idea, docs or other (the default)")
		cmd.Flags().StringVar(&send.title, "title", "", "optional issue title (defaults to the first line of the message)")
		cmd.Flags().StringVar(&send.slice, "slice", "", "target slice for feedback issues (default: gitslice/gitslice)")
		cmd.Flags().BoolVar(&send.stdin, "stdin", false, "read the feedback from stdin")
		cmd.Flags().StringArrayVar(&send.context, "context", nil, "extra context as key=value, such as command=\"gs sync\"; repeatable")
		cmd.Flags().BoolVar(&send.attachFriction, "attach-friction", false, "attach sanitized recent gs CLI errors from this session")
		cmd.Flags().BoolVar(&send.noDedupe, "no-dedupe", false, "always file a new issue instead of adding a comment to a matching open feedback issue")
	}
	feedbackCmd := &cobra.Command{
		Use:   "feedback [message]",
		Short: "Tell the Gitslice team what went wrong or what would help",
		Long: "File feedback about Gitslice (gs, the web app, the docs) as an issue on gitslice/gitslice.\n" +
			"gs adds its version, OS and workspace slice. Track answers with gs feedback list --mine.\n\n" +
			"  gs feedback \"gs sync ran silent for 440 paths; show progress\" --category idea\n" +
			"  gs feedback --stdin --category bug < notes.md",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSend(app, cmd.Context(), *opts, args, send)
		},
	}
	addSendFlags(feedbackCmd)

	sendCmd := &cobra.Command{
		Use:   "send [message]",
		Short: "Send feedback (the same as gs feedback [message])",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSend(app, cmd.Context(), *opts, args, send)
		},
	}
	addSendFlags(sendCmd)

	var listMine bool
	var listStatus, listCategory, listSlice string
	var listLimit int
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List feedback issues on gitslice/gitslice (yours with --mine)",
		Args:  clibase.NoArgs("gs feedback list [--mine] [--status open|closed|resolved|all] [--category bug|idea|docs|other] [--limit N] [--slice account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			st := listStatus
			if !cmd.Flags().Changed("status") {
				st = "open"
				if listMine {
					st = "all"
				}
			}
			return runList(app, cmd.Context(), *opts, listMine, st, listCategory, listSlice, listLimit)
		},
	}
	listCmd.Flags().BoolVar(&listMine, "mine", false, "only your own feedback, with any answers")
	listCmd.Flags().StringVar(&listStatus, "status", "", "open, closed (or resolved), or all (default: open, or all with --mine)")
	listCmd.Flags().StringVar(&listCategory, "category", "", "filter by category: bug, idea, docs or other")
	listCmd.Flags().StringVar(&listSlice, "slice", "", "target slice for feedback issues (default: gitslice/gitslice)")
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "at most this many (up to 200)")

	var resolveNote, resolveSlice string
	var resolveReopen bool
	resolveCmd := &cobra.Command{
		Use:   "resolve <number-or-id> --note <answer>",
		Short: "Answer a feedback issue and close it (or --reopen)",
		Args:  clibase.ExactArgs(1, "gs feedback resolve <number-or-id> --note <answer> | --reopen"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runResolve(app, cmd.Context(), *opts, args[0], resolveNote, resolveSlice, resolveReopen)
		},
	}
	resolveCmd.Flags().StringVar(&resolveNote, "note", "", "the answer posted as an issue comment before closing")
	resolveCmd.Flags().StringVar(&resolveSlice, "slice", "", "target slice for feedback issues (default: gitslice/gitslice)")
	resolveCmd.Flags().BoolVar(&resolveReopen, "reopen", false, "reopen the feedback issue instead")

	var checkWindow, checkCooldown string
	var checkNoMark bool
	checkCmd := &cobra.Command{
		Use:   "check-session",
		Short: "Check for recent gs CLI friction in this workspace and print a reflection prompt if needed",
		Args:  clibase.NoArgs("gs feedback check-session [--window 30m] [--cooldown 15m] [--no-mark]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCheckSession(app, *opts, checkWindow, checkCooldown, checkNoMark)
		},
	}
	checkCmd.Flags().StringVar(&checkWindow, "window", "30m", "how far back to inspect session CLI errors")
	checkCmd.Flags().StringVar(&checkCooldown, "cooldown", "15m", "minimum interval between prompts for the same workspace")
	checkCmd.Flags().BoolVar(&checkNoMark, "no-mark", false, "do not update the last-prompted timestamp")

	clibase.WithSchemaOutput[listOutput](listCmd)
	feedbackCmd.AddCommand(sendCmd, listCmd, resolveCmd, checkCmd)
	return feedbackCmd
}

func resolveFeedbackSlice(app clibase.App, s clibase.Session, raw string) (*corev1.SliceRef, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		target = strings.TrimSpace(app.Getenv("GITSLICE_FEEDBACK_SLICE"))
	}
	if target == "" {
		target = defaultFeedbackSlice
	}
	return s.ResolveSliceRef(target, false)
}

func runSend(app clibase.App, ctx context.Context, opts clibase.Options, args []string, send sendOptions) error {
	body := strings.TrimSpace(strings.Join(args, " "))
	if send.stdin {
		if body != "" {
			return clibase.UserError("invalid_args", "pass the feedback as an argument or with --stdin, not both", "")
		}
		data, err := io.ReadAll(app.Stdin())
		if err != nil {
			return err
		}
		body = strings.TrimSpace(string(data))
	}
	if body == "" {
		return clibase.UserError("message_required", "feedback message required", "Run gs feedback \"what went wrong or what would help\", or pipe it in with --stdin.")
	}
	if n := utf8.RuneCountInString(body); n > maxBodyRunes {
		return clibase.UserError("feedback_rejected", fmt.Sprintf("feedback is %d characters; the limit is %d", n, maxBodyRunes), "")
	}
	category := strings.ToLower(strings.TrimSpace(send.category))
	if category == "" {
		category = "other"
	}
	if !slices.Contains(validCategories, category) {
		return clibase.UserError("feedback_rejected", fmt.Sprintf("category must be one of %s", strings.Join(validCategories, ", ")), "")
	}
	feedbackContext := map[string]string{
		"gs_version": app.Version(),
		"os":         runtime.GOOS,
		"arch":       runtime.GOARCH,
	}
	if h := detectAgentHarness(app); h != "" {
		feedbackContext["harness"] = h
	}
	wsLabel := ""
	if ws, err := app.ReadWorkspaceConfig(); err == nil && ws.Account != "" {
		wsLabel = ws.Account + "/" + ws.Slice
		feedbackContext["workspace"] = wsLabel
	}
	configDir := filepath.Dir(app.UserConfigPath())
	wsKey := friction.WorkspaceKey(wsLabel, app.Cwd())
	if send.attachFriction {
		if recent := friction.RecentEntries(configDir, wsKey, friction.DefaultWindow, time.Now()); len(recent) > 0 {
			if summary := friction.SummarizeForContext(recent); summary != "" {
				feedbackContext["recent_friction"] = summary
			}
		}
	}
	for _, pair := range send.context {
		key, value, ok := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return clibase.UserError("invalid_args", "--context takes key=value, got "+pair, "Pass --context command=\"gs sync\".")
		}
		if utf8.RuneCountInString(key) > maxContextKeyRunes {
			return clibase.UserError("feedback_rejected", fmt.Sprintf("context key %q is longer than %d characters", key, maxContextKeyRunes), "")
		}
		if utf8.RuneCountInString(value) > maxContextValRunes {
			return clibase.UserError("feedback_rejected", fmt.Sprintf("context value for %q is longer than %d characters", key, maxContextValRunes), "")
		}
		feedbackContext[key] = value
	}
	title := strings.TrimSpace(send.title)
	if title == "" {
		title = deriveTitle(body)
	}
	dedupeKey := computeDedupeKey(category, title, feedbackContext)
	if !send.noDedupe && dedupeKey != "" && len(feedbackContext) < maxContextEntries {
		feedbackContext["feedback_key"] = dedupeKey
	}
	if len(feedbackContext) > maxContextEntries {
		return clibase.UserError("feedback_rejected", fmt.Sprintf("context has %d entries; the limit is %d", len(feedbackContext), maxContextEntries), "")
	}

	issueBody := formatIssueBody(body, feedbackContext)
	labels := []string{feedbackLabel, category}

	var created *corev1.Issue
	deduped := false
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, err := resolveFeedbackSlice(app, s, send.slice)
		if err != nil {
			return err
		}
		if !send.noDedupe {
			if match := findDuplicateFeedbackIssue(s, sliceRef, dedupeKey, title); match != nil {
				commentBody := formatOccurrenceComment(body, feedbackContext)
				if _, cerr := s.Issue().CreateIssueComment(s.Ctx(), &corev1.CreateIssueCommentRequest{
					IssueId: match.GetId(),
					Slice:   sliceRef,
					Number:  match.GetNumber(),
					Body:    commentBody,
				}); cerr == nil {
					created = match
					deduped = true
					return nil
				}
			}
		}
		created, err = s.Issue().CreateIssue(s.Ctx(), &corev1.CreateIssueRequest{
			Slice:  sliceRef,
			Title:  title,
			Body:   issueBody,
			Labels: labels,
		})
		return feedbackError(err, formatSliceRef(sliceRef), wsLabel)
	}); err != nil {
		return err
	}

	_ = friction.ClearWorkspace(configDir, wsKey)

	out := toOutput(created, nil)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if deduped {
		fmt.Fprintf(app.Stdout(), "added occurrence comment to existing feedback #%d (%s, %s). Thank you.\n", out.Number, out.Category, out.ID)
	} else {
		fmt.Fprintf(app.Stdout(), "sent feedback #%d (%s, %s). Thank you.\n", out.Number, out.Category, out.ID)
	}
	fmt.Fprintln(app.Stdout(), "The Gitslice team reads every piece; gs feedback list --mine shows their answer.")
	return nil
}

func runCheckSession(app clibase.App, opts clibase.Options, rawWindow, rawCooldown string, noMark bool) error {
	window, err := clibase.ParsePositiveDurationFlag("window", rawWindow)
	if err != nil {
		return err
	}
	cooldown, err := clibase.ParsePositiveDurationFlag("cooldown", rawCooldown)
	if err != nil {
		return err
	}
	cfg, _ := app.ReadPartialUserConfig()
	mode := friction.EffectiveMode(app.Getenv("GITSLICE_FEEDBACK_PROMPT"), cfg.FeedbackPrompt)
	wsLabel := ""
	if ws, werr := app.ReadWorkspaceConfig(); werr == nil && ws.Account != "" {
		wsLabel = ws.Account + "/" + ws.Slice
	}
	configDir := filepath.Dir(app.UserConfigPath())
	wsKey := friction.WorkspaceKey(wsLabel, app.Cwd())
	now := time.Now()
	out := checkSessionOutput{Mode: mode}
	if mode != friction.ModeOff {
		if entries, ok := friction.PendingSessionFriction(configDir, wsKey, window, cooldown, now); ok {
			out.HasFriction = true
			out.Entries = entries
			out.Prompt = friction.FormatNudge(entries, mode)
			if !noMark {
				_ = friction.MarkPrompted(configDir, wsKey, now)
			}
		}
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet || !out.HasFriction {
		return nil
	}
	fmt.Fprintln(app.Stdout(), out.Prompt)
	return nil
}

func detectAgentHarness(app clibase.App) string {
	for _, key := range []string{"GITSLICE_HARNESS", "GS_CONVERSATION_HARNESS"} {
		if v := strings.TrimSpace(app.Getenv(key)); v != "" {
			return strings.ToLower(v)
		}
	}
	switch {
	case strings.TrimSpace(app.Getenv("AGY_CONVERSATION_ID")) != "" || strings.TrimSpace(app.Getenv("ANTIGRAVITY_CONVERSATION_ID")) != "":
		return "agy"
	case strings.TrimSpace(app.Getenv("CLAUDE_SESSION_ID")) != "" || strings.TrimSpace(app.Getenv("CLAUDECODE")) != "":
		return "claude"
	case strings.TrimSpace(app.Getenv("CODEX_THREAD_ID")) != "" || strings.TrimSpace(app.Getenv("CODEX_SESSION_ID")) != "":
		return "codex"
	case strings.TrimSpace(app.Getenv("OPENCODE_SESSION_ID")) != "":
		return "opencode"
	default:
		return ""
	}
}

func computeDedupeKey(category, title string, ctxMap map[string]string) string {
	normTitle := strings.ToLower(strings.Join(strings.Fields(title), " "))
	cmd := strings.ToLower(strings.TrimSpace(ctxMap["command"]))
	if normTitle == "" && cmd == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(category + "\x00" + cmd + "\x00" + normTitle))
	return hex.EncodeToString(sum[:8])
}

func findDuplicateFeedbackIssue(s clibase.Session, sliceRef *corev1.SliceRef, dedupeKey, title string) *corev1.Issue {
	res, err := s.Issue().ListIssues(s.Ctx(), &corev1.ListIssuesRequest{
		Slice:  sliceRef,
		Status: "open",
		Label:  feedbackLabel,
		Limit:  50,
	})
	if err != nil {
		return nil
	}
	normTitle := strings.ToLower(strings.Join(strings.Fields(title), " "))
	for _, iss := range res.GetIssues() {
		if iss == nil {
			continue
		}
		if dedupeKey != "" {
			_, existingCtx := splitIssueBody(iss.GetBody())
			if existingCtx["feedback_key"] == dedupeKey {
				return iss
			}
		}
		if normTitle != "" && strings.ToLower(strings.Join(strings.Fields(iss.GetTitle()), " ")) == normTitle {
			return iss
		}
	}
	return nil
}

func formatOccurrenceComment(body string, ctxMap map[string]string) string {
	return "Additional occurrence:\n\n" + formatIssueBody(body, ctxMap)
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options, mine bool, rawStatus, rawCategory, rawSlice string, limit int) error {
	issueStatus, err := normalizeListStatus(rawStatus)
	if err != nil {
		return err
	}
	categoryFilter := strings.ToLower(strings.TrimSpace(rawCategory))
	if categoryFilter != "" && !slices.Contains(validCategories, categoryFilter) {
		return clibase.UserError("feedback_rejected", fmt.Sprintf("category must be one of %s", strings.Join(validCategories, ", ")), "")
	}

	wsLabel := ""
	if ws, werr := app.ReadWorkspaceConfig(); werr == nil && ws.Account != "" {
		wsLabel = ws.Account + "/" + ws.Slice
	}

	var items []output
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, err := resolveFeedbackSlice(app, s, rawSlice)
		if err != nil {
			return err
		}
		req := &corev1.ListIssuesRequest{
			Slice:  sliceRef,
			Status: issueStatus,
			Label:  feedbackLabel,
			Limit:  int32(limit),
		}
		if mine {
			req.Author = "@me"
		}
		res, err := s.Issue().ListIssues(s.Ctx(), req)
		if err != nil {
			return feedbackError(err, formatSliceRef(sliceRef), wsLabel)
		}
		items = make([]output, 0, len(res.GetIssues()))
		for _, iss := range res.GetIssues() {
			var latestComment *corev1.IssueComment
			if iss.GetCommentCount() > 0 {
				if cRes, cerr := s.Issue().ListIssueComments(s.Ctx(), &corev1.ListIssueCommentsRequest{
					IssueId: iss.GetId(),
					Slice:   iss.GetSlice(),
					Number:  iss.GetNumber(),
				}); cerr == nil && len(cRes.GetComments()) > 0 {
					latestComment = cRes.GetComments()[len(cRes.GetComments())-1]
				}
			}
			o := toOutput(iss, latestComment)
			if categoryFilter != "" && o.Category != categoryFilter {
				continue
			}
			items = append(items, o)
		}
		return nil
	}); err != nil {
		return err
	}

	out := listOutput{Feedback: items}
	return clibase.WriteSchemaOutput[listOutput](app.Stdout(), opts, out, func() error {
		if len(out.Feedback) == 0 {
			fmt.Fprintln(app.Stdout(), "no feedback")
			return nil
		}
		for i, f := range out.Feedback {
			if i > 0 {
				fmt.Fprintln(app.Stdout())
			}
			writeText(app.Stdout(), f)
		}
		return nil
	})
}

func runResolve(app clibase.App, ctx context.Context, opts clibase.Options, selector, note, rawSlice string, reopen bool) error {
	note = strings.TrimSpace(note)
	if reopen && note != "" {
		return clibase.UserError("invalid_args", "use --note or --reopen, not both", "")
	}
	if !reopen && note == "" {
		return clibase.UserError("note_required", "resolving feedback needs --note", "Say what changed and where (for example \"progress lines ship in v0.4.4\"), or why nothing will.")
	}
	issueID, issueNum := parseIssueSelector(selector)
	if issueID == "" && issueNum <= 0 {
		return clibase.UserError("invalid_args", "invalid feedback selector: "+selector, "Pass an issue number (#42 or 42) or issue ID.")
	}

	wsLabel := ""
	if ws, werr := app.ReadWorkspaceConfig(); werr == nil && ws.Account != "" {
		wsLabel = ws.Account + "/" + ws.Slice
	}

	var updated *corev1.Issue
	var comment *corev1.IssueComment
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, err := resolveFeedbackSlice(app, s, rawSlice)
		if err != nil {
			return err
		}
		targetSlice := formatSliceRef(sliceRef)
		targetStatus := "closed"
		if reopen {
			targetStatus = "open"
		} else {
			comment, err = s.Issue().CreateIssueComment(s.Ctx(), &corev1.CreateIssueCommentRequest{
				IssueId: issueID,
				Slice:   sliceRef,
				Number:  issueNum,
				Body:    note,
			})
			if err != nil {
				return feedbackError(err, targetSlice, wsLabel)
			}
		}
		updated, err = s.Issue().UpdateIssue(s.Ctx(), &corev1.UpdateIssueRequest{
			Id:     issueID,
			Slice:  sliceRef,
			Number: issueNum,
			Status: &targetStatus,
		})
		return feedbackError(err, targetSlice, wsLabel)
	}); err != nil {
		return err
	}

	out := toOutput(updated, comment)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if reopen {
		fmt.Fprintf(app.Stdout(), "reopened #%d (%s)\n", out.Number, out.ID)
		return nil
	}
	fmt.Fprintf(app.Stdout(), "resolved #%d (%s); %s sees the answer in gs feedback list --mine\n", out.Number, out.ID, clibase.FirstNonEmpty(out.Account, out.SubjectID))
	return nil
}

func parseIssueSelector(raw string) (string, int64) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", 0
	}
	numStr := strings.TrimPrefix(trimmed, "#")
	if n, err := strconv.ParseInt(numStr, 10, 64); err == nil && n > 0 {
		return "", n
	}
	return trimmed, 0
}

func normalizeListStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return "all", nil
	case "open":
		return "open", nil
	case "closed", "resolved":
		return "closed", nil
	default:
		return "", clibase.UserError("feedback_rejected", "status must be open, closed, resolved or all", "")
	}
}

func deriveTitle(body string) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		runes := []rune(line)
		if len(runes) > maxTitleRunes {
			return string(runes[:maxTitleRunes-1]) + "…"
		}
		return line
	}
	return "Feedback"
}

func formatIssueBody(body string, ctxMap map[string]string) string {
	if len(ctxMap) == 0 {
		return body
	}
	keys := make([]string, 0, len(ctxMap))
	for k := range ctxMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("`%s=%s`", k, ctxMap[k]))
	}
	return body + contextMarker + strings.Join(parts, " ") + "_"
}

func splitIssueBody(raw string) (string, map[string]string) {
	idx := strings.LastIndex(raw, contextMarker)
	if idx < 0 {
		return raw, nil
	}
	rest := strings.TrimSuffix(strings.TrimSpace(raw[idx+len(contextMarker):]), "_")
	ctxMap := make(map[string]string)
	for len(rest) > 0 {
		start := strings.IndexByte(rest, '`')
		if start < 0 {
			break
		}
		rest = rest[start+1:]
		end := strings.IndexByte(rest, '`')
		if end < 0 {
			break
		}
		pair := rest[:end]
		rest = rest[end+1:]
		if k, v, ok := strings.Cut(pair, "="); ok && strings.TrimSpace(k) != "" {
			ctxMap[strings.TrimSpace(k)] = v
		}
	}
	if len(ctxMap) == 0 {
		return raw, nil
	}
	return raw[:idx], ctxMap
}

func categoryFromLabels(labels []string) string {
	for _, l := range labels {
		low := strings.ToLower(strings.TrimSpace(l))
		if slices.Contains(validCategories, low) {
			return low
		}
	}
	return "other"
}

func toOutput(iss *corev1.Issue, latestComment *corev1.IssueComment) output {
	body, ctxMap := splitIssueBody(iss.GetBody())
	sliceStr := ""
	if ref := iss.GetSlice(); ref != nil && ref.GetAccount() != "" {
		sliceStr = ref.GetAccount() + "/" + ref.GetSlice()
	}
	out := output{
		ID:         iss.GetId(),
		Number:     iss.GetNumber(),
		Slice:      sliceStr,
		Title:      iss.GetTitle(),
		SubjectID:  iss.GetAuthorSubjectId(),
		Account:    iss.GetAuthorUsername(),
		Body:       body,
		Category:   categoryFromLabels(iss.GetLabels()),
		Labels:     iss.GetLabels(),
		Context:    ctxMap,
		Status:     iss.GetStatus(),
		ResolvedBy: clibase.FirstNonEmpty(iss.GetClosedByUsername(), iss.GetClosedBySubjectId()),
		ResolvedAt: iss.GetClosedAt(),
		CreatedAt:  iss.GetCreatedAt(),
	}
	if latestComment != nil {
		out.Resolution = latestComment.GetBody()
		out.ResolvedBy = clibase.FirstNonEmpty(latestComment.GetAuthorUsername(), latestComment.GetAuthorSubjectId(), out.ResolvedBy)
		if out.ResolvedAt == "" {
			out.ResolvedAt = latestComment.GetCreatedAt()
		}
	}
	return out
}

func writeText(w io.Writer, f output) {
	from := clibase.FirstNonEmpty(f.Account, f.SubjectID)
	fmt.Fprintf(w, "#%d  %s  %s  %s  %s  from %s\n", f.Number, f.ID, f.Status, f.Category, formatTime(f.CreatedAt), from)
	for _, line := range strings.Split(f.Body, "\n") {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if len(f.Context) > 0 {
		keys := make([]string, 0, len(f.Context))
		for key := range f.Context {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		pairs := make([]string, 0, len(keys))
		for _, key := range keys {
			pairs = append(pairs, key+"="+f.Context[key])
		}
		fmt.Fprintf(w, "  context: %s\n", strings.Join(pairs, " "))
	}
	if f.Resolution != "" {
		fmt.Fprintf(w, "  answer from %s, %s:\n", clibase.FirstNonEmpty(f.ResolvedBy, "the team"), formatTime(f.ResolvedAt))
		for _, line := range strings.Split(f.Resolution, "\n") {
			fmt.Fprintf(w, "    %s\n", line)
		}
	}
}

func formatTime(value string) string {
	if len(value) >= len("2006-01-02T15:04") {
		return strings.Replace(value[:len("2006-01-02T15:04")], "T", " ", 1) + " UTC"
	}
	return value
}

func formatSliceRef(ref *corev1.SliceRef) string {
	if ref == nil {
		return defaultFeedbackSlice
	}
	acct := strings.TrimSpace(ref.GetAccount())
	sl := strings.TrimSpace(ref.GetSlice())
	if acct != "" && sl != "" {
		return acct + "/" + sl
	}
	return defaultFeedbackSlice
}

func feedbackError(err error, targetSlice, workspaceSlice string) error {
	switch grpcstatus.Code(err) {
	case codes.Unimplemented, codes.Unavailable:
		return clibase.UserError("feedback_unavailable", "issues are not available on this server yet", "Upgrade the server, or file feedback another way.")
	case codes.PermissionDenied:
		msg := grpcstatus.Convert(err).Message()
		target := strings.TrimSpace(targetSlice)
		if target == "" {
			target = defaultFeedbackSlice
		}
		if msg == "" {
			msg = "unauthorized"
		}
		fullMsg := fmt.Sprintf("permission denied on feedback slice %s: %s", target, msg)
		var hint string
		if ws := strings.TrimSpace(workspaceSlice); ws != "" && !strings.EqualFold(ws, target) {
			hint = fmt.Sprintf("If you are using a slice-scoped token (such as an automation GS_TOKEN), pass --slice %s (or set GITSLICE_FEEDBACK_SLICE=%s) to target a slice covered by your token.", ws, ws)
		} else {
			hint = fmt.Sprintf("If you are using a slice-scoped token, pass --slice <account/slice> (or set GITSLICE_FEEDBACK_SLICE=<account/slice>) targeting a slice your token can access, or sign in with access to %s.", target)
		}
		return clibase.UserError("feedback_permission_denied", fullMsg, hint)
	case codes.ResourceExhausted, codes.InvalidArgument, codes.NotFound:
		return clibase.UserError("feedback_rejected", grpcstatus.Convert(err).Message(), "")
	}
	return err
}

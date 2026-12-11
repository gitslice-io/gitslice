package cli_test

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// TestFeedbackLoop checks the feedback loop through gs backed by IssueService:
// an agent files feedback as an issue on the public feedback slice, the team
// reads it with the context gs added and resolves it with a comment, and the
// sender reads the answer via --mine.
func TestFeedbackLoop(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	maintainerToken, _, maintainerSubject := ts.provisionAccount(t, "fb-maintainer", "fb-maintainer")
	maintainerHome := t.TempDir()
	maintainerWork := t.TempDir()
	writeCLIAuthConfig(t, maintainerHome, ts.addr, maintainerToken, maintainerSubject)
	runCLI(t, maintainerHome, maintainerWork, "slice", "create", "fb-maintainer:feedback", "--include", "/fb-maintainer/feedback", "--visibility", "public", "--mkdir")
	const targetSlice = "fb-maintainer/feedback"

	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	type feedback struct {
		ID         string            `json:"id"`
		Number     int64             `json:"number"`
		Slice      string            `json:"slice"`
		Account    string            `json:"account"`
		Body       string            `json:"body"`
		Category   string            `json:"category"`
		Labels     []string          `json:"labels"`
		Context    map[string]string `json:"context"`
		Status     string            `json:"status"`
		Resolution string            `json:"resolution"`
		ResolvedBy string            `json:"resolved_by"`
	}
	var sent feedback
	out := runCLI(t, home, workspace, "feedback", "the 1,742-file upload ran silent", "--slice", targetSlice, "--category", "bug", "--context", "command=gs fs upload", "--json")
	if err := json.Unmarshal([]byte(out), &sent); err != nil {
		t.Fatalf("feedback --json: %v\n%s", err, out)
	}
	if !strings.HasPrefix(sent.ID, "iss_") || sent.Number != 1 || sent.Slice != targetSlice ||
		sent.Body != "the 1,742-file upload ran silent" || sent.Category != "bug" || sent.Status != "open" ||
		sent.Context["workspace"] != "acme/payment" || sent.Context["os"] != runtime.GOOS || sent.Context["command"] != "gs fs upload" || sent.Context["gs_version"] == "" {
		t.Fatalf("sent = %+v", sent)
	}
	text, _ := runCLIStreamsWithInput(t, home, workspace, "sync of 440 paths was silent too\n", "feedback", "send", "--slice", targetSlice, "--stdin", "--category", "idea")
	if !strings.HasPrefix(text, "sent feedback #2 (idea, iss_") || !strings.Contains(text, "gs feedback list --mine") {
		t.Fatalf("send output:\n%s", text)
	}
	if _, stderr := runCLIFails(t, home, workspace, "feedback", "--slice", targetSlice); !strings.Contains(stderr, "feedback message required") {
		t.Fatalf("empty feedback: %s", stderr)
	}

	// Sender lists their own feedback via --mine.
	if mine := runCLI(t, home, workspace, "feedback", "list", "--slice", targetSlice, "--mine"); !strings.Contains(mine, fmt.Sprintf("#%d  %s  open  bug", sent.Number, sent.ID)) || !strings.Contains(mine, "  the 1,742-file upload ran silent") {
		t.Fatalf("list --mine:\n%s", mine)
	}

	// Maintainer lists all feedback issues on the target slice and resolves #1.
	var listed struct {
		Feedback []feedback `json:"feedback"`
	}
	if err := json.Unmarshal([]byte(runCLI(t, maintainerHome, t.TempDir(), "feedback", "list", "--slice", targetSlice, "--json")), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Feedback) != 2 || listed.Feedback[1].ID != sent.ID || listed.Feedback[1].Context["workspace"] != "acme/payment" || listed.Feedback[0].Body != "sync of 440 paths was silent too" {
		t.Fatalf("team list = %+v", listed.Feedback)
	}
	if _, stderr := runCLIFails(t, maintainerHome, t.TempDir(), "feedback", "resolve", "#1", "--slice", targetSlice); !strings.Contains(stderr, "needs --note") {
		t.Fatalf("resolve without a note: %s", stderr)
	}
	if out := runCLI(t, maintainerHome, t.TempDir(), "feedback", "resolve", "#1", "--slice", targetSlice, "--note", "progress lines ship in v0.4.4"); !strings.HasPrefix(out, fmt.Sprintf("resolved #1 (%s)", sent.ID)) {
		t.Fatalf("resolve output: %s", out)
	}
	if out := runCLI(t, maintainerHome, t.TempDir(), "feedback", "list", "--slice", targetSlice); strings.Contains(out, sent.ID) || !strings.Contains(out, "sync of 440 paths") {
		t.Fatalf("open after resolving:\n%s", out)
	}

	// The sender reads the answer under --mine --status resolved (alias for closed).
	mine := runCLI(t, home, workspace, "feedback", "list", "--slice", targetSlice, "--mine", "--status", "resolved")
	if !strings.Contains(mine, "  answer from fb-maintainer, ") || !strings.Contains(mine, "    progress lines ship in v0.4.4") || strings.Contains(mine, "sync of 440 paths") {
		t.Fatalf("sender's answers:\n%s", mine)
	}
}

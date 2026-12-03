package gitcompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/storage"
)

const (
	githubWebhookPrefix      = "/git/webhooks/github/"
	maxGitHubWebhookBodySize = 1 << 20 // 1 MiB
)

// GitHubWebhookHandler verifies and processes an incoming GitHub push/ping
// webhook for a follower slice.
type GitHubWebhookHandler func(ctx context.Context, account, slice, eventType, signatureHeader string, body []byte) (gitmirror.WebhookOutcome, error)

// SetGitHubWebhookHandler enables POST /git/webhooks/github/<account>/<slice>.
func (h *Handler) SetGitHubWebhookHandler(fn GitHubWebhookHandler) {
	h.githubWebhookHandler = fn
}

func parseGitHubWebhookPath(p string) (account, slice string, ok bool) {
	rest, matched := strings.CutPrefix(p, githubWebhookPrefix)
	if !matched {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 || !validGitSlug(parts[0]) || !validGitSlug(parts[1]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (h *Handler) serveGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if h.githubWebhookHandler == nil {
		http.NotFound(w, r)
		return
	}
	account, slice, ok := parseGitHubWebhookPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxGitHubWebhookBodySize+1))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if len(body) > maxGitHubWebhookBodySize {
		http.Error(w, "webhook payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	eventType := r.Header.Get("X-GitHub-Event")
	signature := r.Header.Get("X-Hub-Signature-256")
	outcome, err := h.githubWebhookHandler(r.Context(), account, slice, eventType, signature, body)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, gitmirror.ErrWebhookUnauthorized):
			http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
		default:
			slog.WarnContext(r.Context(), "github follower webhook failed", "slice", account+"/"+slice, "event", eventType, "error", err)
			http.Error(w, "webhook processing failed", http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	statusCode := http.StatusOK
	if outcome.Action == "queued" {
		statusCode = http.StatusAccepted
	}
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(outcome)
}

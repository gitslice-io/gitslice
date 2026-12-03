package gitcompat

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/storage"
)

func TestServeGitHubWebhook(t *testing.T) {
	h := NewHandler(nil, nil, nil, nil)

	// Unconfigured webhook handler returns 404.
	req := httptest.NewRequest(http.MethodPost, "/git/webhooks/github/acme/app", bytes.NewBufferString(`{"ref":"refs/heads/main"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured webhook status = %d, want 404", rec.Code)
	}

	h.SetGitHubWebhookHandler(func(_ context.Context, account, slice, eventType, sig string, body []byte) (gitmirror.WebhookOutcome, error) {
		if account != "acme" || slice != "app" {
			return gitmirror.WebhookOutcome{}, storage.ErrNotFound
		}
		if sig != "sha256=good" {
			return gitmirror.WebhookOutcome{}, gitmirror.ErrWebhookUnauthorized
		}
		if eventType == "ping" {
			return gitmirror.WebhookOutcome{Action: "ping", Branch: "main"}, nil
		}
		return gitmirror.WebhookOutcome{Action: "queued", Branch: "main"}, nil
	})

	// GET returns 405 Method Not Allowed.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/git/webhooks/github/acme/app", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rec.Code)
	}

	// Bad signature returns 401.
	req = httptest.NewRequest(http.MethodPost, "/git/webhooks/github/acme/app", bytes.NewBufferString(`{}`))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", "sha256=bad")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig status = %d, want 401", rec.Code)
	}

	// Unknown slice returns 404.
	req = httptest.NewRequest(http.MethodPost, "/git/webhooks/github/acme/missing", bytes.NewBufferString(`{}`))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", "sha256=good")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown slice status = %d, want 404", rec.Code)
	}

	// Valid ping returns 200 OK JSON.
	req = httptest.NewRequest(http.MethodPost, "/git/webhooks/github/acme/app", bytes.NewBufferString(`{"zen":"ok"}`))
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-Hub-Signature-256", "sha256=good")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", rec.Code)
	}
	var out gitmirror.WebhookOutcome
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Action != "ping" {
		t.Fatalf("ping body = %q, err=%v", rec.Body.String(), err)
	}

	// Valid push returns 202 Accepted JSON.
	req = httptest.NewRequest(http.MethodPost, "/git/webhooks/github/acme/app", bytes.NewBufferString(`{"ref":"refs/heads/main"}`))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", "sha256=good")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("push status = %d, want 202", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Action != "queued" {
		t.Fatalf("push body = %q, err=%v", rec.Body.String(), err)
	}

	// Oversized payload (> 1 MiB) returns 413.
	big := bytes.Repeat([]byte("a"), maxGitHubWebhookBodySize+10)
	req = httptest.NewRequest(http.MethodPost, "/git/webhooks/github/acme/app", bytes.NewReader(big))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", "sha256=good")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", rec.Code)
	}
}

package service

import (
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"gitslice.io/gitslice/contracts/secretmask"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

const maxHTTPCallbackBodyBytes = 1 << 20

type httpCallbackPayload struct {
	Lines      []string          `json:"lines"`
	DetailsURL string            `json:"details_url"`
	Outputs    map[string]string `json:"outputs"`
	Outcome    string            `json:"outcome"`
	Error      string            `json:"error"`
}

// ServeCallbackHTTP handles POST /automation-callback/<run_id>/<signature> for
// action.http automations configured with wait_for_callback: true. Both direct
// callers and trigger-dispatch's /cb/<run>/<sig> proxy can invoke this route.
func (s *AutomationRunService) ServeCallbackHTTP(w http.ResponseWriter, r *http.Request) {
	if err := s.ready(); err != nil {
		writeArchiveError(w, err)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "callbacks are POSTs", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/automation-callback/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		http.Error(w, "expected /automation-callback/<run_id>/<signature>", http.StatusBadRequest)
		return
	}
	runID, sig := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if !hmac.Equal([]byte(sig), []byte(s.Engine.CallbackSignature(runID))) {
		http.Error(w, "the callback URL is not genuine", http.StatusForbidden)
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPCallbackBodyBytes+1))
	if err != nil {
		http.Error(w, "read callback body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(rawBody) > maxHTTPCallbackBodyBytes {
		http.Error(w, "callback body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var payload httpCallbackPayload
	if len(strings.TrimSpace(string(rawBody))) > 0 {
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			http.Error(w, "expected JSON callback payload", http.StatusBadRequest)
			return
		}
	}

	run, err := s.Automations.GetAutomationRun(r.Context(), runID)
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, "run not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	var spec automations.RunSpec
	if err := json.Unmarshal(run.Spec, &spec); err != nil {
		http.Error(w, "unreadable run spec", http.StatusInternalServerError)
		return
	}
	if run.Action != automations.ActionHTTP || spec.Automation.Action.HTTP == nil || !spec.Automation.Action.HTTP.WaitForCallback {
		http.Error(w, "run does not accept HTTP callbacks", http.StatusPreconditionFailed)
		return
	}

	outcome := strings.ToLower(strings.TrimSpace(payload.Outcome))
	if outcome != "" && outcome != storage.AutomationRunSucceeded && outcome != storage.AutomationRunFailed && outcome != storage.AutomationRunErrored {
		http.Error(w, fmt.Sprintf("invalid outcome %q (use succeeded, failed or errored)", payload.Outcome), http.StatusBadRequest)
		return
	}

	// Idempotent terminal retry: if the run already ended with the same
	// terminal outcome, treat the retry as success so brief server restarts
	// never break external deploy hooks.
	if storage.AutomationRunFinal(run.Status) {
		if outcome != "" && run.Status == outcome {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": run.Status})
			return
		}
		http.Error(w, fmt.Sprintf("run %s is not waiting for callbacks (%s)", run.ID, run.Status), http.StatusGone)
		return
	}
	if run.Status != storage.AutomationRunWaiting {
		http.Error(w, fmt.Sprintf("run %s is not waiting for callbacks (%s)", run.ID, run.Status), http.StatusConflict)
		return
	}

	var masker *secretmask.Masker
	if secrets, _, err := s.Engine.SecretsFor(r.Context(), run.Folder, spec.Automation.Secrets); err == nil {
		masker = secretmask.New(secretValuesOf(secrets))
	}
	mask := func(s string) string {
		if masker == nil {
			return s
		}
		return masker.Mask(s)
	}

	if len(payload.Lines) > 0 {
		lines := payload.Lines
		if len(lines) > maxTriggerLogLines {
			lines = lines[:maxTriggerLogLines]
		}
		var sb strings.Builder
		for _, line := range lines {
			text := truncate(mask(line), maxTriggerLogLine)
			sb.WriteString(text)
			if !strings.HasSuffix(text, "\n") {
				sb.WriteByte('\n')
			}
		}
		_, _ = s.Automations.AppendAutomationRunLog(r.Context(), run.ID, "stdout", sb.String())
	}

	if detailsURL := strings.TrimSpace(payload.DetailsURL); detailsURL != "" {
		if len(detailsURL) > 2048 {
			http.Error(w, "details_url exceeds 2048 bytes", http.StatusBadRequest)
			return
		}
		parsed, err := url.Parse(detailsURL)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			http.Error(w, "details_url must be an https URL", http.StatusBadRequest)
			return
		}
		if err := s.Automations.SetAutomationRunDetailsURL(r.Context(), run.ID, parsed.String()); err == nil {
			s.notifyRunSlice(r.Context(), *run)
		}
	}

	for k, v := range payload.Outputs {
		key := strings.TrimSpace(k)
		if !automations.ValidOutputKey(key) {
			http.Error(w, fmt.Sprintf("invalid output key %q", k), http.StatusBadRequest)
			return
		}
		val := mask(v)
		if len(val) > automations.MaxRunOutputBytes {
			http.Error(w, fmt.Sprintf("output %q exceeds %d bytes", key, automations.MaxRunOutputBytes), http.StatusBadRequest)
			return
		}
		if err := s.Automations.SetAutomationRunOutput(r.Context(), run.ID, key, val); err != nil {
			writeArchiveError(w, grpcError(err))
			return
		}
	}

	statusOut := run.Status
	if outcome != "" {
		errText := ""
		if outcome != storage.AutomationRunSucceeded {
			errText = truncate(mask(strings.TrimSpace(payload.Error)), 2000)
			if errText == "" {
				errText = "external callback reported " + outcome
			}
		}
		updated, err := s.Automations.UpdateAutomationRun(r.Context(), run.ID, []string{storage.AutomationRunWaiting}, storage.AutomationRunUpdate{
			Status: outcome,
			Error:  errText,
		})
		if errors.Is(err, storage.ErrConflict) {
			current, gerr := s.Automations.GetAutomationRun(r.Context(), run.ID)
			if gerr == nil && current.Status == outcome {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": current.Status})
				return
			}
			http.Error(w, "run already finished", http.StatusGone)
			return
		}
		if err != nil {
			writeArchiveError(w, grpcError(err))
			return
		}
		statusOut = updated.Status
		s.notifyRunSlice(r.Context(), *updated)
		s.Engine.OnRunFinished(r.Context(), *updated)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": statusOut})
}

package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

const (
	maxInboundWebhookBodyBytes = 256 << 10
	stripeTimestampTolerance   = 5 * time.Minute
)

// ServeInboundWebhookHTTP handles POST /inbound-webhooks/{account}/{automation_id...}.
// Requests are authenticated against the automation's declared folder secret and
// signature scheme before recording a webhook event for automation fan-out.
func (s *AutomationRunService) ServeInboundWebhookHTTP(w http.ResponseWriter, r *http.Request) {
	if err := s.ready(); err != nil {
		http.Error(w, "automations are not enabled on this server", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/inbound-webhooks/")
	trimmed = strings.Trim(trimmed, "/")
	account, automationID, ok := strings.Cut(trimmed, "/")
	if !ok || strings.TrimSpace(account) == "" || strings.TrimSpace(automationID) == "" {
		http.NotFound(w, r)
		return
	}
	wh, err := s.Automations.GetInboundWebhook(r.Context(), account, automationID)
	if errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "failed to load inbound webhook", http.StatusInternalServerError)
		return
	}
	secrets, missing, err := s.Engine.SecretsFor(r.Context(), wh.Folder, []string{wh.SecretName})
	if err != nil {
		http.Error(w, "failed to resolve webhook secret", http.StatusInternalServerError)
		return
	}
	secretVal := secrets[wh.SecretName]
	if len(missing) > 0 || secretVal == "" {
		http.Error(w, "webhook secret is not configured", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInboundWebhookBodyBytes+1))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if len(body) > maxInboundWebhookBodyBytes {
		http.Error(w, "webhook payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	sigHeaderVal := r.Header.Get(wh.SignatureHeader)
	if !verifyInboundWebhookSignature(wh.SignatureScheme, secretVal, sigHeaderVal, body, time.Now().UTC()) {
		http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
		return
	}

	deliveryID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if deliveryID == "" {
		deliveryID = strings.TrimSpace(r.Header.Get("X-Gitslice-Delivery"))
	}
	if deliveryID == "" {
		deliveryID, _ = objectid.RandomID("whd")
	}

	headers := map[string]string{}
	sigHeaderLower := strings.ToLower(strings.TrimSpace(wh.SignatureHeader))
	for k, vals := range r.Header {
		if len(vals) == 0 {
			continue
		}
		lk := strings.ToLower(k)
		if lk == sigHeaderLower || lk == "authorization" || lk == "cookie" || lk == "x-api-key" || lk == "proxy-authorization" {
			continue
		}
		headers[lk] = vals[0]
	}

	var parsedJSON any
	if len(body) > 0 {
		var candidate any
		if json.Unmarshal(body, &candidate) == nil {
			parsedJSON = candidate
		}
	}

	eventData, err := json.Marshal(map[string]any{
		"account":       wh.Account,
		"folder":        wh.Folder,
		"automation_id": wh.AutomationID,
		"delivery_id":   deliveryID,
		"headers":       headers,
		"body":          string(body),
		"json":          parsedJSON,
	})
	if err != nil {
		http.Error(w, "failed to encode webhook event", http.StatusInternalServerError)
		return
	}

	targetRef, rerr := resolveAccountTargetRef(r.Context(), s.Auth, wh.Account, "")
	if rerr != nil {
		http.Error(w, "failed to resolve account target ref", http.StatusInternalServerError)
		return
	}
	if err := s.Engine.RecordEvent(r.Context(), storage.Event{
		Kind:           storage.EventInboundWebhook,
		TargetRef:      targetRef,
		ActorSubjectID: "webhook:" + wh.AutomationID,
		Data:           string(eventData),
	}); err != nil {
		if errors.Is(err, automations.ErrEventEmitterNotConfigured) {
			http.Error(w, "event emitter is not configured", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "failed to record webhook event", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"accepted":    true,
		"delivery_id": deliveryID,
	})
}

func verifyInboundWebhookSignature(scheme, secret, headerVal string, body []byte, now time.Time) bool {
	headerVal = strings.TrimSpace(headerVal)
	if secret == "" || headerVal == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case automations.WebhookSchemeBearer:
		token := headerVal
		if cut, ok := strings.CutPrefix(token, "Bearer "); ok {
			token = strings.TrimSpace(cut)
		} else if cut, ok := strings.CutPrefix(token, "bearer "); ok {
			token = strings.TrimSpace(cut)
		}
		return subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1
	case automations.WebhookSchemeStripeV1:
		var ts int64
		var sigs []string
		for _, part := range strings.Split(headerVal, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok {
				continue
			}
			switch strings.TrimSpace(k) {
			case "t":
				if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
					ts = parsed
				}
			case "v1":
				sigs = append(sigs, strings.TrimSpace(v))
			}
		}
		if ts == 0 || len(sigs) == 0 {
			return false
		}
		delta := now.Sub(time.Unix(ts, 0))
		if delta < 0 {
			delta = -delta
		}
		if delta > stripeTimestampTolerance {
			return false
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(strconv.FormatInt(ts, 10)))
		_, _ = mac.Write([]byte("."))
		_, _ = mac.Write(body)
		expected := mac.Sum(nil)
		for _, sigHex := range sigs {
			got, err := hex.DecodeString(sigHex)
			if err == nil && hmac.Equal(got, expected) {
				return true
			}
		}
		return false
	case automations.WebhookSchemeGitHubSHA256, automations.WebhookSchemeHMACSHA256, "":
		sigHex := strings.TrimPrefix(headerVal, "sha256=")
		sigHex = strings.TrimPrefix(sigHex, "SHA256=")
		got, err := hex.DecodeString(strings.TrimSpace(sigHex))
		if err != nil {
			return false
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		return hmac.Equal(got, mac.Sum(nil))
	default:
		return false
	}
}

package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

func hmacHex(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyInboundWebhookSignatureSchemes(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	body := []byte(`{"action":"opened"}`)
	secret := "whsec_test_12345"

	// hmac-sha256
	sig := hmacHex(secret, body)
	if !verifyInboundWebhookSignature(automations.WebhookSchemeHMACSHA256, secret, "sha256="+sig, body, now) {
		t.Fatal("hmac-sha256 valid signature rejected")
	}
	if !verifyInboundWebhookSignature(automations.WebhookSchemeHMACSHA256, secret, sig, body, now) {
		t.Fatal("hmac-sha256 raw hex signature rejected")
	}
	if verifyInboundWebhookSignature(automations.WebhookSchemeHMACSHA256, secret, "sha256=deadbeef", body, now) {
		t.Fatal("hmac-sha256 invalid signature accepted")
	}

	// github-sha256
	if !verifyInboundWebhookSignature(automations.WebhookSchemeGitHubSHA256, secret, "sha256="+sig, body, now) {
		t.Fatal("github-sha256 valid signature rejected")
	}

	// stripe-v1
	ts := strconv.FormatInt(now.Unix(), 10)
	stripeSig := hmacHex(secret, append([]byte(ts+"."), body...))
	if !verifyInboundWebhookSignature(automations.WebhookSchemeStripeV1, secret, fmt.Sprintf("t=%s,v1=%s", ts, stripeSig), body, now) {
		t.Fatal("stripe-v1 valid signature rejected")
	}
	oldTS := strconv.FormatInt(now.Add(-10*time.Minute).Unix(), 10)
	oldStripeSig := hmacHex(secret, append([]byte(oldTS+"."), body...))
	if verifyInboundWebhookSignature(automations.WebhookSchemeStripeV1, secret, fmt.Sprintf("t=%s,v1=%s", oldTS, oldStripeSig), body, now) {
		t.Fatal("stripe-v1 expired timestamp accepted")
	}

	// bearer
	if !verifyInboundWebhookSignature(automations.WebhookSchemeBearer, secret, "Bearer "+secret, body, now) {
		t.Fatal("bearer valid token rejected")
	}
	if verifyInboundWebhookSignature(automations.WebhookSchemeBearer, secret, "Bearer wrong", body, now) {
		t.Fatal("bearer wrong token accepted")
	}
}

func TestServeInboundWebhookHTTP(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "hookorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "hookorg",
		Name:    "ALERT_WEBHOOK_SECRET",
		Value:   "s3cr3t-key",
		Scope:   &corev1.SecretScope{Paths: []string{"/hookorg/ops"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Automations.SyncFolderInboundWebhooks(context.Background(), "hookorg", "/hookorg/ops", []storage.InboundWebhook{{
		Account:         "hookorg",
		Folder:          "/hookorg/ops",
		AutomationID:    "ops/alert-triage",
		SecretName:      "ALERT_WEBHOOK_SECRET",
		SignatureHeader: "X-Hub-Signature-256",
		SignatureScheme: automations.WebhookSchemeGitHubSHA256,
	}}); err != nil {
		t.Fatal(err)
	}

	engine, _, runSvc := newAutomationTestServices(mem, "dispatch-secret")
	var recorded []storage.Event
	engine.SetEventEmitter(func(_ context.Context, ev storage.Event) error {
		recorded = append(recorded, ev)
		return nil
	})

	// 1. Unknown webhook -> 404
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/inbound-webhooks/hookorg/ops/does-not-exist", bytes.NewReader([]byte(`{}`)))
	runSvc.ServeInboundWebhookHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown webhook status = %d, want 404", rec.Code)
	}

	// 2. Bad signature -> 401
	body := []byte(`{"severity":"high","service":"billing"}`)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/inbound-webhooks/hookorg/ops/alert-triage", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256=0000")
	runSvc.ServeInboundWebhookHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig status = %d, want 401", rec.Code)
	}
	if len(recorded) != 0 {
		t.Fatalf("recorded %d events on bad sig, want 0", len(recorded))
	}

	// 3. Valid signature -> 202 Accepted, event recorded with sanitized headers and parsed JSON
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/inbound-webhooks/hookorg/ops/alert-triage", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hmacHex("s3cr3t-key", body))
	req.Header.Set("X-Custom-Source", "pagerduty")
	req.Header.Set("Authorization", "Bearer should-be-stripped")
	runSvc.ServeInboundWebhookHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid sig status = %d body=%s, want 202", rec.Code, rec.Body.String())
	}
	if len(recorded) != 1 || recorded[0].Kind != storage.EventInboundWebhook {
		t.Fatalf("recorded = %+v, want 1 webhook event", recorded)
	}
	var payload struct {
		Account      string            `json:"account"`
		Folder       string            `json:"folder"`
		AutomationID string            `json:"automation_id"`
		Headers      map[string]string `json:"headers"`
		JSON         map[string]any    `json:"json"`
	}
	if err := json.Unmarshal([]byte(recorded[0].Data), &payload); err != nil {
		t.Fatalf("unmarshal event data: %v", err)
	}
	if payload.Account != "hookorg" || payload.AutomationID != "ops/alert-triage" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.Headers["x-custom-source"] != "pagerduty" {
		t.Fatalf("headers = %+v", payload.Headers)
	}
	if _, leaked := payload.Headers["authorization"]; leaked {
		t.Fatalf("authorization header leaked: %+v", payload.Headers)
	}
	if _, leaked := payload.Headers["x-hub-signature-256"]; leaked {
		t.Fatalf("signature header leaked: %+v", payload.Headers)
	}
	if payload.JSON["service"] != "billing" {
		t.Fatalf("json = %+v", payload.JSON)
	}
}

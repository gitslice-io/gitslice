package doorbell

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Golden wire-contract vectors shared with workers/doorbell (doorbell/src/auth.ts).
// Any change here MUST stay byte-identical with the Cloudflare Worker test vectors.
const (
	goldenDoorbellSecret = "golden-doorbell-secret-v1"
	goldenDoorbellToken  = "gsdb1.runner_01.1900000000.023fd91235663ba1307e57cb9d9b705adf7cd9ec650b3a4f8b8eb10138ca3751"

	goldenRingBody = `{"daemon_id":"runner_01","eligible_queued":3,"queued":3,"runner_id":"runner_01","ts":1900000000}`
	goldenRingSig  = "cd9a2a1751646fd31832904f81919b466acabe6f72e220ebb3ef5901fff705f1"

	goldenAlarmPendingBody = `{"hold_ms":30000,"ts":1900000000,"wake_at_ms":1900000060000}`
	goldenAlarmPendingSig  = "9346a3393f3ddd447764e4a00d4c86f21e25a7fe91b1395ed076a32de198eb9a"

	goldenAlarmResolveBody = `{"committed":true,"pending_seq":42,"ts":1900000000,"wake_at_ms":1900000060000}`
	goldenAlarmResolveSig  = "f8deafb4fff057fffec0852333094ffd4224db73c0f82ad9143608a9a170d56e"

	goldenAlarmSeedBody = `{"floor_seq":100,"ts":1900000000}`
	goldenAlarmSeedSig  = "a7f0fd6f04f8e65ae46d19986248ca071e204c66bdfead4e9f6c772f99763ca0"

	goldenSchedulerTickBody = `{"expired_seqs":[3,7],"min_active_seq":8,"ts":1900000000}`
	goldenSchedulerTickSig  = "ab1f7cde1c70e4bbb1713dab2d07d8c113e695a35c72c0a7a609832eaf7176e6"
)

func TestDoorbellWireContractGoldenVectors(t *testing.T) {
	bell, err := New("https://doorbell.example.com", goldenDoorbellSecret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if got := bell.Token("runner_01", time.Unix(1900000000, 0).UTC()); got != goldenDoorbellToken {
		t.Fatalf("Token = %q, want %q", got, goldenDoorbellToken)
	}

	if got := bell.mac("ring", goldenRingBody); got != goldenRingSig {
		t.Fatalf("ring HMAC = %q, want %q", got, goldenRingSig)
	}
	if got := bell.mac("alarm", goldenAlarmPendingBody); got != goldenAlarmPendingSig {
		t.Fatalf("alarm/pending HMAC = %q, want %q", got, goldenAlarmPendingSig)
	}
	if got := bell.mac("alarm", goldenAlarmResolveBody); got != goldenAlarmResolveSig {
		t.Fatalf("alarm/resolve HMAC = %q, want %q", got, goldenAlarmResolveSig)
	}
	if got := bell.mac("alarm", goldenAlarmSeedBody); got != goldenAlarmSeedSig {
		t.Fatalf("alarm/seed HMAC = %q, want %q", got, goldenAlarmSeedSig)
	}
	if got := bell.mac("scheduler-tick", goldenSchedulerTickBody); got != goldenSchedulerTickSig {
		t.Fatalf("scheduler-tick HMAC = %q, want %q", got, goldenSchedulerTickSig)
	}

	if !bell.VerifySchedulerTick([]byte(goldenSchedulerTickBody), goldenSchedulerTickSig) {
		t.Fatal("VerifySchedulerTick rejected canonical golden vector")
	}
	if !bell.VerifySchedulerTick([]byte(goldenSchedulerTickBody), "  "+goldenSchedulerTickSig+"  ") {
		t.Fatal("VerifySchedulerTick should trim surrounding whitespace")
	}
	if bell.VerifySchedulerTick([]byte(goldenSchedulerTickBody+" "), goldenSchedulerTickSig) {
		t.Fatal("VerifySchedulerTick accepted tampered body")
	}
	if bell.VerifySchedulerTick([]byte(goldenSchedulerTickBody), goldenAlarmPendingSig) {
		t.Fatal("VerifySchedulerTick accepted wrong-purpose signature")
	}
	if bell.VerifySchedulerTick([]byte(goldenSchedulerTickBody), "") {
		t.Fatal("VerifySchedulerTick accepted empty signature")
	}
}

func TestDoorbellAlarmAndRingHTTPWireContract(t *testing.T) {
	type seenReq struct {
		path string
		sig  string
		body []byte
	}
	var seen []seenReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sig := r.Header.Get("X-Gitslice-Doorbell-Signature")
		seen = append(seen, seenReq{path: r.URL.Path, sig: sig, body: body})

		verifier, _ := New("http://x", goldenDoorbellSecret)
		purpose := "alarm"
		if r.URL.Path == "/ring" {
			purpose = "ring"
		}
		if sig != verifier.mac(purpose, string(body)) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/ring":
			_, _ = w.Write([]byte(`{"listening":3}`))
		case "/alarm/pending":
			_, _ = w.Write([]byte(`{"pending_seq":42,"alarm_gen":7}`))
		case "/alarm/resolve", "/alarm/seed":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bell, err := New(srv.URL, goldenDoorbellSecret)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()
	listening, err := bell.Ring(ctx, "runner_01", 3)
	if err != nil || listening != 3 {
		t.Fatalf("Ring = (%d, %v), want (3, nil)", listening, err)
	}

	wakeAt := time.UnixMilli(1900000060000).UTC()
	pendingSeq, alarmGen, err := bell.PreArmAlarm(ctx, wakeAt, 30*time.Second)
	if err != nil || pendingSeq != 42 || alarmGen != 7 {
		t.Fatalf("PreArmAlarm = (%d, %d, %v), want (42, 7, nil)", pendingSeq, alarmGen, err)
	}
	if err := bell.ResolveAlarm(ctx, 42, true, wakeAt); err != nil {
		t.Fatalf("ResolveAlarm: %v", err)
	}
	if err := bell.SeedAlarm(ctx, 100); err != nil {
		t.Fatalf("SeedAlarm: %v", err)
	}

	if len(seen) != 4 {
		t.Fatalf("saw %d requests, want 4", len(seen))
	}

	// Verify Ring payload includes runner_id, daemon_id, eligible_queued, queued, and fresh ts.
	var ringMsg map[string]any
	if err := json.Unmarshal(seen[0].body, &ringMsg); err != nil {
		t.Fatalf("unmarshal /ring: %v", err)
	}
	if ringMsg["runner_id"] != "runner_01" || ringMsg["daemon_id"] != "runner_01" || ringMsg["eligible_queued"] != float64(3) || ringMsg["queued"] != float64(3) {
		t.Fatalf("unexpected /ring payload: %+v", ringMsg)
	}
	if ts, ok := ringMsg["ts"].(float64); !ok || ts <= 0 {
		t.Fatalf("/ring missing valid ts: %+v", ringMsg)
	}

	// Verify /alarm/pending payload includes wake_at_ms, hold_ms, and fresh ts.
	var pendingMsg map[string]any
	if err := json.Unmarshal(seen[1].body, &pendingMsg); err != nil {
		t.Fatalf("unmarshal /alarm/pending: %v", err)
	}
	if pendingMsg["wake_at_ms"] != float64(1900000060000) || pendingMsg["hold_ms"] != float64(30000) {
		t.Fatalf("unexpected /alarm/pending payload: %+v", pendingMsg)
	}
	if ts, ok := pendingMsg["ts"].(float64); !ok || ts <= 0 {
		t.Fatalf("/alarm/pending missing valid ts: %+v", pendingMsg)
	}

	// Verify /alarm/resolve payload includes pending_seq, committed, wake_at_ms, and fresh ts.
	var resolveMsg map[string]any
	if err := json.Unmarshal(seen[2].body, &resolveMsg); err != nil {
		t.Fatalf("unmarshal /alarm/resolve: %v", err)
	}
	if resolveMsg["pending_seq"] != float64(42) || resolveMsg["committed"] != true || resolveMsg["wake_at_ms"] != float64(1900000060000) {
		t.Fatalf("unexpected /alarm/resolve payload: %+v", resolveMsg)
	}

	// Verify /alarm/seed payload includes floor_seq and fresh ts.
	var seedMsg map[string]any
	if err := json.Unmarshal(seen[3].body, &seedMsg); err != nil {
		t.Fatalf("unmarshal /alarm/seed: %v", err)
	}
	if seedMsg["floor_seq"] != float64(100) {
		t.Fatalf("unexpected /alarm/seed payload: %+v", seedMsg)
	}
}

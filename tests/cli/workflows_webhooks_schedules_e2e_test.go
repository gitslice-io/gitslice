package cli_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/servicetoken"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server"
)

type schedulerTickRequest struct {
	ExpiredSeqs  []int64
	MinActiveSeq int64
}

type schedulerTickResponse struct {
	NextWakeAt *time.Time
	FencedSeqs []int64
}

func signWebhookHMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func signSchedulerTickHMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("scheduler-tick"))
	mac.Write([]byte{0})
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// TestWorkflowInboundWebhookLiveHTTPE2E tests live HTTP POST /v1/webhooks/{account}/{workflow_id}
// against a real Postgres server: invalid HMAC rejection, missing required delivery ID rejection,
// valid HMAC acceptance + live HTTP workflow execution, and delivery-ID deduplication.
func TestWorkflowInboundWebhookLiveHTTPE2E(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	var deliveredCount atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		deliveredCount.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer receiver.Close()

	const webhookSecret = "e2e-live-webhook-hmac-secret"
	runCLIStreamsWithInput(t, home, ws, webhookSecret, "slice", "secret", "set", "acme/payment", "HOOK_SECRET")

	writeWorkspaceFile(t, ws, "acme/payment/.gitslice/workflows/hook-deploy.yaml", fmt.Sprintf(`version: 2
on:
  webhook:
    secret: HOOK_SECRET
    signature_header: X-Hub-Signature-256
    delivery_id_header: X-Delivery-Id
    require_delivery_id: true
runs_on:
  self_hosted: [hook-e2e]
  host_exec: true
bash:
  checkout: folder
  run: |
    curl -fsS -X POST -d '{"source":"webhook-e2e"}' %s/deployed >/dev/null
`, receiver.URL))
	runCLI(t, home, ws, "create", "--all", "--message", "inbound webhook workflow")
	runCLI(t, home, ws, "submit")

	waitUntil(t, "workflow catalog to project payment/hook-deploy", 15*time.Second, func() bool {
		out, err := runCLIResult(home, ws, "workflow", "ls", "/acme/payment")
		return err == nil && strings.Contains(out, "payment/hook-deploy")
	})

	daemonDir := t.TempDir()
	startRunnerDaemonForTest(
		t, home, daemonDir,
		"--account", "acme",
		"--label", "hook-e2e",
		"--name", "hook-e2e-runner",
	)
	waitForRunnerOnlineByName(t, home, ws, "hook-e2e-runner")

	webhookURL := "http://" + ts.httpAddr + "/v1/webhooks/acme/payment/hook-deploy"
	payload := []byte(`{"ref":"main","deploy":"canary"}`)
	validSig := signWebhookHMAC(webhookSecret, payload)

	postWebhook := func(sig, deliveryID string) (*http.Response, []byte) {
		req, err := http.NewRequest(http.MethodPost, webhookURL, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if sig != "" {
			req.Header.Set("X-Hub-Signature-256", sig)
		}
		if deliveryID != "" {
			req.Header.Set("X-Delivery-Id", deliveryID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", webhookURL, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, body
	}

	// 1. Invalid HMAC signature -> 401 Unauthorized, no execution.
	respBadSig, bodyBadSig := postWebhook("sha256=0000000000000000000000000000000000000000000000000000000000000000", "deliv-bad-sig")
	if respBadSig.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid signature status=%d body=%s, want 401", respBadSig.StatusCode, string(bodyBadSig))
	}
	if deliveredCount.Load() != 0 {
		t.Fatalf("invalid signature triggered delivery: count=%d", deliveredCount.Load())
	}

	// 2. Missing delivery ID when require_delivery_id=true -> 400 Bad Request.
	respNoID, bodyNoID := postWebhook(validSig, "")
	if respNoID.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing delivery ID status=%d body=%s, want 400", respNoID.StatusCode, string(bodyNoID))
	}

	// 3. Valid HMAC + delivery ID -> 202 Accepted, workflow executes and succeeds.
	respOK, bodyOK := postWebhook(validSig, "deliv-e2e-1001")
	if respOK.StatusCode != http.StatusAccepted {
		t.Fatalf("valid webhook status=%d body=%s, want 202", respOK.StatusCode, string(bodyOK))
	}
	var res1 struct {
		EventID      string `json:"event_id"`
		RunID        string `json:"run_id"`
		Deduplicated bool   `json:"deduplicated"`
	}
	if err := json.Unmarshal(bodyOK, &res1); err != nil {
		t.Fatalf("unmarshal webhook #1 response: %v body=%s", err, string(bodyOK))
	}
	if res1.Deduplicated || res1.RunID == "" || res1.EventID == "" {
		t.Fatalf("unexpected webhook #1 response: %+v", res1)
	}

	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(readToken(t, home)), 45*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	wfClient := corev1.NewWorkflowServiceClient(conn)

	waitUntil(t, "webhook run #1 to complete successfully", 20*time.Second, func() bool {
		r, gerr := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: res1.RunID})
		return gerr == nil && r.GetPhase() == "completed" && r.GetConclusion() == "success"
	})
	if got := deliveredCount.Load(); got != 1 {
		t.Fatalf("receiver delivery count after webhook #1 = %d, want 1", got)
	}

	// 4. Replay with same delivery ID -> 200 OK deduplicated, no second run or HTTP delivery.
	respDup, bodyDup := postWebhook(validSig, "deliv-e2e-1001")
	if respDup.StatusCode != http.StatusOK {
		t.Fatalf("duplicate webhook status=%d body=%s, want 200", respDup.StatusCode, string(bodyDup))
	}
	var resDup struct {
		EventID      string `json:"event_id"`
		Deduplicated bool   `json:"deduplicated"`
	}
	if err := json.Unmarshal(bodyDup, &resDup); err != nil {
		t.Fatalf("unmarshal duplicate webhook response: %v body=%s", err, string(bodyDup))
	}
	if !resDup.Deduplicated || resDup.EventID != res1.EventID {
		t.Fatalf("expected deduplicated=true event_id=%s, got %+v", res1.EventID, resDup)
	}
	if got := deliveredCount.Load(); got != 1 {
		t.Fatalf("duplicate delivery triggered extra execution: count=%d", got)
	}

	// 5. Distinct delivery ID -> 202 Accepted, second run executes.
	resp2, body2 := postWebhook(validSig, "deliv-e2e-1002")
	if resp2.StatusCode != http.StatusAccepted {
		t.Fatalf("second distinct webhook status=%d body=%s, want 202", resp2.StatusCode, string(body2))
	}
	var res2 struct {
		RunID        string `json:"run_id"`
		Deduplicated bool   `json:"deduplicated"`
	}
	if err := json.Unmarshal(body2, &res2); err != nil {
		t.Fatalf("unmarshal webhook #2 response: %v", err)
	}
	if res2.Deduplicated || res2.RunID == "" || res2.RunID == res1.RunID {
		t.Fatalf("unexpected webhook #2 response: %+v", res2)
	}
	waitUntil(t, "webhook run #2 to complete successfully", 20*time.Second, func() bool {
		r, gerr := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: res2.RunID})
		return gerr == nil && r.GetPhase() == "completed" && r.GetConclusion() == "success"
	})
	if got := deliveredCount.Load(); got != 2 {
		t.Fatalf("receiver delivery count after webhook #2 = %d, want 2", got)
	}
}

// customTestServer wraps server.Run with caller-supplied server.Config overrides
// (such as Doorbell, ClientPolicy, or S3/MinIO) while preserving ts.restart semantics.
type customTestServer struct {
	*testServer
	configure func(*server.Config)
}

func startCustomTestServer(t *testing.T, configure func(*server.Config)) *customTestServer {
	t.Helper()
	databaseURL := os.Getenv("GITSLICE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set GITSLICE_TEST_DATABASE_URL to run real Postgres CLI e2e tests")
	}
	cliServerSlots <- struct{}{}
	t.Cleanup(func() { <-cliServerSlots })
	testDBURL, dbName := createTestDBFromTemplate(t, databaseURL)
	t.Cleanup(func() { dropTestDatabase(t, databaseURL, dbName) })
	servicePriv, servicePub, err := servicetoken.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	objectRoot := t.TempDir()
	objectStore, err := filesystem.New(objectRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := treestore.New(objectStore).EnsureEmptyRoot(context.Background()); err != nil {
		t.Fatal(err)
	}
	cts := &customTestServer{
		testServer: &testServer{
			addr:         freeAddr(t),
			httpAddr:     freeAddr(t),
			gitAddr:      freeAddr(t),
			databaseURL:  testDBURL,
			schema:       "public",
			objectRoot:   objectRoot,
			servicePriv:  servicePriv,
			servicePub:   servicePub,
			memberTokens: map[string]string{},
		},
		configure: configure,
	}
	cts.startCustom(t)
	t.Cleanup(func() { cts.stop(t) })
	return cts
}

func (cts *customTestServer) startCustom(t *testing.T) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		err := cts.launchCustom(t)
		if err == nil {
			break
		}
		cts.cancel()
		cts.cancel = nil
		if attempt < 3 && retryableStartupError(err) {
			cts.addr, cts.httpAddr, cts.gitAddr = freeAddr(t), freeAddr(t), freeAddr(t)
			continue
		}
		t.Fatal(err)
	}
	waitForHTTPGateway(t, cts.httpAddr)
	waitForGitHTTP(t, cts.gitAddr)
}

func (cts *customTestServer) launchCustom(t *testing.T) error {
	t.Helper()
	cts.ctx, cts.cancel = context.WithCancel(context.Background())
	cts.errCh = make(chan error, 1)
	cfg := server.Config{
		Network: server.NetworkConfig{
			GRPCAddr:                    cts.addr,
			HTTPAddr:                    cts.httpAddr,
			HTTPAllowedOrigin:           "http://web.test",
			GitHTTPAddr:                 cts.gitAddr,
			OutboundAllowPrivateTargets: true,
		},
		Storage: server.StorageConfig{
			DatabaseURL:     databaseURLWithSearchPath(t, cts.databaseURL, cts.schema),
			RunMigrations:   false,
			ObjectStoreRoot: cts.objectRoot,
			GitCacheRoot:    filepath.Join(cts.objectRoot, "git-cache"),
		},
		Auth: server.AuthConfig{
			ServiceToken: servicetoken.Config{
				PublicKeyPEM: cts.servicePub,
				Issuer:       servicetoken.DefaultIssuer,
			},
			OperatorSubjects:   cts.operatorSubjects,
			AgentSignupEnabled: cts.agentSignup,
			AgentSignupPerHour: 100,
		},
		Workers: server.WorkersConfig{
			DisableBlameWarmer: true,
		},
	}
	if cts.configure != nil {
		cts.configure(&cfg)
	}
	go func() {
		cts.errCh <- server.Run(cts.ctx, cfg)
	}()
	return waitForHealth(cts.addr, cts.errCh)
}

func (cts *customTestServer) restartCustom(t *testing.T) {
	t.Helper()
	cts.stop(t)
	cts.startCustom(t)
}

type fakeDoorbellAlarmServer struct {
	mu            sync.Mutex
	nextSeq       int64
	alarmGen      int64
	seedCalls     int
	lastSeedFloor int64
	preArmSeqs    []int64
	resolveCount  int
	secret        string
	srv           *httptest.Server
}

func newFakeDoorbellAlarmServer(t *testing.T, secret string) *fakeDoorbellAlarmServer {
	t.Helper()
	f := &fakeDoorbellAlarmServer{secret: secret}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()

		// Verify HMAC signature on alarm calls.
		if strings.HasPrefix(r.URL.Path, "/alarm/") {
			mac := hmac.New(sha256.New, []byte(f.secret))
			mac.Write([]byte("alarm"))
			mac.Write([]byte{0})
			mac.Write(body)
			want := hex.EncodeToString(mac.Sum(nil))
			if got := strings.TrimSpace(r.Header.Get("X-Gitslice-Doorbell-Signature")); !hmac.Equal([]byte(got), []byte(want)) {
				http.Error(w, "bad alarm signature", http.StatusUnauthorized)
				return
			}
		}

		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/alarm/seed":
			var req struct {
				FloorSeq int64 `json:"floor_seq"`
			}
			_ = json.Unmarshal(body, &req)
			f.seedCalls++
			if req.FloorSeq > f.lastSeedFloor {
				f.lastSeedFloor = req.FloorSeq
			}
			if req.FloorSeq > f.nextSeq {
				f.nextSeq = req.FloorSeq
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/alarm/pending":
			f.nextSeq++
			f.alarmGen++
			seq := f.nextSeq
			gen := f.alarmGen
			f.preArmSeqs = append(f.preArmSeqs, seq)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pending_seq": seq,
				"alarm_gen":   gen,
			})
		case "/alarm/resolve":
			f.resolveCount++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/ring":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"listening":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDoorbellAlarmServer) resetCold() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSeq = 0
	f.alarmGen = 0
}

func (f *fakeDoorbellAlarmServer) stats() (seedCalls int, lastFloor int64, preArmSeqs []int64, resolveCount int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seedCalls, f.lastSeedFloor, append([]int64(nil), f.preArmSeqs...), f.resolveCount
}

// TestWorkflowScheduledRunAlarmTickAndRestartRecoveryE2E tests:
//  1. Scheduled workflow projection & durable dispatch via HMAC-signed POST /internal/scheduler-tick.
//  2. Durable alarm pre-arm/resolve persistence (via wait_for_callback workflow + scheduler watermarks).
//  3. Full server restart (restartCustom) + cold alarm coordinator state, verifying that
//     ensureAlarmsSeeded re-seeds strictly above persisted MaxSchedulerAlarmSeq without
//     ErrFenceAborted, and scheduled + callback workflows continue executing cleanly.
func TestWorkflowScheduledRunAlarmTickAndRestartRecoveryE2E(t *testing.T) {
	t.Parallel()
	const doorbellSecret = "e2e-doorbell-alarm-secret"
	bell := newFakeDoorbellAlarmServer(t, doorbellSecret)

	var scheduledDeliveries atomic.Int32
	var callbackDeliveries atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		switch r.URL.Path {
		case "/scheduled":
			scheduledDeliveries.Add(1)
		case "/callback-start":
			callbackDeliveries.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer receiver.Close()

	cts := startCustomTestServer(t, func(cfg *server.Config) {
		cfg.Integrations.DoorbellURL = bell.srv.URL
		cfg.Integrations.DoorbellSecret = doorbellSecret
		cfg.Integrations.CallbackBaseURL = "http://" + cfg.Network.HTTPAddr
	})

	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, cts.testServer, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	// Commit a scheduled cron workflow executed by a live runnerd (every claim
	// pre-arms a durable lease-deadline alarm in Postgres scheduler_alarm_claims).
	writeWorkspaceFile(t, ws, "acme/payment/.gitslice/workflows/nightly-ping.yaml", fmt.Sprintf(`version: 2
on:
  schedule:
    cron: "*/15 * * * *"
    timezone: UTC
runs_on:
  self_hosted: [sched-e2e]
  host_exec: true
bash:
  checkout: folder
  run: |
    curl -fsS -X POST -d '{"kind":"scheduled"}' %s/scheduled >/dev/null
`, receiver.URL))
	runCLI(t, home, ws, "create", "--all", "--message", "scheduled cron workflow")
	runCLI(t, home, ws, "submit")

	daemonDir := t.TempDir()
	startRunnerDaemonForTest(
		t, home, daemonDir,
		"--account", "acme",
		"--label", "sched-e2e",
		"--name", "sched-e2e-runner",
	)
	waitForRunnerOnlineByName(t, home, ws, "sched-e2e-runner")

	db, err := sql.Open("pgx", cts.databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	waitUntil(t, "workflow_schedules row for payment/nightly-ping to be projected", 15*time.Second, func() bool {
		var count int
		if qerr := db.QueryRow(`SELECT COUNT(*) FROM workflow_schedules WHERE account_id = 'acme' AND workflow_id = 'payment/nightly-ping'`).Scan(&count); qerr != nil {
			return false
		}
		return count == 1
	})

	postSchedulerTick := func(req schedulerTickRequest, sign bool) (*http.Response, []byte) {
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		httpReq, err := http.NewRequest(http.MethodPost, "http://"+cts.httpAddr+"/internal/scheduler-tick", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if sign {
			httpReq.Header.Set("X-Gitslice-Scheduler-Signature", signSchedulerTickHMAC(doorbellSecret, raw))
		}
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			t.Fatalf("POST /internal/scheduler-tick: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, body
	}

	// 1. Unsigned / tampered scheduler tick must be rejected with 401.
	respUnsigned, _ := postSchedulerTick(schedulerTickRequest{}, false)
	if respUnsigned.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned scheduler tick status=%d, want 401", respUnsigned.StatusCode)
	}

	// 2. Make the schedule due in the past (t - 20m) and dispatch via signed /internal/scheduler-tick.
	due1 := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Minute)
	if _, err := db.Exec(`UPDATE workflow_schedules SET next_fire_at = $1 WHERE account_id = 'acme' AND workflow_id = 'payment/nightly-ping'`, due1); err != nil {
		t.Fatalf("fast-forward workflow_schedules (1): %v", err)
	}

	respTick1, bodyTick1 := postSchedulerTick(schedulerTickRequest{}, true)
	if respTick1.StatusCode != http.StatusOK {
		t.Fatalf("signed scheduler tick #1 status=%d body=%s", respTick1.StatusCode, string(bodyTick1))
	}
	var tickOut1 schedulerTickResponse
	if err := json.Unmarshal(bodyTick1, &tickOut1); err != nil {
		t.Fatalf("decode tick #1 response: %v body=%s", err, string(bodyTick1))
	}

	token := readToken(t, home)
	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(token), 60*time.Second)
	defer cancel()
	conn1 := dialTestGRPC(t, cts.addr)
	wfClient1 := corev1.NewWorkflowServiceClient(conn1)

	waitUntil(t, "scheduled run #1 to complete", 20*time.Second, func() bool {
		if scheduledDeliveries.Load() < 1 {
			return false
		}
		res, lerr := wfClient1.ListRuns(grpcCtx, &corev1.ListRunsRequest{
			Account:    "acme",
			WorkflowId: "payment/nightly-ping",
		})
		if lerr != nil || len(res.GetRuns()) < 1 {
			return false
		}
		return res.GetRuns()[0].GetPhase() == "completed" && res.GetRuns()[0].GetConclusion() == "success"
	})

	_ = conn1.Close()

	// 3. Advance persisted scheduler watermark high (seq=25) via signed scheduler tick,
	// then simulate a cold restart of BOTH the server and the Doorbell DO (nextSeq -> 0).
	respFence, bodyFence := postSchedulerTick(schedulerTickRequest{
		ExpiredSeqs:  []int64{25},
		MinActiveSeq: 26,
	}, true)
	if respFence.StatusCode != http.StatusOK {
		t.Fatalf("fencing tick status=%d body=%s", respFence.StatusCode, string(bodyFence))
	}

	preSeedCalls, _, preSeqs, _ := bell.stats()
	var preRestartMaxSeq int64
	for _, s := range preSeqs {
		if s > preRestartMaxSeq {
			preRestartMaxSeq = s
		}
	}
	if preRestartMaxSeq <= 0 {
		t.Fatalf("expected durable pre-arm alarm sequence before restart, got preSeqs=%v", preSeqs)
	}

	// Simulate cold restart of BOTH the Gitslice server AND the Doorbell DO (nextSeq resets to 0).
	bell.resetCold()
	cts.restartCustom(t)

	// Re-dial gRPC against the restarted server.
	conn2 := dialTestGRPC(t, cts.addr)
	defer conn2.Close()
	wfClient2 := corev1.NewWorkflowServiceClient(conn2)

	// 4. After restart, fast-forward the schedule to a distinct due timestamp and
	// dispatch via signed /internal/scheduler-tick. When runnerd claims and executes
	// scheduled run #2, ensureAlarmsSeeded must re-seed strictly above the persisted
	// Postgres MaxSchedulerAlarmSeq without ErrFenceAborted.
	due2 := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Minute)
	if _, err := db.Exec(`UPDATE workflow_schedules SET next_fire_at = $1 WHERE account_id = 'acme' AND workflow_id = 'payment/nightly-ping'`, due2); err != nil {
		t.Fatalf("fast-forward workflow_schedules (2): %v", err)
	}
	respTick2, bodyTick2 := postSchedulerTick(schedulerTickRequest{}, true)
	if respTick2.StatusCode != http.StatusOK {
		t.Fatalf("post-restart scheduler tick status=%d body=%s", respTick2.StatusCode, string(bodyTick2))
	}

	waitUntil(t, "scheduled run #2 after restart to execute and complete without ErrFenceAborted", 30*time.Second, func() bool {
		if scheduledDeliveries.Load() < 2 {
			return false
		}
		res, lerr := wfClient2.ListRuns(grpcCtx, &corev1.ListRunsRequest{
			Account:    "acme",
			WorkflowId: "payment/nightly-ping",
		})
		if lerr != nil || len(res.GetRuns()) < 2 {
			return false
		}
		completed := 0
		for _, r := range res.GetRuns() {
			if r.GetPhase() == "completed" && r.GetConclusion() == "success" {
				completed++
			}
		}
		return completed >= 2
	})

	seedCalls, lastFloor, preArmSeqs, resolveCount := bell.stats()
	if seedCalls <= preSeedCalls || lastFloor < preRestartMaxSeq {
		t.Fatalf("expected AlarmCoordinator re-seeding above persisted floor >= %d after restart; got seedCalls=%d (pre=%d) lastFloor=%d preArmSeqs=%v",
			preRestartMaxSeq, seedCalls, preSeedCalls, lastFloor, preArmSeqs)
	}
	if len(preArmSeqs) == 0 || preArmSeqs[len(preArmSeqs)-1] <= preRestartMaxSeq {
		t.Fatalf("expected post-restart pre-arm seq > %d, got preArmSeqs=%v", preRestartMaxSeq, preArmSeqs)
	}
	if resolveCount == 0 {
		t.Fatalf("expected alarm resolve calls after restart, got 0")
	}
}

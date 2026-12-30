package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

// Golden wire-contract vectors shared with workers/workflow-dispatch
// (workflow-dispatch/src/crypto.ts & src/index.ts).
// Any change here MUST stay byte-identical with the Cloudflare Worker test vectors.
const (
	goldenDispatchSecret         = "golden-dispatch-secret-v1"
	goldenWorkflowTokenKeyHex    = "7cb53d054e39e9f06c495f3501c6fb21ef5e6e402fdb0cf94f8406e2dffeda8b"
	goldenDispatchRunWorkerBody  = `{"account":"acme","action":"worker","attempt":1,"run_id":"wrun_01abc","ts":1900000000}`
	goldenDispatchRunWorkerSig   = "fe57ea3b9de2537551ebf0196b32c3628a90e216515ce317d15508c55fa7bc9a"
	goldenDispatchRunBashBody    = `{"account":"acme","action":"bash","attempt":2,"run_id":"run_02xyz","ts":1900000000}`
	goldenDispatchRunBashSig     = "eda87a1736918803ba49f39e77f7d312c64e6aa80bd265ced34291aefdedf552"
	goldenDispatchCancelBody     = `{"run_id":"wrun_01abc","ts":1900000000}`
	goldenDispatchCancelSig      = "9f8a91f8f4b2c5570bcf53144d73f9a5d3d3819b33cdb1955db662f807d1024e"
	goldenCallbackWRunRawToken   = "51b718525834b0ebefff1de806a2da5339d7300ec9f8ccab8798d99098a73438"
	goldenCallbackWRunTokenHash  = "sha256:e216ac0193cbf15a664e52f32c95c9de78018831e01a692c96d0af661389f8dc"
	goldenCallbackLegacyRawToken = "39310dd19f33c79684047a2ab78594e27605f01c6c674a9459a3298153a4ce8c"
	goldenCallbackLegacyHash     = "sha256:ab999022113d829a28d190f612a6df170292dda53561f5ee8c81cf9fde6a86c3"
)

// Must stay identical to workflow-dispatch/src/index.ts `/cb/<run>/<sig>` matcher.
var workerCallbackRoutePattern = regexp.MustCompile(`^/cb/(w?run_[A-Za-z0-9]+)/([A-Za-z0-9_-]{32,128})$`)

func TestWorkflowDispatchWireContractGoldenVectors(t *testing.T) {
	if got := signDispatchHMAC(goldenDispatchSecret, []byte(goldenDispatchRunWorkerBody)); got != goldenDispatchRunWorkerSig {
		t.Fatalf("dispatch /run (worker) HMAC = %q, want %q", got, goldenDispatchRunWorkerSig)
	}
	if got := signDispatchHMAC(goldenDispatchSecret, []byte(goldenDispatchRunBashBody)); got != goldenDispatchRunBashSig {
		t.Fatalf("dispatch /run (bash) HMAC = %q, want %q", got, goldenDispatchRunBashSig)
	}
	if got := signDispatchHMAC(goldenDispatchSecret, []byte(goldenDispatchCancelBody)); got != goldenDispatchCancelSig {
		t.Fatalf("dispatch /cancel HMAC = %q, want %q", got, goldenDispatchCancelSig)
	}

	eng := NewWorkflowEngine(WorkflowEngineStores{}, WorkflowEngineOptions{
		DispatchURL:     "https://dispatch.example.com",
		DispatchSecret:  goldenDispatchSecret,
		CallbackBaseURL: "https://dispatch.example.com",
	})
	if gotKey := hex.EncodeToString(eng.TokenKey()); gotKey != goldenWorkflowTokenKeyHex {
		t.Fatalf("derived WorkflowEngine.TokenKey() = %q, want %q", gotKey, goldenWorkflowTokenKeyHex)
	}

	cases := []struct {
		runID     string
		epoch     int
		nonce     string
		wantRaw   string
		wantHash  string
		wantRoute string
	}{
		{
			runID:     "wrun_01abc",
			epoch:     1,
			nonce:     "cbn_golden_1",
			wantRaw:   goldenCallbackWRunRawToken,
			wantHash:  goldenCallbackWRunTokenHash,
			wantRoute: "/cb/wrun_01abc/" + goldenCallbackWRunRawToken,
		},
		{
			runID:     "run_02xyz",
			epoch:     2,
			nonce:     "cbn_golden_2",
			wantRaw:   goldenCallbackLegacyRawToken,
			wantHash:  goldenCallbackLegacyHash,
			wantRoute: "/cb/run_02xyz/" + goldenCallbackLegacyRawToken,
		},
	}
	for _, tc := range cases {
		rawTok, tokHash := workflows.MintCallbackTokenHash(eng.TokenKey(), tc.runID, tc.epoch, tc.nonce)
		if rawTok != tc.wantRaw {
			t.Fatalf("%s raw callback token = %q, want %q", tc.runID, rawTok, tc.wantRaw)
		}
		if tokHash != tc.wantHash {
			t.Fatalf("%s callback token hash = %q, want %q", tc.runID, tokHash, tc.wantHash)
		}
		if !workflows.VerifyCallbackTokenHash(rawTok, tokHash) {
			t.Fatalf("%s VerifyCallbackTokenHash failed on valid token", tc.runID)
		}
		if workflows.VerifyCallbackTokenHash(rawTok+"x", tokHash) {
			t.Fatalf("%s VerifyCallbackTokenHash accepted tampered token", tc.runID)
		}
		route := "/cb/" + tc.runID + "/" + rawTok
		if route != tc.wantRoute {
			t.Fatalf("%s callback route = %q, want %q", tc.runID, route, tc.wantRoute)
		}
		m := workerCallbackRoutePattern.FindStringSubmatch(route)
		if len(m) != 3 || m[1] != tc.runID || m[2] != rawTok {
			t.Fatalf("route %q did not match workflow-dispatch /cb/<run>/<sig> regex: %v", route, m)
		}
	}
}

func TestDispatchHostedRunHTTPWireContract(t *testing.T) {
	var (
		gotPath string
		gotSig  string
		gotBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotSig = r.Header.Get("X-Gitslice-Dispatch-Signature")
		gotBody, _ = io.ReadAll(r.Body)
		if gotSig != signDispatchHMAC(goldenDispatchSecret, gotBody) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	eng := NewWorkflowEngine(WorkflowEngineStores{}, WorkflowEngineOptions{
		DispatchURL:    srv.URL,
		DispatchSecret: goldenDispatchSecret,
	})
	nowBefore := time.Now().Unix()
	err := eng.dispatchHostedRun(context.Background(), storage.WorkflowRunRecord{
		ID:              "wrun_01abc",
		AccountID:       "acme",
		Attempt:         1,
		Action:          "worker",
		ExecutionTarget: "hosted",
		Phase:           "queued",
	})
	nowAfter := time.Now().Unix()
	if err != nil {
		t.Fatalf("dispatchHostedRun: %v", err)
	}
	if gotPath != "/run" {
		t.Fatalf("dispatch path = %q, want /run", gotPath)
	}
	if gotSig == "" || gotSig != signDispatchHMAC(goldenDispatchSecret, gotBody) {
		t.Fatalf("invalid X-Gitslice-Dispatch-Signature %q", gotSig)
	}

	var payload struct {
		RunID   string `json:"run_id"`
		Attempt int    `json:"attempt"`
		Action  string `json:"action"`
		Account string `json:"account"`
		TS      int64  `json:"ts"`
	}
	if err := json.Unmarshal(gotBody, &payload); err != nil {
		t.Fatalf("unmarshal /run body: %v", err)
	}
	if payload.RunID != "wrun_01abc" || payload.Attempt != 1 || payload.Action != "worker" || payload.Account != "acme" {
		t.Fatalf("unexpected /run payload: %+v", payload)
	}
	// workflow-dispatch enforces |Date.now()/1000 - msg.ts| <= 300.
	if payload.TS < nowBefore-1 || payload.TS > nowAfter+1 || math.Abs(float64(nowAfter-payload.TS)) > 300 {
		t.Fatalf("/run ts = %d outside fresh window [%d, %d]", payload.TS, nowBefore, nowAfter)
	}
}

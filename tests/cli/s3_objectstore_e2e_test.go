package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server"
)

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// TestS3ObjectStoreMultipartPackedEdgeAndLogArchiveE2E exercises a live Gitslice
// server backed by real PostgreSQL and a real S3-compatible object store
// (MinIO / VersityGW / R2 / AWS S3) when GITSLICE_TEST_S3_ENDPOINT is set:
//  1. Multipart upload (>8 MiB blob) and conditional PutIfAbsent deduplication.
//  2. Packed objects persisted in S3 + Postgres packed_objects and cold-read after restart.
//  3. Immutable HTTP /v1/objects/{blobs,trees}/* reads with ETag and 304 Not Modified.
//  4. Workflow run log archiving into S3 (workflow-logs/v2/*.jsonl.gz) with SQL row
//     cleanup and transparent readback via WorkflowService.ListRunLogs.
func TestS3ObjectStoreMultipartPackedEdgeAndLogArchiveE2E(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("GITSLICE_TEST_S3_ENDPOINT"))
	if endpoint == "" {
		t.Skip("set GITSLICE_TEST_S3_ENDPOINT to run real S3/MinIO objectstore E2E tests")
	}

	bucket := envOrDefault("GITSLICE_TEST_S3_BUCKET", "gitslice")
	region := envOrDefault("GITSLICE_TEST_S3_REGION", "us-east-1")
	accessKey := envOrDefault("GITSLICE_TEST_S3_ACCESS_KEY_ID", "gitslice")
	secretKey := envOrDefault("GITSLICE_TEST_S3_SECRET_ACCESS_KEY", "gitslice-s3-secret")
	prefix := fmt.Sprintf("e2e-%d-%d", os.Getpid(), time.Now().UnixNano())

	t.Setenv("OBJECT_STORE_TYPE", "s3")
	t.Setenv("GITSLICE_REQUIRE_DURABLE_STORE", "1")
	t.Setenv("S3_ENDPOINT", endpoint)
	t.Setenv("S3_REGION", region)
	t.Setenv("S3_BUCKET", bucket)
	t.Setenv("S3_PREFIX", prefix)
	t.Setenv("S3_ACCESS_KEY_ID", accessKey)
	t.Setenv("S3_SECRET_ACCESS_KEY", secretKey)
	t.Setenv("S3_USE_PATH_STYLE", "true")

	envCfg := server.ConfigFromEnv()
	secretsKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	cts := startCustomTestServer(t, func(cfg *server.Config) {
		cfg.Storage.ObjectStoreType = envCfg.Storage.ObjectStoreType
		cfg.Storage.RequireR2 = true
		cfg.Storage.R2 = envCfg.Storage.R2
		cfg.Storage.RunMigrations = true
		cfg.Storage.SecretsKey = secretsKey
		cfg.Storage.RequireSecretsKey = true
		cfg.Cluster.DisableIdleSleep = true
	})

	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, cts.testServer, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	// 1. Multipart upload (> 8 MiB default part size) + conditional PutIfAbsent on duplicate blob.
	const largeSize = 9 << 20 // 9 MiB -> forces S3 multipart upload (2 parts: 8 MiB + 1 MiB)
	largePayload := make([]byte, largeSize)
	for i := range largePayload {
		largePayload[i] = byte((i*31 + 17) & 0xff)
	}
	writeWorkspaceFileBytes(t, ws, "acme/payment/large-a.bin", largePayload)
	// Also write 20 small files so packed object storage packs them into S3 packfiles.
	for i := 0; i < 20; i++ {
		writeWorkspaceFile(t, ws, fmt.Sprintf("acme/payment/small/file-%02d.txt", i), fmt.Sprintf("small-packed-file-%02d-payload\n", i))
	}
	runCLI(t, home, ws, "create", "--all", "--message", "multipart large blob and small packed blobs")
	runCLI(t, home, ws, "submit")

	// Submit an identical 9 MiB file at another path to exercise PutIfAbsent (If-None-Match: *) on existing S3 key.
	writeWorkspaceFileBytes(t, ws, "acme/payment/large-b.bin", largePayload)
	runCLI(t, home, ws, "create", "--all", "--message", "duplicate large blob PutIfAbsent")
	runCLI(t, home, ws, "submit")

	// 2. Verify packed_objects rows exist in Postgres and cold-read succeeds after restart.
	db, err := sql.Open("pgx", cts.databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var packedCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM packed_objects`).Scan(&packedCount); err != nil {
		t.Fatalf("query packed_objects count: %v", err)
	}
	if packedCount == 0 {
		t.Fatal("expected packed_objects rows in Postgres after submitting small blobs to S3-backed server")
	}

	// Restart server to drop all in-memory object caches, then hydrate a fresh workspace from S3.
	cts.restartCustom(t)
	wsVerify := t.TempDir()
	runCLI(t, home, wsVerify, "workspace", "init", "acme/payment")
	gotLargeA, err := os.ReadFile(workspaceDiskPath(wsVerify, "acme/payment/large-a.bin"))
	if err != nil || !bytes.Equal(gotLargeA, largePayload) {
		t.Fatalf("cold-read large-a.bin mismatch: err=%v len=%d want=%d", err, len(gotLargeA), len(largePayload))
	}
	gotLargeB, err := os.ReadFile(workspaceDiskPath(wsVerify, "acme/payment/large-b.bin"))
	if err != nil || !bytes.Equal(gotLargeB, largePayload) {
		t.Fatalf("cold-read large-b.bin mismatch: err=%v len=%d want=%d", err, len(gotLargeB), len(largePayload))
	}
	assertWorkspaceFile(t, wsVerify, "acme/payment/small/file-00.txt", "small-packed-file-00-payload\n")
	assertWorkspaceFile(t, wsVerify, "acme/payment/small/file-19.txt", "small-packed-file-19-payload\n")

	// 3. Verify /v1/objects/* HTTP reads (ETag + Cache-Control + 304 Not Modified) for blobs and trees.
	token := readToken(t, home)
	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(token), 90*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, cts.addr)
	defer conn.Close()

	repoClient := corev1.NewRepositoryServiceClient(conn)
	refResp, err := repoClient.GetRef(grpcCtx, &corev1.GetRefRequest{
		Slice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
	})
	if err != nil || refResp.GetCommitId() == "" {
		t.Fatalf("GetRef(acme/payment): (%+v, %v)", refResp, err)
	}
	commitID := refResp.GetCommitId()

	treesResp, err := repoClient.ReadTrees(grpcCtx, &corev1.ReadTreesRequest{
		Slice:    &corev1.SliceRef{Account: "acme", Slice: "payment"},
		CommitId: commitID,
		Path:     "/acme/payment",
		MaxDepth: 1,
	})
	if err != nil || len(treesResp.GetTrees()) == 0 || treesResp.GetTrees()[0].GetTreeId() == "" {
		t.Fatalf("ReadTrees(/acme/payment): (%+v, %v)", treesResp, err)
	}
	sliceTreeID := treesResp.GetTrees()[0].GetTreeId()

	resolveBlobID := func(repoPath string) string {
		t.Helper()
		res, rerr := repoClient.ResolvePath(grpcCtx, &corev1.ResolvePathRequest{
			CommitId: commitID,
			Path:     repoPath,
			Slice:    &corev1.SliceRef{Account: "acme", Slice: "payment"},
		})
		if rerr != nil || res.GetEntry() == nil || res.GetEntry().GetContentHash() == "" {
			t.Fatalf("ResolvePath(%s): (%+v, %v)", repoPath, res, rerr)
		}
		return res.GetEntry().GetContentHash()
	}
	smallBlobID := resolveBlobID("/acme/payment/small/file-00.txt")
	largeBlobID := resolveBlobID("/acme/payment/large-a.bin")

	mintBody, _ := json.Marshal(map[string]any{
		"account":   "acme",
		"slice":     "payment",
		"commit_id": commitID,
	})
	mintReq, err := http.NewRequestWithContext(grpcCtx, http.MethodPost, "http://"+cts.httpAddr+"/v1/objects/token", bytes.NewReader(mintBody))
	if err != nil {
		t.Fatal(err)
	}
	mintReq.Header.Set("Authorization", "Bearer "+token)
	mintReq.Header.Set("Content-Type", "application/json")
	mintResp, err := http.DefaultClient.Do(mintReq)
	if err != nil {
		t.Fatalf("POST /v1/objects/token: %v", err)
	}
	mintRespBytes, _ := io.ReadAll(mintResp.Body)
	_ = mintResp.Body.Close()
	if mintResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/objects/token status=%d body=%s", mintResp.StatusCode, string(mintRespBytes))
	}
	var minted struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(mintRespBytes, &minted); err != nil || minted.Token == "" {
		t.Fatalf("decode edge token response: err=%v body=%s", err, string(mintRespBytes))
	}

	assertEdgeObjectETagAnd304 := func(objectPath string, wantBody []byte) {
		t.Helper()
		fullURL := "http://" + cts.httpAddr + objectPath
		req1, err := http.NewRequestWithContext(grpcCtx, http.MethodGet, fullURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req1.Header.Set("Authorization", "Bearer "+minted.Token)
		req1.Header.Set("Accept-Encoding", "identity")
		resp1, err := http.DefaultClient.Do(req1)
		if err != nil {
			t.Fatalf("GET %s: %v", objectPath, err)
		}
		body1, _ := io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", objectPath, resp1.StatusCode, string(body1))
		}
		etag := resp1.Header.Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s missing ETag header", objectPath)
		}
		if cc := resp1.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Fatalf("GET %s Cache-Control=%q, want immutable", objectPath, cc)
		}
		if wantBody != nil && !bytes.Equal(body1, wantBody) {
			t.Fatalf("GET %s body mismatch: got %d bytes, want %d bytes", objectPath, len(body1), len(wantBody))
		}

		// Conditional GET with If-None-Match: <ETag> -> 304 Not Modified.
		req2, err := http.NewRequestWithContext(grpcCtx, http.MethodGet, fullURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req2.Header.Set("Authorization", "Bearer "+minted.Token)
		req2.Header.Set("If-None-Match", etag)
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatalf("conditional GET %s: %v", objectPath, err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusNotModified {
			t.Fatalf("conditional GET %s status=%d body=%s, want 304", objectPath, resp2.StatusCode, string(body2))
		}
		if len(body2) != 0 {
			t.Fatalf("conditional GET %s returned %d body bytes on 304", objectPath, len(body2))
		}
	}

	assertEdgeObjectETagAnd304("/v1/objects/blobs/"+smallBlobID, []byte("small-packed-file-00-payload\n"))
	assertEdgeObjectETagAnd304("/v1/objects/blobs/"+largeBlobID, largePayload)
	assertEdgeObjectETagAnd304("/v1/objects/trees/"+sliceTreeID, nil)

	// 4. Workflow run log archiving into real S3 + SQL deletion + transparent ListRunLogs readback.
	writeWorkspaceFile(t, ws, "acme/payment/.gitslice/workflows/s3-log-test.yaml", `version: 2
on: [manual]
runs_on:
  self_hosted: [s3-log-e2e]
  host_exec: true
bash:
  checkout: folder
  run: |
    echo "S3_ARCHIVE_LINE_1"
    echo "S3_ARCHIVE_LINE_2"
`)
	runCLI(t, home, ws, "create", "--all", "--message", "add s3 log archive workflow")
	runCLI(t, home, ws, "submit")

	waitUntil(t, "workflow catalog to project payment/s3-log-test", 15*time.Second, func() bool {
		out, rerr := runCLIResult(home, ws, "workflow", "ls", "/acme/payment")
		return rerr == nil && strings.Contains(out, "payment/s3-log-test")
	})

	daemonDir := t.TempDir()
	_, runnerStderr, stopRunner := startRunnerDaemonForTest(
		t, home, daemonDir,
		"--account", "acme",
		"--label", "s3-log-e2e",
		"--name", "s3-log-runner",
	)
	waitForRunnerOnlineByName(t, home, ws, "s3-log-runner")

	wfClient := corev1.NewWorkflowServiceClient(conn)
	trig, err := wfClient.TriggerWorkflow(grpcCtx, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/s3-log-test",
	})
	if err != nil || trig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(s3-log-test): (%+v, %v)", trig, err)
	}
	runID := trig.GetRun().GetId()
	waitUntil(t, "s3-log-test workflow run to complete", 45*time.Second, func() bool {
		r, gerr := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: runID})
		return gerr == nil && r.GetPhase() == "completed"
	})
	if r, err := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: runID}); err != nil || r.GetConclusion() != "success" {
		t.Fatalf("s3-log-test run failed: %+v err=%v\nrunner stderr:\n%s", r, err, runnerStderr.String())
	}
	stopRunner()

	// Restart server so startup runLogCompaction drains completed workflow_run_logs into S3.
	_ = conn.Close()
	cts.restartCustom(t)

	waitUntil(t, "completed run logs to be archived to S3 and pruned from SQL", 30*time.Second, func() bool {
		var sqlRows int
		var archivedSeq int64
		if qerr := db.QueryRow(`SELECT COUNT(*) FROM workflow_run_logs WHERE run_id = $1`, runID).Scan(&sqlRows); qerr != nil {
			return false
		}
		if qerr := db.QueryRow(`SELECT log_archived_seq FROM workflow_runs WHERE id = $1`, runID).Scan(&archivedSeq); qerr != nil {
			return false
		}
		return sqlRows == 0 && archivedSeq > 0
	})

	// Read logs back via gRPC ListRunLogs after SQL rows are gone -> must stream from S3 archive!
	conn2 := dialTestGRPC(t, cts.addr)
	defer conn2.Close()
	wfClient2 := corev1.NewWorkflowServiceClient(conn2)
	archivedLogs := readWorkflowRunLogsText(t, grpcCtx, wfClient2, runID)
	if !strings.Contains(archivedLogs, "S3_ARCHIVE_LINE_1") || !strings.Contains(archivedLogs, "S3_ARCHIVE_LINE_2") {
		t.Fatalf("archived S3 logs missing expected output (len=%s):\n%s", strconv.Itoa(len(archivedLogs)), archivedLogs)
	}
}

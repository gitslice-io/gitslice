package service

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
)

func TestClassifyCheckFailureTransientVsDeterministic(t *testing.T) {
	cases := []struct {
		name      string
		status    string
		exitCode  int32
		summary   string
		logTail   string
		wantFlake bool
		wantCat   FlakeCategory
	}{
		// Transient infrastructure flakes.
		{
			name:      "github_actions_start_timeout",
			status:    "failed",
			exitCode:  1,
			summary:   "Timed out after 180s waiting for required GitHub Actions checks to start: build, test",
			wantFlake: true,
			wantCat:   FlakeCategoryExternalCITimeout,
		},
		{
			name:      "runner_heartbeat_timeout",
			status:    "errored",
			exitCode:  -1,
			summary:   "the CI daemon process running it stopped responding",
			wantFlake: true,
			wantCat:   FlakeCategoryRunnerLost,
		},
		{
			name:      "lost_worker_heartbeat",
			status:    "errored",
			exitCode:  -1,
			summary:   "runner heartbeat timeout after 60s",
			wantFlake: true,
			wantCat:   FlakeCategoryRunnerLost,
		},
		{
			name:      "github_hosted_runner_not_acquired",
			status:    "failed",
			exitCode:  1,
			summary:   "GitHub Actions failed (1/5 failed: Runner tests (macos-latest) [cancelled]) | The job was not acquired by Runner of type hosted even after multiple attempts",
			wantFlake: true,
			wantCat:   FlakeCategoryRunnerLost,
		},
		{
			name:      "container_startup_failure",
			status:    "errored",
			exitCode:  -1,
			summary:   "failed to start container: oci runtime create failed",
			wantFlake: true,
			wantCat:   FlakeCategoryContainerStartup,
		},
		{
			name:      "service_postgres_readiness_timeout",
			status:    "errored",
			exitCode:  -1,
			summary:   "service postgres was not ready after 1m0s",
			wantFlake: true,
			wantCat:   FlakeCategoryContainerStartup,
		},
		{
			name:      "service_tidb_setns_oci_runtime_error",
			status:    "errored",
			exitCode:  -1,
			summary:   "runner error",
			logTail:   "service tidb (pingcap/tidb:v8.5.1) was not ready after 1m30s\nError: OCI runtime error: runc: exec failed: unable to start container process: error executing setns process: exit status 1",
			wantFlake: true,
			wantCat:   FlakeCategoryContainerStartup,
		},
		{
			name:      "podman_lock_contention_on_service_start",
			status:    "errored",
			exitCode:  -1,
			summary:   "service redis did not start",
			logTail:   "Error: acquiring lock for container: timeout waiting for lock",
			wantFlake: true,
			wantCat:   FlakeCategoryContainerStartup,
		},
		{
			name:      "image_pull_rate_limit_in_logs",
			status:    "errored",
			exitCode:  -1,
			summary:   "runner error",
			logTail:   "Error response from daemon: toomanyrequests: You have reached your pull rate limit",
			wantFlake: true,
			wantCat:   FlakeCategoryContainerStartup,
		},
		{
			name:      "transient_503_network",
			status:    "errored",
			exitCode:  -1,
			summary:   "upstream artifact cache returned 503 Service Unavailable",
			wantFlake: true,
			wantCat:   FlakeCategoryTransientNetwork,
		},
		{
			name:      "transient_connection_reset",
			status:    "failed",
			exitCode:  1,
			summary:   "fetching toolchain failed: read tcp: connection reset by peer",
			wantFlake: true,
			wantCat:   FlakeCategoryTransientNetwork,
		},
		// Deterministic failures MUST NEVER be classified as transient.
		{
			name:      "go_unit_test_failure",
			status:    "failed",
			exitCode:  1,
			summary:   "go test failed",
			logTail:   "--- FAIL: TestCheckout (0.01s)\n    checkout_test.go:42: want 200, got 500\nFAIL\tgitslice.io/gitslice/service\t0.10s",
			wantFlake: false,
		},
		{
			name:      "unit_test_mentioning_503_is_deterministic",
			status:    "failed",
			exitCode:  1,
			summary:   "tests failed",
			logTail:   "--- FAIL: TestRetryClient (0.01s)\n    client_test.go:19: expected 200 OK, got 503 Service Unavailable",
			wantFlake: false,
		},
		{
			name:      "unit_test_mentioning_service_not_ready_is_deterministic",
			status:    "failed",
			exitCode:  1,
			summary:   "go test failed",
			logTail:   "--- FAIL: TestServiceProbe (0.01s)\n    probe_test.go:42: service postgres was not ready after 5s",
			wantFlake: false,
		},
		{
			name:      "compile_undefined_symbol",
			status:    "failed",
			exitCode:  2,
			summary:   "build failed",
			logTail:   "./handler.go:18:9: undefined: missingHelper",
			wantFlake: false,
		},
		{
			name:      "data_race_failure",
			status:    "failed",
			exitCode:  1,
			summary:   "test failed",
			logTail:   "WARNING: DATA RACE\nWrite at 0x00c00012 by goroutine 7",
			wantFlake: false,
		},
		{
			name:      "syntax_error",
			status:    "failed",
			exitCode:  2,
			summary:   "syntax error: unexpected EOF in foo.go",
			wantFlake: false,
		},
		{
			name:      "auth_403_permanent",
			status:    "errored",
			exitCode:  -1,
			summary:   "HTTP 403 Forbidden accessing private registry",
			wantFlake: false,
		},
		{
			name:      "no_ci_runner_configured",
			status:    "errored",
			exitCode:  -1,
			summary:   "no CI runner configured for this account or slice",
			wantFlake: false,
		},
		{
			name:      "passed_check_not_flake",
			status:    "passed",
			exitCode:  0,
			summary:   "503 Service Unavailable test passed",
			wantFlake: false,
		},
		// Non-Go deterministic runner failures mentioning network/5xx errors MUST NEVER auto-retry.
		{
			name:      "pytest_connection_refused_in_test",
			status:    "failed",
			exitCode:  1,
			logTail:   "FAILED tests/test_api.py::test_fetch - requests.exceptions.ConnectionError: connection refused\n===== 1 failed, 10 passed in 0.52s =====",
			wantFlake: false,
		},
		{
			name:      "jest_503_in_test",
			status:    "failed",
			exitCode:  1,
			logTail:   "FAIL src/api.test.ts\n  ● fetches data\n    FetchError: request to http://localhost:9999 failed, reason: connect ECONNREFUSED; 503 Service Unavailable",
			wantFlake: false,
		},
		{
			name:      "tsc_type_error_with_502_log",
			status:    "failed",
			exitCode:  1,
			logTail:   "src/a.ts(3,7): error TS2322: Type 'string' is not assignable to type 'number'.\nnpm ERR! network request failed 502 Bad Gateway",
			wantFlake: false,
		},
		{
			name:      "rustc_compile_error_with_timeout_log",
			status:    "failed",
			exitCode:  1,
			logTail:   "error[E0308]: mismatched types\nerror: could not compile `foo`; dial tcp: i/o timeout",
			wantFlake: false,
		},
		{
			name:      "go_exit_status_2_unexpected_eof",
			status:    "failed",
			exitCode:  2,
			logTail:   "exit status 2\nunexpected EOF",
			wantFlake: false,
		},
		{
			name:      "failed_command_log_only_503_not_transient",
			status:    "failed",
			exitCode:  1,
			logTail:   "custom test runner: got 503 Service Unavailable",
			wantFlake: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyCheckFailure(tc.status, tc.exitCode, tc.summary, tc.logTail)
			if got.IsTransient != tc.wantFlake {
				t.Fatalf("ClassifyCheckFailure(%q, %q) IsTransient = %v (cat=%q, reason=%q), want %v",
					tc.summary, tc.logTail, got.IsTransient, got.Category, got.Reason, tc.wantFlake)
			}
			if tc.wantFlake && got.Category != tc.wantCat {
				t.Fatalf("category = %q, want %q", got.Category, tc.wantCat)
			}
		})
	}
}

func TestFlakeAutoRetryEnqueuesBoundedRetryAndEnforcesCap(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "flake-cap", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 1
automations:
  unit:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "go test ./svc-a/..."
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
	})
	defer cleanup()

	conn := handlers.Agent.hub.Conns("daemon-1")[0]
	for {
		select {
		case <-conn.Send:
		default:
			goto drained
		}
	}
drained:

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "test flake auto-retry")

	dispatch1 := waitForRunChecksMessage(t, conn)
	if len(dispatch1.GetChecks()) != 1 || dispatch1.GetChecks()[0].GetName() != "unit" {
		t.Fatalf("unexpected initial dispatch: %+v", dispatch1.GetChecks())
	}
	run1ID := dispatch1.GetChecks()[0].GetRunId()

	// Attempt 1 fails with a transient container startup flake.
	handlers.Agent.handleCheckRunUpdate(ctx, "daemon-1", conn, &corev1.CheckRunUpdate{
		RunId:     run1ID,
		Status:    "errored",
		ExitCode:  -1,
		ClientSeq: 1,
		Final:     true,
		Summary:   "failed to start container: oci runtime create failed",
	})

	// Expect automatic retry (attempt 2) to be dispatched to daemon-1!
	dispatch2 := waitForRunChecksMessage(t, conn)
	if len(dispatch2.GetChecks()) != 1 || dispatch2.GetChecks()[0].GetName() != "unit" {
		t.Fatalf("expected auto-retry dispatch for unit, got %+v", dispatch2.GetChecks())
	}
	run2ID := dispatch2.GetChecks()[0].GetRunId()
	if run2ID == run1ID {
		t.Fatalf("retry run ID must differ from failed run ID %s", run1ID)
	}

	run2, err := mem.Checks.GetCheckRun(ctx, run2ID)
	if err != nil {
		t.Fatal(err)
	}
	if run2.GetAttempt() != 2 {
		t.Fatalf("retry attempt = %d, want 2", run2.GetAttempt())
	}
	if !strings.Contains(run2.GetSummary(), "auto-retry 1/1") || !strings.Contains(run2.GetSummary(), string(FlakeCategoryContainerStartup)) {
		t.Fatalf("retry summary = %q, want auto-retry 1/1 with category=%s", run2.GetSummary(), FlakeCategoryContainerStartup)
	}

	handlers.Check.WaitFlakeRetries()
	history := handlers.Check.FlakeRetryHistory(cs.Id, ps1.Id, "unit")
	if len(history) != 1 || history[0].RetryRunID != run2ID || history[0].Category != FlakeCategoryContainerStartup {
		t.Fatalf("FlakeRetryHistory = %+v, want 1 container_startup record", history)
	}

	// Attempt 2 ALSO fails with a transient 503 error -> cap (1 auto-retry) MUST stop retries!
	handlers.Agent.handleCheckRunUpdate(ctx, "daemon-1", conn, &corev1.CheckRunUpdate{
		RunId:     run2ID,
		Status:    "errored",
		ExitCode:  -1,
		ClientSeq: 1,
		Final:     true,
		Summary:   "503 Service Unavailable from runner cache",
	})
	handlers.Check.WaitFlakeRetries()

	// Verify NO attempt 3 is dispatched!
	deadline := time.After(50 * time.Millisecond)
	for {
		select {
		case msg := <-conn.Send:
			if msg.GetRunChecks() != nil {
				t.Fatalf("unexpected retry past cap: %+v", msg.GetRunChecks())
			}
		case <-deadline:
			goto doneCheck
		}
	}
doneCheck:

	runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps1.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].GetId() != run2ID || runs[0].GetAttempt() != 2 || runs[0].GetStatus() != "errored" {
		t.Fatalf("runs after cap reached = %+v, want single terminal attempt 2", runs)
	}
	if got := handlers.Check.FlakeRetryHistory(cs.Id, ps1.Id, "unit"); len(got) != 1 {
		t.Fatalf("FlakeRetryHistory len = %d, want 1 (cap enforced)", len(got))
	}
}

func TestFlakeAutoRetryDeterministicFailureFailsFastImmediately(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "flake-det", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 1
automations:
  unit:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "go test ./svc-a/..."
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
	})
	defer cleanup()

	conn := handlers.Agent.hub.Conns("daemon-1")[0]
	for {
		select {
		case <-conn.Send:
		default:
			goto drained
		}
	}
drained:

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "deterministic fail")

	dispatch1 := waitForRunChecksMessage(t, conn)
	run1ID := dispatch1.GetChecks()[0].GetRunId()

	// Append deterministic Go test failure log and report failed.
	handlers.Agent.handleCheckRunUpdate(ctx, "daemon-1", conn, &corev1.CheckRunUpdate{
		RunId:     run1ID,
		Status:    "failed",
		ExitCode:  1,
		ClientSeq: 1,
		Stream:    "stdout",
		LogChunk:  "--- FAIL: TestV (0.00s)\n    handler_test.go:10: want 1, got 2\nFAIL\tsvc-a\t0.01s\n",
		Final:     true,
		Summary:   "go test failed (exit 1)",
	})
	handlers.Check.WaitFlakeRetries()

	// Must NOT enqueue any retry!
	deadline := time.After(50 * time.Millisecond)
	for {
		select {
		case msg := <-conn.Send:
			if msg.GetRunChecks() != nil {
				t.Fatalf("deterministic failure MUST NOT auto-retry, got %+v", msg.GetRunChecks())
			}
		case <-deadline:
			goto done
		}
	}
done:

	runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps1.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].GetId() != run1ID || runs[0].GetAttempt() != 1 || runs[0].GetStatus() != "failed" {
		t.Fatalf("runs after deterministic failure = %+v, want attempt 1 failed", runs)
	}
	if hist := handlers.Check.FlakeRetryHistory(cs.Id, ps1.Id, "unit"); len(hist) != 0 {
		t.Fatalf("expected 0 flake retries for deterministic failure, got %+v", hist)
	}
}

func TestFlakeAutoRetrySkipsOptionalChecksWhenRequiredOnly(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "flake-opt", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 1
automations:
  opt-lint:
    on: [changeset.created, changeset.updated]
    required: false
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "echo lint"
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
	})
	defer cleanup()

	conn := handlers.Agent.hub.Conns("daemon-1")[0]
	for {
		select {
		case <-conn.Send:
		default:
			goto drained
		}
	}
drained:

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "optional check flake")

	dispatch1 := waitForRunChecksMessage(t, conn)
	run1ID := dispatch1.GetChecks()[0].GetRunId()

	handlers.Agent.handleCheckRunUpdate(ctx, "daemon-1", conn, &corev1.CheckRunUpdate{
		RunId:     run1ID,
		Status:    "errored",
		ExitCode:  -1,
		ClientSeq: 1,
		Final:     true,
		Summary:   "502 Bad Gateway",
	})
	handlers.Check.WaitFlakeRetries()

	// Under default RequiredOnly=true, optional check should NOT auto-retry.
	runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps1.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].GetId() != run1ID || runs[0].GetAttempt() != 1 {
		t.Fatalf("optional check under RequiredOnly=true should not retry; runs = %+v", runs)
	}

	// Now configure RequiredOnly=false and evaluate the failed run explicitly -> should retry once!
	handlers.Check.SetFlakeRetryPolicy(FlakeRetryPolicy{MaxAutoRetries: 1, RequiredOnly: false})
	res, err := handlers.Check.EvaluateFlakeAutoRetry(ctx, runs[0])
	if err != nil {
		t.Fatalf("EvaluateFlakeAutoRetry: %v", err)
	}
	if !res.Retried || res.RetryRun == nil || res.RetryRun.GetAttempt() != 2 {
		t.Fatalf("expected optional check retry with RequiredOnly=false, got %+v", res)
	}
}

func TestFlakeAutoRetryExternalCIStartTimeoutWithHook(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "flake-ext", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 1
automations:
  gh-ci:
    on: [changeset.created, changeset.updated]
    required: true
    checks: [gh-ci]
    action:
      http:
        url: https://ci.example.com/trigger
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
	})
	defer cleanup()

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "external ci timeout")

	run1, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps1.Id,
		CheckName:   "gh-ci",
		Provenance:  "automation",
		Status:      "running",
	})
	if err != nil {
		t.Fatal(err)
	}
	failedRun1, err := mem.Checks.UpdateCheckRunStatus(ctx, run1.Id, "failed", 1, "Timed out after 120s waiting for required GitHub Actions checks to start: build, test")
	if err != nil {
		t.Fatal(err)
	}

	// Without an external retry hook, non-CI checks MUST NOT create an unrunnable queued run!
	resNoHook, err := handlers.Check.EvaluateFlakeAutoRetry(ctx, failedRun1)
	if err != nil {
		t.Fatalf("EvaluateFlakeAutoRetry(no hook): %v", err)
	}
	if resNoHook.Retried {
		t.Fatalf("non-CI check without external retry hook must not create queued run: %+v", resNoHook)
	}
	runsAfterSkip, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps1.Id)
	if err != nil || len(runsAfterSkip) != 1 || runsAfterSkip[0].GetId() != failedRun1.Id || runsAfterSkip[0].GetStatus() != "failed" {
		t.Fatalf("failed run should remain visible when no external hook is set; runs = %+v, err = %v", runsAfterSkip, err)
	}

	var hookCalls atomic.Int32
	handlers.Check.SetExternalFlakeRetryHook(func(rctx context.Context, rcs *corev1.Changeset, rps *corev1.Patchset, failed *corev1.CheckRun, cls FlakeClassification) (*corev1.CheckRun, error) {
		if cls.Category == FlakeCategoryExternalCITimeout {
			hookCalls.Add(1)
		}
		return mem.Checks.CreateCheckRun(rctx, storage.CheckRunInput{
			ChangesetID: rcs.Id,
			PatchsetID:  rps.Id,
			CheckName:   failed.CheckName,
			Provenance:  "automation",
			Status:      "queued",
		})
	})

	res1, err := handlers.Check.EvaluateFlakeAutoRetry(ctx, failedRun1)
	if err != nil {
		t.Fatalf("EvaluateFlakeAutoRetry(1): %v", err)
	}
	if !res1.Retried || res1.RetryRun == nil || res1.RetryRun.GetAttempt() != 2 || res1.Classification.Category != FlakeCategoryExternalCITimeout {
		t.Fatalf("res1 = %+v, want retried attempt 2 with external_ci_start_timeout", res1)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("external retry hook calls = %d, want 1", hookCalls.Load())
	}

	// Second failure hits cap and must NOT invoke hook or create attempt 3.
	failedRun2, err := mem.Checks.UpdateCheckRunStatus(ctx, res1.RetryRun.Id, "failed", 1, "Timed out after 120s waiting for required GitHub Actions checks to start: build, test")
	if err != nil {
		t.Fatal(err)
	}
	res2, err := handlers.Check.EvaluateFlakeAutoRetry(ctx, failedRun2)
	if err != nil {
		t.Fatalf("EvaluateFlakeAutoRetry(2): %v", err)
	}
	if res2.Retried {
		t.Fatalf("second failure must hit retry cap; got %+v", res2)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("external retry hook calls after cap = %d, want 1", hookCalls.Load())
	}
}

func TestNilDispatcherCheckServicesDoNotShareFlakePolicy(t *testing.T) {
	svcA := &CheckService{}
	svcB := &CheckService{}
	svcA.SetFlakeRetryPolicy(FlakeRetryPolicy{MaxAutoRetries: 0, RequiredOnly: false})
	if got := svcB.FlakeRetryPolicy(); got.MaxAutoRetries != DefaultMaxFlakeAutoRetries || !got.RequiredOnly {
		t.Fatalf("svcB policy polluted by svcA: %+v", got)
	}
}

func TestFlakeAutoRetryConfigurableMaxRetriesAndConcurrentRaceSafety(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "flake-conc", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 1
automations:
  unit:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "go test ./svc-a/..."
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
	})
	defer cleanup()

	// Test MaxAutoRetries = 0 disables auto-retry.
	handlers.Check.SetFlakeRetryPolicy(FlakeRetryPolicy{MaxAutoRetries: 0, RequiredOnly: true})
	cs0, ps0 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 10 }\n",
	}, "disabled policy")
	runs0, _ := mem.Checks.ListCheckRuns(ctx, cs0.Id, ps0.Id)
	failed0, err := mem.Checks.UpdateCheckRunStatus(ctx, runs0[0].Id, "errored", -1, "503 Service Unavailable")
	if err != nil {
		t.Fatal(err)
	}
	res0, err := handlers.Check.EvaluateFlakeAutoRetry(ctx, failed0)
	if err != nil || res0.Retried {
		t.Fatalf("MaxAutoRetries=0 must disable retry; got res=%+v err=%v", res0, err)
	}

	// Test concurrent calls to EvaluateFlakeAutoRetry with MaxAutoRetries = 1 only enqueue ONE retry.
	handlers.Check.SetFlakeRetryPolicy(FlakeRetryPolicy{MaxAutoRetries: 1, RequiredOnly: true})
	cs, ps := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 11 }\n",
	}, "concurrent retries")
	runs, _ := mem.Checks.ListCheckRuns(ctx, cs.Id, ps.Id)
	failed, err := mem.Checks.UpdateCheckRunStatus(ctx, runs[0].Id, "errored", -1, "runner heartbeat timeout")
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	var (
		wg         sync.WaitGroup
		retriedCnt atomic.Int32
		errCnt     atomic.Int32
	)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			r, err := handlers.Check.EvaluateFlakeAutoRetry(ctx, failed)
			if err != nil {
				errCnt.Add(1)
				return
			}
			if r.Retried {
				retriedCnt.Add(1)
			}
		}()
	}
	wg.Wait()

	if errCnt.Load() != 0 {
		t.Fatalf("unexpected errors during concurrent flake retries: %d", errCnt.Load())
	}
	if retriedCnt.Load() != 1 {
		t.Fatalf("concurrent retries enqueued = %d, want strictly 1", retriedCnt.Load())
	}
	if hist := handlers.Check.FlakeRetryHistory(cs.Id, ps.Id, "unit"); len(hist) != 1 {
		t.Fatalf("history len = %d, want 1", len(hist))
	}

	// Keep unused import check satisfied if authctx is used directly.
	_ = authctx.WithSubjectID
}

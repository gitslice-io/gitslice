package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/storage"
)

func buildTestSCIPBytes(t *testing.T, relPath, symbol string) []byte {
	t.Helper()
	raw := codeintel.EncodeSCIPIndex(&codeintel.SCIPIndex{
		Metadata: codeintel.SCIPMetadata{
			ToolName:    "scip-go",
			ToolVersion: "0.1.25",
		},
		Documents: []codeintel.SCIPDocument{
			{
				RelativePath: relPath,
				Language:     "go",
				Occurrences: []codeintel.SCIPOccurrence{
					{
						StartLine:   1,
						StartCol:    6,
						EndLine:     1,
						EndCol:      12,
						Symbol:      symbol,
						SymbolRoles: codeintel.RoleDefinition,
					},
				},
				Symbols: []codeintel.SCIPSymbolInfo{
					{
						Symbol:      symbol,
						DisplayName: "Hello",
						Kind:        17,
					},
				},
			},
		},
	})
	return gzipPayload(t, raw)
}

func TestAutomationCodeIntelZeroTokenUploadAndSecurity(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "user_bob", "bobby")
	outsider := asUser(t, h, "user_outsider", "outsider")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "ciorg"}); err != nil {
		t.Fatalf("CreateOrganization(ciorg): %v", err)
	}
	if _, err := h.Auth.CreateOrganization(bob, &corev1.CreateOrganizationRequest{Slug: "otherorg"}); err != nil {
		t.Fatalf("CreateOrganization(otherorg): %v", err)
	}

	homeRef := &corev1.SliceRef{Account: "ciorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/ciorg/app/main.go", "package main\nfunc Hello() {}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/ciorg/app/sub/sub.go", "package sub\nfunc SubFn() {}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/ciorg/secret/keys.go", "package secret\nfunc SecretFn() {}\n")

	appRef := &corev1.SliceRef{Account: "ciorg", Slice: "app"}
	appSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           appRef,
		IncludedPaths: []string{"/ciorg/app"},
		Visibility:    "public",
	})
	if err != nil {
		t.Fatalf("CreateSlice(ciorg/app): %v", err)
	}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "ciorg", Slice: "secret"},
		IncludedPaths: []string{"/ciorg/secret"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice(ciorg/secret): %v", err)
	}
	if _, err := h.Slice.CreateSlice(bob, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "otherorg", Slice: "app"},
		IncludedPaths: []string{"/otherorg/app"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(otherorg/app): %v", err)
	}

	head, err := mem.Repository.GetRef(context.Background(), automations.DefaultRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	headCommit := head.GetCommitId()

	engine := automations.NewEngine(automations.Stores{
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Auth:        mem.Auth,
	}, automations.Options{
		Tree:                h.Automation.Tree,
		CallbackBaseURL:     "https://api.gitslice.io",
		DispatchSecret:      "codeintel-dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	ctx := context.Background()
	appSpec, _ := json.Marshal(automations.RunSpec{Name: "codeintel-go"})
	subSpec, _ := json.Marshal(automations.RunSpec{
		Name:   "codeintel-sub",
		Inputs: map[string]string{"workdir": "sub"},
	})
	runs, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_app_push",
			Account:            "ciorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/ciorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_push_1",
			EventKind:          automations.EventPush,
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               appSpec,
			Payload:            []byte(`{}`),
		},
		{
			ID:                 "trun_app_sub",
			Account:            "ciorg",
			AutomationID:       "app/codeintel-sub",
			Folder:             "/ciorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_push_2",
			EventKind:          automations.EventPush,
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               subSpec,
			Payload:            []byte(`{}`),
		},
		{
			ID:                 "trun_finished",
			Account:            "ciorg",
			AutomationID:       "app/codeintel-done",
			Folder:             "/ciorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_push_done",
			EventKind:          automations.EventPush,
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunSucceeded,
			Spec:               appSpec,
			Payload:            []byte(`{}`),
		},
	})
	if err != nil || len(runs) != 3 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}

	appTok := engine.RunToken("trun_app_push", time.Now().Add(time.Hour))
	subTok := engine.RunToken("trun_app_sub", time.Now().Add(time.Hour))
	doneTok := engine.RunToken("trun_finished", time.Now().Add(time.Hour))

	scipMain := buildTestSCIPBytes(t, "main.go", "scip-go gomod example.com/ciorg v0.1.0 Hello().")

	// 1. Direct POST /automation-codeintel auto-resolves ciorg/app (most specific over ciorg/home) with zero user token.
	req := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(scipMain))
	req.Header.Set("Authorization", "Bearer "+appTok)
	rec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /automation-codeintel = %d: %s", rec.Code, rec.Body.String())
	}
	var uploaded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if uploaded["slice"] != "ciorg/app" {
		t.Fatalf("auto-resolved slice = %v, want ciorg/app", uploaded["slice"])
	}
	if uploaded["commit_id"] != headCommit {
		t.Fatalf("commit_id = %v, want %s", uploaded["commit_id"], headCommit)
	}
	if uploaded["indexer_name"] != "scip-go" {
		t.Fatalf("indexer_name = %v, want scip-go", uploaded["indexer_name"])
	}
	if uploaded["document_count"] != float64(1) {
		t.Fatalf("document_count = %v, want 1", uploaded["document_count"])
	}

	// Verify index is live and queryable via CodeIntelService.
	listResp, err := h.CodeIntel.ListCodeIntelIndexes(alice, &corev1.ListCodeIntelIndexesRequest{
		Slice:    appRef,
		CommitId: headCommit,
	})
	if err != nil {
		t.Fatalf("ListCodeIntelIndexes: %v", err)
	}
	if len(listResp.GetIndexes()) != 1 || listResp.GetIndexes()[0].GetId() != uploaded["id"] {
		t.Fatalf("expected 1 uploaded index matching %v, got %+v", uploaded["id"], listResp.GetIndexes())
	}

	// 2. Zero-rebuild bridge path: PUT /automation-artifacts/codeintel-go.scip.gz auto-ingests SCIP AND stores the artifact.
	scipSub := buildTestSCIPBytes(t, "sub.go", "scip-go gomod example.com/ciorg v0.1.0 sub/SubFn().")
	artReq := httptest.NewRequest(http.MethodPut, "/automation-artifacts/codeintel-go.scip.gz", bytes.NewReader(scipSub))
	artReq.Header.Set("Authorization", "Bearer "+subTok)
	artRec := httptest.NewRecorder()
	h.AutomationRun.ServeArtifactsHTTP(artRec, artReq)
	if artRec.Code != http.StatusOK {
		t.Fatalf("PUT /automation-artifacts/codeintel-go.scip.gz = %d: %s", artRec.Code, artRec.Body.String())
	}
	var artResp struct {
		Name      string         `json:"name"`
		CodeIntel map[string]any `json:"codeintel"`
	}
	if err := json.Unmarshal(artRec.Body.Bytes(), &artResp); err != nil {
		t.Fatalf("decode artifact response: %v", err)
	}
	if artResp.Name != "codeintel-go.scip.gz" || artResp.CodeIntel == nil {
		t.Fatalf("expected codeintel ingestion payload in artifact response, got %s", artRec.Body.String())
	}
	if artResp.CodeIntel["slice"] != "ciorg/app" || artResp.CodeIntel["document_count"] != float64(1) {
		t.Fatalf("unexpected sub workdir ingestion: %+v", artResp.CodeIntel)
	}
	// Verify workdir=sub mapped sub.go -> /ciorg/app/sub/sub.go accurately!
	fileCI, err := h.CodeIntel.GetFileCodeIntel(alice, &corev1.GetFileCodeIntelRequest{
		Slice:    appRef,
		CommitId: headCommit,
		Path:     "/ciorg/app/sub/sub.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(sub/sub.go): %v", err)
	}
	if fileCI.GetPrecision() != codeIntelPrecisionPrecise || len(fileCI.GetOccurrences()) != 1 {
		t.Fatalf("expected precise occurrence on /ciorg/app/sub/sub.go, got precision=%q occ=%d", fileCI.GetPrecision(), len(fileCI.GetOccurrences()))
	}

	// 3. Regular (non-codeintel) artifacts must NOT trigger SCIP parsing.
	plainReq := httptest.NewRequest(http.MethodPut, "/automation-artifacts/build-output.tar.gz", bytes.NewReader([]byte("not-a-scip-file")))
	plainReq.Header.Set("Authorization", "Bearer "+appTok)
	plainRec := httptest.NewRecorder()
	h.AutomationRun.ServeArtifactsHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusOK {
		t.Fatalf("PUT non-codeintel artifact = %d: %s", plainRec.Code, plainRec.Body.String())
	}
	if bytes.Contains(plainRec.Body.Bytes(), []byte(`"codeintel"`)) {
		t.Fatalf("non-codeintel artifact unexpectedly triggered codeintel ingestion: %s", plainRec.Body.String())
	}

	// 4. Security: cross-account slice target MUST be denied.
	crossAcctReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?slice=otherorg/app", bytes.NewReader(scipMain))
	crossAcctReq.Header.Set("Authorization", "Bearer "+appTok)
	crossAcctRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(crossAcctRec, crossAcctReq)
	if crossAcctRec.Code != http.StatusForbidden {
		t.Fatalf("cross-account upload = %d, want 403 (%s)", crossAcctRec.Code, crossAcctRec.Body.String())
	}

	// 5. Security: same-account sibling slice outside run.Folder MUST be denied.
	siblingReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?slice=ciorg/secret", bytes.NewReader(scipMain))
	siblingReq.Header.Set("Authorization", "Bearer "+appTok)
	siblingRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(siblingRec, siblingReq)
	if siblingRec.Code != http.StatusForbidden {
		t.Fatalf("sibling slice upload = %d, want 403 (%s)", siblingRec.Code, siblingRec.Body.String())
	}

	// 6. Security: targeting broader ciorg/home from /ciorg/app MUST NOT allow indexing /ciorg/secret/keys.go
	// (path_prefix is pinned to /ciorg/app, and escaping via path_prefix is denied).
	poisonSCIP := buildTestSCIPBytes(t, "ciorg/secret/keys.go", "scip-go gomod example.com/ciorg v0.1.0 secret/SecretFn().")
	poisonReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?slice=ciorg/home", bytes.NewReader(poisonSCIP))
	poisonReq.Header.Set("Authorization", "Bearer "+appTok)
	poisonRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(poisonRec, poisonReq)
	if poisonRec.Code != http.StatusOK {
		t.Fatalf("ciorg/home scoped upload = %d: %s", poisonRec.Code, poisonRec.Body.String())
	}
	secretCI, err := h.CodeIntel.GetFileCodeIntel(alice, &corev1.GetFileCodeIntelRequest{
		Slice:    homeRef,
		CommitId: headCommit,
		Path:     "/ciorg/secret/keys.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(secret/keys.go): %v", err)
	}
	if secretCI.GetPrecision() == codeIntelPrecisionPrecise {
		t.Fatalf("expected /ciorg/secret/keys.go to remain unpoisoned (not precise), got %+v", secretCI)
	}

	escapePrefixReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?slice=ciorg/home&path_prefix=/ciorg/secret", bytes.NewReader(scipMain))
	escapePrefixReq.Header.Set("Authorization", "Bearer "+appTok)
	escapePrefixRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(escapePrefixRec, escapePrefixReq)
	if escapePrefixRec.Code != http.StatusForbidden {
		t.Fatalf("path_prefix escape = %d, want 403 (%s)", escapePrefixRec.Code, escapePrefixRec.Body.String())
	}

	dotdotPrefixReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?slice=ciorg/home&path_prefix=../secret", bytes.NewReader(scipMain))
	dotdotPrefixReq.Header.Set("Authorization", "Bearer "+appTok)
	dotdotPrefixRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(dotdotPrefixRec, dotdotPrefixReq)
	if dotdotPrefixRec.Code != http.StatusBadRequest {
		t.Fatalf("path_prefix traversal = %d, want 400 (%s)", dotdotPrefixRec.Code, dotdotPrefixRec.Body.String())
	}

	// 7. Security: mismatched commit_id MUST be denied.
	badCommitReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?commit_id=sha256:000000000000", bytes.NewReader(scipMain))
	badCommitReq.Header.Set("Authorization", "Bearer "+appTok)
	badCommitRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(badCommitRec, badCommitReq)
	if badCommitRec.Code != http.StatusForbidden {
		t.Fatalf("mismatched commit_id = %d, want 403 (%s)", badCommitRec.Code, badCommitRec.Body.String())
	}

	// 8. Security: missing / finished run token MUST be rejected.
	noTokReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(scipMain))
	noTokRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(noTokRec, noTokReq)
	if noTokRec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token = %d, want 401", noTokRec.Code)
	}

	doneReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(scipMain))
	doneReq.Header.Set("Authorization", "Bearer "+doneTok)
	doneRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(doneRec, doneReq)
	if doneRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("finished run token = %d, want 412 (%s)", doneRec.Code, doneRec.Body.String())
	}

	// 9. Security: untrusted external draft changeset run MUST be denied until CI-approved!
	_ = appSlice
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, outsider, h, appRef, headCommit, "external PR", "/ciorg/app/main.go", "package main\nfunc Hello() { println(1) }\n")
	draftRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_ext_draft",
			Account:            "ciorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/ciorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_draft_1",
			EventKind:          automations.EventChangesetCreated,
			ChangesetID:        cs.GetId(),
			PatchsetID:         ps.GetId(),
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               appSpec,
			Payload:            []byte(`{}`),
		},
	})
	if err != nil || len(draftRuns) != 1 {
		t.Fatalf("seed draft run: %v", err)
	}
	draftTok := engine.RunToken("trun_ext_draft", time.Now().Add(time.Hour))

	draftReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(scipMain))
	draftReq.Header.Set("Authorization", "Bearer "+draftTok)
	draftRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(draftRec, draftReq)
	if draftRec.Code != http.StatusForbidden {
		t.Fatalf("untrusted external draft upload = %d, want 403 (%s)", draftRec.Code, draftRec.Body.String())
	}

	// Once a reviewer approves CI for that patchset, the run is allowed.
	if _, _, err := mem.Checks.ApprovePatchsetCI(ctx, cs.GetId(), ps.GetId(), "owner_alice"); err != nil {
		t.Fatalf("ApprovePatchsetCI: %v", err)
	}
	draftReq2 := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(scipMain))
	draftReq2.Header.Set("Authorization", "Bearer "+draftTok)
	draftRec2 := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(draftRec2, draftReq2)
	if draftRec2.Code != http.StatusOK {
		t.Fatalf("CI-approved draft upload = %d, want 200 (%s)", draftRec2.Code, draftRec2.Body.String())
	}

	// 10. Security: unlanded --from-changeset definition triggered by non-admin MUST be denied.
	unlandedPayload, _ := json.Marshal(map[string]any{
		"definition": map[string]any{
			"changeset_id": cs.GetId(),
			"patchset_id":  ps.GetId(),
		},
	})
	if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_unlanded_def",
			Account:            "ciorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/ciorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_manual_unlanded",
			EventKind:          automations.EventManual,
			TriggeredBy:        "bobby",
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               appSpec,
			Payload:            unlandedPayload,
		},
	}); err != nil {
		t.Fatalf("seed unlanded def run: %v", err)
	}
	unlandedTok := engine.RunToken("trun_unlanded_def", time.Now().Add(time.Hour))
	unlandedReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(scipMain))
	unlandedReq.Header.Set("Authorization", "Bearer "+unlandedTok)
	unlandedRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(unlandedRec, unlandedReq)
	if unlandedRec.Code != http.StatusForbidden {
		t.Fatalf("unlanded non-admin definition upload = %d, want 403 (%s)", unlandedRec.Code, unlandedRec.Body.String())
	}

	// 11. Security: unlanded DefinitionTree without event.definition MUST also require account admin.
	unlandedTreeSpec, _ := json.Marshal(automations.RunSpec{Name: "codeintel-go", DefinitionTree: "tree_unlanded_1"})
	if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_unlanded_tree",
			Account:            "ciorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/ciorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_manual_tree",
			EventKind:          automations.EventManual,
			TriggeredBy:        "bobby",
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               unlandedTreeSpec,
			Payload:            []byte(`{}`),
		},
	}); err != nil {
		t.Fatalf("seed unlanded tree run: %v", err)
	}
	unlandedTreeTok := engine.RunToken("trun_unlanded_tree", time.Now().Add(time.Hour))
	unlandedTreeReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(scipMain))
	unlandedTreeReq.Header.Set("Authorization", "Bearer "+unlandedTreeTok)
	unlandedTreeRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(unlandedTreeRec, unlandedTreeReq)
	if unlandedTreeRec.Code != http.StatusForbidden {
		t.Fatalf("unlanded DefinitionTree non-admin upload = %d, want 403 (%s)", unlandedTreeRec.Code, unlandedTreeRec.Body.String())
	}
}

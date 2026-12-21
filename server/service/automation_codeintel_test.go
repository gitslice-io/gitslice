package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gitslice.io/gitslice/codeintel"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

func TestAutomationCodeIntelDeltaAndLatestHTTP(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "deltaorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "deltaorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/deltaorg/app/main.go", "package main\nfunc MainFn() {}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/deltaorg/app/old.go", "package main\nfunc OldFn() {}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/deltaorg/app/extra.go", "package main\nfunc ExtraFn() {}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/deltaorg/secret/keys.go", "package secret\nfunc Key() {}\n")

	appRef := &corev1.SliceRef{Account: "deltaorg", Slice: "app"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           appRef,
		IncludedPaths: []string{"/deltaorg/app"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(app): %v", err)
	}
	secretRef := &corev1.SliceRef{Account: "deltaorg", Slice: "secret"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           secretRef,
		IncludedPaths: []string{"/deltaorg/secret"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice(secret): %v", err)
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
		DispatchSecret:      "delta-dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	ctx := context.Background()
	appSpec, _ := json.Marshal(automations.RunSpec{Name: "codeintel-go"})
	if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_delta_1",
			Account:            "deltaorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/deltaorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_delta_1",
			EventKind:          automations.EventPush,
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               appSpec,
			Payload:            []byte(`{}`),
		},
	}); err != nil {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	tok := engine.RunToken("trun_delta_1", time.Now().Add(time.Hour))

	// 1. GET /automation-codeintel before any upload returns {"index": null}.
	getReq := httptest.NewRequest(http.MethodGet, "/automation-codeintel?indexer=scip-go", nil)
	getReq.Header.Set("Authorization", "Bearer "+tok)
	getRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /automation-codeintel (empty) = %d: %s", getRec.Code, getRec.Body.String())
	}
	var latestResp struct {
		Index map[string]any `json:"index"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("decode empty latest: %v", err)
	}
	if latestResp.Index != nil {
		t.Fatalf("expected null index before upload, got %+v", latestResp.Index)
	}

	// 2. Upload initial 2-file full index (main.go + old.go).
	fullSCIP := gzipPayload(t, codeintel.EncodeSCIPIndex(&codeintel.SCIPIndex{
		Metadata: codeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.25"},
		Documents: []codeintel.SCIPDocument{
			{
				RelativePath: "main.go",
				Language:     "go",
				Occurrences:  []codeintel.SCIPOccurrence{{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 12, Symbol: "sym-main", SymbolRoles: codeintel.RoleDefinition}},
			},
			{
				RelativePath: "old.go",
				Language:     "go",
				Occurrences:  []codeintel.SCIPOccurrence{{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 11, Symbol: "sym-old", SymbolRoles: codeintel.RoleDefinition}},
			},
		},
	}))
	fullReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(fullSCIP))
	fullReq.Header.Set("Authorization", "Bearer "+tok)
	fullRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(fullRec, fullReq)
	if fullRec.Code != http.StatusOK {
		t.Fatalf("POST full = %d: %s", fullRec.Code, fullRec.Body.String())
	}
	var fullOut map[string]any
	_ = json.Unmarshal(fullRec.Body.Bytes(), &fullOut)
	baseID, _ := fullOut["id"].(string)
	if baseID == "" || fullOut["document_count"] != float64(2) {
		t.Fatalf("unexpected full upload response: %+v", fullOut)
	}

	// 3. GET /automation-codeintel now returns the uploaded base index.
	getReq2 := httptest.NewRequest(http.MethodGet, "/automation-codeintel?indexer=scip-go", nil)
	getReq2.Header.Set("Authorization", "Bearer "+tok)
	getRec2 := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(getRec2, getReq2)
	if getRec2.Code != http.StatusOK {
		t.Fatalf("GET /automation-codeintel = %d: %s", getRec2.Code, getRec2.Body.String())
	}
	latestResp.Index = nil
	if err := json.Unmarshal(getRec2.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("decode latest: %v", err)
	}
	if latestResp.Index == nil || latestResp.Index["id"] != baseID || latestResp.Index["commit_id"] != headCommit {
		t.Fatalf("unexpected latest index: %+v", latestResp.Index)
	}

	// 4. Incremental delta: add extra.go and delete old.go on top of baseID.
	deltaSCIP := buildTestSCIPBytes(t, "extra.go", "sym-extra")
	deltaReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?base_index_id="+baseID+"&delete_path=old.go", bytes.NewReader(deltaSCIP))
	deltaReq.Header.Set("Authorization", "Bearer "+tok)
	deltaRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(deltaRec, deltaReq)
	if deltaRec.Code != http.StatusOK {
		t.Fatalf("POST delta = %d: %s", deltaRec.Code, deltaRec.Body.String())
	}
	var deltaOut map[string]any
	_ = json.Unmarshal(deltaRec.Body.Bytes(), &deltaOut)
	if deltaOut["document_count"] != float64(2) {
		t.Fatalf("delta document_count = %v, want 2 (main.go + extra.go)", deltaOut["document_count"])
	}

	// 5. Delete-only delta (empty body) with base_index_id=latest removes extra.go.
	delOnlyReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?base_index_id=latest&indexer=scip-go&delete_path=extra.go", nil)
	delOnlyReq.Header.Set("Authorization", "Bearer "+tok)
	delOnlyRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(delOnlyRec, delOnlyReq)
	if delOnlyRec.Code != http.StatusOK {
		t.Fatalf("POST delete-only delta = %d: %s", delOnlyRec.Code, delOnlyRec.Body.String())
	}
	var delOnlyOut map[string]any
	_ = json.Unmarshal(delOnlyRec.Body.Bytes(), &delOnlyOut)
	if delOnlyOut["document_count"] != float64(1) {
		t.Fatalf("delete-only document_count = %v, want 1 (main.go)", delOnlyOut["document_count"])
	}

	// 6. Security: traversal delete_path rejected with 400.
	travReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?base_index_id=latest&indexer=scip-go&delete_path=../secret/keys.go", nil)
	travReq.Header.Set("Authorization", "Bearer "+tok)
	travRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(travRec, travReq)
	if travRec.Code != http.StatusBadRequest {
		t.Fatalf("traversal delete_path = %d, want 400 (%s)", travRec.Code, travRec.Body.String())
	}

	// 7. Security: delete_path without base_index_id/base_commit_id rejected with 400.
	noBaseReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?delete_path=main.go", nil)
	noBaseReq.Header.Set("Authorization", "Bearer "+tok)
	noBaseRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(noBaseRec, noBaseReq)
	if noBaseRec.Code != http.StatusBadRequest {
		t.Fatalf("delete_path without base = %d, want 400 (%s)", noBaseRec.Code, noBaseRec.Body.String())
	}

	// 8. Security: cross-slice base_index_id rejected with 404.
	secretIdx, err := h.CodeIntel.UploadCodeIntelIndex(alice, &corev1.UploadCodeIntelIndexRequest{
		Slice:    secretRef,
		CommitId: headCommit,
		ScipData: buildTestSCIPBytes(t, "keys.go", "sym-key"),
	})
	if err != nil {
		t.Fatalf("UploadCodeIntelIndex(secret): %v", err)
	}
	crossReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?base_index_id="+secretIdx.GetId(), bytes.NewReader(deltaSCIP))
	crossReq.Header.Set("Authorization", "Bearer "+tok)
	crossRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("cross-slice base_index_id = %d, want 404 (%s)", crossRec.Code, crossRec.Body.String())
	}

	// 9. GET /automation-codeintel returns exact folder-relative diff (changed_paths + deleted_paths)
	// between the latest indexed commit and a newer run commit, excluding sibling folders.
	commitSliceFile(t, alice, h, mem, homeRef, "/deltaorg/app/sub/new.go", "package sub\nfunc NewFn() {}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/deltaorg/secret/other.go", "package secret\nfunc Other() {}\n")
	// Delete /deltaorg/app/old.go in a follow-up commit.
	curRef, err := h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef(before delete): %v", err)
	}
	delCS, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: homeRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   curRef.GetCommitId(),
		Title:          "delete old.go",
	})
	if err != nil {
		t.Fatalf("CreateChangeset(delete old.go): %v", err)
	}
	delPS, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  delCS.GetId(),
		BaseCommitId: curRef.GetCommitId(),
		FileEdits: []*corev1.FileEdit{
			{Op: "delete", Path: "/deltaorg/app/old.go"},
		},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(delete old.go): %v", err)
	}
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               delCS.GetId(),
		ExpectedCurrentPatchsetId: delPS.GetId(),
	}); err != nil {
		t.Fatalf("SubmitChangeset(delete old.go): %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatalf("PublishPending(delete old.go): %v", err)
	}
	head2, err := mem.Repository.GetRef(ctx, automations.DefaultRef)
	if err != nil {
		t.Fatalf("GetRef(head2): %v", err)
	}
	headCommit2 := head2.GetCommitId()
	if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_delta_2",
			Account:            "deltaorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/deltaorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_delta_2",
			EventKind:          automations.EventPush,
			CommitID:           headCommit2,
			DefinitionCommitID: headCommit2,
			Status:             storage.AutomationRunRunning,
			Spec:               appSpec,
			Payload:            []byte(`{}`),
		},
	}); err != nil {
		t.Fatalf("CreateAutomationRuns(run2): %v", err)
	}
	tok2 := engine.RunToken("trun_delta_2", time.Now().Add(time.Hour))
	diffReq := httptest.NewRequest(http.MethodGet, "/automation-codeintel?indexer=scip-go", nil)
	diffReq.Header.Set("Authorization", "Bearer "+tok2)
	diffRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(diffRec, diffReq)
	if diffRec.Code != http.StatusOK {
		t.Fatalf("GET /automation-codeintel (diff) = %d: %s", diffRec.Code, diffRec.Body.String())
	}
	var diffPayload struct {
		Index map[string]any    `json:"index"`
		Diff  *runCodeIntelDiff `json:"diff"`
	}
	if err := json.Unmarshal(diffRec.Body.Bytes(), &diffPayload); err != nil {
		t.Fatalf("decode diff response: %v", err)
	}
	if diffPayload.Diff == nil {
		t.Fatalf("expected non-nil diff in GET /automation-codeintel response: %s", diffRec.Body.String())
	}
	if diffPayload.Diff.BaseCommitID != headCommit || diffPayload.Diff.HeadCommitID != headCommit2 {
		t.Fatalf("diff commits = %s -> %s, want %s -> %s", diffPayload.Diff.BaseCommitID, diffPayload.Diff.HeadCommitID, headCommit, headCommit2)
	}
	if len(diffPayload.Diff.ChangedPaths) != 1 || diffPayload.Diff.ChangedPaths[0] != "sub/new.go" {
		t.Fatalf("diff changed_paths = %v, want [sub/new.go] (sibling /deltaorg/secret must be excluded)", diffPayload.Diff.ChangedPaths)
	}
	if len(diffPayload.Diff.DeletedPaths) != 1 || diffPayload.Diff.DeletedPaths[0] != "old.go" {
		t.Fatalf("diff deleted_paths = %v, want [old.go]", diffPayload.Diff.DeletedPaths)
	}
}

func TestAutomationCodeIntelEarlyCutoffDiffHTTP(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "ecorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "ecorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/ecorg/app/body.go", "package app\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/ecorg/app/sig.go", "package app\n\nfunc Greet(name string) string {\n\treturn \"hi \" + name\n}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/ecorg/app/util.ts", "export function add(a: number, b: number): number {\n  return a + b;\n}\n")

	appRef := &corev1.SliceRef{Account: "ecorg", Slice: "app"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           appRef,
		IncludedPaths: []string{"/ecorg/app"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(app): %v", err)
	}

	ctx := context.Background()
	head1, err := mem.Repository.GetRef(ctx, automations.DefaultRef)
	if err != nil {
		t.Fatalf("GetRef(head1): %v", err)
	}
	headCommit1 := head1.GetCommitId()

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
		DispatchSecret:      "ec-dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	appSpec, _ := json.Marshal(automations.RunSpec{Name: "codeintel-go"})
	seedRun := func(id, commitID string) string {
		t.Helper()
		if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
			{
				ID:                 id,
				Account:            "ecorg",
				AutomationID:       "app/codeintel-go",
				Folder:             "/ecorg/app",
				Action:             automations.ActionBash,
				EventID:            "ev_" + id,
				EventKind:          automations.EventPush,
				CommitID:           commitID,
				DefinitionCommitID: commitID,
				Status:             storage.AutomationRunRunning,
				Spec:               appSpec,
				Payload:            []byte(`{}`),
			},
		}); err != nil {
			t.Fatalf("CreateAutomationRuns(%s): %v", id, err)
		}
		return engine.RunToken(id, time.Now().Add(time.Hour))
	}

	// Upload initial base SCIP index at headCommit1.
	tok1 := seedRun("trun_ec_1", headCommit1)
	baseSCIP := buildTestSCIPBytes(t, "body.go", "scip-go gomod example.com/ecorg v0.1.0 app/Compute().")
	upReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(baseSCIP))
	upReq.Header.Set("Authorization", "Bearer "+tok1)
	upRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(upRec, upReq)
	if upRec.Code != http.StatusOK {
		t.Fatalf("POST base index = %d: %s", upRec.Code, upRec.Body.String())
	}

	assertStringArrayField := func(t *testing.T, diffMap map[string]any, key string, want []string) {
		t.Helper()
		rawVal, exists := diffMap[key]
		if !exists {
			t.Fatalf("expected JSON key %q to be present in diff: %+v", key, diffMap)
		}
		arr, ok := rawVal.([]any)
		if !ok {
			t.Fatalf("expected JSON key %q to be a JSON array, got %T (%v)", key, rawVal, rawVal)
		}
		got := make([]string, 0, len(arr))
		for _, item := range arr {
			s, ok := item.(string)
			if !ok {
				t.Fatalf("expected string element in %q, got %T", key, item)
			}
			got = append(got, s)
		}
		if len(got) != len(want) {
			t.Fatalf("%s = %v, want %v", key, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s = %v, want %v", key, got, want)
			}
		}
	}

	// 1. Body-only edits to Go + TypeScript files -> api_changed_paths=[], api_unchanged_paths=["body.go", "util.ts"].
	commitSliceFile(t, alice, h, mem, homeRef, "/ecorg/app/body.go", "package app\n\n// updated internal implementation\nfunc Compute(x int) int {\n\treturn x + 2\n}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/ecorg/app/util.ts", "export function add(a: number, b: number): number {\n  const total = a + b;\n  return total;\n}\n")
	head2, err := mem.Repository.GetRef(ctx, automations.DefaultRef)
	if err != nil {
		t.Fatalf("GetRef(head2): %v", err)
	}
	tok2 := seedRun("trun_ec_2", head2.GetCommitId())
	req2 := httptest.NewRequest(http.MethodGet, "/automation-codeintel?indexer=scip-go", nil)
	req2.Header.Set("Authorization", "Bearer "+tok2)
	rec2 := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET body-only diff = %d: %s", rec2.Code, rec2.Body.String())
	}
	var raw2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &raw2); err != nil {
		t.Fatalf("decode raw2: %v", err)
	}
	diffMap2, ok := raw2["diff"].(map[string]any)
	if !ok {
		t.Fatalf("expected diff object in raw2: %s", rec2.Body.String())
	}
	assertStringArrayField(t, diffMap2, "changed_paths", []string{"body.go", "util.ts"})
	assertStringArrayField(t, diffMap2, "api_changed_paths", []string{})
	assertStringArrayField(t, diffMap2, "api_unchanged_paths", []string{"body.go", "util.ts"})

	// 2. Mixed commit adding an exported signature change in sig.go -> api_changed_paths=["sig.go"], api_unchanged_paths=["body.go", "util.ts"].
	commitSliceFile(t, alice, h, mem, homeRef, "/ecorg/app/sig.go", "package app\n\nfunc Greet(name string, loud bool) string {\n\tif loud {\n\t\treturn \"HI \" + name\n\t}\n\treturn \"hi \" + name\n}\n")
	head3, err := mem.Repository.GetRef(ctx, automations.DefaultRef)
	if err != nil {
		t.Fatalf("GetRef(head3): %v", err)
	}
	tok3 := seedRun("trun_ec_3", head3.GetCommitId())
	req3 := httptest.NewRequest(http.MethodGet, "/automation-codeintel?indexer=scip-go", nil)
	req3.Header.Set("Authorization", "Bearer "+tok3)
	rec3 := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("GET mixed diff = %d: %s", rec3.Code, rec3.Body.String())
	}
	var raw3 map[string]any
	if err := json.Unmarshal(rec3.Body.Bytes(), &raw3); err != nil {
		t.Fatalf("decode raw3: %v", err)
	}
	diffMap3, ok := raw3["diff"].(map[string]any)
	if !ok {
		t.Fatalf("expected diff object in raw3: %s", rec3.Body.String())
	}
	assertStringArrayField(t, diffMap3, "api_changed_paths", []string{"sig.go"})
	assertStringArrayField(t, diffMap3, "api_unchanged_paths", []string{"body.go", "util.ts"})

	// 3. Re-index at head3, then make a pure API-signature edit on sig.go -> api_changed_paths=["sig.go"], api_unchanged_paths=[] (still explicit array!).
	upReq3 := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(baseSCIP))
	upReq3.Header.Set("Authorization", "Bearer "+tok3)
	upRec3 := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(upRec3, upReq3)
	if upRec3.Code != http.StatusOK {
		t.Fatalf("POST head3 index = %d: %s", upRec3.Code, upRec3.Body.String())
	}
	commitSliceFile(t, alice, h, mem, homeRef, "/ecorg/app/sig.go", "package app\n\nfunc Greet(name string, loud bool, prefix string) string {\n\treturn prefix + name\n}\n")
	head4, err := mem.Repository.GetRef(ctx, automations.DefaultRef)
	if err != nil {
		t.Fatalf("GetRef(head4): %v", err)
	}
	tok4 := seedRun("trun_ec_4", head4.GetCommitId())
	req4 := httptest.NewRequest(http.MethodGet, "/automation-codeintel?indexer=scip-go", nil)
	req4.Header.Set("Authorization", "Bearer "+tok4)
	rec4 := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(rec4, req4)
	if rec4.Code != http.StatusOK {
		t.Fatalf("GET sig-only diff = %d: %s", rec4.Code, rec4.Body.String())
	}
	var raw4 map[string]any
	if err := json.Unmarshal(rec4.Body.Bytes(), &raw4); err != nil {
		t.Fatalf("decode raw4: %v", err)
	}
	diffMap4, ok := raw4["diff"].(map[string]any)
	if !ok {
		t.Fatalf("expected diff object in raw4: %s", rec4.Body.String())
	}
	assertStringArrayField(t, diffMap4, "api_changed_paths", []string{"sig.go"})
	assertStringArrayField(t, diffMap4, "api_unchanged_paths", []string{})
}

func TestAutomationCodeIntelDraftOverlayHTTP(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "ovorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "ovorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/ovorg/app/main.go", "package main\nfunc Hello() {}\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/ovorg/app/helper.go", "package main\nfunc Helper() {}\n")

	appRef := &corev1.SliceRef{Account: "ovorg", Slice: "app"}
	appSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           appRef,
		IncludedPaths: []string{"/ovorg/app"},
		Visibility:    "public",
	})
	if err != nil {
		t.Fatalf("CreateSlice(app): %v", err)
	}

	ctx := context.Background()
	head, err := mem.Repository.GetRef(ctx, automations.DefaultRef)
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
		DispatchSecret:      "overlay-dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.setAutomationEngine(engine)

	appSpec, _ := json.Marshal(automations.RunSpec{Name: "codeintel-go"})
	if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_ov_base",
			Account:            "ovorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/ovorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_ov_base",
			EventKind:          automations.EventPush,
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               appSpec,
			Payload:            []byte(`{}`),
		},
	}); err != nil {
		t.Fatalf("CreateAutomationRuns(base): %v", err)
	}
	baseTok := engine.RunToken("trun_ov_base", time.Now().Add(time.Hour))

	// Upload base commit full SCIP index.
	baseSCIP := gzipPayload(t, codeintel.EncodeSCIPIndex(&codeintel.SCIPIndex{
		Metadata: codeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.25"},
		Documents: []codeintel.SCIPDocument{
			{
				RelativePath: "main.go",
				Language:     "go",
				Occurrences: []codeintel.SCIPOccurrence{
					{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 11, Symbol: "scip-go gomod example.com/ovorg v0.1.0 Hello().", SymbolRoles: codeintel.RoleDefinition},
				},
			},
			{
				RelativePath: "helper.go",
				Language:     "go",
				Occurrences: []codeintel.SCIPOccurrence{
					{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 12, Symbol: "scip-go gomod example.com/ovorg v0.1.0 Helper().", SymbolRoles: codeintel.RoleDefinition},
				},
			},
		},
	}))
	baseReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel", bytes.NewReader(baseSCIP))
	baseReq.Header.Set("Authorization", "Bearer "+baseTok)
	baseRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(baseRec, baseReq)
	if baseRec.Code != http.StatusOK {
		t.Fatalf("POST base SCIP = %d: %s", baseRec.Code, baseRec.Body.String())
	}
	var baseOut map[string]any
	if err := json.Unmarshal(baseRec.Body.Bytes(), &baseOut); err != nil {
		t.Fatalf("decode baseOut: %v", err)
	}
	baseIndexID, _ := baseOut["id"].(string)

	// Create a draft changeset editing /ovorg/app/main.go to add DraftFn().
	draftMain := "package main\nfunc Hello() {}\nfunc DraftFn() { Helper() }\n"
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, appRef, headCommit, "add DraftFn", "/ovorg/app/main.go", draftMain)
	if ps.GetResultTreeId() == "" {
		t.Fatalf("expected non-empty ResultTreeId on draft patchset")
	}

	if _, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:                 "trun_ov_draft",
			Account:            "ovorg",
			AutomationID:       "app/codeintel-go",
			Folder:             "/ovorg/app",
			Action:             automations.ActionBash,
			EventID:            "ev_ov_draft",
			EventKind:          automations.EventChangesetCreated,
			ChangesetID:        cs.GetId(),
			PatchsetID:         ps.GetId(),
			CommitID:           headCommit,
			DefinitionCommitID: headCommit,
			Status:             storage.AutomationRunRunning,
			Spec:               appSpec,
			Payload:            []byte(`{}`),
		},
	}); err != nil {
		t.Fatalf("CreateAutomationRuns(draft): %v", err)
	}
	draftTok := engine.RunToken("trun_ov_draft", time.Now().Add(time.Hour))

	// Build overlay SCIP for edited main.go with DraftFn definition + Helper reference.
	draftSym := "scip-go gomod example.com/ovorg v0.1.0 DraftFn()."
	helperSym := "scip-go gomod example.com/ovorg v0.1.0 Helper()."
	overlaySCIP := gzipPayload(t, codeintel.EncodeSCIPIndex(&codeintel.SCIPIndex{
		Metadata: codeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.25"},
		Documents: []codeintel.SCIPDocument{
			{
				RelativePath: "main.go",
				Language:     "go",
				Symbols: []codeintel.SCIPSymbolInfo{
					{
						Symbol:        draftSym,
						DisplayName:   "DraftFn",
						Kind:          17,
						SignatureText: "func DraftFn()",
						Documentation: []string{"DraftFn is defined only in the draft overlay."},
					},
				},
				Occurrences: []codeintel.SCIPOccurrence{
					{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 11, Symbol: "scip-go gomod example.com/ovorg v0.1.0 Hello().", SymbolRoles: codeintel.RoleDefinition},
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 13, Symbol: draftSym, SymbolRoles: codeintel.RoleDefinition},
					{StartLine: 3, StartCol: 18, EndLine: 3, EndCol: 24, Symbol: helperSym, SymbolRoles: codeintel.RoleReadAccess},
				},
			},
		},
	}))

	// 1. Security: mismatched caller-supplied root_tree_id MUST be rejected with 403.
	badTreeReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?overlay=true&root_tree_id=tree_forged_999", bytes.NewReader(overlaySCIP))
	badTreeReq.Header.Set("Authorization", "Bearer "+draftTok)
	badTreeRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(badTreeRec, badTreeReq)
	if badTreeRec.Code != http.StatusForbidden {
		t.Fatalf("mismatched root_tree_id = %d, want 403 (%s)", badTreeRec.Code, badTreeRec.Body.String())
	}

	// 2. GET /automation-codeintel?overlay=true returns draft-tree diff with early-cutoff arrays.
	getOvReq := httptest.NewRequest(http.MethodGet, "/automation-codeintel?indexer=scip-go&overlay=true", nil)
	getOvReq.Header.Set("Authorization", "Bearer "+draftTok)
	getOvRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(getOvRec, getOvReq)
	if getOvRec.Code != http.StatusOK {
		t.Fatalf("GET overlay diff = %d: %s", getOvRec.Code, getOvRec.Body.String())
	}
	var getOvPayload struct {
		Diff *runCodeIntelDiff `json:"diff"`
	}
	if err := json.Unmarshal(getOvRec.Body.Bytes(), &getOvPayload); err != nil {
		t.Fatalf("decode overlay diff: %v", err)
	}
	if getOvPayload.Diff == nil || len(getOvPayload.Diff.ChangedPaths) != 1 || getOvPayload.Diff.ChangedPaths[0] != "main.go" {
		t.Fatalf("unexpected draft overlay diff: %+v", getOvPayload.Diff)
	}
	if getOvPayload.Diff.APIChangedPaths == nil || len(*getOvPayload.Diff.APIChangedPaths) != 1 || (*getOvPayload.Diff.APIChangedPaths)[0] != "main.go" {
		t.Fatalf("expected api_changed_paths=[main.go], got %+v", getOvPayload.Diff.APIChangedPaths)
	}

	// 3. POST /automation-codeintel?overlay=true stores tree-scoped overlay bound strictly to ps.ResultTreeId.
	ovReq := httptest.NewRequest(http.MethodPost, "/automation-codeintel?overlay=true&base_index_id="+baseIndexID, bytes.NewReader(overlaySCIP))
	ovReq.Header.Set("Authorization", "Bearer "+draftTok)
	ovRec := httptest.NewRecorder()
	h.AutomationRun.ServeCodeIntelHTTP(ovRec, ovReq)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("POST overlay = %d: %s", ovRec.Code, ovRec.Body.String())
	}
	var ovOut map[string]any
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ovOut); err != nil {
		t.Fatalf("decode overlay response: %v", err)
	}
	if ovOut["overlay"] != true {
		t.Fatalf("expected overlay=true, got %+v", ovOut)
	}
	if ovOut["slice_id"] != appSlice.GetId() {
		t.Fatalf("slice_id = %v, want %s", ovOut["slice_id"], appSlice.GetId())
	}
	if ovOut["root_tree_id"] != ps.GetResultTreeId() {
		t.Fatalf("root_tree_id = %v, want %s", ovOut["root_tree_id"], ps.GetResultTreeId())
	}
	if ovOut["document_count"] != float64(1) {
		t.Fatalf("document_count = %v, want 1", ovOut["document_count"])
	}

	// 4. GetFileCodeIntel on the draft changeset returns precision="precise" with DraftFn occurrence!
	draftFileCI, err := h.CodeIntel.GetFileCodeIntel(alice, &corev1.GetFileCodeIntelRequest{
		Slice:       appRef,
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/ovorg/app/main.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(draft overlay): %v", err)
	}
	if draftFileCI.GetPrecision() != codeIntelPrecisionPrecise {
		t.Fatalf("GetFileCodeIntel(draft overlay) precision = %q, want %q", draftFileCI.GetPrecision(), codeIntelPrecisionPrecise)
	}
	foundDraftOcc := false
	for _, occ := range draftFileCI.GetOccurrences() {
		if occ.GetSymbol() == draftSym && occ.GetStartLine() == 3 {
			foundDraftOcc = true
			break
		}
	}
	if !foundDraftOcc {
		t.Fatalf("expected DraftFn occurrence in draft overlay GetFileCodeIntel, got %+v", draftFileCI.GetOccurrences())
	}

	// 5. ResolveSymbol on the draft changeset returns precision="precise" for DraftFn!
	draftResolved, err := h.CodeIntel.ResolveSymbol(alice, &corev1.ResolveSymbolRequest{
		Slice:       appRef,
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/ovorg/app/main.go",
		Line:        3,
		Col:         8,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(draft overlay): %v", err)
	}
	if draftResolved.GetPrecision() != codeIntelPrecisionPrecise {
		t.Fatalf("ResolveSymbol(draft overlay) precision = %q, want %q", draftResolved.GetPrecision(), codeIntelPrecisionPrecise)
	}
	if draftResolved.GetSymbol() != draftSym {
		t.Fatalf("ResolveSymbol(draft overlay) symbol = %q, want %q", draftResolved.GetSymbol(), draftSym)
	}
	if len(draftResolved.GetDefinitions()) == 0 || draftResolved.GetDefinitions()[0].GetPath() != "/ovorg/app/main.go" || draftResolved.GetDefinitions()[0].GetStartLine() != 3 {
		t.Fatalf("unexpected draft overlay definitions: %+v", draftResolved.GetDefinitions())
	}
}

func TestResolveRunCodeIntelPathPrefixSliceRelative(t *testing.T) {
	slice := &corev1.Slice{
		Ref: &corev1.SliceRef{Account: "okou-ai", Slice: "okou"},
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/okou-ai/okou"},
		},
	}

	cases := []struct {
		name      string
		runFolder string
		explicit  string
		inputs    map[string]string
		want      string
		wantCode  codes.Code
	}{
		{
			name:      "slice-relative matching runFolder does not double",
			runFolder: "/okou-ai/okou/crates",
			explicit:  "crates",
			want:      "/okou-ai/okou/crates",
		},
		{
			name:      "slice-relative via inputs does not double",
			runFolder: "/okou-ai/okou/turbo",
			inputs:    map[string]string{"path_prefix": "turbo"},
			want:      "/okou-ai/okou/turbo",
		},
		{
			name:      "slice-relative subdirectory inside runFolder",
			runFolder: "/okou-ai/okou/crates",
			explicit:  "crates/ably-subscriber",
			want:      "/okou-ai/okou/crates/ably-subscriber",
		},
		{
			name:      "folder-relative subdirectory inside runFolder",
			runFolder: "/okou-ai/okou/crates",
			explicit:  "ably-subscriber",
			want:      "/okou-ai/okou/crates/ably-subscriber",
		},
		{
			name:      "omitted path_prefix derives runFolder",
			runFolder: "/okou-ai/okou/crates",
			want:      "/okou-ai/okou/crates",
		},
		{
			name:      "canonical path inside runFolder",
			runFolder: "/okou-ai/okou/crates",
			explicit:  "/okou-ai/okou/crates",
			want:      "/okou-ai/okou/crates",
		},
		{
			name:      "canonical escape outside runFolder rejected",
			runFolder: "/okou-ai/okou/crates",
			explicit:  "/okou-ai/okou/secret",
			wantCode:  codes.PermissionDenied,
		},
		{
			name:      "traversal rejected",
			runFolder: "/okou-ai/okou/crates",
			explicit:  "../secret",
			wantCode:  codes.InvalidArgument,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveRunCodeIntelPathPrefix(tc.runFolder, slice, tc.explicit, tc.inputs)
			if tc.wantCode != codes.OK {
				if err == nil {
					t.Fatalf("resolveRunCodeIntelPathPrefix() = %q, nil; want error code %v", got, tc.wantCode)
				}
				if status.Code(err) != tc.wantCode {
					t.Fatalf("resolveRunCodeIntelPathPrefix() code = %v (%v), want %v", status.Code(err), err, tc.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveRunCodeIntelPathPrefix() unexpected err: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveRunCodeIntelPathPrefix() = %q, want %q", got, tc.want)
			}
		})
	}
}

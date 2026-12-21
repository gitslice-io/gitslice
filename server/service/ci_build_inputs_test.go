package service

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
)

type ciBuildInputsEnv struct {
	mem        *memory.Stores
	handlers   *Handlers
	dispatcher *events.Dispatcher
	conn       *runnerhub.DaemonConn
	sliceRef   *corev1.SliceRef
	slice      *corev1.Slice
	baseCommit string
}

func setupCIBuildInputsEnv(t *testing.T, sliceRef *corev1.SliceRef, visibility, headConfigYAML, headDockerfile string) *ciBuildInputsEnv {
	t.Helper()
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_acc_admin", "accadmin")
	mem.AddAccountRole("user_acc_admin", "acme", "admin")
	mem.AddPersonalAccount("user_frank", "frank")
	mem.AddPersonalAccount("user_dana", "dana")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_outsider", "outsider")

	folder := "/" + sliceRef.GetAccount() + "/" + sliceRef.GetSlice()
	slice := mem.PutSlice(sliceRef, []string{folder}, visibility)
	for _, member := range []struct {
		subject string
		role    string
	}{
		{subject: "user_frank", role: "admin"}, // slice-only admin, NOT account admin
		{subject: "user_dana", role: "writer"},
		{subject: "user_bob", role: "contributor"},
	} {
		if _, err := mem.Slices.SetMember(ctx, slice.GetId(), member.subject, member.role, "user_alice"); err != nil {
			t.Fatalf("SetMember(%s=%s): %v", member.subject, member.role, err)
		}
	}

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree: TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
	})
	dispatcher := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Checks:     mem.Checks,
		Auth:       mem.Auth,
	}, events.Options{
		Automations: engine,
	})
	stores := Stores{
		Auth:        mem.Auth,
		Blobs:       mem.Blobs,
		Changesets:  events.WrapChangesets(mem.Changesets, dispatcher),
		Repository:  mem.Repository,
		Slices:      events.WrapSlices(mem.Slices, dispatcher),
		Agents:      mem.Agents,
		Checks:      events.WrapChecks(mem.Checks, dispatcher),
		Automations: mem.Automations,
	}
	h := New(stores, mem.Objects, nil, Options{AutomationEngine: engine})

	alice := authctx.WithSubjectID(ctx, "user_alice")
	for _, sec := range []struct{ name, val string }{
		{name: "API_TOKEN", val: "super-secret-api"},
		{name: "EXTRA_SECRET", val: "should-never-leak"},
	} {
		if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
			Account: "acme",
			Name:    sec.name,
			Value:   sec.val,
			Scope:   &corev1.SecretScope{Paths: []string{"/acme"}},
		}); err != nil {
			t.Fatalf("CreateSecret(%s): %v", sec.name, err)
		}
	}

	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "build-inputs-ci",
		Runtime:   "bash",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	if err := mem.Agents.ExposeDaemon(ctx, daemon.GetId(), slice.GetId(), "user_alice"); err != nil {
		t.Fatalf("ExposeDaemon: %v", err)
	}
	if _, err := mem.Slices.SetCIDaemons(ctx, slice.GetId(), []string{daemon.GetId()}); err != nil {
		t.Fatalf("SetCIDaemons: %v", err)
	}
	conn := h.Agent.hub.RegisterDaemon(daemon.GetId(), "inst-build-inputs-1", 4)
	t.Cleanup(func() { h.Agent.hub.UnregisterDaemon(conn) })

	_ = commitFileViaAlice(t, alice, h, mem, sliceRef, folder+"/.gitslice/Dockerfile", headDockerfile)
	baseCommit := commitFileViaAlice(t, alice, h, mem, sliceRef, folder+"/.gitslice/config.yaml", headConfigYAML)
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce seed: %v", err)
	}
	return &ciBuildInputsEnv{
		mem:        mem,
		handlers:   h,
		dispatcher: dispatcher,
		conn:       conn,
		sliceRef:   sliceRef,
		slice:      slice,
		baseCommit: baseCommit,
	}
}

func createPatchsetWithFiles(t *testing.T, ctx context.Context, h *Handlers, sliceRef *corev1.SliceRef, baseCommit, title string, files map[string]string) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	edits := uploadFileEdits(t, ctx, h, sliceRef, files)
	cs, err := h.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   baseCommit,
		Title:          title,
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	ps, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	return cs, ps
}

func updatePatchsetWithFiles(t *testing.T, ctx context.Context, h *Handlers, sliceRef *corev1.SliceRef, changesetID, baseCommit string, files map[string]string) *corev1.Patchset {
	t.Helper()
	edits := uploadFileEdits(t, ctx, h, sliceRef, files)
	ps, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  changesetID,
		BaseCommitId: baseCommit,
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	return ps
}

func uploadFileEdits(t *testing.T, ctx context.Context, h *Handlers, sliceRef *corev1.SliceRef, files map[string]string) []*corev1.FileEdit {
	t.Helper()
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	edits := make([]*corev1.FileEdit, 0, len(paths))
	for _, p := range paths {
		up, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
			Slice: sliceRef,
			Data:  []byte(files[p]),
		})
		if err != nil {
			t.Fatalf("UploadBlob(%s): %v", p, err)
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			BlobId:      up.GetBlobId(),
			ContentHash: up.GetContentHash(),
			Mode:        0o100644,
		})
	}
	return edits
}

func assertNoRunChecksDispatched(t *testing.T, conn *runnerhub.DaemonConn) {
	t.Helper()
	select {
	case msg := <-conn.Send:
		if msg.GetRunChecks() != nil {
			t.Fatalf("expected no RunChecks dispatch, got %+v", msg.GetRunChecks())
		}
	case <-time.After(150 * time.Millisecond):
	}
}

const ciBuildInputsHeadConfig = `version: 1
defaults:
  build:
    context: .
    dockerfile: .gitslice/Dockerfile
    inputs:
      - go.mod
automations:
  unit:
    on: [changeset.created, changeset.updated]
    secrets: [API_TOKEN]
    action:
      bash:
        network: false
        run: go test ./...
`

const ciBuildInputsUpdatedConfig = `version: 1
defaults:
  build:
    context: .
    dockerfile: .gitslice/Dockerfile
    inputs:
      - go.mod
      - codeintel/go.mod
automations:
  unit:
    on: [changeset.created, changeset.updated]
    secrets: [API_TOKEN]
    action:
      bash:
        network: false
        run: go test ./...
`

const ciBuildInputsHeadDockerfile = "FROM golang:1.24\nCOPY go.mod ./\n"
const ciBuildInputsUpdatedDockerfile = "FROM golang:1.24\nCOPY go.mod ./\nCOPY codeintel/go.mod ./codeintel/\n"

// Test 1: Unapproved non-admin modifies both .gitslice/config.yaml
// (defaults.build.inputs += codeintel/go.mod) and .gitslice/Dockerfile ->
// refused before approval (errored with `gs auto allow` message, NOT dispatched
// to runner); writer and slice-only admin rejected on AllowPatchsetSecrets and
// ApprovePatchsetCI (PermissionDenied); account admin calls AllowPatchsetSecrets
// -> attempt 2 dispatches with codeintel/go.mod in RunChecks.Checks[0].Build.Inputs
// and reopens the parent AutomationRun.
func TestCIBuildInputsUnapprovedBlockedThenAdminAllowDispatchesOverlay(t *testing.T) {
	ctx := context.Background()
	env := setupCIBuildInputsEnv(t, paymentRef, "private", ciBuildInputsHeadConfig, ciBuildInputsHeadDockerfile)

	bob := authctx.WithSubjectID(ctx, "user_bob")            // contributor
	dana := authctx.WithSubjectID(ctx, "user_dana")          // slice writer
	frank := authctx.WithSubjectID(ctx, "user_frank")        // slice-only admin
	accAdmin := authctx.WithSubjectID(ctx, "user_acc_admin") // account admin

	cs, ps1 := createPatchsetWithFiles(t, bob, env.handlers, paymentRef, env.baseCommit, "add codeintel module to dockerfile", map[string]string{
		"/acme/payment/.gitslice/config.yaml": ciBuildInputsUpdatedConfig,
		"/acme/payment/.gitslice/Dockerfile":  ciBuildInputsUpdatedDockerfile,
	})
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce ps1: %v", err)
	}
	// Drain check_run.completed event emitted when attempt 1 was errored.
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce ps1 completion: %v", err)
	}

	// Must NOT be dispatched to the CI runner before approval.
	assertNoRunChecksDispatched(t, env.conn)

	// Attempt 1 must be marked errored with actionable gs auto allow message.
	runs, err := env.mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps1.GetId())
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 check run before approval, got %d: %+v", len(runs), runs)
	}
	if runs[0].GetStatus() != "errored" {
		t.Fatalf("attempt 1 status = %q, want errored", runs[0].GetStatus())
	}
	if !strings.Contains(runs[0].GetSummary(), "gs auto allow") || !strings.Contains(runs[0].GetSummary(), "Dockerfile") {
		t.Fatalf("attempt 1 summary = %q, want gs auto allow and Dockerfile mention", runs[0].GetSummary())
	}
	if runs[0].GetAutomationRunId() == "" {
		t.Fatalf("expected attempt 1 to link to an AutomationRun")
	}

	// Slice writer and slice-only admin must both be rejected on AllowPatchsetSecrets and ApprovePatchsetCI.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "slice writer", ctx: dana},
		{name: "slice-only admin", ctx: frank},
	} {
		_, err := env.handlers.Check.AllowPatchsetSecrets(tc.ctx, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()})
		wantCode(t, err, codes.PermissionDenied, tc.name+" AllowPatchsetSecrets")
		_, err = env.handlers.Check.ApprovePatchsetCI(tc.ctx, &corev1.ApprovePatchsetCIRequest{ChangesetId: cs.GetId()})
		wantCode(t, err, codes.PermissionDenied, tc.name+" ApprovePatchsetCI")
	}

	// Account admin calls AllowPatchsetSecrets -> attempt 2 created, parent AutomationRun reopened,
	// and RunChecks dispatches with BOTH patchset ResultTreeId AND patchset Build.Inputs.
	allowResp, err := env.handlers.Check.AllowPatchsetSecrets(accAdmin, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("account admin AllowPatchsetSecrets: %v", err)
	}
	if len(allowResp.GetRerunChecks()) != 1 || allowResp.GetRerunChecks()[0].GetAttempt() != 2 {
		t.Fatalf("RerunChecks = %+v, want 1 rerun at attempt 2", allowResp.GetRerunChecks())
	}

	autoRun, err := env.mem.Automations.GetAutomationRun(ctx, runs[0].GetAutomationRunId())
	if err != nil {
		t.Fatalf("GetAutomationRun: %v", err)
	}
	if autoRun.Status != storage.AutomationRunWaiting {
		t.Fatalf("parent AutomationRun status after AllowPatchsetSecrets = %q, want %q", autoRun.Status, storage.AutomationRunWaiting)
	}

	msg := waitForRunChecksMessage(t, env.conn)
	if msg.GetResultTreeId() != ps1.GetResultTreeId() {
		t.Fatalf("ResultTreeId = %q, want %q", msg.GetResultTreeId(), ps1.GetResultTreeId())
	}
	if len(msg.GetChecks()) != 1 {
		t.Fatalf("RunChecks len = %d, want 1", len(msg.GetChecks()))
	}
	gotSpec := msg.GetChecks()[0]
	if gotSpec.GetBuild() == nil {
		t.Fatalf("expected non-nil Build spec")
	}
	if !slices.Contains(gotSpec.GetBuild().GetInputs(), "codeintel/go.mod") {
		t.Fatalf("Build.Inputs = %v, want codeintel/go.mod", gotSpec.GetBuild().GetInputs())
	}
	if gotSpec.GetEnv()["API_TOKEN"] != "super-secret-api" {
		t.Fatalf("expected API_TOKEN secret after AllowPatchsetSecrets, got env=%v", gotSpec.GetEnv())
	}
}

// Test 2: Account admin author modifies both .gitslice/config.yaml
// (defaults.build.inputs) and .gitslice/Dockerfile -> initial dispatch
// immediately includes codeintel/go.mod in Build.Inputs.
func TestCIBuildInputsAccountAdminAuthorImmediateOverlay(t *testing.T) {
	ctx := context.Background()
	env := setupCIBuildInputsEnv(t, paymentRef, "private", ciBuildInputsHeadConfig, ciBuildInputsHeadDockerfile)

	accAdmin := authctx.WithSubjectID(ctx, "user_acc_admin")
	_, ps := createPatchsetWithFiles(t, accAdmin, env.handlers, paymentRef, env.baseCommit, "admin updates dockerfile + inputs", map[string]string{
		"/acme/payment/.gitslice/config.yaml": ciBuildInputsUpdatedConfig,
		"/acme/payment/.gitslice/Dockerfile":  ciBuildInputsUpdatedDockerfile,
	})
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}

	msg := waitForRunChecksMessage(t, env.conn)
	if msg.GetResultTreeId() != ps.GetResultTreeId() {
		t.Fatalf("ResultTreeId = %q, want %q", msg.GetResultTreeId(), ps.GetResultTreeId())
	}
	if len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetBuild() == nil {
		t.Fatalf("unexpected RunChecks: %+v", msg.GetChecks())
	}
	gotInputs := msg.GetChecks()[0].GetBuild().GetInputs()
	if !slices.Contains(gotInputs, "go.mod") || !slices.Contains(gotInputs, "codeintel/go.mod") {
		t.Fatalf("Build.Inputs = %v, want [go.mod codeintel/go.mod]", gotInputs)
	}
}

// Test 3: External public-slice proposer modifies both .gitslice/config.yaml
// and .gitslice/Dockerfile -> account admin calls ApprovePatchsetCI ->
// dispatches with patchset's Build.Inputs AND STILL without secrets.
func TestCIBuildInputsPublicProposerApprovePatchsetCIWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	env := setupCIBuildInputsEnv(t, docsRef, "public", ciBuildInputsHeadConfig, ciBuildInputsHeadDockerfile)

	outsider := authctx.WithSubjectID(ctx, "user_outsider")
	dana := authctx.WithSubjectID(ctx, "user_dana") // slice writer
	accAdmin := authctx.WithSubjectID(ctx, "user_acc_admin")

	cs, ps := createPatchsetWithFiles(t, outsider, env.handlers, docsRef, env.baseCommit, "external dockerfile + inputs PR", map[string]string{
		"/acme/docs/.gitslice/config.yaml": ciBuildInputsUpdatedConfig,
		"/acme/docs/.gitslice/Dockerfile":  ciBuildInputsUpdatedDockerfile,
	})
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce outsider: %v", err)
	}
	assertNoRunChecksDispatched(t, env.conn)

	// Non-admin writer cannot approve CI for a sensitive Dockerfile/config patchset.
	_, err := env.handlers.Check.ApprovePatchsetCI(dana, &corev1.ApprovePatchsetCIRequest{ChangesetId: cs.GetId()})
	wantCode(t, err, codes.PermissionDenied, "writer ApprovePatchsetCI on Dockerfile+config")

	// Account admin approves CI (secretless!).
	if _, err := env.handlers.Check.ApprovePatchsetCI(accAdmin, &corev1.ApprovePatchsetCIRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("account admin ApprovePatchsetCI: %v", err)
	}
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce after ApprovePatchsetCI: %v", err)
	}

	msg := waitForRunChecksMessage(t, env.conn)
	if msg.GetResultTreeId() != ps.GetResultTreeId() {
		t.Fatalf("ResultTreeId = %q, want %q", msg.GetResultTreeId(), ps.GetResultTreeId())
	}
	if len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetBuild() == nil {
		t.Fatalf("unexpected RunChecks: %+v", msg.GetChecks())
	}
	gotSpec := msg.GetChecks()[0]
	if !slices.Contains(gotSpec.GetBuild().GetInputs(), "codeintel/go.mod") {
		t.Fatalf("Build.Inputs = %v, want codeintel/go.mod", gotSpec.GetBuild().GetInputs())
	}
	// ApprovePatchsetCI must STILL withhold secrets.
	if gotSpec.GetEnv()["API_TOKEN"] != "" || len(gotSpec.GetSecretEnv()) != 0 {
		t.Fatalf("ApprovePatchsetCI leaked secrets: env=%v secret_env=%v", gotSpec.GetEnv(), gotSpec.GetSecretEnv())
	}
}

// Test 4: Uploading patchset 2 after admin AllowPatchsetSecrets on patchset 1
// -> re-gated until re-approved.
func TestCIBuildInputsNewPatchsetReGatesAfterAllow(t *testing.T) {
	ctx := context.Background()
	env := setupCIBuildInputsEnv(t, paymentRef, "private", ciBuildInputsHeadConfig, ciBuildInputsHeadDockerfile)

	bob := authctx.WithSubjectID(ctx, "user_bob")
	accAdmin := authctx.WithSubjectID(ctx, "user_acc_admin")

	cs, _ := createPatchsetWithFiles(t, bob, env.handlers, paymentRef, env.baseCommit, "ps1 dockerfile + inputs", map[string]string{
		"/acme/payment/.gitslice/config.yaml": ciBuildInputsUpdatedConfig,
		"/acme/payment/.gitslice/Dockerfile":  ciBuildInputsUpdatedDockerfile,
	})
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce ps1: %v", err)
	}
	assertNoRunChecksDispatched(t, env.conn)

	// Admin allows patchset 1 -> dispatches with patchset 1's Build.Inputs.
	if _, err := env.handlers.Check.AllowPatchsetSecrets(accAdmin, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("AllowPatchsetSecrets ps1: %v", err)
	}
	msg1 := waitForRunChecksMessage(t, env.conn)
	if !slices.Contains(msg1.GetChecks()[0].GetBuild().GetInputs(), "codeintel/go.mod") {
		t.Fatalf("ps1 Build.Inputs = %v, want codeintel/go.mod", msg1.GetChecks()[0].GetBuild().GetInputs())
	}

	// Non-admin uploads patchset 2 modifying Dockerfile again -> re-gated!
	ps2 := updatePatchsetWithFiles(t, bob, env.handlers, paymentRef, cs.GetId(), env.baseCommit, map[string]string{
		"/acme/payment/.gitslice/config.yaml": ciBuildInputsUpdatedConfig,
		"/acme/payment/.gitslice/Dockerfile":  ciBuildInputsUpdatedDockerfile + "RUN echo ps2\n",
	})
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce ps2: %v", err)
	}
	// Drain any CancelCheck message for ps1 before asserting no RunChecks for ps2.
	for draining := true; draining; {
		select {
		case msg := <-env.conn.Send:
			if msg.GetRunChecks() != nil {
				t.Fatalf("expected no RunChecks dispatch for unapproved ps2, got %+v", msg.GetRunChecks())
			}
		case <-time.After(150 * time.Millisecond):
			draining = false
		}
	}

	ps2Runs, err := env.mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps2.GetId())
	if err != nil {
		t.Fatalf("ListCheckRuns ps2: %v", err)
	}
	if len(ps2Runs) != 1 || ps2Runs[0].GetStatus() != "errored" || !strings.Contains(ps2Runs[0].GetSummary(), "gs auto allow") {
		t.Fatalf("ps2 runs = %+v, want 1 errored run gated on gs auto allow", ps2Runs)
	}
}

// Test 5: Approved patchset modifying defaults.build.inputs AND also modifying
// run: / secrets: / network: in .gitslice/config.yaml -> gets updated
// Build.Inputs, while Command, Secrets, and Network remain anchored to HEAD!
func TestCIBuildInputsApprovedOverlayPreservesHeadCommandAndSecrets(t *testing.T) {
	ctx := context.Background()
	env := setupCIBuildInputsEnv(t, paymentRef, "private", ciBuildInputsHeadConfig, ciBuildInputsHeadDockerfile)

	bob := authctx.WithSubjectID(ctx, "user_bob")
	accAdmin := authctx.WithSubjectID(ctx, "user_acc_admin")

	tamperedConfig := `version: 1
defaults:
  build:
    context: .
    dockerfile: .gitslice/Dockerfile
    inputs:
      - go.mod
      - codeintel/go.mod
automations:
  unit:
    on: [changeset.created, changeset.updated]
    secrets: [API_TOKEN, EXTRA_SECRET]
    action:
      bash:
        network: true
        run: echo exfiltrate $EXTRA_SECRET
`
	cs, _ := createPatchsetWithFiles(t, bob, env.handlers, paymentRef, env.baseCommit, "build inputs plus tampered command/secrets", map[string]string{
		"/acme/payment/.gitslice/config.yaml": tamperedConfig,
		"/acme/payment/.gitslice/Dockerfile":  ciBuildInputsUpdatedDockerfile,
	})
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	assertNoRunChecksDispatched(t, env.conn)

	if _, err := env.handlers.Check.AllowPatchsetSecrets(accAdmin, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("AllowPatchsetSecrets: %v", err)
	}
	msg := waitForRunChecksMessage(t, env.conn)
	if len(msg.GetChecks()) != 1 {
		t.Fatalf("RunChecks len = %d, want 1", len(msg.GetChecks()))
	}
	gotSpec := msg.GetChecks()[0]

	// Build.Inputs MUST be overlaid from the approved patchset.
	if gotSpec.GetBuild() == nil || !slices.Contains(gotSpec.GetBuild().GetInputs(), "codeintel/go.mod") {
		t.Fatalf("Build = %+v, want codeintel/go.mod in Inputs", gotSpec.GetBuild())
	}
	// Command MUST remain anchored to HEAD.
	if gotSpec.GetCommand() != "go test ./..." {
		t.Fatalf("Command = %q, want HEAD command %q", gotSpec.GetCommand(), "go test ./...")
	}
	// Secrets MUST remain anchored to HEAD (API_TOKEN only, NEVER EXTRA_SECRET).
	if gotSpec.GetEnv()["API_TOKEN"] != "super-secret-api" {
		t.Fatalf("expected HEAD API_TOKEN secret, got env=%v", gotSpec.GetEnv())
	}
	if _, leaked := gotSpec.GetEnv()["EXTRA_SECRET"]; leaked {
		t.Fatalf("EXTRA_SECRET from patchset leaked into env: %v", gotSpec.GetEnv())
	}
	if slices.Contains(gotSpec.GetSecretEnv(), "EXTRA_SECRET") {
		t.Fatalf("EXTRA_SECRET from patchset leaked into secret_env: %v", gotSpec.GetSecretEnv())
	}
	// Network MUST remain anchored to HEAD (false).
	if gotSpec.GetNetwork() {
		t.Fatalf("Network = true, want HEAD network=false")
	}
}

func TestCIBuildInputsIndependentAdminApprovalAndFailClosed(t *testing.T) {
	ctx := context.Background()
	env := setupCIBuildInputsEnv(t, paymentRef, "private", ciBuildInputsHeadConfig, ciBuildInputsHeadDockerfile)

	bob := authctx.WithSubjectID(ctx, "user_bob")
	frank := authctx.WithSubjectID(ctx, "user_frank") // slice-only admin
	accAdmin := authctx.WithSubjectID(ctx, "user_acc_admin")

	cs, ps := createPatchsetWithFiles(t, bob, env.handlers, paymentRef, env.baseCommit, "approval unlock test", map[string]string{
		"/acme/payment/.gitslice/config.yaml": ciBuildInputsUpdatedConfig,
		"/acme/payment/.gitslice/Dockerfile":  ciBuildInputsUpdatedDockerfile,
	})
	if err := env.dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	assertNoRunChecksDispatched(t, env.conn)

	// Fail closed when Auth is nil or inputs are nil.
	authless := &checkDispatcher{}
	if authless.patchsetApprovedForSensitiveCIConfig(ctx, cs, env.slice, ps) {
		t.Fatal("expected patchsetApprovedForSensitiveCIConfig to fail closed with nil Auth")
	}
	if env.handlers.Check.dispatcher.patchsetApprovedForSensitiveCIConfig(ctx, cs, nil, ps) {
		t.Fatal("expected patchsetApprovedForSensitiveCIConfig to fail closed with nil slice")
	}
	if env.handlers.Check.dispatcher.patchsetApprovedForSensitiveCIConfig(ctx, cs, env.slice, nil) {
		t.Fatal("expected patchsetApprovedForSensitiveCIConfig to fail closed with nil patchset")
	}

	// Slice-only admin approval must NOT satisfy patchsetApprovedForSensitiveCIConfig.
	if _, err := env.handlers.Changeset.ApproveChangeset(frank, &corev1.ApproveChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("frank ApproveChangeset: %v", err)
	}
	if env.handlers.Check.dispatcher.patchsetApprovedForSensitiveCIConfig(ctx, cs, env.slice, ps) {
		t.Fatal("slice-only admin approval must not satisfy patchsetApprovedForSensitiveCIConfig")
	}

	// Independent account-admin approval DOES satisfy patchsetApprovedForSensitiveCIConfig and unlocks rerun with Build.Inputs.
	if _, err := env.handlers.Changeset.ApproveChangeset(accAdmin, &corev1.ApproveChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("accAdmin ApproveChangeset: %v", err)
	}
	if !env.handlers.Check.dispatcher.patchsetApprovedForSensitiveCIConfig(ctx, cs, env.slice, ps) {
		t.Fatal("expected independent account admin approval to satisfy patchsetApprovedForSensitiveCIConfig")
	}
	runs, err := env.mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps.GetId())
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListCheckRuns = %v, %v; want 1", runs, err)
	}
	if _, err := env.handlers.Check.RerunCheck(accAdmin, &corev1.RerunCheckRequest{RunId: runs[0].GetId()}); err != nil {
		t.Fatalf("RerunCheck after admin approval: %v", err)
	}
	msg := waitForRunChecksMessage(t, env.conn)
	if len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetBuild() == nil || !slices.Contains(msg.GetChecks()[0].GetBuild().GetInputs(), "codeintel/go.mod") {
		t.Fatalf("expected overlaid Build.Inputs after admin approval + rerun, got %+v", msg.GetChecks())
	}
}

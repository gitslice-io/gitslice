package automations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type stage4MemTree struct {
	mem  *memory.Stores
	data map[string]map[string][]byte // treeID -> canonicalPath -> bytes
}

func newStage4MemTree(mem *memory.Stores) *stage4MemTree {
	return &stage4MemTree{
		mem:  mem,
		data: map[string]map[string][]byte{},
	}
}

func (t *stage4MemTree) ReadFile(_ context.Context, rootTreeID, p string) ([]byte, error) {
	files := t.data[rootTreeID]
	if files == nil {
		return nil, ErrNotFound
	}
	b, ok := files[p]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), b...), nil
}

func (t *stage4MemTree) ListDir(_ context.Context, rootTreeID, dirPath string) ([]string, error) {
	files := t.data[rootTreeID]
	if files == nil {
		return nil, ErrNotFound
	}
	prefix := strings.TrimRight(dirPath, "/") + "/"
	var out []string
	for p := range files {
		if strings.HasPrefix(p, prefix) {
			rest := strings.TrimPrefix(p, prefix)
			if rest != "" && !strings.Contains(rest, "/") {
				out = append(out, p)
			}
		}
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

func (t *stage4MemTree) commitFiles(ctx context.Context, ref, commitID string, files map[string]string) (string, string) {
	entries := make([]storage.FileEntry, 0, len(files))
	blobMap := make(map[string][]byte, len(files))
	changed := make([]string, 0, len(files))
	for p, content := range files {
		b := []byte(content)
		blobMap[p] = b
		changed = append(changed, p)
		sum := sha256.Sum256(b)
		entries = append(entries, storage.FileEntry{
			Path:        p,
			ContentHash: "sha256:" + hex.EncodeToString(sum[:]),
			Mode:        0o100644,
			Size:        int64(len(b)),
		})
	}
	t.mem.PutCommitOnRef(ref, commitID, entries, changed)
	treeID, err := t.mem.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		panic(err)
	}
	t.data[treeID] = blobMap
	return commitID, treeID
}

func newStage4TestHarness(t *testing.T) (*memory.Stores, *stage4MemTree, *Engine) {
	t.Helper()
	mem := memory.New()
	mem.AddAccount("user_admin", "acme")
	tree := newStage4MemTree(mem)
	engine := NewEngine(Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Issues:      mem.Issues,
		Projectors:  mem.Projectors,
	}, Options{
		Tree: tree,
	})
	return mem, tree, engine
}

func TestStage4SliceBoundDispatchGrantsMovesDedupLagAndPinning(t *testing.T) {
	ctx := context.Background()
	mem, tree, engine := newStage4TestHarness(t)
	account := "acme"
	admin := "user_admin"

	// Create slices:
	//   acme/checkout: [/acme/services/checkout, /acme/lib/payments]
	//   acme/payments: [/acme/lib/payments] (overlaps checkout!)
	//   acme/web:      [/acme/web]
	//   acme/home:     [/acme]
	checkoutSlice, err := mem.Slices.Create(ctx, admin, &corev1.SliceRef{Account: account, Slice: "checkout"}, []string{"/acme/services/checkout", "/acme/lib/payments"}, "private", 0)
	if err != nil {
		t.Fatalf("create checkout slice: %v", err)
	}
	if _, err := mem.Slices.Create(ctx, admin, &corev1.SliceRef{Account: account, Slice: "payments"}, []string{"/acme/lib/payments"}, "private", 0); err != nil {
		t.Fatalf("create payments slice: %v", err)
	}
	if _, err := mem.Slices.Create(ctx, admin, &corev1.SliceRef{Account: account, Slice: "web"}, []string{"/acme/web"}, "private", 0); err != nil {
		t.Fatalf("create web slice: %v", err)
	}
	homeSlice, err := mem.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: "home"})
	if err != nil {
		t.Fatalf("resolve home slice: %v", err)
	}

	// Commit A:
	// - /acme/ops/.gitslice/workflows/deploy-priv.yaml (privileged: runs_on + secrets, bound to acme/checkout, account-relative globs)
	// - /acme/ops/.gitslice/workflows/notify-unpriv.yaml (unprivileged: no secrets, no runs_on, bound to acme/checkout)
	// - /acme/ops/.gitslice/workflows/filter-origin.yaml (bound to acme/checkout + filter.slices: [acme/checkout])
	// - /acme/.gitslice/workflows/root-web.yaml (lives at root /acme, bound to acme/web — must NOT fire on /acme/docs!)
	filesA := map[string]string{
		"/acme/ops/.gitslice/workflows/deploy-priv.yaml": `version: 1
slice: acme/checkout
on: [push]
paths:
  - services/checkout/**/*.go
  - lib/payments/*.go
secrets: [DEPLOY_KEY]
action:
  bash:
    runs_on: [prod-vm]
    run: "echo deploy-v1"
`,
		"/acme/ops/.gitslice/workflows/notify-unpriv.yaml": `version: 1
slice: acme/checkout
on: [push]
action:
  bash:
    run: "echo unpriv-v1"
`,
		"/acme/ops/.gitslice/workflows/filter-origin.yaml": `version: 1
slice: acme/checkout
on: [push]
filter:
  slices: [acme/checkout]
action:
  bash:
    run: "echo origin-filtered"
`,
		"/acme/.gitslice/workflows/root-web.yaml": `version: 1
slice: acme/web
on: [push]
action:
  bash:
    run: "echo web-only"
`,
		"/acme/services/checkout/main.go": "package main\n",
		"/acme/lib/payments/pay.go":       "package payments\n",
		"/acme/docs/readme.md":            "# docs\n",
	}
	commitA, treeA := tree.commitFiles(ctx, DefaultRef, "sha256:commit_a", filesA)

	// 1. Projection lag recovery: projector has NOT run yet (no checkpoint, empty catalog).
	// Push event on Commit A touching both /acme/services/checkout/main.go and /acme/lib/payments/pay.go
	// (2 roots + overlapping acme/payments slice) originating from acme/home:
	// - ops/notify-unpriv runs ONCE (deduplicated across multi-path + overlapping slices) and is QUEUED.
	// - ops/deploy-priv is discovered despite projection lag, but DENIED (errored) without admin grant!
	// - ops/filter-origin does NOT fire because originating slice is acme/home (not acme/checkout)!
	// - root-web does NOT fire because /acme/services/checkout is outside acme/web!
	evA := storage.Event{
		ID:           "ev_push_a",
		Kind:         storage.EventPush,
		TargetRef:    DefaultRef,
		CommitID:     commitA,
		SliceID:      homeSlice.GetId(),
		ChangedPaths: []string{"/acme/services/checkout/main.go", "/acme/lib/payments/pay.go", "/acme/docs/readme.md"},
	}
	if err := engine.FanOut(ctx, evA, storage.EventEntities{Slice: homeSlice}, nil); err != nil {
		t.Fatalf("FanOut(evA): %v", err)
	}
	runsA, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: account, Limit: 50})
	if err != nil {
		t.Fatalf("ListAutomationRuns: %v", err)
	}
	byID := map[string]storage.AutomationRun{}
	counts := map[string]int{}
	for _, r := range runsA {
		byID[r.AutomationID] = r
		counts[r.AutomationID]++
	}
	if counts["ops/notify-unpriv"] != 1 || byID["ops/notify-unpriv"].Status != storage.AutomationRunQueued {
		t.Fatalf("expected ops/notify-unpriv queued once, got count=%d run=%+v", counts["ops/notify-unpriv"], byID["ops/notify-unpriv"])
	}
	if counts["ops/deploy-priv"] != 1 || byID["ops/deploy-priv"].Status != storage.AutomationRunErrored || !strings.Contains(byID["ops/deploy-priv"].Error, "grant") {
		t.Fatalf("expected ops/deploy-priv errored without admin grant, got count=%d run=%+v", counts["ops/deploy-priv"], byID["ops/deploy-priv"])
	}
	if counts["ops/filter-origin"] != 0 {
		t.Fatalf("ops/filter-origin must respect filter.slices (origin acme/home != acme/checkout), got %d runs", counts["ops/filter-origin"])
	}
	if counts["root-web"] != 0 {
		t.Fatalf("root-web must enforce its acme/web binding even though /acme is an ancestor spine, got %d runs", counts["root-web"])
	}

	// 2. Grant admin approval for ops/deploy-priv at checkoutSlice v1 and verify push succeeds!
	normPrefixes, err := NormalizeSliceCheckoutPrefixes(account, checkoutSlice.GetDefinition().GetIncludedPaths())
	if err != nil {
		t.Fatalf("NormalizeSliceCheckoutPrefixes: %v", err)
	}
	scopeHash := ComputeCheckoutScopeHash(normPrefixes)
	if _, err := mem.Automations.UpsertAutomationSliceGrant(ctx, storage.AutomationSliceGrant{
		Account:            account,
		AutomationID:       "ops/deploy-checkout-ignored",
		DefiningFolder:     "/acme/ops",
		TargetSliceID:      checkoutSlice.GetId(),
		TargetSliceVersion: checkoutSlice.GetDefinition().GetVersion(),
		CheckoutScopeHash:  scopeHash,
		ApprovedBy:         admin,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Automations.UpsertAutomationSliceGrant(ctx, storage.AutomationSliceGrant{
		Account:            account,
		AutomationID:       "ops/deploy-priv",
		DefiningFolder:     "/acme/ops",
		TargetSliceID:      checkoutSlice.GetId(),
		TargetSliceVersion: checkoutSlice.GetDefinition().GetVersion(),
		CheckoutScopeHash:  scopeHash,
		ApprovedBy:         admin,
	}); err != nil {
		t.Fatal(err)
	}

	// Commit B modifies deploy-priv script to "echo deploy-v2" and advances ref head!
	filesB := map[string]string{}
	for k, v := range filesA {
		filesB[k] = v
	}
	filesB["/acme/ops/.gitslice/workflows/deploy-priv.yaml"] = strings.ReplaceAll(filesA["/acme/ops/.gitslice/workflows/deploy-priv.yaml"], "deploy-v1", "deploy-v2")
	commitB, _ := tree.commitFiles(ctx, DefaultRef, "sha256:commit_b", filesB)
	_ = commitB

	// 3. Pinned event-commit consistency: dispatch push event for Commit A AFTER ref head moved to Commit B!
	// Also test originating slice == acme/checkout so ops/filter-origin fires too.
	evPinned := storage.Event{
		ID:           "ev_push_pinned_a",
		Kind:         storage.EventPush,
		TargetRef:    DefaultRef,
		CommitID:     commitA,
		SliceID:      checkoutSlice.GetId(),
		ChangedPaths: []string{"/acme/services/checkout/main.go"},
	}
	if err := engine.FanOut(ctx, evPinned, storage.EventEntities{Slice: checkoutSlice}, nil); err != nil {
		t.Fatalf("FanOut(evPinned): %v", err)
	}
	var pinnedDeploy *storage.AutomationRun
	var originRun *storage.AutomationRun
	allRuns, _ := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: account, Limit: 50})
	for i := range allRuns {
		if allRuns[i].EventID == "ev_push_pinned_a.push" {
			if allRuns[i].AutomationID == "ops/deploy-priv" {
				pinnedDeploy = &allRuns[i]
			}
			if allRuns[i].AutomationID == "ops/filter-origin" {
				originRun = &allRuns[i]
			}
		}
	}
	if pinnedDeploy == nil || pinnedDeploy.Status != storage.AutomationRunQueued {
		t.Fatalf("expected ops/deploy-priv queued with grant, got %+v", pinnedDeploy)
	}
	if pinnedDeploy.DefinitionCommitID != commitA || pinnedDeploy.PinnedCommitID != commitA {
		t.Fatalf("expected definition & pinned commit = %s, got def=%s pinned=%s", commitA, pinnedDeploy.DefinitionCommitID, pinnedDeploy.PinnedCommitID)
	}
	var spec RunSpec
	if err := json.Unmarshal(pinnedDeploy.Spec, &spec); err != nil {
		t.Fatalf("unmarshal spec: %v", err)
	}
	if spec.Automation.Action.Bash == nil || !strings.Contains(spec.Automation.Action.Bash.Run, "deploy-v1") {
		t.Fatalf("expected pinned Commit A definition (deploy-v1), got %q", spec.Automation.Action.Bash.Run)
	}
	if originRun == nil || originRun.Status != storage.AutomationRunQueued {
		t.Fatalf("expected ops/filter-origin queued when originating slice is acme/checkout, got %+v", originRun)
	}

	// 4. Moves across slice boundaries (OldPath inside checkout, Path outside checkout in /acme/docs).
	csMove := &corev1.Changeset{
		Id:                "cs_move_out",
		AuthoringSlice:    homeSlice.GetRef(),
		TargetRef:         DefaultRef,
		CommitId:          commitA,
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id: "ps_1",
			FileEdits: []*corev1.FileEdit{{
				Op:      "move",
				OldPath: "/acme/services/checkout/old.go",
				Path:    "/acme/docs/moved.go",
			}},
		}},
	}
	evMove := storage.Event{
		ID:          "ev_move_out",
		Kind:        storage.EventChangesetSubmitted,
		TargetRef:   DefaultRef,
		CommitID:    commitA,
		ChangesetID: csMove.GetId(),
		PatchsetID:  "ps_1",
		SliceID:     homeSlice.GetId(),
	}
	if err := engine.FanOut(ctx, evMove, storage.EventEntities{Changeset: csMove, Slice: homeSlice}, nil); err != nil {
		t.Fatalf("FanOut(evMove): %v", err)
	}
	moveRuns, _ := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: account, AutomationID: "ops/deploy-priv", Limit: 50})
	foundMove := false
	for _, r := range moveRuns {
		if r.EventID == "ev_move_out.push" && r.Status == storage.AutomationRunQueued {
			foundMove = true
		}
	}
	if !foundMove {
		t.Fatalf("expected move out of slice boundary to match ops/deploy-priv via OldPath, runs=%+v", moveRuns)
	}

	// 5. Claim-time revalidation fails closed when slice expands included_paths (bumping version + scope hash),
	// when run spec JSON is malformed, or when Slices store is unavailable!
	if _, err := mem.Slices.UpdateDefinition(ctx, admin, checkoutSlice.GetId(), checkoutSlice.GetDefinitionHash(), &corev1.SliceDefinition{
		Visibility:    "private",
		IncludedPaths: []string{"/acme/services/checkout", "/acme/lib/payments", "/acme/secrets-extra"},
	}); err != nil {
		t.Fatalf("UpdateDefinition: %v", err)
	}
	if err := engine.ValidateSliceBindingForClaim(ctx, *pinnedDeploy); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("ValidateSliceBindingForClaim after slice expansion = %v, want ErrUnauthorized", err)
	}
	malformedRun := *pinnedDeploy
	malformedRun.Spec = []byte(`{not valid json`)
	if err := engine.ValidateSliceBindingForClaim(ctx, malformedRun); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("ValidateSliceBindingForClaim(malformed spec) = %v, want ErrUnauthorized", err)
	}
	noSlicesEngine := NewEngine(Stores{Automations: mem.Automations}, Options{})
	if err := noSlicesEngine.ValidateSliceBindingForClaim(ctx, *pinnedDeploy); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("ValidateSliceBindingForClaim(nil Slices store) = %v, want ErrUnauthorized", err)
	}
	badSpecRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:            account,
		AutomationID:       "ops/deploy-priv",
		Folder:             "/acme/ops",
		Action:             ActionBash,
		EventID:            "ev_malformed_spec_claim",
		EventKind:          EventPush,
		TargetSliceID:      checkoutSlice.GetId(),
		TargetSliceHandle:  "acme/checkout",
		TargetSliceVersion: 1,
		CheckoutScopeHash:  scopeHash,
		Spec:               []byte(`{bad json`),
		Payload:            []byte(`{}`),
	}})
	if err != nil || len(badSpecRuns) != 1 {
		t.Fatalf("CreateAutomationRuns(badSpec): %v", err)
	}
	if _, err := mem.Automations.ClaimAutomationRunForRunner(ctx, badSpecRuns[0].ID, time.Minute, "runner1"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("ClaimAutomationRunForRunner(malformed spec) = %v, want ErrUnauthorized", err)
	}
	if gotBad, _ := mem.Automations.GetAutomationRun(ctx, badSpecRuns[0].ID); gotBad == nil || gotBad.Status != storage.AutomationRunErrored {
		t.Fatalf("expected malformed-spec run marked errored on claim, got %+v", gotBad)
	}

	// 6. Feature flag GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS=0 cleanly disables off-spine binding dispatch,
	// rejects manual & scheduled slice-bound runs (never executing them unbound!), without breaking Stage 2 catalog reads!
	if err := engine.SyncFolderTriggersAtTreeRef(ctx, account, "/acme/ops", treeA, commitA, DefaultRef); err != nil {
		t.Fatalf("SyncFolderTriggersAtTreeRef: %v", err)
	}
	t.Setenv(EnvEnableSliceWorkflowBindings, "0")
	disabledEngine := NewEngine(Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Projectors:  mem.Projectors,
	}, Options{Tree: tree})
	if disabledEngine.SliceWorkflowBindingsEnabled() {
		t.Fatal("expected SliceWorkflowBindingsEnabled() == false when env=0")
	}
	evFlagOff := storage.Event{
		ID:           "ev_push_flag_off",
		Kind:         storage.EventPush,
		TargetRef:    DefaultRef,
		CommitID:     commitA,
		SliceID:      homeSlice.GetId(),
		ChangedPaths: []string{"/acme/services/checkout/main.go"},
	}
	if err := disabledEngine.FanOut(ctx, evFlagOff, storage.EventEntities{Slice: homeSlice}, nil); err != nil {
		t.Fatalf("FanOut(flagOff): %v", err)
	}
	flagOffRuns, _ := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: account, Limit: 100})
	for _, r := range flagOffRuns {
		if r.EventID == "ev_push_flag_off.push" {
			t.Fatalf("expected no off-spine slice-bound run when feature flag is off, got %+v", r)
		}
	}
	// Commit a manual+schedule slice-bound workflow on head and verify that with flag=0:
	// - PrepareManualRun returns ErrConflict (never executes unbound!)
	// - EventSchedule records an errored run (never queues unbound!)
	// - RerunWithActor on an earlier slice-bound run returns ErrConflict!
	schedFiles := map[string]string{
		"/acme/ops/.gitslice/workflows/nightly-bound.yaml": `version: 1
slice: acme/checkout
on: [schedule, manual]
schedule:
  cron: "0 3 * * *"
action:
  bash:
    run: "echo nightly"
`,
	}
	commitSched, _ := tree.commitFiles(ctx, DefaultRef, "commit_s4_sched", schedFiles)
	if _, err := disabledEngine.PrepareManualRun(ctx, ManualRunRequest{
		Account:      account,
		AutomationID: "ops/nightly-bound",
		Ref:          DefaultRef,
	}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("PrepareManualRun(flagOff) err = %v, want ErrConflict", err)
	}
	schedData2, _ := json.Marshal(scheduleEventData{Account: account, Folder: "/acme/ops", AutomationID: "ops/nightly-bound"})
	evSchedFlagOff2 := storage.Event{
		ID:        "ev_sched_flag_off_2",
		Kind:      storage.EventSchedule,
		TargetRef: DefaultRef,
		CommitID:  commitSched,
		Data:      string(schedData2),
	}
	if err := disabledEngine.FanOut(ctx, evSchedFlagOff2, storage.EventEntities{}, nil); err != nil {
		t.Fatalf("FanOut(schedFlagOff2): %v", err)
	}
	schedRuns, _ := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: account, AutomationID: "ops/nightly-bound", Limit: 10})
	if len(schedRuns) != 1 || schedRuns[0].Status != storage.AutomationRunErrored || !strings.Contains(schedRuns[0].Error, "disabled") {
		t.Fatalf("expected scheduled slice-bound run to error (not execute unbound) when flag=0, got %+v", schedRuns)
	}
	finishedBound := *pinnedDeploy
	finishedBound.Status = storage.AutomationRunSucceeded
	if _, rerr := disabledEngine.RerunWithActor(ctx, finishedBound, RerunOptions{}); !errors.Is(rerr, storage.ErrConflict) {
		t.Fatalf("RerunWithActor(flagOff) err = %v, want ErrConflict", rerr)
	}
	// Catalog reads still return the projected slice-bound definitions!
	catDefs, err := mem.Automations.ListAutomationDefinitions(ctx, storage.AutomationDefinitionFilter{Account: account})
	if err != nil || len(catDefs) == 0 {
		t.Fatalf("expected catalog reads intact with flag off, got defs=%+v err=%v", catDefs, err)
	}
}

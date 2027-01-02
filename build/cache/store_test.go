package cache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/graph"
)

func TestMemoryAndTieredStoreIsolationAndBackfill(t *testing.T) {
	l1 := NewMemoryStore()
	l2 := NewMemoryStore()
	tiered := NewTieredStore(l1, l2)

	mainRes := &graph.ActionResult{
		SchemaVersion:     graph.ActionResultSchemaVersion,
		ActionKey:         "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Target:            "//acme/pkg:test",
		Kind:              graph.KindTest,
		ExitCode:          0,
		InputCompleteness: graph.InputsToolchainStatic,
	}
	if err := l2.Put("main", mainRes); err != nil {
		t.Fatalf("l2.Put: %v", err)
	}

	// Reading via tiered hits L2 and backfills L1.
	got, ok := tiered.Lookup("draft:cs1", mainRes.ActionKey)
	if !ok || got.Target != mainRes.Target {
		t.Fatalf("expected L2 hit via draft fallback to main, got (%+v, %v)", got, ok)
	}
	if _, ok := l1.Lookup("draft:cs1", mainRes.ActionKey); !ok {
		t.Fatalf("expected L1 backfill after L2 hit")
	}

	// Draft scope must stay isolated from main and sibling drafts.
	draftRes := &graph.ActionResult{
		SchemaVersion:     graph.ActionResultSchemaVersion,
		ActionKey:         "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		Target:            "//acme/pkg:test",
		Kind:              graph.KindTest,
		ExitCode:          0,
		InputCompleteness: graph.InputsToolchainStatic,
	}
	if err := tiered.Put("draft:cs1", draftRes); err != nil {
		t.Fatalf("tiered.Put: %v", err)
	}
	if _, ok := tiered.Lookup("main", draftRes.ActionKey); ok {
		t.Fatalf("main scope must not see draft:cs1 entry")
	}
	if _, ok := tiered.Lookup("draft:cs2", draftRes.ActionKey); ok {
		t.Fatalf("draft:cs2 must not see draft:cs1 entry")
	}

	promoted, err := tiered.PromoteDraftToMain("draft:cs1")
	if err != nil || promoted == 0 {
		t.Fatalf("PromoteDraftToMain: promoted=%d err=%v", promoted, err)
	}
	if _, ok := tiered.Lookup("main", draftRes.ActionKey); !ok {
		t.Fatalf("expected main hit after PromoteDraftToMain")
	}
}

func TestDiskStorePruneAndLastReport(t *testing.T) {
	ds, err := OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDiskStore: %v", err)
	}
	res := &graph.ActionResult{
		SchemaVersion:     graph.ActionResultSchemaVersion,
		ActionKey:         "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Target:            "//acme/lib:vet",
		Kind:              graph.KindVet,
		ExitCode:          0,
		InputCompleteness: graph.InputsToolchainStatic,
		RawLog:            "ok",
	}
	if err := ds.Put("main", res); err != nil {
		t.Fatalf("ds.Put: %v", err)
	}
	if err := ds.SaveLastReport("/ws/alpha", "main", []byte(`{"ws":"alpha"}`)); err != nil {
		t.Fatalf("SaveLastReport alpha: %v", err)
	}
	if err := ds.SaveLastReport("/ws/beta", "main", []byte(`{"ws":"beta"}`)); err != nil {
		t.Fatalf("SaveLastReport beta: %v", err)
	}
	if raw, ok := ds.LoadLastReport("/ws/alpha", "main"); !ok || string(raw) != `{"ws":"alpha"}` {
		t.Fatalf("LoadLastReport alpha = (%q, %v)", string(raw), ok)
	}
	if raw, ok := ds.LoadLastReport("/ws/beta", "main"); !ok || string(raw) != `{"ws":"beta"}` {
		t.Fatalf("LoadLastReport beta = (%q, %v)", string(raw), ok)
	}
	if _, ok := ds.LoadLastReport("/ws/gamma", "main"); ok {
		t.Fatalf("unexpected last report for unrelated workspace")
	}
	pr, err := ds.Prune(0, false)
	if err != nil || pr.RemovedFiles == 0 {
		t.Fatalf("Prune(0): %+v err=%v", pr, err)
	}
	if _, ok := ds.LoadLastReport("/ws/alpha", "main"); ok {
		t.Fatalf("expected Prune(0) to clear workspace-namespaced last reports")
	}
}

func TestCacheBoundaryRejectsPartialAndUnverifiedPasses(t *testing.T) {
	ds, err := OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ms := NewMemoryStore()
	ts := NewTieredStore(NewMemoryStore(), NewMemoryStore())

	stores := []struct {
		name string
		s    Store
	}{
		{"disk", ds},
		{"memory", ms},
		{"tiered", ts},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			rejected := []*graph.ActionResult{
				{
					ActionKey:         "sha256:0001000100010001000100010001000100010001000100010001000100010001",
					Target:            "//acme/pkg:test",
					Kind:              graph.KindTest,
					ExitCode:          0,
					Coverage:          graph.CoveragePartial,
					Evidence:          graph.EvidenceExecuted,
					InputCompleteness: graph.InputsToolchainStatic,
				},
				{
					ActionKey:         "sha256:0002000200020002000200020002000200020002000200020002000200020002",
					Target:            "//acme/pkg:test",
					Kind:              graph.KindTest,
					ExitCode:          0,
					Coverage:          graph.CoverageFull,
					Evidence:          graph.EvidenceUnverified,
					InputCompleteness: graph.InputsToolchainStatic,
				},
				{
					ActionKey:         "sha256:0003000300030003000300030003000300030003000300030003000300030003",
					Target:            "//acme/pkg:test#TestA",
					Kind:              graph.KindTest,
					ExitCode:          0,
					IsTestCase:        true,
					InputCompleteness: graph.InputsToolchainStatic,
				},
				{
					ActionKey:         "sha256:0004000400040004000400040004000400040004000400040004000400040004",
					Target:            "//acme/pkg:test",
					Kind:              graph.KindTest,
					ExitCode:          0,
					Coverage:          graph.CoverageFull,
					Evidence:          graph.EvidenceVerifiedEquivalence,
					InputCompleteness: graph.InputsToolchainStatic,
					Provenance:        "definition-cutoff",
					// Missing BaselineActionKey
				},
				{
					ActionKey:         "sha256:0005000500050005000500050005000500050005000500050005000500050005",
					Target:            "//acme/pkg:test",
					Kind:              graph.KindTest,
					ExitCode:          0,
					InputCompleteness: graph.InputsToolchainStatic,
					Provenance:        "definition-cutoff",
					// Legacy definition-cutoff without BaselineActionKey
				},
				{
					ActionKey: "sha256:0008000800080008000800080008000800080008000800080008000800080008",
					Target:    "//acme/pkg:test",
					Kind:      graph.KindTest,
					ExitCode:  0,
					Coverage:  graph.CoverageFull,
					Evidence:  graph.EvidenceExecuted,
					// Missing InputCompleteness must fail closed
				},
				{
					ActionKey:         "sha256:0009000900090009000900090009000900090009000900090009000900090009",
					Target:            "//acme/pkg:test",
					Kind:              graph.KindTest,
					ExitCode:          0,
					Coverage:          graph.CoverageFull,
					Evidence:          graph.EvidenceExecuted,
					InputCompleteness: graph.InputCompleteness("unrecognized_policy"),
				},
			}
			for i, bad := range rejected {
				if err := tc.s.Put("main", bad); err == nil {
					t.Fatalf("case %d: expected Put to reject invalid full-action pass %+v", i, bad)
				}
			}
			if _, ok := tc.s.LatestPassing("main", "//acme/pkg:test"); ok {
				t.Fatalf("LatestPassing must remain empty after rejected puts")
			}

			// PutTestCase stores per-test entries without populating LatestPassing.
			perTest := &graph.ActionResult{
				ActionKey:         "sha256:0006000600060006000600060006000600060006000600060006000600060006",
				Target:            "//acme/pkg:test#TestA",
				Kind:              graph.KindTest,
				ExitCode:          0,
				Coverage:          graph.CoverageFull,
				Evidence:          graph.EvidenceExecuted,
				InputCompleteness: graph.InputsToolchainStatic,
			}
			if err := tc.s.PutTestCase("draft:cs1", perTest); err != nil {
				t.Fatalf("PutTestCase: %v", err)
			}
			if got, ok := tc.s.Lookup("draft:cs1", perTest.ActionKey); !ok || !got.IsTestCase {
				t.Fatalf("expected PutTestCase lookup hit with IsTestCase=true, got (%+v, %v)", got, ok)
			}
			if _, ok := tc.s.LatestPassing("draft:cs1", "//acme/pkg:test#TestA"); ok {
				t.Fatalf("PutTestCase must never populate LatestPassing")
			}

			// Verified equivalence WITH BaselineActionKey and explicit InputCompleteness is accepted.
			equiv := &graph.ActionResult{
				ActionKey:         "sha256:0007000700070007000700070007000700070007000700070007000700070007",
				Target:            "//acme/pkg:test",
				Kind:              graph.KindTest,
				ExitCode:          0,
				Coverage:          graph.CoverageFull,
				Evidence:          graph.EvidenceVerifiedEquivalence,
				InputCompleteness: graph.InputsToolchainStatic,
				BaselineActionKey: "sha256:9999999999999999999999999999999999999999999999999999999999999999",
				Provenance:        "definition-cutoff",
			}
			if err := tc.s.Put("main", equiv); err != nil {
				t.Fatalf("expected verified_equivalence with baseline to be accepted: %v", err)
			}
			if latest, ok := tc.s.LatestPassing("main", "//acme/pkg:test"); !ok || latest.ActionKey != equiv.ActionKey {
				t.Fatalf("expected LatestPassing to return verified_equivalence entry, got (%+v, %v)", latest, ok)
			}

			// Ownership round-trip with draft fallback to main.
			wantOwners := map[string][]string{"p/gone.go": {"//acme/p:test", "//acme/p:vet"}}
			if err := tc.s.SaveBaseOwnership("main", wantOwners); err != nil {
				t.Fatalf("SaveBaseOwnership: %v", err)
			}
			gotOwners := tc.s.LoadBaseOwnership("draft:cs1")
			if len(gotOwners["p/gone.go"]) != 2 {
				t.Fatalf("LoadBaseOwnership fallback to main failed: %+v", gotOwners)
			}
		})
	}
}

func TestPhase2CacheSecurityIsolationPruneAndBackfill(t *testing.T) {
	newStores := func(t *testing.T) []struct {
		name string
		s    Store
	} {
		t.Helper()
		ds, err := OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return []struct {
			name string
			s    Store
		}{
			{"disk", ds},
			{"memory", NewMemoryStore()},
		}
	}

	for _, tc := range newStores(t) {
		t.Run(tc.name+"/scoped_handles_and_traversal_and_injective_scopes", func(t *testing.T) {
			draftRes := &graph.ActionResult{
				ActionKey:         "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
				Target:            "//acme/a:test",
				Kind:              graph.KindTest,
				ExitCode:          0,
				InputCompleteness: graph.InputsToolchainStatic,
				RawLog:            "draft-secret-log",
			}
			if err := tc.s.Put("draft:a/b", draftRes); err != nil {
				t.Fatal(err)
			}
			handle := ActionHandle(draftRes.ActionKey)

			// main must NOT see draft handle.
			if _, ok := tc.s.LookupByHandleOrKey("main", handle); ok {
				t.Fatalf("main scope leaked draft handle %s", handle)
			}
			// Colliding-under-naive-underscore sibling scopes must stay isolated.
			for _, other := range []string{"draft:a_b", "draft:a:b"} {
				if _, ok := tc.s.Lookup(other, draftRes.ActionKey); ok {
					t.Fatalf("scope %q collided with draft:a/b on Lookup", other)
				}
				if _, ok := tc.s.LookupByHandleOrKey(other, handle); ok {
					t.Fatalf("scope %q collided with draft:a/b on handle lookup", other)
				}
			}
			// Path traversal handle must be rejected immediately.
			if _, ok := tc.s.LookupByHandleOrKey("main", "act_/../../../../etc/passwd"); ok {
				t.Fatal("path traversal handle must be rejected")
			}
			// Draft itself can resolve its own handle.
			if got, ok := tc.s.LookupByHandleOrKey("draft:a/b", handle); !ok || got.RawLog != "draft-secret-log" {
				t.Fatalf("draft scope failed to resolve own handle: (%+v, %v)", got, ok)
			}
		})

		t.Run(tc.name+"/prune_zero_clears_all_baselines_and_metadata", func(t *testing.T) {
			res := &graph.ActionResult{
				ActionKey:         "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
				Target:            "//acme/p:test",
				Kind:              graph.KindTest,
				ExitCode:          0,
				InputCompleteness: graph.InputsToolchainStatic,
			}
			if err := tc.s.Put("main", res); err != nil {
				t.Fatal(err)
			}
			tc.s.SetExportHash("p/p.go", "sha256:1111", "sha256:exp1")
			_ = tc.s.FlushExportCache()
			tc.s.SaveBaseFile("p/p.go", []byte("package p\n"))
			_ = tc.s.SaveBaseOwnership("main", map[string][]string{"p/p.go": {"//acme/p:test"}})
			_ = tc.s.SaveLastReport("/ws/prune", "main", []byte(`{"status":"passed"}`))

			if _, err := tc.s.Prune(0, false); err != nil {
				t.Fatalf("Prune(0): %v", err)
			}
			if _, ok := tc.s.LatestPassing("main", "//acme/p:test"); ok {
				t.Fatal("Prune(0) left LatestPassing baseline behind")
			}
			if _, ok := tc.s.LoadBaseFile("p/p.go"); ok {
				t.Fatal("Prune(0) left base_src file behind")
			}
			if owners := tc.s.LoadBaseOwnership("main"); len(owners) != 0 {
				t.Fatalf("Prune(0) left ownership map behind: %+v", owners)
			}
			if _, ok := tc.s.LoadLastReport("/ws/prune", "main"); ok {
				t.Fatal("Prune(0) left last report behind")
			}
			if _, ok := tc.s.GetExportHash("p/p.go", "sha256:1111"); ok {
				t.Fatal("Prune(0) left export hash behind")
			}
		})

		t.Run(tc.name+"/promote_draft_to_main_chronological_order", func(t *testing.T) {
			older := &graph.ActionResult{
				ActionKey:         "sha256:ffff000000000000000000000000000000000000000000000000000000000001",
				Target:            "//acme/order:test",
				Kind:              graph.KindTest,
				ExitCode:          0,
				InputCompleteness: graph.InputsToolchainStatic,
				CreatedAt:         "2027-01-01T00:00:01Z",
			}
			newer := &graph.ActionResult{
				ActionKey:         "sha256:0000000000000000000000000000000000000000000000000000000000000002",
				Target:            "//acme/order:test",
				Kind:              graph.KindTest,
				ExitCode:          0,
				InputCompleteness: graph.InputsToolchainStatic,
				CreatedAt:         "2027-01-01T00:00:02Z",
			}
			if err := tc.s.Put("draft:chrono", older); err != nil {
				t.Fatal(err)
			}
			if err := tc.s.Put("draft:chrono", newer); err != nil {
				t.Fatal(err)
			}
			if _, err := tc.s.PromoteDraftToMain("draft:chrono"); err != nil {
				t.Fatal(err)
			}
			latest, ok := tc.s.LatestPassing("main", "//acme/order:test")
			if !ok || latest.ActionKey != newer.ActionKey {
				t.Fatalf("expected newer entry %s to win LatestPassing after PromoteDraftToMain, got (%+v, %v)", newer.ActionKey, latest, ok)
			}
		})
	}

	t.Run("tiered_backfill_preserves_draft_latest_passing", func(t *testing.T) {
		l1 := NewMemoryStore()
		l2 := NewMemoryStore()
		tiered := NewTieredStore(l1, l2)

		mainRes := &graph.ActionResult{
			ActionKey:         "sha256:aaaa000000000000000000000000000000000000000000000000000000000001",
			Target:            "//acme/pkg:test",
			Kind:              graph.KindTest,
			ExitCode:          0,
			InputCompleteness: graph.InputsToolchainStatic,
		}
		draftRes := &graph.ActionResult{
			ActionKey:         "sha256:bbbb000000000000000000000000000000000000000000000000000000000002",
			Target:            "//acme/pkg:test",
			Kind:              graph.KindTest,
			ExitCode:          0,
			InputCompleteness: graph.InputsToolchainStatic,
		}
		if err := l2.Put("main", mainRes); err != nil {
			t.Fatal(err)
		}
		if err := l1.Put("draft:cs1", draftRes); err != nil {
			t.Fatal(err)
		}
		// Looking up mainRes under draft:cs1 hits L2 main and MUST backfill L1 under "main",
		// leaving L1's latest["draft:cs1"] pointing to draftRes.
		if _, ok := tiered.Lookup("draft:cs1", mainRes.ActionKey); !ok {
			t.Fatal("expected L2 hit for mainRes via draft:cs1")
		}
		gotLatest, ok := l1.LatestPassing("draft:cs1", "//acme/pkg:test")
		if !ok || gotLatest.ActionKey != draftRes.ActionKey {
			t.Fatalf("TieredStore backfill clobbered draft:cs1 LatestPassing: got %+v, want %s", gotLatest, draftRes.ActionKey)
		}
	})

	t.Run("memory_store_deep_copy_isolates_mutations", func(t *testing.T) {
		ms := NewMemoryStore()
		ki := &graph.ActionKeyInputs{
			Target:  "//acme/dc:test",
			Command: []string{"go", "test"},
			Env:     map[string]string{"NODE_ENV": "dev"},
		}
		res := &graph.ActionResult{
			ActionKey:         "sha256:cccc000000000000000000000000000000000000000000000000000000000003",
			Target:            "//acme/dc:test",
			Kind:              graph.KindTest,
			ExitCode:          0,
			InputCompleteness: graph.InputsToolchainStatic,
			DecisionChain:     []string{"step1"},
			KeyInputs:         ki,
		}
		if err := ms.Put("main", res); err != nil {
			t.Fatal(err)
		}
		res.DecisionChain[0] = "mutated"
		res.KeyInputs.Env["NODE_ENV"] = "mutated"
		got, ok := ms.Lookup("main", res.ActionKey)
		if !ok || got.DecisionChain[0] != "step1" || got.KeyInputs.Env["NODE_ENV"] != "dev" {
			t.Fatalf("MemoryStore shallow-copied ActionResult: got %+v", got)
		}
	})
}

func TestDiskStoreArtifactBundleAndPrune(t *testing.T) {
	ds, err := OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res := &graph.ActionResult{
		SchemaVersion:           graph.ActionResultSchemaVersion,
		ActionKey:               "sha256:dddd000000000000000000000000000000000000000000000000000000000004",
		Target:                  "//acme/pkg:test",
		Kind:                    graph.KindTest,
		ExitCode:                0,
		DurationMs:              42,
		Coverage:                graph.CoverageFull,
		Evidence:                graph.EvidenceExecuted,
		InputCompleteness:       graph.InputsToolchainAndTraced,
		ReuseCode:               "executed_verified",
		ReuseReason:             "executed with complete live OS trace",
		RawLog:                  "=== RUN TestOne\n--- PASS: TestOne (0.00s)\nPASS\n",
		DiagnosticsJSON:         []byte(`[{"severity":"warning","file":"pkg/a.go","start_line":3,"message":"unused"}]`),
		TestResultsJSON:         []byte(`[{"name":"TestOne","status":"pass","duration_ms":2}]`),
		ObservedReads:           []graph.FileDigest{{Path: "runtime/cfg.txt", SHA256: "abc123"}},
		ObservedNegativeLookups: []string{"absent:runtime/override.txt"},
		KeyInputs: &graph.ActionKeyInputs{
			Target:          "//acme/pkg:test",
			ToolchainDigest: "go:1.24",
			Platform:        "linux/amd64",
			Command:         []string{"go", "test", "-json", "-count=1", "./pkg"},
			Env:             map[string]string{"GOWORK": "off"},
		},
	}
	// Unversioned traced result (TracePolicyVersion == 0) MUST be rejected on write.
	if err := ds.Put("draft:cs1", res); err == nil {
		t.Fatalf("expected Put to reject unversioned traced ActionResult")
	}
	res.TracePolicyVersion = graph.CurrentTracePolicyVersion
	if err := ds.Put("draft:cs1", res); err != nil {
		t.Fatalf("Put: %v", err)
	}
	handle := ActionHandle(res.ActionKey)
	dirByHandle, ok := ds.ArtifactDir("draft:cs1", handle)
	if !ok {
		t.Fatalf("expected ArtifactDir by handle %s", handle)
	}
	dirByTarget, ok := ds.ArtifactDir("draft:cs1", res.Target)
	if !ok || dirByTarget != dirByHandle {
		t.Fatalf("expected ArtifactDir by target to match handle: %q vs %q", dirByTarget, dirByHandle)
	}
	for _, fname := range []string{"SUMMARY.md", "output.log", "action.json", "inputs.json", "trace.json", "diagnostics.json", "tests.json"} {
		p := filepath.Join(dirByHandle, fname)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected bundle file %s: %v", fname, err)
		}
	}
	summaryBytes, err := os.ReadFile(filepath.Join(dirByHandle, "SUMMARY.md"))
	if err != nil {
		t.Fatal(err)
	}
	summary := string(summaryBytes)
	for _, want := range []string{"//acme/pkg:test", "PASS", "executed_verified", "runtime/cfg.txt", "absent:runtime/override.txt"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("SUMMARY.md missing %q:\n%s", want, summary)
		}
	}

	// Failing action bundle can be written via WriteArtifactBundle without polluting LatestPassing.
	failRes := &graph.ActionResult{
		SchemaVersion: graph.ActionResultSchemaVersion,
		ActionKey:     "sha256:eeee000000000000000000000000000000000000000000000000000000000005",
		Target:        "//acme/fail:test",
		Kind:          graph.KindTest,
		ExitCode:      1,
		RawLog:        "FAIL TestBroken\n",
	}
	failDir, err := ds.WriteArtifactBundle("draft:cs1", failRes)
	if err != nil || failDir == "" {
		t.Fatalf("WriteArtifactBundle(fail): dir=%q err=%v", failDir, err)
	}
	if _, ok := ds.LatestPassing("draft:cs1", failRes.Target); ok {
		t.Fatalf("WriteArtifactBundle must not populate LatestPassing")
	}

	// Prune(0) removes artifact bundles cleanly.
	if _, err := ds.Prune(0, false); err != nil {
		t.Fatalf("Prune(0): %v", err)
	}
	if _, ok := ds.ArtifactDir("draft:cs1", handle); ok {
		t.Fatalf("expected Prune(0) to clear artifact bundles")
	}
}

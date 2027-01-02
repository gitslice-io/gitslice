package graph

import (
	"strings"
	"testing"
)

type memCache map[string]*ActionResult

func (m memCache) Lookup(scope, key string) (*ActionResult, bool) {
	if r, ok := m[scope+"|"+key]; ok {
		return r, true
	}
	if scope != "main" {
		if r, ok := m["main|"+key]; ok {
			return r, true
		}
	}
	return nil, false
}

func TestParseAddressAndPatterns(t *testing.T) {
	a, err := ParseAddress("//acme/services/billing:test", "fallback", "")
	if err != nil {
		t.Fatalf("ParseAddress: %v", err)
	}
	if a.Canonical() != "//acme/services/billing:test" {
		t.Fatalf("got %q", a.Canonical())
	}
	rel, err := ParseAddress(":compile", "acme", "services/billing")
	if err != nil {
		t.Fatalf("ParseAddress rel: %v", err)
	}
	if rel.Canonical() != "//acme/services/billing:compile" {
		t.Fatalf("got %q", rel.Canonical())
	}
	if !a.MatchesPattern("//acme/services/...", "acme") {
		t.Fatal("expected subtree pattern match")
	}
	if !a.MatchesPattern(":test", "acme") {
		t.Fatal("expected target-name pattern match")
	}
	if a.MatchesPattern("//other/services/...", "acme") {
		t.Fatal("unexpected cross-account match")
	}
	if _, err := ParseAddress("//acme/../escape:test", "acme", ""); err == nil {
		t.Fatal("expected traversal rejection")
	}
}

func TestGraphCycleDetectionAndTopoSort(t *testing.T) {
	g := NewGraph("acme")
	_ = g.AddTarget(&Target{Address: "//acme/a:compile", Kind: KindCompile, Deps: []string{"//acme/b:compile"}})
	_ = g.AddTarget(&Target{Address: "//acme/b:compile", Kind: KindCompile, Deps: []string{"//acme/a:compile"}})
	if err := g.Validate(); err == nil {
		t.Fatal("expected cycle error")
	}
}

func TestPlanBuildEarlyCutoffAndDraftIsolation(t *testing.T) {
	g := NewGraph("acme")
	mustAdd := func(tgt *Target) {
		t.Helper()
		if err := g.AddTarget(tgt); err != nil {
			t.Fatalf("AddTarget(%s): %v", tgt.Address, err)
		}
	}
	mustAdd(&Target{
		Address:           "//acme/lib:vet",
		Kind:              KindVet,
		Dir:               "lib",
		Inputs:            []string{"lib/lib.go"},
		Command:           []string{"go", "vet", "./lib"},
		Toolchain:         "go1.24",
		InputCompleteness: InputsToolchainStatic,
		EarlyCutoff:       true,
	})
	mustAdd(&Target{
		Address:           "//acme/app:vet",
		Kind:              KindVet,
		Dir:               "app",
		Deps:              []string{"//acme/lib:vet"},
		Inputs:            []string{"app/app.go"},
		Command:           []string{"go", "vet", "./app"},
		Toolchain:         "go1.24",
		InputCompleteness: InputsToolchainStatic,
		EarlyCutoff:       true,
	})
	mustAdd(&Target{
		Address:           "//acme/app:test",
		Kind:              KindTest,
		Dir:               "app",
		RuntimeDeps:       []string{"//acme/lib:vet"},
		Inputs:            []string{"app/app.go", "app/app_test.go"},
		Command:           []string{"go", "test", "./app"},
		Toolchain:         "go1.24",
		InputCompleteness: InputsToolchainStatic,
	})
	mustAdd(&Target{
		Address:           "//acme/unrelated:vet",
		Kind:              KindVet,
		Dir:               "unrelated",
		Inputs:            []string{"unrelated/u.go"},
		Command:           []string{"go", "vet", "./unrelated"},
		Toolchain:         "go1.24",
		InputCompleteness: InputsToolchainStatic,
		EarlyCutoff:       true,
	})

	cache := memCache{}
	baseFiles := map[string]FileDigest{
		"lib/lib.go":      {Path: "lib/lib.go", SHA256: "sha256:lib-v1", Mode: 0o644},
		"app/app.go":      {Path: "app/app.go", SHA256: "sha256:app-v1", Mode: 0o644},
		"app/app_test.go": {Path: "app/app_test.go", SHA256: "sha256:apptest-v1", Mode: 0o644},
		"unrelated/u.go":  {Path: "unrelated/u.go", SHA256: "sha256:u-v1", Mode: 0o644},
	}
	baseExports := map[string]string{
		"//acme/lib:vet":       "sha256:lib-api-v1",
		"//acme/app:vet":       "sha256:app-api-v1",
		"//acme/unrelated:vet": "sha256:u-api-v1",
	}

	// 1. Seed main cache with base build results.
	plan0, err := PlanBuild(g, PlanOptions{
		Scope:            "main",
		Platform:         "linux/amd64",
		ToolchainDigests: map[string]string{"go1.24": "sha256:tc1"},
		FileDigests:      baseFiles,
		ExportHashes:     baseExports,
		EarlyCutoff:      true,
		Cache:            cache,
	})
	if err != nil {
		t.Fatalf("PlanBuild base: %v", err)
	}
	if plan0.Summary.ToExecute != 4 {
		t.Fatalf("expected 4 misses on cold cache, got %+v", plan0.Summary)
	}
	for _, a := range plan0.Actions {
		cache["main|"+a.ActionKey] = &ActionResult{
			ActionKey:         a.ActionKey,
			Target:            a.Target.Address,
			ExitCode:          0,
			InputCompleteness: InputsToolchainStatic,
		}
	}

	// 2. Internal-only edit to lib/lib.go: file hash changes, export hash stays identical.
	editedFiles := map[string]FileDigest{}
	for k, v := range baseFiles {
		editedFiles[k] = v
	}
	editedFiles["lib/lib.go"] = FileDigest{Path: "lib/lib.go", SHA256: "sha256:lib-v2-internal", Mode: 0o644}

	plan1, err := PlanBuild(g, PlanOptions{
		Scope:            "draft:cs_123",
		Platform:         "linux/amd64",
		ToolchainDigests: map[string]string{"go1.24": "sha256:tc1"},
		FileDigests:      editedFiles,
		ExportHashes:     baseExports, // same public API!
		BaseExportHashes: baseExports,
		ChangedPaths:     []string{"lib/lib.go"},
		EarlyCutoff:      true,
		Cache:            cache,
	})
	if err != nil {
		t.Fatalf("PlanBuild internal edit: %v", err)
	}
	if got := plan1.ByAddr["//acme/lib:vet"].Status; got != StatusMiss {
		t.Fatalf("lib:vet status = %s, want miss", got)
	}
	if got := plan1.ByAddr["//acme/app:vet"].Status; got != StatusEarlyCutoff {
		t.Fatalf("app:vet status = %s, want early_cutoff", got)
	}
	if got := plan1.ByAddr["//acme/app:test"].Status; got != StatusMiss {
		t.Fatalf("app:test status = %s, want miss (runtime dep changed)", got)
	}
	if got := plan1.ByAddr["//acme/unrelated:vet"].Status; got != StatusCached {
		t.Fatalf("unrelated:vet status = %s, want cached", got)
	}

	// 3. Exported API edit to lib/lib.go: app:vet MUST miss now.
	apiChangedExports := map[string]string{
		"//acme/lib:vet":       "sha256:lib-api-v2",
		"//acme/app:vet":       "sha256:app-api-v1",
		"//acme/unrelated:vet": "sha256:u-api-v1",
	}
	plan2, err := PlanBuild(g, PlanOptions{
		Scope:            "draft:cs_123",
		Platform:         "linux/amd64",
		ToolchainDigests: map[string]string{"go1.24": "sha256:tc1"},
		FileDigests:      editedFiles,
		ExportHashes:     apiChangedExports,
		BaseExportHashes: baseExports,
		ChangedPaths:     []string{"lib/lib.go"},
		EarlyCutoff:      true,
		Cache:            cache,
	})
	if err != nil {
		t.Fatalf("PlanBuild API edit: %v", err)
	}
	if got := plan2.ByAddr["//acme/app:vet"].Status; got != StatusMiss {
		t.Fatalf("app:vet status on API change = %s, want miss", got)
	}

	// 4. Verify input diff explainer identifies the exact export hash diff.
	diffs := DiffActionKeyInputs(plan0.ByAddr["//acme/app:vet"].KeyInputs, plan2.ByAddr["//acme/app:vet"].KeyInputs)
	if len(diffs) != 1 || diffs[0].Category != "dep" || diffs[0].Key != "//acme/lib:vet" {
		t.Fatalf("unexpected diffs: %+v", diffs)
	}
}

func TestPlanBuildDirectOnlyVsTransitive(t *testing.T) {
	g := NewGraph("acme")
	mustAdd := func(tgt *Target) {
		t.Helper()
		if err := g.AddTarget(tgt); err != nil {
			t.Fatalf("AddTarget(%s): %v", tgt.Address, err)
		}
	}
	mustAdd(&Target{
		Address:     "//acme/lib:vet",
		Kind:        KindVet,
		Dir:         "lib",
		Inputs:      []string{"lib/lib.go"},
		Command:     []string{"go", "vet", "./lib"},
		Toolchain:   "go1.24",
		EarlyCutoff: true,
	})
	mustAdd(&Target{
		Address:   "//acme/lib:test",
		Kind:      KindTest,
		Dir:       "lib",
		Inputs:    []string{"lib/lib.go", "lib/lib_test.go"},
		Command:   []string{"go", "test", "./lib"},
		Toolchain: "go1.24",
	})
	mustAdd(&Target{
		Address:     "//acme/app:vet",
		Kind:        KindVet,
		Dir:         "app",
		Deps:        []string{"//acme/lib:vet"},
		Inputs:      []string{"app/app.go"},
		Command:     []string{"go", "vet", "./app"},
		Toolchain:   "go1.24",
		EarlyCutoff: true,
	})
	mustAdd(&Target{
		Address:     "//acme/app:test",
		Kind:        KindTest,
		Dir:         "app",
		RuntimeDeps: []string{"//acme/lib:vet"},
		Inputs:      []string{"app/app.go", "app/app_test.go"},
		Command:     []string{"go", "test", "./app"},
		Toolchain:   "go1.24",
	})
	mustAdd(&Target{
		Address:     "//acme/top:vet",
		Kind:        KindVet,
		Dir:         "top",
		Deps:        []string{"//acme/app:vet"},
		Inputs:      []string{"top/top.go"},
		Command:     []string{"go", "vet", "./top"},
		Toolchain:   "go1.24",
		EarlyCutoff: true,
	})
	mustAdd(&Target{
		Address:     "//acme/top:test",
		Kind:        KindTest,
		Dir:         "top",
		RuntimeDeps: []string{"//acme/app:vet", "//acme/lib:vet"},
		Inputs:      []string{"top/top.go", "top/top_test.go"},
		Command:     []string{"go", "test", "./top"},
		Toolchain:   "go1.24",
	})

	files := map[string]FileDigest{
		"lib/lib.go":      {Path: "lib/lib.go", SHA256: "sha256:l1"},
		"lib/lib_test.go": {Path: "lib/lib_test.go", SHA256: "sha256:lt1"},
		"app/app.go":      {Path: "app/app.go", SHA256: "sha256:a1"},
		"app/app_test.go": {Path: "app/app_test.go", SHA256: "sha256:at1"},
		"top/top.go":      {Path: "top/top.go", SHA256: "sha256:t1"},
		"top/top_test.go": {Path: "top/top_test.go", SHA256: "sha256:tt1"},
	}

	directPlan, err := PlanBuild(g, PlanOptions{
		Platform:     "linux/amd64",
		FileDigests:  files,
		ChangedPaths: []string{"lib/lib.go"},
		AffectedOnly: true,
		DirectOnly:   true,
		EarlyCutoff:  true,
	})
	if err != nil {
		t.Fatalf("PlanBuild DirectOnly: %v", err)
	}
	if directPlan.Summary.Selected != 3 {
		t.Fatalf("DirectOnly selected = %d, want 3 (lib:vet, lib:test, app:vet)", directPlan.Summary.Selected)
	}
	for _, want := range []string{"//acme/lib:vet", "//acme/lib:test", "//acme/app:vet"} {
		if pa := directPlan.ByAddr[want]; pa == nil || pa.Status == StatusSkipped {
			t.Fatalf("DirectOnly expected %s to be selected, got %+v", want, pa)
		}
	}
	for _, notWant := range []string{"//acme/app:test", "//acme/top:vet", "//acme/top:test"} {
		if pa := directPlan.ByAddr[notWant]; pa != nil && pa.Status != StatusSkipped {
			t.Fatalf("DirectOnly expected %s not selected, got %+v", notWant, pa)
		}
	}

	fullPlan, err := PlanBuild(g, PlanOptions{
		Platform:     "linux/amd64",
		FileDigests:  files,
		ChangedPaths: []string{"lib/lib.go"},
		AffectedOnly: true,
		DirectOnly:   false,
		EarlyCutoff:  true,
	})
	if err != nil {
		t.Fatalf("PlanBuild transitive: %v", err)
	}
	if fullPlan.Summary.Selected != 6 {
		t.Fatalf("Transitive selected = %d, want 6", fullPlan.Summary.Selected)
	}
}

func TestPhase2GraphAndPlanSoundnessFixes(t *testing.T) {
	t.Run("bare_account_dir_patterns_and_unmatched_pattern_error", func(t *testing.T) {
		a, err := ParseAddress("//acme/services/billing:test", "acme", "")
		if err != nil {
			t.Fatal(err)
		}
		if !a.MatchesPattern("//acme/services/billing", "acme") {
			t.Fatal("expected bare //acme/services/billing to match")
		}
		if !a.MatchesPattern("//acme/services", "acme") {
			t.Fatal("expected bare //acme/services to match child dir")
		}
		if !a.MatchesPattern("//acme", "acme") {
			t.Fatal("expected bare //acme to match all targets in account")
		}
		if a.MatchesPattern("//other/services/billing", "acme") {
			t.Fatal("unexpected cross-account match for bare selector")
		}

		g := NewGraph("acme")
		_ = g.AddTarget(&Target{Address: "//acme/p:vet", Kind: KindVet, Dir: "p", Inputs: []string{"p/p.go"}})
		if _, err := PlanBuild(g, PlanOptions{Patterns: []string{"//acme/nonexistent"}}); err == nil {
			t.Fatal("expected error when explicit pattern matches 0 targets")
		}
	})

	t.Run("secrets_default_cache_mode_none_validates_cleanly", func(t *testing.T) {
		g := NewGraph("acme")
		if err := g.AddTarget(&Target{
			Address: "//acme/sec:test",
			Kind:    KindTest,
			Dir:     "sec",
			Secrets: []string{"API_TOKEN"},
		}); err != nil {
			t.Fatalf("AddTarget with Secrets and default CacheMode failed: %v", err)
		}
		if got := g.Targets["//acme/sec:test"].CacheMode; got != CacheNone {
			t.Fatalf("expected CacheNone default for Secrets target, got %q", got)
		}
		if err := g.Validate(); err != nil {
			t.Fatalf("Validate failed for Secrets target with default CacheMode: %v", err)
		}
		if err := g.AddTarget(&Target{
			Address:   "//acme/sec2:test",
			Kind:      KindTest,
			Dir:       "sec2",
			Secrets:   []string{"API_TOKEN"},
			CacheMode: CacheStrict,
		}); err == nil {
			t.Fatal("expected explicit CacheStrict + Secrets to be rejected")
		}
	})

	t.Run("transitive_A_B_C_export_surface_invalidation", func(t *testing.T) {
		g := NewGraph("acme")
		_ = g.AddTarget(&Target{Address: "//acme/c:vet", Kind: KindVet, Dir: "c", Inputs: []string{"c/c.go"}, EarlyCutoff: true})
		_ = g.AddTarget(&Target{Address: "//acme/b:vet", Kind: KindVet, Dir: "b", Deps: []string{"//acme/c:vet"}, Inputs: []string{"b/b.go"}, EarlyCutoff: true})
		_ = g.AddTarget(&Target{Address: "//acme/a:vet", Kind: KindVet, Dir: "a", Deps: []string{"//acme/b:vet"}, Inputs: []string{"a/a.go"}, EarlyCutoff: true})

		cache := memCache{}
		files := map[string]FileDigest{
			"c/c.go": {Path: "c/c.go", SHA256: "sha256:c1"},
			"b/b.go": {Path: "b/b.go", SHA256: "sha256:b1"},
			"a/a.go": {Path: "a/a.go", SHA256: "sha256:a1"},
		}
		expV1 := map[string]string{
			"//acme/c:vet": "sha256:c-api-v1",
			"//acme/b:vet": "sha256:b-api-v1",
			"//acme/a:vet": "sha256:a-api-v1",
		}
		p0, err := PlanBuild(g, PlanOptions{
			Scope:        "main",
			Platform:     "linux/amd64",
			FileDigests:  files,
			ExportHashes: expV1,
			EarlyCutoff:  true,
			Cache:        cache,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, pa := range p0.Actions {
			cache["main|"+pa.ActionKey] = &ActionResult{ActionKey: pa.ActionKey, Target: pa.Target.Address, ExitCode: 0}
		}

		// C's exported API changes (c-api-v1 -> c-api-v2), while B's own syntax/export stays b-api-v1.
		filesV2 := map[string]FileDigest{
			"c/c.go": {Path: "c/c.go", SHA256: "sha256:c2"},
			"b/b.go": {Path: "b/b.go", SHA256: "sha256:b1"},
			"a/a.go": {Path: "a/a.go", SHA256: "sha256:a1"},
		}
		expV2 := map[string]string{
			"//acme/c:vet": "sha256:c-api-v2",
			"//acme/b:vet": "sha256:b-api-v1",
			"//acme/a:vet": "sha256:a-api-v1",
		}
		p1, err := PlanBuild(g, PlanOptions{
			Scope:            "draft:abc",
			Platform:         "linux/amd64",
			FileDigests:      filesV2,
			ExportHashes:     expV2,
			BaseExportHashes: expV1,
			ChangedPaths:     []string{"c/c.go"},
			EarlyCutoff:      true,
			Cache:            cache,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := p1.ByAddr["//acme/a:vet"].Status; got != StatusMiss {
			t.Fatalf("A:vet MUST miss when transitive C export surface changes (even if B own export is unchanged), got %s", got)
		}
	})

	t.Run("cached_upstream_preserves_impactedBy_and_unverified_diff_widens", func(t *testing.T) {
		g := NewGraph("acme")
		_ = g.AddTarget(&Target{Address: "//acme/b:vet", Kind: KindVet, Dir: "b", Inputs: []string{"b/b.go"}, InputCompleteness: InputsToolchainStatic})
		_ = g.AddTarget(&Target{Address: "//acme/a:test", Kind: KindTest, Dir: "a", Deps: []string{"//acme/b:vet"}, Inputs: []string{"a/a_test.go"}, InputCompleteness: InputsToolchainStatic})

		files := map[string]FileDigest{
			"b/b.go":      {Path: "b/b.go", SHA256: "sha256:b2"},
			"a/a_test.go": {Path: "a/a_test.go", SHA256: "sha256:a1"},
		}
		// Seed b:vet as cached already; a:test must STILL report b:vet in ImpactedBy.
		cache := memCache{}
		pCold, err := PlanBuild(g, PlanOptions{Scope: "draft:cs", Platform: "linux/amd64", FileDigests: files, ChangedPaths: []string{"b/b.go"}, DiffVerified: true})
		if err != nil {
			t.Fatal(err)
		}
		bPA := pCold.ByAddr["//acme/b:vet"]
		cache["draft:cs|"+bPA.ActionKey] = &ActionResult{ActionKey: bPA.ActionKey, Target: bPA.Target.Address, ExitCode: 0, InputCompleteness: InputsToolchainStatic}

		pWarm, err := PlanBuild(g, PlanOptions{Scope: "draft:cs", Platform: "linux/amd64", FileDigests: files, ChangedPaths: []string{"b/b.go"}, DiffVerified: true, Cache: cache})
		if err != nil {
			t.Fatal(err)
		}
		if pWarm.ByAddr["//acme/b:vet"].Status != StatusCached {
			t.Fatalf("expected b:vet cached, got %s", pWarm.ByAddr["//acme/b:vet"].Status)
		}
		found := false
		for _, imp := range pWarm.ByAddr["//acme/a:test"].ImpactedBy {
			if imp == "//acme/b:vet" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected cached upstream //acme/b:vet in a:test ImpactedBy, got %v", pWarm.ByAddr["//acme/a:test"].ImpactedBy)
		}

		// Unverified diff + empty ChangedPaths in AffectedOnly MUST widen to all targets.
		pWiden, err := PlanBuild(g, PlanOptions{
			Scope:        "main",
			Platform:     "linux/amd64",
			FileDigests:  files,
			AffectedOnly: true,
			DiffVerified: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !pWiden.Widened || pWiden.Summary.Selected != 2 {
			t.Fatalf("expected unverified diff with no ChangedPaths to widen to 2 targets, got widened=%v summary=%+v", pWiden.Widened, pWiden.Summary)
		}
	})

	t.Run("nocache_preserves_drift_detection_and_lib_dep_drift_and_cold_strict_monotonicity", func(t *testing.T) {
		g := NewGraph("acme")
		_ = g.AddTarget(&Target{Address: "//acme/a:test", Kind: KindTest, Dir: "a", Inputs: []string{"a/a_test.go"}})
		_ = g.AddTarget(&Target{Address: "//acme/c:vet", Kind: KindVet, Dir: "c", Inputs: []string{"c/c.go"}})
		_ = g.AddTarget(&Target{Address: "//acme/b:test", Kind: KindTest, Dir: "b", RuntimeDeps: []string{"//acme/c:vet"}, Inputs: []string{"b/b_test.go"}})

		filesV1 := map[string]FileDigest{
			"a/a_test.go": {Path: "a/a_test.go", SHA256: "sha256:a1"},
			"c/c.go":      {Path: "c/c.go", SHA256: "sha256:c1"},
			"b/b_test.go": {Path: "b/b_test.go", SHA256: "sha256:b1"},
		}
		store := memCacheWithLatest{
			byKey:  map[string]*ActionResult{},
			latest: map[string]*ActionResult{},
		}
		// 1. Cold-cache strict monotonicity (#25.3): even when a/a_test.go is dirty,
		// unverified b:test and c:vet MUST widen under Strict=true, AffectedOnly=true!
		pColdStrict, err := PlanBuild(g, PlanOptions{
			Scope:        "main",
			Platform:     "linux/amd64",
			FileDigests:  filesV1,
			ChangedPaths: []string{"a/a_test.go"},
			AffectedOnly: true,
			Strict:       true,
			DiffVerified: true,
			Cache:        store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !pColdStrict.Widened || pColdStrict.Summary.Selected != 3 {
			t.Fatalf("cold-cache strict AffectedOnly must widen to all 3 unverified targets, got widened=%v summary=%+v", pColdStrict.Widened, pColdStrict.Summary)
		}

		// Seed verified strict passing baselines for all 3 targets.
		pSeed, err := PlanBuild(g, PlanOptions{
			Scope:       "main",
			Platform:    "linux/amd64",
			FileDigests: filesV1,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, pa := range pSeed.Actions {
			ki := pa.KeyInputs
			res := &ActionResult{
				ActionKey:  pa.ActionKey,
				Target:     pa.Target.Address,
				Kind:       pa.Target.Kind,
				ExitCode:   0,
				Coverage:   CoverageFull,
				Evidence:   EvidenceExecuted,
				Provenance: "local",
				KeyInputs:  &ki,
			}
			store.byKey["main|"+pa.ActionKey] = res
			store.latest["main|"+pa.Target.Address] = res
		}

		// 2. Mutate c/c.go OUTSIDE VCS diff (e.g. gitignored or HEAD drift) while a/a_test.go is dirty.
		filesV2 := map[string]FileDigest{
			"a/a_test.go": {Path: "a/a_test.go", SHA256: "sha256:a2"},
			"c/c.go":      {Path: "c/c.go", SHA256: "sha256:c2-drifted"},
			"b/b_test.go": {Path: "b/b_test.go", SHA256: "sha256:b1"},
		}
		// Under Kinds={KindTest} (gs test --affected --strict), library c:vet drift MUST select b:test (#25.2)!
		pTestOnly, err := PlanBuild(g, PlanOptions{
			Scope:        "main",
			Platform:     "linux/amd64",
			FileDigests:  filesV2,
			ChangedPaths: []string{"a/a_test.go"},
			Kinds:        map[TargetKind]bool{KindTest: true},
			AffectedOnly: true,
			Strict:       true,
			DiffVerified: true,
			NoCache:      true, // Also verify #25.1: --no-cache preserves drift detection!
			Cache:        store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if pTestOnly.ByAddr["//acme/b:test"] == nil || pTestOnly.ByAddr["//acme/b:test"].Status != StatusMiss {
			t.Fatalf("expected drifted library c:vet to select //acme/b:test under Kinds={KindTest} + NoCache=true, got %+v", pTestOnly.ByAddr["//acme/b:test"])
		}

		// 3. Clean tree + non-strict NoCache=true (#25.4) with drifted c/c.go MUST detect drift and miss!
		filesV3 := map[string]FileDigest{
			"a/a_test.go": {Path: "a/a_test.go", SHA256: "sha256:a1"},
			"c/c.go":      {Path: "c/c.go", SHA256: "sha256:c2-drifted"},
			"b/b_test.go": {Path: "b/b_test.go", SHA256: "sha256:b1"},
		}
		pNoCacheClean, err := PlanBuild(g, PlanOptions{
			Scope:        "main",
			Platform:     "linux/amd64",
			FileDigests:  filesV3,
			AffectedOnly: true,
			Strict:       false,
			DiffVerified: true,
			NoCache:      true,
			Cache:        store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if pNoCacheClean.ByAddr["//acme/b:test"] == nil || pNoCacheClean.ByAddr["//acme/b:test"].Status != StatusMiss {
			t.Fatalf("expected non-strict NoCache=true clean tree with drifted dep to select & miss //acme/b:test, got %+v", pNoCacheClean.ByAddr["//acme/b:test"])
		}
	})

	t.Run("per_selector_kind_validation_and_unaccounted_change_cache_bypass", func(t *testing.T) {
		g := NewGraph("other")
		_ = g.AddTarget(&Target{
			Address:   "//other/good:vet",
			Kind:      KindVet,
			Dir:       "good",
			Inputs:    []string{"good/good.go"},
			Command:   []string{"go", "vet", "./good"},
			Toolchain: "go1.24",
		})
		_ = g.AddTarget(&Target{
			Address:     "//other/good:test",
			Kind:        KindTest,
			Dir:         "good",
			RuntimeDeps: []string{"//other/good:vet"},
			Inputs:      []string{"good/good.go", "good/good_test.go"},
			Command:     []string{"go", "test", "./good"},
			Toolchain:   "go1.24",
		})

		// 1. Valid sibling selector must NOT hide a mistyped second selector.
		_, err := PlanBuild(g, PlanOptions{
			Patterns: []string{"//other/good:test", "//other/bad:tes"},
			Kinds:    map[TargetKind]bool{KindTest: true},
		})
		if err == nil || !strings.Contains(err.Error(), "//other/bad:tes") {
			t.Fatalf("expected error naming unmatched selector //other/bad:tes, got %v", err)
		}

		// 2. Kind-mismatched selector (//other/good:vet under KindTest) must error, not 0-target pass.
		_, err = PlanBuild(g, PlanOptions{
			Patterns: []string{"//other/good:vet"},
			Kinds:    map[TargetKind]bool{KindTest: true},
		})
		if err == nil || !strings.Contains(err.Error(), "//other/good:vet") {
			t.Fatalf("expected kind-mismatch error naming //other/good:vet, got %v", err)
		}

		// 3. Directory wildcard with mixed kinds still succeeds when at least one eligible kind matches.
		pWild, err := PlanBuild(g, PlanOptions{
			Patterns: []string{"//other/..."},
			Kinds:    map[TargetKind]bool{KindTest: true},
		})
		if err != nil || pWild.Summary.Selected != 1 || pWild.ByAddr["//other/good:test"] == nil {
			t.Fatalf("expected //other/... with KindTest to select //other/good:test, err=%v plan=%+v", err, pWild)
		}

		// 4. Unaccounted changed file (good/config.json not in target Inputs) must bypass
		//    Action CAS on BOTH affected and subsequent full runs.
		files := map[string]FileDigest{
			"good/good.go":      {Path: "good/good.go", SHA256: "sha256:g1"},
			"good/good_test.go": {Path: "good/good_test.go", SHA256: "sha256:gt1"},
		}
		store := memCacheWithLatest{
			byKey:  make(map[string]*ActionResult),
			latest: make(map[string]*ActionResult),
		}
		seed, err := PlanBuild(g, PlanOptions{
			Scope:       "main",
			Platform:    "linux/amd64",
			FileDigests: files,
			Strict:      true,
			Cache:       store,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, pa := range seed.Actions {
			kc := pa.KeyInputs
			res := &ActionResult{
				SchemaVersion: ActionResultSchemaVersion,
				ActionKey:     pa.ActionKey,
				Target:        pa.Target.Address,
				Kind:          pa.Target.Kind,
				ExitCode:      0,
				Coverage:      CoverageFull,
				Evidence:      EvidenceExecuted,
				KeyInputs:     &kc,
			}
			store.byKey["main|"+pa.ActionKey] = res
			store.latest["main|"+pa.Target.Address] = res
		}

		pAff, err := PlanBuild(g, PlanOptions{
			Scope:        "draft:cfg",
			Platform:     "linux/amd64",
			FileDigests:  files,
			ChangedPaths: []string{"good/config.json"},
			DiffVerified: true,
			AffectedOnly: true,
			Strict:       true,
			Cache:        store,
		})
		if err != nil {
			t.Fatal(err)
		}
		paAff := pAff.ByAddr["//other/good:test"]
		if paAff == nil || paAff.Status != StatusMiss || !paAff.UnaccountedChange {
			t.Fatalf("affected run must bypass cache for unaccounted good/config.json, got %+v", paAff)
		}

		pFull, err := PlanBuild(g, PlanOptions{
			Scope:        "draft:cfg",
			Platform:     "linux/amd64",
			FileDigests:  files,
			ChangedPaths: []string{"good/config.json"},
			DiffVerified: true,
			AffectedOnly: false,
			Strict:       true,
			Cache:        store,
		})
		if err != nil {
			t.Fatal(err)
		}
		paFull := pFull.ByAddr["//other/good:test"]
		if paFull == nil || paFull.Status != StatusMiss || !paFull.UnaccountedChange {
			t.Fatalf("full run must also bypass cache for unaccounted good/config.json, got %+v", paFull)
		}
	})
}

type memCacheWithLatest struct {
	byKey  map[string]*ActionResult
	latest map[string]*ActionResult
}

func (m memCacheWithLatest) Lookup(scope, key string) (*ActionResult, bool) {
	if r, ok := m.byKey[scope+"|"+key]; ok {
		return r, true
	}
	if scope != "main" {
		if r, ok := m.byKey["main|"+key]; ok {
			return r, true
		}
	}
	return nil, false
}

func (m memCacheWithLatest) LatestPassing(scope, target string) (*ActionResult, bool) {
	if r, ok := m.latest[scope+"|"+target]; ok {
		return r, true
	}
	if scope != "main" {
		if r, ok := m.latest["main|"+target]; ok {
			return r, true
		}
	}
	return nil, false
}

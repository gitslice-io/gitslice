package diag

import (
	"sort"

	"gitslice.io/gitslice/build/graph"
)

// DefaultMaxRootDiagnostics bounds default token-budgeted diagnostic payloads.
const DefaultMaxRootDiagnostics = 8

// TargetDiagnostics pairs one target's execution outcome with its parsed
// diagnostics and test results for causal DAG ranking.
type TargetDiagnostics struct {
	ActionID    string
	Target      string
	Failed      bool
	Diagnostics []Diagnostic
	Tests       []TestCaseResult
}

// RankAndDeduplicate walks the build graph in topological order so upstream
// failures surface first and cascading downstream compile/vet errors are
// collapsed into suppressed_downstream_targets / suppressed_downstream_errors.
func RankAndDeduplicate(
	g *graph.Graph,
	results []TargetDiagnostics,
	maxRoots int,
) (roots []Diagnostic, truncated int) {
	if maxRoots <= 0 {
		maxRoots = DefaultMaxRootDiagnostics
	}
	byTarget := make(map[string]TargetDiagnostics, len(results))
	failedSet := make(map[string]bool)
	for _, r := range results {
		byTarget[r.Target] = r
		if r.Failed {
			failedSet[r.Target] = true
		}
	}
	if len(failedSet) == 0 {
		return nil, 0
	}

	// Determine topological order (falling back to lexical order if g is nil).
	var order []string
	if g != nil {
		if topo, err := g.TopoSort(); err == nil {
			for _, t := range topo {
				if _, ok := byTarget[t.Address]; ok {
					order = append(order, t.Address)
				}
			}
		}
	}
	if len(order) == 0 {
		for addr := range byTarget {
			order = append(order, addr)
		}
		sort.Strings(order)
	}

	// Identify root failing targets (failing targets with zero failed upstream deps)
	// and map cascading downstream failures back to their earliest failed upstream root.
	rootCauseOf := make(map[string]string)
	suppressedTargets := make(map[string][]string)
	suppressedErrCount := make(map[string]int)

	for _, addr := range order {
		if !failedSet[addr] {
			continue
		}
		var upstreamRoot string
		if g != nil {
			for _, dep := range g.TransitiveDeps(addr) {
				if failedSet[dep] {
					if rc, ok := rootCauseOf[dep]; ok {
						upstreamRoot = rc
					} else {
						upstreamRoot = dep
					}
					break
				}
			}
		}
		if upstreamRoot == "" {
			rootCauseOf[addr] = addr
		} else {
			rootCauseOf[addr] = upstreamRoot
			suppressedTargets[upstreamRoot] = append(suppressedTargets[upstreamRoot], addr)
			cnt := len(byTarget[addr].Diagnostics)
			if cnt == 0 {
				cnt = 1
			}
			suppressedErrCount[upstreamRoot] += cnt
		}
	}

	var allRoots []Diagnostic
	for _, addr := range order {
		if rootCauseOf[addr] != addr {
			continue
		}
		td := byTarget[addr]
		ds := td.Diagnostics
		if len(ds) == 0 {
			ds = []Diagnostic{{
				ActionID: td.ActionID,
				Target:   addr,
				Severity: SeverityError,
				Category: "compile",
				Message:  "target failed without structured diagnostics; run gs build explain " + td.ActionID,
			}}
		}
		for i, d := range ds {
			if d.ActionID == "" {
				d.ActionID = td.ActionID
			}
			if d.Target == "" {
				d.Target = addr
			}
			if i == 0 && len(suppressedTargets[addr]) > 0 {
				st := append([]string(nil), suppressedTargets[addr]...)
				sort.Strings(st)
				d.SuppressedDownstreamTargets = st
				d.SuppressedDownstreamErrors = suppressedErrCount[addr]
			}
			allRoots = append(allRoots, d)
		}
	}

	if len(allRoots) > maxRoots {
		return allRoots[:maxRoots], len(allRoots) - maxRoots
	}
	return allRoots, 0
}

// ComputeTestDelta classifies current test outcomes against base commit
// test outcomes into newly_failing, newly_passing, pre_existing_failing, and flaky.
func ComputeTestDelta(base, curr []TestCaseResult) TestDelta {
	baseByKey := make(map[string]string, len(base))
	for _, t := range base {
		baseByKey[testKey(t)] = t.Outcome
	}
	var delta TestDelta
	seen := make(map[string]bool, len(curr))
	for _, t := range curr {
		k := testKey(t)
		if seen[k] {
			continue
		}
		seen[k] = true
		prev := baseByKey[k]
		switch t.Outcome {
		case "flaky":
			delta.Flaky = append(delta.Flaky, k)
		case "fail":
			if prev == "fail" {
				delta.PreExistingFailing = append(delta.PreExistingFailing, k)
			} else {
				delta.NewlyFailing = append(delta.NewlyFailing, k)
			}
		case "pass":
			if prev == "fail" {
				delta.NewlyPassing = append(delta.NewlyPassing, k)
			}
		}
	}
	sort.Strings(delta.NewlyFailing)
	sort.Strings(delta.NewlyPassing)
	sort.Strings(delta.PreExistingFailing)
	sort.Strings(delta.Flaky)
	return delta
}

func testKey(t TestCaseResult) string {
	if t.Package != "" {
		return t.Package + "::" + t.Name
	}
	if t.Target != "" {
		return t.Target + "::" + t.Name
	}
	return t.Name
}

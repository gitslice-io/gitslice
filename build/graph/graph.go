package graph

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// TargetKind classifies the role of a target in the polyglot build DAG.
type TargetKind string

const (
	KindCompile TargetKind = "compile"
	KindVet     TargetKind = "vet"
	KindTest    TargetKind = "test"
	KindLint    TargetKind = "lint"
	KindCodegen TargetKind = "codegen"
	KindBuild   TargetKind = "build"
)

// CacheMode governs whether an action may read/write ActionResult CAS entries.
type CacheMode string

const (
	CacheStrict CacheMode = "strict"
	CacheNone   CacheMode = "none"
)

// Target represents one executable node in the polyglot build DAG.
type Target struct {
	Address           string            `json:"address"`
	Language          string            `json:"language"`
	Kind              TargetKind        `json:"kind"`
	Dir               string            `json:"dir"`
	ModuleDir         string            `json:"module_dir,omitempty"`
	PackagePath       string            `json:"package_path,omitempty"`
	Command           []string          `json:"command"`
	Env               map[string]string `json:"env,omitempty"`
	Deps              []string          `json:"deps,omitempty"`
	RuntimeDeps       []string          `json:"runtime_deps,omitempty"`
	Inputs            []string          `json:"inputs,omitempty"`
	NonTestInputs     []string          `json:"non_test_inputs,omitempty"`
	Outputs           []string          `json:"outputs,omitempty"`
	Toolchain         string            `json:"toolchain,omitempty"`
	Platform          string            `json:"platform,omitempty"`
	CacheMode         CacheMode         `json:"cache_mode,omitempty"`
	InputCompleteness InputCompleteness `json:"input_completeness,omitempty"`
	EarlyCutoff       bool              `json:"early_cutoff,omitempty"`
	TraceVFS          bool              `json:"trace_vfs,omitempty"`
	DiagnosticsFormat string            `json:"diagnostics_format,omitempty"`
	Required          bool              `json:"required,omitempty"`
	AlwaysInclude     bool              `json:"always_include,omitempty"`
	Services          []string          `json:"services,omitempty"`
	Secrets           []string          `json:"secrets,omitempty"`
	Tags              []string          `json:"tags,omitempty"`
}

// EffectiveCacheMode returns the target's cache mode, failing closed to
// CacheNone whenever secrets are declared.
func (t *Target) EffectiveCacheMode() CacheMode {
	if t == nil || len(t.Secrets) > 0 || t.CacheMode == CacheNone {
		return CacheNone
	}
	return CacheStrict
}

// EffectiveInputCompleteness returns the target's declared input-completeness
// classification, defaulting missing or unrecognized values to InputsUncertain
// so adapters must explicitly opt into a supported cache-reuse policy.
func (t *Target) EffectiveInputCompleteness() InputCompleteness {
	if t == nil {
		return InputsUncertain
	}
	return NormalizeInputCompleteness(t.InputCompleteness)
}

// AllDeps returns the deduplicated sorted union of Deps and RuntimeDeps.
func (t *Target) AllDeps() []string {
	if t == nil || (len(t.Deps) == 0 && len(t.RuntimeDeps) == 0) {
		return nil
	}
	seen := make(map[string]struct{}, len(t.Deps)+len(t.RuntimeDeps))
	out := make([]string, 0, len(t.Deps)+len(t.RuntimeDeps))
	for _, d := range t.Deps {
		if _, ok := seen[d]; !ok && d != "" {
			seen[d] = struct{}{}
			out = append(out, d)
		}
	}
	for _, d := range t.RuntimeDeps {
		if _, ok := seen[d]; !ok && d != "" {
			seen[d] = struct{}{}
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// Graph holds the normalized polyglot build DAG for an account workspace.
type Graph struct {
	Account string             `json:"account"`
	Targets map[string]*Target `json:"targets"`
	// PinnedDepRoot, PinnedDepDirs, and PinnedDepFiles optionally list resolved
	// external dependency trees (e.g. resolved Go modules in GOMODCACHE) that
	// should be materialized, content-hashed, and mounted read-only inside
	// isolated sandboxes rather than exposing a mutable host cache wholesale.
	// PinnedDepsRequired reports whether targets in this graph consume external
	// modules that require a content-verified PinnedDepsDigest for reuse, and
	// PinnedDepsError records any discovery-time resolution failure.
	PinnedDepRoot      string   `json:"-"`
	PinnedDepDirs      []string `json:"-"`
	PinnedDepFiles     []string `json:"-"`
	PinnedDepsRequired bool     `json:"-"`
	PinnedDepsError    string   `json:"-"`
}

// NewGraph creates an empty target graph for account.
func NewGraph(account string) *Graph {
	return &Graph{
		Account: account,
		Targets: make(map[string]*Target),
	}
}

// AddTarget validates and inserts a target into the graph.
func (g *Graph) AddTarget(t *Target) error {
	if g == nil || t == nil {
		return fmt.Errorf("nil graph or target")
	}
	addr, err := ParseAddress(t.Address, g.Account, t.Dir)
	if err != nil {
		return err
	}
	canonical := addr.Canonical()
	if _, dup := g.Targets[canonical]; dup {
		return fmt.Errorf("duplicate target %q", canonical)
	}
	cp := *t
	cp.Address = canonical
	cp.Dir = cleanRelDir(t.Dir)
	if cp.Dir == "" {
		cp.Dir = addr.Dir
	}
	if len(cp.Secrets) > 0 {
		if t.CacheMode == CacheStrict {
			return fmt.Errorf("target %q cannot enable cache_mode=strict while declaring secrets", canonical)
		}
		cp.CacheMode = CacheNone
	} else if cp.CacheMode == "" {
		cp.CacheMode = CacheStrict
	}
	cp.Deps = normalizeAddressList(t.Deps, g.Account, cp.Dir)
	cp.RuntimeDeps = normalizeAddressList(t.RuntimeDeps, g.Account, cp.Dir)
	cp.Inputs = normalizePathList(t.Inputs)
	cp.NonTestInputs = normalizePathList(t.NonTestInputs)
	cp.Outputs = normalizePathList(t.Outputs)
	g.Targets[canonical] = &cp
	return nil
}

// Validate checks for missing dependency references and dependency cycles.
func (g *Graph) Validate() error {
	if g == nil {
		return fmt.Errorf("nil graph")
	}
	for addr, t := range g.Targets {
		for _, dep := range t.AllDeps() {
			if dep == addr {
				return fmt.Errorf("target %q depends on itself", addr)
			}
			if _, ok := g.Targets[dep]; !ok {
				return fmt.Errorf("target %q depends on unknown target %q", addr, dep)
			}
		}
		if len(t.Secrets) > 0 && t.CacheMode == CacheStrict {
			return fmt.Errorf("target %q cannot enable cache_mode=strict while declaring secrets", addr)
		}
	}
	_, err := g.TopoSort()
	return err
}

// TopoSort returns targets in deterministic topological order (dependencies
// before dependents) using lexicographically tie-broken Kahn's algorithm.
func (g *Graph) TopoSort() ([]*Target, error) {
	if g == nil || len(g.Targets) == 0 {
		return nil, nil
	}
	inDeg := make(map[string]int, len(g.Targets))
	rdeps := make(map[string][]string, len(g.Targets))
	for addr := range g.Targets {
		inDeg[addr] = 0
	}
	for addr, t := range g.Targets {
		deps := t.AllDeps()
		inDeg[addr] = len(deps)
		for _, dep := range deps {
			if _, ok := g.Targets[dep]; !ok {
				return nil, fmt.Errorf("target %q depends on unknown target %q", addr, dep)
			}
			rdeps[dep] = append(rdeps[dep], addr)
		}
	}
	for k := range rdeps {
		sort.Strings(rdeps[k])
	}

	ready := make([]string, 0, len(g.Targets))
	for addr, deg := range inDeg {
		if deg == 0 {
			ready = append(ready, addr)
		}
	}
	sort.Strings(ready)

	order := make([]*Target, 0, len(g.Targets))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		order = append(order, g.Targets[cur])
		for _, next := range rdeps[cur] {
			inDeg[next]--
			if inDeg[next] == 0 {
				idx := sort.SearchStrings(ready, next)
				ready = append(ready, "")
				copy(ready[idx+1:], ready[idx:])
				ready[idx] = next
			}
		}
	}
	if len(order) != len(g.Targets) {
		var cyc []string
		for addr, deg := range inDeg {
			if deg > 0 {
				cyc = append(cyc, addr)
			}
		}
		sort.Strings(cyc)
		return nil, fmt.Errorf("build graph contains a dependency cycle involving %s", strings.Join(cyc, ", "))
	}
	return order, nil
}

// DirectRDeps returns the sorted list of targets that directly depend on addr.
func (g *Graph) DirectRDeps(addr string) []string {
	var out []string
	for cand, t := range g.Targets {
		for _, dep := range t.AllDeps() {
			if dep == addr {
				out = append(out, cand)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// TransitiveDeps returns all upstream targets required by start (excluding start).
func (g *Graph) TransitiveDeps(start string) []string {
	visited := make(map[string]bool)
	var stack []string
	if t, ok := g.Targets[start]; ok {
		stack = append(stack, t.AllDeps()...)
	}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		if t, ok := g.Targets[cur]; ok {
			stack = append(stack, t.AllDeps()...)
		}
	}
	out := make([]string, 0, len(visited))
	for k := range visited {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TransitiveRDeps returns all downstream targets depending on any of starts
// (excluding starts themselves unless mutually reachable).
func (g *Graph) TransitiveRDeps(starts ...string) []string {
	rev := make(map[string][]string, len(g.Targets))
	for addr, t := range g.Targets {
		for _, dep := range t.AllDeps() {
			rev[dep] = append(rev[dep], addr)
		}
	}
	visited := make(map[string]bool)
	queue := make([]string, 0, len(starts))
	for _, s := range starts {
		for _, next := range rev[s] {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range rev[cur] {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	out := make([]string, 0, len(visited))
	for k := range visited {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TargetsTouchingFiles returns sorted canonical target addresses whose Inputs
// directly contain any path in changedPaths.
func (g *Graph) TargetsTouchingFiles(changedPaths []string) []string {
	touched, _, _ := g.TargetsTouchingFilesWithOwners(changedPaths, nil, nil)
	return touched
}

// TargetsTouchingFilesWithOwners maps changed and deleted paths to owning
// targets using (1) current target Inputs, (2) former base-snapshot ownership
// (baseOwners), and (3) enclosing target/module directories for deleted files.
// When a deleted or unowned build-relevant path cannot be attributed safely to
// current targets (for example, an entire package directory was deleted),
// widened is returned true so callers fail closed to broad verification.
func (g *Graph) TargetsTouchingFilesWithOwners(
	changedPaths []string,
	deletedPaths []string,
	baseOwners map[string][]string,
) (touched []string, widened bool, widenReason string) {
	touched, _, widened, widenReason, _ = g.analyzeChangedPaths(changedPaths, deletedPaths, baseOwners)
	return touched, widened, widenReason
}

func (g *Graph) analyzeChangedPaths(
	changedPaths []string,
	deletedPaths []string,
	baseOwners map[string][]string,
) (touched []string, unaccounted map[string][]string, widened bool, widenReason string, unaccountedWidened []string) {
	if g == nil || (len(changedPaths) == 0 && len(deletedPaths) == 0) {
		return nil, nil, false, "", nil
	}
	deletedSet := make(map[string]bool, len(deletedPaths))
	for _, p := range deletedPaths {
		if norm := normalizeRelPath(p); norm != "" {
			deletedSet[norm] = true
		}
	}
	allChanged := make(map[string]bool, len(changedPaths)+len(deletedPaths))
	for _, p := range changedPaths {
		if norm := normalizeRelPath(p); norm != "" {
			allChanged[norm] = true
		}
	}
	for p := range deletedSet {
		allChanged[p] = true
	}

	// Build input index and directory/module indexes for fast owner lookup.
	inputToTargets := make(map[string][]string)
	targetInputSet := make(map[string]map[string]bool, len(g.Targets))
	dirToTargets := make(map[string][]string)
	for addr, t := range g.Targets {
		inSet := make(map[string]bool, len(t.Inputs))
		for _, in := range t.Inputs {
			inputToTargets[in] = append(inputToTargets[in], addr)
			inSet[in] = true
		}
		targetInputSet[addr] = inSet
		dirToTargets[t.Dir] = append(dirToTargets[t.Dir], addr)
	}

	touchedSet := make(map[string]bool)
	unaccountedSet := make(map[string]map[string]bool)
	addUnaccounted := func(addr, p string) {
		if targetInputSet[addr][p] {
			return
		}
		if unaccountedSet[addr] == nil {
			unaccountedSet[addr] = make(map[string]bool)
		}
		unaccountedSet[addr][p] = true
	}
	widenedUnaccountedSet := make(map[string]bool)

	sortedChanged := make([]string, 0, len(allChanged))
	for p := range allChanged {
		sortedChanged = append(sortedChanged, p)
	}
	sort.Strings(sortedChanged)

	for _, p := range sortedChanged {
		matched := false
		if addrs := inputToTargets[p]; len(addrs) > 0 {
			for _, a := range addrs {
				touchedSet[a] = true
			}
			matched = true
		}
		if prevAddrs := baseOwners[p]; len(prevAddrs) > 0 {
			anyMissingTarget := false
			for _, a := range prevAddrs {
				if g.Targets[a] != nil {
					touchedSet[a] = true
					addUnaccounted(a, p)
					matched = true
				} else {
					anyMissingTarget = true
				}
			}
			if anyMissingTarget {
				// A target that previously owned p disappeared (e.g. deleted package);
				// downstream consumers may now fail to compile. Widen conservatively.
				widened = true
				widenedUnaccountedSet[p] = true
				if widenReason == "" {
					widenReason = "former target owning deleted/moved path disappeared: " + p
				}
			}
		}
		if matched {
			continue
		}

		// No current target directly lists p (typical for deleted files, package-local
		// data files omitted by a plugin, or newly edited fixtures/manifests). Map to
		// the exact enclosing target directory first, then ancestor data directories.
		parent := path.Dir(p)
		if parent == "." {
			parent = ""
		}
		if addrs := dirToTargets[parent]; len(addrs) > 0 && (deletedSet[p] || isBuildRelevantPath(p) || (parent != "" && isPackageLocalNonDocPath(p))) {
			for _, a := range addrs {
				touchedSet[a] = true
				addUnaccounted(a, p)
			}
			matched = true
		} else {
			cur := parent
			for cur != "" {
				if addrs := dirToTargets[cur]; len(addrs) > 0 && isUnderDataDir(p, cur) {
					for _, a := range addrs {
						touchedSet[a] = true
						addUnaccounted(a, p)
					}
					matched = true
					break
				}
				next := path.Dir(cur)
				if next == "." {
					next = ""
				}
				if next == cur {
					break
				}
				cur = next
			}
		}
		if !matched && (deletedSet[p] || isBuildRelevantPath(p)) {
			// Deleted package or unowned build-relevant file: fail closed and widen.
			widened = true
			widenedUnaccountedSet[p] = true
			if widenReason == "" {
				widenReason = "unowned changed/deleted path: " + p
			}
		}
	}

	out := make([]string, 0, len(touchedSet))
	for a := range touchedSet {
		out = append(out, a)
	}
	sort.Strings(out)

	if len(unaccountedSet) > 0 {
		unaccounted = make(map[string][]string, len(unaccountedSet))
		for addr, ps := range unaccountedSet {
			list := make([]string, 0, len(ps))
			for p := range ps {
				list = append(list, p)
			}
			sort.Strings(list)
			unaccounted[addr] = list
		}
	}
	if len(widenedUnaccountedSet) > 0 {
		unaccountedWidened = make([]string, 0, len(widenedUnaccountedSet))
		for p := range widenedUnaccountedSet {
			unaccountedWidened = append(unaccountedWidened, p)
		}
		sort.Strings(unaccountedWidened)
	}
	return out, unaccounted, widened, widenReason, unaccountedWidened
}

func isPackageLocalNonDocPath(p string) bool {
	base := path.Base(p)
	if base == "" || strings.HasPrefix(base, ".") {
		return false
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".md", ".rst", ".log":
		return false
	}
	return true
}

func isUnderDataDir(filePath, ownerDir string) bool {
	rel := strings.TrimPrefix(filePath, ownerDir+"/")
	parts := strings.Split(rel, "/")
	for _, seg := range parts {
		if seg == "testdata" || seg == "fixtures" || seg == "migrations" || seg == "migrations_mysql" {
			return true
		}
	}
	return false
}

func isBuildRelevantPath(p string) bool {
	base := strings.ToLower(path.Base(p))
	switch base {
	case "go.mod", "go.sum", "go.work", "cargo.toml", "cargo.lock", "package.json",
		"tsconfig.json", "pyproject.toml", "uv.lock", "pom.xml", "build.gradle",
		"build.gradle.kts", "cmakelists.txt", "meson.build", "package.swift",
		"package.blood", "workspace.blood", "build.zig", "build.zig.zon", "buf.yaml":
		return true
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".go", ".rs", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs",
		".py", ".pyi", ".java", ".kt", ".kts", ".c", ".cc", ".cpp", ".cxx",
		".h", ".hh", ".hpp", ".hxx", ".cs", ".csproj", ".swift", ".blood", ".zig", ".proto":
		return true
	}
	return false
}

// SelectTargets resolves target patterns against the graph. Empty patterns
// selects all targets.
func (g *Graph) SelectTargets(patterns []string) []*Target {
	if g == nil || len(g.Targets) == 0 {
		return nil
	}
	addrs := make([]string, 0, len(g.Targets))
	for addr := range g.Targets {
		addrs = append(addrs, addr)
	}
	sort.Strings(addrs)
	if len(patterns) == 0 {
		out := make([]*Target, 0, len(addrs))
		for _, addr := range addrs {
			out = append(out, g.Targets[addr])
		}
		return out
	}
	var out []*Target
	for _, addr := range addrs {
		parsed, err := ParseAddress(addr, g.Account, "")
		if err != nil {
			continue
		}
		for _, p := range patterns {
			if parsed.MatchesPattern(p, g.Account) {
				out = append(out, g.Targets[addr])
				break
			}
		}
	}
	return out
}

func normalizeAddressList(raw []string, account, dir string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		parsed, err := ParseAddress(r, account, dir)
		key := strings.TrimSpace(r)
		if err == nil {
			key = parsed.Canonical()
		}
		if key == "" {
			continue
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

func normalizePathList(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm := normalizeRelPath(p)
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}

func normalizeRelPath(p string) string {
	if p == "" {
		return ""
	}
	s := strings.ReplaceAll(p, "\\", "/")
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimPrefix(s, "/")
	if s == "" || s == "." {
		return ""
	}
	c := path.Clean(s)
	if c == "." {
		return ""
	}
	return c
}

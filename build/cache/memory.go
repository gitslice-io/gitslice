package cache

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/build/graph"
)

// MemoryStore is a thread-safe, zero-disk Store implementation ideal for
// hermetic tests, ephemeral CI runs, and embedded library callers.
type MemoryStore struct {
	mu          sync.RWMutex
	scopes      map[string]map[string]*graph.ActionResult
	handles     map[string]map[string]*graph.ActionResult
	latest      map[string]map[string]*graph.ActionResult
	exports     map[string]string
	baseFiles   map[string][]byte
	baseOwners  map[string]map[string][]string
	lastReports map[string][]byte
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore allocates an empty in-memory Store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		scopes:      make(map[string]map[string]*graph.ActionResult),
		handles:     make(map[string]map[string]*graph.ActionResult),
		latest:      make(map[string]map[string]*graph.ActionResult),
		exports:     make(map[string]string),
		baseFiles:   make(map[string][]byte),
		baseOwners:  make(map[string]map[string][]string),
		lastReports: make(map[string][]byte),
	}
}

func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneFileDigests(in []graph.FileDigest) []graph.FileDigest {
	if in == nil {
		return nil
	}
	out := make([]graph.FileDigest, len(in))
	copy(out, in)
	return out
}

func cloneDirDigests(in []graph.DirDigest) []graph.DirDigest {
	if in == nil {
		return nil
	}
	out := make([]graph.DirDigest, len(in))
	copy(out, in)
	return out
}

func cloneActionKeyInputs(in *graph.ActionKeyInputs) *graph.ActionKeyInputs {
	if in == nil {
		return nil
	}
	cp := *in
	cp.Command = cloneStringSlice(in.Command)
	cp.Env = cloneStringMap(in.Env)
	cp.ServiceDigests = cloneStringMap(in.ServiceDigests)
	cp.InputFiles = cloneFileDigests(in.InputFiles)
	cp.DepDigests = cloneStringMap(in.DepDigests)
	cp.ObservedReads = cloneFileDigests(in.ObservedReads)
	cp.ObservedReaddirs = cloneDirDigests(in.ObservedReaddirs)
	cp.ObservedNegativeLookups = cloneStringSlice(in.ObservedNegativeLookups)
	return &cp
}

func cloneActionResult(res *graph.ActionResult) *graph.ActionResult {
	if res == nil {
		return nil
	}
	cp := *res
	cp.DecisionChain = cloneStringSlice(res.DecisionChain)
	cp.OutputDigests = cloneFileDigests(res.OutputDigests)
	if res.DiagnosticsJSON != nil {
		cp.DiagnosticsJSON = append([]byte(nil), res.DiagnosticsJSON...)
	}
	if res.TestResultsJSON != nil {
		cp.TestResultsJSON = append([]byte(nil), res.TestResultsJSON...)
	}
	cp.ObservedReads = cloneFileDigests(res.ObservedReads)
	cp.ObservedReaddirs = cloneDirDigests(res.ObservedReaddirs)
	cp.ObservedNegativeLookups = cloneStringSlice(res.ObservedNegativeLookups)
	cp.KeyInputs = cloneActionKeyInputs(res.KeyInputs)
	return &cp
}

func (m *MemoryStore) Lookup(scope, actionKey string) (*graph.ActionResult, bool) {
	if m == nil || actionKey == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	sc := sanitizeScope(scope)
	if byKey, ok := m.scopes[sc]; ok {
		if res, ok := byKey[actionKey]; ok {
			return cloneActionResult(res), true
		}
	}
	if sc != "main" {
		if byKey, ok := m.scopes["main"]; ok {
			if res, ok := byKey[actionKey]; ok {
				return cloneActionResult(res), true
			}
		}
	}
	return nil, false
}

func (m *MemoryStore) Put(scope string, res *graph.ActionResult) error {
	if m == nil {
		return fmt.Errorf("nil MemoryStore")
	}
	if err := ValidateFullActionPut(res); err != nil {
		return err
	}
	rawScope := canonicalScope(scope)
	sc := sanitizeScope(rawScope)
	cp := cloneActionResult(res)
	cp.Scope = rawScope
	if cp.CreatedAt == "" {
		cp.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scopes[sc] == nil {
		m.scopes[sc] = make(map[string]*graph.ActionResult)
	}
	m.scopes[sc][cp.ActionKey] = cp
	if m.handles[sc] == nil {
		m.handles[sc] = make(map[string]*graph.ActionResult)
	}
	m.handles[sc][ActionHandle(cp.ActionKey)] = cp
	if cp.IsVerifiedFullPass() {
		if m.latest[sc] == nil {
			m.latest[sc] = make(map[string]*graph.ActionResult)
		}
		m.latest[sc][cp.Target] = cp
	}
	return nil
}

func (m *MemoryStore) PutTestCase(scope string, res *graph.ActionResult) error {
	if m == nil || res == nil || res.ActionKey == "" {
		return fmt.Errorf("invalid test-case ActionResult")
	}
	rawScope := canonicalScope(scope)
	sc := sanitizeScope(rawScope)
	cp := cloneActionResult(res)
	cp.Scope = rawScope
	cp.IsTestCase = true
	if cp.CreatedAt == "" {
		cp.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scopes[sc] == nil {
		m.scopes[sc] = make(map[string]*graph.ActionResult)
	}
	m.scopes[sc][cp.ActionKey] = cp
	return nil
}

func (m *MemoryStore) LatestPassing(scope, target string) (*graph.ActionResult, bool) {
	if m == nil || target == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	sc := sanitizeScope(scope)
	if byTarget, ok := m.latest[sc]; ok {
		if res, ok := byTarget[target]; ok && res.IsVerifiedFullPass() {
			return cloneActionResult(res), true
		}
	}
	if sc != "main" {
		if byTarget, ok := m.latest["main"]; ok {
			if res, ok := byTarget[target]; ok && res.IsVerifiedFullPass() {
				return cloneActionResult(res), true
			}
		}
	}
	return nil, false
}

func (m *MemoryStore) LookupByHandleOrKey(scope, ref string) (*graph.ActionResult, bool) {
	if m == nil || strings.TrimSpace(ref) == "" {
		return nil, false
	}
	trimmed := strings.TrimSpace(ref)
	if strings.HasPrefix(trimmed, "sha256:") {
		return m.Lookup(scope, trimmed)
	}
	if strings.HasPrefix(trimmed, "act_") {
		h, ok := parseHandleHex(trimmed)
		if !ok {
			return nil, false
		}
		handle := "act_" + h
		sc := sanitizeScope(scope)
		m.mu.RLock()
		var found *graph.ActionResult
		if byHandle, ok := m.handles[sc]; ok {
			found = byHandle[handle]
		}
		if found == nil && sc != "main" {
			if byHandle, ok := m.handles["main"]; ok {
				found = byHandle[handle]
			}
		}
		m.mu.RUnlock()
		if found != nil {
			return cloneActionResult(found), true
		}
		return nil, false
	}
	return m.LatestPassing(scope, trimmed)
}

func (m *MemoryStore) PromoteDraftToMain(draftScope string) (int, error) {
	sc := sanitizeScope(draftScope)
	if m == nil || sc == "main" {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	src := m.scopes[sc]
	if len(src) == 0 {
		return 0, nil
	}
	if m.scopes["main"] == nil {
		m.scopes["main"] = make(map[string]*graph.ActionResult)
	}
	if m.handles["main"] == nil {
		m.handles["main"] = make(map[string]*graph.ActionResult)
	}
	if m.latest["main"] == nil {
		m.latest["main"] = make(map[string]*graph.ActionResult)
	}
	results := make([]*graph.ActionResult, 0, len(src))
	for _, res := range src {
		if res.ExitCode == 0 {
			results = append(results, res)
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].CreatedAt != results[j].CreatedAt {
			return results[i].CreatedAt < results[j].CreatedAt
		}
		return results[i].ActionKey < results[j].ActionKey
	})
	promoted := 0
	for _, res := range results {
		if res.IsTestCase {
			cp := cloneActionResult(res)
			cp.Scope = "main"
			m.scopes["main"][cp.ActionKey] = cp
			promoted++
			continue
		}
		if !res.IsVerifiedFullPass() {
			continue
		}
		cp := cloneActionResult(res)
		cp.Scope = "main"
		m.scopes["main"][cp.ActionKey] = cp
		m.handles["main"][ActionHandle(cp.ActionKey)] = cp
		m.latest["main"][cp.Target] = cp
		promoted++
	}
	return promoted, nil
}

func (m *MemoryStore) GetExportHash(relPath, contentSHA256 string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h, ok := m.exports[relPath+"|"+contentSHA256]
	return h, ok
}

func (m *MemoryStore) SetExportHash(relPath, contentSHA256, exportHash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exports[relPath+"|"+contentSHA256] = exportHash
}

func (m *MemoryStore) FlushExportCache() error { return nil }

func (m *MemoryStore) SaveBaseFile(relPath string, data []byte) {
	if relPath == "" || len(data) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.baseFiles[relPath] = append([]byte(nil), data...)
}

func (m *MemoryStore) LoadBaseFile(relPath string) ([]byte, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.baseFiles[relPath]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), b...), true
}

func (m *MemoryStore) SaveBaseOwnership(scope string, fileToTargets map[string][]string) error {
	if m == nil || len(fileToTargets) == 0 {
		return nil
	}
	sc := sanitizeScope(scope)
	cp := make(map[string][]string, len(fileToTargets))
	for k, v := range fileToTargets {
		cp[k] = append([]string(nil), v...)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.baseOwners[sc] = cp
	return nil
}

func (m *MemoryStore) LoadBaseOwnership(scope string) map[string][]string {
	if m == nil {
		return nil
	}
	sc := sanitizeScope(scope)
	m.mu.RLock()
	defer m.mu.RUnlock()
	src := m.baseOwners[sc]
	if len(src) == 0 && sc != "main" {
		src = m.baseOwners["main"]
	}
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]string, len(src))
	for k, v := range src {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (m *MemoryStore) SaveLastReport(workspaceID, scope string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastReports[sanitizeWorkspaceID(workspaceID)+"|"+sanitizeScope(scope)] = append([]byte(nil), data...)
	return nil
}

func (m *MemoryStore) LoadLastReport(workspaceID, scope string) ([]byte, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.lastReports[sanitizeWorkspaceID(workspaceID)+"|"+sanitizeScope(scope)]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), b...), true
}

func (m *MemoryStore) Stats() StoreStats {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := StoreStats{Root: ":memory:", ExportHashes: len(m.exports)}
	for _, byKey := range m.scopes {
		st.ActionCount += len(byKey)
	}
	return st
}

func (m *MemoryStore) Prune(maxBytes int64, dryRun bool) (PruneResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, byKey := range m.scopes {
		count += len(byKey)
	}
	for _, byTarget := range m.latest {
		count += len(byTarget)
	}
	count += len(m.exports) + len(m.baseFiles) + len(m.baseOwners) + len(m.lastReports)
	res := PruneResult{Root: ":memory:", DryRun: dryRun, BudgetBytes: maxBytes}
	if maxBytes <= 0 {
		res.RemovedFiles = count
		if !dryRun {
			m.scopes = make(map[string]map[string]*graph.ActionResult)
			m.handles = make(map[string]map[string]*graph.ActionResult)
			m.latest = make(map[string]map[string]*graph.ActionResult)
			m.exports = make(map[string]string)
			m.baseFiles = make(map[string][]byte)
			m.baseOwners = make(map[string]map[string][]string)
			m.lastReports = make(map[string][]byte)
		}
	}
	return res, nil
}

func (m *MemoryStore) WriteArtifactBundle(scope string, res *graph.ActionResult) (string, error) {
	return "", nil
}

func (m *MemoryStore) ArtifactDir(scope, ref string) (string, bool) {
	return "", false
}

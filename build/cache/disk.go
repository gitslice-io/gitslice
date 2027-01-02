package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/build/graph"
)

// DiskStore persists content-addressed ActionResults, per-target latest passing
// pointers, export-surface hashes, base source snapshots, and last reports on
// the local filesystem. All managed cache data is isolated under an exclusively
// initialized `<root>/.gs-action-cache-v1` subdirectory so DiskStore never
// claims ownership of a pre-existing user directory or touches unrelated files.
type DiskStore struct {
	root     string
	dataRoot string
	ownerMu  sync.Mutex

	exportMu    sync.RWMutex
	exportCache map[string]string
	exportDirty bool
}

var _ Store = (*DiskStore)(nil)

const (
	actionCacheDataSubdir      = ".gs-action-cache-v1"
	actionCacheOwnerMarkerFile = ".gs-action-cache-owner"
	actionCacheOwnerMarkerBody = "gitslice-action-cache-v1\n"
	artifactBundleMarkerFile   = ".gs-artifact-bundle"
	artifactBundleMarkerBody   = "gitslice-artifact-bundle-v1\n"
)

func isRealDir(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func (s *DiskStore) ownerMarkerPath() string {
	return filepath.Join(s.dataRoot, actionCacheOwnerMarkerFile)
}

func (s *DiskStore) hasValidOwnerMarker() bool {
	if s == nil || !isRealDir(s.dataRoot) {
		return false
	}
	p := s.ownerMarkerPath()
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(p)
	return err == nil && string(raw) == actionCacheOwnerMarkerBody
}

// ensureOwnedDataRoot initializes <root>/.gs-action-cache-v1 exclusively on
// first creation (atomic os.Mkdir + O_CREATE|O_EXCL owner marker). If
// .gs-action-cache-v1 already exists without a valid gitslice ownership marker
// (e.g. a pre-existing user directory or foreign marker), it NEVER claims
// ownership or overwrites the marker and returns an error.
func (s *DiskStore) ensureOwnedDataRoot() error {
	if s == nil {
		return fmt.Errorf("nil DiskStore")
	}
	if s.hasValidOwnerMarker() {
		return nil
	}
	s.ownerMu.Lock()
	defer s.ownerMu.Unlock()
	if s.hasValidOwnerMarker() {
		return nil
	}
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return fmt.Errorf("mkdir action store root: %w", err)
	}
	if err := os.Mkdir(s.dataRoot, 0o755); err == nil {
		f, oerr := os.OpenFile(s.ownerMarkerPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if oerr != nil {
			return fmt.Errorf("create action cache owner marker: %w", oerr)
		}
		_, werr := f.Write([]byte(actionCacheOwnerMarkerBody))
		cerr := f.Close()
		if werr != nil {
			return fmt.Errorf("write action cache owner marker: %w", werr)
		}
		if cerr != nil {
			return fmt.Errorf("close action cache owner marker: %w", cerr)
		}
		return nil
	} else if !os.IsExist(err) {
		return fmt.Errorf("mkdir action cache dir: %w", err)
	}
	if s.hasValidOwnerMarker() {
		return nil
	}
	return fmt.Errorf("action cache directory %q exists without a valid gitslice ownership marker", s.dataRoot)
}

// OpenDiskStore opens (creating if needed) a local content-addressed build store.
func OpenDiskStore(root string) (*DiskStore, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("empty action store root")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir action store: %w", err)
	}
	s := &DiskStore{
		root:        root,
		dataRoot:    filepath.Join(root, actionCacheDataSubdir),
		exportCache: make(map[string]string),
	}
	s.loadExportCache()
	return s, nil
}

// Root returns the filesystem directory backing this DiskStore.
func (s *DiskStore) Root() string {
	return s.root
}

func (s *DiskStore) resultPath(scope, actionKey string) string {
	hexKey := actionHex(actionKey)
	return filepath.Join(s.dataRoot, "scopes", sanitizeScope(scope), hexKey[:2], hexKey+".json")
}

func (s *DiskStore) latestTargetPath(scope, target string) string {
	sum := sha256.Sum256([]byte(target))
	hexKey := hex.EncodeToString(sum[:])
	return filepath.Join(s.dataRoot, "latest", sanitizeScope(scope), hexKey+".json")
}

func (s *DiskStore) byHandlePath(scope, handleHex string) string {
	return filepath.Join(s.dataRoot, "handles", sanitizeScope(scope), handleHex[:2], handleHex+".json")
}

// Lookup implements graph.ActionCacheLookup with strict draft-vs-main isolation.
func (s *DiskStore) Lookup(scope, actionKey string) (*graph.ActionResult, bool) {
	if s == nil || actionKey == "" {
		return nil, false
	}
	sc := sanitizeScope(scope)
	if res, ok := s.readResult(scope, actionKey); ok {
		return res, true
	}
	if sc != "main" {
		if res, ok := s.readResult("main", actionKey); ok {
			return res, true
		}
	}
	return nil, false
}

func (s *DiskStore) readResult(scope, actionKey string) (*graph.ActionResult, bool) {
	data, err := os.ReadFile(s.resultPath(scope, actionKey))
	if err != nil {
		return nil, false
	}
	res, err := graph.UnmarshalActionResult(data)
	if err != nil {
		return nil, false
	}
	return res, true
}

func (s *DiskStore) Put(scope string, res *graph.ActionResult) error {
	if s == nil {
		return fmt.Errorf("nil DiskStore")
	}
	if err := ValidateFullActionPut(res); err != nil {
		return err
	}
	if err := s.ensureOwnedDataRoot(); err != nil {
		return err
	}
	rawScope := canonicalScope(scope)
	cp := *res
	cp.Scope = rawScope
	if cp.CreatedAt == "" {
		cp.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	data, err := graph.MarshalActionResult(&cp)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.resultPath(rawScope, cp.ActionKey), data); err != nil {
		return err
	}
	if h, ok := parseHandleHex(ActionHandle(cp.ActionKey)); ok {
		_ = writeFileAtomic(s.byHandlePath(rawScope, h), data)
	}
	if cp.IsVerifiedFullPass() {
		_ = writeFileAtomic(s.latestTargetPath(rawScope, cp.Target), data)
	}
	_, _ = s.WriteArtifactBundle(rawScope, &cp)
	return nil
}

func (s *DiskStore) PutTestCase(scope string, res *graph.ActionResult) error {
	if s == nil || res == nil || res.ActionKey == "" {
		return fmt.Errorf("invalid test-case ActionResult")
	}
	if err := s.ensureOwnedDataRoot(); err != nil {
		return err
	}
	rawScope := canonicalScope(scope)
	cp := *res
	cp.Scope = rawScope
	cp.IsTestCase = true
	if cp.CreatedAt == "" {
		cp.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	data, err := graph.MarshalActionResult(&cp)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.resultPath(rawScope, cp.ActionKey), data)
}

func (s *DiskStore) LatestPassing(scope, target string) (*graph.ActionResult, bool) {
	if s == nil || target == "" {
		return nil, false
	}
	sc := sanitizeScope(scope)
	if data, err := os.ReadFile(s.latestTargetPath(scope, target)); err == nil {
		if res, err := graph.UnmarshalActionResult(data); err == nil && res.IsVerifiedFullPass() {
			return res, true
		}
	}
	if sc != "main" {
		if data, err := os.ReadFile(s.latestTargetPath("main", target)); err == nil {
			if res, err := graph.UnmarshalActionResult(data); err == nil && res.IsVerifiedFullPass() {
				return res, true
			}
		}
	}
	return nil, false
}

func (s *DiskStore) LookupByHandleOrKey(scope, ref string) (*graph.ActionResult, bool) {
	if s == nil || strings.TrimSpace(ref) == "" {
		return nil, false
	}
	trimmed := strings.TrimSpace(ref)
	if strings.HasPrefix(trimmed, "sha256:") {
		return s.Lookup(scope, trimmed)
	}
	if strings.HasPrefix(trimmed, "act_") {
		h, ok := parseHandleHex(trimmed)
		if !ok {
			return nil, false
		}
		if data, err := os.ReadFile(s.byHandlePath(scope, h)); err == nil {
			if res, err := graph.UnmarshalActionResult(data); err == nil {
				return res, true
			}
		}
		if sanitizeScope(scope) != "main" {
			if data, err := os.ReadFile(s.byHandlePath("main", h)); err == nil {
				if res, err := graph.UnmarshalActionResult(data); err == nil {
					return res, true
				}
			}
		}
		return nil, false
	}
	return s.LatestPassing(scope, trimmed)
}

func (s *DiskStore) PromoteDraftToMain(draftScope string) (int, error) {
	if s == nil || sanitizeScope(draftScope) == "main" {
		return 0, nil
	}
	srcRoot := filepath.Join(s.dataRoot, "scopes", sanitizeScope(draftScope))
	if _, err := os.Stat(srcRoot); err != nil {
		return 0, nil
	}
	var results []*graph.ActionResult
	err := filepath.WalkDir(srcRoot, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		res, err := graph.UnmarshalActionResult(data)
		if err != nil || res.ExitCode != 0 {
			return nil
		}
		results = append(results, res)
		return nil
	})
	if err != nil {
		return 0, err
	}
	// Promote in deterministic chronological order so the newest CreatedAt wins latest/main.
	sort.Slice(results, func(i, j int) bool {
		if results[i].CreatedAt != results[j].CreatedAt {
			return results[i].CreatedAt < results[j].CreatedAt
		}
		return results[i].ActionKey < results[j].ActionKey
	})
	promoted := 0
	for _, res := range results {
		if res.IsTestCase {
			if err := s.PutTestCase("main", res); err != nil {
				return promoted, err
			}
			promoted++
			continue
		}
		if !res.IsVerifiedFullPass() {
			continue
		}
		if err := s.Put("main", res); err != nil {
			return promoted, err
		}
		promoted++
	}
	return promoted, nil
}

func (s *DiskStore) GetExportHash(relPath, contentSHA256 string) (string, bool) {
	if s == nil || contentSHA256 == "" {
		return "", false
	}
	s.exportMu.RLock()
	hash, ok := s.exportCache[relPath+"|"+contentSHA256]
	s.exportMu.RUnlock()
	return hash, ok
}

func (s *DiskStore) SetExportHash(relPath, contentSHA256, exportHash string) {
	if s == nil || contentSHA256 == "" {
		return
	}
	s.exportMu.Lock()
	k := relPath + "|" + contentSHA256
	if prev, exists := s.exportCache[k]; !exists || prev != exportHash {
		s.exportCache[k] = exportHash
		s.exportDirty = true
	}
	s.exportMu.Unlock()
}

func (s *DiskStore) FlushExportCache() error {
	if s == nil {
		return nil
	}
	s.exportMu.Lock()
	if !s.exportDirty {
		s.exportMu.Unlock()
		return nil
	}
	cp := make(map[string]string, len(s.exportCache))
	for k, v := range s.exportCache {
		cp[k] = v
	}
	s.exportDirty = false
	s.exportMu.Unlock()

	if err := s.ensureOwnedDataRoot(); err != nil {
		return err
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.dataRoot, "export_hashes_v1.json"), data)
}

func (s *DiskStore) loadExportCache() {
	data, err := os.ReadFile(filepath.Join(s.dataRoot, "export_hashes_v1.json"))
	if err != nil {
		return
	}
	var m map[string]string
	if json.Unmarshal(data, &m) == nil && m != nil {
		s.exportCache = m
	}
}

func (s *DiskStore) Stats() StoreStats {
	st := StoreStats{Root: s.root}
	s.exportMu.RLock()
	st.ExportHashes = len(s.exportCache)
	s.exportMu.RUnlock()
	scopesDir := filepath.Join(s.dataRoot, "scopes")
	_ = filepath.WalkDir(scopesDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			st.ActionCount++
			st.TotalBytes += info.Size()
		}
		return nil
	})
	return st
}

func isOwnedArtifactBundleDir(dir string) bool {
	if !isRealDir(dir) {
		return false
	}
	base := filepath.Base(dir)
	if !strings.HasPrefix(base, "act_") || len(base) < 16 || !isLowerHex(strings.TrimPrefix(base, "act_")) {
		return false
	}
	markerPath := filepath.Join(dir, artifactBundleMarkerFile)
	mInfo, err := os.Lstat(markerPath)
	if err != nil || !mInfo.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(markerPath)
	if err != nil || string(raw) != artifactBundleMarkerBody {
		return false
	}
	actInfo, err := os.Lstat(filepath.Join(dir, "action.json"))
	return err == nil && actInfo.Mode().IsRegular()
}

func isKnownArtifactBundleFile(name string) bool {
	switch name {
	case "SUMMARY.md", "output.log", "action.json", "inputs.json", "trace.json", "diagnostics.json", "tests.json", artifactBundleMarkerFile:
		return true
	default:
		return false
	}
}

func isHexShard(s string) bool {
	if len(s) != 2 {
		return false
	}
	for i := 0; i < 2; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *DiskStore) isPrunableCacheFile(sub, absPath string) bool {
	info, err := os.Lstat(absPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	subRoot := filepath.Join(s.dataRoot, sub)
	rel, err := filepath.Rel(subRoot, absPath)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	switch sub {
	case "scopes":
		// scopes/<scope>/<2-hex>/<64-hex>.json
		if len(parts) != 3 || !isHexShard(parts[1]) {
			return false
		}
		hexPart, ok := strings.CutSuffix(parts[2], ".json")
		return ok && len(hexPart) == 64 && isLowerHex(hexPart)
	case "handles":
		// handles/<scope>/<2-hex>/<12+-hex>.json
		if len(parts) != 3 || !isHexShard(parts[1]) {
			return false
		}
		hexPart, ok := strings.CutSuffix(parts[2], ".json")
		return ok && len(hexPart) >= 12 && isLowerHex(hexPart)
	case "latest":
		// latest/<scope>/<64-hex>.json
		if len(parts) != 2 {
			return false
		}
		hexPart, ok := strings.CutSuffix(parts[1], ".json")
		return ok && len(hexPart) == 64 && isLowerHex(hexPart)
	case "base_src":
		// base_src/<2-hex>/<64-hex>.bin
		if len(parts) != 2 || !isHexShard(parts[0]) {
			return false
		}
		hexPart, ok := strings.CutSuffix(parts[1], ".bin")
		return ok && len(hexPart) == 64 && isLowerHex(hexPart)
	case "ownership":
		// ownership/<scope>.gs-ownership.json
		return len(parts) == 1 && strings.HasSuffix(parts[0], ".gs-ownership.json")
	case "last":
		// last/<workspaceID>/<scope>.gs-last.json
		return len(parts) == 2 && strings.HasSuffix(parts[1], ".gs-last.json")
	case "artifacts":
		// artifacts/_index/<scope>/handles/<2-hex>/<12+-hex>.txt
		// artifacts/_index/<scope>/targets/<64-hex>.txt
		if len(parts) == 5 && parts[0] == "_index" && parts[2] == "handles" && isHexShard(parts[3]) {
			hexPart, ok := strings.CutSuffix(parts[4], ".txt")
			return ok && len(hexPart) >= 12 && isLowerHex(hexPart)
		}
		if len(parts) == 4 && parts[0] == "_index" && parts[2] == "targets" {
			hexPart, ok := strings.CutSuffix(parts[3], ".txt")
			return ok && len(hexPart) == 64 && isLowerHex(hexPart)
		}
		// artifacts/<scope>/<target_slug>/act_<hex>/<known-bundle-file>
		if len(parts) == 4 && isKnownArtifactBundleFile(parts[3]) {
			return isOwnedArtifactBundleDir(filepath.Dir(absPath))
		}
		return false
	default:
		return false
	}
}

func (s *DiskStore) Prune(maxBytes int64, dryRun bool) (PruneResult, error) {
	res := PruneResult{
		Root:        s.root,
		DryRun:      dryRun,
		BudgetBytes: maxBytes,
	}
	if s == nil || !s.hasValidOwnerMarker() {
		return res, nil
	}
	type entry struct {
		path    string
		size    int64
		modTime time.Time
	}
	var entries []entry
	subs := []string{"scopes", "handles", "artifacts"}
	if maxBytes <= 0 {
		subs = []string{"scopes", "handles", "latest", "base_src", "ownership", "last", "artifacts"}
	}
	for _, sub := range subs {
		dir := filepath.Join(s.dataRoot, sub)
		if !isRealDir(dir) {
			continue
		}
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !s.isPrunableCacheFile(sub, p) {
				return nil
			}
			if info, err := d.Info(); err == nil {
				entries = append(entries, entry{path: p, size: info.Size(), modTime: info.ModTime()})
				res.BeforeBytes += info.Size()
			}
			return nil
		})
	}
	if maxBytes <= 0 {
		expPath := filepath.Join(s.dataRoot, "export_hashes_v1.json")
		if info, err := os.Lstat(expPath); err == nil && info.Mode().IsRegular() {
			entries = append(entries, entry{path: expPath, size: info.Size(), modTime: info.ModTime()})
			res.BeforeBytes += info.Size()
		}
	}
	res.AfterBytes = res.BeforeBytes
	if maxBytes > 0 && res.BeforeBytes <= maxBytes {
		return res, nil
	}
	targetBytes := int64(0)
	if maxBytes > 0 {
		targetBytes = (maxBytes * 85) / 100
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].modTime.Before(entries[j].modTime)
	})
	removedParents := make(map[string]bool)
	for _, e := range entries {
		if maxBytes > 0 && res.AfterBytes <= targetBytes {
			break
		}
		if !dryRun {
			if err := os.Remove(e.path); err != nil {
				continue
			}
			removedParents[filepath.Dir(e.path)] = true
		}
		res.RemovedFiles++
		res.Reclaimed += e.size
		res.AfterBytes -= e.size
	}
	if !dryRun {
		// Remove now-empty owned bundle/shard directories non-recursively.
		for dir := range removedParents {
			if dir != s.dataRoot {
				_ = os.Remove(dir)
			}
		}
	}
	if maxBytes <= 0 && !dryRun {
		s.exportMu.Lock()
		s.exportCache = make(map[string]string)
		s.exportDirty = false
		s.exportMu.Unlock()
	}
	return res, nil
}

func (s *DiskStore) lastReportPath(workspaceID, scope string) string {
	return filepath.Join(s.dataRoot, "last", sanitizeWorkspaceID(workspaceID), sanitizeScope(scope)+".gs-last.json")
}

func (s *DiskStore) SaveLastReport(workspaceID, scope string, data []byte) error {
	if s == nil || len(data) == 0 {
		return nil
	}
	if err := s.ensureOwnedDataRoot(); err != nil {
		return err
	}
	return writeFileAtomic(s.lastReportPath(workspaceID, scope), data)
}

func (s *DiskStore) LoadLastReport(workspaceID, scope string) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	data, err := os.ReadFile(s.lastReportPath(workspaceID, scope))
	if err != nil {
		return nil, false
	}
	return data, true
}

func (s *DiskStore) SaveBaseFile(relPath string, data []byte) {
	if s == nil || relPath == "" || len(data) == 0 || len(data) > 2<<20 {
		return
	}
	if err := s.ensureOwnedDataRoot(); err != nil {
		return
	}
	sum := sha256.Sum256([]byte(relPath))
	hexKey := hex.EncodeToString(sum[:])
	_ = writeFileAtomic(filepath.Join(s.dataRoot, "base_src", hexKey[:2], hexKey+".bin"), data)
}

func (s *DiskStore) LoadBaseFile(relPath string) ([]byte, bool) {
	if s == nil || relPath == "" {
		return nil, false
	}
	sum := sha256.Sum256([]byte(relPath))
	hexKey := hex.EncodeToString(sum[:])
	data, err := os.ReadFile(filepath.Join(s.dataRoot, "base_src", hexKey[:2], hexKey+".bin"))
	if err != nil {
		return nil, false
	}
	return data, true
}

func (s *DiskStore) ownershipPath(scope string) string {
	return filepath.Join(s.dataRoot, "ownership", sanitizeScope(scope)+".gs-ownership.json")
}

func (s *DiskStore) SaveBaseOwnership(scope string, fileToTargets map[string][]string) error {
	if s == nil || len(fileToTargets) == 0 {
		return nil
	}
	if err := s.ensureOwnedDataRoot(); err != nil {
		return err
	}
	data, err := json.Marshal(fileToTargets)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.ownershipPath(scope), data)
}

func (s *DiskStore) LoadBaseOwnership(scope string) map[string][]string {
	if s == nil {
		return nil
	}
	load := func(sc string) map[string][]string {
		data, err := os.ReadFile(s.ownershipPath(sc))
		if err != nil {
			return nil
		}
		var m map[string][]string
		if json.Unmarshal(data, &m) != nil || len(m) == 0 {
			return nil
		}
		return m
	}
	if m := load(scope); len(m) > 0 {
		return m
	}
	if sanitizeScope(scope) != "main" {
		return load("main")
	}
	return nil
}

func writeFileAtomic(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".build-act-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

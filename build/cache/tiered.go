package cache

import (
	"strings"

	"gitslice.io/gitslice/build/graph"
)

// TieredStore composes a fast L1 Store (e.g. local DiskStore or MemoryStore)
// with a shared/remote L2 Store (e.g. team CAS or server BuildService). Reads
// check L1 first and backfill from L2 on miss; writes propagate to both tiers.
type TieredStore struct {
	L1 Store
	L2 Store
}

var _ Store = (*TieredStore)(nil)

// NewTieredStore creates an L1+L2 composite Store.
func NewTieredStore(l1, l2 Store) *TieredStore {
	return &TieredStore{L1: l1, L2: l2}
}

func (t *TieredStore) Lookup(scope, actionKey string) (*graph.ActionResult, bool) {
	if t.L1 != nil {
		if res, ok := t.L1.Lookup(scope, actionKey); ok {
			return res, true
		}
	}
	if t.L2 != nil {
		if res, ok := t.L2.Lookup(scope, actionKey); ok {
			if t.L1 != nil {
				backfillScope := strings.TrimSpace(res.Scope)
				if backfillScope == "" {
					backfillScope = scope
				}
				if res.IsTestCase {
					_ = t.L1.PutTestCase(backfillScope, res)
				} else {
					_ = t.L1.Put(backfillScope, res)
				}
			}
			return res, true
		}
	}
	return nil, false
}

func (t *TieredStore) Put(scope string, res *graph.ActionResult) error {
	var firstErr error
	if t.L1 != nil {
		if err := t.L1.Put(scope, res); err != nil {
			firstErr = err
		}
	}
	if t.L2 != nil {
		if err := t.L2.Put(scope, res); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (t *TieredStore) PutTestCase(scope string, res *graph.ActionResult) error {
	var firstErr error
	if t.L1 != nil {
		if err := t.L1.PutTestCase(scope, res); err != nil {
			firstErr = err
		}
	}
	if t.L2 != nil {
		if err := t.L2.PutTestCase(scope, res); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (t *TieredStore) LatestPassing(scope, target string) (*graph.ActionResult, bool) {
	if t.L1 != nil {
		if res, ok := t.L1.LatestPassing(scope, target); ok {
			return res, true
		}
	}
	if t.L2 != nil {
		return t.L2.LatestPassing(scope, target)
	}
	return nil, false
}

func (t *TieredStore) LookupByHandleOrKey(scope, ref string) (*graph.ActionResult, bool) {
	if t.L1 != nil {
		if res, ok := t.L1.LookupByHandleOrKey(scope, ref); ok {
			return res, true
		}
	}
	if t.L2 != nil {
		return t.L2.LookupByHandleOrKey(scope, ref)
	}
	return nil, false
}

func (t *TieredStore) PromoteDraftToMain(draftScope string) (int, error) {
	n := 0
	var err error
	if t.L1 != nil {
		n, err = t.L1.PromoteDraftToMain(draftScope)
	}
	if t.L2 != nil {
		n2, err2 := t.L2.PromoteDraftToMain(draftScope)
		n += n2
		if err == nil {
			err = err2
		}
	}
	return n, err
}

func (t *TieredStore) GetExportHash(relPath, contentSHA256 string) (string, bool) {
	if t.L1 != nil {
		if h, ok := t.L1.GetExportHash(relPath, contentSHA256); ok {
			return h, true
		}
	}
	if t.L2 != nil {
		if h, ok := t.L2.GetExportHash(relPath, contentSHA256); ok {
			if t.L1 != nil {
				t.L1.SetExportHash(relPath, contentSHA256, h)
			}
			return h, true
		}
	}
	return "", false
}

func (t *TieredStore) SetExportHash(relPath, contentSHA256, exportHash string) {
	if t.L1 != nil {
		t.L1.SetExportHash(relPath, contentSHA256, exportHash)
	}
	if t.L2 != nil {
		t.L2.SetExportHash(relPath, contentSHA256, exportHash)
	}
}

func (t *TieredStore) FlushExportCache() error {
	var err error
	if t.L1 != nil {
		err = t.L1.FlushExportCache()
	}
	if t.L2 != nil {
		if err2 := t.L2.FlushExportCache(); err == nil {
			err = err2
		}
	}
	return err
}

func (t *TieredStore) SaveBaseFile(relPath string, data []byte) {
	if t.L1 != nil {
		t.L1.SaveBaseFile(relPath, data)
	}
	if t.L2 != nil {
		t.L2.SaveBaseFile(relPath, data)
	}
}

func (t *TieredStore) LoadBaseFile(relPath string) ([]byte, bool) {
	if t.L1 != nil {
		if b, ok := t.L1.LoadBaseFile(relPath); ok {
			return b, true
		}
	}
	if t.L2 != nil {
		return t.L2.LoadBaseFile(relPath)
	}
	return nil, false
}

func (t *TieredStore) SaveBaseOwnership(scope string, fileToTargets map[string][]string) error {
	var firstErr error
	if t.L1 != nil {
		if err := t.L1.SaveBaseOwnership(scope, fileToTargets); err != nil {
			firstErr = err
		}
	}
	if t.L2 != nil {
		if err := t.L2.SaveBaseOwnership(scope, fileToTargets); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (t *TieredStore) LoadBaseOwnership(scope string) map[string][]string {
	if t.L1 != nil {
		if m := t.L1.LoadBaseOwnership(scope); len(m) > 0 {
			return m
		}
	}
	if t.L2 != nil {
		if m := t.L2.LoadBaseOwnership(scope); len(m) > 0 {
			if t.L1 != nil {
				_ = t.L1.SaveBaseOwnership(scope, m)
			}
			return m
		}
	}
	return nil
}

func (t *TieredStore) SaveLastReport(workspaceID, scope string, data []byte) error {
	if t.L1 != nil {
		return t.L1.SaveLastReport(workspaceID, scope, data)
	}
	if t.L2 != nil {
		return t.L2.SaveLastReport(workspaceID, scope, data)
	}
	return nil
}

func (t *TieredStore) LoadLastReport(workspaceID, scope string) ([]byte, bool) {
	if t.L1 != nil {
		if b, ok := t.L1.LoadLastReport(workspaceID, scope); ok {
			return b, true
		}
	}
	if t.L2 != nil {
		return t.L2.LoadLastReport(workspaceID, scope)
	}
	return nil, false
}

func (t *TieredStore) WriteArtifactBundle(scope string, res *graph.ActionResult) (string, error) {
	var dir string
	var firstErr error
	if t.L1 != nil {
		d, err := t.L1.WriteArtifactBundle(scope, res)
		if err != nil {
			firstErr = err
		} else if d != "" {
			dir = d
		}
	}
	if t.L2 != nil {
		d, err := t.L2.WriteArtifactBundle(scope, res)
		if err != nil && firstErr == nil {
			firstErr = err
		} else if dir == "" && d != "" {
			dir = d
		}
	}
	return dir, firstErr
}

func (t *TieredStore) ArtifactDir(scope, ref string) (string, bool) {
	if t.L1 != nil {
		if d, ok := t.L1.ArtifactDir(scope, ref); ok {
			return d, true
		}
	}
	if t.L2 != nil {
		return t.L2.ArtifactDir(scope, ref)
	}
	return "", false
}

func (t *TieredStore) Stats() StoreStats {
	if t.L1 != nil {
		return t.L1.Stats()
	}
	if t.L2 != nil {
		return t.L2.Stats()
	}
	return StoreStats{}
}

func (t *TieredStore) Prune(maxBytes int64, dryRun bool) (PruneResult, error) {
	if t.L1 != nil {
		return t.L1.Prune(maxBytes, dryRun)
	}
	return PruneResult{DryRun: dryRun, BudgetBytes: maxBytes}, nil
}

package derived

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
)

const (
	// SkeletonManifestsName is the registered deriver name for stripped
	// path/directory skeleton manifests.
	SkeletonManifestsName = "skeleton_manifests"
	// SkeletonManifestsVersion is the current schema version for skeleton_manifests.
	SkeletonManifestsVersion = 1

	skeletonDigestDomain = "gitslice.skeleton.v1\x00"
)

var emptySkeletonID = computeSkeletonID(nil)

// EmptySkeletonID returns the canonical SkeletonID of an empty directory.
func EmptySkeletonID() string {
	return emptySkeletonID
}

// SkeletonEntry describes a single direct child in a SkeletonManifest.
// It intentionally omits blob IDs, content hashes, sizes, and file modes so
// pure file-content edits leave the directory's SkeletonID invariant.
type SkeletonEntry struct {
	Name            string `json:"name"`
	Kind            string `json:"kind"`
	ChildSkeletonID string `json:"child_skeleton_id,omitempty"`
}

// SkeletonManifest is the per-tree_id stripped directory skeleton.
type SkeletonManifest struct {
	TreeID     string          `json:"tree_id"`
	SkeletonID string          `json:"skeleton_id"`
	Entries    []SkeletonEntry `json:"entries"`
}

// SkeletonNode is the content-addressed skeleton node keyed solely by
// SkeletonID, allowing DiffSkeleton to traverse only subtrees whose structure
// actually differs without reading treestore nodes or blob metadata.
type SkeletonNode struct {
	SkeletonID string          `json:"skeleton_id"`
	Entries    []SkeletonEntry `json:"entries"`
}

// SkeletonCommit is the commit-level derived artifact for "skeleton_manifests" v1.
type SkeletonCommit struct {
	CommitID   string           `json:"commit_id"`
	RootTreeID string           `json:"root_tree_id"`
	Root       SkeletonManifest `json:"root"`
}

// SkeletonChangeOp classifies a structural path difference between two trees.
type SkeletonChangeOp string

const (
	SkeletonOpAdded       SkeletonChangeOp = "added"
	SkeletonOpRemoved     SkeletonChangeOp = "removed"
	SkeletonOpKindChanged SkeletonChangeOp = "kind_changed"
)

// SkeletonChange describes a single added, removed, or kind-changed path found
// by DiffSkeleton.
type SkeletonChange struct {
	Path    string           `json:"path"`
	Op      SkeletonChangeOp `json:"op"`
	OldKind string           `json:"old_kind,omitempty"`
	NewKind string           `json:"new_kind,omitempty"`
}

// SkeletonManifestsDeriver computes stripped path/directory-only skeleton
// manifests incrementally by reusing unchanged subtrees by tree_id.
type SkeletonManifestsDeriver struct{}

// NewSkeletonManifestsDeriver constructs a v1 skeleton_manifests deriver.
func NewSkeletonManifestsDeriver() *SkeletonManifestsDeriver {
	return &SkeletonManifestsDeriver{}
}

func (d *SkeletonManifestsDeriver) Name() string { return SkeletonManifestsName }
func (d *SkeletonManifestsDeriver) Version() int { return SkeletonManifestsVersion }

// Derive computes the SkeletonCommit for commit, reusing an already-derived
// parent commit if the root tree is identical, and otherwise deriving
// incrementally via content-addressed subtree reuse.
func (d *SkeletonManifestsDeriver) Derive(ctx context.Context, env *Env, commit *corev1.Commit) (any, error) {
	rootTreeID := commit.GetRootTreeId()
	if rootTreeID == "" {
		rootTreeID = treestore.EmptyRootID()
	}
	for _, parentID := range commit.GetParentIds() {
		if parentVal, ok, err := env.ParentArtifact(ctx, parentID); err == nil && ok {
			if parentSC, valid := parentVal.(*SkeletonCommit); valid && parentSC.RootTreeID == rootTreeID {
				return &SkeletonCommit{
					CommitID:   commit.GetId(),
					RootTreeID: rootTreeID,
					Root:       cloneSkeletonManifestValue(parentSC.Root),
				}, nil
			}
		}
	}

	rootVal, err := env.DeriveTree(ctx, d, rootTreeID)
	if err != nil {
		return nil, err
	}
	rootManifest, ok := rootVal.(*SkeletonManifest)
	if !ok {
		return nil, fmt.Errorf("derived: unexpected skeleton tree artifact type %T", rootVal)
	}
	return &SkeletonCommit{
		CommitID:   commit.GetId(),
		RootTreeID: rootTreeID,
		Root:       cloneSkeletonManifestValue(*rootManifest),
	}, nil
}

// DeriveTree computes the SkeletonManifest for treeID, reusing unchanged child
// subtrees in O(changed directories) and persisting the deduplicated
// SkeletonNode keyed by SkeletonID for fast structural diffing.
func (d *SkeletonManifestsDeriver) DeriveTree(ctx context.Context, env *Env, treeID string) (any, error) {
	if treeID == "" {
		treeID = treestore.EmptyRootID()
	}
	entries, err := env.Trees().ListDirectory(ctx, treeID, "/")
	if err != nil {
		return nil, err
	}
	sortTreeEntriesByName(entries)

	var dirIndices []int
	for i := range entries {
		if entries[i].Kind == "directory" {
			dirIndices = append(dirIndices, i)
		}
	}

	childSkelIDs := make([]string, len(entries))
	if len(dirIndices) == 1 {
		idx := dirIndices[0]
		childTreeID := entries[idx].TreeID
		if childTreeID == "" {
			childTreeID = treestore.EmptyRootID()
		}
		val, err := env.DeriveTree(ctx, d, childTreeID)
		if err != nil {
			return nil, err
		}
		child, ok := val.(*SkeletonManifest)
		if !ok {
			return nil, fmt.Errorf("derived: unexpected child skeleton type %T", val)
		}
		childSkelIDs[idx] = child.SkeletonID
	} else if len(dirIndices) > 1 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(childDeriveConcurrency)
		for _, idx := range dirIndices {
			i := idx
			childTreeID := entries[i].TreeID
			if childTreeID == "" {
				childTreeID = treestore.EmptyRootID()
			}
			g.Go(func() error {
				val, err := env.DeriveTree(gctx, d, childTreeID)
				if err != nil {
					return err
				}
				child, ok := val.(*SkeletonManifest)
				if !ok {
					return fmt.Errorf("derived: unexpected child skeleton type %T", val)
				}
				childSkelIDs[i] = child.SkeletonID
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}

	skelEntries := make([]SkeletonEntry, len(entries))
	for i := range entries {
		e := &entries[i]
		skelEntries[i] = SkeletonEntry{
			Name:            e.Name,
			Kind:            e.Kind,
			ChildSkeletonID: childSkelIDs[i],
		}
	}

	skelID := computeSkeletonID(skelEntries)
	manifest := &SkeletonManifest{
		TreeID:     treeID,
		SkeletonID: skelID,
		Entries:    skelEntries,
	}

	if err := env.manager.storeSkeletonNode(ctx, d.Version(), &SkeletonNode{
		SkeletonID: skelID,
		Entries:    skelEntries,
	}); err != nil {
		return nil, err
	}
	return manifest, nil
}

func (d *SkeletonManifestsDeriver) Encode(value any) ([]byte, error) {
	sc, ok := value.(*SkeletonCommit)
	if !ok || sc == nil {
		return nil, fmt.Errorf("derived: expected *SkeletonCommit, got %T", value)
	}
	return json.Marshal(sc)
}

func (d *SkeletonManifestsDeriver) Decode(data []byte) (any, error) {
	var sc SkeletonCommit
	if err := json.Unmarshal(data, &sc); err != nil {
		return nil, err
	}
	sortSkeletonEntries(sc.Root.Entries)
	return &sc, nil
}

func (d *SkeletonManifestsDeriver) EncodeTree(value any) ([]byte, error) {
	sm, ok := value.(*SkeletonManifest)
	if !ok || sm == nil {
		return nil, fmt.Errorf("derived: expected *SkeletonManifest, got %T", value)
	}
	return json.Marshal(sm)
}

func (d *SkeletonManifestsDeriver) DecodeTree(data []byte) (any, error) {
	var sm SkeletonManifest
	if err := json.Unmarshal(data, &sm); err != nil {
		return nil, err
	}
	sortSkeletonEntries(sm.Entries)
	return &sm, nil
}

func (d *SkeletonManifestsDeriver) Clone(value any) any {
	sc, ok := value.(*SkeletonCommit)
	if !ok || sc == nil {
		return value
	}
	return &SkeletonCommit{
		CommitID:   sc.CommitID,
		RootTreeID: sc.RootTreeID,
		Root:       cloneSkeletonManifestValue(sc.Root),
	}
}

func (d *SkeletonManifestsDeriver) CloneTree(value any) any {
	sm, ok := value.(*SkeletonManifest)
	if !ok || sm == nil {
		return value
	}
	cp := cloneSkeletonManifestValue(*sm)
	return &cp
}

func computeSkeletonID(entries []SkeletonEntry) string {
	h := sha256.New()
	h.Write([]byte(skeletonDigestDomain))
	for i := range entries {
		e := &entries[i]
		h.Write([]byte(e.Kind))
		h.Write([]byte{0})
		h.Write([]byte(e.Name))
		h.Write([]byte{0})
		h.Write([]byte(e.ChildSkeletonID))
		h.Write([]byte{'\n'})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func cloneSkeletonEntries(entries []SkeletonEntry) []SkeletonEntry {
	if entries == nil {
		return nil
	}
	out := make([]SkeletonEntry, len(entries))
	copy(out, entries)
	return out
}

func cloneSkeletonManifestValue(sm SkeletonManifest) SkeletonManifest {
	return SkeletonManifest{
		TreeID:     sm.TreeID,
		SkeletonID: sm.SkeletonID,
		Entries:    cloneSkeletonEntries(sm.Entries),
	}
}

func cloneSkeletonNode(n *SkeletonNode) *SkeletonNode {
	if n == nil {
		return nil
	}
	return &SkeletonNode{
		SkeletonID: n.SkeletonID,
		Entries:    cloneSkeletonEntries(n.Entries),
	}
}

func sortSkeletonEntries(entries []SkeletonEntry) {
	for i := 1; i < len(entries); i++ {
		if entries[i].Name < entries[i-1].Name {
			sort.Slice(entries, func(a, b int) bool { return entries[a].Name < entries[b].Name })
			return
		}
	}
}

func (m *Manager) storeSkeletonNode(ctx context.Context, version int, node *SkeletonNode) error {
	if node == nil || node.SkeletonID == emptySkeletonID {
		return nil
	}
	nk := skeletonNodeCacheKey{skeletonID: node.SkeletonID, version: version}
	if _, hit := m.nodeCache.Get(nk); hit {
		return nil
	}
	key, err := SkeletonNodeKey(version, node.SkeletonID)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(node)
	if err != nil {
		return fmt.Errorf("encode skeleton node %s: %w", node.SkeletonID, err)
	}
	if err := writeCompressedObject(ctx, m.objects, key, encoded); err != nil {
		return err
	}
	m.nodeCache.Put(nk, node, time.Time{})
	return nil
}

func (m *Manager) loadSkeletonNode(ctx context.Context, version int, skeletonID string) (*SkeletonNode, error) {
	if skeletonID == "" || skeletonID == emptySkeletonID {
		return &SkeletonNode{SkeletonID: emptySkeletonID}, nil
	}
	nk := skeletonNodeCacheKey{skeletonID: skeletonID, version: version}
	if node, hit := m.nodeCache.Get(nk); hit {
		m.skeletonNodeCacheHits.Add(1)
		return node, nil
	}
	key, err := SkeletonNodeKey(version, skeletonID)
	if err != nil {
		return nil, err
	}
	sfKey := fmt.Sprintf("skelnode:v%d:%s", version, skeletonID)
	return m.nodeCache.GetOrLoad(ctx, nk, sfKey, func(loadCtx context.Context) (*SkeletonNode, time.Time, bool, error) {
		raw, found, err := readCompressedObject(loadCtx, m.objects, key)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if !found {
			return nil, time.Time{}, false, fmt.Errorf("%w: skeleton node %s", storage.ErrNotFound, skeletonID)
		}
		var node SkeletonNode
		if err := json.Unmarshal(raw, &node); err != nil {
			return nil, time.Time{}, false, fmt.Errorf("decode skeleton node %s: %w", skeletonID, err)
		}
		sortSkeletonEntries(node.Entries)
		m.skeletonNodeObjectHits.Add(1)
		return &node, time.Time{}, true, nil
	})
}

// GetSkeletonManifest returns the SkeletonManifest for dirPath at commitID.
func (m *Manager) GetSkeletonManifest(ctx context.Context, commitID, dirPath string) (*SkeletonManifest, error) {
	p, err := normalizeDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	val, err := m.DeriveOrGet(ctx, commitID, SkeletonManifestsName)
	if err != nil {
		return nil, err
	}
	sc, ok := val.(*SkeletonCommit)
	if !ok || sc == nil {
		return nil, fmt.Errorf("derived: unexpected skeleton commit artifact type %T", val)
	}
	if p == "/" {
		cp := cloneSkeletonManifestValue(sc.Root)
		return &cp, nil
	}
	return m.GetSkeletonManifestAtTree(ctx, sc.RootTreeID, p)
}

// GetSkeletonManifestAtTree returns the SkeletonManifest for dirPath rooted at
// rootTreeID.
func (m *Manager) GetSkeletonManifestAtTree(ctx context.Context, rootTreeID, dirPath string) (*SkeletonManifest, error) {
	p, err := normalizeDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	if rootTreeID == "" {
		rootTreeID = treestore.EmptyRootID()
	}
	if _, err := ParseSHA256ID(rootTreeID); err != nil {
		return nil, err
	}
	targetTreeID := rootTreeID
	if p != "/" {
		entry, err := m.trees.GetEntry(ctx, rootTreeID, p)
		if err != nil {
			if isNotFound(err) {
				return nil, fmt.Errorf("%w: %s", storage.ErrNotFound, p)
			}
			return nil, err
		}
		if entry.Kind != "directory" {
			return nil, fmt.Errorf("%w: %w: %s", storage.ErrInvalid, ErrNotDirectory, p)
		}
		targetTreeID = entry.TreeID
		if targetTreeID == "" {
			targetTreeID = treestore.EmptyRootID()
		}
	}
	val, err := m.DeriveOrGetTree(ctx, targetTreeID, SkeletonManifestsName)
	if err != nil {
		return nil, err
	}
	sm, ok := val.(*SkeletonManifest)
	if !ok || sm == nil {
		return nil, fmt.Errorf("derived: unexpected skeleton tree artifact type %T", val)
	}
	return sm, nil
}

// DiffCommitSkeletons computes structural path differences (added, removed,
// kind-changed) between two commits using their skeleton manifests.
func (m *Manager) DiffCommitSkeletons(ctx context.Context, commitA, commitB string) ([]SkeletonChange, error) {
	if commitA == commitB {
		if _, err := ParseSHA256ID(commitA); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var rootA, rootB *SkeletonCommit
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		v, err := m.DeriveOrGet(gctx, commitA, SkeletonManifestsName)
		if err != nil {
			return err
		}
		var ok bool
		rootA, ok = v.(*SkeletonCommit)
		if !ok {
			return fmt.Errorf("derived: unexpected skeleton commit type %T", v)
		}
		return nil
	})
	g.Go(func() error {
		v, err := m.DeriveOrGet(gctx, commitB, SkeletonManifestsName)
		if err != nil {
			return err
		}
		var ok bool
		rootB, ok = v.(*SkeletonCommit)
		if !ok {
			return fmt.Errorf("derived: unexpected skeleton commit type %T", v)
		}
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	d, ok := m.Deriver(SkeletonManifestsName)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDeriver, SkeletonManifestsName)
	}
	return m.diffSkeletonManifests(ctx, d.Version(), &rootA.Root, &rootB.Root, "")
}

// DiffSkeleton identifies all added, removed, and kind-changed paths between
// treeA and treeB, skipping any subtree whose SkeletonID matches on both sides
// (even if file contents, modes, or sizes changed inside that directory).
func (m *Manager) DiffSkeleton(ctx context.Context, treeA, treeB string) ([]SkeletonChange, error) {
	return m.DiffSkeletonUnder(ctx, treeA, treeB, "")
}

// DiffSkeletonUnder behaves like DiffSkeleton, prefixing reported paths with
// basePrefix ("" or "/foo/bar").
func (m *Manager) DiffSkeletonUnder(ctx context.Context, treeA, treeB, basePrefix string) ([]SkeletonChange, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if treeA == "" {
		treeA = treestore.EmptyRootID()
	}
	if treeB == "" {
		treeB = treestore.EmptyRootID()
	}
	if _, err := ParseSHA256ID(treeA); err != nil {
		return nil, err
	}
	if _, err := ParseSHA256ID(treeB); err != nil {
		return nil, err
	}
	if basePrefix != "" {
		norm, err := normalizeDirPath(basePrefix)
		if err != nil {
			return nil, err
		}
		if norm == "/" {
			basePrefix = ""
		} else {
			basePrefix = norm
		}
	}
	if treeA == treeB {
		return nil, nil
	}

	d, ok := m.Deriver(SkeletonManifestsName)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDeriver, SkeletonManifestsName)
	}
	version := d.Version()

	var skelA, skelB *SkeletonManifest
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		v, err := m.DeriveOrGetTree(gctx, treeA, SkeletonManifestsName)
		if err != nil {
			return err
		}
		var ok bool
		skelA, ok = v.(*SkeletonManifest)
		if !ok {
			return fmt.Errorf("derived: unexpected skeleton manifest type %T", v)
		}
		return nil
	})
	g.Go(func() error {
		v, err := m.DeriveOrGetTree(gctx, treeB, SkeletonManifestsName)
		if err != nil {
			return err
		}
		var ok bool
		skelB, ok = v.(*SkeletonManifest)
		if !ok {
			return fmt.Errorf("derived: unexpected skeleton manifest type %T", v)
		}
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return m.diffSkeletonManifests(ctx, version, skelA, skelB, basePrefix)
}

func (m *Manager) diffSkeletonManifests(ctx context.Context, version int, skelA, skelB *SkeletonManifest, prefix string) ([]SkeletonChange, error) {
	if skelA.SkeletonID == skelB.SkeletonID {
		return nil, nil
	}
	var out []SkeletonChange
	if err := m.diffSkeletonEntries(ctx, version, skelA.Entries, skelB.Entries, prefix, 0, &out); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Op < out[j].Op
	})
	return out, nil
}

func (m *Manager) diffSkeletonEntries(
	ctx context.Context,
	version int,
	entriesA, entriesB []SkeletonEntry,
	prefix string,
	depth int,
	out *[]SkeletonChange,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > defaultMaxTreeDepth {
		return fmt.Errorf("%w: skeleton diff depth %d at %s", ErrMaxDepthExceeded, depth, prefix)
	}
	i, j := 0, 0
	for i < len(entriesA) || j < len(entriesB) {
		switch {
		case j >= len(entriesB) || (i < len(entriesA) && entriesA[i].Name < entriesB[j].Name):
			a := entriesA[i]
			i++
			childPath := prefix + "/" + a.Name
			*out = append(*out, SkeletonChange{
				Path:    childPath,
				Op:      SkeletonOpRemoved,
				OldKind: a.Kind,
			})
			if a.Kind == "directory" {
				if err := m.collectSkeletonSubtree(ctx, version, a.ChildSkeletonID, childPath, SkeletonOpRemoved, depth+1, out); err != nil {
					return err
				}
			}

		case i >= len(entriesA) || entriesB[j].Name < entriesA[i].Name:
			b := entriesB[j]
			j++
			childPath := prefix + "/" + b.Name
			*out = append(*out, SkeletonChange{
				Path:    childPath,
				Op:      SkeletonOpAdded,
				NewKind: b.Kind,
			})
			if b.Kind == "directory" {
				if err := m.collectSkeletonSubtree(ctx, version, b.ChildSkeletonID, childPath, SkeletonOpAdded, depth+1, out); err != nil {
					return err
				}
			}

		default:
			a := entriesA[i]
			b := entriesB[j]
			i++
			j++
			childPath := prefix + "/" + a.Name
			if a.Kind != b.Kind {
				*out = append(*out, SkeletonChange{
					Path:    childPath,
					Op:      SkeletonOpKindChanged,
					OldKind: a.Kind,
					NewKind: b.Kind,
				})
				if a.Kind == "directory" {
					if err := m.collectSkeletonSubtree(ctx, version, a.ChildSkeletonID, childPath, SkeletonOpRemoved, depth+1, out); err != nil {
						return err
					}
				}
				if b.Kind == "directory" {
					if err := m.collectSkeletonSubtree(ctx, version, b.ChildSkeletonID, childPath, SkeletonOpAdded, depth+1, out); err != nil {
						return err
					}
				}
				continue
			}
			if a.Kind != "directory" {
				// Both entries have the same name and non-directory kind; skeleton
				// intentionally ignores file content/mode/size changes.
				continue
			}
			if a.ChildSkeletonID == b.ChildSkeletonID {
				// Identical structural subtree: skip completely!
				continue
			}
			nodeA, err := m.loadSkeletonNode(ctx, version, a.ChildSkeletonID)
			if err != nil {
				return err
			}
			nodeB, err := m.loadSkeletonNode(ctx, version, b.ChildSkeletonID)
			if err != nil {
				return err
			}
			if err := m.diffSkeletonEntries(ctx, version, nodeA.Entries, nodeB.Entries, childPath, depth+1, out); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) collectSkeletonSubtree(
	ctx context.Context,
	version int,
	skeletonID string,
	prefix string,
	op SkeletonChangeOp,
	depth int,
	out *[]SkeletonChange,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if skeletonID == "" || skeletonID == emptySkeletonID {
		return nil
	}
	if depth > defaultMaxTreeDepth {
		return fmt.Errorf("%w: skeleton subtree depth %d at %s", ErrMaxDepthExceeded, depth, prefix)
	}
	node, err := m.loadSkeletonNode(ctx, version, skeletonID)
	if err != nil {
		return err
	}
	for _, entry := range node.Entries {
		childPath := prefix + "/" + entry.Name
		change := SkeletonChange{Path: childPath, Op: op}
		if op == SkeletonOpAdded {
			change.NewKind = entry.Kind
		} else {
			change.OldKind = entry.Kind
		}
		*out = append(*out, change)
		if entry.Kind == "directory" {
			if err := m.collectSkeletonSubtree(ctx, version, entry.ChildSkeletonID, childPath, op, depth+1, out); err != nil {
				return err
			}
		}
	}
	return nil
}

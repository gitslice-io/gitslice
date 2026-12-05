package derived

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
)

const (
	// FsnodesName is the registered deriver name for recursive directory summaries.
	FsnodesName = "fsnodes"
	// FsnodesVersion is the current schema version for fsnodes artifacts.
	FsnodesVersion = 1

	fsnodeDigestDomain     = "gitslice.fsnode.v1\x00"
	childDeriveConcurrency = 16
)

// FsnodeSummary stores recursive file/directory counts, total bytes, and a
// deterministic content digest for a single Merkle tree node.
type FsnodeSummary struct {
	TreeID              string `json:"tree_id"`
	DirectFiles         int64  `json:"direct_files"`
	DirectDirs          int64  `json:"direct_dirs"`
	TotalFiles          int64  `json:"total_files"`
	TotalDirs           int64  `json:"total_dirs"`
	TotalBytes          int64  `json:"total_bytes"`
	SimpleContentDigest string `json:"simple_content_digest"`
}

// FsnodeCommit is the commit-level derived artifact for "fsnodes" v1.
type FsnodeCommit struct {
	CommitID   string        `json:"commit_id"`
	RootTreeID string        `json:"root_tree_id"`
	Root       FsnodeSummary `json:"root"`
}

// FsnodesDeriver computes recursive directory statistics and content digests
// incrementally by reusing content-addressed subtree artifacts by tree_id.
type FsnodesDeriver struct{}

// NewFsnodesDeriver constructs a v1 fsnodes deriver.
func NewFsnodesDeriver() *FsnodesDeriver {
	return &FsnodesDeriver{}
}

func (d *FsnodesDeriver) Name() string { return FsnodesName }
func (d *FsnodesDeriver) Version() int { return FsnodesVersion }

// Derive computes the FsnodeCommit for commit, reusing an already-derived
// parent commit if the root tree is identical, and otherwise deriving
// incrementally via content-addressed subtree reuse.
func (d *FsnodesDeriver) Derive(ctx context.Context, env *Env, commit *corev1.Commit) (any, error) {
	rootTreeID := commit.GetRootTreeId()
	if rootTreeID == "" {
		rootTreeID = treestore.EmptyRootID()
	}
	for _, parentID := range commit.GetParentIds() {
		if parentVal, ok, err := env.ParentArtifact(ctx, parentID); err == nil && ok {
			if parentFC, valid := parentVal.(*FsnodeCommit); valid && parentFC.RootTreeID == rootTreeID {
				return &FsnodeCommit{
					CommitID:   commit.GetId(),
					RootTreeID: rootTreeID,
					Root:       parentFC.Root,
				}, nil
			}
		}
	}

	rootVal, err := env.DeriveTree(ctx, d, rootTreeID)
	if err != nil {
		return nil, err
	}
	rootSummary, ok := rootVal.(*FsnodeSummary)
	if !ok {
		return nil, fmt.Errorf("derived: unexpected fsnodes tree artifact type %T", rootVal)
	}
	return &FsnodeCommit{
		CommitID:   commit.GetId(),
		RootTreeID: rootTreeID,
		Root:       *rootSummary,
	}, nil
}

// DeriveTree computes the FsnodeSummary for a single Merkle tree node,
// reusing unchanged child subtrees in O(changed directories).
func (d *FsnodesDeriver) DeriveTree(ctx context.Context, env *Env, treeID string) (any, error) {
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

	childSummaries := make([]*FsnodeSummary, len(entries))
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
		summary, ok := val.(*FsnodeSummary)
		if !ok {
			return nil, fmt.Errorf("derived: unexpected child fsnode type %T", val)
		}
		childSummaries[idx] = summary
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
				summary, ok := val.(*FsnodeSummary)
				if !ok {
					return fmt.Errorf("derived: unexpected child fsnode type %T", val)
				}
				childSummaries[i] = summary
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}

	summary := &FsnodeSummary{
		TreeID: treeID,
	}
	h := sha256.New()
	h.Write([]byte(fsnodeDigestDomain))
	for i := range entries {
		e := &entries[i]
		if e.Kind == "directory" {
			child := childSummaries[i]
			summary.DirectDirs++
			summary.TotalDirs += 1 + child.TotalDirs
			summary.TotalFiles += child.TotalFiles
			summary.TotalBytes += child.TotalBytes

			h.Write([]byte("d\x00"))
			h.Write([]byte(e.Name))
			h.Write([]byte{0})
			h.Write([]byte(child.SimpleContentDigest))
			h.Write([]byte{0})
			h.Write([]byte(strconv.FormatInt(child.TotalFiles, 10)))
			h.Write([]byte{0})
			h.Write([]byte(strconv.FormatInt(child.TotalDirs, 10)))
			h.Write([]byte{0})
			h.Write([]byte(strconv.FormatInt(child.TotalBytes, 10)))
			h.Write([]byte{'\n'})
			continue
		}

		summary.DirectFiles++
		summary.TotalFiles++
		summary.TotalBytes += e.Size

		h.Write([]byte("f\x00"))
		h.Write([]byte(e.Kind))
		h.Write([]byte{0})
		h.Write([]byte(e.Name))
		h.Write([]byte{0})
		h.Write([]byte(e.ContentHash))
		h.Write([]byte{0})
		h.Write([]byte(e.BlobID))
		h.Write([]byte{0})
		h.Write([]byte(strconv.FormatUint(uint64(e.Mode), 8)))
		h.Write([]byte{0})
		h.Write([]byte(strconv.FormatInt(e.Size, 10)))
		h.Write([]byte{'\n'})
	}
	summary.SimpleContentDigest = "sha256:" + hex.EncodeToString(h.Sum(nil))
	return summary, nil
}

func (d *FsnodesDeriver) Encode(value any) ([]byte, error) {
	fc, ok := value.(*FsnodeCommit)
	if !ok || fc == nil {
		return nil, fmt.Errorf("derived: expected *FsnodeCommit, got %T", value)
	}
	return json.Marshal(fc)
}

func (d *FsnodesDeriver) Decode(data []byte) (any, error) {
	var fc FsnodeCommit
	if err := json.Unmarshal(data, &fc); err != nil {
		return nil, err
	}
	return &fc, nil
}

func (d *FsnodesDeriver) EncodeTree(value any) ([]byte, error) {
	s, ok := value.(*FsnodeSummary)
	if !ok || s == nil {
		return nil, fmt.Errorf("derived: expected *FsnodeSummary, got %T", value)
	}
	return json.Marshal(s)
}

func (d *FsnodesDeriver) DecodeTree(data []byte) (any, error) {
	var s FsnodeSummary
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (d *FsnodesDeriver) Clone(value any) any {
	fc, ok := value.(*FsnodeCommit)
	if !ok || fc == nil {
		return value
	}
	cp := *fc
	return &cp
}

func (d *FsnodesDeriver) CloneTree(value any) any {
	s, ok := value.(*FsnodeSummary)
	if !ok || s == nil {
		return value
	}
	cp := *s
	return &cp
}

// GetFsnode returns the recursive FsnodeSummary for dirPath at commitID
// without walking descendants. For "/" it returns the root summary directly;
// for a nested directory it resolves only the ancestor path to the directory's
// tree_id and reads its cached/persisted FsnodeSummary in O(1) without deriving
// unrelated sibling accounts/subtrees on a cold commit.
func (m *Manager) GetFsnode(ctx context.Context, commitID, dirPath string) (*FsnodeSummary, error) {
	p, err := normalizeDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	if p == "/" {
		val, err := m.DeriveOrGet(ctx, commitID, FsnodesName)
		if err != nil {
			return nil, err
		}
		fc, ok := val.(*FsnodeCommit)
		if !ok || fc == nil {
			return nil, fmt.Errorf("derived: unexpected fsnodes commit artifact type %T", val)
		}
		cp := fc.Root
		return &cp, nil
	}
	if val, hit, err := m.TryGet(ctx, commitID, FsnodesName); err != nil {
		return nil, err
	} else if hit {
		if fc, ok := val.(*FsnodeCommit); ok && fc != nil {
			return m.GetFsnodeAtTree(ctx, fc.RootTreeID, p)
		}
	}
	commit, err := m.commits.GetCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	if commit == nil {
		return nil, fmt.Errorf("%w: commit %s", storage.ErrNotFound, commitID)
	}
	return m.GetFsnodeAtTree(ctx, commit.GetRootTreeId(), p)
}

// GetFsnodeAtTree returns the recursive FsnodeSummary for dirPath rooted at
// rootTreeID.
func (m *Manager) GetFsnodeAtTree(ctx context.Context, rootTreeID, dirPath string) (*FsnodeSummary, error) {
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
	val, err := m.DeriveOrGetTree(ctx, targetTreeID, FsnodesName)
	if err != nil {
		return nil, err
	}
	summary, ok := val.(*FsnodeSummary)
	if !ok || summary == nil {
		return nil, fmt.Errorf("derived: unexpected fsnodes tree artifact type %T", val)
	}
	return summary, nil
}

func sortTreeEntriesByName(entries []treestore.TreeEntry) {
	for i := 1; i < len(entries); i++ {
		if entries[i].Name < entries[i-1].Name {
			sort.Slice(entries, func(a, b int) bool { return entries[a].Name < entries[b].Name })
			return
		}
	}
}

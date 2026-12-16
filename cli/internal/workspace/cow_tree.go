package workspace

import (
	"os"
	"strings"
)

// TreeTemplateMeta describes a cached APFS CoW directory template stored under
// <cacheRoot>/trees/v1/<key>/ready.json.
type TreeTemplateMeta struct {
	Version         int    `json:"version"`
	SliceID         string `json:"slice_id"`
	DefinitionHash  string `json:"definition_hash"`
	CommitID        string `json:"commit_id"`
	FileCount       int    `json:"file_count"`
	CowClones       int    `json:"cow_clones"`
	CreatedAtUnixNs int64  `json:"created_at_unix_ns"`
}

const treeTemplateVersion = 1

func treeCloneDisabled() bool {
	return strings.TrimSpace(os.Getenv("GS_DISABLE_COW")) == "1" ||
		strings.TrimSpace(os.Getenv("GS_DISABLE_TREE_CLONE")) == "1"
}

// TreeTemplateCacheKey computes a deterministic cache key for a materialized
// full-slice tree template, incorporating workspace layout and rootPrefix so
// nested and flat tree templates never collide.
func TreeTemplateCacheKey(sliceID, definitionHash, commitID string, fileCount int, layout, rootPrefix string) string {
	return BaseSnapshotCacheKey(sliceID, definitionHash, commitID, fileCount, layout, rootPrefix)
}

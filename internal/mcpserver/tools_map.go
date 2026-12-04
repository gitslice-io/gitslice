package mcpserver

import (
	"context"
	"encoding/json"
	"path"
	"sort"

	"gitslice.io/gitslice/internal/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	mcpMapDefaultDepth   = 3
	mcpMapMaxDepth       = 8
	mcpMapDefaultEntries = 200
	mcpMapMaxEntries     = 2000
)

func (b *Backend) codebaseMap(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Slice      string `json:"slice"`
		Commit     string `json:"commit"`
		Path       string `json:"path"`
		MaxDepth   *int   `json:"max_depth"`
		MaxEntries int    `json:"max_entries"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}

	maxDepth := mcpMapDefaultDepth
	if args.MaxDepth != nil {
		if *args.MaxDepth < 0 {
			return nil, newUserError("invalid_arguments", "max_depth must be non-negative", "Use 0 for the target folder only, or up to 8.")
		}
		maxDepth = min(*args.MaxDepth, mcpMapMaxDepth)
	}

	maxEntries := args.MaxEntries
	if maxEntries <= 0 {
		maxEntries = mcpMapDefaultEntries
	}
	maxEntries = min(maxEntries, mcpMapMaxEntries)

	s, err := b.slice(ctx, args.Slice)
	if err != nil {
		return nil, err
	}
	roots, err := resolveSliceRoots(s, args.Path)
	if err != nil {
		return nil, err
	}
	commit, err := b.resolveCommit(ctx, args.Commit)
	if err != nil {
		return nil, err
	}

	type dirSummary struct {
		Path       string
		Depth      int
		FileCount  int
		DirCount   int
		TotalBytes int64
		Languages  map[string]int
		GuideFiles []string
		Truncated  bool
	}

	byPath := make(map[string]*dirSummary)
	totalLangs := make(map[string]int)
	guideSet := make(map[string]struct{})
	var totalFiles int
	var totalBytes int64
	truncated := false
	deeperDirs := 0

	for _, root := range roots {
		remaining := maxEntries - len(byPath)
		if remaining <= 0 {
			truncated = true
			break
		}
		walkRes, err := b.walkTrees(ctx, s, commit, root, treeWalkOptions{
			maxDepth: maxDepth,
			maxDirs:  remaining,
		})
		if err != nil {
			return nil, err
		}
		if walkRes.commitID != "" {
			commit = walkRes.commitID
		}
		truncated = truncated || walkRes.truncated
		deeperDirs += walkRes.deeperDirs

		for _, snap := range walkRes.snapshots {
			dirPath := cleanRepoPath(snap.GetPath())
			if _, seen := byPath[dirPath]; seen {
				continue
			}
			ds := &dirSummary{
				Path:      dirPath,
				Depth:     relativeDepth(root, dirPath),
				Languages: make(map[string]int),
				Truncated: snap.GetTruncated(),
			}
			for _, entry := range snap.GetEntries() {
				switch entry.GetKind() {
				case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
					ds.DirCount++
				case corev1.EntryKind_ENTRY_KIND_FILE:
					ds.FileCount++
					ds.TotalBytes += entry.GetSize()
					totalFiles++
					totalBytes += entry.GetSize()
					lang := codesearch.DetectLanguage(entry.GetPath())
					ds.Languages[lang]++
					totalLangs[lang]++
					entryPath := cleanRepoPath(entry.GetPath())
					if codesearch.IsGuideFile(entryPath) {
						ds.GuideFiles = append(ds.GuideFiles, path.Base(entryPath))
						guideSet[entryPath] = struct{}{}
					}
				}
			}
			sort.Strings(ds.GuideFiles)
			byPath[dirPath] = ds
		}
	}

	// Surface .gitslice/* files directly on their parent folder as well so an
	// agent inspecting /acme/app immediately sees .gitslice/checks.yaml etc.
	for gp := range guideSet {
		parentDir := path.Dir(gp)
		if path.Base(parentDir) == ".gitslice" {
			ownerDir := cleanRepoPath(path.Dir(parentDir))
			if ds, ok := byPath[ownerDir]; ok {
				rel := ".gitslice/" + path.Base(gp)
				ds.GuideFiles = appendUniqueSorted(ds.GuideFiles, rel)
			}
		}
	}

	dirPaths := make([]string, 0, len(byPath))
	for p := range byPath {
		dirPaths = append(dirPaths, p)
	}
	sort.Strings(dirPaths)

	directories := make([]map[string]any, 0, len(dirPaths))
	for _, p := range dirPaths {
		ds := byPath[p]
		item := map[string]any{
			"path":        ds.Path,
			"depth":       ds.Depth,
			"file_count":  ds.FileCount,
			"dir_count":   ds.DirCount,
			"total_bytes": ds.TotalBytes,
		}
		if len(ds.Languages) > 0 {
			item["languages"] = ds.Languages
		}
		if len(ds.GuideFiles) > 0 {
			item["guide_files"] = ds.GuideFiles
		}
		if ds.Truncated {
			item["truncated"] = true
		}
		directories = append(directories, item)
	}

	allGuides := make([]string, 0, len(guideSet))
	for gp := range guideSet {
		allGuides = append(allGuides, gp)
	}
	sort.Strings(allGuides)

	return map[string]any{
		"commit_id":         commit,
		"root_paths":        roots,
		"max_depth":         maxDepth,
		"max_entries":       maxEntries,
		"total_directories": len(directories),
		"total_files":       totalFiles,
		"total_bytes":       totalBytes,
		"languages":         totalLangs,
		"guide_files":       allGuides,
		"directories":       directories,
		"truncated":         truncated,
		"deeper_dirs":       deeperDirs,
	}, nil
}

func appendUniqueSorted(items []string, value string) []string {
	for _, existing := range items {
		if existing == value {
			return items
		}
	}
	items = append(items, value)
	sort.Strings(items)
	return items
}

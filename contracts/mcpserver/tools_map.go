package mcpserver

import (
	"context"
	"encoding/json"
	"path"
	"sort"
	"sync"

	"gitslice.io/gitslice/contracts/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
)

const (
	mcpMapDefaultDepth     = 3
	mcpMapMaxDepth         = 8
	mcpMapDefaultEntries   = 200
	mcpMapMaxEntries       = 2000
	mcpMapStatsConcurrency = 16
)

// DirectoryStatsSummary carries O(1) recursive directory totals derived from
// fsnodes without coupling internal/mcpserver to server storage or derived packages.
type DirectoryStatsSummary struct {
	DirectFiles int64
	DirectDirs  int64
	TotalFiles  int64
	TotalDirs   int64
	TotalBytes  int64
}

// DirectoryStatsIndex optionally accelerates codebase_map with O(1) recursive
// file/directory/byte totals per directory.
type DirectoryStatsIndex interface {
	SupportsCommit(commitID string) bool
	GetDirectoryStats(ctx context.Context, slice *corev1.SliceRef, commitID, dirPath string) (*DirectoryStatsSummary, error)
}

func (b *Backend) canUseDirectoryStats(commit string) bool {
	return b.deps.DirectoryStats != nil && commit != "" && b.deps.DirectoryStats.SupportsCommit(commit)
}

func (b *Backend) fetchDirectoryStatsMap(ctx context.Context, slice *corev1.SliceRef, commit string, paths []string) map[string]*DirectoryStatsSummary {
	if !b.canUseDirectoryStats(commit) || len(paths) == 0 {
		return nil
	}
	out := make(map[string]*DirectoryStatsSummary, len(paths))
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(mcpMapStatsConcurrency)
	for _, p := range paths {
		dirPath := p
		g.Go(func() error {
			stats, err := b.deps.DirectoryStats.GetDirectoryStats(gctx, slice, commit, dirPath)
			if err != nil || stats == nil {
				return nil
			}
			mu.Lock()
			out[dirPath] = stats
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
	return out
}

func disjointMapRoots(roots []string) []string {
	if len(roots) <= 1 {
		return roots
	}
	sorted := make([]string, len(roots))
	for i, r := range roots {
		sorted[i] = cleanRepoPath(r)
	}
	sort.Slice(sorted, func(i, j int) bool {
		if len(sorted[i]) != len(sorted[j]) {
			return len(sorted[i]) < len(sorted[j])
		}
		return sorted[i] < sorted[j]
	})
	out := make([]string, 0, len(sorted))
	for _, p := range sorted {
		contained := false
		for _, existing := range out {
			if repoPathContains(existing, p) {
				contained = true
				break
			}
		}
		if !contained {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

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
	commit, err := b.resolveCommit(ctx, s.Ref, args.Commit)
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

	disjointRoots := disjointMapRoots(roots)
	var statsByPath map[string]*DirectoryStatsSummary
	if b.canUseDirectoryStats(commit) {
		seenPaths := make(map[string]struct{}, len(dirPaths)+len(disjointRoots))
		statsTargets := make([]string, 0, len(dirPaths)+len(disjointRoots))
		for _, p := range dirPaths {
			seenPaths[p] = struct{}{}
			statsTargets = append(statsTargets, p)
		}
		for _, r := range disjointRoots {
			if _, ok := seenPaths[r]; !ok {
				seenPaths[r] = struct{}{}
				statsTargets = append(statsTargets, r)
			}
		}
		statsByPath = b.fetchDirectoryStatsMap(b.ctx(ctx), s.Ref, commit, statsTargets)
	}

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
		if st := statsByPath[p]; st != nil {
			item["recursive_files"] = st.TotalFiles
			item["recursive_dirs"] = st.TotalDirs
			item["recursive_bytes"] = st.TotalBytes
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

	totalDirectories := len(directories)
	statsSource := ""
	if len(statsByPath) > 0 && len(disjointRoots) > 0 {
		var exactFiles, exactDirs, exactBytes int64
		allRootsResolved := true
		for _, r := range disjointRoots {
			st := statsByPath[r]
			if st == nil {
				allRootsResolved = false
				break
			}
			exactFiles += st.TotalFiles
			exactDirs += 1 + st.TotalDirs
			exactBytes += st.TotalBytes
		}
		if allRootsResolved {
			totalFiles = int(exactFiles)
			totalDirectories = int(exactDirs)
			totalBytes = exactBytes
			statsSource = "fsnodes"
		}
	}

	out := map[string]any{
		"commit_id":         commit,
		"root_paths":        roots,
		"max_depth":         maxDepth,
		"max_entries":       maxEntries,
		"total_directories": totalDirectories,
		"total_files":       totalFiles,
		"total_bytes":       totalBytes,
		"languages":         totalLangs,
		"guide_files":       allGuides,
		"directories":       directories,
		"truncated":         truncated,
		"deeper_dirs":       deeperDirs,
	}
	if statsSource != "" {
		out["stats_source"] = statsSource
		out["returned_directories"] = len(directories)
	}
	return out, nil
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

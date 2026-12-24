package remoteshell

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func (s *Shell) cd(ctx context.Context, target string) error {
	globalPath, err := s.resolve(target)
	if err != nil {
		return err
	}
	if globalPath == s.root {
		s.cwd = globalPath
		return nil
	}
	entry, err := s.resolveEntry(ctx, globalPath)
	if err != nil {
		return s.lookupError(err, globalPath)
	}
	if entry.Kind != corev1.EntryKind_ENTRY_KIND_DIRECTORY {
		return fmt.Errorf("%s is not a directory", s.shellPath(globalPath))
	}
	s.cwd = globalPath
	return nil
}

func (s *Shell) ls(ctx context.Context, target string) error {
	globalPath, err := s.resolve(target)
	if err != nil {
		return err
	}
	entry, err := s.resolveEntry(ctx, globalPath)
	if err == nil && entry.Kind == corev1.EntryKind_ENTRY_KIND_FILE {
		fmt.Fprintln(s.stdout, s.entryName(entry))
		return nil
	}
	if err != nil && (grpcstatus.Code(err) != codes.NotFound || globalPath != s.root) {
		return s.lookupError(err, globalPath)
	}
	entries, err := s.directoryEntries(ctx, globalPath)
	if err != nil {
		return s.lookupError(err, globalPath)
	}
	for _, entry := range entries {
		name := s.entryName(entry)
		if entry.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY {
			name = s.colorize(ansiBlue, name+"/")
		}
		fmt.Fprintln(s.stdout, name)
	}
	return nil
}

func (s *Shell) directoryEntries(ctx context.Context, globalPath string) ([]*corev1.TreeEntry, error) {
	var entries []*corev1.TreeEntry
	listEntries, err := listDirectoryAll(ctx, s.repo, &corev1.ListDirectoryRequest{CommitId: s.commitID, Path: globalPath, PageSize: 1000})
	if err != nil {
		if grpcstatus.Code(err) != codes.NotFound {
			return nil, err
		}
		if globalPath != s.root && s.projectionDirectoryEntry(globalPath) == nil {
			return nil, err
		}
	} else {
		entries = append([]*corev1.TreeEntry(nil), listEntries...)
	}
	entries = s.projectDirectoryEntries(globalPath, entries)
	entries = s.withSyntheticDirectoryEntries(globalPath, entries)
	sort.Slice(entries, func(i, j int) bool {
		return s.entryName(entries[i]) < s.entryName(entries[j])
	})
	return entries, nil
}

func listDirectoryAll(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.ListDirectoryRequest) ([]*corev1.TreeEntry, error) {
	pageReq := &corev1.ListDirectoryRequest{
		CommitId: req.GetCommitId(),
		Path:     req.GetPath(),
		PageSize: req.GetPageSize(),
		Cursor:   req.GetCursor(),
	}
	var all []*corev1.TreeEntry
	for {
		page, err := repo.ListDirectory(ctx, pageReq)
		if err != nil {
			return nil, err
		}
		all = append(all, page.GetEntries()...)
		if strings.TrimSpace(page.GetNextCursor()) == "" {
			return all, nil
		}
		if page.GetNextCursor() == pageReq.Cursor {
			return nil, fmt.Errorf("directory pagination did not advance for %s", pageReq.Path)
		}
		pageReq.Cursor = page.GetNextCursor()
	}
}

func (s *Shell) cat(ctx context.Context, target string) error {
	globalPath, err := s.resolve(target)
	if err != nil {
		return err
	}
	entry, err := s.resolveEntry(ctx, globalPath)
	if err != nil {
		return s.lookupError(err, globalPath)
	}
	if entry.Kind != corev1.EntryKind_ENTRY_KIND_FILE {
		return fmt.Errorf("%s is not a file", s.shellPath(globalPath))
	}
	read, err := s.repo.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: s.commitID, Path: globalPath})
	if err != nil {
		return err
	}
	if _, err := s.stdout.Write(read.Data); err != nil {
		return err
	}
	if len(read.Data) == 0 || read.Data[len(read.Data)-1] != '\n' {
		fmt.Fprintln(s.stdout)
	}
	return nil
}

func (s *Shell) write(ctx context.Context, target string, data []byte) error {
	p, err := s.resolve(target)
	if err != nil {
		return err
	}
	if s.mutator == nil {
		return fmt.Errorf("mutations are unavailable in this shell scope")
	}
	landed, err := s.mutator.WriteFile(ctx, p, data)
	if err != nil {
		return err
	}
	return s.finishMutation(ctx, "write", landed)
}

func (s *Shell) mutate(ctx context.Context, operation string, edits []*corev1.FileEdit) error {
	if s.mutator == nil {
		return fmt.Errorf("mutations are unavailable in this shell scope")
	}
	landed, err := s.mutator.Apply(ctx, operation, edits)
	if err != nil {
		return err
	}
	return s.finishMutation(ctx, operation, landed)
}

func (s *Shell) finishMutation(ctx context.Context, operation string, landed MutationResult) error {
	if landed.NewRefCommitID != "" {
		s.commitID = landed.NewRefCommitID
	} else {
		ref, err := s.repo.GetRef(ctx, &corev1.GetRefRequest{
			RefName: model.DefaultTargetRef,
			Slice:   s.targetSlice,
		})
		if err != nil {
			return err
		}
		s.commitID = ref.CommitId
	}
	// Name the changeset, not the commit: its link is the one to share.
	fmt.Fprintf(s.stdout, "%s %s through changeset %s", s.colorize(ansiGreen, "ok"), operationPastTense(operation), landed.Changeset)
	if landed.ChangesetURL != "" {
		fmt.Fprintf(s.stdout, " %s", landed.ChangesetURL)
	}
	fmt.Fprintln(s.stdout)
	return nil
}

func (s *Shell) stat(ctx context.Context, target string) error {
	globalPath, err := s.resolve(target)
	if err != nil {
		return err
	}
	if globalPath == s.root {
		if _, err := s.resolveEntry(ctx, globalPath); err != nil && grpcstatus.Code(err) != codes.NotFound {
			return err
		}
		fmt.Fprintf(s.stdout, "path: %s\n", globalPath)
		fmt.Fprintf(s.stdout, "shell_path: %s\n", s.shellPath(globalPath))
		fmt.Fprintln(s.stdout, "kind: directory")
		return nil
	}
	entry, err := s.resolveEntry(ctx, globalPath)
	if err != nil {
		return s.lookupError(err, globalPath)
	}
	fmt.Fprintf(s.stdout, "path: %s\n", entry.Path)
	fmt.Fprintf(s.stdout, "shell_path: %s\n", s.shellPath(entry.Path))
	fmt.Fprintf(s.stdout, "kind: %s\n", entryKindName(entry.Kind))
	if entry.Mode != 0 {
		fmt.Fprintf(s.stdout, "mode: %o\n", entry.Mode)
	}
	if entry.Size != 0 {
		fmt.Fprintf(s.stdout, "size: %d\n", entry.Size)
	}
	if entry.ContentHash != "" {
		fmt.Fprintf(s.stdout, "content_hash: %s\n", entry.ContentHash)
	}
	if entry.TreeId != "" {
		fmt.Fprintf(s.stdout, "tree_id: %s\n", entry.TreeId)
	}
	if entry.BlobId != "" {
		fmt.Fprintf(s.stdout, "blob_id: %s\n", entry.BlobId)
	}
	return nil
}

func (s *Shell) lookupError(err error, globalPath string) error {
	if grpcstatus.Code(err) == codes.NotFound {
		return fmt.Errorf("path not found: %s", s.shellPath(globalPath))
	}
	return err
}

func (s *Shell) resolveEntry(ctx context.Context, globalPath string) (*corev1.TreeEntry, error) {
	resolved, err := s.repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: s.commitID, Path: globalPath})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound {
			if entry, ok := s.syntheticDirs[globalPath]; ok {
				return entry, nil
			}
			if entry := s.projectionDirectoryEntry(globalPath); entry != nil {
				return entry, nil
			}
		}
		return nil, err
	}
	if resolved.Entry == nil {
		return nil, fmt.Errorf("path not found: %s", s.shellPath(globalPath))
	}
	return resolved.Entry, nil
}

func (s *Shell) withSyntheticDirectoryEntries(globalPath string, entries []*corev1.TreeEntry) []*corev1.TreeEntry {
	if len(s.syntheticDirs) == 0 {
		return entries
	}
	byPath := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry != nil {
			byPath[entry.Path] = struct{}{}
		}
	}
	for p, entry := range s.syntheticDirs {
		if entry == nil || path.Dir(p) != globalPath {
			continue
		}
		if _, ok := byPath[p]; ok {
			continue
		}
		entries = append(entries, entry)
		byPath[p] = struct{}{}
	}
	return entries
}

func (s *Shell) projectDirectoryEntries(globalPath string, entries []*corev1.TreeEntry) []*corev1.TreeEntry {
	if len(s.projection) == 0 {
		return entries
	}
	byPath := make(map[string]struct{}, len(entries)+len(s.projection))
	out := make([]*corev1.TreeEntry, 0, len(entries)+len(s.projection))
	for _, entry := range entries {
		if entry == nil || !s.pathInProjection(entry.Path) {
			continue
		}
		out = append(out, entry)
		byPath[entry.Path] = struct{}{}
	}
	for _, root := range s.projection {
		childPath := projectionChildPath(globalPath, root)
		if childPath == "" {
			continue
		}
		if _, ok := byPath[childPath]; ok {
			continue
		}
		out = append(out, &corev1.TreeEntry{
			Path: childPath,
			Name: path.Base(childPath),
			Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY,
		})
		byPath[childPath] = struct{}{}
	}
	return out
}

func projectionChildPath(parent, includedRoot string) string {
	parent = strings.TrimRight(parent, "/")
	if parent == "" {
		parent = "/"
	}
	if parent == includedRoot {
		return ""
	}
	if !paths.Contains(parent, includedRoot) {
		return ""
	}
	rel := strings.TrimPrefix(includedRoot, strings.TrimRight(parent, "/")+"/")
	if parent == "/" {
		rel = strings.TrimPrefix(includedRoot, "/")
	}
	if rel == "" {
		return ""
	}
	child := strings.Split(rel, "/")[0]
	if parent == "/" {
		return "/" + child
	}
	return strings.TrimRight(parent, "/") + "/" + child
}

func (s *Shell) projectionDirectoryEntry(globalPath string) *corev1.TreeEntry {
	if len(s.projection) == 0 {
		return nil
	}
	if globalPath == s.root {
		return &corev1.TreeEntry{Path: globalPath, Name: path.Base(globalPath), Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY}
	}
	for _, root := range s.projection {
		if paths.Contains(globalPath, root) {
			return &corev1.TreeEntry{Path: globalPath, Name: path.Base(globalPath), Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY}
		}
	}
	return nil
}

func (s *Shell) pathInProjection(globalPath string) bool {
	if len(s.projection) == 0 {
		return true
	}
	if globalPath == s.root {
		return true
	}
	for _, root := range s.projection {
		if paths.Contains(root, globalPath) || paths.Contains(globalPath, root) {
			return true
		}
	}
	return false
}

func (s *Shell) resolve(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || value == "." {
		return s.cwd, nil
	}
	var candidate string
	if !s.scoped {
		if strings.HasPrefix(value, "/") {
			candidate = value
		} else {
			candidate = strings.TrimRight(s.cwd, "/") + "/" + value
		}
	} else {
		scopeRoot := "/" + s.scope
		switch {
		case model.IsDepotPath(value):
			candidate = value
		case strings.HasPrefix(value, "/") && (value == s.root || strings.HasPrefix(value, strings.TrimRight(s.root, "/")+"/")):
			candidate = value
		case value == scopeRoot || strings.HasPrefix(value, scopeRoot+"/"):
			candidate = value
		case strings.HasPrefix(value, "/"):
			segments := strings.Split(strings.Trim(value, "/"), "/")
			scopeAccount, _, _ := model.SplitSliceHandle(s.scope)
			if len(segments) >= 2 && scopeAccount != "" && segments[0] == scopeAccount {
				candidate = value
			} else {
				candidate = strings.TrimRight(s.root, "/") + "/" + strings.TrimPrefix(value, "/")
			}
		default:
			candidate = strings.TrimRight(s.cwd, "/") + "/" + value
		}
	}
	cleaned, err := workspace.CleanGlobalPath(candidate)
	if err != nil {
		return "", err
	}
	if !paths.Contains(s.root, cleaned) {
		return "", s.makeOutsideSliceError("path is outside the workspace slice: "+model.FormatDepotPath(cleaned), "Use paths under "+s.shellPath(s.root)+".")
	}
	if !s.pathInProjection(cleaned) {
		scopeKind := "workspace slice"
		if s.root == "/" {
			scopeKind = "attached slice"
		}
		return "", s.makeOutsideSliceError("path is outside the "+scopeKind+": "+model.FormatDepotPath(cleaned), "Use paths included by "+s.scope+".")
	}
	return cleaned, nil
}

func (s *Shell) makeOutsideSliceError(message, hint string) error {
	if s.outsideSliceError != nil {
		return s.outsideSliceError(message, hint)
	}
	return fmt.Errorf("%s", message)
}

func entryKindName(kind corev1.EntryKind) string {
	switch kind {
	case corev1.EntryKind_ENTRY_KIND_FILE:
		return "file"
	case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
		return "directory"
	case corev1.EntryKind_ENTRY_KIND_SYMLINK:
		return "symlink"
	default:
		return "unspecified"
	}
}

func operationPastTense(operation string) string {
	switch operation {
	case "mkdir":
		return "created"
	case "write":
		return "wrote"
	case "upload":
		return "uploaded"
	case "mv":
		return "moved"
	case "rm":
		return "removed"
	default:
		return "updated"
	}
}

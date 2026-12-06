package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fsListOutput struct {
	Path     string          `json:"path"`
	Slice    string          `json:"slice"`
	CommitID string          `json:"commit_id"`
	Entries  []fsEntryOutput `json:"entries"`
}

type fsEntryOutput struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Mode        uint32 `json:"mode,omitempty"`
	Size        int64  `json:"size,omitempty"`
	TreeID      string `json:"tree_id,omitempty"`
	BlobID      string `json:"blob_id,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
}

type fsCatOutput struct {
	Path        string `json:"path"`
	Slice       string `json:"slice"`
	CommitID    string `json:"commit_id"`
	ContentHash string `json:"content_hash,omitempty"`
	DataBase64  string `json:"data_base64"`
}

type fsListOptions struct {
	Recursive bool
	Long      bool
}

func (r Runner) runFSList(ctx context.Context, opts commandOptions, requestedPath string, listOpts fsListOptions) error {
	cfg, conn, slice, repo, commitID, err := r.homeFSReadScope(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	root, err := homeSliceRoot(slice)
	if err != nil {
		return err
	}
	p := strings.TrimSpace(requestedPath)
	usingDefaultPath := p == ""
	if p == "" {
		p = root
	}
	p, err = normalizeHomePath(slice, p, true)
	if err != nil {
		return err
	}
	color := r.colorEnabled(opts)
	if usingDefaultPath && !opts.JSONOutput() && !opts.Quiet {
		scope := slice.Ref.Account + ":" + slice.Ref.Slice
		fmt.Fprintf(r.stderr(), "%s listing %s at %s\n", colorize(color, ansiDim, "remote:"), scope, p)
	}
	callCtx := authContext(ctx, cfg)
	var entries []*corev1.TreeEntry
	resolved, err := repo.ResolvePath(callCtx, &corev1.ResolvePathRequest{CommitId: commitID, Path: p})
	if err != nil {
		if grpcstatus.Code(err) != codes.NotFound || p != root {
			return err
		}
		entries = []*corev1.TreeEntry{}
	} else if resolved.Entry != nil && resolved.Entry.Kind == corev1.EntryKind_ENTRY_KIND_FILE {
		entries = []*corev1.TreeEntry{resolved.Entry}
	} else if listOpts.Recursive {
		listEntries, err := listDirectoryRecursive(callCtx, repo, commitID, p)
		if err != nil {
			return err
		}
		entries = append(entries, listEntries...)
	} else {
		listEntries, err := listDirectoryAll(callCtx, repo, &corev1.ListDirectoryRequest{CommitId: commitID, Path: p, PageSize: 1000})
		if err != nil {
			return err
		}
		entries = append(entries, listEntries...)
	}
	if listOpts.Recursive {
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].GetPath() < entries[j].GetPath()
		})
	} else {
		sort.Slice(entries, func(i, j int) bool {
			return fsEntryName(entries[i]) < fsEntryName(entries[j])
		})
	}
	if opts.JSONOutput() {
		out := fsListOutput{
			Path:     p,
			Slice:    slice.Ref.Account + ":" + slice.Ref.Slice,
			CommitID: commitID,
			Entries:  make([]fsEntryOutput, 0, len(entries)),
		}
		for _, entry := range entries {
			out.Entries = append(out.Entries, fsEntryOutputFromProto(entry))
		}
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	for _, entry := range entries {
		display := fsEntryDisplayPath(entry, p, listOpts.Recursive)
		if entry.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY {
			display += "/"
			display = colorize(color, ansiBlue, display)
		}
		if listOpts.Long {
			fmt.Fprintf(r.Stdout, "%-4s %10s  %-12s  %s\n",
				fsEntryModeLabel(entry),
				fsEntrySizeLabel(entry),
				fsEntryShortHash(entry),
				display,
			)
		} else {
			fmt.Fprintln(r.Stdout, display)
		}
	}
	return nil
}

func fsEntryDisplayPath(entry *corev1.TreeEntry, basePath string, recursive bool) string {
	if !recursive {
		return fsEntryName(entry)
	}
	ep := entry.GetPath()
	prefix := strings.TrimRight(basePath, "/") + "/"
	if strings.HasPrefix(ep, prefix) {
		return strings.TrimPrefix(ep, prefix)
	}
	return fsEntryName(entry)
}

func fsEntryModeLabel(entry *corev1.TreeEntry) string {
	if entry == nil {
		return "-"
	}
	switch entry.Kind {
	case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
		return "dir"
	case corev1.EntryKind_ENTRY_KIND_SYMLINK:
		return "link"
	default:
		perm := entry.Mode & 0o777
		if perm == 0 {
			perm = 0o644
		}
		return fmt.Sprintf("%04o", perm)
	}
}

func fsEntrySizeLabel(entry *corev1.TreeEntry) string {
	if entry == nil || entry.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY {
		return "-"
	}
	return fmt.Sprintf("%d", entry.Size)
}

func fsEntryShortHash(entry *corev1.TreeEntry) string {
	if entry == nil || entry.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY || entry.ContentHash == "" {
		return "-"
	}
	h := strings.TrimPrefix(entry.ContentHash, "sha256:")
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// listDirectoryRecursive fetches every entry beneath rootPath in a single
// recursive ListDirectory call when the server supports it, falling back to
// breadth-first traversal on older servers.
func listDirectoryRecursive(ctx context.Context, repo corev1.RepositoryServiceClient, commitID, rootPath string) ([]*corev1.TreeEntry, error) {
	entries, recursive, err := listDirectoryPages(ctx, repo, &corev1.ListDirectoryRequest{
		CommitId:  commitID,
		Path:      rootPath,
		PageSize:  1000,
		Recursive: true,
	})
	if err != nil {
		return nil, err
	}
	if recursive {
		return entries, nil
	}
	out := make([]*corev1.TreeEntry, 0, len(entries))
	queue := make([]string, 0)
	for _, entry := range entries {
		out = append(out, entry)
		if entry.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY && entry.Path != "" {
			queue = append(queue, entry.Path)
		}
	}
	for len(queue) > 0 {
		dirPath := queue[0]
		queue = queue[1:]
		children, err := listDirectoryAll(ctx, repo, &corev1.ListDirectoryRequest{
			CommitId: commitID,
			Path:     dirPath,
			PageSize: 1000,
		})
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			out = append(out, child)
			if child.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY && child.Path != "" {
				queue = append(queue, child.Path)
			}
		}
	}
	return out, nil
}

// listRemoteEntriesMap returns all entries at or beneath remotePath keyed by
// canonical path. If remotePath does not exist yet, it returns an empty map
// with exists == false and nil error.
func listRemoteEntriesMap(ctx context.Context, repo corev1.RepositoryServiceClient, commitID, remotePath string) (map[string]*corev1.TreeEntry, bool, error) {
	entries := map[string]*corev1.TreeEntry{}
	if commitID == "" {
		return entries, false, nil
	}
	resolved, err := repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: commitID, Path: remotePath})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound {
			return entries, false, nil
		}
		return nil, false, err
	}
	if resolved.Entry == nil {
		return entries, false, nil
	}
	if resolved.Entry.Kind != corev1.EntryKind_ENTRY_KIND_DIRECTORY {
		entries[resolved.Entry.Path] = resolved.Entry
		return entries, true, nil
	}
	entries[resolved.Entry.Path] = resolved.Entry
	listEntries, err := listDirectoryRecursive(ctx, repo, commitID, remotePath)
	if err != nil {
		return nil, false, err
	}
	for _, entry := range listEntries {
		if entry != nil && entry.Path != "" {
			entries[entry.Path] = entry
		}
	}
	return entries, true, nil
}

func (r Runner) runFSCat(ctx context.Context, opts commandOptions, requestedPath string) error {
	cfg, conn, slice, repo, commitID, err := r.homeFSReadScope(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	p, err := normalizeHomePath(slice, requestedPath, true)
	if err != nil {
		return err
	}
	callCtx := authContext(ctx, cfg)
	resolved, err := repo.ResolvePath(callCtx, &corev1.ResolvePathRequest{CommitId: commitID, Path: p})
	if err != nil {
		return err
	}
	if resolved.Entry == nil || resolved.Entry.Kind != corev1.EntryKind_ENTRY_KIND_FILE {
		return fmt.Errorf("%s is not a file", p)
	}
	if resolved.Entry.Size > blobStreamThresholdBytes && resolved.Entry.ContentHash != "" {
		blobClient := corev1.NewBlobServiceClient(conn)
		if opts.JSONOutput() {
			data, err := readBlobStreamBytes(callCtx, blobClient, slice.Ref, resolved.Entry.ContentHash, 0, 0)
			if err != nil {
				return err
			}
			return r.writeJSONOutput(opts, fsCatOutput{
				Path:        p,
				Slice:       slice.Ref.Account + ":" + slice.Ref.Slice,
				CommitID:    commitID,
				ContentHash: resolved.Entry.ContentHash,
				DataBase64:  base64.StdEncoding.EncodeToString(data),
			})
		}
		if opts.Quiet {
			return nil
		}
		return writeBlobStream(callCtx, blobClient, slice.Ref, resolved.Entry.ContentHash, 0, 0, r.stdout())
	}
	read, err := repo.ReadFile(callCtx, &corev1.ReadFileRequest{CommitId: commitID, Path: p})
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, fsCatOutput{
			Path:        p,
			Slice:       slice.Ref.Account + ":" + slice.Ref.Slice,
			CommitID:    commitID,
			ContentHash: read.ContentHash,
			DataBase64:  base64.StdEncoding.EncodeToString(read.Data),
		})
	}
	if opts.Quiet {
		return nil
	}
	_, err = r.stdout().Write(read.Data)
	return err
}

func listDirectoryAll(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.ListDirectoryRequest) ([]*corev1.TreeEntry, error) {
	entries, _, err := listDirectoryPages(ctx, repo, req)
	return entries, err
}

// listDirectoryPages reads every page of a listing. recursive reports whether
// the server listed recursively, as req.Recursive asks; a server older than
// recursive listing lists one level.
func listDirectoryPages(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.ListDirectoryRequest) ([]*corev1.TreeEntry, bool, error) {
	if req == nil {
		req = &corev1.ListDirectoryRequest{}
	}
	pageReq := &corev1.ListDirectoryRequest{
		CommitId:   req.CommitId,
		Path:       req.Path,
		Cursor:     req.Cursor,
		PageSize:   req.PageSize,
		Slice:      req.Slice,
		RootTreeId: req.RootTreeId,
		Recursive:  req.Recursive,
	}
	var entries []*corev1.TreeEntry
	recursive := true
	for {
		page, err := repo.ListDirectory(ctx, pageReq)
		if err != nil {
			return nil, false, err
		}
		entries = append(entries, page.Entries...)
		recursive = recursive && page.Recursive
		if strings.TrimSpace(page.NextCursor) == "" {
			return entries, recursive, nil
		}
		if page.NextCursor == pageReq.Cursor {
			return nil, false, fmt.Errorf("directory pagination did not advance for %s", pageReq.Path)
		}
		pageReq.Cursor = page.NextCursor
	}
}

func (r Runner) homeFSReadScope(ctx context.Context) (UserConfig, *grpc.ClientConn, *corev1.Slice, corev1.RepositoryServiceClient, string, error) {
	cfg, err := r.readUserConfig()
	if err != nil {
		return UserConfig{}, nil, nil, nil, "", err
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return UserConfig{}, nil, nil, nil, "", err
	}
	callCtx := authContext(ctx, cfg)
	slice, err := r.personalHomeSlice(callCtx, cfg, conn)
	if err != nil {
		conn.Close()
		return UserConfig{}, nil, nil, nil, "", err
	}
	repo := corev1.NewRepositoryServiceClient(conn)
	ref, err := repo.GetRef(callCtx, &corev1.GetRefRequest{RefName: model.DefaultTargetRef})
	if err != nil {
		conn.Close()
		return UserConfig{}, nil, nil, nil, "", err
	}
	return cfg, conn, slice, repo, ref.CommitId, nil
}

func fsEntryName(entry *corev1.TreeEntry) string {
	if entry == nil {
		return ""
	}
	if entry.Name != "" {
		return entry.Name
	}
	return path.Base(entry.Path)
}

func fsEntryOutputFromProto(entry *corev1.TreeEntry) fsEntryOutput {
	if entry == nil {
		return fsEntryOutput{}
	}
	return fsEntryOutput{
		Path:        entry.Path,
		Name:        fsEntryName(entry),
		Kind:        entryKindName(entry.Kind),
		Mode:        entry.Mode,
		Size:        entry.Size,
		TreeID:      entry.TreeId,
		BlobID:      entry.BlobId,
		ContentHash: entry.ContentHash,
	}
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

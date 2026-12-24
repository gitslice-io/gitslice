package fs

import (
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// ListOutput is the structured JSON output for `gs fs ls`.
type ListOutput struct {
	Path     string        `json:"path"`
	Slice    string        `json:"slice"`
	CommitID string        `json:"commit_id"`
	Entries  []EntryOutput `json:"entries"`
}

// EntryOutput describes a single remote tree entry in `gs fs ls`.
type EntryOutput struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Mode        uint32 `json:"mode,omitempty"`
	Size        int64  `json:"size,omitempty"`
	TreeID      string `json:"tree_id,omitempty"`
	BlobID      string `json:"blob_id,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
}

// CatOutput is the structured JSON output for `gs fs cat`.
type CatOutput struct {
	Path        string `json:"path"`
	Slice       string `json:"slice"`
	CommitID    string `json:"commit_id"`
	ContentHash string `json:"content_hash,omitempty"`
	DataBase64  string `json:"data_base64"`
}

type listOptions struct {
	Recursive bool
	Long      bool
}

// PersonalHomeSlice resolves the signed-in user's personal home slice.
func PersonalHomeSlice(s clibase.Session) (*corev1.Slice, error) {
	accountSlug, err := s.PersonalAccountSlug()
	if err != nil {
		return nil, err
	}
	slice, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: accountSlug, Slice: "home"},
	})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound || grpcstatus.Code(err) == codes.PermissionDenied {
			return nil, clibase.UserError("no_home_slice", "personal home slice was not found for "+accountSlug, "Choose a username in the web app to create your account.")
		}
		return nil, err
	}
	return slice, nil
}

func withHomeReadScope(app clibase.App, ctx context.Context, fn func(s clibase.Session, slice *corev1.Slice, commitID string) error) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		slice, err := PersonalHomeSlice(s)
		if err != nil {
			return err
		}
		commitID := strings.TrimSpace(slice.GetHeadCommitId())
		if commitID == "" {
			ref, err := s.Repository().GetRef(s.Ctx(), &corev1.GetRefRequest{
				RefName: model.DefaultTargetRef,
				Slice:   slice.GetRef(),
			})
			if err != nil {
				return err
			}
			commitID = ref.CommitId
		}
		return fn(s, slice, commitID)
	})
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options, requestedPath string, listOpts listOptions) error {
	return withHomeReadScope(app, ctx, func(s clibase.Session, slice *corev1.Slice, commitID string) error {
		root, err := HomeSliceRoot(slice)
		if err != nil {
			return err
		}
		p := strings.TrimSpace(requestedPath)
		usingDefaultPath := p == ""
		if p == "" {
			p = root
		}
		p, err = NormalizeHomePath(slice, p, true)
		if err != nil {
			return err
		}
		color := app.ColorEnabled(opts)
		if usingDefaultPath && !opts.JSONOutput() && !opts.Quiet {
			scope := slice.Ref.Account + "/" + slice.Ref.Slice
			fmt.Fprintf(app.Stderr(), "%s listing %s at %s\n", clibase.Colorize(color, clibase.AnsiDim, "remote:"), scope, clibase.FormatDepotPath(p))
		}
		callCtx := s.Ctx()
		repo := s.Repository()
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
			listEntries, err := ListDirectoryRecursive(callCtx, repo, commitID, p)
			if err != nil {
				return err
			}
			entries = append(entries, listEntries...)
		} else {
			listEntries, err := ListDirectoryAll(callCtx, repo, &corev1.ListDirectoryRequest{CommitId: commitID, Path: p, PageSize: 1000})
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
			out := ListOutput{
				Path:     p,
				Slice:    slice.Ref.Account + "/" + slice.Ref.Slice,
				CommitID: commitID,
				Entries:  make([]EntryOutput, 0, len(entries)),
			}
			for _, entry := range entries {
				out.Entries = append(out.Entries, entryOutputFromProto(entry))
			}
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		for _, entry := range entries {
			display := fsEntryDisplayPath(entry, p, listOpts.Recursive)
			if entry.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY {
				display += "/"
				display = clibase.Colorize(color, clibase.AnsiBlue, display)
			}
			if listOpts.Long {
				fmt.Fprintf(app.Stdout(), "%-4s %10s  %-12s  %s\n",
					fsEntryModeLabel(entry),
					fsEntrySizeLabel(entry),
					fsEntryShortHash(entry),
					display,
				)
			} else {
				fmt.Fprintln(app.Stdout(), display)
			}
		}
		return nil
	})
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

// ListDirectoryRecursive fetches every entry beneath rootPath in a single
// recursive ListDirectory call when the server supports it, falling back to
// breadth-first traversal on older servers.
func ListDirectoryRecursive(ctx context.Context, repo corev1.RepositoryServiceClient, commitID, rootPath string) ([]*corev1.TreeEntry, error) {
	entries, recursive, err := ListDirectoryPages(ctx, repo, &corev1.ListDirectoryRequest{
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
		children, err := ListDirectoryAll(ctx, repo, &corev1.ListDirectoryRequest{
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

// ListRemoteEntriesMap returns all entries at or beneath remotePath keyed by
// canonical path. If remotePath does not exist yet, it returns an empty map
// with exists == false and nil error.
func ListRemoteEntriesMap(ctx context.Context, repo corev1.RepositoryServiceClient, commitID, remotePath string) (map[string]*corev1.TreeEntry, bool, error) {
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
	listEntries, err := ListDirectoryRecursive(ctx, repo, commitID, remotePath)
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

func runCat(app clibase.App, ctx context.Context, opts clibase.Options, requestedPath string) error {
	return withHomeReadScope(app, ctx, func(s clibase.Session, slice *corev1.Slice, commitID string) error {
		p, err := NormalizeHomePath(slice, requestedPath, true)
		if err != nil {
			return err
		}
		callCtx := s.Ctx()
		repo := s.Repository()
		resolved, err := repo.ResolvePath(callCtx, &corev1.ResolvePathRequest{CommitId: commitID, Path: p})
		if err != nil {
			return err
		}
		if resolved.Entry == nil || resolved.Entry.Kind != corev1.EntryKind_ENTRY_KIND_FILE {
			return fmt.Errorf("%s is not a file", clibase.FormatDepotPath(p))
		}
		if resolved.Entry.Size > transfer.StreamThresholdBytes && resolved.Entry.ContentHash != "" {
			blobClient := s.Blob()
			if opts.JSONOutput() {
				data, err := transfer.ReadBlobStreamBytes(callCtx, blobClient, slice.Ref, resolved.Entry.ContentHash, 0, 0)
				if err != nil {
					return err
				}
				return app.WriteJSONOutput(opts, CatOutput{
					Path:        p,
					Slice:       slice.Ref.Account + "/" + slice.Ref.Slice,
					CommitID:    commitID,
					ContentHash: resolved.Entry.ContentHash,
					DataBase64:  base64.StdEncoding.EncodeToString(data),
				})
			}
			if opts.Quiet {
				return nil
			}
			return transfer.WriteBlobStream(callCtx, blobClient, slice.Ref, resolved.Entry.ContentHash, 0, 0, app.Stdout())
		}
		read, err := repo.ReadFile(callCtx, &corev1.ReadFileRequest{CommitId: commitID, Path: p})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, CatOutput{
				Path:        p,
				Slice:       slice.Ref.Account + "/" + slice.Ref.Slice,
				CommitID:    commitID,
				ContentHash: read.ContentHash,
				DataBase64:  base64.StdEncoding.EncodeToString(read.Data),
			})
		}
		if opts.Quiet {
			return nil
		}
		_, err = app.Stdout().Write(read.Data)
		return err
	})
}

// ListDirectoryAll reads all paginated entries for req.
func ListDirectoryAll(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.ListDirectoryRequest) ([]*corev1.TreeEntry, error) {
	entries, _, err := ListDirectoryPages(ctx, repo, req)
	return entries, err
}

// ListDirectoryPages reads every page of a listing. recursive reports whether
// the server listed recursively, as req.Recursive asks; a server older than
// recursive listing lists one level.
func ListDirectoryPages(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.ListDirectoryRequest) ([]*corev1.TreeEntry, bool, error) {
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

func fsEntryName(entry *corev1.TreeEntry) string {
	if entry == nil {
		return ""
	}
	if entry.Name != "" {
		return entry.Name
	}
	return path.Base(entry.Path)
}

func entryOutputFromProto(entry *corev1.TreeEntry) EntryOutput {
	if entry == nil {
		return EntryOutput{}
	}
	return EntryOutput{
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

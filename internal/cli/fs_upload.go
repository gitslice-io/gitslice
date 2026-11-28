package cli

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gitslice.io/gitslice/internal/model"
	"gitslice.io/gitslice/internal/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fsUploadOptions struct {
	Recursive   bool
	Concurrency int
	NoSubmit    bool
	Exclude     []string
	Message     string
	DryRun      bool
	Delete      bool
	Force       bool
}

type localUploadPlan struct {
	IsDir           bool
	RemoteRoot      string
	Files           []localUploadFile
	EmptyRemoteDirs []string
}

type localUploadFile struct {
	LocalPath   string
	RemotePath  string
	Mode        uint32
	Size        int64
	ContentHash string
	BlobID      string
}

type fsSyncDiff struct {
	ToUpload       []localUploadFile
	EmptyDirs      []string
	AddedPaths     []string
	ModifiedPaths  []string
	DeletedPaths   []string
	UnchangedCount int
}

func (r Runner) runFSUpload(ctx context.Context, opts commandOptions, localPath, remotePath string, uploadOpts fsUploadOptions) error {
	if uploadOpts.Concurrency <= 0 {
		return userError("invalid_args", "upload concurrency must be positive", "Pass --concurrency 1 or higher.")
	}
	cfg, conn, mutator, err := r.homeFileMutator(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	source := localUploadSourcePath(r.cwd(), localPath)
	plan, err := buildLocalUploadPlan(mutator.slice, source, remotePath, uploadOpts.Recursive, uploadOpts.Exclude)
	if err != nil {
		return err
	}
	if uploadOpts.Delete && !plan.IsDir {
		return userError("invalid_args", "--delete can only be used when uploading a directory with --recursive", "Pass --recursive with a local directory source.")
	}
	if len(plan.Files) == 0 && len(plan.EmptyRemoteDirs) == 0 && !uploadOpts.Delete {
		return userError("empty_upload", "no files or directories to upload", "Choose a non-empty source or a destination below the home root.")
	}
	if len(plan.Files) > 0 {
		if err := hashLocalUploadFiles(ctx, plan.Files, boundedUploadConcurrency(uploadOpts.Concurrency, len(plan.Files))); err != nil {
			return err
		}
	}

	var remoteEntries map[string]*corev1.TreeEntry
	if !uploadOpts.Force || uploadOpts.Delete || uploadOpts.DryRun {
		callCtx := authContext(ctx, cfg)
		repo := corev1.NewRepositoryServiceClient(conn)
		ref, err := repo.GetRef(callCtx, &corev1.GetRefRequest{RefName: model.DefaultTargetRef})
		if err != nil {
			return err
		}
		remoteEntries, _, err = listRemoteEntriesMap(callCtx, repo, ref.CommitId, plan.RemoteRoot)
		if err != nil {
			return err
		}
	}

	diff := computeFSUploadDiff(plan, remoteEntries, uploadOpts.Force, uploadOpts.Delete)

	allChanged := make([]string, 0, len(diff.AddedPaths)+len(diff.ModifiedPaths)+len(diff.DeletedPaths))
	allChanged = append(allChanged, diff.AddedPaths...)
	allChanged = append(allChanged, diff.ModifiedPaths...)
	allChanged = append(allChanged, diff.DeletedPaths...)
	sort.Strings(allChanged)

	sliceName := mutator.slice.Ref.Account + ":" + mutator.slice.Ref.Slice
	if uploadOpts.DryRun {
		out := fileMutationOutput{
			Operation:     "upload",
			Slice:         sliceName,
			Submitted:     false,
			UpToDate:      len(allChanged) == 0,
			ChangedPaths:  allChanged,
			SkippedPaths:  diff.UnchangedCount,
			DryRun:        true,
			AddedPaths:    diff.AddedPaths,
			ModifiedPaths: diff.ModifiedPaths,
			DeletedPaths:  diff.DeletedPaths,
		}
		if opts.JSONOutput() {
			return r.writeJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		color := r.colorEnabled(opts)
		for _, p := range diff.AddedPaths {
			fmt.Fprintf(r.stdout(), "%s  %s\n", colorize(color, ansiGreen, "A"), p)
		}
		for _, p := range diff.ModifiedPaths {
			fmt.Fprintf(r.stdout(), "%s  %s\n", colorize(color, ansiYellow, "M"), p)
		}
		for _, p := range diff.DeletedPaths {
			fmt.Fprintf(r.stdout(), "%s  %s\n", colorize(color, ansiRed, "D"), p)
		}
		fmt.Fprintf(r.stdout(), "dry-run for %s: %d to add, %d to modify, %d to delete, %d unchanged\n",
			sliceName, len(diff.AddedPaths), len(diff.ModifiedPaths), len(diff.DeletedPaths), diff.UnchangedCount)
		return nil
	}

	if len(diff.ToUpload) == 0 && len(diff.EmptyDirs) == 0 && len(diff.DeletedPaths) == 0 {
		return mutator.writeUpToDateWithSkipped(opts, "upload", diff.UnchangedCount)
	}

	edits := make([]*corev1.FileEdit, 0, len(diff.ToUpload)+len(diff.EmptyDirs)+len(diff.DeletedPaths))
	if len(diff.ToUpload) > 0 {
		fileEdits, err := r.uploadHashedLocalFiles(ctx, cfg, conn, mutator.slice.Ref, diff.ToUpload, uploadOpts.Concurrency)
		if err != nil {
			return err
		}
		edits = append(edits, fileEdits...)
	}
	for _, dir := range diff.EmptyDirs {
		edits = append(edits, &corev1.FileEdit{Op: "mkdir", Path: dir})
	}
	for _, delPath := range diff.DeletedPaths {
		edits = append(edits, &corev1.FileEdit{Op: "delete", Path: delPath})
	}
	return mutator.applyWithOptions(ctx, opts, "upload", edits, fileMutationApplyOptions{
		NoSubmit:     uploadOpts.NoSubmit,
		Title:        uploadOpts.Message,
		SkippedPaths: diff.UnchangedCount,
	})
}

func computeFSUploadDiff(plan localUploadPlan, remoteEntries map[string]*corev1.TreeEntry, force, includeDeletes bool) fsSyncDiff {
	diff := fsSyncDiff{}
	localFileSet := make(map[string]struct{}, len(plan.Files))
	for _, file := range plan.Files {
		localFileSet[file.RemotePath] = struct{}{}
		existing, exists := remoteEntries[file.RemotePath]
		if exists && existing.Kind == corev1.EntryKind_ENTRY_KIND_FILE {
			if !force && remoteFileMatchesLocal(existing, file) {
				diff.UnchangedCount++
				continue
			}
			diff.ToUpload = append(diff.ToUpload, file)
			diff.ModifiedPaths = append(diff.ModifiedPaths, file.RemotePath)
		} else {
			diff.ToUpload = append(diff.ToUpload, file)
			diff.AddedPaths = append(diff.AddedPaths, file.RemotePath)
		}
	}
	for _, dir := range plan.EmptyRemoteDirs {
		existing, exists := remoteEntries[dir]
		if !force && exists && existing.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY {
			continue
		}
		diff.EmptyDirs = append(diff.EmptyDirs, dir)
		diff.AddedPaths = append(diff.AddedPaths, dir)
	}
	if includeDeletes && plan.IsDir && len(remoteEntries) > 0 {
		prefix := strings.TrimRight(plan.RemoteRoot, "/") + "/"
		for remotePath, entry := range remoteEntries {
			if entry == nil || entry.Kind != corev1.EntryKind_ENTRY_KIND_FILE {
				continue
			}
			if !strings.HasPrefix(remotePath, prefix) {
				continue
			}
			if _, ok := localFileSet[remotePath]; !ok {
				diff.DeletedPaths = append(diff.DeletedPaths, remotePath)
			}
		}
	}
	sort.Strings(diff.AddedPaths)
	sort.Strings(diff.ModifiedPaths)
	sort.Strings(diff.DeletedPaths)
	return diff
}

func remoteFileMatchesLocal(remote *corev1.TreeEntry, local localUploadFile) bool {
	if remote == nil || remote.ContentHash == "" || local.ContentHash == "" {
		return false
	}
	if remote.ContentHash != local.ContentHash {
		return false
	}
	return normalizedSnapshotMode(remote.Mode) == normalizedSnapshotMode(local.Mode)
}
func localUploadSourcePath(cwd, value string) string {
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Clean(filepath.Join(cwd, value))
}

func buildLocalUploadPlan(slice *corev1.Slice, source, remotePath string, recursive bool, excludes []string) (localUploadPlan, error) {
	info, err := os.Lstat(source)
	if err != nil {
		return localUploadPlan{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return localUploadPlan{}, userError("unsupported_local_file", "local source is a symlink: "+source, "Upload regular files or directories.")
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return localUploadPlan{}, userError("unsupported_local_file", "local source is not a regular file: "+source, "Upload regular files or directories.")
		}
		p, err := normalizeMutationPath(slice, remotePath)
		if err != nil {
			return localUploadPlan{}, err
		}
		plan := localUploadPlan{RemoteRoot: p, IsDir: false}
		if !matchesUploadExclude(filepath.Base(source), false, excludes) {
			plan.Files = []localUploadFile{{
				LocalPath:  source,
				RemotePath: p,
				Mode:       uploadFileMode(info.Mode()),
				Size:       info.Size(),
			}}
		}
		return plan, nil
	}
	if !recursive {
		return localUploadPlan{}, userError("recursive_required", "local source is a directory: "+source, "Pass --recursive to upload directories.")
	}
	remoteRoot, err := normalizeHomePath(slice, remotePath, true)
	if err != nil {
		return localUploadPlan{}, err
	}
	root, err := homeSliceRoot(slice)
	if err != nil {
		return localUploadPlan{}, err
	}
	source = filepath.Clean(source)
	plan := localUploadPlan{
		IsDir:      true,
		RemoteRoot: remoteRoot,
	}
	dirs := map[string]struct{}{}
	nonEmptyDirs := map[string]struct{}{}
	err = filepath.WalkDir(source, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if matchesUploadExclude(rel, entry.IsDir(), excludes) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		parent := path.Dir(rel)
		if parent == "." {
			parent = ""
		}
		nonEmptyDirs[parent] = struct{}{}
		if entry.Type()&fs.ModeSymlink != 0 {
			return userError("unsupported_local_file", "local source contains a symlink: "+p, "Upload regular files or directories, or skip it with --exclude.")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs[rel] = struct{}{}
			return nil
		}
		if !info.Mode().IsRegular() {
			return userError("unsupported_local_file", "local source contains a non-regular file: "+p, "Upload regular files or directories, or skip it with --exclude.")
		}
		remoteFile, err := normalizeMutationPath(slice, joinRemoteUploadPath(remoteRoot, rel))
		if err != nil {
			return err
		}
		plan.Files = append(plan.Files, localUploadFile{
			LocalPath:  p,
			RemotePath: remoteFile,
			Mode:       uploadFileMode(info.Mode()),
			Size:       info.Size(),
		})
		return nil
	})
	if err != nil {
		return localUploadPlan{}, err
	}
	if len(plan.Files) == 0 && len(dirs) == 0 {
		if remoteRoot == root {
			return plan, nil
		}
		dir, err := normalizeMutationPath(slice, remoteRoot)
		if err != nil {
			return localUploadPlan{}, err
		}
		plan.EmptyRemoteDirs = append(plan.EmptyRemoteDirs, dir)
		return plan, nil
	}
	emptyDirs := make([]string, 0, len(dirs))
	for dir := range dirs {
		if _, ok := nonEmptyDirs[dir]; ok {
			continue
		}
		emptyDirs = append(emptyDirs, dir)
	}
	sort.Strings(emptyDirs)
	for _, dir := range emptyDirs {
		remoteDir, err := normalizeMutationPath(slice, joinRemoteUploadPath(remoteRoot, dir))
		if err != nil {
			return localUploadPlan{}, err
		}
		plan.EmptyRemoteDirs = append(plan.EmptyRemoteDirs, remoteDir)
	}
	sort.Slice(plan.Files, func(i, j int) bool {
		return plan.Files[i].RemotePath < plan.Files[j].RemotePath
	})
	return plan, nil
}

// matchesUploadExclude checks whether a slash-separated relative path matches
// any user-supplied --exclude pattern. Patterns without a slash match either
// the full relative path or any path segment (basename); patterns containing a
// slash match the relative path (including ** wildcards).
func matchesUploadExclude(rel string, isDir bool, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "./")
	base := path.Base(rel)
	segments := strings.Split(rel, "/")
	for _, raw := range patterns {
		pat := strings.TrimSpace(filepath.ToSlash(raw))
		if pat == "" {
			continue
		}
		dirOnly := strings.HasSuffix(pat, "/")
		pat = strings.TrimSuffix(pat, "/")
		pat = strings.TrimPrefix(pat, "./")
		if dirOnly && !isDir {
			// A dir-only pattern like "dist/" still excludes descendants if WalkDir didn't skip it.
			if strings.HasPrefix(rel, pat+"/") {
				return true
			}
			continue
		}
		if !strings.Contains(pat, "/") {
			if ok, _ := path.Match(pat, base); ok {
				return true
			}
			for _, seg := range segments {
				if ok, _ := path.Match(pat, seg); ok {
					return true
				}
			}
			continue
		}
		if matchGlobPath(pat, rel) {
			return true
		}
	}
	return false
}

// matchGlobPath matches a slash-separated glob pattern supporting "*" within a
// segment and "**" across zero or more path segments.
func matchGlobPath(pattern, target string) bool {
	return matchGlobSegments(strings.Split(pattern, "/"), strings.Split(target, "/"))
}

func matchGlobSegments(pat, seg []string) bool {
	if len(pat) == 0 {
		return len(seg) == 0
	}
	if pat[0] == "**" {
		if matchGlobSegments(pat[1:], seg) {
			return true
		}
		if len(seg) > 0 {
			return matchGlobSegments(pat, seg[1:])
		}
		return false
	}
	if len(seg) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], seg[0])
	if err != nil || !ok {
		return false
	}
	return matchGlobSegments(pat[1:], seg[1:])
}

func joinRemoteUploadPath(root, rel string) string {
	if rel == "" || rel == "." {
		return root
	}
	return path.Join(root, rel)
}

func uploadFileMode(mode fs.FileMode) uint32 {
	if mode&0o111 != 0 {
		return 0o100755
	}
	return 0o100644
}

func (r Runner) uploadLocalFiles(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, sliceRef *corev1.SliceRef, files []localUploadFile, concurrency int) ([]*corev1.FileEdit, error) {
	files = append([]localUploadFile(nil), files...)
	if err := hashLocalUploadFiles(ctx, files, boundedUploadConcurrency(concurrency, len(files))); err != nil {
		return nil, err
	}
	return r.uploadHashedLocalFiles(ctx, cfg, conn, sliceRef, files, concurrency)
}

func (r Runner) uploadHashedLocalFiles(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, sliceRef *corev1.SliceRef, files []localUploadFile, concurrency int) ([]*corev1.FileEdit, error) {
	edits := make([]*corev1.FileEdit, 0, len(files))
	for _, file := range files {
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        file.RemotePath,
			ContentHash: file.ContentHash,
			Mode:        file.Mode,
		})
	}
	tm := NewTransferManager(nil, corev1.NewBlobServiceClient(conn), sliceRef, nil)
	if _, err := tm.AttachAndUploadBlobs(authContext(ctx, cfg), edits, BlobLocalFileSources(files), nil, concurrency); err != nil {
		return nil, err
	}
	return edits, nil
}

func hashLocalUploadFiles(ctx context.Context, files []localUploadFile, concurrency int) error {
	type result struct {
		index       int
		contentHash string
		size        int64
		err         error
	}
	progress := startProgress(ctx, "hashing", "files", len(files))
	defer progress.Finish()
	jobs := make(chan int)
	results := make(chan result, len(files))
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				select {
				case <-ctx.Done():
					results <- result{index: index, err: ctx.Err()}
					continue
				default:
				}
				f, err := os.Open(files[index].LocalPath)
				if err != nil {
					results <- result{index: index, err: err}
					continue
				}
				hash, size, hashErr := objectid.RawContentHashReader(f)
				closeErr := f.Close()
				if hashErr != nil {
					results <- result{index: index, err: hashErr}
					continue
				}
				if closeErr != nil {
					results <- result{index: index, err: closeErr}
					continue
				}
				results <- result{index: index, contentHash: hash, size: size}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for i := range files {
			select {
			case <-ctx.Done():
				return
			case jobs <- i:
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	for result := range results {
		progress.Add(1)
		if result.err != nil {
			return result.err
		}
		files[result.index].ContentHash = result.contentHash
		files[result.index].Size = result.size
	}
	return ctx.Err()
}

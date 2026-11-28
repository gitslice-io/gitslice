package cli

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"sync"

	"gitslice.io/gitslice/internal/model"
	"gitslice.io/gitslice/internal/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fsUploadOptions struct {
	Recursive   bool
	Concurrency int
	NoSubmit    bool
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
	plan, err := buildLocalUploadPlan(mutator.slice, source, remotePath, uploadOpts.Recursive)
	if err != nil {
		return err
	}
	if len(plan.Files) == 0 && len(plan.EmptyRemoteDirs) == 0 {
		return userError("empty_upload", "no files or directories to upload", "Choose a non-empty source or a destination below the home root.")
	}
	if len(plan.Files) > 0 {
		if err := hashLocalUploadFiles(ctx, plan.Files, boundedUploadConcurrency(uploadOpts.Concurrency, len(plan.Files))); err != nil {
			return err
		}
	}
	callCtx := authContext(ctx, cfg)
	plan, err = filterUnchangedUploadPlan(callCtx, corev1.NewRepositoryServiceClient(conn), mutator.slice.Ref, plan)
	if err != nil {
		return err
	}
	if len(plan.Files) == 0 && len(plan.EmptyRemoteDirs) == 0 {
		return mutator.writeUpToDate(opts, "upload")
	}
	edits := make([]*corev1.FileEdit, 0, len(plan.Files)+len(plan.EmptyRemoteDirs))
	if len(plan.Files) > 0 {
		fileEdits, err := r.uploadHashedLocalFiles(ctx, cfg, conn, mutator.slice.Ref, plan.Files, uploadOpts.Concurrency)
		if err != nil {
			return err
		}
		edits = append(edits, fileEdits...)
	}
	for _, dir := range plan.EmptyRemoteDirs {
		edits = append(edits, &corev1.FileEdit{Op: "mkdir", Path: dir})
	}
	return mutator.apply(ctx, opts, "upload", edits, uploadOpts.NoSubmit)
}

func localUploadSourcePath(cwd, value string) string {
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Clean(filepath.Join(cwd, value))
}

func buildLocalUploadPlan(slice *corev1.Slice, source, remotePath string, recursive bool) (localUploadPlan, error) {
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
		return localUploadPlan{
			RemoteRoot: p,
			Files: []localUploadFile{{
				LocalPath:  source,
				RemotePath: p,
				Mode:       uploadFileMode(info.Mode()),
				Size:       info.Size(),
			}},
		}, nil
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
		parent := path.Dir(rel)
		if parent == "." {
			parent = ""
		}
		nonEmptyDirs[parent] = struct{}{}
		if entry.Type()&fs.ModeSymlink != 0 {
			return userError("unsupported_local_file", "local source contains a symlink: "+p, "Upload regular files or directories.")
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
			return userError("unsupported_local_file", "local source contains a non-regular file: "+p, "Upload regular files or directories.")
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

func filterUnchangedUploadPlan(ctx context.Context, repo corev1.RepositoryServiceClient, sliceRef *corev1.SliceRef, plan localUploadPlan) (localUploadPlan, error) {
	ref, err := repo.GetRef(ctx, &corev1.GetRefRequest{RefName: model.DefaultTargetRef})
	if err != nil {
		return localUploadPlan{}, err
	}
	if ref.CommitId == "" {
		return plan, nil
	}
	if !plan.IsDir {
		if len(plan.Files) != 1 {
			return plan, nil
		}
		resolved, err := repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: ref.CommitId, Path: plan.Files[0].RemotePath})
		if grpcstatus.Code(err) == codes.NotFound {
			return plan, nil
		}
		if err != nil {
			return localUploadPlan{}, err
		}
		if resolved.Entry != nil &&
			resolved.Entry.Kind == corev1.EntryKind_ENTRY_KIND_FILE &&
			resolved.Entry.ContentHash == plan.Files[0].ContentHash &&
			normalizedSnapshotMode(resolved.Entry.Mode) == normalizedSnapshotMode(plan.Files[0].Mode) {
			plan.Files = nil
		}
		return plan, nil
	}
	resolved, err := repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: ref.CommitId, Path: plan.RemoteRoot})
	if grpcstatus.Code(err) == codes.NotFound {
		return plan, nil
	}
	if err != nil {
		return localUploadPlan{}, err
	}
	if resolved.Entry == nil || resolved.Entry.Kind != corev1.EntryKind_ENTRY_KIND_DIRECTORY {
		return plan, nil
	}
	remoteFiles := make(map[string]*corev1.TreeEntry)
	remoteDirs := map[string]struct{}{
		plan.RemoteRoot: {},
	}
	entries, recursive, err := listDirectoryPages(ctx, repo, &corev1.ListDirectoryRequest{
		CommitId:  ref.CommitId,
		Path:      plan.RemoteRoot,
		PageSize:  10000,
		Slice:     sliceRef,
		Recursive: true,
	})
	if err != nil && grpcstatus.Code(err) != codes.NotFound {
		return localUploadPlan{}, err
	}
	if err == nil {
		queue := make([]string, 0)
		recordEntries := func(list []*corev1.TreeEntry) {
			for _, entry := range list {
				if entry == nil {
					continue
				}
				switch entry.Kind {
				case corev1.EntryKind_ENTRY_KIND_FILE:
					remoteFiles[entry.Path] = entry
				case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
					remoteDirs[entry.Path] = struct{}{}
					if !recursive {
						queue = append(queue, entry.Path)
					}
				}
			}
		}
		recordEntries(entries)
		for len(queue) > 0 {
			dirPath := queue[0]
			queue = queue[1:]
			subEntries, subErr := listDirectoryAll(ctx, repo, &corev1.ListDirectoryRequest{
				CommitId: ref.CommitId,
				Path:     dirPath,
				PageSize: 1000,
				Slice:    sliceRef,
			})
			if grpcstatus.Code(subErr) == codes.NotFound {
				continue
			}
			if subErr != nil {
				return localUploadPlan{}, subErr
			}
			recordEntries(subEntries)
		}
	}
	filteredFiles := make([]localUploadFile, 0, len(plan.Files))
	for _, file := range plan.Files {
		if remote, ok := remoteFiles[file.RemotePath]; ok &&
			remote.ContentHash == file.ContentHash &&
			normalizedSnapshotMode(remote.Mode) == normalizedSnapshotMode(file.Mode) {
			continue
		}
		filteredFiles = append(filteredFiles, file)
	}
	filteredDirs := make([]string, 0, len(plan.EmptyRemoteDirs))
	for _, dir := range plan.EmptyRemoteDirs {
		if _, ok := remoteDirs[dir]; ok {
			continue
		}
		filteredDirs = append(filteredDirs, dir)
	}
	plan.Files = filteredFiles
	plan.EmptyRemoteDirs = filteredDirs
	return plan, nil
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

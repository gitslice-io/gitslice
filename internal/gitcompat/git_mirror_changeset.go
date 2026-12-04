package gitcompat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"

	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ChangesetMirrorSpec describes a draft changeset patchset to push to a
// slice's Git mirror under a dedicated draft branch ref.
type ChangesetMirrorSpec struct {
	ChangesetID    string
	PatchsetID     string
	PatchsetNumber int64
	Title          string
	BaseCommitID   string
	ResultTreeID   string
	// Ref is the full remote ref name, e.g. refs/heads/gitslice/cs-a1b2c3d4e5.
	Ref         string
	AuthorName  string
	AuthorEmail string
	// CoAuthors lists optional "Name <email>" entries added as Co-authored-by trailers.
	CoAuthors []string
}

// ChangesetMirrorResult reports a pushed draft changeset commit.
type ChangesetMirrorResult struct {
	GitSHA string
	Ref    string
	Subdir string
}

const maxChangesetMirrorParentWalk = 2000

// PushChangesetMirror materializes a draft patchset's slice tree as a Git
// commit parented on the mirrored base commit and force-pushes it to spec.Ref.
func (p *Projector) PushChangesetMirror(ctx context.Context, account, sliceSlug string, target MirrorTarget, spec ChangesetMirrorSpec) (*ChangesetMirrorResult, error) {
	if !validGitSlug(account) || !validGitSlug(sliceSlug) {
		return nil, fmt.Errorf("invalid slice %q/%q", account, sliceSlug)
	}
	if !validMirrorBranchRef(spec.Ref) {
		return nil, fmt.Errorf("invalid changeset mirror ref %q", spec.Ref)
	}
	if strings.TrimSpace(spec.ResultTreeID) == "" {
		return nil, fmt.Errorf("changeset %s patchset %s has no result tree", spec.ChangesetID, spec.PatchsetID)
	}
	slice, err := p.slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: sliceSlug})
	if err != nil {
		return nil, err
	}
	prefixes, err := projectionPrefixes(slice)
	if err != nil {
		return nil, err
	}
	subdir, err := MirrorSubdir(slice)
	if err != nil {
		return nil, err
	}
	repoPath, projection, err := p.ensureResolved(ctx, account, sliceSlug, slice)
	if err != nil {
		return nil, err
	}
	work := filepath.Join(p.cacheRoot, ".mirrors", account, sliceSlug+".git")
	return p.pushChangesetMirrorRepo(ctx, repoPath, work, prefixes, subdir, projection, target, spec)
}

func (p *Projector) pushChangesetMirrorRepo(ctx context.Context, repoPath, work string, prefixes []string, subdir string, projection *Projection, target MirrorTarget, spec ChangesetMirrorSpec) (*ChangesetMirrorResult, error) {
	unlockWork := p.acquireLock(work)
	defer unlockWork()
	if err := prepareMirrorWork(ctx, work, repoPath); err != nil {
		_ = os.RemoveAll(work)
		return nil, err
	}
	env, redact := mirrorRemoteEnv(target)
	remoteEnv := append([]string{"GIT_DIR=" + work}, env...)
	runRemote := func(args ...string) (string, error) {
		out, err := gitOutput(ctx, work, remoteEnv, args...)
		if err != nil {
			return "", errors.New(redact(err.Error()))
		}
		return out, nil
	}

	branch := strings.TrimSpace(target.Branch)
	if branch == "" {
		branch = "main"
	}
	remoteBranchRef := "refs/heads/" + branch
	trackingRef := "refs/remotes/mirror/" + branch

	lsOut, err := runRemote("ls-remote", "--refs", target.URL, remoteBranchRef)
	if err != nil {
		return nil, fmt.Errorf("read mirror remote: %w", err)
	}
	remoteBranchHead := parseLSRemoteRef(lsOut, remoteBranchRef)
	if remoteBranchHead != "" {
		if _, err := runRemote("fetch", "--quiet", "--no-tags", target.URL, "+"+remoteBranchRef+":"+trackingRef); err != nil {
			return nil, fmt.Errorf("fetch mirror branch %s: %w", branch, err)
		}
	} else {
		_, _ = gitOutput(ctx, work, []string{"GIT_DIR=" + work}, "update-ref", "-d", trackingRef)
	}

	parentSHA := ""
	if remoteBranchHead != "" {
		parentSHA, err = p.resolveMirroredParent(ctx, work, trackingRef, projection, spec.BaseCommitID)
		if err != nil {
			return nil, err
		}
	}

	treeSHA, err := p.materializeChangesetTree(ctx, work, prefixes, subdir, spec.ResultTreeID, parentSHA)
	if err != nil {
		return nil, err
	}

	authorName := sanitizeGitIdentity(spec.AuthorName, "Gitslice")
	authorEmail := sanitizeGitIdentity(spec.AuthorEmail, "gitslice@"+noreplyDomain)
	commitEnv := []string{
		"GIT_DIR=" + work,
		"GIT_AUTHOR_NAME=" + authorName,
		"GIT_AUTHOR_EMAIL=" + authorEmail,
		"GIT_COMMITTER_NAME=Gitslice",
		"GIT_COMMITTER_EMAIL=gitslice@" + noreplyDomain,
	}
	commitArgs := []string{"commit-tree", treeSHA}
	if parentSHA != "" {
		commitArgs = append(commitArgs, "-p", parentSHA)
	}
	commitArgs = append(commitArgs, "-F", "-")
	commitMsg := formatChangesetMirrorMessage(spec)
	commitOut, err := gitOutputInput(ctx, work, commitEnv, []byte(commitMsg), commitArgs...)
	if err != nil {
		return nil, fmt.Errorf("create changeset mirror commit: %w", err)
	}
	commitSHA := strings.TrimSpace(commitOut)

	if _, err := runRemote("push", "--quiet", "--force", target.URL, "--", commitSHA+":"+spec.Ref); err != nil {
		return nil, fmt.Errorf("push changeset mirror ref %s: %w", spec.Ref, err)
	}
	return &ChangesetMirrorResult{
		GitSHA: commitSHA,
		Ref:    spec.Ref,
		Subdir: subdir,
	}, nil
}

// DeleteChangesetMirrorRef removes a mirrored draft changeset ref from the
// remote. Succeeds cleanly if the ref does not exist on the remote.
func (p *Projector) DeleteChangesetMirrorRef(ctx context.Context, account, sliceSlug string, target MirrorTarget, ref string) error {
	if !validGitSlug(account) || !validGitSlug(sliceSlug) {
		return fmt.Errorf("invalid slice %q/%q", account, sliceSlug)
	}
	if !validMirrorBranchRef(ref) {
		return fmt.Errorf("invalid changeset mirror ref %q", ref)
	}
	work := filepath.Join(p.cacheRoot, ".mirrors", account, sliceSlug+".git")
	return p.deleteChangesetMirrorRefRepo(ctx, work, target, ref)
}

func (p *Projector) deleteChangesetMirrorRefRepo(ctx context.Context, work string, target MirrorTarget, ref string) error {
	unlockWork := p.acquireLock(work)
	defer unlockWork()
	if _, err := os.Stat(filepath.Join(work, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(work), 0o755); err != nil {
			return err
		}
		if err := runGit(ctx, "", nil, "init", "--quiet", "--bare", work); err != nil {
			return err
		}
	}
	env, redact := mirrorRemoteEnv(target)
	remoteEnv := append([]string{"GIT_DIR=" + work}, env...)
	runRemote := func(args ...string) (string, error) {
		out, err := gitOutput(ctx, work, remoteEnv, args...)
		if err != nil {
			return "", errors.New(redact(err.Error()))
		}
		return out, nil
	}

	lsOut, err := runRemote("ls-remote", "--refs", target.URL, ref)
	if err != nil {
		return fmt.Errorf("read mirror remote: %w", err)
	}
	if parseLSRemoteRef(lsOut, ref) == "" {
		return nil
	}
	if _, err := runRemote("push", "--quiet", target.URL, "--", ":"+ref); err != nil {
		if strings.Contains(err.Error(), "remote ref does not exist") {
			return nil
		}
		return fmt.Errorf("delete changeset mirror ref %s: %w", ref, err)
	}
	return nil
}

// resolveMirroredParent maps baseCommitID to the mirrored commit SHA on
// trackingRef (falling back to trackingRef's head if no match is found).
func (p *Projector) resolveMirroredParent(ctx context.Context, work, trackingRef string, projection *Projection, baseCommitID string) (string, error) {
	entries, err := readFirstParentTrailers(ctx, work, trackingRef, maxChangesetMirrorParentWalk)
	if err != nil {
		return "", fmt.Errorf("read mirror history %s: %w", trackingRef, err)
	}
	if len(entries) == 0 {
		return "", nil
	}
	mirrorHead := entries[0].sha
	if baseCommitID == "" {
		return mirrorHead, nil
	}
	mirrorByNative := make(map[string]string, len(entries))
	mirrorSHAs := make(map[string]bool, len(entries))
	for _, entry := range entries {
		mirrorSHAs[entry.sha] = true
		if entry.native != "" {
			if _, seen := mirrorByNative[entry.native]; !seen {
				mirrorByNative[entry.native] = entry.sha
			}
		}
	}
	if sha := mirrorByNative[baseCommitID]; sha != "" {
		return sha, nil
	}

	// Build native -> original Git SHA map from the projected branch so
	// imported commits without a Gitslice-Commit trailer on the remote still
	// resolve accurately.
	projectedGitByNative := map[string]string{}
	if projEntries, perr := readFirstParentTrailers(ctx, work, gitmirror.SourceBranchRef, maxChangesetMirrorParentWalk); perr == nil {
		for _, entry := range projEntries {
			if entry.native != "" && entry.gitCommit != "" {
				if _, seen := projectedGitByNative[entry.native]; !seen {
					projectedGitByNative[entry.native] = entry.gitCommit
				}
			}
		}
	}
	matchNative := func(nativeID string) string {
		if sha := mirrorByNative[nativeID]; sha != "" {
			return sha
		}
		if origGit := projectedGitByNative[nativeID]; origGit != "" && mirrorSHAs[origGit] {
			return origGit
		}
		return ""
	}
	if sha := matchNative(baseCommitID); sha != "" {
		return sha, nil
	}

	// Walk native ancestry to find the newest commit that touched this slice
	// and has already been mirrored.
	if p.repository != nil {
		if ancestry, aerr := p.repository.CommitAncestry(ctx, baseCommitID, maxChangesetMirrorParentWalk); aerr == nil {
			for _, nativeID := range ancestry {
				if sha := matchNative(nativeID); sha != "" {
					return sha, nil
				}
			}
		}
	}
	// If projection recorded a reverse mapping for baseCommitID directly and
	// its projected commit was mirrored verbatim, check that too.
	if projection != nil {
		for gitSHA, nativeID := range projection.history {
			if nativeID == baseCommitID && mirrorSHAs[gitSHA] {
				return gitSHA, nil
			}
		}
	}
	return mirrorHead, nil
}

type mirrorCommitTrailer struct {
	sha       string
	native    string
	gitCommit string
}

func readFirstParentTrailers(ctx context.Context, work, ref string, limit int) ([]mirrorCommitTrailer, error) {
	args := []string{"log", "--first-parent", "--format=%H%x00%B%x1e"}
	if limit > 0 {
		args = append(args, fmt.Sprintf("--max-count=%d", limit))
	}
	args = append(args, ref)
	out, err := gitOutput(ctx, work, []string{"GIT_DIR=" + work}, args...)
	if err != nil {
		return nil, err
	}
	var entries []mirrorCommitTrailer
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		sha, body, ok := strings.Cut(rec, "\x00")
		if !ok || sha == "" {
			continue
		}
		entries = append(entries, mirrorCommitTrailer{
			sha:       sha,
			native:    extractTrailer(body, commitTrailer),
			gitCommit: extractTrailer(body, gitCommitTrailer),
		})
	}
	return entries, nil
}

func extractTrailer(body, key string) string {
	value := ""
	prefix := key + ":"
	for _, line := range strings.Split(body, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			value = strings.TrimSpace(rest)
		}
	}
	return value
}

func parseLSRemoteRef(out, wantRef string) string {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == wantRef {
			return fields[0]
		}
	}
	return ""
}

type materializedFile struct {
	path        string
	mode        string
	contentHash string
	fixedSHA    string // optional pre-existing Git object SHA (e.g. untouched LFS pointer blob)
}

type parentLFSPointer struct {
	contentHash string
	blobSHA     string
}

// inspectParentPreservedEntries reads any 160000 submodule gitlinks and Git LFS
// pointer blobs from parentSHA so draft changeset PR branches pushed back to
// GitHub never clobber untouched submodules or re-upload hydrated LFS binaries.
func inspectParentPreservedEntries(ctx context.Context, work, parentSHA string) ([]gitmirror.Gitlink, map[string]parentLFSPointer) {
	if parentSHA == "" {
		return nil, nil
	}
	raw, err := gitOutput(ctx, work, []string{"GIT_DIR=" + work}, "ls-tree", "-r", "-z", "-l", "--full-tree", parentSHA)
	if err != nil || raw == "" {
		return nil, nil
	}
	var gitlinks []gitmirror.Gitlink
	type smallBlob struct {
		path string
		sha  string
	}
	var smalls []smallBlob
	for _, rec := range strings.Split(raw, "\x00") {
		if rec == "" {
			continue
		}
		meta, gitPath, ok := strings.Cut(rec, "\t")
		if !ok || gitPath == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 4 {
			continue
		}
		mode, typ, sha, sizeStr := fields[0], fields[1], fields[2], fields[3]
		if mode == "160000" && typ == "commit" {
			gitlinks = append(gitlinks, gitmirror.Gitlink{
				Path:      strings.Trim(gitPath, "/"),
				CommitSHA: sha,
			})
			continue
		}
		if typ == "blob" && mode != "120000" && sizeStr != "-" {
			var sz int64
			if _, scanErr := fmt.Sscanf(sizeStr, "%d", &sz); scanErr == nil && sz > 0 && sz <= gitmirror.MaxLFSPointerBytes {
				smalls = append(smalls, smallBlob{path: gitPath, sha: sha})
			}
		}
	}
	if len(smalls) == 0 {
		return gitlinks, nil
	}
	var stdinBuf bytes.Buffer
	for _, sb := range smalls {
		stdinBuf.WriteString(sb.sha)
		stdinBuf.WriteByte('\n')
	}
	batchOut, err := gitOutputInput(ctx, work, []string{"GIT_DIR=" + work}, stdinBuf.Bytes(), "cat-file", "--batch")
	if err != nil {
		return gitlinks, nil
	}
	lfsPointers := map[string]parentLFSPointer{}
	rem := []byte(batchOut)
	for _, sb := range smalls {
		nl := bytes.IndexByte(rem, '\n')
		if nl < 0 {
			break
		}
		header := string(rem[:nl])
		rem = rem[nl+1:]
		fields := strings.Fields(header)
		if len(fields) < 3 || fields[1] != "blob" {
			continue
		}
		var sz int64
		if _, scanErr := fmt.Sscanf(fields[2], "%d", &sz); scanErr != nil || sz < 0 || int64(len(rem)) < sz {
			break
		}
		blobData := rem[:sz]
		rem = rem[sz:]
		if len(rem) > 0 && rem[0] == '\n' {
			rem = rem[1:]
		}
		if ptr, ok := gitmirror.ParseLFSPointer(blobData); ok {
			lfsPointers[sb.path] = parentLFSPointer{
				contentHash: ptr.ContentHash(),
				blobSHA:     sb.sha,
			}
		}
	}
	return gitlinks, lfsPointers
}

// materializeChangesetTree builds a Git tree object inside the bare work
// repository from the Gitslice tree at resultTreeID scoped to prefixes/subdir,
// without any working-tree checkout. When parentSHA is set, untouched LFS
// pointers and submodule gitlinks from parentSHA are preserved verbatim.
func (p *Projector) materializeChangesetTree(ctx context.Context, work string, prefixes []string, subdir, resultTreeID, parentSHA string) (string, error) {
	if p.repository == nil {
		return "", errors.New("repository store is not configured")
	}
	parentGitlinks, parentLFS := inspectParentPreservedEntries(ctx, work, parentSHA)
	isUnderSubmodule := func(gp string) bool {
		for _, gl := range parentGitlinks {
			if gp == gl.Path || strings.HasPrefix(gp, gl.Path+"/") {
				return true
			}
		}
		return false
	}

	files := map[string]materializedFile{}
	subdirPrefix := ""
	if subdir != "" {
		subdirPrefix = "/" + strings.Trim(subdir, "/") + "/"
	}
	for _, prefix := range prefixes {
		entries, err := p.repository.ListTreeAtTree(ctx, resultTreeID, prefix)
		if err != nil {
			return "", fmt.Errorf("list tree %s at %s: %w", resultTreeID, prefix, err)
		}
		for _, entry := range entries {
			if entry.Kind == "directory" || entry.Kind == "dir" || entry.Kind == "tree" {
				continue
			}
			var gitPath string
			if subdirPrefix != "" {
				trimmed, ok := strings.CutPrefix(entry.Path, subdirPrefix)
				if !ok {
					continue
				}
				gitPath = trimmed
			} else {
				gitPath = strings.TrimPrefix(entry.Path, "/")
			}
			if !projectablePath(gitPath) || isUnderSubmodule(gitPath) {
				continue
			}
			mf := materializedFile{
				path:        gitPath,
				mode:        gitFileMode(entry.Mode),
				contentHash: entry.ContentHash,
			}
			if ptr, ok := parentLFS[gitPath]; ok && ptr.contentHash == entry.ContentHash {
				mf.fixedSHA = ptr.blobSHA
			}
			files[gitPath] = mf
		}
	}
	if len(files) == 0 && len(parentGitlinks) == 0 {
		out, err := gitOutputInput(ctx, work, []string{"GIT_DIR=" + work}, nil, "mktree")
		if err != nil {
			return "", fmt.Errorf("write empty git tree: %w", err)
		}
		return strings.TrimSpace(out), nil
	}

	hashSet := map[string]struct{}{}
	for _, f := range files {
		if f.fixedSHA != "" {
			continue
		}
		hashSet[f.contentHash] = struct{}{}
	}
	hashes := make([]string, 0, len(hashSet))
	for h := range hashSet {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)

	var blobSHAs map[string]string
	if len(hashes) > 0 {
		var err error
		blobSHAs, err = p.ensureWorkBlobs(ctx, work, hashes)
		if err != nil {
			return "", err
		}
	}

	pathsSorted := make([]string, 0, len(files))
	for gp := range files {
		pathsSorted = append(pathsSorted, gp)
	}
	sort.Strings(pathsSorted)

	var indexBuf bytes.Buffer
	for _, gp := range pathsSorted {
		f := files[gp]
		sha := f.fixedSHA
		if sha == "" {
			sha = blobSHAs[f.contentHash]
		}
		if sha == "" {
			return "", fmt.Errorf("missing git blob for %s (%s)", gp, f.contentHash)
		}
		fmt.Fprintf(&indexBuf, "%s %s\t%s\x00", f.mode, sha, gp)
	}
	for _, gl := range parentGitlinks {
		fmt.Fprintf(&indexBuf, "160000 %s\t%s\x00", gl.CommitSHA, gl.Path)
	}

	idxDir, err := os.MkdirTemp(work, ".cs-index-*")
	if err != nil {
		return "", fmt.Errorf("create temp index dir: %w", err)
	}
	defer os.RemoveAll(idxDir)
	idxEnv := []string{
		"GIT_DIR=" + work,
		"GIT_INDEX_FILE=" + filepath.Join(idxDir, "index"),
	}
	if _, err := gitOutputInput(ctx, work, idxEnv, indexBuf.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return "", fmt.Errorf("update git index: %w", err)
	}
	treeOut, err := gitOutput(ctx, work, idxEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write git tree: %w", err)
	}
	return strings.TrimSpace(treeOut), nil
}

// ensureWorkBlobs guarantees that every contentHash in hashes exists as a Git
// blob readable from work (reusing blobs already present in work/alternates and
// writing missing ones via git hash-object -w --stdin).
func (p *Projector) ensureWorkBlobs(ctx context.Context, work string, hashes []string) (map[string]string, error) {
	blobSHAs := make(map[string]string, len(hashes))
	var missing []string

	if p.blobs != nil {
		known, err := p.blobs.GitBlobIDs(ctx, hashes)
		if err == nil && len(known) > 0 {
			candidates := make([]string, 0, len(known))
			for _, sha := range known {
				if sha != "" {
					candidates = append(candidates, sha)
				}
			}
			present, _ := batchObjectTypes(ctx, work, candidates)
			for _, h := range hashes {
				if sha := known[h]; sha != "" && present[sha] == "blob" {
					blobSHAs[h] = sha
				}
			}
		}
	}
	for _, h := range hashes {
		if blobSHAs[h] == "" {
			missing = append(missing, h)
		}
	}
	if len(missing) == 0 {
		return blobSHAs, nil
	}

	type fetchedBlob struct {
		hash string
		data []byte
		err  error
	}
	ctxFetch, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan string)
	results := make(chan fetchedBlob, min(len(missing), projectionBlobConcurrency))
	workers := min(len(missing), projectionBlobConcurrency)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for h := range jobs {
				var data []byte
				var err error
				if h != "" {
					data, err = p.readBlob(ctxFetch, h)
				}
				select {
				case results <- fetchedBlob{hash: h, data: data, err: err}:
				case <-ctxFetch.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, h := range missing {
			select {
			case jobs <- h:
			case <-ctxFetch.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	workEnv := []string{"GIT_DIR=" + work}
	for res := range results {
		if res.err != nil {
			cancel()
			return nil, res.err
		}
		out, err := gitOutputInput(ctx, work, workEnv, res.data, "hash-object", "-w", "--stdin")
		if err != nil {
			cancel()
			return nil, fmt.Errorf("hash blob %s: %w", res.hash, err)
		}
		blobSHAs[res.hash] = strings.TrimSpace(out)
	}
	return blobSHAs, nil
}

func formatChangesetMirrorMessage(spec ChangesetMirrorSpec) string {
	title := strings.TrimSpace(strings.ReplaceAll(spec.Title, "\r\n", "\n"))
	if title == "" {
		shortID := storage.ShortChangesetID(spec.ChangesetID)
		if shortID == "" {
			shortID = spec.ChangesetID
		}
		title = "Gitslice changeset " + shortID
	}
	var b strings.Builder
	b.WriteString(title)
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "Gitslice-Changeset: %s\n", spec.ChangesetID)
	fmt.Fprintf(&b, "Gitslice-Patchset: %d\n", spec.PatchsetNumber)
	fmt.Fprintf(&b, "Gitslice-Patchset-Id: %s\n", spec.PatchsetID)
	if spec.BaseCommitID != "" {
		fmt.Fprintf(&b, "Gitslice-Base-Commit: %s\n", spec.BaseCommitID)
	}
	for _, co := range spec.CoAuthors {
		co = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(co, "\r", ""), "\n", ""))
		if co != "" {
			fmt.Fprintf(&b, "Co-authored-by: %s\n", co)
		}
	}
	return b.String()
}

func sanitizeGitIdentity(raw, fallback string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.ContainsAny(clean, "<>\n\r\x00") {
		return fallback
	}
	return clean
}

func validMirrorBranchRef(ref string) bool {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" || len(branch) > 255 {
		return false
	}
	if strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") ||
		strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, ".") ||
		strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "//") ||
		strings.Contains(branch, "/.") || strings.Contains(branch, "@{") ||
		strings.ContainsAny(branch, "~^:?*[\\") {
		return false
	}
	for _, r := range branch {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

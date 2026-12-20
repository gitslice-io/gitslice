package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type stubLocalImportServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedBlobServiceServer
	corev1.UnimplementedSliceServiceServer

	mu         sync.Mutex
	blobs      map[string]string // contentHash -> blobID
	completed  []*corev1.ImportedGitCommit
	batches    []*corev1.ImportGitCommitBatchRequest
	uploadCall int
	completedF bool
}

func (s *stubLocalImportServer) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	return &corev1.Slice{
		Id:  "slice_home",
		Ref: req.GetRef(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/" + req.GetRef().GetAccount()},
		},
	}, nil
}

func (s *stubLocalImportServer) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.BlobRecord, 0, len(req.GetContentHashes()))
	for _, h := range req.GetContentHashes() {
		if id, ok := s.blobs[h]; ok {
			out = append(out, &corev1.BlobRecord{Id: id, ContentHash: h, State: "available"})
		} else {
			out = append(out, &corev1.BlobRecord{ContentHash: h, State: "missing"})
		}
	}
	return &corev1.GetBlobStatusResponse{Blobs: out}, nil
}

func (s *stubLocalImportServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploadCall++
	out := make([]*corev1.UploadBlobResponse, 0, len(req.GetBlobs()))
	for _, b := range req.GetBlobs() {
		hash := objectid.RawContentHash(b.GetData())
		id := objectid.BlobID(b.GetData())
		s.blobs[hash] = id
		out = append(out, &corev1.UploadBlobResponse{BlobId: id, ContentHash: hash, Size: int64(len(b.GetData()))})
	}
	return &corev1.UploadBlobsResponse{Blobs: out}, nil
}

func (s *stubLocalImportServer) BeginGitImport(_ context.Context, req *corev1.BeginGitImportRequest) (*corev1.BeginGitImportResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &corev1.BeginGitImportResponse{
		ImportId:         "gimp_test",
		TargetRef:        req.GetTargetRef(),
		MountPath:        req.GetMountPath(),
		CompletedCommits: append([]*corev1.ImportedGitCommit(nil), s.completed...),
	}
	if len(s.completed) > 0 {
		res.FinalCommitId = s.completed[len(s.completed)-1].NativeCommitId
	}
	return res, nil
}

func (s *stubLocalImportServer) ImportGitCommitBatch(_ context.Context, req *corev1.ImportGitCommitBatchRequest) (*corev1.ImportGitCommitBatchResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches = append(s.batches, req)
	res := &corev1.ImportGitCommitBatchResponse{}
	for _, c := range req.GetCommits() {
		nativeID := fmt.Sprintf("sha256:native_%d", c.GetPosition())
		entry := &corev1.ImportedGitCommit{
			GitCommitId:    c.GetGitCommitId(),
			NativeCommitId: nativeID,
			Message:        c.GetMessage(),
		}
		s.completed = append(s.completed, entry)
		res.Commits = append(res.Commits, entry)
		res.FinalCommitId = nativeID
	}
	return res, nil
}

func (s *stubLocalImportServer) CompleteGitImport(_ context.Context, req *corev1.CompleteGitImportRequest) (*corev1.CompleteGitImportResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completedF = true
	return &corev1.CompleteGitImportResponse{FinalCommitId: req.GetFinalCommitId()}, nil
}

func TestLocalGitImportDeepBatchedAndResume(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.name", "Local Author")
	runGit("config", "user.email", "local@example.invalid")

	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "one\n")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "commit 1")

	write("b.txt", "two\n")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "commit 2")

	runGit("mv", "b.txt", "c.txt")
	runGit("commit", "-q", "-m", "commit 3 move")

	write("a.txt", "one-updated\n")
	if err := os.Remove(filepath.Join(repo, "c.txt")); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "commit 4 update and delete")

	stub := &stubLocalImportServer{blobs: map[string]string{}}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(srv, stub)
	corev1.RegisterBlobServiceServer(srv, stub)
	corev1.RegisterSliceServiceServer(srv, stub)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_test"})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	runner := Runner{Stdout: &stdout, Stderr: &stderr, Dir: home, Home: home}
	if err := runner.Run(context.Background(), []string{
		"import", repo,
		"--local", "--deep", "--batch-size", "2",
		"--mount", "/acme/imported",
		"--json",
	}); err != nil {
		t.Fatalf("gs import --local failed: %v\nstderr:\n%s", err, stderr.String())
	}

	var res corev1.ImportGitRepositoryResponse
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode json output: %v\n%s", err, stdout.String())
	}
	if len(res.Commits) != 4 || res.FinalCommitId != "sha256:native_4" {
		t.Fatalf("unexpected import response: %+v", &res)
	}
	if len(stub.batches) != 2 {
		t.Fatalf("got %d batch RPCs, want 2 (4 commits with batch-size 2)", len(stub.batches))
	}
	if !stub.completedF {
		t.Fatal("expected CompleteGitImport to be called")
	}
	if len(stub.blobs) != 3 {
		t.Fatalf("uploaded %d unique blobs, want 3 (commit 3 moved b.txt->c.txt with identical blob)", len(stub.blobs))
	}

	// Re-running with --resume skips all 4 commits without uploading or publishing again.
	prevBatches := len(stub.batches)
	prevUploads := stub.uploadCall
	stdout.Reset()
	stderr.Reset()
	if err := runner.Run(context.Background(), []string{
		"import", repo,
		"--local", "--deep", "--batch-size", "2",
		"--mount", "/acme/imported",
		"--json",
	}); err != nil {
		t.Fatalf("resumed gs import --local failed: %v", err)
	}
	if len(stub.batches) != prevBatches || stub.uploadCall != prevUploads {
		t.Fatalf("resumed run sent extra work: batches %d->%d, uploads %d->%d", prevBatches, len(stub.batches), prevUploads, stub.uploadCall)
	}
}

type stubImportSyncServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedBlobServiceServer
	corev1.UnimplementedSliceServiceServer

	mu                    sync.Mutex
	blobs                 map[string]string
	completed             []*corev1.ImportedGitCommit
	batches               []*corev1.ImportGitCommitBatchRequest
	beginCalls            int
	statusCalls           int
	statusUnimplemented   bool
	statusByMount         map[string]*corev1.GetGitImportStatusResponse
	forceEmptyBegin       bool
	hasExistingFilesBegin bool
	existingSourceBegin   string
	lastGitSHABegin       string
	mirrorReqs            []*corev1.SetSliceGitMirrorRequest
}

func (s *stubImportSyncServer) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	ref := req.GetRef()
	inc := []string{"/" + ref.GetAccount() + "/" + ref.GetSlice()}
	if ref.GetSlice() == "home" {
		inc = []string{"/" + ref.GetAccount()}
	}
	return &corev1.Slice{
		Id:             "slice_" + ref.GetAccount() + "_" + ref.GetSlice(),
		Ref:            ref,
		DefinitionHash: "hash_" + ref.GetSlice(),
		Definition: &corev1.SliceDefinition{
			Version:       1,
			Visibility:    "private",
			IncludedPaths: inc,
		},
	}, nil
}

func (s *stubImportSyncServer) SetSliceGitMirror(_ context.Context, req *corev1.SetSliceGitMirrorRequest) (*corev1.SliceGitMirror, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mirrorReqs = append(s.mirrorReqs, req)
	branch := req.GetBranch()
	if branch == "" {
		branch = "main"
	}
	return &corev1.SliceGitMirror{
		Slice:   req.GetSlice(),
		Url:     req.GetUrl(),
		Branch:  branch,
		Mode:    req.GetMode(),
		Pending: true,
	}, nil
}

func (s *stubImportSyncServer) GetGitImportStatus(_ context.Context, req *corev1.GetGitImportStatusRequest) (*corev1.GetGitImportStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusCalls++
	if s.statusUnimplemented {
		return nil, grpcstatus.Error(codes.Unimplemented, "not implemented")
	}
	mp := req.GetMountPath()
	if mp == "" && req.GetSlice() != nil {
		mp = "/" + req.GetSlice().GetAccount() + "/" + req.GetSlice().GetSlice()
	}
	if st, ok := s.statusByMount[mp]; ok {
		return st, nil
	}
	return &corev1.GetGitImportStatusResponse{Found: false, MountPath: mp}, nil
}

func (s *stubImportSyncServer) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.BlobRecord, 0, len(req.GetContentHashes()))
	for _, h := range req.GetContentHashes() {
		if id, ok := s.blobs[h]; ok {
			out = append(out, &corev1.BlobRecord{Id: id, ContentHash: h, State: "available"})
		} else {
			out = append(out, &corev1.BlobRecord{ContentHash: h, State: "missing"})
		}
	}
	return &corev1.GetBlobStatusResponse{Blobs: out}, nil
}

func (s *stubImportSyncServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.UploadBlobResponse, 0, len(req.GetBlobs()))
	for _, b := range req.GetBlobs() {
		hash := objectid.RawContentHash(b.GetData())
		id := objectid.BlobID(b.GetData())
		s.blobs[hash] = id
		out = append(out, &corev1.UploadBlobResponse{BlobId: id, ContentHash: hash, Size: int64(len(b.GetData()))})
	}
	return &corev1.UploadBlobsResponse{Blobs: out}, nil
}

func (s *stubImportSyncServer) BeginGitImport(_ context.Context, req *corev1.BeginGitImportRequest) (*corev1.BeginGitImportResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beginCalls++
	var completed []*corev1.ImportedGitCommit
	if req.GetResume() && !s.forceEmptyBegin {
		completed = append([]*corev1.ImportedGitCommit(nil), s.completed...)
	}
	res := &corev1.BeginGitImportResponse{
		ImportId:               "gimp_sync",
		TargetRef:              req.GetTargetRef(),
		MountPath:              req.GetMountPath(),
		CompletedCommits:       completed,
		HasExistingFiles:       s.hasExistingFilesBegin,
		ExistingSource:         s.existingSourceBegin,
		LastGitCommitId:        s.lastGitSHABegin,
		ExistingAuthoringSlice: req.GetAuthoringSlice(),
		ExistingMode:           req.GetMode(),
	}
	if len(completed) > 0 {
		res.FinalCommitId = completed[len(completed)-1].NativeCommitId
	}
	return res, nil
}

func (s *stubImportSyncServer) ImportGitCommitBatch(_ context.Context, req *corev1.ImportGitCommitBatchRequest) (*corev1.ImportGitCommitBatchResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches = append(s.batches, req)
	res := &corev1.ImportGitCommitBatchResponse{}
	for _, c := range req.GetCommits() {
		nativeID := fmt.Sprintf("sha256:native_%d", c.GetPosition())
		entry := &corev1.ImportedGitCommit{
			GitCommitId:    c.GetGitCommitId(),
			NativeCommitId: nativeID,
			Message:        c.GetMessage(),
		}
		s.completed = append(s.completed, entry)
		res.Commits = append(res.Commits, entry)
		res.FinalCommitId = nativeID
	}
	if st, ok := s.statusByMount[req.GetMountPath()]; ok && len(s.completed) > 0 {
		last := s.completed[len(s.completed)-1]
		st.ImportedCount = int64(len(s.completed))
		st.TotalCommits = int64(len(s.completed))
		st.LastGitCommitId = last.GitCommitId
		st.FinalNativeCommitId = last.NativeCommitId
	}
	return res, nil
}

func (s *stubImportSyncServer) CompleteGitImport(_ context.Context, req *corev1.CompleteGitImportRequest) (*corev1.CompleteGitImportResponse, error) {
	return &corev1.CompleteGitImportResponse{FinalCommitId: req.GetFinalCommitId()}, nil
}

func startStubImportSyncEnv(t *testing.T, stub *stubImportSyncServer) (Runner, string, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(srv, stub)
	corev1.RegisterBlobServiceServer(srv, stub)
	corev1.RegisterSliceServiceServer(srv, stub)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_test"})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	return Runner{Stdout: stdout, Stderr: stderr, Dir: home, Home: home}, home, stdout, stderr
}

func makeSyncTestRepo(t *testing.T) (string, func(file, content, msg string) string) {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.name", "Sync Author")
	runGit("config", "user.email", "sync@example.invalid")
	commit := func(file, content, msg string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "-A")
		runGit("commit", "-q", "-m", msg)
		return runGit("rev-parse", "HEAD")
	}
	return repo, commit
}

func TestImportSyncDryRunFastPrecheckCacheAndGuard(t *testing.T) {
	repo, commit := makeSyncTestRepo(t)
	_ = commit("a.txt", "one\n", "commit 1")
	sha2 := commit("b.txt", "two\n", "commit 2")
	fileURL := "file://" + repo

	stub := &stubImportSyncServer{
		blobs:         map[string]string{},
		statusByMount: map[string]*corev1.GetGitImportStatusResponse{},
	}
	runner, home, stdout, stderr := startStubImportSyncEnv(t, stub)
	cacheDir := filepath.Join(home, ".cache", "gitslice", "imports")

	// 1. Initial gs import --local --deep populates the bare repo cache.
	if err := runner.Run(context.Background(), []string{
		"import", fileURL, "--local", "--deep", "--mount", "//okou-ai/okou",
	}); err != nil {
		t.Fatalf("initial import failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "imported 2 new commit(s)") {
		t.Fatalf("unexpected initial summary:\n%s", stdout.String())
	}
	cacheEntries, err := os.ReadDir(cacheDir)
	if err != nil || len(cacheEntries) != 1 || !strings.HasSuffix(cacheEntries[0].Name(), ".git") {
		t.Fatalf("expected 1 cached bare repo in %s, got %v (err=%v)", cacheDir, cacheEntries, err)
	}

	// Record server status as completed at sha2.
	stub.statusByMount["/okou-ai/okou"] = &corev1.GetGitImportStatusResponse{
		Found:               true,
		ImportId:            "gimp_sync",
		Source:              fileURL,
		MountPath:           "/okou-ai/okou",
		AuthoringSlice:      &corev1.SliceRef{Account: "okou-ai", Slice: "home"},
		Mode:                "deep",
		Status:              "completed",
		ImportedCount:       2,
		TotalCommits:        2,
		LastGitCommitId:     sha2,
		FinalNativeCommitId: "sha256:native_2",
		HasExistingFiles:    true,
	}

	// 2. Fast pre-check: gs import sync with all 4 target formats exits immediately with ZERO clone / ZERO BeginGitImport.
	emptyCache := t.TempDir()
	for _, target := range []string{"okou-ai/okou", "okou-ai:okou", "/okou-ai/okou", "//okou-ai/okou"} {
		prevBegin := stub.beginCalls
		stdout.Reset()
		stderr.Reset()
		if err := runner.Run(context.Background(), []string{
			"import", "sync", target, "--cache-dir", emptyCache,
		}); err != nil {
			t.Fatalf("import sync %s (up-to-date) failed: %v\nstderr:\n%s", target, err, stderr.String())
		}
		if stub.beginCalls != prevBegin {
			t.Fatalf("import sync %s called BeginGitImport despite matching remote HEAD", target)
		}
		if !strings.Contains(stdout.String(), "already up to date at "+clibase.ShortID(sha2)+" (2 commit(s))") {
			t.Fatalf("unexpected up-to-date summary for %s:\n%s", target, stdout.String())
		}
		if entries, _ := os.ReadDir(emptyCache); len(entries) != 0 {
			t.Fatalf("fast pre-check cloned into %s when already up to date", emptyCache)
		}
	}

	// 3. No prior import returns a clear user error with gs import hint.
	stdout.Reset()
	stderr.Reset()
	err = runner.Run(context.Background(), []string{"import", "sync", "acme/missing"})
	if !clibase.IsUserErrorCode(err, "no_prior_import") || !strings.Contains(err.Error(), "gs import <git-url> --mount //acme/missing") {
		t.Fatalf("expected no_prior_import with hint, got %v", err)
	}

	// 4. Push 2 more commits -> verify --dry-run (text & JSON) publishes NOTHING and counts accurately.
	_ = commit("c.txt", "three\n", "commit 3")
	sha4 := commit("d.txt", "four\n", "commit 4")

	prevBegin := stub.beginCalls
	prevBatches := len(stub.batches)
	stdout.Reset()
	stderr.Reset()
	if err := runner.Run(context.Background(), []string{"import", "sync", "okou-ai/okou", "--dry-run"}); err != nil {
		t.Fatalf("import sync --dry-run failed: %v\nstderr:\n%s", err, stderr.String())
	}
	wantDry := fmt.Sprintf("would import 2 new commit(s) (%s..%s), 2 already imported", clibase.ShortID(sha2), clibase.ShortID(sha4))
	if !strings.Contains(stdout.String(), wantDry) {
		t.Fatalf("dry-run output missing %q:\n%s", wantDry, stdout.String())
	}
	if stub.beginCalls != prevBegin || len(stub.batches) != prevBatches {
		t.Fatalf("dry-run mutated server: begin %d->%d, batches %d->%d", prevBegin, stub.beginCalls, prevBatches, len(stub.batches))
	}

	// JSON dry-run output.
	stdout.Reset()
	stderr.Reset()
	if err := runner.Run(context.Background(), []string{"import", "sync", "okou-ai/okou", "--dry-run", "--json"}); err != nil {
		t.Fatalf("import sync --dry-run --json failed: %v", err)
	}
	var dryJSON map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &dryJSON); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, stdout.String())
	}
	if dryJSON["dry_run"] != true || dryJSON["new_commits"] != float64(2) || dryJSON["already_imported"] != float64(2) {
		t.Fatalf("unexpected dry-run JSON: %+v", dryJSON)
	}

	// 5. Real incremental sync via cached bare repo imports ONLY the 2 new commits.
	stdout.Reset()
	stderr.Reset()
	if err := runner.Run(context.Background(), []string{"import", "sync", "okou-ai/okou"}); err != nil {
		t.Fatalf("import sync incremental failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "imported 2 new commit(s) from "+fileURL+" (2 already imported, 4 total)") {
		t.Fatalf("unexpected incremental summary:\n%s", stdout.String())
	}

	// 6. Guard refuses fresh re-import when --resume=false without --force.
	stdout.Reset()
	stderr.Reset()
	err = runner.Run(context.Background(), []string{
		"import", fileURL, "--local", "--deep", "--mount", "//okou-ai/okou", "--resume=false",
	})
	if !clibase.IsUserErrorCode(err, "existing_import_conflict") || !strings.Contains(err.Error(), "gs import sync okou-ai/okou") {
		t.Fatalf("expected existing_import_conflict guard error, got %v", err)
	}

	// 7. Guard refuses post-BeginGitImport when completed==0 on occupied mount without --force.
	stub.forceEmptyBegin = true
	stub.hasExistingFilesBegin = true
	stub.existingSourceBegin = fileURL
	stub.lastGitSHABegin = sha4
	_ = commit("e.txt", "five\n", "commit 5")
	prevBatches = len(stub.batches)
	stdout.Reset()
	stderr.Reset()
	err = runner.Run(context.Background(), []string{
		"import", fileURL, "--local", "--deep", "--mount", "//okou-ai/okou",
	})
	if !clibase.IsUserErrorCode(err, "existing_import_conflict") {
		t.Fatalf("expected post-begin existing_import_conflict when completed==0, got %v", err)
	}
	if len(stub.batches) != prevBatches {
		t.Fatalf("guard allowed batch publish after completed==0 refusal")
	}

	// 8. --force overrides the guard and completes cleanly.
	stdout.Reset()
	stderr.Reset()
	if err := runner.Run(context.Background(), []string{
		"import", fileURL, "--local", "--deep", "--mount", "//okou-ai/okou", "--force",
	}); err != nil {
		t.Fatalf("forced import failed: %v\nstderr:\n%s", err, stderr.String())
	}
}

func TestSliceInfoSurfacesGitImportProvenanceAndUnimplementedFallback(t *testing.T) {
	stub := &stubImportSyncServer{
		blobs: map[string]string{},
		statusByMount: map[string]*corev1.GetGitImportStatusResponse{
			"/okou-ai/okou": {
				Found:               true,
				ImportId:            "gimp_okou",
				Source:              "https://github.com/okou-ai/okou",
				MountPath:           "/okou-ai/okou",
				AuthoringSlice:      &corev1.SliceRef{Account: "okou-ai", Slice: "home"},
				Mode:                "deep",
				Status:              "completed",
				ImportedCount:       33369,
				TotalCommits:        33369,
				LastGitCommitId:     "1234567890abcdef1234567890abcdef12345678",
				FinalNativeCommitId: "sha256:native33369",
			},
		},
	}
	runner, _, stdout, stderr := startStubImportSyncEnv(t, stub)

	// Text output includes structured git_import provenance.
	if err := runner.Run(context.Background(), []string{"slice", "info", "okou-ai/okou"}); err != nil {
		t.Fatalf("slice info text failed: %v\nstderr:\n%s", err, stderr.String())
	}
	wantLine := "git_import: https://github.com/okou-ai/okou @ 1234567890ab (deep, 33369 commits)"
	if !strings.Contains(stdout.String(), wantLine) {
		t.Fatalf("slice info missing %q:\n%s", wantLine, stdout.String())
	}

	// JSON output includes git_import object.
	stdout.Reset()
	stderr.Reset()
	if err := runner.Run(context.Background(), []string{"slice", "info", "okou-ai/okou", "--json"}); err != nil {
		t.Fatalf("slice info json failed: %v\nstderr:\n%s", err, stderr.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("decode slice info json: %v\n%s", err, stdout.String())
	}
	gi, ok := decoded["git_import"].(map[string]any)
	if !ok || gi["source"] != "https://github.com/okou-ai/okou" || gi["imported_count"] != float64(33369) {
		t.Fatalf("unexpected git_import JSON: %+v", decoded["git_import"])
	}

	// Unimplemented GetGitImportStatus degrades gracefully without failing slice info.
	stub.statusUnimplemented = true
	stdout.Reset()
	stderr.Reset()
	if err := runner.Run(context.Background(), []string{"slice", "info", "okou-ai/okou"}); err != nil {
		t.Fatalf("slice info should not fail when GetGitImportStatus is Unimplemented: %v\nstderr:\n%s", err, stderr.String())
	}
	if strings.Contains(stdout.String(), "git_import:") {
		t.Fatalf("unexpected git_import line on Unimplemented fallback:\n%s", stdout.String())
	}
}

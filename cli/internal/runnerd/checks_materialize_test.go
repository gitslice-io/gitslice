package runnerd

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMaterializeCheckTreeFetchesNestedPrefix(t *testing.T) {
	repo := CheckTreeRepoClient{
		Account: "acme",
		Inner: newFakeCheckRepo(map[string][]*corev1.TreeEntry{
			"/acme": {
				checkDirEntry("/acme/backend"),
			},
			"/acme/backend": {
				checkDirEntry("/acme/backend/shared"),
			},
			"/acme/backend/shared": {
				checkFileEntry("/acme/backend/shared/config.sh", 0o100755),
			},
		}, map[string][]byte{
			"/acme/backend/shared/config.sh": []byte("echo from tree\n"),
		}),
	}

	dest := t.TempDir()
	d := newTestCheckDaemon(t)
	if err := d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"backend", "backend/shared"}, dest); err != nil {
		t.Fatalf("materializeCheckTree() error = %v", err)
	}

	target := filepath.Join(dest, "backend", "shared", "config.sh")
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "echo from tree\n" {
		t.Fatalf("materialized content = %q", data)
	}
	assertFileMode(t, target, 0o755)
}

func TestMaterializeCheckTreeFetchesNestedFilesConcurrently(t *testing.T) {
	repo := newFakeCheckRepo(map[string][]*corev1.TreeEntry{
		"/": {
			checkDirEntry("/app"),
			checkFileEntry("/README.md", 0o100644),
		},
		"/app": {
			checkDirEntry("/app/lib"),
			checkFileEntry("/app/main.sh", 0o100755),
		},
		"/app/lib": {
			checkFileEntry("/app/lib/a.txt", 0o100644),
			checkFileEntry("/app/lib/b.txt", 0o100644),
		},
	}, map[string][]byte{
		"/README.md":     []byte("readme\n"),
		"/app/main.sh":   []byte("#!/bin/sh\n"),
		"/app/lib/a.txt": []byte("alpha\n"),
		"/app/lib/b.txt": []byte("bravo\n"),
	})
	repo.readStarted = make(chan struct{}, 4)
	repo.readRelease = make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(repo.readRelease)
		}
	}()

	dest := t.TempDir()
	d := newTestCheckDaemon(t)
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"app", "README.md"}, dest)
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-repo.readStarted:
		case err := <-errCh:
			t.Fatalf("materializeCheckTree() returned before concurrent reads: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for concurrent ReadFile calls")
		}
	}
	close(repo.readRelease)
	released = true
	if err := <-errCh; err != nil {
		t.Fatalf("materializeCheckTree() error = %v", err)
	}
	if got := repo.maxConcurrentReads(); got < 2 {
		t.Fatalf("max concurrent ReadFile calls = %d, want at least 2", got)
	}

	assertFileContent(t, filepath.Join(dest, "README.md"), "readme\n")
	assertFileContent(t, filepath.Join(dest, "app", "main.sh"), "#!/bin/sh\n")
	assertFileContent(t, filepath.Join(dest, "app", "lib", "a.txt"), "alpha\n")
	assertFileContent(t, filepath.Join(dest, "app", "lib", "b.txt"), "bravo\n")
	assertFileMode(t, filepath.Join(dest, "app", "main.sh"), 0o755)
	assertFileMode(t, filepath.Join(dest, "app", "lib", "a.txt"), 0o644)
}

func TestMaterializeCheckTreeWalksDirectoriesConcurrently(t *testing.T) {
	const branchCount = 18

	dirs := map[string][]*corev1.TreeEntry{"/": {}}
	files := map[string][]byte{}
	blockedListPaths := map[string]struct{}{}
	expectedDirs := map[string]struct{}{"/": {}}
	expectedFiles := map[string]string{}

	addFile := func(p, content string) {
		files[p] = []byte(content)
		expectedFiles[p] = content
	}
	for i := 0; i < branchCount; i++ {
		module := fmt.Sprintf("/module-%02d", i)
		src := module + "/src"
		pkg := src + "/pkg"
		dirs["/"] = append(dirs["/"], checkDirEntry(module))
		dirs[module] = []*corev1.TreeEntry{
			checkDirEntry(src),
			checkFileEntry(module+"/README.md", 0o100644),
		}
		dirs[src] = []*corev1.TreeEntry{
			checkDirEntry(pkg),
			checkFileEntry(src+"/main.go", 0o100644),
		}
		dirs[pkg] = []*corev1.TreeEntry{
			checkFileEntry(pkg+"/leaf.txt", 0o100644),
		}
		blockedListPaths[module] = struct{}{}
		expectedDirs[module] = struct{}{}
		expectedDirs[src] = struct{}{}
		expectedDirs[pkg] = struct{}{}
		addFile(module+"/README.md", fmt.Sprintf("module %02d\n", i))
		addFile(src+"/main.go", fmt.Sprintf("package module%02d\n", i))
		addFile(pkg+"/leaf.txt", fmt.Sprintf("leaf %02d\n", i))
	}

	repo := newFakeCheckRepo(dirs, files)
	repo.listStarted = make(chan string, branchCount+1)
	repo.listRelease = make(chan struct{})
	repo.listBlockedPaths = blockedListPaths
	released := false
	defer func() {
		if !released {
			close(repo.listRelease)
		}
	}()

	dest := t.TempDir()
	d := newTestCheckDaemon(t)
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"/"}, dest)
	}()

	startedBlockedPaths := map[string]struct{}{}
	for len(startedBlockedPaths) < 2 {
		select {
		case p := <-repo.listStarted:
			if _, ok := blockedListPaths[p]; ok {
				startedBlockedPaths[p] = struct{}{}
			}
		case err := <-errCh:
			t.Fatalf("materializeCheckTree() returned before concurrent directory listings: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for concurrent ListDirectory calls")
		}
	}

	close(repo.listRelease)
	released = true
	if err := <-errCh; err != nil {
		t.Fatalf("materializeCheckTree() error = %v", err)
	}
	if got := repo.maxConcurrentLists(); got < 2 {
		t.Fatalf("max concurrent ListDirectory calls = %d, want at least 2", got)
	}

	for dir := range expectedDirs {
		target, err := CheckTreeLocalPath(dest, dir)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", target)
		}
	}
	for filePath, want := range expectedFiles {
		target, err := CheckTreeLocalPath(dest, filePath)
		if err != nil {
			t.Fatal(err)
		}
		assertFileContent(t, target, want)
	}
	if got := repo.readCallCount(); got != len(expectedFiles) {
		t.Fatalf("ReadFile calls = %d, want %d", got, len(expectedFiles))
	}
	listCalls := repo.listCallCounts()
	if got := len(listCalls); got != len(dirs) {
		t.Fatalf("listed directories = %d, want %d: %#v", got, len(dirs), listCalls)
	}
	for dir := range dirs {
		if got := listCalls[dir]; got != 1 {
			t.Fatalf("ListDirectory calls for %s = %d, want 1", dir, got)
		}
	}
}

func TestMaterializeCheckTreeReusesObjectCacheAcrossRuns(t *testing.T) {
	readme := []byte("readme\n")
	main := []byte("#!/bin/sh\necho app\n")
	readmeEntry := checkFileEntry("/README.md", 0o100644)
	readmeEntry.ContentHash = objectid.RawContentHash(readme)
	mainEntry := checkFileEntry("/app/main.sh", 0o100755)
	mainEntry.ContentHash = objectid.RawContentHash(main)
	repo := newFakeCheckRepo(map[string][]*corev1.TreeEntry{
		"/":    {checkDirEntry("/app"), readmeEntry},
		"/app": {mainEntry},
	}, map[string][]byte{
		"/README.md":   readme,
		"/app/main.sh": main,
	})
	d := newTestCheckDaemon(t)

	firstDest := t.TempDir()
	if err := d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"/"}, firstDest); err != nil {
		t.Fatalf("first materializeCheckTree() error = %v", err)
	}
	firstReads := repo.readCallCount()
	if firstReads != 2 {
		t.Fatalf("first ReadFile calls = %d, want 2", firstReads)
	}

	secondDest := t.TempDir()
	if err := d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"/"}, secondDest); err != nil {
		t.Fatalf("second materializeCheckTree() error = %v", err)
	}
	secondReads := repo.readCallCount() - firstReads
	if secondReads != 0 {
		t.Fatalf("second ReadFile calls = %d, want 0 cache hits", secondReads)
	}
	assertFileContent(t, filepath.Join(secondDest, "README.md"), string(readme))
	assertFileContent(t, filepath.Join(secondDest, "app", "main.sh"), string(main))
	assertFileMode(t, filepath.Join(secondDest, "app", "main.sh"), 0o755)
}

func TestCheckRunSpecMaterializedHostExecution(t *testing.T) {
	repo := CheckTreeRepoClient{
		Account: "acme",
		Inner: newFakeCheckRepo(map[string][]*corev1.TreeEntry{
			"/acme":         {checkDirEntry("/acme/backend")},
			"/acme/backend": {checkFileEntry("/acme/backend/message.txt", 0o100644)},
		}, map[string][]byte{
			"/acme/backend/message.txt": []byte("hello from result tree\n"),
		}),
	}
	spec := &corev1.WorkflowRunAssignment{
		RunId:            "run-1",
		WorkflowId:       "backend/cat",
		Command:          "cat backend/message.txt",
		MaterializePaths: []string{"backend/message.txt"},
	}

	dest := t.TempDir()
	d := newTestCheckDaemon(t)
	if err := d.materializeCheckTree(context.Background(), repo, "tree-1", spec.GetMaterializePaths(), dest); err != nil {
		t.Fatalf("materializeCheckTree() error = %v", err)
	}
	result, err := checkexec.Run(context.Background(), dest, CheckSpecFromProto(spec))
	if err != nil {
		t.Fatalf("checkexec.Run() error = %v", err)
	}
	if result.Status != "passed" || result.ExitCode != 0 {
		t.Fatalf("result = %#v, want passed exit 0", result)
	}
	if !strings.Contains(result.Log, "hello from result tree") {
		t.Fatalf("result log = %q, want materialized file content", result.Log)
	}
}

func TestCheckRunSpecMapsSetup(t *testing.T) {
	spec := CheckSpecFromProto(&corev1.WorkflowRunAssignment{
		Setup:  []string{"true"},
		Cache:  []string{"/go/pkg/mod"},
		Memory: "8g",
		Cpus:   "4",
	})
	if got := spec.Setup; len(got) != 1 || got[0] != "true" {
		t.Fatalf("Setup = %#v, want [true]", got)
	}
	if got := spec.Cache; len(got) != 1 || got[0] != "/go/pkg/mod" {
		t.Fatalf("Cache = %#v, want [/go/pkg/mod]", got)
	}
	if spec.Memory != "8g" {
		t.Fatalf("Memory = %q, want 8g", spec.Memory)
	}
	if spec.CPUs != "4" {
		t.Fatalf("CPUs = %q, want 4", spec.CPUs)
	}
}

func TestMaterializeCheckTreeInOneCheckout(t *testing.T) {
	script := []byte("echo streamed\n")
	big := []byte("not sent inline\n")
	file := func(p string, data []byte) *corev1.TreeEntry {
		e := checkFileEntry(p, 0o100755)
		e.ContentHash = objectid.RawContentHash(data)
		e.Size = int64(len(data))
		return e
	}
	inner := &streamingCheckRepo{
		fakeCheckRepo: newFakeCheckRepo(nil, map[string][]byte{"/acme/backend/big.bin": big}),
		msgs: []*corev1.CheckoutResponse{
			{Part: &corev1.CheckoutResponse_Header{Header: &corev1.CheckoutHeader{}}},
			{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{Entries: []*corev1.TreeEntry{
				checkDirEntry("/acme/backend/empty"),
				file("/acme/backend/run.sh", script),
				file("/acme/backend/big.bin", big),
			}}}},
			{Part: &corev1.CheckoutResponse_Contents{Contents: &corev1.CheckoutContents{Contents: []*corev1.CheckoutContent{
				{ContentHash: objectid.RawContentHash(script), Data: script},
			}}}},
		},
	}
	dest := t.TempDir()
	d := newTestCheckDaemon(t)
	if err := d.materializeCheckTree(context.Background(), CheckTreeRepoClient{Account: "acme", Inner: inner}, "tree-1", []string{"backend"}, dest); err != nil {
		t.Fatal(err)
	}
	if len(inner.gotPaths) != 1 || inner.gotPaths[0] != "/acme/backend" {
		t.Fatalf("checkout paths = %v, want the account path", inner.gotPaths)
	}
	assertFileContent(t, filepath.Join(dest, "backend", "run.sh"), "echo streamed\n")
	assertFileContent(t, filepath.Join(dest, "backend", "big.bin"), "not sent inline\n")
	if inner.readCalls != 1 {
		t.Fatalf("%d ReadFile calls, want 1 (only the file not sent)", inner.readCalls)
	}
	if len(inner.listCalls) != 0 {
		t.Fatalf("listed %v; a checkout needs no listing", inner.listCalls)
	}
}

func TestMaterializeCheckTreeWalksOnAnOlderServer(t *testing.T) {
	inner := &streamingCheckRepo{
		unsupport: true,
		fakeCheckRepo: newFakeCheckRepo(map[string][]*corev1.TreeEntry{
			"/acme":         {checkDirEntry("/acme/backend")},
			"/acme/backend": {checkFileEntry("/acme/backend/run.sh", 0o100644)},
		}, map[string][]byte{"/acme/backend/run.sh": []byte("walked\n")}),
	}
	dest := t.TempDir()
	if err := newTestCheckDaemon(t).materializeCheckTree(context.Background(), CheckTreeRepoClient{Account: "acme", Inner: inner}, "tree-1", []string{"backend"}, dest); err != nil {
		t.Fatal(err)
	}
	assertFileContent(t, filepath.Join(dest, "backend", "run.sh"), "walked\n")
}

type batchStreamingCheckRepo struct {
	*fakeCheckRepo
	mu              sync.Mutex
	entries         []*corev1.TreeEntry
	contents        map[string][]byte
	checkoutCalls   int
	includeContents []bool
	readFilesCalls  int
	readFilesPaths  [][]string
	readFilesUnimpl bool
	checkoutStarted chan struct{}
	checkoutRelease chan struct{}
}

func (r *batchStreamingCheckRepo) Checkout(ctx context.Context, in *corev1.CheckoutRequest, opts ...grpc.CallOption) (corev1.RepositoryService_CheckoutClient, error) {
	r.mu.Lock()
	r.checkoutCalls++
	r.includeContents = append(r.includeContents, in.GetIncludeContent())
	started := r.checkoutStarted
	release := r.checkoutRelease
	r.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
	}
	msgs := []*corev1.CheckoutResponse{
		{Part: &corev1.CheckoutResponse_Header{Header: &corev1.CheckoutHeader{}}},
		{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{Entries: r.entries}}},
	}
	if in.GetIncludeContent() {
		var cs []*corev1.CheckoutContent
		seen := map[string]bool{}
		for _, e := range r.entries {
			if e.GetKind() != corev1.EntryKind_ENTRY_KIND_FILE || seen[e.GetContentHash()] {
				continue
			}
			seen[e.GetContentHash()] = true
			if data, ok := r.contents[e.GetPath()]; ok {
				cs = append(cs, &corev1.CheckoutContent{ContentHash: e.GetContentHash(), Data: data})
			}
		}
		msgs = append(msgs, &corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Contents{Contents: &corev1.CheckoutContents{Contents: cs}}})
	}
	return &cannedCheckout{msgs: msgs}, nil
}

func (r *batchStreamingCheckRepo) ReadFiles(ctx context.Context, req *corev1.ReadFilesRequest, opts ...grpc.CallOption) (*corev1.ReadFilesResponse, error) {
	r.mu.Lock()
	r.readFilesCalls++
	r.readFilesPaths = append(r.readFilesPaths, append([]string(nil), req.GetPaths()...))
	unimpl := r.readFilesUnimpl
	r.mu.Unlock()
	if unimpl {
		return nil, status.Error(codes.Unimplemented, "ReadFiles not implemented")
	}
	files := make([]*corev1.ReadFilesEntry, 0, len(req.GetPaths()))
	for _, p := range req.GetPaths() {
		data, ok := r.contents[p]
		if !ok {
			return nil, status.Errorf(codes.NotFound, "missing %s", p)
		}
		files = append(files, &corev1.ReadFilesEntry{
			Path:        p,
			Data:        data,
			ContentHash: objectid.RawContentHash(data),
		})
	}
	return &corev1.ReadFilesResponse{Files: files}, nil
}

func TestStreamTreeFetchesOnlyMissingBlobsAndDeduplicatesHashes(t *testing.T) {
	cachedData := []byte("already cached\n")
	missingData := []byte("shared missing content\n")
	mkFile := func(p string, data []byte) *corev1.TreeEntry {
		e := checkFileEntry(p, 0o100644)
		e.ContentHash = objectid.RawContentHash(data)
		e.Size = int64(len(data))
		return e
	}
	inner := &batchStreamingCheckRepo{
		fakeCheckRepo: newFakeCheckRepo(nil, nil),
		entries: []*corev1.TreeEntry{
			mkFile("/acme/cached.txt", cachedData),
			mkFile("/acme/dup1.txt", missingData),
			mkFile("/acme/dup2.txt", missingData),
		},
		contents: map[string][]byte{
			"/acme/cached.txt": cachedData,
			"/acme/dup1.txt":   missingData,
			"/acme/dup2.txt":   missingData,
		},
	}

	d := newTestCheckDaemon(t)
	cache, err := d.Host.objectCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cache.PutBytes(cachedData); err != nil {
		t.Fatal(err)
	}

	dest1 := t.TempDir()
	repo := CheckTreeRepoClient{Account: "acme", Inner: inner}
	if err := d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"/"}, dest1); err != nil {
		t.Fatalf("first materializeCheckTree: %v", err)
	}
	if len(inner.includeContents) != 1 || inner.includeContents[0] {
		t.Fatalf("Checkout IncludeContent calls = %v, want [false]", inner.includeContents)
	}
	if inner.readFilesCalls != 1 || len(inner.readFilesPaths[0]) != 1 {
		t.Fatalf("ReadFiles calls = %d paths=%v, want 1 call with 1 deduplicated missing blob", inner.readFilesCalls, inner.readFilesPaths)
	}
	assertFileContent(t, filepath.Join(dest1, "cached.txt"), string(cachedData))
	assertFileContent(t, filepath.Join(dest1, "dup1.txt"), string(missingData))
	assertFileContent(t, filepath.Join(dest1, "dup2.txt"), string(missingData))

	// Second run on warm cache transfers 0 blobs via ReadFiles or ReadFile.
	dest2 := t.TempDir()
	if err := d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"/"}, dest2); err != nil {
		t.Fatalf("second materializeCheckTree: %v", err)
	}
	if inner.readFilesCalls != 1 || inner.readCallCount() != 0 {
		t.Fatalf("warm cache run triggered extra downloads: readFilesCalls=%d readCalls=%d", inner.readFilesCalls, inner.readCallCount())
	}
	assertFileContent(t, filepath.Join(dest2, "dup2.txt"), string(missingData))
}

func TestStreamTreeFallsBackToIncludeContentWhenReadFilesUnimplemented(t *testing.T) {
	body := []byte("fallback body\n")
	entry := checkFileEntry("/acme/app.go", 0o100644)
	entry.ContentHash = objectid.RawContentHash(body)
	entry.Size = int64(len(body))
	inner := &batchStreamingCheckRepo{
		fakeCheckRepo:   newFakeCheckRepo(nil, nil),
		entries:         []*corev1.TreeEntry{entry},
		contents:        map[string][]byte{"/acme/app.go": body},
		readFilesUnimpl: true,
	}

	d := newTestCheckDaemon(t)
	dest := t.TempDir()
	repo := CheckTreeRepoClient{Account: "acme", Inner: inner}
	if err := d.materializeCheckTree(context.Background(), repo, "tree-1", []string{"/"}, dest); err != nil {
		t.Fatalf("materializeCheckTree fallback: %v", err)
	}
	if len(inner.includeContents) != 2 || inner.includeContents[0] || !inner.includeContents[1] {
		t.Fatalf("Checkout IncludeContent sequence = %v, want [false true]", inner.includeContents)
	}
	assertFileContent(t, filepath.Join(dest, "app.go"), string(body))
}

func TestDaemonMaterializeCheckTreeCoalescesConcurrentSiblings(t *testing.T) {
	body := []byte("shared tree payload\n")
	entry := checkFileEntry("/acme/main.go", 0o100644)
	entry.ContentHash = objectid.RawContentHash(body)
	entry.Size = int64(len(body))
	inner := &batchStreamingCheckRepo{
		fakeCheckRepo:   newFakeCheckRepo(nil, nil),
		entries:         []*corev1.TreeEntry{entry},
		contents:        map[string][]byte{"/acme/main.go": body},
		checkoutStarted: make(chan struct{}, 4),
		checkoutRelease: make(chan struct{}),
	}

	d := newTestCheckDaemon(t)
	repo := CheckTreeRepoClient{Account: "acme", Inner: inner}

	const siblings = 4
	dests := make([]string, siblings)
	errs := make([]error, siblings)
	var wg sync.WaitGroup
	for i := 0; i < siblings; i++ {
		dests[i] = t.TempDir()
		wg.Add(1)
		go func(idx int, dest string) {
			defer wg.Done()
			errs[idx] = d.materializeCheckTree(context.Background(), repo, "tree-sf-1", []string{"/"}, dest)
		}(i, dests[i])
	}

	select {
	case <-inner.checkoutStarted:
	case <-time.After(2 * time.Second):
		close(inner.checkoutRelease)
		t.Fatal("timed out waiting for singleflight Checkout to start")
	}
	// Let sibling goroutines join the in-flight singleflight call.
	time.Sleep(50 * time.Millisecond)
	close(inner.checkoutRelease)
	wg.Wait()

	for i := 0; i < siblings; i++ {
		if errs[i] != nil {
			t.Fatalf("sibling %d materializeCheckTree error: %v", i, errs[i])
		}
		assertFileContent(t, filepath.Join(dests[i], "main.go"), string(body))
	}
	inner.mu.Lock()
	gotCheckouts := inner.checkoutCalls
	gotReadFiles := inner.readFilesCalls
	inner.mu.Unlock()
	if gotCheckouts != 1 || gotReadFiles != 1 {
		t.Fatalf("coalesced fetches = (checkout=%d, readFiles=%d), want (1, 1)", gotCheckouts, gotReadFiles)
	}
}

type mockRunnerEdgeServer struct {
	edgeSrv      *httptest.Server
	r2Srv        *httptest.Server
	blobs        map[string][]byte
	redirectIDs  map[string]bool
	mintStatus   int
	mintCalls    atomic.Int32
	batchCalls   atomic.Int32
	blobGetCalls atomic.Int32
	r2Calls      atomic.Int32
	r2SawAuth    atomic.Bool
}

func newMockRunnerEdgeServer(t *testing.T, blobs map[string][]byte) *mockRunnerEdgeServer {
	t.Helper()
	m := &mockRunnerEdgeServer{
		blobs:       blobs,
		redirectIDs: map[string]bool{},
		mintStatus:  http.StatusOK,
	}
	m.r2Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.r2Calls.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Gitslice-Edge-Token") != "" {
			m.r2SawAuth.Store(true)
		}
		id := strings.TrimPrefix(r.URL.Path, "/presigned/")
		data, ok := m.blobs[id]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(m.r2Srv.Close)

	m.edgeSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/objects/token":
			m.mintCalls.Add(1)
			if m.mintStatus != http.StatusOK {
				http.Error(w, `{"error":"edge unavailable"}`, m.mintStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":       "gse1.runner.tok",
				"expires_at":  time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
				"ttl_seconds": 600,
			})
		case r.URL.Path == "/v1/objects/blobs:batch":
			m.batchCalls.Add(1)
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			buf := make([]byte, 0, 128)
			buf = append(buf, "GSB1"...)
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(req.IDs)))
			for _, id := range req.IDs {
				buf = binary.BigEndian.AppendUint16(buf, uint16(len(id)))
				buf = append(buf, id...)
				if data, ok := m.blobs[id]; ok {
					buf = append(buf, 0)
					buf = binary.BigEndian.AppendUint32(buf, uint32(len(data)))
					buf = append(buf, data...)
				} else {
					buf = append(buf, 1)
					buf = binary.BigEndian.AppendUint32(buf, 0)
				}
			}
			w.Header().Set("Content-Type", "application/vnd.gitslice.batch.v1")
			_, _ = w.Write(buf)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/blobs/"):
			m.blobGetCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/v1/objects/blobs/")
			if m.redirectIDs[id] && r.URL.Query().Get("redirect") == "1" {
				http.Redirect(w, r, m.r2Srv.URL+"/presigned/"+id, http.StatusTemporaryRedirect)
				return
			}
			data, ok := m.blobs[id]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(m.edgeSrv.Close)
	return m
}

func TestStreamTree_EdgeHappyPathAnd307Redirect(t *testing.T) {
	t.Setenv("GS_DISABLE_EDGE_READ", "")
	small := []byte("small check source\n")
	large := bytes.Repeat([]byte("R"), int(transfer.StreamThresholdBytes)+4096)
	smallHash := objectid.RawContentHash(small)
	largeHash := objectid.RawContentHash(large)

	mkFile := func(p string, data []byte) *corev1.TreeEntry {
		e := checkFileEntry(p, 0o100644)
		e.ContentHash = objectid.RawContentHash(data)
		e.Size = int64(len(data))
		return e
	}
	inner := &batchStreamingCheckRepo{
		fakeCheckRepo: newFakeCheckRepo(nil, nil),
		entries: []*corev1.TreeEntry{
			mkFile("/acme/small.go", small),
			mkFile("/acme/large.bin", large),
		},
		contents: map[string][]byte{
			"/acme/small.go":  small,
			"/acme/large.bin": large,
		},
	}

	mock := newMockRunnerEdgeServer(t, map[string][]byte{
		smallHash: small,
		largeHash: large,
	})
	mock.redirectIDs[largeHash] = true

	edgeClient, err := transfer.NewEdgeClient(transfer.EdgeConfig{
		EdgeURL:  mock.edgeSrv.URL,
		Token:    "runner-tok",
		SliceRef: &corev1.SliceRef{Account: "acme", Slice: "app"},
	})
	if err != nil || edgeClient == nil {
		t.Fatalf("NewEdgeClient: (%v, %v)", edgeClient, err)
	}

	d := newTestCheckDaemon(t)
	dest := t.TempDir()
	repo := CheckTreeRepoClient{Account: "acme", Inner: WrapCheckRepoWithEdge(inner, edgeClient)}
	if err := d.materializeCheckTree(context.Background(), repo, "tree-edge-1", []string{"/"}, dest); err != nil {
		t.Fatalf("materializeCheckTree via edge: %v", err)
	}

	if inner.readFilesCalls != 0 || inner.readCallCount() != 0 {
		t.Fatalf("expected 0 gRPC ReadFiles/ReadFile calls, got readFiles=%d read=%d", inner.readFilesCalls, inner.readCallCount())
	}
	if mock.batchCalls.Load() != 1 || mock.blobGetCalls.Load() != 1 || mock.r2Calls.Load() != 1 {
		t.Fatalf("edge calls = (batch=%d, get=%d, r2=%d), want (1, 1, 1)", mock.batchCalls.Load(), mock.blobGetCalls.Load(), mock.r2Calls.Load())
	}
	if mock.r2SawAuth.Load() {
		t.Fatal("Authorization header leaked across 307 redirect")
	}
	assertFileContent(t, filepath.Join(dest, "small.go"), string(small))
	gotLarge, err := os.ReadFile(filepath.Join(dest, "large.bin"))
	if err != nil || !bytes.Equal(gotLarge, large) {
		t.Fatalf("large.bin mismatch: err=%v len=%d", err, len(gotLarge))
	}
}

func TestStreamTree_EdgePartialHitAndCircuitBreakerFallback(t *testing.T) {
	t.Setenv("GS_DISABLE_EDGE_READ", "")

	t.Run("partial hit falls back to gRPC ReadFiles", func(t *testing.T) {
		hitData := []byte("hit on edge\n")
		missData := []byte("miss on edge -> grpc\n")
		hitHash := objectid.RawContentHash(hitData)
		missHash := objectid.RawContentHash(missData)

		mkFile := func(p string, data []byte) *corev1.TreeEntry {
			e := checkFileEntry(p, 0o100644)
			e.ContentHash = objectid.RawContentHash(data)
			e.Size = int64(len(data))
			return e
		}
		inner := &batchStreamingCheckRepo{
			fakeCheckRepo: newFakeCheckRepo(nil, nil),
			entries: []*corev1.TreeEntry{
				mkFile("/acme/hit.txt", hitData),
				mkFile("/acme/miss.txt", missData),
			},
			contents: map[string][]byte{
				"/acme/hit.txt":  hitData,
				"/acme/miss.txt": missData,
			},
		}
		mock := newMockRunnerEdgeServer(t, map[string][]byte{
			hitHash: hitData,
		})
		edgeClient, err := transfer.NewEdgeClient(transfer.EdgeConfig{
			EdgeURL:  mock.edgeSrv.URL,
			Token:    "runner-tok",
			SliceRef: &corev1.SliceRef{Account: "acme", Slice: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}

		d := newTestCheckDaemon(t)
		dest := t.TempDir()
		repo := CheckTreeRepoClient{Account: "acme", Inner: WrapCheckRepoWithEdge(inner, edgeClient)}
		if err := d.materializeCheckTree(context.Background(), repo, "tree-partial-1", []string{"/"}, dest); err != nil {
			t.Fatalf("materializeCheckTree partial fallback: %v", err)
		}
		if inner.readFilesCalls != 1 || len(inner.readFilesPaths[0]) != 1 || inner.readFilesPaths[0][0] != "/acme/miss.txt" {
			t.Fatalf("expected ReadFiles only for /acme/miss.txt, got calls=%d paths=%v", inner.readFilesCalls, inner.readFilesPaths)
		}
		assertFileContent(t, filepath.Join(dest, "hit.txt"), string(hitData))
		assertFileContent(t, filepath.Join(dest, "miss.txt"), string(missData))
		_ = missHash
	})

	t.Run("404 and 503 trip circuit breaker", func(t *testing.T) {
		for _, statusCode := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
			d1 := []byte("tree one payload\n")
			d2 := []byte("tree two payload\n")
			mkFile := func(p string, data []byte) *corev1.TreeEntry {
				e := checkFileEntry(p, 0o100644)
				e.ContentHash = objectid.RawContentHash(data)
				e.Size = int64(len(data))
				return e
			}
			inner := &batchStreamingCheckRepo{
				fakeCheckRepo: newFakeCheckRepo(nil, nil),
				entries:       []*corev1.TreeEntry{mkFile("/acme/one.txt", d1)},
				contents: map[string][]byte{
					"/acme/one.txt": d1,
					"/acme/two.txt": d2,
				},
			}
			mock := newMockRunnerEdgeServer(t, nil)
			mock.mintStatus = statusCode
			edgeClient, err := transfer.NewEdgeClient(transfer.EdgeConfig{
				EdgeURL:  mock.edgeSrv.URL,
				Token:    "runner-tok",
				SliceRef: &corev1.SliceRef{Account: "acme", Slice: "app"},
			})
			if err != nil {
				t.Fatal(err)
			}

			d := newTestCheckDaemon(t)
			repo := CheckTreeRepoClient{Account: "acme", Inner: WrapCheckRepoWithEdge(inner, edgeClient)}

			dest1 := t.TempDir()
			if err := d.materializeCheckTree(context.Background(), repo, "tree-cb-1", []string{"/"}, dest1); err != nil {
				t.Fatalf("first materializeCheckTree (status %d): %v", statusCode, err)
			}
			assertFileContent(t, filepath.Join(dest1, "one.txt"), string(d1))
			if mock.mintCalls.Load() != 1 {
				t.Fatalf("status %d: mintCalls after first run = %d, want 1", statusCode, mock.mintCalls.Load())
			}

			// Second tree on the same wrapped repo must skip edge due to circuit breaker.
			inner.entries = []*corev1.TreeEntry{mkFile("/acme/two.txt", d2)}
			dest2 := t.TempDir()
			if err := d.materializeCheckTree(context.Background(), repo, "tree-cb-2", []string{"/"}, dest2); err != nil {
				t.Fatalf("second materializeCheckTree (status %d): %v", statusCode, err)
			}
			assertFileContent(t, filepath.Join(dest2, "two.txt"), string(d2))
			if mock.mintCalls.Load() != 1 {
				t.Fatalf("status %d: circuit breaker failed, mintCalls = %d, want 1", statusCode, mock.mintCalls.Load())
			}
		}
	})

	t.Run("GS_DISABLE_EDGE_READ=1 disables Daemon.newEdgeClient", func(t *testing.T) {
		t.Setenv("GS_DISABLE_EDGE_READ", "1")
		d := newTestCheckDaemon(t)
		d.Host.ServerAddr = "127.0.0.1:50051"
		d.Host.Token = "runner-tok"
		if got := d.newEdgeClient(context.Background(), "", &corev1.SliceRef{Account: "acme", Slice: "app"}, ""); got != nil {
			t.Fatalf("expected nil edgeclient when GS_DISABLE_EDGE_READ=1, got %v", got)
		}
	})
}

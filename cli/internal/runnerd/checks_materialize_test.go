package runnerd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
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
	spec := &corev1.CheckRunSpec{
		RunId:            "run-1",
		Name:             "backend/cat",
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
	spec := CheckSpecFromProto(&corev1.CheckRunSpec{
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

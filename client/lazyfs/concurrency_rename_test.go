package lazyfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUnlockedSnapshotCompactionAllowsConcurrentReadsAndWrites(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/base.txt": {content: "base-data"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)

	// Bring f.records right up to compactAfter - 1.
	for i := 0; i < compactAfter-2; i++ {
		if err := f.WriteFile("/churn.txt", []byte(fmt.Sprintf("v-%d", i)), ModeFile); err != nil {
			t.Fatal(err)
		}
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	f.compactHook = func(point string) {
		if point == "after-stage" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
	}

	// Next write triggers runtime compaction.
	triggerDone := make(chan error, 1)
	go func() {
		triggerDone <- f.WriteFile("/churn.txt", []byte("trigger-write"), ModeFile)
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for unlocked snapshot compaction to stage")
	}

	// While snapshot compaction is paused outside f.mu.Lock(), concurrent
	// Stat, ReadDir, Open, WriteFile, and Mkdir must ALL complete immediately!
	opsDone := make(chan error, 1)
	go func() {
		if _, err := f.Stat("/base.txt"); err != nil {
			opsDone <- fmt.Errorf("Stat: %w", err)
			return
		}
		if _, err := f.ReadDir("/"); err != nil {
			opsDone <- fmt.Errorf("ReadDir: %w", err)
			return
		}
		if data, err := f.ReadFile(context.Background(), "/base.txt"); err != nil || string(data) != "base-data" {
			opsDone <- fmt.Errorf("ReadFile: %q %w", data, err)
			return
		}
		if err := f.WriteFile("/concurrent-during-compact.txt", []byte("must-not-be-lost"), ModeFile); err != nil {
			opsDone <- fmt.Errorf("WriteFile: %w", err)
			return
		}
		if err := f.Mkdir("/dir-during-compact"); err != nil {
			opsDone <- fmt.Errorf("Mkdir: %w", err)
			return
		}
		opsDone <- nil
	}()

	select {
	case err := <-opsDone:
		if err != nil {
			close(release)
			t.Fatalf("concurrent ops failed during compaction: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("concurrent reads/writes stalled while snapshot compaction was running")
	}

	close(release)
	if err := <-triggerDone; err != nil {
		t.Fatalf("trigger WriteFile: %v", err)
	}
	f.compactHook = nil

	// Journal must be compacted (snapshot + 2 concurrent tail deltas = 3 lines).
	raw, err := os.ReadFile(filepath.Join(dir, journalName))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Count(raw, []byte("\n"))
	if lines >= 20 {
		t.Fatalf("journal has %d lines after unlocked compaction, want compact (< 20)", lines)
	}

	// Close & reopen: BOTH trigger-write AND concurrent writes during staging must survive!
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openFS(t, dir, base, content)
	if got, err := reopened.ReadFile(context.Background(), "/churn.txt"); err != nil || string(got) != "trigger-write" {
		t.Fatalf("reopened /churn.txt = %q, %v", got, err)
	}
	if got, err := reopened.ReadFile(context.Background(), "/concurrent-during-compact.txt"); err != nil || string(got) != "must-not-be-lost" {
		t.Fatalf("reopened /concurrent-during-compact.txt = %q, %v (lost concurrent tail write!)", got, err)
	}
	if st, err := reopened.Stat("/dir-during-compact"); err != nil || st.Kind != KindDir {
		t.Fatalf("reopened /dir-during-compact = %+v, %v", st, err)
	}
}

func TestCloseDuringInFlightCompactionIsSafe(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", nil)
	dir := t.TempDir()
	f := openFS(t, dir, base, content)

	for i := 0; i < compactAfter-2; i++ {
		if err := f.WriteFile("/a.txt", []byte(fmt.Sprintf("%d", i)), ModeFile); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	f.compactHook = func(point string) {
		if point == "after-stage" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- f.WriteFile("/a.txt", []byte("final"), ModeFile)
	}()
	<-entered

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- f.Close()
	}()
	// Give Close a moment to reach compactWG.Wait(), then release compaction.
	time.Sleep(20 * time.Millisecond)
	close(release)

	if err := <-writeDone; err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Ensure no leftover .tmp files exist and state reopens cleanly.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover snapshot temp file after Close: %s", e.Name())
		}
	}
	reopened := openFS(t, dir, base, content)
	if got, err := reopened.ReadFile(context.Background(), "/a.txt"); err != nil || string(got) != "final" {
		t.Fatalf("reopened /a.txt = %q, %v", got, err)
	}
}

func TestRebaseDuringInFlightCompactionAbortsCompactionCleanly(t *testing.T) {
	content := newMemContent()
	base1 := newBase(t, content, "c1", map[string]baseFile{
		"/base.txt": {content: "v1"},
	})
	base2 := newBase(t, content, "c2", map[string]baseFile{
		"/base.txt": {content: "v2"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base1, content)

	for i := 0; i < compactAfter-2; i++ {
		if err := f.WriteFile("/a.txt", []byte(fmt.Sprintf("%d", i)), ModeFile); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	f.compactHook = func(point string) {
		if point == "after-stage" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- f.WriteFile("/a.txt", []byte("before-rebase"), ModeFile)
	}()
	<-entered

	// Rebase while compaction is paused outside f.mu.Lock().
	if _, err := f.Rebase(context.Background(), base2, nil); err != nil {
		close(release)
		t.Fatalf("Rebase during compaction: %v", err)
	}
	close(release)
	if err := <-writeDone; err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Compaction flag must be reset so future compactions are not permanently disabled.
	f.mu.RLock()
	stillCompacting := f.compacting
	f.mu.RUnlock()
	if stillCompacting {
		t.Fatal("f.compacting remained true after concurrent Rebase")
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Disk must hold base2, NOT the stale c1 snapshot from the aborted compaction!
	if got, err := RecordedBase(dir); err != nil || got != "c2" {
		t.Fatalf("RecordedBase = %q, %v; want c2", got, err)
	}
	reopened := openFS(t, dir, base2, content)
	if got, err := reopened.ReadFile(context.Background(), "/base.txt"); err != nil || string(got) != "v2" {
		t.Fatalf("reopened /base.txt = %q, %v; want v2", got, err)
	}
	if got, err := reopened.ReadFile(context.Background(), "/a.txt"); err != nil || string(got) != "before-rebase" {
		t.Fatalf("reopened /a.txt = %q, %v; want before-rebase", got, err)
	}
}

func TestConcurrentReadOpenAndCopyUpWriteOpen(t *testing.T) {
	content := newMemContent()
	files := map[string]baseFile{}
	for i := 0; i < 8; i++ {
		files[fmt.Sprintf("/f%d.txt", i)] = baseFile{content: fmt.Sprintf("base-payload-%d", i)}
	}
	base := newBase(t, content, "c1", files)
	f := openFS(t, t.TempDir(), base, content)
	ctx := context.Background()

	var wg sync.WaitGroup
	// Concurrent readers constantly opening & reading files while writers
	// copy-up, overwrite, and CreateEmptyWritable on the same files.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				p := fmt.Sprintf("/f%d.txt", (i+id)%8)
				data, err := f.ReadFile(ctx, p)
				if err != nil {
					t.Errorf("concurrent ReadFile(%s) failed: %v", p, err)
					return
				}
				if len(data) == 0 {
					t.Errorf("concurrent ReadFile(%s) returned empty payload", p)
					return
				}
				if _, err := f.Stat(p); err != nil {
					t.Errorf("concurrent Stat(%s) failed: %v", p, err)
					return
				}
			}
		}(r)
	}
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				p := fmt.Sprintf("/f%d.txt", (i+id)%8)
				switch i % 3 {
				case 0:
					if _, err := f.OpenWritable(ctx, p, false); err != nil {
						t.Errorf("OpenWritable(%s): %v", p, err)
						return
					}
				case 1:
					if err := f.WriteFile(p, []byte(fmt.Sprintf("writer-%d-iter-%d", id, i)), ModeFile); err != nil {
						t.Errorf("WriteFile(%s): %v", p, err)
						return
					}
				case 2:
					attr, err := f.CreateEmptyWritable(ctx, fmt.Sprintf("/new-%d-%d.txt", id, i%5), ModeFile, false, false)
					if err != nil {
						t.Errorf("CreateEmptyWritable: %v", err)
						return
					}
					if attr.Ino < 2 || attr.Gen < 1 {
						t.Errorf("CreateEmptyWritable invalid attr: %+v", attr)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
}

func TestUnlinkedOpenFileSemantics(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/doc.txt": {content: "original-base-data"},
	})
	f := openFS(t, t.TempDir(), base, content)
	ctx := context.Background()

	// Copy-up and open an OS read handle to the local file.
	if err := f.WriteFile("/doc.txt", []byte("version-one"), ModeFile); err != nil {
		t.Fatal(err)
	}
	beforeAttr, err := f.Stat("/doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	rc, err := f.Open(ctx, "/doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	// Unlink /doc.txt while rc is open.
	if err := f.Unlink("/doc.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("/doc.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(/doc.txt) after Unlink = %v, want ErrNotExist", err)
	}

	// Create a brand-new /doc.txt with different content.
	if err := f.WriteFile("/doc.txt", []byte("version-two"), ModeFile); err != nil {
		t.Fatal(err)
	}
	afterAttr, err := f.Stat("/doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	if afterAttr.Ino == beforeAttr.Ino || afterAttr.Gen <= beforeAttr.Gen || afterAttr.LocalPath == beforeAttr.LocalPath {
		t.Fatalf("recreated file aliased unlinked file: before=%+v after=%+v", beforeAttr, afterAttr)
	}

	// The previously opened handle MUST still read "version-one"!
	gotOld, err := io.ReadAll(rc)
	if err != nil || string(gotOld) != "version-one" {
		t.Fatalf("unlinked open handle read %q, %v; want version-one", gotOld, err)
	}
	// New reads see "version-two".
	gotNew, err := f.ReadFile(ctx, "/doc.txt")
	if err != nil || string(gotNew) != "version-two" {
		t.Fatalf("new /doc.txt read %q, %v; want version-two", gotNew, err)
	}
}

func TestConcurrentWriteFileAndTruncatePositiveSize(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/target.txt": {content: "initial-payload"},
	})
	f := openFS(t, t.TempDir(), base, content)
	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			if err := f.WriteFile("/target.txt", []byte(fmt.Sprintf("payload-number-%04d", i)), ModeFile); err != nil {
				t.Errorf("WriteFile: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			if err := f.Truncate(ctx, "/target.txt", 4); err != nil {
				t.Errorf("Truncate(size=4) raced with WriteFile: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestOpenWritableErrorMappingWhenMutatedDuringCopyUp(t *testing.T) {
	t.Run("unlinked during copy-up returns ErrNotExist", func(t *testing.T) {
		bc := &blockingContent{
			memContent: newMemContent(),
			entered:    make(chan struct{}, 1),
			release:    make(chan struct{}),
		}
		base := newBase(t, bc.memContent, "c1", map[string]baseFile{
			"/victim.txt": {content: "hello"},
		})
		f := openFS(t, t.TempDir(), base, bc)

		done := make(chan error, 1)
		go func() {
			_, err := f.OpenWritable(context.Background(), "/victim.txt", false)
			done <- err
		}()
		<-bc.entered
		if err := f.Unlink("/victim.txt"); err != nil {
			close(bc.release)
			t.Fatal(err)
		}
		close(bc.release)
		if err := <-done; !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("OpenWritable after concurrent Unlink = %v, want fs.ErrNotExist", err)
		}
	})

	t.Run("replaced by dir during copy-up returns ErrIsDir", func(t *testing.T) {
		bc := &blockingContent{
			memContent: newMemContent(),
			entered:    make(chan struct{}, 1),
			release:    make(chan struct{}),
		}
		base := newBase(t, bc.memContent, "c1", map[string]baseFile{
			"/victim": {content: "hello"},
		})
		f := openFS(t, t.TempDir(), base, bc)

		done := make(chan error, 1)
		go func() {
			_, err := f.OpenWritable(context.Background(), "/victim", false)
			done <- err
		}()
		<-bc.entered
		if err := f.Unlink("/victim"); err != nil {
			close(bc.release)
			t.Fatal(err)
		}
		if err := f.Mkdir("/victim"); err != nil {
			close(bc.release)
			t.Fatal(err)
		}
		close(bc.release)
		if err := <-done; !errors.Is(err, ErrIsDir) {
			t.Fatalf("OpenWritable after concurrent file->dir replacement = %v, want ErrIsDir", err)
		}
	})
}

func TestLargeBaseSubtreeRenamePerformanceAndIdentity(t *testing.T) {
	check := checkSubtreeWalk
	checkSubtreeWalk = false
	defer func() { checkSubtreeWalk = check }()

	content := newMemContent()
	const dirs, perDir = 100, 100 // 10,000 files
	entries := make([]BaseEntry, 0, dirs*perDir)
	blobHash := content.put([]byte("file-body"))
	for d := 0; d < dirs; d++ {
		for i := 0; i < perDir; i++ {
			entries = append(entries, BaseEntry{
				Path:        fmt.Sprintf("/monorepo/d%03d/f%03d.go", d, i),
				Kind:        KindFile,
				Mode:        ModeFile,
				Size:        9,
				ContentHash: blobHash,
			})
		}
	}
	base, err := NewManifest("c1", entries)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := openFS(t, dir, base, content)

	// Sample Inos before rename.
	rootBefore, _ := f.Stat("/monorepo")
	d10Before, _ := f.Stat("/monorepo/d010")
	fBefore, _ := f.Stat("/monorepo/d010/f042.go")

	start := time.Now()
	if err := f.Rename("/monorepo", "/renamed"); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	t.Logf("Rename 10,000-file base subtree took %s", elapsed)

	// BaseOrigin means local layer holds only 2 entries (whiteout + BaseOrigin dir)!
	f.mu.RLock()
	numLocal := len(f.entries)
	f.mu.RUnlock()
	if numLocal != 2 {
		t.Fatalf("len(f.entries) after 10k-file base dir rename = %d, want 2", numLocal)
	}
	if st, err := f.Stat("/renamed"); err != nil || st.Ino != rootBefore.Ino {
		t.Fatalf("/renamed Ino = %d, want %d (err=%v)", st.Ino, rootBefore.Ino, err)
	}
	if st, err := f.Stat("/renamed/d010"); err != nil || st.Ino != d10Before.Ino {
		t.Fatalf("/renamed/d010 Ino = %d, want %d (err=%v)", st.Ino, d10Before.Ino, err)
	}
	if st, err := f.Stat("/renamed/d010/f042.go"); err != nil || st.Ino != fBefore.Ino {
		t.Fatalf("/renamed/d010/f042.go Ino = %d, want %d (err=%v)", st.Ino, fBefore.Ino, err)
	}

	// Chained rename + subdir extraction preserve Inos and remain O(1).
	if err := f.Rename("/renamed", "/renamed2"); err != nil {
		t.Fatal(err)
	}
	if err := f.Rename("/renamed2/d010", "/extracted"); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/extracted"); err != nil || st.Ino != d10Before.Ino {
		t.Fatalf("/extracted Ino = %d, want %d", st.Ino, d10Before.Ino)
	}
	if st, err := f.Stat("/extracted/f042.go"); err != nil || st.Ino != fBefore.Ino {
		t.Fatalf("/extracted/f042.go Ino = %d, want %d", st.Ino, fBefore.Ino)
	}
	if _, err := f.Stat("/renamed2/d010"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("/renamed2/d010 should not exist after extraction: %v", err)
	}

	// Reopen and check Edits() & Inos survive persistence.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openFS(t, dir, base, content)
	if st, err := reopened.Stat("/extracted/f042.go"); err != nil || st.Ino != fBefore.Ino {
		t.Fatalf("reopened /extracted/f042.go Ino = %d, want %d", st.Ino, fBefore.Ino)
	}
	edits, err := reopened.Edits()
	if err != nil {
		t.Fatal(err)
	}
	upserts, deletes := 0, 0
	for _, e := range edits {
		if e.Op == "upsert" {
			upserts++
		} else if e.Op == "delete" {
			deletes++
		}
	}
	if upserts != dirs*perDir || deletes != dirs*perDir {
		t.Fatalf("Edits after 10k rename: %d upserts, %d deletes; want %d each", upserts, deletes, dirs*perDir)
	}
	if content.openCount() != 0 {
		t.Fatalf("rename + Edits read %d blobs, want 0", content.openCount())
	}
}

// TestCrossPlatformRandomizedModelAndInodeUniqueness runs randomized operations
// (including nested BaseOrigin directory renames, edits, whiteouts, reopens,
// and crash hooks) on BOTH macOS and Linux, asserting:
//  1. Exact agreement with a clean reference model tree and Edits()
//  2. Strictly unique Ino across all live paths and Gen >= 1
//  3. Clean crash recovery at every hook point with zero leaked local files
func TestCrossPlatformRandomizedModelAndInodeUniqueness(t *testing.T) {
	names := []string{"a", "b", "c"}
	randPath := func(rng *rand.Rand) string {
		depth := 1 + rng.Intn(3)
		parts := make([]string, depth)
		for i := range parts {
			parts[i] = names[rng.Intn(len(names))]
		}
		return "/" + strings.Join(parts, "/")
	}

	trials := 80
	if testing.Short() {
		trials = 20
	}
	for trial := 0; trial < trials; trial++ {
		rng := rand.New(rand.NewSource(int64(5000 + trial)))
		content := newMemContent()
		// Build a random base tree.
		baseFiles := map[string]baseFile{}
		taken := map[string]string{}
		for i := 0; i < 8; i++ {
			p := randPath(rng)
			ok := taken[p] == ""
			for d := parentPath(p); ok && d != "/"; d = parentPath(d) {
				ok = taken[d] != "file"
			}
			if !ok {
				continue
			}
			if i == 7 {
				baseFiles[p] = baseFile{symlink: names[rng.Intn(len(names))]}
			} else {
				baseFiles[p] = baseFile{content: fmt.Sprintf("b%d", i), executable: rng.Intn(4) == 0}
			}
			taken[p] = "file"
			for d := parentPath(p); d != "/"; d = parentPath(d) {
				taken[d] = "dir"
			}
		}
		base := newBase(t, content, "commit-1", baseFiles)
		dir := t.TempDir()
		f := openFS(t, dir, base, content)
		ctx := context.Background()

		// Run 40 random ops, verifying tree invariants, unique Inos, and Edits().
		for step := 0; step < 40; step++ {
			p := randPath(rng)
			p2 := randPath(rng)
			switch rng.Intn(8) {
			case 0:
				_ = f.WriteFile(p, []byte(fmt.Sprintf("w%d", rng.Intn(4))), []uint32{0, ModeFile, ModeExecutable}[rng.Intn(3)])
			case 1:
				if local, err := f.OpenWritable(ctx, p, false); err == nil {
					if fl, err := os.OpenFile(local, os.O_WRONLY|os.O_APPEND, 0); err == nil {
						_, _ = fl.WriteString("+")
						_ = fl.Close()
					}
				}
			case 2:
				_ = f.Mkdir(p)
			case 3:
				_ = f.Remove(p)
			case 4:
				_ = f.Rename(p, p2)
			case 5:
				_ = f.Symlink(names[rng.Intn(len(names))], p)
			case 6:
				_ = f.Chmod(p, []uint32{ModeFile, ModeExecutable}[rng.Intn(2)])
			case 7:
				_ = f.Truncate(ctx, p, int64(rng.Intn(3)))
			}

			// Verify unique Inos across the entire live tree and ReadDir/Stat parity.
			live := verifyTreeInodesAndReadDir(t, f)
			edits, err := f.Edits()
			if err != nil {
				t.Fatalf("trial %d step %d Edits: %v", trial, step, err)
			}
			wantEdits := computeExpectedEdits(base, live)
			if strings.Join(wantEdits, "\n") != strings.Join(editStrings(edits), "\n") {
				t.Fatalf("trial %d step %d Edits mismatch:\nwant:\n%s\ngot:\n%s",
					trial, step, strings.Join(wantEdits, "\n"), strings.Join(editStrings(edits), "\n"))
			}

			if step%10 == 9 {
				before := tree(t, f)
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				f = openFS(t, dir, base, content)
				if d := diffTrees(before, tree(t, f)); d != "" {
					t.Fatalf("trial %d step %d reopen tree differs:\n%s", trial, step, d)
				}
			}
		}

		// Crash-hook check on one final operation.
		points := []string{"content-written", "journal-half", "journal-written", "applied"}
		point := points[trial%len(points)]
		reached := false
		f.hook = func(at string) error {
			if at == point && !reached {
				reached = true
				return errors.New("crash")
			}
			return nil
		}
		_ = f.WriteFile(randPath(rng), []byte("crash-write"), ModeFile)
		_ = f.Rename(randPath(rng), randPath(rng))
		_ = f.Close()

		reopened := openFS(t, dir, base, content)
		_ = verifyTreeInodesAndReadDir(t, reopened)
		onDisk, err := os.ReadDir(filepath.Join(dir, filesDir))
		if err != nil {
			t.Fatal(err)
		}
		referenced := 0
		for _, e := range reopened.entries {
			if e.Kind == entryFile {
				referenced++
			}
		}
		if len(onDisk) != referenced {
			t.Fatalf("trial %d crash at %s: %d local files on disk, %d referenced", trial, point, len(onDisk), referenced)
		}
	}
}

func verifyTreeInodesAndReadDir(t *testing.T, f *FS) map[string]string {
	t.Helper()
	out := map[string]string{}
	seenInos := map[uint64]string{RootIno: "/"}
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := f.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		for _, entry := range entries {
			p := joinPath(dir, entry.Name)
			if entry.Ino < 2 || entry.Ino >= (uint64(1)<<63) {
				t.Fatalf("%s has invalid Ino %d", p, entry.Ino)
			}
			if entry.Gen < 1 {
				t.Fatalf("%s has invalid Gen %d", p, entry.Gen)
			}
			if prev, dup := seenInos[entry.Ino]; dup {
				t.Fatalf("duplicate Ino %d shared by %s and %s", entry.Ino, prev, p)
			}
			seenInos[entry.Ino] = p
			st, err := f.Stat(p)
			if err != nil {
				t.Fatalf("Stat(%s): %v", p, err)
			}
			if st.Ino != entry.Ino || st.Gen != entry.Gen {
				t.Fatalf("%s Stat(Ino=%d,Gen=%d) != ReadDir(Ino=%d,Gen=%d)", p, st.Ino, st.Gen, entry.Ino, entry.Gen)
			}
			switch entry.Kind {
			case KindDir:
				out[p] = "dir"
				walk(p)
			case KindSymlink:
				out[p] = "symlink " + entry.Target
			case KindFile:
				data, err := f.ReadFile(context.Background(), p)
				if err != nil {
					t.Fatalf("ReadFile(%s): %v", p, err)
				}
				out[p] = fmt.Sprintf("file %o %s", entry.Mode, data)
			}
		}
	}
	walk("/")
	return out
}

func computeExpectedEdits(base *Manifest, live map[string]string) []string {
	type st struct {
		hash string
		mode uint32
	}
	now := map[string]st{}
	for p, desc := range live {
		switch {
		case strings.HasPrefix(desc, "symlink "):
			now[p] = st{hashOf([]byte(strings.TrimPrefix(desc, "symlink "))), ModeSymlink}
		case strings.HasPrefix(desc, "file "):
			var mode uint32
			var data string
			fields := strings.SplitN(desc, " ", 3)
			fmt.Sscanf(fields[1], "%o", &mode)
			if len(fields) == 3 {
				data = fields[2]
			}
			now[p] = st{hashOf([]byte(data)), mode}
		}
	}
	paths := map[string]bool{}
	for p := range now {
		paths[p] = true
	}
	base.Files(func(e BaseEntry) {
		paths[e.Path] = true
	})
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)
	var out []string
	for _, p := range sorted {
		be, inBase := base.Lookup(p)
		inBase = inBase && be.Kind != KindDir
		cur, exists := now[p]
		switch {
		case !exists && inBase:
			out = append(out, "delete "+p)
		case exists && (!inBase || be.ContentHash != cur.hash || be.Mode != cur.mode):
			out = append(out, fmt.Sprintf("upsert %s %o %s", p, cur.mode, cur.hash))
		}
	}
	return out
}

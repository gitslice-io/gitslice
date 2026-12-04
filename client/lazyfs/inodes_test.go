package lazyfs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRootInoAndMonotonicLocalInodes(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/base/a.txt": {content: "a"},
		"/base/b.txt": {content: "b", executable: true},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)
	ctx := context.Background()

	rootAttr, err := f.Stat("/")
	if err != nil {
		t.Fatal(err)
	}
	if rootAttr.Ino != RootIno || rootAttr.Gen < 1 {
		t.Fatalf("root attr = %+v, want Ino=1 Gen>=1", rootAttr)
	}

	// Create local dir, files, symlink and verify strictly monotonic Ino >= 2 (< 1<<63).
	if err := f.Mkdir("/local"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/local/f1.txt", []byte("one"), ModeFile); err != nil {
		t.Fatal(err)
	}
	f2Attr, err := f.CreateEmptyWritable(ctx, "/local/f2.txt", ModeExecutable, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Symlink("f1.txt", "/local/ln"); err != nil {
		t.Fatal(err)
	}

	paths := []string{"/local", "/local/f1.txt", "/local/f2.txt", "/local/ln"}
	var prev uint64 = RootIno
	seen := map[uint64]string{RootIno: "/"}
	for _, p := range paths {
		attr, err := f.Stat(p)
		if err != nil {
			t.Fatalf("Stat(%s): %v", p, err)
		}
		if attr.Ino <= prev || attr.Ino >= baseInoBit {
			t.Fatalf("Stat(%s).Ino = %d, want strictly > %d and < %d", p, attr.Ino, prev, baseInoBit)
		}
		if attr.Gen < 1 {
			t.Fatalf("Stat(%s).Gen = %d, want >= 1", p, attr.Gen)
		}
		prev = attr.Ino
		seen[attr.Ino] = p
	}
	if statF2, err := f.Stat("/local/f2.txt"); err != nil || statF2.Ino != f2Attr.Ino || statF2.Gen != f2Attr.Gen {
		t.Fatalf("CreateEmptyWritable attr (%+v) != Stat (%+v, %v)", f2Attr, statF2, err)
	}

	// ReadDir must populate matching Ino & Gen on both pure-base and mixed dirs.
	for _, d := range []string{"/base", "/local", "/"} {
		entries, err := f.ReadDir(d)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", d, err)
		}
		for _, e := range entries {
			child := joinPath(d, e.Name)
			st, err := f.Stat(child)
			if err != nil {
				t.Fatalf("Stat(%s): %v", child, err)
			}
			if e.Ino != st.Ino || e.Gen != st.Gen {
				t.Fatalf("ReadDir(%s) entry %s has (Ino=%d, Gen=%d), Stat has (Ino=%d, Gen=%d)",
					d, e.Name, e.Ino, e.Gen, st.Ino, st.Gen)
			}
			if e.Ino < 2 || e.Ino >= (uint64(1)<<63) {
				t.Fatalf("entry %s has out-of-range Ino %d", child, e.Ino)
			}
		}
	}

	// Close & reopen: persisted Inos must match, and next allocated Ino must be > prev.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f2 := openFS(t, dir, base, content)
	for ino, p := range seen {
		st, err := f2.Stat(p)
		if err != nil {
			t.Fatalf("reopened Stat(%s): %v", p, err)
		}
		if st.Ino != ino {
			t.Fatalf("reopened %s Ino = %d, want %d", p, st.Ino, ino)
		}
	}
	if err := f2.WriteFile("/local/f3.txt", []byte("three"), ModeFile); err != nil {
		t.Fatal(err)
	}
	f3Stat, err := f2.Stat("/local/f3.txt")
	if err != nil {
		t.Fatal(err)
	}
	if f3Stat.Ino <= prev || f3Stat.Ino >= baseInoBit {
		t.Fatalf("post-reopen new file Ino = %d, want > %d and < %d", f3Stat.Ino, prev, baseInoBit)
	}
}

func TestInoPreservedAcrossMaterializationEditsAndRenames(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/app/a.txt":        {content: "alpha"},
		"/big/sub/file.go":  {content: "package sub\n"},
		"/big/other/x.txt":  {content: "x"},
		"/standalone/s.txt": {content: "s"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)
	ctx := context.Background()

	// Record initial base Inos.
	aBefore, err := f.Stat("/app/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	bigBefore, err := f.Stat("/big")
	if err != nil {
		t.Fatal(err)
	}
	subBefore, err := f.Stat("/big/sub")
	if err != nil {
		t.Fatal(err)
	}
	fileBefore, err := f.Stat("/big/sub/file.go")
	if err != nil {
		t.Fatal(err)
	}

	// Chmod, copy-up, overwrite, rename /app/a.txt -> Ino stays identical!
	if err := f.Chmod("/app/a.txt", ModeExecutable); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/app/a.txt"); err != nil || st.Ino != aBefore.Ino {
		t.Fatalf("after Chmod Ino = %d, want %d (err=%v)", st.Ino, aBefore.Ino, err)
	}
	if _, err := f.OpenWritable(ctx, "/app/a.txt", false); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/app/a.txt"); err != nil || st.Ino != aBefore.Ino {
		t.Fatalf("after OpenWritable Ino = %d, want %d (err=%v)", st.Ino, aBefore.Ino, err)
	}
	if err := f.WriteFile("/app/a.txt", []byte("alpha-v2"), 0); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/app/a.txt"); err != nil || st.Ino != aBefore.Ino {
		t.Fatalf("after WriteFile Ino = %d, want %d (err=%v)", st.Ino, aBefore.Ino, err)
	}
	if err := f.Rename("/app/a.txt", "/app/a-renamed.txt"); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/app/a-renamed.txt"); err != nil || st.Ino != aBefore.Ino {
		t.Fatalf("after Rename Ino = %d, want %d (err=%v)", st.Ino, aBefore.Ino, err)
	}

	// Rename base directory /big -> /moved -> /moved2, then materialize child:
	// every dir and child keeps its exact original Ino.
	if err := f.Rename("/big", "/moved"); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/moved"); err != nil || st.Ino != bigBefore.Ino {
		t.Fatalf("/moved Ino = %d, want %d", st.Ino, bigBefore.Ino)
	}
	if st, err := f.Stat("/moved/sub"); err != nil || st.Ino != subBefore.Ino {
		t.Fatalf("/moved/sub Ino = %d, want %d", st.Ino, subBefore.Ino)
	}
	if st, err := f.Stat("/moved/sub/file.go"); err != nil || st.Ino != fileBefore.Ino {
		t.Fatalf("/moved/sub/file.go Ino = %d, want %d", st.Ino, fileBefore.Ino)
	}

	if err := f.Rename("/moved", "/moved2"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.OpenWritable(ctx, "/moved2/sub/file.go", false); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/moved2/sub/file.go"); err != nil || st.Ino != fileBefore.Ino {
		t.Fatalf("materialized /moved2/sub/file.go Ino = %d, want %d", st.Ino, fileBefore.Ino)
	}

	// Remount and verify ALL renamed/materialized Inos persist cleanly.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f = openFS(t, dir, base, content)
	for path, wantIno := range map[string]uint64{
		"/app/a-renamed.txt":  aBefore.Ino,
		"/moved2":             bigBefore.Ino,
		"/moved2/sub":         subBefore.Ino,
		"/moved2/sub/file.go": fileBefore.Ino,
	} {
		st, err := f.Stat(path)
		if err != nil {
			t.Fatalf("reopened Stat(%s): %v", path, err)
		}
		if st.Ino != wantIno {
			t.Fatalf("reopened %s Ino = %d, want %d", path, st.Ino, wantIno)
		}
	}

	// Restoring /big while /moved2 still exists MUST NOT collide with /moved2's Inos!
	if err := f.Restore("/big"); err != nil {
		t.Fatal(err)
	}
	restoredBig, err := f.Stat("/big")
	if err != nil {
		t.Fatal(err)
	}
	restoredSub, err := f.Stat("/big/sub")
	if err != nil {
		t.Fatal(err)
	}
	restoredFile, err := f.Stat("/big/sub/file.go")
	if err != nil {
		t.Fatal(err)
	}
	if restoredBig.Ino == bigBefore.Ino {
		t.Fatalf("restored /big collided with /moved2 Ino %d", bigBefore.Ino)
	}
	if restoredSub.Ino == subBefore.Ino {
		t.Fatalf("restored /big/sub collided with /moved2/sub Ino %d", subBefore.Ino)
	}
	if restoredFile.Ino == fileBefore.Ino {
		t.Fatalf("restored /big/sub/file.go collided with /moved2/sub/file.go Ino %d", fileBefore.Ino)
	}
}

func TestBaseInoHashCollisionSafety(t *testing.T) {
	origHash := baseHashFunc
	baseHashFunc = func(string) uint64 { return baseInoBit | 0x42 }
	defer func() { baseHashFunc = origHash }()

	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/dir/a.txt": {content: "a"},
		"/dir/b.txt": {content: "b"},
		"/dir/c.txt": {content: "c"},
		"/dir/d.txt": {content: "d"},
		"/e.txt":     {content: "e"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base, content)

	allPaths := []string{"/dir", "/dir/a.txt", "/dir/b.txt", "/dir/c.txt", "/dir/d.txt", "/e.txt"}
	seen := map[uint64]string{}
	byPath := map[string]uint64{}
	for _, p := range allPaths {
		st, err := f.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if prev, dup := seen[st.Ino]; dup {
			t.Fatalf("collision: %s and %s both got Ino %d", prev, p, st.Ino)
		}
		seen[st.Ino] = p
		byPath[p] = st.Ino
	}

	// ReadDir must return the exact same collision-resolved Inos.
	entries, err := f.ReadDir("/dir")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		p := "/dir/" + e.Name
		if e.Ino != byPath[p] {
			t.Fatalf("ReadDir %s Ino = %d, want %d", p, e.Ino, byPath[p])
		}
	}

	// Moving a collision-fallback file preserves its Ino across rename & reopen.
	if err := f.Rename("/dir/c.txt", "/dir/c-moved.txt"); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Stat("/dir/c-moved.txt"); err != nil || st.Ino != byPath["/dir/c.txt"] {
		t.Fatalf("moved colliding file Ino = %d, want %d", st.Ino, byPath["/dir/c.txt"])
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f2 := openFS(t, dir, base, content)
	if st, err := f2.Stat("/dir/c-moved.txt"); err != nil || st.Ino != byPath["/dir/c.txt"] {
		t.Fatalf("reopened moved colliding file Ino = %d, want %d", st.Ino, byPath["/dir/c.txt"])
	}
}

func TestGenerationIncrementsOnUnlinkReplaceKindChangeAndBaseUpdate(t *testing.T) {
	content := newMemContent()
	base1 := newBase(t, content, "c1", map[string]baseFile{
		"/keep.txt":   {content: "same"},
		"/update.txt": {content: "v1"},
		"/edit.txt":   {content: "e1"},
		"/del.txt":    {content: "d1"},
		"/dir/f.txt":  {content: "f1"},
		"/dst.txt":    {content: "dst"},
		"/src.txt":    {content: "src"},
	})
	dir := t.TempDir()
	f := openFS(t, dir, base1, content)

	// 1. Unlink + recreate local file increments Gen and allocates a new Ino.
	if err := f.WriteFile("/tmp.txt", []byte("1"), ModeFile); err != nil {
		t.Fatal(err)
	}
	tmp1, _ := f.Stat("/tmp.txt")
	if err := f.Unlink("/tmp.txt"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/tmp.txt", []byte("2"), ModeFile); err != nil {
		t.Fatal(err)
	}
	tmp2, _ := f.Stat("/tmp.txt")
	if tmp2.Ino == tmp1.Ino || tmp2.Gen <= tmp1.Gen {
		t.Fatalf("after local unlink+recreate: before=%+v after=%+v", tmp1, tmp2)
	}

	// 2. Unlink base file -> reopen -> recreate increments Gen!
	del1, _ := f.Stat("/del.txt")
	if err := f.Unlink("/del.txt"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f = openFS(t, dir, base1, content)
	if err := f.WriteFile("/del.txt", []byte("reborn"), ModeFile); err != nil {
		t.Fatal(err)
	}
	del2, _ := f.Stat("/del.txt")
	if del2.Gen <= del1.Gen || del2.Ino == del1.Ino {
		t.Fatalf("after base unlink+reopen+recreate: before=%+v after=%+v", del1, del2)
	}

	// 3. Restore increments Gen so base file doesn't alias local file's cache.
	if err := f.Restore("/del.txt"); err != nil {
		t.Fatal(err)
	}
	del3, _ := f.Stat("/del.txt")
	if del3.Gen <= del2.Gen {
		t.Fatalf("after Restore(/del.txt): Gen=%d, want > %d", del3.Gen, del2.Gen)
	}

	// 4. Rename replacing an existing file increments Gen at destination.
	srcBefore, _ := f.Stat("/src.txt")
	dstBefore, _ := f.Stat("/dst.txt")
	if err := f.Rename("/src.txt", "/dst.txt"); err != nil {
		t.Fatal(err)
	}
	dstAfter, _ := f.Stat("/dst.txt")
	if dstAfter.Ino != srcBefore.Ino {
		t.Fatalf("Rename replacement did not keep src Ino: got %d want %d", dstAfter.Ino, srcBefore.Ino)
	}
	if dstAfter.Gen <= max(srcBefore.Gen, dstBefore.Gen) {
		t.Fatalf("Rename replacement Gen = %d, want > max(%d, %d)", dstAfter.Gen, srcBefore.Gen, dstBefore.Gen)
	}

	// 5. Rebase bumps Gen for changed base files and kind changes, keeps untouched entries stable.
	if err := f.WriteFile("/edit.txt", []byte("mine"), ModeFile); err != nil {
		t.Fatal(err)
	}
	keepBefore, _ := f.Stat("/keep.txt")
	updBefore, _ := f.Stat("/update.txt")
	editBefore, _ := f.Stat("/edit.txt")
	if err := f.Mkdir("/kindflip"); err != nil {
		t.Fatal(err)
	}
	kfBefore, _ := f.Stat("/kindflip")

	base2 := newBase(t, content, "c2", map[string]baseFile{
		"/keep.txt":   {content: "same"},
		"/update.txt": {content: "v2"},
		"/edit.txt":   {content: "e1"},
		"/del.txt":    {content: "d1"},
		"/dir/f.txt":  {content: "f1"},
		"/dst.txt":    {content: "dst"},
		"/src.txt":    {content: "src"},
		"/kindflip":   {content: "now-a-file"},
	})
	if _, err := f.Rebase(context.Background(), base2, func(ctx context.Context, c MergeCase) (MergeResult, error) {
		return MergeResult{Theirs: true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	keepAfter, _ := f.Stat("/keep.txt")
	updAfter, _ := f.Stat("/update.txt")
	editAfter, _ := f.Stat("/edit.txt")
	kfAfter, _ := f.Stat("/kindflip")

	if keepAfter.Ino != keepBefore.Ino || keepAfter.Gen != keepBefore.Gen {
		t.Fatalf("untouched base /keep.txt changed: before=%+v after=%+v", keepBefore, keepAfter)
	}
	if updAfter.Gen <= updBefore.Gen {
		t.Fatalf("updated base /update.txt Gen did not bump: before=%d after=%d", updBefore.Gen, updAfter.Gen)
	}
	if editAfter.Ino != editBefore.Ino || editAfter.Gen != editBefore.Gen {
		t.Fatalf("untouched local /edit.txt changed: before=%+v after=%+v", editBefore, editAfter)
	}
	if kfAfter.Kind != KindFile || kfAfter.Gen <= kfBefore.Gen {
		t.Fatalf("kind-flipped /kindflip: before=%+v after=%+v", kfBefore, kfAfter)
	}

	// 6. Switch bumps Gen on switched diff entries and keeps kept entries stable.
	if err := f.WriteFile("/build.out", []byte("bin"), ModeFile); err != nil {
		t.Fatal(err)
	}
	keptOutBefore, _ := f.Stat("/build.out")
	expect, err := f.Edits()
	if err != nil {
		t.Fatal(err)
	}
	hNew := content.put([]byte("switched-content"))
	if _, err := f.Switch(base2, map[string]*BaseEntry{
		"/keep.txt": {Path: "/keep.txt", Kind: KindFile, Mode: ModeFile, Size: 16, ContentHash: hNew},
	}, []string{"/build.out"}, expect); err != nil {
		t.Fatal(err)
	}
	keepSwitched, _ := f.Stat("/keep.txt")
	keptOutAfter, _ := f.Stat("/build.out")
	if keepSwitched.Gen <= keepAfter.Gen {
		t.Fatalf("Switch /keep.txt Gen = %d, want > %d", keepSwitched.Gen, keepAfter.Gen)
	}
	if keptOutAfter.Ino != keptOutBefore.Ino || keptOutAfter.Gen != keptOutBefore.Gen {
		t.Fatalf("Switch kept /build.out changed: before=%+v after=%+v", keptOutBefore, keptOutAfter)
	}
}

func TestLegacyJournalWithoutInoGenOpensSeamlessly(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", map[string]baseFile{
		"/base.txt": {content: "base"},
		"/gone.txt": {content: "gone"},
	})
	dir := t.TempDir()
	filesPath := filepath.Join(dir, filesDir)
	if err := os.MkdirAll(filesPath, 0o700); err != nil {
		t.Fatal(err)
	}
	localName := "0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(filepath.Join(filesPath, localName), []byte("legacy-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Legacy index JSON with no next_ino, no i (Ino), no g (Gen), no bo (BaseOrigin).
	legacyIndex := `{"snapshot":true,"base":"c1","set":{"/dir":{"k":"dir"},"/dir/old.txt":{"k":"file","m":33188,"l":"` + localName + `"}}}` + "\n" +
		`{"set":{"/gone.txt":{"k":"whiteout"},"/ln":{"k":"symlink","m":40960,"t":"base.txt"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, journalName), []byte(legacyIndex), 0o600); err != nil {
		t.Fatal(err)
	}

	f := openFS(t, dir, base, content)
	seen := map[uint64]string{}
	for _, p := range []string{"/base.txt", "/dir", "/dir/old.txt", "/ln"} {
		st, err := f.Stat(p)
		if err != nil {
			t.Fatalf("Stat(%s): %v", p, err)
		}
		if st.Ino < 2 || st.Gen < 1 {
			t.Fatalf("legacy %s got invalid Ino=%d Gen=%d", p, st.Ino, st.Gen)
		}
		if prev, dup := seen[st.Ino]; dup {
			t.Fatalf("legacy collision between %s and %s on Ino %d", prev, p, st.Ino)
		}
		seen[st.Ino] = p
	}
	// Verify newly created file gets monotonic Ino distinct from legacy ones and persists next_ino.
	if err := f.WriteFile("/dir/new.txt", []byte("new"), ModeFile); err != nil {
		t.Fatal(err)
	}
	newSt, err := f.Stat("/dir/new.txt")
	if err != nil {
		t.Fatal(err)
	}
	if prev, dup := seen[newSt.Ino]; dup {
		t.Fatalf("new file collided with legacy %s on Ino %d", prev, newSt.Ino)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Check that new delta record wrote next_ino.
	raw, err := os.ReadFile(filepath.Join(dir, journalName))
	if err != nil {
		t.Fatal(err)
	}
	var lastRec record
	for _, line := range splitNonEmptyLines(raw) {
		if err := json.Unmarshal(line, &lastRec); err != nil {
			t.Fatalf("unmarshal journal line %q: %v", line, err)
		}
	}
	if lastRec.NextIno <= newSt.Ino {
		t.Fatalf("persisted NextIno = %d, want > %d", lastRec.NextIno, newSt.Ino)
	}

	// Reopen again after mutating another file: backfilled legacy Inos MUST NOT drift!
	f2 := openFS(t, dir, base, content)
	for ino, p := range seen {
		st, err := f2.Stat(p)
		if err != nil {
			t.Fatalf("post-mutate reopened Stat(%s): %v", p, err)
		}
		if st.Ino != ino {
			t.Fatalf("legacy %s Ino drifted across remount: got %d, want %d", p, st.Ino, ino)
		}
	}
	if st, err := f2.Stat("/dir/new.txt"); err != nil || st.Ino != newSt.Ino {
		t.Fatalf("reopened /dir/new.txt Ino = %d, want %d (err=%v)", st.Ino, newSt.Ino, err)
	}
}

func splitNonEmptyLines(data []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			if i > start {
				out = append(out, data[start:i])
			}
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}

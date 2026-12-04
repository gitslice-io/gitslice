package lazyfs

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

func TestChangeJournalTracksAllMutationOps(t *testing.T) {
	content := newMemContent()
	base1 := newBase(t, content, "c1", map[string]baseFile{
		"/base.txt": {content: "hello world"},
		"/rm.txt":   {content: "remove me"},
	})
	f := openFS(t, t.TempDir(), base1, content)
	ctx := context.Background()

	if seq := f.JournalSeq(); seq != 0 {
		t.Fatalf("initial JournalSeq = %d, want 0", seq)
	}
	if log := f.ChangesSince(0); log.CurrentSeq != 0 || log.Truncated || len(log.Events) != 0 {
		t.Fatalf("initial ChangesSince(0) = %+v", log)
	}

	// Failed mutations must not advance the journal.
	_ = f.Unlink("/does-not-exist")
	_ = f.Rmdir("/base.txt")
	if seq := f.JournalSeq(); seq != 0 {
		t.Fatalf("failed ops advanced JournalSeq to %d", seq)
	}

	// Perform every tracked mutation kind.
	if err := f.Mkdir("/dir"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/dir/a.txt", []byte("v1"), ModeFile); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/dir/a.txt", []byte("v2"), ModeFile); err != nil {
		t.Fatal(err)
	}
	f.RecordWrite("/dir/a.txt")
	if _, err := f.CreateEmptyWritable(ctx, "/dir/b.txt", ModeFile, true, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Symlink("a.txt", "/dir/ln"); err != nil {
		t.Fatal(err)
	}
	if err := f.Chmod("/dir/a.txt", ModeExecutable); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(ctx, "/dir/a.txt", 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Rename("/dir/b.txt", "/dir/b2.txt"); err != nil {
		t.Fatal(err)
	}
	if err := f.Unlink("/dir/ln"); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir("/empty"); err != nil {
		t.Fatal(err)
	}
	if err := f.Rmdir("/empty"); err != nil {
		t.Fatal(err)
	}
	if err := f.Unlink("/rm.txt"); err != nil {
		t.Fatal(err)
	}
	if err := f.Restore("/rm.txt"); err != nil {
		t.Fatal(err)
	}

	base2 := newBase(t, content, "c2", map[string]baseFile{
		"/base.txt": {content: "hello world v2"},
		"/rm.txt":   {content: "remove me"},
	})
	if _, err := f.Rebase(ctx, base2, nil); err != nil {
		t.Fatal(err)
	}
	expect, err := f.Edits()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Switch(base2, map[string]*BaseEntry{"/rm.txt": nil}, nil, expect); err != nil {
		t.Fatal(err)
	}

	log := f.ChangesSince(0)
	if log.Truncated {
		t.Fatalf("unexpected Truncated on small change log: %+v", log)
	}
	if log.CurrentSeq != f.JournalSeq() || log.CurrentSeq != uint64(len(log.Events)) {
		t.Fatalf("CurrentSeq=%d JournalSeq=%d len=%d", log.CurrentSeq, f.JournalSeq(), len(log.Events))
	}

	seenOps := map[string]bool{}
	var renameEv *ChangeEvent
	for i, ev := range log.Events {
		if ev.Seq != uint64(i+1) {
			t.Fatalf("event[%d].Seq = %d, want %d", i, ev.Seq, i+1)
		}
		if ev.Time.IsZero() {
			t.Fatalf("event[%d] has zero timestamp", i)
		}
		seenOps[ev.Op] = true
		if ev.Op == "rename" {
			e := ev
			renameEv = &e
		}
	}
	wantOps := []string{"create", "write", "mkdir", "symlink", "unlink", "rmdir", "rename", "chmod", "truncate", "restore", "rebase", "switch"}
	for _, op := range wantOps {
		if !seenOps[op] {
			t.Fatalf("missing expected op %q in change journal (got %v)", op, seenOps)
		}
	}
	if renameEv == nil || renameEv.OldPath != "/dir/b.txt" || renameEv.Path != "/dir/b2.txt" {
		t.Fatalf("unexpected rename event: %+v", renameEv)
	}

	// Verify JSON serialization schema.
	raw, err := json.Marshal(log)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ChangeLog
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.CurrentSeq != log.CurrentSeq || len(decoded.Events) != len(log.Events) {
		t.Fatalf("JSON round-trip mismatch: got %+v", decoded)
	}
}

func TestChangeJournalRingBufferWrapAndTruncation(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", nil)
	f, err := Open(t.TempDir(), base, content, Options{
		NoSync:                true,
		ChangeJournalCapacity: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// Ahead-of-current cursor on empty journal sets Truncated.
	if cl := f.ChangesSince(5); !cl.Truncated || cl.CurrentSeq != 0 || len(cl.Events) != 0 {
		t.Fatalf("ChangesSince(5) on empty = %+v", cl)
	}

	// Record 3 events (under capacity 4).
	for i := 1; i <= 3; i++ {
		f.RecordWrite(fmt.Sprintf("/f%d", i))
	}
	cl := f.ChangesSince(0)
	if cl.Truncated || cl.CurrentSeq != 3 || len(cl.Events) != 3 {
		t.Fatalf("ChangesSince(0) under cap = %+v", cl)
	}
	if cl2 := f.ChangesSince(2); cl2.Truncated || len(cl2.Events) != 1 || cl2.Events[0].Seq != 3 {
		t.Fatalf("ChangesSince(2) = %+v", cl2)
	}
	if cl3 := f.ChangesSince(3); cl3.Truncated || len(cl3.Events) != 0 {
		t.Fatalf("ChangesSince(3) = %+v", cl3)
	}
	if clAhead := f.ChangesSince(99); !clAhead.Truncated || len(clAhead.Events) != 0 || clAhead.CurrentSeq != 3 {
		t.Fatalf("ChangesSince(99) = %+v", clAhead)
	}

	// Record 4 more events (total 7); ring buffer retains [4, 5, 6, 7].
	for i := 4; i <= 7; i++ {
		f.RecordWrite(fmt.Sprintf("/f%d", i))
	}
	// since=2 missed seq 3 -> Truncated=true, still returns [4,5,6,7].
	clTrunc := f.ChangesSince(2)
	if !clTrunc.Truncated || clTrunc.CurrentSeq != 7 || len(clTrunc.Events) != 4 || clTrunc.Events[0].Seq != 4 || clTrunc.Events[3].Seq != 7 {
		t.Fatalf("ChangesSince(2) after wrap = %+v", clTrunc)
	}
	// since=3 wants seq 4..7 -> exact boundary, NOT truncated!
	clExact := f.ChangesSince(3)
	if clExact.Truncated || clExact.CurrentSeq != 7 || len(clExact.Events) != 4 || clExact.Events[0].Seq != 4 {
		t.Fatalf("ChangesSince(3) exact boundary = %+v", clExact)
	}
	// since=5 -> [6, 7], NOT truncated.
	clMid := f.ChangesSince(5)
	if clMid.Truncated || len(clMid.Events) != 2 || clMid.Events[0].Seq != 6 || clMid.Events[1].Seq != 7 {
		t.Fatalf("ChangesSince(5) = %+v", clMid)
	}

	// Large batch exceeding capacity advances seq cleanly and marks truncated for old cursors.
	base2Files := map[string]baseFile{}
	for i := 0; i < 20; i++ {
		base2Files[fmt.Sprintf("/b%02d.txt", i)] = baseFile{content: "x"}
	}
	base2 := newBase(t, content, "c2", base2Files)
	if _, err := f.Rebase(context.Background(), base2, nil); err != nil {
		t.Fatal(err)
	}
	clAfterBig := f.ChangesSince(7)
	if !clAfterBig.Truncated || clAfterBig.CurrentSeq != 27 || len(clAfterBig.Events) != 4 {
		t.Fatalf("ChangesSince(7) after 20-file rebase = %+v", clAfterBig)
	}
}

func TestChangeJournalConcurrentAccess(t *testing.T) {
	content := newMemContent()
	base := newBase(t, content, "c1", nil)
	f, err := Open(t.TempDir(), base, content, Options{
		NoSync:                true,
		ChangeJournalCapacity: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				f.RecordWrite(fmt.Sprintf("/g%d/f%d", id, i))
				_ = f.JournalSeq()
				_ = f.ChangesSince(uint64(i))
			}
		}(g)
	}
	wg.Wait()
	if got := f.JournalSeq(); got != 400 {
		t.Fatalf("JournalSeq = %d, want 400", got)
	}
}

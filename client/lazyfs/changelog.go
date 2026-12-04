package lazyfs

import (
	"sync"
	"time"
)

// DefaultChangeJournalCapacity is the default ring buffer size for the
// in-memory change journal when Options.ChangeJournalCapacity <= 0.
const DefaultChangeJournalCapacity = 4096

// ChangeEvent records a single filesystem mutation with a monotonic sequence
// number.
type ChangeEvent struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Op      string    `json:"op"` // create, write, mkdir, symlink, unlink, rmdir, rename, chmod, truncate, restore, rebase, switch
	Path    string    `json:"path"`
	OldPath string    `json:"old_path,omitempty"`
}

// ChangeLog is the result of ChangesSince.
type ChangeLog struct {
	CurrentSeq uint64        `json:"current_seq"`
	Truncated  bool          `json:"truncated,omitempty"`
	Events     []ChangeEvent `json:"events,omitempty"`
}

type changeJournal struct {
	mu    sync.Mutex
	buf   []ChangeEvent
	seq   uint64
	head  int // index of oldest entry when count > 0
	count int
}

func newChangeJournal(capacity int) *changeJournal {
	if capacity <= 0 {
		capacity = DefaultChangeJournalCapacity
	}
	return &changeJournal{
		buf: make([]ChangeEvent, capacity),
	}
}

func (j *changeJournal) currentSeq() uint64 {
	j.mu.Lock()
	seq := j.seq
	j.mu.Unlock()
	return seq
}

func (j *changeJournal) record(op, p, oldPath string) {
	now := time.Now().UTC()
	j.mu.Lock()
	j.appendLocked(ChangeEvent{
		Time:    now,
		Op:      op,
		Path:    p,
		OldPath: oldPath,
	})
	j.mu.Unlock()
}

func (j *changeJournal) recordBatch(op string, paths []string) {
	now := time.Now().UTC()
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(paths) == 0 {
		j.appendLocked(ChangeEvent{
			Time: now,
			Op:   op,
			Path: "/",
		})
		return
	}
	capN := len(j.buf)
	if len(paths) > capN {
		// Advance sequence for overflowed events in O(1) and retain only the
		// newest capN events so large rebases/switches do not spin.
		skipped := len(paths) - capN
		j.seq += uint64(skipped)
		j.head = 0
		j.count = 0
		paths = paths[skipped:]
	}
	for _, p := range paths {
		j.appendLocked(ChangeEvent{
			Time: now,
			Op:   op,
			Path: p,
		})
	}
}

func (j *changeJournal) appendLocked(ev ChangeEvent) {
	j.seq++
	ev.Seq = j.seq
	capN := len(j.buf)
	if j.count < capN {
		idx := (j.head + j.count) % capN
		j.buf[idx] = ev
		j.count++
	} else {
		j.buf[j.head] = ev
		j.head = (j.head + 1) % capN
	}
}

func (j *changeJournal) since(since uint64) ChangeLog {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.seq == 0 {
		return ChangeLog{
			CurrentSeq: 0,
			Truncated:  since > 0,
		}
	}
	if since > j.seq {
		// Caller's cursor is ahead of the current journal (e.g. after remount).
		return ChangeLog{
			CurrentSeq: j.seq,
			Truncated:  true,
		}
	}
	if since == j.seq {
		return ChangeLog{
			CurrentSeq: j.seq,
		}
	}
	oldestSeq := j.buf[j.head].Seq
	truncated := oldestSeq > 1 && since < oldestSeq-1
	var events []ChangeEvent
	capN := len(j.buf)
	if since < oldestSeq {
		events = make([]ChangeEvent, j.count)
		for i := 0; i < j.count; i++ {
			events[i] = j.buf[(j.head+i)%capN]
		}
	} else {
		startOffset := int(since - oldestSeq + 1)
		n := j.count - startOffset
		if n > 0 {
			events = make([]ChangeEvent, n)
			for i := 0; i < n; i++ {
				events[i] = j.buf[(j.head+startOffset+i)%capN]
			}
		}
	}
	return ChangeLog{
		CurrentSeq: j.seq,
		Truncated:  truncated,
		Events:     events,
	}
}

// JournalSeq returns the current monotonic change journal sequence number.
func (f *FS) JournalSeq() uint64 {
	return f.changes.currentSeq()
}

// ChangesSince returns all mutation events with Seq > since. Truncated is set
// when events between since and the oldest retained event were evicted (or
// since is ahead of the current sequence).
func (f *FS) ChangesSince(since uint64) ChangeLog {
	return f.changes.since(since)
}

// RecordWrite records an in-place write event for p in the in-memory change
// journal. FUSE/NFS adapters may call this when flushing writes to already
// materialized local files.
func (f *FS) RecordWrite(p string) {
	clean, err := cleanPath(p)
	if err != nil {
		return
	}
	f.changes.record("write", clean, "")
}

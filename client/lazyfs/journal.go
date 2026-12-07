package lazyfs

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type compactPlan struct {
	dirRoot *os.Root
	base    string
	entries map[string]*localEntry
	nextIno uint64
	epoch   uint64
	hook    func(point string)
}

func validateRecordSet(set map[string]*localEntry) error {
	for p, entry := range set {
		clean, err := cleanWritablePath(p)
		if err != nil {
			return err
		}
		if clean == "/" || clean != p {
			return fmt.Errorf("lazyfs: invalid journal path %q: %w", p, fs.ErrInvalid)
		}
		if entry == nil {
			continue
		}
		if entry.Ino == RootIno {
			return fmt.Errorf("lazyfs: invalid root inode on %s: %w", p, fs.ErrInvalid)
		}
		if entry.Kind == entryFile && !isValidLocalName(entry.Local) {
			return fmt.Errorf("lazyfs: invalid local content name %q for %s: %w", entry.Local, p, fs.ErrInvalid)
		}
		if entry.BaseOrigin != "" {
			if entry.Kind != entryDir {
				return fmt.Errorf("lazyfs: base origin %q on non-dir %s: %w", entry.BaseOrigin, p, fs.ErrInvalid)
			}
			boClean, err := cleanWritablePath(entry.BaseOrigin)
			if err != nil || boClean == "/" || boClean != entry.BaseOrigin {
				return fmt.Errorf("lazyfs: invalid base origin %q for %s: %w", entry.BaseOrigin, p, fs.ErrInvalid)
			}
		}
	}
	return nil
}

// replay applies the journal and truncates it after its last complete record.
func (f *FS) replay() (string, int, error) {
	jInfo, err := f.dirRoot.Lstat(journalName)
	if errors.Is(err, fs.ErrNotExist) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	if !jInfo.Mode().IsRegular() {
		return "", 0, fmt.Errorf("lazyfs: %s/%s is not a regular file: %w", f.dir, journalName, fs.ErrInvalid)
	}
	file, err := f.dirRoot.OpenFile(journalName, os.O_RDWR, 0o600)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var good int64
	base := ""
	records := 0
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			break // a record without its newline was cut short
		}
		var rec record
		if json.Unmarshal(line, &rec) != nil {
			break
		}
		if err := validateRecordSet(rec.Set); err != nil {
			return "", 0, err
		}
		if rec.NextIno > 0 {
			f.inodes.advanceNextIno(rec.NextIno)
		}
		if rec.Snapshot {
			base = rec.Base
			f.reset(rec.Set)
		} else {
			for p, entry := range rec.Set {
				f.setLocked(p, entry)
			}
		}
		records++
		good += int64(len(line))
	}
	if err := file.Truncate(good); err != nil {
		return "", 0, err
	}
	return base, records, nil
}

// commitLocked journals a batch of changes, then applies it. When the journal
// crosses the runtime compaction threshold it returns a compactPlan that the
// caller runs via afterMutation AFTER releasing f.mu.Lock(), keeping snapshot
// marshaling, temp-file write, and fsync off the lock.
func (f *FS) commitLocked(set map[string]*localEntry) (*compactPlan, error) {
	if len(set) == 0 {
		return nil, nil
	}
	if f.dirRoot == nil {
		return nil, fs.ErrClosed
	}
	if f.journal == nil {
		j, err := f.dirRoot.OpenFile(journalName, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		f.journal = j
	}
	line, err := json.Marshal(record{NextIno: f.inodes.NextIno(), Set: set})
	if err != nil {
		return nil, err
	}
	line = append(line, '\n')
	if err := f.at("journal-half"); err != nil {
		_, _ = f.journal.Write(line[:len(line)/2])
		return nil, err
	}
	if _, err := f.journal.Write(line); err != nil {
		return nil, err
	}
	if !f.opts.NoSync {
		if err := f.journal.Sync(); err != nil {
			return nil, err
		}
	}
	if err := f.at("journal-written"); err != nil {
		return nil, err
	}
	if f.compacting {
		f.compactionTail = append(f.compactionTail, append([]byte(nil), line...))
	}
	for p, entry := range set {
		f.setLocked(p, entry)
	}
	f.records++
	if f.records >= compactAfter && f.records >= len(f.entries)*2 && !f.compacting && !f.closing && f.dirRoot != nil {
		snap := make(map[string]*localEntry, len(f.entries))
		for p, entry := range f.entries {
			cp := *entry
			snap[p] = &cp
		}
		f.compacting = true
		f.compactionTail = nil
		f.compactWG.Add(1)
		return &compactPlan{
			dirRoot: f.dirRoot,
			base:    f.base.CommitID(),
			entries: snap,
			nextIno: f.inodes.NextIno(),
			epoch:   f.compactEpoch,
			hook:    f.compactHook,
		}, nil
	}
	return nil, nil
}

// afterMutation runs post-commit disk work (unlinking replaced local files and
// running unlocked runtime journal compaction) strictly outside f.mu.Lock().
func (f *FS) afterMutation(plan *compactPlan, garbage []string, checkAppliedHook bool) {
	if checkAppliedHook || len(garbage) > 0 {
		if f.at("applied") == nil && len(garbage) > 0 {
			f.mu.RLock()
			filesRoot := f.filesRoot
			f.mu.RUnlock()
			if filesRoot != nil {
				for _, name := range garbage {
					_ = filesRoot.Remove(name)
				}
			}
		}
	}
	if plan != nil {
		f.runCompaction(plan)
	}
}

// runCompaction executes a runtime snapshot compaction whose marshaling,
// temp-file write, and fsync all run outside f.mu.Lock(). Any concurrent delta
// records committed while staging are captured in f.compactionTail and appended
// to the snapshot temp file before atomic rename so no write is ever lost.
func (f *FS) runCompaction(plan *compactPlan) {
	defer f.compactWG.Done()

	tmpName, err := f.stageSnapshot(plan.dirRoot, plan.base, plan.entries, plan.nextIno, plan.hook)

	f.mu.Lock()
	if err != nil || f.closing || f.dirRoot == nil || f.compactEpoch != plan.epoch {
		if tmpName != "" && plan.dirRoot != nil {
			_ = plan.dirRoot.Remove(tmpName)
		}
		if f.compactEpoch == plan.epoch {
			f.compacting = false
			f.compactionTail = nil
		}
		f.mu.Unlock()
		return
	}
	tail := f.compactionTail
	committed, _ := f.commitSnapshotLocked(tmpName, tail)
	f.compacting = false
	f.compactionTail = nil
	f.mu.Unlock()

	if committed && !f.opts.NoSync {
		_ = syncFile(f.dir)
	}
}

// writeSnapshot replaces the journal, atomically, with one record holding the
// whole layer over base.
func (f *FS) writeSnapshot(base string) error {
	_, err := f.writeSnapshotEntries(base, f.entries)
	return err
}

// stageSnapshot marshals a snapshot record and writes+fsyncs it to a unique
// temporary file under dirRoot. Safe to invoke without holding f.mu.
func (f *FS) stageSnapshot(dirRoot *os.Root, base string, entries map[string]*localEntry, nextIno uint64, hook func(point string)) (string, error) {
	if dirRoot == nil {
		return "", fs.ErrClosed
	}
	line, err := json.Marshal(record{Snapshot: true, Base: base, NextIno: nextIno, Set: entries})
	if err != nil {
		return "", err
	}
	suffix, err := newLocalName()
	if err != nil {
		return "", err
	}
	tmpName := journalName + "." + suffix + ".tmp"
	tmpFile, err := dirRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := tmpFile.Write(append(line, '\n')); err != nil {
		_ = tmpFile.Close()
		_ = dirRoot.Remove(tmpName)
		return "", err
	}
	if !f.opts.NoSync {
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			_ = dirRoot.Remove(tmpName)
			return "", err
		}
	}
	if err := tmpFile.Close(); err != nil {
		_ = dirRoot.Remove(tmpName)
		return "", err
	}
	if hook != nil {
		hook("after-stage")
	}
	return tmpName, nil
}

// commitSnapshotLocked appends any concurrent tail records to a staged
// snapshot temp file and atomically renames it over journalName while holding
// f.mu.Lock().
func (f *FS) commitSnapshotLocked(tmpName string, tail [][]byte) (committed bool, err error) {
	if len(tail) > 0 {
		tf, err := f.dirRoot.OpenFile(tmpName, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			_ = f.dirRoot.Remove(tmpName)
			return false, err
		}
		for _, delta := range tail {
			if _, err := tf.Write(delta); err != nil {
				_ = tf.Close()
				_ = f.dirRoot.Remove(tmpName)
				return false, err
			}
		}
		if !f.opts.NoSync {
			if err := tf.Sync(); err != nil {
				_ = tf.Close()
				_ = f.dirRoot.Remove(tmpName)
				return false, err
			}
		}
		if err := tf.Close(); err != nil {
			_ = f.dirRoot.Remove(tmpName)
			return false, err
		}
	}
	if err := f.at("snapshot-before-rename"); err != nil {
		_ = f.dirRoot.Remove(tmpName)
		return false, err
	}
	if err := verifyRealDir(f.dir); err != nil {
		_ = f.dirRoot.Remove(tmpName)
		return false, err
	}
	oldJournal := f.journal
	if runtime.GOOS == "windows" && oldJournal != nil {
		// Windows cannot rename over an open file; close first and reopen on failure.
		_ = oldJournal.Close()
		oldJournal = nil
		f.journal = nil
	}
	if err := os.Rename(filepath.Join(f.dir, tmpName), filepath.Join(f.dir, journalName)); err != nil {
		_ = f.dirRoot.Remove(tmpName)
		if runtime.GOOS == "windows" && f.journal == nil {
			f.journal, _ = f.dirRoot.OpenFile(journalName, os.O_WRONLY|os.O_APPEND, 0o600)
		}
		return false, err
	}
	committed = true
	f.records = 1 + len(tail)
	var postErr error
	if err := f.at("snapshot-after-rename"); err != nil {
		postErr = err
	}
	newJournal, openErr := f.dirRoot.OpenFile(journalName, os.O_WRONLY|os.O_APPEND, 0o600)
	if openErr == nil {
		f.journal = newJournal
		if oldJournal != nil {
			_ = oldJournal.Close()
		}
	} else {
		if oldJournal != nil {
			_ = oldJournal.Close()
		}
		f.journal = nil
		if postErr == nil {
			postErr = openErr
		}
	}
	return committed, postErr
}

// writeSnapshotEntries atomically replaces the journal with a snapshot of
// entries over base. committed reports whether os.Rename succeeded (meaning
// the new snapshot is now authoritative on disk and callers must not roll back
// in-memory state). The existing journal fd stays open until os.Rename
// succeeds on Unix so a pre-rename failure never leaves f.journal nil.
func (f *FS) writeSnapshotEntries(base string, entries map[string]*localEntry) (committed bool, err error) {
	tmpName, err := f.stageSnapshot(f.dirRoot, base, entries, f.inodes.NextIno(), nil)
	if err != nil {
		return false, err
	}
	committed, postErr := f.commitSnapshotLocked(tmpName, nil)
	if !committed {
		return false, postErr
	}
	if !f.opts.NoSync {
		if syncErr := syncFile(f.dir); syncErr != nil && postErr == nil {
			postErr = syncErr
		}
	}
	return committed, postErr
}

func syncFile(p string) error {
	file, err := os.Open(p)
	if err != nil {
		return err
	}
	defer file.Close()
	if runtime.GOOS == "windows" {
		if info, statErr := file.Stat(); statErr == nil && info.IsDir() {
			return nil
		}
	}
	return file.Sync()
}

// collectGarbage deletes local content files no entry refers to (left by an
// operation a crash interrupted, or by one that replaced them) as well as any
// leftover snapshot temporary files.
func (f *FS) collectGarbage() error {
	used := map[string]bool{}
	for _, entry := range f.entries {
		if entry.Kind == entryFile {
			used[entry.Local] = true
		}
	}
	dirFile, err := f.filesRoot.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	names, err := dirFile.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !used[name.Name()] {
			_ = f.filesRoot.Remove(name.Name())
		}
	}
	// Also sweep any leftover snapshot temp files from an interrupted compaction.
	if rootDir, err := f.dirRoot.Open("."); err == nil {
		if entries, err := rootDir.ReadDir(-1); err == nil {
			for _, e := range entries {
				n := e.Name()
				if strings.HasPrefix(n, journalName+".") && strings.HasSuffix(n, ".tmp") {
					_ = f.dirRoot.Remove(n)
				}
			}
		}
		_ = rootDir.Close()
	}
	return nil
}

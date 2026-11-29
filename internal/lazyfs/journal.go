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
)

func validateRecordSet(set map[string]*localEntry) error {
	for p, entry := range set {
		clean, err := cleanWritablePath(p)
		if err != nil {
			return err
		}
		if clean == "/" || clean != p {
			return fmt.Errorf("lazyfs: invalid journal path %q: %w", p, fs.ErrInvalid)
		}
		if entry != nil && entry.Kind == entryFile && !isValidLocalName(entry.Local) {
			return fmt.Errorf("lazyfs: invalid local content name %q for %s: %w", entry.Local, p, fs.ErrInvalid)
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

// commitLocked journals a batch of changes, then applies it.
func (f *FS) commitLocked(set map[string]*localEntry) error {
	if len(set) == 0 {
		return nil
	}
	if f.journal == nil {
		j, err := f.dirRoot.OpenFile(journalName, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		f.journal = j
	}
	line, err := json.Marshal(record{Set: set})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if err := f.at("journal-half"); err != nil {
		_, _ = f.journal.Write(line[:len(line)/2])
		return err
	}
	if _, err := f.journal.Write(line); err != nil {
		return err
	}
	if !f.opts.NoSync {
		if err := f.journal.Sync(); err != nil {
			return err
		}
	}
	if err := f.at("journal-written"); err != nil {
		return err
	}
	for p, entry := range set {
		f.setLocked(p, entry)
	}
	f.records++
	if f.records >= compactAfter && f.records >= len(f.entries)*2 {
		// Best-effort runtime compaction: the delta record is already durably
		// appended and applied in memory, so a compaction error leaves the
		// journal intact and usable.
		_ = f.writeSnapshot(f.base.CommitID())
	}
	return nil
}

// writeSnapshot replaces the journal, atomically, with one record holding the
// whole layer over base.
func (f *FS) writeSnapshot(base string) error {
	_, err := f.writeSnapshotEntries(base, f.entries)
	return err
}

// writeSnapshotEntries atomically replaces the journal with a snapshot of
// entries over base. committed reports whether os.Rename succeeded (meaning
// the new snapshot is now authoritative on disk and callers must not roll back
// in-memory state). The existing journal fd stays open until os.Rename
// succeeds on Unix so a pre-rename failure never leaves f.journal nil.
func (f *FS) writeSnapshotEntries(base string, entries map[string]*localEntry) (committed bool, err error) {
	line, err := json.Marshal(record{Snapshot: true, Base: base, Set: entries})
	if err != nil {
		return false, err
	}
	tmpName := journalName + ".tmp"
	_ = f.dirRoot.Remove(tmpName)
	tmpFile, err := f.dirRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	if _, err := tmpFile.Write(append(line, '\n')); err != nil {
		_ = tmpFile.Close()
		_ = f.dirRoot.Remove(tmpName)
		return false, err
	}
	if !f.opts.NoSync {
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			_ = f.dirRoot.Remove(tmpName)
			return false, err
		}
	}
	if err := tmpFile.Close(); err != nil {
		_ = f.dirRoot.Remove(tmpName)
		return false, err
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
	f.records = 1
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
	return file.Sync()
}

// collectGarbage deletes local content files no entry refers to: left by an
// operation a crash interrupted, or by one that replaced them.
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
	return nil
}

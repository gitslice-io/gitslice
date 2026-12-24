//go:build linux || darwin

package mountd

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

// PopulateReplyBaseFiles fills reply.BaseFilesDigest and reply.BaseFiles for edited paths.
func PopulateReplyBaseFiles(reply *ControlReply, manifest *lazyfs.Manifest, digest string, edits []lazyfs.Edit) {
	populateReplyBaseFilesForRecord(Record{}, reply, manifest, digest, edits)
}

func populateReplyBaseFilesForRecord(rec Record, reply *ControlReply, manifest *lazyfs.Manifest, digest string, vfsEdits []lazyfs.Edit) {
	reply.BaseFilesDigest = digest
	if manifest == nil || len(vfsEdits) == 0 {
		return
	}
	baseFiles := make(map[string]BaseFile, len(vfsEdits))
	for _, edit := range vfsEdits {
		if entry, ok := manifest.Lookup(edit.Path); ok && entry.Kind != lazyfs.KindDir {
			globalPath := rec.VFSToGlobalPath(entry.Path)
			baseFiles[globalPath] = BaseFile{
				Path:        globalPath,
				RelPath:     strings.TrimPrefix(entry.Path, "/"),
				ContentHash: entry.ContentHash,
				Mode:        entry.Mode,
				Size:        entry.Size,
			}
		}
	}
	if len(baseFiles) > 0 {
		reply.BaseFiles = baseFiles
	}
}

// SetExternalStatsProvider attaches an optional filesystem-layer stats source
// (such as fusefs) whose per-PID stats and in-flight operations are merged into
// Op: "top" replies.
func (w *AttachedWorkspace) SetExternalStatsProvider(p ExternalProcessStatsProvider) {
	w.metaMu.Lock()
	w.externalStats = p
	w.metaMu.Unlock()
}

func (w *AttachedWorkspace) externalStatsProvider() ExternalProcessStatsProvider {
	w.metaMu.RLock()
	p := w.externalStats
	w.metaMu.RUnlock()
	if p != nil {
		return p
	}
	if w.mounted != nil {
		if mp, ok := any(w.mounted).(ExternalProcessStatsProvider); ok {
			return mp
		}
	}
	return nil
}

// changeJournalProvider is the minimal interface checked on w.layer (or an
// injected provider) to serve Op: "changes" requests.
type changeJournalProvider interface {
	JournalSeq() uint64
	ChangesSince(since uint64) ChangeLog
}

// SetChangeJournal overrides the change journal provider used for Op: "changes"
// (primarily for tests or custom adapters; by default w.layer is queried).
func (w *AttachedWorkspace) SetChangeJournal(provider any) {
	w.metaMu.Lock()
	w.journal = provider
	w.metaMu.Unlock()
}

func (w *AttachedWorkspace) changesSince(since uint64) (ChangeLog, bool) {
	w.metaMu.RLock()
	provider := w.journal
	w.metaMu.RUnlock()
	if provider == nil && w.layer != nil {
		provider = w.layer
	}
	return queryChangeJournal(provider, since)
}

func convertLazyChangeLog(cl lazyfs.ChangeLog) ChangeLog {
	out := ChangeLog{
		CurrentSeq: cl.CurrentSeq,
		Truncated:  cl.Truncated,
	}
	if len(cl.Events) > 0 {
		out.Events = make([]ChangeEvent, len(cl.Events))
		for i, ev := range cl.Events {
			out.Events[i] = ChangeEvent{
				Seq:     ev.Seq,
				Time:    ev.Time,
				Op:      ev.Op,
				Path:    ev.Path,
				OldPath: ev.OldPath,
			}
		}
	}
	return out
}

// queryChangeJournal reads a change log directly from *lazyfs.FS (or a test
// provider implementing changeJournalProvider / compatible methods).
func queryChangeJournal(provider any, since uint64) (ChangeLog, bool) {
	if provider == nil {
		return ChangeLog{}, false
	}
	if fsLayer, ok := provider.(*lazyfs.FS); ok {
		if fsLayer == nil {
			return ChangeLog{}, false
		}
		return convertLazyChangeLog(fsLayer.ChangesSince(since)), true
	}
	if p, ok := provider.(changeJournalProvider); ok {
		return p.ChangesSince(since), true
	}
	val := reflect.ValueOf(provider)
	if !val.IsValid() || (val.Kind() == reflect.Ptr && val.IsNil()) {
		return ChangeLog{}, false
	}
	seqMethod := val.MethodByName("JournalSeq")
	if !seqMethod.IsValid() || seqMethod.Type().NumIn() != 0 || seqMethod.Type().NumOut() != 1 || seqMethod.Type().Out(0).Kind() != reflect.Uint64 {
		return ChangeLog{}, false
	}
	changesMethod := val.MethodByName("ChangesSince")
	if !changesMethod.IsValid() || changesMethod.Type().NumIn() != 1 || changesMethod.Type().In(0).Kind() != reflect.Uint64 || changesMethod.Type().NumOut() != 1 {
		return ChangeLog{}, false
	}
	res := changesMethod.Call([]reflect.Value{reflect.ValueOf(since)})[0]
	if res.Kind() == reflect.Ptr {
		if res.IsNil() {
			return ChangeLog{}, true
		}
		res = res.Elem()
	}
	if res.Kind() != reflect.Struct {
		return ChangeLog{}, false
	}
	out := ChangeLog{}
	if f := res.FieldByName("CurrentSeq"); f.IsValid() && f.Kind() == reflect.Uint64 {
		out.CurrentSeq = f.Uint()
	}
	if f := res.FieldByName("Truncated"); f.IsValid() && f.Kind() == reflect.Bool {
		out.Truncated = f.Bool()
	}
	if evs := res.FieldByName("Events"); evs.IsValid() && evs.Kind() == reflect.Slice && evs.Len() > 0 {
		out.Events = make([]ChangeEvent, 0, evs.Len())
		for i := 0; i < evs.Len(); i++ {
			elem := evs.Index(i)
			if elem.Kind() == reflect.Ptr {
				if elem.IsNil() {
					continue
				}
				elem = elem.Elem()
			}
			if elem.Kind() != reflect.Struct {
				continue
			}
			var ev ChangeEvent
			if f := elem.FieldByName("Seq"); f.IsValid() && f.Kind() == reflect.Uint64 {
				ev.Seq = f.Uint()
			}
			if f := elem.FieldByName("Time"); f.IsValid() {
				if t, ok := f.Interface().(time.Time); ok {
					ev.Time = t
				}
			}
			if f := elem.FieldByName("Op"); f.IsValid() && f.Kind() == reflect.String {
				ev.Op = f.String()
			}
			if f := elem.FieldByName("Path"); f.IsValid() && f.Kind() == reflect.String {
				ev.Path = f.String()
			}
			if f := elem.FieldByName("OldPath"); f.IsValid() && f.Kind() == reflect.String {
				ev.OldPath = f.String()
			}
			out.Events = append(out.Events, ev)
		}
	}
	return out, true
}

func (w *AttachedWorkspace) Handle(req ControlRequest) (reply ControlReply) {
	defer func() {
		if p := recover(); p != nil {
			reply.Error = fmt.Sprintf("internal error serving %s: %v", req.Op, p)
		}
	}()
	var stats mountStats
	backend := w.rec.Backend
	if w.mounted != nil {
		stats = w.mounted.Stats()
		if b := w.mounted.Backend(); b != "" {
			backend = b
		}
	}
	var files, bytes int64
	if w.fetcher != nil {
		files, bytes = w.fetcher.Stats()
	}
	var baseCommit string
	if w.layer != nil {
		baseCommit = w.layer.Base().CommitID()
	}
	reply = ControlReply{PID: os.Getpid(), Backend: backend, MountedAt: w.mountedAt.Format(time.RFC3339), Opens: stats.Opens, Fetches: stats.Fetches, FetchedFiles: files, FetchedBytes: bytes, Errors: stats.Errors, LastError: stats.LastError, BaseCommit: baseCommit}
	switch req.Op {
	case "rebase", "switch":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		if err := w.moveLayers(req, &reply); err != nil {
			reply.Error = err.Error()
		}
	case "edits":
		w.moveMu.RLock()
		base := w.layer.Base()
		rawEdits, err := w.layer.Edits()
		digest := w.cachedBaseDigest
		rec := w.rec
		if err == nil {
			reply.BaseCommit = base.CommitID()
			if rec.IsFlat() && len(rawEdits) > 0 {
				canonEdits := make([]lazyfs.Edit, len(rawEdits))
				for i, ed := range rawEdits {
					ed.Path = rec.VFSToGlobalPath(ed.Path)
					canonEdits[i] = ed
				}
				reply.Edits = canonEdits
			} else {
				reply.Edits = rawEdits
			}
			populateReplyBaseFilesForRecord(rec, &reply, base, digest, rawEdits)
		}
		w.moveMu.RUnlock()
		if err != nil {
			reply.Error = err.Error()
		}
	case "restore":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		w.moveMu.Lock()
		beforeRaw, _ := w.layer.Edits()
		beforeCount := countNonRedirectEdits(w.rec.Redirects, beforeRaw)
		restored := make([]string, 0, len(req.Paths))
		for _, p := range req.Paths {
			if err := w.layer.Restore(p); err != nil {
				reply.Error = err.Error()
				break
			}
			restored = append(restored, p)
		}
		afterRaw, _ := w.layer.Edits()
		afterCount := countNonRedirectEdits(w.rec.Redirects, afterRaw)
		if beforeCount > afterCount {
			reply.Changed = beforeCount - afterCount
		}
		w.moveMu.Unlock()
		if len(restored) > 0 {
			w.invalidatePaths(restored)
			if w.hasRedirects() {
				w.applyAllRedirects()
			}
		}
	case "redirect_apply":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		if err := w.handleRedirectApply(req, &reply); err != nil {
			reply.Error = err.Error()
		}
	case "redirect_remove":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		if err := w.handleRedirectRemove(req, &reply); err != nil {
			reply.Error = err.Error()
		}
	case "redirect_list":
		reply.Redirects = w.listRedirects()
	case "top":
		var extraStats []ProcessAccessStat
		var extraInFlight []InFlightOp
		if provider := w.externalStatsProvider(); provider != nil {
			extraStats = provider.ProcessAccessStats()
			extraInFlight = provider.InFlightOps()
		}
		if w.fetcher != nil {
			if tracker := w.fetcher.AccessTracker(); tracker != nil {
				reply.Processes, reply.InFlight = tracker.SnapshotMerged(extraStats, extraInFlight)
				break
			}
		}
		if len(extraStats) > 0 || len(extraInFlight) > 0 {
			reply.Processes = MergeProcessStats(nil, extraStats)
			reply.InFlight = extraInFlight
		}
	case "changes":
		log, ok := w.changesSince(req.Since)
		if !ok {
			reply.Error = "change journal is not available for this workspace"
			break
		}
		reply.CurrentSeq = log.CurrentSeq
		reply.Truncated = log.Truncated
		if w.rec.IsFlat() && len(log.Events) > 0 {
			evs := make([]ChangeEvent, len(log.Events))
			for i, ev := range log.Events {
				if ev.Path != "" {
					ev.Path = w.rec.VFSToGlobalPath(ev.Path)
				}
				if ev.OldPath != "" {
					ev.OldPath = w.rec.VFSToGlobalPath(ev.OldPath)
				}
				evs[i] = ev
			}
			reply.Events = evs
		} else {
			reply.Events = log.Events
		}
	case "invalidate":
		paths := w.mapControlPathsToVFS(req.Paths)
		if len(paths) > 0 {
			w.invalidatePaths(paths)
			reply.Changed = len(paths)
		}
	case "unmount":
		go w.Unmount()
	}
	return reply
}

package runnerd

import (
	"sort"
	"strings"
	"sync"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

type eventRelaySyncPending struct {
	sinceCursors map[int64]string
	logAfterSeqs map[int64]map[string]int64
	rewoundLogs  map[string]int64
}

type eventRelayHub struct {
	mu           sync.Mutex
	nextID       int64
	subs         map[int64]*localEventSubscriber
	lastCursor   string
	lastLogSeq   map[string]int64
	lastLogEpoch map[string]int32
}

func newEventRelayHub() *eventRelayHub {
	return &eventRelayHub{
		subs:         map[int64]*localEventSubscriber{},
		lastLogSeq:   map[string]int64{},
		lastLogEpoch: map[string]int32{},
	}
}

func (h *eventRelayHub) add(req LocalEventSubscribeRequest) *localEventSubscriber {
	sub, _ := h.tryAdd(req)
	return sub
}

// tryAdd validates admission control (distinct active log_run_ids <= MaxEventsSocketLogRunIDs)
// atomically under h.mu before attaching the subscriber. If admitting req would
// exceed the cap, it returns (nil, LocalEventErrorLogCapacityExceeded) without
// mutating active subscribers so the shared upstream session stays healthy.
func (h *eventRelayHub) tryAdd(req LocalEventSubscribeRequest) (*localEventSubscriber, string) {
	csSet := make(map[string]struct{}, len(req.ChangesetIDs))
	for _, id := range req.ChangesetIDs {
		if id = strings.TrimSpace(id); id != "" {
			csSet[id] = struct{}{}
		}
	}
	runSet := make(map[string]struct{}, len(req.RunIDs))
	for _, id := range req.RunIDs {
		if id = strings.TrimSpace(id); id != "" {
			runSet[id] = struct{}{}
		}
	}
	sliceSet := make(map[string]LocalSliceRef, len(req.SliceRefs))
	for _, ref := range req.SliceRefs {
		if key, norm, ok := normalizeLocalSliceKey(ref.Account, ref.Slice); ok {
			sliceSet[key] = norm
		}
	}
	acctSet := make(map[string]struct{}, len(req.AccountRunners))
	for _, acct := range req.AccountRunners {
		if acct = strings.ToLower(strings.TrimSpace(acct)); acct != "" {
			acctSet[acct] = struct{}{}
		}
	}
	acctWfSet := make(map[string]struct{}, len(req.AccountWorkflows))
	for _, acct := range req.AccountWorkflows {
		if acct = strings.ToLower(strings.TrimSpace(acct)); acct != "" {
			acctWfSet[acct] = struct{}{}
		}
	}
	logSet := make(map[string]struct{}, len(req.LogRunIDs))
	for _, id := range req.LogRunIDs {
		if id = strings.TrimSpace(id); id != "" {
			logSet[id] = struct{}{}
		}
	}
	var pendingLogAfter map[string]int64
	if len(req.LogAfterSeq) > 0 && len(logSet) > 0 {
		for rawID, seq := range req.LogAfterSeq {
			id := strings.TrimSpace(rawID)
			if id == "" || seq < 0 {
				continue
			}
			if _, ok := logSet[id]; !ok {
				continue
			}
			if pendingLogAfter == nil {
				pendingLogAfter = make(map[string]int64, len(req.LogAfterSeq))
			}
			pendingLogAfter[id] = seq
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(logSet) > 0 {
		distinctLogs := make(map[string]struct{}, MaxEventsSocketLogRunIDs+len(logSet))
		for _, existing := range h.subs {
			for id := range existing.logRunIDs {
				distinctLogs[id] = struct{}{}
			}
		}
		for id := range logSet {
			distinctLogs[id] = struct{}{}
		}
		if len(distinctLogs) > MaxEventsSocketLogRunIDs {
			return nil, LocalEventErrorLogCapacityExceeded
		}
	}

	h.nextID++
	sub := &localEventSubscriber{
		id:                 h.nextID,
		changesetIDs:       csSet,
		runIDs:             runSet,
		sliceRefs:          sliceSet,
		accountRunners:     acctSet,
		accountWorkflows:   acctWfSet,
		logRunIDs:          logSet,
		pendingLogAfterSeq: pendingLogAfter,
		pendingSinceCursor: strings.TrimSpace(req.SinceCursor),
		includeInbox:       req.IncludeInbox,
		includeSnapshot:    req.IncludeSnapshot,
		events:             make(chan []byte, eventsSocketSubBuffer),
		done:               make(chan struct{}),
	}
	h.subs[sub.id] = sub
	return sub, ""
}

func (h *eventRelayHub) pruneLogStateLocked() {
	if len(h.subs) == 0 {
		clear(h.lastLogSeq)
		clear(h.lastLogEpoch)
		return
	}
	if len(h.lastLogSeq) == 0 && len(h.lastLogEpoch) == 0 {
		return
	}
	activeLogs := make(map[string]struct{}, MaxEventsSocketLogRunIDs)
	for _, sub := range h.subs {
		for id := range sub.logRunIDs {
			activeLogs[id] = struct{}{}
		}
	}
	for id := range h.lastLogSeq {
		if _, ok := activeLogs[id]; !ok {
			delete(h.lastLogSeq, id)
		}
	}
	for id := range h.lastLogEpoch {
		if _, ok := activeLogs[id]; !ok {
			delete(h.lastLogEpoch, id)
		}
	}
}

func (h *eventRelayHub) remove(id int64) bool {
	h.mu.Lock()
	sub, ok := h.subs[id]
	if ok {
		delete(h.subs, id)
		if len(h.subs) == 0 {
			h.lastCursor = ""
		}
		h.pruneLogStateLocked()
	}
	h.mu.Unlock()
	if sub != nil {
		sub.closeDone()
	}
	return ok
}

// disconnectAll closes every active local subscriber when the upstream
// RunnerService.Connect stream drops, so local CLI watchers immediately fall
// back to direct NotificationService.WatchEvents instead of hanging.
func (h *eventRelayHub) disconnectAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.lastCursor = ""
	clear(h.lastLogSeq)
	clear(h.lastLogEpoch)
	subs := make([]*localEventSubscriber, 0, len(h.subs))
	for id, sub := range h.subs {
		subs = append(subs, sub)
		delete(h.subs, id)
	}
	h.mu.Unlock()
	for _, sub := range subs {
		sub.closeDone()
	}
}

func (h *eventRelayHub) count() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *eventRelayHub) activeLogRunCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	distinct := make(map[string]struct{}, MaxEventsSocketLogRunIDs)
	for _, sub := range h.subs {
		for id := range sub.logRunIDs {
			distinct[id] = struct{}{}
		}
	}
	return len(distinct)
}

func (h *eventRelayHub) aggregate() *corev1.SubscribeEvents {
	sub, _ := h.aggregateWithSync()
	return sub
}

func (h *eventRelayHub) aggregateWithSync() (*corev1.SubscribeEvents, eventRelaySyncPending) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 {
		return &corev1.SubscribeEvents{}, eventRelaySyncPending{}
	}
	csSet := map[string]struct{}{}
	runSet := map[string]struct{}{}
	sliceSet := map[string]LocalSliceRef{}
	acctSet := map[string]struct{}{}
	acctWfSet := map[string]struct{}{}
	logSet := map[string]struct{}{}
	includeInbox := false

	// Sort subscriber IDs for deterministic cursor tie-breaking.
	subIDs := make([]int64, 0, len(h.subs))
	for id := range h.subs {
		subIDs = append(subIDs, id)
	}
	sort.Slice(subIDs, func(i, j int) bool { return subIDs[i] < subIDs[j] })

	var pending eventRelaySyncPending
	earliestPending := ""
	minPendingLogSeq := map[string]int64{}
	for _, id := range subIDs {
		sub := h.subs[id]
		for csID := range sub.changesetIDs {
			csSet[csID] = struct{}{}
		}
		for runID := range sub.runIDs {
			runSet[runID] = struct{}{}
		}
		for key, ref := range sub.sliceRefs {
			sliceSet[key] = ref
		}
		for acct := range sub.accountRunners {
			acctSet[acct] = struct{}{}
		}
		for acct := range sub.accountWorkflows {
			acctWfSet[acct] = struct{}{}
		}
		for logID := range sub.logRunIDs {
			logSet[logID] = struct{}{}
		}
		for logID, seq := range sub.pendingLogAfterSeq {
			if pending.logAfterSeqs == nil {
				pending.logAfterSeqs = make(map[int64]map[string]int64)
			}
			if pending.logAfterSeqs[sub.id] == nil {
				pending.logAfterSeqs[sub.id] = make(map[string]int64)
			}
			pending.logAfterSeqs[sub.id][logID] = seq
			if prev, ok := minPendingLogSeq[logID]; !ok || seq < prev {
				minPendingLogSeq[logID] = seq
			}
		}
		if sub.includeInbox {
			includeInbox = true
		}
		if c := sub.pendingSinceCursor; c != "" {
			if pending.sinceCursors == nil {
				pending.sinceCursors = make(map[int64]string)
			}
			pending.sinceCursors[sub.id] = c
			if earliestPending == "" {
				earliestPending = c
			} else if cmp, ok := compareWatchCursors(c, earliestPending); ok {
				if cmp < 0 {
					earliestPending = c
				}
			} else if c < earliestPending {
				earliestPending = c
			}
		}
	}

	sinceCursor := h.lastCursor
	if earliestPending != "" {
		if sinceCursor == "" {
			sinceCursor = earliestPending
		} else if cmp, ok := compareWatchCursors(earliestPending, sinceCursor); ok {
			if cmp < 0 {
				sinceCursor = earliestPending
			}
		} else {
			// When cursor formats differ (e.g. RFC3339 vs seq:N), honor the
			// newly joining subscriber's explicit cursor.
			sinceCursor = earliestPending
		}
	}

	csIDs := make([]string, 0, len(csSet))
	for id := range csSet {
		csIDs = append(csIDs, id)
	}
	sort.Strings(csIDs)

	runIDs := make([]string, 0, len(runSet))
	for id := range runSet {
		runIDs = append(runIDs, id)
	}
	sort.Strings(runIDs)

	sliceKeys := make([]string, 0, len(sliceSet))
	for key := range sliceSet {
		sliceKeys = append(sliceKeys, key)
	}
	sort.Strings(sliceKeys)
	sliceRefs := make([]*corev1.SliceRef, 0, len(sliceKeys))
	for _, key := range sliceKeys {
		ref := sliceSet[key]
		sliceRefs = append(sliceRefs, &corev1.SliceRef{
			Account: ref.Account,
			Slice:   ref.Slice,
		})
	}

	acctRunners := make([]string, 0, len(acctSet))
	for acct := range acctSet {
		acctRunners = append(acctRunners, acct)
	}
	sort.Strings(acctRunners)

	acctWorkflows := make([]string, 0, len(acctWfSet))
	for acct := range acctWfSet {
		acctWorkflows = append(acctWorkflows, acct)
	}
	sort.Strings(acctWorkflows)

	logRunIDs := make([]string, 0, len(logSet))
	for id := range logSet {
		logRunIDs = append(logRunIDs, id)
	}
	sort.Strings(logRunIDs)

	var logAfterSeq map[string]int64
	for _, logID := range logRunIDs {
		lastSeq, hasLast := h.lastLogSeq[logID]
		pendSeq, hasPending := minPendingLogSeq[logID]
		var chosen int64
		hasChosen := false
		switch {
		case hasPending && hasLast:
			chosen = lastSeq
			if pendSeq < chosen {
				chosen = pendSeq
				if pending.rewoundLogs == nil {
					pending.rewoundLogs = make(map[string]int64)
				}
				pending.rewoundLogs[logID] = chosen
			}
			hasChosen = true
		case hasPending:
			chosen = pendSeq
			if chosen > 0 {
				if pending.rewoundLogs == nil {
					pending.rewoundLogs = make(map[string]int64)
				}
				pending.rewoundLogs[logID] = chosen
			}
			hasChosen = true
		case hasLast:
			chosen = lastSeq
			hasChosen = true
		}
		if hasChosen && chosen > 0 {
			if logAfterSeq == nil {
				logAfterSeq = make(map[string]int64, len(logRunIDs))
			}
			logAfterSeq[logID] = chosen
		}
	}

	return &corev1.SubscribeEvents{
		ChangesetIds:     csIDs,
		RunIds:           runIDs,
		IncludeInbox:     includeInbox,
		SliceRefs:        sliceRefs,
		AccountRunners:   acctRunners,
		AccountWorkflows: acctWorkflows,
		LogRunIds:        logRunIDs,
		LogAfterSeq:      logAfterSeq,
		SinceCursor:      sinceCursor,
	}, pending
}

func (h *eventRelayHub) markSynced(pending eventRelaySyncPending, sentCursor string) {
	if len(pending.sinceCursors) == 0 && len(pending.logAfterSeqs) == 0 && len(pending.rewoundLogs) == 0 && sentCursor == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, cursor := range pending.sinceCursors {
		if sub := h.subs[id]; sub != nil && sub.pendingSinceCursor == cursor {
			sub.pendingSinceCursor = ""
		}
	}
	for id, perLog := range pending.logAfterSeqs {
		if sub := h.subs[id]; sub != nil && len(sub.pendingLogAfterSeq) > 0 {
			for logID, seq := range perLog {
				if cur, ok := sub.pendingLogAfterSeq[logID]; ok && cur == seq {
					delete(sub.pendingLogAfterSeq, logID)
				}
			}
		}
	}
	if len(h.subs) > 0 {
		for logID, seq := range pending.rewoundLogs {
			if cur, ok := h.lastLogSeq[logID]; !ok || seq < cur {
				h.lastLogSeq[logID] = seq
			}
		}
		if sentCursor != "" {
			if h.lastCursor == "" {
				h.lastCursor = sentCursor
			} else if cmp, ok := compareWatchCursors(sentCursor, h.lastCursor); !ok || cmp < 0 {
				// If this sync rewound the upstream stream to an older cursor for a
				// newly attached subscriber, track that position until replay advances.
				h.lastCursor = sentCursor
			}
		}
	}
}

// fanOut delivers ev to matching local subscribers. If a slow subscriber's
// buffer overflows, that subscriber is evicted and closed (returning the
// evicted count) instead of silently dropping events, so its CLI client
// immediately detects EOF and fails over from lastCursor.
func (h *eventRelayHub) fanOut(ev *corev1.WatchEvent) int {
	if h == nil || ev == nil {
		return 0
	}
	raw, err := protojson.Marshal(ev)
	if err != nil {
		return 0
	}
	line := append(raw, '\n')
	h.mu.Lock()
	if ev.GetKind() != "heartbeat" && len(h.subs) > 0 {
		if cursor := strings.TrimSpace(ev.GetCursor()); cursor != "" {
			h.lastCursor = cursor
		}
		if ev.GetKind() == "run.log" {
			logID := strings.TrimSpace(ev.GetRunId())
			if logID == "" {
				logID = strings.TrimSpace(ev.GetEntityId())
			}
			if logID != "" {
				if epoch := ev.GetLogExecutionEpoch(); epoch > 0 {
					if prev, hadPrev := h.lastLogEpoch[logID]; hadPrev && prev != epoch {
						h.lastLogSeq[logID] = 0
					}
					h.lastLogEpoch[logID] = epoch
				}
				if seq := ev.GetLogSeq(); seq > h.lastLogSeq[logID] {
					h.lastLogSeq[logID] = seq
				}
			}
		} else if ev.GetKind() == "run.log.gap" {
			logID := strings.TrimSpace(ev.GetRunId())
			if logID == "" {
				logID = strings.TrimSpace(ev.GetEntityId())
			}
			if logID != "" {
				if dropped := ev.GetLogGapDroppedThroughSeq(); dropped > h.lastLogSeq[logID] {
					h.lastLogSeq[logID] = dropped
				}
			}
		}
	}
	subs := make([]*localEventSubscriber, 0, len(h.subs))
	for _, sub := range h.subs {
		if sub.matchesLocked(ev) {
			subs = append(subs, sub)
		}
	}
	h.mu.Unlock()

	var evicted []*localEventSubscriber
	for _, sub := range subs {
		select {
		case <-sub.done:
		case sub.events <- line:
		default:
			evicted = append(evicted, sub)
		}
	}
	if len(evicted) == 0 {
		return 0
	}
	removed := 0
	h.mu.Lock()
	for _, sub := range evicted {
		if _, ok := h.subs[sub.id]; ok {
			delete(h.subs, sub.id)
			removed++
		}
	}
	if len(h.subs) == 0 {
		h.lastCursor = ""
	}
	h.pruneLogStateLocked()
	h.mu.Unlock()
	for _, sub := range evicted {
		sub.closeDone()
	}
	return removed
}

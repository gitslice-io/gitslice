package auto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// FollowJSONLEvent is one newline-delimited JSON event emitted by
// `gs auto run -f --jsonl` and `gs auto logs -f --jsonl`.
type FollowJSONLEvent struct {
	Type          string               `json:"type"`
	Timestamp     string               `json:"timestamp,omitempty"`
	RunID         string               `json:"run_id,omitempty"`
	ParentRunID   string               `json:"parent_run_id,omitempty"`
	Automation    string               `json:"automation,omitempty"`
	Status        string               `json:"status,omitempty"`
	StepIndex     int32                `json:"step_index,omitempty"`
	StepID        string               `json:"step_id,omitempty"`
	StepName      string               `json:"step_name,omitempty"`
	SkipReason    string               `json:"skip_reason,omitempty"`
	Seq           int64                `json:"seq,omitempty"`
	Stream        string               `json:"stream,omitempty"`
	Chunk         string               `json:"chunk,omitempty"`
	SourceRunID   string               `json:"source_run_id,omitempty"`
	SourceKind    string               `json:"source_kind,omitempty"`
	SourceAttempt int32                `json:"source_attempt,omitempty"`
	SupersededBy  string               `json:"superseded_by,omitempty"`
	WebURL        string               `json:"web_url,omitempty"`
	Error         string               `json:"error,omitempty"`
	DurationMs    int64                `json:"duration_ms,omitempty"`
	Run           *AutomationRunOutput `json:"run,omitempty"`
}

func emitFollowJSONL(app clibase.App, ev FollowJSONLEvent) {
	if raw, err := json.Marshal(ev); err == nil {
		fmt.Fprintln(app.Stdout(), string(raw))
	}
}

type followAutomationOptions struct {
	Tail          int
	Quiet         bool
	JSONL         bool
	CollectOnly   bool
	Timeout       time.Duration
	Direct        bool
	CollapsedFrom string
}

type followAutomationResult struct {
	FinalRun      *corev1.AutomationRun
	ParentLogs    []*corev1.AutomationRunLog
	StepSnapshots []automationStepLogsSnapshot
}

type followLogSource struct {
	runID   string
	kind    string
	attempt int32
}

type followLogEntry struct {
	seq           int64
	stream        string
	chunk         string
	createdAt     string
	sourceRunID   string
	sourceKind    string
	sourceAttempt int32
}

type runLogAcc struct {
	runID        string
	source       followLogSource
	deliveredSeq int64
	buffered     map[int64]followLogEntry
	collected    []*corev1.AutomationRunLog
}

func newRunLogAcc(runID string) *runLogAcc {
	return &runLogAcc{runID: strings.TrimSpace(runID)}
}

func (a *runLogAcc) switchSourceIfChanged(src followLogSource) bool {
	if src == (followLogSource{}) {
		return false
	}
	if a.source == (followLogSource{}) {
		a.source = src
		return false
	}
	if a.source != src {
		a.source = src
		a.deliveredSeq = 0
		clear(a.buffered)
		return true
	}
	return false
}

func (a *runLogAcc) addDurable(logs []*corev1.AutomationRunLog, emit func(followLogEntry)) {
	for _, l := range logs {
		if l == nil {
			continue
		}
		seq := l.GetSeq()
		if seq > 0 && seq <= a.deliveredSeq {
			continue
		}
		stream := strings.TrimSpace(l.GetStream())
		if stream == "" {
			stream = "stdout"
		}
		entry := followLogEntry{
			seq:           seq,
			stream:        stream,
			chunk:         l.GetChunk(),
			createdAt:     l.GetCreatedAt(),
			sourceRunID:   a.source.runID,
			sourceKind:    a.source.kind,
			sourceAttempt: a.source.attempt,
		}
		if seq > a.deliveredSeq {
			a.deliveredSeq = seq
		}
		delete(a.buffered, seq)
		a.collected = append(a.collected, &corev1.AutomationRunLog{
			Seq:       entry.seq,
			Stream:    entry.stream,
			Chunk:     entry.chunk,
			CreatedAt: entry.createdAt,
		})
		if emit != nil {
			emit(entry)
		}
	}
}

func (a *runLogAcc) bufferPush(ev *corev1.WatchEvent) (sourceChanged bool, hasGap bool, unsequenced *followLogEntry) {
	if ev == nil {
		return false, false, nil
	}
	src := followLogSource{
		runID:   strings.TrimSpace(ev.GetLogSourceRunId()),
		kind:    strings.TrimSpace(ev.GetLogSourceKind()),
		attempt: ev.GetLogSourceAttempt(),
	}
	sourceChanged = a.switchSourceIfChanged(src)
	stream := strings.TrimSpace(ev.GetLogStream())
	if stream == "" {
		stream = "stdout"
	}
	seq := ev.GetLogOffset()
	entry := followLogEntry{
		seq:           seq,
		stream:        stream,
		chunk:         ev.GetLogChunk(),
		createdAt:     ev.GetTimestamp(),
		sourceRunID:   src.runID,
		sourceKind:    src.kind,
		sourceAttempt: src.attempt,
	}
	if seq <= 0 {
		if entry.chunk != "" {
			return sourceChanged, false, &entry
		}
		return sourceChanged, false, nil
	}
	if seq <= a.deliveredSeq {
		return sourceChanged, false, nil
	}
	if a.buffered == nil {
		a.buffered = make(map[int64]followLogEntry)
	}
	a.buffered[seq] = entry
	hasGap = seq > a.deliveredSeq+1
	return sourceChanged, hasGap, nil
}

func (a *runLogAcc) flushContiguous(emit func(followLogEntry)) {
	for {
		nextSeq := a.deliveredSeq + 1
		entry, ok := a.buffered[nextSeq]
		if !ok {
			return
		}
		delete(a.buffered, nextSeq)
		a.deliveredSeq = nextSeq
		a.collected = append(a.collected, &corev1.AutomationRunLog{
			Seq:       entry.seq,
			Stream:    entry.stream,
			Chunk:     entry.chunk,
			CreatedAt: entry.createdAt,
		})
		if emit != nil {
			emit(entry)
		}
	}
}

func (a *runLogAcc) flushAllBuffered(emit func(followLogEntry)) {
	if len(a.buffered) == 0 {
		return
	}
	seqs := make([]int64, 0, len(a.buffered))
	for seq := range a.buffered {
		if seq <= a.deliveredSeq {
			delete(a.buffered, seq)
			continue
		}
		seqs = append(seqs, seq)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	for _, seq := range seqs {
		entry := a.buffered[seq]
		delete(a.buffered, seq)
		a.deliveredSeq = seq
		a.collected = append(a.collected, &corev1.AutomationRunLog{
			Seq:       entry.seq,
			Stream:    entry.stream,
			Chunk:     entry.chunk,
			CreatedAt: entry.createdAt,
		})
		if emit != nil {
			emit(entry)
		}
	}
}

func formatFollowSummaryDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return formatCompactDuration(d)
}

func formatFollowTerminalSummary(run *corev1.AutomationRun, startedWall time.Time) string {
	if run == nil {
		return ""
	}
	status := strings.TrimSpace(run.GetStatus())
	if status == "" {
		status = "finished"
	}
	var durStr string
	if _, durMs := computeRunDuration(run.GetStartedAt(), run.GetCreatedAt(), run.GetFinishedAt(), status, time.Now().UTC()); durMs > 0 {
		durStr = formatFollowSummaryDuration(time.Duration(durMs) * time.Millisecond)
	} else if !startedWall.IsZero() {
		if d := time.Since(startedWall); d > 0 {
			durStr = formatFollowSummaryDuration(d)
		}
	}
	msg := status
	if durStr != "" {
		msg += " in " + durStr
	}
	if status != "succeeded" {
		if webURL := runWebURL(run.GetId()); webURL != "" {
			msg += " — view: " + webURL
		}
	}
	return msg
}

type orderedPipelineEntry struct {
	index      int32
	stepID     string
	stepName   string
	status     string
	skipReason string
	child      *corev1.AutomationRun
}

// buildOrderedPipelineEntries merges declared pipeline_steps (including skipped
// steps that never create child runs) with materialized child AutomationRuns,
// ordered by 1-based step index.
func buildOrderedPipelineEntries(parent *corev1.AutomationRun, children []*corev1.AutomationRun) []orderedPipelineEntry {
	byIndex := map[int32]*orderedPipelineEntry{}
	byChildID := map[string]*orderedPipelineEntry{}
	var order []int32
	ensure := func(idx int32) *orderedPipelineEntry {
		if e, ok := byIndex[idx]; ok {
			return e
		}
		e := &orderedPipelineEntry{index: idx}
		byIndex[idx] = e
		order = append(order, idx)
		return e
	}

	for i, ps := range parent.GetPipelineSteps() {
		if ps == nil {
			continue
		}
		idx := ps.GetIndex()
		if idx <= 0 {
			idx = int32(i + 1)
		}
		e := ensure(idx)
		if ps.GetId() != "" {
			e.stepID = ps.GetId()
		}
		if ps.GetName() != "" {
			e.stepName = ps.GetName()
		}
		if ps.GetStatus() != "" {
			e.status = ps.GetStatus()
		}
		if ps.GetSkipReason() != "" {
			e.skipReason = ps.GetSkipReason()
		}
		if cid := strings.TrimSpace(ps.GetChildRunId()); cid != "" {
			byChildID[cid] = e
		}
	}

	nextFallbackIdx := int32(len(order))
	for i, c := range children {
		if c == nil {
			continue
		}
		var e *orderedPipelineEntry
		if mapped, ok := byChildID[c.GetId()]; ok {
			e = mapped
		} else {
			idx := c.GetStepIndex()
			if idx <= 0 {
				nextFallbackIdx++
				idx = max(int32(i+1), nextFallbackIdx)
			}
			e = ensure(idx)
		}
		e.child = c
		if e.stepID == "" {
			e.stepID = c.GetStepId()
		}
		if e.stepName == "" {
			e.stepName = c.GetStepId()
		}
		if c.GetStatus() != "" {
			e.status = c.GetStatus()
		}
	}

	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	out := make([]orderedPipelineEntry, 0, len(order))
	for _, idx := range order {
		e := byIndex[idx]
		if e.stepID == "" {
			e.stepID = fmt.Sprintf("step_%d", e.index)
		}
		if e.stepName == "" {
			e.stepName = e.stepID
		}
		out = append(out, *e)
	}
	return out
}

func pipelineStepDisplayName(e orderedPipelineEntry) string {
	return clibase.FirstNonEmpty(e.stepName, e.stepID, fmt.Sprintf("step_%d", e.index))
}

func formatSkippedStepLine(e orderedPipelineEntry) string {
	name := pipelineStepDisplayName(e)
	if reason := strings.TrimSpace(e.skipReason); reason != "" {
		return fmt.Sprintf("==> step %d: %s (skipped: %s)", e.index, name, reason)
	}
	return fmt.Sprintf("==> step %d: %s (skipped)", e.index, name)
}

func drainDurableRunLogsPagewise(s clibase.Session, runID string, acc *runLogAcc, emit func(followLogEntry)) error {
	for {
		before := acc.deliveredSeq
		resp, err := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{
			RunId:    runID,
			AfterSeq: before,
		})
		if err != nil {
			return WrapError(err)
		}
		logs := resp.GetLogs()
		if len(logs) == 0 {
			return nil
		}
		acc.addDurable(logs, emit)
		if acc.deliveredSeq <= before {
			return nil
		}
	}
}

// followAutomationRunUnified runs the Stage 3 unified durable+push follower
// state machine for an automation run (and any sequential pipeline children).
//
// Algorithm:
//  1. Subscribe to WatchEvents BEFORE loading durable snapshot.
//  2. Buffer incoming push chunks while paging durable logs until caught up.
//  3. Merge by (source, seq), preserving stdout/stderr, resetting cleanly on
//     source/attempt changes, and gap-filling from durable storage.
//  4. Re-catch-up on reconnect / resync.
//  5. For action=="steps" pipelines, subscribe dynamically to at most ONE
//     active child step at a time, render skipped steps from pipeline_steps,
//     and run a mandatory final durable sweep of all children before emitting
//     the terminal summary.
func followAutomationRunUnified(app clibase.App, deps Deps, ctx context.Context, runID string, opts followAutomationOptions) (*followAutomationResult, error) {
	runID = strings.TrimSpace(runID)
	startedWall := time.Now()

	followCtx := ctx
	var cancelTimeout context.CancelFunc
	if opts.Timeout > 0 {
		followCtx, cancelTimeout = context.WithTimeout(ctx, opts.Timeout)
		defer cancelTimeout()
	}

	timeoutErr := func(curID string) error {
		return clibase.UserError("timeout",
			fmt.Sprintf("timed out after %s waiting for automation run %s", opts.Timeout, curID),
			"Pass a longer --timeout or inspect the run with gs auto show "+curID+".")
	}

	result := &followAutomationResult{}

	err := app.WithSession(followCtx, func(s clibase.Session) error {
		seenSuperseded := map[string]bool{runID: true}
		curRunID := runID

		for {
			parentAcc := newRunLogAcc(curRunID)
			var currentRun *corev1.AutomationRun
			lastParentStatus := ""
			shownDetails := ""

			childAccs := map[string]*runLogAcc{}
			childrenByID := map[string]*corev1.AutomationRun{}
			childHeader := map[string]bool{}
			childDetails := map[string]string{}
			childDone := map[string]bool{}
			childStatus := map[string]string{}
			skippedShown := map[int32]bool{}
			activeChildID := ""

			getChildAcc := func(id string) *runLogAcc {
				acc, ok := childAccs[id]
				if !ok {
					acc = newRunLogAcc(id)
					childAccs[id] = acc
				}
				return acc
			}

			emitParentLog := func(entry followLogEntry) {
				if opts.CollectOnly {
					return
				}
				if opts.JSONL {
					emitFollowJSONL(app, FollowJSONLEvent{
						Type:          "log",
						Timestamp:     entry.createdAt,
						RunID:         curRunID,
						Seq:           entry.seq,
						Stream:        entry.stream,
						Chunk:         entry.chunk,
						SourceRunID:   entry.sourceRunID,
						SourceKind:    entry.sourceKind,
						SourceAttempt: entry.sourceAttempt,
					})
					return
				}
				if !opts.Quiet {
					printRunLogChunk(app, &corev1.AutomationRunLog{
						Seq:       entry.seq,
						Stream:    entry.stream,
						Chunk:     entry.chunk,
						CreatedAt: entry.createdAt,
					})
				}
			}

			makeChildEmitter := func(child *corev1.AutomationRun, stepNum int32, stepID string) func(followLogEntry) {
				return func(entry followLogEntry) {
					if opts.CollectOnly {
						return
					}
					if opts.JSONL {
						emitFollowJSONL(app, FollowJSONLEvent{
							Type:          "log",
							Timestamp:     entry.createdAt,
							RunID:         child.GetId(),
							ParentRunID:   curRunID,
							StepIndex:     stepNum,
							StepID:        stepID,
							Seq:           entry.seq,
							Stream:        entry.stream,
							Chunk:         entry.chunk,
							SourceRunID:   entry.sourceRunID,
							SourceKind:    entry.sourceKind,
							SourceAttempt: entry.sourceAttempt,
						})
						return
					}
					if !opts.Quiet {
						printRunLogChunk(app, &corev1.AutomationRunLog{
							Seq:       entry.seq,
							Stream:    entry.stream,
							Chunk:     entry.chunk,
							CreatedAt: entry.createdAt,
						})
					}
				}
			}

			noteParentStatus := func(run *corev1.AutomationRun) {
				if run == nil {
					return
				}
				currentRun = run
				st := strings.TrimSpace(run.GetStatus())
				if st != "" && st != lastParentStatus {
					lastParentStatus = st
					if opts.JSONL && !opts.CollectOnly {
						emitFollowJSONL(app, FollowJSONLEvent{
							Type:       "status",
							RunID:      run.GetId(),
							Automation: run.GetAutomationId(),
							Status:     st,
							WebURL:     runWebURL(run.GetId()),
						})
					}
				}
				if run.GetDetailsUrl() != "" && run.GetDetailsUrl() != shownDetails {
					shownDetails = run.GetDetailsUrl()
					if !opts.Quiet && !opts.JSONL && !opts.CollectOnly {
						fmt.Fprintf(app.Stderr(), "details: %s\n", run.GetDetailsUrl())
					}
				}
			}

			ensureChildHeader := func(e orderedPipelineEntry) {
				if e.child == nil {
					return
				}
				cid := e.child.GetId()
				if !childHeader[cid] {
					childHeader[cid] = true
					if !opts.Quiet && !opts.JSONL && !opts.CollectOnly {
						fmt.Fprintf(app.Stderr(), "==> step %d: %s (%s)\n", e.index, pipelineStepDisplayName(e), cid)
					}
				}
				st := strings.TrimSpace(e.child.GetStatus())
				if st != "" && childStatus[cid] != st {
					childStatus[cid] = st
					if opts.JSONL && !opts.CollectOnly {
						emitFollowJSONL(app, FollowJSONLEvent{
							Type:        "step",
							RunID:       cid,
							ParentRunID: curRunID,
							StepIndex:   e.index,
							StepID:      e.stepID,
							StepName:    pipelineStepDisplayName(e),
							Status:      st,
							WebURL:      runWebURL(cid),
							Error:       e.child.GetError(),
						})
					}
				}
			}

			ensureChildDetailsAndFooter := func(e orderedPipelineEntry) {
				if e.child == nil {
					return
				}
				cid := e.child.GetId()
				name := pipelineStepDisplayName(e)
				if e.child.GetDetailsUrl() != "" && e.child.GetDetailsUrl() != childDetails[cid] {
					childDetails[cid] = e.child.GetDetailsUrl()
					if !opts.Quiet && !opts.JSONL && !opts.CollectOnly {
						fmt.Fprintf(app.Stderr(), "details (%s): %s\n", name, e.child.GetDetailsUrl())
					}
				}
				if automationRunFinal(e.child.GetStatus()) && !childDone[cid] {
					childDone[cid] = true
					if !opts.Quiet && !opts.JSONL && !opts.CollectOnly {
						msg := fmt.Sprintf("<== step %d: %s %s", e.index, name, e.child.GetStatus())
						if e.child.GetError() != "" {
							msg += " (" + oneLineSummary(e.child.GetError()) + ")"
						}
						fmt.Fprintln(app.Stderr(), msg)
					}
				}
			}

			ensureSkippedStep := func(e orderedPipelineEntry) {
				if !strings.EqualFold(e.status, "skipped") || skippedShown[e.index] {
					return
				}
				skippedShown[e.index] = true
				if opts.JSONL && !opts.CollectOnly {
					emitFollowJSONL(app, FollowJSONLEvent{
						Type:        "step",
						ParentRunID: curRunID,
						StepIndex:   e.index,
						StepID:      e.stepID,
						StepName:    pipelineStepDisplayName(e),
						Status:      "skipped",
						SkipReason:  e.skipReason,
					})
					return
				}
				if !opts.Quiet && !opts.CollectOnly {
					fmt.Fprintln(app.Stderr(), formatSkippedStepLine(e))
				}
			}

			orderedChildrenSlice := func() []*corev1.AutomationRun {
				out := make([]*corev1.AutomationRun, 0, len(childrenByID))
				for _, c := range childrenByID {
					out = append(out, c)
				}
				sort.SliceStable(out, func(i, j int) bool {
					if out[i].GetStepIndex() != out[j].GetStepIndex() {
						return out[i].GetStepIndex() < out[j].GetStepIndex()
					}
					return out[i].GetId() < out[j].GetId()
				})
				return out
			}

			findEntryForChild := func(cid string) (orderedPipelineEntry, bool) {
				entries := buildOrderedPipelineEntries(currentRun, orderedChildrenSlice())
				for _, e := range entries {
					if e.child != nil && e.child.GetId() == cid {
						return e, true
					}
				}
				return orderedPipelineEntry{}, false
			}

			// Stream lifecycle helpers.
			var (
				streamCancel context.CancelFunc
				evCh         <-chan *corev1.WatchEvent
				errCh        <-chan error
				pollFallback bool
			)
			closeStream := func() {
				if streamCancel != nil {
					streamCancel()
					streamCancel = nil
				}
				evCh = nil
				errCh = nil
			}
			openStream := func(childID string) {
				closeStream()
				if pollFallback || s.Conn() == nil {
					pollFallback = true
					return
				}
				logIDs := []string{curRunID}
				logAfter := map[string]int64{}
				if parentAcc.deliveredSeq > 0 {
					logAfter[curRunID] = parentAcc.deliveredSeq
				}
				if childID != "" && childID != curRunID {
					logIDs = append(logIDs, childID)
					if cacc := getChildAcc(childID); cacc.deliveredSeq > 0 {
						logAfter[childID] = cacc.deliveredSeq
					}
				}
				if len(logAfter) == 0 {
					logAfter = nil
				}
				var sctx context.Context
				sctx, streamCancel = context.WithCancel(followCtx)
				evCh, errCh = openPushEventStream(app, deps, sctx, s.Conn(), s.Config(), opts.Direct, &corev1.WatchEventsRequest{
					AutomationRunIds: []string{curRunID},
					LogRunIds:        logIDs,
					LogAfterSeq:      logAfter,
					IncludeSnapshot:  true,
				})
			}

			// syncPipeline reconciles declared/skipped steps, drains any finished
			// steps, and dynamically subscribes to ONLY the single active child.
			syncPipeline := func(fetchChildren bool) {
				if currentRun == nil || currentRun.GetAction() != "steps" {
					return
				}
				if !fetchChildren {
					for _, ps := range currentRun.GetPipelineSteps() {
						if cid := strings.TrimSpace(ps.GetChildRunId()); cid != "" && childrenByID[cid] == nil {
							fetchChildren = true
							break
						}
					}
				}
				if fetchChildren {
					for _, c := range listOrderedPipelineChildren(s, curRunID) {
						childrenByID[c.GetId()] = c
					}
				}
				entries := buildOrderedPipelineEntries(currentRun, orderedChildrenSlice())
				nextActive := ""
				for _, e := range entries {
					if e.child == nil {
						if strings.EqualFold(e.status, "skipped") {
							ensureSkippedStep(e)
						}
						continue
					}
					cid := e.child.GetId()
					if automationRunFinal(e.child.GetStatus()) {
						ensureChildHeader(e)
						cacc := getChildAcc(cid)
						_ = drainDurableRunLogsPagewise(s, cid, cacc, makeChildEmitter(e.child, e.index, e.stepID))
						cacc.flushAllBuffered(makeChildEmitter(e.child, e.index, e.stepID))
						ensureChildDetailsAndFooter(e)
						continue
					}
					if nextActive == "" {
						nextActive = cid
						ensureChildHeader(e)
					}
				}
				if nextActive != activeChildID {
					// Drain previous active child before detaching/advancing past it.
					if activeChildID != "" {
						if prevEntry, ok := findEntryForChild(activeChildID); ok && prevEntry.child != nil {
							cacc := getChildAcc(activeChildID)
							_ = drainDurableRunLogsPagewise(s, activeChildID, cacc, makeChildEmitter(prevEntry.child, prevEntry.index, prevEntry.stepID))
							cacc.flushAllBuffered(makeChildEmitter(prevEntry.child, prevEntry.index, prevEntry.stepID))
							ensureChildDetailsAndFooter(prevEntry)
						}
					}
					activeChildID = nextActive
					// Only re-open the push stream when a NEW active child starts so we
					// never tear down the stream mid-burst between step N finishing and
					// step N+1 starting (keeping at most 2 log_run_ids: parent + 1 child).
					if activeChildID != "" {
						if !pollFallback {
							openStream(activeChildID)
						}
						if curEntry, ok := findEntryForChild(activeChildID); ok && curEntry.child != nil {
							cacc := getChildAcc(activeChildID)
							_ = drainDurableRunLogsPagewise(s, activeChildID, cacc, makeChildEmitter(curEntry.child, curEntry.index, curEntry.stepID))
							cacc.flushAllBuffered(makeChildEmitter(curEntry.child, curEntry.index, curEntry.stepID))
						}
					}
				}
			}

			// finalizeTerminal performs the mandatory final durable sweep of
			// parent logs and ALL pipeline children + skipped steps before
			// emitting the terminal summary.
			finalizeTerminal := func() {
				closeStream()
				if refreshed, gerr := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: curRunID}); gerr == nil && refreshed != nil {
					noteParentStatus(refreshed)
				}
				_ = drainDurableRunLogsPagewise(s, curRunID, parentAcc, emitParentLog)
				parentAcc.flushAllBuffered(emitParentLog)

				var stepSnapshots []automationStepLogsSnapshot
				if currentRun != nil && currentRun.GetAction() == "steps" {
					for _, c := range listOrderedPipelineChildren(s, curRunID) {
						childrenByID[c.GetId()] = c
					}
					entries := buildOrderedPipelineEntries(currentRun, orderedChildrenSlice())
					stepSnapshots = make([]automationStepLogsSnapshot, 0, len(entries))
					for _, e := range entries {
						if e.child == nil {
							if strings.EqualFold(e.status, "skipped") {
								ensureSkippedStep(e)
								stepSnapshots = append(stepSnapshots, automationStepLogsSnapshot{
									StepIndex:  e.index,
									StepID:     e.stepID,
									StepName:   pipelineStepDisplayName(e),
									Status:     "skipped",
									SkipReason: e.skipReason,
								})
							}
							continue
						}
						ensureChildHeader(e)
						cacc := getChildAcc(e.child.GetId())
						emitter := makeChildEmitter(e.child, e.index, e.stepID)
						_ = drainDurableRunLogsPagewise(s, e.child.GetId(), cacc, emitter)
						cacc.flushAllBuffered(emitter)
						ensureChildDetailsAndFooter(e)
						stepSnapshots = append(stepSnapshots, automationStepLogsSnapshot{
							StepIndex: e.index,
							StepID:    e.stepID,
							StepName:  pipelineStepDisplayName(e),
							Status:    e.child.GetStatus(),
							Run:       e.child,
							Logs:      cacc.collected,
						})
					}
				}

				result.FinalRun = currentRun
				result.ParentLogs = parentAcc.collected
				result.StepSnapshots = stepSnapshots

				if !opts.CollectOnly && currentRun != nil {
					if opts.JSONL {
						out := automationRunToOutput(currentRun)
						emitFollowJSONL(app, FollowJSONLEvent{
							Type:       "summary",
							RunID:      currentRun.GetId(),
							Automation: currentRun.GetAutomationId(),
							Status:     currentRun.GetStatus(),
							WebURL:     runWebURL(currentRun.GetId()),
							Error:      currentRun.GetError(),
							DurationMs: out.DurationMs,
							Run:        &out,
						})
					} else if !opts.Quiet {
						if summary := formatFollowTerminalSummary(currentRun, startedWall); summary != "" {
							fmt.Fprintln(app.Stderr(), summary)
						}
					}
				}
			}

			// checkSuperseded returns the next run ID if currentRun was
			// collapse-queued into a newer run that we have not visited yet.
			checkSuperseded := func() string {
				if currentRun == nil {
					return ""
				}
				nextID := extractSupersededRunID(currentRun)
				if nextID == "" || seenSuperseded[nextID] {
					return ""
				}
				resolved, _ := resolveSupersedingRun(s, currentRun)
				if resolved == nil || resolved.GetId() == "" || seenSuperseded[resolved.GetId()] {
					return ""
				}
				targetID := resolved.GetId()
				seenSuperseded[targetID] = true
				if opts.JSONL && !opts.CollectOnly {
					emitFollowJSONL(app, FollowJSONLEvent{
						Type:         "superseded",
						RunID:        curRunID,
						SupersededBy: targetID,
						WebURL:       runWebURL(targetID),
					})
				} else if !opts.Quiet && !opts.CollectOnly {
					fmt.Fprintf(app.Stderr(), "note: run %s was collapsed into %s (following %s)\n", curRunID, targetID, targetID)
				}
				return targetID
			}

			// Step 1: Subscribe BEFORE loading durable snapshot.
			openStream("")

			// Step 2: Load initial durable snapshot concurrently while buffering
			// incoming push events so nothing between subscribe and snapshot is lost.
			type initialSnap struct {
				run      *corev1.AutomationRun
				logs     []*corev1.AutomationRunLog
				children []*corev1.AutomationRun
				err      error
			}
			snapCh := make(chan initialSnap, 1)
			go func() {
				var snap initialSnap
				snap.logs, _, snap.err = drainAutomationRunLogs(s, curRunID, 0)
				if snap.err != nil {
					snapCh <- snap
					return
				}
				var gerr error
				snap.run, gerr = s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: curRunID})
				if gerr != nil {
					snap.err = WrapError(gerr)
					snapCh <- snap
					return
				}
				if snap.run.GetAction() == "steps" {
					snap.children = listOrderedPipelineChildren(s, curRunID)
				}
				snapCh <- snap
			}()

			var preSnapEvents []*corev1.WatchEvent
			var snap initialSnap
			snapReady := false
			for !snapReady {
				select {
				case snap = <-snapCh:
					snapReady = true
				case ev, ok := <-evCh:
					if !ok {
						evCh = nil
						continue
					}
					preSnapEvents = append(preSnapEvents, ev)
				case serr, ok := <-errCh:
					if !ok {
						errCh = nil
						continue
					}
					if serr != nil {
						if grpcstatus.Code(serr) == codes.Unimplemented {
							pollFallback = true
							closeStream()
							continue
						}
						closeStream()
						return WrapError(serr)
					}
				case <-followCtx.Done():
					closeStream()
					if opts.Timeout > 0 && errors.Is(followCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
						return timeoutErr(curRunID)
					}
					return followCtx.Err()
				}
			}

			if snap.err != nil {
				closeStream()
				return snap.err
			}

			noteParentStatus(snap.run)
			if nextID := checkSuperseded(); nextID != "" {
				closeStream()
				curRunID = nextID
				continue
			}

			// Emit initial durable parent logs (applying --tail N if requested).
			if opts.Tail > 0 && !opts.CollectOnly && !opts.JSONL {
				var initial strings.Builder
				parentAcc.addDurable(snap.logs, func(e followLogEntry) {
					initial.WriteString(e.chunk)
				})
				if !opts.Quiet && initial.Len() > 0 {
					fmt.Fprint(app.Stdout(), FilterLogText(initial.String(), LogFilterOptions{Tail: opts.Tail}, nil))
				}
			} else {
				parentAcc.addDurable(snap.logs, emitParentLog)
			}

			for _, c := range snap.children {
				childrenByID[c.GetId()] = c
			}
			syncPipeline(false)

			handleLogEvent := func(ev *corev1.WatchEvent) error {
				targetID := strings.TrimSpace(ev.GetRunId())
				if targetID == "" {
					targetID = strings.TrimSpace(ev.GetEntityId())
				}
				if targetID == "" {
					return nil
				}
				if targetID == curRunID {
					srcChanged, hasGap, unseq := parentAcc.bufferPush(ev)
					if unseq != nil {
						emitParentLog(*unseq)
						return nil
					}
					if srcChanged || hasGap {
						if derr := drainDurableRunLogsPagewise(s, curRunID, parentAcc, emitParentLog); derr != nil {
							return derr
						}
						parentAcc.flushAllBuffered(emitParentLog)
					} else {
						parentAcc.flushContiguous(emitParentLog)
					}
					return nil
				}
				if targetID == activeChildID || childrenByID[targetID] != nil {
					entry, ok := findEntryForChild(targetID)
					if !ok || entry.child == nil {
						return nil
					}
					ensureChildHeader(entry)
					cacc := getChildAcc(targetID)
					emitter := makeChildEmitter(entry.child, entry.index, entry.stepID)
					srcChanged, hasGap, unseq := cacc.bufferPush(ev)
					if unseq != nil {
						emitter(*unseq)
						return nil
					}
					if srcChanged || hasGap {
						if derr := drainDurableRunLogsPagewise(s, targetID, cacc, emitter); derr != nil {
							return derr
						}
						cacc.flushAllBuffered(emitter)
					} else {
						cacc.flushContiguous(emitter)
					}
				}
				return nil
			}

			handleResync := func() (supersededTo string, finished bool, rerr error) {
				if derr := drainDurableRunLogsPagewise(s, curRunID, parentAcc, emitParentLog); derr != nil {
					return "", false, derr
				}
				parentAcc.flushAllBuffered(emitParentLog)
				refreshed, gerr := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: curRunID})
				if gerr != nil {
					return "", false, WrapError(gerr)
				}
				noteParentStatus(refreshed)
				if nextID := checkSuperseded(); nextID != "" {
					return nextID, false, nil
				}
				if refreshed.GetAction() == "steps" {
					syncPipeline(true)
					if activeChildID != "" {
						if entry, ok := findEntryForChild(activeChildID); ok && entry.child != nil {
							cacc := getChildAcc(activeChildID)
							emitter := makeChildEmitter(entry.child, entry.index, entry.stepID)
							_ = drainDurableRunLogsPagewise(s, activeChildID, cacc, emitter)
							cacc.flushAllBuffered(emitter)
						}
					}
				}
				if automationRunFinal(refreshed.GetStatus()) {
					finalizeTerminal()
					return "", true, nil
				}
				return "", false, nil
			}

			processWatchEvent := func(ev *corev1.WatchEvent) (supersededTo string, finished bool, perr error) {
				if ev == nil {
					return "", false, nil
				}
				switch ev.GetKind() {
				case "run.log":
					if lerr := handleLogEvent(ev); lerr != nil {
						return "", false, lerr
					}
				case "automation.updated":
					ar := ev.GetAutomationRun()
					if ar == nil {
						return "", false, nil
					}
					if ar.GetId() == curRunID {
						noteParentStatus(ar)
						if nextID := checkSuperseded(); nextID != "" {
							return nextID, false, nil
						}
						if ar.GetAction() == "steps" {
							syncPipeline(false)
						}
						if automationRunFinal(ar.GetStatus()) {
							finalizeTerminal()
							return "", true, nil
						}
					} else if ar.GetParentRunId() == curRunID {
						childrenByID[ar.GetId()] = ar
						syncPipeline(false)
					}
				case "resync":
					return handleResync()
				case "snapshot":
					if currentRun != nil && automationRunFinal(currentRun.GetStatus()) {
						finalizeTerminal()
						return "", true, nil
					}
				}
				return "", false, nil
			}

			// Replay any push events buffered while loading the initial snapshot.
			supersededNext := ""
			doneThisRun := false
			for _, ev := range preSnapEvents {
				nextID, finished, perr := processWatchEvent(ev)
				if perr != nil {
					closeStream()
					return perr
				}
				if nextID != "" {
					supersededNext = nextID
					break
				}
				if finished {
					doneThisRun = true
					break
				}
			}
			if supersededNext != "" {
				closeStream()
				curRunID = supersededNext
				continue
			}
			if doneThisRun {
				return nil
			}
			if currentRun != nil && automationRunFinal(currentRun.GetStatus()) {
				finalizeTerminal()
				return nil
			}

			// Steady-state event loop (pure push when WatchEvents is supported;
			// compatibility polling fallback ONLY if server returns Unimplemented).
			var pollTicker *time.Ticker
			var pollC <-chan time.Time
			ensurePollFallback := func() {
				pollFallback = true
				closeStream()
				if pollTicker == nil {
					interval := autoFollowPollInterval
					if interval <= 0 {
						interval = 1500 * time.Millisecond
					}
					pollTicker = time.NewTicker(interval)
					pollC = pollTicker.C
				}
			}
			if pollFallback {
				ensurePollFallback()
			}
			stopResources := func() {
				if pollTicker != nil {
					pollTicker.Stop()
					pollTicker = nil
					pollC = nil
				}
				closeStream()
			}

			for {
				select {
				case serr, ok := <-errCh:
					if !ok {
						errCh = nil
						continue
					}
					if serr != nil {
						if grpcstatus.Code(serr) == codes.Unimplemented {
							ensurePollFallback()
							continue
						}
						stopResources()
						return WrapError(serr)
					}
				case ev, ok := <-evCh:
					if !ok {
						evCh = nil
						if errCh != nil {
							if serr := <-errCh; serr != nil {
								if grpcstatus.Code(serr) == codes.Unimplemented {
									ensurePollFallback()
									continue
								}
								stopResources()
								return WrapError(serr)
							}
						}
						if followCtx.Err() != nil {
							stopResources()
							if opts.Timeout > 0 && errors.Is(followCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
								return timeoutErr(curRunID)
							}
							return followCtx.Err()
						}
						// Unexpected clean stream close: resync durably and reopen.
						nextID, finished, rerr := handleResync()
						if rerr != nil {
							stopResources()
							return rerr
						}
						if nextID != "" {
							supersededNext = nextID
							break
						}
						if finished {
							stopResources()
							return nil
						}
						openStream(activeChildID)
						continue
					}
					nextID, finished, perr := processWatchEvent(ev)
					if perr != nil {
						stopResources()
						return perr
					}
					if nextID != "" {
						supersededNext = nextID
						break
					}
					if finished {
						stopResources()
						return nil
					}
				case <-pollC:
					nextID, finished, rerr := handleResync()
					if rerr != nil {
						stopResources()
						return rerr
					}
					if nextID != "" {
						supersededNext = nextID
						break
					}
					if finished {
						stopResources()
						return nil
					}
				case <-followCtx.Done():
					stopResources()
					if opts.Timeout > 0 && errors.Is(followCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
						return timeoutErr(curRunID)
					}
					return followCtx.Err()
				}
				if supersededNext != "" {
					break
				}
			}

			stopResources()
			curRunID = supersededNext
		}
	})
	if err != nil {
		return result, err
	}
	if result.FinalRun != nil && result.FinalRun.GetStatus() != "succeeded" {
		return result, automationRunFailureError(result.FinalRun)
	}
	return result, nil
}

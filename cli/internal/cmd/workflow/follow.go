package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

var workflowFollowPollInterval = 1500 * time.Millisecond

// FollowJSONLEvent is one newline-delimited JSON event emitted by
// `gs workflow run -f --jsonl` and `gs workflow logs -f --jsonl`.
type FollowJSONLEvent struct {
	Type         string             `json:"type"`
	Timestamp    string             `json:"timestamp,omitempty"`
	RunID        string             `json:"run_id,omitempty"`
	ParentRunID  string             `json:"parent_run_id,omitempty"`
	Workflow     string             `json:"workflow,omitempty"`
	Status       string             `json:"status,omitempty"`
	StepIndex    int32              `json:"step_index,omitempty"`
	StepID       string             `json:"step_id,omitempty"`
	StepName     string             `json:"step_name,omitempty"`
	SkipReason   string             `json:"skip_reason,omitempty"`
	Seq          int64              `json:"seq,omitempty"`
	Epoch        int32              `json:"execution_epoch,omitempty"`
	Stream       string             `json:"stream,omitempty"`
	Chunk        string             `json:"chunk,omitempty"`
	GapDroppedTo int64              `json:"gap_dropped_through_seq,omitempty"`
	GapReason    string             `json:"gap_reason,omitempty"`
	SupersededBy string             `json:"superseded_by,omitempty"`
	WebURL       string             `json:"web_url,omitempty"`
	Error        string             `json:"error,omitempty"`
	DurationMs   int64              `json:"duration_ms,omitempty"`
	Run          *WorkflowRunOutput `json:"run,omitempty"`
}

func emitFollowJSONL(app clibase.App, ev FollowJSONLEvent) {
	if raw, err := json.Marshal(ev); err == nil {
		fmt.Fprintln(app.Stdout(), string(raw))
	}
}

type followWorkflowOptions struct {
	Tail        int
	Quiet       bool
	JSONL       bool
	CollectOnly bool
	Timeout     time.Duration
	Direct      bool
}

type followWorkflowResult struct {
	FinalRun *corev1.WorkflowRun
	Logs     []*corev1.WorkflowRunLog
}

type runLogAcc struct {
	runID        string
	epoch        int32
	deliveredSeq int64
	buffered     map[int64]*corev1.WorkflowRunLog
	collected    []*corev1.WorkflowRunLog
}

func newRunLogAcc(runID string) *runLogAcc {
	return &runLogAcc{runID: strings.TrimSpace(runID)}
}

func (a *runLogAcc) resetEpochIfChanged(epoch int32) {
	if epoch <= 0 {
		return
	}
	if a.epoch > 0 && a.epoch != epoch {
		a.deliveredSeq = 0
		clear(a.buffered)
	}
	a.epoch = epoch
}

func (a *runLogAcc) addDurable(logs []*corev1.WorkflowRunLog, emit func(*corev1.WorkflowRunLog)) {
	for _, l := range logs {
		if l == nil {
			continue
		}
		a.resetEpochIfChanged(l.GetExecutionEpoch())
		seq := l.GetSeq()
		if seq > 0 && seq <= a.deliveredSeq {
			continue
		}
		entry := &corev1.WorkflowRunLog{
			Seq:            seq,
			ExecutionEpoch: l.GetExecutionEpoch(),
			Stream:         clibase.FirstNonEmpty(l.GetStream(), "stdout"),
			Chunk:          l.GetChunk(),
			CreatedAt:      l.GetCreatedAt(),
		}
		if seq > a.deliveredSeq {
			a.deliveredSeq = seq
		}
		delete(a.buffered, seq)
		a.collected = append(a.collected, entry)
		if emit != nil {
			emit(entry)
		}
	}
}

func (a *runLogAcc) addPush(ev *corev1.WatchEvent, emit func(*corev1.WorkflowRunLog)) (hasGap bool) {
	if ev == nil {
		return false
	}
	a.resetEpochIfChanged(ev.GetLogExecutionEpoch())
	seq := ev.GetLogSeq()
	entry := &corev1.WorkflowRunLog{
		Seq:            seq,
		ExecutionEpoch: ev.GetLogExecutionEpoch(),
		Stream:         clibase.FirstNonEmpty(ev.GetLogStream(), "stdout"),
		Chunk:          ev.GetLogChunk(),
		CreatedAt:      ev.GetTimestamp(),
	}
	if seq <= 0 {
		if entry.Chunk != "" {
			a.collected = append(a.collected, entry)
			if emit != nil {
				emit(entry)
			}
		}
		return false
	}
	if seq <= a.deliveredSeq {
		return false
	}
	if a.buffered == nil {
		a.buffered = map[int64]*corev1.WorkflowRunLog{}
	}
	a.buffered[seq] = entry
	a.flushContiguous(emit)
	return len(a.buffered) > 0
}

func (a *runLogAcc) flushContiguous(emit func(*corev1.WorkflowRunLog)) {
	for {
		next := a.deliveredSeq + 1
		entry, ok := a.buffered[next]
		if !ok {
			return
		}
		delete(a.buffered, next)
		a.deliveredSeq = next
		a.collected = append(a.collected, entry)
		if emit != nil {
			emit(entry)
		}
	}
}

func (a *runLogAcc) flushAll(emit func(*corev1.WorkflowRunLog)) {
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
		a.collected = append(a.collected, entry)
		if emit != nil {
			emit(entry)
		}
	}
}

func followWorkflowRun(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, initial *corev1.WorkflowRun, in followWorkflowOptions) (followWorkflowResult, error) {
	if initial == nil {
		return followWorkflowResult{}, nil
	}
	cur := initial
	runID := cur.GetId()
	acc := newRunLogAcc(runID)

	emitLog := func(l *corev1.WorkflowRunLog) {
		if in.CollectOnly || in.Quiet {
			return
		}
		if in.JSONL {
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:      "log",
				Timestamp: l.GetCreatedAt(),
				RunID:     runID,
				Workflow:  cur.GetWorkflowId(),
				Seq:       l.GetSeq(),
				Epoch:     l.GetExecutionEpoch(),
				Stream:    clibase.FirstNonEmpty(l.GetStream(), "stdout"),
				Chunk:     l.GetChunk(),
			})
			return
		}
		_, _ = io.WriteString(app.Stdout(), l.GetChunk())
	}

	syncDurable := func() error {
		resp, err := s.Workflow().ListRunLogs(s.Ctx(), &corev1.ListRunLogsRequest{
			RunId:    runID,
			AfterSeq: acc.deliveredSeq,
			Limit:    500,
		})
		if err != nil {
			return WrapError(err)
		}
		acc.addDurable(resp.GetLogs(), emitLog)
		for resp.GetHasMore() {
			nextSeq := resp.GetNextAfterSeq()
			if nextSeq <= acc.deliveredSeq {
				break
			}
			resp, err = s.Workflow().ListRunLogs(s.Ctx(), &corev1.ListRunLogsRequest{
				RunId:    runID,
				AfterSeq: acc.deliveredSeq,
				Limit:    500,
			})
			if err != nil {
				return WrapError(err)
			}
			acc.addDurable(resp.GetLogs(), emitLog)
		}
		return nil
	}

	// Drain already-stored durable logs first.
	if err := syncDurable(); err != nil {
		return followWorkflowResult{}, err
	}

	lastStatus := workflowRunDisplayStatus(cur)
	if in.JSONL {
		emitFollowJSONL(app, FollowJSONLEvent{
			Type:     "status",
			RunID:    runID,
			Workflow: cur.GetWorkflowId(),
			Status:   lastStatus,
		})
	}

	if isTerminalWorkflowRun(cur) {
		acc.flushAll(emitLog)
		emitFollowSummary(app, cur, in)
		return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, nil
	}

	var (
		evCh       <-chan *corev1.WatchEvent
		errCh      <-chan error
		pollTicker *time.Ticker
		pollC      <-chan time.Time
	)
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	defer func() {
		if pollTicker != nil {
			pollTicker.Stop()
		}
	}()

	enablePollFallback := func() {
		streamCancel()
		evCh = nil
		errCh = nil
		if pollTicker == nil {
			interval := workflowFollowPollInterval
			if interval <= 0 {
				interval = 1500 * time.Millisecond
			}
			pollTicker = time.NewTicker(interval)
			pollC = pollTicker.C
		}
	}

	if s.Conn() != nil {
		logAfter := map[string]int64{}
		if acc.deliveredSeq > 0 {
			logAfter[runID] = acc.deliveredSeq
		}
		evCh, errCh = openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
			RunIds:          []string{runID},
			LogRunIds:       []string{runID},
			LogAfterSeq:     logAfter,
			IncludeSnapshot: true,
		})
	} else {
		enablePollFallback()
	}

	refreshState := func() (bool, error) {
		latest, err := s.Workflow().GetRun(s.Ctx(), &corev1.GetRunRequest{RunId: runID})
		if err != nil {
			return false, WrapError(err)
		}
		if latest != nil {
			cur = latest
			st := workflowRunDisplayStatus(cur)
			if st != lastStatus {
				lastStatus = st
				if in.JSONL {
					emitFollowJSONL(app, FollowJSONLEvent{
						Type:     "status",
						RunID:    runID,
						Workflow: cur.GetWorkflowId(),
						Status:   st,
					})
				}
			}
		}
		_ = syncDurable()
		if isTerminalWorkflowRun(cur) {
			acc.flushAll(emitLog)
			emitFollowSummary(app, cur, in)
			return true, nil
		}
		return false, nil
	}

	// Post-subscribe sync closes any race window.
	if done, err := refreshState(); err != nil || done {
		return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, err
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
					enablePollFallback()
					continue
				}
				return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, WrapError(serr)
			}
		case ev, ok := <-evCh:
			if !ok {
				evCh = nil
				if errCh != nil {
					if serr := <-errCh; serr != nil {
						if grpcstatus.Code(serr) == codes.Unimplemented {
							enablePollFallback()
							continue
						}
						return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, WrapError(serr)
					}
				}
				if ctx.Err() != nil {
					return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, ctx.Err()
				}
				enablePollFallback()
				continue
			}
			switch ev.GetKind() {
			case "run.log":
				if evRun := clibase.FirstNonEmpty(ev.GetRunId(), ev.GetEntityId()); evRun != "" && evRun != runID {
					continue
				}
				if hasGap := acc.addPush(ev, emitLog); hasGap {
					_ = syncDurable()
					acc.flushContiguous(emitLog)
				}
			case "run.log.gap":
				if evRun := clibase.FirstNonEmpty(ev.GetRunId(), ev.GetEntityId()); evRun != "" && evRun != runID {
					continue
				}
				dropped := ev.GetLogGapDroppedThroughSeq()
				if dropped > acc.deliveredSeq {
					acc.deliveredSeq = dropped
				}
				if in.JSONL {
					emitFollowJSONL(app, FollowJSONLEvent{
						Type:         "log_gap",
						RunID:        runID,
						Workflow:     cur.GetWorkflowId(),
						GapDroppedTo: dropped,
						GapReason:    ev.GetLogGapReason(),
					})
				} else if !in.Quiet && !in.CollectOnly {
					fmt.Fprintf(app.Stderr(), "[gitslice] log gap through seq %d (%s); resyncing...\n", dropped, clibase.FirstNonEmpty(ev.GetLogGapReason(), "evicted"))
				}
				_ = syncDurable()
			case "run.updated":
				if wr := ev.GetWorkflowRun(); wr != nil && wr.GetId() == runID {
					cur = wr
					st := workflowRunDisplayStatus(cur)
					if st != lastStatus {
						lastStatus = st
						if in.JSONL {
							emitFollowJSONL(app, FollowJSONLEvent{
								Type:     "status",
								RunID:    runID,
								Workflow: cur.GetWorkflowId(),
								Status:   st,
							})
						}
					}
					if isTerminalWorkflowRun(cur) {
						_ = syncDurable()
						acc.flushAll(emitLog)
						emitFollowSummary(app, cur, in)
						return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, nil
					}
				}
			case "resync", "snapshot":
				if done, err := refreshState(); err != nil || done {
					return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, err
				}
			}
		case <-pollC:
			if done, err := refreshState(); err != nil || done {
				return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, err
			}
		case <-ctx.Done():
			return followWorkflowResult{FinalRun: cur, Logs: acc.collected}, ctx.Err()
		}
	}
}

func emitFollowSummary(app clibase.App, run *corev1.WorkflowRun, in followWorkflowOptions) {
	if !in.JSONL || run == nil {
		return
	}
	out := workflowRunToOutput(run)
	emitFollowJSONL(app, FollowJSONLEvent{
		Type:       "summary",
		RunID:      out.ID,
		Workflow:   out.Workflow,
		Status:     out.Status,
		WebURL:     out.WebURL,
		Error:      clibase.FirstNonEmpty(out.Error, out.Reason),
		DurationMs: out.DurationMs,
		Run:        &out,
	})
}

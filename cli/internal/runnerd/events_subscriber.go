package runnerd

import (
	"strings"
	"sync"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type localEventSubscriber struct {
	id                 int64
	changesetIDs       map[string]struct{}
	runIDs             map[string]struct{}
	sliceRefs          map[string]LocalSliceRef
	accountRunners     map[string]struct{}
	accountWorkflows   map[string]struct{}
	logRunIDs          map[string]struct{}
	pendingLogAfterSeq map[string]int64
	pendingSinceCursor string
	includeInbox       bool
	includeSnapshot    bool
	snapshotSent       bool
	events             chan []byte
	done               chan struct{}
	closeMu            sync.Mutex
	closed             bool
	onClose            func()
}

func (s *localEventSubscriber) setOnClose(fn func()) {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		if fn != nil {
			fn()
		}
		return
	}
	s.onClose = fn
	s.closeMu.Unlock()
}

func (s *localEventSubscriber) isClosed() bool {
	s.closeMu.Lock()
	closed := s.closed
	s.closeMu.Unlock()
	return closed
}

func (s *localEventSubscriber) closeDone() {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	fn := s.onClose
	s.onClose = nil
	close(s.done)
	s.closeMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *localEventSubscriber) matchesChangeset(id string) bool {
	if len(s.changesetIDs) == 0 {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	_, ok := s.changesetIDs[id]
	return ok
}

func (s *localEventSubscriber) matchesWorkflowRun(id string) bool {
	if len(s.runIDs) == 0 {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	_, ok := s.runIDs[id]
	return ok
}

func (s *localEventSubscriber) matchesSlice(ref *corev1.SliceRef) bool {
	if ref == nil || len(s.sliceRefs) == 0 {
		return false
	}
	key, _, ok := normalizeLocalSliceKey(ref.GetAccount(), ref.GetSlice())
	if !ok {
		return false
	}
	_, matched := s.sliceRefs[key]
	return matched
}

func (s *localEventSubscriber) matchesAccountRunner(acct string) bool {
	if len(s.accountRunners) == 0 {
		return false
	}
	acct = strings.ToLower(strings.TrimSpace(acct))
	if acct == "" {
		return false
	}
	_, ok := s.accountRunners[acct]
	return ok
}

func (s *localEventSubscriber) matchesAccountWorkflow(acct string) bool {
	if len(s.accountWorkflows) == 0 {
		return false
	}
	acct = strings.ToLower(strings.TrimSpace(acct))
	if acct == "" {
		return false
	}
	_, ok := s.accountWorkflows[acct]
	return ok
}

func (s *localEventSubscriber) matchesLogRun(id string) bool {
	if len(s.logRunIDs) == 0 {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	_, ok := s.logRunIDs[id]
	return ok
}

func (s *localEventSubscriber) matchesLocked(ev *corev1.WatchEvent) bool {
	if ev == nil {
		return false
	}
	switch ev.GetKind() {
	case "snapshot":
		if !s.includeSnapshot || s.snapshotSent {
			return false
		}
		s.snapshotSent = true
		return true
	case "resync":
		return true
	case "heartbeat":
		return false
	case "notification.created", "notification.updated":
		return s.includeInbox
	case "runner.updated":
		return s.matchesAccountRunner(ev.GetAccount()) || s.matchesAccountRunner(ev.GetRunner().GetAccount())
	case "account.workflows.updated":
		return s.matchesAccountWorkflow(ev.GetAccount()) || s.matchesAccountWorkflow(ev.GetWorkflowRun().GetAccount())
	case "run.log", "run.log.gap":
		return s.matchesLogRun(ev.GetRunId()) || s.matchesLogRun(ev.GetEntityId())
	case "issue.updated", "release.updated", "mirror.updated", "slice.updated":
		return s.matchesSlice(ev.GetSlice())
	case "review.updated":
		return s.matchesChangeset(ev.GetChangesetId()) ||
			s.matchesChangeset(ev.GetChangeset().GetId()) ||
			s.matchesSlice(ev.GetSlice()) ||
			s.matchesSlice(ev.GetChangeset().GetAuthoringSlice())
	case "run.updated":
		if s.matchesWorkflowRun(ev.GetRunId()) {
			return true
		}
		if s.matchesAccountWorkflow(ev.GetAccount()) {
			return true
		}
		if wr := ev.GetWorkflowRun(); wr != nil {
			if s.matchesWorkflowRun(wr.GetId()) || s.matchesWorkflowRun(wr.GetParentRunId()) || s.matchesWorkflowRun(wr.GetRootRunId()) {
				return true
			}
			if s.matchesChangeset(wr.GetChangesetId()) || s.matchesAccountWorkflow(wr.GetAccount()) {
				return true
			}
		}
		return s.matchesChangeset(ev.GetChangesetId()) || s.matchesSlice(ev.GetSlice())
	default:
		return s.matchesChangeset(ev.GetChangesetId()) ||
			s.matchesChangeset(ev.GetChangeset().GetId()) ||
			s.matchesChangeset(ev.GetCheckVerdict().GetChangesetId()) ||
			s.matchesSlice(ev.GetSlice()) ||
			s.matchesSlice(ev.GetChangeset().GetAuthoringSlice())
	}
}

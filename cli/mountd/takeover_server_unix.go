//go:build linux || darwin

package mountd

import (
	"encoding/json"
	"net"
	"os"
	"sort"
	"time"
)

type takeoverWorkspaceRef struct {
	id string
	w  *AttachedWorkspace
}

func (s *Supervisor) waitInFlightDrain(timeout time.Duration) error {
	done := make(chan struct{})
	go func() {
		s.attachingWG.Wait()
		s.ctrlWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return NewError("takeover_timeout", "timed out waiting for in-flight mount operations to drain", "Retry gs mount restart once active mount operations finish.")
	}
}

// snapshotActiveWorkspaces returns active workspaces sorted by ID, skipping any
// already tearing down via normal unmount.
func (s *Supervisor) snapshotActiveWorkspaces() []takeoverWorkspaceRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.workspaces))
	for id := range s.workspaces {
		if s.unmounting[id] {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	snapshot := make([]takeoverWorkspaceRef, 0, len(ids))
	for _, id := range ids {
		snapshot = append(snapshot, takeoverWorkspaceRef{id: id, w: s.workspaces[id]})
	}
	return snapshot
}

// serveTakeover handles Op:"takeover" on the old supervisor's control socket.
func (s *Supervisor) serveTakeover(conn net.Conn) {
	uconn, ok := conn.(*net.UnixConn)
	if !ok {
		s.logger.Printf("takeover rejected: connection is not a Unix domain socket")
		return
	}
	_ = uconn.SetDeadline(time.Now().Add(defaultTakeoverTimeout))

	sendErrHeader := func(err error) {
		raw, mErr := json.Marshal(takeoverHeaderError(err))
		if mErr != nil {
			return
		}
		_ = writeTakeoverFrame(uconn, raw, nil)
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		sendErrHeader(NewError("supervisor_shutting_down", "mount supervisor is shutting down", "Retry the command in a moment."))
		return
	}
	if s.takingOver || s.takenOver {
		s.mu.Unlock()
		sendErrHeader(NewError("takeover_in_progress", "mount supervisor takeover is already in progress", "Wait for the active restart to finish."))
		return
	}
	s.takingOver = true
	s.takeoverDone = make(chan struct{})
	s.mu.Unlock()

	type exportedWS struct {
		id   string
		w    *AttachedWorkspace
		exp  TakeoverExport
		meta TakeoverWorkspaceMeta
	}

	var ownedFDs []int
	defer func() {
		closeFDs(ownedFDs)
	}()

	provider := s.provider()
	var exported []exportedWS

	rollback := func() {
		closeFDs(ownedFDs)
		ownedFDs = nil
		for i := len(exported) - 1; i >= 0; i-- {
			if err := provider.RollbackExport(exported[i].w); err != nil {
				s.logger.Printf("takeover rollback failed for %s: %v", exported[i].id, err)
			}
		}
		s.mu.Lock()
		s.takingOver = false
		ch := s.takeoverDone
		s.takeoverDone = nil
		s.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}

	if err := s.waitInFlightDrain(defaultTakeoverTimeout / 2); err != nil {
		rollback()
		sendErrHeader(err)
		return
	}

	snapshot := s.snapshotActiveWorkspaces()

	for _, item := range snapshot {
		exp, err := provider.Export(item.w)
		if err != nil {
			s.logger.Printf("takeover export failed for %s: %v", item.id, err)
			rollback()
			sendErrHeader(err)
			return
		}
		if exp.HasFD {
			ownedFDs = append(ownedFDs, exp.FD)
		}
		exported = append(exported, exportedWS{
			id:   item.id,
			w:    item.w,
			exp:  exp,
			meta: buildTakeoverWorkspaceMeta(item.w, exp),
		})
	}

	hdrBytes, err := json.Marshal(takeoverHeader{
		Version:        TakeoverProtocolVersion,
		PID:            os.Getpid(),
		WorkspaceCount: len(exported),
	})
	if err != nil {
		rollback()
		sendErrHeader(err)
		return
	}
	if err := writeTakeoverFrame(uconn, hdrBytes, nil); err != nil {
		s.logger.Printf("takeover header write failed: %v", err)
		rollback()
		return
	}

	for _, item := range exported {
		metaBytes, err := json.Marshal(item.meta)
		if err != nil {
			s.logger.Printf("takeover metadata marshal failed for %s: %v", item.id, err)
			rollback()
			return
		}
		var fds []int
		if item.exp.HasFD {
			fds = []int{item.exp.FD}
		}
		if err := writeTakeoverFrame(uconn, metaBytes, fds); err != nil {
			s.logger.Printf("takeover frame write failed for %s: %v", item.id, err)
			rollback()
			return
		}
	}

	ackBytes, strayFDs, err := readTakeoverFrame(uconn)
	closeFDs(strayFDs)
	if err != nil {
		s.logger.Printf("takeover aborted before ACK: %v", err)
		rollback()
		return
	}
	var ack takeoverAck
	if err := json.Unmarshal(ackBytes, &ack); err != nil || !ack.OK {
		reason := ack.Error
		if err != nil {
			reason = err.Error()
		}
		s.logger.Printf("takeover rejected by new supervisor: %s", reason)
		rollback()
		return
	}

	// ACK received: commit handoff without unmounting any workspace and without
	// unlinking any socket now owned by the new supervisor.
	s.mu.Lock()
	s.takenOver = true
	s.shuttingDown = true
	s.takingOver = false
	doneCh := s.takeoverDone
	s.takeoverDone = nil
	oldControls := make([]*wsControl, 0, len(exported))
	for _, item := range exported {
		if ctrl := s.controls[item.id]; ctrl != nil {
			oldControls = append(oldControls, ctrl)
			delete(s.controls, item.id)
		}
		if s.workspaces[item.id] == item.w {
			delete(s.workspaces, item.id)
		}
	}
	listener := s.listener
	s.mu.Unlock()

	if doneCh != nil {
		close(doneCh)
	}
	for _, ctrl := range oldControls {
		ctrl.close(false)
	}
	for _, item := range exported {
		provider.ReleaseAfterTakeover(item.w)
		item.w.Close()
	}
	closeFDs(ownedFDs)
	ownedFDs = nil

	// Wait for all exported and concurrently unmounting workspace watchers to
	// finish cleanup before confirming takeoverDone so no old goroutine can
	// unlink a socket after the new supervisor renames/re-attaches.
	s.waitTakeoverCleanup()

	if listener != nil {
		disableListenerUnlink(listener)
		_ = listener.Close()
	}

	if doneBytes, err := json.Marshal(takeoverDone{OK: true}); err == nil {
		_ = writeTakeoverFrame(uconn, doneBytes, nil)
	}
	s.logger.Printf("takeover ACK from pid %d: handed off %d workspace(s)", ack.PID, len(exported))
	s.signalTakeoverExit()
}

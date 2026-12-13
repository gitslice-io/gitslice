//go:build linux || darwin

package mountd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

type receivedTakeoverWS struct {
	meta TakeoverWorkspaceMeta
	fd   int
}

type adoptedTakeoverWS struct {
	meta      TakeoverWorkspaceMeta
	w         *AttachedWorkspace
	listener  net.Listener
	tmpPath   string
	finalPath string
	ctrl      *wsControl
	renamed   bool
}

func (s *Supervisor) performTakeover(socket string) (net.Listener, int, []string, error) {
	if err := VerifyRuntimeDir(filepath.Dir(socket)); err != nil {
		return nil, 0, nil, NewError("unsafe_runtime_dir", err.Error(), "Check runtime directory ownership and permissions (must be 0700).")
	}
	rawConn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	uconn, ok := rawConn.(*net.UnixConn)
	if !ok {
		_ = rawConn.Close()
		return nil, 0, nil, errors.New("takeover socket is not a Unix domain connection")
	}
	defer uconn.Close()

	if err := s.checkPeerUID(uconn); err != nil {
		return nil, 0, nil, NewError("peer_uid_mismatch", err.Error(), "Refusing takeover with a supervisor owned by a different user.")
	}
	_ = uconn.SetDeadline(time.Now().Add(defaultTakeoverTimeout))

	reqBytes, err := json.Marshal(SupervisorRequest{Op: "takeover"})
	if err != nil {
		return nil, 0, nil, err
	}
	reqBytes = append(reqBytes, '\n')
	if _, err := uconn.Write(reqBytes); err != nil {
		return nil, 0, nil, fmt.Errorf("send takeover request: %w", err)
	}

	var receivedFDs []int
	defer func() {
		closeFDs(receivedFDs)
	}()

	hdr, err := readTakeoverHeader(uconn)
	if err != nil {
		return nil, 0, nil, err
	}

	sendNack := func(reason string) {
		closeFDs(receivedFDs)
		receivedFDs = nil
		if raw, err := json.Marshal(takeoverAck{OK: false, PID: os.Getpid(), Error: reason}); err == nil {
			_ = writeTakeoverFrame(uconn, raw, nil)
		}
	}

	received, err := readTakeoverWorkspaces(uconn, hdr.WorkspaceCount, &receivedFDs, sendNack)
	if err != nil {
		return nil, 0, nil, err
	}

	provider := s.provider()
	pooledEnv := s.pooledEnv()

	adopted := make([]*adoptedTakeoverWS, 0, len(received))

	var supListener net.Listener
	var supTmpPath string
	committed := false
	cleanedUp := false
	cleanupAdopted := func() {
		if cleanedUp {
			return
		}
		cleanedUp = true
		s.mu.Lock()
		for _, a := range adopted {
			if s.workspaces[a.meta.Record.ID] == a.w {
				delete(s.workspaces, a.meta.Record.ID)
			}
			delete(s.controls, a.meta.Record.ID)
		}
		if s.listener == supListener {
			s.listener = nil
		}
		s.mu.Unlock()
		for _, a := range adopted {
			if a.listener != nil {
				_ = a.listener.Close()
			}
			if !a.renamed && a.tmpPath != "" {
				_ = os.Remove(a.tmpPath)
			}
			// Detach without unmounting so the old supervisor can roll back cleanly.
			provider.ReleaseAfterTakeover(a.w)
			a.w.Close()
		}
		if !committed && supListener != nil {
			_ = supListener.Close()
			if supTmpPath != "" {
				_ = os.Remove(supTmpPath)
			}
		}
		closeFDs(receivedFDs)
		receivedFDs = nil
	}
	defer func() {
		if !committed {
			cleanupAdopted()
		}
	}()

	abortAndNack := func(reason string) {
		// Always detach/close all adopted handles and received FDs BEFORE
		// sending NACK so the old supervisor never resumes while the new
		// supervisor still reads from the same mount FD.
		cleanupAdopted()
		sendNack(reason)
	}

	// Pre-validate every target socket path before adopting or committing.
	if err := verifySocketReplaceTarget(socket); err != nil {
		abortAndNack("invalid supervisor socket target: " + err.Error())
		return nil, 0, nil, err
	}
	for _, item := range received {
		finalPath := ControlPath(s.env.RuntimeDir, item.meta.Record.ID)
		if err := verifySocketReplaceTarget(finalPath); err != nil {
			abortAndNack("invalid workspace control socket target " + item.meta.Record.ID + ": " + err.Error())
			return nil, 0, nil, err
		}
	}

	supListener, supTmpPath, err = listenTempControlSocket(filepath.Dir(socket))
	if err != nil {
		abortAndNack("bind replacement supervisor socket: " + err.Error())
		return nil, 0, nil, fmt.Errorf("bind replacement supervisor socket: %w", err)
	}

	for _, item := range received {
		w, err := provider.Adopt(s.ctx, pooledEnv, item.meta, item.fd, s.logf)
		if err != nil {
			abortAndNack("adopt " + item.meta.Record.ID + ": " + err.Error())
			return nil, 0, nil, fmt.Errorf("adopt workspace %s: %w", item.meta.Record.ID, err)
		}
		wsListener, wsTmpPath, err := listenTempControlSocket(s.env.RuntimeDir)
		if err != nil {
			provider.ReleaseAfterTakeover(w)
			w.Close()
			abortAndNack("bind workspace control socket " + item.meta.Record.ID + ": " + err.Error())
			return nil, 0, nil, fmt.Errorf("bind workspace control socket %s: %w", item.meta.Record.ID, err)
		}
		finalPath := ControlPath(s.env.RuntimeDir, item.meta.Record.ID)
		adopted = append(adopted, &adoptedTakeoverWS{
			meta:      item.meta,
			w:         w,
			listener:  wsListener,
			tmpPath:   wsTmpPath,
			finalPath: finalPath,
			ctrl:      &wsControl{listener: wsListener, socketPath: wsTmpPath},
		})
	}

	// Register workspaces and start accept loops on temp sockets BEFORE sending
	// ACK, without touching any live socket paths on disk yet.
	s.mu.Lock()
	s.listener = supListener
	wsIDs := make([]string, 0, len(adopted))
	for _, a := range adopted {
		s.workspaces[a.meta.Record.ID] = a.w
		s.controls[a.meta.Record.ID] = a.ctrl
		wsIDs = append(wsIDs, a.meta.Record.ID)
	}
	if len(adopted) == 0 {
		s.idleSince = time.Now()
	}
	s.mu.Unlock()

	for _, a := range adopted {
		go ServeMountControl(a.listener, s.wrapWorkspaceHandle(a.w))
	}
	go s.acceptLoop(supListener)

	// Two-phase commit: send ACK and require explicit takeoverDone{OK: true}
	// from the old supervisor BEFORE replacing any live socket paths on disk.
	// If the old supervisor timed out or disconnected before committing, we
	// abort cleanly without split-brain or touching existing sockets.
	if err := exchangeTakeoverCommit(uconn); err != nil {
		cleanupAdopted()
		return nil, 0, nil, err
	}

	// Old supervisor is now detached, drained, and closed without unlinking.
	// Atomically swap per-workspace control sockets and the supervisor socket.
	for _, a := range adopted {
		if err := os.Rename(a.tmpPath, a.finalPath); err != nil {
			return nil, 0, nil, fmt.Errorf("replace control socket %s: %w", a.meta.Record.ID, err)
		}
		a.renamed = true
		s.mu.Lock()
		a.ctrl.socketPath = a.finalPath
		s.mu.Unlock()
	}
	if err := os.Rename(supTmpPath, socket); err != nil {
		return nil, 0, nil, fmt.Errorf("replace supervisor socket: %w", err)
	}

	committed = true
	s.mu.Lock()
	s.done.Add(len(adopted))
	s.mu.Unlock()
	for _, a := range adopted {
		go s.watchWorkspace(a.meta.Record.ID, a.meta.Record.MountPath, a.w)
	}

	return supListener, hdr.PID, wsIDs, nil
}

func readTakeoverHeader(uconn *net.UnixConn) (takeoverHeader, error) {
	hdrBytes, hdrFDs, err := readTakeoverFrame(uconn)
	if len(hdrFDs) > 0 {
		closeFDs(hdrFDs)
		return takeoverHeader{}, errors.New("unexpected file descriptors in takeover header")
	}
	if err != nil {
		return takeoverHeader{}, fmt.Errorf("read takeover header: %w", err)
	}
	var hdr takeoverHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return takeoverHeader{}, fmt.Errorf("decode takeover header: %w", err)
	}
	if hdr.Error != "" {
		code := hdr.ErrorCode
		if code == "" {
			code = "takeover_failed"
		}
		return takeoverHeader{}, NewError(code, hdr.Error, hdr.Hint)
	}
	if hdr.Version != TakeoverProtocolVersion {
		return takeoverHeader{}, fmt.Errorf("unsupported takeover protocol version %d (want %d)", hdr.Version, TakeoverProtocolVersion)
	}
	if hdr.WorkspaceCount < 0 || hdr.WorkspaceCount > maxTakeoverWorkspaces {
		return takeoverHeader{}, fmt.Errorf("invalid takeover workspace count %d", hdr.WorkspaceCount)
	}
	return hdr, nil
}

func readTakeoverWorkspaces(uconn *net.UnixConn, count int, receivedFDs *[]int, sendNack func(reason string)) ([]receivedTakeoverWS, error) {
	received := make([]receivedTakeoverWS, 0, count)
	seenIDs := make(map[string]bool, count)

	for i := 0; i < count; i++ {
		payload, fds, err := readTakeoverFrame(uconn)
		if err != nil {
			return nil, fmt.Errorf("read takeover workspace %d: %w", i, err)
		}
		*receivedFDs = append(*receivedFDs, fds...)

		var meta TakeoverWorkspaceMeta
		if err := json.Unmarshal(payload, &meta); err != nil {
			sendNack("invalid workspace metadata: " + err.Error())
			return nil, fmt.Errorf("decode takeover workspace %d: %w", i, err)
		}
		if err := ValidateID(meta.Record.ID); err != nil {
			sendNack("invalid workspace id: " + meta.Record.ID)
			return nil, err
		}
		if seenIDs[meta.Record.ID] {
			sendNack("duplicate workspace id: " + meta.Record.ID)
			return nil, fmt.Errorf("duplicate workspace id %q in takeover", meta.Record.ID)
		}
		seenIDs[meta.Record.ID] = true

		fd := -1
		if meta.HasFD {
			if len(fds) != 1 {
				sendNack(fmt.Sprintf("workspace %s expected 1 fd, got %d", meta.Record.ID, len(fds)))
				return nil, fmt.Errorf("workspace %s expected 1 fd, got %d", meta.Record.ID, len(fds))
			}
			fd = fds[0]
		} else if len(fds) != 0 {
			sendNack(fmt.Sprintf("workspace %s expected 0 fds, got %d", meta.Record.ID, len(fds)))
			return nil, fmt.Errorf("workspace %s expected 0 fds, got %d", meta.Record.ID, len(fds))
		}
		received = append(received, receivedTakeoverWS{meta: meta, fd: fd})
	}
	return received, nil
}

func exchangeTakeoverCommit(uconn *net.UnixConn) error {
	ackBytes, err := json.Marshal(takeoverAck{OK: true, PID: os.Getpid()})
	if err != nil {
		return fmt.Errorf("marshal takeover ACK: %w", err)
	}
	if err := writeTakeoverFrame(uconn, ackBytes, nil); err != nil {
		return fmt.Errorf("send takeover ACK: %w", err)
	}

	_ = uconn.SetReadDeadline(time.Now().Add(defaultTakeoverTimeout))
	doneBytes, doneFDs, err := readTakeoverFrame(uconn)
	closeFDs(doneFDs)
	if err != nil {
		return fmt.Errorf("old supervisor did not confirm takeover: %w", err)
	}
	var done takeoverDone
	if err := json.Unmarshal(doneBytes, &done); err != nil || !done.OK {
		if err != nil {
			return fmt.Errorf("decode takeover confirmation: %w", err)
		}
		return errors.New("old supervisor rejected takeover confirmation")
	}
	return nil
}

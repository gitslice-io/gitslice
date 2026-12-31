package runnerd

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// HasEventSubscribers reports whether local CLI watchers are currently
// multiplexing through this daemon's Connect stream.
func (d *Daemon) HasEventSubscribers() bool {
	return d != nil && d.eventRelay != nil && d.eventRelay.count() > 0
}

// HandleEventNotice forwards a WatchEvent pushed over RunnerService.Connect to
// any matching local Unix socket subscribers.
func (d *Daemon) HandleEventNotice(ev *corev1.WatchEvent) {
	if d == nil || d.eventRelay == nil {
		return
	}
	if d.eventRelay.fanOut(ev) > 0 {
		go func() {
			_ = d.syncEventSubscriptions(context.Background())
			d.NotifyIdle()
		}()
	}
}

func (d *Daemon) syncEventSubscriptions(ctx context.Context) error {
	if d == nil || d.eventRelay == nil {
		return nil
	}
	d.subSyncMu.Lock()
	defer d.subSyncMu.Unlock()
	sub, syncedPending := d.eventRelay.aggregateWithSync()
	if ctx == nil {
		ctx = context.Background()
	}
	sendCtx, cancel := context.WithTimeout(ctx, eventsSocketSyncTimeout)
	defer cancel()
	if err := d.sendDaemonMessage(sendCtx, SubscribeEventsDaemonMessage(sub)); err != nil {
		return err
	}
	d.eventRelay.markSynced(syncedPending, sub.GetSinceCursor())
	return nil
}

func (d *Daemon) startEventsSocketServer(ctx context.Context) func() {
	sockPath := strings.TrimSpace(d.EventsSocket)
	if sockPath == "" || runtime.GOOS == "windows" {
		return func() {}
	}
	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return func() {}
	}
	// Tighten existing ~/.gitslice directory permissions when it is our private dir.
	if filepath.Base(dir) == ".gitslice" {
		_ = os.Chmod(dir, 0o700)
	}
	// Only remove an existing socket file if no live process is listening on it.
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return func() {}
		}
		if probe, derr := net.DialTimeout("unix", sockPath, 150*time.Millisecond); derr == nil {
			_ = probe.Close()
			return func() {}
		}
		_ = os.Remove(sockPath)
	}
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		return func() {}
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = lis.Close()
		_ = os.Remove(sockPath)
		return func() {}
	}
	sockInfo, _ := os.Lstat(sockPath)

	go func() {
		<-ctx.Done()
		_ = lis.Close()
	}()
	go func() {
		for {
			conn, aerr := lis.Accept()
			if aerr != nil {
				return
			}
			go d.serveLocalEventConn(ctx, conn)
		}
	}()
	return func() {
		_ = lis.Close()
		if sockInfo != nil {
			if cur, err := os.Lstat(sockPath); err == nil && os.SameFile(sockInfo, cur) {
				_ = os.Remove(sockPath)
			}
			return
		}
		_ = os.Remove(sockPath)
	}
}

func (d *Daemon) tryAttachSubscriber(req LocalEventSubscribeRequest) (*localEventSubscriber, string, <-chan struct{}, string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.SendQueue == nil || d.Detaching.Load() {
		return nil, "", d.connectedCh, "runner_not_connected", false
	}
	sub, rejectErr := d.eventRelay.tryAdd(req)
	if rejectErr != "" {
		return nil, "", nil, rejectErr, false
	}
	return sub, d.DaemonID, nil, "", true
}

func (d *Daemon) serveLocalEventConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	reader := bufio.NewReader(conn)
	line, err := readBoundedLine(reader, localCheckMaxRequestBytes)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var opEnvelope struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(line, &opEnvelope); err != nil {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "invalid_request"})
		return
	}
	switch strings.TrimSpace(opEnvelope.Op) {
	case LocalSocketOpRunCheck:
		d.serveLocalCheckConn(ctx, conn, line)
		return
	case "", "subscribe":
		if len(line) > eventsSocketMaxHandshake {
			writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "request_too_large"})
			return
		}
	default:
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "unsupported_op"})
		return
	}

	var req LocalEventSubscribeRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "invalid_request"})
		return
	}

	if normalizeEventServerAddr(req.ServerAddr) != normalizeEventServerAddr(d.Host.ServerAddr) {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "server_mismatch"})
		return
	}
	expectedHash := TokenFingerprint(d.Host.Token)
	gotHash := strings.TrimSpace(req.TokenHash)
	if expectedHash == "" || len(gotHash) != len(expectedHash) || subtle.ConstantTimeCompare([]byte(gotHash), []byte(expectedHash)) != 1 {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "identity_mismatch"})
		return
	}
	if !hasLocalEventTargets(req) {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "empty_subscription"})
		return
	}

	sub, daemonID, waitCh, rejectErr, ok := d.tryAttachSubscriber(req)
	if !ok && waitCh != nil {
		// If the runner is detached in Standby, wake it and wait briefly for it to reconnect.
		d.WakeStandby()
		timer := time.NewTimer(eventsSocketWakeWait)
		select {
		case <-waitCh:
			timer.Stop()
			sub, daemonID, _, rejectErr, ok = d.tryAttachSubscriber(req)
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
	if !ok {
		if rejectErr == "" {
			rejectErr = "runner_not_connected"
		}
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: rejectErr})
		return
	}

	// Sync aggregated subscriptions upstream BEFORE reporting OK to the local
	// watcher. Because sub is already attached, any events emitted during the
	// sync buffer cleanly in sub.events until the write loop starts below.
	if err := d.syncEventSubscriptions(ctx); err != nil {
		removed := d.eventRelay.remove(sub.id)
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "subscribe_sync_failed"})
		if removed {
			go func() {
				_ = d.syncEventSubscriptions(ctx)
				d.NotifyIdle()
			}()
		} else {
			d.NotifyIdle()
		}
		return
	}

	defer func() {
		if d.eventRelay.remove(sub.id) {
			_ = d.syncEventSubscriptions(ctx)
		}
		d.NotifyIdle()
	}()

	if sub.isClosed() {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "runner_not_connected"})
		return
	}
	if !writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: true, DaemonID: daemonID}) {
		return
	}
	sub.setOnClose(func() {
		_ = conn.Close()
	})

	// Detect client disconnect concurrently so we unsubscribe immediately.
	clientClosed := make(chan struct{})
	go func() {
		defer close(clientClosed)
		var buf [1]byte
		for {
			if _, rerr := reader.Read(buf[:]); rerr != nil {
				return
			}
		}
	}()

	var keepaliveC <-chan time.Time
	if ka := getEventsSocketKeepaliveInterval(); ka > 0 {
		ticker := time.NewTicker(ka)
		defer ticker.Stop()
		keepaliveC = ticker.C
	}

	writeFrame := func(payload []byte) bool {
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, werr := conn.Write(payload)
		return werr == nil
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.done:
			return
		case <-clientClosed:
			return
		case payload := <-sub.events:
			if !writeFrame(payload) {
				return
			}
		case <-keepaliveC:
			if !writeFrame(eventsSocketHeartbeatFrame) {
				return
			}
		}
	}
}

func writeLocalHandshake(conn net.Conn, resp LocalEventHandshakeResponse) bool {
	raw, err := json.Marshal(resp)
	if err != nil {
		return false
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Write(append(raw, '\n'))
	_ = conn.SetWriteDeadline(time.Time{})
	return err == nil
}

// DialEventsSocket connects to a local running runner's event socket and
// subscribes through its live RunnerService.Connect stream. Returns an error
// when no matching live runner is available so callers fall back seamlessly to
// direct NotificationService.WatchEvents.
func DialEventsSocket(ctx context.Context, socketPath, serverAddr, token string, req LocalEventSubscribeRequest) (<-chan *corev1.WatchEvent, func(), error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" || runtime.GOOS == "windows" {
		return nil, nil, errors.New("runner events socket disabled")
	}
	var dialer net.Dialer
	dialCtx, cancelDial := context.WithTimeout(ctx, eventsSocketDialTimeout)
	defer cancelDial()
	conn, err := dialer.DialContext(dialCtx, "unix", socketPath)
	if err != nil {
		return nil, nil, err
	}
	req.ServerAddr = serverAddr
	req.TokenHash = TokenFingerprint(token)
	rawReq, err := json.Marshal(req)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write(append(rawReq, '\n')); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})

	_ = conn.SetReadDeadline(time.Now().Add(eventsSocketWakeWait + eventsSocketSyncTimeout + time.Second))
	reader := bufio.NewReader(conn)
	respLine, err := readBoundedLine(reader, eventsSocketMaxClientReads)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetReadDeadline(time.Time{})

	var hs LocalEventHandshakeResponse
	if err := json.Unmarshal(respLine, &hs); err != nil || !hs.OK {
		_ = conn.Close()
		if hs.Error == LocalEventErrorLogCapacityExceeded {
			return nil, nil, ErrEventsSocketLogCapacityExceeded
		}
		msg := hs.Error
		if msg == "" {
			msg = "handshake rejected"
		}
		return nil, nil, fmt.Errorf("runner events socket: %s", msg)
	}

	events := make(chan *corev1.WatchEvent, 32)
	var closeOnce sync.Once
	var stopCancel func() bool
	closeFn := func() {
		closeOnce.Do(func() {
			if stopCancel != nil {
				stopCancel()
			}
			_ = conn.Close()
		})
	}
	stopCancel = context.AfterFunc(ctx, closeFn)
	go func() {
		defer close(events)
		defer closeFn()
		for {
			if rt := getEventsSocketReadTimeout(); rt > 0 {
				_ = conn.SetReadDeadline(time.Now().Add(rt))
			}
			line, rerr := readBoundedLine(reader, eventsSocketMaxEventBytes)
			if rerr != nil {
				return
			}
			ev := &corev1.WatchEvent{}
			if uerr := protojson.Unmarshal(line, ev); uerr != nil {
				continue
			}
			if ev.GetKind() == "heartbeat" {
				continue
			}
			select {
			case events <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events, closeFn, nil
}

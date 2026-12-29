// Package runnerhub tracks live remote daemon connections (multiple processes
// per daemon). It holds no durable state; daemon registration and check runs
// live in storage.
package runnerhub

import (
	"sync"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Hub tracks live daemon connections (multiple processes per daemon).
type Hub struct {
	mu      sync.Mutex
	daemons map[string][]*DaemonConn
}

// New constructs an empty runner Hub.
func New() *Hub {
	return &Hub{
		daemons: map[string][]*DaemonConn{},
	}
}

// DaemonConn is the server side of one daemon process's Connect stream.
type DaemonConn struct {
	DaemonID string
	// Instance names the daemon process in check run claims
	// (storage.InstanceKey); Capacity is how many checks it runs at once
	// (0 for unlimited, design/32 layer 3).
	Instance string
	Capacity int
	Send     chan *corev1.ServerMessage
	Done     chan struct{}

	// runs holds the check runs sent to this process that have not ended.
	// While it holds any, heartbeats keep the runs' claims alive even when
	// the server is otherwise idle.
	runsMu sync.Mutex
	runs   map[string]struct{}
}

func (c *DaemonConn) TrackRun(runID string) {
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	if c.runs == nil {
		c.runs = map[string]struct{}{}
	}
	c.runs[runID] = struct{}{}
}

// TryReserveRun atomically reserves a capacity slot on c for runID.
// Returns false if c is already at Capacity (when Capacity > 0) or runID is already tracked.
func (c *DaemonConn) TryReserveRun(runID string) bool {
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	if c.runs == nil {
		c.runs = map[string]struct{}{}
	}
	if _, exists := c.runs[runID]; exists {
		return false
	}
	if c.Capacity > 0 && len(c.runs) >= c.Capacity {
		return false
	}
	c.runs[runID] = struct{}{}
	return true
}

func (c *DaemonConn) UntrackRun(runID string) {
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	delete(c.runs, runID)
}

func (c *DaemonConn) HasRuns() bool {
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	return len(c.runs) > 0
}

func (c *DaemonConn) RunCount() int {
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	return len(c.runs)
}

func (c *DaemonConn) TrySend(msg *corev1.ServerMessage) bool {
	select {
	case <-c.Done:
		return false
	default:
	}
	select {
	case <-c.Done:
		return false
	case c.Send <- msg:
		return true
	default:
		return false
	}
}

// RegisterDaemon adds a connection for a process of the daemon, replacing an
// earlier connection of the same process (a reconnect).
func (h *Hub) RegisterDaemon(daemonID, instance string, capacity int) *DaemonConn {
	conn := &DaemonConn{
		DaemonID: daemonID,
		Instance: instance,
		Capacity: capacity,
		Send:     make(chan *corev1.ServerMessage, 64),
		Done:     make(chan struct{}),
	}
	h.mu.Lock()
	kept := h.daemons[daemonID][:0]
	for _, prev := range h.daemons[daemonID] {
		if prev.Instance == instance {
			close(prev.Done)
			continue
		}
		kept = append(kept, prev)
	}
	h.daemons[daemonID] = append(kept, conn)
	h.mu.Unlock()
	return conn
}

// UnregisterDaemon removes conn from h and returns true if conn was still
// registered (false if it had already been superseded by a reconnect of the
// same instance).
func (h *Hub) UnregisterDaemon(conn *DaemonConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	conns := h.daemons[conn.DaemonID]
	removed := false
	for i, c := range conns {
		if c == conn {
			close(conn.Done)
			conns = append(conns[:i:i], conns[i+1:]...)
			removed = true
			break
		}
	}
	if !removed {
		return false
	}
	if len(conns) == 0 {
		delete(h.daemons, conn.DaemonID)
	} else {
		h.daemons[conn.DaemonID] = conns
	}
	return true
}

// Daemon returns the daemon's newest connection.
func (h *Hub) Daemon(daemonID string) (*DaemonConn, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	conns := h.daemons[daemonID]
	if len(conns) == 0 {
		return nil, false
	}
	return conns[len(conns)-1], true
}

// Conns returns every connection of the daemon, one per process.
func (h *Hub) Conns(daemonID string) []*DaemonConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*DaemonConn(nil), h.daemons[daemonID]...)
}

// CapacitySummary returns the aggregate check concurrency limit and tracked
// in-flight runs across all connected processes of daemonID. unlimited is true
// if at least one connected process declared no concurrency cap (Capacity <= 0).
func (h *Hub) CapacitySummary(daemonID string) (totalCap int, trackedRuns int, connected int, unlimited bool) {
	conns := h.Conns(daemonID)
	connected = len(conns)
	for _, c := range conns {
		if c.Capacity <= 0 {
			unlimited = true
		} else {
			totalCap += c.Capacity
		}
		trackedRuns += c.RunCount()
	}
	return totalCap, trackedRuns, connected, unlimited
}

func (h *Hub) OnlineDaemonIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0, len(h.daemons))
	for id := range h.daemons {
		ids = append(ids, id)
	}
	return ids
}

// Broadcast sends msg non-blockingly to every connected runner daemon process.
func (h *Hub) Broadcast(msg *corev1.ServerMessage) int {
	if h == nil || msg == nil {
		return 0
	}
	h.mu.Lock()
	var targets []*DaemonConn
	for _, conns := range h.daemons {
		targets = append(targets, conns...)
	}
	h.mu.Unlock()
	sent := 0
	for _, c := range targets {
		if c.TrySend(msg) {
			sent++
		}
	}
	return sent
}

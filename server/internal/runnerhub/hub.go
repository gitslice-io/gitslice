// Package runnerhub tracks live remote daemon connections (multiple processes
// per daemon). It holds no durable state; daemon registration and check runs
// live in storage.
package runnerhub

import (
	"sync"
	"time"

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
	// draining holds canceled or stale runs that are still terminating on the
	// runner and therefore still occupy local execution slots until termination
	// is confirmed (via terminal RunUpdate, an authoritative heartbeat omitting
	// the run, or the draining safety deadline).
	runsMu   sync.Mutex
	runs     map[string]struct{}
	draining map[string]time.Time
}

func (c *DaemonConn) pruneDrainingLocked(now time.Time) {
	if len(c.draining) == 0 {
		return
	}
	for id, deadline := range c.draining {
		if !deadline.IsZero() && !now.Before(deadline) {
			delete(c.draining, id)
		}
	}
}

func (c *DaemonConn) TrackRun(runID string) {
	if runID == "" {
		return
	}
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	if c.runs == nil {
		c.runs = map[string]struct{}{}
	}
	delete(c.draining, runID)
	c.runs[runID] = struct{}{}
}

func (c *DaemonConn) TrackRuns(runIDs []string) {
	if len(runIDs) == 0 {
		return
	}
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	if c.runs == nil {
		c.runs = make(map[string]struct{}, len(runIDs))
	}
	for _, id := range runIDs {
		if id != "" {
			delete(c.draining, id)
			c.runs[id] = struct{}{}
		}
	}
}

// MarkRunDraining moves runID from active runs to draining if it is currently
// tracked on c, keeping its capacity slot occupied until termination is
// confirmed or ttl elapses. Returns true if runID was tracked on c.
func (c *DaemonConn) MarkRunDraining(runID string, ttl time.Duration) bool {
	if runID == "" {
		return false
	}
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	c.pruneDrainingLocked(now)
	_, inActive := c.runs[runID]
	_, inDraining := c.draining[runID]
	if !inActive && !inDraining {
		return false
	}
	delete(c.runs, runID)
	if c.draining == nil {
		c.draining = map[string]time.Time{}
	}
	var deadline time.Time
	if ttl > 0 {
		deadline = now.Add(ttl)
	}
	c.draining[runID] = deadline
	return true
}

// TrackDrainingRun marks runID as occupying a draining capacity slot on c until
// termination is confirmed or ttl elapses.
func (c *DaemonConn) TrackDrainingRun(runID string, ttl time.Duration) {
	if runID == "" {
		return
	}
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	c.pruneDrainingLocked(now)
	delete(c.runs, runID)
	if c.draining == nil {
		c.draining = map[string]time.Time{}
	}
	var deadline time.Time
	if ttl > 0 {
		deadline = now.Add(ttl)
	}
	c.draining[runID] = deadline
}

func (c *DaemonConn) trackDrainingDeadlines(draining map[string]time.Time) {
	if len(draining) == 0 {
		return
	}
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	c.pruneDrainingLocked(now)
	if c.draining == nil {
		c.draining = make(map[string]time.Time, len(draining))
	}
	for id, deadline := range draining {
		if id == "" {
			continue
		}
		if !deadline.IsZero() && !now.Before(deadline) {
			continue
		}
		if _, active := c.runs[id]; active {
			continue
		}
		c.draining[id] = deadline
	}
}

// ReconcileDrainingRuns releases any draining runs that are no longer reported
// in an authoritative active-run snapshot from the runner. Returns how many
// draining slots were freed.
func (c *DaemonConn) ReconcileDrainingRuns(reportedActive map[string]struct{}) int {
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	before := len(c.draining)
	c.pruneDrainingLocked(now)
	for id := range c.draining {
		if _, stillRunning := reportedActive[id]; !stillRunning {
			delete(c.draining, id)
		}
	}
	return before - len(c.draining)
}

func (c *DaemonConn) SnapshotRuns() []string {
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	if len(c.runs) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.runs))
	for id := range c.runs {
		out = append(out, id)
	}
	return out
}

func (c *DaemonConn) SnapshotDraining() map[string]time.Time {
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	c.pruneDrainingLocked(now)
	if len(c.draining) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(c.draining))
	for id, deadline := range c.draining {
		out[id] = deadline
	}
	return out
}

// TryReserveRun atomically reserves a capacity slot on c for runID.
// Returns false if c has been closed, is already at Capacity (when Capacity > 0),
// or runID is already tracked (active or draining).
func (c *DaemonConn) TryReserveRun(runID string) bool {
	select {
	case <-c.Done:
		return false
	default:
	}
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	select {
	case <-c.Done:
		return false
	default:
	}
	c.pruneDrainingLocked(now)
	if c.runs == nil {
		c.runs = map[string]struct{}{}
	}
	if _, exists := c.runs[runID]; exists {
		return false
	}
	if _, exists := c.draining[runID]; exists {
		return false
	}
	if c.Capacity > 0 && len(c.runs)+len(c.draining) >= c.Capacity {
		return false
	}
	c.runs[runID] = struct{}{}
	return true
}

func (c *DaemonConn) UntrackRun(runID string) {
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	delete(c.runs, runID)
	delete(c.draining, runID)
}

func (c *DaemonConn) HasRuns() bool {
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	c.pruneDrainingLocked(now)
	return len(c.runs)+len(c.draining) > 0
}

func (c *DaemonConn) RunCount() int {
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	c.pruneDrainingLocked(now)
	return len(c.runs) + len(c.draining)
}

func (c *DaemonConn) DrainingCount() int {
	now := time.Now()
	c.runsMu.Lock()
	defer c.runsMu.Unlock()
	c.pruneDrainingLocked(now)
	return len(c.draining)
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
// earlier connection of the same process (a reconnect) while preserving its
// tracked in-flight runs so concurrency limits are never reset on reconnect.
func (h *Hub) RegisterDaemon(daemonID, instance string, capacity int) *DaemonConn {
	return h.RegisterDaemonWithRunStates(daemonID, instance, capacity, nil, nil, 0, false)
}

// RegisterDaemonWithRuns adds a connection for a process of the daemon,
// pre-populating its tracked in-flight runs before publishing the connection to
// dispatchers. When authoritative is false, any runs tracked on a superseded
// connection of the same instance are merged in as well so concurrent claims
// racing with reconnect cannot drop slot reservations. When authoritative is
// true, initialRuns is used as the exact active set reported by the runner.
func (h *Hub) RegisterDaemonWithRuns(daemonID, instance string, capacity int, initialRuns []string, authoritative bool) *DaemonConn {
	return h.RegisterDaemonWithRunStates(daemonID, instance, capacity, initialRuns, nil, 0, authoritative)
}

// RegisterDaemonWithRunStates adds a connection for a process of the daemon,
// atomically pre-populating both active runs and draining (canceled/stale) runs
// before publishing the connection to dispatchers.
func (h *Hub) RegisterDaemonWithRunStates(daemonID, instance string, capacity int, activeRuns, drainingRuns []string, drainingTTL time.Duration, authoritative bool) *DaemonConn {
	conn := &DaemonConn{
		DaemonID: daemonID,
		Instance: instance,
		Capacity: capacity,
		Send:     make(chan *corev1.ServerMessage, 64),
		Done:     make(chan struct{}),
	}
	if len(activeRuns) > 0 {
		conn.TrackRuns(activeRuns)
	}
	for _, id := range drainingRuns {
		conn.TrackDrainingRun(id, drainingTTL)
	}
	h.mu.Lock()
	kept := h.daemons[daemonID][:0]
	for _, prev := range h.daemons[daemonID] {
		if prev.Instance == instance {
			close(prev.Done)
			if !authoritative {
				conn.TrackRuns(prev.SnapshotRuns())
				conn.trackDrainingDeadlines(prev.SnapshotDraining())
			}
			continue
		}
		kept = append(kept, prev)
	}
	h.daemons[daemonID] = append(kept, conn)
	h.mu.Unlock()
	return conn
}

// UntrackRun removes runID from tracked runs on connections of daemonID
// (or all daemons when daemonID is empty).
func (h *Hub) UntrackRun(daemonID, runID string) {
	if h == nil || runID == "" {
		return
	}
	h.mu.Lock()
	var conns []*DaemonConn
	if daemonID != "" {
		conns = append(conns, h.daemons[daemonID]...)
	} else {
		for _, list := range h.daemons {
			conns = append(conns, list...)
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.UntrackRun(runID)
	}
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

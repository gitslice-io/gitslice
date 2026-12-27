// Package clusterbus broadcasts lightweight invalidation and wakeup signals
// across server replicas in a multi-instance deployment. Durable state always
// lives in storage; signals only carry small identifiers (daemon ID or check
// run ID) so replicas holding live streams can wake up without waiting for a
// polling interval.
package clusterbus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
)

const (
	// KindDaemonCheckQueued wakes replicas holding connections for Target
	// (daemon ID) so they immediately claim and dispatch queued check runs.
	KindDaemonCheckQueued = "daemon.check_queued"
	// KindDaemonCheckCancel tells replicas holding Target (daemon ID) to send a
	// CancelCheckRun message for Ref (check run ID).
	KindDaemonCheckCancel = "daemon.check_cancel"
	// KindCheckLog wakes live StreamCheckRun subscribers for Target (run ID).
	KindCheckLog = "check.log"
	// KindCommitPublished notifies peer replicas that commits landed on Target
	// (target ref, e.g. refs/global/main) so their commit-graph IdDag hydrators
	// can sync incrementally without polling.
	KindCommitPublished = "commit.published"
	// KindChangesetEvent wakes live WatchEvents / Connect subscribers watching
	// Target (changeset ID) when checks, automations, or changeset status change.
	KindChangesetEvent = "changeset.event"
	// KindAutomationRun wakes live WatchEvents / Connect subscribers watching
	// Target (automation run ID) and optionally Ref (changeset ID).
	KindAutomationRun = "automation.run"
	// KindNotification wakes live WatchEvents / Connect inbox subscribers for
	// Target (recipient subject ID) when a notification is created.
	KindNotification = "notification.created"
	// KindSliceEvent wakes live WatchEvents / Connect subscribers watching
	// Target (<account>/<slice>) when slice-scoped entities (changesets, reviews,
	// issues, releases, git mirrors, or slice automations) change.
	KindSliceEvent = "slice.event"
	// KindRunnerEvent wakes live WatchEvents / Connect subscribers watching
	// Target (<account>) when a runner daemon registers, changes status, or
	// updates metadata/cache/labels.
	KindRunnerEvent = "runner.event"
	// KindAccountAutomationEvent wakes live WatchEvents / Connect subscribers
	// watching Target (<account>) via account_automations when a top-level
	// automation run is created or transitions status. Ref carries
	// "<kind>|<run_id>".
	KindAccountAutomationEvent = "account.automation"
	// KindRunLog wakes live WatchEvents / Connect subscribers tailing incremental
	// logs for Target (<run_id>). Payload stays compact; peer replicas read new
	// log chunks from durable storage.
	KindRunLog = "run.log"
	// KindCLIReleaseReady broadcasts a newly published gs CLI release tag
	// (Target) so every replica pushes CliUpdateAvailable to connected runners
	// and wakes detached doorbell runners without per-runner polling.
	KindCLIReleaseReady = "cli.release_ready"
	// KindRunnerJobReady notifies peer replicas that an automation run is queued
	// for Target (account slug), with Ref carrying "<run_id>|<action>", so each
	// replica pushes RunnerJobReady ONLY to connected daemons authorized for Target.
	KindRunnerJobReady = "runner.job_ready"
	// KindCancelAutomationRun notifies peer replicas that an automation run was
	// canceled for Target (account slug), with Ref carrying "<run_id>|<reason>",
	// so each replica pushes CancelAutomationRun ONLY to authorized daemons.
	KindCancelAutomationRun = "runner.cancel_automation"
	// KindBusReconnected is emitted locally after a remote bus listener
	// reconnects so subscribers can catch up from durable storage.
	KindBusReconnected = "bus.reconnected"
)

// Signal is a compact cross-replica notification.
type Signal struct {
	Kind   string `json:"k"`
	Target string `json:"t,omitempty"`
	Ref    string `json:"r,omitempty"`
	Origin string `json:"o,omitempty"`
}

// Bus publishes and delivers cross-replica signals.
type Bus interface {
	// Publish broadcasts sig to peer replicas. It is best-effort and must not
	// block request handling indefinitely.
	Publish(ctx context.Context, sig Signal) error
	// Subscribe registers fn to receive signals from peer replicas (and local
	// KindBusReconnected notices). Returns an idempotent cancel func.
	Subscribe(fn func(Signal)) func()
	// Run drives any background listener until ctx is canceled.
	Run(ctx context.Context)
}

// NewNodeID generates a random identifier for a server replica.
func NewNodeID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "node-fallback"
	}
	return hex.EncodeToString(raw[:])
}

// MemoryNetwork simulates a cluster-wide broadcast medium in memory so unit
// tests can wire multiple service.Handlers instances as distinct replicas.
type MemoryNetwork struct {
	mu    sync.Mutex
	next  int64
	nodes map[int64]*memoryNode
}

type memoryNode struct {
	net    *MemoryNetwork
	origin string
	mu     sync.Mutex
	next   int64
	subs   map[int64]func(Signal)
}

// NewMemoryNetwork returns an in-memory broadcast network shared by replicas
// created via Node.
func NewMemoryNetwork() *MemoryNetwork {
	return &MemoryNetwork{
		nodes: map[int64]*memoryNode{},
	}
}

// Node returns a Bus representing one replica on the network. Signals published
// by a node are delivered to every other node on the same network (never echoed
// back to the publishing node).
func (n *MemoryNetwork) Node(origin string) Bus {
	if origin == "" {
		origin = NewNodeID()
	}
	node := &memoryNode{
		net:    n,
		origin: origin,
		subs:   map[int64]func(Signal){},
	}
	n.mu.Lock()
	n.next++
	n.nodes[n.next] = node
	n.mu.Unlock()
	return node
}

// EmitReconnect delivers a KindBusReconnected signal to every node on the
// network (primarily for testing reconnect catch-up behavior).
func (n *MemoryNetwork) EmitReconnect() {
	n.mu.Lock()
	nodes := make([]*memoryNode, 0, len(n.nodes))
	for _, node := range n.nodes {
		nodes = append(nodes, node)
	}
	n.mu.Unlock()
	for _, node := range nodes {
		node.deliver(Signal{Kind: KindBusReconnected})
	}
}

func (m *memoryNode) Publish(_ context.Context, sig Signal) error {
	if sig.Origin == "" {
		sig.Origin = m.origin
	}
	m.net.mu.Lock()
	peers := make([]*memoryNode, 0, len(m.net.nodes))
	for _, node := range m.net.nodes {
		if node == m || node.origin == sig.Origin {
			continue
		}
		peers = append(peers, node)
	}
	m.net.mu.Unlock()
	for _, peer := range peers {
		peer.deliver(sig)
	}
	return nil
}

func (m *memoryNode) Subscribe(fn func(Signal)) func() {
	if fn == nil {
		return func() {}
	}
	m.mu.Lock()
	m.next++
	id := m.next
	m.subs[id] = fn
	m.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.subs, id)
			m.mu.Unlock()
		})
	}
}

func (m *memoryNode) Run(ctx context.Context) {
	<-ctx.Done()
}

func (m *memoryNode) deliver(sig Signal) {
	m.mu.Lock()
	fns := make([]func(Signal), 0, len(m.subs))
	for _, fn := range m.subs {
		fns = append(fns, fn)
	}
	m.mu.Unlock()
	for _, fn := range fns {
		fn(sig)
	}
}

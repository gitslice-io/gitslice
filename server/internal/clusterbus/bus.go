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
	// KindWorkflowRunQueued wakes replicas holding connections for Target
	// (runner ID or account slug) so they immediately claim and assign eligible queued workflow runs.
	KindWorkflowRunQueued = "workflow.run_queued"
	// KindWorkflowRunCancel tells replicas holding Target (runner ID or account slug) to send
	// CancelAssignedRun for Ref ("<run_id>|<execution_epoch>|<reason>").
	KindWorkflowRunCancel = "workflow.run_cancel"
	// KindWorkflowRunLog wakes live WatchEvents subscribers tailing incremental
	// logs for Target (<run_id>).
	KindWorkflowRunLog = "workflow.run_log"
	// KindWorkflowRunUpdated wakes live WatchEvents subscribers watching Target
	// (<run_id>) and optionally Ref ("<account>|<changeset_id>").
	KindWorkflowRunUpdated = "workflow.run_updated"
	// KindCheckUpdated wakes live WatchEvents subscribers watching Target
	// (<changeset_id>) when a CheckVerdict changes.
	KindCheckUpdated = "check.updated"
	// KindCommitPublished notifies peer replicas that commits landed on Target
	// (target ref) so their commit-graph IdDag hydrators sync incrementally.
	KindCommitPublished = "commit.published"
	// KindChangesetEvent wakes live WatchEvents subscribers watching Target
	// (changeset ID) when changeset status or reviews change.
	KindChangesetEvent = "changeset.event"
	// KindNotification wakes live WatchEvents inbox subscribers for Target
	// (recipient subject ID) when a notification is created.
	KindNotification = "notification.created"
	// KindSliceEvent wakes live WatchEvents subscribers watching Target
	// (<account>/<slice>) when slice-scoped entities change.
	KindSliceEvent = "slice.event"
	// KindRunnerEvent wakes live WatchEvents subscribers watching Target
	// (<account>) when a runner registers, changes status, or updates metadata/labels.
	KindRunnerEvent = "runner.event"
	// KindAccountWorkflowEvent wakes live WatchEvents subscribers watching Target
	// (<account>) via account_workflows when a top-level workflow run changes.
	KindAccountWorkflowEvent = "account.workflow"
	// KindCLIReleaseReady broadcasts a newly published gs CLI release tag (Target)
	// so every replica pushes CliUpdateAvailable to connected runners.
	KindCLIReleaseReady = "cli.release_ready"
	// KindBusReconnected is emitted locally after a remote bus listener reconnects.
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

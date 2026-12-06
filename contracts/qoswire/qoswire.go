// Package qoswire defines client/server wire headers and context helpers for
// cooperative workload priority shedding without pulling in server QoS state or metrics.
package qoswire

import (
	"context"
	"strings"

	"google.golang.org/grpc/metadata"
)

const (
	// PriorityHeader carries the client-declared workload priority on gRPC
	// metadata and HTTP headers ("interactive", "background", or "bulk").
	PriorityHeader = "x-gitslice-priority"
	// RetryAfterHeader is the standard HTTP/gRPC backoff hint header.
	RetryAfterHeader = "Retry-After"
	// ReasonHeader exposes the QoS rejection reason for diagnostics.
	ReasonHeader = "X-Gitslice-QoS-Reason"
)

// Priority identifies the workload scheduling class of a request.
// Lower numeric values represent higher priority.
type Priority uint8

const (
	// PriorityInteractive is the highest-priority class, reserved for human
	// foreground operations.
	PriorityInteractive Priority = iota
	// PriorityBackground is for speculative or asynchronous user-adjacent work.
	PriorityBackground
	// PriorityBulk is the lowest-priority class (CI daemons, bulk scans, batch imports).
	PriorityBulk
)

// String returns the canonical lowercase header representation of p.
func (p Priority) String() string {
	switch p {
	case PriorityInteractive:
		return "interactive"
	case PriorityBackground:
		return "background"
	case PriorityBulk:
		return "bulk"
	default:
		return "interactive"
	}
}

// ParsePriority parses a case-insensitive priority header value.
func ParsePriority(raw string) (Priority, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "interactive":
		return PriorityInteractive, true
	case "background":
		return PriorityBackground, true
	case "bulk":
		return PriorityBulk, true
	default:
		return PriorityInteractive, false
	}
}

type priorityContextKey struct{}

// WithPriority attaches priority to ctx.
func WithPriority(ctx context.Context, p Priority) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, priorityContextKey{}, p)
}

// PriorityFromContext extracts the priority stored by WithPriority.
func PriorityFromContext(ctx context.Context) (Priority, bool) {
	if ctx == nil {
		return PriorityInteractive, false
	}
	p, ok := ctx.Value(priorityContextKey{}).(Priority)
	return p, ok
}

// WithOutgoingPriority attaches priority both to ctx and to gRPC outgoing
// metadata under x-gitslice-priority (replacing any prior value).
func WithOutgoingPriority(ctx context.Context, p Priority) context.Context {
	ctx = WithPriority(ctx, p)
	md, ok := metadata.FromOutgoingContext(ctx)
	var updated metadata.MD
	if ok {
		updated = md.Copy()
	} else {
		updated = metadata.MD{}
	}
	updated.Set(PriorityHeader, p.String())
	return metadata.NewOutgoingContext(ctx, updated)
}

package postgres

import (
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"gitslice.io/gitslice/server/internal/metrics"
	"gitslice.io/gitslice/server/storage"
)

// globalRefFreezeState tracks whether mutating operations targeting physical
// refs/global/main are rejected across all stores attached to a DB instance.
type globalRefFreezeState struct {
	enabled    atomic.Bool
	rejections atomic.Int64
}

func newGlobalRefFreezeState(enabled bool) *globalRefFreezeState {
	s := &globalRefFreezeState{}
	s.enabled.Store(enabled)
	return s
}

func (s *globalRefFreezeState) set(enabled bool) {
	if s == nil {
		return
	}
	s.enabled.Store(enabled)
}

func (s *globalRefFreezeState) isEnabled() bool {
	return s != nil && s.enabled.Load()
}

func (s *globalRefFreezeState) rejectionCount() int64 {
	if s == nil {
		return 0
	}
	return s.rejections.Load()
}

// check returns storage.ErrGlobalRefFrozen when the freeze is active and the
// normalized targetRef resolves to DefaultTargetRef (refs/global/main).
// Empty/whitespace inputs normalize to DefaultTargetRef so normalization cannot
// bypass enforcement.
func (s *globalRefFreezeState) check(op, targetRef, account, entityID string) error {
	if !s.isEnabled() {
		return nil
	}
	normalized := normalizeTargetRef(targetRef)
	if normalized != DefaultTargetRef {
		return nil
	}
	return s.reject(op, normalized, account, entityID)
}

// checkExplicit returns storage.ErrGlobalRefFrozen only when targetRef is
// non-empty and equals DefaultTargetRef. Used by multi-ref APIs such as
// PublishPendingForRef where "" explicitly means "all eligible refs".
func (s *globalRefFreezeState) checkExplicit(op, targetRef, account, entityID string) error {
	if !s.isEnabled() {
		return nil
	}
	trimmed := strings.TrimSpace(targetRef)
	if trimmed == "" || trimmed != DefaultTargetRef {
		return nil
	}
	return s.reject(op, trimmed, account, entityID)
}

func (s *globalRefFreezeState) reject(op, targetRef, account, entityID string) error {
	s.rejections.Add(1)
	metrics.IncGlobalRefFreezeRejection(op)
	slog.Warn(
		"global ref write rejected: refs/global/main is frozen read-only",
		"op", op,
		"target_ref", targetRef,
		"account", strings.TrimSpace(account),
		"entity_id", strings.TrimSpace(entityID),
	)
	return fmt.Errorf("%w: %s cannot mutate %s", storage.ErrGlobalRefFrozen, op, targetRef)
}

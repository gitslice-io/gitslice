package storage

import (
	"fmt"
	"strings"
)

const (
	MergeQueueModeOff                    = "off"
	MergeQueueModePathDisjointAutoRebase = "path_disjoint_auto_rebase"
)

// NormalizeMergeQueueMode validates and normalizes a slice's merge_queue_mode.
func NormalizeMergeQueueMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", MergeQueueModeOff:
		return MergeQueueModeOff, nil
	case MergeQueueModePathDisjointAutoRebase:
		return MergeQueueModePathDisjointAutoRebase, nil
	default:
		return "", fmt.Errorf("%w: unsupported merge_queue_mode %q (use off or path_disjoint_auto_rebase)", ErrInvalid, raw)
	}
}

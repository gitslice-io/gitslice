package storage

import (
	"context"
	"strings"
	"time"
)

const (
	// DefaultLandQueueRetention is how long terminal land_queue_entries rows
	// are retained before background SQL compaction prunes them.
	DefaultLandQueueRetention = 30 * 24 * time.Hour

	LandQueueStateQueued     = "queued"
	LandQueueStateValidating = "validating"
	LandQueueStateBisecting  = "bisecting"
	LandQueueStateLanding    = "landing"
	LandQueueStateLanded     = "landed"
	LandQueueStateEvicted    = "evicted"
	LandQueueStateErrored    = "errored"
	LandQueueStateCanceled   = "canceled"
)

// IsTerminalLandQueueState reports whether state is a finished land queue state.
func IsTerminalLandQueueState(state string) bool {
	switch strings.TrimSpace(state) {
	case LandQueueStateLanded, LandQueueStateEvicted, LandQueueStateErrored, LandQueueStateCanceled:
		return true
	default:
		return false
	}
}

// LandQueueLeaseName returns the distributed per-lane lease name for LandQueue
// coordination, bounded safely for MySQL/TiDB VARCHAR(255) worker_leases.name.
func LandQueueLeaseName(laneKey string) string {
	return FormatLeaseName("land_queue", laneKey)
}

// LandQueueEntry is the persisted state of one queued or finished land intent.
type LandQueueEntry struct {
	ID                 string
	Account            string
	SliceName          string
	TargetRef          string
	ChangesetID        string
	ExpectedPatchsetID string
	EditedPaths        []string
	SubmittedBy        string
	State              string
	BatchID            string
	CommitID           string
	FailureReason      string
	LastError          string
	ValidationAttempts int
	InfraAttempts      int
	CreatedAt          time.Time
	UpdatedAt          time.Time
	FinishedAt         *time.Time
}

// LandQueueStore persists speculative land queue entries across server restarts
// and horizontal replicas.
type LandQueueStore interface {
	UpsertLandQueueEntry(ctx context.Context, entry LandQueueEntry) error
	GetLandQueueEntry(ctx context.Context, id string) (LandQueueEntry, error)
	GetLatestLandQueueEntryByChangeset(ctx context.Context, changesetID string) (LandQueueEntry, error)
	ListLandQueueEntries(ctx context.Context, account, sliceName, targetRef string, includeTerminal bool, limit int) ([]LandQueueEntry, error)
	ListActiveLandQueueEntries(ctx context.Context) ([]LandQueueEntry, error)
	PruneTerminalLandQueueEntries(ctx context.Context, before time.Time, limit int) (int64, error)
}

package storage

import (
	"context"
	"time"
)

// ProjectorCheckpoint records the last commit successfully projected by a
// FileProjector for a given ref, along with its schema version and any
// most-recent transient error.
type ProjectorCheckpoint struct {
	ProjectorName string    `json:"projector_name"`
	Ref           string    `json:"ref"`
	SchemaVersion int       `json:"schema_version"`
	LastCommitID  string    `json:"last_commit_id"`
	LastError     string    `json:"last_error,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// ProjectorStore persists durable commit-head watermarks for FileProjector
// implementations.
type ProjectorStore interface {
	GetProjectorCheckpoint(ctx context.Context, projectorName, ref string) (*ProjectorCheckpoint, error)
	UpsertProjectorCheckpoint(ctx context.Context, cp ProjectorCheckpoint) error
	DeleteProjectorCheckpoint(ctx context.Context, projectorName, ref string) error
	ListProjectorCheckpoints(ctx context.Context, projectorName string) ([]ProjectorCheckpoint, error)
}

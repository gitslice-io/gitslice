package storage

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// CreateCodeIntelIndexInput holds metadata for a newly compiled SCIP index
// stored in ObjectStore under RootObjectKey.
type CreateCodeIntelIndexInput struct {
	ID                  string
	SliceID             string
	Slice               *corev1.SliceRef
	CommitID            string
	IndexerName         string
	IndexerVersion      string
	RootObjectKey       string
	DocumentCount       int32
	SymbolCount         int32
	OccurrenceCount     int32
	SizeBytes           int64
	UploadedBySubjectID string
}

// CodeIntelIndexRecord pairs the protobuf CodeIntelIndex view with its internal
// slice ID and ObjectStore shard root prefix.
type CodeIntelIndexRecord struct {
	SliceID       string
	RootObjectKey string
	Index         *corev1.CodeIntelIndex
}

// CodeIntelStore persists metadata for uploaded slice-scoped SCIP code
// intelligence indexes.
type CodeIntelStore interface {
	CreateCodeIntelIndex(ctx context.Context, in CreateCodeIntelIndexInput) (*CodeIntelIndexRecord, error)
	GetCodeIntelIndex(ctx context.Context, id string) (*CodeIntelIndexRecord, error)
	ListCodeIntelIndexes(ctx context.Context, sliceID, commitID string, limit int) ([]*CodeIntelIndexRecord, error)
	DeleteCodeIntelIndex(ctx context.Context, id string) error
}

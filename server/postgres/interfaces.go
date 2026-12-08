package postgres

import (
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/server/internal/ratelimit"
	"gitslice.io/gitslice/server/storage"
)

var (
	_ storage.Backend               = (*backendAdapter)(nil)
	_ storage.LogArchiver           = (*backendAdapter)(nil)
	_ storage.SQLStorageMaintainer  = (*backendAdapter)(nil)
	_ storage.ClusterBusProvider    = (*postgresBackendAdapter)(nil)
	_ storage.AuthStore             = (*AuthStore)(nil)
	_ storage.BlobStore             = (*BlobStore)(nil)
	_ storage.BackendChangesetStore = (*ChangesetStore)(nil)
	_ storage.PerRefOutboxStore     = (*ChangesetStore)(nil)
	_ storage.RepositoryStore       = (*RepositoryStore)(nil)
	_ storage.RefLister             = (*RepositoryStore)(nil)
	_ storage.RefDirectoryEnsurer   = (*RepositoryStore)(nil)
	_ storage.SliceStore            = (*SliceStore)(nil)
	_ storage.CheckStore            = (*CheckStore)(nil)
	_ storage.AgentStore            = (*AgentStore)(nil)
	_ storage.AutomationStore       = (*AutomationStore)(nil)
	_ storage.EventStore            = (*EventStore)(nil)
	_ storage.BlameStore            = (*BlameStore)(nil)
	_ storage.GitMirrorStore        = (*GitMirrorStore)(nil)
	_ storage.FeedbackStore         = (*FeedbackStore)(nil)
	_ storage.IssueStore            = (*IssueStore)(nil)
	_ storage.ReleaseStore          = (*ReleaseStore)(nil)
	_ storage.CodeIntelStore        = (*CodeIntelStore)(nil)
	_ packed.Index                  = (*PackedObjectStore)(nil)
	_ packed.BatchIndex             = (*PackedObjectStore)(nil)
	_ storage.LeaseCoordinator      = (*LeaseStore)(nil)
	_ ratelimit.QuotaLimiter        = (*RateLimiter)(nil)
)

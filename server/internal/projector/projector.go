package projector

import (
	"context"
	"strings"

	"gitslice.io/gitslice/server/storage"
)

// ProjectRequest describes one projection pass against the current head commit
// of a ref. Implementations must be idempotent and always read file contents
// from RootTreeID (latest-wins).
type ProjectRequest struct {
	Ref          string
	Account      string // non-empty for refs/accounts/<account>/main; empty for refs/global/main
	CommitID     string
	RootTreeID   string
	Actor        string
	Full         bool
	ChangedPaths []string // sorted unique matching file paths present/updated in RootTreeID
	RemovedPaths []string // sorted unique matching file paths removed since the previous checkpoint
}

// FileProjector projects declarative repository files into queryable SQL state.
type FileProjector interface {
	// Name uniquely identifies this projector in projector_checkpoints.
	Name() string
	// Version identifies the projection schema version; bumping it triggers an
	// automatic full reconciliation on the next run.
	Version() int
	// MatchPath reports whether a repository file path belongs to this projector.
	MatchPath(path string) bool
	// Project reconciles the changed/removed paths against req.RootTreeID.
	// When req.Full is true, ChangedPaths contains every matching file present
	// in req.RootTreeID and RemovedPaths is empty, allowing the projector to
	// backfill or prune stale rows.
	Project(ctx context.Context, req ProjectRequest) error
}

// FullScanProjector is optionally implemented by a FileProjector that can
// locate all matching files in rootTreeID more efficiently than a full
// repository tree walk (for example, SliceManifestProjector only checks
// /<account>/.gitslice/slices/).
type FullScanProjector interface {
	ScanTree(ctx context.Context, repo storage.RepositoryStore, rootTreeID, account string) ([]string, error)
}

// AccountFromRef extracts the account slug from refs/accounts/<account>/main,
// returning "" for refs/global/main or other refs.
func AccountFromRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "refs/accounts/") || !strings.HasSuffix(ref, "/main") {
		return ""
	}
	acct := strings.TrimPrefix(ref, "refs/accounts/")
	acct = strings.TrimSuffix(acct, "/main")
	if acct == "" || strings.Contains(acct, "/") {
		return ""
	}
	return acct
}

// AccountFromPath extracts the top-level account segment from a repository
// path like "/acme/app/.gitslice/automations.yaml" -> "acme".
func AccountFromPath(p string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
	if trimmed == "" {
		return ""
	}
	acct, _, _ := strings.Cut(trimmed, "/")
	return strings.TrimSpace(acct)
}

func isProjectableRef(ref string) bool {
	ref = strings.TrimSpace(ref)
	if ref == storage.DefaultTargetRef {
		return true
	}
	return AccountFromRef(ref) != ""
}

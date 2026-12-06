package storage

import (
	"context"
	"errors"
	"strings"

	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	// AccountRefPrefix is the canonical prefix for per-account main refs.
	AccountRefPrefix = "refs/accounts/"
	// AccountRefSuffix is the canonical suffix for per-account main refs.
	AccountRefSuffix = "/main"
)

// AccountMainRef returns the canonical per-account main ref
// ("refs/accounts/<account>/main") for a valid account slug, or "" if account
// is empty or invalid.
func AccountMainRef(account string) string {
	slug, err := NormalizeSlug(account, "account")
	if err != nil {
		return ""
	}
	return AccountRefPrefix + slug + AccountRefSuffix
}

// ParseAccountMainRef parses a canonical per-account main ref
// ("refs/accounts/<account>/main") and returns its account slug when valid.
// It strictly requires a canonical lowercase slug with no extra slashes or
// whitespace.
func ParseAccountMainRef(ref string) (account string, ok bool) {
	if !strings.HasPrefix(ref, AccountRefPrefix) || !strings.HasSuffix(ref, AccountRefSuffix) {
		return "", false
	}
	raw := ref[len(AccountRefPrefix) : len(ref)-len(AccountRefSuffix)]
	if raw == "" || strings.Contains(raw, "/") {
		return "", false
	}
	normalized, err := NormalizeSlug(raw, "account")
	if err != nil || normalized != raw {
		return "", false
	}
	return raw, true
}

// IsValidTargetRef reports whether ref is a supported native target ref:
// either refs/global/main or a canonical refs/accounts/<valid-account-slug>/main.
func IsValidTargetRef(ref string) bool {
	if ref == DefaultTargetRef {
		return true
	}
	_, ok := ParseAccountMainRef(ref)
	return ok
}

// SliceTargetAccount returns the owning account slug and ok=true when slice is
// single-account (every included path sits under /<slice.Ref.Account>).
// Multi-account slices return ("", false) and remain on refs/global/main.
func SliceTargetAccount(slice *corev1.Slice) (string, bool) {
	if slice == nil || slice.GetRef() == nil {
		return "", false
	}
	account, err := NormalizeSlug(slice.GetRef().GetAccount(), "account")
	if err != nil {
		return "", false
	}
	accountPrefix := "/" + account
	for _, raw := range slice.GetDefinition().GetIncludedPaths() {
		p, err := paths.CanonicalPrefix(raw)
		if err != nil {
			return "", false
		}
		if !paths.Contains(accountPrefix, p) {
			return "", false
		}
	}
	return account, true
}

// AccountRefLookup is the narrow optional lookup implemented by AuthStore
// backends to resolve an account's configured default_target_ref.
type AccountRefLookup interface {
	AccountDefaultTargetRef(ctx context.Context, accountSlug string) (string, error)
}

// ResolveAccountTargetRef resolves account's configured default_target_ref via
// lookup, falling back to DefaultTargetRef when lookup does not implement
// AccountRefLookup, the account does not exist, or default_target_ref is unset.
func ResolveAccountTargetRef(ctx context.Context, lookup any, account string) (string, error) {
	slug, err := NormalizeSlug(account, "account")
	if err != nil {
		return DefaultTargetRef, nil
	}
	l, ok := lookup.(AccountRefLookup)
	if !ok || l == nil {
		return DefaultTargetRef, nil
	}
	ref, err := l.AccountDefaultTargetRef(ctx, slug)
	if errors.Is(err, ErrNotFound) {
		return DefaultTargetRef, nil
	}
	if err != nil {
		return "", err
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || !IsValidTargetRef(ref) {
		return DefaultTargetRef, nil
	}
	return ref, nil
}

// ResolveSliceDefaultTargetRef returns the default target ref for slice:
// its account's default_target_ref when slice is single-account, or
// DefaultTargetRef for multi-account slices.
func ResolveSliceDefaultTargetRef(ctx context.Context, lookup any, slice *corev1.Slice) (string, error) {
	account, single := SliceTargetAccount(slice)
	if !single {
		return DefaultTargetRef, nil
	}
	return ResolveAccountTargetRef(ctx, lookup, account)
}

// PerRefOutboxStore is implemented by derived-index stores that support
// parallel per-ref outbox draining without cross-ref lock contention.
type PerRefOutboxStore interface {
	ListUnprocessedOutboxRefs(ctx context.Context, limit int) ([]string, error)
	ProcessOutboxForRef(ctx context.Context, targetRef string, limit int) (OutboxProcessResult, error)
}

// RefLister is optionally implemented by RepositoryStore backends to enumerate
// active refs for background workers (commit-graph hydration, blame warming).
type RefLister interface {
	ListRefs(ctx context.Context) ([]*corev1.Ref, error)
}

// RefDirectoryEnsurer is optionally implemented by RepositoryStore backends to
// create missing slice directories on a specific target ref.
type RefDirectoryEnsurer interface {
	EnsureDirectoriesOnRef(ctx context.Context, targetRef, subjectID string, dirPaths []string, message string) ([]string, error)
}

// DirectFileEdit describes a single file upsert, delete, or mkdir edit applied
// directly onto a ref via RefEditCommitter.
type DirectFileEdit struct {
	Op          string // "upsert", "delete", or "mkdir"
	Path        string
	BlobID      string
	ContentHash string
	Size        int64
	Mode        uint32
}

// RefEditCommitter is optionally implemented by RepositoryStore backends to
// commit file edits directly onto a target ref in a single atomic commit.
// Blobs referenced by upsert edits must already be persisted in object storage.
type RefEditCommitter interface {
	CommitEditsOnRef(ctx context.Context, targetRef, subjectID string, edits []DirectFileEdit, message string) (commitID string, err error)
}

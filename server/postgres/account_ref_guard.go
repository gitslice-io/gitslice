package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gitslice.io/gitslice/server/storage"
)

type accountRefGuardContextKey struct{}

type accountRefGuard struct {
	account   string
	targetRef string
}

// withAccountRefGuard attaches an expected (account, targetRef) invariant to
// ctx so sqlVFSMetaStore.WithTx acquires the accounts row lock BEFORE VFS
// acquires the refs row lock, enforcing the canonical lock order:
// accounts -> refs -> changeset_stacks -> changesets -> path_heads.
func withAccountRefGuard(ctx context.Context, account, targetRef string) context.Context {
	account = strings.TrimSpace(account)
	if account == "" {
		return ctx
	}
	return context.WithValue(ctx, accountRefGuardContextKey{}, accountRefGuard{
		account:   account,
		targetRef: normalizeTargetRef(targetRef),
	})
}

func accountRefGuardFrom(ctx context.Context) (accountRefGuard, bool) {
	if ctx == nil {
		return accountRefGuard{}, false
	}
	g, ok := ctx.Value(accountRefGuardContextKey{}).(accountRefGuard)
	return g, ok && g.account != ""
}

// accountForRefAndPaths derives the single owning account slug for a write
// operation targeting targetRef across paths. Returns "" when neither targetRef
// nor paths identify a single valid account.
func accountForRefAndPaths(targetRef string, paths []string) string {
	if acct, ok := storage.ParseAccountMainRef(strings.TrimSpace(targetRef)); ok {
		return acct
	}
	return singleAccountForPaths(paths)
}

// lockAccountTargetRefTx acquires a shared lock (FOR SHARE on PostgreSQL/MySQL,
// FOR UPDATE on TiDB via rowLockShareFor) on the accounts row for accountSlug
// and returns its authoritative default_target_ref. If the account row does not
// exist (e.g. low-level storage tests without accounts), exists is false and
// err is nil.
//
// Callers MUST invoke this before acquiring locks on refs, changeset_stacks,
// changesets, git_imports, land_queue_entries, or path_heads so concurrent
// account-ref migrations (which lock accounts FOR UPDATE first) never deadlock.
func lockAccountTargetRefTx(ctx context.Context, tx *sql.Tx, db *sql.DB, accountSlug string) (authoritativeRef string, exists bool, err error) {
	slug, normErr := storage.NormalizeSlug(accountSlug, "account")
	if normErr != nil || slug == "" {
		return "", false, nil
	}
	var configured string
	err = tx.QueryRowContext(ctx, `
		select default_target_ref
		from accounts
		where slug = $1
		`+rowLockShareFor(db), slug).Scan(&configured)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	configured = strings.TrimSpace(configured)
	if configured == "" {
		configured = DefaultTargetRef
	}
	return configured, true, nil
}

// lockAndVerifyAccountTargetRefTx locks the account row (via
// lockAccountTargetRefTx) and verifies that targetRef matches the account's
// authoritative default_target_ref inside the caller's write transaction.
// When the account has migrated to a different ref, it returns an error
// wrapping storage.ErrAccountRefChanged (and storage.ErrConflict).
func lockAndVerifyAccountTargetRefTx(ctx context.Context, tx *sql.Tx, db *sql.DB, accountSlug, targetRef string) error {
	_, err := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, db, accountSlug, targetRef)
	return err
}

func lockAndVerifyAccountTargetRefWithExistsTx(ctx context.Context, tx *sql.Tx, db *sql.DB, accountSlug, targetRef string) (bool, error) {
	targetRef = normalizeTargetRef(targetRef)
	authoritativeRef, exists, err := lockAccountTargetRefTx(ctx, tx, db, accountSlug)
	if err != nil || !exists {
		return exists, err
	}
	if authoritativeRef != targetRef {
		return true, fmt.Errorf("%w: account %q uses %s, not %s", storage.ErrAccountRefChanged, strings.TrimSpace(accountSlug), authoritativeRef, targetRef)
	}
	return true, nil
}

// verifyExpectedAccountRefFromContextTx revalidates any projector-attached
// ExpectedAccountRef inside a storage write transaction. Callers MUST invoke
// this before locking any non-account rows in the transaction.
func verifyExpectedAccountRefFromContextTx(ctx context.Context, tx *sql.Tx, db *sql.DB, fallbackAccount string) error {
	expectedAccount, expectedRef, ok := storage.ExpectedAccountRefFrom(ctx)
	if !ok {
		return nil
	}
	acct := expectedAccount
	if acct == "" {
		acct = fallbackAccount
	}
	return lockAndVerifyAccountTargetRefTx(ctx, tx, db, acct, expectedRef)
}

// recordAccountMutationTx appends a lightweight row to account_ref_mutations
// inside the caller's write transaction (while holding only a shared accounts
// lock). RollbackAccountRef uses the monotonic id watermark to reject rollback
// after ANY post-cutover mutation (including metadata-only edits like adding a
// patchset to an existing draft, reparenting a stack, or mutating a Git import).
func recordAccountMutationTx(ctx context.Context, tx *sql.Tx, accountSlug, targetRef, mutationKind, entityID string) error {
	slug, err := storage.NormalizeSlug(accountSlug, "account")
	if err != nil || slug == "" {
		return nil
	}
	targetRef = normalizeTargetRef(targetRef)
	_, err = tx.ExecContext(ctx, `
		insert into account_ref_mutations(account_slug, target_ref, mutation_kind, entity_id)
		values ($1, $2, $3, $4)
	`, slug, targetRef, strings.TrimSpace(mutationKind), strings.TrimSpace(entityID))
	return err
}

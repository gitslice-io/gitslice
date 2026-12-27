package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func runSpecRequiresSliceGrant(specBytes []byte) (bool, error) {
	if strings.TrimSpace(string(specBytes)) == "" {
		return false, nil
	}
	var parsed struct {
		SliceBinding *struct {
			RequiresAdminGrant bool `json:"requires_admin_grant"`
		} `json:"slice_binding"`
	}
	if err := json.Unmarshal(specBytes, &parsed); err != nil {
		return true, fmt.Errorf("malformed run spec: %w", err)
	}
	if parsed.SliceBinding == nil {
		return false, nil
	}
	return parsed.SliceBinding.RequiresAdminGrant, nil
}

// verifySliceGrantForClaimTx revalidates a privileged cross-folder slice binding
// inside the ClaimAutomationRunForRunner transaction so revoked grants or
// mutated/archived slices fail closed before any runner receives the job.
func verifySliceGrantForClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	account, automationID, definingFolder, targetSliceID, targetSliceHandle string,
	targetSliceVersion int64,
	checkoutScopeHash string,
) string {
	label := targetSliceHandle
	if label == "" {
		label = targetSliceID
	}
	var (
		currentVersion int64
		archivedAt     sql.NullTime
		deletedAt      sql.NullTime
	)
	err := tx.QueryRowContext(ctx, `
		select version, archived_at, deleted_at
		from slices
		where id = $1
	`, targetSliceID).Scan(&currentVersion, &archivedAt, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Sprintf("slice binding claim denied: target slice %s no longer exists", label)
	}
	if err != nil {
		return fmt.Sprintf("slice binding claim denied: verify target slice %s: %v", label, err)
	}
	if deletedAt.Valid || archivedAt.Valid {
		return fmt.Sprintf("slice binding claim denied: target slice %s is archived or deleted", label)
	}
	if currentVersion != targetSliceVersion {
		return fmt.Sprintf("slice binding claim denied: target slice %s definition version changed from %d to %d since approval; re-approve slice binding",
			label, targetSliceVersion, currentVersion)
	}

	var grantFolder string
	var revokedAt sql.NullTime
	err = tx.QueryRowContext(ctx, `
		select defining_folder, revoked_at
		from automation_slice_grants
		where account = $1
		  and automation_id = $2
		  and target_slice_id = $3
		  and target_slice_version = $4
		  and checkout_scope_hash = $5
	`, account, automationID, targetSliceID, targetSliceVersion, checkoutScopeHash).Scan(&grantFolder, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Sprintf("slice binding claim denied: no active account-admin grant for %s -> %s (version %d, scope %s)",
			automationID, label, targetSliceVersion, checkoutScopeHash)
	}
	if err != nil {
		return fmt.Sprintf("slice binding claim denied: verify grant for %s: %v", automationID, err)
	}
	if revokedAt.Valid {
		return fmt.Sprintf("slice binding claim denied: account-admin grant for %s -> %s (version %d, scope %s) was revoked",
			automationID, label, targetSliceVersion, checkoutScopeHash)
	}
	if strings.TrimRight(strings.TrimSpace(grantFolder), "/") != strings.TrimRight(strings.TrimSpace(definingFolder), "/") {
		return fmt.Sprintf("slice binding claim denied: grant defining_folder %s does not match run folder %s", grantFolder, definingFolder)
	}
	return ""
}

func (s *AutomationStore) UpsertAutomationSliceGrant(ctx context.Context, grant storage.AutomationSliceGrant) (*storage.AutomationSliceGrant, error) {
	account := strings.TrimSpace(grant.Account)
	automationID := strings.TrimSpace(grant.AutomationID)
	definingFolder := strings.TrimRight(strings.TrimSpace(grant.DefiningFolder), "/")
	targetSliceID := strings.TrimSpace(grant.TargetSliceID)
	scopeHash := strings.TrimSpace(grant.CheckoutScopeHash)
	approvedBy := strings.TrimSpace(grant.ApprovedBy)
	if account == "" || automationID == "" || definingFolder == "" || targetSliceID == "" || grant.TargetSliceVersion <= 0 || scopeHash == "" || approvedBy == "" {
		return nil, fmt.Errorf("%w: account, automation_id, defining_folder, target_slice_id, target_slice_version, checkout_scope_hash, and approved_by are required", storage.ErrInvalid)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !grant.ApprovedAt.IsZero() {
		now = grant.ApprovedAt.UTC().Truncate(time.Microsecond)
	}
	upsertSQL := upsertDoUpdateValuesSQL(
		dialectForDB(s.db),
		"automation_slice_grants",
		[]string{
			"account", "automation_id", "defining_folder", "target_slice_id",
			"target_slice_version", "checkout_scope_hash", "approved_by", "approved_at", "revoked_at",
		},
		[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "null"},
		[]string{"account", "automation_id", "target_slice_id", "target_slice_version", "checkout_scope_hash"},
		[]string{"defining_folder", "approved_by", "approved_at", "revoked_at"},
		nil,
	)
	if _, err := s.db.ExecContext(ctx, upsertSQL,
		account, automationID, definingFolder, targetSliceID,
		grant.TargetSliceVersion, scopeHash, approvedBy, now,
	); err != nil {
		return nil, err
	}
	return s.GetActiveAutomationSliceGrant(ctx, account, automationID, targetSliceID, grant.TargetSliceVersion, scopeHash)
}

func (s *AutomationStore) GetActiveAutomationSliceGrant(ctx context.Context, account, automationID, targetSliceID string, targetSliceVersion int64, checkoutScopeHash string) (*storage.AutomationSliceGrant, error) {
	var (
		out       storage.AutomationSliceGrant
		revokedAt sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, `
		select account, automation_id, defining_folder, target_slice_id,
		       target_slice_version, checkout_scope_hash, approved_by, approved_at, revoked_at
		from automation_slice_grants
		where account = $1
		  and automation_id = $2
		  and target_slice_id = $3
		  and target_slice_version = $4
		  and checkout_scope_hash = $5
		  and revoked_at is null
	`, strings.TrimSpace(account), strings.TrimSpace(automationID), strings.TrimSpace(targetSliceID), targetSliceVersion, strings.TrimSpace(checkoutScopeHash)).Scan(
		&out.Account, &out.AutomationID, &out.DefiningFolder, &out.TargetSliceID,
		&out.TargetSliceVersion, &out.CheckoutScopeHash, &out.ApprovedBy, &out.ApprovedAt, &revokedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out.ApprovedAt = out.ApprovedAt.UTC()
	if revokedAt.Valid {
		out.RevokedAt = revokedAt.Time.UTC()
	}
	return &out, nil
}

func (s *AutomationStore) RevokeAutomationSliceGrants(ctx context.Context, filter storage.AutomationSliceGrantFilter) (int, error) {
	account := strings.TrimSpace(filter.Account)
	if account == "" {
		return 0, fmt.Errorf("%w: account is required", storage.ErrInvalid)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	args := []any{now}
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	clauses := []string{
		"account = " + nextArg(account),
		"revoked_at is null",
	}
	if aid := strings.TrimSpace(filter.AutomationID); aid != "" {
		clauses = append(clauses, "automation_id = "+nextArg(aid))
	}
	if sid := strings.TrimSpace(filter.TargetSliceID); sid != "" {
		clauses = append(clauses, "target_slice_id = "+nextArg(sid))
	}
	if filter.TargetSliceVersion > 0 {
		clauses = append(clauses, "target_slice_version = "+nextArg(filter.TargetSliceVersion))
	}
	if hash := strings.TrimSpace(filter.CheckoutScopeHash); hash != "" {
		clauses = append(clauses, "checkout_scope_hash = "+nextArg(hash))
	}
	res, err := s.db.ExecContext(ctx, `
		update automation_slice_grants
		set revoked_at = $1
		where `+strings.Join(clauses, " and "), args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *AutomationStore) ListAutomationSliceGrants(ctx context.Context, filter storage.AutomationSliceGrantFilter) ([]storage.AutomationSliceGrant, error) {
	account := strings.TrimSpace(filter.Account)
	if account == "" {
		return nil, nil
	}
	var (
		clauses []string
		args    []any
	)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	clauses = append(clauses, "account = "+nextArg(account))
	if aid := strings.TrimSpace(filter.AutomationID); aid != "" {
		clauses = append(clauses, "automation_id = "+nextArg(aid))
	}
	if sid := strings.TrimSpace(filter.TargetSliceID); sid != "" {
		clauses = append(clauses, "target_slice_id = "+nextArg(sid))
	}
	if filter.TargetSliceVersion > 0 {
		clauses = append(clauses, "target_slice_version = "+nextArg(filter.TargetSliceVersion))
	}
	if hash := strings.TrimSpace(filter.CheckoutScopeHash); hash != "" {
		clauses = append(clauses, "checkout_scope_hash = "+nextArg(hash))
	}
	if !filter.IncludeRevoked {
		clauses = append(clauses, "revoked_at is null")
	}
	rows, err := s.db.QueryContext(ctx, `
		select account, automation_id, defining_folder, target_slice_id,
		       target_slice_version, checkout_scope_hash, approved_by, approved_at, revoked_at
		from automation_slice_grants
		where `+strings.Join(clauses, " and ")+`
		order by automation_id asc, target_slice_id asc, target_slice_version desc, checkout_scope_hash asc
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []storage.AutomationSliceGrant
	for rows.Next() {
		var (
			g         storage.AutomationSliceGrant
			revokedAt sql.NullTime
		)
		if err := rows.Scan(
			&g.Account, &g.AutomationID, &g.DefiningFolder, &g.TargetSliceID,
			&g.TargetSliceVersion, &g.CheckoutScopeHash, &g.ApprovedBy, &g.ApprovedAt, &revokedAt,
		); err != nil {
			return nil, err
		}
		g.ApprovedAt = g.ApprovedAt.UTC()
		if revokedAt.Valid {
			g.RevokedAt = revokedAt.Time.UTC()
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func sliceGrantKey(account, automationID, targetSliceID string, version int64, scopeHash string) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s",
		strings.TrimSpace(account),
		strings.TrimSpace(automationID),
		strings.TrimSpace(targetSliceID),
		version,
		strings.TrimSpace(scopeHash),
	)
}

func memRunSpecRequiresSliceGrant(specBytes []byte) (bool, error) {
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

func (s *AutomationStore) verifySliceGrantLocked(run *storage.AutomationRun) string {
	label := run.TargetSliceHandle
	if label == "" {
		label = run.TargetSliceID
	}
	key := sliceGrantKey(run.Account, run.AutomationID, run.TargetSliceID, run.TargetSliceVersion, run.CheckoutScopeHash)
	grant, ok := s.sliceGrants[key]
	if !ok {
		return fmt.Sprintf("slice binding claim denied: no active account-admin grant for %s -> %s (version %d, scope %s)",
			run.AutomationID, label, run.TargetSliceVersion, run.CheckoutScopeHash)
	}
	if !grant.IsActive() {
		return fmt.Sprintf("slice binding claim denied: account-admin grant for %s -> %s (version %d, scope %s) was revoked",
			run.AutomationID, label, run.TargetSliceVersion, run.CheckoutScopeHash)
	}
	if strings.TrimRight(strings.TrimSpace(grant.DefiningFolder), "/") != strings.TrimRight(strings.TrimSpace(run.Folder), "/") {
		return fmt.Sprintf("slice binding claim denied: grant defining_folder %s does not match run folder %s", grant.DefiningFolder, run.Folder)
	}
	return ""
}

func (s *AutomationStore) UpsertAutomationSliceGrant(_ context.Context, grant storage.AutomationSliceGrant) (*storage.AutomationSliceGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account := strings.TrimSpace(grant.Account)
	automationID := strings.TrimSpace(grant.AutomationID)
	definingFolder := strings.TrimRight(strings.TrimSpace(grant.DefiningFolder), "/")
	targetSliceID := strings.TrimSpace(grant.TargetSliceID)
	scopeHash := strings.TrimSpace(grant.CheckoutScopeHash)
	approvedBy := strings.TrimSpace(grant.ApprovedBy)
	if account == "" || automationID == "" || definingFolder == "" || targetSliceID == "" || grant.TargetSliceVersion <= 0 || scopeHash == "" || approvedBy == "" {
		return nil, fmt.Errorf("%w: account, automation_id, defining_folder, target_slice_id, target_slice_version, checkout_scope_hash, and approved_by are required", storage.ErrInvalid)
	}
	if s.sliceGrants == nil {
		s.sliceGrants = map[string]storage.AutomationSliceGrant{}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !grant.ApprovedAt.IsZero() {
		now = grant.ApprovedAt.UTC().Truncate(time.Microsecond)
	}
	stored := storage.AutomationSliceGrant{
		Account:            account,
		AutomationID:       automationID,
		DefiningFolder:     definingFolder,
		TargetSliceID:      targetSliceID,
		TargetSliceVersion: grant.TargetSliceVersion,
		CheckoutScopeHash:  scopeHash,
		ApprovedBy:         approvedBy,
		ApprovedAt:         now,
	}
	s.sliceGrants[sliceGrantKey(account, automationID, targetSliceID, grant.TargetSliceVersion, scopeHash)] = stored
	out := stored
	return &out, nil
}

func (s *AutomationStore) GetActiveAutomationSliceGrant(_ context.Context, account, automationID, targetSliceID string, targetSliceVersion int64, checkoutScopeHash string) (*storage.AutomationSliceGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.sliceGrants[sliceGrantKey(account, automationID, targetSliceID, targetSliceVersion, checkoutScopeHash)]
	if !ok || !g.IsActive() {
		return nil, storage.ErrNotFound
	}
	out := g
	return &out, nil
}

func (s *AutomationStore) RevokeAutomationSliceGrants(_ context.Context, filter storage.AutomationSliceGrantFilter) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account := strings.TrimSpace(filter.Account)
	if account == "" {
		return 0, fmt.Errorf("%w: account is required", storage.ErrInvalid)
	}
	aid := strings.TrimSpace(filter.AutomationID)
	sid := strings.TrimSpace(filter.TargetSliceID)
	hash := strings.TrimSpace(filter.CheckoutScopeHash)
	now := time.Now().UTC().Truncate(time.Microsecond)
	revoked := 0
	for k, g := range s.sliceGrants {
		if g.Account != account || !g.IsActive() {
			continue
		}
		if aid != "" && g.AutomationID != aid {
			continue
		}
		if sid != "" && g.TargetSliceID != sid {
			continue
		}
		if filter.TargetSliceVersion > 0 && g.TargetSliceVersion != filter.TargetSliceVersion {
			continue
		}
		if hash != "" && g.CheckoutScopeHash != hash {
			continue
		}
		g.RevokedAt = now
		s.sliceGrants[k] = g
		revoked++
	}
	return revoked, nil
}

func (s *AutomationStore) ListAutomationSliceGrants(_ context.Context, filter storage.AutomationSliceGrantFilter) ([]storage.AutomationSliceGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account := strings.TrimSpace(filter.Account)
	if account == "" {
		return nil, nil
	}
	aid := strings.TrimSpace(filter.AutomationID)
	sid := strings.TrimSpace(filter.TargetSliceID)
	hash := strings.TrimSpace(filter.CheckoutScopeHash)
	var out []storage.AutomationSliceGrant
	for _, g := range s.sliceGrants {
		if g.Account != account {
			continue
		}
		if !filter.IncludeRevoked && !g.IsActive() {
			continue
		}
		if aid != "" && g.AutomationID != aid {
			continue
		}
		if sid != "" && g.TargetSliceID != sid {
			continue
		}
		if filter.TargetSliceVersion > 0 && g.TargetSliceVersion != filter.TargetSliceVersion {
			continue
		}
		if hash != "" && g.CheckoutScopeHash != hash {
			continue
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AutomationID != out[j].AutomationID {
			return out[i].AutomationID < out[j].AutomationID
		}
		if out[i].TargetSliceID != out[j].TargetSliceID {
			return out[i].TargetSliceID < out[j].TargetSliceID
		}
		if out[i].TargetSliceVersion != out[j].TargetSliceVersion {
			return out[i].TargetSliceVersion > out[j].TargetSliceVersion
		}
		return out[i].CheckoutScopeHash < out[j].CheckoutScopeHash
	})
	return out, nil
}

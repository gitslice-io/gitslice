package automations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// Execution trust policy values compiled for slice-bound workflows.
const (
	TrustPolicySameFolder              = "same_folder"
	TrustPolicyUnprivilegedCrossFolder = "unprivileged_cross_folder"
	TrustPolicyRequiresAdminGrant      = "requires_admin_grant"

	// EnvEnableSliceWorkflowBindings toggles Stage 4 slice-bound workflow
	// evaluation and off-spine dispatch independently of the Stage 2 catalog.
	// Defaults to true when unset; set to "0", "false", "no", or "off" to disable.
	EnvEnableSliceWorkflowBindings = "GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS"
)

// CompiledSliceBinding is the server-compiled, immutable execution binding
// attached to a slice-bound AutomationRun and RunSpec.
type CompiledSliceBinding struct {
	TriggerSliceID        string   `json:"trigger_slice_id"`
	TriggerSliceHandle    string   `json:"trigger_slice_handle"`
	TriggerSliceVersion   int64    `json:"trigger_slice_version"`
	CheckoutPrefixes      []string `json:"checkout_prefixes"`
	CheckoutScopeHash     string   `json:"checkout_scope_hash"`
	SecretScopeFolder     string   `json:"secret_scope_folder"`
	ExecutionTrustPolicy  string   `json:"execution_trust_policy"`
	CrossesDefiningFolder bool     `json:"crosses_defining_folder"`
	RequiresAdminGrant    bool     `json:"requires_admin_grant"`
	PinnedCommitID        string   `json:"pinned_commit_id,omitempty"`
}

// SliceWorkflowBindingsEnabledFromEnv parses GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS,
// defaulting to true when unset or empty.
func SliceWorkflowBindingsEnabledFromEnv() bool {
	raw, ok := os.LookupEnv(EnvEnableSliceWorkflowBindings)
	if !ok {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// NormalizeSliceCheckoutPrefixes canonicalizes, validates account containment,
// deduplicates, collapses redundant nested sub-prefixes, and sorts slice
// included paths into a deterministic immutable checkout prefix set.
func NormalizeSliceCheckoutPrefixes(account string, includedPaths []string) ([]string, error) {
	acct := strings.Trim(strings.TrimSpace(account), "/")
	if acct == "" {
		return nil, fmt.Errorf("%w: account is required", storage.ErrInvalid)
	}
	accountRoot := "/" + acct
	var cleaned []string
	seen := map[string]struct{}{}
	for _, raw := range includedPaths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "..") {
			return nil, fmt.Errorf("%w: slice included path %q must not contain ..", storage.ErrInvalid, raw)
		}
		cp, err := gspaths.CanonicalPrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: slice included path %q: %v", storage.ErrInvalid, raw, err)
		}
		if !gspaths.Contains(accountRoot, cp) {
			return nil, fmt.Errorf("%w: slice included path %q is outside account %s", storage.ErrInvalid, raw, acct)
		}
		if _, dup := seen[cp]; dup {
			continue
		}
		seen[cp] = struct{}{}
		cleaned = append(cleaned, cp)
	}
	if len(cleaned) == 0 {
		return nil, fmt.Errorf("%w: target slice has no included paths", storage.ErrInvalid)
	}
	sort.Strings(cleaned)
	minimal := make([]string, 0, len(cleaned))
	for _, cp := range cleaned {
		covered := false
		for _, kept := range minimal {
			if gspaths.Contains(kept, cp) {
				covered = true
				break
			}
		}
		if !covered {
			minimal = append(minimal, cp)
		}
	}
	return minimal, nil
}

// ComputeCheckoutScopeHash returns the canonical SHA-256 hex digest of a
// normalized, sorted checkout prefix list.
func ComputeCheckoutScopeHash(prefixes []string) string {
	if len(prefixes) == 0 {
		return ""
	}
	sorted := append([]string(nil), prefixes...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:])
}

// SliceCrossesDefiningFolder reports whether any checkout prefix in
// checkoutPrefixes lies outside definingFolder.
func SliceCrossesDefiningFolder(definingFolder string, checkoutPrefixes []string) bool {
	folder := strings.TrimRight(strings.TrimSpace(definingFolder), "/")
	if folder == "" {
		return true
	}
	for _, prefix := range checkoutPrefixes {
		if !gspaths.Contains(folder, prefix) {
			return true
		}
	}
	return false
}

// PathWithinPrefixes reports whether canonicalPath is contained in at least one
// prefix in prefixes.
func PathWithinPrefixes(canonicalPath string, prefixes []string) bool {
	if canonicalPath == "" || len(prefixes) == 0 {
		return false
	}
	for _, prefix := range prefixes {
		if gspaths.Contains(prefix, canonicalPath) {
			return true
		}
	}
	return false
}

// ValidateSliceIncludePaths verifies that every action include path resolves
// strictly within the target slice's normalized checkout prefixes.
func ValidateSliceIncludePaths(account, sliceHandle string, slicePrefixes, includes []string) error {
	if len(includes) == 0 {
		return nil
	}
	accountRoot := "/" + strings.Trim(strings.TrimSpace(account), "/")
	for _, raw := range includes {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "..") {
			return fmt.Errorf("%w: include path %q must not contain ..", storage.ErrInvalid, raw)
		}
		target := raw
		if !strings.HasPrefix(target, "/") {
			target = path.Join(accountRoot, target)
		}
		canonical, err := gspaths.CanonicalPrefix(target)
		if err != nil {
			return fmt.Errorf("%w: include path %q: %v", storage.ErrInvalid, raw, err)
		}
		if !PathWithinPrefixes(canonical, slicePrefixes) {
			return fmt.Errorf("%w: include path %q (%s) is outside target slice %s checkout prefixes", storage.ErrInvalid, raw, canonical, sliceHandle)
		}
	}
	return nil
}

func validateSliceBoundCheckoutSpec(account, sliceHandle string, slicePrefixes []string, auto Automation) error {
	checkBash := func(prefix string, b *BashAction) error {
		if b == nil {
			return nil
		}
		if b.Checkout == BashCheckoutAccount {
			return fmt.Errorf("%w: %scheckout: account cannot be combined with slice %s", storage.ErrInvalid, prefix, sliceHandle)
		}
		return ValidateSliceIncludePaths(account, sliceHandle, slicePrefixes, b.Include)
	}
	switch auto.Action.Kind {
	case ActionBash:
		if err := checkBash("action.bash.", auto.Action.Bash); err != nil {
			return err
		}
	case ActionUses:
		if auto.Action.Uses != nil {
			if err := ValidateSliceIncludePaths(account, sliceHandle, slicePrefixes, auto.Action.Uses.Include); err != nil {
				return err
			}
		}
	case ActionAgent:
		if auto.Action.Agent != nil && auto.Action.Agent.Slice != "" && !strings.EqualFold(auto.Action.Agent.Slice, sliceHandle) {
			return fmt.Errorf("%w: slice %q conflicts with action.agent.slice %q", storage.ErrInvalid, sliceHandle, auto.Action.Agent.Slice)
		}
	case ActionSteps:
		for _, step := range auto.Action.Steps {
			if step.Action.Bash != nil {
				if err := checkBash("step "+step.ID+": ", step.Action.Bash); err != nil {
					return err
				}
			}
			if step.Action.Uses != nil {
				if err := ValidateSliceIncludePaths(account, sliceHandle, slicePrefixes, step.Action.Uses.Include); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// CapabilitiesRequireCrossFolderGrant reports whether the resolved effective
// capabilities include any privileged capability (secrets, self-hosted runs_on,
// daemon container, or agent writes) that requires explicit account-admin
// approval when crossing outside the defining folder.
func CapabilitiesRequireCrossFolderGrant(caps ManualRunCapabilities) bool {
	return caps.UsesSecrets || caps.RevealsSecrets || caps.UsesSelfHosted || caps.UsesAgentWrites || caps.UsesDaemonContainer
}

// CompileSliceBinding resolves an automation's declared slice: into distinct,
// immutable server-side execution properties (trigger slice ID + version,
// normalized checkout prefixes + scope hash, secret scope folder, and execution
// trust policy). Returns (nil, nil) when auto declares no top-level slice:.
func (e *Engine) CompileSliceBinding(
	ctx context.Context,
	account, definingFolder, headCommit, treeID, pinnedCommitID string,
	auto Automation,
	hasChangeset bool,
) (*CompiledSliceBinding, error) {
	rawSlice := strings.TrimSpace(auto.Slice)
	if rawSlice == "" {
		return nil, nil
	}
	if auto.Required || auto.SourceOrigin == SourceOriginChecks {
		return nil, fmt.Errorf("%w: slice %q is not supported on required checks", storage.ErrInvalid, rawSlice)
	}
	if e == nil || e.stores.Slices == nil {
		return nil, fmt.Errorf("%w: slice store is not configured", storage.ErrConflict)
	}
	acct, slug, ok := model.SplitSliceHandle(rawSlice)
	if !ok {
		return nil, fmt.Errorf("%w: slice %q must be account/slice", storage.ErrInvalid, rawSlice)
	}
	if !strings.EqualFold(acct, strings.TrimSpace(account)) {
		return nil, fmt.Errorf("%w: slice %q belongs to account %q, outside automation account %q", storage.ErrInvalid, rawSlice, acct, account)
	}
	sl, err := e.stores.Slices.Resolve(storage.WithPrimaryRead(ctx), &corev1.SliceRef{Account: acct, Slice: slug})
	if err != nil {
		return nil, fmt.Errorf("resolve target slice %s: %w", rawSlice, err)
	}
	if sl == nil || sl.GetRef() == nil {
		return nil, fmt.Errorf("%w: target slice %s not found", storage.ErrNotFound, rawSlice)
	}
	if sl.GetArchived() {
		return nil, fmt.Errorf("%w: target slice %s is archived", storage.ErrConflict, rawSlice)
	}
	handle := model.FormatSliceRef(sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
	prefixes, err := NormalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths())
	if err != nil {
		return nil, err
	}
	if err := validateSliceBoundCheckoutSpec(account, handle, prefixes, auto); err != nil {
		return nil, err
	}
	version := sl.GetDefinition().GetVersion()
	if version <= 0 {
		version = 1
	}
	scopeHash := ComputeCheckoutScopeHash(prefixes)
	folder := strings.TrimRight(strings.TrimSpace(definingFolder), "/")
	crosses := SliceCrossesDefiningFolder(folder, prefixes)

	caps, err := e.EffectiveCapabilities(ctx, account, headCommit, treeID, auto, hasChangeset)
	if err != nil {
		return nil, err
	}
	requiresGrant := crosses && CapabilitiesRequireCrossFolderGrant(caps)
	policy := TrustPolicySameFolder
	if crosses {
		if requiresGrant {
			policy = TrustPolicyRequiresAdminGrant
		} else {
			policy = TrustPolicyUnprivilegedCrossFolder
		}
	}
	return &CompiledSliceBinding{
		TriggerSliceID:        sl.GetId(),
		TriggerSliceHandle:    handle,
		TriggerSliceVersion:   version,
		CheckoutPrefixes:      prefixes,
		CheckoutScopeHash:     scopeHash,
		SecretScopeFolder:     folder,
		ExecutionTrustPolicy:  policy,
		CrossesDefiningFolder: crosses,
		RequiresAdminGrant:    requiresGrant,
		PinnedCommitID:        strings.TrimSpace(pinnedCommitID),
	}, nil
}

// CheckSliceBindingGrant verifies that an active account-admin grant authorizes
// binding when binding.RequiresAdminGrant is true. Never infers cross-folder
// execution trust from same-account membership alone.
func (e *Engine) CheckSliceBindingGrant(ctx context.Context, account, automationID, definingFolder string, binding *CompiledSliceBinding) error {
	if binding == nil || !binding.RequiresAdminGrant {
		return nil
	}
	if e == nil || e.stores.Automations == nil {
		return fmt.Errorf("%w: automation grant store is not configured", storage.ErrConflict)
	}
	grant, err := e.stores.Automations.GetActiveAutomationSliceGrant(
		ctx,
		account,
		automationID,
		binding.TriggerSliceID,
		binding.TriggerSliceVersion,
		binding.CheckoutScopeHash,
	)
	if errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("%w: cross-folder slice binding %s -> %s (version %d, scope %s) requires an active account-admin grant; approve with ApproveAutomationSliceBinding",
			storage.ErrUnauthorized, automationID, binding.TriggerSliceHandle, binding.TriggerSliceVersion, binding.CheckoutScopeHash)
	}
	if err != nil {
		return err
	}
	if !grant.IsActive() {
		return fmt.Errorf("%w: cross-folder slice binding grant for %s -> %s (version %d, scope %s) was revoked",
			storage.ErrUnauthorized, automationID, binding.TriggerSliceHandle, binding.TriggerSliceVersion, binding.CheckoutScopeHash)
	}
	if strings.TrimRight(strings.TrimSpace(grant.DefiningFolder), "/") != strings.TrimRight(strings.TrimSpace(definingFolder), "/") {
		return fmt.Errorf("%w: cross-folder slice binding grant defining folder %s does not match %s",
			storage.ErrUnauthorized, grant.DefiningFolder, definingFolder)
	}
	return nil
}

// ValidateSliceBindingForClaim revalidates a run's slice binding at claim/start
// time against both live slice state (version, normalized included_paths hash,
// archived/deleted state) and automation_slice_grants, failing closed with a
// clear diagnostic if the slice expanded or the grant was revoked.
func (e *Engine) ValidateSliceBindingForClaim(ctx context.Context, run storage.AutomationRun) error {
	sliceID := strings.TrimSpace(run.TargetSliceID)
	var spec RunSpec
	if strings.TrimSpace(string(run.Spec)) != "" {
		if err := json.Unmarshal(run.Spec, &spec); err != nil {
			if sliceID != "" {
				return fmt.Errorf("%w: slice binding claim denied: malformed run spec: %v", storage.ErrUnauthorized, err)
			}
		}
	}
	if sliceID == "" && spec.SliceBinding != nil {
		sliceID = strings.TrimSpace(spec.SliceBinding.TriggerSliceID)
	}
	if sliceID == "" {
		return nil
	}
	label := strings.TrimSpace(run.TargetSliceHandle)
	if label == "" && spec.SliceBinding != nil {
		label = strings.TrimSpace(spec.SliceBinding.TriggerSliceHandle)
	}
	if label == "" {
		label = sliceID
	}
	expectedVer := run.TargetSliceVersion
	if expectedVer <= 0 && spec.SliceBinding != nil {
		expectedVer = spec.SliceBinding.TriggerSliceVersion
	}
	expectedHash := strings.TrimSpace(run.CheckoutScopeHash)
	if expectedHash == "" && spec.SliceBinding != nil {
		expectedHash = strings.TrimSpace(spec.SliceBinding.CheckoutScopeHash)
	}
	requiresGrant := spec.SliceBinding != nil && spec.SliceBinding.RequiresAdminGrant

	if e == nil || e.stores.Slices == nil {
		if requiresGrant {
			return fmt.Errorf("%w: slice binding claim denied: slice store is not configured", storage.ErrUnauthorized)
		}
	} else {
		sl, err := e.stores.Slices.Get(storage.WithPrimaryRead(ctx), sliceID)
		if errors.Is(err, storage.ErrNotFound) || sl == nil {
			return fmt.Errorf("%w: slice binding claim denied: target slice %s no longer exists", storage.ErrUnauthorized, label)
		}
		if err != nil {
			return fmt.Errorf("verify target slice %s: %w", label, err)
		}
		if sl.GetArchived() {
			return fmt.Errorf("%w: slice binding claim denied: target slice %s is archived", storage.ErrUnauthorized, label)
		}
		if requiresGrant {
			livePrefixes, err := NormalizeSliceCheckoutPrefixes(run.Account, sl.GetDefinition().GetIncludedPaths())
			if err != nil {
				return fmt.Errorf("%w: slice binding claim denied: target slice %s has invalid included paths: %v", storage.ErrUnauthorized, label, err)
			}
			liveVersion := sl.GetDefinition().GetVersion()
			if liveVersion <= 0 {
				liveVersion = 1
			}
			liveHash := ComputeCheckoutScopeHash(livePrefixes)
			if liveVersion != expectedVer || liveHash != expectedHash {
				return fmt.Errorf("%w: slice binding claim denied: target slice %s changed since approval (run version %d scope %s vs current version %d scope %s); re-approve slice binding",
					storage.ErrUnauthorized, label, expectedVer, expectedHash, liveVersion, liveHash)
			}
		}
	}
	if !requiresGrant {
		return nil
	}
	if e == nil || e.stores.Automations == nil {
		return fmt.Errorf("%w: slice binding claim denied: automation grant store is not configured", storage.ErrConflict)
	}
	grant, err := e.stores.Automations.GetActiveAutomationSliceGrant(ctx, run.Account, run.AutomationID, sliceID, expectedVer, expectedHash)
	if errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("%w: slice binding claim denied: account-admin grant for %s -> %s (version %d, scope %s) is missing or revoked",
			storage.ErrUnauthorized, run.AutomationID, label, expectedVer, expectedHash)
	}
	if err != nil {
		return err
	}
	if !grant.IsActive() {
		return fmt.Errorf("%w: slice binding claim denied: account-admin grant for %s -> %s (version %d, scope %s) was revoked",
			storage.ErrUnauthorized, run.AutomationID, label, expectedVer, expectedHash)
	}
	if strings.TrimRight(strings.TrimSpace(grant.DefiningFolder), "/") != strings.TrimRight(strings.TrimSpace(run.Folder), "/") {
		return fmt.Errorf("%w: slice binding claim denied: grant defining folder %s does not match run folder %s",
			storage.ErrUnauthorized, grant.DefiningFolder, run.Folder)
	}
	return nil
}

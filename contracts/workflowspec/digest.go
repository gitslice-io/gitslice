package workflowspec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// ComputeRevisionDigest returns a deterministic SHA-256 content digest of a
// fully compiled workflow (including inherited defaults, resolved sidecar
// services, transitive template pins, and placement/security policy).
// Repo-wide commit/tree coordinates on resolved templates (TemplateTreeID and
// TemplatePin.CommitID/TreeID) are excluded because TemplatePin.ContentHash and
// ScriptHashes already pin the exact template YAML and script contents, so
// unrelated commits advancing main do not spuriously churn revision digests.
func ComputeRevisionDigest(wf *CompiledWorkflow) string {
	cp := *wf
	cp.RevisionDigest = ""
	cp.TemplateTreeID = ""
	if len(cp.TemplatePins) > 0 {
		pins := make([]TemplatePin, len(cp.TemplatePins))
		for i, p := range cp.TemplatePins {
			p.CommitID = ""
			p.TreeID = ""
			pins[i] = p
		}
		cp.TemplatePins = pins
	}
	raw, _ := json.Marshal(cp)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// AuthorityDigestInput captures all privilege-relevant resolved configuration
// bound into workflow_slice_grants (C9). Any change invalidates prior grants.
type AuthorityDigestInput struct {
	RevisionDigest     string            `json:"revision_digest"`
	TargetSliceID      string            `json:"target_slice_id"`
	TargetSliceVersion int64             `json:"target_slice_version"`
	CheckoutScopeHash  string            `json:"checkout_scope_hash"`
	Secrets            []string          `json:"secrets,omitempty"`
	SecretBindings     map[string]string `json:"secret_bindings,omitempty"`
	Reveal             []string          `json:"reveal,omitempty"`
	Network            []string          `json:"network,omitempty"`
	Egress             EgressMode        `json:"egress"`
	Capabilities       []string          `json:"capabilities,omitempty"`
	RunsOn             *RunsOn           `json:"runs_on,omitempty"`
	ResolvedServices   []ServiceSpec     `json:"resolved_services,omitempty"`
	TemplatePins       []TemplatePin     `json:"template_pins,omitempty"`
	AgentRole          string            `json:"agent_role,omitempty"`
	AgentWritePaths    []string          `json:"agent_write_paths,omitempty"`
	AgentAllowedTools  []string          `json:"agent_allowed_tools,omitempty"`
	AgentSandbox       string            `json:"agent_sandbox,omitempty"`
	AgentMaxChangesets int               `json:"agent_max_changesets,omitempty"`
}

// ComputeAuthorityDigest hashes the full executable authority set for slice grant pinning (C9).
func ComputeAuthorityDigest(in AuthorityDigestInput) string {
	sort.Strings(in.Secrets)
	sort.Strings(in.Reveal)
	sort.Strings(in.Network)
	sort.Strings(in.Capabilities)
	sort.Strings(in.AgentWritePaths)
	sort.Strings(in.AgentAllowedTools)
	sort.Slice(in.ResolvedServices, func(i, j int) bool {
		return in.ResolvedServices[i].Name < in.ResolvedServices[j].Name
	})
	raw, _ := json.Marshal(in)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// EvidenceFingerprintInput captures all 10 semantic execution inputs required for
// safe check carryover (C6). Tree equality alone is never sufficient.
type EvidenceFingerprintInput struct {
	ResultTreeID           string            `json:"result_tree_id"`
	BaseCommitID           string            `json:"base_commit_id,omitempty"` // populated iff check.BaseSensitive == true
	ProducerRevisionDigest string            `json:"producer_revision_digest"`
	ResolvedEventInputs    map[string]string `json:"resolved_event_inputs,omitempty"`
	ServiceImageDigests    map[string]string `json:"service_image_digests,omitempty"`
	ContainerSpecDigest    string            `json:"container_spec_digest"`
	CheckoutScopeHash      string            `json:"checkout_scope_hash"`
	RunnerTrustClass       TrustClass        `json:"runner_trust_class"`
	SecurityPolicyDigest   string            `json:"security_policy_digest"`
	InvalidationInputsHash string            `json:"invalidation_inputs_hash,omitempty"`
}

// ComputeEvidenceFingerprint computes the canonical SHA-256 semantic evidence
// fingerprint (C6). Returns empty string if any required service lacks a resolved
// OCI digest (disabling carryover for floating tags).
func ComputeEvidenceFingerprint(in EvidenceFingerprintInput) (string, bool) {
	if in.ResultTreeID == "" || in.ProducerRevisionDigest == "" || in.ContainerSpecDigest == "" {
		return "", false
	}
	for _, digest := range in.ServiceImageDigests {
		if digest == "" {
			return "", false
		}
	}
	raw, _ := json.Marshal(in)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), true
}

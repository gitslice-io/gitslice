package workflows

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/server/storage"
)

const (
	MaxRegenFileBytes  = 8 << 20
	MaxRegenTotalBytes = 16 << 20
	MaxRegenIterations = 2
)

var (
	ErrLocalAttestationRejected = errors.New("local check attestation rejected")
	ErrIndependentReviewNeeded  = errors.New("local_ci: review requires independent reviewer approval or server execution")
	ErrRegenWritebackRejected   = errors.New("regeneration writeback rejected")
)

// LocalAttestationInput bundles all facts verified when accepting a user_attestation
// uploaded via UpdateChangeset.local_checks (C8).
type LocalAttestationInput struct {
	AuthorHasSecretAccess  bool
	TouchedPaths           []string
	PatchsetResultTreeID   string
	ClaimedResultTreeID    string
	Runtime                string
	ClaimedDockerfileHash  string
	HeadDockerfileHash     string
	ClaimedContainerDigest string
	HeadContainerDigest    string
	TargetWorkflow         workflowspec.CompiledWorkflow
	TargetCheck            workflowspec.CompiledCheck
}

// ValidateLocalAttestation enforces all 7 upload-time local CI acceptance rules (C8).
func ValidateLocalAttestation(in LocalAttestationInput) error {
	if !in.AuthorHasSecretAccess {
		return fmt.Errorf("%w: author lacks trusted secret/writer authority", ErrLocalAttestationRejected)
	}
	if in.TargetCheck.LocalCI == workflowspec.LocalCIOff {
		return fmt.Errorf("%w: check %s has local_ci: off", ErrLocalAttestationRejected, in.TargetCheck.Key)
	}
	if in.Runtime != "container" {
		return fmt.Errorf("%w: runtime %q must be 'container'", ErrLocalAttestationRejected, in.Runtime)
	}
	if in.PatchsetResultTreeID == "" || in.ClaimedResultTreeID != in.PatchsetResultTreeID {
		return fmt.Errorf("%w: claimed result_tree_id does not match patchset tree", ErrLocalAttestationRejected)
	}
	for _, p := range in.TouchedPaths {
		if IsSensitiveCIPath(p) {
			return fmt.Errorf("%w: patchset modifies sensitive CI path %q", ErrLocalAttestationRejected, p)
		}
	}
	if len(in.TargetWorkflow.Secrets) > 0 || len(in.TargetWorkflow.Reveal) > 0 {
		return fmt.Errorf("%w: secret-bearing checks cannot be satisfied locally", ErrLocalAttestationRejected)
	}
	if in.TargetWorkflow.RunsOn == nil || in.TargetWorkflow.RunsOn.TrustClass != workflowspec.TrustClassPool {
		return fmt.Errorf("%w: only pool container checks support local_ci attestation", ErrLocalAttestationRejected)
	}
	if in.TargetWorkflow.ExecutorKind != workflowspec.ExecutorBash {
		return fmt.Errorf("%w: non-bash workflows cannot be satisfied locally", ErrLocalAttestationRejected)
	}
	if in.HeadDockerfileHash != "" && in.ClaimedDockerfileHash != in.HeadDockerfileHash {
		return fmt.Errorf("%w: dockerfile SHA-256 mismatch with landed HEAD", ErrLocalAttestationRejected)
	}
	if in.HeadContainerDigest != "" && in.ClaimedContainerDigest != in.HeadContainerDigest {
		return fmt.Errorf("%w: normalized container_spec_digest mismatch with landed HEAD", ErrLocalAttestationRejected)
	}
	return nil
}

// VerifyLocalCISubmitEligibility enforces submit-time local_ci: review|trusted|off policy (C8).
func VerifyLocalCISubmitEligibility(policy workflowspec.LocalCIPolicy, authorSubjectID, agentControllerSubjectID string, reviewerSubjectIDs []string) error {
	switch policy {
	case workflowspec.LocalCITrusted:
		return nil
	case workflowspec.LocalCIOff:
		return fmt.Errorf("%w: local_ci is off", ErrLocalAttestationRejected)
	case workflowspec.LocalCIReview:
		for _, rev := range reviewerSubjectIDs {
			if rev != "" && rev != authorSubjectID && (agentControllerSubjectID == "" || rev != agentControllerSubjectID) {
				return nil
			}
		}
		return ErrIndependentReviewNeeded
	default:
		return fmt.Errorf("%w: unknown local_ci policy %q", ErrLocalAttestationRejected, policy)
	}
}

// IsSensitiveCIPath matches paths whose modification escalates CI/secret approval
// to account admin and blocks local_ci uploads.
func IsSensitiveCIPath(p string) bool {
	clean := strings.TrimPrefix(strings.TrimSpace(p), "/")
	parts := strings.Split(clean, "/")
	for _, seg := range parts {
		if seg == ".gitslice" || seg == "Dockerfile" || strings.HasSuffix(seg, ".Dockerfile") {
			return true
		}
	}
	return strings.Contains("/"+clean+"/", "/ci/") ||
		strings.Contains("/"+clean+"/", "/ops/ci/") ||
		strings.Contains("/"+clean+"/", "/ops/proto/")
}

// CanCarryOverEvidence evaluates whether a prior CheckEvidence row may carry
// forward onto a new ValidationSubject under strict semantic fingerprint rules (C6).
func CanCarryOverEvidence(
	prior storage.CheckEvidenceRecord,
	targetCheck workflowspec.CompiledCheck,
	targetInput workflowspec.EvidenceFingerprintInput,
	isMechanicalRebase bool,
	changedBetweenBases []string,
) (newFingerprint string, ok bool) {
	if prior.ReportedStatus != "passed" {
		return "", false
	}
	// Strictly exclude overrides, external attestations, and non-execution evidence (C6).
	switch prior.EvidenceKind {
	case "platform_execution", "runner_execution":
	default:
		return "", false
	}
	if prior.EvidenceFingerprint == "" {
		return "", false
	}
	if !targetCheck.BaseSensitive {
		targetInput.BaseCommitID = ""
	}
	fp, valid := workflowspec.ComputeEvidenceFingerprint(targetInput)
	if !valid {
		return "", false
	}
	if isMechanicalRebase {
		// Path-disjoint mechanical rebase reuse is disabled by default and requires
		// base_sensitive=false + closed dependency_paths with zero intersecting edits (C6).
		if !targetCheck.ReuseOnRebase || targetCheck.BaseSensitive || len(targetCheck.DependencyPaths) == 0 {
			return "", false
		}
		for _, changed := range changedBetweenBases {
			if IsSensitiveCIPath(changed) {
				return "", false
			}
			for _, dep := range targetCheck.DependencyPaths {
				if matchSimplePrefixOrExact(changed, dep) {
					return "", false
				}
			}
			for _, inv := range targetCheck.InvalidationPaths {
				if matchSimplePrefixOrExact(changed, inv) {
					return "", false
				}
			}
		}
	}
	return fp, prior.EvidenceFingerprint == fp
}

func matchSimplePrefixOrExact(filePath, pattern string) bool {
	fp := strings.TrimPrefix(path.Clean("/"+filePath), "/")
	pat := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(pattern), "/**"), "/")
	if pat == "" || pat == "**" {
		return true
	}
	return fp == pat || strings.HasPrefix(fp, pat+"/")
}

// CapturedFile represents one file returned by a regeneration run.
type CapturedFile struct {
	Path      string
	Content   []byte
	Deleted   bool
	IsSymlink bool
}

// ValidateRegenerationWriteback enforces the privileged merge: regenerate
// writeback protocol (H15).
func ValidateRegenerationWriteback(
	claims RunTokenClaims,
	allowedCanonicalPaths []string,
	expectedBaseTreeID string,
	actualBaseTreeID string,
	expectedGeneration int,
	actualGeneration int,
	iteration int,
	files []CapturedFile,
) error {
	if !claims.HasOp(OpRegenWriteback) {
		return fmt.Errorf("%w: run token lacks regeneration_writeback capability", ErrRegenWritebackRejected)
	}
	if iteration > MaxRegenIterations {
		return fmt.Errorf("%w: exceeded max regeneration iterations (%d)", ErrRegenWritebackRejected, MaxRegenIterations)
	}
	if expectedBaseTreeID == "" || expectedBaseTreeID != actualBaseTreeID || expectedGeneration != actualGeneration {
		return fmt.Errorf("%w: base tree or patchset generation moved", ErrRegenWritebackRejected)
	}
	allowed := make(map[string]bool, len(allowedCanonicalPaths))
	for _, ap := range allowedCanonicalPaths {
		allowed[path.Clean("/"+strings.TrimPrefix(ap, "/"))] = true
	}
	seen := map[string]bool{}
	var totalBytes int64
	for _, f := range files {
		if f.IsSymlink {
			return fmt.Errorf("%w: symlinks are forbidden (%q)", ErrRegenWritebackRejected, f.Path)
		}
		if strings.Contains(f.Path, "..") || strings.Contains(f.Path, "\\") {
			return fmt.Errorf("%w: path traversal forbidden (%q)", ErrRegenWritebackRejected, f.Path)
		}
		canon := path.Clean("/" + strings.TrimPrefix(f.Path, "/"))
		if !allowed[canon] {
			return fmt.Errorf("%w: unauthorized regeneration path %q", ErrRegenWritebackRejected, canon)
		}
		if seen[canon] {
			return fmt.Errorf("%w: duplicate captured path %q", ErrRegenWritebackRejected, canon)
		}
		seen[canon] = true
		if !f.Deleted {
			if int64(len(f.Content)) > MaxRegenFileBytes {
				return fmt.Errorf("%w: file %q exceeds 8 MiB limit", ErrRegenWritebackRejected, canon)
			}
			totalBytes += int64(len(f.Content))
			if totalBytes > MaxRegenTotalBytes {
				return fmt.Errorf("%w: total writeback exceeds 16 MiB limit", ErrRegenWritebackRejected)
			}
		}
	}
	return nil
}

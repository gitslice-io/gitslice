package workflows

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"gitslice.io/gitslice/contracts/workflowspec"
)

var (
	ErrHostedUnavailable       = errors.New("hosted_unavailable: hosted execution is not configured on this server (no fallback to self-hosted runners)")
	ErrMissingDeliveryID       = errors.New("missing_delivery_id: webhook requires a delivery ID header")
	ErrCausalDepthExceeded     = errors.New("causal_depth_exceeded: completion chain exceeded max depth")
	ErrCausalFanoutExceeded    = errors.New("causal_fanout_exceeded: root event exceeded max fan-out budget")
	ErrUntrustedEscalationDeny = errors.New("permission_denied: untrusted completion event cannot trigger privileged workflow")
)

// DeriveWebhookDedupeKey computes a deterministic, time-bucket-free webhook
// deduplication key across arbitrary retry timestamp boundaries.
func DeriveWebhookDedupeKey(configuredHeader string, headers map[string]string, rawBody []byte, requireDeliveryID bool) (string, error) {
	lookupHeader := func(name string) (string, string, bool) {
		target := strings.ToLower(strings.TrimSpace(name))
		if target == "" {
			return "", "", false
		}
		for k, v := range headers {
			if strings.ToLower(strings.TrimSpace(k)) == target && strings.TrimSpace(v) != "" {
				return target, strings.TrimSpace(v), true
			}
		}
		return "", "", false
	}

	candidates := []string{}
	if strings.TrimSpace(configuredHeader) != "" {
		candidates = append(candidates, configuredHeader)
	}
	candidates = append(candidates, "X-GitHub-Delivery", "Idempotency-Key", "X-Delivery-ID")
	for _, cand := range candidates {
		if hName, hVal, ok := lookupHeader(cand); ok {
			sum := sha256.Sum256([]byte(hName + ":" + hVal))
			return "hdr:" + hex.EncodeToString(sum[:]), nil
		}
	}
	if requireDeliveryID {
		return "", ErrMissingDeliveryID
	}
	// Pure content hash with ZERO wall-clock minute bucket jitter.
	sum := sha256.Sum256(rawBody)
	return "body:" + hex.EncodeToString(sum[:]), nil
}

// DeriveScheduleDedupeKey returns the deterministic dedupe key for one cron fire.
func DeriveScheduleDedupeKey(scheduleGen int64, scheduledFireUnix int64) string {
	return fmt.Sprintf("cron:%d:%d", scheduleGen, scheduledFireUnix)
}

// ResolveExecutionTarget maps a compiled placement spec to its execution_target
// WITHOUT ever silently degrading across trust boundaries (C4).
func ResolveExecutionTarget(kind workflowspec.ExecutorKind, runsOn *workflowspec.RunsOn, hostedDispatcherConfigured bool) (executionTarget string, trustClass workflowspec.TrustClass, err error) {
	if kind == workflowspec.ExecutorHTTP || kind == workflowspec.ExecutorSteps {
		return "server", workflowspec.TrustClassHosted, nil
	}
	if runsOn == nil {
		return "", "", fmt.Errorf("missing runs_on placement")
	}
	switch runsOn.TrustClass {
	case workflowspec.TrustClassHosted:
		if !hostedDispatcherConfigured {
			return "", "", ErrHostedUnavailable
		}
		return "hosted", workflowspec.TrustClassHosted, nil
	case workflowspec.TrustClassPool:
		return "runner", workflowspec.TrustClassPool, nil
	case workflowspec.TrustClassSelfHosted:
		return "runner", workflowspec.TrustClassSelfHosted, nil
	default:
		return "", "", fmt.Errorf("unsupported trust_class %q", runsOn.TrustClass)
	}
}

// ConcurrencyNamespace returns the isolated concurrency namespace separating
// trusted, untrusted contributor, and preview executions (H14).
func ConcurrencyNamespace(trustLevel string, isPreview bool, changesetID string) string {
	if isPreview {
		return "preview:" + changesetID
	}
	if trustLevel != "trusted" {
		return "untrusted:" + changesetID
	}
	return "trusted"
}

// MinTrustLevel computes monotonic trust propagation along a completion chain (H7, H17).
func MinTrustLevel(a, b string) string {
	rank := func(t string) int {
		switch t {
		case "trusted":
			return 2
		case "external":
			return 1
		default:
			return 0 // untrusted
		}
	}
	if rank(a) <= rank(b) {
		return normalizeTrust(a)
	}
	return normalizeTrust(b)
}

func normalizeTrust(t string) string {
	switch t {
	case "trusted", "external", "untrusted":
		return t
	default:
		return "untrusted"
	}
}

// CheckCompletionDispatchGate enforces H7 & H17 before emitting or routing a
// workflow.completed / check.completed downstream trigger.
func CheckCompletionDispatchGate(
	parentCausalDepth int,
	rootEventFanout int,
	isPreview bool,
	isLocalAttestation bool,
	propagatedTrust string,
	downstream workflowspec.CompiledWorkflow,
) error {
	if isPreview || isLocalAttestation {
		return ErrUntrustedEscalationDeny
	}
	if parentCausalDepth+1 > workflowspec.MaxCausalDepth {
		return ErrCausalDepthExceeded
	}
	if rootEventFanout+1 > workflowspec.MaxCausalFanout {
		return ErrCausalFanoutExceeded
	}
	if propagatedTrust != "trusted" && workflowRequiresPrivilegedAuthority(downstream) {
		return ErrUntrustedEscalationDeny
	}
	return nil
}

func workflowRequiresPrivilegedAuthority(wf workflowspec.CompiledWorkflow) bool {
	if len(wf.Secrets) > 0 || len(wf.Reveal) > 0 || len(wf.Capabilities) > 0 {
		return true
	}
	if wf.Egress == workflowspec.EgressDirect {
		return true
	}
	if wf.ExecutorKind == workflowspec.ExecutorAgent {
		return true
	}
	if wf.RunsOn != nil && wf.RunsOn.HostExec {
		return true
	}
	for _, s := range wf.Steps {
		if len(s.Secrets) > 0 || len(s.Reveal) > 0 || len(s.Capabilities) > 0 || s.Egress == workflowspec.EgressDirect {
			return true
		}
		if s.ExecutorKind == workflowspec.ExecutorAgent || (s.RunsOn != nil && s.RunsOn.HostExec) {
			return true
		}
	}
	return false
}

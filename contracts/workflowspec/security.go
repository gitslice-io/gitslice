package workflowspec

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	memoryPattern = regexp.MustCompile(`^([1-9][0-9]*)(m|g|Mi|Gi)$`)
	cpuPattern    = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)$`)
	digestPattern = regexp.MustCompile(`@(sha256:[0-9a-f]{64})$`)
	imagePattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]{0,255}$`)
)

// ValidateServiceSpec validates a sidecar service definition with the exact same
// security posture as primary workload containers (C10).
func ValidateServiceSpec(name string, svc ServiceSpec) (ServiceSpec, error) {
	name = strings.TrimSpace(name)
	if !serviceNamePattern.MatchString(name) {
		return ServiceSpec{}, fmt.Errorf("service name %q must match ^[a-z0-9][a-z0-9-]{0,62}$", name)
	}
	svc.Name = name
	svc.Image = strings.TrimSpace(svc.Image)
	if err := validateOCIImage(svc.Image, "services."+name+".image"); err != nil {
		return ServiceSpec{}, err
	}
	if m := digestPattern.FindStringSubmatch(svc.Image); len(m) == 2 {
		svc.ImageDigest = m[1]
	}
	if svc.Memory != "" {
		if err := validateMemory(svc.Memory, "services."+name+".memory"); err != nil {
			return ServiceSpec{}, err
		}
	}
	if svc.ReadyTimeoutMS < 0 || svc.ReadyTimeoutMS > int64(MaxWorkflowTimeout.Milliseconds()) {
		return ServiceSpec{}, fmt.Errorf("services.%s.ready_timeout out of range", name)
	}
	for k, v := range svc.Env {
		if err := validateEnvPair("services."+name+".env", k, v, false); err != nil {
			return ServiceSpec{}, err
		}
		// Implicit secrets in shared services are forbidden (C10).
		if strings.Contains(v, "${{") && strings.Contains(v, "secrets.") {
			return ServiceSpec{}, fmt.Errorf("services.%s.env.%s: secret interpolation is forbidden in shared service definitions", name, k)
		}
	}
	return svc, nil
}

func validateOCIImage(img, field string) error {
	if img == "" {
		return fmt.Errorf("%s is required", field)
	}
	if strings.ContainsAny(img, " \t\r\n;$`|&<>") || !imagePattern.MatchString(img) {
		return fmt.Errorf("%s %q is not a valid OCI image reference", field, img)
	}
	if strings.HasPrefix(img, "-") {
		return fmt.Errorf("%s %q must not start with '-'", field, img)
	}
	return nil
}

func validateMemory(mem, field string) error {
	m := memoryPattern.FindStringSubmatch(strings.TrimSpace(mem))
	if m == nil {
		return fmt.Errorf("%s %q must be e.g. 512m, 2g, 4Gi", field, mem)
	}
	val, _ := strconv.Atoi(m[1])
	unit := m[2]
	var mb int
	switch unit {
	case "m", "Mi":
		mb = val
	case "g", "Gi":
		mb = val * 1024
	}
	if mb < 64 || mb > 32*1024 {
		return fmt.Errorf("%s %q must be between 64m and 32g", field, mem)
	}
	return nil
}

func validateCPUs(cpus, field string) error {
	c := strings.TrimSpace(cpus)
	if !cpuPattern.MatchString(c) {
		return fmt.Errorf("%s %q must be a positive number (e.g. 2 or 1.5)", field, cpus)
	}
	v, err := strconv.ParseFloat(c, 64)
	if err != nil || v <= 0 || v > 32 {
		return fmt.Errorf("%s %q must be between 0.1 and 32", field, cpus)
	}
	return nil
}

func validateEnvPair(prefix, key, val string, allowExpressions bool) error {
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "=\r\n\x00 \t") {
		return fmt.Errorf("%s.%q: invalid environment variable name", prefix, key)
	}
	upper := strings.ToUpper(key)
	switch {
	case strings.HasPrefix(upper, "LD_"),
		upper == "GS_TOKEN",
		upper == "GITSLICE_RUN_TOKEN",
		upper == "GITSLICE_TRIGGER_DISPATCH_SECRET",
		upper == "GITSLICE_WORKFLOW_DISPATCH_SECRET":
		return fmt.Errorf("%s.%s: reserved environment variable", prefix, key)
	}
	if strings.ContainsRune(val, '\x00') {
		return fmt.Errorf("%s.%s: NUL byte not allowed", prefix, key)
	}
	_ = allowExpressions
	return nil
}

// ValidateRunsOn validates a placement specification and ensures strict trust-class separation (C4).
func ValidateRunsOn(r *RunsOn, account string) error {
	if r == nil {
		return nil
	}
	switch r.TrustClass {
	case TrustClassHosted:
		if r.Pool != "" || len(r.Labels) > 0 || len(r.Targets) > 0 || r.HostExec {
			return fmt.Errorf("runs_on: hosted cannot be combined with pool, labels, targets, or host_exec")
		}
		return nil
	case TrustClassPool:
		if r.HostExec || len(r.Targets) > 0 {
			return fmt.Errorf("runs_on: pool runs strictly in container sandboxes (targets and host_exec are forbidden)")
		}
		if r.Pool != "" && !labelPattern.MatchString(r.Pool) {
			return fmt.Errorf("runs_on.pool %q must match ^[a-z0-9][a-z0-9._-]{0,63}$", r.Pool)
		}
		for _, lbl := range r.Labels {
			if !labelPattern.MatchString(lbl) {
				return fmt.Errorf("runs_on.labels %q must match ^[a-z0-9][a-z0-9._-]{0,63}$", lbl)
			}
		}
		return nil
	case TrustClassSelfHosted:
		if len(r.Targets) == 0 {
			return fmt.Errorf("runs_on.self_hosted requires at least one target (label, @account/group, or runner ID)")
		}
		if len(r.Targets) > MaxRunsOnTargets {
			return fmt.Errorf("runs_on.self_hosted exceeds max %d targets", MaxRunsOnTargets)
		}
		for _, t := range r.Targets {
			if err := validateSelfHostedTarget(t, account); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("invalid runs_on trust_class %q (use hosted, pool, or self_hosted)", r.TrustClass)
	}
}

func validateSelfHostedTarget(target, account string) error {
	t := strings.TrimSpace(target)
	if t == "" {
		return fmt.Errorf("runs_on target is empty")
	}
	if strings.HasPrefix(t, "@") {
		if !groupPattern.MatchString(t) {
			return fmt.Errorf("runs_on group target %q must match @<account>/<group>", t)
		}
		grpAcct, _, _ := strings.Cut(strings.TrimPrefix(t, "@"), "/")
		if account != "" && grpAcct != account {
			return fmt.Errorf("runs_on group target %q must belong to account %q", t, account)
		}
		return nil
	}
	if runnerIDPattern.MatchString(t) || labelPattern.MatchString(t) {
		return nil
	}
	return fmt.Errorf("invalid runs_on target %q", t)
}

// ValidateEgressAndNetwork validates network host allowlists and egress modes.
func ValidateEgressAndNetwork(egress EgressMode, network []string) (EgressMode, []string, error) {
	cleanedNet := make([]string, 0, len(network))
	seen := map[string]bool{}
	for _, rawHost := range network {
		h := strings.ToLower(strings.TrimSpace(rawHost))
		if h == "" {
			return "", nil, fmt.Errorf("network entry is empty")
		}
		if err := validateNetworkHost(h); err != nil {
			return "", nil, err
		}
		if !seen[h] {
			seen[h] = true
			cleanedNet = append(cleanedNet, h)
		}
	}
	sort.Strings(cleanedNet)

	if egress == "" {
		if len(cleanedNet) > 0 {
			egress = EgressHTTPGate
		} else {
			egress = EgressOffline
		}
	}
	switch egress {
	case EgressOffline:
		if len(cleanedNet) > 0 {
			return "", nil, fmt.Errorf("egress: offline cannot be combined with network allowlist hosts")
		}
	case EgressHTTPGate:
		if len(cleanedNet) == 0 {
			return "", nil, fmt.Errorf("egress: http-gate requires at least one network host")
		}
	case EgressDirect:
	default:
		return "", nil, fmt.Errorf("invalid egress %q (use offline, http-gate, or direct)", egress)
	}
	return egress, cleanedNet, nil
}

func validateNetworkHost(h string) error {
	if strings.Contains(h, "://") || strings.ContainsAny(h, "/?#@ \t\r\n") {
		return fmt.Errorf("network host %q must be a bare hostname (no scheme, path, or credentials)", h)
	}
	hostOnly := h
	if strings.HasPrefix(hostOnly, "*.") {
		hostOnly = strings.TrimPrefix(hostOnly, "*.")
		if !strings.Contains(hostOnly, ".") {
			return fmt.Errorf("network wildcard %q is too broad", h)
		}
	}
	if ip := net.ParseIP(hostOnly); ip != nil {
		return fmt.Errorf("network host %q: IP literals are forbidden", h)
	}
	for _, reserved := range []string{"localhost", ".localhost", ".local", ".internal", ".home.arpa"} {
		if hostOnly == strings.TrimPrefix(reserved, ".") || strings.HasSuffix(hostOnly, reserved) {
			return fmt.Errorf("network host %q: reserved hostname is forbidden", h)
		}
	}
	if _, err := url.Parse("https://" + hostOnly); err != nil {
		return fmt.Errorf("network host %q: %v", h, err)
	}
	return nil
}

// ValidateRetryPolicy enforces explicit side-effect & idempotency guards (C5, H10).
func ValidateRetryPolicy(retry RetrySpec, kind ExecutorKind, runsOn *RunsOn, egress EgressMode, isPreSubmit bool) (RetrySpec, error) {
	if retry.MaxAttempts == 0 {
		if isPreSubmit && (kind == ExecutorBash || kind == ExecutorSteps) && (runsOn == nil || !runsOn.HostExec) && egress != EgressDirect {
			retry.MaxAttempts = 2
			retry.On = []string{"infra"}
		} else {
			retry.MaxAttempts = 1
		}
	}
	if retry.MaxAttempts < 1 || retry.MaxAttempts > 5 {
		return RetrySpec{}, fmt.Errorf("retry.max_attempts must be between 1 and 5")
	}
	if retry.Idempotency == "" {
		retry.Idempotency = "none"
	}
	switch retry.Idempotency {
	case "none", "key", "reconcile":
	default:
		return RetrySpec{}, fmt.Errorf("invalid retry.idempotency %q (use none, key, or reconcile)", retry.Idempotency)
	}
	for _, cond := range retry.On {
		switch cond {
		case "infra", "timeout", "network":
		default:
			return RetrySpec{}, fmt.Errorf("invalid retry.on condition %q (use infra, timeout, or network)", cond)
		}
	}
	isSideEffecting := kind == ExecutorHTTP || kind == ExecutorWorker ||
		(runsOn != nil && runsOn.HostExec) || egress == EgressDirect
	if retry.MaxAttempts > 1 && isSideEffecting {
		if !retry.AllowSideEffects || retry.Idempotency == "none" {
			return RetrySpec{}, fmt.Errorf("retry.max_attempts > 1 on side-effecting execution (%s / host_exec / egress:direct) requires retry.allow_side_effects: true and retry.idempotency: key|reconcile", kind)
		}
	}
	return retry, nil
}

// ValidateCapabilities checks declared privileged capabilities (H28, H15).
func ValidateCapabilities(caps []string) ([]string, error) {
	out := make([]string, 0, len(caps))
	seen := map[string]bool{}
	for _, c := range caps {
		c = strings.TrimSpace(c)
		switch c {
		case "codeintel_publish", "regeneration_writeback":
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		default:
			return nil, fmt.Errorf("unknown capability %q (allowed: codeintel_publish, regeneration_writeback)", c)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ValidatePermissionCeiling enforces that child permissions (step inside workflow,
// or template invoked by caller) never exceed the parent's policy ceiling (H5).
func ValidatePermissionCeiling(
	parentSecrets, childSecrets []string,
	parentReveal, childReveal []string,
	parentNetwork, childNetwork []string,
	parentEgress, childEgress EgressMode,
	parentCaps, childCaps []string,
	parentTimeoutMS, childTimeoutMS int64,
	scopeLabel string,
) (effectiveTimeoutMS int64, err error) {
	if err := ensureSubset(childSecrets, parentSecrets, scopeLabel+" secrets"); err != nil {
		return 0, err
	}
	if err := ensureSubset(childReveal, parentReveal, scopeLabel+" reveal"); err != nil {
		return 0, err
	}
	if err := ensureSubset(childCaps, parentCaps, scopeLabel+" capabilities"); err != nil {
		return 0, err
	}
	if egressRank(childEgress) > egressRank(parentEgress) {
		return 0, fmt.Errorf("%s egress %q exceeds parent ceiling %q", scopeLabel, childEgress, parentEgress)
	}
	if parentEgress == EgressHTTPGate && childEgress == EgressHTTPGate {
		if err := ensureSubset(childNetwork, parentNetwork, scopeLabel+" network"); err != nil {
			return 0, err
		}
	}
	effectiveTimeoutMS = childTimeoutMS
	if effectiveTimeoutMS <= 0 || (parentTimeoutMS > 0 && effectiveTimeoutMS > parentTimeoutMS) {
		effectiveTimeoutMS = parentTimeoutMS
	}
	return effectiveTimeoutMS, nil
}

func egressRank(m EgressMode) int {
	switch m {
	case EgressOffline, "":
		return 0
	case EgressHTTPGate:
		return 1
	case EgressDirect:
		return 2
	default:
		return 99
	}
}

func ensureSubset(child, parent []string, label string) error {
	allowed := make(map[string]bool, len(parent))
	for _, p := range parent {
		allowed[p] = true
	}
	for _, c := range child {
		if !allowed[c] {
			return fmt.Errorf("%s: %q is not authorized by enclosing policy", label, c)
		}
	}
	return nil
}

// ValidateCacheSpecs validates keyed workflow_caches entries (H18, H27).
func ValidateCacheSpecs(caches []CacheSpec, hasReveal bool) error {
	if len(caches) > MaxCachesPerJob {
		return fmt.Errorf("caches exceeds max %d entries", MaxCachesPerJob)
	}
	for i, c := range caches {
		if strings.TrimSpace(c.Key) == "" || len(c.Key) > MaxCacheKeyLen {
			return fmt.Errorf("caches[%d].key must be 1..%d characters", i, MaxCacheKeyLen)
		}
		if len(c.Paths) == 0 || len(c.Paths) > MaxCachePaths {
			return fmt.Errorf("caches[%d].paths must have 1..%d entries", i, MaxCachePaths)
		}
		for _, p := range c.Paths {
			clean := strings.TrimSpace(p)
			if clean == "" || strings.Contains(clean, "..") {
				return fmt.Errorf("caches[%d].paths entry %q is invalid", i, p)
			}
			for _, forbidden := range []string{"/run/secrets", "/etc", "/proc", "/sys", ".gs"} {
				if clean == forbidden || strings.HasPrefix(clean, forbidden+"/") {
					return fmt.Errorf("caches[%d].paths entry %q points to forbidden sensitive path", i, p)
				}
			}
		}
		if hasReveal && !c.AllowWithReveal {
			return fmt.Errorf("caches[%d]: cache writes are blocked on runs with reveal: secrets unless allow_with_reveal: true is explicitly set", i)
		}
		if hasReveal && c.ShareWithUntrustedRead {
			return fmt.Errorf("caches[%d]: share_with_untrusted_read cannot be enabled on runs with reveal: secrets", i)
		}
	}
	return nil
}

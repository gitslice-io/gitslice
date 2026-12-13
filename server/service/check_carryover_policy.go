package service

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	carryoverStrategyPathDisjoint = "path_disjoint_pushrebase"
	carryoverSummaryPrefix        = "carried over passing result from patchset "
)

// CheckCarryoverPolicy controls when passing checks from a previous patchset
// may be safely carried over onto a server-rebased (pushrebase) patchset whose
// base commit moved forward on target_ref.
//
// Policy evaluation is strictly fail-closed: any overlap with edited paths,
// any modification to .gitslice/** or sensitive global/build/manifest files,
// any missing/non-passing required check, or any check trigger/input overlap
// refuses carryover and forces a fresh CI run.
type CheckCarryoverPolicy struct {
	// SensitivePathGlobs lists path globs (matched against account-relative
	// logical paths) that invalidate optimistic check carryover whenever any
	// upstream commit between old base and new head touches them.
	SensitivePathGlobs []string

	// AllowedUpstreamGlobs, when non-empty, further restricts carryover so
	// EVERY upstream changed path must match at least one allowed glob (in
	// addition to not matching any SensitivePathGlobs or .gitslice/**).
	AllowedUpstreamGlobs []string

	// StrictRootCheckScope, when true, refuses to carry over root-level checks
	// that omit an explicit `paths:` filter.
	StrictRootCheckScope bool
}

// DefaultCheckCarryoverPolicy returns a conservative default carryover policy
// that blocks carryover whenever policy, CI, container, build, vendored, or
// dependency manifest files changed upstream. Glob matching is case-insensitive.
//
// Note: a root-level check in `/.gitslice/checks.yaml` with no `paths:` filter
// still carries over when upstream touched only strictly disjoint non-sensitive
// paths outside the check's `working_dir`, `include:`, and `build:` inputs;
// set StrictRootCheckScope=true to require an explicit `paths:` filter on root
// checks before carrying them over.
func DefaultCheckCarryoverPolicy() CheckCarryoverPolicy {
	return CheckCarryoverPolicy{
		SensitivePathGlobs: []string{
			// Gitslice policy & CI definitions (also enforced unconditionally via touchesGitslice).
			".gitslice/**",
			"**/.gitslice/**",
			// CI / workflow infrastructure.
			"ci/**",
			".github/**",
			".gitlab-ci.yml",
			".circleci/**",
			".buildkite/**",
			".gitmodules",
			// Containers, makefiles & toolchain pins.
			"dockerfile",
			"**/dockerfile",
			"dockerfile.*",
			"**/dockerfile.*",
			"*.dockerfile",
			"**/*.dockerfile",
			"containerfile",
			"**/containerfile",
			"containerfile.*",
			"**/containerfile.*",
			".dockerignore",
			"**/.dockerignore",
			"docker-compose*.yml",
			"**/docker-compose*.yml",
			"docker-compose*.yaml",
			"**/docker-compose*.yaml",
			"makefile",
			"**/makefile",
			"gnumakefile",
			"**/gnumakefile",
			"*.mk",
			"**/*.mk",
			".tool-versions",
			"**/.tool-versions",
			".go-version",
			"**/.go-version",
			".nvmrc",
			"**/.nvmrc",
			".node-version",
			"**/.node-version",
			".python-version",
			"**/.python-version",
			".golangci.yml",
			"**/.golangci.yml",
			".golangci.yaml",
			"**/.golangci.yaml",
			// Go modules, workspaces & vendor trees.
			"go.mod",
			"**/go.mod",
			"go.sum",
			"**/go.sum",
			"go.work",
			"**/go.work",
			"go.work.sum",
			"**/go.work.sum",
			"vendor/**",
			"**/vendor/**",
			// JavaScript / TypeScript manifests & lockfiles.
			"package.json",
			"**/package.json",
			"package-lock.json",
			"**/package-lock.json",
			"pnpm-lock.yaml",
			"**/pnpm-lock.yaml",
			"pnpm-workspace.yaml",
			"**/pnpm-workspace.yaml",
			"yarn.lock",
			"**/yarn.lock",
			"bun.lock",
			"**/bun.lock",
			"bun.lockb",
			"**/bun.lockb",
			"tsconfig.json",
			"**/tsconfig.json",
			"tsconfig.*.json",
			"**/tsconfig.*.json",
			// Rust / Python / Ruby / Bazel / Nix / JVM / CMake manifests.
			"cargo.toml",
			"**/cargo.toml",
			"cargo.lock",
			"**/cargo.lock",
			"pyproject.toml",
			"**/pyproject.toml",
			"poetry.lock",
			"**/poetry.lock",
			"uv.lock",
			"**/uv.lock",
			"setup.py",
			"**/setup.py",
			"setup.cfg",
			"**/setup.cfg",
			"requirements*.txt",
			"**/requirements*.txt",
			"gemfile",
			"**/gemfile",
			"gemfile.lock",
			"**/gemfile.lock",
			"workspace",
			"**/workspace",
			"workspace.bazel",
			"**/workspace.bazel",
			"module.bazel",
			"**/module.bazel",
			"build",
			"**/build",
			"build.bazel",
			"**/build.bazel",
			"*.bzl",
			"**/*.bzl",
			".bazelrc",
			"**/.bazelrc",
			"flake.nix",
			"**/flake.nix",
			"flake.lock",
			"**/flake.lock",
			"cmakelists.txt",
			"**/cmakelists.txt",
			"pom.xml",
			"**/pom.xml",
			"build.gradle",
			"**/build.gradle",
			"build.gradle.kts",
			"**/build.gradle.kts",
		},
	}
}

// IsSensitivePath reports whether canonicalPath (under account) is a sensitive
// policy/build/manifest file or fails the policy's optional allowlist.
func (p CheckCarryoverPolicy) IsSensitivePath(canonicalPath, account string) (bool, string) {
	cleaned := canonicalCleanPath(canonicalPath)
	if cleaned == "" {
		return true, "empty path"
	}
	if touchesGitslice(cleaned) {
		return true, ".gitslice policy/config path"
	}
	candidates := candidateLogicalPaths(cleaned, account)
	for _, glob := range p.SensitivePathGlobs {
		glob = strings.ToLower(strings.TrimSpace(glob))
		if glob == "" {
			continue
		}
		for _, cand := range candidates {
			matched, err := doublestar.Match(glob, strings.ToLower(cand))
			if err != nil {
				// Fail closed on invalid policy pattern.
				return true, fmt.Sprintf("invalid sensitive path glob %q", glob)
			}
			if matched {
				return true, fmt.Sprintf("matches sensitive path pattern %q", glob)
			}
		}
	}
	if len(p.AllowedUpstreamGlobs) > 0 {
		allowed := false
		for _, glob := range p.AllowedUpstreamGlobs {
			glob = strings.ToLower(strings.TrimSpace(glob))
			if glob == "" {
				continue
			}
			for _, cand := range candidates {
				matched, err := doublestar.Match(glob, strings.ToLower(cand))
				if err != nil {
					return true, fmt.Sprintf("invalid allowed upstream glob %q", glob)
				}
				if matched {
					allowed = true
					break
				}
			}
			if allowed {
				break
			}
		}
		if !allowed {
			return true, "upstream path outside configured carryover allowlist"
		}
	}
	return false, ""
}

// CheckCarryoverMetadata captures structured provenance embedded in the summary
// of a check run carried over across a path-disjoint optimistic pushrebase.
type CheckCarryoverMetadata struct {
	Strategy       string
	FromPatchsetID string
	FromPatchsetNo int64
	FromBaseCommit string
	ToBaseCommit   string
}

// FormatCarryoverSummary formats a check run summary tagged with structured
// path-disjoint carryover metadata.
func FormatCarryoverSummary(meta CheckCarryoverMetadata, prevSummary string) string {
	strategy := strings.TrimSpace(meta.Strategy)
	if strategy == "" {
		strategy = carryoverStrategyPathDisjoint
	}
	tag := fmt.Sprintf("[carryover=%s from_patchset=%s from_base=%s to_base=%s]",
		strategy,
		strings.TrimSpace(meta.FromPatchsetID),
		shortHotCommitID(meta.FromBaseCommit),
		shortHotCommitID(meta.ToBaseCommit),
	)
	base := fmt.Sprintf("%s%d %s", carryoverSummaryPrefix, meta.FromPatchsetNo, tag)
	prevSummary = strings.TrimSpace(prevSummary)
	if prevSummary == "" ||
		strings.HasPrefix(prevSummary, carryoverSummaryPrefix) ||
		strings.HasPrefix(prevSummary, "reused passing result from patchset ") {
		return base
	}
	return base + ": " + prevSummary
}

// ParseCarryoverMetadata extracts CheckCarryoverMetadata from a check run
// summary produced by FormatCarryoverSummary.
func ParseCarryoverMetadata(summary string) (CheckCarryoverMetadata, bool) {
	summary = strings.TrimSpace(summary)
	if !strings.HasPrefix(summary, carryoverSummaryPrefix) {
		return CheckCarryoverMetadata{}, false
	}
	rest := strings.TrimPrefix(summary, carryoverSummaryPrefix)
	openIdx := strings.Index(rest, "[")
	closeIdx := strings.Index(rest, "]")
	if openIdx <= 0 || closeIdx <= openIdx {
		return CheckCarryoverMetadata{}, false
	}
	psNumStr := strings.TrimSpace(rest[:openIdx])
	psNum, err := strconv.ParseInt(psNumStr, 10, 64)
	if err != nil {
		return CheckCarryoverMetadata{}, false
	}
	meta := CheckCarryoverMetadata{FromPatchsetNo: psNum}
	fields := strings.Fields(rest[openIdx+1 : closeIdx])
	for _, field := range fields {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch k {
		case "carryover":
			meta.Strategy = v
		case "from_patchset":
			meta.FromPatchsetID = v
		case "from_base":
			meta.FromBaseCommit = v
		case "to_base":
			meta.ToBaseCommit = v
		}
	}
	if meta.Strategy == "" || meta.FromPatchsetID == "" {
		return CheckCarryoverMetadata{}, false
	}
	return meta, true
}

// CarryoverDecision describes whether path-disjoint optimistic check carryover
// is permitted for a pushrebased patchset and which checks qualify.
type CarryoverDecision struct {
	Allowed            bool
	AllRequiredCarried bool
	Reason             string
	FromPatchset       *corev1.Patchset
	UpstreamPaths      []string
	EditedPaths        []string
	RequiredChecks     []string
	CarriedChecks      []string
	DisqualifiedChecks map[string]string
	EligibleRuns       map[string]*corev1.CheckRun
}

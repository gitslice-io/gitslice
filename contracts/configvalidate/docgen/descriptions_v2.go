package docgen

import "strings"

func lookupMessageDescription(fullName, shortName string, comments *protoComments) string {
	if comments != nil {
		if raw := strings.TrimSpace(comments.messages[fullName]); raw != "" {
			return raw
		}
	}
	if desc, ok := v2MessageDescriptions[shortName]; ok {
		return desc
	}
	return ""
}

func lookupFieldDescription(fullName, shortName, protoName, yamlKey string, comments *protoComments) string {
	if comments != nil {
		if raw := strings.TrimSpace(comments.fields[fullName][protoName]); raw != "" {
			return raw
		}
	}
	if byField, ok := v2FieldDescriptions[shortName]; ok {
		if desc, ok := byField[protoName]; ok {
			return desc
		}
		if desc, ok := byField[yamlKey]; ok {
			return desc
		}
	}
	if desc, ok := v2CommonFieldDescriptions[protoName]; ok {
		return desc
	}
	if desc, ok := v2CommonFieldDescriptions[yamlKey]; ok {
		return desc
	}
	return ""
}

var v2MessageDescriptions = map[string]string{
	"ConfigFile":        "Unified per-folder v2 configuration combining path ownership, merge policies, warm build-cache mounts, local hooks, coding-agent settings, file schemas, shared workflow defaults/services, and concise CI checks.",
	"WorkflowFile":      "Full v2 workflow definition under .gitslice/workflows/<name>.yaml for CI pipelines, deployments, schedules, inbound webhooks, external CI bridges, manual runbooks, and BYOA agent tasks.",
	"TemplateFile":      "Standalone reusable v2 workflow template outside .gitslice/ invoked via uses: //<account>[/<dir>]/<name>[@<tag>|@sha256:<commit>] under caller-bounded security ceilings.",
	"WorkflowDefaults":  "Folder-level workflow defaults automatically applied to checks: in config.yaml and opt-in via inherit_defaults: true for .gitslice/workflows/*.yaml. Security permissions (secrets, reveal, network, egress, capabilities) are never inherited from defaults.",
	"CheckDefaults":     "Default check gating and carryover policies inherited by checks in this folder.",
	"CheckShorthand":    "Concise pre-submit CI check entry under config.yaml checks:. Compiles 1:1 into a canonical workflow with on: { changeset: {} } and inherit_defaults: true.",
	"RunsOnSpec":        "Execution placement and trust class selector (hosted, pool, or self_hosted). Placement never silently degrades across trust classes.",
	"PoolTarget":        "Isolated OCI container runner pool target for runs_on: pool or { pool, labels, os, arch }.",
	"SelfHostedTarget":  "Explicitly authorized self-hosted runner targets (labels, @<account>/<group>, or runner IDs) and optional bare-host execution opt-in.",
	"TriggerSet":        "Event triggers that can invoke this workflow. Parameterless triggers also accept list shorthand (for example, on: [push, manual]); schedule and webhook require structured map entries.",
	"ChangesetTrigger":  "Pre-submit changeset trigger matching patchset events with optional path, change-kind, and event filters.",
	"MirroredTrigger":   "Trigger fired when a draft changeset is mirrored to an external Git repository, with explicit mirror gate and speculative batch policies.",
	"PushTrigger":       "Post-submit push trigger matching landed commits with optional path, change-kind, ref, and event filters.",
	"ScheduleTrigger":   "Recurring cron schedule trigger (minimum 15-minute interval) with explicit IANA timezone and missed-fire policy.",
	"ManualTrigger":     "On-demand manual trigger with caller role restrictions, optional human-identity enforcement, and confirmation prompt.",
	"WebhookTrigger":    "Inbound authenticated HTTP webhook trigger with HMAC/bearer signature verification and replay deduplication.",
	"EventTrigger":      "Generic lifecycle or issue event trigger with optional path and event filters.",
	"CompletionTrigger": "Downstream trigger fired strictly on final logical settlement of upstream workflows or checks (propagating trust level and cycle/depth bounds).",
	"EventFilter":       "Structured filter narrowing trigger matches by labels, slices, or actor roles.",
	"CheckDeclaration":  "Explicit check verdict owned by this workflow with single-producer attribution (workflow, steps.<id>, or explicit).",
	"ConcurrencyConfig": "Transactional concurrency group serialization (isolated across trusted, untrusted:<changeset>, and preview:<changeset> namespaces).",
	"RetryConfig":       "Bounded automated retry policy with explicit side-effect and idempotency guards.",
	"InputSpec":         "Typed manual or reusable-template input parameter definition.",
	"OutputSpec":        "Named output declared by a reusable template.",
	"ExecutionBody":     "Exactly one execution mechanism placed directly on a workflow, step, or template.",
	"BashSpec":          "Shell command or relative script execution body for hosted containers, pool containers, or self-hosted runners.",
	"ContainerSpec":     "OCI container image or Dockerfile build specification for pool and containerized self-hosted runs.",
	"BuildSpec":         "Dockerfile container image build specification cached by Dockerfile and declared build inputs.",
	"ServiceSpec":       "Sidecar container service declared in .gitslice/config.yaml and reachable by DNS hostname on a private per-run network.",
	"CacheSpec":         "Keyed workflow cache entry with explicit untrusted-read and reveal confidentiality controls.",
	"WorkerSpec":        "Cloudflare Dynamic Worker ESM module execution body.",
	"HttpSpec":          "Server-executed, SSRF-guarded outbound HTTPS webhook execution body with optional async callback wait.",
	"AgentSpec":         "Bring-your-own-agent (BYOA) coding agent execution body with strict MCP tool allowlists, write path scopes, and sandbox selection.",
	"UsesSpec":          "Invocation of a standalone reusable template pinned by path and optional immutable tag or commit digest.",
	"StepSpec":          "One sequential stage inside a multi-step workflow pipeline (max 20 steps), bounded by parent permission ceilings.",
}

var v2FieldDescriptions = map[string]map[string]string{
	"ConfigFile": {
		"version":  "Schema version; must be 2.",
		"owners":   "Path-level review ownership rules and human-review guardrails (accepts either a list of OwnerRule entries or an OwnersSection object).",
		"merge":    "Per-folder and per-path merge policies and hot-file conflict resolution strategies (accepts either a MergeSection object or a list of MergeRule entries).",
		"cache":    "Declarative warm build-cache directory mounts (accepts either a CacheSection object or a list of CacheMount entries).",
		"hooks":    "Ordered list of local workspace hooks executed on matching lifecycle events.",
		"agent":    "Folder-level coding agent guides, ignore globs, verification commands, skills, MCP hints, and target harnesses.",
		"schemas":  "JSON Schema validation rules for JSON, YAML, and Markdown frontmatter files (accepts either a list of FileSchemaRule entries or a SchemasSection object).",
		"defaults": "Shared folder defaults automatically applied to checks: and opt-in for .gitslice/workflows/*.yaml via inherit_defaults: true.",
		"services": "Map of DNS-safe sidecar host name to sidecar container spec, resolvable by name in checks: and .gitslice/workflows/*.yaml in this folder.",
		"checks":   "Map of local check name to concise pre-submit check shorthand (compiles to a canonical on.changeset workflow).",
	},
	"WorkflowFile": {
		"version":          "Schema version; must be 2.",
		"name":             "Human-friendly display name for this workflow (canonical ID comes from the filename).",
		"description":      "Short description of what this workflow does (max 1000 bytes).",
		"slice":            "Optional same-account slice binding (<account>/<slice>) for workflows operating on a target slice (requires slice grant approval; cannot declare required patchset checks).",
		"enabled":          "Whether this workflow is active. Set to false to disable without removing the file.",
		"inherit_defaults": "When true, inherits non-security defaults (runs_on, container, env, caches, timeout, check.local_ci) from this folder's .gitslice/config.yaml defaults:.",
		"on":               "One or more triggers that invoke this workflow (list shorthand for parameterless triggers, or structured mapping).",
		"paths":            "Shared relative doublestar path globs intersected with trigger-specific paths (never widens).",
		"changes":          "Shared file change kinds (added, modified, deleted, renamed) intersected with trigger-specific changes.",
		"refs":             "Shared ref filters intersected with trigger-specific refs.",
		"filter":           "Shared event filter (labels, slices, actor_roles) intersected with trigger-specific filters.",
		"inputs":           "Map of typed input parameters accepted on manual runs.",
		"checks":           "Map of local check name to CheckDeclaration owned by this workflow (single-check shorthand check: true is also accepted in YAML).",
		"concurrency":      "Transactional concurrency group and queueing policy (also accepts a bare group name string).",
		"retry":            "Bounded automated retry policy (defaults to max_attempts: 2 on infra for idempotent pre-submit checks; 1 for post-submit/manual/schedule/webhook).",
		"timeout_ms":       "Maximum run duration (Go duration string, max 2h; default 15m).",
		"secrets":          "Folder secret names (or { SLOT: SECRET } mapping for template calls) authorized for this workflow.",
		"reveal":           "Subset of declared secrets (or RUN_TOKEN) explicitly permitted as plaintext environment values.",
		"network":          "Outbound HTTPS hostname allowlist enforced by the egress gate (no IPs or reserved local hostnames).",
		"egress":           "Outbound network mode: offline (default when network is empty), http-gate (default when network is non-empty), or direct (privileged raw outbound).",
		"capabilities":     "Explicit privileged platform capabilities requested by this workflow (codeintel_publish or regeneration_writeback).",
		"runs_on":          "Placement selector ('hosted', 'pool', { pool, labels, os, arch }, or { self_hosted: [...], host_exec }).",
		"steps":            "Sequential pipeline stages (max 20 steps); mutually exclusive with single-body bash/worker/http/agent/uses.",
	},
	"TemplateFile": {
		"version":      "Schema version; must be 2.",
		"kind":         "Must be set to template for standalone reusable templates.",
		"name":         "Human-friendly display name for this reusable template.",
		"description":  "Short description of what this template does.",
		"inputs":       "Map of typed input parameters accepted via caller with: bindings.",
		"outputs":      "Map of named output keys produced by this template.",
		"secrets":      "Secret slot names required by this template (must be authorized by the calling workflow's ceiling).",
		"reveal":       "Subset of secret slots requiring plaintext reveal (bounded by caller's reveal ceiling).",
		"network":      "Outbound HTTPS hostnames required by this template (bounded by caller's network/egress ceiling).",
		"egress":       "Outbound network mode requested by this template (bounded by caller's egress ceiling).",
		"capabilities": "Privileged platform capabilities requested by this template (bounded by caller's capabilities ceiling).",
		"timeout_ms":   "Default timeout ceiling for this template (bounded by caller timeout).",
		"retry":        "Default retry policy for this template.",
		"runs_on":      "Execution placement selector for this template.",
	},
	"WorkflowDefaults": {
		"runs_on":     "Default placement selector inherited by checks: and opt-in workflows.",
		"runtime":     "Default hosted container runtime image family when runs_on is hosted.",
		"size":        "Default hosted container resource tier when runs_on is hosted.",
		"container":   "Default OCI container image/build/resources for pool and containerized self-hosted runs.",
		"checkout":    "Default repository checkout scope (none, folder, or account).",
		"include":     "Additional relative paths outside the defining folder to materialize into the workspace.",
		"exclude":     "Relative path globs excluded from workspace materialization.",
		"working_dir": "Default working directory relative to the defining folder.",
		"env":         "Default non-secret environment variables merged by key (child keys set to null delete an inherited key).",
		"caches":      "Default keyed workflow caches (replaced atomically when a child specifies caches).",
		"warm_caches": "Default named warm build-cache mounts referencing config.yaml cache: entries.",
		"timeout_ms":  "Default timeout ceiling (Go duration string).",
		"check":       "Default check gating policies (local_ci, base_sensitive, reuse_on_rebase).",
	},
	"CheckDefaults": {
		"local_ci":        "Default policy for local gs ci user_attestation proofs: review (requires independent reviewer approval), trusted, or off.",
		"base_sensitive":  "When true (default), base commit changes invalidate prior check evidence fingerprints.",
		"reuse_on_rebase": "When true (requires base_sensitive: false and explicit dependency_paths), permits path-disjoint mechanical rebase reuse.",
	},
	"CheckShorthand": {
		"name":               "Optional human-friendly display name for this check.",
		"description":        "Short description of what this check verifies.",
		"enabled":            "Whether this check is active.",
		"required":           "When true (default), blocks changeset submission until this check passes or is not applicable.",
		"local_ci":           "Overrides defaults.check.local_ci for local gs ci attestation acceptance (review, trusted, or off).",
		"base_sensitive":     "Overrides whether base commit changes invalidate check evidence.",
		"reuse_on_rebase":    "Opt-in for path-disjoint mechanical rebase evidence reuse (requires base_sensitive: false and dependency_paths).",
		"paths":              "Relative doublestar path globs determining when this check is applicable to a changeset.",
		"changes":            "Optional file change kinds (added, modified, deleted, renamed) narrowing applicability.",
		"dependency_paths":   "Explicit closed dependency manifest required when reuse_on_rebase: true.",
		"invalidation_paths": "Additional paths whose file hashes invalidate cached check evidence.",
		"filter":             "Optional event filter narrowing applicability.",
		"runs_on":            "Placement selector overriding defaults.runs_on (defaults to pool).",
		"container":          "OCI container image, Dockerfile build, setup, and resource limits overriding defaults.container.",
		"services":           "Named sidecar services from config.yaml services: to start alongside this check.",
		"run":                "Inline shell command to execute (mutually exclusive with script).",
		"script":             "Relative path to an executable script file inside the folder (mutually exclusive with run).",
		"working_dir":        "Working directory relative to the defining folder.",
		"include":            "Additional paths to materialize into the workspace.",
		"exclude":            "Path globs excluded from workspace materialization.",
		"env":                "Environment variables merged over defaults.env (set a key to null to unset an inherited variable).",
		"caches":             "Keyed workflow caches replacing defaults.caches (pass [] to clear).",
		"warm_caches":        "Named warm build-cache mounts replacing defaults.warm_caches (pass [] to clear).",
		"timeout_ms":         "Check execution timeout (Go duration string).",
		"retry":              "Automated retry configuration overriding default pre-submit retry policy.",
		"secrets":            "Folder secrets authorized for this check.",
		"reveal":             "Subset of declared secrets permitted as plaintext environment values.",
		"network":            "Outbound HTTPS hostname allowlist.",
		"egress":             "Outbound network mode (offline, http-gate, or direct).",
	},
	"RunsOnSpec": {
		"trust_class": "Strict placement trust class: hosted (managed isolated runtime), pool (slice/account container pool), or self_hosted (targeted self-hosted runners). Never silently degrades across trust classes.",
		"pool":        "Container pool and label/OS/arch selectors when trust_class is pool.",
		"self_hosted": "Target selectors and host_exec opt-in when trust_class is self_hosted.",
	},
	"PoolTarget": {
		"pool":   "Optional named runner pool within the account/slice.",
		"labels": "Required runner scheduling labels (lowercase ASCII identifiers).",
		"os":     "Optional target operating system selector (for example, linux).",
		"arch":   "Optional target CPU architecture selector (for example, amd64 or arm64).",
	},
	"SelfHostedTarget": {
		"targets":   "One or more self-hosted runner selectors: label, @<account>/<group>, or explicit runner ID.",
		"host_exec": "When true, permits bare-host execution outside an OCI container (privileged; forbidden on untrusted contributor CI).",
	},
	"TriggerSet": {
		"changeset":           "Complete pre-submit trigger covering both changeset.created and changeset.updated (required for native required: true checks).",
		"changeset_created":   "Partial pre-submit trigger fired only when a changeset is created (cannot declare required: true checks alone).",
		"changeset_updated":   "Partial pre-submit trigger fired only when a changeset receives a new patchset (cannot declare required: true checks alone).",
		"changeset_mirrored":  "Trigger fired when a draft changeset is mirrored to an external Git repository.",
		"changeset_approved":  "Observational trigger fired when a changeset receives an approval.",
		"changeset_submitted": "Post-submit trigger fired when a changeset lands.",
		"changeset_abandoned": "Observational trigger fired when a changeset is abandoned.",
		"push":                "Post-submit trigger fired when commits land on a target ref.",
		"tag_created":         "Post-submit trigger fired when a release or Git tag is created.",
		"schedule":            "Recurring cron schedule trigger (structured map required).",
		"manual":              "On-demand trigger invoked via Web UI, CLI, or MCP.",
		"webhook":             "Inbound authenticated webhook trigger (structured map required).",
		"issue_opened":        "Observational trigger fired when an issue is opened.",
		"issue_updated":       "Observational trigger fired when an issue is edited.",
		"issue_labeled":       "Observational trigger fired when a label is applied to an issue.",
		"issue_closed":        "Observational trigger fired when an issue is closed.",
		"issue_commented":     "Observational trigger fired when a comment is posted on an issue.",
		"check_completed":     "Observational trigger fired on final logical settlement of matching checks.",
		"workflow_completed":  "Observational trigger fired on final logical settlement of matching workflows.",
	},
	"ChangesetTrigger": {
		"paths":   "Relative doublestar path globs matched against changed files (including both old and new paths on renames).",
		"changes": "File change kinds to match (added, modified, deleted, renamed).",
		"filter":  "Additional label, slice, or actor-role filter.",
	},
	"MirroredTrigger": {
		"paths":           "Relative doublestar path globs narrowing mirrored changeset matching.",
		"filter":          "Additional label, slice, or actor-role filter.",
		"mirror_required": "When true (default), allows declaring required: true checks on changeset.mirrored and flags a config_error if the slice has no draft mirror configured.",
		"batch_mode":      "How mirrored external checks behave for speculative land batches: require_per_patchset (default) or skip.",
	},
	"PushTrigger": {
		"paths":   "Relative doublestar path globs matched against pushed commits.",
		"changes": "File change kinds to match (added, modified, deleted, renamed).",
		"refs":    "Target ref patterns to match (for example, refs/global/main).",
		"filter":  "Additional label, slice, or actor-role filter.",
	},
	"ScheduleTrigger": {
		"cron":          "5-field cron expression (minute hour dom month dow) with a minimum 15-minute interval.",
		"timezone":      "IANA timezone name for schedule evaluation (default UTC).",
		"missed_policy": "How missed ticks are handled after downtime: skip (default) or once.",
	},
	"ManualTrigger": {
		"roles":         "Slice/account roles permitted to trigger this workflow manually (admin and/or writer).",
		"require_human": "When true, requires a verified human principal (agents cannot trigger directly).",
		"confirm":       "Confirmation prompt displayed before executing (also triggers two-step confirm_token verification in MCP; max 240 bytes).",
	},
	"WebhookTrigger": {
		"secret":              "Name of the folder secret used to verify incoming webhook signatures or bearer tokens.",
		"signature_header":    "HTTP request header carrying the signature (defaults per signature_scheme).",
		"signature_scheme":    "Signature verification algorithm: hmac-sha256 (default), github-sha256, stripe-v1, or bearer.",
		"delivery_id_header":  "HTTP header carrying the unique delivery ID for replay deduplication.",
		"require_delivery_id": "When true (default), rejects deliveries missing a delivery ID with HTTP 400; when false, falls back to raw body SHA-256 deduplication.",
		"dedupe_ttl_sec":      "Deduplication retention window in seconds (60 to 604800; default 86400).",
	},
	"EventTrigger": {
		"paths":  "Optional relative doublestar path globs narrowing event matching.",
		"filter": "Optional label, slice, or actor-role filter.",
	},
	"CompletionTrigger": {
		"workflows":   "Canonical workflow IDs whose final settlement triggers this workflow.",
		"checks":      "Canonical check keys whose final settlement triggers this workflow.",
		"conclusions": "Optional list of terminal conclusions to match (success, failure, error, canceled, timed_out).",
		"filter":      "Optional event filter narrowing completion matches.",
	},
	"EventFilter": {
		"labels":      "Match events carrying at least one of these labels.",
		"slices":      "Match events scoped to one of these slice handles (<account>/<slice>).",
		"actor_roles": "Match events triggered by actors holding one of these roles (admin, writer, contributor, reader).",
	},
	"CheckDeclaration": {
		"display_name":       "Optional human-readable display name for this check verdict.",
		"required":           "When true (default), this check blocks changeset submission until satisfied (requires complete pre-submit trigger coverage).",
		"from":               "Single authorized producer for this check: workflow (default), steps.<id>, or explicit (via gs-run / gs.checks.report).",
		"local_ci":           "Policy for local gs ci user_attestation proofs: review (default), trusted, or off.",
		"base_sensitive":     "When true (default), base commit changes invalidate cached evidence.",
		"reuse_on_rebase":    "When true (requires base_sensitive: false and dependency_paths), permits path-disjoint mechanical rebase reuse.",
		"dependency_paths":   "Explicit closed dependency manifest required when reuse_on_rebase: true.",
		"invalidation_paths": "Additional paths whose file hashes invalidate cached check evidence.",
	},
	"ConcurrencyConfig": {
		"group":  "Concurrency lock group name (isolated per namespace: trusted, untrusted:<cs>, preview:<cs>).",
		"scope":  "Lock key scope: workflow (default), folder, or account.",
		"policy": "Contention policy: serial (default), cancel-superseded, collapse-queued, or parallel.",
	},
	"RetryConfig": {
		"max_attempts":       "Maximum total attempts (1 to 5). Defaults to 2 for idempotent pre-submit checks, 1 otherwise.",
		"on":                 "Failure classes eligible for automated retry: infra, timeout, network.",
		"idempotency":        "Idempotency contract: none (default), key ($GITSLICE_IDEMPOTENCY_KEY / X-Gitslice-Idempotency-Key), or reconcile.",
		"allow_side_effects": "Must be set to true (together with idempotency: key|reconcile) to enable max_attempts > 1 on side-effecting executors (http, worker, host_exec, or egress: direct).",
	},
	"InputSpec": {
		"type":          "Input value type: string (default), choice, boolean, or number.",
		"description":   "Human-readable description shown in UI/CLI/MCP prompts (max 500 bytes).",
		"required":      "When true, callers must supply a value (unless default is provided).",
		"default_value": "Default value used when the caller omits this input.",
		"options":       "Allowed string values (required when type is choice).",
		"pattern":       "Optional RE2 regular expression validating string input values.",
	},
	"OutputSpec": {
		"description": "Human-readable description of the named output emitted by the template.",
	},
	"ExecutionBody": {
		"bash":   "Shell command or script execution body.",
		"worker": "Cloudflare Dynamic Worker ESM script execution body.",
		"http":   "Server-executed outbound HTTPS webhook execution body.",
		"agent":  "BYOA coding agent execution body (requires runs_on.self_hosted).",
		"uses":   "Reusable template invocation (uses: //<account>[/<dir>]/<name>[@pin] with optional with: inputs).",
	},
	"BashSpec": {
		"run":                "Inline shell script to execute (mutually exclusive with script; max 64 KiB).",
		"script":             "Relative path to an executable script file (mutually exclusive with run).",
		"runtime":            "Hosted runtime image family (valid only when runs_on is hosted): base, node, python, go, or cloud.",
		"size":               "Hosted container resource tier (valid only when runs_on is hosted): lite, basic, standard-1, or standard-2.",
		"container":          "OCI container image, Dockerfile build, setup commands, sidecar services, and resource limits (for pool and containerized self_hosted runs).",
		"checkout":           "Repository materialization scope: none (default for workflows; folder for config.yaml checks:), folder, or account.",
		"include":            "Additional relative paths outside the defining folder to materialize.",
		"exclude":            "Relative path globs excluded from materialization.",
		"working_dir":        "Working directory relative to the defining folder (default '.').",
		"env":                "Non-secret environment variables merged over inherited defaults (set key to null to delete).",
		"caches":             "Keyed workflow cache entries (max 4 per job).",
		"warm_caches":        "Named warm build-cache mounts referencing config.yaml cache: entries.",
		"dependency_paths":   "Explicit dependency paths contributing to evidence fingerprinting.",
		"invalidation_paths": "Additional paths whose file hashes invalidate cached check evidence.",
	},
	"ContainerSpec": {
		"image":                "OCI container image reference (mutually exclusive with build).",
		"build":                "Dockerfile build specification cached by inputs (mutually exclusive with image).",
		"setup":                "Single-line setup commands layered onto the base image before running.",
		"services":             "Named sidecar services declared under services: in this folder's .gitslice/config.yaml.",
		"memory":               "Container memory limit (for example, 512m, 2g, 4Gi; between 64m and 32g).",
		"cpus":                 "Container CPU quota (positive number between 0.1 and 32, for example 2 or 1.5).",
		"registry_auth_secret": "Optional folder secret name holding private OCI registry credentials.",
	},
	"BuildSpec": {
		"context":    "Build context directory relative to the defining folder (or '/' absolute repo path; default '.').",
		"dockerfile": "Relative path to the Dockerfile inside the build context.",
		"inputs":     "Relative files or directories read by the Dockerfile, hashed to key the built image cache.",
		"timeout_ms": "Image build timeout (Go duration string; default 30m).",
	},
	"ServiceSpec": {
		"image":            "OCI image reference for the sidecar container (pin with @sha256:... for deterministic digests).",
		"env":              "Non-secret environment variables passed to the sidecar container (secret interpolation is forbidden).",
		"ready":            "Shell command polled inside the sidecar container until exit 0 before starting the primary job.",
		"ready_timeout_ms": "Maximum wait duration for the readiness check (Go duration string).",
		"memory":           "Optional memory limit for the sidecar container (for example, 1g or 2g).",
	},
	"CacheSpec": {
		"key":                       "Primary cache key expression (1..128 characters; supports ${{ hashFiles(...) }}).",
		"restore_keys":              "Ordered prefix fallback keys used when the exact primary key misses.",
		"paths":                     "One to eight container or workspace paths cached under this key (sensitive system paths are forbidden).",
		"share_with_untrusted_read": "When true, allows untrusted contributor/fork CI runs to read (never overwrite) this cache (forbidden when reveal: secrets are active).",
		"allow_with_reveal":         "Explicit opt-in required to write caches on runs that use plaintext reveal: secrets (always stored confidential).",
	},
	"WorkerSpec": {
		"entry": "Relative path to the ES module entry file executed in a Cloudflare Dynamic Worker.",
	},
	"HttpSpec": {
		"url":               "Outbound HTTPS target URL (must start with https://; private/link-local IPs blocked by SSRF guard).",
		"headers":           "Optional HTTP request headers sent with the outbound request.",
		"sign":              "Name of a declared secret used to HMAC-sign the outbound payload.",
		"wait_for_callback": "When true, pauses the run in waiting (external_callback) until the remote endpoint posts back to the single-use callback URL.",
	},
	"AgentSpec": {
		"harness":                 "Coding agent harness: auto (default), claude, codex, opencode, agy, or custom.",
		"model":                   "Optional model identifier override passed to the agent harness.",
		"role":                    "Least-privilege slice role granted to the ephemeral agent key: reader, contributor, or writer (default; admin is forbidden).",
		"write_paths":             "Optional path globs constraining which paths the agent may modify.",
		"allowed_tools":           "Explicit MCP tool allowlist for the agent session (defaults to read/search/codeintel/changeset tools).",
		"max_changesets":          "Maximum changesets the agent may create per run (1..20; default 3).",
		"max_turns":               "Maximum agent loop turns per run (1..200; default 40).",
		"prompt":                  "Inline prompt instructions for the agent (mutually exclusive with prompt_file; max 64 KiB).",
		"prompt_file":             "Relative path to a prompt Markdown/text file (mutually exclusive with prompt).",
		"allow_untrusted_trigger": "Explicit opt-in permitting untrusted events to invoke this agent workflow (default false).",
		"sandbox":                 "Agent execution sandbox mode: container (default) or host.",
		"image":                   "Optional container image override when sandbox is container.",
		"warm_cache":              "Optional override controlling warm build-cache hydration for the agent workspace.",
		"env":                     "Non-secret environment variables passed to the agent harness.",
	},
	"UsesSpec": {
		"ref":  "Reusable template reference: //<account>[/<dir>...]/<name>[@<tag>|@sha256:<commit>]. Cross-account references must be pinned.",
		"with": "Map of string input values passed to the template's declared inputs.",
	},
	"StepSpec": {
		"id":                "Unique lowercase step identifier within this workflow (^[a-z][a-z0-9_-]{0,63}$).",
		"name":              "Optional human-readable display name for this step.",
		"condition":         "Step execution condition: success (default), failure, or always.",
		"continue_on_error": "When true, a failing step does not abort subsequent steps.",
		"timeout_ms":        "Optional step timeout bounded by the enclosing workflow timeout.",
		"retry":             "Optional step-level retry policy.",
		"runs_on":           "Optional step placement selector overriding workflow-level runs_on.",
		"secrets":           "Optional narrowed subset of workflow secrets available to this step.",
		"reveal":            "Optional narrowed subset of workflow reveal secrets available to this step.",
		"network":           "Optional narrowed subset of workflow network hosts available to this step.",
		"egress":            "Optional narrowed egress mode bounded by the enclosing workflow egress ceiling.",
		"capabilities":      "Optional narrowed subset of workflow capabilities available to this step.",
	},
}

var v2CommonFieldDescriptions = map[string]string{
	"version":     "Schema version.",
	"name":        "Display name.",
	"description": "Short description.",
}

// Package workflowspec implements the Gitslice v2 Workflows & Checks compiler,
// validator, inheritance/ceiling merger, transitive template resolver, and
// deterministic revision/authority/evidence digest computation.
package workflowspec

import (
	"errors"
	"time"
)

// ErrNotFound indicates a requested file or directory was not found in a tree.
var ErrNotFound = errors.New("not found")

// Core limits and defaults matching docs/design/34_workflows_and_checks.md.
const (
	SchemaVersionV2 = 2

	MaxSteps            = 20
	MaxTemplateDepth    = 4
	MaxCausalDepth      = 3
	MaxCausalFanout     = 32
	MaxScriptBytes      = 64 << 10
	MaxPromptBytes      = 64 << 10
	MaxConfirmBytes     = 240
	MaxDescriptionBytes = 1000
	MaxInputDescBytes   = 500
	MaxInputValueBytes  = 16 << 10
	MaxRunsOnTargets    = 16
	MaxCachesPerJob     = 4
	MaxCachePaths       = 8
	MaxCacheKeyLen      = 128
	MaxWorkflowTimeout  = 2 * time.Hour
	DefaultTimeout      = 15 * time.Minute
	MinScheduleInterval = 15 * time.Minute
	DefaultDedupeTTLSec = 86400
	MaxDedupeTTLSec     = 7 * 86400
)

// TrustClass classifies execution placement security boundaries.
// Placement never silently degrades across trust classes.
type TrustClass string

const (
	TrustClassHosted     TrustClass = "hosted"
	TrustClassPool       TrustClass = "pool"
	TrustClassSelfHosted TrustClass = "self_hosted"
)

// EgressMode defines outbound network permissions for an execution unit.
type EgressMode string

const (
	EgressOffline  EgressMode = "offline"
	EgressHTTPGate EgressMode = "http-gate"
	EgressDirect   EgressMode = "direct"
)

// TriggerClass partitions triggers into capability/gating categories.
type TriggerClass string

const (
	TriggerClassPreSubmitComplete TriggerClass = "pre_submit_complete"
	TriggerClassPreSubmitPartial  TriggerClass = "pre_submit_partial"
	TriggerClassPostSubmit        TriggerClass = "post_submit"
	TriggerClassObservational     TriggerClass = "observational"
	TriggerClassManual            TriggerClass = "manual"
	TriggerClassExternal          TriggerClass = "external"
)

// CheckProducerMode specifies the single authorized producer for a declared check.
type CheckProducerMode string

const (
	ProducerWorkflow CheckProducerMode = "workflow"
	ProducerStep     CheckProducerMode = "step"
	ProducerExplicit CheckProducerMode = "explicit"
)

// LocalCIPolicy governs whether local gs ci user_attestation proofs can satisfy a check.
type LocalCIPolicy string

const (
	LocalCIReview  LocalCIPolicy = "review"
	LocalCITrusted LocalCIPolicy = "trusted"
	LocalCIOff     LocalCIPolicy = "off"
)

// ExecutorKind identifies the concrete execution body of a workflow, step, or template.
type ExecutorKind string

const (
	ExecutorBash   ExecutorKind = "bash"
	ExecutorWorker ExecutorKind = "worker"
	ExecutorHTTP   ExecutorKind = "http"
	ExecutorAgent  ExecutorKind = "agent"
	ExecutorUses   ExecutorKind = "uses"
	ExecutorSteps  ExecutorKind = "steps"
)

// RunsOn selects execution placement and trust class.
type RunsOn struct {
	TrustClass TrustClass `json:"trust_class"`
	// Pool placement fields (TrustClassPool).
	Pool   string   `json:"pool,omitempty"`
	Labels []string `json:"labels,omitempty"`
	OS     string   `json:"os,omitempty"`
	Arch   string   `json:"arch,omitempty"`
	// Self-hosted placement fields (TrustClassSelfHosted).
	Targets  []string `json:"targets,omitempty"`
	HostExec bool     `json:"host_exec,omitempty"`
}

// EventFilter narrows event matching.
type EventFilter struct {
	Labels      []string `json:"labels,omitempty"`
	Slices      []string `json:"slices,omitempty"`
	ActorRoles  []string `json:"actor_roles,omitempty"`
	Verdicts    []string `json:"verdicts,omitempty"`
	Severities  []string `json:"severities,omitempty"`
	Mentioned   []string `json:"mentioned,omitempty"`
	ExcludeSelf *bool    `json:"exclude_self,omitempty"`
}

// TriggerSpec represents one normalized trigger attached to a workflow.
type TriggerSpec struct {
	Event             string       `json:"event"`
	Class             TriggerClass `json:"class"`
	Paths             []string     `json:"paths,omitempty"`
	Changes           []string     `json:"changes,omitempty"`
	Refs              []string     `json:"refs,omitempty"`
	Filter            *EventFilter `json:"filter,omitempty"`
	MirrorRequired    bool         `json:"mirror_required,omitempty"`
	BatchMode         string       `json:"batch_mode,omitempty"`
	Cron              string       `json:"cron,omitempty"`
	Timezone          string       `json:"timezone,omitempty"`
	MissedPolicy      string       `json:"missed_policy,omitempty"`
	ManualRoles       []string     `json:"manual_roles,omitempty"`
	RequireHuman      bool         `json:"require_human,omitempty"`
	Confirm           string       `json:"confirm,omitempty"`
	WebhookSecret     string       `json:"webhook_secret,omitempty"`
	SignatureHeader   string       `json:"signature_header,omitempty"`
	SignatureScheme   string       `json:"signature_scheme,omitempty"`
	DeliveryIDHeader  string       `json:"delivery_id_header,omitempty"`
	RequireDeliveryID bool         `json:"require_delivery_id,omitempty"`
	DedupeTTLSec      int          `json:"dedupe_ttl_sec,omitempty"`
	CompletionWFs     []string     `json:"completion_workflows,omitempty"`
	CompletionChecks  []string     `json:"completion_checks,omitempty"`
	Conclusions       []string     `json:"conclusions,omitempty"`
}

// CompiledCheck represents one declared check verdict owned by a workflow.
type CompiledCheck struct {
	Key               string            `json:"key"`
	LocalName         string            `json:"local_name"`
	DisplayName       string            `json:"display_name,omitempty"`
	Required          bool              `json:"required"`
	ProducerMode      CheckProducerMode `json:"producer_mode"`
	ProducerStepID    string            `json:"producer_step_id,omitempty"`
	LocalCI           LocalCIPolicy     `json:"local_ci"`
	BaseSensitive     bool              `json:"base_sensitive"`
	ReuseOnRebase     bool              `json:"reuse_on_rebase"`
	DependencyPaths   []string          `json:"dependency_paths,omitempty"`
	InvalidationPaths []string          `json:"invalidation_paths,omitempty"`
}

// ConcurrencySpec configures transactional concurrency serialization.
type ConcurrencySpec struct {
	Group  string `json:"group"`
	Scope  string `json:"scope"`
	Policy string `json:"policy"`
}

// RetrySpec configures bounded automated retries with explicit side-effect guards.
type RetrySpec struct {
	MaxAttempts      int      `json:"max_attempts"`
	On               []string `json:"on,omitempty"`
	Idempotency      string   `json:"idempotency"`
	AllowSideEffects bool     `json:"allow_side_effects,omitempty"`
}

// InputSpec describes one typed manual or template input.
type InputSpec struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	HasDefault  bool     `json:"has_default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
}

// OutputSpec declares a named output emitted by a template.
type OutputSpec struct {
	Description string `json:"description,omitempty"`
}

// BuildSpec defines a Dockerfile-built container image cached by input hashes.
type BuildSpec struct {
	Context    string   `json:"context"`
	Dockerfile string   `json:"dockerfile"`
	Inputs     []string `json:"inputs,omitempty"`
	TimeoutMS  int64    `json:"timeout_ms"`
}

// ServiceSpec defines a validated sidecar container in .gitslice/config.yaml.
type ServiceSpec struct {
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	ImageDigest    string            `json:"image_digest,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Ready          string            `json:"ready,omitempty"`
	ReadyTimeoutMS int64             `json:"ready_timeout_ms,omitempty"`
	Memory         string            `json:"memory,omitempty"`
}

// ContainerSpec configures OCI container execution for pool / containerized self-hosted runs.
type ContainerSpec struct {
	Image              string                 `json:"image,omitempty"`
	Build              *BuildSpec             `json:"build,omitempty"`
	Setup              []string               `json:"setup,omitempty"`
	Services           []string               `json:"services,omitempty"`
	ResolvedServices   map[string]ServiceSpec `json:"resolved_services,omitempty"`
	Memory             string                 `json:"memory,omitempty"`
	CPUs               string                 `json:"cpus,omitempty"`
	RegistryAuthSecret string                 `json:"registry_auth_secret,omitempty"`
}

// CacheSpec declares one keyed workflow cache entry.
type CacheSpec struct {
	Key                    string   `json:"key"`
	RestoreKeys            []string `json:"restore_keys,omitempty"`
	Paths                  []string `json:"paths"`
	ShareWithUntrustedRead bool     `json:"share_with_untrusted_read,omitempty"`
	AllowWithReveal        bool     `json:"allow_with_reveal,omitempty"`
}

// BashSpec defines a shell execution body.
type BashSpec struct {
	Run               string            `json:"run,omitempty"`
	Script            string            `json:"script,omitempty"`
	Runtime           string            `json:"runtime,omitempty"`
	Size              string            `json:"size,omitempty"`
	Container         *ContainerSpec    `json:"container,omitempty"`
	Checkout          string            `json:"checkout"`
	Include           []string          `json:"include,omitempty"`
	Exclude           []string          `json:"exclude,omitempty"`
	WorkingDir        string            `json:"working_dir"`
	Env               map[string]string `json:"env,omitempty"`
	Caches            []CacheSpec       `json:"caches,omitempty"`
	WarmCaches        []string          `json:"warm_caches,omitempty"`
	DependencyPaths   []string          `json:"dependency_paths,omitempty"`
	InvalidationPaths []string          `json:"invalidation_paths,omitempty"`
}

// WorkerSpec defines a Cloudflare Dynamic Worker ESM execution body.
type WorkerSpec struct {
	Entry string `json:"entry"`
}

// HTTPSpec defines an outbound SSRF-guarded HTTP webhook execution body.
type HTTPSpec struct {
	URL             string            `json:"url"`
	Headers         map[string]string `json:"headers,omitempty"`
	Sign            string            `json:"sign,omitempty"`
	WaitForCallback bool              `json:"wait_for_callback,omitempty"`
}

// AgentSpec defines a BYOA coding agent execution body.
type AgentSpec struct {
	Harness               string            `json:"harness"`
	Model                 string            `json:"model,omitempty"`
	Role                  string            `json:"role"`
	WritePaths            []string          `json:"write_paths,omitempty"`
	AllowedTools          []string          `json:"allowed_tools,omitempty"`
	MaxChangesets         int               `json:"max_changesets"`
	MaxTurns              int               `json:"max_turns"`
	Prompt                string            `json:"prompt,omitempty"`
	PromptFile            string            `json:"prompt_file,omitempty"`
	AllowUntrustedTrigger bool              `json:"allow_untrusted_trigger,omitempty"`
	Sandbox               string            `json:"sandbox"`
	Image                 string            `json:"image,omitempty"`
	WarmCache             *bool             `json:"warm_cache,omitempty"`
	Env                   map[string]string `json:"env,omitempty"`
}

// UsesSpec invokes a standalone reusable template.
type UsesSpec struct {
	Ref        UsesRef           `json:"ref"`
	With       map[string]string `json:"with,omitempty"`
	SourceRoot string            `json:"source_root,omitempty"`
}

// UsesRef is a parsed //<account>[/<dir>...]/<name>[@<tag>|@sha256:<commit>] template reference.
type UsesRef struct {
	Raw     string `json:"raw"`
	Account string `json:"account"`
	Folder  string `json:"folder"`
	Name    string `json:"name"`
	ID      string `json:"id"`
	Pin     string `json:"pin,omitempty"`
	PinKind string `json:"pin_kind,omitempty"`
}

// TemplatePin captures an immutable resolved template and its sibling scripts in a revision.
type TemplatePin struct {
	Ref          string   `json:"ref"`
	Account      string   `json:"account"`
	Folder       string   `json:"folder"`
	File         string   `json:"file"`
	CommitID     string   `json:"commit_id"`
	TreeID       string   `json:"tree_id"`
	ContentHash  string   `json:"content_hash"`
	ScriptHashes []string `json:"script_hashes,omitempty"`
}

// CompiledStep is one normalized step inside a multi-step workflow.
type CompiledStep struct {
	ID              string       `json:"id"`
	Name            string       `json:"name,omitempty"`
	Condition       string       `json:"if"`
	ContinueOnError bool         `json:"continue_on_error,omitempty"`
	TimeoutMS       int64        `json:"timeout_ms"`
	Retry           RetrySpec    `json:"retry"`
	RunsOn          *RunsOn      `json:"runs_on,omitempty"`
	Secrets         []string     `json:"secrets,omitempty"`
	Reveal          []string     `json:"reveal,omitempty"`
	Network         []string     `json:"network,omitempty"`
	Egress          EgressMode   `json:"egress"`
	Capabilities    []string     `json:"capabilities,omitempty"`
	ExecutorKind    ExecutorKind `json:"executor_kind"`
	Bash            *BashSpec    `json:"bash,omitempty"`
	Worker          *WorkerSpec  `json:"worker,omitempty"`
	HTTP            *HTTPSpec    `json:"http,omitempty"`
	Agent           *AgentSpec   `json:"agent,omitempty"`
	Uses            *UsesSpec    `json:"uses,omitempty"`
}

// WorkflowDefaults holds validated folder-level defaults from .gitslice/config.yaml.
type WorkflowDefaults struct {
	RunsOn           *RunsOn                `json:"runs_on,omitempty"`
	Runtime          string                 `json:"runtime,omitempty"`
	Size             string                 `json:"size,omitempty"`
	Container        *ContainerSpec         `json:"container,omitempty"`
	Checkout         string                 `json:"checkout,omitempty"`
	Include          []string               `json:"include,omitempty"`
	Exclude          []string               `json:"exclude,omitempty"`
	WorkingDir       string                 `json:"working_dir,omitempty"`
	Env              map[string]string      `json:"env,omitempty"`
	Caches           []CacheSpec            `json:"caches,omitempty"`
	WarmCaches       []string               `json:"warm_caches,omitempty"`
	TimeoutMS        int64                  `json:"timeout_ms,omitempty"`
	LocalCI          LocalCIPolicy          `json:"local_ci,omitempty"`
	BaseSensitive    *bool                  `json:"base_sensitive,omitempty"`
	ReuseOnRebase    *bool                  `json:"reuse_on_rebase,omitempty"`
	HasExplicitCheck bool                   `json:"-"`
	RawEnvDeletes    map[string]bool        `json:"-"`
	ServicesCatalog  map[string]ServiceSpec `json:"-"`
}

// CompiledWorkflow is the fully resolved, validated IR for one workflow (whether
// authored in .gitslice/workflows/<name>.yaml or desugared from config.yaml checks:).
type CompiledWorkflow struct {
	Account              string                   `json:"account"`
	Folder               string                   `json:"folder"`
	ID                   string                   `json:"id"`
	LocalName            string                   `json:"local_name"`
	SourceOrigin         string                   `json:"source_origin"` // "checks_sugar" | "workflow_file"
	ConfigFile           string                   `json:"config_file"`
	Name                 string                   `json:"name,omitempty"`
	Description          string                   `json:"description,omitempty"`
	Slice                string                   `json:"slice,omitempty"`
	Enabled              bool                     `json:"enabled"`
	InheritDefaults      bool                     `json:"inherit_defaults,omitempty"`
	Triggers             []TriggerSpec            `json:"triggers"`
	Inputs               map[string]InputSpec     `json:"inputs,omitempty"`
	Checks               map[string]CompiledCheck `json:"checks,omitempty"`
	Concurrency          *ConcurrencySpec         `json:"concurrency,omitempty"`
	Retry                RetrySpec                `json:"retry"`
	TimeoutMS            int64                    `json:"timeout_ms"`
	Secrets              []string                 `json:"secrets,omitempty"`
	SecretBindings       map[string]string        `json:"secret_bindings,omitempty"`
	Reveal               []string                 `json:"reveal,omitempty"`
	Network              []string                 `json:"network,omitempty"`
	Egress               EgressMode               `json:"egress"`
	Capabilities         []string                 `json:"capabilities,omitempty"`
	RunsOn               *RunsOn                  `json:"runs_on,omitempty"`
	ExecutorKind         ExecutorKind             `json:"executor_kind"`
	Bash                 *BashSpec                `json:"bash,omitempty"`
	Worker               *WorkerSpec              `json:"worker,omitempty"`
	HTTP                 *HTTPSpec                `json:"http,omitempty"`
	Agent                *AgentSpec               `json:"agent,omitempty"`
	Uses                 *UsesSpec                `json:"uses,omitempty"`
	Steps                []CompiledStep           `json:"steps,omitempty"`
	TemplatePins         []TemplatePin            `json:"template_pins,omitempty"`
	TemplateSourceFolder string                   `json:"template_source_folder,omitempty"`
	TemplateTreeID       string                   `json:"template_tree_id,omitempty"`
	RevisionDigest       string                   `json:"revision_digest,omitempty"`
}

// CompiledTemplate is the parsed & validated IR for a standalone kind: template file.
type CompiledTemplate struct {
	Version      int                   `json:"version"`
	Kind         string                `json:"kind"`
	Name         string                `json:"name,omitempty"`
	Description  string                `json:"description,omitempty"`
	Inputs       map[string]InputSpec  `json:"inputs,omitempty"`
	Outputs      map[string]OutputSpec `json:"outputs,omitempty"`
	Secrets      []string              `json:"secrets,omitempty"`
	Reveal       []string              `json:"reveal,omitempty"`
	Network      []string              `json:"network,omitempty"`
	Egress       EgressMode            `json:"egress"`
	Capabilities []string              `json:"capabilities,omitempty"`
	TimeoutMS    int64                 `json:"timeout_ms"`
	Retry        RetrySpec             `json:"retry"`
	RunsOn       *RunsOn               `json:"runs_on,omitempty"`
	ExecutorKind ExecutorKind          `json:"executor_kind"`
	Bash         *BashSpec             `json:"bash,omitempty"`
	Worker       *WorkerSpec           `json:"worker,omitempty"`
	HTTP         *HTTPSpec             `json:"http,omitempty"`
	Agent        *AgentSpec            `json:"agent,omitempty"`
	Uses         *UsesSpec             `json:"uses,omitempty"`
}

// FolderProblem describes a deterministic parse, validation, or duplicate-ID problem.
type FolderProblem struct {
	Folder  string `json:"folder"`
	File    string `json:"file"`
	Name    string `json:"name,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// CompiledFolder holds the merged, deterministic compilation output for one folder.
type CompiledFolder struct {
	Account   string                      `json:"account"`
	Folder    string                      `json:"folder"`
	Defaults  *WorkflowDefaults           `json:"defaults,omitempty"`
	Services  map[string]ServiceSpec      `json:"services,omitempty"`
	Workflows map[string]CompiledWorkflow `json:"workflows"`
	Problems  []FolderProblem             `json:"problems,omitempty"`
	Found     bool                        `json:"found"`
}

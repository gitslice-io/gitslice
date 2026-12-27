// Package automations reads .gitslice/automations.yaml files and decides which
// automations an event sets off (design/34_automations.md).
package automations

import (
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/server/storage"
)

// Events a trigger can listen for: the recorded events (internal/events) and
// manual runs.
const (
	EventPush               = automationspec.EventPush
	EventTagCreated         = automationspec.EventTagCreated
	EventChangesetCreated   = automationspec.EventChangesetCreated
	EventChangesetUpdated   = automationspec.EventChangesetUpdated
	EventChangesetApproved  = automationspec.EventChangesetApproved
	EventChangesetSubmitted = automationspec.EventChangesetSubmitted
	EventChangesetAbandoned = automationspec.EventChangesetAbandoned
	EventChangesetMirrored  = automationspec.EventChangesetMirrored
	EventCheckRunCompleted  = automationspec.EventCheckRunCompleted
	EventIssueCreated       = automationspec.EventIssueCreated
	EventIssueUpdated       = automationspec.EventIssueUpdated
	EventIssueCommented     = automationspec.EventIssueCommented
	EventIssueLabeled       = automationspec.EventIssueLabeled
	EventIssueAssigned      = automationspec.EventIssueAssigned
	EventIssueClosed        = automationspec.EventIssueClosed
	EventIssueReopened      = automationspec.EventIssueReopened
	EventSchedule           = automationspec.EventSchedule
	EventInboundWebhook     = automationspec.EventInboundWebhook
	EventManual             = automationspec.EventManual
)

// Ensure automationspec event names stay identical to storage event names.
func init() {
	if EventPush != storage.EventPush ||
		EventTagCreated != storage.EventTagCreated ||
		EventChangesetCreated != storage.EventChangesetCreated ||
		EventChangesetUpdated != storage.EventChangesetUpdated ||
		EventChangesetApproved != storage.EventChangesetApproved ||
		EventChangesetSubmitted != storage.EventChangesetSubmitted ||
		EventChangesetAbandoned != storage.EventChangesetAbandoned ||
		EventChangesetMirrored != storage.EventChangesetMirrored ||
		EventCheckRunCompleted != storage.EventCheckRunCompleted ||
		EventIssueCreated != storage.EventIssueCreated ||
		EventIssueUpdated != storage.EventIssueUpdated ||
		EventIssueCommented != storage.EventIssueCommented ||
		EventIssueLabeled != storage.EventIssueLabeled ||
		EventIssueAssigned != storage.EventIssueAssigned ||
		EventIssueClosed != storage.EventIssueClosed ||
		EventIssueReopened != storage.EventIssueReopened ||
		EventSchedule != storage.EventSchedule ||
		EventInboundWebhook != storage.EventInboundWebhook {
		panic("automationspec event constants diverged from storage event constants")
	}
}

// Kinds of change to a file.
const (
	ChangeAdded    = automationspec.ChangeAdded
	ChangeModified = automationspec.ChangeModified
	ChangeDeleted  = automationspec.ChangeDeleted
	ChangeMoved    = automationspec.ChangeMoved
)

// Concurrency modes.
const (
	ConcurrencyCancelSuperseded = automationspec.ConcurrencyCancelSuperseded
	ConcurrencySerial           = automationspec.ConcurrencySerial
	ConcurrencyCollapseQueued   = automationspec.ConcurrencyCollapseQueued
	ConcurrencyParallel         = automationspec.ConcurrencyParallel
)

func isSerializedConcurrency(mode string) bool {
	return automationspec.IsSerializedConcurrency(mode)
}

// Actions.
const (
	ActionHTTP   = automationspec.ActionHTTP
	ActionWorker = automationspec.ActionWorker
	ActionBash   = automationspec.ActionBash
	ActionUses   = automationspec.ActionUses
	ActionSteps  = automationspec.ActionSteps
	ActionAgent  = automationspec.ActionAgent
)

// Folder-level Dockerfile and local CI policy constants.
const (
	DockerfileName           = automationspec.DockerfileName
	LocalCIReview            = automationspec.LocalCIReview
	LocalCITrusted           = automationspec.LocalCITrusted
	LocalCIOff               = automationspec.LocalCIOff
	SourceOriginChecks       = automationspec.SourceOriginChecks
	SourceOriginAutomations  = automationspec.SourceOriginAutomations
	SourceOriginWorkflowFile = automationspec.SourceOriginWorkflowFile
)

// Step execution conditions (if:).
const (
	StepIfSuccess = automationspec.StepIfSuccess
	StepIfFailure = automationspec.StepIfFailure
	StepIfAlways  = automationspec.StepIfAlways
)

// MaxSteps bounds the number of steps in a single pipeline automation.
const MaxSteps = automationspec.MaxSteps

// RunTokenSecret is the name an automation lists in reveal to hand its run
// token to an outside system.
const RunTokenSecret = automationspec.RunTokenSecret

// Limits.
const (
	DefaultTimeout = automationspec.DefaultTimeout
	MaxTimeout     = automationspec.MaxTimeout
	MaxRetry       = automationspec.MaxRetry
)

// FileName is where automations live in a folder.
const FileName = automationspec.FileName

// LegacyFileName is FileName's old name.
const LegacyFileName = automationspec.LegacyFileName

// Input types for manual automations.
const (
	InputTypeString  = automationspec.InputTypeString
	InputTypeChoice  = automationspec.InputTypeChoice
	InputTypeBoolean = automationspec.InputTypeBoolean
	InputTypeNumber  = automationspec.InputTypeNumber
)

// Manual roles.
const (
	ManualRoleAdmin  = automationspec.ManualRoleAdmin
	ManualRoleWriter = automationspec.ManualRoleWriter
)

// Bash egress modes.
const (
	EgressOffline  = automationspec.EgressOffline
	EgressHTTPGate = automationspec.EgressHTTPGate
	EgressDirect   = automationspec.EgressDirect
)

// Bash runtimes.
const (
	BashRuntimeBase   = automationspec.BashRuntimeBase
	BashRuntimeNode   = automationspec.BashRuntimeNode
	BashRuntimePython = automationspec.BashRuntimePython
	BashRuntimeGo     = automationspec.BashRuntimeGo
	BashRuntimeCloud  = automationspec.BashRuntimeCloud
)

// Bash container sizes.
const (
	BashSizeLite      = automationspec.BashSizeLite
	BashSizeBasic     = automationspec.BashSizeBasic
	BashSizeStandard1 = automationspec.BashSizeStandard1
	BashSizeStandard2 = automationspec.BashSizeStandard2
)

// Bash checkout modes.
const (
	BashCheckoutNone    = automationspec.BashCheckoutNone
	BashCheckoutFolder  = automationspec.BashCheckoutFolder
	BashCheckoutAccount = automationspec.BashCheckoutAccount
)

// Bash limits.
const (
	DefaultBashTimeout        = automationspec.DefaultBashTimeout
	MaxBashTimeout            = automationspec.MaxBashTimeout
	MaxRunnerBashTimeout      = automationspec.MaxRunnerBashTimeout
	MaxInputs                 = automationspec.MaxInputs
	MaxInputValueBytes        = automationspec.MaxInputValueBytes
	MaxConfirmBytes           = automationspec.MaxConfirmBytes
	MaxDescriptionLen         = automationspec.MaxDescriptionLen
	MaxBashRunBytes           = automationspec.MaxBashRunBytes
	MaxBashCaches             = automationspec.MaxBashCaches
	MaxBashCachePaths         = automationspec.MaxBashCachePaths
	MaxBashCacheKeyLen        = automationspec.MaxBashCacheKeyLen
	MaxBashRestoreKeys        = automationspec.MaxBashRestoreKeys
	MaxRunsOnTargets          = automationspec.MaxRunsOnTargets
	DefaultAgentMaxChangesets = automationspec.DefaultAgentMaxChangesets
	DefaultAgentMaxTurns      = automationspec.DefaultAgentMaxTurns
)

// Target kinds accepted by action.bash.runs_on.
const (
	RunsOnKindAgent = automationspec.RunsOnKindAgent
	RunsOnKindLabel = automationspec.RunsOnKindLabel
)

// MaxRunOutputs bounds the number and total size of named outputs per run.
const (
	MaxRunOutputs      = automationspec.MaxRunOutputs
	MaxRunOutputBytes  = automationspec.MaxRunOutputBytes
	MaxRunOutputsTotal = automationspec.MaxRunOutputsTotal
)

// Type aliases preserve 100% compatibility with internal/automations callers
// while keeping the canonical schema/parser in the pure leaf internal/automationspec.
type (
	File               = automationspec.File
	Automation         = automationspec.Automation
	Action             = automationspec.Action
	UsesAction         = automationspec.UsesAction
	StepSpec           = automationspec.StepSpec
	HTTPAction         = automationspec.HTTPAction
	BashAction         = automationspec.BashAction
	AgentAction        = automationspec.AgentAction
	BashCacheSpec      = automationspec.BashCacheSpec
	InputSpec          = automationspec.InputSpec
	ManualPolicy       = automationspec.ManualPolicy
	EventFilter        = automationspec.EventFilter
	ScheduleSpec       = automationspec.ScheduleSpec
	InboundWebhookSpec = automationspec.InboundWebhookSpec
	ParseError         = automationspec.ParseError
	AutomationProblem  = automationspec.AutomationProblem
	UsesRef            = automationspec.UsesRef
)

// Inbound webhook signature schemes.
const (
	WebhookSchemeHMACSHA256   = automationspec.WebhookSchemeHMACSHA256
	WebhookSchemeGitHubSHA256 = automationspec.WebhookSchemeGitHubSHA256
	WebhookSchemeStripeV1     = automationspec.WebhookSchemeStripeV1
	WebhookSchemeBearer       = automationspec.WebhookSchemeBearer
)

// IsIssueEvent reports whether kind is an issue.* automation event.
var (
	IsIssueEvent     = automationspec.IsIssueEvent
	IsNonFileEvent   = automationspec.IsNonFileEvent
	NextScheduleFire = automationspec.NextScheduleFire
	RenderTemplate   = automationspec.RenderTemplate
)

var (
	// SecretRef matches ${{ secrets.NAME }} in an HTTP action.
	SecretRef = automationspec.SecretRef
	// HashFilesExpr matches ${{ hashFiles('glob1', 'glob2') }} in bash cache keys.
	HashFilesExpr = automationspec.HashFilesExpr
)

// ParsePartial parses an automations.yaml file while isolating per-automation
// decode and validation failures.
func ParsePartial(data []byte) (*File, []AutomationProblem, error) {
	return automationspec.ParsePartial(data)
}

// Parse parses and validates one automations.yaml strictly.
func Parse(data []byte) (*File, error) {
	return automationspec.Parse(data)
}

// ParseConfigPartial extracts and validates defaults, services, checks, and
// automations from a unified .gitslice/config.yaml file.
func ParseConfigPartial(data []byte) (*File, []AutomationProblem, bool, error) {
	return automationspec.ParseConfigPartial(data)
}

// ParseConfig strictly parses automation/check sections from .gitslice/config.yaml.
func ParseConfig(data []byte) (*File, bool, error) {
	return automationspec.ParseConfig(data)
}

// ParseSplitPartial parses a split automation file under .gitslice/automations/*.yaml.
func ParseSplitPartial(defaultName string, data []byte) (*File, []AutomationProblem, error) {
	return automationspec.ParseSplitPartial(defaultName, data)
}

// ParseSplitPartialWithBase parses a split automation file under
// .gitslice/automations/*.yaml while inheriting defaults and services from base.
func ParseSplitPartialWithBase(defaultName string, data []byte, base *File) (*File, []AutomationProblem, error) {
	return automationspec.ParseSplitPartialWithBase(defaultName, data, base)
}

// ParseFilePartial parses any automation-bearing config path (config.yaml,
// automations.yaml, or .gitslice/automations/*.yaml).
func ParseFilePartial(configPath string, data []byte) (*File, []AutomationProblem, bool, error) {
	return automationspec.ParseFilePartial(configPath, data)
}

// MergeFiles merges split automation files onto a base File, reporting duplicates as problems.
func MergeFiles(base *File, extras ...*File) (*File, []AutomationProblem) {
	return automationspec.MergeFiles(base, extras...)
}

// IsConfigPath reports whether p is .gitslice/config.yaml, .gitslice/automations.yaml,
// or .gitslice/automations/*.yaml.
func IsConfigPath(p string) bool {
	return automationspec.IsConfigPath(p)
}

// ParseTemplate parses and validates a standalone reusable automation template
// YAML file outside .gitslice/.
func ParseTemplate(data []byte) (Automation, error) {
	return automationspec.ParseTemplate(data)
}

// ParseUsesRef parses /<account>[/<dir>...]/<name>[@<tag>|@sha256:<hex>].
func ParseUsesRef(raw string) (UsesRef, error) {
	return automationspec.ParseUsesRef(raw)
}

// ValidOutputKey reports whether key is a valid output name.
func ValidOutputKey(key string) bool {
	return automationspec.ValidOutputKey(key)
}

// ParseRunsOnTarget validates and classifies one action.bash.runs_on target.
func ParseRunsOnTarget(raw string) (kind, canonical string, err error) {
	return automationspec.ParseRunsOnTarget(raw)
}

// InputEnvName maps an automation input name to its bash environment variable name.
func InputEnvName(name string) string {
	return automationspec.InputEnvName(name)
}

// ValidateInputs validates and normalizes user-supplied inputs for an automation.
func ValidateInputs(specs map[string]InputSpec, provided map[string]string) (map[string]string, error) {
	return automationspec.ValidateInputs(specs, provided)
}

// ParseHashFilesPatterns parses the argument list of hashFiles('a', 'b').
func ParseHashFilesPatterns(args string) ([]string, error) {
	return automationspec.ParseHashFilesPatterns(args)
}

func appendUnique(values []string, value string) []string {
	if contains(values, value) {
		return values
	}
	return append(values, value)
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

func remapSecretRefs(text string, bindings map[string]string) string {
	return automationspec.RemapSecretRefs(text, bindings)
}

func hostCoveredBy(need string, allowed []string) bool {
	return automationspec.HostCoveredBy(need, allowed)
}

func cloneStringMap(in map[string]string) map[string]string {
	return automationspec.CloneStringMap(in)
}

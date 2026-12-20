// Package automationspec parses and validates .gitslice/automations.yaml files
// without pulling in server runtime or storage dependencies.
package automationspec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"

	"gitslice.io/gitslice/contracts/checks"
)

// Events a trigger can listen for: the recorded events (internal/events) and
// manual runs.
const (
	EventPush               = "push"
	EventTagCreated         = "tag.created"
	EventChangesetCreated   = "changeset.created"
	EventChangesetUpdated   = "changeset.updated"
	EventChangesetApproved  = "changeset.approved"
	EventChangesetSubmitted = "changeset.submitted"
	EventChangesetAbandoned = "changeset.abandoned"
	EventChangesetMirrored  = "changeset.mirrored"
	EventCheckRunCompleted  = "check_run.completed"
	EventIssueCreated       = "issue.created"
	EventIssueUpdated       = "issue.updated"
	EventIssueCommented     = "issue.commented"
	EventIssueLabeled       = "issue.labeled"
	EventIssueAssigned      = "issue.assigned"
	EventIssueClosed        = "issue.closed"
	EventIssueReopened      = "issue.reopened"
	EventSchedule           = "schedule"
	EventInboundWebhook     = "webhook"
	EventManual             = "manual"
)

var eventNames = map[string]bool{
	EventPush: true, EventTagCreated: true, EventChangesetCreated: true, EventChangesetUpdated: true,
	EventChangesetApproved: true, EventChangesetSubmitted: true, EventChangesetAbandoned: true,
	EventChangesetMirrored: true, EventCheckRunCompleted: true,
	EventIssueCreated: true, EventIssueUpdated: true, EventIssueCommented: true,
	EventIssueLabeled: true, EventIssueAssigned: true, EventIssueClosed: true, EventIssueReopened: true,
	EventSchedule: true, EventInboundWebhook: true,
	EventManual: true,
}

// Kinds of change to a file.
const (
	ChangeAdded    = "added"
	ChangeModified = "modified"
	ChangeDeleted  = "deleted"
	ChangeMoved    = "moved"
)

// Concurrency modes.
const (
	ConcurrencyCancelSuperseded = "cancel-superseded"
	ConcurrencySerial           = "serial"
	ConcurrencyCollapseQueued   = "collapse-queued"
	ConcurrencyParallel         = "parallel"
)

// IsSerializedConcurrency reports whether mode enforces one run at a time.
func IsSerializedConcurrency(mode string) bool {
	return mode == ConcurrencySerial || mode == ConcurrencyCollapseQueued
}

// Actions.
const (
	ActionHTTP   = "http"
	ActionWorker = "worker"
	// ActionBash runs a bash command or script inside a hosted container or on
	// self-hosted automation daemons.
	ActionBash = "bash"
	// ActionUses invokes a standalone reusable automation template YAML file.
	ActionUses = "uses"
	// ActionSteps runs a sequential multi-step pipeline of actions/templates.
	ActionSteps = "steps"
)

// Step execution conditions (if:).
const (
	StepIfSuccess = "success"
	StepIfFailure = "failure"
	StepIfAlways  = "always"
)

// MaxSteps bounds the number of steps in a single pipeline automation.
const MaxSteps = 20

// RunTokenSecret is the name an automation lists in reveal to hand its run
// token to an outside system.
const RunTokenSecret = "RUN_TOKEN"

// Limits.
const (
	DefaultTimeout = time.Hour
	MaxTimeout     = 7 * 24 * time.Hour
	MaxRetry       = 5
)

// FileName is where automations live in a folder.
const FileName = ".gitslice/automations.yaml"

// DockerfileName is the standard folder-local CI Dockerfile inside .gitslice/.
// When present, action.bash automations in the same folder without an explicit
// image, build.dockerfile, or runs_on automatically default to building it.
const DockerfileName = ".gitslice/Dockerfile"

// LocalCI policies control whether containerized local check runs uploaded
// with a patchset (BundledCheckRuns) may skip hosted CI auto-dispatch and
// satisfy required checks on submit.
const (
	// LocalCIReview (default) skips hosted CI auto-dispatch for verified
	// containerized local runs from trusted authors and allows submit once a
	// qualified reviewer approves the patchset (or a reviewer triggers hosted CI).
	LocalCIReview = "review"
	// LocalCITrusted allows verified containerized local runs from trusted
	// authors to satisfy required checks directly on submit.
	LocalCITrusted = "trusted"
	// LocalCIOff disables local check acceptance and always runs hosted CI.
	LocalCIOff = "off"
)

// LegacyFileName is FileName's old name. It is not read; listing a folder
// that still has one reports it as a problem.
const LegacyFileName = ".gitslice/triggers.yaml"

// File is one parsed automations.yaml.
type File struct {
	Version     int
	Defaults    *Defaults
	Services    map[string]checks.Service
	Automations map[string]Automation // keyed by local name
}

// Automation is one entry of an automations file.
type Automation struct {
	Enabled        *bool                `json:"enabled,omitempty"`
	Description    string               `json:"description,omitempty"`
	On             []string             `json:"on"`
	Paths          []string             `json:"paths,omitempty"`
	Changes        []string             `json:"changes,omitempty"`
	Refs           []string             `json:"refs,omitempty"`
	Filter         *EventFilter         `json:"filter,omitempty"`
	Schedule       *ScheduleSpec        `json:"schedule,omitempty"`
	Webhook        *InboundWebhookSpec  `json:"webhook,omitempty"`
	Inputs         map[string]InputSpec `json:"inputs,omitempty"`
	Manual         *ManualPolicy        `json:"manual,omitempty"`
	Secrets        []string             `json:"secrets,omitempty"`
	SecretBindings map[string]string    `json:"secret_bindings,omitempty"`
	Reveal         []string             `json:"reveal,omitempty"`
	Network        []string             `json:"network,omitempty"`
	Egress         string               `json:"egress,omitempty"`
	Checks         []string             `json:"checks,omitempty"`
	Required       bool                 `json:"required,omitempty"`
	LocalCI        string               `json:"local_ci,omitempty"`
	Concurrency    string               `json:"concurrency"`
	// ConcurrencyGroup: no two runs of the account's automations in this
	// group run at once; the others wait their turn, oldest first.
	ConcurrencyGroup string `json:"concurrency_group,omitempty"`
	// Timeout bounds how long a run may execute or wait for callbacks.
	Timeout         time.Duration `json:"timeout"`
	TimeoutExplicit bool          `json:"timeout_explicit,omitempty"`
	Retry           int           `json:"retry,omitempty"`
	Action          Action        `json:"action"`
}

// IsEnabled reports whether this automation is active. Omitting enabled in
// .gitslice/automations.yaml defaults to true; setting enabled: false pauses
// all event, schedule, webhook, and manual runs via versioned file control.
func (a Automation) IsEnabled() bool {
	return a.Enabled == nil || *a.Enabled
}

// Action is what an automation does: an HTTP call, a worker script, bash in a
// container or on self-hosted daemons, a reusable template call (uses), or a
// multi-step pipeline (steps).
type Action struct {
	Kind string      `json:"kind"`
	HTTP *HTTPAction `json:"http,omitempty"`
	// Worker is the script's path relative to the automation's script directory
	// (.gitslice/ for automations.yaml entries, or the template's folder).
	Worker string `json:"worker,omitempty"`
	// Bash runs a bash command or script in a container or on self-hosted daemons.
	Bash *BashAction `json:"bash,omitempty"`
	// Uses calls a standalone reusable automation template.
	Uses *UsesAction `json:"uses,omitempty"`
	// Steps executes a sequential multi-step pipeline.
	Steps []StepSpec `json:"steps,omitempty"`
	// Agent runs a local BYOA coding/business agent on an opted-in runner.
	Agent *AgentAction `json:"agent,omitempty"`
}

// UsesAction invokes a reusable automation template at Ref with static/interpolated inputs
// and optional caller execution overrides for bash templates.
type UsesAction struct {
	Ref              string            `json:"ref"`
	With             map[string]string `json:"with,omitempty"`
	Size             string            `json:"size,omitempty"`
	RunsOn           []string          `json:"runs_on,omitempty"`
	Image            string            `json:"image,omitempty"`
	Include          []string          `json:"include,omitempty"`
	Exclude          []string          `json:"exclude,omitempty"`
	Cache            []BashCacheSpec   `json:"cache,omitempty"`
	ContainerNetwork *bool             `json:"container_network,omitempty"`
}

// HasBashOverrides reports whether the caller specified any execution overrides
// on action.uses (size, runs_on, image, include, exclude, cache, or network).
func (u *UsesAction) HasBashOverrides() bool {
	if u == nil {
		return false
	}
	return u.Size != "" || len(u.RunsOn) > 0 || u.Image != "" || len(u.Include) > 0 || len(u.Exclude) > 0 || len(u.Cache) > 0 || u.ContainerNetwork != nil
}

// StepSpec is one sequential step in an ActionSteps pipeline.
type StepSpec struct {
	ID              string            `json:"id"`
	Name            string            `json:"name,omitempty"`
	If              string            `json:"if,omitempty"`
	Secrets         []string          `json:"secrets,omitempty"`
	SecretBindings  map[string]string `json:"secret_bindings,omitempty"`
	Reveal          []string          `json:"reveal,omitempty"`
	Network         []string          `json:"network,omitempty"`
	Egress          string            `json:"egress,omitempty"`
	Timeout         time.Duration     `json:"timeout,omitempty"`
	TimeoutExplicit bool              `json:"timeout_explicit,omitempty"`
	Action          Action            `json:"action"`
}

// HTTPAction posts the event envelope to a URL. URL and header values may
// hold ${{ secrets.NAME }} for secrets the automation lists.
type HTTPAction struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	// Sign names a secret that keys X-Gitslice-Signature-256.
	Sign string `json:"sign,omitempty"`
	// WaitForCallback injects callback_url into the signed POST and keeps the
	// run waiting until the external endpoint posts a terminal outcome callback.
	WaitForCallback bool `json:"wait_for_callback,omitempty"`
}

// ParseError is an automations file that cannot be used.
type ParseError struct{ Message string }

func (e *ParseError) Error() string { return e.Message }

// AutomationProblem describes a single automation entry in an automations.yaml
// file that failed to decode or validate while sibling automations may remain
// usable.
type AutomationProblem struct {
	Name    string
	Message string
}

type rawFile struct {
	Version     *int                         `yaml:"version"`
	Defaults    *rawDefaults                 `yaml:"defaults"`
	Services    map[string]checks.RawService `yaml:"services"`
	Automations map[string]yaml.Node         `yaml:"automations"`
}

type rawSecrets struct {
	List     []string
	Bindings map[string]string
}

func (r *rawSecrets) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.SequenceNode:
		var list []string
		if err := value.Decode(&list); err != nil {
			return err
		}
		r.List = list
		return nil
	case yaml.MappingNode:
		var m map[string]string
		if err := value.Decode(&m); err != nil {
			return err
		}
		r.Bindings = m
		return nil
	default:
		return fmt.Errorf("secrets must be a list of secret names or a map of template_slot: caller_secret")
	}
}

type rawAutomation struct {
	Enabled     *bool                   `yaml:"enabled"`
	Description string                  `yaml:"description"`
	On          []string                `yaml:"on"`
	Paths       []string                `yaml:"paths"`
	Changes     []string                `yaml:"changes"`
	Refs        []string                `yaml:"refs"`
	Filter      *rawEventFilter         `yaml:"filter"`
	Schedule    *rawScheduleSpec        `yaml:"schedule"`
	Webhook     *rawInboundWebhookSpec  `yaml:"webhook"`
	Inputs      map[string]rawInputSpec `yaml:"inputs"`
	Manual      *rawManualPolicy        `yaml:"manual"`
	Secrets     rawSecrets              `yaml:"secrets"`
	Reveal      []string                `yaml:"reveal"`
	Network     []string                `yaml:"network"`
	Egress      string                  `yaml:"egress"`
	Checks      []string                `yaml:"checks"`
	Required    *bool                   `yaml:"required"`
	LocalCI     string                  `yaml:"local_ci"`
	Concurrency string                  `yaml:"concurrency"`
	// ConcurrencyGroup names a lock shared with the account's other
	// automations in the same group.
	ConcurrencyGroup string     `yaml:"concurrency_group"`
	Timeout          string     `yaml:"timeout"`
	Retry            *int       `yaml:"retry"`
	Action           *rawAction `yaml:"action"`
}

type rawAction struct {
	HTTP    *rawHTTP           `yaml:"http"`
	Worker  string             `yaml:"worker"`
	Bash    *rawBashAction     `yaml:"bash"`
	Uses    string             `yaml:"uses"`
	With    map[string]any     `yaml:"with"`
	Size    string             `yaml:"size"`
	RunsOn  rawRunsOn          `yaml:"runs_on"`
	Image   string             `yaml:"image"`
	Include []string           `yaml:"include"`
	Exclude []string           `yaml:"exclude"`
	Cache   []rawBashCacheSpec `yaml:"cache"`
	Network *bool              `yaml:"network"`
	Steps   []rawStep          `yaml:"steps"`
	Agent   *rawAgentAction    `yaml:"agent"`
}

type rawStep struct {
	ID               string             `yaml:"id"`
	Name             string             `yaml:"name"`
	If               string             `yaml:"if"`
	Secrets          rawSecrets         `yaml:"secrets"`
	Reveal           []string           `yaml:"reveal"`
	Network          []string           `yaml:"network"`
	Egress           string             `yaml:"egress"`
	Timeout          string             `yaml:"timeout"`
	HTTP             *rawHTTP           `yaml:"http"`
	Worker           string             `yaml:"worker"`
	Bash             *rawBashAction     `yaml:"bash"`
	Uses             string             `yaml:"uses"`
	With             map[string]any     `yaml:"with"`
	Size             string             `yaml:"size"`
	RunsOn           rawRunsOn          `yaml:"runs_on"`
	Image            string             `yaml:"image"`
	Include          []string           `yaml:"include"`
	Exclude          []string           `yaml:"exclude"`
	Cache            []rawBashCacheSpec `yaml:"cache"`
	ContainerNetwork *bool              `yaml:"container_network"`
}

type rawHTTP struct {
	URL             string            `yaml:"url"`
	Headers         map[string]string `yaml:"headers"`
	Sign            string            `yaml:"sign"`
	WaitForCallback bool              `yaml:"wait_for_callback"`
}

var (
	localNamePattern  = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	groupNamePattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	secretNamePattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	hostPattern       = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$`)
	// SecretRef matches ${{ secrets.NAME }} in an HTTP action.
	SecretRef = regexp.MustCompile(`\$\{\{\s*secrets\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)
)

const (
	maxYAMLAliasDepth = 32
	maxYAMLAliasNodes = 10000
)

func cloneYAMLNodeWithoutAliases(n *yaml.Node, depth int, count *int) (*yaml.Node, error) {
	if n == nil {
		return nil, nil
	}
	if depth > maxYAMLAliasDepth {
		return nil, fmt.Errorf("yaml alias nesting exceeds %d levels", maxYAMLAliasDepth)
	}
	*count++
	if *count > maxYAMLAliasNodes {
		return nil, fmt.Errorf("yaml node count exceeds %d", maxYAMLAliasNodes)
	}
	if n.Kind == yaml.AliasNode {
		if n.Alias == nil {
			return nil, fmt.Errorf("unresolved yaml alias %q", n.Value)
		}
		return cloneYAMLNodeWithoutAliases(n.Alias, depth+1, count)
	}
	cp := *n
	cp.Anchor = ""
	cp.HeadComment = ""
	cp.LineComment = ""
	cp.FootComment = ""
	if len(n.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(n.Content))
		for i, child := range n.Content {
			resolved, err := cloneYAMLNodeWithoutAliases(child, depth+1, count)
			if err != nil {
				return nil, err
			}
			cp.Content[i] = resolved
		}
	}
	return &cp, nil
}

// decodeNodeStrict decodes one yaml.Node into dst with KnownFields(true)
// enforced at every nesting depth (yaml.Node.Decode does not enforce
// KnownFields).
func decodeNodeStrict(node *yaml.Node, dst any) error {
	if node == nil || node.Kind == 0 {
		return nil
	}
	nodes := 0
	resolved, err := cloneYAMLNodeWithoutAliases(node, 0, &nodes)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(resolved); err != nil {
		_ = enc.Close()
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(buf.Bytes()))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

// ParsePartial parses an automations.yaml file while isolating per-automation
// decode and validation failures. File-level structural errors (invalid YAML
// syntax, missing/unsupported version, missing automations map, unknown
// top-level keys) return a top-level *ParseError. Valid automations are
// returned in File.Automations alongside any per-automation problems.
func ParsePartial(data []byte) (*File, []AutomationProblem, error) {
	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("parse automations yaml: %v", err)}
	}
	if raw.Version == nil {
		return nil, nil, &ParseError{Message: "version is required"}
	}
	if *raw.Version != 1 {
		return nil, nil, &ParseError{Message: fmt.Sprintf("unsupported version %d", *raw.Version)}
	}
	if raw.Automations == nil {
		return nil, nil, &ParseError{Message: "automations is required"}
	}
	services, err := checks.ParseServices(raw.Services)
	if err != nil {
		return nil, nil, &ParseError{Message: err.Error()}
	}
	defaults, err := parseDefaultsSpec(raw.Defaults, services)
	if err != nil {
		return nil, nil, &ParseError{Message: err.Error()}
	}
	out := &File{
		Version:     1,
		Defaults:    defaults,
		Services:    services,
		Automations: make(map[string]Automation, len(raw.Automations)),
	}
	names := make([]string, 0, len(raw.Automations))
	for name := range raw.Automations {
		names = append(names, name)
	}
	sort.Strings(names)
	var problems []AutomationProblem
	for _, name := range names {
		if !localNamePattern.MatchString(name) {
			problems = append(problems, AutomationProblem{
				Name:    name,
				Message: fmt.Sprintf("automation %q: names use letters, digits, _ and -", name),
			})
			continue
		}
		node := raw.Automations[name]
		var rawAuto rawAutomation
		if err := decodeNodeStrict(&node, &rawAuto); err != nil {
			problems = append(problems, AutomationProblem{
				Name:    name,
				Message: fmt.Sprintf("automation %s: %v", name, err),
			})
			continue
		}
		trigger, err := parseAutomation(name, rawAuto, defaults, services)
		if err != nil {
			problems = append(problems, AutomationProblem{
				Name:    name,
				Message: fmt.Sprintf("automation %s: %v", name, err),
			})
			continue
		}
		out.Automations[name] = trigger
	}
	return out, problems, nil
}

// Parse parses and validates one automations.yaml strictly, returning an error
// if any file-level or per-automation problem is present.
func Parse(data []byte) (*File, error) {
	out, problems, err := ParsePartial(data)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, &ParseError{Message: problems[0].Message}
	}
	return out, nil
}

func hasAnyChangesetEvent(events []string) bool {
	for _, ev := range events {
		switch ev {
		case EventChangesetCreated, EventChangesetUpdated, EventChangesetApproved, EventChangesetMirrored, EventCheckRunCompleted:
			return true
		}
	}
	return false
}

func parseAutomation(name string, raw rawAutomation, defaults *Defaults, services map[string]checks.Service) (Automation, error) {
	var t Automation
	if raw.Enabled != nil {
		v := *raw.Enabled
		t.Enabled = &v
	}
	t.Description = strings.TrimSpace(raw.Description)
	if len(t.Description) > MaxDescriptionLen {
		return t, fmt.Errorf("description is longer than %d bytes", MaxDescriptionLen)
	}
	if len(raw.On) == 0 {
		return t, fmt.Errorf("on is required")
	}
	for _, event := range raw.On {
		event = strings.TrimSpace(event)
		if !eventNames[event] {
			return t, fmt.Errorf("unknown event %q", event)
		}
		t.On = appendUnique(t.On, event)
	}
	for _, pattern := range raw.Paths {
		pattern = strings.TrimSpace(pattern)
		glob := strings.TrimPrefix(pattern, "!")
		if glob == "" || !doublestar.ValidatePattern(strings.TrimPrefix(glob, "/")) {
			return t, fmt.Errorf("invalid paths glob %q", pattern)
		}
		if strings.Contains(glob, "..") {
			return t, fmt.Errorf("paths glob %q must not contain ..", pattern)
		}
		t.Paths = append(t.Paths, pattern)
	}
	for _, change := range raw.Changes {
		switch change {
		case ChangeAdded, ChangeModified, ChangeDeleted, ChangeMoved:
			t.Changes = appendUnique(t.Changes, change)
		default:
			return t, fmt.Errorf("unknown change %q (use added, modified, deleted or moved)", change)
		}
	}
	for _, ref := range raw.Refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return t, fmt.Errorf("empty ref")
		}
		t.Refs = appendUnique(t.Refs, ref)
	}
	filter, err := parseEventFilter(raw.Filter)
	if err != nil {
		return t, err
	}
	t.Filter = filter
	sched, err := parseScheduleSpec(raw.Schedule, t.On)
	if err != nil {
		return t, err
	}
	t.Schedule = sched
	secrets, bindings, err := parseSecretSpecs(raw.Secrets)
	if err != nil {
		return t, err
	}
	t.Secrets = secrets
	t.SecretBindings = bindings
	wh, err := parseInboundWebhookSpec(raw.Webhook, t.On, t.Secrets)
	if err != nil {
		return t, err
	}
	t.Webhook = wh
	inputs, err := parseInputs(raw.Inputs)
	if err != nil {
		return t, err
	}
	if len(inputs) > 0 && !contains(t.On, EventManual) {
		return t, fmt.Errorf("inputs require manual in on")
	}
	t.Inputs = inputs
	manual, err := parseManualPolicy(raw.Manual, t.On)
	if err != nil {
		return t, err
	}
	t.Manual = manual
	for _, name := range raw.Reveal {
		if name != RunTokenSecret && !contains(t.Secrets, name) && t.SecretBindings[name] == "" {
			return t, fmt.Errorf("reveal %s: list it in secrets first", name)
		}
		t.Reveal = appendUnique(t.Reveal, name)
	}
	for _, host := range raw.Network {
		host = strings.ToLower(strings.TrimSpace(host))
		if !validNetworkHostPattern(host) {
			return t, fmt.Errorf("network host %q must be a public host name such as api.example.com or *.example.com", host)
		}
		t.Network = appendUnique(t.Network, host)
	}
	t.Egress = strings.TrimSpace(raw.Egress)
	for _, name := range raw.Checks {
		if !localNamePattern.MatchString(name) {
			return t, fmt.Errorf("check %q: names use letters, digits, _ and -", name)
		}
		t.Checks = appendUnique(t.Checks, name)
	}
	localCI, err := parseLocalCIPolicy(raw.LocalCI)
	if err != nil {
		return t, err
	}
	if localCI == "" && defaults != nil {
		localCI = defaults.LocalCI
	}
	t.LocalCI = localCI
	switch raw.Concurrency {
	case "":
		t.Concurrency = ConcurrencyParallel
		for _, event := range t.On {
			if event == EventChangesetCreated || event == EventChangesetUpdated || event == EventChangesetMirrored {
				t.Concurrency = ConcurrencyCancelSuperseded
			}
		}
	case ConcurrencyCancelSuperseded, ConcurrencySerial, ConcurrencyCollapseQueued, ConcurrencyParallel:
		t.Concurrency = raw.Concurrency
	default:
		return t, fmt.Errorf("concurrency %q (use cancel-superseded, serial, collapse-queued or parallel)", raw.Concurrency)
	}
	if group := strings.TrimSpace(raw.ConcurrencyGroup); group != "" {
		if !validConcurrencyGroupSpec(group) {
			return t, fmt.Errorf("concurrency_group %q: use letters, digits, ., _, - (or {{event.*}} templates), at most 96", group)
		}
		if raw.Concurrency != "" && !IsSerializedConcurrency(raw.Concurrency) {
			return t, fmt.Errorf("concurrency_group runs one at a time: drop concurrency or set it to serial or collapse-queued")
		}
		if raw.Concurrency == "" {
			t.Concurrency = ConcurrencySerial
		}
		t.ConcurrencyGroup = group
	}
	if raw.Action == nil {
		return t, fmt.Errorf("action is required")
	}
	kinds := 0
	for _, set := range []bool{
		raw.Action.HTTP != nil,
		raw.Action.Worker != "",
		raw.Action.Bash != nil,
		strings.TrimSpace(raw.Action.Uses) != "",
		raw.Action.Steps != nil,
		raw.Action.Agent != nil,
	} {
		if set {
			kinds++
		}
	}
	usesOverrides := rawUsesOverrides{
		Size:             raw.Action.Size,
		RunsOn:           raw.Action.RunsOn,
		Image:            raw.Action.Image,
		Include:          raw.Action.Include,
		Exclude:          raw.Action.Exclude,
		Cache:            raw.Action.Cache,
		ContainerNetwork: raw.Action.Network,
	}
	if len(raw.Action.With) > 0 && strings.TrimSpace(raw.Action.Uses) == "" {
		return t, fmt.Errorf("action.with requires action.uses")
	}
	if usesOverrides.hasAny() && strings.TrimSpace(raw.Action.Uses) == "" {
		return t, fmt.Errorf("action execution overrides (size, runs_on, image, include, exclude, cache, network) require action.uses")
	}
	switch {
	case kinds > 1:
		return t, fmt.Errorf("action takes one of http, worker, bash, uses, steps or agent")
	case raw.Action.HTTP != nil:
		action, err := parseHTTP(*raw.Action.HTTP, t.Secrets)
		if err != nil {
			return t, err
		}
		t.Action = Action{Kind: ActionHTTP, HTTP: action}
		if len(t.Network) > 0 || len(t.Reveal) > 0 || t.Egress != "" || raw.Retry != nil {
			return t, fmt.Errorf("network, reveal, egress and retry do not apply to http actions")
		}
	case raw.Action.Worker != "":
		if t.Egress != "" {
			return t, fmt.Errorf("egress applies to bash actions only")
		}
		script, err := cleanScriptPath(raw.Action.Worker)
		if err != nil {
			return t, err
		}
		t.Action = Action{Kind: ActionWorker, Worker: script}
	case raw.Action.Bash != nil:
		// Pre-populate t.Required so parseBashActionWithDefaults knows whether to default checkout to folder.
		if raw.Required != nil {
			t.Required = *raw.Required
		} else if defaults != nil && defaults.Required != nil && *defaults.Required && hasAnyChangesetEvent(t.On) {
			t.Required = true
		}
		bash, egress, err := parseBashActionWithDefaults(*raw.Action.Bash, t, defaults, services)
		if err != nil {
			return t, err
		}
		t.Egress = egress
		t.Action = Action{Kind: ActionBash, Bash: bash}
	case strings.TrimSpace(raw.Action.Uses) != "":
		uses, err := parseUsesAction(raw.Action.Uses, raw.Action.With, usesOverrides, t.Network, t.Egress)
		if err != nil {
			return t, err
		}
		if t.Egress != "" && t.Egress != EgressOffline && t.Egress != EgressHTTPGate && t.Egress != EgressDirect {
			return t, fmt.Errorf("egress %q (use offline, http-gate or direct)", t.Egress)
		}
		t.Action = Action{Kind: ActionUses, Uses: uses}
	case raw.Action.Steps != nil:
		steps, err := parseSteps(raw.Action.Steps, t)
		if err != nil {
			return t, err
		}
		t.Action = Action{Kind: ActionSteps, Steps: steps}
	case raw.Action.Agent != nil:
		if t.Egress != "" {
			return t, fmt.Errorf("egress applies to bash actions only")
		}
		agentAction, err := parseAgentAction(*raw.Action.Agent)
		if err != nil {
			return t, err
		}
		t.Action = Action{Kind: ActionAgent, Agent: agentAction}
	default:
		return t, fmt.Errorf("action needs http, worker, bash, uses, steps or agent")
	}
	httpAllowsGroup := t.Action.Kind == ActionHTTP && t.Action.HTTP != nil && t.Action.HTTP.WaitForCallback
	if t.ConcurrencyGroup != "" && t.Action.Kind != ActionWorker && t.Action.Kind != ActionBash && t.Action.Kind != ActionUses && t.Action.Kind != ActionSteps && t.Action.Kind != ActionAgent && !httpAllowsGroup {
		return t, fmt.Errorf("concurrency_group applies to worker, bash, uses, steps, agent, and wait_for_callback http actions")
	}
	required := false
	if raw.Required != nil {
		required = *raw.Required
	} else if defaults != nil && defaults.Required != nil && *defaults.Required && hasAnyChangesetEvent(t.On) {
		// Inherit defaults.required for changeset automations that can gate submit.
		if t.Action.Kind == ActionBash || len(t.Checks) > 0 {
			required = true
		}
	}
	if required {
		if len(t.Checks) == 0 {
			if t.Action.Kind == ActionBash && name != "" {
				// Unified CI automation: automatically project a check named after the automation.
				t.Checks = []string{name}
			} else {
				return t, fmt.Errorf("required: true requires checks to list at least one check name")
			}
		}
		if !hasAnyChangesetEvent(t.On) {
			return t, fmt.Errorf("required: true requires a changeset event in on")
		}
		t.Required = true
	} else {
		t.Required = false
	}
	if t.Action.Kind == ActionBash {
		t.Timeout = DefaultBashTimeout
		maxTimeout := MaxBashTimeout
		if t.Action.Bash.HasRunsOn() || t.Action.Bash.HasContainer() {
			maxTimeout = MaxRunnerBashTimeout
		}
		if raw.Timeout != "" {
			timeout, err := parseDuration(raw.Timeout)
			if err != nil {
				return t, fmt.Errorf("timeout: %v", err)
			}
			if timeout <= 0 || timeout > maxTimeout {
				return t, fmt.Errorf("bash timeout must be between 1s and %s", maxTimeout)
			}
			t.Timeout = timeout
			t.TimeoutExplicit = true
		} else if defaults != nil && defaults.Timeout > 0 {
			if defaults.Timeout <= maxTimeout {
				t.Timeout = defaults.Timeout
				t.TimeoutExplicit = true
			} else if t.Action.Bash.HasRunsOn() || t.Action.Bash.HasContainer() {
				return t, fmt.Errorf("defaults.timeout (%s) exceeds bash max timeout (%s)", defaults.Timeout, maxTimeout)
			}
		}
	} else if t.Action.Kind == ActionAgent {
		t.Timeout = 20 * time.Minute
		maxTimeout := MaxRunnerBashTimeout
		if raw.Timeout != "" {
			timeout, err := parseDuration(raw.Timeout)
			if err != nil {
				return t, fmt.Errorf("timeout: %v", err)
			}
			if timeout <= 0 || timeout > maxTimeout {
				return t, fmt.Errorf("agent timeout must be between 1s and %s", maxTimeout)
			}
			t.Timeout = timeout
			t.TimeoutExplicit = true
		} else if defaults != nil && defaults.Timeout > 0 && defaults.Timeout <= maxTimeout {
			t.Timeout = defaults.Timeout
			t.TimeoutExplicit = true
		}
	} else {
		t.Timeout = DefaultTimeout
		if raw.Timeout != "" {
			timeout, err := parseDuration(raw.Timeout)
			if err != nil {
				return t, fmt.Errorf("timeout: %v", err)
			}
			if timeout <= 0 || timeout > MaxTimeout {
				return t, fmt.Errorf("timeout must be between 1s and 7d")
			}
			t.Timeout = timeout
			t.TimeoutExplicit = true
		} else if defaults != nil && defaults.Timeout > 0 {
			t.Timeout = defaults.Timeout
			t.TimeoutExplicit = true
		}
	}
	if raw.Retry != nil {
		if *raw.Retry < 0 || *raw.Retry > MaxRetry {
			return t, fmt.Errorf("retry must be between 0 and %d", MaxRetry)
		}
		t.Retry = *raw.Retry
	}
	return t, nil
}

func parseHTTP(raw rawHTTP, secrets []string) (*HTTPAction, error) {
	url := strings.TrimSpace(raw.URL)
	if url == "" {
		return nil, fmt.Errorf("http.url is required")
	}
	// A secret may stand for the whole URL. Sending refuses anything but
	// https to a public address (outbound.ValidateURL), except on servers
	// that allow private targets for tests.
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "${{") {
		return nil, fmt.Errorf("http.url must start with https://")
	}
	check := func(field, value string) error {
		for _, m := range SecretRef.FindAllStringSubmatch(value, -1) {
			if !contains(secrets, m[1]) {
				return fmt.Errorf("%s uses secret %s: list it in secrets", field, m[1])
			}
		}
		return nil
	}
	if err := check("http.url", url); err != nil {
		return nil, err
	}
	headers := map[string]string{}
	for name, value := range raw.Headers {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, " :\r\n") {
			return nil, fmt.Errorf("invalid header name %q", name)
		}
		if strings.ContainsAny(value, "\r\n") {
			return nil, fmt.Errorf("header %s has a line break", name)
		}
		if err := check("header "+name, value); err != nil {
			return nil, err
		}
		headers[name] = value
	}
	sign := strings.TrimSpace(raw.Sign)
	if sign != "" && !contains(secrets, sign) {
		return nil, fmt.Errorf("http.sign uses secret %s: list it in secrets", sign)
	}
	return &HTTPAction{URL: url, Headers: headers, Sign: sign, WaitForCallback: raw.WaitForCallback}, nil
}

// cleanScriptPath checks a worker path: a .js or .mjs module relative to the
// automation's script directory (.gitslice/ or the template's folder).
func cleanScriptPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("worker %q must be a relative path", raw)
	}
	cleaned := path.Clean(strings.TrimPrefix(raw, "./"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("worker %q must stay inside its folder", raw)
	}
	if ext := path.Ext(cleaned); ext != ".js" && ext != ".mjs" {
		return "", fmt.Errorf("worker %q must be a .js or .mjs module", raw)
	}
	return cleaned, nil
}

// parseDuration reads a Go duration, or a whole number of days ("7d").
func parseDuration(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", value)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", value)
	}
	return d, nil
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

func validNetworkHostPattern(host string) bool {
	if host == "" || strings.ContainsAny(host, "[]") {
		return false
	}
	base := strings.TrimPrefix(host, "*.")
	if _, err := netip.ParseAddr(base); err == nil {
		return false
	}
	if !hostPattern.MatchString(host) {
		return false
	}
	if base == "localhost" || strings.HasSuffix(base, ".localhost") ||
		base == "internal" || strings.HasSuffix(base, ".internal") ||
		base == "local" || strings.HasSuffix(base, ".local") {
		return false
	}
	return true
}

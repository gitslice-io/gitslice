package automations

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
)

const (
	// DefaultRef is where definitions are read from when an event names no
	// ref.
	DefaultRef = "refs/global/main"
	// ActorPrefix marks the subject of writes an automation run makes, so the
	// events they cause can be traced back to it: "automation:<run id>".
	ActorPrefix = "automation:"
	// legacyActorPrefix is accepted when tracing parent depth on runs written before the rename.
	legacyActorPrefix = "trigger:"
	// MaxDepth stops chains of automations set off by automations.
	MaxDepth = 3
	// MaxActivePerAccount bounds an account's running and waiting runs.
	MaxActivePerAccount = 20
	// MaxActiveBashPerAccount bounds an account's concurrent bash containers.
	MaxActiveBashPerAccount = 4
	// RunLease is how long a started run may go without a sign of life.
	RunLease = 2 * time.Minute

	userAgent      = "Gitslice-Automation/1.0"
	dueBatch       = 50
	postHold       = time.Minute
	sendWorkers    = 8
	filesCacheTTL  = 30 * time.Second
	pruneInterval  = time.Hour
	historyKeep    = 30 * 24 * time.Hour
	dispatchWindow = 10 * time.Second
	maxResponse    = 2 << 10
)

// Stores are what the engine reads and writes.
type Stores struct {
	Auth        storage.RoleLookupStore
	Automations storage.AutomationStore
	Changesets  storage.ChangesetStore
	Slices      storage.SliceStore
	Repository  storage.RepositoryStore
	Checks      storage.CheckStore
	Issues      storage.IssueStore
	Projectors  storage.ProjectorStore
}

// Options configure an Engine.
type Options struct {
	// Tree reads files of a tree at canonical paths.
	Tree TreeReader
	// DispatchURL is the Cloudflare dispatcher's origin; without it, worker
	// actions error.
	DispatchURL string
	// CallbackBaseURL is an optional direct callback origin (for example
	// https://api.gitslice.io) used by wait_for_callback HTTP actions when
	// DispatchURL is not configured.
	CallbackBaseURL string
	// DispatchSecret authenticates the server and the dispatcher to each
	// other, and keys run tokens.
	DispatchSecret string
	// TokenKey optionally keys run tokens and callback signatures when
	// DispatchSecret is unset (for example, derived from GITSLICE_SECRETS_KEY
	// so self-hosted automation agents and async callbacks survive server
	// restarts without Cloudflare trigger-dispatch).
	TokenKey []byte
	// AllowPrivateTargets lets http actions reach private addresses (tests).
	AllowPrivateTargets bool
	// OutboundPolicy configures explicit outbound host/CIDR allowlists and proxy/HTTP policy.
	OutboundPolicy outbound.Policy
	// Client sends http actions; DispatchClient posts runs (tests).
	Client         *http.Client
	DispatchClient *http.Client
	// Templates resolves action.uses references (tags, commits, access control).
	Templates TemplateLookup
	// EmitEvent records newly generated events (such as inbound webhooks).
	EmitEvent func(context.Context, storage.Event) error
	// NudgeDispatcher wakes the background event dispatcher immediately after
	// transactional schedule claims commit durable EventSchedule rows.
	NudgeDispatcher func()
	// SliceWorkflowBindingsEnabled overrides GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS
	// (default true when nil and env var is unset) to guard Stage 4 slice-bound
	// workflow evaluation and off-spine dispatch independently of the catalog.
	SliceWorkflowBindingsEnabled *bool
}

// RunSpec is what a run keeps of its automation (automation_runs.spec).
type RunSpec struct {
	Name       string            `json:"name"`
	Automation Automation        `json:"automation"`
	Depth      int               `json:"depth"`
	Inputs     map[string]string `json:"inputs,omitempty"`
	// ConfigFile is the canonical config path that defined this automation.
	ConfigFile string `json:"config_file,omitempty"`
	// IsPreview marks unlanded --from-changeset preview runs (defense-in-depth
	// alongside storage.AutomationRun.IsPreview).
	IsPreview          bool   `json:"is_preview,omitempty"`
	PreviewChangesetID string `json:"preview_changeset_id,omitempty"`
	PreviewPatchsetID  string `json:"preview_patchset_id,omitempty"`
	// DefinitionTree is the tree the automation and its script were read from
	// when that was a changeset's patchset rather than a commit.
	DefinitionTree string `json:"definition_tree,omitempty"`
	// Template fields are set when the run came from action.uses; scripts and
	// modules load from TemplateTreeID + TemplateFolder while checkouts and
	// secrets stay scoped to the caller's folder.
	TemplateID       string `json:"template_id,omitempty"`
	TemplateFolder   string `json:"template_folder,omitempty"`
	TemplateCommitID string `json:"template_commit_id,omitempty"`
	TemplateTreeID   string `json:"template_tree_id,omitempty"`
	// SliceBinding records the compiled, immutable target-slice binding
	// properties for slice-bound workflow runs.
	SliceBinding *CompiledSliceBinding `json:"slice_binding,omitempty"`
}

// UnmarshalJSON accepts both current "automation" and legacy "trigger" keys
// so historical automation_runs.spec rows decode seamlessly.
func (r *RunSpec) UnmarshalJSON(data []byte) error {
	type alias RunSpec
	var aux struct {
		alias
		LegacyTrigger *Automation `json:"trigger,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = RunSpec(aux.alias)
	if r.Automation.Action.Kind == "" && aux.LegacyTrigger != nil {
		r.Automation = *aux.LegacyTrigger
	}
	return nil
}

// LeaseFor is how long a started run may go without a sign of life. A bash
// run's container may run quietly (a build, a poll) until its timeout, and
// the dispatcher's watchdog ends it at its timeout, so its lease covers the
// timeout; other runs report within RunLease.
func LeaseFor(spec RunSpec) time.Duration {
	if (spec.Automation.Action.Kind == ActionBash || spec.Automation.Action.Kind == ActionAgent) && spec.Automation.Timeout > 0 {
		return spec.Automation.Timeout + RunLease
	}
	return RunLease
}

// CheckLauncher runs containerized action.bash automations on a changeset's
// automation daemon pool, linked to the automation run, and returns how many
// check runs it created.
type CheckLauncher interface {
	LaunchAutomationBash(ctx context.Context, run storage.AutomationRun, spec RunSpec) (int, error)
}

// Engine turns events into automation runs and runs them (design/34_automations.md).
type Engine struct {
	stores              Stores
	opts                Options
	key                 []byte
	client              *http.Client
	dispatch            *http.Client
	launcher            CheckLauncher
	templates           TemplateLookup
	emitEvent           func(context.Context, storage.Event) error
	nudgeDispatcher     func()
	onRunnerJobQueued   func(context.Context, storage.AutomationRun)
	onRunnerJobCanceled func(context.Context, storage.AutomationRun, string)
	onRunFinalized      []func(context.Context, storage.AutomationRun)

	mu                   sync.Mutex
	sliceBindingsEnabled bool
	hasFiles             bool
	filesCached          time.Time
	lastPrune            time.Time
}

// NewEngine returns an engine. Without a dispatch secret or TokenKey, run
// tokens are keyed by a random key that lasts as long as the process.
func NewEngine(stores Stores, opts Options) *Engine {
	key := []byte(opts.DispatchSecret)
	if len(key) == 0 && len(opts.TokenKey) > 0 {
		key = append([]byte(nil), opts.TokenKey...)
	}
	if len(key) == 0 {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	if opts.AllowPrivateTargets {
		opts.OutboundPolicy.AllowPrivate = true
	}
	client := opts.Client
	if client == nil {
		client = opts.OutboundPolicy.NewClient()
	}
	dispatch := opts.DispatchClient
	if dispatch == nil {
		dispatch = &http.Client{Timeout: dispatchWindow}
	}
	opts.DispatchURL = strings.TrimRight(opts.DispatchURL, "/")
	sliceBindingsEnabled := SliceWorkflowBindingsEnabledFromEnv()
	if opts.SliceWorkflowBindingsEnabled != nil {
		sliceBindingsEnabled = *opts.SliceWorkflowBindingsEnabled
	}
	return &Engine{
		stores:               stores,
		opts:                 opts,
		key:                  key,
		client:               client,
		dispatch:             dispatch,
		templates:            opts.Templates,
		emitEvent:            opts.EmitEvent,
		nudgeDispatcher:      opts.NudgeDispatcher,
		sliceBindingsEnabled: sliceBindingsEnabled,
	}
}

// SliceWorkflowBindingsEnabled reports whether Stage 4 slice-bound workflow
// evaluation and off-spine event dispatch are enabled on this engine.
func (e *Engine) SliceWorkflowBindingsEnabled() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sliceBindingsEnabled
}

// SetSliceWorkflowBindingsEnabled toggles Stage 4 slice-bound workflow
// evaluation and off-spine event dispatch independently of the Stage 2 catalog.
func (e *Engine) SetSliceWorkflowBindingsEnabled(enabled bool) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.sliceBindingsEnabled = enabled
	e.mu.Unlock()
}

// SetCheckLauncher gives the engine what runs check actions.
func (e *Engine) SetCheckLauncher(l CheckLauncher) {
	e.launcher = l
}

// SetTemplateLookup configures how the engine resolves action.uses references.
func (e *Engine) SetTemplateLookup(l TemplateLookup) {
	e.templates = l
}

// SetEventEmitter configures how the engine records events such as cron schedule ticks
// and inbound webhooks.
func (e *Engine) SetEventEmitter(fn func(context.Context, storage.Event) error) {
	e.emitEvent = fn
}

// SetCheckStore updates the CheckStore used by the engine (for example to share
// a WatchHub-wrapped CheckStore constructed after the engine).
func (e *Engine) SetCheckStore(checks storage.CheckStore) {
	if e == nil || checks == nil {
		return
	}
	e.stores.Checks = checks
}

// SetRunnerNotifier attaches instant push callbacks for runner-targeted runs
// (used by RunnerService to push RunnerJobReady and CancelAutomationRun over Connect).
func (e *Engine) SetRunnerNotifier(onQueued func(context.Context, storage.AutomationRun), onCanceled func(context.Context, storage.AutomationRun, string)) {
	e.onRunnerJobQueued = onQueued
	e.onRunnerJobCanceled = onCanceled
}

func (e *Engine) notifyRunnerJobQueued(ctx context.Context, run storage.AutomationRun) {
	if e != nil && e.onRunnerJobQueued != nil && run.RunsOn != "" && run.Status == storage.AutomationRunQueued {
		e.onRunnerJobQueued(ctx, run)
	}
}

// SetOnRunFinalized registers a cleanup/finalization callback invoked whenever
// any run reaches a terminal status. Passing a non-nil callback chains with
// AddOnRunFinalized semantics so previously installed callbacks (such as
// ephemeral agent key revocation) are never accidentally clobbered.
func (e *Engine) SetOnRunFinalized(fn func(context.Context, storage.AutomationRun)) {
	if fn == nil {
		e.onRunFinalized = nil
		return
	}
	e.AddOnRunFinalized(fn)
}

// AddOnRunFinalized appends a finalization callback invoked whenever any run
// reaches a terminal status (including pipeline parent terminal transitions).
func (e *Engine) AddOnRunFinalized(fn func(context.Context, storage.AutomationRun)) {
	if e == nil || fn == nil {
		return
	}
	e.onRunFinalized = append(e.onRunFinalized, fn)
}

// SetOnRunChanged wraps the engine's AutomationStore so every run creation,
// claim, status transition, or details URL update notifies fn (design/44).
func (e *Engine) SetOnRunChanged(fn func(context.Context, storage.AutomationRun)) {
	if e == nil || e.stores.Automations == nil || fn == nil {
		return
	}
	if prev, ok := e.stores.Automations.(*notifyingAutomationStore); ok {
		e.stores.Automations = &notifyingAutomationStore{AutomationStore: prev.AutomationStore, onChanged: fn, onLog: prev.onLog}
		return
	}
	e.stores.Automations = &notifyingAutomationStore{AutomationStore: e.stores.Automations, onChanged: fn}
}

// SetOnRunLog wraps the engine's AutomationStore so AppendAutomationRunLog
// notifies fn (e.g. WatchHub.NotifyRunLog).
func (e *Engine) SetOnRunLog(fn func(ctx context.Context, runID string, seq int64, chunk string)) {
	if fn == nil {
		return
	}
	e.SetOnRunLogWithStream(func(ctx context.Context, runID string, seq int64, _ string, chunk string) {
		fn(ctx, runID, seq, chunk)
	})
}

// SetOnRunLogWithStream wraps the engine's AutomationStore so
// AppendAutomationRunLog notifies fn with stream ("stdout" | "stderr").
func (e *Engine) SetOnRunLogWithStream(fn func(ctx context.Context, runID string, seq int64, stream, chunk string)) {
	if e == nil || e.stores.Automations == nil || fn == nil {
		return
	}
	if prev, ok := e.stores.Automations.(*notifyingAutomationStore); ok {
		e.stores.Automations = &notifyingAutomationStore{AutomationStore: prev.AutomationStore, onChanged: prev.onChanged, onLog: fn}
		return
	}
	e.stores.Automations = &notifyingAutomationStore{AutomationStore: e.stores.Automations, onLog: fn}
}

type notifyingAutomationStore struct {
	storage.AutomationStore
	onChanged func(context.Context, storage.AutomationRun)
	onLog     func(ctx context.Context, runID string, seq int64, stream, chunk string)
}

func (s *notifyingAutomationStore) AppendAutomationRunLog(ctx context.Context, id, stream, chunk string) (int64, error) {
	seq, err := s.AutomationStore.AppendAutomationRunLog(ctx, id, stream, chunk)
	if err == nil && s.onLog != nil {
		s.onLog(ctx, id, seq, stream, chunk)
	}
	return seq, err
}

func (s *notifyingAutomationStore) CreateAutomationRuns(ctx context.Context, runs []storage.AutomationRun) ([]storage.AutomationRun, error) {
	created, err := s.AutomationStore.CreateAutomationRuns(ctx, runs)
	if err == nil && s.onChanged != nil {
		for _, run := range created {
			s.onChanged(ctx, run)
		}
	}
	return created, err
}

func (s *notifyingAutomationStore) ClaimAutomationRun(ctx context.Context, id string, lease time.Duration) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.ClaimAutomationRun(ctx, id, lease)
	if err == nil && run != nil && s.onChanged != nil {
		s.onChanged(ctx, *run)
	}
	return run, err
}

func (s *notifyingAutomationStore) ClaimAutomationRunForRunner(ctx context.Context, id string, lease time.Duration, daemonID string) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.ClaimAutomationRunForRunner(ctx, id, lease, daemonID)
	if err == nil && run != nil && s.onChanged != nil {
		s.onChanged(ctx, *run)
	}
	return run, err
}

func (s *notifyingAutomationStore) UpdateAutomationRun(ctx context.Context, id string, from []string, update storage.AutomationRunUpdate) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.UpdateAutomationRun(ctx, id, from, update)
	if err == nil && run != nil && s.onChanged != nil {
		s.onChanged(ctx, *run)
	}
	return run, err
}

func (s *notifyingAutomationStore) SetAutomationRunDetailsURL(ctx context.Context, id, url string) error {
	err := s.AutomationStore.SetAutomationRunDetailsURL(ctx, id, url)
	if err == nil && s.onChanged != nil {
		if run, gerr := s.AutomationStore.GetAutomationRun(ctx, id); gerr == nil && run != nil {
			s.onChanged(ctx, *run)
		}
	}
	return err
}

// TemplateLookup returns the configured TemplateLookup (may be nil).
func (e *Engine) TemplateLookup() TemplateLookup {
	return e.templates
}

// DispatchConfigured says whether worker actions can run.
func (e *Engine) DispatchConfigured() bool {
	return e.opts.DispatchURL != "" && e.opts.DispatchSecret != ""
}

// HasCloudDispatcher reports whether the engine is configured with a Cloudflare
// automation-dispatch origin. When false (self-hosted/local servers), changeset
// action.bash automations without runs_on fall back to the slice/account daemon
// pool rather than failing for lack of a cloud container dispatcher.
func (e *Engine) HasCloudDispatcher() bool {
	return e != nil && e.opts.DispatchURL != ""
}

// MayHaveAutomations says whether any triggers file exists, cached for 30 s.
func (e *Engine) MayHaveAutomations(ctx context.Context) bool {
	e.mu.Lock()
	if time.Since(e.filesCached) < filesCacheTTL {
		has := e.hasFiles
		e.mu.Unlock()
		return has
	}
	e.mu.Unlock()
	has, err := e.stores.Automations.HasAutomationFiles(ctx)
	if err != nil {
		return true
	}
	e.mu.Lock()
	e.hasFiles, e.filesCached = has, time.Now()
	e.mu.Unlock()
	return has
}

type mirrorPayload struct {
	GitSHA    string `json:"git_sha"`
	Ref       string `json:"ref"`
	RemoteURL string `json:"remote_url"`
	Branch    string `json:"branch"`
	Owner     string `json:"owner"`
	Repo      string `json:"repo"`
}

// eventInfo is what an event is about, for choosing automations.
type eventInfo struct {
	account           string
	ref               string
	changes           []Change
	folders           []string
	changesetID       string
	patchsetID        string
	commitID          string
	authorSubjectID   string
	psAuthorSubjectID string
	slice             *corev1.Slice
	sliceFullName     string
	labels            []string
	actorRole         string
	onlyAutomationID  string
	mirror            *mirrorPayload
}

func sliceMatchesRef(slice *corev1.Slice, ref *corev1.SliceRef) bool {
	if slice == nil || slice.GetRef() == nil || ref == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(slice.GetRef().GetAccount()), strings.TrimSpace(ref.GetAccount())) &&
		strings.EqualFold(strings.TrimSpace(slice.GetRef().GetSlice()), strings.TrimSpace(ref.GetSlice()))
}

func isDraftChangesetEvent(kind string) bool {
	switch kind {
	case storage.EventChangesetCreated, storage.EventChangesetUpdated, storage.EventChangesetAbandoned, "changeset.opened":
		return true
	default:
		return false
	}
}

func (e *Engine) describe(ctx context.Context, event storage.Event, entities storage.EventEntities) (*eventInfo, error) {
	info := &eventInfo{ref: event.TargetRef, commitID: event.CommitID, changesetID: event.ChangesetID}
	if event.ChangesetID != "" {
		cs := entities.Changeset
		if cs == nil || cs.GetId() != event.ChangesetID {
			var err error
			cs, err = e.stores.Changesets.Get(ctx, event.ChangesetID)
			if err != nil {
				return nil, fmt.Errorf("changeset %s: %w", event.ChangesetID, err)
			}
		}
		info.account = cs.GetAuthoringSlice().GetAccount()
		info.authorSubjectID = strings.TrimSpace(cs.GetAuthor())
		if ref := cs.GetAuthoringSlice(); ref != nil {
			if entities.Slice != nil && sliceMatchesRef(entities.Slice, ref) {
				info.slice = entities.Slice
			} else if e.stores.Slices != nil {
				if resolved, serr := e.stores.Slices.Resolve(ctx, ref); serr == nil {
					info.slice = resolved
				}
			}
		}
		if info.ref == "" {
			info.ref = cs.GetTargetRef()
		}
		if info.commitID == "" {
			info.commitID = cs.GetCommitId()
		}
		info.patchsetID = event.PatchsetID
		if info.patchsetID == "" {
			info.patchsetID = cs.GetCurrentPatchsetId()
		}
		for _, ps := range cs.GetPatchsets() {
			if ps.GetId() == info.patchsetID {
				info.changes = ChangesFromPatchset(ps)
				if author := strings.TrimSpace(ps.GetAuthor()); author != "" {
					info.psAuthorSubjectID = author
				}
			}
		}
		if len(info.changes) == 0 && len(event.ChangedPaths) > 0 {
			info.changes = ChangesFromPaths(event.ChangedPaths)
		}
	}
	if len(info.changes) == 0 && len(event.ChangedPaths) > 0 {
		info.changes = ChangesFromPaths(event.ChangedPaths)
	}
	if event.IssueID != "" {
		issue := entities.Issue
		if (issue == nil || issue.GetId() != event.IssueID) && e.stores.Issues != nil {
			var err error
			issue, err = e.stores.Issues.GetIssue(ctx, event.IssueID)
			if err != nil {
				return nil, fmt.Errorf("issue %s: %w", event.IssueID, err)
			}
		}
		if issue != nil {
			if event.Kind == storage.EventIssueLabeled && event.Data != "" {
				var extra struct {
					AddedLabels []string `json:"added_labels"`
				}
				if json.Unmarshal([]byte(event.Data), &extra) == nil && len(extra.AddedLabels) > 0 {
					info.labels = extra.AddedLabels
				}
			}
			if len(info.labels) == 0 {
				info.labels = append([]string(nil), issue.GetLabels()...)
			}
			if info.slice == nil && issue.GetSlice() != nil {
				if entities.Slice != nil && sliceMatchesRef(entities.Slice, issue.GetSlice()) {
					info.slice = entities.Slice
				} else if e.stores.Slices != nil {
					if resolved, serr := e.stores.Slices.Resolve(ctx, issue.GetSlice()); serr == nil {
						info.slice = resolved
					}
				}
			}
		}
	}
	if (info.account == "" || info.slice == nil) && event.SliceID != "" {
		slice := entities.Slice
		if slice == nil || slice.GetId() != event.SliceID {
			var err error
			slice, err = e.stores.Slices.Get(ctx, event.SliceID)
			if err != nil {
				return nil, fmt.Errorf("slice %s: %w", event.SliceID, err)
			}
		}
		if info.account == "" {
			info.account = slice.GetRef().GetAccount()
		}
		if len(info.folders) == 0 {
			info.folders = slice.GetDefinition().GetIncludedPaths()
		}
		if info.slice == nil {
			info.slice = slice
		}
	}
	if info.slice != nil {
		if info.account == "" {
			info.account = info.slice.GetRef().GetAccount()
		}
		if len(info.folders) == 0 {
			info.folders = info.slice.GetDefinition().GetIncludedPaths()
		}
		if ref := info.slice.GetRef(); ref != nil && ref.GetAccount() != "" && ref.GetSlice() != "" {
			info.sliceFullName = ref.GetAccount() + "/" + ref.GetSlice()
		}
	}
	if info.account == "" && len(info.changes) > 0 {
		for _, c := range info.changes {
			for _, p := range []string{c.Path, c.OldPath} {
				trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
				if trimmed != "" {
					if slash := strings.IndexByte(trimmed, '/'); slash > 0 {
						info.account = trimmed[:slash]
					} else {
						info.account = trimmed
					}
					break
				}
			}
			if info.account != "" {
				break
			}
		}
	}
	if event.Kind == storage.EventSchedule && event.Data != "" {
		var sc scheduleEventData
		if json.Unmarshal([]byte(event.Data), &sc) == nil && sc.Account != "" {
			info.account = sc.Account
			if sc.Folder != "" {
				info.folders = []string{sc.Folder}
			}
			info.onlyAutomationID = sc.AutomationID
		}
	}
	if event.Kind == storage.EventInboundWebhook && event.Data != "" {
		var wh inboundWebhookEventData
		if json.Unmarshal([]byte(event.Data), &wh) == nil && wh.Account != "" {
			info.account = wh.Account
			if wh.Folder != "" {
				info.folders = []string{wh.Folder}
			}
			info.onlyAutomationID = wh.AutomationID
		}
	}
	if event.ActorSubjectID != "" && e.stores.Auth != nil && info.account != "" {
		if info.slice != nil {
			if role, ok, rerr := authz.New(e.stores.Auth).EffectiveRole(ctx, event.ActorSubjectID, info.slice); rerr == nil && ok {
				info.actorRole = role
			}
		} else if role, rerr := e.stores.Auth.AccountRole(ctx, event.ActorSubjectID, info.account); rerr == nil {
			info.actorRole = role
		}
	}
	if event.Kind == storage.EventChangesetMirrored && event.Data != "" {
		var m mirrorPayload
		if err := json.Unmarshal([]byte(event.Data), &m); err == nil && (m.GitSHA != "" || m.Ref != "" || m.RemoteURL != "") {
			info.mirror = &m
		}
	}
	if info.ref == "" {
		if info.slice != nil && e.stores.Auth != nil {
			resolved, rerr := storage.ResolveSliceDefaultTargetRef(ctx, e.stores.Auth, info.slice)
			if rerr != nil {
				return nil, fmt.Errorf("resolve slice target ref: %w", rerr)
			}
			info.ref = resolved
		} else if info.account != "" && e.stores.Auth != nil {
			resolved, rerr := storage.ResolveAccountTargetRef(ctx, e.stores.Auth, info.account)
			if rerr != nil {
				return nil, fmt.Errorf("resolve account target ref for %s: %w", info.account, rerr)
			}
			info.ref = resolved
		}
		if info.ref == "" {
			info.ref = DefaultRef
		}
	}
	if info.account == "" {
		return nil, nil
	}
	return info, nil
}

// headTree is the root tree and commit at the head of a ref.
func (e *Engine) headTree(ctx context.Context, ref string) (string, string, error) {
	head, err := e.stores.Repository.GetRef(ctx, ref)
	if err != nil {
		return "", "", fmt.Errorf("ref %s: %w", ref, err)
	}
	tree, err := e.stores.Repository.RootTreeForCommit(ctx, head.GetCommitId())
	if err != nil {
		return "", "", fmt.Errorf("tree of %s: %w", head.GetCommitId(), err)
	}
	return tree, head.GetCommitId(), nil
}

// FanOut creates the runs an event sets off. A landed changeset is also a
// push. It is safe to repeat: a trigger runs at most once per event.
func (e *Engine) FanOut(ctx context.Context, event storage.Event, entities storage.EventEntities, envelope []byte) error {
	if event.Kind == storage.EventCheckRunCompleted && event.CheckRunID != "" {
		// A check a run reported or launched finished: the run may be done.
		check := entities.CheckRun
		if (check == nil || check.GetId() != event.CheckRunID) && e.stores.Checks != nil {
			var err error
			check, err = e.stores.Checks.GetCheckRun(ctx, event.CheckRunID)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
		}
		if check != nil && check.GetAutomationRunId() != "" {
			e.FinishIfDone(ctx, check.GetAutomationRunId())
		}
	}
	if err := e.fanOut(ctx, event, entities, envelope); err != nil {
		slog.WarnContext(ctx, "trigger fan-out", "event", event.ID, "kind", event.Kind, "error", err)
		return err
	}
	return nil
}

func (e *Engine) fanOut(ctx context.Context, event storage.Event, entities storage.EventEntities, envelope []byte) error {
	for _, p := range event.ChangedPaths {
		if IsConfigPath(p) {
			// A triggers/config file landed: stop trusting a cached "none".
			e.mu.Lock()
			e.filesCached = time.Time{}
			e.mu.Unlock()
			break
		}
	}
	depth, parentAutomation := 0, ""
	runID, ok := strings.CutPrefix(event.ActorSubjectID, ActorPrefix)
	if !ok {
		runID, ok = strings.CutPrefix(event.ActorSubjectID, legacyActorPrefix)
	}
	if ok {
		parent, err := e.stores.Automations.GetAutomationRun(ctx, runID)
		if err == nil {
			var spec RunSpec
			_ = json.Unmarshal(parent.Spec, &spec)
			depth, parentAutomation = spec.Depth+1, parent.Account+":"+parent.AutomationID
		}
	}
	if depth > MaxDepth {
		return nil
	}
	info, err := e.describe(ctx, event, entities)
	if err != nil || info == nil {
		return err
	}
	if isDraftChangesetEvent(event.Kind) &&
		!strings.HasPrefix(event.ActorSubjectID, ActorPrefix) &&
		!strings.HasPrefix(event.ActorSubjectID, legacyActorPrefix) &&
		e.stores.Auth != nil &&
		info.slice != nil {
		actor := strings.TrimSpace(event.ActorSubjectID)
		if actor == "" {
			actor = info.psAuthorSubjectID
		}
		allowed, err := authz.New(e.stores.Auth).AllowsPublicSliceAutoCompute(ctx, actor, info.authorSubjectID, info.slice)
		if (err != nil || !allowed) && e.stores.Checks != nil && info.changesetID != "" && info.patchsetID != "" {
			if _, aerr := e.stores.Checks.GetPatchsetCIAllowance(ctx, info.changesetID, info.patchsetID); aerr == nil {
				allowed, err = true, nil
			}
		}
		if err != nil || !allowed {
			slog.InfoContext(ctx, "skipping automation fan-out for external public-slice proposer",
				"event", event.ID, "kind", event.Kind, "changeset_id", info.changesetID, "actor", actor, "error", err)
			return nil
		}
	}
	kinds := []string{event.Kind}
	if event.Kind == storage.EventChangesetSubmitted {
		kinds = append(kinds, EventPush)
	}
	for _, kind := range kinds {
		treeID, defCommit, pinnedCommit, err := e.eventDefinitionTree(ctx, info, kind)
		if err != nil {
			return err
		}
		eventID := event.ID
		if kind == EventPush {
			eventID = event.ID + ".push"
		}
		bindingsEnabled := e.SliceWorkflowBindingsEnabled()
		var (
			extraFolders      []string
			resolveBoundSlice func(context.Context, string) (BoundSliceScope, bool, error)
			candidateSliceIDs map[string]bool
		)
		if bindingsEnabled && info.onlyAutomationID == "" {
			extraFolders, resolveBoundSlice, candidateSliceIDs, err = e.discoverBoundSliceCandidates(ctx, event, info, kind, treeID, defCommit)
			if err != nil {
				return err
			}
		}
		ev := Event{
			Kind:                kind,
			Account:             info.account,
			Ref:                 info.ref,
			Changes:             info.changes,
			Folders:             info.folders,
			ExtraFolders:        extraFolders,
			ResolveBoundSlice:   resolveBoundSlice,
			CandidateSliceIDs:   candidateSliceIDs,
			EnableSliceBindings: bindingsEnabled,
			Only:                info.onlyAutomationID,
			Labels:              info.labels,
			SliceFullName:       info.sliceFullName,
			ActorRole:           info.actorRole,
		}
		matches, problems, err := Resolve(ctx, e.opts.Tree, treeID, ev)
		if err != nil {
			return err
		}
		var runs []storage.AutomationRun
		for _, problem := range problems {
			autoID := ID("/"+info.account, problem.Folder, FileName)
			if problem.Name != "" {
				autoID = ID("/"+info.account, problem.Folder, problem.Name)
			}
			runs = append(runs, storage.AutomationRun{
				Account: info.account, AutomationID: autoID,
				Folder: problem.Folder, Action: "", EventID: eventID, EventKind: kind,
				ChangesetID: info.changesetID, PatchsetID: info.patchsetID, CommitID: info.commitID,
				TargetRef: info.ref, DefinitionCommitID: defCommit, PinnedCommitID: pinnedCommit,
				Status: storage.AutomationRunErrored,
				Error:  problem.Message, Spec: []byte("{}"), Payload: envelope,
			})
		}
		var collapseIdx []int
		for _, m := range matches {
			if info.account+":"+m.ID == parentAutomation {
				continue // an automation never sets itself off
			}
			run, err := e.newRun(ctx, info, m, kind, eventID, defCommit, treeID, pinnedCommit, envelope, depth, event.ActorSubjectID, "", "", nil)
			if err != nil {
				runs = append(runs, storage.AutomationRun{
					Account: info.account, AutomationID: m.ID, Folder: m.Folder, Action: m.Automation.Action.Kind,
					EventID: eventID, EventKind: kind,
					ChangesetID: info.changesetID, PatchsetID: info.patchsetID, CommitID: info.commitID,
					TargetRef: info.ref, DefinitionCommitID: defCommit, PinnedCommitID: pinnedCommit,
					Status: storage.AutomationRunErrored,
					Error:  err.Error(), Spec: []byte("{}"), Payload: envelope,
				})
				continue
			}
			if m.Automation.Concurrency == ConcurrencyCancelSuperseded && info.changesetID != "" {
				e.cancelSuperseded(ctx, info.account, m.ID, info.changesetID, info.patchsetID)
			}
			if m.Automation.Concurrency == ConcurrencyCollapseQueued {
				collapseIdx = append(collapseIdx, len(runs))
			}
			runs = append(runs, run)
		}
		created, err := e.stores.Automations.CreateAutomationRuns(ctx, runs)
		if err != nil {
			return err
		}
		for _, cr := range created {
			e.EnsureProjectedChecks(ctx, cr)
			e.notifyRunnerJobQueued(ctx, cr)
		}
		if len(collapseIdx) > 0 && len(created) > 0 {
			collapseByKey := make(map[string]struct{}, len(collapseIdx))
			for _, idx := range collapseIdx {
				collapseByKey[runs[idx].AutomationID] = struct{}{}
			}
			for _, cr := range created {
				if _, ok := collapseByKey[cr.AutomationID]; ok {
					e.collapseQueued(ctx, cr.Account, cr.AutomationID, cr.ConcurrencyGroup, cr.ID)
				}
			}
		}
	}
	return nil
}

// eventDefinitionTree chooses the authoritative definition tree and pinned
// commit for an event kind. Landed push/tag/submitted events pin both workflow
// definitions and executable content consistently to info.commitID so a later
// commit advancing the ref head cannot skew definition vs checkout content.
// Draft changeset events continue to read policy from the landed ref head.
func (e *Engine) eventDefinitionTree(ctx context.Context, info *eventInfo, kind string) (treeID, defCommit, pinnedCommit string, err error) {
	if (kind == EventPush || kind == EventTagCreated || kind == EventChangesetSubmitted) &&
		strings.TrimSpace(info.commitID) != "" && e.stores.Repository != nil {
		if eventTree, terr := e.stores.Repository.RootTreeForCommit(ctx, info.commitID); terr == nil && eventTree != "" {
			return eventTree, info.commitID, info.commitID, nil
		} else if terr != nil && !errors.Is(terr, storage.ErrNotFound) {
			return "", "", "", fmt.Errorf("tree of %s: %w", info.commitID, terr)
		}
	}
	treeID, headCommit, err := e.headTree(ctx, info.ref)
	if err != nil {
		return "", "", "", err
	}
	pinnedCommit = strings.TrimSpace(info.commitID)
	if pinnedCommit == "" {
		pinnedCommit = headCommit
	}
	return treeID, headCommit, pinnedCommit, nil
}

func (e *Engine) isCatalogProjectionCurrent(ctx context.Context, ref, defCommit string) bool {
	if e == nil || e.stores.Projectors == nil || strings.TrimSpace(defCommit) == "" {
		return false
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = DefaultRef
	}
	cp, err := e.stores.Projectors.GetProjectorCheckpoint(ctx, TriggerProjectorName, targetRef)
	if err != nil || cp == nil {
		return false
	}
	return cp.SchemaVersion >= TriggerProjectorVersion &&
		strings.TrimSpace(cp.LastError) == "" &&
		strings.TrimSpace(cp.LastCommitID) == strings.TrimSpace(defCommit)
}

// discoverBoundSliceCandidates finds covering slices (via primary-read
// SliceStore.CoveringIDsByPath) and off-spine defining folders for slice-bound
// workflows, falling back to authoritative VFS config discovery whenever the
// TriggerProjector catalog lags or is behind defCommit.
func (e *Engine) discoverBoundSliceCandidates(
	ctx context.Context,
	event storage.Event,
	info *eventInfo,
	kind, defTreeID, defCommit string,
) (extraFolders []string, resolveBoundSlice func(context.Context, string) (BoundSliceScope, bool, error), candidateSliceIDs map[string]bool, err error) {
	if e == nil || e.stores.Slices == nil || info == nil || strings.TrimSpace(info.account) == "" {
		return nil, nil, nil, nil
	}
	pctx := storage.WithPrimaryRead(ctx)
	candidateSliceIDs = map[string]bool{}

	var pathInputs []string
	seenPath := map[string]struct{}{}
	addPath := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, dup := seenPath[p]; dup {
			return
		}
		seenPath[p] = struct{}{}
		pathInputs = append(pathInputs, p)
	}
	for _, c := range info.changes {
		addPath(c.Path)
		addPath(c.OldPath)
	}
	if len(pathInputs) == 0 {
		for _, p := range event.ChangedPaths {
			addPath(p)
		}
	}
	if len(pathInputs) > 0 {
		covering, cerr := e.stores.Slices.CoveringIDsByPath(pctx, pathInputs)
		if cerr != nil {
			return nil, nil, nil, fmt.Errorf("covering slices for changed paths: %w", cerr)
		}
		for _, ids := range covering {
			for _, id := range ids {
				if id = strings.TrimSpace(id); id != "" {
					candidateSliceIDs[id] = true
				}
			}
		}
	} else {
		if info.slice != nil && strings.TrimSpace(info.slice.GetId()) != "" {
			candidateSliceIDs[strings.TrimSpace(info.slice.GetId())] = true
		}
		if len(info.folders) > 0 {
			covering, cerr := e.stores.Slices.CoveringIDsByPath(pctx, info.folders)
			if cerr != nil {
				return nil, nil, nil, fmt.Errorf("covering slices for event folders: %w", cerr)
			}
			for _, ids := range covering {
				for _, id := range ids {
					if id = strings.TrimSpace(id); id != "" {
						candidateSliceIDs[id] = true
					}
				}
			}
		}
	}
	if len(candidateSliceIDs) == 0 {
		return nil, nil, nil, nil
	}

	sliceIDs := make([]string, 0, len(candidateSliceIDs))
	for id := range candidateSliceIDs {
		sliceIDs = append(sliceIDs, id)
	}
	sort.Strings(sliceIDs)

	seenFolder := map[string]struct{}{}
	addExtraFolder := func(folder string) {
		folder = strings.TrimRight(strings.TrimSpace(folder), "/")
		if folder == "" {
			return
		}
		if _, dup := seenFolder[folder]; dup {
			return
		}
		seenFolder[folder] = struct{}{}
		extraFolders = append(extraFolders, folder)
	}

	if e.stores.Automations != nil {
		defs, lerr := e.stores.Automations.ListAutomationDefinitions(ctx, storage.AutomationDefinitionFilter{
			Account:        info.account,
			TargetSliceIDs: sliceIDs,
			Trigger:        kind,
			Limit:          1000,
		})
		if lerr != nil {
			return nil, nil, nil, fmt.Errorf("list slice-bound definitions: %w", lerr)
		}
		for _, def := range defs {
			addExtraFolder(def.Folder)
		}
	}

	// Include any folder whose config/workflow file changed in this event.
	for _, p := range pathInputs {
		if IsConfigPath(p) {
			addExtraFolder(gitslicecfg.ConfigDir(p, gitslicecfg.UnifiedConfigName))
		}
	}

	// Authoritative VFS fallback whenever the catalog projector lags or is behind
	// defCommit so newly added or recently removed off-spine bound workflows are
	// never silently skipped.
	if !e.isCatalogProjectionCurrent(ctx, info.ref, defCommit) && e.stores.Repository != nil && defTreeID != "" {
		accountRoot := "/" + strings.Trim(strings.TrimSpace(info.account), "/")
		entries, terr := e.stores.Repository.ListTreeAtTree(ctx, defTreeID, accountRoot)
		if terr != nil && !errors.Is(terr, storage.ErrNotFound) {
			return nil, nil, nil, fmt.Errorf("fallback scan config folders at %s: %w", defCommit, terr)
		}
		for _, entry := range entries {
			if entry.Kind == "tree" || entry.Kind == "dir" || entry.Kind == "directory" {
				continue
			}
			if IsConfigPath(entry.Path) {
				addExtraFolder(gitslicecfg.ConfigDir(entry.Path, gitslicecfg.UnifiedConfigName))
			}
		}
	}

	sort.Strings(extraFolders)

	// Lazily resolve target slice scopes only for workflows that actually declare
	// slice:, reusing preloaded info.slice when it matches so events without
	// slice-bound workflows incur zero extra Slices.Get/Resolve reads.
	resolvedCache := map[string]struct {
		scope BoundSliceScope
		ok    bool
	}{}
	if info.slice != nil && info.slice.GetRef() != nil && !info.slice.GetArchived() &&
		strings.EqualFold(strings.TrimSpace(info.slice.GetRef().GetAccount()), strings.TrimSpace(info.account)) {
		if prefixes, perr := NormalizeSliceCheckoutPrefixes(info.account, info.slice.GetDefinition().GetIncludedPaths()); perr == nil {
			handle := model.FormatSliceRef(info.slice.GetRef().GetAccount(), info.slice.GetRef().GetSlice())
			sc := BoundSliceScope{
				SliceID:          info.slice.GetId(),
				Handle:           handle,
				Version:          info.slice.GetDefinition().GetVersion(),
				CheckoutPrefixes: prefixes,
			}
			entry := struct {
				scope BoundSliceScope
				ok    bool
			}{scope: sc, ok: true}
			resolvedCache[strings.ToLower(handle)] = entry
			for _, alias := range info.slice.GetFormerNames() {
				if alias = strings.TrimSpace(alias); alias != "" {
					resolvedCache[strings.ToLower(model.FormatSliceRef(info.slice.GetRef().GetAccount(), alias))] = entry
				}
			}
		}
	}
	resolveBoundSlice = func(rctx context.Context, rawSlice string) (BoundSliceScope, bool, error) {
		key := strings.ToLower(strings.TrimSpace(rawSlice))
		if key == "" {
			return BoundSliceScope{}, false, nil
		}
		if cached, exists := resolvedCache[key]; exists {
			return cached.scope, cached.ok, nil
		}
		acct, slug, ok := model.SplitSliceHandle(rawSlice)
		if !ok || !strings.EqualFold(acct, strings.TrimSpace(info.account)) {
			resolvedCache[key] = struct {
				scope BoundSliceScope
				ok    bool
			}{}
			return BoundSliceScope{}, false, nil
		}
		sl, serr := e.stores.Slices.Resolve(storage.WithPrimaryRead(rctx), &corev1.SliceRef{Account: acct, Slice: slug})
		if errors.Is(serr, storage.ErrNotFound) || sl == nil || sl.GetRef() == nil {
			resolvedCache[key] = struct {
				scope BoundSliceScope
				ok    bool
			}{}
			return BoundSliceScope{}, false, nil
		}
		if serr != nil {
			return BoundSliceScope{}, false, fmt.Errorf("resolve bound slice %s: %w", rawSlice, serr)
		}
		if sl.GetArchived() || !strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), strings.TrimSpace(info.account)) {
			resolvedCache[key] = struct {
				scope BoundSliceScope
				ok    bool
			}{}
			return BoundSliceScope{}, false, nil
		}
		prefixes, perr := NormalizeSliceCheckoutPrefixes(info.account, sl.GetDefinition().GetIncludedPaths())
		if perr != nil {
			resolvedCache[key] = struct {
				scope BoundSliceScope
				ok    bool
			}{}
			return BoundSliceScope{}, false, nil
		}
		handle := model.FormatSliceRef(sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
		sc := BoundSliceScope{
			SliceID:          sl.GetId(),
			Handle:           handle,
			Version:          sl.GetDefinition().GetVersion(),
			CheckoutPrefixes: prefixes,
		}
		entry := struct {
			scope BoundSliceScope
			ok    bool
		}{scope: sc, ok: true}
		resolvedCache[key] = entry
		resolvedCache[strings.ToLower(handle)] = entry
		for _, alias := range sl.GetFormerNames() {
			if alias = strings.TrimSpace(alias); alias != "" {
				resolvedCache[strings.ToLower(model.FormatSliceRef(sl.GetRef().GetAccount(), alias))] = entry
			}
		}
		return sc, true, nil
	}

	return extraFolders, resolveBoundSlice, candidateSliceIDs, nil
}

// newRun builds a queued run of a matched automation, with its payload: the
// event payload plus the automation, the changes it matched, the commit its
// definition was read from, and how deep in a chain of automations it is.
func (e *Engine) newRun(ctx context.Context, info *eventInfo, m Match, kind, eventID, headCommit, headTreeID, pinnedCommit string, envelope []byte, depth int, actor, triggeredBy, triggeredByKind string, inputs map[string]string) (storage.AutomationRun, error) {
	templateID, templateFolder, templateCommitID, templateTreeID := "", "", "", ""
	callerTree := m.DefinitionTree
	if callerTree == "" {
		callerTree = headTreeID
	}
	if m.Automation.Action.Kind == ActionUses && m.Automation.Action.Uses != nil {
		ref, err := ParseUsesRef(m.Automation.Action.Uses.Ref)
		if err != nil {
			return storage.AutomationRun{}, err
		}
		loaded, err := ResolveTemplate(ctx, e.opts.Tree, e.templates, info.account, headCommit, callerTree, ref)
		if err != nil {
			return storage.AutomationRun{}, err
		}
		bound, err := BindTemplate(m.Automation, info.account, loaded, inputs, nil)
		if err != nil {
			return storage.AutomationRun{}, err
		}
		m.Automation = bound.Automation
		inputs = bound.Inputs
		templateID = bound.TemplateID
		templateFolder = bound.TemplateFolder
		templateCommitID = bound.TemplateCommitID
		templateTreeID = bound.TemplateTreeID
	}
	var sliceBinding *CompiledSliceBinding
	if strings.TrimSpace(m.Automation.Slice) != "" {
		if !e.SliceWorkflowBindingsEnabled() {
			return storage.AutomationRun{}, fmt.Errorf("automation %q declares slice %q, but slice-bound workflows are disabled (GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS=0): %w",
				m.ID, m.Automation.Slice, storage.ErrConflict)
		}
		effectivePinned := strings.TrimSpace(pinnedCommit)
		if effectivePinned == "" {
			effectivePinned = strings.TrimSpace(info.commitID)
		}
		if effectivePinned == "" {
			effectivePinned = headCommit
		}
		binding, err := e.CompileSliceBinding(ctx, info.account, m.Folder, headCommit, callerTree, effectivePinned, m.Automation, info.changesetID != "")
		if err != nil {
			return storage.AutomationRun{}, err
		}
		if err := e.CheckSliceBindingGrant(ctx, info.account, m.ID, m.Folder, binding); err != nil {
			return storage.AutomationRun{}, err
		}
		sliceBinding = binding
	}
	return e.newRunWithResolvedTemplate(
		info, m, kind, eventID, headCommit, envelope, depth,
		actor, triggeredBy, triggeredByKind, inputs,
		templateID, templateFolder, templateCommitID, templateTreeID,
		m.DefinitionTree != "", "", "",
		sliceBinding,
	)
}

func (e *Engine) newRunWithResolvedTemplate(
	info *eventInfo,
	m Match,
	kind, eventID, headCommit string,
	envelope []byte,
	depth int,
	actor, triggeredBy, triggeredByKind string,
	inputs map[string]string,
	templateID, templateFolder, templateCommitID, templateTreeID string,
	isPreview bool,
	previewChangesetID, previewPatchsetID string,
	sliceBinding *CompiledSliceBinding,
) (storage.AutomationRun, error) {
	payload := map[string]any{}
	if len(envelope) > 0 {
		if err := json.Unmarshal(envelope, &payload); err != nil {
			return storage.AutomationRun{}, err
		}
	}
	payload["id"] = eventID
	payload["event"] = kind
	meta := map[string]string{"id": m.ID, "name": m.Name, "folder": m.Folder}
	if m.ConfigFile != "" {
		meta["config_file"] = m.ConfigFile
	}
	payload["automation"] = meta
	payload["trigger"] = meta
	changes := m.Changes
	if changes == nil {
		changes = []Change{}
	}
	payload["changes"] = changes
	payload["definition_commit"] = headCommit
	if isPreview {
		payload["preview"] = true
	}
	if templateID != "" {
		payload["template"] = map[string]string{"id": templateID, "folder": templateFolder, "commit": templateCommitID}
	}
	sender, _ := payload["sender"].(map[string]any)
	if sender == nil {
		sender = map[string]any{}
	}
	sender["kind"] = "user"
	if triggeredByKind != "" {
		sender["kind"] = triggeredByKind
	}
	if strings.HasPrefix(actor, ActorPrefix) {
		sender["kind"] = "automation"
	}
	if actor != "" {
		sender["subject_id"] = actor
	}
	sender["depth"] = depth
	payload["sender"] = sender
	if inputs != nil {
		payload["inputs"] = inputs
	}
	if info.mirror != nil {
		if _, exists := payload["mirror"]; !exists {
			payload["mirror"] = info.mirror
		}
	}
	if sliceBinding != nil {
		payload["target_slice"] = map[string]any{
			"id":                  sliceBinding.TriggerSliceID,
			"handle":              sliceBinding.TriggerSliceHandle,
			"version":             sliceBinding.TriggerSliceVersion,
			"checkout_prefixes":   sliceBinding.CheckoutPrefixes,
			"checkout_scope_hash": sliceBinding.CheckoutScopeHash,
			"pinned_commit_id":    sliceBinding.PinnedCommitID,
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return storage.AutomationRun{}, err
	}
	spec, err := json.Marshal(RunSpec{
		Name:               m.Name,
		Automation:         m.Automation,
		Depth:              depth,
		Inputs:             inputs,
		ConfigFile:         m.ConfigFile,
		IsPreview:          isPreview,
		PreviewChangesetID: previewChangesetID,
		PreviewPatchsetID:  previewPatchsetID,
		DefinitionTree:     m.DefinitionTree,
		TemplateID:         templateID,
		TemplateFolder:     templateFolder,
		TemplateCommitID:   templateCommitID,
		TemplateTreeID:     templateTreeID,
		SliceBinding:       sliceBinding,
	})
	if err != nil {
		return storage.AutomationRun{}, err
	}
	maxAttempts := 1 + m.Automation.Retry
	switch m.Automation.Action.Kind {
	case ActionHTTP:
		maxAttempts = len(outbound.DefaultRetryDelays) + 1
	case ActionSteps:
		maxAttempts = 1
	}
	runsOn := ""
	runStatus := storage.AutomationRunQueued
	runErr := ""
	switch m.Automation.Action.Kind {
	case ActionBash:
		runsOn = m.Automation.Action.Bash.RunsOnKey()
	case ActionAgent:
		if m.Automation.Action.Agent != nil {
			runsOn = m.Automation.Action.Agent.RunsOnKey()
			if runStatus == storage.AutomationRunQueued &&
				!m.Automation.Action.Agent.AllowUntrustedEvent &&
				kind != EventManual && kind != EventSchedule && kind != EventInboundWebhook &&
				!strings.HasPrefix(actor, ActorPrefix) && !strings.HasPrefix(actor, legacyActorPrefix) &&
				info.actorRole != "owner" && info.actorRole != "admin" && info.actorRole != "writer" {
				runStatus = storage.AutomationRunCanceled
				runErr = "untrusted trigger requires writer or admin approval (rerun as writer/admin to execute)"
			}
		}
	}
	concurrencyGroup := renderConcurrencyGroup(m.Automation.ConcurrencyGroup, payload)
	var (
		targetSliceID      string
		targetSliceHandle  string
		targetSliceVersion int64
		checkoutPrefixes   []string
		checkoutScopeHash  string
		pinnedCommitID     = strings.TrimSpace(info.commitID)
	)
	if pinnedCommitID == "" {
		pinnedCommitID = headCommit
	}
	if sliceBinding != nil {
		targetSliceID = sliceBinding.TriggerSliceID
		targetSliceHandle = sliceBinding.TriggerSliceHandle
		targetSliceVersion = sliceBinding.TriggerSliceVersion
		checkoutPrefixes = append([]string(nil), sliceBinding.CheckoutPrefixes...)
		checkoutScopeHash = sliceBinding.CheckoutScopeHash
		if sliceBinding.PinnedCommitID != "" {
			pinnedCommitID = sliceBinding.PinnedCommitID
		}
	}
	return storage.AutomationRun{
		Account: info.account, AutomationID: m.ID, Folder: m.Folder, Action: m.Automation.Action.Kind,
		EventID: eventID, EventKind: kind, TriggeredBy: triggeredBy, TriggeredByKind: triggeredByKind,
		ChangesetID: info.changesetID, PatchsetID: info.patchsetID,
		CommitID: info.commitID, TargetRef: info.ref, DefinitionCommitID: headCommit,
		ConfigFile: m.ConfigFile,
		IsPreview:  isPreview, PreviewChangesetID: previewChangesetID, PreviewPatchsetID: previewPatchsetID,
		TargetSliceID: targetSliceID, TargetSliceHandle: targetSliceHandle, TargetSliceVersion: targetSliceVersion,
		CheckoutPrefixes: checkoutPrefixes, CheckoutScopeHash: checkoutScopeHash, PinnedCommitID: pinnedCommitID,
		TemplateID: templateID, TemplateCommitID: templateCommitID,
		ConcurrencyGroup: concurrencyGroup,
		RunsOn:           runsOn,
		Spec:             spec, Payload: body, Status: runStatus, Error: runErr, MaxAttempts: maxAttempts,
	}, nil
}

func (e *Engine) cancelSuperseded(ctx context.Context, account, triggerID, changesetID, patchsetID string) {
	open, err := e.stores.Automations.OpenAutomationRuns(ctx, account, triggerID, changesetID)
	if err != nil {
		return
	}
	for _, run := range open {
		if run.PatchsetID != patchsetID {
			e.Cancel(ctx, run, "superseded by a newer patchset")
		}
	}
}

// collapseQueued cancels older queued runs of the same automation (so a newer
// push coalesces waiting deploys of that automation without dropping distinct
// automations that merely share a concurrency group to serialize execution),
// leaving any running or waiting run untouched so an in-flight deploy finishes
// cleanly. When supersededByRunID is non-empty, that run is preserved and named
// in each canceled run's reason so callers can follow the coalesced run directly.
func (e *Engine) collapseQueued(ctx context.Context, account, triggerID, concurrencyGroup, supersededByRunID string) {
	open, err := e.stores.Automations.OpenAutomationRuns(ctx, account, triggerID, "")
	if err != nil {
		return
	}
	var superseded *storage.AutomationRun
	if supersededByRunID != "" {
		for i := range open {
			if open[i].ID == supersededByRunID {
				superseded = &open[i]
				break
			}
		}
		// Never let an already-canceled or terminal run supersede another run.
		if superseded == nil || (superseded.Status != storage.AutomationRunQueued && superseded.Status != storage.AutomationRunRunning) {
			return
		}
	}
	reason := "superseded by a newer queued run"
	if supersededByRunID != "" {
		reason = "superseded by newer queued run " + supersededByRunID
	}
	for _, run := range open {
		if run.Status != storage.AutomationRunQueued || run.AutomationID != triggerID {
			continue
		}
		if concurrencyGroup != "" && run.ConcurrencyGroup != concurrencyGroup {
			continue
		}
		if supersededByRunID != "" && run.ID == supersededByRunID {
			continue
		}
		if superseded != nil && !superseded.CreatedAt.IsZero() && run.CreatedAt.After(superseded.CreatedAt) {
			continue
		}
		updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunQueued}, storage.AutomationRunUpdate{
			Status: storage.AutomationRunCanceled,
			Error:  reason,
		})
		if err != nil {
			continue
		}
		e.CloseChecks(ctx, *updated, "canceled", reason)
	}
}

// Cancel ends an unfinished run and the checks it left open.
func (e *Engine) Cancel(ctx context.Context, run storage.AutomationRun, reason string) (*storage.AutomationRun, error) {
	updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, storage.AutomationRunOpen, storage.AutomationRunUpdate{Status: storage.AutomationRunCanceled, Error: reason})
	if err != nil {
		return nil, err
	}
	e.CloseChecks(ctx, *updated, "canceled", reason)
	if updated.Action == ActionBash && updated.RunsOn == "" && e.DispatchConfigured() {
		go e.postCancel(updated.ID)
	}
	if updated.RunsOn != "" && e.onRunnerJobCanceled != nil {
		e.onRunnerJobCanceled(ctx, *updated, reason)
	}
	if updated.Action == ActionSteps {
		e.cancelPipelineChildren(ctx, updated.ID, reason)
	}
	e.OnRunFinished(ctx, *updated)
	return updated, nil
}

// Drain settles expired runs, recovers waiting pipelines, sends due http
// actions, posts due worker and bash runs to the dispatcher, and prunes old
// runs hourly. Cron schedule claiming runs on its own dedicated lifecycle-
// managed ticker loop so idle-sleep gating never starves scheduled runs.
func (e *Engine) Drain(ctx context.Context) {
	e.settleExpired(ctx)
	e.recoverWaitingPipelines(ctx)
	due, err := e.stores.Automations.ClaimDueAutomationRuns(ctx, dueBatch, postHold)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("claim due trigger runs", "error", err)
		}
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, sendWorkers)
	for _, run := range due {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() {
				<-sem
				wg.Done()
			}()
			e.dispatchRun(ctx, run)
		}()
	}
	wg.Wait()
	e.mu.Lock()
	prune := time.Since(e.lastPrune) > pruneInterval
	if prune {
		e.lastPrune = time.Now()
	}
	e.mu.Unlock()
	if prune {
		if err := e.stores.Automations.PruneAutomationRuns(ctx, time.Now().Add(-historyKeep)); err != nil && ctx.Err() == nil {
			slog.Warn("prune trigger runs", "error", err)
		}
	}
}

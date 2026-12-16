package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/checks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

const runnerPresenceRefreshInterval = 30 * time.Second

type runnerClaimMetadata struct {
	OS                string   `json:"os,omitempty"`
	Arch              string   `json:"arch,omitempty"`
	OSVersion         string   `json:"os_version,omitempty"`
	CPUCores          int32    `json:"cpu_cores,omitempty"`
	CPUModel          string   `json:"cpu_model,omitempty"`
	MemoryBytes       int64    `json:"memory_bytes,omitempty"`
	DiskFreeBytes     int64    `json:"disk_free_bytes,omitempty"`
	ContainerRuntimes []string `json:"container_runtimes,omitempty"`
	AllowHostExec     bool     `json:"allow_host_exec,omitempty"`
	CheckConcurrency  int32    `json:"check_concurrency,omitempty"`
	Labels            []string `json:"labels,omitempty"`
	Hostname          string   `json:"hostname,omitempty"`
	UptimeSeconds     int64    `json:"uptime_seconds,omitempty"`
	AgentHarnesses    []string `json:"agent_harnesses,omitempty"`
	AgentSandbox      string   `json:"agent_sandbox,omitempty"`
}

type runnerClaimRequest struct {
	Account        string               `json:"account"`
	DaemonID       string               `json:"daemon_id,omitempty"`
	Name           string               `json:"name,omitempty"`
	Version        string               `json:"version,omitempty"`
	Label          string               `json:"label,omitempty"`
	Labels         []string             `json:"labels,omitempty"`
	AgentHarnesses []string             `json:"agent_harnesses,omitempty"`
	AgentSandbox   string               `json:"agent_sandbox,omitempty"`
	Metadata       *runnerClaimMetadata `json:"metadata,omitempty"`
}

// RunnerJob is the payload returned to an automation agent when it claims a
// queued runs_on automation run via POST /automation-runner/claim.
type RunnerJob struct {
	RunID              string                    `json:"run_id"`
	RunToken           string                    `json:"run_token"`
	Action             string                    `json:"action,omitempty"`
	Account            string                    `json:"account"`
	AutomationID       string                    `json:"automation_id"`
	Folder             string                    `json:"folder"`
	EventKind          string                    `json:"event_kind"`
	CommitID           string                    `json:"commit_id,omitempty"`
	DefinitionCommitID string                    `json:"definition_commit_id,omitempty"`
	TargetRef          string                    `json:"target_ref,omitempty"`
	EventJSON          string                    `json:"event_json"`
	Script             string                    `json:"script,omitempty"`
	Checkout           string                    `json:"checkout,omitempty"`
	WorkingDir         string                    `json:"working_dir,omitempty"`
	Env                map[string]string         `json:"env,omitempty"`
	Secrets            map[string]string         `json:"secrets,omitempty"`
	Inputs             map[string]string         `json:"inputs,omitempty"`
	TimeoutMs          int64                     `json:"timeout_ms"`
	Caches             []ResolvedBashCache       `json:"caches,omitempty"`
	Image              string                    `json:"image,omitempty"`
	Build              *checks.Build             `json:"build,omitempty"`
	Setup              []string                  `json:"setup,omitempty"`
	Services           map[string]checks.Service `json:"services,omitempty"`
	Memory             string                    `json:"memory,omitempty"`
	CPUs               string                    `json:"cpus,omitempty"`
	AllowNetwork       bool                      `json:"allow_network,omitempty"`
	Agent              *RunnerAgentSpec          `json:"agent,omitempty"`
}

type runnerCallerIdentity struct {
	subjectID        string
	username         string
	verifiedDaemonID string
	hasAccountDaemon bool
	isAdmin          bool
	hasAccountAccess bool
	labels           map[string]bool
	trustedLabels    map[string]bool
	groupCache       map[string]bool
}

func (s *AutomationRunService) resolveRunnerCaller(ctx context.Context, account, subjectID string, req runnerClaimRequest) (*runnerCallerIdentity, error) {
	isAdmin, err := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin)
	if err != nil {
		return nil, err
	}
	verifiedDaemonID := ""
	hasAccountDaemon := false
	trustedLabels := map[string]bool{}
	addTrusted := func(values ...string) {
		for _, raw := range values {
			if l := strings.ToLower(strings.TrimSpace(raw)); l != "" {
				trustedLabels[l] = true
			}
		}
	}
	labels := map[string]bool{}
	addDeclared := func(values ...string) {
		for _, raw := range values {
			if l := strings.ToLower(strings.TrimSpace(raw)); l != "" {
				labels[l] = true
			}
		}
	}
	if daemonID := strings.TrimSpace(req.DaemonID); daemonID != "" {
		if s.Agents == nil {
			return nil, errors.New("agent daemon lookup is not configured")
		}
		daemon, _, merr := manageableDaemon(ctx, s.Auth, s.Agents, subjectID, daemonID)
		if merr != nil {
			return nil, merr
		}
		verifiedDaemonID = strings.ToLower(daemonID)
		// Only honor server-managed labels from a daemon belonging to this
		// account (never transplant labels from a personal or foreign daemon).
		if strings.EqualFold(strings.TrimSpace(daemon.GetAccount()), account) {
			hasAccountDaemon = true
			addTrusted(daemon.GetLabels()...)
			addTrusted(daemon.GetName(), daemon.GetDisplayName())
		}
		if meta := daemon.GetMetadata(); meta != nil {
			addDeclared(meta.GetOs(), meta.GetArch())
		}
	} else if s.Agents != nil {
		// Load server-managed labels from the standalone runner's daemon record(s)
		// for this account so admin-assigned labels work for least-privilege agents.
		if daemons, derr := s.Agents.ListDaemons(ctx, subjectID); derr == nil {
			reqName := strings.TrimSpace(req.Name)
			for _, d := range daemons {
				if !strings.EqualFold(d.GetAccount(), account) {
					continue
				}
				if reqName != "" && !strings.EqualFold(d.GetName(), reqName) {
					continue
				}
				hasAccountDaemon = true
				addTrusted(d.GetLabels()...)
				addTrusted(d.GetName(), d.GetDisplayName())
				if meta := d.GetMetadata(); meta != nil {
					addDeclared(meta.GetOs(), meta.GetArch())
				}
			}
		}
	}
	if req.Metadata != nil {
		addDeclared(req.Metadata.OS, req.Metadata.Arch)
	}
	addDeclared(req.Label)
	addDeclared(req.Labels...)
	username := strings.ToLower(strings.TrimSpace(newSubjectDirectory(s.Auth).bestEffortUsername(ctx, subjectID)))
	return &runnerCallerIdentity{
		subjectID:        strings.ToLower(strings.TrimSpace(subjectID)),
		username:         username,
		verifiedDaemonID: verifiedDaemonID,
		hasAccountDaemon: hasAccountDaemon,
		isAdmin:          isAdmin,
		labels:           labels,
		trustedLabels:    trustedLabels,
		groupCache:       map[string]bool{},
	}, nil
}

// matchesRunsOn reports whether caller is authorized to execute a job whose
// action.bash.runs_on lists targets (agent IDs, @account/group agent groups,
// agent usernames, server-managed daemon labels, or admin-claimed CLI labels).
// An empty target list matches any runner with account access (unlabeled default).
func (s *AutomationRunService) matchesRunsOn(ctx context.Context, caller *runnerCallerIdentity, jobAccount string, targets []string) bool {
	if len(targets) == 0 {
		return caller.hasAccountAccess
	}
	for _, raw := range targets {
		kind, canonical, err := automations.ParseRunsOnTarget(raw)
		if err != nil {
			continue
		}
		switch kind {
		case automations.RunsOnKindAgent:
			if caller.subjectID == canonical {
				return true
			}
			if caller.verifiedDaemonID != "" && caller.verifiedDaemonID == canonical {
				return true
			}
		case automations.RunsOnKindGroup:
			acct, groupName, ok := storage.ParseGroupRef(canonical)
			if !ok || !strings.EqualFold(acct, jobAccount) {
				continue
			}
			if member, cached := caller.groupCache[canonical]; cached {
				if member {
					return true
				}
				continue
			}
			group, gerr := s.Auth.GetGroup(ctx, acct, groupName)
			member := false
			if gerr == nil && group != nil {
				for _, m := range group.Members {
					if strings.EqualFold(strings.TrimSpace(m.SubjectID), caller.subjectID) {
						member = true
						break
					}
				}
			}
			caller.groupCache[canonical] = member
			if member {
				return true
			}
		case automations.RunsOnKindLabel:
			if !caller.hasAccountAccess {
				continue
			}
			if caller.username != "" && caller.username == canonical {
				return true
			}
			if caller.trustedLabels[canonical] {
				return true
			}
			if caller.isAdmin && caller.labels[canonical] {
				return true
			}
		}
	}
	return false
}

// ServeRunnerHTTP handles POST /automation-runner/claim for automation agents
// claiming queued action.bash runs_on jobs targeted at their agent ID, daemon
// ID, @account/group memberships, username, or admin-claimed labels.
func (s *AutomationRunService) ServeRunnerHTTP(w http.ResponseWriter, r *http.Request) {
	if err := s.ready(); err != nil {
		writeArchiveError(w, err)
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, "/automation-runner")
	if r.Method != http.MethodPost || sub != "/claim" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	subjectID, err := requireSubject(r.Context())
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if s.Auth == nil {
		http.Error(w, "auth store is not configured", http.StatusServiceUnavailable)
		return
	}
	var req runnerClaimRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, "expected JSON body {account, daemon_id?, label?, labels?}", http.StatusBadRequest)
		return
	}
	account := strings.TrimSpace(req.Account)
	if account == "" {
		http.Error(w, "account is required", http.StatusBadRequest)
		return
	}
	caller, err := s.resolveRunnerCaller(r.Context(), account, subjectID, req)
	if err != nil {
		writeArchiveError(w, err)
		return
	}

	// Non-admin callers must be a member of the account, own a runner registered
	// under the account, be a member of an account group, or be explicitly
	// targeted by a queued job in the account.
	hasAccountAccess := caller.isAdmin || caller.hasAccountDaemon
	if !hasAccountAccess {
		if ok, aerr := canAuthorizeAccount(r.Context(), s.Auth, subjectID, account, authz.ActionRead); aerr == nil && ok {
			hasAccountAccess = true
		}
	}
	if !hasAccountAccess {
		if groups, gerr := s.Auth.ListGroups(r.Context(), account); gerr == nil {
			for _, g := range groups {
				for _, m := range g.Members {
					if strings.EqualFold(strings.TrimSpace(m.SubjectID), caller.subjectID) {
						hasAccountAccess = true
						caller.groupCache[g.Handle] = true
						break
					}
				}
			}
		}
	}
	caller.hasAccountAccess = hasAccountAccess

	candidates, err := s.Automations.ListQueuedRunnerRuns(r.Context(), account, "", 50)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}

	advertisedHarnesses := append([]string(nil), req.AgentHarnesses...)
	if len(advertisedHarnesses) == 0 && req.Metadata != nil {
		advertisedHarnesses = append(advertisedHarnesses, req.Metadata.AgentHarnesses...)
	}

	matchedAny := false
	for _, cand := range candidates {
		var spec automations.RunSpec
		if err := json.Unmarshal(cand.Spec, &spec); err != nil {
			continue
		}
		isBash := spec.Automation.Action.Kind == automations.ActionBash
		isAgent := spec.Automation.Action.Kind == automations.ActionAgent && spec.Automation.Action.Agent.HasRunsOn()
		if !isBash && !isAgent {
			continue
		}
		var targets []string
		if isBash {
			targets = spec.Automation.Action.Bash.RunsOn
		} else {
			if !callerMatchesAgentHarness(spec.Automation.Action.Agent.Harness, advertisedHarnesses) {
				continue
			}
			targets = spec.Automation.Action.Agent.RunsOn
		}
		if !s.matchesRunsOn(r.Context(), caller, cand.Account, targets) {
			continue
		}
		matchedAny = true
		if spec.Automation.Concurrency == automations.ConcurrencySerial || spec.Automation.Concurrency == automations.ConcurrencyCollapseQueued {
			if !s.Engine.CanStartSerialized(r.Context(), cand) {
				continue
			}
		}
		if active, err := s.Automations.CountActiveAutomationRuns(r.Context(), account); err != nil || active >= automations.MaxActivePerAccount {
			break
		}
		claimed, err := s.Automations.ClaimAutomationRun(r.Context(), cand.ID, automations.LeaseFor(spec))
		if errors.Is(err, storage.ErrConflict) {
			continue
		}
		if err != nil {
			writeArchiveError(w, grpcError(err))
			return
		}
		if isAgent {
			job, err := s.prepareAgentRunnerJob(r.Context(), claimed, spec, caller, subjectID)
			if err != nil {
				reason := err.Error()
				if updated, uerr := s.Automations.UpdateAutomationRun(r.Context(), claimed.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
					Status: storage.AutomationRunErrored,
					Error:  reason,
				}); uerr == nil {
					s.Engine.OnRunFinished(r.Context(), *updated)
				}
				writeArchiveError(w, grpcError(err))
				return
			}
			s.recordStandaloneRunnerPresence(r.Context(), subjectID, caller, account, req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(job)
			return
		}
		resp, err := s.startResponse(r.Context(), claimed)
		if err != nil {
			reason := err.Error()
			if updated, uerr := s.Automations.UpdateAutomationRun(r.Context(), claimed.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
				Status: storage.AutomationRunErrored,
				Error:  reason,
			}); uerr == nil {
				s.Engine.OnRunFinished(r.Context(), *updated)
			}
			writeArchiveError(w, err)
			return
		}
		caches, err := s.resolveBashCaches(r.Context(), claimed, spec)
		if err != nil {
			writeArchiveError(w, err)
			return
		}
		s.Engine.MarkProjectedChecksRunning(r.Context(), *claimed)
		bashSpec := spec.Automation.Action.Bash
		job := RunnerJob{
			RunID:              claimed.ID,
			RunToken:           resp.GetRunToken(),
			Action:             automations.ActionBash,
			Account:            claimed.Account,
			AutomationID:       claimed.AutomationID,
			Folder:             claimed.Folder,
			EventKind:          claimed.EventKind,
			CommitID:           claimed.CommitID,
			DefinitionCommitID: claimed.DefinitionCommitID,
			TargetRef:          claimed.TargetRef,
			EventJSON:          resp.GetEventJson(),
			Script:             resp.GetBashScript(),
			Checkout:           resp.GetBashCheckout(),
			WorkingDir:         resp.GetBashWorkingDir(),
			Env:                resp.GetBashEnv(),
			Secrets:            resp.GetSecrets(),
			Inputs:             resp.GetInputs(),
			TimeoutMs:          resp.GetTimeoutMs(),
			Caches:             caches,
		}
		if bashSpec != nil {
			job.Image = bashSpec.Image
			job.Build = bashSpec.Build
			job.Setup = bashSpec.Setup
			job.Services = bashSpec.ServiceSpecs
			job.Memory = bashSpec.Memory
			job.CPUs = bashSpec.CPUs
			job.AllowNetwork = bashSpec.ContainerNetwork
		}
		s.recordStandaloneRunnerPresence(r.Context(), subjectID, caller, account, req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(job)
		return
	}

	if !hasAccountAccess && !matchedAny {
		http.Error(w, "access denied: caller is not an authorized automation agent for "+account, http.StatusForbidden)
		return
	}
	s.recordStandaloneRunnerPresence(r.Context(), subjectID, caller, account, req)
	w.WriteHeader(http.StatusNoContent)
}

func (m *runnerClaimMetadata) toProto(extraLabel string, extraLabels []string) *corev1.RunnerMetadata {
	var out corev1.RunnerMetadata
	if m != nil {
		out = corev1.RunnerMetadata{
			Os:                m.OS,
			Arch:              m.Arch,
			OsVersion:         m.OSVersion,
			CpuCores:          m.CPUCores,
			CpuModel:          m.CPUModel,
			MemoryBytes:       m.MemoryBytes,
			DiskFreeBytes:     m.DiskFreeBytes,
			ContainerRuntimes: append([]string(nil), m.ContainerRuntimes...),
			AllowHostExec:     m.AllowHostExec,
			CheckConcurrency:  m.CheckConcurrency,
			Labels:            append([]string(nil), m.Labels...),
			Hostname:          m.Hostname,
			UptimeSeconds:     m.UptimeSeconds,
			AgentHarnesses:    append([]string(nil), m.AgentHarnesses...),
			AgentSandbox:      m.AgentSandbox,
		}
	}
	if strings.TrimSpace(extraLabel) != "" {
		out.Labels = append(out.Labels, extraLabel)
	}
	if len(extraLabels) > 0 {
		out.Labels = append(out.Labels, extraLabels...)
	}
	return storage.NormalizeRunnerMetadata(&out)
}

// recordStandaloneRunnerPresence upserts a standalone `gs runner poll` poller
// into agent_daemons (throttled to runnerPresenceRefreshInterval) so it shows
// up with its host specs and labels in the Runners tab and `gs runner status`.
// Unified `gs runner start --account` daemons pass daemon_id and already
// register over gRPC Connect/StandbyPoll, so they are skipped here.
func (s *AutomationRunService) recordStandaloneRunnerPresence(ctx context.Context, subjectID string, caller *runnerCallerIdentity, account string, req runnerClaimRequest) {
	if s.Agents == nil || caller == nil || !caller.isAdmin || caller.verifiedDaemonID != "" {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = caller.username
	}
	if name == "" && req.Metadata != nil {
		name = strings.TrimSpace(req.Metadata.Hostname)
	}
	if name == "" {
		name = subjectID
	}
	key := subjectID + "\x00" + account + "\x00" + name
	now := time.Now()
	s.runnerPresenceMu.Lock()
	if s.runnerPresenceSeen == nil {
		s.runnerPresenceSeen = map[string]time.Time{}
	}
	if last, ok := s.runnerPresenceSeen[key]; ok && now.Sub(last) < runnerPresenceRefreshInterval {
		s.runnerPresenceMu.Unlock()
		return
	}
	s.runnerPresenceSeen[key] = now
	s.runnerPresenceMu.Unlock()

	version := strings.TrimSpace(req.Version)
	_, _ = s.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: subjectID,
		Account:   account,
		Name:      name,
		Runtime:   "runner",
		Version:   version,
		Metadata:  req.Metadata.toProto(req.Label, req.Labels),
	})
}

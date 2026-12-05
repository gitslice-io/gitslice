package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"gitslice.io/gitslice/internal/authz"
	"gitslice.io/gitslice/internal/automations"
	"gitslice.io/gitslice/internal/checks"
	"gitslice.io/gitslice/internal/storage"
)

type runnerClaimRequest struct {
	Account  string   `json:"account"`
	DaemonID string   `json:"daemon_id,omitempty"`
	Label    string   `json:"label,omitempty"`
	Labels   []string `json:"labels,omitempty"`
}

// RunnerJob is the payload returned to an automation agent when it claims a
// queued runs_on automation run via POST /automation-runner/claim.
type RunnerJob struct {
	RunID              string                    `json:"run_id"`
	RunToken           string                    `json:"run_token"`
	Account            string                    `json:"account"`
	AutomationID       string                    `json:"automation_id"`
	Folder             string                    `json:"folder"`
	EventKind          string                    `json:"event_kind"`
	CommitID           string                    `json:"commit_id,omitempty"`
	DefinitionCommitID string                    `json:"definition_commit_id,omitempty"`
	TargetRef          string                    `json:"target_ref,omitempty"`
	EventJSON          string                    `json:"event_json"`
	Script             string                    `json:"script"`
	Checkout           string                    `json:"checkout"`
	WorkingDir         string                    `json:"working_dir"`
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
}

type runnerCallerIdentity struct {
	subjectID        string
	username         string
	verifiedDaemonID string
	isAdmin          bool
	labels           map[string]bool
	groupCache       map[string]bool
}

func (s *AutomationRunService) resolveRunnerCaller(ctx context.Context, account, subjectID string, req runnerClaimRequest) (*runnerCallerIdentity, error) {
	isAdmin, err := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin)
	if err != nil {
		return nil, err
	}
	verifiedDaemonID := ""
	if daemonID := strings.TrimSpace(req.DaemonID); daemonID != "" {
		if s.Agents == nil {
			return nil, errors.New("agent daemon lookup is not configured")
		}
		if _, _, merr := manageableDaemon(ctx, s.Auth, s.Agents, subjectID, daemonID); merr != nil {
			return nil, merr
		}
		verifiedDaemonID = strings.ToLower(daemonID)
	}
	labels := map[string]bool{}
	if l := strings.ToLower(strings.TrimSpace(req.Label)); l != "" {
		labels[l] = true
	}
	for _, raw := range req.Labels {
		if l := strings.ToLower(strings.TrimSpace(raw)); l != "" {
			labels[l] = true
		}
	}
	username := strings.ToLower(strings.TrimSpace(newSubjectDirectory(s.Auth).bestEffortUsername(ctx, subjectID)))
	return &runnerCallerIdentity{
		subjectID:        strings.ToLower(strings.TrimSpace(subjectID)),
		username:         username,
		verifiedDaemonID: verifiedDaemonID,
		isAdmin:          isAdmin,
		labels:           labels,
		groupCache:       map[string]bool{},
	}, nil
}

// matchesRunsOn reports whether caller is authorized to execute a job whose
// action.bash.runs_on lists targets (agent IDs, @account/group agent groups,
// or agent usernames / admin-claimed labels).
func (s *AutomationRunService) matchesRunsOn(ctx context.Context, caller *runnerCallerIdentity, jobAccount string, targets []string) bool {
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
			if caller.username != "" && caller.username == canonical {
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

	// Non-admin callers must be either a member of the account, a member of an
	// account group, or explicitly targeted by a queued job in the account.
	hasAccountAccess := caller.isAdmin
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

	candidates, err := s.Automations.ListQueuedRunnerRuns(r.Context(), account, "", 50)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}

	matchedAny := false
	for _, cand := range candidates {
		var spec automations.RunSpec
		if err := json.Unmarshal(cand.Spec, &spec); err != nil {
			continue
		}
		if spec.Automation.Action.Kind != automations.ActionBash || !spec.Automation.Action.Bash.HasRunsOn() {
			continue
		}
		if !s.matchesRunsOn(r.Context(), caller, cand.Account, spec.Automation.Action.Bash.RunsOn) {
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
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(job)
		return
	}

	if !hasAccountAccess && !matchedAny {
		http.Error(w, "access denied: caller is not an authorized automation agent for "+account, http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxRunnerDisplayNameRunes = 64

// ListRunners lists runners registered by the caller, under accounts the caller
// administers, and optionally exposed to a target slice or associated with an account.
func (s *RunnerService) ListRunners(ctx context.Context, req *corev1.ListRunnersRequest) (*corev1.ListRunnersResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	own, err := s.Runners.ListRunners(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	accounts, err := s.administeredAccounts(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	shared, err := s.Runners.ListRunnersForAccounts(ctx, accounts)
	if err != nil {
		return nil, grpcError(err)
	}
	seen := map[string]bool{}
	var runners []*corev1.Runner
	manageable := !hasRestrictedKey(ctx, subjectID)
	for _, r := range own {
		seen[r.GetId()] = true
		r.Mine, r.Manageable = true, manageable
		runners = append(runners, r)
	}
	for _, r := range shared {
		if !seen[r.GetId()] {
			seen[r.GetId()] = true
			r.Manageable = manageable
			runners = append(runners, r)
		}
	}
	if ref := req.GetForSlice(); ref.GetAccount() != "" || ref.GetSlice() != "" {
		slice, err := s.Slices.Resolve(ctx, ref)
		if err != nil {
			return nil, grpcError(err)
		}
		chooses, err := canAuthorizeAccount(ctx, s.Auth, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin)
		if err != nil {
			return nil, err
		}
		if chooses {
			exposed, err := s.Runners.ListRunnersExposedToSlice(ctx, slice.GetId())
			if err != nil {
				return nil, grpcError(err)
			}
			for _, r := range exposed {
				if !seen[r.GetId()] {
					seen[r.GetId()] = true
					runners = append(runners, r)
				}
			}
		}
	}
	if forAccount := strings.ToLower(strings.TrimSpace(req.GetForAccount())); forAccount != "" {
		chooses, err := canAuthorizeAccount(ctx, s.Auth, subjectID, forAccount, authz.ActionAdmin)
		if err != nil {
			return nil, err
		}
		if chooses {
			for _, r := range accountAssociatedRunners(ctx, forAccount, s.Runners, s.Slices) {
				if !seen[r.GetId()] {
					seen[r.GetId()] = true
					runners = append(runners, r)
				}
			}
		}
	}
	sort.SliceStable(runners, func(i, j int) bool { return runners[i].GetCreatedAt() < runners[j].GetCreatedAt() })
	if err := s.attachPoolAssignments(ctx, subjectID, runners); err != nil {
		return nil, err
	}
	if err := s.attachExposures(ctx, subjectID, runners); err != nil {
		return nil, err
	}
	s.attachGroups(ctx, subjectID, runners)
	s.attachStats24h(ctx, runners)
	return &corev1.ListRunnersResponse{Runners: runners}, nil
}

// GetRunnerStats aggregates ALL WorkflowRuns executed by this runner over window.
func (s *RunnerService) GetRunnerStats(ctx context.Context, req *corev1.GetRunnerStatsRequest) (*corev1.GetRunnerStatsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	runner, mine, err := s.manageableRunner(ctx, subjectID, strings.TrimSpace(req.GetRunnerId()))
	if err != nil {
		return nil, err
	}
	runner, err = s.runnerForManager(ctx, subjectID, runner, mine)
	if err != nil {
		return nil, err
	}
	window, dur, _, err := storage.ParseRunnerStatsWindow(req.GetWindow())
	if err != nil {
		return nil, grpcError(err)
	}
	now := time.Now().UTC()
	var protoRuns []*corev1.WorkflowRun
	if s.Workflows != nil {
		records, err := s.Workflows.ListRunnerRunsSince(ctx, []string{runner.GetId()}, now.Add(-dur), 10000)
		if err != nil {
			return nil, grpcError(err)
		}
		protoRuns = make([]*corev1.WorkflowRun, 0, len(records))
		for _, rec := range records {
			protoRuns = append(protoRuns, workflowRunRecordToProto(rec, nil, nil, nil))
		}
	}
	resp, err := storage.BuildRunnerStats(runner, protoRuns, window, now, 25)
	if err != nil {
		return nil, grpcError(err)
	}
	if window == "24h" {
		runner.Stats_24H = resp.GetSummary()
	} else {
		cutoff := now.Add(-24 * time.Hour)
		recent24h := make([]*corev1.WorkflowRun, 0, len(protoRuns))
		for _, r := range protoRuns {
			if r.GetPhase() == "running" || r.GetPhase() == "queued" {
				recent24h = append(recent24h, r)
				continue
			}
			if ts, perr := time.Parse(time.RFC3339Nano, r.GetCreatedAt()); perr == nil && !ts.UTC().Before(cutoff) {
				recent24h = append(recent24h, r)
			}
		}
		runner.Stats_24H = storage.AggregateRunnerStatsSummary(recent24h)
	}
	return resp, nil
}

func (s *RunnerService) attachStats24h(ctx context.Context, runners []*corev1.Runner) {
	if len(runners) == 0 || s.Workflows == nil {
		return
	}
	ids := make([]string, len(runners))
	for i, r := range runners {
		r.Stats_24H = nil
		ids[i] = r.GetId()
	}
	records, err := s.Workflows.ListRunnerRunsSince(ctx, ids, time.Now().UTC().Add(-24*time.Hour), 5000)
	if err != nil || len(records) == 0 {
		return
	}
	protoRuns := make([]*corev1.WorkflowRun, 0, len(records))
	for _, rec := range records {
		protoRuns = append(protoRuns, workflowRunRecordToProto(rec, nil, nil, nil))
	}
	byRunner := storage.AggregateRunnerStatsSummaryByRunner(protoRuns)
	for _, r := range runners {
		if sum, ok := byRunner[r.GetId()]; ok {
			r.Stats_24H = sum
		}
	}
}

// ExposeRunner exposes a runner to a slice.
func (s *RunnerService) ExposeRunner(ctx context.Context, req *corev1.ExposeRunnerRequest) (*corev1.Runner, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	runner, mine, err := s.manageableRunner(ctx, subjectID, strings.TrimSpace(req.GetRunnerId()))
	if err != nil {
		return nil, err
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	if err := s.Runners.ExposeRunner(ctx, runner.GetId(), slice.GetId(), subjectID); err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, runner.GetAccount(), runner.GetId())
	if slice != nil && slice.GetRef() != nil && !strings.EqualFold(slice.GetRef().GetAccount(), runner.GetAccount()) {
		s.notifyRunnerUpdated(ctx, slice.GetRef().GetAccount(), runner.GetId())
	}
	return s.runnerForManager(ctx, subjectID, runner, mine)
}

// UnexposeRunner removes a slice exposure from a runner.
func (s *RunnerService) UnexposeRunner(ctx context.Context, req *corev1.UnexposeRunnerRequest) (*corev1.Runner, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	runner, mine, err := s.manageableRunner(ctx, subjectID, strings.TrimSpace(req.GetRunnerId()))
	if err != nil {
		return nil, err
	}
	slice, err := s.Slices.Resolve(ctx, req.GetSlice())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.Runners.UnexposeRunner(ctx, runner.GetId(), slice.GetId()); err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, runner.GetAccount(), runner.GetId())
	if slice != nil && slice.GetRef() != nil && !strings.EqualFold(slice.GetRef().GetAccount(), runner.GetAccount()) {
		s.notifyRunnerUpdated(ctx, slice.GetRef().GetAccount(), runner.GetId())
	}
	return s.runnerForManager(ctx, subjectID, runner, mine)
}

// SetRunnerLabels replaces the server-managed purpose labels assigned to a runner.
func (s *RunnerService) SetRunnerLabels(ctx context.Context, req *corev1.SetRunnerLabelsRequest) (*corev1.Runner, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	runnerID := strings.TrimSpace(req.GetRunnerId())
	if runnerID == "" {
		return nil, status.Error(codes.InvalidArgument, "runner_id is required")
	}
	labels, err := validateRunnerLabels(req.GetLabels())
	if err != nil {
		return nil, err
	}
	runner, mine, err := s.manageableRunner(ctx, subjectID, runnerID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(runner.GetAccount()) != "" {
		if err := authorizeAccount(ctx, s.Auth, subjectID, runner.GetAccount(), authz.ActionAdmin); err != nil {
			return nil, err
		}
	}
	updated, err := s.Runners.SetRunnerLabels(ctx, runner.GetId(), labels)
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, updated.GetAccount(), updated.GetId())
	return s.runnerForManager(ctx, subjectID, updated, mine)
}

// RenameRunner sets a runner's human-friendly display name.
func (s *RunnerService) RenameRunner(ctx context.Context, req *corev1.RenameRunnerRequest) (*corev1.Runner, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	runnerID := strings.TrimSpace(req.GetRunnerId())
	if runnerID == "" {
		return nil, status.Error(codes.InvalidArgument, "runner_id is required")
	}
	name, err := normalizeRunnerDisplayName(req.GetDisplayName())
	if err != nil {
		return nil, err
	}
	runner, mine, err := s.manageableRunner(ctx, subjectID, runnerID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(runner.GetAccount()) != "" {
		if err := authorizeAccount(ctx, s.Auth, subjectID, runner.GetAccount(), authz.ActionAdmin); err != nil {
			return nil, err
		}
	}
	renamed, err := s.Runners.RenameRunner(ctx, runner.GetId(), name)
	switch {
	case errors.Is(err, storage.ErrConflict):
		return nil, status.Error(codes.AlreadyExists, "another runner of "+runner.GetAccount()+" is already shown as "+name)
	case err != nil:
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, renamed.GetAccount(), renamed.GetId())
	return s.runnerForManager(ctx, subjectID, renamed, mine)
}

// GetAccountRunnerPool returns the account-level runner pool.
func (s *RunnerService) GetAccountRunnerPool(ctx context.Context, req *corev1.GetAccountRunnerPoolRequest) (*corev1.RunnerPoolResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	if account == "" {
		return nil, status.Error(codes.InvalidArgument, "account is required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
		return nil, err
	}
	ids, names, err := s.Runners.GetAccountRunnerPool(ctx, account)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.RunnerPoolResponse{Account: account, RunnerIds: ids, RunnerNames: names}, nil
}

// SetAccountRunnerPool updates the account-level runner pool (add, remove, or replace).
func (s *RunnerService) SetAccountRunnerPool(ctx context.Context, req *corev1.SetAccountRunnerPoolRequest) (*corev1.RunnerPoolResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	if account == "" {
		return nil, status.Error(codes.InvalidArgument, "account is required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
		return nil, err
	}
	currentIDs, _, err := s.Runners.GetAccountRunnerPool(ctx, account)
	if err != nil {
		return nil, grpcError(err)
	}
	runnerID := strings.TrimSpace(req.GetRunnerId())
	if runnerID != "" && !req.GetRemove() {
		if err := s.verifyRunnerAllowedForAccount(ctx, subjectID, runnerID, account); err != nil {
			return nil, err
		}
	}
	nextIDs := computeNextPoolIDs(currentIDs, runnerID, req.GetAdd(), req.GetRemove())
	ids, names, err := s.Runners.SetAccountRunnerPool(ctx, account, nextIDs)
	if err != nil {
		return nil, grpcError(err)
	}
	if runnerID != "" {
		s.notifyRunnerUpdated(ctx, account, runnerID)
	}
	return &corev1.RunnerPoolResponse{Account: account, RunnerIds: ids, RunnerNames: names}, nil
}

// SetSliceRunnerPool updates a slice's runner pool (add, remove, or replace).
func (s *RunnerService) SetSliceRunnerPool(ctx context.Context, req *corev1.SetSliceRunnerPoolRequest) (*corev1.RunnerPoolResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionAdmin)
	if err != nil {
		return nil, err
	}
	currentIDs, _, err := s.Runners.GetSliceRunnerPool(ctx, slice.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	runnerID := strings.TrimSpace(req.GetRunnerId())
	if runnerID != "" && !req.GetRemove() {
		if err := s.verifyRunnerAllowedForSlice(ctx, subjectID, runnerID, slice); err != nil {
			return nil, err
		}
	}
	nextIDs := computeNextPoolIDs(currentIDs, runnerID, req.GetAdd(), req.GetRemove())
	ids, names, err := s.Runners.SetSliceRunnerPool(ctx, slice.GetId(), nextIDs)
	if err != nil {
		return nil, grpcError(err)
	}
	if runnerID != "" {
		s.notifyRunnerUpdated(ctx, slice.GetRef().GetAccount(), runnerID)
	}
	return &corev1.RunnerPoolResponse{
		Account:     slice.GetRef().GetAccount(),
		Slice:       slice.GetRef(),
		RunnerIds:   ids,
		RunnerNames: names,
	}, nil
}

func (s *RunnerService) verifyRunnerAllowedForAccount(ctx context.Context, subjectID, runnerID, account string) error {
	if _, _, err := s.manageableRunner(ctx, subjectID, runnerID); err == nil {
		return nil
	}
	homeID := accountHomeSliceID(ctx, s.Slices, account)
	if homeID != "" {
		if exposed, err := s.Runners.RunnerExposedTo(ctx, runnerID, homeID); err == nil && exposed {
			return nil
		}
	}
	return status.Errorf(codes.PermissionDenied, "runner %s is not managed by you or exposed to %s", runnerID, account)
}

func (s *RunnerService) verifyRunnerAllowedForSlice(ctx context.Context, subjectID, runnerID string, slice *corev1.Slice) error {
	if _, _, err := s.manageableRunner(ctx, subjectID, runnerID); err == nil {
		_ = s.Runners.ExposeRunner(ctx, runnerID, slice.GetId(), subjectID)
		return nil
	}
	if exposed, err := s.Runners.RunnerExposedTo(ctx, runnerID, slice.GetId()); err == nil && exposed {
		return nil
	}
	return status.Errorf(codes.PermissionDenied, "runner %s is not exposed to slice %s/%s", runnerID, slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
}

func computeNextPoolIDs(current []string, target string, add, remove bool) []string {
	if remove {
		var out []string
		for _, id := range current {
			if id != target {
				out = append(out, id)
			}
		}
		return out
	}
	if add {
		out := append([]string(nil), current...)
		for _, id := range out {
			if id == target {
				return out
			}
		}
		if target != "" {
			out = append(out, target)
		}
		return out
	}
	if target == "" {
		return nil
	}
	return []string{target}
}

func validateRunnerLabels(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.ToLower(strings.TrimSpace(item))
		if trimmed == "" {
			continue
		}
		if err := workflowspec.ValidateLocalName(trimmed); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid runner label %q: use lowercase letters, digits, dots, underscores, or hyphens", trimmed)
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
		if len(out) > 32 {
			return nil, status.Error(codes.InvalidArgument, "at most 32 labels may be assigned to a runner")
		}
	}
	return out, nil
}

func normalizeRunnerDisplayName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > maxRunnerDisplayNameRunes {
		return "", status.Error(codes.InvalidArgument, "display_name is at most 64 characters")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", status.Error(codes.InvalidArgument, "display_name has a control character")
		}
	}
	return name, nil
}

func (s *RunnerService) runnerForManager(ctx context.Context, subjectID string, runner *corev1.Runner, mine bool) (*corev1.Runner, error) {
	fresh, err := s.Runners.GetRunner(ctx, runner.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	fresh.Mine, fresh.Manageable = mine, true
	list := []*corev1.Runner{fresh}
	if err := s.attachPoolAssignments(ctx, subjectID, list); err != nil {
		return nil, err
	}
	if err := s.attachExposures(ctx, subjectID, list); err != nil {
		return nil, err
	}
	s.attachGroups(ctx, subjectID, list)
	return fresh, nil
}

func (s *RunnerService) manageableRunner(ctx context.Context, subjectID, runnerID string) (*corev1.Runner, bool, error) {
	runner, err := s.Runners.GetRunner(ctx, runnerID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, false, status.Error(codes.NotFound, "runner not found")
	}
	if err != nil {
		return nil, false, grpcError(err)
	}
	owner, err := s.Runners.RunnerSubject(ctx, runnerID)
	if err != nil {
		return nil, false, grpcError(err)
	}
	if owner == subjectID && !hasRestrictedKey(ctx, subjectID) {
		return runner, true, nil
	}
	if runner.GetAccount() != "" && !hasRestrictedKey(ctx, subjectID) {
		ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, runner.GetAccount(), authz.ActionAdmin)
		if err != nil {
			return nil, false, err
		}
		if ok {
			return runner, false, nil
		}
	}
	return nil, false, status.Error(codes.NotFound, "runner not found")
}

func (s *RunnerService) administeredAccounts(ctx context.Context, subjectID string) ([]string, error) {
	slugs, err := s.Auth.ListSubjectAccountSlugs(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	var accounts []string
	for _, slug := range slugs {
		ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, slug, authz.ActionAdmin)
		if err != nil {
			return nil, err
		}
		if ok {
			accounts = append(accounts, slug)
		}
	}
	return accounts, nil
}

func (s *RunnerService) attachExposures(ctx context.Context, subjectID string, runners []*corev1.Runner) error {
	var ids []string
	byID := map[string]*corev1.Runner{}
	for _, r := range runners {
		r.ExposedTo = nil
		if r.Manageable {
			ids = append(ids, r.GetId())
			byID[r.GetId()] = r
		}
	}
	if len(ids) == 0 || s.Slices == nil {
		return nil
	}
	exposures, err := s.Runners.ListRunnerExposures(ctx, ids)
	if err != nil {
		return grpcError(err)
	}
	readable := map[string]*corev1.SliceRef{}
	for runnerID, sliceIDs := range exposures {
		for _, sliceID := range sliceIDs {
			ref, known := readable[sliceID]
			if !known {
				slice, serr := s.Slices.Get(ctx, sliceID)
				if serr == nil {
					serr = authz.New(s.Auth).Authorize(ctx, subjectID, slice, authz.ActionRead)
				}
				switch {
				case serr == nil:
					ref = slice.GetRef()
				case errors.Is(serr, storage.ErrUnauthorized), errors.Is(serr, storage.ErrNotFound):
					ref = nil
				default:
					return grpcError(serr)
				}
				readable[sliceID] = ref
			}
			if ref != nil {
				byID[runnerID].ExposedTo = append(byID[runnerID].ExposedTo, ref)
			}
		}
	}
	return nil
}

func (s *RunnerService) attachPoolAssignments(ctx context.Context, subjectID string, runners []*corev1.Runner) error {
	if len(runners) == 0 || s.Runners == nil {
		return nil
	}
	ids := make([]string, len(runners))
	byID := make(map[string]*corev1.Runner, len(runners))
	for i, r := range runners {
		ids[i] = r.GetId()
		byID[r.GetId()] = r
		r.PoolSlices = nil
		r.PoolAccounts = nil
	}
	if s.Slices != nil {
		if sliceIDsByRunner, err := s.Runners.ListSliceIDsByRunnerPool(ctx, ids); err == nil {
			for runnerID, sliceIDs := range sliceIDsByRunner {
				r := byID[runnerID]
				if r == nil {
					continue
				}
				for _, sid := range sliceIDs {
					sl, serr := s.Slices.Get(ctx, sid)
					if serr != nil || sl == nil {
						continue
					}
					if authz.New(s.Auth).Authorize(ctx, subjectID, sl, authz.ActionRead) == nil {
						r.PoolSlices = append(r.PoolSlices, sl.GetRef())
					}
				}
			}
		}
	}
	accountsByRunner, err := s.Runners.ListAccountsByRunnerPool(ctx, ids)
	if err != nil {
		return grpcError(err)
	}
	readableAccount := map[string]bool{}
	for runnerID, accounts := range accountsByRunner {
		r := byID[runnerID]
		if r == nil {
			continue
		}
		for _, acct := range accounts {
			allowed, known := readableAccount[acct]
			if !known {
				ok, aerr := canAuthorizeAccount(ctx, s.Auth, subjectID, acct, authz.ActionRead)
				if aerr != nil {
					return aerr
				}
				allowed = ok
				readableAccount[acct] = allowed
			}
			if allowed {
				r.PoolAccounts = append(r.PoolAccounts, acct)
			}
		}
	}
	return nil
}

func (s *RunnerService) attachGroups(ctx context.Context, subjectID string, runners []*corev1.Runner) {
	if len(runners) == 0 || s.Auth == nil || s.Runners == nil {
		return
	}
	ids := make([]string, len(runners))
	for i, r := range runners {
		r.Groups = nil
		ids[i] = r.GetId()
	}
	subjectsByRunner, err := s.Runners.RunnerSubjects(ctx, ids)
	if err != nil || len(subjectsByRunner) == 0 {
		return
	}
	accounts := map[string]bool{}
	if slugs, err := s.Auth.ListSubjectAccountSlugs(ctx, subjectID); err == nil {
		for _, slug := range slugs {
			if sl := strings.ToLower(strings.TrimSpace(slug)); sl != "" {
				accounts[sl] = true
			}
		}
	}
	groupsBySubject := map[string][]string{}
	for acct := range accounts {
		groups, err := s.Auth.ListGroups(ctx, acct)
		if err != nil {
			continue
		}
		for _, g := range groups {
			handle := strings.TrimSpace(g.Handle)
			if handle == "" {
				continue
			}
			for _, m := range g.Members {
				sub := strings.ToLower(strings.TrimSpace(m.SubjectID))
				if sub != "" {
					groupsBySubject[sub] = append(groupsBySubject[sub], handle)
				}
			}
		}
	}
	for _, r := range runners {
		sub := strings.ToLower(strings.TrimSpace(subjectsByRunner[r.GetId()]))
		if sub == "" {
			continue
		}
		handles := groupsBySubject[sub]
		if len(handles) == 0 {
			continue
		}
		sort.Strings(handles)
		r.Groups = uniqueNonEmptyStrings(handles...)
	}
}

// listAuthorizedAccountRunners returns enriched runner records visible to subjectID for account.
func (s *RunnerService) listAuthorizedAccountRunners(ctx context.Context, subjectID, account string) ([]*corev1.Runner, error) {
	if s == nil || s.Runners == nil {
		return nil, nil
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return nil, nil
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
		return nil, err
	}
	isAdmin, err := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin)
	if err != nil {
		return nil, err
	}
	manageable := !hasRestrictedKey(ctx, subjectID)
	accountRunners, err := s.Runners.ListRunnersForAccounts(ctx, []string{account})
	if err != nil {
		return nil, grpcError(err)
	}
	seen := make(map[string]bool, len(accountRunners))
	runners := make([]*corev1.Runner, 0, len(accountRunners))
	for _, r := range accountRunners {
		if r == nil || seen[r.GetId()] {
			continue
		}
		seen[r.GetId()] = true
		if isAdmin {
			r.Manageable = manageable
		}
		runners = append(runners, r)
	}
	if isAdmin && s.Slices != nil {
		for _, r := range accountAssociatedRunners(ctx, account, s.Runners, s.Slices) {
			if r == nil || seen[r.GetId()] {
				continue
			}
			seen[r.GetId()] = true
			runners = append(runners, r)
		}
	}
	if len(runners) == 0 {
		return nil, nil
	}
	ids := make([]string, len(runners))
	for i, r := range runners {
		ids[i] = r.GetId()
	}
	if owners, oerr := s.Runners.RunnerSubjects(ctx, ids); oerr == nil {
		for _, r := range runners {
			if owners[r.GetId()] == subjectID {
				r.Mine = true
				if manageable {
					r.Manageable = true
				}
			}
		}
	}
	sort.SliceStable(runners, func(i, j int) bool { return runners[i].GetCreatedAt() < runners[j].GetCreatedAt() })
	_ = s.attachPoolAssignments(ctx, subjectID, runners)
	_ = s.attachExposures(ctx, subjectID, runners)
	s.attachGroups(ctx, subjectID, runners)
	s.attachStats24h(ctx, runners)
	return runners, nil
}

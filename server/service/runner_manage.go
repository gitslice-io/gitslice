package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxDaemonDisplayNameRunes = 64

// ListDaemons lists the daemons the caller registered and those registered
// under accounts the caller owns or administers: an agent's daemons show to the
// people who co-own the agent, not only to the agent itself. Each daemon
// carries the slices that use it as their CI daemon, among those the caller can
// read.
func (s *RunnerService) ListRunners(ctx context.Context, req *corev1.ListDaemonsRequest) (*corev1.ListDaemonsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	own, err := s.Agents.ListDaemons(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	accounts, err := s.administeredAccounts(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	shared, err := s.Agents.ListDaemonsForAccounts(ctx, accounts)
	if err != nil {
		return nil, grpcError(err)
	}
	seen := map[string]bool{}
	var daemons []*corev1.AgentDaemon
	manageable := !hasRestrictedKey(ctx, subjectID)
	for _, d := range own {
		seen[d.Id] = true
		d.Mine, d.Manageable = true, manageable
		daemons = append(daemons, d)
	}
	for _, d := range shared {
		if !seen[d.Id] {
			seen[d.Id] = true
			d.Manageable = manageable
			daemons = append(daemons, d)
		}
	}
	// The daemons other people exposed to a slice, for the people who choose
	// that slice's CI daemon.
	if ref := req.GetForSlice(); ref.GetAccount() != "" || ref.GetSlice() != "" {
		slice, err := s.Slices.Resolve(ctx, ref)
		if err != nil {
			return nil, grpcError(err)
		}
		// Only the people who choose the slice's CI daemon are offered the
		// daemons exposed to it; for anyone else the list is as without a slice.
		chooses, err := canAuthorizeAccount(ctx, s.Auth, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin)
		if err != nil {
			return nil, err
		}
		if chooses {
			exposed, err := s.Agents.ListDaemonsExposedToSlice(ctx, slice.Id)
			if err != nil {
				return nil, grpcError(err)
			}
			for _, d := range exposed {
				if !seen[d.Id] {
					seen[d.Id] = true
					daemons = append(daemons, d)
				}
			}
		}
	}
	// When for_account is requested by an owner/admin of that account, also
	// include cross-account daemons exposed to the account's slices or enrolled
	// in its CI pools so `gs runner status --account <org>` shows the full picture.
	if forAccount := strings.ToLower(strings.TrimSpace(req.GetForAccount())); forAccount != "" {
		chooses, err := canAuthorizeAccount(ctx, s.Auth, subjectID, forAccount, authz.ActionAdmin)
		if err != nil {
			return nil, err
		}
		if chooses {
			for _, d := range accountAssociatedDaemons(ctx, forAccount, s.Agents, s.Slices) {
				if !seen[d.Id] {
					seen[d.Id] = true
					daemons = append(daemons, d)
				}
			}
		}
	}
	sort.SliceStable(daemons, func(i, j int) bool { return daemons[i].CreatedAt < daemons[j].CreatedAt })
	if err := s.attachCISlices(ctx, subjectID, daemons); err != nil {
		return nil, err
	}
	if err := s.attachExposures(ctx, subjectID, daemons); err != nil {
		return nil, err
	}
	s.attachGroups(ctx, subjectID, daemons)
	s.attachStats24h(ctx, daemons)
	return &corev1.ListDaemonsResponse{Daemons: daemons}, nil
}

// GetDaemonStats returns check run throughput, queue and execution latency
// percentiles, per-check breakdown, time-series buckets, and recent runs for
// one runner over window ("24h", "7d", or "30d").
func (s *RunnerService) GetRunnerStats(ctx context.Context, req *corev1.GetDaemonStatsRequest) (*corev1.GetDaemonStatsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	daemon, mine, err := s.manageableDaemon(ctx, subjectID, strings.TrimSpace(req.GetDaemonId()))
	if err != nil {
		return nil, err
	}
	daemon, err = s.daemonForManager(ctx, subjectID, daemon, mine)
	if err != nil {
		return nil, err
	}
	window, dur, _, err := storage.ParseRunnerStatsWindow(req.GetWindow())
	if err != nil {
		return nil, grpcError(err)
	}
	now := time.Now().UTC()
	var runs []*corev1.CheckRun
	if s.Checks != nil {
		runs, err = s.Checks.ListDaemonCheckRunsSince(ctx, []string{daemon.GetId()}, now.Add(-dur), 10000)
		if err != nil {
			return nil, grpcError(err)
		}
	}
	resp, err := storage.BuildDaemonStats(daemon, runs, window, now, 25)
	if err != nil {
		return nil, grpcError(err)
	}
	if window == "24h" {
		daemon.Stats_24H = resp.GetSummary()
	} else if s.Checks != nil {
		cutoff := now.Add(-24 * time.Hour)
		recent24h := make([]*corev1.CheckRun, 0, len(runs))
		for _, r := range runs {
			if r.GetStatus() == "running" || r.GetStatus() == "queued" {
				recent24h = append(recent24h, r)
				continue
			}
			if ts, err := time.Parse(time.RFC3339Nano, r.GetCreatedAt()); err == nil && !ts.UTC().Before(cutoff) {
				recent24h = append(recent24h, r)
			}
		}
		daemon.Stats_24H = storage.AggregateRunnerStatsSummary(recent24h)
	}
	return resp, nil
}

// attachStats24h populates the rolling 24h check-run summary for every daemon
// in one batched query.
func (s *RunnerService) attachStats24h(ctx context.Context, daemons []*corev1.AgentDaemon) {
	if len(daemons) == 0 || s.Checks == nil {
		return
	}
	ids := make([]string, len(daemons))
	for i, d := range daemons {
		d.Stats_24H = nil
		ids[i] = d.GetId()
	}
	runs, err := s.Checks.ListDaemonCheckRunsSince(ctx, ids, time.Now().UTC().Add(-24*time.Hour), 5000)
	if err != nil || len(runs) == 0 {
		return
	}
	byDaemon := storage.AggregateRunnerStatsSummaryByDaemon(runs)
	for _, d := range daemons {
		if sum, ok := byDaemon[d.GetId()]; ok {
			d.Stats_24H = sum
		}
	}
}

// ExposeDaemon exposes a daemon to a slice, so the slice's owners and admins
// may choose it as their CI daemon. A daemon runs the checks of the slices that
// name it and receives their secrets, so only its owner decides which slices it
// is exposed to: the identity that registered it, or an owner or admin of its
// account. They must be able to read the slice they name.
func (s *RunnerService) ExposeRunner(ctx context.Context, req *corev1.ExposeDaemonRequest) (*corev1.AgentDaemon, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	daemon, mine, err := s.manageableDaemon(ctx, subjectID, strings.TrimSpace(req.GetDaemonId()))
	if err != nil {
		return nil, err
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	if err := s.Agents.ExposeDaemon(ctx, daemon.Id, slice.Id, subjectID); err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, daemon.GetAccount(), daemon.GetId())
	if slice != nil && slice.GetRef() != nil && !strings.EqualFold(slice.GetRef().GetAccount(), daemon.GetAccount()) {
		s.notifyRunnerUpdated(ctx, slice.GetRef().GetAccount(), daemon.GetId())
	}
	return s.daemonForManager(ctx, subjectID, daemon, mine)
}

// UnexposeDaemon takes a slice off the list of slices a daemon is exposed to.
// A slice that still names the daemon has its checks refused until it names
// another: the daemon's owner can always withdraw it.
func (s *RunnerService) UnexposeRunner(ctx context.Context, req *corev1.UnexposeDaemonRequest) (*corev1.AgentDaemon, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	daemon, mine, err := s.manageableDaemon(ctx, subjectID, strings.TrimSpace(req.GetDaemonId()))
	if err != nil {
		return nil, err
	}
	slice, err := s.Slices.Resolve(ctx, req.GetSlice())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.Agents.UnexposeDaemon(ctx, daemon.Id, slice.Id); err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, daemon.GetAccount(), daemon.GetId())
	if slice != nil && slice.GetRef() != nil && !strings.EqualFold(slice.GetRef().GetAccount(), daemon.GetAccount()) {
		s.notifyRunnerUpdated(ctx, slice.GetRef().GetAccount(), daemon.GetId())
	}
	return s.daemonForManager(ctx, subjectID, daemon, mine)
}

// daemonForManager is the daemon as its manager sees it, with the slices that
// use it and those it is exposed to.
func (s *RunnerService) daemonForManager(ctx context.Context, subjectID string, daemon *corev1.AgentDaemon, mine bool) (*corev1.AgentDaemon, error) {
	fresh, err := s.Agents.GetDaemon(ctx, daemon.Id)
	if err != nil {
		return nil, grpcError(err)
	}
	fresh.Mine, fresh.Manageable = mine, true
	list := []*corev1.AgentDaemon{fresh}
	if err := s.attachCISlices(ctx, subjectID, list); err != nil {
		return nil, err
	}
	if err := s.attachExposures(ctx, subjectID, list); err != nil {
		return nil, err
	}
	s.attachGroups(ctx, subjectID, list)
	return fresh, nil
}

// SetDaemonLabels replaces the server-managed purpose labels assigned to a
// runner. Only the runner's owner or an owner/admin of its account may set them.
func (s *RunnerService) SetRunnerLabels(ctx context.Context, req *corev1.SetDaemonLabelsRequest) (*corev1.AgentDaemon, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	daemonID := strings.TrimSpace(req.GetDaemonId())
	if daemonID == "" {
		return nil, status.Error(codes.InvalidArgument, "daemon_id is required")
	}
	labels, err := validateDaemonLabels(req.GetLabels())
	if err != nil {
		return nil, err
	}
	daemon, mine, err := s.manageableDaemon(ctx, subjectID, daemonID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(daemon.GetAccount()) != "" {
		if err := authorizeAccount(ctx, s.Auth, subjectID, daemon.GetAccount(), authz.ActionAdmin); err != nil {
			return nil, err
		}
	}
	updated, err := s.Agents.SetDaemonLabels(ctx, daemon.Id, labels)
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, updated.GetAccount(), updated.GetId())
	return s.daemonForManager(ctx, subjectID, updated, mine)
}

func validateDaemonLabels(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		kind, canonical, err := automations.ParseRunsOnTarget(trimmed)
		if err != nil || kind != automations.RunsOnKindLabel {
			return nil, status.Errorf(codes.InvalidArgument, "invalid runner label %q: use lowercase letters, digits, dots, underscores, or hyphens (e.g. deploy, prod-vm, gpu)", trimmed)
		}
		if _, ok := seen[canonical]; ok {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
		if len(out) > 32 {
			return nil, status.Error(codes.InvalidArgument, "at most 32 labels may be assigned to a runner")
		}
	}
	return out, nil
}

// RenameDaemon sets the name a daemon is shown by. The daemon's owner (the
// subject that registered it) and the owners and admins of its account may.
// The name it registered with is unchanged, so a restart of gs runner start
// --name finds the same daemon and the new name stays.
func (s *RunnerService) RenameRunner(ctx context.Context, req *corev1.RenameDaemonRequest) (*corev1.AgentDaemon, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	daemonID := strings.TrimSpace(req.GetDaemonId())
	if daemonID == "" {
		return nil, status.Error(codes.InvalidArgument, "daemon_id is required")
	}
	name, err := normalizeDaemonDisplayName(req.GetDisplayName())
	if err != nil {
		return nil, err
	}
	daemon, mine, err := s.manageableDaemon(ctx, subjectID, daemonID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(daemon.GetAccount()) != "" {
		if err := authorizeAccount(ctx, s.Auth, subjectID, daemon.GetAccount(), authz.ActionAdmin); err != nil {
			return nil, err
		}
	}
	renamed, err := s.Agents.RenameDaemon(ctx, daemon.Id, name)
	switch {
	case errors.Is(err, storage.ErrConflict):
		return nil, status.Error(codes.AlreadyExists, "another daemon of "+daemon.Account+" is already shown as "+name)
	case err != nil:
		return nil, grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, renamed.GetAccount(), renamed.GetId())
	return s.daemonForManager(ctx, subjectID, renamed, mine)
}

// normalizeDaemonDisplayName trims a name and checks it: up to 64 characters,
// none of them control characters. Empty clears the name.
func normalizeDaemonDisplayName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > maxDaemonDisplayNameRunes {
		return "", status.Error(codes.InvalidArgument, "display_name is at most 64 characters")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", status.Error(codes.InvalidArgument, "display_name has a control character")
		}
	}
	return name, nil
}

// manageableDaemon returns the daemon if the subject registered it or
// administers its account, and whether the subject registered it. Anyone else
// gets NotFound, so daemon ids do not reveal which exist.
func (s *RunnerService) manageableDaemon(ctx context.Context, subjectID, daemonID string) (*corev1.AgentDaemon, bool, error) {
	return manageableDaemon(ctx, s.Auth, s.Agents, subjectID, daemonID)
}

// manageableDaemon is the daemon a subject may manage and use: one they
// registered, or one registered under an account they own or administer.
// Renaming it and making it a slice's CI daemon both need this, because a
// daemon runs the code and holds the secrets of the slices that name it, and
// only its owner may offer it to them.
func manageableDaemon(ctx context.Context, auth storage.AuthStore, agents storage.AgentStore, subjectID, daemonID string) (*corev1.AgentDaemon, bool, error) {
	daemon, err := agents.GetDaemon(ctx, daemonID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, false, status.Error(codes.NotFound, "daemon not found")
	}
	if err != nil {
		return nil, false, grpcError(err)
	}
	owner, err := agents.DaemonSubject(ctx, daemonID)
	if err != nil {
		return nil, false, grpcError(err)
	}
	if owner == subjectID && !hasRestrictedKey(ctx, subjectID) {
		return daemon, true, nil
	}
	if daemon.Account != "" && !hasRestrictedKey(ctx, subjectID) {
		ok, err := canAuthorizeAccount(ctx, auth, subjectID, daemon.Account, authz.ActionAdmin)
		if err != nil {
			return nil, false, err
		}
		if ok {
			return daemon, false, nil
		}
	}
	return nil, false, status.Error(codes.NotFound, "daemon not found")
}

// administeredAccounts lists the accounts the subject owns or administers.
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

// attachExposures fills in the slices each daemon the subject manages is
// exposed to, leaving out the ones the subject cannot read.
func (s *RunnerService) attachExposures(ctx context.Context, subjectID string, daemons []*corev1.AgentDaemon) error {
	var ids []string
	byID := map[string]*corev1.AgentDaemon{}
	for _, d := range daemons {
		d.ExposedTo = nil
		if d.Manageable {
			ids = append(ids, d.Id)
			byID[d.Id] = d
		}
	}
	if len(ids) == 0 {
		return nil
	}
	exposures, err := s.Agents.ListDaemonExposures(ctx, ids)
	if err != nil {
		return grpcError(err)
	}
	readable := map[string]*corev1.SliceRef{} // by slice id; nil when not readable
	for daemonID, sliceIDs := range exposures {
		for _, sliceID := range sliceIDs {
			ref, known := readable[sliceID]
			if !known {
				slice, err := s.Slices.Get(ctx, sliceID)
				if err == nil {
					err = authz.New(s.Auth).Authorize(ctx, subjectID, slice, authz.ActionRead)
				}
				switch {
				case err == nil:
					ref = slice.Ref
				case errors.Is(err, storage.ErrUnauthorized), errors.Is(err, storage.ErrNotFound):
					ref = nil
				default:
					return grpcError(err)
				}
				readable[sliceID] = ref
			}
			if ref != nil {
				byID[daemonID].ExposedTo = append(byID[daemonID].ExposedTo, ref)
			}
		}
	}
	return nil
}

// attachCISlices fills in the slices that use each daemon as their CI daemon,
// leaving out the ones the subject cannot read.
func (s *RunnerService) attachCISlices(ctx context.Context, subjectID string, daemons []*corev1.AgentDaemon) error {
	if len(daemons) == 0 || s.Slices == nil {
		return nil
	}
	ids := make([]string, len(daemons))
	byID := make(map[string]*corev1.AgentDaemon, len(daemons))
	for i, d := range daemons {
		ids[i] = d.Id
		byID[d.Id] = d
		d.CiSlices = nil
		d.CiAccounts = nil
	}
	slices, err := s.Slices.ListByCIDaemon(ctx, ids)
	if err != nil {
		return grpcError(err)
	}
	for _, slice := range slices {
		err := authz.New(s.Auth).Authorize(ctx, subjectID, slice, authz.ActionRead)
		if errors.Is(err, storage.ErrUnauthorized) || errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return grpcError(err)
		}
		if d := byID[slice.CiDaemonId]; d != nil {
			d.CiSlices = append(d.CiSlices, slice.Ref)
		}
	}
	accountsByDaemon, err := s.Slices.ListAccountsByCIDaemon(ctx, ids)
	if err != nil {
		return grpcError(err)
	}
	readableAccount := map[string]bool{}
	for daemonID, accounts := range accountsByDaemon {
		d := byID[daemonID]
		if d == nil {
			continue
		}
		for _, account := range accounts {
			allowed, known := readableAccount[account]
			if !known {
				ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead)
				if err != nil {
					return err
				}
				allowed = ok
				readableAccount[account] = allowed
			}
			if allowed {
				d.CiAccounts = append(d.CiAccounts, account)
			}
		}
	}
	return nil
}

// attachGroups fills in the @account/group handles each daemon's registering
// subject belongs to, among accounts the caller can read.
func (s *RunnerService) attachGroups(ctx context.Context, subjectID string, daemons []*corev1.AgentDaemon) {
	if len(daemons) == 0 || s.Auth == nil || s.Agents == nil {
		return
	}
	ids := make([]string, len(daemons))
	for i, d := range daemons {
		d.Groups = nil
		ids[i] = d.Id
	}
	subjectsByDaemon, err := s.Agents.DaemonSubjects(ctx, ids)
	if err != nil || len(subjectsByDaemon) == 0 {
		return
	}
	accounts := map[string]bool{}
	if slugs, err := s.Auth.ListSubjectAccountSlugs(ctx, subjectID); err == nil {
		for _, slug := range slugs {
			if s := strings.ToLower(strings.TrimSpace(slug)); s != "" {
				accounts[s] = true
			}
		}
	}
	for _, d := range daemons {
		acct := strings.ToLower(strings.TrimSpace(d.Account))
		if acct == "" || accounts[acct] {
			continue
		}
		if ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, acct, authz.ActionRead); err == nil && ok {
			accounts[acct] = true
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
	for _, d := range daemons {
		sub := strings.ToLower(strings.TrimSpace(subjectsByDaemon[d.Id]))
		if sub == "" {
			continue
		}
		handles := groupsBySubject[sub]
		if len(handles) == 0 {
			continue
		}
		seen := map[string]struct{}{}
		unique := make([]string, 0, len(handles))
		for _, h := range handles {
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			unique = append(unique, h)
		}
		sort.Strings(unique)
		d.Groups = unique
	}
}

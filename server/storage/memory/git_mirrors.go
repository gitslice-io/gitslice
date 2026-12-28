package memory

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// GitMirrorStore is the in-memory storage.GitMirrorStore.
type GitMirrorStore struct {
	b *backend

	mu             sync.Mutex
	mirrors        map[string]*storage.GitMirror
	changesetTasks map[changesetMirrorKey]*storage.GitMirrorChangesetTask
	// Now replaces the clock (tests).
	Now func() time.Time
}

type changesetMirrorKey struct {
	sliceID     string
	changesetID string
}

func (s *GitMirrorStore) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

// named fills in the slice's names, or reports that the slice is gone.
func (s *GitMirrorStore) named(m storage.GitMirror) (storage.GitMirror, bool) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	slice := s.b.slices[m.SliceID]
	if slice == nil || slice.GetRef() == nil || s.b.retiredSlices[m.SliceID] {
		return m, false
	}
	m.Account, m.Slice = slice.GetRef().GetAccount(), slice.GetRef().GetSlice()
	return m, true
}

func (s *GitMirrorStore) isActiveSlice(sliceID string) bool {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	slice := s.b.slices[sliceID]
	return slice != nil && slice.GetRef() != nil && !s.b.retiredSlices[sliceID] && !slice.Archived
}

func (s *GitMirrorStore) GetGitMirror(ctx context.Context, sliceID string) (*storage.GitMirror, error) {
	s.mu.Lock()
	m := s.mirrors[strings.TrimSpace(sliceID)]
	if m == nil {
		s.mu.Unlock()
		return nil, storage.ErrNotFound
	}
	copied := *m
	s.mu.Unlock()
	out, ok := s.named(copied)
	if !ok {
		return nil, storage.ErrNotFound
	}
	return &out, nil
}

func (s *GitMirrorStore) PutGitMirror(ctx context.Context, m storage.GitMirror) (*storage.GitMirror, error) {
	if strings.TrimSpace(m.SliceID) == "" || strings.TrimSpace(m.URL) == "" {
		return nil, storage.ErrInvalid
	}
	if m.Branch == "" {
		m.Branch = "main"
	}
	mode := m.EffectiveMode()
	prIdentity := m.EffectivePRIdentity()
	now := s.now()
	s.mu.Lock()
	if s.mirrors == nil {
		s.mirrors = map[string]*storage.GitMirror{}
	}
	seedCommit := strings.TrimSpace(m.LastPushedCommit)
	seedNative := strings.TrimSpace(m.LastPushedNative)
	current := s.mirrors[m.SliceID]
	if current == nil {
		current = &storage.GitMirror{
			SliceID:          m.SliceID,
			CreatedAt:        now,
			LastPushedCommit: seedCommit,
			LastPushedNative: seedNative,
		}
		s.mirrors[m.SliceID] = current
	} else if current.URL != m.URL || current.Branch != m.Branch {
		// Target repository or branch changed; clear the previously synced head
		// (or apply any caller-provided seed commit for the new target).
		current.LastPushedCommit = seedCommit
		current.LastPushedNative = seedNative
		current.LastPushedAt = time.Time{}
	} else if current.LastPushedCommit == "" && seedCommit != "" {
		// Same target with no synced head yet; allow seeding from prior import.
		current.LastPushedCommit = seedCommit
		current.LastPushedNative = seedNative
	}
	current.URL, current.Branch, current.Username, current.TokenSecret, current.CreatedBy = m.URL, m.Branch, m.Username, m.TokenSecret, m.CreatedBy
	current.Mode, current.WebhookSecret, current.PollIntervalSeconds = mode, m.WebhookSecret, m.PollIntervalSeconds
	current.MirrorChangesets, current.ChangesetRefPrefix, current.OpenPullRequests = m.MirrorChangesets, m.ChangesetRefPrefix, m.OpenPullRequests
	current.PRIdentity, current.RequireUserIdentity = prIdentity, m.RequireUserIdentity
	current.UpdatedAt = now
	current.PendingSeq++
	current.NextAttemptAt, current.LeaseUntil, current.Failures, current.LastError = now, time.Time{}, 0, ""
	current.AlertDismissedReason, current.AlertDismissedAt = "", time.Time{}
	s.mu.Unlock()
	return s.GetGitMirror(ctx, m.SliceID)
}

func (s *GitMirrorStore) DeleteGitMirror(ctx context.Context, sliceID string) error {
	sliceID = strings.TrimSpace(sliceID)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.mirrors, sliceID)
	for k := range s.changesetTasks {
		if k.sliceID == sliceID {
			delete(s.changesetTasks, k)
		}
	}
	return nil
}

func (s *GitMirrorStore) ListGitMirrors(ctx context.Context) ([]storage.GitMirror, error) {
	s.mu.Lock()
	all := make([]storage.GitMirror, 0, len(s.mirrors))
	for _, m := range s.mirrors {
		all = append(all, *m)
	}
	s.mu.Unlock()
	var out []storage.GitMirror
	for _, m := range all {
		if named, ok := s.named(m); ok {
			out = append(out, named)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account+"/"+out[i].Slice < out[j].Account+"/"+out[j].Slice })
	return out, nil
}

func (s *GitMirrorStore) ListFailedPushMirrors(ctx context.Context, subjectID string) ([]storage.GitMirror, error) {
	all, err := s.ListGitMirrors(ctx)
	if err != nil {
		return nil, err
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var failed []storage.GitMirror
	for _, m := range all {
		role := s.b.accountMembers[subjectID][m.Account]
		slice := s.b.slices[m.SliceID]
		if (role == "owner" || role == "admin") && slice != nil && !slice.Archived && !s.b.retiredSlices[m.SliceID] && !m.IsFollow() && !m.Paused && m.LastError != "" {
			failed = append(failed, m)
		}
	}
	return failed, nil
}

func (s *GitMirrorStore) MarkGitMirrorsPending(ctx context.Context, sliceIDs []string, now bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range sliceIDs {
		if m := s.mirrors[id]; m != nil {
			m.PendingSeq++
			if now {
				m.NextAttemptAt, m.Failures = s.now(), 0
				m.AlertDismissedReason, m.AlertDismissedAt = "", time.Time{}
			}
		}
	}
	return nil
}

func (s *GitMirrorStore) ClaimDueGitMirrors(ctx context.Context, limit int, lease time.Duration) ([]storage.GitMirror, error) {
	if limit <= 0 {
		limit = 10
	}
	now := s.now()
	s.mu.Lock()
	var claimed []storage.GitMirror
	for _, m := range s.mirrors {
		if len(claimed) >= limit {
			break
		}
		if m.Paused || !m.Pending() || m.NextAttemptAt.After(now) || m.LeaseUntil.After(now) {
			continue
		}
		if !s.isActiveSlice(m.SliceID) {
			continue
		}
		m.LeaseUntil = now.Add(lease)
		claimed = append(claimed, *m)
	}
	s.mu.Unlock()
	var out []storage.GitMirror
	for _, m := range claimed {
		if named, ok := s.named(m); ok {
			out = append(out, named)
		}
	}
	return out, nil
}

func (s *GitMirrorStore) FinishGitMirror(ctx context.Context, sliceID string, push storage.GitMirrorPush) error {
	at := push.At
	if at.IsZero() {
		at = s.now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.mirrors[sliceID]
	if m == nil {
		return nil
	}
	m.LeaseUntil, m.LastAttemptAt = time.Time{}, at
	if push.OK {
		m.PushedSeq = max(m.PushedSeq, push.Seq)
		m.Failures, m.LastError, m.NextAttemptAt = 0, "", at
		m.AlertDismissedReason, m.AlertDismissedAt = "", time.Time{}
		if push.Commit != "" {
			m.LastPushedAt, m.LastPushedCommit, m.LastPushedNative = at, push.Commit, push.Native
		}
		return nil
	}
	m.Failures++
	m.LastError, m.NextAttemptAt = push.Error, push.NextAttemptAt
	return nil
}

func (s *GitMirrorStore) ReleaseGitMirrorLease(ctx context.Context, sliceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.mirrors[strings.TrimSpace(sliceID)]; m != nil {
		m.LeaseUntil = time.Time{}
	}
	return nil
}

func (s *GitMirrorStore) SetGitMirrorPaused(ctx context.Context, sliceID string, paused bool) (*storage.GitMirror, error) {
	sliceID = strings.TrimSpace(sliceID)
	now := s.now()
	s.mu.Lock()
	m := s.mirrors[sliceID]
	if m == nil {
		s.mu.Unlock()
		return nil, storage.ErrNotFound
	}
	m.Paused = paused
	m.LeaseUntil = time.Time{}
	m.UpdatedAt = now
	if !paused {
		m.AlertDismissedReason = ""
		m.AlertDismissedAt = time.Time{}
		m.PendingSeq++
		m.NextAttemptAt = now
		m.Failures = 0
	}
	s.mu.Unlock()
	return s.GetGitMirror(ctx, sliceID)
}

func (s *GitMirrorStore) DismissGitMirrorAlert(ctx context.Context, sliceID, reason string) (*storage.GitMirror, error) {
	sliceID = strings.TrimSpace(sliceID)
	reason = strings.TrimSpace(reason)
	now := s.now()
	s.mu.Lock()
	m := s.mirrors[sliceID]
	if m == nil {
		s.mu.Unlock()
		return nil, storage.ErrNotFound
	}
	m.AlertDismissedReason = reason
	if reason != "" {
		m.AlertDismissedAt = now
	} else {
		m.AlertDismissedAt = time.Time{}
	}
	m.UpdatedAt = now
	s.mu.Unlock()
	return s.GetGitMirror(ctx, sliceID)
}

func (s *GitMirrorStore) namedTask(t storage.GitMirrorChangesetTask) (storage.GitMirrorChangesetTask, bool) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	slice := s.b.slices[t.SliceID]
	if slice == nil || slice.GetRef() == nil || s.b.retiredSlices[t.SliceID] {
		return t, false
	}
	t.Account, t.Slice = slice.GetRef().GetAccount(), slice.GetRef().GetSlice()
	return t, true
}

func (s *GitMirrorStore) EnqueueChangesetMirror(ctx context.Context, sliceID, changesetID, patchsetID, action string) error {
	sliceID = strings.TrimSpace(sliceID)
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	action = strings.TrimSpace(action)
	if sliceID == "" || changesetID == "" {
		return storage.ErrInvalid
	}
	if action != storage.GitMirrorChangesetActionPush && action != storage.GitMirrorChangesetActionDelete {
		return storage.ErrInvalid
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mirrors[sliceID] == nil {
		return nil
	}
	if s.changesetTasks == nil {
		s.changesetTasks = map[changesetMirrorKey]*storage.GitMirrorChangesetTask{}
	}
	key := changesetMirrorKey{sliceID: sliceID, changesetID: changesetID}
	task := s.changesetTasks[key]
	if task == nil {
		s.changesetTasks[key] = &storage.GitMirrorChangesetTask{
			SliceID:       sliceID,
			ChangesetID:   changesetID,
			PatchsetID:    patchsetID,
			Action:        action,
			PendingSeq:    1,
			PushedSeq:     0,
			NextAttemptAt: now,
			UpdatedAt:     now,
		}
		return nil
	}
	if patchsetID != "" {
		task.PatchsetID = patchsetID
	}
	task.Action = action
	task.PendingSeq++
	task.NextAttemptAt = now
	task.Failures = 0
	task.UpdatedAt = now
	return nil
}

func (s *GitMirrorStore) ClaimDueChangesetMirrors(ctx context.Context, limit int, lease time.Duration) ([]storage.GitMirrorChangesetTask, error) {
	if limit <= 0 {
		limit = 10
	}
	now := s.now()
	s.mu.Lock()
	var due []*storage.GitMirrorChangesetTask
	for _, t := range s.changesetTasks {
		if m := s.mirrors[t.SliceID]; m == nil || m.Paused {
			continue
		}
		if !t.Pending() || t.NextAttemptAt.After(now) || t.LeaseUntil.After(now) {
			continue
		}
		if !s.isActiveSlice(t.SliceID) {
			continue
		}
		due = append(due, t)
	}
	sort.Slice(due, func(i, j int) bool {
		if !due[i].NextAttemptAt.Equal(due[j].NextAttemptAt) {
			return due[i].NextAttemptAt.Before(due[j].NextAttemptAt)
		}
		if due[i].SliceID != due[j].SliceID {
			return due[i].SliceID < due[j].SliceID
		}
		return due[i].ChangesetID < due[j].ChangesetID
	})
	if len(due) > limit {
		due = due[:limit]
	}
	claimed := make([]storage.GitMirrorChangesetTask, 0, len(due))
	for _, t := range due {
		t.LeaseUntil = now.Add(lease)
		t.UpdatedAt = now
		claimed = append(claimed, *t)
	}
	s.mu.Unlock()
	out := make([]storage.GitMirrorChangesetTask, 0, len(claimed))
	for _, t := range claimed {
		if named, ok := s.namedTask(t); ok {
			out = append(out, named)
		}
	}
	return out, nil
}

func (s *GitMirrorStore) FinishChangesetMirror(ctx context.Context, sliceID, changesetID string, seq int64, ok bool, gitSHA, patchsetID, ref, errMsg string, nextAttemptAt time.Time) error {
	sliceID = strings.TrimSpace(sliceID)
	changesetID = strings.TrimSpace(changesetID)
	at := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.changesetTasks[changesetMirrorKey{sliceID: sliceID, changesetID: changesetID}]
	if t == nil {
		return nil
	}
	t.LeaseUntil = time.Time{}
	t.UpdatedAt = at
	if ref != "" {
		t.Ref = ref
	}
	if ok {
		t.PushedSeq = max(t.PushedSeq, seq)
		t.Failures = 0
		t.LastError = ""
		t.NextAttemptAt = at
		if gitSHA != "" {
			t.LastGitSHA = gitSHA
		}
		if patchsetID != "" {
			t.LastPatchsetID = patchsetID
		}
		return nil
	}
	if nextAttemptAt.IsZero() {
		nextAttemptAt = at
	}
	t.Failures++
	t.LastError = errMsg
	t.NextAttemptAt = nextAttemptAt
	return nil
}

func (s *GitMirrorStore) ReleaseChangesetMirrorLease(ctx context.Context, sliceID, changesetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := changesetMirrorKey{sliceID: strings.TrimSpace(sliceID), changesetID: strings.TrimSpace(changesetID)}
	if t := s.changesetTasks[key]; t != nil {
		t.LeaseUntil = time.Time{}
	}
	return nil
}

func (s *GitMirrorStore) RenewChangesetMirrorLease(ctx context.Context, sliceID, changesetID string, lease time.Duration) error {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	key := changesetMirrorKey{sliceID: strings.TrimSpace(sliceID), changesetID: strings.TrimSpace(changesetID)}
	if t := s.changesetTasks[key]; t != nil && !t.LeaseUntil.IsZero() {
		t.LeaseUntil = now.Add(lease)
	}
	return nil
}

func (s *GitMirrorStore) ResetPendingChangesetMirrors(ctx context.Context, sliceID string) error {
	sliceID = strings.TrimSpace(sliceID)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.changesetTasks {
		if t.SliceID == sliceID && t.Pending() {
			t.NextAttemptAt = now
			t.Failures = 0
			t.LeaseUntil = time.Time{}
			t.UpdatedAt = now
		}
	}
	return nil
}

func (s *GitMirrorStore) ListChangesetMirrors(ctx context.Context, sliceID string) ([]storage.GitMirrorChangesetTask, error) {
	sliceID = strings.TrimSpace(sliceID)
	s.mu.Lock()
	var matched []storage.GitMirrorChangesetTask
	for _, t := range s.changesetTasks {
		if t.SliceID == sliceID {
			matched = append(matched, *t)
		}
	}
	s.mu.Unlock()
	var out []storage.GitMirrorChangesetTask
	for _, t := range matched {
		if named, ok := s.namedTask(t); ok {
			out = append(out, named)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ChangesetID < out[j].ChangesetID })
	return out, nil
}

func (s *GitMirrorStore) SetChangesetMirrorPR(ctx context.Context, sliceID, changesetID string, pr storage.GitMirrorChangesetPR) error {
	sliceID = strings.TrimSpace(sliceID)
	changesetID = strings.TrimSpace(changesetID)
	if sliceID == "" || changesetID == "" {
		return storage.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.changesetTasks[changesetMirrorKey{sliceID: sliceID, changesetID: changesetID}]
	if t == nil {
		return nil
	}
	if pr.Number > 0 {
		t.PRNumber = pr.Number
	}
	if url := strings.TrimSpace(pr.URL); url != "" {
		t.PRURL = url
	}
	if state := strings.TrimSpace(pr.State); state != "" {
		t.PRState = state
	}
	if sha := strings.TrimSpace(pr.MergeCommitSHA); sha != "" {
		t.PRMergeCommitSHA = sha
	}
	t.UpdatedAt = s.now()
	return nil
}

func (s *GitMirrorStore) GetChangesetMirrorByChangeset(ctx context.Context, changesetID string) (*storage.GitMirrorChangesetTask, error) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return nil, storage.ErrNotFound
	}
	s.mu.Lock()
	var best *storage.GitMirrorChangesetTask
	for _, t := range s.changesetTasks {
		if t.ChangesetID != changesetID {
			continue
		}
		if best == nil || t.UpdatedAt.After(best.UpdatedAt) {
			copied := *t
			best = &copied
		}
	}
	s.mu.Unlock()
	if best == nil {
		return nil, storage.ErrNotFound
	}
	named, ok := s.namedTask(*best)
	if !ok {
		return nil, storage.ErrNotFound
	}
	return &named, nil
}

func (s *GitMirrorStore) GetChangesetMirrorsByChangesets(ctx context.Context, changesetIDs []string) (map[string]storage.GitMirrorChangesetTask, error) {
	out := make(map[string]storage.GitMirrorChangesetTask)
	if len(changesetIDs) == 0 {
		return out, nil
	}
	want := make(map[string]struct{}, len(changesetIDs))
	for _, id := range changesetIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = struct{}{}
		}
	}
	s.mu.Lock()
	bestByID := make(map[string]storage.GitMirrorChangesetTask)
	for _, t := range s.changesetTasks {
		if _, ok := want[t.ChangesetID]; !ok {
			continue
		}
		prev, exists := bestByID[t.ChangesetID]
		if !exists || t.UpdatedAt.After(prev.UpdatedAt) {
			bestByID[t.ChangesetID] = *t
		}
	}
	s.mu.Unlock()
	for id, t := range bestByID {
		if named, ok := s.namedTask(t); ok {
			out[id] = named
		}
	}
	return out, nil
}

var (
	_ storage.GitMirrorStore          = (*GitMirrorStore)(nil)
	_ storage.GitMirrorChangesetStore = (*GitMirrorStore)(nil)
)

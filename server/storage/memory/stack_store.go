package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func (s *ChangesetStore) CreateStack(ctx context.Context, subjectID string, req *corev1.CreateStackRequest) (*corev1.ChangesetStack, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if req.AuthoringSlice == nil {
		return nil, storage.ErrInvalid
	}
	sliceID := s.b.sliceRefs[sliceRefKey(req.AuthoringSlice)]
	if sliceID == "" {
		return nil, storage.ErrNotFound
	}
	targetRef := strings.TrimSpace(req.TargetRef)
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	if err := s.b.checkGlobalRefFreezeLocked("create_stack", targetRef); err != nil {
		return nil, err
	}
	baseCommitID := req.BaseCommitId
	if baseCommitID == "" {
		ref := s.b.refs[targetRef]
		if ref == nil {
			return nil, storage.ErrNotFound
		}
		baseCommitID = ref.CommitId
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	stack := &corev1.ChangesetStack{
		Id:             s.b.nextIDLocked("stk"),
		AuthoringSlice: cloneSliceRef(req.AuthoringSlice),
		TargetRef:      targetRef,
		BaseCommitId:   baseCommitID,
		Title:          strings.TrimSpace(req.Title),
		Status:         "open",
		CreatedBy:      strings.TrimSpace(subjectID),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	s.b.stacks[stack.Id] = cloneStack(stack)
	return cloneStack(stack), nil
}

func (s *ChangesetStore) GetStack(ctx context.Context, stackID string) (*corev1.ChangesetStack, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	stack := s.b.stacks[strings.TrimSpace(stackID)]
	if stack == nil {
		return nil, storage.ErrNotFound
	}
	return s.b.hydrateStackLocked(stack), nil
}

func (s *ChangesetStore) ListStacks(ctx context.Context, req *corev1.ListStacksRequest) ([]*corev1.ChangesetStack, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	limit := int(req.Limit)
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	status := strings.TrimSpace(req.Status)
	out := make([]*corev1.ChangesetStack, 0, len(s.b.stacks))
	for _, stack := range s.b.stacks {
		if req.AuthoringSlice != nil && !sameSliceRef(stack.AuthoringSlice, req.AuthoringSlice) {
			continue
		}
		if status != "" && stack.Status != status {
			continue
		}
		if status == "" && stack.Status == "closed" {
			continue
		}
		out = append(out, s.b.hydrateStackLocked(stack))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt == out[j].UpdatedAt {
			return out[i].Id < out[j].Id
		}
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *ChangesetStore) SetStackBaseCommit(ctx context.Context, stackID, baseCommitID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	stack := s.b.stacks[strings.TrimSpace(stackID)]
	if stack == nil {
		return storage.ErrNotFound
	}
	baseCommitID = strings.TrimSpace(baseCommitID)
	if baseCommitID == "" {
		return storage.ErrInvalid
	}
	stack.BaseCommitId = baseCommitID
	stack.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return nil
}

func (s *ChangesetStore) SetStackStatus(ctx context.Context, stackID, stackStatus string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	stack := s.b.stacks[strings.TrimSpace(stackID)]
	if stack == nil {
		return storage.ErrNotFound
	}
	stackStatus = strings.TrimSpace(stackStatus)
	if stackStatus == "" {
		return storage.ErrInvalid
	}
	if stack.Status == "closed" && stackStatus != "closed" {
		return nil
	}
	stack.Status = stackStatus
	stack.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return nil
}

func (s *ChangesetStore) MoveStackEntry(ctx context.Context, req *corev1.MoveStackEntryRequest) (*corev1.ChangesetStack, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	stack := s.b.stacks[strings.TrimSpace(req.StackId)]
	if stack == nil {
		return nil, storage.ErrNotFound
	}
	entry := stackEntryByChangeset(stack, strings.TrimSpace(req.ChangesetId))
	if entry == nil {
		return nil, storage.ErrNotFound
	}
	if cs := s.b.changesets[entry.ChangesetId]; cs == nil {
		return nil, storage.ErrNotFound
	} else if cs.Status != "draft" {
		return nil, storage.ErrConflict
	}
	s.b.reorderStackSiblingLocked(stack, entry, req.SiblingOrder)
	s.b.recomputeStackDisplayLocked(stack)
	stack.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return s.b.hydrateStackLocked(stack), nil
}

func (s *ChangesetStore) ReparentStackEntry(ctx context.Context, req *corev1.ReparentStackEntryRequest) (*corev1.ChangesetStack, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	stack := s.b.stacks[strings.TrimSpace(req.StackId)]
	if stack == nil {
		return nil, storage.ErrNotFound
	}
	entry := stackEntryByChangeset(stack, strings.TrimSpace(req.ChangesetId))
	if entry == nil {
		return nil, storage.ErrNotFound
	}
	cs := s.b.changesets[entry.ChangesetId]
	if cs == nil {
		return nil, storage.ErrNotFound
	}
	if cs.Status != "draft" {
		return nil, storage.ErrConflict
	}
	newParentID := strings.TrimSpace(req.NewParentChangesetId)
	newParentPatchsetID := strings.TrimSpace(req.NewParentPatchsetId)
	if newParentID == "" {
		newParentPatchsetID = ""
	} else if parentEntry := stackEntryByChangeset(stack, newParentID); parentEntry != nil {
		parent := s.b.changesets[newParentID]
		if parent == nil {
			return nil, storage.ErrInvalid
		}
		if parent.Status == "abandoned" {
			return nil, storage.ErrConflict
		}
		if s.b.stackEntryHasAncestorLocked(stack, newParentID, entry.ChangesetId) {
			return nil, storage.ErrConflict
		}
		if newParentPatchsetID == "" {
			newParentPatchsetID = parent.CurrentPatchsetId
		}
		if newParentPatchsetID == "" || newParentPatchsetID != parent.CurrentPatchsetId {
			return nil, storage.ErrConflict
		}
	} else {
		// Cross-stack reparent onto a parent in another open stack on the same slice.
		parent := s.b.changesets[newParentID]
		if parent == nil || strings.TrimSpace(parent.StackId) == "" || parent.StackId == stack.Id {
			return nil, storage.ErrInvalid
		}
		targetStack := s.b.stacks[strings.TrimSpace(parent.StackId)]
		if targetStack == nil {
			return nil, storage.ErrInvalid
		}
		if targetStack.Status == "closed" {
			return nil, storage.ErrConflict
		}
		if !sameSliceRef(stack.AuthoringSlice, targetStack.AuthoringSlice) || stack.TargetRef != targetStack.TargetRef {
			return nil, storage.ErrInvalid
		}
		if parent.Status == "abandoned" || parent.Status == "submitted" {
			return nil, storage.ErrConflict
		}
		if stackEntryByChangeset(targetStack, newParentID) == nil {
			return nil, storage.ErrInvalid
		}
		if newParentPatchsetID == "" {
			newParentPatchsetID = parent.CurrentPatchsetId
		}
		if newParentPatchsetID == "" || newParentPatchsetID != parent.CurrentPatchsetId {
			return nil, storage.ErrConflict
		}
		descendants := s.b.stackSubtreeIDsLocked(stack, entry.ChangesetId)
		for id := range descendants {
			descCS := s.b.changesets[id]
			if descCS == nil {
				return nil, storage.ErrNotFound
			}
			if descCS.Status != "draft" {
				return nil, storage.ErrConflict
			}
		}
		remaining := make([]*corev1.ChangesetStackEntry, 0, len(stack.Entries)-len(descendants))
		var movedEntry *corev1.ChangesetStackEntry
		for _, candidate := range stack.Entries {
			if candidate == nil {
				continue
			}
			if _, ok := descendants[candidate.ChangesetId]; ok {
				next := cloneStackEntry(candidate)
				next.StackId = targetStack.Id
				next.State = "needs_restack"
				if next.ChangesetId == entry.ChangesetId {
					next.ParentChangesetId = newParentID
					next.ParentPatchsetId = newParentPatchsetID
					movedEntry = next
				}
				targetStack.Entries = append(targetStack.Entries, next)
				if descCS := s.b.changesets[next.ChangesetId]; descCS != nil {
					descCS.StackId = targetStack.Id
					if next.ChangesetId == entry.ChangesetId {
						descCS.ParentChangesetId = newParentID
						descCS.ParentPatchsetId = newParentPatchsetID
						descCS.BaseKind = "patchset"
					}
				}
				continue
			}
			remaining = append(remaining, candidate)
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		stack.Entries = remaining
		stack.UpdatedAt = now
		s.b.recomputeStackDisplayLocked(stack)
		s.b.refreshStackRootAndActiveLocked(stack, "")
		if len(stack.Entries) == 0 {
			stack.Status = "closed"
			stack.UpdatedAt = now
		} else {
			s.b.refreshStackStatusLocked(stack.Id)
		}
		s.b.reorderStackSiblingLocked(targetStack, movedEntry, req.SiblingOrder)
		s.b.recomputeStackDisplayLocked(targetStack)
		s.b.refreshStackRootAndActiveLocked(targetStack, entry.ChangesetId)
		return s.b.hydrateStackLocked(targetStack), nil
	}
	entry.ParentChangesetId = newParentID
	entry.ParentPatchsetId = newParentPatchsetID
	entry.State = "needs_restack"
	cs.ParentChangesetId = newParentID
	cs.ParentPatchsetId = newParentPatchsetID
	if newParentID == "" {
		cs.BaseKind = "commit"
	} else {
		cs.BaseKind = "patchset"
	}
	s.b.markSubtreeStateLocked(stack, entry.ChangesetId, "needs_restack")
	s.b.reorderStackSiblingLocked(stack, entry, req.SiblingOrder)
	s.b.recomputeStackDisplayLocked(stack)
	s.b.refreshStackRootAndActiveLocked(stack, entry.ChangesetId)
	return s.b.hydrateStackLocked(stack), nil
}

func (s *ChangesetStore) DetachStackEntry(ctx context.Context, subjectID string, req *corev1.DetachStackEntryRequest) (*corev1.DetachStackEntryResponse, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	source := s.b.stacks[strings.TrimSpace(req.StackId)]
	if source == nil {
		return nil, storage.ErrNotFound
	}
	entry := stackEntryByChangeset(source, strings.TrimSpace(req.ChangesetId))
	if entry == nil {
		return nil, storage.ErrNotFound
	}
	cs := s.b.changesets[entry.ChangesetId]
	if cs == nil {
		return nil, storage.ErrNotFound
	}
	if cs.Status != "draft" {
		return nil, storage.ErrConflict
	}
	descendants := s.b.stackSubtreeIDsLocked(source, entry.ChangesetId)
	if entry.ParentChangesetId == "" {
		hasClosedOther := false
		for _, candidate := range source.Entries {
			if candidate == nil {
				continue
			}
			if _, inSubtree := descendants[candidate.ChangesetId]; inSubtree {
				continue
			}
			if other := s.b.changesets[candidate.ChangesetId]; other != nil && (other.Status == "submitted" || other.Status == "abandoned") {
				hasClosedOther = true
				break
			}
		}
		if !hasClosedOther {
			return nil, storage.ErrInvalid
		}
	}
	for id := range descendants {
		child := s.b.changesets[id]
		if child == nil {
			return nil, storage.ErrNotFound
		}
		if child.Status != "draft" {
			return nil, storage.ErrConflict
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = strings.TrimSpace(cs.Title)
	}
	if title == "" {
		title = strings.TrimSpace(source.Title)
	}
	if title == "" {
		title = "Detached stack"
	}
	detached := &corev1.ChangesetStack{
		Id:             s.b.nextIDLocked("stk"),
		AuthoringSlice: cloneSliceRef(source.AuthoringSlice),
		TargetRef:      source.TargetRef,
		BaseCommitId:   source.BaseCommitId,
		Title:          title,
		Status:         "open",
		ActiveEntryId:  entry.ChangesetId,
		RootEntryId:    entry.ChangesetId,
		CreatedBy:      strings.TrimSpace(subjectID),
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	remaining := make([]*corev1.ChangesetStackEntry, 0, len(source.Entries)-len(descendants))
	for _, candidate := range source.Entries {
		if candidate == nil {
			continue
		}
		if _, ok := descendants[candidate.ChangesetId]; ok {
			next := cloneStackEntry(candidate)
			next.StackId = detached.Id
			next.State = "needs_restack"
			if next.ChangesetId == entry.ChangesetId {
				next.ParentChangesetId = ""
				next.ParentPatchsetId = ""
				next.SiblingOrder = 1
			}
			detached.Entries = append(detached.Entries, next)
			if child := s.b.changesets[next.ChangesetId]; child != nil {
				child.StackId = detached.Id
				child.ParentChangesetId = next.ParentChangesetId
				child.ParentPatchsetId = next.ParentPatchsetId
				if next.ChangesetId == entry.ChangesetId {
					child.BaseKind = "commit"
				}
			}
			continue
		}
		remaining = append(remaining, candidate)
	}
	source.Entries = remaining
	source.UpdatedAt = now
	s.b.stacks[detached.Id] = detached
	s.b.recomputeStackDisplayLocked(source)
	s.b.refreshStackRootAndActiveLocked(source, "")
	s.b.refreshStackStatusLocked(source.Id)
	s.b.recomputeStackDisplayLocked(detached)
	return &corev1.DetachStackEntryResponse{
		SourceStack:   s.b.hydrateStackLocked(source),
		DetachedStack: s.b.hydrateStackLocked(detached),
	}, nil
}

package mcpserver

import (
	"context"
	"encoding/json"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func (b *Backend) requireStacks() (StackClient, error) {
	sc := b.stacks()
	if sc == nil {
		return nil, newUserError("stacks_unavailable", "stack operations are not configured on this MCP server", "")
	}
	return sc, nil
}

func (b *Backend) resolveStackID(ctx context.Context, stackArg, changesetArg string) (string, string, error) {
	stackID := strings.TrimSpace(stackArg)
	csArg := strings.TrimSpace(changesetArg)
	var resolvedCSID string
	if csArg != "" {
		cs, err := b.changesets().GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: csArg})
		if err != nil {
			return "", "", err
		}
		resolvedCSID = cs.GetId()
		if stackID == "" {
			stackID = cs.GetStackId()
		}
	}
	if stackID == "" {
		return "", "", newUserError("stack_required", "pass stack or changeset to identify a stack", "")
	}
	return stackID, resolvedCSID, nil
}

func (b *Backend) formatStack(stack *corev1.ChangesetStack) map[string]any {
	entries := make([]map[string]any, 0, len(stack.GetEntries()))
	for _, entry := range stack.GetEntries() {
		if entry == nil {
			continue
		}
		handle := model.ShortChangesetID(entry.GetChangesetId())
		if handle == "" {
			handle = entry.GetChangesetId()
		}
		row := map[string]any{
			"changeset":    handle,
			"changeset_id": entry.GetChangesetId(),
			"depth":        entry.GetDepth(),
			"state":        entry.GetState(),
		}
		if entry.GetParentChangesetId() != "" {
			parentHandle := model.ShortChangesetID(entry.GetParentChangesetId())
			if parentHandle == "" {
				parentHandle = entry.GetParentChangesetId()
			}
			row["parent_changeset"] = parentHandle
		}
		if cs := entry.GetChangeset(); cs != nil {
			row["title"] = cs.GetTitle()
			row["status"] = cs.GetStatus()
			row["patchset"] = cs.GetCurrentPatchsetNumber()
			if cs.GetSubmitBlockedReason() != "" && cs.GetStatus() != "submitted" {
				row["blocked_reason"] = cs.GetSubmitBlockedReason()
			}
		}
		if b.deps.WebResourceURL != nil {
			if url := b.deps.WebResourceURL("/cs/" + handle); url != "" {
				row["url"] = url
			}
		}
		entries = append(entries, row)
	}
	return map[string]any{
		"stack_id":       stack.GetId(),
		"status":         stack.GetStatus(),
		"base_commit_id": stack.GetBaseCommitId(),
		"entries":        entries,
	}
}

func (b *Backend) getStack(ctx context.Context, raw json.RawMessage) (any, error) {
	sc, err := b.requireStacks()
	if err != nil {
		return nil, err
	}
	var args struct {
		Stack     string `json:"stack"`
		Changeset string `json:"changeset"`
		Slice     string `json:"slice"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, badArgs(err)
		}
	}
	if strings.TrimSpace(args.Stack) == "" && strings.TrimSpace(args.Changeset) == "" {
		s, err := b.slice(ctx, args.Slice)
		if err != nil {
			return nil, err
		}
		listed, err := sc.ListStacks(b.ctx(ctx), &corev1.ListStacksRequest{AuthoringSlice: s.Ref})
		if err != nil {
			return nil, err
		}
		stacks := make([]map[string]any, 0, len(listed.GetStacks()))
		for _, st := range listed.GetStacks() {
			stacks = append(stacks, b.formatStack(st))
		}
		return map[string]any{"stacks": stacks}, nil
	}
	stackID, _, err := b.resolveStackID(ctx, args.Stack, args.Changeset)
	if err != nil {
		return nil, err
	}
	stack, err := sc.GetStack(b.ctx(ctx), &corev1.GetStackRequest{StackId: stackID})
	if err != nil {
		return nil, err
	}
	return b.formatStack(stack), nil
}

func (b *Backend) restack(ctx context.Context, raw json.RawMessage) (any, error) {
	sc, err := b.requireStacks()
	if err != nil {
		return nil, err
	}
	var args struct {
		Stack           string `json:"stack"`
		Changeset       string `json:"changeset"`
		StartChangeset  string `json:"start_changeset"`
		IncludeSiblings bool   `json:"include_siblings"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, badArgs(err)
		}
	}
	stackID, resolvedCSID, err := b.resolveStackID(ctx, args.Stack, args.Changeset)
	if err != nil {
		return nil, err
	}
	start := strings.TrimSpace(args.StartChangeset)
	if start == "" {
		start = resolvedCSID
	}
	res, err := sc.Restack(b.ctx(ctx), &corev1.RestackRequest{
		StackId:          stackID,
		StartChangesetId: start,
		IncludeSiblings:  args.IncludeSiblings,
	})
	if err != nil {
		return nil, err
	}
	updated := make([]map[string]any, 0, len(res.GetEntries()))
	for _, cs := range res.GetEntries() {
		if cs == nil {
			continue
		}
		item := b.changesetHeader(cs)
		item["patchset"] = cs.GetCurrentPatchsetNumber()
		if cur := currentPatchset(cs); cur != nil && len(cur.GetConflicts()) > 0 {
			conflicts := make([]string, 0, len(cur.GetConflicts()))
			for _, c := range cur.GetConflicts() {
				conflicts = append(conflicts, c.GetPath())
			}
			item["conflicts"] = conflicts
		}
		updated = append(updated, item)
	}
	return map[string]any{
		"stack_id": res.GetStackId(),
		"status":   res.GetStatus(),
		"updated":  updated,
	}, nil
}

func (b *Backend) submitStack(ctx context.Context, raw json.RawMessage) (any, error) {
	sc, err := b.requireStacks()
	if err != nil {
		return nil, err
	}
	var args struct {
		Stack       string `json:"stack"`
		Changeset   string `json:"changeset"`
		SubtreeRoot string `json:"subtree_root"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, badArgs(err)
		}
	}
	stackID, _, err := b.resolveStackID(ctx, args.Stack, args.Changeset)
	if err != nil {
		return nil, err
	}
	res, err := sc.SubmitStack(b.ctx(ctx), &corev1.SubmitStackRequest{
		StackId:                stackID,
		SubtreeRootChangesetId: strings.TrimSpace(args.SubtreeRoot),
	})
	if err != nil {
		return nil, err
	}
	results := make([]map[string]any, 0, len(res.GetResults()))
	for _, r := range res.GetResults() {
		if r == nil {
			continue
		}
		handle := model.ShortChangesetID(r.GetChangesetId())
		if handle == "" {
			handle = r.GetChangesetId()
		}
		row := map[string]any{
			"changeset":    handle,
			"changeset_id": r.GetChangesetId(),
			"status":       r.GetStatus(),
		}
		if r.GetCommitId() != "" {
			row["commit_id"] = r.GetCommitId()
		}
		if r.GetBlockedReason() != "" {
			row["blocked_reason"] = r.GetBlockedReason()
		}
		results = append(results, row)
	}
	return map[string]any{
		"stack_id": res.GetStackId(),
		"status":   res.GetStatus(),
		"results":  results,
	}, nil
}

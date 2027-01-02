package service

import (
	"context"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func runnerServedAccounts(ctx context.Context, runner *corev1.Runner, runners storage.RunnerStore, slices storage.SliceStore) []string {
	if runner == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		slug := strings.ToLower(strings.TrimSpace(raw))
		if slug == "" {
			return
		}
		if _, dup := seen[slug]; dup {
			return
		}
		seen[slug] = struct{}{}
		out = append(out, slug)
	}
	add(runner.GetAccount())
	id := strings.TrimSpace(runner.GetId())
	if id == "" || runners == nil {
		return out
	}
	if byRunner, err := runners.ListAccountsByRunnerPool(ctx, []string{id}); err == nil {
		for _, acct := range byRunner[id] {
			add(acct)
		}
	}
	if slices != nil {
		if sliceIDsByRunner, err := runners.ListSliceIDsByRunnerPool(ctx, []string{id}); err == nil {
			for _, sid := range sliceIDsByRunner[id] {
				if sl, serr := slices.Get(ctx, sid); serr == nil && sl != nil {
					add(sl.GetRef().GetAccount())
				}
			}
		}
		if exposures, err := runners.ListRunnerExposures(ctx, []string{id}); err == nil {
			for _, sid := range exposures[id] {
				if sl, serr := slices.Get(ctx, sid); serr == nil && sl != nil {
					add(sl.GetRef().GetAccount())
				}
			}
		}
	}
	return out
}

func runnerAuthorizedForAccount(ctx context.Context, runner *corev1.Runner, account string, runners storage.RunnerStore, slices storage.SliceStore) (enrolled bool, exposed bool) {
	if runner == nil {
		return false, false
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return false, false
	}
	if strings.EqualFold(strings.TrimSpace(runner.GetAccount()), account) {
		return true, true
	}
	id := strings.TrimSpace(runner.GetId())
	if id == "" || runners == nil {
		return false, false
	}
	if pool, _, err := runners.GetAccountRunnerPool(ctx, account); err == nil {
		for _, pid := range pool {
			if pid == id {
				enrolled = true
				break
			}
		}
	}
	if slices != nil {
		if sliceIDsByRunner, err := runners.ListSliceIDsByRunnerPool(ctx, []string{id}); err == nil {
			for _, sid := range sliceIDsByRunner[id] {
				if sl, serr := slices.Get(ctx, sid); serr == nil && sl != nil && strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
					enrolled = true
					break
				}
			}
		}
		if exposures, err := runners.ListRunnerExposures(ctx, []string{id}); err == nil {
			for _, sid := range exposures[id] {
				if sl, serr := slices.Get(ctx, sid); serr == nil && sl != nil && strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
					exposed = true
					break
				}
			}
		}
	}
	return enrolled, exposed
}

func canInjectRunSecrets(ctx context.Context, wfStore storage.WorkflowV2Store, inv storage.WorkflowInvocationRecord, run storage.WorkflowRunRecord) bool {
	if inv.IsPreview {
		return false
	}
	if inv.TrustLevel == "trusted" {
		return true
	}
	if wfStore != nil && run.ChangesetID != "" && run.PatchsetID != "" {
		if _, err := wfStore.GetPatchsetSecretAllowance(ctx, run.ChangesetID, run.PatchsetID); err == nil {
			return true
		}
	}
	return false
}

func accountHomeSliceID(ctx context.Context, slices storage.SliceStore, account string) string {
	if slices == nil {
		return ""
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return ""
	}
	sl, err := slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: "home"})
	if err != nil || sl == nil {
		return ""
	}
	return sl.GetId()
}

func accountAssociatedRunners(ctx context.Context, account string, runners storage.RunnerStore, slices storage.SliceStore) []*corev1.Runner {
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" || runners == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []*corev1.Runner
	add := func(r *corev1.Runner) {
		if r == nil {
			return
		}
		id := strings.TrimSpace(r.GetId())
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, r)
	}
	if own, err := runners.ListRunnersForAccounts(ctx, []string{account}); err == nil {
		for _, r := range own {
			add(r)
		}
	}
	extraIDs := map[string]struct{}{}
	if pool, _, err := runners.GetAccountRunnerPool(ctx, account); err == nil {
		for _, id := range pool {
			if id = strings.TrimSpace(id); id != "" && !seen[id] {
				extraIDs[id] = struct{}{}
			}
		}
	}
	if slices != nil {
		var sliceIDs []string
		after := ""
		for {
			batch, next, err := slices.ListSorted(ctx, account, "all", "", after, 200, false, storage.SliceSortName)
			if err != nil {
				break
			}
			for _, sl := range batch {
				if sl == nil {
					continue
				}
				if sid := strings.TrimSpace(sl.GetId()); sid != "" {
					sliceIDs = append(sliceIDs, sid)
				}
				for _, id := range sl.GetRunnerIds() {
					if id = strings.TrimSpace(id); id != "" && !seen[id] {
						extraIDs[id] = struct{}{}
					}
				}
			}
			if next == "" || len(batch) == 0 {
				break
			}
			after = next
		}
		if len(sliceIDs) > 0 {
			if exposed, err := runners.ListRunnersExposedToSlices(ctx, sliceIDs); err == nil {
				for _, r := range exposed {
					add(r)
				}
			}
		}
	}
	if len(extraIDs) > 0 {
		ids := make([]string, 0, len(extraIDs))
		for id := range extraIDs {
			ids = append(ids, id)
		}
		if byID, err := runners.GetRunnersByIDs(ctx, ids); err == nil {
			for _, r := range byID {
				add(r)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].GetCreatedAt() < out[j].GetCreatedAt() })
	return out
}

// runnerMatchesWorkflowRun enforces strict trust-class, label, host_exec, and
// agent harness matching (C4): hosted runs NEVER match self-hosted runners.
func runnerMatchesWorkflowRun(r *corev1.Runner, ownerSubject string, run storage.WorkflowRunRecord, wf workflowspec.CompiledWorkflow) bool {
	if r == nil || isEventsOnlyRunnerRuntime(r.GetRuntime()) {
		return false
	}
	if run.ExecutionTarget != "runner" || run.TrustClass == string(workflowspec.TrustClassHosted) {
		return false
	}
	wf = effectiveWorkflowForRun(wf, run)
	meta := r.GetMetadata()
	if wf.ExecutorKind == workflowspec.ExecutorAgent && wf.Agent != nil {
		reqHarness := strings.ToLower(strings.TrimSpace(wf.Agent.Harness))
		if reqHarness != "" {
			matched := false
			if meta != nil {
				for _, h := range meta.GetAgentHarnesses() {
					if strings.EqualFold(strings.TrimSpace(h), reqHarness) {
						matched = true
						break
					}
				}
			}
			if !matched {
				return false
			}
		}
	}
	if wf.RunsOn == nil {
		return true
	}
	if wf.RunsOn.HostExec && (meta == nil || !meta.GetAllowHostExec()) {
		return false
	}
	if wf.RunsOn.TrustClass == workflowspec.TrustClassPool {
		if wf.RunsOn.OS != "" && (meta == nil || !strings.EqualFold(meta.GetOs(), wf.RunsOn.OS)) {
			return false
		}
		if wf.RunsOn.Arch != "" && (meta == nil || !strings.EqualFold(meta.GetArch(), wf.RunsOn.Arch)) {
			return false
		}
		if len(wf.RunsOn.Labels) > 0 {
			have := runnerLabelSet(r)
			for _, req := range wf.RunsOn.Labels {
				if !have[strings.ToLower(strings.TrimSpace(req))] {
					return false
				}
			}
		}
		return true
	}
	if wf.RunsOn.TrustClass == workflowspec.TrustClassSelfHosted && len(wf.RunsOn.Targets) > 0 {
		have := runnerLabelSet(r)
		rid := strings.ToLower(strings.TrimSpace(r.GetId()))
		owner := strings.ToLower(strings.TrimSpace(ownerSubject))
		for _, t := range wf.RunsOn.Targets {
			norm := strings.ToLower(strings.TrimSpace(t))
			if norm == "" {
				continue
			}
			if norm == rid || (owner != "" && norm == owner) || have[norm] {
				return true
			}
			for _, grp := range r.GetGroups() {
				if strings.EqualFold(strings.TrimSpace(grp), norm) {
					return true
				}
			}
		}
		return false
	}
	return true
}

func runnerLabelSet(r *corev1.Runner) map[string]bool {
	set := map[string]bool{}
	add := func(vals ...string) {
		for _, v := range vals {
			if norm := strings.ToLower(strings.TrimSpace(v)); norm != "" {
				set[norm] = true
			}
		}
	}
	add(r.GetLabels()...)
	add(r.GetName(), r.GetDisplayName())
	if m := r.GetMetadata(); m != nil {
		add(m.GetOs(), m.GetArch())
		add(m.GetLabels()...)
	}
	return set
}

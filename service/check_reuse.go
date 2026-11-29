package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// reuseIdenticalTreeChecks carries forward passing check runs (and their
// underlying check_results rows) onto patchset when an earlier patchset of the
// same changeset produced the exact same cryptographic repository ResultTreeId
// (for example, during a pure restack after a parent changeset in the stack
// lands). Non-passing checks are never carried forward so retries and flaky
// failures still re-run.
func (s *ChangesetService) reuseIdenticalTreeChecks(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	alreadyRecorded []*corev1.BundledCheckRun,
) map[string]struct{} {
	reused := map[string]struct{}{}
	if s == nil || s.Checks == nil || cs == nil || patchset == nil {
		return reused
	}
	treeID := strings.TrimSpace(patchset.GetResultTreeId())
	if treeID == "" || len(patchset.GetConflicts()) > 0 {
		return reused
	}

	seen := map[string]bool{}
	for _, bundled := range alreadyRecorded {
		if bundled == nil {
			continue
		}
		if name := strings.TrimSpace(bundled.GetName()); name != "" {
			seen[name] = true
		}
	}

	patchsets := cs.GetPatchsets()
	for i := len(patchsets) - 1; i >= 0; i-- {
		prev := patchsets[i]
		if prev == nil || prev.GetId() == "" || prev.GetId() == patchset.GetId() {
			continue
		}
		if strings.TrimSpace(prev.GetResultTreeId()) != treeID || len(prev.GetConflicts()) > 0 {
			continue
		}

		runs, err := s.Checks.ListCheckRuns(ctx, cs.GetId(), prev.GetId())
		if err != nil {
			continue
		}
		latestByName := map[string]*corev1.CheckRun{}
		for _, run := range runs {
			if run == nil {
				continue
			}
			name := strings.TrimSpace(run.GetCheckName())
			if name == "" {
				continue
			}
			cur := latestByName[name]
			if cur == nil || run.GetAttempt() >= cur.GetAttempt() {
				latestByName[name] = run
			}
		}
		for name, prevRun := range latestByName {
			if seen[name] {
				continue
			}
			seen[name] = true
			if prevRun.GetStatus() != "passed" {
				continue
			}
			summary := reusedCheckSummary(prev.GetNumber(), prevRun.GetSummary())
			created, createErr := s.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
				ChangesetID:     cs.GetId(),
				PatchsetID:      patchset.GetId(),
				CheckName:       name,
				DaemonID:        prevRun.GetDaemonId(),
				Provenance:      prevRun.GetProvenance(),
				Status:          "running",
				AutomationRunID: prevRun.GetAutomationRunId(),
			})
			if createErr != nil {
				slog.Warn("failed to create reused check run", "changeset_id", cs.GetId(), "patchset_id", patchset.GetId(), "check", name, "error", createErr)
				continue
			}
			if _, updateErr := s.Checks.UpdateCheckRunStatus(ctx, created.GetId(), "passed", 0, summary); updateErr != nil {
				slog.Warn("failed to complete reused check run", "run_id", created.GetId(), "changeset_id", cs.GetId(), "patchset_id", patchset.GetId(), "check", name, "error", updateErr)
				continue
			}
			reused[name] = struct{}{}
		}
	}
	return reused
}

func reusedCheckSummary(prevNumber int64, prevSummary string) string {
	base := fmt.Sprintf("reused passing result from patchset %d (identical tree)", prevNumber)
	prevSummary = strings.TrimSpace(prevSummary)
	if prevSummary == "" || strings.HasPrefix(prevSummary, "reused passing result from patchset ") {
		return base
	}
	return base + ": " + prevSummary
}

package service

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// summaryCurrentPatchset returns the current patchset when patchsets are loaded,
// or synthesizes a lightweight view from summary-level Changeset fields so list
// views (summary=true) can evaluate approval and CI readiness without loading
// every patchset body.
func summaryCurrentPatchset(cs *corev1.Changeset) *corev1.Patchset {
	if cs == nil {
		return nil
	}
	if cur := currentPatchset(cs); cur != nil {
		return cur
	}
	psID := strings.TrimSpace(cs.GetCurrentPatchsetId())
	if psID == "" {
		return nil
	}
	return &corev1.Patchset{
		Id:                 psID,
		ChangesetId:        cs.GetId(),
		Number:             cs.GetCurrentPatchsetNumber(),
		BaseCommitId:       cs.GetBaseCommitId(),
		Author:             cs.GetAuthor(),
		ChangedPaths:       cs.GetAffectedPaths(),
		SubmitRequirements: cs.GetSubmitRequirements(),
	}
}

// populateCheckSummaries attaches lightweight per-changeset check rollups for
// each changeset's current patchset using a single batched query when the
// CheckStore supports BatchCheckRunSummaryStore.
func (s *ChangesetService) populateCheckSummaries(ctx context.Context, changesets ...*corev1.Changeset) {
	if s == nil || len(changesets) == 0 {
		return
	}
	rowsByPatchset := s.fetchCheckSummaryRows(ctx, changesets...)
	applyCheckSummaries(changesets, rowsByPatchset)
}

func (s *ChangesetService) fetchCheckSummaryRows(ctx context.Context, changesets ...*corev1.Changeset) map[string][]storage.CheckRunStatusRow {
	if s == nil || s.Checks == nil || len(changesets) == 0 {
		return nil
	}
	patchsetIDs := make([]string, 0, len(changesets))
	seen := make(map[string]struct{}, len(changesets))
	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		psID := strings.TrimSpace(cs.GetCurrentPatchsetId())
		if psID == "" {
			if cur := currentPatchset(cs); cur != nil {
				psID = strings.TrimSpace(cur.GetId())
			}
		}
		if psID == "" {
			continue
		}
		if _, dup := seen[psID]; dup {
			continue
		}
		seen[psID] = struct{}{}
		patchsetIDs = append(patchsetIDs, psID)
	}
	if len(patchsetIDs) == 0 {
		return nil
	}
	if batchStore, ok := s.Checks.(storage.BatchCheckRunSummaryStore); ok {
		if got, err := batchStore.ListCheckRunStatusesByPatchsets(ctx, patchsetIDs); err == nil {
			return got
		}
		return nil
	}
	rowsByPatchset := make(map[string][]storage.CheckRunStatusRow, len(patchsetIDs))
	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		psID := strings.TrimSpace(cs.GetCurrentPatchsetId())
		if psID == "" {
			if cur := currentPatchset(cs); cur != nil {
				psID = strings.TrimSpace(cur.GetId())
			}
		}
		if psID == "" {
			continue
		}
		if _, already := rowsByPatchset[psID]; already {
			continue
		}
		runs, err := s.Checks.ListCheckRuns(ctx, cs.GetId(), psID)
		if err != nil {
			continue
		}
		rows := make([]storage.CheckRunStatusRow, 0, len(runs))
		for _, run := range runs {
			if run == nil || run.GetIsPreview() {
				continue
			}
			rows = append(rows, storage.CheckRunStatusRow{
				PatchsetID: psID,
				CheckName:  run.GetCheckName(),
				Status:     run.GetStatus(),
				Provenance: run.GetProvenance(),
			})
		}
		rowsByPatchset[psID] = rows
	}
	return rowsByPatchset
}

func applyCheckSummaries(changesets []*corev1.Changeset, rowsByPatchset map[string][]storage.CheckRunStatusRow) {
	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		psID := strings.TrimSpace(cs.GetCurrentPatchsetId())
		if psID == "" {
			if cur := currentPatchset(cs); cur != nil {
				psID = strings.TrimSpace(cur.GetId())
			}
		}
		rows := rowsByPatchset[psID]
		requiredChecks := cs.GetSubmitRequirements().GetRequiredChecks()
		if len(rows) == 0 && len(requiredChecks) == 0 {
			continue
		}
		cs.CheckSummary = buildChangesetCheckSummary(rows, requiredChecks)
	}
}

func buildChangesetCheckSummary(rows []storage.CheckRunStatusRow, requiredChecks []string) *corev1.ChangesetCheckSummary {
	summary := &corev1.ChangesetCheckSummary{}
	statusByCheck := make(map[string]string, len(rows))

	for _, row := range rows {
		st := strings.ToLower(strings.TrimSpace(row.Status))
		name := strings.TrimSpace(row.CheckName)
		summary.Total++
		switch st {
		case "passed", "succeeded":
			summary.Passed++
			if strings.EqualFold(strings.TrimSpace(row.Provenance), "self") {
				summary.HasSelfReported = true
			}
		case "failed", "errored", "timed_out", "canceled":
			summary.Failed++
		case "running":
			summary.Running++
		case "skipped":
			summary.Skipped++
		default:
			summary.Queued++
		}
		if name != "" {
			statusByCheck[name] = st
		}
	}

	seenReq := make(map[string]struct{}, len(requiredChecks))
	for _, raw := range requiredChecks {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seenReq[name]; dup {
			continue
		}
		seenReq[name] = struct{}{}
		summary.RequiredTotal++
		switch statusByCheck[name] {
		case "passed", "succeeded":
			summary.RequiredPassed++
		case "failed", "errored", "timed_out", "canceled":
			summary.RequiredFailed++
		}
	}

	return summary
}

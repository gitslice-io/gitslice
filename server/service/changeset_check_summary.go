package service

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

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
// each changeset's current patchset using a single batched query over v2 CheckVerdicts.
func (s *ChangesetService) populateCheckSummaries(ctx context.Context, changesets ...*corev1.Changeset) {
	if s == nil || len(changesets) == 0 {
		return
	}
	rowsByPatchset := s.fetchCheckSummaryRows(ctx, changesets...)
	applyCheckSummaries(changesets, rowsByPatchset)
}

func (s *ChangesetService) fetchCheckSummaryRows(ctx context.Context, changesets ...*corev1.Changeset) map[string][]storage.CheckVerdictSummaryRow {
	if s == nil || s.Workflows == nil || len(changesets) == 0 {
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
	rows, err := s.Workflows.ListCheckVerdictsByPatchsets(ctx, patchsetIDs)
	if err != nil {
		return nil
	}
	return rows
}

func applyCheckSummaries(changesets []*corev1.Changeset, rowsByPatchset map[string][]storage.CheckVerdictSummaryRow) {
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
		if len(rows) == 0 {
			continue
		}
		cs.CheckSummary = buildChangesetCheckSummary(rows)
	}
}

func buildChangesetCheckSummary(rows []storage.CheckVerdictSummaryRow) *corev1.ChangesetCheckSummary {
	summary := &corev1.ChangesetCheckSummary{}
	for _, row := range rows {
		if row.Applicability == "not_applicable" {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(row.Status))
		summary.Total++
		if row.Required {
			summary.RequiredTotal++
		}
		switch st {
		case "passed", "overridden":
			summary.Passed++
			if row.Required {
				summary.RequiredPassed++
			}
			if row.EvidenceKind == "user_attestation" {
				summary.HasSelfReported = true
			}
		case "failed", "errored", "timed_out", "canceled":
			summary.Failed++
			if row.Required {
				summary.RequiredFailed++
			}
		case "running":
			summary.Running++
		case "skipped":
			summary.Skipped++
		default:
			summary.Queued++
		}
	}
	return summary
}

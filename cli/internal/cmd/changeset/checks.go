package changeset

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// CheckVerdictOutput is the structured JSON view of one v2 CheckVerdict row.
type CheckVerdictOutput struct {
	CheckKey              string `json:"check_key"`
	Status                string `json:"status"`
	Required              bool   `json:"required"`
	Applicability         string `json:"applicability,omitempty"`
	ApplicabilityReason   string `json:"applicability_reason,omitempty"`
	ProducerWorkflowID    string `json:"producer_workflow_id,omitempty"`
	ProducerMode          string `json:"producer_mode,omitempty"`
	LocalCI               string `json:"local_ci,omitempty"`
	EvidenceID            string `json:"evidence_id,omitempty"`
	EvidenceKind          string `json:"evidence_kind,omitempty"`
	RunID                 string `json:"run_id,omitempty"`
	Summary               string `json:"summary,omitempty"`
	DetailsURL            string `json:"details_url,omitempty"`
	OverrideReason        string `json:"override_reason,omitempty"`
	EvidenceHistoryCount  int32  `json:"evidence_history_count,omitempty"`
	UpdatedAt             string `json:"updated_at,omitempty"`
	CanOverride           bool   `json:"can_override,omitempty"`
	CanApproveAttestation bool   `json:"can_approve_attestation,omitempty"`
}

// ChecksListOutput is the structured JSON output for `gs cs checks`.
type ChecksListOutput struct {
	ChangesetID          string               `json:"changeset_id,omitempty"`
	PatchsetID           string               `json:"patchset_id,omitempty"`
	SubjectID            string               `json:"subject_id,omitempty"`
	SubjectKind          string               `json:"subject_kind,omitempty"`
	RequirementSetID     string               `json:"requirement_set_id,omitempty"`
	PolicyCommitID       string               `json:"policy_commit_id,omitempty"`
	EvaluationGeneration int64                `json:"evaluation_generation,omitempty"`
	EvaluationStatus     string               `json:"evaluation_status,omitempty"`
	ErrorMessage         string               `json:"error_message,omitempty"`
	CanApproveCI         bool                 `json:"can_approve_ci,omitempty"`
	CanAllowSecrets      bool                 `json:"can_allow_secrets,omitempty"`
	CanOverride          bool                 `json:"can_override,omitempty"`
	Checks               []CheckVerdictOutput `json:"checks"`
}

// AllowPatchsetSecretsOutput is the structured JSON output for `gs cs allow-secrets`.
type AllowPatchsetSecretsOutput struct {
	ChangesetID        string                   `json:"changeset_id"`
	PatchsetID         string                   `json:"patchset_id"`
	AllowedBySubjectID string                   `json:"allowed_by_subject_id,omitempty"`
	AllowedAt          string                   `json:"allowed_at,omitempty"`
	RetriggeredRunIDs  []string                 `json:"retriggered_run_ids,omitempty"`
	Attribution        *corev1.ActorAttribution `json:"attribution,omitempty"`
}

// ApprovePatchsetCIOutput is the structured JSON output for `gs cs approve-ci`.
type ApprovePatchsetCIOutput struct {
	ChangesetID        string                   `json:"changeset_id"`
	PatchsetID         string                   `json:"patchset_id"`
	AllowedBySubjectID string                   `json:"allowed_by_subject_id,omitempty"`
	AllowedAt          string                   `json:"allowed_at,omitempty"`
	QueuedRunIDs       []string                 `json:"queued_run_ids,omitempty"`
	Attribution        *corev1.ActorAttribution `json:"attribution,omitempty"`
	Created            bool                     `json:"created"`
}

func newCSChecksCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var patchsetID, subjectID string
	cmd := &cobra.Command{
		Use:   "checks [changeset]",
		Short: "List check verdicts and evidence for a changeset patchset",
		Args:  clibase.MaxArgs(1, "gs cs checks [changeset] [--patchset <id>] [--subject <id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetChecksList(app, deps, cmd.Context(), *opts, id, patchsetID, subjectID)
		},
	}
	cmd.Flags().StringVar(&patchsetID, "patchset", "", "patchset ID (defaults to current patchset)")
	cmd.Flags().StringVar(&subjectID, "subject", "", "explicit ValidationSubject ID")
	clibase.WithSchemaOutput[ChecksListOutput](cmd)
	return cmd
}

func newCSAllowSecretsCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var patchsetID string
	cmd := &cobra.Command{
		Use:   "allow-secrets [changeset]",
		Short: "Authorize folder secrets for CI workflows on a changeset patchset",
		Args:  clibase.MaxArgs(1, "gs cs allow-secrets [changeset] [--patchset <id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetAllowSecrets(app, deps, cmd.Context(), *opts, id, patchsetID)
		},
	}
	cmd.Flags().StringVar(&patchsetID, "patchset", "", "patchset ID (defaults to current patchset)")
	clibase.WithSchemaOutput[AllowPatchsetSecretsOutput](cmd)
	return cmd
}

func newCSApproveCICommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var patchsetID string
	cmd := &cobra.Command{
		Use:   "approve-ci [changeset]",
		Short: "Approve secretless CI workflows for an external contributor's patchset",
		Args:  clibase.MaxArgs(1, "gs cs approve-ci [changeset] [--patchset <id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetApproveCI(app, deps, cmd.Context(), *opts, id, patchsetID)
		},
	}
	cmd.Flags().StringVar(&patchsetID, "patchset", "", "patchset ID (defaults to current patchset)")
	clibase.WithSchemaOutput[ApprovePatchsetCIOutput](cmd)
	return cmd
}

func verdictToOutput(v *corev1.CheckVerdict) CheckVerdictOutput {
	if v == nil {
		return CheckVerdictOutput{}
	}
	out := CheckVerdictOutput{
		CheckKey:              v.GetCheckKey(),
		Status:                v.GetStatus(),
		Required:              v.GetRequired(),
		Applicability:         v.GetApplicability(),
		ApplicabilityReason:   v.GetApplicabilityReason(),
		ProducerWorkflowID:    v.GetProducerWorkflowId(),
		ProducerMode:          v.GetProducerMode(),
		LocalCI:               v.GetLocalCi(),
		EvidenceHistoryCount:  v.GetEvidenceHistoryCount(),
		UpdatedAt:             v.GetUpdatedAt(),
		CanOverride:           v.GetCanOverride(),
		CanApproveAttestation: v.GetCanApproveAttestation(),
	}
	if ev := v.GetActiveEvidence(); ev != nil {
		out.EvidenceID = ev.GetId()
		out.EvidenceKind = ev.GetEvidenceKind()
		out.RunID = ev.GetRunId()
		out.Summary = ev.GetSummary()
		out.DetailsURL = ev.GetDetailsUrl()
		out.OverrideReason = ev.GetOverrideReason()
	}
	if ov := v.GetOverrideEvidence(); ov != nil && ov.GetOverrideReason() != "" {
		out.OverrideReason = ov.GetOverrideReason()
	}
	return out
}

// RunChangesetChecksList implements `gs cs checks [changeset]`.
func RunChangesetChecksList(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, patchsetID, subjectID string) error {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID != "" {
		return app.WithSession(ctx, func(s clibase.Session) error {
			resp, err := s.Check().ListChecks(s.Ctx(), &corev1.ListChecksRequest{SubjectId: subjectID})
			if err != nil {
				return err
			}
			return writeChecksListOutput(app, opts, "", "", resp)
		})
	}
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		csID := target.ChangesetID
		psID := strings.TrimSpace(patchsetID)
		if psID == "" {
			if cs, err := s.GetChangeset(csID); err == nil && cs != nil {
				csID = clibase.FirstNonEmpty(cs.GetId(), csID)
				psID = cs.GetCurrentPatchsetId()
			}
		}
		resp, err := s.Check().ListChecks(s.Ctx(), &corev1.ListChecksRequest{
			ChangesetId: csID,
			PatchsetId:  psID,
		})
		if err != nil {
			return err
		}
		return writeChecksListOutput(app, opts, csID, psID, resp)
	})
}

func writeChecksListOutput(app clibase.App, opts clibase.Options, csID, psID string, resp *corev1.ListChecksResponse) error {
	out := ChecksListOutput{
		ChangesetID:          csID,
		PatchsetID:           psID,
		SubjectID:            resp.GetSubjectId(),
		SubjectKind:          resp.GetSubjectKind(),
		RequirementSetID:     resp.GetRequirementSetId(),
		PolicyCommitID:       resp.GetPolicyCommitId(),
		EvaluationGeneration: resp.GetEvaluationGeneration(),
		EvaluationStatus:     resp.GetEvaluationStatus(),
		ErrorMessage:         resp.GetErrorMessage(),
		CanApproveCI:         resp.GetCanApproveCi(),
		CanAllowSecrets:      resp.GetCanAllowSecrets(),
		CanOverride:          resp.GetCanOverride(),
		Checks:               make([]CheckVerdictOutput, 0, len(resp.GetChecks())),
	}
	for _, v := range resp.GetChecks() {
		if v == nil {
			continue
		}
		out.Checks = append(out.Checks, verdictToOutput(v))
	}
	return clibase.WriteSchemaOutput[ChecksListOutput](app.Stdout(), opts, out, func() error {
		if out.EvaluationStatus == "config_error" {
			fmt.Fprintf(app.Stderr(), "config error: %s\n", out.ErrorMessage)
		}
		if len(out.Checks) == 0 {
			fmt.Fprintln(app.Stdout(), "no checks")
			return nil
		}
		for _, chk := range out.Checks {
			reqTag := "optional"
			if chk.Required {
				reqTag = "required"
			}
			var meta []string
			meta = append(meta, reqTag)
			if chk.Applicability != "" && chk.Applicability != "applicable" {
				meta = append(meta, chk.Applicability)
			}
			if chk.EvidenceKind != "" {
				meta = append(meta, chk.EvidenceKind)
			}
			if chk.ProducerWorkflowID != "" {
				meta = append(meta, "workflow="+chk.ProducerWorkflowID)
			}
			if chk.RunID != "" {
				meta = append(meta, "run="+chk.RunID)
			}
			line := fmt.Sprintf("  [%s] %s (%s)", chk.Status, chk.CheckKey, strings.Join(meta, ", "))
			if chk.OverrideReason != "" {
				line += " — override: " + oneLineText(chk.OverrideReason)
			} else if chk.Summary != "" {
				line += " — " + oneLineText(chk.Summary)
			} else if chk.ApplicabilityReason != "" {
				line += " — " + oneLineText(chk.ApplicabilityReason)
			}
			fmt.Fprintln(app.Stdout(), line)
		}
		return nil
	})
}

// RunChangesetAllowSecrets implements `gs cs allow-secrets [changeset]`.
func RunChangesetAllowSecrets(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, patchsetID string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		res, err := s.Check().AllowPatchsetSecrets(s.Ctx(), &corev1.AllowPatchsetSecretsRequest{
			ChangesetId: target.ChangesetID,
			PatchsetId:  strings.TrimSpace(patchsetID),
		})
		if err != nil {
			return err
		}
		out := AllowPatchsetSecretsOutput{
			ChangesetID:        res.GetChangesetId(),
			PatchsetID:         res.GetPatchsetId(),
			AllowedBySubjectID: res.GetAllowedBySubjectId(),
			AllowedAt:          res.GetAllowedAt(),
			RetriggeredRunIDs:  append([]string(nil), res.GetRetriggeredRunIds()...),
			Attribution:        res.GetAttribution(),
		}
		return clibase.WriteSchemaOutput[AllowPatchsetSecretsOutput](app.Stdout(), opts, out, func() error {
			label := clibase.FirstNonEmpty(model.ShortChangesetID(out.ChangesetID), out.ChangesetID)
			if len(out.RetriggeredRunIDs) > 0 {
				fmt.Fprintf(app.Stdout(), "allowed secrets for %s (re-triggered %d workflow run(s): %s)\n", label, len(out.RetriggeredRunIDs), strings.Join(out.RetriggeredRunIDs, ", "))
			} else {
				fmt.Fprintf(app.Stdout(), "allowed secrets for %s\n", label)
			}
			return nil
		})
	})
}

// RunChangesetApproveCI implements `gs cs approve-ci [changeset]`.
func RunChangesetApproveCI(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, patchsetID string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		res, err := s.Check().ApprovePatchsetCI(s.Ctx(), &corev1.ApprovePatchsetCIRequest{
			ChangesetId: target.ChangesetID,
			PatchsetId:  strings.TrimSpace(patchsetID),
		})
		if err != nil {
			return err
		}
		out := ApprovePatchsetCIOutput{
			ChangesetID:        res.GetChangesetId(),
			PatchsetID:         res.GetPatchsetId(),
			AllowedBySubjectID: res.GetAllowedBySubjectId(),
			AllowedAt:          res.GetAllowedAt(),
			QueuedRunIDs:       append([]string(nil), res.GetQueuedRunIds()...),
			Attribution:        res.GetAttribution(),
			Created:            res.GetCreated(),
		}
		return clibase.WriteSchemaOutput[ApprovePatchsetCIOutput](app.Stdout(), opts, out, func() error {
			label := clibase.FirstNonEmpty(model.ShortChangesetID(out.ChangesetID), out.ChangesetID)
			if len(out.QueuedRunIDs) > 0 {
				fmt.Fprintf(app.Stdout(), "approved CI for %s (queued %d workflow run(s): %s)\n", label, len(out.QueuedRunIDs), strings.Join(out.QueuedRunIDs, ", "))
			} else if out.Created {
				fmt.Fprintf(app.Stdout(), "approved CI for %s\n", label)
			} else {
				fmt.Fprintf(app.Stdout(), "CI already approved for %s\n", label)
			}
			return nil
		})
	})
}

// NormalizeReportCheckStatus normalizes CLI status flags for `gs cs check` to
// CheckService.ReportCheck's accepted status values ("passed", "failed",
// "skipped", "running").
func NormalizeReportCheckStatus(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pass", "passed", "success", "succeeded":
		return "passed", true
	case "fail", "failed", "errored", "error":
		return "failed", true
	case "skip", "skipped":
		return "skipped", true
	case "running", "in_progress":
		return "running", true
	default:
		return "", false
	}
}

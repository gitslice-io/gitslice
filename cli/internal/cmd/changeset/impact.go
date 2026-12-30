package changeset

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const advisorySemanticConflictTimeout = 2 * time.Second

// ExplainOptions configures `gs cs explain`.
type ExplainOptions struct {
	Impact          bool
	IncludeConflict bool
	IncludePreviews bool
}

type changesetExplainImpactJSON struct {
	Changeset *corev1.Changeset                      `json:"changeset"`
	Readiness *ReadinessSummary                      `json:"readiness,omitempty"`
	Impact    *corev1.AnalyzeChangesetImpactResponse `json:"impact,omitempty"`
}

// RunChangesetExplainWithOptions shows changeset details, validation inputs,
// and optional semantic impact analysis (`--impact`). Without `--impact`,
// output remains byte-for-byte identical to RunChangesetExplain.
func RunChangesetExplainWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, explainOpts ExplainOptions) error {
	if !explainOpts.Impact {
		return RunChangesetExplain(app, deps, ctx, opts, requestedID)
	}
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		cs.SubmitBlockedReason = DisplaySubmitBlockedReason(cs.SubmitBlockedReason)
		var readiness *ReadinessSummary
		if !isTerminalChangesetStatus(cs.Status) {
			readinessData := FetchReadinessData(s.Ctx(), s, cs)
			readiness = BuildReadinessSummary(cs, readinessData)
		}
		ciClient := corev1.NewCodeIntelServiceClient(s.Conn())
		impact, err := ciClient.AnalyzeChangesetImpact(s.Ctx(), &corev1.AnalyzeChangesetImpactRequest{
			ChangesetId:          cs.GetId(),
			IncludeOpenConflicts: explainOpts.IncludeConflict,
			IncludePreviews:      explainOpts.IncludePreviews,
		})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, changesetExplainImpactJSON{
				Changeset: cs,
				Readiness: readiness,
				Impact:    impact,
			})
		}
		if opts.Quiet {
			return nil
		}
		PrintChangesetDetailsWithOptions(app.Stdout(), cs, true, ShowFlags{}, readiness)
		PrintChangesetImpact(app.Stdout(), impact)
		return nil
	})
}

// PrintChangesetImpact renders a concise, scannable semantic impact report.
func PrintChangesetImpact(w io.Writer, impact *corev1.AnalyzeChangesetImpactResponse) {
	if impact == nil {
		return
	}
	cov := impact.GetCoverage()
	fmt.Fprintln(w, "semantic_impact:")
	if cov != nil {
		indexed := cov.GetExactIndexedFiles() + cov.GetMappedIndexedFiles()
		prec := cov.GetPrecision()
		if prec == "" {
			prec = "none"
		}
		fmt.Fprintf(w, "  status: %s  precision: %s  code_files: %d (%d SCIP-indexed, %d heuristic)\n",
			cov.GetAnalysisState(), prec, cov.GetAnalyzedCodeFiles(), indexed, cov.GetHeuristicFiles())
		if len(cov.GetIndexers()) > 0 {
			fmt.Fprintf(w, "  indexers: %s\n", strings.Join(cov.GetIndexers(), ", "))
		}
	}
	fmt.Fprintf(w, "  summary: %d public_api_changed file(s), %d implementation_only file(s), %d changed symbol(s) (%d public API), %d external ref(s), %d downstream dir(s)\n",
		impact.GetPublicApiChangedFiles(),
		impact.GetImplementationOnlyFiles(),
		impact.GetTotalChangedSymbols(),
		impact.GetPublicApiChangeCount(),
		impact.GetObservedExternalReferences(),
		impact.GetDownstreamDirectoryCount(),
	)

	if syms := impact.GetChangedSymbols(); len(syms) > 0 {
		fmt.Fprintln(w, "  changed_symbols:")
		for _, s := range syms {
			line := s.GetNewLine()
			if line == 0 {
				line = s.GetOldLine()
			}
			tag := shortChangeTag(s.GetChangeKind())
			vis := s.GetVisibility()
			if vis == "" {
				vis = "unknown"
			}
			fmt.Fprintf(w, "    [%s] %-10s %-10s %s:%d  %s", tag, vis, s.GetKind(), s.GetPath(), line, s.GetName())
			if s.GetObservedReferenceCount() > 0 {
				fmt.Fprintf(w, "  (%d ext / %d in-diff refs)", s.GetExternalReferenceCount(), s.GetInChangedFileReferenceCount())
			}
			fmt.Fprintln(w)
			if s.GetChangeKind() == "signature_changed" && (s.GetOldSignature() != "" || s.GetNewSignature() != "") {
				fmt.Fprintf(w, "      - %s\n", s.GetOldSignature())
				fmt.Fprintf(w, "      + %s\n", s.GetNewSignature())
			}
		}
	}

	if dirs := impact.GetDownstreamDirectories(); len(dirs) > 0 {
		fmt.Fprintln(w, "  downstream_directories:")
		for _, d := range dirs {
			samples := ""
			if len(d.GetSampleSymbols()) > 0 {
				samples = " (" + strings.Join(d.GetSampleSymbols(), ", ") + ")"
			}
			fmt.Fprintf(w, "    %s  %d ref(s) in %d file(s)%s\n", d.GetPath(), d.GetExternalReferenceCount(), d.GetAffectedFileCount(), samples)
		}
	}

	if conflicts := impact.GetSemanticConflicts(); len(conflicts) > 0 {
		fmt.Fprintf(w, "  semantic_conflicts (%d):\n", len(conflicts))
		for _, c := range conflicts {
			label := clibase.FirstNonEmpty(c.GetPeerChangesetHandle(), model.ShortChangesetID(c.GetPeerChangesetId()), c.GetPeerChangesetId())
			author := c.GetPeerAuthor()
			if author != "" {
				author = " (@" + author + ")"
			}
			fmt.Fprintf(w, "    [%s/%s] %s%s: %s\n", c.GetSeverity(), c.GetPrecision(), label, author, c.GetSummary())
		}
	}

	if cov != nil && len(cov.GetLimitations()) > 0 {
		fmt.Fprintln(w, "  limitations:")
		for _, lim := range cov.GetLimitations() {
			fmt.Fprintf(w, "    - %s\n", lim)
		}
	}
}

// PrintAdvisorySemanticConflicts runs a bounded, opt-in, fail-open semantic
// conflict check after `gs push --semantic-warnings` and writes a compact
// advisory notice when peer overlaps exist.
func PrintAdvisorySemanticConflicts(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cfg workspace.UserConfig, changesetID string) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" || opts.Quiet || opts.JSONOutput() {
		return
	}
	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), advisorySemanticConflictTimeout)
	defer cancel()
	conn, err := app.DialServer(callCtx, cfg.ServerAddr)
	if err != nil {
		return
	}
	defer conn.Close()
	resp, err := corev1.NewCodeIntelServiceClient(conn).AnalyzeChangesetImpact(callCtx, &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId:            changesetID,
		MaxChangedSymbols:      30,
		MaxReferencesPerSymbol: 10,
		IncludeOpenConflicts:   true,
	})
	if err != nil || resp == nil || len(resp.GetSemanticConflicts()) == 0 {
		return
	}
	conflicts := resp.GetSemanticConflicts()
	fmt.Fprintf(app.Stdout(), "warning: %d potential semantic conflict(s) with open changesets:\n", len(conflicts))
	limit := len(conflicts)
	if limit > 5 {
		limit = 5
	}
	for i := 0; i < limit; i++ {
		c := conflicts[i]
		label := clibase.FirstNonEmpty(c.GetPeerChangesetHandle(), model.ShortChangesetID(c.GetPeerChangesetId()), c.GetPeerChangesetId())
		fmt.Fprintf(app.Stdout(), "  %s [%s/%s]: %s\n", label, c.GetSeverity(), c.GetPrecision(), c.GetSummary())
	}
	fmt.Fprintln(app.Stdout(), "  Run `gs cs explain --impact` for full semantic impact.")
}

func shortChangeTag(kind string) string {
	switch kind {
	case "deleted":
		return "DEL"
	case "signature_changed":
		return "SIG"
	case "added":
		return "ADD"
	case "implementation_changed":
		return "BODY"
	default:
		return "CHG"
	}
}

package changeset

import (
	"bytes"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestPrintChangesetImpactFormatting(t *testing.T) {
	var buf bytes.Buffer
	PrintChangesetImpact(&buf, &corev1.AnalyzeChangesetImpactResponse{
		ChangesetId:                "cs_112233445566",
		PatchsetId:                 "ps_1",
		PublicApiChangedFiles:      1,
		ImplementationOnlyFiles:    1,
		TotalChangedSymbols:        2,
		PublicApiChangeCount:       1,
		ObservedExternalReferences: 3,
		DownstreamDirectoryCount:   1,
		Coverage: &corev1.ImpactCoverage{
			TotalChangedFiles: 2,
			AnalyzedCodeFiles: 2,
			ExactIndexedFiles: 1,
			HeuristicFiles:    1,
			Precision:         "mixed",
			AnalysisState:     "complete",
			Indexers:          []string{"scip-go"},
			Limitations:       []string{"no exact or verified-ancestor SCIP index found for base commit"},
		},
		ChangedSymbols: []*corev1.ImpactChangedSymbol{
			{
				Name:                        "Charge",
				Kind:                        "function",
				Path:                        "/acme/app/api/charge.go",
				NewLine:                     10,
				OldLine:                     10,
				Visibility:                  "public",
				ChangeKind:                  "signature_changed",
				OldSignature:                "func Charge(id string) error",
				NewSignature:                "func Charge(id string, cents int64) error",
				ObservedReferenceCount:      4,
				ExternalReferenceCount:      3,
				InChangedFileReferenceCount: 1,
			},
		},
		DownstreamDirectories: []*corev1.ImpactDirectorySummary{
			{
				Path:                   "/acme/app/web",
				ExternalReferenceCount: 3,
				AffectedFileCount:      2,
				SampleSymbols:          []string{"Charge"},
			},
		},
		SemanticConflicts: []*corev1.ImpactSemanticConflict{
			{
				Kind:                "peer_touches_referencing_file",
				Severity:            "medium",
				EvidenceLevel:       "file_overlap",
				PeerChangesetId:     "cs_aabbccddeeff",
				PeerChangesetHandle: "cs_aabbcc",
				PeerAuthor:          "agent_bob",
				SymbolName:          "Charge",
				ReferencePath:       "/acme/app/web/checkout.go",
				ReferenceLine:       42,
				Precision:           "precise",
				Summary:             "Charge signature changed in /acme/app/api/charge.go; peer touches referencing file /acme/app/web/checkout.go:42",
			},
		},
	})
	out := buf.String()
	for _, want := range []string{
		"semantic_impact:",
		"status: complete  precision: mixed",
		"indexers: scip-go",
		"[SIG] public",
		"- func Charge(id string) error",
		"+ func Charge(id string, cents int64) error",
		"/acme/app/web  3 ref(s) in 2 file(s) (Charge)",
		"semantic_conflicts (1):",
		"[medium/precise] cs_aabbcc (@agent_bob):",
		"limitations:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in PrintChangesetImpact output:\n%s", want, out)
		}
	}
}

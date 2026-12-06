package derived

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/treestore"
)

func buildSyntheticSymbolRepo(b *testing.B, numDirs, filesPerDir int) (*testRepo, string) {
	b.Helper()
	ctx := context.Background()
	repo := newTestRepo()
	edits := make([]treestore.FileEdit, 0, numDirs*filesPerDir)
	for d := 0; d < numDirs; d++ {
		for f := 0; f < filesPerDir; f++ {
			var sb strings.Builder
			fmt.Fprintf(&sb, "package pkg%03d\n\nimport \"context\"\n\n", d)
			fmt.Fprintf(&sb, "type Handler%03d_%02d struct { ID string }\n\n", d, f)
			fmt.Fprintf(&sb, "func Execute%03d_%02d(ctx context.Context, h *Handler%03d_%02d) error {\n", d, f, d, f)
			for r := 0; r < 20; r++ {
				sb.WriteString("\tif ctx == nil { return nil }\n")
			}
			fmt.Fprintf(&sb, "\treturn validate%03d(h.ID)\n}\n", d)
			p := fmt.Sprintf("/acme/svc/pkg%03d/file%02d.go", d, f)
			edits = append(edits, repo.upsertBlob(ctx, p, sb.String()))
		}
	}
	c := repo.commit(ctx, "", edits...)
	return repo, c.Id
}

func BenchmarkSymbolsDeriveAndQueryWarm(b *testing.B) {
	ctx := context.Background()
	repo, commitID := buildSyntheticSymbolRepo(b, 50, 10) // 500 files, 50 dirs
	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		b.Fatal(err)
	}
	if _, err := mgr.GetSymbolManifest(ctx, commitID, "/acme/svc"); err != nil {
		b.Fatal(err)
	}

	b.Run("QuerySymbolsExact", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
				CommitID:     commitID,
				PathPrefixes: []string{"/acme/svc"},
				Query:        "Execute025_05",
			})
			if err != nil || len(res.Symbols) != 1 {
				b.Fatalf("QuerySymbols err=%v len=%d", err, len(res.Symbols))
			}
		}
	})

	b.Run("FindReferencesRare", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := mgr.FindReferences(ctx, ReferenceQueryOptions{
				CommitID:      commitID,
				PathPrefixes:  []string{"/acme/svc"},
				Symbol:        "validate025",
				CaseSensitive: true,
			})
			if err != nil || len(res.References) != 10 {
				b.Fatalf("FindReferences err=%v len=%d", err, len(res.References))
			}
		}
	})
}

package codeintel

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

type IndexOutput struct {
	ID              string `json:"id"`
	Slice           string `json:"slice"`
	CommitID        string `json:"commit_id"`
	IndexerName     string `json:"indexer_name,omitempty"`
	IndexerVersion  string `json:"indexer_version,omitempty"`
	DocumentCount   int32  `json:"document_count"`
	SymbolCount     int32  `json:"symbol_count"`
	OccurrenceCount int32  `json:"occurrence_count"`
	SizeBytes       int64  `json:"size_bytes"`
	UploadedBy      string `json:"uploaded_by,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
}

type ListOutput struct {
	Indexes []IndexOutput `json:"indexes"`
}

type DeleteOutput struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

type LocationOutput struct {
	Path            string `json:"path"`
	StartLine       int32  `json:"start_line"`
	StartCol        int32  `json:"start_col"`
	EndLine         int32  `json:"end_line"`
	EndCol          int32  `json:"end_col"`
	LinePreview     string `json:"line_preview,omitempty"`
	EnclosingSymbol string `json:"enclosing_symbol,omitempty"`
	CommitID        string `json:"commit_id,omitempty"`
}

type ResolveOutput struct {
	Precision       string           `json:"precision"`
	IndexedCommitID string           `json:"indexed_commit_id,omitempty"`
	IndexerName     string           `json:"indexer_name,omitempty"`
	IndexerVersion  string           `json:"indexer_version,omitempty"`
	Symbol          string           `json:"symbol,omitempty"`
	DisplayName     string           `json:"display_name,omitempty"`
	Kind            string           `json:"kind,omitempty"`
	HoverMarkdown   string           `json:"hover_markdown,omitempty"`
	Definitions     []LocationOutput `json:"definitions,omitempty"`
	Implementations []LocationOutput `json:"implementations,omitempty"`
	References      []LocationOutput `json:"references,omitempty"`
	TotalReferences int32            `json:"total_references,omitempty"`
}

type SearchSymbolOutput struct {
	Symbol          string `json:"symbol"`
	Name            string `json:"name"`
	Kind            string `json:"kind,omitempty"`
	Path            string `json:"path"`
	StartLine       int32  `json:"start_line"`
	StartCol        int32  `json:"start_col"`
	EndLine         int32  `json:"end_line"`
	EndCol          int32  `json:"end_col"`
	Signature       string `json:"signature,omitempty"`
	EnclosingSymbol string `json:"enclosing_symbol,omitempty"`
	TotalReferences int32  `json:"total_references,omitempty"`
	Precision       string `json:"precision,omitempty"`
	IndexerName     string `json:"indexer_name,omitempty"`
	IndexerVersion  string `json:"indexer_version,omitempty"`
	IndexedCommitID string `json:"indexed_commit_id,omitempty"`
}

type SearchOutput struct {
	Query           string               `json:"query"`
	CommitID        string               `json:"commit_id,omitempty"`
	Precision       string               `json:"precision,omitempty"`
	Symbols         []SearchSymbolOutput `json:"symbols"`
	Truncated       bool                 `json:"truncated,omitempty"`
	IndexesSearched int32                `json:"indexes_searched,omitempty"`
}

type CodeMapSymbolOutput struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Line       int32  `json:"line"`
	Receiver   string `json:"receiver,omitempty"`
	Visibility string `json:"visibility,omitempty"`
	Signature  string `json:"signature,omitempty"`
	DocSummary string `json:"doc_summary,omitempty"`
	SCIPSymbol string `json:"scip_symbol,omitempty"`
}

type CodeMapFileOutput struct {
	Path             string                `json:"path"`
	Language         string                `json:"language,omitempty"`
	Precision        string                `json:"precision,omitempty"`
	TotalSymbols     int32                 `json:"total_symbols"`
	SymbolsTruncated bool                  `json:"symbols_truncated,omitempty"`
	Symbols          []CodeMapSymbolOutput `json:"symbols"`
}

type CodeMapOutput struct {
	CommitID      string              `json:"commit_id,omitempty"`
	PathPrefix    string              `json:"path_prefix,omitempty"`
	Precision     string              `json:"precision,omitempty"`
	FilesReturned int32               `json:"files_returned"`
	Truncated     bool                `json:"truncated,omitempty"`
	Limitations   []string            `json:"limitations,omitempty"`
	Files         []CodeMapFileOutput `json:"files"`
}

var errorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not support CodeIntelService",
		Hint:    "Upgrade the server.",
	},
	codes.PermissionDenied: {
		Hint: "Uploading or deleting SCIP indexes requires write access to the slice.",
	},
}

// NewCommand builds the `gs codeintel` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	root := &cobra.Command{
		Use:   "codeintel",
		Short: "Upload and query SCIP code intelligence indexes and semantic symbols",
		Long: "Manage SCIP code intelligence indexes for precise cross-file symbol navigation " +
			"(go-to-definition, implementations, find-references, hover), or resolve symbols directly from the CLI.",
		RunE: clibase.RequireSubcommand("codeintel"),
	}
	clibase.MarkSchemaGroup(root)

	// upload
	var (
		upSlice      string
		upCommit     string
		upIndexer    string
		upIndexerVer string
		upPathPrefix string
		upNoCompress bool
	)
	uploadCmd := &cobra.Command{
		Use:   "upload <file.scip>",
		Short: "Upload a .scip or .scip.gz index for a slice commit",
		Args:  clibase.ExactArgs(1, "gs codeintel upload <file.scip> [--slice account/slice] [--commit id] [--indexer name] [--indexer-version ver] [--path-prefix prefix]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpload(app, cmd.Context(), *opts, upSlice, args[0], upCommit, upIndexer, upIndexerVer, upPathPrefix, upNoCompress)
		},
	}
	uploadCmd.Flags().StringVar(&upSlice, "slice", "", "target slice (account/slice); defaults to workspace slice")
	uploadCmd.Flags().StringVar(&upCommit, "commit", "", "commit id to attach the index to (defaults to GITSLICE_COMMIT or slice head)")
	uploadCmd.Flags().StringVar(&upIndexer, "indexer", "", "override indexer name (defaults to SCIP metadata)")
	uploadCmd.Flags().StringVar(&upIndexerVer, "indexer-version", "", "override indexer version (defaults to SCIP metadata)")
	uploadCmd.Flags().StringVar(&upPathPrefix, "path-prefix", "", "sub-root path prefix within the slice for monorepo subprojects")
	uploadCmd.Flags().BoolVar(&upNoCompress, "no-compress", false, "upload raw .scip bytes without gzip compression")
	clibase.WithSchemaOutput[IndexOutput](uploadCmd)

	// list
	var (
		listSlice  string
		listCommit string
		listLimit  int
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List uploaded SCIP indexes for a slice",
		Args:  clibase.NoArgs("gs codeintel list [--slice account/slice] [--commit id] [--limit n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(app, cmd.Context(), *opts, listSlice, listCommit, listLimit)
		},
	}
	listCmd.Flags().StringVar(&listSlice, "slice", "", "slice to list indexes for; defaults to workspace slice")
	listCmd.Flags().StringVar(&listCommit, "commit", "", "filter indexes to this commit id")
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "maximum number of indexes to return")
	clibase.WithSchemaOutput[ListOutput](listCmd)

	// delete
	deleteCmd := &cobra.Command{
		Use:   "delete <index-id>",
		Short: "Delete an uploaded SCIP index by id",
		Args:  clibase.ExactArgs(1, "gs codeintel delete <index-id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDelete(app, cmd.Context(), *opts, args[0])
		},
	}
	clibase.WithSchemaOutput[DeleteOutput](deleteCmd)

	// resolve
	var (
		resSlice      string
		resCommit     string
		resChangeset  string
		resPatchset   string
		resSymbolHint string
		resLimit      int
	)
	resolveCmd := &cobra.Command{
		Use:   "resolve <path>:<line>:<col>",
		Short: "Resolve symbol definitions, implementations, references, and hover at a 1-based file position",
		Args:  clibase.ExactArgs(1, "gs codeintel resolve <path>:<line>:<col> [--slice account/slice] [--commit id] [--changeset id] [--patchset id] [--limit n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runResolve(app, cmd.Context(), *opts, resSlice, args[0], resCommit, resChangeset, resPatchset, resSymbolHint, resLimit)
		},
	}
	resolveCmd.Flags().StringVar(&resSlice, "slice", "", "slice to resolve inside; defaults to workspace slice")
	resolveCmd.Flags().StringVar(&resCommit, "commit", "", "commit id to resolve at (defaults to slice head)")
	resolveCmd.Flags().StringVar(&resChangeset, "changeset", "", "optional draft changeset id for review navigation")
	resolveCmd.Flags().StringVar(&resPatchset, "patchset", "", "optional draft patchset id")
	resolveCmd.Flags().StringVar(&resSymbolHint, "symbol-hint", "", "optional identifier hint at the cursor")
	resolveCmd.Flags().IntVar(&resLimit, "limit", 100, "maximum references to return (max 200)")
	clibase.WithSchemaOutput[ResolveOutput](resolveCmd)

	// search
	var (
		searchSlice      string
		searchCommit     string
		searchKind       string
		searchPathPrefix string
		searchLimit      int
	)
	searchCmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search compiler-precise symbol definitions across a slice's SCIP indexes",
		Args:  clibase.ExactArgs(1, "gs codeintel search <query> [--slice account/slice] [--kind kind] [--path prefix] [--commit id] [--limit n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSearch(app, cmd.Context(), *opts, searchSlice, args[0], searchCommit, searchKind, searchPathPrefix, searchLimit)
		},
	}
	searchCmd.Flags().StringVar(&searchSlice, "slice", "", "slice to search; defaults to workspace slice")
	searchCmd.Flags().StringVar(&searchCommit, "commit", "", "commit id to search at (defaults to slice head)")
	searchCmd.Flags().StringVar(&searchKind, "kind", "", "filter by symbol kind (function, method, class, struct, interface, trait, enum, type, const)")
	searchCmd.Flags().StringVar(&searchPathPrefix, "path", "", "restrict results to paths under this prefix")
	searchCmd.Flags().IntVar(&searchLimit, "limit", 50, "maximum number of symbols to return (max 200)")
	clibase.WithSchemaOutput[SearchOutput](searchCmd)

	// map
	var (
		mapSlice      string
		mapCommit     string
		mapSignatures bool
		mapDocs       bool
		mapPublicOnly bool
		mapLimit      int
		mapMaxSymbols int
	)
	mapCmd := &cobra.Command{
		Use:   "map [path]",
		Short: "Print a compact declaration and signature outline for a directory or file",
		Args:  clibase.MaxArgs(1, "gs codeintel map [path] [--slice account/slice] [--commit id] [--signatures=true] [--docs] [--public-only] [--limit n] [--max-symbols n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			prefix := ""
			if len(args) > 0 {
				prefix = args[0]
			}
			return runCodeMap(app, cmd.Context(), *opts, mapSlice, prefix, mapCommit, !mapSignatures, mapDocs, mapPublicOnly, mapLimit, mapMaxSymbols)
		},
	}
	mapCmd.Flags().StringVar(&mapSlice, "slice", "", "slice to map; defaults to workspace slice")
	mapCmd.Flags().StringVar(&mapCommit, "commit", "", "commit id to map at (defaults to slice head)")
	mapCmd.Flags().BoolVar(&mapSignatures, "signatures", true, "include declaration signatures")
	mapCmd.Flags().BoolVar(&mapDocs, "docs", false, "include 1-line doc comment summaries")
	mapCmd.Flags().BoolVar(&mapPublicOnly, "public-only", false, "only include confirmed public declarations")
	mapCmd.Flags().IntVar(&mapLimit, "limit", 60, "maximum number of code files to include (max 200)")
	mapCmd.Flags().IntVar(&mapMaxSymbols, "max-symbols", 30, "maximum number of symbols per file (max 100)")
	clibase.WithSchemaOutput[CodeMapOutput](mapCmd)

	root.AddCommand(uploadCmd, listCmd, deleteCmd, resolveCmd, searchCmd, mapCmd)
	return root
}

func runUpload(
	app clibase.App,
	ctx context.Context,
	opts clibase.Options,
	slice, filePath, commitID, indexerName, indexerVersion, pathPrefix string,
	noCompress bool,
) error {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return clibase.UserError("read_failed", fmt.Sprintf("read %s: %v", filePath, err), "Check that the .scip index file exists and is readable.")
	}
	if len(raw) == 0 {
		return clibase.UserError("empty_file", fmt.Sprintf("file %s is empty", filePath), "Generate a non-empty SCIP index before uploading.")
	}
	payload := raw
	isGzip := len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b
	if !isGzip && !noCompress {
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		if _, err := gw.Write(raw); err != nil {
			_ = gw.Close()
			return err
		}
		if err := gw.Close(); err != nil {
			return err
		}
		payload = buf.Bytes()
	}

	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		commitID = strings.TrimSpace(app.Getenv("GITSLICE_COMMIT"))
	}

	return clibase.WithSliceSession(app, ctx, slice, true, func(s clibase.Session, ref *corev1.SliceRef) error {
		client := corev1.NewCodeIntelServiceClient(s.Conn())
		idx, err := client.UploadCodeIntelIndex(s.Ctx(), &corev1.UploadCodeIntelIndexRequest{
			Slice:          ref,
			CommitId:       commitID,
			ScipData:       payload,
			IndexerName:    strings.TrimSpace(indexerName),
			IndexerVersion: strings.TrimSpace(indexerVersion),
			PathPrefix:     strings.TrimSpace(pathPrefix),
		})
		if err != nil {
			return clibase.WithDomainErrorHints(err, errorHints)
		}
		out := toIndexOutput(idx)
		return clibase.WriteSchemaOutput[IndexOutput](app.Stdout(), opts, out, func() error {
			fmt.Fprintf(app.Stdout(), "uploaded codeintel index %s for %s @ %s (%d files, %d symbols, %d occurrences)\n",
				out.ID, out.Slice, clibase.ShortID(out.CommitID), out.DocumentCount, out.SymbolCount, out.OccurrenceCount)
			return nil
		})
	})
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options, slice, commitID string, limit int) error {
	return clibase.WithSliceSession(app, ctx, slice, true, func(s clibase.Session, ref *corev1.SliceRef) error {
		client := corev1.NewCodeIntelServiceClient(s.Conn())
		resp, err := client.ListCodeIntelIndexes(s.Ctx(), &corev1.ListCodeIntelIndexesRequest{
			Slice:    ref,
			CommitId: strings.TrimSpace(commitID),
			Limit:    int32(limit),
		})
		if err != nil {
			return clibase.WithDomainErrorHints(err, errorHints)
		}
		out := ListOutput{Indexes: make([]IndexOutput, 0, len(resp.GetIndexes()))}
		for _, idx := range resp.GetIndexes() {
			out.Indexes = append(out.Indexes, toIndexOutput(idx))
		}
		return clibase.WriteSchemaOutput[ListOutput](app.Stdout(), opts, out, func() error {
			if len(out.Indexes) == 0 {
				fmt.Fprintln(app.Stdout(), "no codeintel indexes uploaded")
				return nil
			}
			for _, idx := range out.Indexes {
				indexer := idx.IndexerName
				if idx.IndexerVersion != "" {
					indexer += "@" + idx.IndexerVersion
				}
				if indexer == "" {
					indexer = "-"
				}
				fmt.Fprintf(app.Stdout(), "%s\t%s\t%s\t%d files\t%d symbols\t%s\n",
					idx.ID, clibase.ShortID(idx.CommitID), indexer, idx.DocumentCount, idx.SymbolCount, idx.CreatedAt)
			}
			return nil
		})
	})
}

func runDelete(app clibase.App, ctx context.Context, opts clibase.Options, id string) error {
	id = strings.TrimSpace(id)
	return app.WithSession(ctx, func(s clibase.Session) error {
		client := corev1.NewCodeIntelServiceClient(s.Conn())
		if _, err := client.DeleteCodeIntelIndex(s.Ctx(), &corev1.DeleteCodeIntelIndexRequest{Id: id}); err != nil {
			return clibase.WithDomainErrorHints(err, errorHints)
		}
		out := DeleteOutput{ID: id, Deleted: true}
		return clibase.WriteSchemaOutput[DeleteOutput](app.Stdout(), opts, out, func() error {
			fmt.Fprintf(app.Stdout(), "deleted codeintel index %s\n", id)
			return nil
		})
	})
}

func runResolve(
	app clibase.App,
	ctx context.Context,
	opts clibase.Options,
	slice, target, commitID, changesetID, patchsetID, symbolHint string,
	limit int,
) error {
	rawPath, line, col, err := parseTargetPos(target)
	if err != nil {
		return err
	}
	return clibase.WithSliceSession(app, ctx, slice, true, func(s clibase.Session, ref *corev1.SliceRef) error {
		canonicalPath := rawPath
		if strings.HasPrefix(canonicalPath, "/") {
			canonicalPath = path.Clean("/" + strings.TrimLeft(canonicalPath, "/"))
		} else {
			resolved, rerr := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
			if rerr == nil && resolved.GetDefinition() != nil && len(resolved.GetDefinition().GetIncludedPaths()) == 1 {
				base := strings.TrimSuffix(resolved.GetDefinition().GetIncludedPaths()[0], "/")
				canonicalPath = path.Clean(path.Join(base, canonicalPath))
			} else {
				canonicalPath = "/" + strings.TrimPrefix(path.Clean(canonicalPath), "/")
			}
		}

		client := corev1.NewCodeIntelServiceClient(s.Conn())
		resp, err := client.ResolveSymbol(s.Ctx(), &corev1.ResolveSymbolRequest{
			Slice:          ref,
			CommitId:       strings.TrimSpace(commitID),
			Path:           canonicalPath,
			Line:           line,
			Col:            col,
			SymbolHint:     strings.TrimSpace(symbolHint),
			ChangesetId:    strings.TrimSpace(changesetID),
			PatchsetId:     strings.TrimSpace(patchsetID),
			ReferenceLimit: int32(limit),
		})
		if err != nil {
			return clibase.WithDomainErrorHints(err, errorHints)
		}
		out := ResolveOutput{
			Precision:       resp.GetPrecision(),
			IndexedCommitID: resp.GetIndexedCommitId(),
			IndexerName:     resp.GetIndexerName(),
			IndexerVersion:  resp.GetIndexerVersion(),
			Symbol:          resp.GetSymbol(),
			DisplayName:     resp.GetDisplayName(),
			Kind:            resp.GetKind(),
			HoverMarkdown:   resp.GetHoverMarkdown(),
			Definitions:     toLocationOutputs(resp.GetDefinitions()),
			Implementations: toLocationOutputs(resp.GetImplementations()),
			References:      toLocationOutputs(resp.GetReferences()),
			TotalReferences: resp.GetTotalReferences(),
		}
		return clibase.WriteSchemaOutput[ResolveOutput](app.Stdout(), opts, out, func() error {
			fmt.Fprintf(app.Stdout(), "%s (%s) [%s]\n", out.DisplayName, out.Kind, out.Precision)
			if out.HoverMarkdown != "" {
				fmt.Fprintf(app.Stdout(), "\n%s\n", out.HoverMarkdown)
			}
			if len(out.Definitions) > 0 {
				fmt.Fprintln(app.Stdout(), "\nDefinitions:")
				for _, loc := range out.Definitions {
					fmt.Fprintf(app.Stdout(), "  %s:%d:%d  %s\n", loc.Path, loc.StartLine, loc.StartCol, loc.LinePreview)
				}
			}
			if len(out.Implementations) > 0 {
				fmt.Fprintln(app.Stdout(), "\nImplementations:")
				for _, loc := range out.Implementations {
					fmt.Fprintf(app.Stdout(), "  %s:%d:%d  %s\n", loc.Path, loc.StartLine, loc.StartCol, loc.LinePreview)
				}
			}
			if len(out.References) > 0 {
				fmt.Fprintf(app.Stdout(), "\nReferences (%d of %d):\n", len(out.References), out.TotalReferences)
				for _, loc := range out.References {
					fmt.Fprintf(app.Stdout(), "  %s:%d:%d  %s\n", loc.Path, loc.StartLine, loc.StartCol, loc.LinePreview)
				}
			}
			return nil
		})
	})
}

func parseTargetPos(raw string) (string, int32, int32, error) {
	raw = strings.TrimSpace(raw)
	lastColon := strings.LastIndex(raw, ":")
	if lastColon <= 0 {
		return "", 0, 0, clibase.UserError("invalid_position", fmt.Sprintf("invalid target %q", raw), "Pass <path>:<line>:<col> with 1-based line and column (e.g. server/main.go:42:10).")
	}
	prevColon := strings.LastIndex(raw[:lastColon], ":")
	if prevColon <= 0 {
		return "", 0, 0, clibase.UserError("invalid_position", fmt.Sprintf("invalid target %q", raw), "Pass <path>:<line>:<col> with 1-based line and column (e.g. server/main.go:42:10).")
	}
	filePath := strings.TrimSpace(raw[:prevColon])
	lineNum, err := strconv.Atoi(raw[prevColon+1 : lastColon])
	if err != nil || lineNum < 1 {
		return "", 0, 0, clibase.UserError("invalid_position", fmt.Sprintf("invalid line number in %q", raw), "Line number must be a positive 1-based integer.")
	}
	colNum, err := strconv.Atoi(raw[lastColon+1:])
	if err != nil || colNum < 1 {
		return "", 0, 0, clibase.UserError("invalid_position", fmt.Sprintf("invalid column number in %q", raw), "Column number must be a positive 1-based integer.")
	}
	return filePath, int32(lineNum), int32(colNum), nil
}

func toIndexOutput(idx *corev1.CodeIntelIndex) IndexOutput {
	slice := ""
	if idx.GetSlice() != nil {
		slice = idx.GetSlice().GetAccount() + "/" + idx.GetSlice().GetSlice()
	}
	uploadedBy := idx.GetUploadedByUsername()
	if uploadedBy == "" {
		uploadedBy = idx.GetUploadedBySubjectId()
	}
	return IndexOutput{
		ID:              idx.GetId(),
		Slice:           slice,
		CommitID:        idx.GetCommitId(),
		IndexerName:     idx.GetIndexerName(),
		IndexerVersion:  idx.GetIndexerVersion(),
		DocumentCount:   idx.GetDocumentCount(),
		SymbolCount:     idx.GetSymbolCount(),
		OccurrenceCount: idx.GetOccurrenceCount(),
		SizeBytes:       idx.GetSizeBytes(),
		UploadedBy:      uploadedBy,
		CreatedAt:       idx.GetCreatedAt(),
	}
}

func toLocationOutputs(locs []*corev1.CodeIntelLocation) []LocationOutput {
	if len(locs) == 0 {
		return nil
	}
	out := make([]LocationOutput, 0, len(locs))
	for _, l := range locs {
		if l == nil {
			continue
		}
		out = append(out, LocationOutput{
			Path:            l.GetPath(),
			StartLine:       l.GetStartLine(),
			StartCol:        l.GetStartCol(),
			EndLine:         l.GetEndLine(),
			EndCol:          l.GetEndCol(),
			LinePreview:     l.GetLinePreview(),
			EnclosingSymbol: l.GetEnclosingSymbol(),
			CommitID:        l.GetCommitId(),
		})
	}
	return out
}

func runSearch(
	app clibase.App,
	ctx context.Context,
	opts clibase.Options,
	slice, query, commitID, kind, pathPrefix string,
	limit int,
) error {
	query = strings.TrimSpace(query)
	if query == "" {
		return clibase.UserError("query_required", "query must not be empty", "Pass a symbol name or substring to search for.")
	}
	pathPrefix = strings.TrimSpace(pathPrefix)
	if strings.HasPrefix(pathPrefix, "//") {
		pathPrefix = path.Clean("/" + strings.TrimLeft(pathPrefix, "/"))
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		ref, err := s.ResolveSliceRef(slice, false)
		if err != nil {
			return err
		}
		client := corev1.NewCodeIntelServiceClient(s.Conn())
		resp, err := client.SearchSymbols(s.Ctx(), &corev1.SearchSymbolsRequest{
			Slice:      ref,
			CommitId:   strings.TrimSpace(commitID),
			Query:      query,
			Kind:       strings.TrimSpace(kind),
			PathPrefix: pathPrefix,
			Limit:      int32(limit),
		})
		if err != nil {
			return clibase.WithDomainErrorHints(err, errorHints)
		}
		syms := make([]SearchSymbolOutput, 0, len(resp.GetSymbols()))
		for _, h := range resp.GetSymbols() {
			syms = append(syms, SearchSymbolOutput{
				Symbol:          h.GetSymbol(),
				Name:            h.GetName(),
				Kind:            h.GetKind(),
				Path:            h.GetPath(),
				StartLine:       h.GetStartLine(),
				StartCol:        h.GetStartCol(),
				EndLine:         h.GetEndLine(),
				EndCol:          h.GetEndCol(),
				Signature:       h.GetSignature(),
				EnclosingSymbol: h.GetEnclosingSymbol(),
				TotalReferences: h.GetTotalReferences(),
				Precision:       h.GetPrecision(),
				IndexerName:     h.GetIndexerName(),
				IndexerVersion:  h.GetIndexerVersion(),
				IndexedCommitID: h.GetIndexedCommitId(),
			})
		}
		out := SearchOutput{
			Query:           query,
			CommitID:        resp.GetCommitId(),
			Precision:       resp.GetPrecision(),
			Symbols:         syms,
			Truncated:       resp.GetTruncated(),
			IndexesSearched: resp.GetIndexesSearched(),
		}
		return clibase.WriteSchemaOutput[SearchOutput](app.Stdout(), opts, out, func() error {
			if len(syms) == 0 {
				fmt.Fprintln(app.Stderr(), "no matching symbols")
				return nil
			}
			for _, h := range syms {
				sig := h.Signature
				if sig == "" {
					sig = h.Name
				}
				kindLabel := h.Kind
				if kindLabel == "" {
					kindLabel = "symbol"
				}
				fmt.Fprintf(app.Stdout(), "%s:%d:%d  %-10s %s", h.Path, h.StartLine, h.StartCol, kindLabel, sig)
				if h.TotalReferences > 0 {
					fmt.Fprintf(app.Stdout(), "  (%d refs)", h.TotalReferences)
				}
				fmt.Fprintln(app.Stdout())
			}
			summary := fmt.Sprintf("%d symbol(s)", len(syms))
			if out.Truncated {
				summary += " (truncated)"
			}
			if out.Precision != "" {
				summary += fmt.Sprintf(" [%s, %d index(es)]", out.Precision, out.IndexesSearched)
			}
			fmt.Fprintln(app.Stderr(), summary)
			return nil
		})
	})
}

func runCodeMap(
	app clibase.App,
	ctx context.Context,
	opts clibase.Options,
	slice, pathPrefix, commitID string,
	skipSignatures, includeDocs, publicOnly bool,
	maxFiles, maxSymbols int,
) error {
	pathPrefix = strings.TrimSpace(pathPrefix)
	if strings.HasPrefix(pathPrefix, "//") {
		pathPrefix = path.Clean("/" + strings.TrimLeft(pathPrefix, "/"))
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		ref, err := s.ResolveSliceRef(slice, false)
		if err != nil {
			return err
		}
		client := corev1.NewCodeIntelServiceClient(s.Conn())
		resp, err := client.GetCodeMap(s.Ctx(), &corev1.GetCodeMapRequest{
			Slice:             ref,
			CommitId:          strings.TrimSpace(commitID),
			PathPrefix:        pathPrefix,
			SkipSignatures:    skipSignatures,
			IncludeDocs:       includeDocs,
			PublicOnly:        publicOnly,
			MaxFiles:          int32(maxFiles),
			MaxSymbolsPerFile: int32(maxSymbols),
		})
		if err != nil {
			return clibase.WithDomainErrorHints(err, errorHints)
		}
		files := make([]CodeMapFileOutput, 0, len(resp.GetFiles()))
		for _, f := range resp.GetFiles() {
			syms := make([]CodeMapSymbolOutput, 0, len(f.GetSymbols()))
			for _, sym := range f.GetSymbols() {
				syms = append(syms, CodeMapSymbolOutput{
					Name:       sym.GetName(),
					Kind:       sym.GetKind(),
					Line:       sym.GetLine(),
					Receiver:   sym.GetReceiver(),
					Visibility: sym.GetVisibility(),
					Signature:  sym.GetSignature(),
					DocSummary: sym.GetDocSummary(),
					SCIPSymbol: sym.GetScipSymbol(),
				})
			}
			files = append(files, CodeMapFileOutput{
				Path:             f.GetPath(),
				Language:         f.GetLanguage(),
				Precision:        f.GetPrecision(),
				TotalSymbols:     f.GetTotalSymbols(),
				SymbolsTruncated: f.GetSymbolsTruncated(),
				Symbols:          syms,
			})
		}
		out := CodeMapOutput{
			CommitID:      resp.GetCommitId(),
			PathPrefix:    resp.GetPathPrefix(),
			Precision:     resp.GetPrecision(),
			FilesReturned: resp.GetFilesReturned(),
			Truncated:     resp.GetTruncated(),
			Limitations:   resp.GetLimitations(),
			Files:         files,
		}
		return clibase.WriteSchemaOutput[CodeMapOutput](app.Stdout(), opts, out, func() error {
			if len(files) == 0 {
				fmt.Fprintln(app.Stderr(), "no code files matched")
				return nil
			}
			for _, f := range files {
				lang := f.Language
				if lang == "" {
					lang = "unknown"
				}
				fmt.Fprintf(app.Stdout(), "%s (%s, %s)\n", f.Path, lang, f.Precision)
				for _, sym := range f.Symbols {
					vis := shortVisibilityTag(sym.Visibility)
					display := sym.Signature
					if display == "" {
						display = sym.Name
					}
					fmt.Fprintf(app.Stdout(), "  L%-4d %-4s %-10s %s\n", sym.Line, vis, sym.Kind, display)
					if sym.DocSummary != "" {
						fmt.Fprintf(app.Stdout(), "        // %s\n", sym.DocSummary)
					}
				}
				if f.SymbolsTruncated {
					fmt.Fprintf(app.Stdout(), "  ... (%d total symbols)\n", f.TotalSymbols)
				}
			}
			summary := fmt.Sprintf("%d file(s)", out.FilesReturned)
			if out.Truncated {
				summary += " (truncated)"
			}
			if out.Precision != "" {
				summary += fmt.Sprintf(" [%s]", out.Precision)
			}
			fmt.Fprintln(app.Stderr(), summary)
			return nil
		})
	})
}

func shortVisibilityTag(vis string) string {
	switch vis {
	case "public":
		return "pub"
	case "restricted":
		return "pkg"
	case "private":
		return "priv"
	default:
		return "-"
	}
}

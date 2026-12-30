package mcpserver

import (
	"context"
	"encoding/json"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type codeIntelPosArgs struct {
	Slice          string `json:"slice"`
	Commit         string `json:"commit"`
	Path           string `json:"path"`
	Line           int32  `json:"line"`
	Col            int32  `json:"col"`
	SymbolHint     string `json:"symbol_hint"`
	ChangesetID    string `json:"changeset_id"`
	PatchsetID     string `json:"patchset_id"`
	ReferenceLimit int32  `json:"reference_limit"`
}

func (b *Backend) resolveCodeIntelAtPos(ctx context.Context, args codeIntelPosArgs) (*corev1.ResolveSymbolResponse, error) {
	ci := b.codeIntel()
	if ci == nil {
		return nil, newUserError("codeintel_unavailable", "code intelligence service is not available", "Connect to a server supporting CodeIntelService.")
	}
	if strings.TrimSpace(args.Path) == "" || args.Line < 1 || args.Col < 1 {
		return nil, newUserError("invalid_arguments", "path, line (>= 1), and col (>= 1) are required", "Pass path, 1-based line, and 1-based col.")
	}
	s, err := b.slice(ctx, args.Slice)
	if err != nil {
		return nil, err
	}
	resolvedPath, err := s.RepoPath(args.Path)
	if err != nil {
		return nil, err
	}
	return ci.ResolveSymbol(b.ctx(ctx), &corev1.ResolveSymbolRequest{
		Slice:          s.Ref,
		CommitId:       strings.TrimSpace(args.Commit),
		Path:           resolvedPath,
		Line:           args.Line,
		Col:            args.Col,
		SymbolHint:     strings.TrimSpace(args.SymbolHint),
		ChangesetId:    strings.TrimSpace(args.ChangesetID),
		PatchsetId:     strings.TrimSpace(args.PatchsetID),
		ReferenceLimit: args.ReferenceLimit,
	})
}

func formatCodeIntelLocations(locs []*corev1.CodeIntelLocation) []map[string]any {
	out := make([]map[string]any, 0, len(locs))
	for _, loc := range locs {
		if loc == nil {
			continue
		}
		row := map[string]any{
			"path":       loc.GetPath(),
			"start_line": loc.GetStartLine(),
			"start_col":  loc.GetStartCol(),
			"end_line":   loc.GetEndLine(),
			"end_col":    loc.GetEndCol(),
		}
		if loc.GetLinePreview() != "" {
			row["line_preview"] = loc.GetLinePreview()
		}
		if loc.GetEnclosingSymbol() != "" {
			row["enclosing_symbol"] = loc.GetEnclosingSymbol()
		}
		if loc.GetCommitId() != "" {
			row["commit_id"] = loc.GetCommitId()
		}
		out = append(out, row)
	}
	return out
}

func (b *Backend) goToDefinition(ctx context.Context, raw json.RawMessage) (any, error) {
	var args codeIntelPosArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	args.ReferenceLimit = 1 // Keep go_to_definition compact.
	resp, err := b.resolveCodeIntelAtPos(ctx, args)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"precision":       resp.GetPrecision(),
		"symbol":          resp.GetSymbol(),
		"display_name":    resp.GetDisplayName(),
		"kind":            resp.GetKind(),
		"hover_markdown":  resp.GetHoverMarkdown(),
		"definitions":     formatCodeIntelLocations(resp.GetDefinitions()),
		"implementations": formatCodeIntelLocations(resp.GetImplementations()),
	}
	if resp.GetIndexedCommitId() != "" {
		out["indexed_commit_id"] = resp.GetIndexedCommitId()
	}
	if resp.GetIndexerName() != "" {
		out["indexer_name"] = resp.GetIndexerName()
	}
	if resp.GetIndexerVersion() != "" {
		out["indexer_version"] = resp.GetIndexerVersion()
	}
	return out, nil
}

func (b *Backend) symbolHover(ctx context.Context, raw json.RawMessage) (any, error) {
	var args codeIntelPosArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	args.ReferenceLimit = 1
	resp, err := b.resolveCodeIntelAtPos(ctx, args)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"precision":        resp.GetPrecision(),
		"symbol":           resp.GetSymbol(),
		"display_name":     resp.GetDisplayName(),
		"kind":             resp.GetKind(),
		"hover_markdown":   resp.GetHoverMarkdown(),
		"definitions":      formatCodeIntelLocations(resp.GetDefinitions()),
		"total_references": resp.GetTotalReferences(),
	}
	if resp.GetIndexedCommitId() != "" {
		out["indexed_commit_id"] = resp.GetIndexedCommitId()
	}
	if resp.GetIndexerName() != "" {
		out["indexer_name"] = resp.GetIndexerName()
	}
	if resp.GetIndexerVersion() != "" {
		out["indexer_version"] = resp.GetIndexerVersion()
	}
	return out, nil
}

func (b *Backend) findSemanticReferences(ctx context.Context, args codeIntelPosArgs) (any, error) {
	resp, err := b.resolveCodeIntelAtPos(ctx, args)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"precision":        resp.GetPrecision(),
		"symbol":           resp.GetSymbol(),
		"display_name":     resp.GetDisplayName(),
		"kind":             resp.GetKind(),
		"definitions":      formatCodeIntelLocations(resp.GetDefinitions()),
		"implementations":  formatCodeIntelLocations(resp.GetImplementations()),
		"references":       formatCodeIntelLocations(resp.GetReferences()),
		"total_references": resp.GetTotalReferences(),
	}
	if resp.GetIndexedCommitId() != "" {
		out["indexed_commit_id"] = resp.GetIndexedCommitId()
	}
	if resp.GetIndexerName() != "" {
		out["indexer_name"] = resp.GetIndexerName()
	}
	if resp.GetIndexerVersion() != "" {
		out["indexer_version"] = resp.GetIndexerVersion()
	}
	return out, nil
}

func (b *Backend) codeIntelImpact() CodeIntelImpactClient {
	ci := b.codeIntel()
	if ci == nil {
		return nil
	}
	if ic, ok := ci.(CodeIntelImpactClient); ok {
		return ic
	}
	return nil
}

func (b *Backend) changesetImpact(ctx context.Context, raw json.RawMessage) (any, error) {
	ic := b.codeIntelImpact()
	if ic == nil {
		return nil, newUserError("codeintel_unavailable", "changeset impact analysis is not available on this server", "Upgrade the server to a version supporting CodeIntelService.AnalyzeChangesetImpact.")
	}
	var args struct {
		ChangesetID            string `json:"changeset_id"`
		PatchsetID             string `json:"patchset_id"`
		MaxChangedSymbols      int32  `json:"max_changed_symbols"`
		MaxReferencesPerSymbol int32  `json:"max_references_per_symbol"`
		IncludeOpenConflicts   bool   `json:"include_open_conflicts"`
		IncludePreviews        bool   `json:"include_previews"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	if strings.TrimSpace(args.ChangesetID) == "" {
		return nil, newUserError("invalid_arguments", "changeset_id is required", "Pass changeset_id.")
	}
	return ic.AnalyzeChangesetImpact(b.ctx(ctx), &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId:            strings.TrimSpace(args.ChangesetID),
		PatchsetId:             strings.TrimSpace(args.PatchsetID),
		MaxChangedSymbols:      args.MaxChangedSymbols,
		MaxReferencesPerSymbol: args.MaxReferencesPerSymbol,
		IncludeOpenConflicts:   args.IncludeOpenConflicts,
		IncludePreviews:        args.IncludePreviews,
	})
}

func (b *Backend) codeMap(ctx context.Context, raw json.RawMessage) (any, error) {
	ic := b.codeIntelImpact()
	if ic == nil {
		return nil, newUserError("codeintel_unavailable", "code map is not available on this server", "Upgrade the server to a version supporting CodeIntelService.GetCodeMap.")
	}
	var args struct {
		Slice             string `json:"slice"`
		Commit            string `json:"commit"`
		PathPrefix        string `json:"path_prefix"`
		SkipSignatures    bool   `json:"skip_signatures"`
		IncludeDocs       bool   `json:"include_docs"`
		PublicOnly        bool   `json:"public_only"`
		MaxFiles          int32  `json:"max_files"`
		MaxSymbolsPerFile int32  `json:"max_symbols_per_file"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	s, err := b.slice(ctx, args.Slice)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSpace(args.PathPrefix)
	if strings.HasPrefix(prefix, "//") {
		prefix = "/" + strings.TrimLeft(prefix, "/")
	}
	return ic.GetCodeMap(b.ctx(ctx), &corev1.GetCodeMapRequest{
		Slice:             s.Ref,
		CommitId:          strings.TrimSpace(args.Commit),
		PathPrefix:        prefix,
		SkipSignatures:    args.SkipSignatures,
		IncludeDocs:       args.IncludeDocs,
		PublicOnly:        args.PublicOnly,
		MaxFiles:          args.MaxFiles,
		MaxSymbolsPerFile: args.MaxSymbolsPerFile,
	})
}

package service

import "gitslice.io/gitslice/server/service/codeintel"

// CodeIntelService implements gitslice.core.v1.CodeIntelService.
// The implementation lives in server/service/codeintel.
type CodeIntelService = codeintel.Service

// CodeIntelIngester is the minimal SCIP ingestion interface used by
// AutomationRunService without coupling to the full CodeIntelService RPC surface.
type CodeIntelIngester = codeintel.Ingester

// CodeIntelDeltaOptions configures incremental delta SCIP ingestion.
type CodeIntelDeltaOptions = codeintel.DeltaIngestOptions

// CodeIntelLatestIndex summarizes the latest matching SCIP index for a scope.
type CodeIntelLatestIndex = codeintel.LatestIndexInfo

// CodeIntelOverlayOptions configures tree-scoped SCIP overlay ingestion.
type CodeIntelOverlayOptions = codeintel.OverlayIngestOptions

// CodeIntelOverlayInfo summarizes an ingested SCIP overlay.
type CodeIntelOverlayInfo = codeintel.OverlayInfo

const (
	codeIntelPrecisionPrecise       = codeintel.PrecisionPrecise
	codeIntelPrecisionPreciseMapped = codeintel.PrecisionPreciseMapped
	codeIntelPrecisionHeuristic     = codeintel.PrecisionHeuristic
)

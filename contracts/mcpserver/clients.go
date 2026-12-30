package mcpserver

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// SliceClient, RepositoryClient, ChangesetClient, and CheckClient are minimal
// unary service interfaces satisfied directly by both in-process service
// handlers (*service.SliceService, etc.) and gRPC client wrappers.
type SliceClient interface {
	ResolveSlice(ctx context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error)
}

type RepositoryClient interface {
	GetRef(ctx context.Context, req *corev1.GetRefRequest) (*corev1.Ref, error)
	ListDirectory(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error)
	ReadTrees(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error)
	ListCommits(ctx context.Context, req *corev1.ListCommitsRequest) (*corev1.ListCommitsResponse, error)
	BlameFile(ctx context.Context, req *corev1.BlameFileRequest) (*corev1.BlameFileResponse, error)
}

type ChangesetClient interface {
	CreateChangeset(ctx context.Context, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error)
	UpdateChangeset(ctx context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error)
	AbandonChangeset(ctx context.Context, req *corev1.AbandonChangesetRequest) (*corev1.Empty, error)
	GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error)
	ListChangesets(ctx context.Context, req *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error)
	SubmitChangeset(ctx context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error)
}

// LandQueueClient exposes the optional ChangesetService land-queue RPCs.
type LandQueueClient interface {
	EnqueueLand(ctx context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error)
	GetLandStatus(ctx context.Context, req *corev1.GetLandStatusRequest) (*corev1.LandQueueEntry, error)
	ListLandQueue(ctx context.Context, req *corev1.ListLandQueueRequest) (*corev1.ListLandQueueResponse, error)
	CancelLand(ctx context.Context, req *corev1.CancelLandRequest) (*corev1.LandQueueEntry, error)
}

type CheckClient interface {
	ListChecks(ctx context.Context, req *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error)
	GetCheckEvidenceLog(ctx context.Context, req *corev1.GetCheckEvidenceLogRequest) (*corev1.GetCheckEvidenceLogResponse, error)
}

type WorkflowClient interface {
	ListWorkflows(ctx context.Context, req *corev1.ListWorkflowsRequest) (*corev1.ListWorkflowsResponse, error)
	GetWorkflow(ctx context.Context, req *corev1.GetWorkflowRequest) (*corev1.WorkflowDefinition, error)
	ListRuns(ctx context.Context, req *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error)
	GetRun(ctx context.Context, req *corev1.GetRunRequest) (*corev1.WorkflowRun, error)
	ListRunLogs(ctx context.Context, req *corev1.ListRunLogsRequest) (*corev1.ListRunLogsResponse, error)
	TriggerWorkflow(ctx context.Context, req *corev1.TriggerWorkflowRequest) (*corev1.TriggerWorkflowResponse, error)
	RerunRun(ctx context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error)
	CancelRun(ctx context.Context, req *corev1.CancelRunRequest) (*corev1.CancelRunResponse, error)
}

type StackClient interface {
	GetStack(ctx context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error)
	ListStacks(ctx context.Context, req *corev1.ListStacksRequest) (*corev1.ListStacksResponse, error)
	Restack(ctx context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error)
	SubmitStack(ctx context.Context, req *corev1.SubmitStackRequest) (*corev1.SubmitStackResponse, error)
}

type CodeIntelClient interface {
	GetFileCodeIntel(ctx context.Context, req *corev1.GetFileCodeIntelRequest) (*corev1.GetFileCodeIntelResponse, error)
	ResolveSymbol(ctx context.Context, req *corev1.ResolveSymbolRequest) (*corev1.ResolveSymbolResponse, error)
	SearchSymbols(ctx context.Context, req *corev1.SearchSymbolsRequest) (*corev1.SearchSymbolsResponse, error)
}

// CodeIntelImpactClient is an optional capability interface satisfied by
// CodeIntelClient implementations that also support semantic impact analysis
// and signature code maps.
type CodeIntelImpactClient interface {
	AnalyzeChangesetImpact(ctx context.Context, req *corev1.AnalyzeChangesetImpactRequest) (*corev1.AnalyzeChangesetImpactResponse, error)
	GetCodeMap(ctx context.Context, req *corev1.GetCodeMapRequest) (*corev1.GetCodeMapResponse, error)
}

type grpcSliceClient struct{ c corev1.SliceServiceClient }

func (g grpcSliceClient) ResolveSlice(ctx context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	return g.c.ResolveSlice(ctx, req)
}

type grpcRepoClient struct {
	c corev1.RepositoryServiceClient
}

func (g grpcRepoClient) GetRef(ctx context.Context, req *corev1.GetRefRequest) (*corev1.Ref, error) {
	return g.c.GetRef(ctx, req)
}
func (g grpcRepoClient) ListDirectory(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
	return g.c.ListDirectory(ctx, req)
}
func (g grpcRepoClient) ReadTrees(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	return g.c.ReadTrees(ctx, req)
}
func (g grpcRepoClient) ListCommits(ctx context.Context, req *corev1.ListCommitsRequest) (*corev1.ListCommitsResponse, error) {
	return g.c.ListCommits(ctx, req)
}
func (g grpcRepoClient) BlameFile(ctx context.Context, req *corev1.BlameFileRequest) (*corev1.BlameFileResponse, error) {
	return g.c.BlameFile(ctx, req)
}

type grpcChangesetClient struct{ c corev1.ChangesetServiceClient }

func (g grpcChangesetClient) CreateChangeset(ctx context.Context, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	return g.c.CreateChangeset(ctx, req)
}
func (g grpcChangesetClient) UpdateChangeset(ctx context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	return g.c.UpdateChangeset(ctx, req)
}
func (g grpcChangesetClient) AbandonChangeset(ctx context.Context, req *corev1.AbandonChangesetRequest) (*corev1.Empty, error) {
	return g.c.AbandonChangeset(ctx, req)
}
func (g grpcChangesetClient) GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return g.c.GetChangeset(ctx, req)
}
func (g grpcChangesetClient) ListChangesets(ctx context.Context, req *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error) {
	return g.c.ListChangesets(ctx, req)
}
func (g grpcChangesetClient) SubmitChangeset(ctx context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	return g.c.SubmitChangeset(ctx, req)
}

type grpcLandQueueClient struct{ c corev1.ChangesetServiceClient }

func (g grpcLandQueueClient) EnqueueLand(ctx context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	return g.c.EnqueueLand(ctx, req)
}
func (g grpcLandQueueClient) GetLandStatus(ctx context.Context, req *corev1.GetLandStatusRequest) (*corev1.LandQueueEntry, error) {
	return g.c.GetLandStatus(ctx, req)
}
func (g grpcLandQueueClient) ListLandQueue(ctx context.Context, req *corev1.ListLandQueueRequest) (*corev1.ListLandQueueResponse, error) {
	return g.c.ListLandQueue(ctx, req)
}
func (g grpcLandQueueClient) CancelLand(ctx context.Context, req *corev1.CancelLandRequest) (*corev1.LandQueueEntry, error) {
	return g.c.CancelLand(ctx, req)
}

type grpcCheckClient struct{ c corev1.CheckServiceClient }

func (g grpcCheckClient) ListChecks(ctx context.Context, req *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	return g.c.ListChecks(ctx, req)
}
func (g grpcCheckClient) GetCheckEvidenceLog(ctx context.Context, req *corev1.GetCheckEvidenceLogRequest) (*corev1.GetCheckEvidenceLogResponse, error) {
	return g.c.GetCheckEvidenceLog(ctx, req)
}

type grpcWorkflowClient struct{ c corev1.WorkflowServiceClient }

func (g grpcWorkflowClient) ListWorkflows(ctx context.Context, req *corev1.ListWorkflowsRequest) (*corev1.ListWorkflowsResponse, error) {
	return g.c.ListWorkflows(ctx, req)
}
func (g grpcWorkflowClient) GetWorkflow(ctx context.Context, req *corev1.GetWorkflowRequest) (*corev1.WorkflowDefinition, error) {
	return g.c.GetWorkflow(ctx, req)
}
func (g grpcWorkflowClient) ListRuns(ctx context.Context, req *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	return g.c.ListRuns(ctx, req)
}
func (g grpcWorkflowClient) GetRun(ctx context.Context, req *corev1.GetRunRequest) (*corev1.WorkflowRun, error) {
	return g.c.GetRun(ctx, req)
}
func (g grpcWorkflowClient) ListRunLogs(ctx context.Context, req *corev1.ListRunLogsRequest) (*corev1.ListRunLogsResponse, error) {
	return g.c.ListRunLogs(ctx, req)
}
func (g grpcWorkflowClient) TriggerWorkflow(ctx context.Context, req *corev1.TriggerWorkflowRequest) (*corev1.TriggerWorkflowResponse, error) {
	return g.c.TriggerWorkflow(ctx, req)
}
func (g grpcWorkflowClient) RerunRun(ctx context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error) {
	return g.c.RerunRun(ctx, req)
}
func (g grpcWorkflowClient) CancelRun(ctx context.Context, req *corev1.CancelRunRequest) (*corev1.CancelRunResponse, error) {
	return g.c.CancelRun(ctx, req)
}

type grpcStackClient struct {
	c corev1.ChangesetStackServiceClient
}

func (g grpcStackClient) GetStack(ctx context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	return g.c.GetStack(ctx, req)
}
func (g grpcStackClient) ListStacks(ctx context.Context, req *corev1.ListStacksRequest) (*corev1.ListStacksResponse, error) {
	return g.c.ListStacks(ctx, req)
}
func (g grpcStackClient) Restack(ctx context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	return g.c.Restack(ctx, req)
}
func (g grpcStackClient) SubmitStack(ctx context.Context, req *corev1.SubmitStackRequest) (*corev1.SubmitStackResponse, error) {
	return g.c.SubmitStack(ctx, req)
}

type grpcCodeIntelClient struct {
	c corev1.CodeIntelServiceClient
}

func (g grpcCodeIntelClient) GetFileCodeIntel(ctx context.Context, req *corev1.GetFileCodeIntelRequest) (*corev1.GetFileCodeIntelResponse, error) {
	return g.c.GetFileCodeIntel(ctx, req)
}

func (g grpcCodeIntelClient) ResolveSymbol(ctx context.Context, req *corev1.ResolveSymbolRequest) (*corev1.ResolveSymbolResponse, error) {
	return g.c.ResolveSymbol(ctx, req)
}

func (g grpcCodeIntelClient) SearchSymbols(ctx context.Context, req *corev1.SearchSymbolsRequest) (*corev1.SearchSymbolsResponse, error) {
	return g.c.SearchSymbols(ctx, req)
}

func (g grpcCodeIntelClient) AnalyzeChangesetImpact(ctx context.Context, req *corev1.AnalyzeChangesetImpactRequest) (*corev1.AnalyzeChangesetImpactResponse, error) {
	return g.c.AnalyzeChangesetImpact(ctx, req)
}

func (g grpcCodeIntelClient) GetCodeMap(ctx context.Context, req *corev1.GetCodeMapRequest) (*corev1.GetCodeMapResponse, error) {
	return g.c.GetCodeMap(ctx, req)
}

func (b *Backend) slices() SliceClient {
	if b.deps.Slices != nil {
		return b.deps.Slices
	}
	return grpcSliceClient{c: corev1.NewSliceServiceClient(b.deps.Conn)}
}

func (b *Backend) repo() RepositoryClient {
	if b.deps.Repo != nil {
		return b.deps.Repo
	}
	return grpcRepoClient{c: corev1.NewRepositoryServiceClient(b.deps.Conn)}
}

func (b *Backend) changesets() ChangesetClient {
	if b.deps.Changesets != nil {
		return b.deps.Changesets
	}
	return grpcChangesetClient{c: corev1.NewChangesetServiceClient(b.deps.Conn)}
}

func (b *Backend) landQueue() LandQueueClient {
	if b.deps.LandQueue != nil {
		return b.deps.LandQueue
	}
	if lq, ok := b.deps.Changesets.(LandQueueClient); ok {
		return lq
	}
	if b.deps.Conn == nil {
		return nil
	}
	return grpcLandQueueClient{c: corev1.NewChangesetServiceClient(b.deps.Conn)}
}

func (b *Backend) checks() CheckClient {
	if b.deps.Checks != nil {
		return b.deps.Checks
	}
	if b.deps.Conn == nil {
		return nil
	}
	return grpcCheckClient{c: corev1.NewCheckServiceClient(b.deps.Conn)}
}

func (b *Backend) workflows() WorkflowClient {
	if b.deps.Workflows != nil {
		return b.deps.Workflows
	}
	if b.deps.Conn == nil {
		return nil
	}
	return grpcWorkflowClient{c: corev1.NewWorkflowServiceClient(b.deps.Conn)}
}

func (b *Backend) stacks() StackClient {
	if b.deps.Stacks != nil {
		return b.deps.Stacks
	}
	if b.deps.Conn == nil {
		return nil
	}
	return grpcStackClient{c: corev1.NewChangesetStackServiceClient(b.deps.Conn)}
}

func (b *Backend) codeIntel() CodeIntelClient {
	if b.deps.CodeIntel != nil {
		return b.deps.CodeIntel
	}
	if b.deps.Conn == nil {
		return nil
	}
	return grpcCodeIntelClient{c: corev1.NewCodeIntelServiceClient(b.deps.Conn)}
}

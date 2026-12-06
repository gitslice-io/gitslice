package service

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// AgentService is the legacy wire-compatibility shim for RunnerService
// (gitslice.core.v1.AgentService -> gitslice.core.v1.RunnerService). It remains
// mounted on the server so existing deployed `gs runner start` binaries stay
// connected seamlessly during upgrades.
type AgentService struct {
	*RunnerService
}

func (s *AgentService) Connect(stream corev1.AgentService_ConnectServer) error {
	return s.RunnerService.connectStream(stream)
}

func (s *AgentService) StandbyPoll(ctx context.Context, req *corev1.StandbyPollRequest) (*corev1.StandbyPollResponse, error) {
	return s.RunnerService.StandbyPoll(ctx, req)
}

func (s *AgentService) ListDaemons(ctx context.Context, req *corev1.ListDaemonsRequest) (*corev1.ListDaemonsResponse, error) {
	return s.RunnerService.ListRunners(ctx, req)
}

func (s *AgentService) RenameDaemon(ctx context.Context, req *corev1.RenameDaemonRequest) (*corev1.AgentDaemon, error) {
	return s.RunnerService.RenameRunner(ctx, req)
}

func (s *AgentService) ExposeDaemon(ctx context.Context, req *corev1.ExposeDaemonRequest) (*corev1.AgentDaemon, error) {
	return s.RunnerService.ExposeRunner(ctx, req)
}

func (s *AgentService) UnexposeDaemon(ctx context.Context, req *corev1.UnexposeDaemonRequest) (*corev1.AgentDaemon, error) {
	return s.RunnerService.UnexposeRunner(ctx, req)
}

func (s *AgentService) SetDaemonLabels(ctx context.Context, req *corev1.SetDaemonLabelsRequest) (*corev1.AgentDaemon, error) {
	return s.RunnerService.SetRunnerLabels(ctx, req)
}

func (s *AgentService) GetDaemonStats(ctx context.Context, req *corev1.GetDaemonStatsRequest) (*corev1.GetDaemonStatsResponse, error) {
	return s.RunnerService.GetRunnerStats(ctx, req)
}

// Package service implements Gitslice's core gRPC and ConnectRPC services.
//
// [Handlers] bundles the domain service implementations backed by storage and
// object-store interfaces, including [RepositoryService], [SliceService],
// [WorkspaceService], [ChangesetService], [ChangesetStackService],
// [BlobService], [CheckService], [AutomationService], [AutomationRunService],
// [RunnerService], [AuthService], [SecretService], and [FeedbackService].
package service

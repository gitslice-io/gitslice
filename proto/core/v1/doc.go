// Package corev1 contains generated protobuf types and gRPC client/server stubs
// for the Gitslice core API (gitslice.core.v1).
//
// For ConnectRPC HTTP clients and handlers over the same protobuf definitions,
// see [gitslice.io/gitslice/proto/core/v1/corev1connect].
//
// # Services
//
//   - [AuthServiceClient]: CLI login, API tokens, accounts, organizations, groups, and invitations.
//   - [SliceServiceClient]: create, resolve, update, share, tag, and mirror slices.
//   - [RepositoryServiceClient]: path resolution, file and directory reads, history, blame, and Git import.
//   - [WorkspaceServiceClient]: hydrate, sync, and inspect single-slice workspaces.
//   - [BlobServiceClient]: content-addressed blob uploads, downloads, and existence checks.
//   - [ChangesetServiceClient]: create, update, review, and submit changesets and patchsets.
//   - [ChangesetStackServiceClient]: manage ordered stacks of dependent changesets.
//   - [CheckServiceClient]: query and report CI check runs, artifacts, and logs.
//   - [AutomationServiceClient] and [AutomationRunServiceClient]: configure and run folder automations.
//   - [AgentServiceClient]: connect and manage remote CI/automation daemons.
//   - [SecretServiceClient]: manage encrypted account, folder, and slice secrets.
//   - [IssueServiceClient]: slice issues, comments, labels, and feedback tracking.
package corev1

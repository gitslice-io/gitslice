// Package corev1connect contains generated ConnectRPC clients and HTTP handlers
// for the Gitslice core API (gitslice.core.v1).
//
// All services accept standard HTTP/1.1 or HTTP/2 requests using the Connect,
// gRPC, or gRPC-Web protocols against an API origin such as
// https://api.gitslice.io. Authenticate requests by setting the
// "Authorization: Bearer <token>" header on each [connect.Request].
//
// # Client Constructors
//
//   - [NewAuthServiceClient]: CLI login, tokens, accounts, organizations, and groups.
//   - [NewSliceServiceClient]: slice lifecycle, sharing, tags, and Git mirrors.
//   - [NewRepositoryServiceClient]: file and directory reads, history, blame, and Git import.
//   - [NewWorkspaceServiceClient]: single-slice workspace snapshots and syncing.
//   - [NewBlobServiceClient]: content-addressed blob transfers.
//   - [NewChangesetServiceClient] and [NewChangesetStackServiceClient]: changesets, patchsets, and stacks.
//   - [NewCheckServiceClient]: CI check runs, artifacts, and logs.
//   - [NewAutomationServiceClient] and [NewAutomationRunServiceClient]: automations and run telemetry.
//   - [NewAgentServiceClient]: remote CI/automation daemons.
//   - [NewSecretServiceClient]: encrypted secrets.
//   - [NewIssueServiceClient]: slice issues, comments, labels, and feedback tracking.
package corev1connect

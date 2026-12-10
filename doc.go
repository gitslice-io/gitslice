// Package gitslice documents the gitslice.io/gitslice Go module.
//
// Gitslice is open-source, Git-compatible source infrastructure built around
// native slices, changesets, patchsets, and a content-addressed object model.
//
// # Commands
//
// Install the CLI:
//
//	go install gitslice.io/gitslice/cmd/gs@latest
//
// Binaries in this module:
//
//   - [gitslice.io/gitslice/cmd/gs]: native Gitslice CLI for workspaces, changesets, slices, CI, and automations.
//   - [gitslice.io/gitslice/cmd/gitslice-server]: gRPC, Connect/HTTP, and Git smart HTTP server.
//   - [gitslice.io/gitslice/cmd/gitslice-admin]: storage administration and repair tool.
//   - [gitslice.io/gitslice/cmd/gs-exec]: container entrypoint and gs-auto helper for automation runs.
//   - [gitslice.io/gitslice/ops/mirror]: exporter from Gitslice Git projections to external Git mirrors.
//
// # Libraries and APIs
//
// Public Go packages in this module:
//
//   - [gitslice.io/gitslice/proto/core/v1]: generated protobuf types and gRPC stubs for the Gitslice core API.
//   - [gitslice.io/gitslice/proto/core/v1/corev1connect]: generated ConnectRPC clients and handlers for the core API.
//   - [gitslice.io/gitslice/proto/config/v1]: generated protobuf types for .gitslice/ configuration files.
//   - [gitslice.io/gitslice/server]: server runtime configuration, HTTP/gRPC wiring, migrations, and lifecycle.
//   - [gitslice.io/gitslice/service]: core gRPC and ConnectRPC service implementations.
//
// # Standalone Library Modules
//
// Reusable, dependency-isolated Go modules published from this repository:
//
//   - [gitslice.io/gitslice/core]: content-addressed object IDs, object stores, Merkle trees, paths, and diff/merge utilities.
//   - [gitslice.io/gitslice/vfs]: Versioned File System engine (immutable `Snapshot`/`io/fs.FS` views, transactional `MetaStore`, pluggable 3-way merge, views, history, and blame) used by `gitslice-server` and embeddable with `vfs/memory`.
//   - [gitslice.io/gitslice/client]: transport-agnostic blob cache, fetcher, lazyfs, and materialized workspace engine.
//   - [gitslice.io/gitslice/client/fusefs]: FUSE mount adapter for lazyfs workspaces (Linux and macOS).
//   - [gitslice.io/gitslice/client/nfsfs]: kext-less pure-Go loopback NFSv3 mount adapter for lazyfs workspaces.
package gitslice

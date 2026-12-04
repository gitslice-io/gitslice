// Package core documents the gitslice.io/gitslice/core Go module.
//
// This module provides Gitslice's zero-server, content-addressed storage and
// tree primitives with minimal dependencies:
//
//   - [gitslice.io/gitslice/core/objectid]: deterministic content-addressed blob and tree identifiers and Git blob hashes.
//   - [gitslice.io/gitslice/core/objectstore]: content-addressed object storage interface plus cache, filesystem, packed, and latency wrappers.
//   - [gitslice.io/gitslice/core/treestore]: immutable Merkle tree storage, encoding, diffing, and editing.
//   - [gitslice.io/gitslice/core/paths]: canonical repository path validation and prefix matching.
//   - [gitslice.io/gitslice/core/diffutil]: Myers diff, 3-way merge, line statistics, and binary detection.
package core
